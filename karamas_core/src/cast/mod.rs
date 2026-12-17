//! 设备能力、控制契约和协议实现。
pub mod bilibili;
pub mod dlna;
pub mod local;
pub mod progress;
mod request;
mod timeline;

use async_trait::async_trait;
use std::fmt;

#[derive(Debug, Clone)]
pub struct SongRef(pub String);

#[derive(Debug, Clone, Copy, Default)]
pub struct Progress {
    pub current_secs: u32,
    pub total_secs: u32,
}

/// 投屏器维护的当前播放状态，包含回传校正后的进度。
#[derive(Debug, Clone, Copy)]
pub struct PlaybackSnapshot {
    pub progress: Progress,
    /// 播放/暂停状态；缓冲和定位不改变此值。
    pub is_playing: bool,
    /// None 表示当前没有可用的结束状态。
    pub ended: Option<bool>,
}

#[derive(Debug, Clone)]
pub struct Capabilities {
    pub absolute_volume: bool,
    pub seek: bool,
    pub hardware_progress: bool,
}

/// 媒体清晰度。除无分档的原始地址外，数值沿用 `/x/tv/stream/cmd` 接口定义的协议常量（qn），
/// 网络请求传递对应的 u32，Rust 内部用枚举校验合法档位。
#[repr(u32)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Quality {
    Original = 0,
    P240 = 6,
    P360 = 16,
    P480 = 32,
    P720 = 64,
    P720P60 = 74,
    P1080 = 80,
    P1080H = 112,
    P1080P60 = 116,
    P4K = 120,
    Hdr = 125,
    Dolby = 126,
    P8K = 127,
}

impl Quality {
    pub(crate) fn target_height(self) -> u32 {
        match self {
            Quality::P240 => 240,
            Quality::P360 => 360,
            Quality::P480 => 480,
            Quality::P720 | Quality::P720P60 => 720,
            Quality::P4K | Quality::Hdr | Quality::Dolby => 2160,
            Quality::P8K => 4320,
            _ => 1080,
        }
    }

    pub const ALL: [Quality; 12] = [
        Quality::P240,
        Quality::P360,
        Quality::P480,
        Quality::P720,
        Quality::P720P60,
        Quality::P1080,
        Quality::P1080H,
        Quality::P1080P60,
        Quality::P4K,
        Quality::Hdr,
        Quality::Dolby,
        Quality::P8K,
    ];

    pub fn as_qn(self) -> u32 {
        self as u32
    }

    pub fn from_qn(qn: u32) -> Option<Quality> {
        Self::ALL.into_iter().find(|q| q.as_qn() == qn)
    }

    pub fn label(self) -> &'static str {
        match self {
            Quality::Original => "原始",
            Quality::P240 => "240P 极速",
            Quality::P360 => "360P 流畅",
            Quality::P480 => "480P 标清",
            Quality::P720 => "720P 准高清",
            Quality::P720P60 => "720P60 高帧率",
            Quality::P1080 => "1080P 高清",
            Quality::P1080H => "1080P 高码率",
            Quality::P1080P60 => "1080P60 高帧率",
            Quality::P4K => "4K 超清",
            Quality::Hdr => "HDR 真彩",
            Quality::Dolby => "杜比视界",
            Quality::P8K => "8K 超高清",
        }
    }

    /// 循环到下一档清晰度。
    pub fn next(self) -> Quality {
        let idx = Self::ALL.iter().position(|&q| q == self).unwrap_or(0);
        Self::ALL[(idx + 1) % Self::ALL.len()]
    }
}

impl Default for Quality {
    fn default() -> Self {
        Quality::P1080
    }
}

/// DLNA / 本机播放的取源方式。
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum MediaFormat {
    #[default]
    Mp4,
    Dash,
    Hls,
    Ts,
}

impl MediaFormat {
    const ORDER: [Self; 4] = [Self::Mp4, Self::Dash, Self::Ts, Self::Hls];
}

