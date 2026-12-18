//! 媒体代理的运行生命周期和 HTTP 路由。
mod forward;
mod hls;
mod lifecycle;
mod routes;
mod stream;
mod ts;

pub(crate) use lifecycle::{DiagnosticServer, start_diagnostic};
pub(crate) use lifecycle::{start, stop};
pub use routes::proxy_handler;

use crate::media::session;
use std::sync::Arc;
use tokio::sync::Mutex;

pub struct SharedState {
    pub proxy_device_ip: std::net::IpAddr,
    pub duration_cache: Arc<Mutex<std::collections::HashMap<String, u32>>>,
    pub media_sessions: Arc<session::MediaSessions>,
    /// 连接设备在本机时（乐播等转发端），背后实际来取流的设备。
    pub forward: Option<forward::ForwardPeer>,
}

pub(crate) use lifecycle::start_local;
