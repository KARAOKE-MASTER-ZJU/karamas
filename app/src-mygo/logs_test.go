package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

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
	for _, want := range []string{"crash-marker", "logs_test.go:", info.ModTime().Format(logTimeFormat)} {
		if !strings.Contains(crash, want) {
			t.Errorf("崩溃记录缺少 %q：\n%s", want, crash)
		}
	}
	if strings.Count(crash, crashSeparator) != 1 || !strings.HasSuffix(crash, crashSeparator) {
		t.Errorf("崩溃记录的结尾不正确：\n%s", crash)
	}
}
