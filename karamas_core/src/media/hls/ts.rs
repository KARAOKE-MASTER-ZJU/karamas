//! DLNA 点播按清单顺序映射 TS 分片。准备阶段只读各分片的长度。
use super::playlist::{Segment, VodPlaylist};
use crate::media::{
    cache::RemoteSource,
    upstream,
    virtual_file::{Extent, MPEG_TS, VirtualFile},
};
use futures_util::{StreamExt, TryStreamExt};
use std::{io, time::Duration};

const HEAD_CONCURRENCY: usize = 16;
const HEAD_TIMEOUT: Duration = Duration::from_secs(5);
const PREPARE_TIMEOUT: Duration = Duration::from_secs(10);

async fn segment_size(
    client: &reqwest::Client,
    segment: &Segment,
    referer: &str,
) -> io::Result<u64> {
    let response = client
        .head(segment.url.clone())
        .header("User-Agent", upstream::user_agent(segment.url.as_str()))
        .header("Referer", referer)
        .header("Accept-Encoding", "identity")
        .timeout(HEAD_TIMEOUT)
        .send()
        .await
        .map_err(|error| io::Error::other(error.without_url()))?;
    if response.status() != reqwest::StatusCode::OK {
        return Err(io::Error::other(format!(
            "分片 HEAD 返回 {}",
            response.status()
        )));
    }
    // 有的 CDN 只给出通用二进制类型。没有 .ts 后缀时，必须由响应确认媒体类型。
    let mime = response
        .headers()
        .get(reqwest::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .and_then(|s| s.split(';').next())
        .unwrap_or_default()
        .trim();
    if !mime.eq_ignore_ascii_case(MPEG_TS)
        && !segment.url.path().to_ascii_lowercase().ends_with(".ts")
    {
        return Err(io::Error::other("无法确认 TS 分片格式"));
    }
    // HEAD 的正文长度为零，文件大小要从原始 Content-Length 读取。
    response
        .headers()
        .get(reqwest::header::CONTENT_LENGTH)
        .and_then(|v| v.to_str().ok())
        .and_then(|s| s.parse::<u64>().ok())
        .filter(|n| *n > 0)
        .ok_or_else(|| io::Error::other("分片缺少有效的 Content-Length"))
}

pub(super) fn layout(
    segments: &[Segment],
    lengths: &[u64],
) -> io::Result<(VirtualFile, Vec<RemoteSource>)> {
    if segments.is_empty() || lengths.len() != segments.len() {
        return Err(io::Error::other("TS 分片长度不完整"));
    }
    let mut sources = Vec::with_capacity(segments.len());
    let mut extents = Vec::with_capacity(segments.len());
    let mut seek_points = Vec::with_capacity(segments.len());
    let mut offset = 0u64;
    for (index, (segment, &len)) in segments.iter().zip(lengths).enumerate() {
        let end = offset
            .checked_add(len)
            .ok_or_else(|| io::Error::other("TS 文件长度溢出"))?;
        sources.push(RemoteSource {
            url: segment.url.to_string(),
            len,
        });
        extents.push(Extent {
            output: offset..end,
            source: index,
            source_start: 0,
        });
        seek_points.push((segment.start.as_nanos().div_ceil(1_000_000) as u64, offset));
        offset = end;
    }
    let file = VirtualFile {
        mime: MPEG_TS,
        prefix: bytes::Bytes::new(),
        len: offset,
        extents,
        seek_points,
    };
    Ok((file, sources))
}

pub(crate) struct Prepared {
    pub file: VirtualFile,
    pub sources: Vec<RemoteSource>,
    pub aligned: bool,
}

pub(crate) async fn prepare(client: &reqwest::Client, vod: &VodPlaylist) -> Option<Prepared> {
    let segments = vod.segments.as_deref()?;
    // 每个请求只写自己的位置，任何请求失败或超时都会取消其余请求。
    let mut lengths = vec![0; segments.len()];
    let probe = futures_util::stream::iter(segments.iter().zip(&mut lengths))
        .map(Ok::<_, io::Error>)
        .try_for_each_concurrent(HEAD_CONCURRENCY, |(segment, len)| async move {
            *len = segment_size(client, segment, &vod.referer).await?;
            Ok(())
        });
    match tokio::time::timeout(PREPARE_TIMEOUT, probe).await {
        Ok(Ok(())) => match layout(segments, &lengths) {
            Ok((file, sources)) => {
                return Some(Prepared {
                    file,
                    sources,
                    // 未对齐的分片仍可按原始字节拼接，但不能按 TS 包改写时间戳。
                    aligned: lengths
                        .iter()
                        .all(|n| n.is_multiple_of(super::ts_delay::PACKET)),
                });
            }
            Err(error) => log::debug!("TS 字节映射失败，改用 HLS：{error}"),
        },
        Ok(Err(error)) => log::debug!("读取 TS 分片长度失败，改用 HLS：{error}"),
        Err(_) => log::debug!("读取 TS 分片长度超时，改用 HLS"),
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{cast::Quality, media::virtual_file::ReadPart};
    use url::Url;

    fn recording() -> VirtualFile {
        let vod = VodPlaylist::parse(
            Url::parse("https://cdn.example/songs/index.m3u8").unwrap(),
            "#EXTM3U\n#EXTINF:2.75,\na.ts?sig=1\n#EXTINF:1.25,\nb.ts\n#EXTINF:5.5,\nc.ts\n#EXT-X-ENDLIST\n".into(),
            "https://cdn.example/".into(), Quality::P720,
        ).unwrap();
        assert_eq!(vod.duration_secs, 9);
        let (file, _) = layout(vod.segments.as_ref().unwrap(), &[376, 188, 564]).unwrap();
        file
    }

    #[test]
    fn range_crossing_segments_uses_each_sources_own_offsets() {
        let file = recording();
        assert_eq!(file.mime, "video/mp2t");
        assert_eq!(file.len, 1128);
        assert_eq!(
            file.read_plan(370..571).unwrap(),
            vec![
                ReadPart::Source {
                    source: 0,
                    range: 370..376
                },
                ReadPart::Source {
                    source: 1,
                    range: 0..188
                },
                ReadPart::Source {
                    source: 2,
                    range: 0..7
                },
            ]
        );
    }

    #[test]
    fn seek_starts_in_the_segment_containing_the_target_time() {
        let file = recording();
        // 不能先把每段时长取整，否则第 2 秒和第 3 秒都会错位。
        for (seconds, offset) in [(0, 0), (2, 0), (3, 376), (4, 564), (9, 564)] {
            assert_eq!(file.seek_warmup_range(seconds).start, offset);
        }
    }
}
