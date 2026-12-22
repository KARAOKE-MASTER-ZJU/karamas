module karamas

go 1.27.3

// Go 工具不扫描前端依赖和 Rust 构建产物。
ignore (
	./app/node_modules
	./node_modules
	./target
)
