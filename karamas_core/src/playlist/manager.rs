use crate::config::{PLAYLIST_CONNECT_TIMEOUT, PLAYLIST_POOL_IDLE_TIMEOUT, PLAYLIST_TIMEOUT};
use crate::playlist::{auto_next::SwitchState, progress_gate::ProgressGate};
use log::{info, trace};
use reqwest::Client;
use serde_json::Value;
use std::sync::Arc;
use tokio::sync::{Mutex, Notify, watch};

pub(super) type PlaylistSong = (Option<String>, String);

/// 歌单里的一首歌：ID、播放用的地址、标题和点歌人。
#[derive(Clone, Debug)]
pub(crate) struct SongEntry {
    pub id: Option<String>,
    pub url: String,
    pub title: Option<String>,
    pub added_by: Option<String>,
}

impl SongEntry {
    /// 用于比较是否同一首歌的 ID 和地址。
    pub(crate) fn key(&self) -> PlaylistSong {
        (self.id.clone(), self.url.clone())
    }

    fn from_json(song: &Value) -> Option<Self> {
        Some(Self {
            id: song["id"].as_str().map(str::to_owned),
            url: song_key(song["url"].as_str()?),
            title: song["title"].as_str().map(str::to_owned),
            added_by: song["addedBy"]
                .as_str()
                .map(str::trim)
                .filter(|name| !name.is_empty())
                .map(str::to_owned),
        })
    }
}

/// HTTP 全量歌单和 WS 通知共同提供的播放状态。
pub(super) struct PlaylistSummary {
    pub hash: String,
    singing: Option<SongEntry>,
    next: Option<SongEntry>,
    queued_count: usize,
    sung_count: usize,
}

impl PlaylistSummary {
    pub fn from_update(hash: &str, summary: &Value) -> Option<Self> {
        // null 明确表示没有这首歌。字段缺失或歌曲不完整时，不能据此清空播放状态。
        fn song(value: &Value) -> Option<Option<SongEntry>> {
            if value.is_null() {
                return Some(None);
            }
            let entry = SongEntry::from_json(value)?;
            if entry.id.as_deref()?.is_empty() || entry.url.is_empty() {
                return None;
            }
            Some(Some(entry))
        }

        let singing = song(summary.get("singing")?)?;
        let next = song(summary.get("next")?)?;
        let queued_count = usize::try_from(summary["queuedCount"].as_u64()?).ok()?;
        let sung_count = usize::try_from(summary["sungCount"].as_u64()?).ok()?;
        if hash.is_empty() || next.is_some() != (queued_count > 0) {
            return None;
        }
        Some(Self {
            hash: hash.to_owned(),
            singing,
            next,
            queued_count,
            sung_count,
        })
    }
}

/// 把房间歌曲链接转成播放和比较用的地址。
fn song_key(url: &str) -> String {
    if let Ok((bvid, page)) = crate::sources::bilibili::parse_bilibili_video(url) {
        return format!("{bvid}-page{page}");
    }

    // 提取 bilibili://video/ 后面的部分
    if let Some(start) = url.find("bilibili://video/") {
        let after_prefix = &url[start + "bilibili://video/".len()..];
        after_prefix.to_string().replace("?", "-").replace("=", "") // 保持原有 bilibili 逻辑
    } else if url.starts_with("http") {
        // 如果是直接链接，不做任何替换，保持完整参数
        url.to_string()
    } else {
        url.to_string().replace("?", "-").replace("=", "")
    }
}

