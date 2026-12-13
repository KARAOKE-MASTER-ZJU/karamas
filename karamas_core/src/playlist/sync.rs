use super::{PlaylistManager, auto_next::SwitchState, manager::PlaylistSummary};
use crate::engine::remote::{RemoteControl, RemoteStatus};
use futures_util::{SinkExt, StreamExt};
use log::{debug, error, info, warn};
use serde_json::Value;
use std::sync::Arc;
use std::{env, future::Future, pin::Pin, time::Duration};
use tokio::sync::{mpsc, watch};
use tokio::time::{self, Instant};
use tokio_tungstenite::{
    MaybeTlsStream, WebSocketStream, connect_async,
    tungstenite::{
        Message,
        client::IntoClientRequest,
        http::header::{HeaderValue, USER_AGENT},
    },
};
use url::Url;

const PLAYLIST_RETRIES: usize = 3;
const PLAYLIST_RETRY_INTERVAL: Duration = Duration::from_secs(1);

const OFFLINE_SYNC_INTERVAL: Duration = Duration::from_secs(5);
const PERIODIC_FAILURE_THRESHOLD: u32 = 3;
const WS_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const WS_RECONNECT_DELAY: Duration = Duration::from_secs(3);
const WS_PING_INTERVAL: Duration = Duration::from_secs(20);
const WS_PONG_TIMEOUT: Duration = Duration::from_secs(10);

type RoomSocket = WebSocketStream<MaybeTlsStream<tokio::net::TcpStream>>;

#[derive(Default)]
pub(super) struct SyncError {
    periodic_failures: u32,
    pub(super) message: Option<String>,
}

#[derive(Clone, Copy)]
enum SyncTrigger {
    Manual,
    Direct { report_error: bool },
    Connection,
    Wake,
    Periodic,
}

/// 等待锁的任务被取消时也要撤销登记，避免下次后台同步无故中止。
struct ManualWaiter<'a>(&'a watch::Sender<usize>);

impl<'a> ManualWaiter<'a> {
    fn new(waiters: &'a watch::Sender<usize>) -> Self {
        waiters.send_modify(|count| *count += 1);
        Self(waiters)
    }
}

impl Drop for ManualWaiter<'_> {
    fn drop(&mut self) {
        self.0.send_modify(|count| *count -= 1);
    }
}

/// 后台 HTTP 被摘要或手动刷新接替，也按正常周期安排下一次保活。
enum HttpCycle {
    SummaryOnly,
    Started,
    Interrupted,
}

/// 遥控接入点：注册帧随连接发送，命令读入后交给引擎，状态帧写回连接。
pub struct RemoteSync {
    pub registration: String,
    pub commands: mpsc::UnboundedSender<Value>,
    pub playback: watch::Receiver<Option<(String, String)>>,
    pub enabled: watch::Receiver<bool>,
    pub(crate) control: Arc<RemoteControl>,
}

impl PlaylistManager {
    // 根据环境变量切换同步驱动（WS / POLLING）
    // 环境变量：KTV_SYNC_MODE = "WS" 或 "POLLING"（不区分大小写），默认为 WS
    /// 根据同步模式启动房间歌单同步任务。
    pub fn start_sync<F>(
        &self,
        runtime: &tokio::runtime::Handle,
        f_on_update: F,
        remote: Option<RemoteSync>,
    ) -> tokio::task::JoinHandle<()>
    where
        F: Fn(String) -> Pin<Box<dyn Future<Output = ()> + Send>> + Send + 'static,
    {
        let mode = env::var("KTV_SYNC_MODE").unwrap_or_else(|_| "WS".to_string());
        info!("播放列表同步模式: {}", mode);
        if mode.to_uppercase() != "POLLING" {
            self.start_ws_update(runtime, f_on_update, remote)
        } else {
            if remote
                .as_ref()
                .is_some_and(|remote| *remote.control.enabled.borrow())
            {
                warn!("HTTP 轮询模式不承载遥控协议，网页遥控不可用");
            }
            self.start_periodic_update(runtime, f_on_update)
        }
    }

