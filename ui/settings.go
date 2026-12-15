package main

// 用户可调开关。
//
// 三个，都是"用稳定换速度 / 用速度换流量"这类取舍，不该写死在常数里：
//
//   Fast     追快模式：默认关。关着是"稳定优先"：当前首位还有效时，新首位
//            要覆盖站更多、或平均吞吐高出 50% 且连续两拍（60 秒）才切；
//            当前首位失效则立即切。打开后逐轮跟随，名次一变就切，
//            代价是切换会断长连接。手动测速/点线不受它限制。
//   Bw       主动测速：默认开。关掉后只剩被动观测，判档会退化成按延迟估。
//   WifiOnly 仅 Wi-Fi 采样：默认开。非 Wi-Fi 一律不主动测速，连充电时也不测——
//            采样要真下载，手机流量是用户自己的话费，不该因为插着电就被花掉。
//
// 文件只有一个标准形态：三个字段全在。文件不存在就立刻写出一份默认值；
// 存在就原样解码，不替任何旧文件补字段。

import (
	"fmt"
	"os"
	"sync"
)

type settingsDoc struct {
	Fast     bool `json:"fast"`
	Bw       bool `json:"bw"`
	WifiOnly bool `json:"wifi_only"`
	// SiteOn 分站代理开关：四个基线站各自是否经代理池。
	//
	// 关 = 该站不进代理池：域名、IP-CIDR、DNS 一律改直连，流量交给外部
	// 的专用加速模块（GitHub 加速 / Telegram 加速）接管；开 = 维持现状。
	// 缺键按开启处理：老配置文件里没有这一项，升级后行为必须与升级前一致，
	// 不能因为少一个键就把 GitHub 顶成直连。
	SiteOn map[string]bool `json:"site_on"`
	// FlowOff 自动流量总开关：true 时停掉全部自动测速与自动采样，
	// 手动按钮（一键重拉、全量测速、池内测速）不受影响。
	// 用"关闭"语义而不是"开启"，是为了让没有这个键的老配置在升级后
	// 保持原有行为（缺键 = false = 照常跑），不会因为少一个键就把
	// 每日全量静默关掉。
	FlowOff bool `json:"flow_off"`
	// FlowOffItems 逐项关闭标记：键存在且为 true 才算关闭，缺键按开启。
	FlowOffItems map[string]bool `json:"flow_off_items"`
	// TunPkgs 分应用接管白名单：只有这里列出的包走 TUN，其余一律不经内核。
	// 默认空 = 内核不接管任何流量（这是「平时不占流量」的默认态）。
	TunPkgs []string `json:"tun_pkgs"`
}

// siteOnKeys 三个用户开关的键，顺序与页面 SITES 数组一致。
// YouTube 与 Google 共用 gg 开关（规则、DNS 同步），但健康计分不合并：
// siteOnLocked 额外派生一个 yt 键给池探测/排名使用，页面仍只暴露三个开关。
var siteOnKeys = []string{"gg", "tg", "gh"}

var (
	setMu     sync.RWMutex
	setD      = settingsDoc{Bw: true, WifiOnly: true}
	setLoaded bool
	setSaveMu sync.Mutex
	// settingsPath 单独抽出来，单测可指向临时目录；生产环境永远是 dataDir 下。
	settingsPath = func() string { return pth("settings.json") }
)

func settingsLoad() {
	setMu.Lock()
	if setLoaded {
		setMu.Unlock()
		return
	}
	if readJSONFile(settingsPath(), &setD) != nil {
		setD = settingsDoc{Bw: true, WifiOnly: true}
	}
	setLoaded = true
	setMu.Unlock()
	if _, err := os.Stat(settingsPath()); err != nil {
		settingsSave()
	}
}

