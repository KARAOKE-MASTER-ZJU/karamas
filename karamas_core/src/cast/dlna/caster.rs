use crate::sources::DirectMedia;
use async_trait::async_trait;
use std::net::IpAddr;

use crate::cast::dlna::controller::{DlnaController, DlnaDevice};
use crate::cast::dlna::playback::DlnaPlayback;
use crate::cast::{
    Capabilities, CastError, Caster, MediaFormat, MediaMode, PlaybackFormats, PlaybackSnapshot,
    Progress, Quality, SongRef,
};

/// Dlna投屏器
pub struct DlnaCaster {
    controller: DlnaController,
    device: DlnaDevice,
    server_ip: IpAddr,
    server_port: u16,
    current_song: std::sync::Mutex<Option<String>>,
    sessions: Option<std::sync::Arc<crate::media::session::MediaSessions>>,
    media_client: reqwest::Client,
    transport: tokio::sync::Mutex<()>,
    seek_sequence: std::sync::atomic::AtomicU64,
    loaded_generation: std::sync::atomic::AtomicU64,
    live: std::sync::atomic::AtomicBool,
    playback: std::sync::Mutex<DlnaPlayback>,
}

/// Dlna投屏器实现
impl DlnaCaster {
    pub fn new(
        controller: DlnaController,
        device: DlnaDevice,
        server_ip: IpAddr,
        server_port: u16,
    ) -> Self {
        // 初始化dlna投屏器
        Self {
            controller,
            device,
            server_ip,
            server_port,
            current_song: std::sync::Mutex::new(None),
            sessions: None,
            media_client: crate::media::upstream::client().expect("valid media client"),
            transport: tokio::sync::Mutex::new(()),
            seek_sequence: std::sync::atomic::AtomicU64::new(0),
            loaded_generation: std::sync::atomic::AtomicU64::new(0),
            live: std::sync::atomic::AtomicBool::new(false),
            playback: std::sync::Mutex::new(DlnaPlayback::default()),
        }
    }

    /// 设置媒体会话
    pub fn with_sessions(
        mut self,
        sessions: std::sync::Arc<crate::media::session::MediaSessions>,
    ) -> Self {
        self.sessions = Some(sessions);
        self
    }

    /// 重新加载曲目，指定播放位置
    async fn reload_song_at(
        &self,
        song: &str,
        position: u32,
        reason: &str,
    ) -> Result<(), CastError> {
        let sequence = self
            .seek_sequence
            .load(std::sync::atomic::Ordering::Relaxed);
        let mut formats = PlaybackFormats::new(MediaMode::dlna());
        loop {
            let result = self.load_media(song, position, reason, &mut formats).await;
            if result.is_ok() || !formats.retry(song).await {
                return result;
            }
            if sequence
                != self
                    .seek_sequence
                    .load(std::sync::atomic::Ordering::Relaxed)
            {
                return Err(CastError::Device("播放请求已过期".into()));
            }
        }
    }

