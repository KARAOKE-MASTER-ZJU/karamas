//! 从主清单选取一档媒体，按媒体清单的实际分片计算点播时间轴。
use crate::{
    cast::Quality,
    sources::http::{invalid, media_url},
};
use std::{cmp::Reverse, io, time::Duration};
use url::Url;

pub(crate) const MAX_PLAYLIST_BYTES: usize = 2 * 1024 * 1024;

pub(crate) struct Segment {
    pub url: Url,
    pub start: Duration,
}

pub(crate) struct VodPlaylist {
    pub url: Url,
    pub text: String,
    pub referer: String,
    pub quality: Quality,
    pub duration_secs: u32,
    pub segments: Option<Vec<Segment>>,
    pub first_ts: Option<Url>,
}

pub(crate) fn is_vod(text: &str) -> bool {
    text.lines().any(|line| line.trim() == "#EXT-X-ENDLIST")
}

pub(crate) struct Variant<'a> {
    pub uri: &'a str,
    pub quality: Quality,
    pub height: u32,
    pub separate: bool,
    bandwidth: u64,
    attrs: &'a str,
    // 有独立音轨、字幕或会话密钥时，播放器还需要主清单里的关联信息。
    pub master: Option<String>,
}

pub(crate) fn variants(text: &str) -> io::Result<Vec<Variant<'_>>> {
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
    let mut variants: Vec<_> = variants
        .into_iter()
        .map(|(height, bandwidth, attrs, uri)| {
            let high_fps = attrs
                .split(',')
                .find_map(|a| a.trim().strip_prefix("FRAME-RATE="))
                .and_then(|s| s.parse::<f32>().ok())
                .is_some_and(|fps| fps > 48.0);
            let quality = match height {
                0 => Quality::Original,
                1..=240 => Quality::P240,
                241..=360 => Quality::P360,
                361..=540 => Quality::P480,
                541..=720 if high_fps => Quality::P720P60,
                541..=720 => Quality::P720,
                721..=1080 if high_fps => Quality::P1080P60,
                721..=1080 => Quality::P1080,
                1081..=2160 => Quality::P4K,
                _ => Quality::P8K,
            };
            Variant {
                uri,
                quality,
                height,
                bandwidth,
                attrs,
                separate: keep_master,
                master: None,
            }
        })
        .collect();
    // 遥控协议用 qn 和格式标识一项，同一档位优先提供码率较高的版本。
    variants.sort_by_key(|v| (v.quality.as_qn(), Reverse(v.bandwidth)));
    variants.dedup_by_key(|v| v.quality);
    Ok(variants)
}

pub(crate) fn select_variant(text: &str, preferred: Quality) -> io::Result<Option<Variant<'_>>> {
    let target = preferred.target_height();
    let Some(mut selected) = variants(text)?.into_iter().min_by_key(|v| {
        (
            v.quality != preferred,
            v.height == 0,
            v.height > target,
            v.height.abs_diff(target),
            Reverse(v.bandwidth),
        )
    }) else {
        return Ok(None);
    };
    if selected.quality == Quality::Original {
        selected.quality = preferred;
    }
    selected.master = selected.separate.then(|| {
        let attrs = selected.attrs;
        let uri = selected.uri;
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
    Ok(Some(selected))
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
        let mut segments = Vec::new();
        let mut total = Duration::ZERO;
        let mut duration = None;
        let mut clear_ts = true;
        let mut continuous = true;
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
            } else if line.starts_with('#') {
                // 不连续的时间轴仍可逐片改写，但不能直接拼接。
                if matches!(
                    line.split(':').next().unwrap_or_default(),
                    "#EXT-X-KEY"
                        | "#EXT-X-MAP"
                        | "#EXT-X-BYTERANGE"
                        | "#EXT-X-GAP"
                        | "#EXT-X-I-FRAMES-ONLY"
                ) {
                    clear_ts = false;
                } else if line == "#EXT-X-DISCONTINUITY" {
                    continuous = false;
                }
            } else {
                let segment_url = media_url(&url, line)?;
                let name = segment_url.path().rsplit('/').next().unwrap_or_default();
                clear_ts &= !name.contains('.') || name.to_ascii_lowercase().ends_with(".ts");
                segments.push(Segment {
                    url: segment_url,
                    start: total,
                });
                let segment_duration = duration
                    .take()
                    .ok_or_else(|| invalid("缺少 HLS 分片时长"))?;
                total = total
                    .checked_add(segment_duration)
                    .ok_or_else(|| invalid("HLS 时长溢出"))?;
            }
        }
        if segments.is_empty() || duration.is_some() {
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
            first_ts: clear_ts.then(|| segments[0].url.clone()),
            segments: (clear_ts && continuous).then_some(segments),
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

    // 加密、独立初始化和时间轴跳变都依赖 HLS 标签，不能只发送分片内容。
    #[tokio::test]
    async fn playlists_requiring_hls_use_the_proxy_only_when_allowed() {
        use crate::{
            cast::MediaFormat,
            media::session::{MediaSessions, SessionMedia},
        };
        let sessions = MediaSessions::default();
        // 不连续的 TS 仍可探测声音偏移。此处只验证格式回退，不访问网络。
        let client = reqwest::Client::builder()
            .no_proxy()
            .resolve_to_addrs("cdn.example", &[])
            .build()
            .unwrap();
        let url = "https://cdn.example/vod/index.m3u8";
        for (tag, segment) in [
            ("#EXT-X-KEY:METHOD=AES-128,URI=\"key\"", "a.ts"),
            ("#EXT-X-MAP:URI=\"init.mp4\"", "a.ts"),
            ("#EXT-X-DISCONTINUITY", "a.ts"),
            ("#EXT-X-BYTERANGE:188@0", "a.ts"),
            ("", "a.m4s"),
        ] {
            let vod = || {
                VodPlaylist::parse(
                    Url::parse(url).unwrap(),
                    format!("#EXTM3U\n{tag}\n#EXTINF:5,\n{segment}\n#EXT-X-ENDLIST\n"),
                    "https://cdn.example/".into(),
                    Quality::P720,
                )
                .unwrap()
            };
            assert!(vod().segments.is_none());
            let session = sessions.activate_with_format(url, Quality::P720, MediaFormat::Mp4);
            assert!(matches!(
                session.prepare_vod(&client, vod()).await.unwrap(),
                SessionMedia::VodHls(_)
            ));
            let restricted = sessions.activate_with_formats(
                url,
                Quality::P720,
                MediaFormat::Mp4,
                &[MediaFormat::Mp4],
            );
            assert!(restricted.prepare_vod(&client, vod()).await.is_err());
        }
    }
}