func settingsSave() {
	setSaveMu.Lock()
	defer setSaveMu.Unlock()
	setMu.RLock()
	d := setD
	// map 是引用类型：持锁期间拷一份再序列化，否则 setD.SiteOn / FlowOffItems
	// 在别处被写时会触发 concurrent map iteration（表现为整个界面临时无响应）。
	if d.SiteOn != nil {
		d.SiteOn = cloneBoolMap(d.SiteOn)
	}
	if d.FlowOffItems != nil {
		d.FlowOffItems = cloneBoolMap(d.FlowOffItems)
	}
	// 切片同理：拷贝后再序列化，避免与 setTunPkgs 并发写同一底层数组。
	d.TunPkgs = append([]string(nil), setD.TunPkgs...)
	if d.TunPkgs == nil {
		// 空名单要序列化成 []，不能是 null：页面按数组取长度。
		d.TunPkgs = []string{}
	}
	setMu.RUnlock()
	writeJSONFile(settingsPath(), d)
}

// cloneBoolMap 拷一份布尔映射。持锁期间序列化 map 必须用副本。
func cloneBoolMap(src map[string]bool) map[string]bool {
	m := make(map[string]bool, len(src))
	for k, v := range src {
		m[k] = v
	}
	return m
}

func fastMode() bool {
	setMu.RLock()
	defer setMu.RUnlock()
	return setD.Fast
}

func bwEnabled() bool {
	setMu.RLock()
	defer setMu.RUnlock()
	return setD.Bw
}

func bwWifiOnly() bool {
	setMu.RLock()
	defer setMu.RUnlock()
	return setD.WifiOnly
}

func setFastMode(on bool) {
	setMu.Lock()
	setD.Fast = on
	setMu.Unlock()
	settingsSave()
}

func setBwEnabled(on bool) {
	setMu.Lock()
	setD.Bw = on
	setMu.Unlock()
	settingsSave()
}

func setBwWifiOnly(on bool) {
	setMu.Lock()
	setD.WifiOnly = on
	setMu.Unlock()
	settingsSave()
}

func settingsStat() map[string]interface{} {
	setMu.RLock()
	defer setMu.RUnlock()
	return map[string]interface{}{
		"fast":      setD.Fast,
		"bw":        setD.Bw,
		"wifi_only": setD.WifiOnly,
		"site_on":   siteOnLocked(),
		"flow":      flowLocked(),
		"tun_pkgs":  append([]string(nil), setD.TunPkgs...),
	}
}

// siteOnLocked 组装完整视图：三个用户开关 + 派生的 yt，缺键按开启补。
// yt 永远等于 gg，页面无需新增第四个开关；池健康却能用独立样本。
func siteOnLocked() map[string]bool {
	m := make(map[string]bool, len(siteOnKeys)+1)
	for _, k := range siteOnKeys {
		v, ok := setD.SiteOn[k]
		m[k] = !ok || v
	}
	m["yt"] = m["gg"]
	return m
}

// siteOnMap 四站开关的完整视图（自带读锁）。
func siteOnMap() map[string]bool {
	setMu.RLock()
	defer setMu.RUnlock()
	return siteOnLocked()
}

// siteEnabled 单站是否走代理池。站点常量越界时按开启处理：
// 越界只可能来自调用方写错，不该因此把某站静默关掉。
func siteEnabled(s int) bool {
	if s < 0 || s >= siteN {
		return true
	}
	// YouTube 跟随 Google：开关合并后不再有独立的 yt 键。
	// siteYT 槽仍被域名流向统计（sitechase）使用，所以这里映射到 gg，
	// 而不是去读一个已经不存在的 "yt"。
	if s == siteYT {
		s = siteGG
	}
	setMu.RLock()
	defer setMu.RUnlock()
	v, ok := setD.SiteOn[siteKey[s]]
	return !ok || v
}

// siteEnabledCount 四站里开启的站数。
func siteEnabledCount() int {
	m := siteOnMap()
	n := 0
	for _, k := range siteOnKeys {
		if m[k] {
			n++
		}
	}
	return n
}