    /// 手动刷新只请求一次，失败由调用方提示。
    pub(crate) async fn refresh_playlist<F, Fut>(&self, f_on_update: F) -> Result<(), String>
    where
        F: FnOnce(String) -> Fut,
        Fut: Future<Output = ()>,
    {
        self.sync_playlist_from(f_on_update, SyncTrigger::Manual)
            .await
            .map(|_| ())
    }

    /// 同步一次歌单；当前歌曲变化且有 URL 时回调，无 URL 时保持播放。
    pub(crate) async fn sync_playlist<F, Fut>(
        &self,
        f_on_update: F,
        report_error: bool,
    ) -> Result<(), String>
    where
        F: FnOnce(String) -> Fut,
        Fut: Future<Output = ()>,
    {
        self.sync_playlist_from(f_on_update, SyncTrigger::Direct { report_error })
            .await
            .map(|_| ())
    }

    async fn sync_playlist_from<F, Fut>(
        &self,
        f_on_update: F,
        trigger: SyncTrigger,
    ) -> Result<HttpCycle, String>
    where
        F: FnOnce(String) -> Fut,
        Fut: Future<Output = ()>,
    {
        // 手动刷新与后台同步串行，共用同一份已处理歌曲记录。
        let mut last_handled_song = {
            let _waiter = matches!(trigger, SyncTrigger::Manual)
                .then(|| ManualWaiter::new(&self.manual_waiters));
            self.last_handled_song.lock().await
        };
        let (update, cycle) = self.next_update(trigger).await?;
        if matches!(cycle, HttpCycle::Interrupted) {
            return Ok(cycle);
        }
        let song = self.apply_playlist(update).await;
        *self.sync_error.lock().await = SyncError::default();
        if song != *last_handled_song {
            // 房间换了歌，未完成的乐观切歌请求不再需要。
            self.progress_gate.lock().await.auto_next.cancel_switch();
            *self.switch_state.lock().unwrap_or_else(|e| e.into_inner()) = SwitchState::Idle;
            // 设备已在放这首（乐观切歌）时，update_playback 不会重新投屏。
            if let Some((_, url)) = &song {
                f_on_update(url.clone()).await;
            }
            *last_handled_song = song;
            return Ok(cycle);
        }
        // 房间仍是原来的歌，但乐观切歌未确认：设备在放的歌与房间不一致。
        let unconfirmed = {
            let mut state = self.switch_state.lock().unwrap_or_else(|e| e.into_inner());
            match *state {
                SwitchState::Unconfirmed { renext } => {
                    *state = SwitchState::Idle;
                    Some(renext)
                }
                _ => None,
            }
        };
        let Some(renext) = unconfirmed else {
            return Ok(cycle);
        };
        let mut gate = self.progress_gate.lock().await;
        if gate.song() == song {
            return Ok(cycle);
        }
        if renext {
            // 用最新歌单再请求一次下一首，房间切走后按换歌处理。
            info!("乐观切歌未确认，用最新歌单再请求一次下一首");
            *self.switch_state.lock().unwrap_or_else(|e| e.into_inner()) =
                SwitchState::Requesting { renext: false };
            let hash = self.current_hash().await;
            gate.auto_next.start_switch(
                self.switch_request(true, &hash),
                self.switch_state.clone(),
                self.sync_wakeup.clone(),
                &tokio::runtime::Handle::current(),
            );
            return Ok(cycle);
        }
        // 仍未切走：设备回到房间当前的歌。
        warn!("切歌未能生效，重新投屏房间当前歌曲");
        let room = self.room_song.lock().await.clone();
        gate.switch_to(room.as_ref());
        drop(gate);
        if let Some(room) = room {
            f_on_update(room.url).await;
        }
        Ok(cycle)
    }

    /// 排队期间可能已通过 HTTP 同步，或连续更新又回到了当前 hash。
    async fn changed_summary(&self, summary: PlaylistSummary) -> Option<PlaylistSummary> {
        let changed = self.hash.lock().await.as_ref() != Some(&summary.hash);
        changed.then_some(summary)
    }

