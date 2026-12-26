//go:build unix

package llmshim

import "syscall"

const (
	openNoFollowFlags = syscall.O_NOFOLLOW
	openReadSafeFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
)
