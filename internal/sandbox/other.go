//go:build !linux

package sandbox

import (
	"errors"
	"net"
)

// Sandboxes share sockets with this process, which needs one Linux kernel.
var errLinux = errors.New("sandboxes work only on Linux in this version")

func Inside() int { return 125 }

func peerUID(*net.UnixConn) (int, error) { return 0, errLinux }
