use super::super::files::{LOG_BASENAME, PANIC_FILE};
use std::{
    fs::{self, File},
    io::{self, Read, Seek, SeekFrom},
    path::{Path, PathBuf},
};

const LOG_LIMIT: usize = 5 * 1024 * 1024;
const PANIC_LIMIT: usize = 256 * 1024;
const TRUNCATED: &str = "日志已截断，仅保留最近的完整行。\n";

/// flexi_logger 的数字归档按编号递增，当前文件最新。只导出本应用的日志。
pub(super) fn read(directory: &Path) -> io::Result<String> {
    let prefix = format!("{LOG_BASENAME}_r");
    let mut logs = Vec::new();
    let mut panic_log = None;
    for entry in fs::read_dir(directory)? {
        let entry = entry?;
        if !entry.file_type()?.is_file() {
            continue;
        }
        let name = entry.file_name();
        if name == PANIC_FILE {
            panic_log = Some(entry.path());
            continue;
        }
        let Some(index) = name
            .to_str()
            .and_then(|name| name.strip_prefix(&prefix))
            .and_then(|name| name.strip_suffix(".log"))
        else {
            continue;
        };
        let order = match index {
            "CURRENT" => u64::MAX,
            digits if digits.bytes().all(|b| b.is_ascii_digit()) => {
                let Ok(number) = digits.parse::<u32>() else {
                    continue;
                };
                u64::from(number)
            }
            _ => continue,
        };
        logs.push((order, entry.path()));
    }
    logs.sort_unstable_by_key(|(order, _)| std::cmp::Reverse(*order));
    let mut text = read_latest(logs.into_iter().map(|(_, path)| path), LOG_LIMIT)?;
    let panics = read_latest(panic_log, PANIC_LIMIT)?;
    if !panics.is_empty() {
        if !text.is_empty() && !text.ends_with('\n') {
            text.push('\n');
        }
        text.push_str("=== panics.log ===\n");
        text.push_str(&panics);
    }
    Ok(text)
}

/// 从最新文件往前取，最后按时间正序拼接。只读取边界文件能放下的尾部。
fn read_latest(paths: impl IntoIterator<Item = PathBuf>, limit: usize) -> io::Result<String> {
    let mut remaining = limit;
    let mut chunks = Vec::new();
    let mut truncated = false;
    for path in paths {
        let mut file = match File::open(path) {
            Ok(file) => file,
            // 轮转时最早的归档可能已被清理。
            Err(e) if e.kind() == io::ErrorKind::NotFound => continue,
            Err(e) => return Err(e),
        };
        let len = file.metadata()?.len();
        let size = len.min(remaining as u64) as usize;
        if len > size as u64 {
            truncated = true;
            file.seek(SeekFrom::Start(len - size as u64))?;
        }
        if size > 0 {
            let mut bytes = vec![0; size];
            file.read_exact(&mut bytes)?;
            remaining -= size;
            if !chunks.is_empty() && !bytes.ends_with(b"\n") {
                bytes.push(b'\n');
            }
            chunks.push(bytes);
        }
        if truncated {
            break;
        }
    }

    chunks.reverse();
    let bytes = chunks.concat();
    if !truncated && bytes.len() <= limit {
        return Ok(String::from_utf8_lossy(&bytes).into_owned());
    }

    // 给提示留出空间，先按换行符切字节再解码。前一字节恰好是换行时保留整行。
    let tail = &bytes[bytes.len() - (limit - TRUNCATED.len()) - 1..];
    let mut text = String::from(TRUNCATED);
    if let Some(end) = tail.iter().position(|&b| b == b'\n') {
        text.push_str(&String::from_utf8_lossy(&tail[end + 1..]));
    }
    Ok(text)
}
