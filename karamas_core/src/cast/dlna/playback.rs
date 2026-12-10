use super::controller::PositionInfo;
use crate::cast::{PlaybackSnapshot, timeline::PlaybackTimeline};
use tokio::time::{Duration, Instant};

const OLD_PROGRESS_WINDOW: Duration = Duration::from_secs(3);
/// 保护期内新媒体进度相对起播位置加已过时间的容差（秒）。
const START_TOLERANCE_SECS: u64 = 2;
const PAUSE_DETECTION_WINDOW: Duration = Duration::from_secs(3);

/// DLNA 查询结果按播放版本校验，再交给共用计时器校正。
#[derive(Default)]
pub(super) struct DlnaPlayback {
    timeline: PlaybackTimeline,
    revision: u64,
    media_uri: Option<String>,
    /// 起播位置和时刻，用于识别保护期内属于新媒体的进度。
    started: Option<(u32, Instant)>,
    protect_until: Option<Instant>,
    observed_position: Option<(u32, Instant)>,
}

impl DlnaPlayback {
    pub fn freeze(&mut self) {
        self.timeline.freeze();
    }

    pub fn begin_song(&mut self) {
        self.started = None;
        self.timeline = PlaybackTimeline::default();
        self.media_uri = None;
        self.protect_until = None;
        self.observed_position = None;
        self.revision += 1;
    }

    pub fn start(&mut self, media_uri: String, position: u32) {
        let now = Instant::now();
        self.media_uri = Some(media_uri);
        self.timeline.update(Some(position), Some(true));
        self.timeline.confirm_play(0);
        self.started = Some((position, now));
        self.protect_until = Some(now + OLD_PROGRESS_WINDOW);
        self.observed_position = None;
        self.revision += 1;
    }

    pub fn update(&mut self, position: Option<u32>, playing: Option<bool>) {
        self.timeline.update(position, playing);
        self.observed_position = None;
        self.revision += 1;
    }

    pub fn snapshot(&self) -> Option<PlaybackSnapshot> {
        self.timeline.snapshot()
    }

    pub fn query_revision(&self) -> Option<u64> {
        self.snapshot().map(|_| self.revision)
    }

    pub fn query_failed(&mut self, revision: u64) {
        if self.revision == revision {
            self.observed_position = None;
        }
    }

    /// 返回播放状态是否变化，供调用方触发状态上报。
    pub fn report(&mut self, revision: u64, position: &PositionInfo) -> bool {
        if self.revision != revision {
            return false;
        }
        if let Some(uri) = position
            .track_uri
            .as_deref()
            .filter(|uri| !uri.trim().is_empty() && *uri != "NOT_IMPLEMENTED")
        {
            if self.media_uri.as_deref() != Some(uri) {
                log::trace!(
                    "忽略其他媒体的 DLNA 进度：expected={:?}, position={:?}",
                    self.media_uri,
                    position
                );
                return false;
            }
        }
        let current = position.current_secs;
        let total = position.total_secs;
        // 部分设备换媒体后先上报新的 TrackURI，RelTime 和 TrackDuration 仍属于上一首，
        // 保护期内只采用不超过起播位置加已过时间的进度。
        if let Some(deadline) = self.protect_until {
            let now = Instant::now();
            let fresh = current.is_some_and(|current| {
                self.started.is_some_and(|(position, since)| {
                    let elapsed = now.duration_since(since).as_millis().div_ceil(1000) as u64;
                    u64::from(current) <= u64::from(position) + elapsed + START_TOLERANCE_SECS
                })
            });
            if now < deadline && !fresh {
                return false;
            }
            self.protect_until = None;
        }
        let was_playing = self.snapshot().map(|state| state.is_playing);
        if let Some(current) = current {
            match self.observed_position {
                Some((previous, since)) if previous == current => {
                    if since.elapsed() >= PAUSE_DETECTION_WINDOW {
                        self.timeline.update(Some(current), Some(false));
                    }
                }
                previous => {
                    self.observed_position = Some((current, Instant::now()));
                    if previous.is_some() {
                        self.timeline.update(Some(current), Some(true));
                    }
                }
            }
        } else {
            self.observed_position = None;
        }
        self.timeline.report(current, Some(total), None);
        self.snapshot().map(|state| state.is_playing) != was_playing
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn position(current: u32, total: u32) -> PositionInfo {
        PositionInfo {
            track_uri: None,
            current_secs: Some(current),
            total_secs: total,
        }
    }

    // 设备换媒体后先上报新 URI 和上一首的进度，不能当作新歌进度，否则会再次触发自动切歌。
    #[tokio::test(start_paused = true)]
    async fn stale_position_with_new_uri_is_ignored_after_switching() {
        let uri = "https://cdn.example/b.mp4";
        let mut playback = DlnaPlayback::default();
        playback.start("https://cdn.example/a.mp4".into(), 0);
        let revision = playback.query_revision().unwrap();
        tokio::time::advance(OLD_PROGRESS_WINDOW).await;
        playback.report(revision, &position(255, 256));
        playback.freeze();

        playback.begin_song();
        playback.start(uri.into(), 0);
        let revision = playback.query_revision().unwrap();
        tokio::time::advance(Duration::from_millis(750)).await;
        let stale = PositionInfo {
            track_uri: Some(uri.into()),
            current_secs: Some(108),
            total_secs: 256,
        };
        playback.report(revision, &stale);
        assert!(playback.snapshot().unwrap().progress.current_secs <= 1);

        tokio::time::advance(Duration::from_secs(1)).await;
        playback.report(revision, &position(0, 282));
        let state = playback.snapshot().unwrap();
        assert_eq!(state.progress.current_secs, 0);
        assert_eq!(state.progress.total_secs, 282);
    }

    #[tokio::test(start_paused = true)]
    async fn switching_freezes_local_time_until_new_playback() {
        let mut playback = DlnaPlayback::default();
        playback.start("https://cdn.example/video.mp4".into(), 0);
        let revision = playback.query_revision().unwrap();
        playback.report(revision, &position(0, 180));
        playback.report(revision, &position(178, 180));
        playback.freeze();
        tokio::time::advance(Duration::from_secs(10)).await;
        let state = playback.snapshot().unwrap();
        assert_eq!(state.progress.current_secs, 178);
        assert!(state.is_playing);

        // 设备回包仍能校准位置，但不能重新启动本地累加。
        playback.report(revision, &position(179, 180));
        tokio::time::advance(Duration::from_secs(1)).await;
        assert_eq!(playback.snapshot().unwrap().progress.current_secs, 179);

        playback.begin_song();
        playback.start("https://cdn.example/video.mp4".into(), 0);
        let revision = playback.query_revision().unwrap();
        let elapsed = OLD_PROGRESS_WINDOW / 2;
        tokio::time::advance(elapsed).await;
        playback.report(revision, &position(179, 180));
        assert_eq!(
            playback.snapshot().unwrap().progress.current_secs,
            elapsed.as_secs() as u32
        );
        playback.report(revision, &position(0, 240));
        tokio::time::advance(Duration::from_secs(2)).await;
        let state = playback.snapshot().unwrap();
        assert_eq!(state.progress.current_secs, 2);
        assert!(state.is_playing);
    }
}