#[derive(Clone)]
pub struct PlaylistManager {
    pub(super) url: String,
    pub(super) room_id: String,
    pub(super) client: Client,
    pub(super) hash: Arc<Mutex<Option<String>>>,
    /// 房间歌单的当前歌曲；设备正在播放的歌记录在 progress_gate。
    pub(super) room_song: Arc<Mutex<Option<SongEntry>>>,
    /// 房间待唱队首和当时的歌单 hash，供乐观切歌使用；取走后等下次同步再写入。
    pub(super) next_song: Arc<std::sync::Mutex<Option<(SongEntry, String)>>>,
    /// 乐观切歌请求的状态。
    pub(crate) switch_state: Arc<std::sync::Mutex<SwitchState>>,
    /// 多条 UPDATE 合并成一次唤醒时，只处理最后一条携带的摘要。
    pub(super) pending_summary: Arc<Mutex<Option<PlaylistSummary>>>,
    /// 唤醒后台歌单同步。
    pub(crate) sync_wakeup: Arc<Notify>,
    pub(super) queued_count: Arc<Mutex<usize>>,
    pub(super) sung_count: Arc<Mutex<usize>>,
    pub(super) sync_error: Arc<Mutex<super::sync::SyncError>>,
    /// 正在排队等同步锁的手动刷新。所有管理器副本共用这个计数。
    pub(super) manual_waiters: watch::Sender<usize>,
    pub(super) last_handled_song: Arc<Mutex<Option<PlaylistSong>>>,
    pub(crate) progress_gate: Arc<Mutex<ProgressGate>>,
}

impl PlaylistManager {
    /// 创建指定房间的歌单管理器。
    pub fn new(url: &str, room_id: String) -> Self {
        let client = super::bypass_loopback_proxy(Client::builder(), url)
            .user_agent(super::user_agent())
            .tls_backend_rustls()
            // HTTP/2 超时可能只取消当前流，重试时仍会复用失效的连接。
            .http1_only()
            .connect_timeout(PLAYLIST_CONNECT_TIMEOUT)
            .timeout(PLAYLIST_TIMEOUT)
            .pool_idle_timeout(PLAYLIST_POOL_IDLE_TIMEOUT)
            .build()
            .expect("构建 HTTP 客户端失败");
        Self {
            url: url.to_string(),
            room_id,
            client,
            hash: Arc::new(Mutex::new(None)),
            room_song: Arc::new(Mutex::new(None)),
            next_song: Arc::new(std::sync::Mutex::new(None)),
            switch_state: Arc::new(std::sync::Mutex::new(SwitchState::Idle)),
            pending_summary: Arc::default(),
            sync_wakeup: Arc::new(Notify::new()),
            queued_count: Arc::new(Mutex::new(0)),
            sung_count: Arc::new(Mutex::new(0)),
            sync_error: Arc::default(),
            manual_waiters: watch::channel(0).0,
            last_handled_song: Arc::new(Mutex::new(None)),
            progress_gate: Arc::new(Mutex::new(ProgressGate::default())),
        }
    }

    /// 读取歌单或切歌响应。收到响应头后，读取响应体仍可能超时。
    pub(super) async fn read_response_json(
        resp: reqwest::Response,
    ) -> Result<serde_json::Value, String> {
        resp.json().await.map_err(|e| {
            if e.is_timeout() {
                format!("读取响应超时: {e}")
            } else {
                format!("解析JSON失败: {e}")
            }
        })
    }

    /// HTTP 只负责取得歌单，等待响应时可由 WS 摘要接替，不会写入一半的状态。
    pub(super) async fn fetch_playlist(&self) -> Result<Option<PlaylistSummary>, String> {
        let last_hash = self
            .hash
            .lock()
            .await
            .clone()
            .unwrap_or_else(|| "EMPTY_LIST_HASH".into());

        let url = format!(
            "{}/api/songListInfo?roomId={}&lastHash={}",
            self.url, self.room_id, last_hash
        );

        trace!("正在获取播放列表: {}", url);

        let resp = self.client.get(&url).send().await.map_err(|e| {
            if e.is_timeout() {
                format!("请求点歌台超时：{e}")
            } else if e.is_connect() {
                format!("连接点歌台失败：{e}")
            } else {
                format!("发送请求失败：{e}")
            }
        })?;
        if !resp.status().is_success() {
            return Err(format!("请求失败，状态码: {}", resp.status()));
        }

        let resp_json = Self::read_response_json(resp).await?;
        let changed: bool = resp_json["changed"].as_bool().unwrap_or(false);

        if !changed {
            trace!("播放列表未改变，跳过更新");
            return Ok(None);
        }

        let list = &resp_json["list"];
        Ok(Some(PlaylistSummary {
            hash: resp_json["hash"]
                .as_str()
                .unwrap_or("EMPTY_LIST_HASH")
                .to_owned(),
            singing: SongEntry::from_json(&list["singing"]),
            next: list["queued"]
                .as_array()
                .and_then(|songs| songs.first())
                .and_then(SongEntry::from_json)
                .filter(|song| song.id.is_some()),
            queued_count: list["queued"].as_array().map_or(0, Vec::len),
            sung_count: list["sung"].as_array().map_or(0, Vec::len),
        }))
    }

