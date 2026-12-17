//! 点播 TS 的时间戳偏移。在原始分片上识别轨道，只改写本次响应的字节。
mod packet;

use super::invalid;
use crate::media::{
    cache::{BLOCK_BYTES, SongCache},
    upstream,
};
use bytes::{Bytes, BytesMut};
use packet::{Program, SIZE};
use std::{
    collections::HashSet,
    io,
    ops::Range,
    sync::{
        Mutex,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use url::Url;

pub(crate) const PACKET: u64 = SIZE as u64;
// 给读区间两端各留出一个包的空间，扩展后仍满足 SongCache 的读限制。
pub(crate) const READ_BYTES: u64 = BLOCK_BYTES - 2 * PACKET;
pub(crate) const PROBE_BYTES: usize = 128 * SIZE;

pub(crate) struct TsDelay {
    program: Program,
    audio: bool,
    ticks: u64,
    warned: AtomicBool,
    changed: AtomicBool,
    checked: Mutex<HashSet<usize>>,
}

impl TsDelay {
    fn new(prefix: &[u8], milliseconds: i32) -> io::Result<Self> {
        let program =
            Program::detect(prefix).ok_or_else(|| invalid("TS 首片未找到有效的音视频节目表"))?;
        Ok(Self {
            program,
            audio: milliseconds > 0,
            ticks: u64::from(milliseconds.unsigned_abs()) * 90,
            warned: AtomicBool::new(false),
            changed: AtomicBool::new(false),
            checked: Mutex::default(),
        })
    }

    pub(crate) async fn from_cache(cache: &SongCache, milliseconds: i32) -> io::Result<Self> {
        let prefix = cache
            .read(0, 0..cache.source_len(0)?.min(PROBE_BYTES as u64))
            .await?;
        let delay = Self::new(&prefix, milliseconds)?;
        delay.checked.lock().unwrap().insert(0);
        Ok(delay)
    }

    // HLS 可能正是因为 HEAD 失败才启用，直接读取首片的开头，不探测其他分片。
    pub(crate) async fn from_hls(
        client: &reqwest::Client,
        first: &Url,
        referer: &str,
        milliseconds: i32,
    ) -> io::Result<Self> {
        let mut response = client
            .get(first.clone())
            .header("User-Agent", upstream::user_agent(first.as_str()))
            .header("Referer", referer)
            .header("Accept-Encoding", "identity")
            .header("Range", format!("bytes=0-{}", PROBE_BYTES - 1))
            .timeout(Duration::from_secs(5))
            .send()
            .await
            .and_then(reqwest::Response::error_for_status)
            .map_err(|e| io::Error::other(e.without_url()))?;
        let total = if response.status() == reqwest::StatusCode::PARTIAL_CONTENT {
            response
                .headers()
                .get("Content-Range")
                .and_then(|h| h.to_str().ok())
                .and_then(|s| s.split_once('/'))
                .and_then(|(_, n)| n.parse::<u64>().ok())
        } else {
            response.content_length()
        };
        if total.is_some_and(|n| !n.is_multiple_of(PACKET)) {
            return Err(invalid("TS 首片长度未按 188 字节对齐"));
        }
        let mut prefix = BytesMut::new();
        while prefix.len() < PROBE_BYTES {
            let Some(chunk) = response
                .chunk()
                .await
                .map_err(|e| io::Error::other(e.without_url()))?
            else {
                break;
            };
            prefix.extend_from_slice(&chunk[..chunk.len().min(PROBE_BYTES - prefix.len())]);
        }
        Self::new(&prefix, milliseconds)
    }

    pub(crate) fn check_prefix(&self, prefix: &[u8]) -> io::Result<()> {
        self.program
            .check_prefix(prefix)
            .inspect_err(|_| self.changed.store(true, Ordering::Relaxed))
    }

    pub(crate) fn rewrite(&self, bytes: &mut [u8]) -> io::Result<()> {
        if self.changed.load(Ordering::Relaxed) {
            return Err(invalid("TS 音视频 PID 已变化，请重新播放"));
        }
        for packet in bytes.as_chunks_mut::<SIZE>().0 {
            let valid = self
                .program
                .shift(packet, self.audio, self.ticks)
                .inspect_err(|_| self.changed.store(true, Ordering::Relaxed))?;
            if !valid && !self.warned.swap(true, Ordering::Relaxed) {
                log::debug!("跳过异常 TS 包或跨包的 PES 头，保留原始字节");
            }
        }
        Ok(())
    }

    pub(crate) async fn read(
        &self,
        cache: &SongCache,
        source: usize,
        range: Range<u64>,
    ) -> io::Result<Bytes> {
        // 定位可能直接落在另一片的中间，不能只依赖顺序播放时遇到的 PMT。
        if !self.checked.lock().unwrap().contains(&source) {
            let prefix = cache
                .read(source, 0..cache.source_len(source)?.min(PROBE_BYTES as u64))
                .await?;
            self.check_prefix(&prefix)?;
            self.checked.lock().unwrap().insert(source);
        }
        let expanded = aligned(&range);
        let bytes = cache.read(source, expanded.clone()).await?;
        self.crop(bytes, expanded.start, range)
    }

    fn crop(&self, bytes: Bytes, start: u64, range: Range<u64>) -> io::Result<Bytes> {
        let mut output = bytes
            .try_into_mut()
            .unwrap_or_else(|shared| BytesMut::from(shared.as_ref()));
        self.rewrite(&mut output)?;
        Ok(output
            .freeze()
            .slice((range.start - start) as usize..(range.end - start) as usize))
    }
}

fn aligned(range: &Range<u64>) -> Range<u64> {
    (range.start / PACKET * PACKET)..(range.end.div_ceil(PACKET) * PACKET)
}

#[cfg(test)]
mod tests;
