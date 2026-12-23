package probe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

// Linux：优先用 ping socket（ID 由内核分配；路由器回的超时从错误队列 IP_RECVERR / IPV6_RECVERR 里取，和 ping -t 同一条路），
// 不行再用 raw socket（ID 固定为进程号 + 1，和丢包探测的进程号区分开）。IPv6 用 hop limit 代替 TTL。
func NewTracer() (*Tracer, error) {
	return newTracer(func(v6 bool) (hopConn, error) {
		c, err := openLinux(false, v6)
		if err != nil {
			c, err = openLinux(true, v6)
		}
		if err != nil {
			return nil, fmt.Errorf("线路追踪打不开 ICMP socket（需要 net.ipv4.ping_group_range 包含当前用户，或 root / CAP_NET_RAW）: %w", err)
		}
		return c, nil
	})
}

type linuxConn struct {
	fd  int
	raw bool
	v6  bool
	id  int
	buf []byte
	oob []byte
}

func openLinux(raw, v6 bool) (hopConn, error) {
	typ := unix.SOCK_DGRAM
	if raw {
		typ = unix.SOCK_RAW
	}
	family, proto, level, recverr := unix.AF_INET, unix.IPPROTO_ICMP, unix.IPPROTO_IP, unix.IP_RECVERR
	if v6 {
		family, proto, level, recverr = unix.AF_INET6, unix.IPPROTO_ICMPV6, unix.IPPROTO_IPV6, unix.IPV6_RECVERR
	}
	fd, err := unix.Socket(family, typ|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, proto)
	if err != nil {
		return nil, err
	}
	c := &linuxConn{fd: fd, raw: raw, v6: v6, id: (os.Getpid() + 1) & 0xffff, buf: make([]byte, 1500), oob: make([]byte, 512)}
	if !raw {
		if err := unix.SetsockoptInt(fd, level, recverr, 1); err != nil {
			unix.Close(fd)
			return nil, err
		}
	}
	return c, nil
}

func (c *linuxConn) close() { unix.Close(c.fd) }

func (c *linuxConn) send(ip netip.Addr, ttl, seq int) error {
	echo := &icmp.Echo{ID: c.id, Seq: seq, Data: payload}
	if c.v6 {
		if err := unix.SetsockoptInt(c.fd, unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS, ttl); err != nil {
			return err
		}
		// 校验和由内核算（IPv6 的 ICMP socket 都是这样）
		b, _ := (&icmp.Message{Type: ipv6.ICMPTypeEchoRequest, Body: echo}).Marshal(nil)
		return unix.Sendto(c.fd, b, 0, &unix.SockaddrInet6{Addr: ip.As16()})
	}
	if err := unix.SetsockoptInt(c.fd, unix.IPPROTO_IP, unix.IP_TTL, ttl); err != nil {
		return err
	}
	b, _ := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: echo}).Marshal(nil)
	return unix.Sendto(c.fd, b, 0, &unix.SockaddrInet4{Addr: ip.As4()})
}

func (c *linuxConn) recv(deadline time.Time) (hopReply, bool) {
	for {
		ms := int(time.Until(deadline) / time.Millisecond)
		if ms < 0 {
			ms = 0
		}
		pfd := []unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(pfd, ms)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			return hopReply{}, false
		}
		if pfd[0].Revents&unix.POLLERR != 0 && !c.raw {
			if r, ok := c.readErr(); ok {
				return r, true
			}
		}
		if pfd[0].Revents&unix.POLLIN != 0 {
			if r, ok := c.read(); ok {
				return r, true
			}
		}
		if !time.Now().Before(deadline) {
			return hopReply{}, false
		}
	}
}

// read 读一个普通回包，回应者就是发件地址。
func (c *linuxConn) read() (hopReply, bool) {
	n, sa, err := unix.Recvfrom(c.fd, c.buf, unix.MSG_DONTWAIT)
	at := time.Now()
	if err != nil {
		return hopReply{}, false
	}
	var from netip.Addr
	switch sa := sa.(type) {
	case *unix.SockaddrInet4:
		from = netip.AddrFrom4(sa.Addr)
	case *unix.SockaddrInet6:
		from = netip.AddrFrom16(sa.Addr)
	default:
		return hopReply{}, false
	}
	seq, ok := parseReply(c.buf[:n], c.raw, c.v6, c.id)
	if !ok {
		return hopReply{}, false
	}
	return hopReply{seq: seq, from: from, at: at}, true
}