    async fn next_update(
        &self,
        trigger: SyncTrigger,
    ) -> Result<(Option<PlaylistSummary>, HttpCycle), String> {
        if matches!(trigger, SyncTrigger::Manual) {
            let update = self
                .fetch_playlist()
                .await
                .map_err(|error| format!("拉取歌单失败：{error}"))?;
            return Ok((update, HttpCycle::Started));
        }
        if matches!(trigger, SyncTrigger::Wake)
            && let Some(summary) = self.pending_summary.lock().await.take()
        {
            return Ok((self.changed_summary(summary).await, HttpCycle::SummaryOnly));
        }

        // 只取消后台读取和重试等待。进入状态更新后，手动刷新仍需等本轮完成。
        let mut manual_rx = self.manual_waiters.subscribe();
        let request = self.fetch_with_retry(trigger);
        tokio::pin!(request);
        let mut refresh_again = false;
        loop {
            tokio::select! {
                biased;
                _ = manual_rx.wait_for(|&count| count > 0) => {
                    return Ok((None, HttpCycle::Interrupted));
                }
                // 独立轮询只在自己的定时循环中消费唤醒通知。
                _ = self.sync_wakeup.notified(), if !matches!(trigger, SyncTrigger::Direct { .. }) => {}
                result = &mut request => {
                    if refresh_again {
                        self.sync_wakeup.notify_one();
                    }
                    return Ok((result?, HttpCycle::Started));
                }
            }
            if let Some(summary) = self.pending_summary.lock().await.take() {
                return Ok((self.changed_summary(summary).await, HttpCycle::Started));
            }
            // 没有摘要的通知仍需 HTTP。保留一次刷新，不反复取消在途请求。
            refresh_again = true;
        }
    }

    async fn fetch_with_retry(
        &self,
        trigger: SyncTrigger,
    ) -> Result<Option<PlaylistSummary>, String> {
        let mut retries = 0;
        loop {
            match self.fetch_playlist().await {
                Ok(playlist) => return Ok(playlist),
                // 定时请求留到下个周期再试，避免持锁重试挡住新的 UPDATE。
                Err(error) if matches!(trigger, SyncTrigger::Periodic) => {
                    let mut state = self.sync_error.lock().await;
                    state.periodic_failures = state.periodic_failures.saturating_add(1);
                    if state.periodic_failures >= PERIODIC_FAILURE_THRESHOLD {
                        state.message = Some(format!(
                            "定时同步歌单连续失败 {} 次，请检查网络或稍后重连。详情：{error}",
                            state.periodic_failures
                        ));
                    }
                    return Err(error);
                }
                Err(error) if retries < PLAYLIST_RETRIES => {
                    retries += 1;
                    warn!("拉取歌单失败，1 秒后重试（{retries}/{PLAYLIST_RETRIES}）：{error}");
                    tokio::time::sleep(PLAYLIST_RETRY_INTERVAL).await;
                }
                Err(error) => {
                    let message = format!(
                        "拉取歌单失败，重试 {PLAYLIST_RETRIES} 次后仍未成功，请检查网络或稍后重连。详情：{error}"
                    );
                    if !matches!(
                        trigger,
                        SyncTrigger::Direct {
                            report_error: false
                        }
                    ) {
                        self.sync_error.lock().await.message = Some(message.clone());
                    }
                    return Err(message);
                }
            }
        }
    }

    async fn receive_update(&self, message: &Value) {
        let hash = message["hash"].as_str().unwrap_or("");
        let mut pending = self.pending_summary.lock().await;
        // 上一份摘要可能已经出槽但尚未写回 hash。带摘要的通知只在串行应用时判重。
        let summary = message.get("summary");
        if summary.is_none() && pending.is_none() && self.hash.lock().await.as_deref() == Some(hash)
        {
            return;
        }
        *pending = summary.and_then(|value| {
            let summary = PlaylistSummary::from_update(hash, value);
            if summary.is_none() {
                warn!("WS 歌单摘要无效，改用 HTTP 同步");
            }
            summary
        });
        info!(
            "收到 WS UPDATE，hash={hash}，包含摘要={}",
            pending.is_some()
        );
        self.sync_wakeup.notify_one();
    }

