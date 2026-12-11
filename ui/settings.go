package main

// 用户可调开关。
//
// 三个，都是"用稳定换速度 / 用速度换流量"这类取舍，不该写死在常数里：
//
//   Fast     追快模式：默认关。关着是"坏了才切"，主出口稳定优先；
//            打开后阈值从 2.0/1.6 收到 1.5/1.3，明显更快就切，代价是切换会断长连接。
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
}

// siteOnKeys 三个开关的键，顺序与页面 SITES 数组、poolStations 逐位一致。
// YouTube 与 Google 同属一家基础设施，共用一个开关（gg 同时管 google 与
// youtube 两块规则）。分开设只会出现"关了一半"的半开状态，且两站同进同出，
// 覆盖数根本算不出差别。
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
	// map 是引用类型：持锁期间拷一份再序列化，否则 setD.SiteOn 在别处
	// 被写时会触发 concurrent map iteration（表现为整个界面临时无响应）。
	if d.SiteOn != nil {
		m := make(map[string]bool, len(d.SiteOn))
		for k, v := range d.SiteOn {
			m[k] = v
		}
		d.SiteOn = m
	}
	setMu.RUnlock()
	writeJSONFile(settingsPath(), d)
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
	}
}

// siteOnLocked 组装四站开关的完整视图，缺键按开启补。调用方须持 setMu。
func siteOnLocked() map[string]bool {
	m := make(map[string]bool, len(siteOnKeys))
	for _, k := range siteOnKeys {
		v, ok := setD.SiteOn[k]
		m[k] = !ok || v
	}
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
