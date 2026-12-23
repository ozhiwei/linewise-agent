package wire

import (
	"encoding/json"
	"math"
	"net/netip"
	"testing"
)

func TestCadenceDefaultsAndConstants(t *testing.T) {
	if DefaultStep != 60 || DefaultInterval != 3.0 || DefaultCount != 20 {
		t.Fatalf("默认常量不对: step=%d interval=%v count=%d", DefaultStep, DefaultInterval, DefaultCount)
	}
	if DefaultCadence != (Cadence{Step: 60, Interval: 3.0, Count: 20}) {
		t.Fatalf("DefaultCadence = %+v", DefaultCadence)
	}
	if err := DefaultCadence.Validate(); err != nil {
		t.Fatalf("默认节奏应合法: %v", err)
	}
	if RTTLost != -1.0 || RTTUnsent != -2.0 {
		t.Fatalf("RTT 哨兵值不对: lost=%v unsent=%v", RTTLost, RTTUnsent)
	}
}

func TestCadenceIntervalMS(t *testing.T) {
	cases := []struct {
		interval float64
		want     uint32
	}{
		{1.0, 1000},
		{2.8, 2800},
		{3.0, 3000},
		{1.25, 1250},
		{1.0004, 1000},
		{1.0006, 1001},
		{3.3334, 3333},
		{3.3335, 3334},
	}
	for _, tc := range cases {
		c := Cadence{Step: 60, Interval: tc.interval, Count: 1}
		if got := c.IntervalMS(); got != tc.want {
			t.Errorf("IntervalMS(%v) = %d, want %d", tc.interval, got, tc.want)
		}
	}
}

func TestCadenceValidateValid(t *testing.T) {
	valid := []struct {
		name string
		c    Cadence
	}{
		{"默认 60/3/20", Cadence{Step: 60, Interval: 3, Count: 20}},
		{"高频 60/1/60", Cadence{Step: 60, Interval: 1, Count: 60}},
		{"小数间隔 60/2.8/20", Cadence{Step: 60, Interval: 2.8, Count: 20}},
		{"小数边界 60/1.5/40", Cadence{Step: 60, Interval: 1.5, Count: 40}},
		{"短轮长小数 10/1.5/7", Cadence{Step: 10, Interval: 1.5, Count: 7}},
		{"长轮长一串包 300/5/10", Cadence{Step: 300, Interval: 5, Count: 10}},
		{"最小合法 1/1/1", Cadence{Step: 1, Interval: 1, Count: 1}},
		{"整小时单包 3600/3600/1", Cadence{Step: 3600, Interval: 3600, Count: 1}},
		{"整小时满包 3600/1/3600", Cadence{Step: 3600, Interval: 1, Count: 3600}},
		{"毫秒取整恰好小于轮长 10/3.3334/4", Cadence{Step: 10, Interval: 3.3334, Count: 4}},
	}
	for _, tc := range valid {
		if err := tc.c.Validate(); err != nil {
			t.Errorf("%s (%+v) 应合法，但返回错误: %v", tc.name, tc.c, err)
		}
	}
}

func TestCadenceValidateInvalid(t *testing.T) {
	invalid := []struct {
		name string
		c    Cadence
	}{
		{"轮长为 0", Cadence{Step: 0, Interval: 3, Count: 20}},
		{"轮长为负", Cadence{Step: -60, Interval: 3, Count: 20}},
		{"轮长不整除 3600 (7)", Cadence{Step: 7, Interval: 1, Count: 1}},
		{"轮长不整除 3600 (42)", Cadence{Step: 42, Interval: 3, Count: 10}},
		{"轮长不整除 3600 (70)", Cadence{Step: 70, Interval: 1, Count: 1}},
		{"轮长超过 3600", Cadence{Step: 7200, Interval: 1, Count: 1}},
		{"包间隔为 0", Cadence{Step: 60, Interval: 0, Count: 1}},
		{"包间隔为负", Cadence{Step: 60, Interval: -1, Count: 1}},
		{"包间隔小于 1 (0.9)", Cadence{Step: 60, Interval: 0.9, Count: 1}},
		{"包间隔略小于 1 (0.9999)", Cadence{Step: 60, Interval: 0.9999, Count: 1}},
		{"包间隔 NaN", Cadence{Step: 60, Interval: math.NaN(), Count: 1}},
		{"包间隔 +Inf", Cadence{Step: 60, Interval: math.Inf(1), Count: 1}},
		{"包间隔 -Inf", Cadence{Step: 60, Interval: math.Inf(-1), Count: 1}},
		{"包间隔超出 uint32 毫秒上限", Cadence{Step: 60, Interval: 5e6, Count: 1}},
		{"每轮包数为 0", Cadence{Step: 60, Interval: 3, Count: 0}},
		{"每轮包数为负", Cadence{Step: 60, Interval: 3, Count: -5}},
		{"尾包恰好落在下一轮 60/1/61", Cadence{Step: 60, Interval: 1, Count: 61}},
		{"尾包恰好落在下一轮 60/3/21", Cadence{Step: 60, Interval: 3, Count: 21}},
		{"小数尾包恰好落在下一轮 60/1.5/41", Cadence{Step: 60, Interval: 1.5, Count: 41}},
		{"短轮长小数越界 10/1.5/8", Cadence{Step: 10, Interval: 1.5, Count: 8}},
		{"毫秒取整超过轮长 10/3.3335/4", Cadence{Step: 10, Interval: 3.3335, Count: 4}},
		{"整小时多一包 3600/1/3601", Cadence{Step: 3600, Interval: 1, Count: 3601}},
		{"极大包数防溢出", Cadence{Step: 60, Interval: 1, Count: math.MaxInt}},
		{"极大包间隔防溢出", Cadence{Step: 60, Interval: 1e18, Count: 2}},
	}
	for _, tc := range invalid {
		if err := tc.c.Validate(); err == nil {
			t.Errorf("%s (%+v) 应被拒绝，但返回 nil", tc.name, tc.c)
		}
	}
}

func TestRoundJSONWithCadenceAndSentinels(t *testing.T) {
	in := Round{
		Kind:     ICMP,
		Host:     "1.1.1.1",
		TS:       1796860800,
		Step:     60,
		Interval: 1.5,
		RTT:      []float64{12.3, RTTLost, RTTUnsent},
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Round
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Step != 60 || out.Interval != 1.5 || len(out.RTT) != 3 ||
		out.RTT[0] != 12.3 || out.RTT[1] != -1 || out.RTT[2] != -2 {
		t.Fatalf("round-trip mismatch: %+v (json: %s)", out, b)
	}
}

// ADR-0013：只有写成 IPv6 地址的目标测 IPv6；IPv4 地址、IPv4-mapped 写法和域名都测 IPv4。
func TestIsIPv6Target(t *testing.T) {
	for host, want := range map[string]bool{
		"2606:4700:4700::1111": true,
		"::1":                  true,
		"192.0.2.1":            false,
		"::ffff:192.0.2.1":     false,
		"example.com":          false,
		"localhost":            false,
	} {
		if got := IsIPv6Target(host); got != want {
			t.Errorf("%s: got %v want %v", host, got, want)
		}
	}
	if a, ok := TargetAddr("::ffff:192.0.2.1"); !ok || a != netip.MustParseAddr("192.0.2.1") {
		t.Errorf("IPv4-mapped 应还原成 IPv4: %v %v", a, ok)
	}
	if _, ok := TargetAddr("example.com"); ok {
		t.Error("域名不是地址字面量")
	}
}