    /// 同一任务同时驱动 WS 和歌单同步。退出房间时，取消这个任务即可停止两者。
    fn start_ws_update<F>(
        &self,
        runtime: &tokio::runtime::Handle,
        f_on_update: F,
        remote: Option<RemoteSync>,
    ) -> tokio::task::JoinHandle<()>
    where
        F: Fn(String) -> Pin<Box<dyn Future<Output = ()> + Send>> + Send + 'static,
    {
        let manager = self.clone();
        runtime.spawn(async move {
            let (online_tx, online_rx) = watch::channel(false);
            tokio::join!(
                manager.playlist_sync_loop(f_on_update, online_rx),
                manager.ws_loop(remote, online_tx),
            );
        })
    }

    /// 进房先拉歌单。HTTP 同步结束后再计时，避免慢请求结束后补跑积压的定时任务。
    async fn playlist_sync_loop<F, Fut>(
        &self,
        mut f_on_update: F,
        mut online: watch::Receiver<bool>,
    ) where
        F: FnMut(String) -> Fut,
        Fut: Future<Output = ()>,
    {
        let online_interval = env::var("KEEP_ALIVE_INTERVAL")
            .ok()
            .and_then(|s| s.parse::<u64>().ok())
            .filter(|&secs| secs > 0)
            .map(Duration::from_secs)
            .unwrap_or(Duration::from_secs(30));
        let mut trigger = SyncTrigger::Connection;
        let mut next_http_at = Instant::now();
        loop {
            let result = self.sync_playlist_from(&mut f_on_update, trigger).await;
            // 频繁的摘要更新不能推迟 HTTP 保活。只有真正发起过 HTTP 才重新计时。
            if !matches!(result, Ok(HttpCycle::SummaryOnly)) {
                let interval = if *online.borrow() {
                    online_interval
                } else {
                    OFFLINE_SYNC_INTERVAL
                };
                next_http_at = Instant::now() + interval;
            }
            if let Err(e) = result {
                warn!("同步歌单失败: {e}");
            }

            // 同步期间连接也可能变化，保留未读的变化供 changed() 立即唤醒。
            trigger = tokio::select! {
                _ = self.sync_wakeup.notified() => SyncTrigger::Wake,
                changed = online.changed() => {
                    if changed.is_err() { return; }
                    SyncTrigger::Connection
                }
                _ = time::sleep_until(next_http_at) => SyncTrigger::Periodic,
            };
        }
    }

    async fn connect_ws(&self) -> Result<RoomSocket, String> {
        let nickname = env::var("KTV_NICKNAME").unwrap_or_default();
        let mut url = Url::parse(&format!(
            "{}/api/ws?roomId={}&nickname={}&features=summary",
            self.url.trim_end_matches('/'),
            self.room_id,
            urlencoding::encode(&nickname)
        ))
        .map_err(|e| e.to_string())?;
        match url.scheme() {
            "https" => url.set_scheme("wss"),
            "http" => url.set_scheme("ws"),
            _ => Ok(()),
        }
        .map_err(|_| "无效的 WebSocket 地址")?;
        info!("WebSocket Connecting: {url}");
        let mut request = url
            .as_str()
            .into_client_request()
            .map_err(|e| e.to_string())?;
        request
            .headers_mut()
            .insert(USER_AGENT, HeaderValue::from_static(super::user_agent()));
        let (socket, _) = time::timeout(WS_CONNECT_TIMEOUT, connect_async(request))
            .await
            .map_err(|_| "WebSocket 建连超时")?
            .map_err(|e| e.to_string())?;
        Ok(socket)
    }

    async fn ws_loop(&self, mut remote: Option<RemoteSync>, online: watch::Sender<bool>) {
        loop {
            match self.connect_ws().await {
                Ok(socket) => {
                    info!("WebSocket connected for room {}", self.room_id);
                    online.send_replace(true);
                    self.ws_session(socket, remote.as_mut()).await;
                    if let Some(remote) = &remote {
                        remote
                            .control
                            .status
                            .send_replace(RemoteStatus::Disconnected);
                    }
                    online.send_replace(false);
                }
                Err(error) => error!("连接 WebSocket 失败: {error}"),
            }
            time::sleep(WS_RECONNECT_DELAY).await;
            debug!("重连 WS...");
        }
    }

