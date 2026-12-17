package probe

import (
	"context"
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
