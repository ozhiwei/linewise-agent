package probe

import (
	"context"
	"net"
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
	if d := time.Since(t0); d > Timeout+time.Second {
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
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	r := TCP{Port: port}.Round(context.Background(), []string{"127.0.0.1", "192.0.2.1", "no-such-host.invalid"}, time.Now(), wire.DefaultCadence)
	if _, ok := r["no-such-host.invalid"]; ok || len(r["127.0.0.1"]) != wire.DefaultCount {
		t.Fatalf("%v", r)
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
