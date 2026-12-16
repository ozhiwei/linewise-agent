package route

import (
	"slices"
	"testing"

	"linewise/internal/wire"
)

func hops(spec ...string) []wire.Hop {
	var hs []wire.Hop
	for i := 0; i+1 < len(spec); i += 2 {
		hs = append(hs, wire.Hop{IP: spec[i], AS: spec[i+1], RTT: 10})
	}
	return hs
}

func TestLineSkipsUnicomProvinceAndMergesRepeats(t *testing.T) {
	h := hops("10.0.0.1", "", "1.1.1.1", "AS4808", "2.2.2.2", "AS4837", "", "", "3.3.3.3", "AS4837", "4.4.4.4", "AS2914", "5.5.5.5", "AS20473")
	if got := Line(h); !slices.Equal(got, []string{"4837", "2914", "20473"}) {
		t.Fatalf("Line = %v", got)
	}
}

func rt(ip string, line []string, reached bool) wire.Route {
	r := wire.Route{IP: ip, Line: line, Hops: hops("9.9.9.9", "AS1")}
	if reached {
		r.Hops = append(r.Hops, wire.Hop{IP: ip, AS: "AS20473", RTT: 50})
	}
	return r
}

func TestSame(t *testing.T) {
	full := rt("5.5.5.5", []string{"4837", "2914", "20473"}, true)
	cases := []struct {
		name string
		new  wire.Route
		want bool
	}{
		{"少几段算同一线路", rt("5.5.5.5", []string{"4837", "20473"}, true), true},
		{"多几段也算", rt("5.5.5.5", []string{"4837", "2914", "3356", "20473"}, true), true},
		{"换了运营商", rt("5.5.5.5", []string{"4837", "1299", "20473"}, true), false},
		{"是否经过 9929 不一致", rt("5.5.5.5", []string{"9929", "4837", "2914", "20473"}, true), false},
		{"这一轮没到达目标当作没变", rt("5.5.5.5", []string{"4837", "1299"}, false), true},
	}
	for _, c := range cases {
		if got := Same(full, c.new); got != c.want {
			t.Errorf("%s: Same = %v", c.name, got)
		}
	}
	// 上一条也没到达：没到达的新结果照常比较
	part := rt("5.5.5.5", []string{"4837"}, false)
	if Same(part, rt("5.5.5.5", []string{"1299"}, false)) {
		t.Error("两次都没到达、线路不同，应算变了")
	}
}

func TestFuller(t *testing.T) {
	old := rt("5.5.5.5", []string{"4837", "20473"}, true)
	if !Fuller(old, rt("5.5.5.5", []string{"4837", "2914", "20473"}, true)) {
		t.Error("多查到一段应算更完整")
	}
	if Fuller(old, rt("5.5.5.5", []string{"4837", "20473"}, true)) {
		t.Error("一样完整不算")
	}
	if !Fuller(rt("5.5.5.5", []string{"4837"}, false), rt("5.5.5.5", []string{"4837"}, true)) {
		t.Error("原来没到达、现在到达了应算更完整")
	}
	if Fuller(old, rt("5.5.5.5", []string{"4837", "2914", "20473"}, false)) {
		t.Error("没到达目标的不算更完整")
	}
}
