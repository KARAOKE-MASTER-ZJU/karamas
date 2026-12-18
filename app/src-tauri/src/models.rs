use karamas_core::cast::{
    Capabilities,
    bilibili::BilibiliSession,
    dlna::{DlnaDevice, HostAddresses},
};
use serde::{Deserialize, Serialize};

/// 仅传输设备标识，不将 UPnP 协议对象暴露给前端。
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DlnaDeviceInfo {
    pub name: String,
    pub location: String,
    /// 描述地址是本机网卡地址（含回环），不是局域网里的另一台机器。
    pub on_this_host: bool,
    /// 本机乐播等投屏 App 的转发端，电视访问不到本机反向代理。
    pub lebo_bridge: bool,
    /// 本机地址所在网络的类型；不在本机或系统没给出类型时为 null。
    pub host_network: Option<karamas_core::HostNetworkKind>,
    /// 合并键：在本机且有 UDN 时是 UDN，否则为 null，不参与合并。
    pub host_group: Option<String>,
    /// 组内推荐顺序，小的优先。
    pub host_rank: u8,
    /// 搜索时从本机哪种网络收到它的回应；手动输入、公告发现或系统没给类型时为 null。
    pub via_network: Option<karamas_core::HostNetworkKind>,
}

impl DlnaDeviceInfo {
    pub fn new(device: &DlnaDevice, hosts: &HostAddresses) -> Self {
        let placement = hosts.place(&device.location, device.udn());
        Self {
            name: device.friendly_name.clone(),
            location: device.location.clone(),
            on_this_host: placement.on_this_host,
            lebo_bridge: placement.lebo_bridge,
            host_network: placement.network,
            host_group: placement.group,
            host_rank: placement.rank,
            via_network: device.via.and_then(|address| hosts.network_of(address)),
        }
    }
}

/// 启动会话所需的目标设备参数。
#[derive(Deserialize)]
#[serde(
    tag = "kind",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum CastTarget {
    Local,
    Dlna {
        location: String,
    },
    Bilibili {
        /// 嵌套会话沿用核心库字段名，如 access_token，不受外层 camelCase 影响。
        session: BilibiliSession,
        device_buvid: String,
        sender_buvid: String,
    },
}

/// 设备支持的控制能力，供界面选择可用控件。
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DeviceCapabilities {
    /// 是否支持按数值设置音量。
    pub absolute_volume: bool,
    pub seek: bool,
    /// 是否从设备查询真实进度；否则由核心库本地计时。
    pub hardware_progress: bool,
}

impl From<Capabilities> for DeviceCapabilities {
    fn from(value: Capabilities) -> Self {
        Self {
            absolute_volume: value.absolute_volume,
            seek: value.seek,
            hardware_progress: value.hardware_progress,
        }
    }
}

/// 当前播放状态；歌单字段来自最近同步，未取得有效进度时使用 null。
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PlaybackState {
    pub song_id: Option<String>,
    /// 包含分 P 信息，供界面在同一歌曲切换分 P 时刷新清晰度。
    pub song_url: Option<String>,
    pub title: Option<String>,
    pub added_by: Option<String>,
    pub playlist_sync_error: Option<String>,
    pub current_secs: Option<u32>,
    pub total_secs: Option<u32>,
    /// 当前播放状态，B站投屏由设备回传同步。
    pub is_playing: bool,
    /// 已向设备发送停止投屏指令，等待重新投屏或换歌恢复。
    pub cast_stopped: bool,
    pub volume: Option<u32>,
    pub is_live: bool,
    pub queued_count: usize,
    pub sung_count: usize,
    /// B站协议清晰度数值，查询不可用或失败时为 null。
    pub quality_qn: Option<u32>,
    pub quality_format: Option<karamas_core::cast::MediaFormat>,
    /// 弹幕状态，设备不支持或查询失败时为 null。
    pub danmaku: Option<bool>,
    pub audio_delay_ms: Option<i32>,
    /// 开着反代投出去后，设备迟迟没有从本机取媒体。
    pub media_unfetched: bool,
    pub capabilities: DeviceCapabilities,
}

#[derive(Serialize, Deserialize)]
pub struct PlaybackQuality {
    pub qn: u32,
    pub format: Option<karamas_core::cast::MediaFormat>,
}

/// 重新投屏的正常结果；失败和超时通过命令错误返回。
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub enum RecastResult {
    /// 播放请求已成功确认。
    Played,
    NoCurrentSong,
    /// 后续的切歌或重投已接管播放。
    Superseded,
}

/// 系统分享面板的位置，保持命令参数独立于平台插件。
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct SharePosition {
    pub x: f64,
    pub y: f64,
    pub preferred_edge: Option<ShareEdge>,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum ShareEdge {
    Top,
    Bottom,
    Left,
    Right,
}

/// 日志级别按详细程度到严重程度排序。
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq, PartialOrd, Ord)]
#[serde(rename_all = "lowercase")]
pub enum LogLevel {
    Trace,
    Debug,
    Info,
    #[serde(rename = "warning")]
    Warn,
    Error,
}

impl From<LogLevel> for log::Level {
    fn from(level: LogLevel) -> Self {
        match level {
            LogLevel::Trace => Self::Trace,
            LogLevel::Debug => Self::Debug,
            LogLevel::Info => Self::Info,
            LogLevel::Warn => Self::Warn,
            LogLevel::Error => Self::Error,
        }
    }
}

impl From<LogLevel> for log::LevelFilter {
    fn from(level: LogLevel) -> Self {
        log::Level::from(level).to_level_filter()
    }
}

impl From<log::Level> for LogLevel {
    fn from(level: log::Level) -> Self {
        match level {
            log::Level::Trace => Self::Trace,
            log::Level::Debug => Self::Debug,
            log::Level::Info => Self::Info,
            log::Level::Warn => Self::Warn,
            log::Level::Error => Self::Error,
        }
    }
}