    async fn load_media(
        &self,
        song: &str,
        mut position: u32,
        reason: &str,
        formats: &mut PlaybackFormats,
    ) -> Result<(), CastError> {
        let started = std::time::Instant::now();
        let preferred = crate::cast::dlna::settings::get_dlna_media_quality();
        let mut quality = preferred.0;
        let mut selected = None;
        let mut mime = None;
        let mode = formats.mode;
        let direct = matches!(mode, MediaMode::Direct { .. });
        let hls_direct = direct
            && formats.allowed.contains(&MediaFormat::Hls)
            && crate::sources::supports_split_tracks(song);
        let format = preferred.1;
        let sequence = self
            .seek_sequence
            .load(std::sync::atomic::Ordering::Relaxed);
        let session = self.sessions.as_ref().map(|sessions| {
            sessions.activate(
                song,
                preferred.0,
                format,
                &formats.allowed,
                hls_direct,
                false,
            )
        });
        // 直连前识别需要代理的直播页面。代理模式取源时再判断，避免重复请求普通链接。
        let mut live = if !direct && session.is_some() {
            false
        } else if let Some(session) = &session {
            session
                .detect_live(&self.media_client)
                .await
                .map_err(|error| self.failure("识别媒体", error))?
        } else {
            crate::sources::live::resolve(&self.media_client, song)
                .await
                .map_err(|error| self.failure("识别媒体", error))?
                .is_some()
        };
        if live && session.is_none() {
            return Err(CastError::Device("直播媒体代理尚未初始化".into()));
        }
        let direct = direct && !live;
        let hls_direct = hls_direct && !live;
        let session = session.filter(|_| !direct || hls_direct);
        let media_url = if direct && !hls_direct {
            let media =
                resolve_direct_url(&self.media_client, song, preferred.0, format, mode).await?;
            if sequence
                != self
                    .seek_sequence
                    .load(std::sync::atomic::Ordering::Relaxed)
            {
                return Err(CastError::Device("播放请求已过期".into()));
            }
            quality = media.quality;
            live = media.live;
            if live {
                position = 0;
            }
            if media.format == MediaFormat::Hls {
                mime = Some("application/vnd.apple.mpegurl");
            }
            selected = Some((quality, media.format));
            if let (Some(sessions), Some(duration)) = (&self.sessions, media.duration_secs) {
                sessions
                    .duration_cache
                    .lock()
                    .await
                    .insert(song.to_owned(), duration);
            }
            media.url
        } else if let Some(session) = &session {
            let media = session
                .prepare(&self.media_client)
                .await
                .map_err(|error| self.failure("准备媒体", error))?;
            if session.is_stopped() {
                return Err(CastError::Device("曲目准备已被新请求替代".into()));
            }
            // 普通 m3u8 的直播属性要到读取媒体清单后才能确定。
            live = session.is_live();
            if live {
                position = 0;
            }
            mime = media.mime_type();
            let actual_quality = session.resolved_quality();
            quality = actual_quality.0;
            selected = Some(actual_quality);
            if hls_direct {
                match media.as_ref() {
                    crate::media::session::SessionMedia::Direct(url)
                    | crate::media::session::SessionMedia::Mp4(url) => url.clone(),
                    crate::media::session::SessionMedia::Hls(playlists) => format!(
                        "http://{}/{}|{}",
                        std::net::SocketAddr::new(self.server_ip, self.server_port),
                        self.sessions
                            .as_ref()
                            .ok_or_else(|| CastError::Device("媒体代理尚未初始化".into()))?
                            .proxy_path(&session.path()),
                        playlists.request_headers(),
                    ),
                    _ => return Err(CastError::Device("未生成 HLS 直链清单".into())),
                }
            } else {
                // 设备处理 Stop/SetURI/Play 时并行预取起播窗口，不等待完整媒体下载。
                session.warm_seek(position);
                session.path()
            }
        } else if hls_direct {
            return Err(CastError::Device("HLS 清单服务尚未初始化".into()));
        } else if preferred.1 == MediaFormat::Dash {
            with_start_offset(song, position)
        } else {
            song.to_owned()
        };
        let preparation_ms = started.elapsed().as_millis();
        let transport_wait = std::time::Instant::now();
        let _transport = self.transport.lock().await;
        let transport_wait_ms = transport_wait.elapsed().as_millis();
        if direct
            && sequence
                != self
                    .seek_sequence
                    .load(std::sync::atomic::Ordering::Relaxed)
        {
            return Err(CastError::Device("播放请求已过期".into()));
        }
        if session.as_ref().is_some_and(|s| s.is_stopped()) {
            return Err(CastError::Device("曲目准备已被新请求替代".into()));
        }
        let stop_started = std::time::Instant::now();
        let _ = self.controller.stop(&self.device).await;
        let stop_ms = stop_started.elapsed().as_millis();
        if session.as_ref().is_some_and(|s| s.is_stopped()) {
            return Err(CastError::Device("播放请求已过期".into()));
        }
        let set_uri_started = std::time::Instant::now();
        let transport_uri = if direct {
            if let Some(sessions) = &self.sessions {
                sessions.fetch.end();
                if !hls_direct {
                    sessions.clear();
                }
            }
            if !hls_direct {
                self.loaded_generation
                    .store(0, std::sync::atomic::Ordering::Relaxed);
            }
            media_url
        } else {
            let sessions = self
                .sessions
                .as_ref()
                .ok_or_else(|| CastError::Device("媒体代理尚未初始化".into()))?;
            let media_path = sessions.proxy_path(&media_url);
            sessions.fetch.begin();
            format!(
                "http://{}:{}/{}",
                self.server_ip, self.server_port, media_path
            )
        };
        let metadata = mime
            .map(|mime| {
                super::controller::build_didl_lite_metadata(
                    &transport_uri,
                    &transport_uri,
                    Some(mime),
                )
            })
            .unwrap_or_default();
        self.controller
            .set_avtransport_url(&self.device, &transport_uri, &metadata)
            .await
            .map_err(|error| {
                if !live {
                    formats.rejected = selected.map(|(_, format)| format);
                }
                self.failure(
                    if direct {
                        "设置直连媒体地址"
                    } else {
                        "设置媒体地址"
                    },
                    error,
                )
            })?;
        let set_uri_ms = set_uri_started.elapsed().as_millis();
        if session.as_ref().is_some_and(|s| s.is_stopped()) {
            return Err(CastError::Device("播放请求已过期".into()));
        }
        let play_started = std::time::Instant::now();
        self.controller
            .play_for_cast(&self.device)
            .await
            .map_err(|error| {
                if !live {
                    formats.rejected = selected.map(|(_, format)| format);
                }
                self.failure("发送播放指令", error)
            })?;
        let play_ms = play_started.elapsed().as_millis();
        if !direct && let Some(sessions) = &self.sessions {
            sessions.fetch.confirm(std::time::Instant::now());
        }
        if let Some(session) = &session {
            self.loaded_generation
                .store(session.generation, std::sync::atomic::Ordering::Relaxed);
        }

        self.live.store(live, std::sync::atomic::Ordering::Relaxed);
        if (direct || session.is_some() || quality == Quality::P720) && position > 0 {
            if let Err(error) = self.controller.seek(&self.device, position).await {
                log::warn!(target: "DLNA1080", "切换媒体后恢复进度失败: quality={}, position={}s, error={}", quality.label(), position, error);
                return Err(self.failure("恢复播放进度", error));
            }
        }
        if let Some(actual) = selected {
            crate::cast::dlna::settings::set_dlna_actual_quality(actual);
        }
        self.playback().start(transport_uri, position);
        log::info!(
            target: "DLNA1080",
            "DLNA 已重载媒体: reason={}, quality={}, start={}s, total_ms={}, preparation_ms={}, transport_wait_ms={}, stop_ms={}, set_uri_ms={}, play_ms={}",
            reason,
            quality.label(),
            position,
            started.elapsed().as_millis(),
            preparation_ms,
            transport_wait_ms,
            stop_ms,
            set_uri_ms,
            play_ms
        );
        Ok(())
    }

