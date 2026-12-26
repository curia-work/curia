//go:build unix

package remote

import "syscall"

const openNonBlockFlag = syscall.O_NONBLOCK
