use super::*;
use crate::cast::progress::LocalProgressTracker;
use crate::cast::{Capabilities, CastError, Caster, Progress, SongRef};
use std::sync::{Arc, atomic::AtomicBool};
use tokio::sync::Notify;

struct TestCaster {
    progress: Arc<LocalProgressTracker>,
    hardware: bool,
    fail: bool,
    started: Notify,
    reply: Notify,
    songs: Mutex<Vec<String>>,
    snapshot: std::sync::Mutex<Option<crate::cast::PlaybackSnapshot>>,
    progress_response: Mutex<Option<Result<Progress, String>>>,
    block_progress: AtomicBool,
    progress_started: Notify,
    progress_reply: Notify,
    refresh_started: Notify,
    refresh_reply: Notify,
    progress_frozen: AtomicBool,
    volumes: Mutex<Vec<u32>>,
    volume_response: Mutex<Result<Option<u32>, String>>,
    fail_volume: AtomicBool,
}

impl TestCaster {
    fn new(hardware: bool, fail: bool) -> Self {
        Self {
            progress: LocalProgressTracker::new(),
            hardware,
            fail,
            started: Notify::new(),
            reply: Notify::new(),
            songs: Mutex::new(Vec::new()),
            snapshot: std::sync::Mutex::new(None),
            progress_response: Mutex::new(None),
            block_progress: AtomicBool::new(false),
            progress_started: Notify::new(),
            progress_reply: Notify::new(),
            refresh_started: Notify::new(),
            refresh_reply: Notify::new(),
            progress_frozen: AtomicBool::new(false),
            volumes: Mutex::new(vec![]),
            volume_response: Mutex::new(Ok(None)),
            fail_volume: AtomicBool::new(false),
        }
    }
}

#[async_trait::async_trait]
impl Caster for TestCaster {
    fn kind(&self) -> cast::CasterKind {
        if self.hardware {
            cast::CasterKind::Dlna
        } else {
            cast::CasterKind::Bilibili
        }
    }

    async fn play_song(&self, song: &SongRef) -> Result<(), CastError> {
        self.songs.lock().await.push(song.0.clone());
        self.started.notify_one();
        self.reply.notified().await;
        if self.fail {
            return Err(CastError::Device("play failed".into()));
        }
        self.progress.start(180).await;
        Ok(())
    }
    async fn get_progress(&self) -> Result<Progress, CastError> {
        let response = self.progress_response.lock().await.clone();
        self.progress_started.notify_one();
        if self.block_progress.swap(false, Ordering::SeqCst) {
            self.progress_reply.notified().await;
        }
        match response {
            Some(response) => response.map_err(CastError::Device),
            None => Ok(self.progress.get_progress().await),
        }
    }
    fn playback_snapshot(&self) -> Option<crate::cast::PlaybackSnapshot> {
        *self.snapshot.lock().unwrap()
    }
    fn freeze_progress(&self) {
        self.progress_frozen.store(true, Ordering::SeqCst);
    }
    async fn refresh_playback(&self) {
        self.refresh_started.notify_one();
        self.refresh_reply.notified().await;
    }
    async fn resume(&self) -> Result<(), CastError> {
        if let Some(state) = self.snapshot.lock().unwrap().as_mut() {
            state.is_playing = true;
        }
        Ok(())
    }
    async fn pause(&self) -> Result<(), CastError> {
        if let Some(state) = self.snapshot.lock().unwrap().as_mut() {
            state.is_playing = false;
        }
        Ok(())
    }
    async fn stop(&self) -> Result<(), CastError> {
        Ok(())
    }
    async fn seek(&self, _: u32) -> Result<(), CastError> {
        Ok(())
    }
    async fn set_volume(&self, volume: u32) -> Result<(), CastError> {
        if self.fail_volume.load(Ordering::SeqCst) {
            return Err(CastError::Device("volume failed".into()));
        }
        self.volumes.lock().await.push(volume);
        Ok(())
    }
    async fn get_volume(&self) -> Result<Option<u32>, CastError> {
        self.volume_response
            .lock()
            .await
            .clone()
            .map_err(CastError::Device)
    }
    fn capabilities(&self) -> Capabilities {
        Capabilities {
            hardware_progress: self.hardware,
            seek: true,
            absolute_volume: self.hardware,
        }
    }
}