    fn failure(&self, step: &str, error: impl std::fmt::Display) -> CastError {
        let message = format!(
            "[DLNA] {}失败：设备={}，设备地址={}，错误={}",
            step, self.device.friendly_name, self.device.location, error
        );
        log::warn!("{}", message);
        CastError::Device(message)
    }

    fn playback(&self) -> std::sync::MutexGuard<'_, DlnaPlayback> {
        self.playback
            .lock()
            .unwrap_or_else(|error| error.into_inner())
    }
}

/// 解析设备可直连的媒体地址、实际格式和可用时长。
async fn resolve_direct_url(
    client: &reqwest::Client,
    song: &str,
    quality: Quality,
    format: MediaFormat,
    mode: MediaMode,
) -> Result<DirectMedia, CastError> {
    if let Some(video) = crate::sources::acfun::parse_url(song)
        .map_err(|error| CastError::Device(error.to_string()))?
    {
        if !mode.formats().contains(&MediaFormat::Hls) {
            return Err(CastError::Device(mode.unavailable().into()));
        }
        return video
            .resolve_direct(client, quality)
            .await
            .map_err(|error| CastError::Device(error.to_string()));
    }
    if crate::sources::youtube::is_youtube_url(song) {
        return Err(CastError::Device(mode.unavailable().into()));
    }
    let bilibili = crate::sources::bilibili::parse_bilibili_video(song);
    if bilibili.is_err() && (song.starts_with("http://") || song.starts_with("https://")) {
        return crate::sources::http::resolve_direct(client, song, quality, mode)
            .await
            .map_err(|e| CastError::Device(e.to_string()));
    }
    let (bvid, page) = bilibili.map_err(CastError::Device)?;
    let resolved = crate::sources::bilibili::get_bilibili_media_with_format(
        &bvid,
        Some(page),
        quality.as_qn(),
        format,
        false,
    )
    .await
    .map_err(CastError::Device)?;
    match resolved.media {
        crate::sources::bilibili::BilibiliMedia::Direct { url } => {
            Ok(DirectMedia::mp4(url, resolved.quality))
        }
        _ => Err(CastError::Device("直连模式需要 MP4 媒体".into())),
    }
}