// parseReply 认一个普通回包是不是自己的、是第几个包：
// ping socket 只收到目标的 Echo Reply（没有 IP 头，ID 由内核对好）；
// raw socket 收到任何 ICMP（IPv4 带 IP 头，IPv6 不带），要认 Echo Reply 或带着自己 Echo 的超时 / 不可达，再对 ID。
func parseReply(b []byte, raw, v6 bool, id int) (seq int, ok bool) {
	reply, request, exceeded, unreach := byte(0), byte(8), byte(11), byte(3)
	if v6 {
		reply, request, exceeded, unreach = 129, 128, 3, 1
	}
	if raw && !v6 {
		b = stripIP(b)
	}
	if len(b) < 8 {
		return 0, false
	}
	switch {
	case b[0] == reply:
	case raw && (b[0] == exceeded || b[0] == unreach): // 里面带着原来那个包的 IP 头 + 至少前 8 字节
		if v6 {
			b = stripIP6(b[8:])
		} else {
			b = stripIP(b[8:])
		}
		if len(b) < 8 || b[0] != request {
			return 0, false
		}
	default:
		return 0, false
	}
	if raw && int(binary.BigEndian.Uint16(b[4:6])) != id {
		return 0, false
	}
	return int(binary.BigEndian.Uint16(b[6:8])), true
}

// readErr 从 ping socket 的错误队列读一个超时 / 不可达：数据是原来发出去的 Echo，控制信息里有回应者的地址。
func (c *linuxConn) readErr() (hopReply, bool) {
	n, oobn, _, _, err := unix.Recvmsg(c.fd, c.buf, c.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
	at := time.Now()
	if err != nil || n < 8 {
		return hopReply{}, false
	}
	msgs, err := unix.ParseSocketControlMessage(c.oob[:oobn])
	if err != nil {
		return hopReply{}, false
	}
	for _, m := range msgs {
		if from, ok := parseErrQueue(m.Header.Level, m.Header.Type, m.Data); ok {
			return hopReply{seq: int(binary.BigEndian.Uint16(c.buf[6:8])), from: from, at: at}, true
		}
	}
	return hopReply{}, false
}

// parseErrQueue 从错误队列的一条控制信息里取超时 / 不可达的回应者地址。
// 数据是 sock_extended_err（errno u32, origin u8, type u8, code u8, pad u8, info u32, data u32），后面跟回应者的
// sockaddr_in（地址 @4）或 sockaddr_in6（地址 @8）。
func parseErrQueue(level, typ int32, d []byte) (netip.Addr, bool) {
	switch {
	case level == unix.IPPROTO_IP && typ == unix.IP_RECVERR:
		if len(d) < 16+8 || d[4] != unix.SO_EE_ORIGIN_ICMP || (d[5] != 11 && d[5] != 3) {
			return netip.Addr{}, false
		}
		return netip.AddrFrom4([4]byte(d[20:24])), true
	case level == unix.IPPROTO_IPV6 && typ == unix.IPV6_RECVERR:
		if len(d) < 16+24 || d[4] != unix.SO_EE_ORIGIN_ICMP6 || (d[5] != 3 && d[5] != 1) {
			return netip.Addr{}, false
		}
		return netip.AddrFrom16([16]byte(d[24:40])), true
	}
	return netip.Addr{}, false
}

// stripIP 去掉 IPv4 头。
func stripIP(b []byte) []byte {
	if len(b) < 20 {
		return nil
	}
	l := int(b[0]&0x0f) * 4
	if l < 20 || len(b) < l {
		return nil
	}
	return b[l:]
}

// stripIP6 去掉 IPv6 固定头（40 字节）；下一个头不是 ICMPv6（有扩展头）就不认。
func stripIP6(b []byte) []byte {
	if len(b) < 40 || b[0]>>4 != 6 || b[6] != 58 {
		return nil
	}
	return b[40:]
}
