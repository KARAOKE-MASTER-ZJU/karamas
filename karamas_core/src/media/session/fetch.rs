//! 记录设备有没有从本机取用发出去的代理地址，用来发现设备连不到本机。
use std::sync::{Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

/// 播放命令送达后，等待设备来取媒体的时间。
pub(crate) const MEDIA_FETCH_WAIT: Duration = Duration::from_secs(10);

#[derive(Default)]
pub(crate) struct FetchWatch(Mutex<Option<Watch>>);

struct Watch {
    /// 播放命令送达的时间；加载失败时不会确认，也就不判断。
    since: Option<Instant>,
    fetched: bool,
    reported: bool,
}

impl FetchWatch {
    /// 即将把代理地址发给设备。设备可能在设置地址后立即预取，所以在设置前调用。
    pub(crate) fn begin(&self) {
        *self.lock() = Some(Watch {
            since: None,
            fetched: false,
            reported: false,
        });
    }

    /// 播放命令已送达，开始计时。
    pub(crate) fn confirm(&self, now: Instant) {
        if let Some(watch) = self.lock().as_mut() {
            watch.since = Some(now);
        }
    }

    /// 发给设备的不是代理地址，不再判断。
    pub(crate) fn end(&self) {
        *self.lock() = None;
    }

    /// 设备通过来源检查并带着有效令牌访问了代理。
    pub(crate) fn record(&self) {
        if let Some(watch) = self.lock().as_mut() {
            watch.fetched = true;
        }
    }

    /// 播放命令送达满等待时间后，设备仍未成功访问代理。
    pub(crate) fn unfetched(&self, now: Instant) -> bool {
        let mut guard = self.lock();
        let Some(watch) = guard.as_mut() else {
            return false;
        };
        let unfetched = !watch.fetched
            && watch
                .since
                .is_some_and(|since| now.saturating_duration_since(since) >= MEDIA_FETCH_WAIT);
        if unfetched && !watch.reported {
            watch.reported = true;
            log::warn!(target: "DLNA1080", "播放命令送达 {} 秒后，设备仍未从本机拉取媒体", MEDIA_FETCH_WAIT.as_secs());
        }
        unfetched
    }

    fn lock(&self) -> MutexGuard<'_, Option<Watch>> {
        self.0.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // 加载失败（播放命令未送达）不提示；送达后等满才提示；设备来过一次就不再提示。
    #[test]
    fn reports_only_after_confirmed_send_without_any_fetch() {
        let watch = FetchWatch::default();
        let start = Instant::now();
        let late = start + MEDIA_FETCH_WAIT;
        assert!(!watch.unfetched(late));
        watch.begin();
        assert!(!watch.unfetched(late), "播放命令未送达");
        watch.confirm(start);
        assert!(!watch.unfetched(late - Duration::from_millis(1)));
        assert!(watch.unfetched(late));
        watch.record();
        assert!(!watch.unfetched(late));
    }

    // 每次发出新地址都要重新取到；改发直连地址后不再判断。
    #[test]
    fn new_send_resets_and_direct_send_ends_the_watch() {
        let watch = FetchWatch::default();
        let start = Instant::now();
        let late = start + MEDIA_FETCH_WAIT;
        watch.begin();
        watch.confirm(start);
        watch.record();
        assert!(!watch.unfetched(late));
        watch.begin();
        watch.confirm(start);
        assert!(watch.unfetched(late));
        watch.end();
        assert!(!watch.unfetched(late));
    }

    // 设置地址后、播放命令送达前的预取也算取到。
    #[test]
    fn fetch_before_play_confirmation_counts() {
        let watch = FetchWatch::default();
        let start = Instant::now();
        watch.begin();
        watch.record();
        watch.confirm(start);
        assert!(!watch.unfetched(start + MEDIA_FETCH_WAIT));
    }
}
