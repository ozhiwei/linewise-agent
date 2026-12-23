package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	"linewise/internal/probe"
	"linewise/internal/wire"
)

// fakeNet：up 里列出的地址（TCP 是 "host:端口"，ICMP 是 host）有回应，其余全丢；calls 记下每次探测的地址。
type fakeNet struct {
	up    map[string]bool
	calls [][]string
}

func (f *fakeNet) ping(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
	f.calls = append(f.calls, slices.Clone(hosts))
	out := map[string][]float64{}
	for _, h := range hosts {
		r := make([]float64, c.Count)
		for i := range r {
			r[i] = wire.RTTLost
			if f.up[h] {
				r[i] = 10
			}
		}
		out[h] = r
	}
	return out
}

func addrs(items []item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.addr)
	}
	return out
}

// 按端口列表挨个试、用第一个有回应的端口；auto 都不通而 ping 通改用 ICMP；都不通时先用第一个端口、10 分钟后再试；
// 同一个 host 写了 icmp 又是改用 ICMP 的 auto 时一轮只测一次。
func TestChooseMethods(t *testing.T) {
	f := &fakeNet{up: map[string]bool{
		"h1:80": true, "h2:443": true, "h3": true, "h6": true,
	}}
	a, err := newAgent(Config{Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: f.ping, wire.TCP: f.ping}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.setTargets(wire.DefaultCadence, []wire.Probe{
		{Kind: wire.Auto, Host: "h1"}, {Kind: wire.Auto, Host: "h2"}, {Kind: wire.Auto, Host: "h3"},
		{Kind: wire.Auto, Host: "h4"}, {Kind: wire.TCP, Host: "h5"}, {Kind: wire.ICMP, Host: "h3"},
		{Kind: wire.TCP, Host: "h6"},
	})
	// 还没选过：tcp 和 auto 都先用第一个端口
	if got := addrs(a.plan(wire.TCP)); !slices.Equal(got, []string{"h1:80", "h2:80", "h3:80", "h4:80", "h5:80", "h6:80"}) {
		t.Fatalf("before choosing: %v", got)
	}
	now := time.Unix(1_800_000_000, 0)
	a.chooseMethods(context.Background(), now)
	if got := addrs(a.plan(wire.TCP)); !slices.Equal(got, []string{"h1:80", "h2:443", "h4:80", "h5:80", "h6:80"}) {
		t.Fatalf("tcp plan: %v", got)
	}
	if got := addrs(a.plan(wire.ICMP)); !slices.Equal(got, []string{"h3"}) {
		t.Fatalf("icmp plan: %v", got)
	}
	// 只有 auto 的才去 ping：h5、h6 写的是 tcp，ping 通也不改
	if last := f.calls[len(f.calls)-1]; !slices.Equal(last, []string{"h3", "h4"}) {
		t.Fatalf("icmp check asked %v", last)
	}
	if c := a.choices["h4"]; !c.next.Equal(now.Add(recheckSoon)) || a.choices["h1"].next != now.Add(recheckEvery) {
		t.Fatalf("recheck times h4=%v h1=%v", c.next, a.choices["h1"].next)
	}

	// 没到期不重选
	f.calls = nil
	a.chooseMethods(context.Background(), now.Add(time.Minute))
	if len(f.calls) != 0 {
		t.Fatalf("rechecked too early: %v", f.calls)
	}
	// 10 分钟后只重选没回应的 h4、h5、h6；这次 h3 的 ping 也不通了，但它没到期，照旧用 ICMP
	f.up["h3"] = false
	a.chooseMethods(context.Background(), now.Add(recheckSoon))
	if want := [][]string{{"h5:80", "h6:80", "h4:80"}, {"h5:443", "h6:443", "h4:443"}, {"h4"}}; !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("soon recheck calls %v", f.calls)
	}
	// 一小时后都重选：h3 端口和 ping 都不通，沿用 ICMP
	a.chooseMethods(context.Background(), now.Add(recheckEvery))
	if a.choices["h3"].kind != wire.ICMP {
		t.Fatalf("h3 should keep icmp: %+v", a.choices["h3"])
	}

	// 端口列表变了马上重选：h2 的 443 不在列表里了
	f.calls = nil
	a.setPorts([]int{8080})
	f.up["h2:8080"] = true
	a.chooseMethods(context.Background(), now.Add(recheckEvery+time.Minute))
	if got := addrs(a.plan(wire.TCP)); !slices.Equal(got, []string{"h1:8080", "h2:8080", "h4:8080", "h5:8080", "h6:8080"}) {
		t.Fatalf("after port change: %v", got)
	}
}

// 一轮的上报按实际用的方式和端口记，host 不带端口。
func TestRoundReportsPort(t *testing.T) {
	f := &fakeNet{up: map[string]bool{probe.TCPAddr("2001:db8::1", 443): true}}
	a, err := newAgent(Config{Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: f.ping, wire.TCP: f.ping}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.setTargets(wire.DefaultCadence, []wire.Probe{{Kind: wire.Auto, Host: "2001:db8::1"}})
	a.setPorts([]int{80, 443})
	a.chooseMethods(context.Background(), time.Now())
	start := time.Now().Truncate(time.Minute)
	a.round(context.Background(), wire.TCP, start, wire.DefaultCadence)
	fs := spooled(a.Spool, nil)
	if len(fs) != 1 {
		t.Fatalf("spool %v", fs)
	}
	rs, err := readGz[wire.Round](fs[0])
	if err != nil || len(rs) != 1 || rs[0].Kind != wire.TCP || rs[0].Host != "2001:db8::1" || rs[0].Port != 443 || rs[0].RTT[0] != 10 {
		t.Fatalf("%+v %v", rs, err)
	}
}
