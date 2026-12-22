package logs

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"karamas/core/log"
)

const (
	// 文件名沿用已发布版本，升级后仍能导出之前的记录。
	filePrefix  = "ktv-casting_r"
	fileSuffix  = ".log"
	currentFile = filePrefix + "CURRENT" + fileSuffix
	crashFile   = "panics.log"
	maxFileSize = 10 << 20
	maxArchives = 4

	flushInterval = 500 * time.Millisecond

	exportLimit      = 5 << 20
	crashExportLimit = 256 << 10
	truncatedNotice  = "日志已截断，仅保留最近的完整行。\n"
	timeFormat       = "2006-01-02 15:04:05.000 -07:00"
)

func formatRecord(r log.Record) string {
	return fmt.Sprintf("[%s] [%s] [%s] %s\n", r.Time.Format(timeFormat), r.Level, r.Target, r.Message)
}

// rotatingFiles 按大小轮转的日志文件，归档编号递增，只保留最近几份。
type rotatingFiles struct {
	directory string
	maxSize   int64
	archives  int

	mu     sync.Mutex
	file   *os.File
	buffer *bufio.Writer
	size   int64
	timer  *time.Timer
}

func openFiles(directory string, maxSize int64, archives int) (*rotatingFiles, error) {
	f := &rotatingFiles{directory: directory, maxSize: maxSize, archives: archives}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}
	return f, f.open()
}

func (f *rotatingFiles) open() error {
	file, err := os.OpenFile(filepath.Join(f.directory, currentFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	f.file, f.size, f.buffer = file, info.Size(), bufio.NewWriterSize(file, 64<<10)
	return nil
}

func (f *rotatingFiles) write(r log.Record) {
	line := formatRecord(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.size > 0 && f.size+int64(len(line)) > f.maxSize {
		if err := f.rotate(); err != nil {
			fmt.Fprintf(os.Stderr, "轮转日志文件失败：%v\n", err)
		}
	}
	if f.file == nil {
		return
	}
	n, err := f.buffer.WriteString(line)
	f.size += int64(n)
	if err != nil {
		fmt.Fprintf(os.Stderr, "写入日志文件失败：%v\n", err)
	}
	if f.timer == nil {
		f.timer = time.AfterFunc(flushInterval, f.flush)
	}
}

func (f *rotatingFiles) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.timer = nil
	if f.file != nil {
		if err := f.buffer.Flush(); err != nil {
			fmt.Fprintf(os.Stderr, "刷新日志文件失败：%v\n", err)
		}
	}
}

func (f *rotatingFiles) rotate() error {
	if f.file == nil {
		return f.open()
	}
	f.buffer.Flush()
	f.file.Close()
	f.file = nil
	archives, err := listArchives(f.directory)
	if err != nil {
		return err
	}
	next := 0
	if len(archives) > 0 {
		next = archives[0].number + 1
	}
	name := fmt.Sprintf("%s%05d%s", filePrefix, next, fileSuffix)
	if err := os.Rename(filepath.Join(f.directory, currentFile), filepath.Join(f.directory, name)); err != nil {
		return err
	}
	for i, archive := range archives {
		if i >= f.archives-1 {
			os.Remove(archive.path)
		}
	}
	return f.open()
}

type archiveFile struct {
	number int
	path   string
}

// listArchives 返回数字归档，编号大的（较新的）在前。
func listArchives(directory string) ([]archiveFile, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	var archives []archiveFile
	for _, entry := range entries {
		digits, ok := strings.CutPrefix(entry.Name(), filePrefix)
		digits, isLog := strings.CutSuffix(digits, fileSuffix)
		number, err := strconv.ParseUint(digits, 10, 31)
		if ok && isLog && err == nil && entry.Type().IsRegular() {
			archives = append(archives, archiveFile{int(number), filepath.Join(directory, entry.Name())})
		}
	}
	slices.SortFunc(archives, func(a, b archiveFile) int { return b.number - a.number })
	return archives, nil
}

// readHistory 读取最近的日志文件和崩溃记录，按时间正序拼接。
func readHistory(directory string) (string, error) {
	archives, err := listArchives(directory)
	if err != nil {
		return "", err
	}
	paths := []string{filepath.Join(directory, currentFile)}
	for _, archive := range archives {
		paths = append(paths, archive.path)
	}
	text, err := readLatest(paths, exportLimit)
	if err != nil {
		return "", err
	}
	crashes, err := readLatest([]string{filepath.Join(directory, crashFile)}, crashExportLimit)
	if err != nil || crashes == "" {
		return text, err
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + "=== " + crashFile + " ===\n" + crashes, nil
}

// readLatest 从最新的文件往前取，总量不超过 limit，超出时只保留完整的行。
func readLatest(paths []string, limit int) (string, error) {
	var chunks []string
	remaining, truncated := limit, false
	for _, path := range paths {
		if truncated {
			break
		}
		data, complete, err := readTail(path, remaining)
		// 轮转时最早的归档可能已被清理。
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		truncated = !complete
		remaining -= len(data)
		if len(data) == 0 {
			continue
		}
		if len(chunks) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		chunks = append(chunks, string(data))
	}
	slices.Reverse(chunks)
	text := strings.Join(chunks, "")
	if truncated || len(text) > limit {
		// 给提示留出空间；前一字节恰好是换行时保留整行。
		text = text[len(text)-(limit-len(truncatedNotice))-1:]
		_, text, _ = strings.Cut(text, "\n")
		text = truncatedNotice + text
	}
	return strings.ToValidUTF8(text, "\uFFFD"), nil
}

// readTail 读取文件末尾最多 limit 字节，complete 表示已读到文件开头。
func readTail(path string, limit int) (data []byte, complete bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if info.Mode().Type()&^fs.ModePerm != 0 {
		return nil, true, nil
	}
	size := min(info.Size(), int64(limit))
	if _, err := file.Seek(info.Size()-size, io.SeekStart); err != nil {
		return nil, false, err
	}
	data = make([]byte, size)
	_, err = io.ReadFull(file, data)
	return data, size == info.Size(), err
}