    async fn ws_session(&self, mut socket: RoomSocket, remote: Option<&mut RemoteSync>) {
        // 跨连接保留遥控通道，每次建连重新注册。
        let (mut connection, command_tx, mut playback_rx, mut enabled_rx) = match remote {
            Some(remote) => (
                Some(RemoteConnection::new(
                    remote.registration.clone(),
                    remote.control.clone(),
                )),
                Some(&remote.commands),
                Some(&mut remote.playback),
                Some(&mut remote.enabled),
            ),
            None => (None, None, None, None),
        };
        let mut outgoing = connection.as_mut().and_then(|connection| {
            connection
                .control
                .status
                .send_replace(RemoteStatus::Disabled);
            connection.update().map(|frame| Message::Text(frame.into()))
        });
        let mut heartbeat = time::interval_at(Instant::now() + WS_PING_INTERVAL, WS_PING_INTERVAL);
        heartbeat.set_missed_tick_behavior(time::MissedTickBehavior::Delay);
        let mut pong_deadline = None;

        loop {
            if let Some(frame) = outgoing.take() {
                // 写入也可能卡住，不能让遥控上报或 Ping 写入拖过已在等待的心跳期限。
                let deadline = pong_deadline.unwrap_or_else(|| Instant::now() + WS_PONG_TIMEOUT);
                match time::timeout_at(deadline, socket.send(frame)).await {
                    Ok(Ok(())) => {}
                    Ok(Err(e)) => {
                        warn!("WS 发送失败: {e}");
                        break;
                    }
                    Err(_) => {
                        warn!("WS 发送超时，准备重连");
                        break;
                    }
                }
            }
            tokio::select! {
                _ = pong_timeout(pong_deadline) => {
                    warn!("WS 心跳超时，准备重连");
                    break;
                }
                _ = heartbeat.tick(), if pong_deadline.is_none() => {
                    pong_deadline = Some(Instant::now() + WS_PONG_TIMEOUT);
                    outgoing = Some(Message::Ping(Default::default()));
                }
                changed = remote_enabled_changed(enabled_rx.as_deref_mut()) => {
                    if !changed { break; }
                    if let Some(frame) = connection.as_mut().and_then(RemoteConnection::update) {
                        outgoing = Some(Message::Text(frame.into()));
                    }
                }
                frame = next_remote_frame(playback_rx.as_deref_mut()) => {
                    if let Some((session_id, frame)) = frame
                        && connection.as_ref().is_some_and(|c| c.control.accepts_session(&session_id))
                    {
                        outgoing = Some(Message::Text(frame.into()));
                    }
                }
                msg = socket.next() => {
                    let msg = match msg {
                        Some(Ok(m)) => m,
                        Some(Err(e)) => { error!("WS 读取错误: {e}"); break; },
                        None => { info!("WS 连接关闭"); break; }
                    };
                    // Pong、歌单通知和遥控消息都能证明服务端仍在响应。
                    pong_deadline = None;
                    match msg {
                        Message::Text(text) => {
                            let v = match serde_json::from_str::<Value>(&text) {
                                Ok(v) => v,
                                Err(e) => { error!("解析 JSON 失败: {e}"); continue; },
                            };
                            let kind = v["type"].as_str().unwrap_or("");
                            if kind == "UPDATE" {
                                self.receive_update(&v).await;
                            } else if let Some(connection) = &mut connection {
                                if let Some(frame) = connection.receive(&v) {
                                    outgoing = Some(Message::Text(frame.into()));
                                }
                                if kind == "remote:command"
                                    && let Some(commands) = command_tx
                                    && v["sessionId"].as_str().is_some_and(|id| connection.control.accepts_session(id))
                                {
                                    let _ = commands.send(v);
                                }
                            }
                        }
                        Message::Ping(p) => outgoing = Some(Message::Pong(p)),
                        Message::Close(_) => { info!("服务器关闭连接"); break; }
                        _ => {}
                    }
                }
            }
        }
    }

