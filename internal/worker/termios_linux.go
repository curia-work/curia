//go:build linux

package worker

import "golang.org/x/sys/unix"

const (
	workerTermiosGetReq = unix.TCGETS
	workerTermiosSetReq = unix.TCSETS
)
