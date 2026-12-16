package probe

import (
	"context"
	"testing"
)

// 用真 socket 追踪本机：第 1 跳就是目标。ping socket 和 raw socket（需要 root）两种方式都测。
func TestTraceLoopbackLinux(t *testing.T) {
	for _, raw := range []bool{false, true} {
		tr, err := newTracer(func() (hopConn, error) { return openLinux(raw) })
		if err != nil {
			t.Logf("raw=%v 打不开，跳过: %v", raw, err)
			continue
		}
		r, err := tr.Trace(context.Background(), "127.0.0.1")
		if err != nil {
			t.Fatalf("raw=%v: %v", raw, err)
		}
		if len(r.Hops) != 1 || r.Hops[0].IP != "127.0.0.1" || r.Hops[0].RTT < 0 {
			t.Fatalf("raw=%v: hops = %+v", raw, r.Hops)
		}
	}
}
