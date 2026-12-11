package main

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

// 首字节判据是这次重构的核心：它替代了"连接是否建立成功"这个旧判据。
// 旧的判据会放过"握手成功但不传数据"的连接，正是抖音故障的形态。
func TestJudgeDirectFirstByte(t *testing.T) {
	ok := errors.New("read timeout")
	cases := []struct {
		name string
		fb   time.Duration
		err  error
		want bool
	}{
		{"正常国内 CDN 首字节", 120 * time.Millisecond, nil, true},
		{"临界值内", directFBMax, nil, true},
		{"超过上限", directFBMax + time.Millisecond, nil, false},
		{"握手成功但无数据（读超时）", 0, ok, false},
		{"零耗时不合法", 0, nil, false},
		// 对端优雅关闭说明链路双向可达（微信 CDN 的行为），不能判失败；
		// 否则正常国内链路会被推到代理上。
		{"对端优雅关闭 EOF", 500 * time.Millisecond, errPeerClosed, true},
		// GFW 的 RST 是另一种错误，必须继续判失败。这里用普通错误代表 RST 路径。
		{"连接被重置", 0, errors.New("read tcp: connection reset by peer"), false},
	}
	for _, c := range cases {
		if got := judgeDirect(c.fb, c.err, directFBMax); got != c.want {
			t.Errorf("%s: judgeDirect=%v 期望 %v", c.name, got, c.want)
		}
	}
}

// fake-ip 是占位地址，拿去 dial 毫无意义，必须识别出来改走 DoH。
func TestIsFakeIP(t *testing.T) {
	if !isFakeIP("198.18.0.42") {
		t.Errorf("198.18.0.42 应判为 fake-ip")
	}
	if isFakeIP("140.249.246.51") {
		t.Errorf("真实 CDN 地址被误判为 fake-ip")
	}
}

// 直连链判定：mihomo 对 DIRECT 出站给空链或 "DIRECT"；
// 只要有节点名或出口组名就是走代理，不能当成直连去测。
func TestIsDirectChain(t *testing.T) {
	cases := []struct {
		chains []string
		want   bool
	}{
		{nil, true},
		{[]string{"DIRECT"}, true},
		{[]string{"n0133"}, false},
		{[]string{accGroup, "n0133"}, false},
	}
	for _, c := range cases {
		if got := isDirectChain(c.chains); got != c.want {
			t.Errorf("isDirectChain(%v)=%v 期望 %v", c.chains, got, c.want)
		}
	}
}

// 失败集必须有总上限：没有上限时一次大面积抖动会把几十个域名一起推到代理，
// "默认直连"的基本盘就没了。
func TestFailExcessRespectsCap(t *testing.T) {
	set := map[string]bool{}
	ts := map[string]int64{}
	base := time.Now().Unix() - int64(failMax+5)
	for i := 0; i < failMax+5; i++ {
		k := "host" + strconv.Itoa(i) + ".example.com"
		set[k] = true
		ts[k] = base + int64(i)
	}

	drop := failExcess(set, ts, failMax)
	if len(drop) != 5 {
		t.Fatalf("应淘汰 5 条，实际 %d", len(drop))
	}
	// 淘汰的必须是最旧的 5 条
	for i, k := range drop {
		want := "host" + strconv.Itoa(i) + ".example.com"
		if k != want {
			t.Errorf("第 %d 条淘汰的是 %s，应是最旧的 %s", i, k, want)
		}
	}
	// 未超上限时不淘汰
	small := map[string]bool{"a.example.com": true}
	if d := failExcess(small, map[string]int64{"a.example.com": 1}, failMax); len(d) != 0 {
		t.Errorf("未超上限却淘汰了 %v", d)
	}
}

// 规则必须能精确接管：failed 已在 TestPoolsBeforeFallback 里锁定必须排在
// 兜底之前。这里不再重复，也不再依赖任何域名清单。

