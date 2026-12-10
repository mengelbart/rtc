//go:build linux

package sock

import (
	"encoding/binary"
	"net"
	"unsafe"

	"golang.org/x/sys/unix"
)

// udpECN reads and writes the ECN codepoints of a UDP socket as IP_TOS and IPV6_TCLASS control messages.
type udpECN struct {
	conn *net.UDPConn
	oob  [128]byte
}

// newUDPECN enables ECN reception on c. It returns nil if the socket does not support it.
func newUDPECN(c *net.UDPConn) ecnIO {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil
	}
	var err4, err6 error
	if err := raw.Control(func(fd uintptr) {
		err4 = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_RECVTOS, 1)
		err6 = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_RECVTCLASS, 1)
	}); err != nil || (err4 != nil && err6 != nil) {
		return nil
	}
	return &udpECN{conn: c}
}

func (u *udpECN) readFrom(b []byte) (int, net.Addr, uint8, error) {
	n, oobn, flags, ap, err := u.conn.ReadMsgUDPAddrPort(b, u.oob[:])
	if err != nil {
		return 0, nil, 0, err
	}
	var ecn uint8
	if flags&unix.MSG_CTRUNC == 0 {
		ecn = parseECN(u.oob[:oobn])
	}
	return n, net.UDPAddrFromAddrPort(ap), ecn, nil
}

func parseECN(oob []byte) uint8 {
	for len(oob) >= unix.CmsgLen(0) {
		h, data, rest, err := unix.ParseOneSocketControlMessage(oob)
		if err != nil {
			break
		}
		oob = rest
		switch {
		case h.Level == unix.IPPROTO_IP && h.Type == unix.IP_TOS && len(data) == 1:
			return data[0] & 0x3
		case h.Level == unix.IPPROTO_IPV6 && h.Type == unix.IPV6_TCLASS && len(data) == 4:
			return uint8(binary.NativeEndian.Uint32(data) & 0x3)
		}
	}
	return 0
}

func (u *udpECN) writeTo(b []byte, addr net.Addr, ecn uint8) (int, error) {
	ua, ok := addr.(*net.UDPAddr)
	if !ok || ecn == 0 {
		return u.conn.WriteTo(b, addr)
	}
	ap := ua.AddrPort()
	var buf [unix.SizeofCmsghdr + 8]byte
	h := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	var dataLen int
	if ap.Addr().Unmap().Is4() {
		h.Level, h.Type, dataLen = unix.IPPROTO_IP, unix.IP_TOS, 1
		buf[unix.CmsgLen(0)] = ecn
	} else {
		h.Level, h.Type, dataLen = unix.IPPROTO_IPV6, unix.IPV6_TCLASS, 4
		binary.NativeEndian.PutUint32(buf[unix.CmsgLen(0):], uint32(ecn))
	}
	h.SetLen(unix.CmsgLen(dataLen))
	n, _, err := u.conn.WriteMsgUDPAddrPort(b, buf[:unix.CmsgSpace(dataLen)], ap)
	return n, err
}
