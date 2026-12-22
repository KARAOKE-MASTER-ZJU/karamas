//go:build !darwin && !windows

package dlna

import "syscall"

type socketHandle = int

var reuseOptions = []int{syscall.SO_REUSEADDR}
