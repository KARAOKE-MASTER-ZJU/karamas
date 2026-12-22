module karamas

go 1.27.3

// Go 工具不扫描前端依赖和 Rust 构建产物。
ignore (
	./app/node_modules
	./node_modules
	./target
)

require (
	github.com/coder/websocket v1.8.17
	github.com/ebitengine/purego v0.11.1
	github.com/egoist/mygo v1.0.0-beta.14
	golang.org/x/mod v0.41.0
)

require (
	github.com/cloudflare/circl v1.6.2 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/image v0.46.0 // indirect
	golang.org/x/net v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)
