//go:build !linux

package sock

import "net"

func newUDPECN(*net.UDPConn) ecnIO { return nil }
