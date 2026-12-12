use super::{LogBuffer, is_app_record};
use crate::models::LogLevel;

#[test]
fn only_app_records_are_retained_regardless_of_target() {
    let accepts = |module_path, target| {
        is_app_record(
            &log::Record::builder()
                .module_path(module_path)
                .target(target)
                .build(),
        )
    };

    assert!(accepts(Some("karamas_core::cast::dlna"), "DLNA1080"));
    assert!(accepts(Some("karamas_lib::commands::logging"), "frontend"));
    assert!(accepts(Some("karamas"), "karamas"));
    assert!(!accepts(Some("h2::codec::framed_read"), "h2::codec"));
    assert!(!accepts(Some("karamas_core_extra::module"), "DLNA1080"));
    assert!(!accepts(None, "frontend"));
}

#[test]
fn display_limits_and_filters_do_not_discard_retained_logs() {
    let buffer = LogBuffer::new(500);
    buffer.write(LogLevel::Info, "casting".into(), "Original needle".into());
    for _ in 0..250 {
        buffer.write(LogLevel::Debug, "poll".into(), "detail".into());
    }
    let page = buffer.snapshot(LogLevel::Trace, "", Some(200));
    assert_eq!(page.entries.len(), 200);
    assert_eq!(page.total, 251);
    let info = buffer.snapshot(LogLevel::Info, "NEEDLE", Some(200));
    assert_eq!(info.entries.len(), 1);
    assert_eq!(info.entries[0].id, 1);
    assert_eq!(info.retained, 251);
    assert_eq!(
        buffer.snapshot(LogLevel::Trace, "", None).entries.len(),
        251
    );
}

#[test]
fn retention_capacity_and_clear_are_independent_of_queries() {
    let buffer = LogBuffer::new(3);
    for _ in 0..4 {
        buffer.write(LogLevel::Info, "casting".into(), "event".into());
    }
    let snapshot = buffer.snapshot(LogLevel::Info, "", None);
    assert_eq!(
        snapshot
            .entries
            .iter()
            .map(|entry| entry.id)
            .collect::<Vec<_>>(),
        vec![2, 3, 4]
    );
    buffer.clear();
    assert_eq!(buffer.snapshot(LogLevel::Trace, "", None).retained, 0);
    buffer.write(LogLevel::Error, "casting".into(), "new event".into());
    assert_eq!(buffer.snapshot(LogLevel::Trace, "", None).entries[0].id, 5);
}

struct LogDirectory(std::path::PathBuf);

impl LogDirectory {
    fn new() -> Self {
        let unique = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let path =
            std::env::temp_dir().join(format!("ktv-casting-logs-{}-{unique}", std::process::id()));
        std::fs::create_dir_all(&path).unwrap();
        Self(path)
    }
}

impl Drop for LogDirectory {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

#[test]
fn panic_record_is_appended_before_process_exit() {
    const CHILD_PATH: &str = "KTV_CASTING_PANIC_TEST_PATH";
    if let Some(path) = std::env::var_os(CHILD_PATH) {
        std::panic::set_hook(Box::new(|_| eprintln!("previous-hook-called")));
        super::panic::install(Some(path.into()));
        let hook = std::panic::take_hook();
        std::panic::set_hook(Box::new(move |info| {
            hook(info);
            // 直接退出，不依赖展开栈或析构刷新文件。
            std::process::exit(73);
        }));
        panic!("panic-persistence-marker");
    }

    let directory = LogDirectory::new();
    let path = directory.0.join("panics.log");
    std::fs::write(&path, "existing record\n").unwrap();
    let output = std::process::Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "logging::tests::panic_record_is_appended_before_process_exit",
            "--nocapture",
        ])
        .env(CHILD_PATH, &path)
        .output()
        .unwrap();
    assert_eq!(output.status.code(), Some(73));
    let text = std::fs::read_to_string(path).unwrap();
    assert!(text.starts_with("existing record\n"));
    assert!(text.contains("panic-persistence-marker"));
    assert!(text.contains(concat!(file!(), ":")));
    assert!(text.contains("pid="));
    assert!(text.contains("thread='"));
    assert!(text.contains("std::panicking"));
    assert!(String::from_utf8_lossy(&output.stderr).contains("previous-hook-called"));
}

#[test]
fn export_orders_numbered_archives_before_current_even_after_clearing_the_view() {
    let directory = LogDirectory::new();
    for (name, text) in [
        ("ktv-casting_rCURRENT.log", "最新记录\n"),
        ("ktv-casting_r10.log", "上次启动\n"),
        ("ktv-casting_r2.log", "最早记录\n"),
        ("ktv-casting_rbackup.log", "其他文件\n"),
    ] {
        std::fs::write(directory.0.join(name), text).unwrap();
    }
    let buffer = LogBuffer::default();
    buffer.write(LogLevel::Info, "app".into(), "最新记录".into());
    buffer.clear();
    let text = super::export::export_text(Some(&directory.0), &buffer).unwrap();
    assert_eq!(text, "最早记录\n上次启动\n最新记录\n");
}

#[test]
fn export_keeps_complete_utf8_lines_across_the_history_limit() {
    let directory = LogDirectory::new();
    let current = "当前记录\n";
    let archive_end = "上一场的最后一首\n";
    // 让 5 MiB 的边界落在「旧」的第二个字节。
    let padding = 5 * 1024 * 1024 - current.len() - archive_end.len() - "旧".len();
    let archive = format!("旧{}\n{archive_end}", "a".repeat(padding));
    std::fs::write(directory.0.join("ktv-casting_r00003.log"), archive).unwrap();
    std::fs::write(directory.0.join("ktv-casting_rCURRENT.log"), current).unwrap();

    let text = super::export::export_text(Some(&directory.0), &LogBuffer::default()).unwrap();
    let (notice, records) = text.split_once('\n').unwrap();
    assert!(notice.contains("已截断"));
    assert_eq!(records, format!("{archive_end}{current}"));
}

#[test]
fn export_appends_recent_panic_lines_after_regular_logs() {
    let directory = LogDirectory::new();
    std::fs::write(directory.0.join("ktv-casting_rCURRENT.log"), "运行日志\n").unwrap();
    let panic_file = directory.0.join("panics.log");
    std::fs::write(&panic_file, "").unwrap();
    let buffer = LogBuffer::default();
    assert_eq!(
        super::export::export_text(Some(&directory.0), &buffer).unwrap(),
        "运行日志\n"
    );

    std::fs::write(panic_file, format!("{}\n最近的崩溃\n", "旧".repeat(90_000))).unwrap();
    let text = super::export::export_text(Some(&directory.0), &buffer).unwrap();
    let (logs, panics) = text.split_once("=== panics.log ===\n").unwrap();
    assert_eq!(logs, "运行日志\n");
    assert!(panics.contains("已截断"));
    assert!(panics.ends_with("\n最近的崩溃\n"));
    assert!(!panics.contains(['旧', '\u{fffd}']));
}

#[test]
fn export_uses_memory_when_files_are_unavailable_and_reports_empty_logs() {
    let directory = LogDirectory::new();
    let buffer = LogBuffer::default();
    assert!(super::export::export_text(Some(&directory.0), &buffer).is_err());
    buffer.write(LogLevel::Debug, "casting".into(), "第一条记录".into());
    for path in [None, Some(directory.0.as_path())] {
        let text = super::export::export_text(path, &buffer).unwrap();
        assert!(text.ends_with("[debug] [casting] 第一条记录"));
    }
}
