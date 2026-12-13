use super::{
    OutputTarget, OutputView, PlaybackOutputState, prepare, publish, wait_ready, window_error,
};
use crate::error::{CommandError, CommandResult};
use crate::platform::displays;
use tauri::{Manager, PhysicalPosition, Runtime, Window, window::Monitor};

#[cfg(target_os = "macos")]
use super::macos::set_fullscreen;

#[cfg(not(target_os = "macos"))]
async fn set_fullscreen<R: Runtime>(window: &Window<R>, enter: bool) -> CommandResult<()> {
    window.set_fullscreen(enter).map_err(window_error)
}

fn fullscreen_on<R: Runtime>(window: &Window<R>, target: &Monitor) -> CommandResult<bool> {
    Ok(window.is_fullscreen().map_err(window_error)?
        && window
            .current_monitor()
            .map_err(window_error)?
            .is_some_and(|current| {
                current.name() == target.name()
                    && current.position() == target.position()
                    && current.size() == target.size()
            }))
}

fn output_window<R: tauri::Runtime>(app: &tauri::AppHandle<R>) -> CommandResult<tauri::Window<R>> {
    if let Some(window) = app.get_window("playback") {
        return Ok(window);
    }
    tauri::window::WindowBuilder::new(app, "playback")
        .title("KARAM@S · 播放窗口")
        .inner_size(960.0, 540.0)
        .min_inner_size(320.0, 180.0)
        .visible(false)
        .background_color(tauri::window::Color(0, 0, 0, 255))
        .build()
        .map_err(window_error)
}

async fn ensure_controller<R: tauri::Runtime>(app: &tauri::AppHandle<R>) -> CommandResult<()> {
    if app.get_webview("playback-controller").is_some() {
        return Ok(());
    }
    let main = app
        .get_window("main")
        .ok_or_else(|| CommandError::new("WINDOW_CLOSED", "主窗口已关闭。"))?;
    let (ready, receive) = tokio::sync::oneshot::channel();
    *app.state::<PlaybackOutputState>()
        .controller_ready
        .lock()
        .unwrap() = Some(ready);
    let size = main.inner_size().map_err(window_error)?;
    let controller = main
        .add_child(
            tauri::webview::WebviewBuilder::new(
                "playback-controller",
                tauri::WebviewUrl::App("index.html?playback-controller".into()),
            )
            .auto_resize(),
            PhysicalPosition::new(0, 0),
            size,
        )
        .map_err(window_error)?;
    controller.hide().map_err(window_error)?;
    if let Err(error) = wait_ready(receive).await {
        let _ = controller.close();
        return Err(error);
    }
    Ok(())
}

async fn move_document<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    window: &tauri::Window<R>,
) -> CommandResult<()> {
    let handle = app.clone();
    let window = window.clone();
    let (send, receive) = tokio::sync::oneshot::channel();
    app.run_on_main_thread(move || {
        let result = (|| {
            let document = handle
                .get_webview("main")
                .ok_or_else(|| CommandError::new("WINDOW_CLOSED", "播放文档已关闭。"))?;
            // macOS 的 inner_size 可能取首个 WebView 的尺寸，因此在迁入前读取目标窗口尺寸。
            let size = window.inner_size().map_err(window_error)?;
            document.set_auto_resize(false).map_err(window_error)?;
            if document.window().label() != window.label() {
                document.reparent(&window).map_err(window_error)?;
            }
            document
                .set_bounds(tauri::Rect {
                    position: PhysicalPosition::new(0, 0).into(),
                    size: size.into(),
                })
                .map_err(window_error)?;
            document.set_auto_resize(true).map_err(window_error)
        })();
        let _ = send.send(result);
    })
    .map_err(window_error)?;
    receive
        .await
        .map_err(|_| CommandError::new("WINDOW_CLOSED", "播放窗口已关闭。"))?
}

fn display<R: tauri::Runtime>(app: &tauri::AppHandle<R>, id: &str) -> CommandResult<Monitor> {
    app.available_monitors()
        .map_err(window_error)?
        .into_iter()
        .enumerate()
        .find(|(index, monitor)| displays::monitor_id(*index, monitor) == id)
        .map(|(_, monitor)| monitor)
        .ok_or_else(|| CommandError::new("DISPLAY_UNAVAILABLE", "所选屏幕已变化，请刷新屏幕列表。"))
}

