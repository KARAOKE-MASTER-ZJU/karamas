use super::window_error;
use crate::error::{CommandError, CommandResult};
use objc2::{
    DefinedClass, MainThreadMarker, MainThreadOnly, define_class, msg_send, rc::Retained, sel,
};
use objc2_app_kit::{
    NSWindow, NSWindowDidEnterFullScreenNotification, NSWindowDidExitFullScreenNotification,
    NSWindowStyleMask, NSWindowWillCloseNotification,
};
use objc2_foundation::{NSNotification, NSNotificationCenter, NSObject, NSObjectProtocol};
use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    time::Duration,
};
use tauri::{AppHandle, Manager, Runtime, Window};
use tokio::sync::oneshot;

define_class!(
    #[unsafe(super(NSObject))]
    #[thread_kind = MainThreadOnly]
    #[name = "KaramasFullscreenObserver"]
    #[ivars = Cell<Option<oneshot::Sender<()>>>]
    struct FullscreenObserver;

    unsafe impl NSObjectProtocol for FullscreenObserver {}

    impl FullscreenObserver {
        #[unsafe(method(didFinish:))]
        fn did_finish(&self, _: &NSNotification) {
            if let Some(done) = self.ivars().take() {
                let _ = done.send(());
            }
        }

        #[unsafe(method(willClose:))]
        fn will_close(&self, _: &NSNotification) {
            // 丢弃发送端，让等待方立即收到关闭错误。
            self.ivars().take();
        }
    }
);

// AppKit 对象只在主线程持有。异步任务用注册令牌清理自己的观察者。
thread_local! {
    static OBSERVERS: RefCell<BTreeMap<usize, Retained<FullscreenObserver>>> =
        const { RefCell::new(BTreeMap::new()) };
}

struct Transition<R: Runtime> {
    app: AppHandle<R>,
    token: usize,
    finished: oneshot::Receiver<()>,
}

impl<R: Runtime> Drop for Transition<R> {
    fn drop(&mut self) {
        let token = self.token;
        let _ = self.app.run_on_main_thread(move || {
            if let Some(observer) = OBSERVERS.with_borrow_mut(|map| map.remove(&token)) {
                unsafe { NSNotificationCenter::defaultCenter().removeObserver(&observer) };
            }
        });
    }
}

fn begin<R: Runtime>(window: &Window<R>, enter: bool) -> CommandResult<Option<Transition<R>>> {
    let marker = MainThreadMarker::new()
        .ok_or_else(|| CommandError::new("PLAYBACK_WINDOW", "全屏切换需要在主线程执行。"))?;
    // Tauri 返回当前窗口的 NSWindow，仅在本次主线程调用内借用。
    let native: &NSWindow = unsafe { &*window.ns_window().map_err(window_error)?.cast() };
    let fullscreen = native.styleMask().contains(NSWindowStyleMask::FullScreen);
    if fullscreen == enter && window.is_fullscreen().map_err(window_error)? == enter {
        return Ok(None);
    }

    let (done, finished) = oneshot::channel();
    let observer = FullscreenObserver::alloc(marker).set_ivars(Cell::new(Some(done)));
    let observer: Retained<FullscreenObserver> = unsafe { msg_send![super(observer), init] };
    let center = NSNotificationCenter::defaultCenter();
    // 两个回调只处理这个播放窗口的通知，先注册再请求切换。
    unsafe {
        let event = if enter {
            NSWindowDidEnterFullScreenNotification
        } else {
            NSWindowDidExitFullScreenNotification
        };
        center.addObserver_selector_name_object(
            &observer,
            sel!(didFinish:),
            Some(event),
            Some(native),
        );
        center.addObserver_selector_name_object(
            &observer,
            sel!(willClose:),
            Some(NSWindowWillCloseNotification),
            Some(native),
        );
    }
    let token = Retained::as_ptr(&observer).addr();
    OBSERVERS.with_borrow_mut(|map| map.insert(token, observer));
    let transition = Transition {
        app: window.app_handle().clone(),
        token,
        finished,
    };
    window.set_fullscreen(enter).map_err(window_error)?;
    Ok(Some(transition))
}

pub(super) async fn set_fullscreen<R: Runtime>(
    window: &Window<R>,
    enter: bool,
) -> CommandResult<()> {
    let (start, started) = oneshot::channel();
    let output = window.clone();
    window
        .run_on_main_thread(move || {
            if !start.is_closed() {
                let _ = start.send(begin(&output, enter));
            }
        })
        .map_err(window_error)?;
    let closed = |_| CommandError::new("WINDOW_CLOSED", "播放窗口已关闭。");
    let Some(mut transition) = started.await.map_err(closed)?? else {
        return Ok(());
    };
    tokio::time::timeout(Duration::from_secs(5), &mut transition.finished)
        .await
        .map_err(|_| CommandError::new("WINDOW_TIMEOUT", "切换全屏超时，请重试。"))?
        .map_err(closed)
}
