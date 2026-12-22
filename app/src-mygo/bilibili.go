package main

import (
	"context"

	"github.com/egoist/mygo"

	"karamas/core/bilibili"
)

// LoginBilibili 扫码登录，二维码通过 onQR 交给页面，成功后返回会话。
func (a *App) LoginBilibili(ctx context.Context, args struct {
	SenderBUVID string `json:"senderBuvid"`
}, onQR *mygo.Channel[string]) (*bilibili.Session, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.loginMu.Lock()
	if a.cancelLogin != nil {
		a.loginMu.Unlock()
		return nil, failure("BUSY", "已有扫码登录正在进行")
	}
	a.cancelLogin = &cancel
	a.loginMu.Unlock()
	defer func() {
		a.loginMu.Lock()
		if a.cancelLogin == &cancel {
			a.cancelLogin = nil
		}
		a.loginMu.Unlock()
	}()

	session, err := bilibili.Login(ctx, args.SenderBUVID, func(url string) { _ = onQR.Send(url) })
	if err != nil && ctx.Err() != nil {
		return nil, failure("CANCELLED", "已取消登录")
	}
	return session, withCode("BILIBILI_ERROR", err)
}

// CancelBilibiliLogin 取消当前扫码登录，不清除已保存的会话。
func (a *App) CancelBilibiliLogin() {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if a.cancelLogin != nil {
		(*a.cancelLogin)()
		a.cancelLogin = nil
	}
}

func sessionError(err error) error { return withCode("SESSION_ERROR", err) }

// LoadBilibiliSession 读取加密存储中的会话，并迁移旧明文会话。
func (a *App) LoadBilibiliSession() (*bilibili.Session, error) {
	if err := a.prepareStorage(); err != nil {
		return nil, err
	}
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	session, err := a.sessions.Load()
	if err != nil {
		return nil, sessionError(err)
	}
	bilibili.SetSession(session)
	return session, nil
}

// SaveBilibiliSession 将登录会话保存到加密文件。
func (a *App) SaveBilibiliSession(args struct {
	Session bilibili.Session `json:"session"`
}) error {
	if err := a.prepareStorage(); err != nil {
		return err
	}
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	bilibili.SetSession(&args.Session)
	return sessionError(a.sessions.Save(&args.Session))
}

// ClearBilibiliSession 清除保存的会话及当前登录状态。
func (a *App) ClearBilibiliSession() error {
	if err := a.prepareStorage(); err != nil {
		return err
	}
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	if err := a.sessions.Clear(); err != nil {
		return sessionError(err)
	}
	bilibili.SetSession(nil)
	return nil
}
