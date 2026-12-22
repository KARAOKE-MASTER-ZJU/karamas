package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"karamas/core/bilibili"
)

// newSessionStore 建立一个放好 files 的应用数据目录，文件名相对该目录。
func newSessionStore(t *testing.T, files map[string]string) *sessionStore {
	t.Helper()
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "credentials"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, directory, files)
	return &sessionStore{directory: directory}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func expectSession(t *testing.T, s *sessionStore, want *bilibili.Session) {
	t.Helper()
	// 每次用新的实例读取，相当于重启应用。
	got, err := (&sessionStore{directory: s.directory}).load()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("读到的登录会话为 %+v（%v），应为 %+v", got, err, want)
	}
}

// 已发布版本写入的文件，升级后必须仍能读取。
var publishedSession = map[string]string{
	"credentials/key.bin": "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
		"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f",
	"credentials/session.json": `{"version":1,"nonce":"AAECAwQFBgcICQoL","ciphertext":` +
		`"PCC3eKaAsWjSNfjg1IdaV6Gi6F+VFX1QGgqM4T9TNIAtMsuE36hg/Qf7HpmqvRkA12pUuGzmk+pCsNC50Ua8bnmBCPLAQWbWSQ=="}`,
}

func TestPublishedSessionIsReadable(t *testing.T) {
	expectSession(t, newSessionStore(t, publishedSession),
		&bilibili.Session{AccessToken: "token", MID: 42, ExpiresAt: new(int64(1893456000))})
}

func TestSessionSurvivesRestartUntilCleared(t *testing.T) {
	s := &sessionStore{directory: filepath.Join(t.TempDir(), "data")}
	expectSession(t, s, nil)
	for _, session := range []*bilibili.Session{
		{AccessToken: "first", MID: 1},
		{AccessToken: "second", MID: 2, ExpiresAt: new(int64(1893456000))},
	} {
		if err := s.save(session); err != nil {
			t.Fatal(err)
		}
		expectSession(t, s, session)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"", "key.bin", "session.json"} {
			info, err := os.Stat(s.path(name))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0o077 != 0 {
				t.Errorf("credentials/%s 可被其他用户访问：%v", name, info.Mode())
			}
		}
	}
	if err := s.clear(); err != nil {
		t.Fatal(err)
	}
	expectSession(t, s, nil)
}

// TODO(next-major): 与明文会话迁移一起移除。
func TestPlaintextSessionIsMigrated(t *testing.T) {
	for name, text := range map[string]string{
		"旧应用":       `{"access_token":"token","mid":42}`,
		"Python 工具": `{"code":0,"data":{"mid":42,"token_info":{"access_token":"token"}}}`,
	} {
		s := newSessionStore(t, map[string]string{"bili_session.json": text})
		// 第二次读取的是加密文件。
		for range 2 {
			expectSession(t, s, &bilibili.Session{AccessToken: "token", MID: 42})
			if exists(t, s.legacyPath()) {
				t.Errorf("%s的明文会话迁移后仍在", name)
			}
		}
	}

	// 退出登录后，未迁移的明文会话不能让用户重新登录。
	s := newSessionStore(t, map[string]string{"bili_session.json": `{"access_token":"token","mid":42}`})
	if err := s.clear(); err != nil {
		t.Fatal(err)
	}
	expectSession(t, s, nil)

	// 无法识别的文件不能删除，也不能当作没有登录。
	s = newSessionStore(t, map[string]string{"bili_session.json": `{"data":{}}`})
	expectSessionError(t, s, "SESSION_FORMAT")
	if !exists(t, s.legacyPath()) {
		t.Error("无法识别的明文会话被删除")
	}
}

func expectSessionError(t *testing.T, s *sessionStore, code string) {
	t.Helper()
	session, err := s.load()
	var failed *commandError
	if session != nil || !errors.As(err, &failed) || failed.Code != code {
		t.Errorf("读取结果为 %+v（%v），应为错误 %s", session, err, code)
	}
}

// 会话损坏时报告错误，重新登录后恢复正常。
func TestDamagedSessionNeedsLoginAgain(t *testing.T) {
	for name, damage := range map[string]struct {
		code string
		file string
		text string
	}{
		"密文被改动":   {"SESSION_FORMAT", "session.json", `{"version":1,"nonce":"AAECAwQFBgcICQoL","ciphertext":"PCC3eKaAsWjSNfjg1IdaVw=="}`},
		"随机数长度错误": {"SESSION_FORMAT", "session.json", `{"version":1,"nonce":"AAEC","ciphertext":"PCC3eKaAsWjSNfjg1IdaVw=="}`},
		"未知版本":    {"SESSION_FORMAT", "session.json", `{"version":2}`},
		"文件写到一半":  {"SESSION_FORMAT", "session.json", `{"version":1,`},
		"密钥不匹配":   {"SESSION_FORMAT", "key.bin", "abcdefghijklmnopqrstuvwxyz012345"},
		"密钥丢失":    {"STORAGE_ERROR", "key.bin", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSessionStore(t, publishedSession)
			err := os.WriteFile(s.path(damage.file), []byte(damage.text), 0o600)
			if damage.text == "" {
				err = os.Remove(s.path(damage.file))
			}
			if err != nil {
				t.Fatal(err)
			}
			expectSessionError(t, s, damage.code)
			session := &bilibili.Session{AccessToken: "again", MID: 42}
			if err := s.save(session); err != nil {
				t.Fatal(err)
			}
			expectSession(t, s, session)
		})
	}
}
