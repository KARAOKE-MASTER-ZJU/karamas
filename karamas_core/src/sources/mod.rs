//! 站点地址、视频信息和媒体源解析。
pub(crate) mod acfun;
pub mod bilibili;
pub(crate) mod http;
pub mod live;
mod qualities;
pub(crate) use qualities::available_qualities;
pub use qualities::{MediaQuality, get_media_qualities};
pub mod youtube;

use crate::cast::{MediaFormat, Quality};

/// 分轨源在设备直连时仍可由本机生成 HLS 清单。
pub(crate) fn supports_split_tracks(input: &str) -> bool {
    youtube::is_youtube_url(input) || bilibili::parse_bilibili_video(input).is_ok()
}

pub(crate) struct DirectMedia {
    pub url: String,
    pub quality: Quality,
    pub format: MediaFormat,
    pub duration_secs: Option<u32>,
    pub live: bool,
}

impl DirectMedia {
    pub(crate) fn mp4(url: String, quality: Quality) -> Self {
        Self {
            url,
            quality,
            format: MediaFormat::Mp4,
            duration_secs: None,
            live: false,
        }
    }
}
