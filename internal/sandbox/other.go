//go:build !linux

package sandbox

import (
	"errors"
	"net"
	"os"
)

// Sandboxes share sockets with this process, which needs one Linux kernel.
var errLinux = errors.New("sandboxes work only on Linux in this version")

func own(os.FileInfo) bool { return true }

func Inside() int { return 125 }

func peerUID(*net.UnixConn) (int, error) { return 0, errLinux }
