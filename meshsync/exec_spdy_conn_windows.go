//go:build windows

package meshsync

import "syscall"

func shutdownSPDYConn(rawConn syscall.RawConn) {
	_ = rawConn.Control(func(fd uintptr) {
		_ = syscall.Shutdown(syscall.Handle(fd), 2)
	})
}