/// 顺序同时用于展示和回退，用户显式选择的可用格式优先。
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum MediaMode {
    Local,
    Proxy { hls: bool },
    Direct { hls: bool },
}

impl MediaMode {
    pub fn dlna() -> Self {
        let hls = dlna::settings::get_dlna_hls_direct();
        if dlna::settings::get_dlna_direct() {
            Self::Direct { hls }
        } else {
            Self::Proxy { hls }
        }
    }

    pub fn formats(self) -> &'static [MediaFormat] {
        use MediaFormat::*;
        match self {
            Self::Local => &[Mp4, Dash, Hls],
            Self::Proxy { hls: true } => &MediaFormat::ORDER,
            Self::Proxy { hls: false } => &[Mp4, Dash, Ts],
            Self::Direct { hls: true } => &[Mp4, Hls],
            Self::Direct { hls: false } => &[Mp4],
        }
    }

    pub(crate) fn unavailable(self) -> &'static str {
        match self {
            Self::Direct { hls: false } => {
                "直连模式没有可用格式，请开启媒体反向代理或「HLS 播放（实验性）」"
            }
            Self::Direct { hls: true } => "此视频无法直连，请开启媒体反向代理",
            Self::Proxy { hls: false } => {
                "此视频没有可用的代理格式，请开启「HLS 播放（实验性）」后重试"
            }
            _ => "当前播放模式没有可用的媒体格式",
        }
    }
}

/// 接收端在加载或起播时拒绝媒体后，只尝试当前歌曲尚未用过的格式。
pub(crate) struct PlaybackFormats {
    pub mode: MediaMode,
    pub allowed: Vec<MediaFormat>,
    pub rejected: Option<MediaFormat>,
}

impl PlaybackFormats {
    pub fn new(mode: MediaMode) -> Self {
        Self {
            mode,
            allowed: mode.formats().to_vec(),
            rejected: None,
        }
    }

    pub async fn retry(&mut self, song: &str) -> bool {
        let Some(rejected) = self.rejected.take() else {
            return false;
        };
        if !self.allowed.contains(&rejected) {
            return false;
        }
        self.allowed.retain(|f| *f != rejected);
        if self.allowed.is_empty() {
            return false;
        }
        let Ok(qualities) = crate::sources::get_media_qualities(song).await else {
            return false;
        };
        self.allowed
            .retain(|f| qualities.iter().any(|item| item.formats.contains(f)));
        !self.allowed.is_empty()
    }
}

pub(crate) fn format_order(
    preferred: MediaFormat,
    allowed: &[MediaFormat],
) -> impl Iterator<Item = MediaFormat> + '_ {
    std::iter::once(preferred)
        .filter(move |f| allowed.contains(f))
        .chain(allowed.iter().copied().filter(move |f| *f != preferred))
}

/// 原模式优先，没有候选时按 MP4、DASH、TS、HLS 的顺序选择其他模式。
/// 每种模式都优先选择不高于目标的最高档，只有更高档时选择其中最低档。
pub fn select_media_quality(
    preferred: (Quality, MediaFormat),
    available: impl IntoIterator<Item = (Quality, MediaFormat)>,
) -> Option<(Quality, MediaFormat)> {
    available.into_iter().min_by_key(|point| {
        let mode_priority = if point.1 == preferred.1 {
            0
        } else {
            MediaFormat::ORDER
                .iter()
                .position(|&f| f == point.1)
                .unwrap()
                + 1
        };
        (
            mode_priority,
            point.0.as_qn() > preferred.0.as_qn(),
            point.0.as_qn().abs_diff(preferred.0.as_qn()),
        )
    })
}

#[derive(Debug)]
pub enum CastError {
    Unsupported,
    Device(String),
}

impl fmt::Display for CastError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            CastError::Unsupported => write!(f, "not supported"),
            CastError::Device(s) => write!(f, "device error: {}", s),
        }
    }
}

impl std::error::Error for CastError {}

