// Package wire 定义探测点和中心之间传的数据。
package wire

import (
	"encoding/json"
	"math"
)

// Pings 是每轮每个目标的包数。
const Pings = 20

// Kind 是探测方式。
const (
	ICMP = "icmp"
	TCP  = "tcp"
)

// Probe 是探测点要测的一个对象（GET /api/agent/targets 返回它的数组）：同一个 host 被多个目标引用时只测一次。
type Probe struct {
	Kind string `json:"kind"`
	Host string `json:"host"`
}

// Round 是一轮的结果：TS = 这一分钟的开始（unix 秒），RTT 按发送顺序，单位毫秒，-1 = 丢失。
type Round struct {
	Kind string    `json:"kind"`
	Host string    `json:"host"`
	TS   int64     `json:"ts"`
	RTT  []float64 `json:"rtt"`
}

// TraceEvery 是线路追踪的间隔：每个目标每这么久追踪一次，一轮里的目标在这段时间内均匀错开（任务 04）。
const TraceEvery = 3600

// Hop 是线路追踪的一跳：IP 为空 = 两个包都没回；AS 形如 "AS4837"，查不到为空；RTT 毫秒，-1 = 没有。
// JSON 里是数组 [ip, as, ms]，ms 没有时为 null（和原 trace.pl 的记录一样）。
type Hop struct {
	IP  string
	AS  string
	RTT float64
}

func (h Hop) MarshalJSON() ([]byte, error) {
	var ms any
	if h.RTT >= 0 && h.IP != "" {
		ms = math.Round(h.RTT*10) / 10
	}
	return json.Marshal([]any{h.IP, h.AS, ms})
}

func (h *Hop) UnmarshalJSON(b []byte) error {
	var a []any
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*h = Hop{RTT: -1}
	if len(a) > 0 {
		h.IP, _ = a[0].(string)
	}
	if len(a) > 1 {
		h.AS, _ = a[1].(string)
	}
	if len(a) > 2 {
		if v, ok := a[2].(float64); ok {
			h.RTT = v
		}
	}
	return nil
}

// Route 是一条线路记录：T = 发现这条线路的那次追踪的时间（复测确认的也用第一次发现的时间）；
// Prev = 这之前最近一次追踪成功的时间，换线发生在 Prev 到 T 之间（0 = 开始追踪时的第一条）；
// IP = 目标当时解析到的 IP；Line = 线路（AS 号，不带 "AS"）；Hops = 去程逐跳。
type Route struct {
	T    int64    `json:"t"`
	Prev int64    `json:"prev,omitempty"`
	IP   string   `json:"ip"`
	Line []string `json:"line"`
	Hops []Hop    `json:"hops"`
}

// Trace 是探测点对一个 host 一次追踪的上报（POST /api/agent/traces 收它的数组）：
// OK = 这次追踪成功的时间（中心据此判断追踪是否中断）；Route 只在线路变了（或同一线路查得更完整）时才有。
type Trace struct {
	Host  string `json:"host"`
	OK    int64  `json:"ok"`
	Route *Route `json:"route,omitempty"`
}
