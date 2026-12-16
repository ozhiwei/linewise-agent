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
	"golang.org/x/sys/unix"
)

// Linux：优先用 ping socket（ID 由内核分配；路由器回的 TTL 超时从错误队列 IP_RECVERR 里取，和 ping -t 同一条路），
// 不行再用 raw socket（ID 固定为进程号 + 1，和丢包探测的进程号区分开）。
func NewTracer() (*Tracer, error) {
	return newTracer(func() (hopConn, error) {
		c, err := openLinux(false)
		if err != nil {
			c, err = openLinux(true)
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
	id  int
	buf []byte
	oob []byte
}

func openLinux(raw bool) (hopConn, error) {
	typ := unix.SOCK_DGRAM
	if raw {
		typ = unix.SOCK_RAW
	}
	fd, err := unix.Socket(unix.AF_INET, typ|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.IPPROTO_ICMP)
	if err != nil {
		return nil, err
	}
	c := &linuxConn{fd: fd, raw: raw, id: (os.Getpid() + 1) & 0xffff, buf: make([]byte, 1500), oob: make([]byte, 512)}
	if !raw {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVERR, 1); err != nil {
			unix.Close(fd)
			return nil, err
		}
	}
	return c, nil
}

func (c *linuxConn) close() { unix.Close(c.fd) }

func (c *linuxConn) send(ip netip.Addr, ttl, seq int) error {
	if err := unix.SetsockoptInt(c.fd, unix.IPPROTO_IP, unix.IP_TTL, ttl); err != nil {
		return err
	}
	b, _ := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: c.id, Seq: seq, Data: payload}}).Marshal(nil)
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

// read 读一个普通回包：ping socket 是目标的 Echo Reply（没有 IP 头）；raw socket 是带 IP 头的任何 ICMP，要自己认 ID。
func (c *linuxConn) read() (hopReply, bool) {
	n, from, err := unix.Recvfrom(c.fd, c.buf, unix.MSG_DONTWAIT)
	at := time.Now()
	sa, ok := from.(*unix.SockaddrInet4)
	if err != nil || !ok {
		return hopReply{}, false
	}
	b := c.buf[:n]
	if c.raw {
		b = stripIP(b)
		if len(b) < 8 {
			return hopReply{}, false
		}
		switch b[0] {
		case 0: // Echo Reply
		case 3, 11: // 目标不可达、TTL 超时：里面带着原来那个包的 IP 头 + 前 8 字节
			b = stripIP(b[8:])
			if len(b) < 8 || b[0] != 8 {
				return hopReply{}, false
			}
		default:
			return hopReply{}, false
		}
		if int(binary.BigEndian.Uint16(b[4:6])) != c.id {
			return hopReply{}, false
		}
	} else if len(b) < 8 || b[0] != 0 {
		return hopReply{}, false
	}
	return hopReply{seq: int(binary.BigEndian.Uint16(b[6:8])), from: netip.AddrFrom4(sa.Addr), at: at}, true
}

// readErr 从 ping socket 的错误队列读一个 TTL 超时 / 不可达：数据是原来发出去的 Echo，控制信息里有回应者的地址。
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
		// sock_extended_err：errno u32, origin u8, type u8, code u8, pad u8, info u32, data u32；后面跟回应者的 sockaddr_in
		d := m.Data
		if m.Header.Level != unix.IPPROTO_IP || m.Header.Type != unix.IP_RECVERR || len(d) < 16+8 {
			continue
		}
		if d[4] != unix.SO_EE_ORIGIN_ICMP || (d[5] != 11 && d[5] != 3) {
			continue
		}
		from := netip.AddrFrom4([4]byte(d[20:24]))
		return hopReply{seq: int(binary.BigEndian.Uint16(c.buf[6:8])), from: from, at: at}, true
	}
	return hopReply{}, false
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