pub(super) async fn set_output<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    target: &OutputTarget,
) -> CommandResult<()> {
    let monitor = match target {
        OutputTarget::Screen {
            display: screen, ..
        } => Some(display(app, &screen.id)?),
        _ => None,
    };
    let main = app
        .get_window("main")
        .ok_or_else(|| CommandError::new("WINDOW_CLOSED", "主窗口已关闭。"))?;
    if matches!(target, OutputTarget::Embedded) {
        if let Some(output) = app.get_window("playback") {
            move_document(app, &main).await?;
            // 主界面只在文档已归位后恢复；控制文档盖住这一步的纯视频布局。
            publish(
                app,
                OutputView {
                    target: OutputTarget::Embedded,
                    switching: true,
                },
            );
            if let Some(controller) = app.get_webview("playback-controller") {
                controller.close().map_err(window_error)?;
            }
            output.destroy().map_err(window_error)?;
        }
        main.set_focus().map_err(window_error)?;
        return Ok(());
    }
    let output = output_window(app)?;
    let embedded = app
        .get_webview("main")
        .is_some_and(|document| document.window().label() == "main");
    if embedded {
        ensure_controller(app).await?;
        prepare(app).await?;
        move_document(app, &output).await?;
        // 播放文档随宿主迁移，媒体实例持续保留。
        publish(
            app,
            OutputView {
                target: OutputTarget::Window,
                switching: true,
            },
        );
        if let Some(controller) = app.get_webview("playback-controller") {
            controller.show().map_err(window_error)?;
        }
    }
    let same_screen = match &monitor {
        Some(target) => fullscreen_on(&output, target)?,
        None => false,
    };
    if !same_screen {
        set_fullscreen(&output, false).await?;
        if let Some(target) = &monitor {
            output
                .set_position(displays::window_position(target, *target.position()))
                .map_err(window_error)?;
        }
        output.show().map_err(window_error)?;
    }
    output.unminimize().map_err(window_error)?;
    if monitor.is_some() && !same_screen {
        set_fullscreen(&output, true).await?;
    }
    output.set_focus().map_err(window_error)?;

    // 只有 macOS 等到了系统的完成通知，其他平台此时可能仍在处理请求。
    #[cfg(target_os = "macos")]
    match &monitor {
        Some(target) if !fullscreen_on(&output, target)? => {
            return Err(CommandError::new(
                "PLAYBACK_WINDOW",
                "未能在所选屏幕全屏播放，请重试。",
            ));
        }
        None if output.is_fullscreen().map_err(window_error)? => {
            return Err(CommandError::new(
                "PLAYBACK_WINDOW",
                "播放窗口未能退出全屏，请重试。",
            ));
        }
        _ => {}
    }
    Ok(())
}

pub(super) fn on_window_event<R: tauri::Runtime>(
    window: &tauri::Window<R>,
    event: &tauri::WindowEvent,
) {
    if window.label() == "playback" {
        match event {
            tauri::WindowEvent::CloseRequested { api, .. } => {
                api.prevent_close();
                let app = window.app_handle().clone();
                tauri::async_runtime::spawn(async move {
                    if let Err(error) = super::set_output(&app, "embedded".into()).await {
                        log::error!("返回内嵌播放失败：{}", error.message);
                    }
                });
            }
            tauri::WindowEvent::Resized(_) => {
                if !window.is_fullscreen().unwrap_or(false) {
                    let app = window.app_handle();
                    let state = app.state::<PlaybackOutputState>();
                    let current = state.view.lock().unwrap().clone();
                    if matches!(current.target, OutputTarget::Screen { .. }) && !current.switching {
                        publish(
                            app,
                            OutputView {
                                target: OutputTarget::Window,
                                ..current
                            },
                        );
                    }
                }
            }
            _ => {}
        }
    } else if window.label() == "main" && matches!(event, tauri::WindowEvent::Destroyed) {
        if let Some(output) = window.app_handle().get_window("playback") {
            let _ = output.destroy();
        }
    }
}

async fn current_screen<R: Runtime>(window: &Window<R>) -> Option<OutputTarget> {
    if !window.is_fullscreen().ok()? {
        return None;
    }
    let monitor = window.current_monitor().ok()??;
    let (index, display) = displays::list_playback_displays(window.app_handle().clone())
        .await
        .ok()?
        .into_iter()
        .enumerate()
        .find(|(index, display)| {
            display.id == displays::monitor_id(*index, &monitor)
                && display.width == monitor.size().width
                && display.height == monitor.size().height
        })?;
    Some(OutputTarget::Screen { display, index })
}

// 切换失败后，按播放文档的宿主窗口和实际全屏位置恢复界面。
pub(super) async fn recover<R: Runtime>(app: &tauri::AppHandle<R>) -> OutputTarget {
    let document = app.get_webview("main");
    if let Some(output) = document
        .map(|view| view.window())
        .filter(|w| w.label() == "playback")
    {
        if let Some(controller) = app.get_webview("playback-controller") {
            let _ = controller.show();
        }
        let _ = output.show();
        current_screen(&output)
            .await
            .unwrap_or(OutputTarget::Window)
    } else {
        if let Some(controller) = app.get_webview("playback-controller") {
            let _ = controller.close();
        }
        if let Some(output) = app.get_window("playback") {
            let _ = output.destroy();
        }
        OutputTarget::Embedded
    }
}
