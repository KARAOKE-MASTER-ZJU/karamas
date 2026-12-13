use std::time::Duration;

/// DLNA SOAP 请求超时。
pub const SOAP_TIMEOUT: Duration = Duration::from_secs(3);

/// B 站 API 请求超时。
pub const API_TIMEOUT: Duration = Duration::from_secs(3);

/// B 站 API 连接在连接池中的最长空闲时间，空闲更久的连接可能已被网络悄悄断开。
pub(crate) const API_POOL_IDLE_TIMEOUT: Duration = Duration::from_secs(60);

/// 点歌台 HTTP 连接超时。
pub(crate) const PLAYLIST_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);

/// 点歌台单次请求总超时，包含建连和读取响应体的时间。
pub(crate) const PLAYLIST_TIMEOUT: Duration = Duration::from_secs(8);

/// 连接空闲超时长于默认的 30 秒心跳间隔，方便下次同步歌单时复用连接。
pub(crate) const PLAYLIST_POOL_IDLE_TIMEOUT: Duration = Duration::from_secs(60);

/// 媒体代理上游连接超时。
pub const PROXY_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
