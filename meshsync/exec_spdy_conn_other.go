//go:build !unix && !windows

package meshsync

import "syscall"

func shutdownSPDYConn(syscall.RawConn) {}
