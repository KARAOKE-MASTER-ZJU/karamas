//! 媒体代理的运行生命周期和 HTTP 路由。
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
}

pub(crate) use lifecycle::start_local;
