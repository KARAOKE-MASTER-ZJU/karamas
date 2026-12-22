package logs

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"karamas/core/log"
)

func TestLogQueriesDoNotDiscardRecords(t *testing.T) {
	b := newBuffer(10)
	b.write(log.Record{Level: log.Info, Target: "casting", Message: "Original needle"})
	for range 4 {
		b.write(log.Record{Level: log.Debug, Target: "poll", Message: "detail"})
	}
	if page := b.Snapshot(log.Trace, "", 2); len(page.Entries) != 2 || page.Entries[1].ID != 5 || page.Total != 5 {
		t.Errorf("限制数量后得到 %+v，应为最近两条，共 5 条", page)
	}
	if page := b.Snapshot(log.Info, " NEEDLE ", 2); len(page.Entries) != 1 || page.Entries[0].ID != 1 || page.Retained != 5 {
		t.Errorf("按级别和关键字查询得到 %+v，应为第一条，留存 5 条", page)
	}
	if page := b.Snapshot(log.Trace, "[casting]", 0); page.Total != 1 {
		t.Errorf("按来源查询得到 %d 条，应为 1 条", page.Total)
	}
	if page := b.Snapshot(log.Trace, "", 0); len(page.Entries) != 5 {
		t.Errorf("查询之后剩下 %d 条，应为 5 条", len(page.Entries))
	}
}

func TestLogCapacityKeepsLatestRecords(t *testing.T) {
	b := newBuffer(3)
	ids := func() (ids []uint64) {
		for _, entry := range b.Snapshot(log.Trace, "", 0).Entries {
			ids = append(ids, entry.ID)
		}
		return ids
	}
	for range 4 {
		b.write(log.Record{Level: log.Info, Target: "casting", Message: "event"})
	}
	if got := fmt.Sprint(ids()); got != "[2 3 4]" {
		t.Errorf("超出容量后留下 %s，应为最近三条", got)
	}
	if err := b.Clear(); err != nil {
		t.Fatal(err)
	}
	if page := b.Snapshot(log.Trace, "", 0); page.Retained != 0 {
		t.Errorf("清空后仍有 %d 条", page.Retained)
	}
	// 页面按编号区分记录，清空后不能重复使用。
	b.write(log.Record{Level: log.Info, Target: "casting", Message: "event"})
	if got := fmt.Sprint(ids()); got != "[5]" {
		t.Errorf("清空后的新记录编号为 %s，应为 5", got)
	}
}

// 崩溃时来不及走普通日志，记录必须在进程退出前写进文件。
func TestCrashIsRecordedBeforeExit(t *testing.T) {
	const pathVariable = "KARAMAS_TEST_CRASH_FILE"
	if path := os.Getenv(pathVariable); path != "" {
		if err := recordCrashes(path); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { panic("crash-marker") }()
		<-done
	}

	const previous = "[2026-01-01T00:00:00Z] 之前的崩溃\n" + crashSeparator
	path := filepath.Join(t.TempDir(), crashFile)
	if err := os.WriteFile(path, []byte(previous), 0o644); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestCrashIsRecordedBeforeExit$")
	command.Env = append(os.Environ(), pathVariable+"="+path)
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("子进程没有崩溃：\n%s", output)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// 之后每次启动都会再次打开这个文件，时间只补一次。
	t.Cleanup(func() { debug.SetCrashOutput(nil, debug.CrashOptions{}) })
	for range 2 {
		if err := recordCrashes(path); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	crash, kept := strings.CutPrefix(string(data), previous)
	if !kept {
		t.Error("之前的崩溃记录被改动")
	}
	for _, want := range []string{"crash-marker", "buffer_test.go:", info.ModTime().Format(timeFormat)} {
		if !strings.Contains(crash, want) {
			t.Errorf("崩溃记录缺少 %q：\n%s", want, crash)
		}
	}
	if strings.Count(crash, crashSeparator) != 1 || !strings.HasSuffix(crash, crashSeparator) {
		t.Errorf("崩溃记录的结尾不正确：\n%s", crash)
	}
}