/// 播放目标类型，与当前播放状态无关。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CasterKind {
    Dlna,
    Bilibili,
    Local,
}

/// Caster 抽象接口
#[async_trait]
pub trait Caster: Send + Sync {
    fn kind(&self) -> CasterKind;

    fn report_local_playback(&self, _report: local::LocalReport) -> Result<bool, CastError> {
        Err(CastError::Unsupported)
    }

    /// 停止设备状态订阅并关闭接收连接，不向设备发送停止播放命令。
    fn stop_status_subscription(&self) {}

    async fn play_song(&self, song: &SongRef) -> Result<(), CastError>;
    async fn resume(&self) -> Result<(), CastError>;
    async fn pause(&self) -> Result<(), CastError>;
    async fn stop(&self) -> Result<(), CastError>;
    async fn seek(&self, secs: u32) -> Result<(), CastError>;
    async fn get_progress(&self) -> Result<Progress, CastError>;

    /// 在独立任务中查询设备并校正状态，耗时请求不阻塞进度采样。
    async fn refresh_playback(&self) {}

    /// 发起自动切歌时冻结本地估算进度，设备播放和状态回传继续处理。
    fn freeze_progress(&self) {}

    /// 返回本地维护的播放快照；没有快照时沿用进度查询接口。
    fn playback_snapshot(&self) -> Option<PlaybackSnapshot> {
        None
    }

    /// 开着反代投出去后，设备迟迟没有从本机取媒体，多半是连不到本机。
    fn media_unfetched(&self) -> bool {
        false
    }

    /// 当前媒体是否为直播。
    fn is_live(&self) -> bool {
        false
    }

    /// 是否允许当前进度触发自动切歌；交互期间可暂时禁止。
    fn can_auto_advance(&self) -> bool {
        true
    }
    /// 返回当前媒体的声音偏移；None 表示当前媒体不支持。
    fn audio_delay_ms(&self) -> Option<i32> {
        None
    }

    async fn set_audio_delay_ms(&self, _milliseconds: i32) -> Result<(), CastError> {
        Err(CastError::Unsupported)
    }

    async fn set_volume(&self, volume: u32) -> Result<(), CastError>;
    async fn get_volume(&self) -> Result<Option<u32>, CastError>;

    /// 相对调高音量。默认实现基于 get_volume/set_volume；不支持绝对音量的
    /// Caster（如 Bilibili 投屏）应覆盖此方法，改为发送设备原生的相对音量指令。
    async fn volume_up(&self, step: u32) -> Result<(), CastError> {
        let current = self.get_volume().await?.unwrap_or(0);
        self.set_volume((current + step).min(100)).await
    }

    /// 相对调低音量，参见 [`Caster::volume_up`]。
    async fn volume_down(&self, step: u32) -> Result<(), CastError> {
        let current = self.get_volume().await?.unwrap_or(0);
        self.set_volume(current.saturating_sub(step)).await
    }

    /// 弹幕开关。只有 Bilibili 投屏支持，其余 Caster 默认不支持。
    async fn set_danmaku(&self, _on: bool) -> Result<(), CastError> {
        Err(CastError::Unsupported)
    }
    fn get_danmaku(&self) -> Result<bool, CastError> {
        Err(CastError::Unsupported)
    }

    /// 小电视按协议切换 qn；DLNA / 本机播放使用 set_media_quality。
    async fn set_quality(&self, _quality: Quality) -> Result<(), CastError> {
        Err(CastError::Unsupported)
    }
    fn get_quality(&self) -> Result<Quality, CastError> {
        Err(CastError::Unsupported)
    }

    /// DLNA 和本机播放保存清晰度和取源方式，小电视使用独立的 qn 控制。
    async fn set_media_quality(
        &self,
        _quality: Quality,
        _format: MediaFormat,
    ) -> Result<(), CastError> {
        Err(CastError::Unsupported)
    }

    fn get_media_format(&self) -> Option<MediaFormat> {
        None
    }

    fn capabilities(&self) -> Capabilities;
}
