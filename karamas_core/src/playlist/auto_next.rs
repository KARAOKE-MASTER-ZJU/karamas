use crate::playlist::{PlaylistManager, SwitchSongError};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::{sync::Notify, task::JoinHandle};

const END_MARGIN_SECS: i32 = 2;

/// Device play success rearms the trigger; playlist/hash updates do not.
#[derive(Default)]
pub(crate) struct AutoNextSong {
    fired: bool,
    retry_task: Option<JoinHandle<()>>,
    /// 乐观切歌请求；设备先起播下一首时不取消。
    switch_task: Option<JoinHandle<()>>,
}

/// 乐观切歌请求的状态，由歌单同步读取。
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum SwitchState {
    Idle,
    /// 请求进行中；`renext` 表示未确认时还能用最新歌单再请求一次。
    Requesting {
        renext: bool,
    },
    /// 请求被拒，或旧版点歌台只回了 duplicated。
    Unconfirmed {
        renext: bool,
    },
}

impl AutoNextSong {
    /// 重置自动切歌状态，并取消旧请求。
    pub(crate) fn reset_for_playback(&mut self) {
        self.fired = false;
        self.cancel_pending_request();
    }

    /// 可信的播放器结束事件也适用于不足六秒的曲目。
    pub(crate) fn observe_finished(&mut self) -> bool {
        if self.fired {
            return false;
        }
        self.fired = true;
        true
    }

    /// 取消尚未结束的自动切歌请求。
    pub(crate) fn cancel_pending_request(&mut self) {
        if let Some(task) = self.retry_task.take() {
            task.abort();
        }
    }

    /// 取消乐观切歌请求。
    pub(crate) fn cancel_switch(&mut self) {
        if let Some(task) = self.switch_task.take() {
            task.abort();
        }
    }

    /// 会话结束时取消全部切歌请求。
    pub(crate) fn cancel_all_requests(&mut self) {
        self.cancel_pending_request();
        self.cancel_switch();
    }

    /// 启动乐观切歌请求，结果写入 `state` 后唤醒歌单同步。
    pub(crate) fn start_switch(
        &mut self,
        request: reqwest::RequestBuilder,
        state: Arc<Mutex<SwitchState>>,
        wakeup: Arc<Notify>,
        runtime: &tokio::runtime::Handle,
    ) {
        self.cancel_switch();
        self.switch_task = Some(runtime.spawn(confirm_switch(request, state, wakeup)));
    }

    /// 检查播放进度，判断是否首次达到自动切歌条件。
    pub(crate) fn observe(&mut self, current: i32, total: i32) -> bool {
        if current > 5
            && total > 0
            && total.saturating_sub(current) <= END_MARGIN_SECS
            && !self.fired
        {
            self.fired = true;
            return true;
        }
        false
    }

    /// 在指定运行时启动自动切歌请求。
    pub(crate) fn start_request(
        &mut self,
        manager: PlaylistManager,
        hash: String,
        runtime: &tokio::runtime::Handle,
    ) {
        // Keep only the HTTP request, not the manager owning this trigger.
        let request = manager.switch_request(true, &hash);
        self.retry_task = Some(runtime.spawn(retry_next_song(request)));
    }
}

impl Drop for AutoNextSong {
    /// 销毁自动切歌状态时取消后台请求。
    fn drop(&mut self) {
        self.cancel_all_requests();
    }
}

/// 用同一请求重试乐观切歌，记录是否确认。
async fn confirm_switch(
    request: reqwest::RequestBuilder,
    state: Arc<Mutex<SwitchState>>,
    wakeup: Arc<Notify>,
) {
    let confirmed = loop {
        let retry = request
            .try_clone()
            .expect("JSON switch request is cloneable");
        match PlaylistManager::send_switch_request(retry).await {
            Ok(()) => break true,
            Err(SwitchSongError::Rejected(error)) => {
                log::info!("乐观切歌未确认，等待歌单同步核对: {}", error);
                break false;
            }
            Err(SwitchSongError::Retryable(error)) => {
                log::warn!("乐观切歌请求暂时失败，1 秒后重试: {}", error);
                tokio::time::sleep(Duration::from_secs(1)).await;
            }
        }
    };
    let mut state = state.lock().unwrap_or_else(|e| e.into_inner());
    if let SwitchState::Requesting { renext } = *state {
        *state = if confirmed {
            SwitchState::Idle
        } else {
            SwitchState::Unconfirmed { renext }
        };
    }
    drop(state);
    if !confirmed {
        wakeup.notify_one();
    }
}

/// 使用同一请求重试切歌，直到成功或被拒绝。
async fn retry_next_song(request: reqwest::RequestBuilder) {
    loop {
        let retry = request
            .try_clone()
            .expect("JSON switch request is cloneable");
        match PlaylistManager::send_switch_request(retry).await {
            Ok(()) => return,
            Err(SwitchSongError::Rejected(error)) => {
                // A lost success response may be followed by REJECT on retry.
                // Leave playlist synchronization to the existing WS/polling loop.
                log::info!("自动切歌请求已结束，等待歌单同步: {}", error);
                return;
            }
            Err(SwitchSongError::Retryable(error)) => {
                log::warn!("自动切歌暂时失败，1 秒后使用原 hash 重试: {}", error);
                tokio::time::sleep(Duration::from_secs(1)).await;
            }
        }
    }
}

#[cfg(test)]
#[path = "tests/auto_next.rs"]
mod tests;