#[tokio::test]
async fn failed_initial_cast_can_retry_the_same_song_without_reconnecting() {
    let mut caster = TestCaster::new(false, true);
    let gate = setup(240).await;
    let token = gate.lock().await.play_token("B").unwrap();
    caster.reply.notify_one();
    assert!(!play_and_confirm(&caster, "B", token, &gate).await);
    caster.fail = false;
    caster.reply.notify_one();
    let result = recast_with_caster(
        &caster,
        &gate,
        &Mutex::new(Default::default()),
        &Mutex::new(()),
    )
    .await;
    assert_eq!(result, 1);
    assert_eq!(*caster.songs.lock().await, ["B", "B"]);
    let mut state = gate.lock().await;
    assert_eq!(state.song(), Some((Some("B".into()), "B".into())));
    let revision = state.revision();
    assert_eq!(state.filter(revision, 0, 180), (0, 180));
    assert!(state.auto_next.observe(180, 180));
}

#[tokio::test]
async fn recast_rejects_duplicates_and_masks_old_end_progress() {
    let caster = TestCaster::new(false, false);
    let gate = setup(240).await;
    let cache = Mutex::new(Default::default());
    let playback = Mutex::new(());
    let (result, ()) = tokio::join!(
        recast_with_caster(&caster, &gate, &cache, &playback),
        async {
            caster.started.notified().await;
            assert_eq!(
                recast_with_caster(&caster, &gate, &cache, &playback).await,
                -2
            );
            let mut state = gate.lock().await;
            let revision = state.revision();
            let (current, total) = state.filter(revision, 298, 300);
            assert_eq!((current, total), (-1, -1));
            assert!(!state.auto_next.observe(current, total));
            drop(state);
            caster.reply.notify_one();
        },
    );
    assert_eq!(result, 1);
    assert_eq!(*caster.songs.lock().await, ["B"]);
}

#[tokio::test]
async fn recast_failure_releases_busy_state_for_another_attempt() {
    let mut caster = TestCaster::new(true, true);
    let gate = setup(240).await;
    let cache = Mutex::new(Default::default());
    let playback = Mutex::new(());
    caster.reply.notify_one();
    assert_eq!(
        recast_with_caster(&caster, &gate, &cache, &playback).await,
        -1
    );
    caster.fail = false;
    caster.reply.notify_one();
    assert_eq!(
        recast_with_caster(&caster, &gate, &cache, &playback).await,
        1
    );
    let mut state = gate.lock().await;
    let revision = state.revision();
    assert_eq!(state.filter(revision, 298, 180), (0, 180));
    let revision = state.revision();
    assert_eq!(state.filter(revision, 0, 180), (0, 180));
}

#[tokio::test]
async fn missing_current_song_does_not_send_a_play_command() {
    let caster = TestCaster::new(false, false);
    assert_eq!(
        recast_with_caster(
            &caster,
            &Mutex::new(Default::default()),
            &Mutex::new(Default::default()),
            &Mutex::new(()),
        )
        .await,
        0
    );
    assert!(caster.songs.lock().await.is_empty());
}

#[tokio::test(start_paused = true)]
async fn recast_timeout_releases_busy_state_for_another_attempt() {
    let caster = TestCaster::new(false, false);
    let gate = setup(240).await;
    let cache = Mutex::new(Default::default());
    let playback = Mutex::new(());
    assert_eq!(
        recast_with_caster(&caster, &gate, &cache, &playback).await,
        -1
    );
    caster.reply.notify_one();
    assert_eq!(
        recast_with_caster(&caster, &gate, &cache, &playback).await,
        1
    );
}

async fn setup(current: i32) -> Mutex<progress_gate::ProgressGate> {
    let mut gate = progress_gate::ProgressGate::default();
    gate.update_song(Some("A".into()), Some("A".into()));
    let token = gate.revision();
    assert!(gate.play_succeeded(token, false, std::time::Instant::now()));
    let rev = gate.revision();
    assert_eq!(gate.filter(rev, current, 300), (current, 300));
    assert!(gate.auto_next.observe(300, 300));
    gate.update_song(Some("B".into()), Some("B".into()));
    Mutex::new(gate)
}

