// Package sessions 把 B 站登录会话加密保存在应用数据目录。
package sessions

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"

	"karamas/core/bilibili"
	"karamas/core/log"
)

// sessionAAD 加密会话的附加认证数据，与已发布版本的文件格式一致。
var sessionAAD = []byte("karamas.bilibili.session.v1")

var logger = log.New("APP")

// Store 应用数据目录里的登录会话，不能并发使用。
type Store struct {
	directory string
}

// New 使用 directory 作为应用数据目录，保存时才创建其中的文件。
func New(directory string) *Store { return &Store{directory} }

type encryptedSession struct {
	Version    int    `json:"version"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

var errInvalidSession = errors.New("保存的登录会话无法解密，请重新扫码登录。")

func (s *Store) path(name string) string {
	return filepath.Join(s.directory, "credentials", name)
}

func decodeSession(data []byte) (*bilibili.Session, error) {
	session := new(bilibili.Session)
	if json.Unmarshal(data, session) != nil {
		return nil, errors.New("保存的登录会话格式无效，请重新登录。")
	}
	if session.AccessToken == "" {
		return nil, errors.New("登录凭据为空，请重新登录。")
	}
	return session, nil
}

// Load 读取保存的会话，没有登录时返回 nil；旧版本的明文会话先迁入加密存储。
func (s *Store) Load() (*bilibili.Session, error) {
	session, err := s.read()
	if err != nil {
		return nil, err
	}
	if session != nil {
		return session, s.removeLegacy()
	}
	// TODO(next-major): 下次主版本更新移除明文会话迁移，仅保留加密会话读取。
	session, err = s.readLegacy()
	if err != nil || session == nil {
		return nil, err
	}
	if err := s.Save(session); err != nil {
		return nil, err
	}
	logger.Infof("[Bilibili] 旧会话已迁入加密存储，明文文件已删除")
	return session, nil
}

// Clear 删除保存的会话。
func (s *Store) Clear() error {
	// 退出时一并清理迁移源。
	if err := s.removeLegacy(); err != nil {
		return err
	}
	if err := os.Remove(s.path("session.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("无法删除登录会话，请检查应用数据目录的权限。")
	}
	return nil
}

func (s *Store) read() (*bilibili.Session, error) {
	data, err := os.ReadFile(s.path("session.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("无法读取登录会话，请检查应用数据目录的权限。")
	}
	var envelope encryptedSession
	if json.Unmarshal(data, &envelope) != nil || envelope.Version != 1 {
		return nil, errInvalidSession
	}
	aead, err := s.cipher(false)
	if err != nil {
		return nil, err
	}
	if len(envelope.Nonce) != aead.NonceSize() {
		return nil, errInvalidSession
	}
	plaintext, err := aead.Open(nil, envelope.Nonce, envelope.Ciphertext, sessionAAD)
	if err != nil {
		return nil, errInvalidSession
	}
	return decodeSession(plaintext)
}

// Save 加密保存并读回校验，成功后删除旧明文文件。
func (s *Store) Save(session *bilibili.Session) error {
	directory := s.path("")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return errors.New("无法创建会话目录，请检查应用数据目录的权限。")
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return errors.New("无法设置会话目录权限。")
	}
	aead, err := s.cipher(true)
	if err != nil {
		return err
	}
	plaintext, err := json.Marshal(session)
	if err != nil {
		return errors.New("无法编码登录会话。")
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	data, err := json.Marshal(encryptedSession{1, nonce, aead.Seal(nil, nonce, plaintext, sessionAAD)})
	if err != nil {
		return errors.New("无法编码加密会话。")
	}
	if err := writePrivate(s.path("session.json"), data); err != nil {
		return errors.New("无法保存登录会话，请检查应用数据目录的权限。")
	}
	if saved, err := s.read(); err != nil || !reflect.DeepEqual(saved, session) {
		return errors.New("登录会话写入后校验失败，请重试。")
	}
	return s.removeLegacy()
}

func (s *Store) cipher(create bool) (cipher.AEAD, error) {
	key, err := os.ReadFile(s.path("key.bin"))
	switch {
	case errors.Is(err, fs.ErrNotExist) && !create:
		return nil, errors.New("登录密钥丢失，请重新扫码登录。")
	case errors.Is(err, fs.ErrNotExist):
		key = make([]byte, 32)
		rand.Read(key)
		if err := writePrivate(s.path("key.bin"), key); err != nil {
			return nil, errors.New("无法保存登录密钥，请检查应用数据目录的权限。")
		}
	case err != nil:
		return nil, errors.New("无法读取登录密钥，请检查应用数据目录的权限。")
	case len(key) != 32:
		return nil, errors.New("登录密钥格式无效。")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("无法初始化会话加密。")
	}
	return cipher.NewGCM(block)
}

// writePrivate 原子写入仅当前用户可读的文件。
func writePrivate(path string, data []byte) error {
	// os.CreateTemp 创建的文件权限为 0600。
	file, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (s *Store) legacyPath() string { return filepath.Join(s.directory, "bili_session.json") }

// readLegacy 读取旧应用和历史 Python 工具保存的明文会话。
func (s *Store) readLegacy() (*bilibili.Session, error) {
	data, err := os.ReadFile(s.legacyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("无法读取旧登录会话，请检查应用数据目录的权限。")
	}
	if session, err := decodeSession(data); err == nil {
		return session, nil
	}
	var python struct {
		Data struct {
			MID   uint64 `json:"mid"`
			Token struct {
				AccessToken string `json:"access_token"`
			} `json:"token_info"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &python) != nil || python.Data.Token.AccessToken == "" || python.Data.MID == 0 {
		return nil, errors.New("旧登录会话格式无效，请重新登录。")
	}
	return &bilibili.Session{AccessToken: python.Data.Token.AccessToken, MID: python.Data.MID}, nil
}

func (s *Store) removeLegacy() error {
	if err := os.Remove(s.legacyPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("无法删除旧明文会话，请检查应用数据目录的权限。")
	}
	return nil
}
