package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"karamas/core/playlist"
)

// EnterRoom 创建或查询点歌台房间，成功后由页面保存房间配置。
func (a *App) EnterRoom(ctx context.Context, args struct {
	ServerURL string `json:"serverUrl"`
	RoomID    string `json:"roomId"`
	// Mode create 或 join。
	Mode string `json:"mode"`
}) error {
	server, roomID, err := roomAddress(args.ServerURL, args.RoomID)
	if err != nil {
		return err
	}
	method, endpoint := http.MethodGet, "roomExists"
	if args.Mode == "create" {
		method, endpoint = http.MethodPost, "createRoom"
		// 页面关闭后也把房间创建完。
		ctx = context.WithoutCancel(ctx)
	}
	if err := ensureRoomAccess(ctx, server); err != nil {
		return err
	}
	server = server.JoinPath("api", endpoint)
	server.RawQuery = url.Values{"roomId": {roomID}}.Encode()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, server.String(), nil)
	if err != nil {
		return failure("NETWORK_ERROR", err.Error())
	}
	response, err := playlist.Do(request)
	if err != nil {
		return failure("NETWORK_ERROR", fmt.Sprintf("无法连接点歌台：%v", err))
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return failure("ROOM_ERROR", "点歌台请求失败：HTTP "+response.Status)
	}
	var body struct {
		Exists  *bool   `json:"exists"`
		Success *bool   `json:"success"`
		Message *string `json:"msg"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return failure("ROOM_ERROR", "点歌台返回了无效的房间信息")
	}
	if args.Mode != "create" {
		switch {
		case body.Exists == nil:
			return failure("ROOM_ERROR", "服务器不支持房间查询接口，请更新服务器")
		case !*body.Exists:
			return failure("ROOM_NOT_FOUND", "房间不存在，请先创建房间")
		}
		return nil
	}
	switch {
	case body.Success != nil && *body.Success:
		return nil
	case body.Message == nil:
		return failure("ROOM_ERROR", "服务器不支持房间创建接口，请更新服务器")
	case *body.Message == "房间已存在":
		return failure("ROOM_ERROR", "房间号已被占用，请更换房间号或选择加入房间")
	}
	return failure("ROOM_ERROR", *body.Message)
}

func isLocalIP(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// ensureRoomAccess 局域网房间也需要先取得 Android 的本地网络权限。
func ensureRoomAccess(ctx context.Context, server *url.URL) error {
	host := server.Hostname()
	local := false
	if ip := net.ParseIP(host); ip != nil {
		local = isLocalIP(ip)
	} else if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") {
		local = true
	} else if needsLocalNetworkPermission {
		// 公网域名也可能解析到局域网地址。
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		addresses, _ := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		for _, address := range addresses {
			local = local || isLocalIP(address.IP)
		}
	}
	if !local {
		return nil
	}
	return ensureNetworkAccess(ctx)
}
