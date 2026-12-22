package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/egoist/mygo"

	"karamas/core/engine"
	"karamas/core/playlist"
)

// commandError 命令返回给页面的错误，code 供页面区分处理方式。
type commandError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *commandError) Error() string { return e.Message }

func failure(code, message string) error { return &commandError{code, message} }

// withCode 为没有错误码的错误补上 code，已有错误码的保持原样。
func withCode(code string, err error) error {
	var known *commandError
	var room *playlist.Error
	if err == nil || errors.As(err, &known) || errors.As(err, &room) {
		return err
	}
	return failure(code, err.Error())
}

// encodeErrors 把错误编码成 {code, message}。MyGO 只向页面传递错误文本，由 platform.ts 解码。
func encodeErrors(ctx context.Context, _ mygo.CallInfo, next func(context.Context) (any, error)) (any, error) {
	result, err := next(ctx)
	if err == nil {
		return result, nil
	}
	encoded := commandError{"CORE_ERROR", err.Error()}
	var known *commandError
	var room *playlist.Error
	switch {
	case errors.As(err, &known):
		encoded = *known
	case errors.As(err, &room):
		encoded = commandError{room.Code, room.Message}
	case errors.Is(err, engine.ErrNotConnected):
		encoded.Code = "NOT_CONNECTED"
	case errors.Is(err, context.Canceled):
		encoded.Code = "CANCELLED"
	}
	text, _ := json.Marshal(encoded)
	return nil, errors.New(string(text))
}