    /// 启动定时轮询歌单的后台任务。
    pub fn start_periodic_update<F>(
        &self,
        runtime: &tokio::runtime::Handle,
        mut f_on_update: F,
    ) -> tokio::task::JoinHandle<()>
    where
        F: Fn(String) -> Pin<Box<dyn Future<Output = ()> + Send>> + Send + 'static,
    {
        let self_clone = self.clone();
        runtime.spawn(async move {
            let mut interval = tokio::time::interval(std::time::Duration::from_millis(300));
            loop {
                tokio::select! {
                    _ = interval.tick() => {}
                    _ = self_clone.sync_wakeup.notified() => {}
                }
                if let Err(e) = self_clone.sync_playlist(&mut f_on_update, true).await {
                    error!("定时更新播放列表失败: {}", e);
                }
            }
        })
    }
}

async fn pong_timeout(deadline: Option<Instant>) {
    match deadline {
        Some(deadline) => time::sleep_until(deadline).await,
        None => std::future::pending().await,
    }
}

/// 等待遥控变化；没有接入遥控时不参与 select。
async fn remote_enabled_changed(rx: Option<&mut watch::Receiver<bool>>) -> bool {
    match rx {
        Some(rx) => rx.changed().await.is_ok(),
        None => std::future::pending().await,
    }
}

async fn next_remote_frame(
    rx: Option<&mut watch::Receiver<Option<(String, String)>>>,
) -> Option<(String, String)> {
    match rx {
        Some(rx) => {
            if rx.changed().await.is_err() {
                return std::future::pending().await;
            }
            rx.borrow_and_update().clone()
        }
        None => std::future::pending().await,
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum RemotePhase {
    Disabled,
    Registering,
    Registered,
    Unregistering,
}

struct RemoteConnection {
    registration: String,
    control: Arc<RemoteControl>,
    phase: RemotePhase,
}

impl RemoteConnection {
    fn new(registration: String, control: Arc<RemoteControl>) -> Self {
        Self {
            registration,
            control,
            phase: RemotePhase::Disabled,
        }
    }

    fn update(&mut self) -> Option<String> {
        let enabled = *self.control.enabled.borrow();
        if enabled && self.phase == RemotePhase::Disabled {
            self.phase = RemotePhase::Registering;
            self.control.status.send_replace(RemoteStatus::Pending);
            Some(self.registration.clone())
        } else if !enabled
            && matches!(
                self.phase,
                RemotePhase::Registering | RemotePhase::Registered
            )
        {
            self.phase = RemotePhase::Unregistering;
            self.control.status.send_replace(RemoteStatus::Pending);
            Some(serde_json::json!({ "v": 1, "type": "remote:unregister" }).to_string())
        } else {
            if !enabled && self.phase == RemotePhase::Disabled {
                self.control.status.send_replace(RemoteStatus::Disabled);
            }
            None
        }
    }

    fn receive(&mut self, message: &Value) -> Option<String> {
        match message["type"].as_str() {
            Some("remote:registered") if self.phase == RemotePhase::Registering => {
                if let Some(session_id) = message["sessionId"].as_str().filter(|id| !id.is_empty())
                {
                    self.phase = RemotePhase::Registered;
                    if *self.control.enabled.borrow() {
                        self.control
                            .status
                            .send_replace(RemoteStatus::Registered(session_id.to_owned()));
                    }
                }
                self.update()
            }
            Some("remote:unregistered") if self.phase == RemotePhase::Unregistering => {
                self.phase = RemotePhase::Disabled;
                self.control.status.send_replace(RemoteStatus::Disabled);
                self.update()
            }
            Some("remote:error") => {
                let message = message["msg"].as_str().unwrap_or("网页遥控请求失败");
                warn!("网页遥控请求失败: {}", message);
                self.control
                    .status
                    .send_replace(RemoteStatus::Failed(message.to_owned()));
                None
            }
            _ => None,
        }
    }
}

#[cfg(test)]
#[path = "tests/sync.rs"]
mod tests;
