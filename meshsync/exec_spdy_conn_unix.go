//go:build unix

package meshsync

import "syscall"

func shutdownSPDYConn(rawConn syscall.RawConn) {
	_ = rawConn.Control(func(fd uintptr) {
		_ = syscall.Shutdown(int(fd), syscall.SHUT_RDWR)
	})
}