/// 添加开始时间参数到媒体链接
fn with_start_offset(song: &str, position: u32) -> String {
    let (path, query) = song.split_once('?').unwrap_or((song, ""));
    let parameters: Vec<&str> = query
        .split('&')
        .filter(|parameter| !parameter.is_empty() && !parameter.starts_with("start="))
        .collect();
    let prefix = parameters.join("&");
    if prefix.is_empty() {
        format!("{path}?start={position}")
    } else {
        format!("{path}?{prefix}&start={position}")
    }
}

/// 实现 DlnaCaster 结构体的 Drop 特征
impl Drop for DlnaCaster {
    fn drop(&mut self) {
        if let Some(sessions) = &self.sessions {
            sessions.clear();
        }
    }
}

/// 实现 DlnaCaster 结构体的 Caster 特征
#[async_trait]
impl Caster for DlnaCaster {
    fn kind(&self) -> crate::cast::CasterKind {
        crate::cast::CasterKind::Dlna
    }

    fn media_unfetched(&self) -> bool {
        self.sessions
            .as_ref()
            .is_some_and(|sessions| sessions.fetch.unfetched(std::time::Instant::now()))
    }

    /// 播放曲目
    async fn play_song(&self, song: &SongRef) -> Result<(), CastError> {
        self.playback().begin_song();
        super::settings::clear_actual_quality();
        self.live.store(false, std::sync::atomic::Ordering::Relaxed);
        if let Ok(mut current) = self.current_song.lock() {
            *current = Some(song.0.clone());
        }
        self.seek_sequence
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        self.reload_song_at(&song.0, 0, "播放歌曲").await
    }

    /// 继续播放
    async fn resume(&self) -> Result<(), CastError> {
        let _transport = self.transport.lock().await;
        self.controller
            .play(&self.device)
            .await
            .map_err(|error| self.failure("继续播放", error))?;
        self.playback().update(None, Some(true));
        Ok(())
    }

    /// 暂停播放
    async fn pause(&self) -> Result<(), CastError> {
        let _transport = self.transport.lock().await;
        self.controller
            .pause(&self.device)
            .await
            .map_err(|error| self.failure("暂停", error))?;
        self.playback().update(None, Some(false));
        Ok(())
    }

    /// 停止播放
    async fn stop(&self) -> Result<(), CastError> {
        self.seek_sequence
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let _transport = self.transport.lock().await;
        let result = self
            .controller
            .stop(&self.device)
            .await
            .map_err(|error| self.failure("停止播放", error));
        if result.is_ok() {
            self.playback().update(None, Some(false));
        }
        if let Some(sessions) = &self.sessions {
            // 停止接收端后取消已加载的直播会话，拒绝后续分片请求。
            if let Some(session) = sessions.get(
                self.loaded_generation
                    .load(std::sync::atomic::Ordering::Relaxed),
            ) && session.is_live()
            {
                session.cancel();
            }
        }
        result
    }

