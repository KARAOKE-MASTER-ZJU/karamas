package dlna

import "syscall"

type socketHandle = syscall.Handle

var reuseOptions = []int{syscall.SO_REUSEADDR}
