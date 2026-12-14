//! 记录主页面各启动阶段的耗时，定位启动时的黑屏或白屏卡在哪一步。

use serde::Deserialize;
use std::{
    sync::{Mutex, PoisonError},
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};
use tauri::{
    Manager, Runtime,
    webview::{PageLoadEvent, PageLoadPayload},
};

/// 超过这个时间界面仍未挂载时，记录已到达和未到达的阶段。
const STALL_TIMEOUT: Duration = Duration::from_secs(15);

#[derive(Clone, Copy, PartialEq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum StartupStage {
    #[serde(skip)]
    Setup,
    #[serde(skip)]
    PageStarted,
    #[serde(skip)]
    PageFinished,
    /// 入口模块及其依赖执行完毕。
    Script,
    Output,
    Mounted,
}

impl StartupStage {
    const ALL: [Self; 6] = [
        Self::Setup,
        Self::PageStarted,
        Self::PageFinished,
        Self::Script,
        Self::Output,
        Self::Mounted,
    ];

    fn name(self) -> &'static str {
        match self {
            Self::Setup => "Rust setup",
            Self::PageStarted => "页面开始加载",
            Self::PageFinished => "页面加载完成",
            Self::Script => "前端脚本执行",
            Self::Output => "播放输出就绪",
            Self::Mounted => "界面挂载",
        }
    }
}

/// 耗时从 Rust 入口算起，Android 另记进程创建到 Rust 入口的时间。
pub struct StartupTimer {
    started: Instant,
    started_at_ms: f64,
    before_rust: Option<Duration>,
    progress: Mutex<Progress>,
}

#[derive(Default)]
struct Progress {
    stages: Vec<(StartupStage, Duration)>,
    finished: bool,
}

impl StartupTimer {
    pub fn new() -> Self {
        Self {
            started: Instant::now(),
            started_at_ms: SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_secs_f64()
                * 1000.0,
            before_rust: process_age(),
            progress: Mutex::default(),
        }
    }

    pub fn mark(&self, stage: StartupStage) {
        self.record(stage, self.started.elapsed());
    }

    /// 前端阶段按 Unix 毫秒时间戳上报，换算成相对 Rust 入口的耗时。
    pub fn mark_at(&self, stage: StartupStage, at_ms: f64) {
        let seconds = ((at_ms - self.started_at_ms) / 1000.0).max(0.0);
        self.record(
            stage,
            Duration::try_from_secs_f64(seconds).unwrap_or_default(),
        );
    }

    /// 每个阶段只记第一次；界面挂载后写一行汇总，之后的上报忽略。
    fn record(&self, stage: StartupStage, elapsed: Duration) {
        let summary = {
            let mut progress = self.progress.lock().unwrap_or_else(PoisonError::into_inner);
            if progress.finished || progress.stages.iter().any(|(seen, _)| *seen == stage) {
                return;
            }
            progress.stages.push((stage, elapsed));
            if stage != StartupStage::Mounted {
                return;
            }
            progress.finished = true;
            self.summary(&progress.stages)
        };
        log::info!("启动耗时：{summary}");
    }

    fn report_stall(&self) {
        let (summary, missing) = {
            let progress = self.progress.lock().unwrap_or_else(PoisonError::into_inner);
            if progress.finished {
                return;
            }
            let missing: Vec<_> = StartupStage::ALL
                .into_iter()
                .filter(|stage| !progress.stages.iter().any(|(seen, _)| seen == stage))
                .map(StartupStage::name)
                .collect();
            (self.summary(&progress.stages), missing.join("、"))
        };
        log::warn!(
            "启动 {} 秒后界面仍未挂载：{summary}；未到达：{missing}",
            STALL_TIMEOUT.as_secs()
        );
    }

    fn summary(&self, stages: &[(StartupStage, Duration)]) -> String {
        let mut stages = stages.to_vec();
        stages.sort_by_key(|(_, elapsed)| *elapsed);
        let mut parts: Vec<_> = self
            .before_rust
            .map(|age| format!("进程启动到 Rust 入口 {:.2}s", age.as_secs_f64()))
            .into_iter()
            .collect();
        parts.extend(
            stages
                .into_iter()
                .map(|(stage, elapsed)| format!("{} {:.2}s", stage.name(), elapsed.as_secs_f64())),
        );
        if parts.is_empty() {
            "无".to_owned()
        } else {
            parts.join("，")
        }
    }
}

/// setup 结束时调用，并在界面迟迟未挂载时留下记录。
pub fn setup_finished<R: Runtime>(app: &tauri::AppHandle<R>) {
    app.state::<StartupTimer>().mark(StartupStage::Setup);
    let app = app.clone();
    let watch = std::thread::Builder::new()
        .name("startup-watch".into())
        .spawn(move || {
            std::thread::sleep(STALL_TIMEOUT);
            app.state::<StartupTimer>().report_stall();
        });
    if let Err(error) = watch {
        log::warn!("无法启动启动耗时检查：{error}");
    }
}

pub fn on_page_load<R: Runtime>(webview: &tauri::Webview<R>, payload: &PageLoadPayload<'_>) {
    if webview.label() != "main" {
        return;
    }
    let stage = match payload.event() {
        PageLoadEvent::Started => StartupStage::PageStarted,
        PageLoadEvent::Finished => StartupStage::PageFinished,
    };
    webview.state::<StartupTimer>().mark(stage);
}

/// 进程创建到现在的时间，包含 Activity 加载原生库的部分。
#[cfg(target_os = "android")]
fn process_age() -> Option<Duration> {
    let stat = std::fs::read_to_string("/proc/self/stat").ok()?;
    // 进程名可能含空格，从最后一个右括号之后数；starttime 是第 22 个字段。
    let start_ticks: f64 = stat
        .rsplit_once(')')?
        .1
        .split_whitespace()
        .nth(19)?
        .parse()
        .ok()?;
    let uptime: f64 = std::fs::read_to_string("/proc/uptime")
        .ok()?
        .split_whitespace()
        .next()?
        .parse()
        .ok()?;
    // Android 内核的 USER_HZ 固定为 100。
    Duration::try_from_secs_f64(uptime - start_ticks / 100.0).ok()
}

#[cfg(not(target_os = "android"))]
fn process_age() -> Option<Duration> {
    None
}