#[tokio::test]
async fn cloud_success_releases_progress_even_when_switching_at_zero() {
    let caster = TestCaster::new(false, false);
    let gate = setup(0).await;
    let token = gate.lock().await.play_token("B").unwrap();
    tokio::join!(play_and_confirm(&caster, "B", token, &gate), async {
        caster.started.notified().await;
        let mut state = gate.lock().await;
        let rev = state.revision();
        assert_eq!(state.filter(rev, 0, 300), (-1, -1));
        drop(state);
        caster.reply.notify_one();
    });
    let actual = caster.get_progress().await.unwrap();
    assert_eq!(actual.current_secs, 0);
    assert_eq!(actual.total_secs, 180);
    let mut state = gate.lock().await;
    let rev = state.revision();
    assert_eq!(state.filter(rev, 0, 180), (0, 180));
    assert!(state.auto_next.observe(180, 180));
}

#[tokio::test]
async fn failed_play_does_not_start_a_new_clock_or_confirm_playback() {
    let caster = TestCaster::new(false, true);
    caster.progress.start(300).await;
    caster.progress.seek(240).await;
    let gate = setup(240).await;
    let token = gate.lock().await.play_token("B").unwrap();
    caster.reply.notify_one();
    play_and_confirm(&caster, "B", token, &gate).await;
    let actual = caster.get_progress().await.unwrap();
    assert_eq!(actual.total_secs, 300);
    assert!(actual.current_secs >= 240);
    let mut state = gate.lock().await;
    let rev = state.revision();
    assert!(!state.auto_next.observe(300, 300));
    assert_eq!(state.filter(rev, 0, 180), (-1, -1));
}

#[tokio::test]
async fn late_success_cannot_release_a_newer_switch() {
    let caster = TestCaster::new(true, false);
    let gate = setup(2).await;
    let token = gate.lock().await.play_token("B").unwrap();
    tokio::join!(play_and_confirm(&caster, "B", token, &gate), async {
        caster.started.notified().await;
        gate.lock()
            .await
            .update_song(Some("C".into()), Some("C".into()));
        caster.reply.notify_one();
    });
    let mut state = gate.lock().await;
    let rev = state.revision();
    assert!(!state.auto_next.observe(300, 300));
    assert_eq!(state.filter(rev, 0, 180), (-1, -1));
}

#[tokio::test]
async fn reported_pause_drives_display_and_next_toggle_while_other_casters_keep_the_fallback() {
    let caster = Arc::new(TestCaster::new(false, false));
    caster.progress.start(180).await;
    *caster.snapshot.lock().unwrap() = Some(crate::cast::PlaybackSnapshot {
        progress: Progress {
            current_secs: 37,
            total_secs: 212,
        },
        is_playing: false,
        ended: None,
    });
    let ctx = context(caster.clone());
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        gate.update_song(Some("A".into()), Some("A".into()));
        let revision = gate.revision();
        gate.play_succeeded(revision, false, std::time::Instant::now());
    }
    assert_eq!(sample_progress(&ctx).await, (37, 212));
    assert!(!ctx.is_playing(), "回传暂停应覆盖引擎保存的播放状态");
    assert!(
        super::super::controls::toggle_pause(&ctx).await.unwrap(),
        "电视暂停后点击按钮应发送恢复"
    );
    assert!(ctx.is_playing());
    *caster.snapshot.lock().unwrap() = None;
    assert!(ctx.is_playing());
    assert_eq!(sample_progress(&ctx).await, (0, 180));
}

