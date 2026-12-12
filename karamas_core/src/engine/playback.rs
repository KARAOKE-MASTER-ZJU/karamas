use super::state::{ENGINE_STATE, EngineContext};
use crate::{CoreError, cast, playlist::progress_gate};
use log::{info, trace, warn};
use std::{
    sync::{Arc, atomic::Ordering},
    time::Duration,
};
use tokio::sync::Mutex;

impl EngineContext {
    /// 立即同步当前房间歌单，沿用后台同步的切歌规则。
    pub async fn refresh_playlist(self: &Arc<Self>) -> Result<(), CoreError> {
        let ctx = self.clone();
        self.spawn_task(async move {
            // 手动刷新由调用方显示错误，避免同时触发后台提示。
            ctx.playlist_manager
                .sync_playlist(|url| update_playback(&ctx, url), false)
                .await
        })?
        .await
        .map_err(|_| "歌单刷新已取消")??;
        Ok(())
    }
}

/// 读取会话任务最近取得的有效进度。
pub async fn get_current_progress() -> (i32, i32) {
    let ctx = {
        let guard = ENGINE_STATE.read().ok();
        guard.and_then(|g| g.as_ref().cloned())
    };
    let Some(ctx) = ctx else { return (-1, -1) };

    ctx.current_progress().await
}

/// 当前歌曲有 URL 时开始播放；无 URL 时保持已有播放。
pub(super) async fn update_playback(ctx: &EngineContext, video_url: String) {
    let _playback = ctx.playback_lock.lock().await;
    let gate = &ctx.playlist_manager.progress_gate;
    let token = {
        let gate = gate.lock().await;
        // 乐观切歌时设备已先放上这首，房间确认后不再重新投屏。
        if gate.is_confirmed(&video_url) {
            return;
        }
        gate.play_token(&video_url)
    };
    let Some(token) = token else {
        return;
    };
    info!("通知设备准备拉取路径: {}", video_url);
    // 先准备完整时长，再通知设备播放，避免临时时长影响自动切歌。
    prepare_duration(&video_url, &ctx.duration_cache).await;
    if play_and_confirm(&*ctx.caster, &video_url, token, gate).await {
        ctx.is_playing.store(true, Ordering::SeqCst);
    }
    // 新曲起播（含自动切歌）立即上报，不必等心跳。
    super::remote::wake();
}

pub(super) async fn sample_progress(ctx: &Arc<EngineContext>) -> (i32, i32) {
    let Ok(control) = ctx.progress_control.try_lock() else {
        return (-1, -1);
    };
    let control_revision = *control;
    let Ok(playback) = ctx.playback_lock.try_lock() else {
        return (-1, -1);
    };
    let gate = ctx.playlist_manager.progress_gate.lock().await;
    if ctx.stopped.load(Ordering::SeqCst) {
        return (-1, -1);
    }
    if gate.song().is_none() {
        return (-1, -1);
    }
    let revision = gate.revision();
    let hash = ctx.playlist_manager.current_hash().await;
    let playing = gate.song().map(|(_, url)| url);
    let live = ctx.caster.is_live();
    let cached_total = match playing.as_ref() {
        Some(song) => *ctx.duration_cache.lock().await.get(song).unwrap_or(&0),
        None => 0,
    };
    drop(gate);
    drop(playback);
    drop(control);

    let snapshot = ctx.caster.playback_snapshot();
    let progress = match snapshot {
        Some(state) => Ok(state.progress),
        None => ctx.caster.get_progress().await,
    };
    let (current, total) = match progress {
        Ok(p) => {
            trace!(
                "progress: curr={} device_total={} cached_total={} playing={:?}",
                p.current_secs, p.total_secs, cached_total, playing
            );
            // 接收端可能把直播回看窗口报成总时长，不能据此展示结束位置或自动切歌。
            let total = if live {
                0
            } else if snapshot.is_some()
                && ctx.caster.kind() != cast::CasterKind::Dlna
                && p.total_secs > 0
            {
                p.total_secs
            } else if cached_total > 0 {
                cached_total.saturating_add(
                    ctx.caster
                        .audio_delay_ms()
                        .map_or(0, |ms| ms.unsigned_abs().div_ceil(1000)),
                )
            } else {
                p.total_secs
            } as i32;
            (p.current_secs as i32, total)
        }
        Err(_) => (-1, -1),
    };
    let Ok(control) = ctx.progress_control.try_lock() else {
        return (-1, -1);
    };
    if *control != control_revision {
        return (-1, -1);
    }
    let Ok(_playback) = ctx.playback_lock.try_lock() else {
        return (-1, -1);
    };
    let mut gate = ctx.playlist_manager.progress_gate.lock().await;
    if ctx.stopped.load(Ordering::SeqCst) {
        return (-1, -1);
    }
    let (current, total) = gate.filter(revision, current, total);
    // Validate the sample and consume once under the same lock as song updates
    // and play confirmations. An old poll cannot trigger after a new playback.
    // 交互结束后再判断末尾，保留正常播放时提前切歌的时间余量。
    let should_advance = if live || !ctx.caster.can_auto_advance() {
        false
    } else if snapshot.is_some_and(|state| state.ended == Some(true)) {
        current >= 0 && total > 0 && gate.auto_next.observe_finished()
    } else if snapshot.is_some_and(|state| !state.is_playing) {
        false
    } else {
        gate.auto_next.observe(current, total)
    };
    if should_advance {
        info!("歌曲即将结束，启动一次自动切歌任务");
        ctx.caster.freeze_progress();
        let manager = &ctx.playlist_manager;
        match manager.take_next_song() {
            // 已知下一首：用记下它时的 hash 请求，房间切上的就是这首；
            // 设备不等房间确认，先换到这首起播。
            Some((next, next_hash)) => {
                *manager
                    .switch_state
                    .lock()
                    .unwrap_or_else(|e| e.into_inner()) =
                    crate::playlist::auto_next::SwitchState::Requesting { renext: true };
                gate.auto_next.start_switch(
                    manager.switch_request(true, &next_hash),
                    manager.switch_state.clone(),
                    manager.sync_wakeup.clone(),
                    &ctx.rt,
                );
                gate.switch_to(Some(&next));
                let session = ctx.clone();
                let _ = ctx.spawn_task(async move {
                    update_playback(&session, next.url).await;
                });
            }
            None => gate.auto_next.start_request(manager.clone(), hash, &ctx.rt),
        }
    }
    (current, total)
}

