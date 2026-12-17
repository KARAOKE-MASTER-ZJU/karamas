//! 媒体源只报告可提供的档位。界面、遥控和起播共用播放模式允许的格式。
use super::{acfun, bilibili, http, youtube};
use crate::cast::{MediaFormat, MediaMode, Quality};
use MediaFormat::{Dash, Hls, Mp4, Ts};

#[derive(Clone, Debug, PartialEq, Eq, serde::Serialize)]
pub struct MediaQuality {
    pub qn: u32,
    pub label: String,
    pub formats: Vec<MediaFormat>,
}

impl MediaQuality {
    pub(super) fn original(format: MediaFormat) -> Self {
        Self {
            qn: 0,
            label: "原始".into(),
            formats: vec![format],
        }
    }

    pub(super) fn vod(qn: u32, label: String, can_join: bool) -> Self {
        Self {
            qn,
            label,
            formats: if can_join { vec![Ts, Hls] } else { vec![Hls] },
        }
    }
}

/// 只读取页面、播放元数据和 HLS 清单。TS 分片的长度到起播时才探测。
pub async fn get_media_qualities(song: &str) -> Result<Vec<MediaQuality>, String> {
    if bilibili::parse_bilibili_video(song).is_ok() {
        let items = bilibili::get_bilibili_media_qualities(song).await?;
        return Ok(items
            .into_iter()
            .map(|item| {
                let mut formats = Vec::new();
                if item.direct_mp4 == Some(true) {
                    formats.push(Mp4);
                }
                if item.dash {
                    formats.extend([Dash, Hls]);
                }
                MediaQuality {
                    qn: item.qn,
                    label: item.label,
                    formats,
                }
            })
            .collect());
    }
    if youtube::is_youtube_url(song) {
        return Ok([Quality::P720, Quality::P1080]
            .into_iter()
            .map(|q| MediaQuality {
                qn: q.as_qn(),
                label: q.label().into(),
                formats: vec![Dash, Hls],
            })
            .collect());
    }
    let client = crate::media::upstream::client().map_err(|e| e.to_string())?;
    let mut items = if let Some(video) = acfun::parse_url(song).map_err(|e| e.to_string())? {
        video.qualities(&client).await
    } else {
        http::qualities(&client, song).await
    }
    .map_err(|e| e.to_string())?;
    items.sort_by_key(|item| item.qn);
    items.dedup_by_key(|item| item.qn);
    Ok(items)
}

pub(crate) fn available_qualities(
    items: &[MediaQuality],
    mode: MediaMode,
    current: Option<u32>,
) -> Result<Vec<MediaQuality>, String> {
    let mut options = Vec::new();
    for item in items {
        let formats: Vec<_> = mode
            .formats()
            .iter()
            .copied()
            .filter(|f| item.formats.contains(f))
            .collect();
        if formats.is_empty() {
            continue;
        }
        // 单档清单只有格式可切换，沿用播放端的正数 qn，遥控命令不接受 0。
        let qn = if item.qn == 0 && item.formats.contains(&Hls) {
            current
                .filter(|&qn| qn > 0)
                .unwrap_or(Quality::P720.as_qn())
        } else {
            item.qn
        };
        options.push(MediaQuality {
            qn,
            label: item.label.clone(),
            formats,
        });
    }
    options.sort_by_key(|item| item.qn);
    if options.is_empty() && !items.is_empty() {
        return Err(mode.unavailable().into());
    }
    Ok(options)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::cast::MediaMode::*;

    #[test]
    fn offered_formats_intersect_source_and_playback_mode() {
        let items = [
            MediaQuality {
                qn: 80,
                label: "1080P".into(),
                formats: vec![Hls, Dash, Mp4],
            },
            MediaQuality::vod(64, "720P".into(), true),
        ];
        for (mode, split, vod) in [
            (Local, vec![Mp4, Dash, Hls], vec![Hls]),
            (Proxy { hls: false }, vec![Mp4, Dash], vec![Ts]),
            (Proxy { hls: true }, vec![Mp4, Dash, Hls], vec![Ts, Hls]),
            (Direct { hls: false }, vec![Mp4], vec![]),
            (Direct { hls: true }, vec![Mp4, Hls], vec![Hls]),
        ] {
            let choices = available_qualities(&items, mode, None).unwrap();
            let formats = |qn| {
                choices
                    .iter()
                    .find(|item| item.qn == qn)
                    .map(|item| item.formats.as_slice())
                    .unwrap_or_default()
            };
            assert_eq!(formats(80), split);
            assert_eq!(formats(64), vod);
        }
    }

    #[test]
    fn direct_without_hls_explains_why_a_playlist_cannot_play() {
        let vod = MediaQuality::vod(64, "720P".into(), true);
        let error = available_qualities(&[vod], Direct { hls: false }, None).unwrap_err();
        assert!(error.contains("反向代理") && error.contains("HLS"));
    }

    #[test]
    fn unavailable_preference_falls_back_in_mode_order() {
        use crate::cast::select_media_quality;
        let choose = |preferred, formats: &[MediaFormat]| {
            select_media_quality(
                (Quality::P720, preferred),
                formats.iter().map(|f| (Quality::P720, *f)),
            )
            .map(|point| point.1)
        };
        assert_eq!(choose(Ts, &[Hls, Dash, Mp4]), Some(Mp4));
        assert_eq!(choose(Mp4, &[Hls, Dash]), Some(Dash));
        assert_eq!(choose(Mp4, &[Hls, Ts]), Some(Ts));
        assert_eq!(choose(Hls, &[Ts, Hls]), Some(Hls));
        assert_eq!(choose(Ts, &[]), None);
    }
}
