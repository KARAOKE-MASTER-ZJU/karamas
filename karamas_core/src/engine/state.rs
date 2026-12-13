use crate::{cast, error::CoreError, playlist::PlaylistManager};
use std::sync::{
    Arc, RwLock,
    atomic::{AtomicBool, AtomicU32, Ordering},
};
use tokio::sync::Mutex;

pub static ENGINE_STATE: RwLock<Option<Arc<EngineContext>>> = RwLock::new(None);

pub struct EngineContext {
    pub caster: Arc<dyn cast::Caster>,
    pub playlist_manager: PlaylistManager,
    pub duration_cache: Arc<Mutex<std::collections::HashMap<String, u32>>>,
    pub local_ip: std::net::IpAddr,
    pub server_port: u16,
    pub is_playing: AtomicBool,
    pub(super) volume: AtomicU32,
    /// 音量查询与设置串行；内含上次从设备读到的音量。
    pub(super) volume_control: Mutex<Option<u32>>,
    pub(super) playback_lock: Arc<Mutex<()>>,
    /// 只跟踪起播，暂停、进度和音量等控制任务不参与接管。
    pub(super) active_playback: std::sync::Mutex<Option<(u64, tokio::task::AbortHandle)>>,
    /// 控制命令期间跳过采样；计数用于丢弃命令之前发出的查询。
    pub(super) progress_control: Mutex<u64>,
    /// 仅 Bilibili 投屏使用：本地跟踪的弹幕/清晰度状态（设备侧没有读回接口）。
    // pub danmaku_on: AtomicBool,
    // pub quality_qn: AtomicU32,
    /// 调用方需持有运行时，直到引擎停止。
    pub rt: tokio::runtime::Handle,
    pub(super) tasks: std::sync::Mutex<Vec<tokio::task::AbortHandle>>,
    pub(super) stopped: AtomicBool,
    pub(crate) remote_control: Option<Arc<super::remote::RemoteControl>>,
}

impl EngineContext {
    pub fn is_playing(&self) -> bool {
        self.caster
            .playback_snapshot()
            .map(|state| state.is_playing)
            .unwrap_or_else(|| self.is_playing.load(Ordering::SeqCst))
    }

    pub(super) async fn begin_progress_control(
        &self,
    ) -> Result<tokio::sync::MutexGuard<'_, u64>, CoreError> {
        let mut control = self.progress_control.lock().await;
        if self.stopped.load(Ordering::SeqCst) {
            return Err("Engine stopped".into());
        }
        *control += 1;
        Ok(control)
    }

    pub(super) fn spawn_task<F>(
        &self,
        task: F,
    ) -> Result<tokio::task::JoinHandle<F::Output>, CoreError>
    where
        F: std::future::Future + Send + 'static,
        F::Output: Send + 'static,
    {
        let mut tasks = self.tasks.lock().unwrap_or_else(|error| error.into_inner());
        if self.stopped.load(Ordering::SeqCst) {
            return Err("Engine stopped".into());
        }
        tasks.retain(|task| !task.is_finished());
        let task = self.rt.spawn(task);
        tasks.push(task.abort_handle());
        Ok(task)
    }

    /// 调用方持有进度锁，保证选定播放版本和登记起播任务之间不会换歌。
    pub(super) fn start_playback<F>(
        &self,
        token: u64,
        task: F,
    ) -> Option<tokio::task::JoinHandle<F::Output>>
    where
        F: std::future::Future + Send + 'static,
        F::Output: Send + 'static,
    {
        let mut active = self
            .active_playback
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        if self.stopped.load(Ordering::SeqCst) {
            return None;
        }
        if let Some((version, current)) = active.as_ref() {
            // 房间确认乐观切歌时，保留同版本的在途起播或重投。
            if *version == token && !current.is_finished() {
                return None;
            }
            current.abort();
        }
        let handle = self.rt.spawn(task);
        *active = Some((token, handle.abort_handle()));
        Some(handle)
    }

    pub(super) fn stop_tasks(&self) {
        if self.stopped.swap(true, Ordering::SeqCst) {
            return;
        }
        if let Some((_, task)) = self
            .active_playback
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take()
        {
            task.abort();
        }
        self.caster.stop_status_subscription();
        let tasks =
            std::mem::take(&mut *self.tasks.lock().unwrap_or_else(|error| error.into_inner()));
        for task in tasks {
            task.abort();
        }
        let gate = self.playlist_manager.progress_gate.clone();
        if let Ok(mut gate) = gate.try_lock() {
            gate.auto_next.cancel_all_requests();
        } else {
            self.rt.spawn(async move {
                gate.lock().await.auto_next.cancel_all_requests();
            });
        }
    }
}

impl Drop for EngineContext {
    fn drop(&mut self) {
        self.stop_tasks();
    }
}