/// 1 = confirmed, 0 = no current song, -1 = failed/timed out/superseded, -2 = busy.
pub async fn recast_current_song(ctx: &EngineContext) -> i32 {
    let result = recast_with_caster(
        &*ctx.caster,
        &ctx.playlist_manager.progress_gate,
        &ctx.duration_cache,
        &ctx.playback_lock,
    )
    .await;
    if result == 1 {
        ctx.is_playing.store(true, Ordering::SeqCst);
    }
    result
}

async fn recast_with_caster(
    caster: &dyn cast::Caster,
    gate: &Mutex<progress_gate::ProgressGate>,
    cache: &Mutex<std::collections::HashMap<String, u32>>,
    playback_lock: &Mutex<()>,
) -> i32 {
    let Ok(_playback) = playback_lock.try_lock() else {
        warn!("无法重新投屏，其他播放操作正在进行");
        return -2;
    };
    let Some((song, token)) = gate.lock().await.begin_recast() else {
        info!("跳过重新投屏，当前没有歌曲");
        return 0;
    };
    info!("开始重新投屏，曲目={song}，播放版本={token}");
    // YouTube extraction (30s) and indexed DASH preparation (60s) precede
    // the device commands. Allow that shared cold-start path to finish.
    match tokio::time::timeout(Duration::from_secs(120), async {
        prepare_duration(&song, cache).await;
        play_and_confirm(caster, &song, token, gate).await
    })
    .await
    {
        Ok(true) => 1,
        Ok(false) => -1,
        Err(_) => {
            warn!("重新投屏超时");
            -1
        }
    }
}

pub(super) async fn prepare_duration(
    song: &str,
    cache: &Mutex<std::collections::HashMap<String, u32>>,
) {
    if let Some((bvid, page)) = extract_bvid(song) {
        if let Ok((_, duration)) = crate::sources::bilibili::get_page_info(&bvid, page).await {
            if duration > 0 {
                cache.lock().await.insert(song.to_owned(), duration);
                info!(target: "DLNA1080", "播放前预填充 BV 视频时长: {},p{} -> {}s", bvid, page+1, duration);
            }
        }
    }
}

pub(super) async fn play_and_confirm(
    caster: &dyn cast::Caster,
    song: &str,
    token: u64,
    gate: &Mutex<progress_gate::ProgressGate>,
) -> bool {
    {
        let state = gate.lock().await;
        if state.revision() != token {
            warn_stale_playback("投屏前播放版本已变化", song, token, &state);
            return false;
        }
    }
    match caster.play_song(&cast::SongRef(song.to_owned())).await {
        Ok(()) => {
            let mut state = gate.lock().await;
            let confirmed = state.play_succeeded(
                token,
                caster.capabilities().hardware_progress,
                std::time::Instant::now(),
            );
            if !confirmed {
                warn_stale_playback("设备已响应，播放确认已失效", song, token, &state);
            }
            confirmed
        }
        Err(error) => {
            if caster.kind() == cast::CasterKind::Local {
                gate.lock().await.play_failed(token);
            }
            warn!("投屏失败：曲目={}，错误={}", song, error);
            false
        }
    }
}

fn warn_stale_playback(reason: &str, song: &str, token: u64, state: &progress_gate::ProgressGate) {
    let current = state.song();
    let current_song = current.as_ref().map_or("无", |(_, url)| url.as_str());
    warn!(
        "{reason}，请求曲目={song}，请求版本={token}，当前版本={}，当前曲目={current_song}",
        state.revision()
    );
}

fn extract_bvid(video_url: &str) -> Option<(String, u32)> {
    if let Some((bv, page)) = video_url.split_once("-page") {
        if bv.starts_with("BV") {
            return Some((bv.to_string(), page.parse::<u32>().unwrap_or_default()));
        }
    }
    None
}

pub async fn get_total_duration() -> u32 {
    let ctx = {
        let guard = ENGINE_STATE.read().ok();
        guard.and_then(|g| g.as_ref().cloned())
    };
    if let Some(ctx) = ctx {
        if let Some(playing) = ctx.playlist_manager.get_song_playing().await {
            if let Some(&d) = ctx.duration_cache.lock().await.get(&playing) {
                return d;
            }
        }
    }
    0
}

#[cfg(test)]
mod tests;
