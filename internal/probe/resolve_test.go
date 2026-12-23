package probe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"syscall"
	"testing"

	"linewise/internal/wire"
)

// ADR-0013：写 IPv6 地址才测 IPv6；IPv4 地址、IPv4-mapped 写法和域名都测 IPv4（域名不查 IPv6 地址）。
func TestResolveByLiteralAddress(t *testing.T) {
	ctx := context.Background()
	for host, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"2001:db8::1":          "2001:db8::1",
		"::1":                  "::1",
		"::ffff:192.0.2.1":     "192.0.2.1",
		"2606:4700:4700::1111": "2606:4700:4700::1111",
	} {
		ip, err := resolve(ctx, host)
		if err != nil || ip != netip.MustParseAddr(want) {
			t.Errorf("%s: got %v %v, want %s", host, ip, err, want)
		}
	}
	// localhost 在 /etc/hosts 里通常同时有 127.0.0.1 和 ::1：只取 IPv4
	if ip, err := resolve(ctx, "localhost"); err != nil || !ip.Is4() {
		t.Errorf("localhost: got %v %v, want IPv4", ip, err)
	}
	if _, err := resolve(ctx, "fe80::1%eth0"); err == nil {
		t.Error("带 zone 的地址应当拒绝")
	}
}

// 发 IPv6 包时报网络不可达、无路由、不支持地址族（本机没有 IPv6）记未发；其他错误记丢失；IPv4 包出错一律记丢失。
func TestSendErrRTT(t *testing.T) {
	v6 := netip.MustParseAddr("2001:db8::1")
	v4 := netip.MustParseAddr("192.0.2.1")
	wrap := func(e syscall.Errno) error {
		return &net.OpError{Op: "write", Net: "udp6", Err: os.NewSyscallError("sendto", e)}
	}
	cases := []struct {
		ip   netip.Addr
		err  error
		want float64
	}{
		{v6, wrap(syscall.ENETUNREACH), wire.RTTUnsent},
		{v6, wrap(syscall.EHOSTUNREACH), wire.RTTUnsent},
		{v6, wrap(syscall.EAFNOSUPPORT), wire.RTTUnsent},
		{v6, wrap(syscall.Errno(10051)), wire.RTTUnsent}, // Windows WSAENETUNREACH
		{v6, wrap(syscall.Errno(10065)), wire.RTTUnsent}, // Windows WSAEHOSTUNREACH
		{v6, wrap(syscall.Errno(10047)), wire.RTTUnsent}, // Windows WSAEAFNOSUPPORT
		{v6, wrap(syscall.EPERM), wire.RTTLost},
		{v6, wrap(syscall.ETIMEDOUT), wire.RTTLost},
		{v6, errors.New("i/o timeout"), wire.RTTLost},
		{v4, wrap(syscall.ENETUNREACH), wire.RTTLost},
	}
	for _, c := range cases {
		if got := sendErrRTT(c.ip, c.err); got != c.want {
			t.Errorf("%v %v: got %v want %v", c.ip, c.err, got, c.want)
		}
	}
}
