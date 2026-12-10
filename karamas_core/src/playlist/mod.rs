//! 房间歌单、同步驱动和切歌进度保护。
pub(crate) mod auto_next;
mod commands;
mod http;
pub(crate) mod manager;
pub(crate) mod parts;
pub(crate) mod progress_gate;
mod sync;

pub(crate) use commands::SwitchSongError;
pub use http::{bypass_loopback_proxy, user_agent};
pub use manager::PlaylistManager;
pub use parts::PartError;
pub(crate) use sync::RemoteSync;
