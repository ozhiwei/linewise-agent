// Package wire 定义探测点和中心之间传的数据。
package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
)

const (
	DefaultStep     = 60  // 秒，默认轮长
	DefaultInterval = 3.0 // 秒，默认包间隔
	DefaultCount    = 20  // 默认每轮包数

	RTTLost   = -1.0 // 超时或发包失败
	RTTUnsent = -2.0 // 到下一轮开始时未发出
)

// Cadence 是单个探测点的测量节奏。
type Cadence struct {
	Step     int     `json:"step"`     // 轮长（秒），正整数且整除 3600
	Interval float64 `json:"interval"` // 包间隔（秒），有限数且 >= 1
	Count    int     `json:"count"`    // 每轮包数，正整数 >= 1
}

// DefaultCadence 是探测点的默认测量节奏（60 秒轮长、3 秒包间隔、每轮 20 包）。
var DefaultCadence = Cadence{Step: DefaultStep, Interval: DefaultInterval, Count: DefaultCount}

// IntervalMS 返回包间隔的毫秒整数值（四舍五入，避免浮点精度毛刺）。
func (c Cadence) IntervalMS() uint32 {
	if math.IsNaN(c.Interval) || math.IsInf(c.Interval, 0) || c.Interval <= 0 {
		return 0
	}
	ms := math.Round(c.Interval * 1000)
	if ms >= float64(math.MaxUint32) {
		return math.MaxUint32
	}
	return uint32(ms)
}

// Validate 校验测量节奏是否合法（默认中文错误）。
func (c Cadence) Validate() error {
	return c.ValidateLang(false)
}

// ValidateLang 按指定语言校验测量节奏是否合法：
// 1) step > 0 && 3600%step == 0
// 2) interval 有限且 >= 1（毫秒值不超出 uint32）
// 3) count >= 1
// 4) (count-1) * intervalMS < step * 1000（按毫秒整数化判定，与槽位文件一致）
func (c Cadence) ValidateLang(en bool) error {
	if c.Step <= 0 || 3600%c.Step != 0 {
		if en {
			return fmt.Errorf("round length must be a positive integer dividing 3600s (got %d)", c.Step)
		}
		return fmt.Errorf("轮长必须是正整数且整除 3600 秒（当前 %d）", c.Step)
	}
	if math.IsNaN(c.Interval) || math.IsInf(c.Interval, 0) || c.Interval < 1 {
		if en {
			return errors.New("packet interval must be a finite number >= 1s")
		}
		return errors.New("包间隔必须是不少于 1 秒的有限数值")
	}
	msF := math.Round(c.Interval * 1000)
	if msF > math.MaxUint32 {
		if en {
			return errors.New("packet interval is too large")
		}
		return errors.New("包间隔过大")
	}
	if c.Count < 1 {
		if en {
			return fmt.Errorf("packets per round must be a positive integer (got %d)", c.Count)
		}
		return fmt.Errorf("每轮包数必须是正整数（当前 %d）", c.Count)
	}
	ivMS := int64(uint32(msF))
	stepMS := int64(c.Step) * 1000
	if c.Count > 1 && int64(c.Count-1) > (stepMS-1)/ivMS {
		if en {
			return fmt.Errorf("(packets per round - 1) × packet interval must be less than round length (got %d × %gs >= %ds)", c.Count, c.Interval, c.Step)
		}
		return fmt.Errorf("（每轮包数 - 1）× 包间隔 必须小于轮长（当前 %d 包 × %g 秒 >= %d 秒）", c.Count, c.Interval, c.Step)
	}
	return nil
}

// Kind 是探测方式（ADR-0014）：ICMP = ping；TCP = 按端口列表选一个有回应的端口建连计时；
// Auto = 优先 TCP，端口列表里的端口都不回应而 ping 有回应时改用 ICMP。
// Auto 只是清单里的写法和下发给探测点的选择规则，上报和存储都按实际用的 ICMP 或 TCP。
const (
	ICMP = "icmp"
	TCP  = "tcp"
	Auto = "auto"
)

// DefaultTCPPorts 是中心没设置时的 TCP 端口列表：按顺序试，用第一个有回应（连上或被拒绝）的端口。
var DefaultTCPPorts = []int{80, 443}

// Probe 是探测点要测的一个对象：同一个 host 被多个目标引用时只测一次。
type Probe struct {
	Kind string `json:"kind"`
	Host string `json:"host"`
}

// VersionHeader 是探测点请求中心时带上自己探测点版本（internal/version，本地开发构建是 dev）的请求头；
// 中心按它决定是否下发 IPv6 目标，老中心不认这个头、照常工作。
const VersionHeader = "X-Linewise-Version"

// TargetsResp 是 GET /api/agent/targets 的返回：当前探测点的测量节奏、目标列表和 TCP 端口列表。
// 只给能用 Auto 的探测点发 Ports（老探测点 TCP 固定用 80，收到也不认）；没有 Ports 时用 DefaultTCPPorts。
type TargetsResp struct {
	Cadence Cadence `json:"cadence"`
	Targets []Probe `json:"targets"`
	Ports   []int   `json:"ports,omitempty"`
}

// Round 是一轮的结果：TS = 这一轮的开始（unix 秒），Step = 轮长（秒），Interval = 包间隔（秒），
// RTT 按发送顺序，单位毫秒，>= 0 = 收到延迟，RTTLost(-1) = 丢失，RTTUnsent(-2) = 未发。
type Round struct {
	Kind     string    `json:"kind"`
	Host     string    `json:"host"`
	TS       int64     `json:"ts"`
	Step     int       `json:"step"`
	Interval float64   `json:"interval"`
	RTT      []float64 `json:"rtt"`
	Port     int       `json:"port,omitempty"` // TCP 这一轮用的端口（老探测点不带，固定是 80）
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

// TargetAddr 返回目标 host 写的 IP 地址（IPv4-mapped 写法还原成 IPv4）；host 是域名时 ok = false。
func TargetAddr(host string) (a netip.Addr, ok bool) {
	a, err := netip.ParseAddr(host)
	return a.Unmap(), err == nil
}

// IsIPv6Target 判断目标是否测 IPv6（ADR-0013）：只有写成 IPv6 地址的才测 IPv6，
// IPv4 地址、IPv4-mapped 写法和域名都测 IPv4（域名只查 IPv4 地址）。探测点选协议和中心判断"本机没有 IPv6"都按它。
func IsIPv6Target(host string) bool {
	a, ok := TargetAddr(host)
	return ok && a.Is6()
}
