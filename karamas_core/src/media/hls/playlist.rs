//! 从主清单选取一档媒体，按媒体清单的实际分片计算点播时间轴。
use crate::{
    cast::Quality,
    sources::http::{invalid, media_url},
};
use std::{cmp::Reverse, io, time::Duration};
use url::Url;

pub(crate) const MAX_PLAYLIST_BYTES: usize = 2 * 1024 * 1024;

pub(crate) struct VodPlaylist {
    pub url: Url,
    pub text: String,
    pub referer: String,
    pub quality: Quality,
    pub duration_secs: u32,
}

pub(crate) fn is_vod(text: &str) -> bool {
    text.lines().any(|line| line.trim() == "#EXT-X-ENDLIST")
}

pub(crate) struct Variant<'a> {
    pub uri: &'a str,
    pub quality: Quality,
    // 有独立音轨、字幕或会话密钥时，播放器还需要主清单里的关联信息。
    pub master: Option<String>,
}

pub(crate) fn select_variant(text: &str, preferred: Quality) -> io::Result<Option<Variant<'_>>> {
    let mut pending = None;
    let mut variants = Vec::new();
    let mut keep_master = false;
    for line in text.lines().map(str::trim) {
        if (line.starts_with("#EXT-X-MEDIA:") && line.contains("URI=\""))
            || line.starts_with("#EXT-X-SESSION-KEY:")
        {
            keep_master = true;
        }
        if let Some(attributes) = line.strip_prefix("#EXT-X-STREAM-INF:") {
            pending = Some(attributes);
        } else if !line.is_empty()
            && !line.starts_with('#')
            && let Some(attrs) = pending.take()
        {
            let field = |key: &str| {
                attrs.split(',').find_map(|part| {
                    let (name, value) = part.trim().split_once('=')?;
                    (name == key).then_some(value)
                })
            };
            let height = field("RESOLUTION")
                .and_then(|v| v.split_once('x'))
                .and_then(|(_, h)| h.parse::<u32>().ok())
                .unwrap_or(0);
            let bandwidth = field("BANDWIDTH")
                .and_then(|v| v.parse::<u64>().ok())
                .unwrap_or(0);
            variants.push((height, bandwidth, attrs, line));
        }
    }
    if pending.is_some() {
        return Err(invalid("HLS 主清单缺少媒体地址"));
    }
    let target = preferred.target_height();
    let Some((height, _, attrs, uri)) = variants
        .into_iter()
        .min_by_key(|(h, b, ..)| (*h == 0, *h > target, h.abs_diff(target), Reverse(*b)))
    else {
        return Ok(None);
    };
    let quality = match height {
        0 => preferred,
        1..=240 => Quality::P240,
        241..=360 => Quality::P360,
        361..=540 => Quality::P480,
        541..=720 => Quality::P720,
        721..=1080 => Quality::P1080,
        1081..=2160 => Quality::P4K,
        _ => Quality::P8K,
    };
    let master = keep_master.then(|| {
        let mut out = String::new();
        for line in text.lines().map(str::trim) {
            if line.starts_with('#') && !line.starts_with("#EXT-X-STREAM-INF:") {
                out.push_str(line);
                out.push('\n');
            }
        }
        out.push_str(&format!("#EXT-X-STREAM-INF:{attrs}\n{uri}\n"));
        out
    });
    Ok(Some(Variant {
        uri,
        quality,
        master,
    }))
}

impl VodPlaylist {
    pub(crate) fn parse(
        url: Url,
        text: String,
        referer: String,
        quality: Quality,
    ) -> io::Result<Self> {
        if !text.starts_with("#EXTM3U") || !is_vod(&text) {
            return Err(invalid("没有完整的 HLS 点播清单"));
        }
        let mut total = Duration::ZERO;
        let mut duration = None;
        for line in text.lines().map(str::trim).filter(|s| !s.is_empty()) {
            if let Some(info) = line.strip_prefix("#EXTINF:") {
                let secs = info
                    .split(',')
                    .next()
                    .unwrap_or_default()
                    .trim()
                    .parse::<f64>()
                    .map_err(|_| invalid("HLS 分片时长无效"))?;
                let value =
                    Duration::try_from_secs_f64(secs).map_err(|_| invalid("HLS 分片时长无效"))?;
                if value.is_zero() || duration.replace(value).is_some() {
                    return Err(invalid("HLS 分片时长或地址无效"));
                }
            } else if !line.starts_with('#') {
                media_url(&url, line)?;
                let segment_duration = duration
                    .take()
                    .ok_or_else(|| invalid("缺少 HLS 分片时长"))?;
                total = total
                    .checked_add(segment_duration)
                    .ok_or_else(|| invalid("HLS 时长溢出"))?;
            }
        }
        if total.is_zero() || duration.is_some() {
            return Err(invalid("HLS 点播清单缺少分片"));
        }
        let duration_secs =
            u32::try_from(total.as_secs().max(1)).map_err(|_| invalid("HLS 时长溢出"))?;
        Ok(Self {
            url,
            text,
            referer,
            quality,
            duration_secs,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_an_endlist_tag_marks_a_finite_playlist() {
        let live = "#EXTM3U\n#EXTINF:4,title #EXT-X-ENDLIST\npart.ts\n";
        assert!(!is_vod(live));
        assert!(is_vod(&format!("{live}#EXT-X-ENDLIST\r\n")));
    }

    #[test]
    fn master_selection_keeps_external_audio_with_the_selected_variant() {
        let master = "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",URI=\"audio.m3u8\"\n\
                      #EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,AUDIO=\"audio\"\nhigh.m3u8\n\
                      #EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,AUDIO=\"audio\"\nmid.m3u8?sig=a+b\n";
        let selected = select_variant(master, Quality::P720).unwrap().unwrap();
        assert_eq!(selected.uri, "mid.m3u8?sig=a+b");
        let retained = selected.master.unwrap();
        assert!(retained.contains("audio.m3u8"));
        assert!(!retained.contains("high.m3u8"));
    }
}