// 闸门参数必须自洽，且端到端最坏等待固定在 6 秒以内。
// 这几个数不是随手调的：改任何一个都可能重新把用户拖回"转圈十几秒"。
func TestGateParamsSelfConsistent(t *testing.T) {
	// 切断阈值不能短于直连判据，否则会把"判定为可用"的连接切断，先断再判，用户更卡。
	if gateStuckAge < directFBMax {
		t.Errorf("gateStuckAge(%v) 短于 directFBMax(%v)：会误杀正常慢连接", gateStuckAge, directFBMax)
	}
	// 发现延迟以 tick 为粒度，tick 必须明显短于观察窗口，否则 tick 形同虚设。
	if gateTick >= gateStuckAge {
		t.Errorf("gateTick(%v) 不短于 gateStuckAge(%v)：tick 失效", gateTick, gateStuckAge)
	}
	// 退避上限必须短于过期时间：记录先过期，冷却就失去意义。
	if mx := gateBackoff(len(gateBackoffStep) - 1); mx >= time.Duration(failTTL)*time.Second {
		t.Errorf("退避上限(%v) 不短于记录过期(%ds)", mx, failTTL)
	}
	// 阶梯必须单调不减，否则"失败越多退避越长"的语义就断了。
	for i := 1; i < len(gateBackoffStep); i++ {
		if gateBackoffStep[i] < gateBackoffStep[i-1] {
			t.Errorf("退避阶梯第 %d 级(%v) 短于上一级(%v)", i, gateBackoffStep[i], gateBackoffStep[i-1])
		}
	}
	// 稳态补漏必须明显慢于快态，否则降频没有收益。
	if gateActiveSlow <= gateActiveFast {
		t.Errorf("gateActiveSlow(%v) 不快于 gateActiveFast(%v)", gateActiveSlow, gateActiveFast)
	}
	// 并发与速率上限守住"不连打"的底线。
	if probeConc < 2 || probeConc > 8 {
		t.Errorf("probeConc=%d 越界（2..8）", probeConc)
	}
	if probeRate < 1 || probeRate > 8 {
		t.Errorf("probeRate=%d 越界（1..8）", probeRate)
	}

	// 端到端最坏：等连接挂满 gateStuckAge → 下一轮 tick → 探测耗满 directFBMax。
	// 这条链路只走卡死扫描，不参与补漏降频，所以 gateTick 必须保持 1 秒。
	worst := gateStuckAge + gateTick + directFBMax
	if worst > 6*time.Second {
		t.Errorf("最坏等待 %v 超过 6 秒", worst)
	}
}

// 补漏节奏：失败集非空要加速，空则慢跑；快态也必须明显慢于卡死扫描，否则等于没降频。
func TestGateActiveDelay(t *testing.T) {
	if d := gateActiveDelay(0); d != gateActiveSlow {
		t.Errorf("无失败时补漏间隔 %v，应为 %v", d, gateActiveSlow)
	}
	if d := gateActiveDelay(3); d != gateActiveFast {
		t.Errorf("有失败时补漏间隔 %v，应为 %v", d, gateActiveFast)
	}
	if gateActiveFast <= gateTick {
		t.Errorf("补漏快态(%v) 不快于卡死扫描(%v)：降频失效", gateActiveFast, gateTick)
	}
	if gateActiveSlow <= gateActiveFast {
		t.Errorf("慢态(%v) 不快于快态(%v)：两档没有区别", gateActiveSlow, gateActiveFast)
	}
}

// 退避：前两次不冷却（必须立刻复核以区分抖动与真故障），之后逐级放长并封顶。
func TestGateBackoff(t *testing.T) {
	if d := gateBackoff(0); d != 0 {
		t.Errorf("零失败不该冷却，得到 %v", d)
	}
	if d := gateBackoff(1); d != 0 {
		t.Errorf("一次失败必须立刻复核，得到 %v", d)
	}
	if d := gateBackoff(2); d <= 0 {
		t.Errorf("两次失败应开始冷却，得到 %v", d)
	}
	if d := gateBackoff(99); d != gateBackoff(len(gateBackoffStep)-1) {
		t.Errorf("超过阶梯末尾应封顶，得到 %v", d)
	}
	// 越界与负数不能 panic，也不能给出负冷却。
	if d := gateBackoff(-5); d != 0 {
		t.Errorf("负数应返回 0，得到 %v", d)
	}
}