// applySiteOn 只改传入的键，其余保持原值；返回更新后的完整视图。
// 不认识键直接拒绝：宁可报错，也不要让一次拼错的请求把某站悄悄关掉。
func applySiteOn(patch map[string]bool) (map[string]bool, error) {
	for k := range patch {
		known := false
		for _, x := range siteOnKeys {
			if k == x {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("不认识的站点键：%s", k)
		}
	}
	setMu.Lock()
	if setD.SiteOn == nil {
		setD.SiteOn = make(map[string]bool, len(siteOnKeys))
	}
	for _, k := range siteOnKeys {
		if v, ok := patch[k]; ok {
			setD.SiteOn[k] = v
		}
	}
	out := siteOnLocked()
	setMu.Unlock()
	settingsSave()
	return out, nil
}

// ---- 自动流量开关 ----
//
// 五个项对应后台仅有的、会自己往外发请求或读连接表的自动动作。总开关
// 与逐项开关分开存：总开关关掉时 flowItem 一律返回 false，但逐项的原值
// 保留不动，重新打开总开关时按原样恢复。

// flowKeys 五个自动流量项的键，顺序与页面子开关一致：
//
//	full   每日静默全量（凌晨窗口，满 24 小时一轮）
//	stale  池内补测（12 分钟一轮，最多 24 条）
//	gate   直连面域名补测（稳态 30 秒、失败集非空时 5 秒）
//	stuck  卡死连接扫描（1 秒，只查本地连接表）
//	sample 吞吐被动采样（亮屏 12 秒、灭屏 30 秒）
var flowKeys = []string{"full", "stale", "gate", "stuck", "sample"}

// flowKeyValid 页面只能改这五个键，拼错的键直接拒绝，不落进配置。
func flowKeyValid(k string) bool {
	for _, x := range flowKeys {
		if k == x {
			return true
		}
	}
	return false
}

// flowOn 总开关是否打开。缺键（老配置）视为打开。
func flowOn() bool {
	setMu.RLock()
	defer setMu.RUnlock()
	return !setD.FlowOff
}

// flowItem 单项是否允许执行。总开关关掉时一律 false。
func flowItem(k string) bool {
	setMu.RLock()
	defer setMu.RUnlock()
	if setD.FlowOff {
		return false
	}
	return !setD.FlowOffItems[k]
}

func setFlowOn(on bool) {
	setMu.Lock()
	setD.FlowOff = !on
	setMu.Unlock()
	settingsSave()
}

// setFlowItem 打开时删键而不是写 false：配置文件里只保留"关掉的项"，
// 人翻配置时一眼能看出哪些被停用，也不会让缺键默认值变成"关"。
func setFlowItem(k string, on bool) error {
	if !flowKeyValid(k) {
		return fmt.Errorf("不认识的流量项：%s", k)
	}
	setMu.Lock()
	if setD.FlowOffItems == nil {
		setD.FlowOffItems = make(map[string]bool, len(flowKeys))
	}
	if on {
		delete(setD.FlowOffItems, k)
	} else {
		setD.FlowOffItems[k] = true
	}
	setMu.Unlock()
	settingsSave()
	return nil
}

// flowLocked 给页面：总开关 + 五项原始值。调用方须持 setMu。
// 子项返回原始值而不是按总开关折算：否则用户关掉总开关再打开，
// 五项会被永久压成关，得逐项重新点。
func flowLocked() map[string]interface{} {
	items := make(map[string]bool, len(flowKeys))
	for _, k := range flowKeys {
		items[k] = !setD.FlowOffItems[k]
	}
	return map[string]interface{}{"on": !setD.FlowOff, "items": items}
}

// ---- 分应用接管（TUN）----

// tunPkgsList 白名单副本（自带读锁）。空名单返回空切片而非 nil：
// JSON 里 null 会被页面当成「字段缺失」，与「空名单」语义不同。
func tunPkgsList() []string {
	setMu.RLock()
	defer setMu.RUnlock()
	return append([]string{}, setD.TunPkgs...)
}

// setTunPkgs 整体替换白名单。合法性由调用方先校验完再进来：这里不做过滤，
// 免得出现"写了一半、丢了一半"的半保存状态。
func setTunPkgs(list []string) {
	setMu.Lock()
	setD.TunPkgs = append([]string(nil), list...)
	setMu.Unlock()
	settingsSave()
}