    /// 播放指定位置
    async fn seek(&self, secs: u32) -> Result<(), CastError> {
        if !self.capabilities().seek {
            return Err(CastError::Device(
                "直播暂不支持调整进度，请使用重新投屏回到直播".into(),
            ));
        }
        let loaded_generation = self
            .loaded_generation
            .load(std::sync::atomic::Ordering::Relaxed);
        if !crate::cast::dlna::settings::get_dlna_direct()
            && self.sessions.is_none()
            && self.get_media_format() == Some(MediaFormat::Dash)
        {
            let song = self
                .current_song
                .lock()
                .ok()
                .and_then(|current| current.clone())
                .ok_or_else(|| CastError::Device("DLNA 尚未加载歌曲，无法定位".to_string()))?;
            log::info!(target: "DLNA1080", "DASH 定位请求: {}s；通过 start 参数重开混流", secs);
            return self.reload_song_at(&song, secs, "DASH 定位").await;
        }
        let sequence = self
            .seek_sequence
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            + 1;
        let _transport = self.transport.lock().await;
        if sequence
            != self
                .seek_sequence
                .load(std::sync::atomic::Ordering::Relaxed)
        {
            return Ok(());
        }
        let mut old_streams = None;
        if let Some(sessions) = self.sessions.as_ref().filter(|_| loaded_generation != 0) {
            if let Some(session) = sessions.get(
                self.loaded_generation
                    .load(std::sync::atomic::Ordering::Relaxed),
            ) {
                old_streams = session.seek_stream_cutoff();
                session.warm_seek(secs);
            } else {
                return Err(CastError::Device("新曲目正在准备，尚不能定位".into()));
            }
        }
        let started = std::time::Instant::now();
        let result = self
            .controller
            .seek(&self.device, secs)
            .await
            .map_err(|error| self.failure("定位", error));
        if result.is_ok() {
            self.playback().update(Some(secs), None);
            if let Some((cache, cutoff)) = old_streams {
                // Cancel only streams present before the accepted command.
                // A fast renderer may already have opened its new Range GET.
                cache.retire_streams(cutoff);
            }
        }
        log::info!(target: "DLNA1080", "原生 DLNA 定位指令返回: target={}s, command_ms={}, success={}", secs, started.elapsed().as_millis(), result.is_ok());
        result
    }

    /// 读取本地计时进度，设备查询由独立任务执行。
    async fn get_progress(&self) -> Result<Progress, CastError> {
        Ok(self
            .playback_snapshot()
            .map(|state| state.progress)
            .unwrap_or_default())
    }

    fn playback_snapshot(&self) -> Option<PlaybackSnapshot> {
        self.playback().snapshot()
    }

    fn freeze_progress(&self) {
        self.playback().freeze();
    }

    async fn refresh_playback(&self) {
        let revision = {
            let Ok(_transport) = self.transport.try_lock() else {
                return;
            };
            let Some(revision) = self.playback().query_revision() else {
                return;
            };
            revision
        };
        match self.controller.get_progress_update(&self.device).await {
            Ok(position) => {
                let Ok(_transport) = self.transport.try_lock() else {
                    return;
                };
                if !self.is_live() && self.playback().report(revision, &position) {
                    crate::engine::remote::wake();
                }
            }
            Err(error) => {
                self.failure("查询进度", error);
                self.playback().query_failed(revision);
            }
        }
    }

    fn audio_delay_ms(&self) -> Option<i32> {
        let session = self.sessions.as_ref()?.current()?;
        if session.generation
            != self
                .loaded_generation
                .load(std::sync::atomic::Ordering::Relaxed)
        {
            return None;
        }
        session.audio_delay_ms()
    }

    async fn set_audio_delay_ms(&self, milliseconds: i32) -> Result<(), CastError> {
        let previous = self.audio_delay_ms().ok_or(CastError::Unsupported)?;
        if previous == milliseconds {
            return Ok(());
        }
        if crate::cast::dlna::settings::get_dlna_direct() && !self.is_live() {
            return Err(CastError::Device("请先开启媒体代理，再调整声音偏移".into()));
        }
        let song = self
            .current_song
            .lock()
            .unwrap()
            .clone()
            .ok_or(CastError::Unsupported)?;
        let snapshot = self
            .playback_snapshot()
            .ok_or_else(|| CastError::Device("尚未取得播放进度，请稍后再调整声音偏移".into()))?;
        let sessions = self.sessions.as_ref().ok_or(CastError::Unsupported)?;
        sessions
            .set_audio_delay_ms(milliseconds)
            .map_err(|error| CastError::Device(error.to_string()))?;
        if let Err(error) = self
            .reload_song_at(&song, snapshot.progress.current_secs, "声音偏移调整")
            .await
        {
            let _ = sessions.set_audio_delay_ms(previous);
            return Err(error);
        }
        if !snapshot.is_playing {
            self.pause().await?;
        }
        Ok(())
    }

