package probe

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"linewise/internal/wire"
)

func TestConnect(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	open := ln.Addr().String()
	closed, _ := net.Listen("tcp4", "127.0.0.1:0")
	refusedAddr := closed.Addr().String()
	closed.Close()
	defer ln.Close()
	ctx := context.Background()
	if v := connect(ctx, open); v < 0 || v > 50 {
		t.Fatalf("open port: %v", v)
	}
	if v := connect(ctx, refusedAddr); v < 0 || v > 50 {
		t.Fatalf("refused port should count as reply: %v", v)
	}
	t0 := time.Now()
	if v := connect(ctx, "192.0.2.1:80"); v != -1 {
		t.Fatalf("TEST-NET should be lost: %v", v)
	}
	if d := time.Since(t0); d > SynWait+time.Second {
		t.Fatalf("timeout took %v", d)
	}
}

func TestTCPRound(t *testing.T) {
	if testing.Short() {
		t.Skip("一轮约 55 秒")
	}
	t.Parallel()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	lo, tn, bad := TCPAddr("127.0.0.1", port), TCPAddr("192.0.2.1", port), TCPAddr("no-such-host.invalid", port)
	r := TCP{}.Round(context.Background(), []string{lo, tn, bad, "no-port"}, time.Now(), wire.DefaultCadence)
	if _, ok := r[bad]; ok || len(r[lo]) != wire.DefaultCount || len(r) != 2 {
		t.Fatalf("%v", r)
	}
	for _, v := range r[lo] {
		if v < 0 || v > 50 {
			t.Fatalf("loopback rtt %v", r[lo])
		}
	}
	for _, v := range r[tn] {
		if v >= 0 {
			t.Fatalf("TEST-NET should be lost: %v", r[tn])
		}
	}
}

// 一轮里同时测 IPv4 和 IPv6 回环（没有 IPv6 回环时跳过）：每个包都测出建连时间。
func TestTCPRoundIPv6Loopback(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln4.Close()
	_, port, _ := net.SplitHostPort(ln4.Addr().String())
	ln6, err := net.Listen("tcp6", net.JoinHostPort("::1", port))
	if err != nil {
		t.Skip("没有 IPv6 回环:", err)
	}
	defer ln6.Close()
	cad := wire.Cadence{Step: 4, Interval: 1, Count: 3}
	hs := []string{net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("::1", port)}
	r := TCP{}.Round(context.Background(), hs, time.Now(), cad)
	for _, h := range hs {
		if len(r[h]) != cad.Count {
			t.Fatalf("%s: %v", h, r)
		}
		for _, v := range r[h] {
			if v < 0 || v > 50 {
				t.Fatalf("%s rtt %v", h, r[h])
			}
		}
	}
}

// 建连出错怎么记（规格：只有本机发 IPv6 包时立刻报的错才算未发）：
// 本机路由检查报无路由、不支持地址族记未发，不去建连；路由检查通过后建连本身的错误按 IPv4 规则，
// 被拒绝算收到，其他（含 SYN 发出后远端路由器回 ICMPv6 不可达、内核报的 EHOSTUNREACH / ENETUNREACH）都算丢失。
func TestConnectErrors(t *testing.T) {
	ctx := context.Background()
	sysErr := func(e syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", e)}
	}
	cases := []struct {
		name     string
		addr     string
		route    error
		dial     error
		want     float64
		wantDial bool
	}{
		{"IPv6 本机无路由", "[2001:db8::1]:80", sysErr(syscall.ENETUNREACH), nil, wire.RTTUnsent, false},
		{"IPv6 本机不支持地址族", "[2001:db8::1]:80", sysErr(syscall.EAFNOSUPPORT), nil, wire.RTTUnsent, false},
		{"IPv6 远端回主机不可达", "[2001:db8::1]:80", nil, sysErr(syscall.EHOSTUNREACH), wire.RTTLost, true},
		{"IPv6 远端回网络不可达", "[2001:db8::1]:80", nil, sysErr(syscall.ENETUNREACH), wire.RTTLost, true},
		{"IPv6 超时", "[2001:db8::1]:80", nil, sysErr(syscall.ETIMEDOUT), wire.RTTLost, true},
		{"IPv4 远端不可达", "192.0.2.1:80", nil, sysErr(syscall.EHOSTUNREACH), wire.RTTLost, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dialed := false
			got := dialRTT(ctx, c.addr,
				func(string) error { return c.route },
				func(context.Context, string) (net.Conn, error) { dialed = true; return nil, c.dial })
			if got != c.want || dialed != c.wantDial {
				t.Fatalf("got %v dialed=%v, want %v dialed=%v", got, dialed, c.want, c.wantDial)
			}
		})
	}
	// 被拒绝算收到
	if v := dialRTT(ctx, "[2001:db8::1]:80", func(string) error { return nil },
		func(context.Context, string) (net.Conn, error) { return nil, sysErr(syscall.ECONNREFUSED) }); v < 0 {
		t.Fatalf("refused: %v", v)
	}
}

// 建连用了 SynWait 以上（系统已经重发过 SYN）算丢失，不记成 1 秒多的延迟；被拒绝的同样按用时判断。
func TestDialRTTSynWait(t *testing.T) {
	ctx := context.Background()
	noRoute := func(string) error { return nil }
	slow := func(err error) func(context.Context, string) (net.Conn, error) {
		return func(context.Context, string) (net.Conn, error) {
			time.Sleep(SynWait + 50*time.Millisecond)
			return nil, err
		}
	}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	if v := dialRTT(ctx, "192.0.2.1:80", noRoute, slow(refused)); v != wire.RTTLost {
		t.Fatalf("slow refused: %v", v)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := net.Dialer{}
	if v := dialRTT(ctx, ln.Addr().String(), noRoute, func(ctx context.Context, a string) (net.Conn, error) {
		c, err := d.DialContext(ctx, "tcp", a)
		time.Sleep(SynWait)
		return c, err
	}); v != wire.RTTLost {
		t.Fatalf("slow connect: %v", v)
	}
}

// 连上后复位断开：对端读到的是连接被重置，而不是正常结束（本机不进 TIME_WAIT）。
func TestConnectResets(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1))
		got <- err
	}()
	if v := connect(context.Background(), ln.Addr().String()); v < 0 {
		t.Fatalf("connect: %v", v)
	}
	if err := <-got; !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("peer should see a reset, got %v", err)
	}
}