fn context(caster: Arc<dyn Caster>) -> Arc<EngineContext> {
    Arc::new(EngineContext {
        caster,
        playlist_manager: crate::playlist::PlaylistManager::new(
            "http://127.0.0.1:1",
            "test".into(),
        ),
        duration_cache: Arc::new(Mutex::new(Default::default())),
        local_ip: "127.0.0.1".parse().unwrap(),
        server_port: 0,
        is_playing: AtomicBool::new(true),
        volume: std::sync::atomic::AtomicU32::new(0),
        volume_control: Mutex::new(None),
        playback_lock: Arc::new(Mutex::new(())),
        progress_control: Mutex::new(0),
        rt: tokio::runtime::Handle::current(),
        tasks: std::sync::Mutex::new(vec![]),
        stopped: AtomicBool::new(false),
        remote_control: None,
    })
}

// 设备查询迟迟不返回时，独立采样仍须更新显示并触发末尾切歌；暂停时保留切歌机会。
#[tokio::test(start_paused = true)]
async fn pending_device_query_does_not_block_progress_or_auto_next() {
    let caster = Arc::new(TestCaster::new(true, false));
    *caster.snapshot.lock().unwrap() = Some(crate::cast::PlaybackSnapshot {
        progress: Progress {
            current_secs: 178,
            total_secs: 180,
        },
        is_playing: false,
        ended: None,
    });
    let ctx = context(caster.clone());
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        gate.update_song(Some("A".into()), Some("A".into()));
        let token = gate.revision();
        gate.play_succeeded(token, false, std::time::Instant::now());
    }
    super::super::monitor::start_monitor(&ctx).unwrap();
    caster.refresh_started.notified().await;
    tokio::time::timeout(Duration::from_secs(1), async {
        while ctx.current_progress().await != (178, 180) {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("挂起的查询不能阻塞进度显示");
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        assert!(gate.auto_next.observe_finished(), "暂停时不能触发提前切歌");
        gate.auto_next.reset_for_playback();
    }
    {
        let mut snapshot = caster.snapshot.lock().unwrap();
        let state = snapshot.as_mut().unwrap();
        state.is_playing = true;
        state.progress.current_secs = 180;
    }
    tokio::time::advance(Duration::from_secs(1)).await;
    tokio::time::timeout(Duration::from_secs(1), async {
        while ctx.current_progress().await != (180, 180) {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("挂起的查询不能阻塞恢复后的进度采样");
    let mut gate = ctx.playlist_manager.progress_gate.lock().await;
    assert!(
        !gate.auto_next.observe_finished(),
        "查询未返回时仍应按进度切歌"
    );
    assert!(caster.progress_frozen.load(Ordering::SeqCst));
    gate.auto_next.cancel_pending_request();
}

async fn playing_session(current: u32) -> (Arc<TestCaster>, Arc<EngineContext>) {
    let caster = Arc::new(TestCaster::new(false, false));
    *caster.progress_response.lock().await = Some(Ok(Progress {
        current_secs: current,
        total_secs: 180,
    }));
    let ctx = context(caster.clone());
    let mut gate = ctx.playlist_manager.progress_gate.lock().await;
    gate.update_song(Some("A".into()), Some("A".into()));
    let token = gate.revision();
    gate.play_succeeded(token, false, std::time::Instant::now());
    drop(gate);
    (caster, ctx)
}

#[tokio::test]
async fn query_failure_keeps_display_progress_until_the_song_changes() {
    let (caster, ctx) = playing_session(30).await;
    sample_progress(&ctx).await;
    *caster.progress_response.lock().await = Some(Err("查询失败".into()));
    sample_progress(&ctx).await;
    assert_eq!(ctx.playback_state().await.current_secs, Some(30));
    ctx.playlist_manager
        .progress_gate
        .lock()
        .await
        .update_song(Some("B".into()), Some("B".into()));
    assert_eq!(ctx.playback_state().await.current_secs, None);
}

#[tokio::test]
async fn late_query_does_not_undo_a_seek() {
    let (caster, ctx) = playing_session(30).await;
    // 已有有效进度，用于显示定位后的目标位置。
    sample_progress(&ctx).await;
    caster.progress_started.notified().await;
    *caster.progress_response.lock().await = Some(Ok(Progress {
        current_secs: 178,
        total_secs: 180,
    }));
    caster.block_progress.store(true, Ordering::SeqCst);
    tokio::join!(sample_progress(&ctx), async {
        caster.progress_started.notified().await;
        crate::engine::controls::seek(&ctx, 20).await.unwrap();
        caster.progress_reply.notify_one();
    });
    assert_eq!(ctx.playback_state().await.current_secs, Some(20));
}

#[tokio::test]
async fn late_query_does_not_restore_the_previous_songs_progress() {
    let (caster, ctx) = playing_session(30).await;
    caster.block_progress.store(true, Ordering::SeqCst);
    tokio::join!(sample_progress(&ctx), async {
        caster.progress_started.notified().await;
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        gate.update_song(Some("B".into()), Some("B".into()));
        let token = gate.revision();
        gate.play_succeeded(token, false, std::time::Instant::now());
        drop(gate);
        *caster.progress_response.lock().await = Some(Ok(Progress {
            current_secs: 0,
            total_secs: 180,
        }));
        sample_progress(&ctx).await;
        caster.progress_reply.notify_one();
    });
    let state = ctx.playback_state().await;
    assert_eq!(state.song_id.as_deref(), Some("B"));
    assert_eq!(state.current_secs, Some(0));
}

fn local_report(command: &crate::cast::local::LocalCommand) -> crate::cast::local::LocalReport {
    crate::cast::local::LocalReport {
        session_id: command.session_id.clone(),
        command_id: command.command_id,
        current_secs: 180.0,
        total_secs: 180.0,
        live: false,
        paused: true,
        seeking: false,
        muted: false,
        ended: false,
        volume: 75,
        acknowledged: false,
        error: None,
    }
}

// 页面控件等待 seek 确认时持有进度锁，回包必须仍能完成，避免播放器死锁。
#[tokio::test]
async fn local_acknowledgement_does_not_wait_for_progress_control() {
    let (send, mut receive) = tokio::sync::mpsc::unbounded_channel();
    let caster = Arc::new(crate::cast::local::LocalCaster::new(
        12345,
        Arc::new(crate::media::session::MediaSessions::default()),
        Arc::new(move |command| send.send(command).map_err(|e| e.to_string())),
    ));
    let ctx = context(caster);
    let operation = async {
        let (result, ()) = tokio::join!(crate::engine::controls::seek(&ctx, 10), async {
            let command = receive.recv().await.unwrap();
            let mut report = local_report(&command);
            report.acknowledged = true;
            report.current_secs = 10.0;
            assert!(ctx.report_local_playback(report).await.unwrap());
        });
        result.unwrap();
    };
    tokio::time::timeout(Duration::from_secs(1), operation)
        .await
        .expect("操作确认不能等待控制锁");
}

// 拖动未结束或暂停且未播完时，不能消费当前歌曲的自动切歌机会。
#[tokio::test]
async fn native_scrubbing_and_pause_do_not_advance_playlist() {
    let (send, mut receive) = tokio::sync::mpsc::unbounded_channel();
    let caster = Arc::new(crate::cast::local::LocalCaster::new(
        12345,
        Arc::new(crate::media::session::MediaSessions::default()),
        Arc::new(move |command| send.send(command).map_err(|e| e.to_string())),
    ));
    let ctx = context(caster.clone());
    let (result, command) = tokio::join!(caster.resume(), async {
        let command = receive.recv().await.unwrap();
        let mut report = local_report(&command);
        report.acknowledged = true;
        ctx.report_local_playback(report).await.unwrap();
        command
    });
    result.unwrap();
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        gate.update_song(Some("A".into()), Some("A".into()));
        let token = gate.revision();
        gate.play_succeeded(token, false, std::time::Instant::now());
    }
    for (paused, seeking, ended) in [
        (true, false, false),
        (false, true, false),
        (true, true, true),
    ] {
        let mut report = local_report(&command);
        report.paused = paused;
        report.seeking = seeking;
        report.ended = ended;
        ctx.report_local_playback(report).await.unwrap();
        assert_eq!(ctx.is_playing(), !paused, "定位不改变播放状态");
        sample_progress(&ctx).await;
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        assert!(
            gate.auto_next.observe_finished(),
            "原生操作期间不能提前切歌"
        );
        gate.auto_next.reset_for_playback();
    }
    // 恢复播放后仍应按进度触发切歌。
    let mut resumed = local_report(&command);
    resumed.current_secs = 180.0;
    resumed.paused = false;
    ctx.report_local_playback(resumed).await.unwrap();
    assert_eq!(sample_progress(&ctx).await, (180, 180));
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        assert!(!gate.auto_next.observe_finished(), "恢复播放后应按进度切歌");
        gate.auto_next.reset_for_playback();
    }
    // 松开末尾的滑块后解除 seeking，即使处于暂停状态也允许结束切歌。
    let mut finished = local_report(&command);
    finished.ended = true;
    ctx.report_local_playback(finished).await.unwrap();
    assert_eq!(sample_progress(&ctx).await, (180, 180));
    {
        let mut gate = ctx.playlist_manager.progress_gate.lock().await;
        assert!(!gate.auto_next.observe_finished(), "播放完成后应切歌");
        gate.auto_next.reset_for_playback();
    }
    // 旧曲还在播放时新歌已进入队列同步，原生播放事件不能解除新歌的等待状态。
    ctx.playlist_manager
        .progress_gate
        .lock()
        .await
        .update_song(Some("B".into()), Some("A".into()));
    let mut late = local_report(&command);
    late.paused = false;
    ctx.report_local_playback(late).await.unwrap();
    assert_eq!(sample_progress(&ctx).await, (-1, -1));
    let mut ended = local_report(&command);
    ended.paused = false;
    ended.ended = true;
    ctx.report_local_playback(ended).await.unwrap();
    assert_eq!(sample_progress(&ctx).await, (-1, -1));
    let mut gate = ctx.playlist_manager.progress_gate.lock().await;
    assert!(gate.auto_next.observe_finished());
}

#[tokio::test]
async fn volume_commands_and_device_reports_share_the_playback_state() {
    let caster = Arc::new(TestCaster::new(true, false));
    let ctx = context(caster.clone());
    assert_eq!(ctx.playback_state().await.volume, Some(0));

    ctx.set_volume(50).await.unwrap();
    ctx.refresh_volume().await;
    assert_eq!(ctx.playback_state().await.volume, Some(50));
    ctx.change_volume(5, true).await.unwrap();
    ctx.change_volume(5, false).await.unwrap();
    assert_eq!(*caster.volumes.lock().await, vec![50, 55, 50]);
    let (first, second) = tokio::join!(ctx.change_volume(5, true), ctx.change_volume(5, true));
    first.unwrap();
    second.unwrap();
    assert_eq!(ctx.playback_state().await.volume, Some(60));
    ctx.set_volume(50).await.unwrap();

    caster.fail_volume.store(true, Ordering::SeqCst);
    assert!(ctx.set_volume(80).await.is_err());
    assert_eq!(ctx.playback_state().await.volume, Some(50));

    *caster.volume_response.lock().await = Ok(Some(70));
    ctx.refresh_volume().await;
    assert_eq!(ctx.playback_state().await.volume, Some(70));
    *caster.volume_response.lock().await = Err("read failed".into());
    ctx.refresh_volume().await;
    assert_eq!(ctx.playback_state().await.volume, Some(70));
    *caster.volume_response.lock().await = Ok(Some(0));
    ctx.refresh_volume().await;
    assert_eq!(ctx.playback_state().await.volume, Some(0));

    // 设备读回一直是同一个旧值时，不覆盖本地设置的音量。
    caster.fail_volume.store(false, Ordering::SeqCst);
    ctx.set_volume(40).await.unwrap();
    ctx.refresh_volume().await;
    assert_eq!(ctx.playback_state().await.volume, Some(40));
}

// 乐观切歌时设备已先放上下一首，房间确认换到这首后不能再投屏一次。
#[tokio::test]
async fn room_confirming_the_song_already_playing_does_not_recast() {
    let (caster, ctx) = playing_session(30).await;
    tokio::time::timeout(Duration::from_secs(1), update_playback(&ctx, "A".into()))
        .await
        .expect("已确认播放的歌不能等待设备");
    assert!(caster.songs.lock().await.is_empty());
}
