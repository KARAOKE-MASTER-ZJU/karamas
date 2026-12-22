package dlna

import "syscall"

type socketHandle = int

// macOS 上其他投屏应用也可能在监听 1900，共享组播端口还需要 SO_REUSEPORT。
var reuseOptions = []int{syscall.SO_REUSEADDR, syscall.SO_REUSEPORT}