    /// 设置音量
    async fn set_volume(&self, volume: u32) -> Result<(), CastError> {
        self.controller
            .set_volume(&self.device, volume.clamp(0, 100))
            .await
            .map_err(|error| self.failure("设置音量", error))
    }

    /// 查询音量
    async fn get_volume(&self) -> Result<Option<u32>, CastError> {
        self.controller
            .get_volume(&self.device)
            .await
            .map_err(|error| self.failure("查询音量", error))
    }

    /// 保存偏好，当前曲目按可用点选择；临时回退不覆盖偏好。
    async fn set_media_quality(
        &self,
        quality: Quality,
        format: MediaFormat,
    ) -> Result<(), CastError> {
        let previous = crate::cast::dlna::settings::get_dlna_media_quality();
        if previous == (quality, format)
            && self.get_quality()? == quality
            && self.get_media_format() == Some(format)
        {
            return Ok(());
        }
        log::info!(target: "DLNA1080", "切换 DLNA 清晰度偏好: {:?} -> {:?}", previous, (quality, format));
        let position = self
            .playback_snapshot()
            .map(|state| state.progress.current_secs)
            .unwrap_or(0);
        crate::cast::dlna::settings::set_dlna_media_quality(quality, format)
            .map_err(|error| CastError::Device(error.to_string()))?;

        // Re-open the same proxy URL so the renderer immediately requests the
        // newly selected representation. Keep the old position when possible.
        let song = self
            .current_song
            .lock()
            .ok()
            .and_then(|current| current.clone());
        if let Some(song) = song {
            if let Err(error) = self.reload_song_at(&song, position, "清晰度切换").await {
                let _ = crate::cast::dlna::settings::set_dlna_media_quality(previous.0, previous.1);
                return Err(error);
            }
        } else {
            log::info!(target: "DLNA1080", "DLNA 清晰度已保存，将在下一首生效: quality={}", quality.label());
        }
        Ok(())
    }

    /// 查询当前清晰度
    fn get_quality(&self) -> Result<Quality, CastError> {
        Ok(crate::cast::dlna::settings::get_dlna_actual_quality().0)
    }

    fn get_media_format(&self) -> Option<MediaFormat> {
        super::settings::actual_format()
    }

    fn is_live(&self) -> bool {
        self.live.load(std::sync::atomic::Ordering::Relaxed)
    }

    /// 查询设备能力
    fn capabilities(&self) -> Capabilities {
        Capabilities {
            absolute_volume: true,
            seek: !self.is_live(),
            hardware_progress: false,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::{resolve_direct_url, with_start_offset};

    #[tokio::test]
    async fn direct_url_preserves_signed_mp4_and_rejects_unsupported_sources() {
        let client = crate::media::upstream::client().unwrap();
        let preferred = (super::Quality::P720, super::MediaFormat::Mp4);
        let mode = super::MediaMode::Direct { hls: false };
        let url = "https://cdn.example/video.mp4?token=a%2Bb&expires=42";
        assert_eq!(
            resolve_direct_url(&client, url, preferred.0, preferred.1, mode)
                .await
                .unwrap()
                .url,
            url
        );
        assert!(
            resolve_direct_url(
                &client,
                "https://www.youtube.com/watch?v=test",
                preferred.0,
                preferred.1,
                mode
            )
            .await
            .is_err()
        );
        assert!(
            resolve_direct_url(&client, "invalid-page0", preferred.0, preferred.1, mode)
                .await
                .is_err()
        );
    }

    #[test]
    fn replaces_an_existing_start_offset() {
        assert_eq!(
            with_start_offset("BV1xx-page0?qn=80&start=12", 42),
            "BV1xx-page0?qn=80&start=42"
        );
    }
}
