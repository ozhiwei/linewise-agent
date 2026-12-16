package agent

import "testing"

func TestFailRate(t *testing.T) {
	for _, c := range []struct {
		dropped, measured int64
		want              string
	}{
		{0, 0, "0%"},             // 还没测
		{0, 1234, "0%"},          // 没丢
		{1, 1234, "0.08%"},       // 小比率保留两位小数
		{1, 1000, "0.1%"},        // 去掉末尾的 0
		{1, 1_000_000, "<0.01%"}, // 有丢弃但不到 0.01%，不显示成 0
		{1, 2, "50%"},
		{3, 3, "100%"},
	} {
		if got := FailRate(c.dropped, c.measured); got != c.want {
			t.Errorf("FailRate(%d, %d) = %q, want %q", c.dropped, c.measured, got, c.want)
		}
	}
}

func TestRoundsSummary(t *testing.T) {
	mark := func(s string) string { return "[" + s + "]" }
	s := Status{Measured: 1234, Sent: 1230, Dropped: 1}
	if got, want := s.Rounds(mark), "测了 1,234 轮：已上报 1,230，待上报 3，丢弃 [1]（失败率 [0.08%]）"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	s = Status{Measured: 60, Sent: 58}
	if got, want := s.Rounds(mark), "测了 60 轮：已上报 58，待上报 2，丢弃 0（失败率 0%）"; got != want { // 没有丢弃不标
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got, want := (Status{}).Rounds(mark), "还没测完一轮"; got != want {
		t.Errorf("got %s want %s", got, want)
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 18240: "18,240", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
}
