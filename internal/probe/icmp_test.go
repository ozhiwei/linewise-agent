package probe

import (
	"context"
	"net"
	"testing"
	"time"

	"linewise/internal/wire"
)

// 用真 socket 对本机、TEST-NET 和一个解析不了的地址测一轮（Round 默认 20 个包、约 60 秒，所以只在 -short 之外跑）。
func TestRoundLoopback(t *testing.T) {
	if testing.Short() {
		t.Skip("一轮约 60 秒")
	}
	t.Parallel()
	p, err := NewPinger()
	if err != nil {
		t.Skip(err)
	}
	r := p.Round(context.Background(), []string{"127.0.0.1", "192.0.2.1", "no-such-host.invalid"}, time.Now(), wire.DefaultCadence)
	if _, ok := r["no-such-host.invalid"]; ok {
		t.Fatal("unresolvable host should be left out")
	}
	for _, v := range r["127.0.0.1"] {
		if v < 0 || v > 50 {
			t.Fatalf("loopback rtt %v", r["127.0.0.1"])
		}
	}
	for _, v := range r["192.0.2.1"] {
		if v >= 0 {
			t.Fatalf("TEST-NET should be lost: %v", r["192.0.2.1"])
		}
	}
}

// 一轮里同时测 IPv4 和 IPv6 回环（用短节奏，-short 也跑；没有 IPv6 回环时跳过）：每个包都收到回包。
func TestRoundIPv6Loopback(t *testing.T) {
	if !hasIPv6Loopback() {
		t.Skip("没有 IPv6 回环")
	}
	p, err := NewPinger()
	if err != nil {
		t.Skip(err)
	}
	cad := wire.Cadence{Step: 4, Interval: 1, Count: 3}
	for _, hosts := range [][]string{{"::1"}, {"127.0.0.1", "::1"}} {
		r := p.Round(context.Background(), hosts, time.Now(), cad)
		for _, h := range hosts {
			if len(r[h]) != cad.Count {
				t.Fatalf("%v: %v", hosts, r)
			}
			for _, v := range r[h] {
				if v < 0 || v > 50 {
					t.Fatalf("%v: %s rtt %v", hosts, h, r[h])
				}
			}
		}
	}
}

func hasIPv6Loopback() bool {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	ln.Close()
	return true
}