    /// 在同步锁内一次更新房间、设备进度和乐观切歌所用的队首。
    pub(super) async fn apply_playlist(
        &self,
        update: Option<PlaylistSummary>,
    ) -> Option<PlaylistSong> {
        let Some(PlaylistSummary {
            hash,
            singing: room,
            next,
            queued_count,
            sung_count,
        }) = update
        else {
            return self.room_song.lock().await.as_ref().map(SongEntry::key);
        };
        info!("新的hash: {hash}");
        let song = room.as_ref().map(SongEntry::key);
        let mut gate = self.progress_gate.lock().await;
        let mut room_song = self.room_song.lock().await;
        if room_song.as_ref().map(SongEntry::key) != song {
            // 房间换歌时设备随之换歌；设备已在放这首（乐观切歌）时不受影响。
            // 与发布新 hash 在同一把锁内屏蔽旧进度，所有同步路径（包括心跳）都经过这里。
            gate.switch_to(room.as_ref());
        } else if let Some(room) = room.as_ref().filter(|_| gate.song() == song) {
            gate.set_details(room.title.clone(), room.added_by.clone());
        }
        *room_song = room;
        *self.next_song.lock().unwrap_or_else(|e| e.into_inner()) =
            next.map(|next| (next, hash.clone()));
        *self.hash.lock().await = Some(hash);
        *self.queued_count.lock().await = queued_count;
        *self.sung_count.lock().await = sung_count;

        song
    }

    /// 取走待唱队首和记下它时的 hash；用这个 hash 切歌，房间切上的就是这首。
    pub(crate) fn take_next_song(&self) -> Option<(SongEntry, String)> {
        self.next_song
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take()
    }

    /// 读取重试耗尽或定时同步连续失败后的错误，同步成功后清除。
    pub async fn get_sync_error(&self) -> Option<String> {
        self.sync_error.lock().await.message.clone()
    }

    /// 读取设备当前歌曲的地址。
    pub async fn get_song_playing(&self) -> Option<String> {
        self.progress_gate.lock().await.song().map(|(_, url)| url)
    }

    /// 读取设备当前歌曲的 ID。
    pub async fn get_song_id(&self) -> Option<String> {
        self.progress_gate
            .lock()
            .await
            .song()
            .and_then(|(id, _)| id)
    }

    /// 读取设备当前歌曲的标题。
    pub async fn get_song_title(&self) -> Option<String> {
        self.progress_gate.lock().await.title()
    }

    /// 读取设备当前歌曲的点歌人。
    pub async fn get_song_added_by(&self) -> Option<String> {
        self.progress_gate.lock().await.added_by()
    }

    /// 读取最近同步的待播歌曲数量。
    pub async fn get_queued_count(&self) -> usize {
        *self.queued_count.lock().await
    }

    /// 读取最近同步的已播歌曲数量。
    pub async fn get_sung_count(&self) -> usize {
        *self.sung_count.lock().await
    }
}

#[cfg(test)]
#[path = "tests/manager.rs"]
mod tests;
