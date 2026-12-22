package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"karamas/core/log"
)

func writeFiles(t *testing.T, directory string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// exported 返回以 directory 为日志目录时导出的内容。
func exported(t *testing.T, directory string) string {
	t.Helper()
	b := newLogBuffer(1)
	b.directory = directory
	text, err := b.exportText()
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestExportOrdersArchivesByNumber(t *testing.T) {
	directory := t.TempDir()
	writeFiles(t, directory, map[string]string{
		"ktv-casting_rCURRENT.log": "最新记录\n",
		"ktv-casting_r10.log":      "上次启动\n",
		"ktv-casting_r2.log":       "最早记录\n",
		"ktv-casting_rbackup.log":  "其他文件\n",
	})
	if text := exported(t, directory); text != "最早记录\n上次启动\n最新记录\n" {
		t.Errorf("导出内容为：\n%s", text)
	}
}

func TestExportKeepsWholeLinesWithinLimit(t *testing.T) {
	const current, archiveEnd = "当前记录\n", "上一场的最后一首\n"
	directory := t.TempDir()
	// 截断位置落在「旧」的第二个字节。
	padding := exportLimit - len(current) - len(archiveEnd) - len("旧")
	writeFiles(t, directory, map[string]string{
		currentLog:               current,
		"ktv-casting_r00003.log": "旧" + strings.Repeat("a", padding) + "\n" + archiveEnd,
		"ktv-casting_r00002.log": "更早的记录\n",
	})
	if text := exported(t, directory); text != truncatedNotice+archiveEnd+current {
		t.Errorf("导出 %d 字节，开头为 %.60q", len(text), text)
	}
}

func TestExportAppendsRecentCrashes(t *testing.T) {
	const section = "=== panics.log ===\n"
	directory := t.TempDir()
	writeFiles(t, directory, map[string]string{currentLog: "运行日志\n", crashFile: ""})
	if text := exported(t, directory); text != "运行日志\n" {
		t.Errorf("没有崩溃时导出：\n%s", text)
	}
	writeFiles(t, directory, map[string]string{crashFile: strings.Repeat("旧", crashExportLimit) + "\n最近的崩溃\n"})
	if text := exported(t, directory); text != "运行日志\n"+section+truncatedNotice+"最近的崩溃\n" {
		t.Errorf("导出 %d 字节，开头为 %.60q", len(text), text)
	}
}

func TestExportFallsBackToMemory(t *testing.T) {
	b := newLogBuffer(1)
	b.directory = t.TempDir()
	var failed *commandError
	if _, err := b.exportText(); !errors.As(err, &failed) || failed.Code != "NO_LOGS" {
		t.Errorf("没有日志时返回 %v，应为 NO_LOGS", err)
	}
	b.write(log.Record{Time: time.Now(), Level: log.Debug, Target: "casting", Message: "第一条记录"})
	for _, directory := range []string{"", b.directory} {
		b.directory = directory
		if text, err := b.exportText(); err != nil || !strings.HasSuffix(text, "[debug] [casting] 第一条记录\n") {
			t.Errorf("日志目录为 %q 时导出 %q（%v）", directory, text, err)
		}
	}
}

func TestLogFilesKeepRecentArchives(t *testing.T) {
	directory := t.TempDir()
	// 每次调用相当于启动一次应用；文件上限放不下第二条，每条记录都会轮转。
	run := func(messages ...string) {
		files, err := openLogFiles(directory, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			files.write(log.Record{Level: log.Info, Target: "casting", Message: message})
		}
		files.flush()
		files.file.Close()
	}
	run("一", "二", "三", "四")
	run("五")

	want := map[string]string{"ktv-casting_r00002.log": "三", "ktv-casting_r00003.log": "四", currentLog: "五"}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		_, message, _ := strings.Cut(strings.TrimSpace(string(data)), "[casting] ")
		got[entry.Name()] = message
	}
	if !maps.Equal(got, want) {
		t.Errorf("轮转后留下 %v，应为 %v", got, want)
	}
}
