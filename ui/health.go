package main

// 节点健康表：全模块唯一的可用性真源。
//
// 以前的判断散在五处——liveMap（本进程探测）、coolMap/failCnt（冷却）、
// matrix.json（全量矩阵缓存）、pools.json 里的 delays（池内判断）、
// rules/direct-fail*.yaml（直连失败学习）。同一个节点可能在其中一处"可用"、
// 另一处"不可用"，于是出现"TG 里明明能用、界面显示不可用"，切换器和页面各说各话。
//
// 现在只维护这一张表：每个节点 × 五个站点 的实测延迟，外加失败/冷却/时间。
// 所有判断（进池、踢池、显示、切换候选、该站可用列表）都读它。
// 站点值约定：0 = 未测，>0 = 实测延迟(ms)，-1 = 测过但不通。

import (
	"encoding/json"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	siteYT = iota
	siteGG
	siteTG
	siteWW
	siteGH
	siteN
)

var siteKey = [siteN]string{"yt", "gg", "tg", "www", "gh"}
var siteURL = [siteN]string{urlYT, testURL, urlTG, urlWWW, urlGH}
var siteGroup = [siteN]string{"AUTO-YT", "AUTO-GG", "AUTO-TG", "AUTO-WWW", "AUTO-GH"}

func siteIndex(k string) int {
	for i := 0; i < siteN; i++ {
		if siteKey[i] == k {
			return i
		}
	}
	return -1
}

type nodeHealth struct {
	Site [siteN]int `json:"s"`
	Hist int        `json:"h"` // mihomo history 的延迟，仅用于显示兜底，不参与判活
	Fail int        `json:"f"`
	Cool int64      `json:"c"`
	At   int64      `json:"a"`
}

type healthDoc struct {
	At    string                 `json:"at"`
	Nodes map[string]*nodeHealth `json:"nodes"`
}

var (
	healthMu    sync.RWMutex
	healthMap   = map[string]*nodeHealth{}
	healthAt    string
	healthDirty int32
)

func hEntry(name string) *nodeHealth { // 调用方必须持写锁
	h := healthMap[name]
	if h == nil {
		h = &nodeHealth{}
		healthMap[name] = h
	}
	return h
}

// hKeepOnly 只保留指定名字的健康记录，其余丢弃（建配置重排编号后调用）。
func hKeepOnly(keep map[string]bool) {
	healthMu.Lock()
	for k := range healthMap {
		if !keep[k] {
			delete(healthMap, k)
		}
	}
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

// hMigrate 把旧名字的健康数据搬到新名字上（同名已换成另一台服务器时用）。
// 节点名是按位置编的 n0001…，每次建配置都会重排；不搬的话，
// 新节点会继承上一台服务器的"可用/不可用"，池子就会装满实际不通的节点。
func hMigrate(from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	healthMu.Lock()
	src := healthMap[from]
	if src != nil {
		cp := *src
		healthMap[to] = &cp
		delete(healthMap, from)
		atomic.StoreInt32(&healthDirty, 1)
	}
	healthMu.Unlock()
}

func hSite(name string, site int) (int, bool) {
	if site < 0 || site >= siteN {
		return 0, false
	}
	healthMu.RLock()
	var d int
	if h := healthMap[name]; h != nil {
		d = h.Site[site]
	}
	healthMu.RUnlock()
	return d, d != 0
}

func hSetSite(name string, site, d int) {
	if site < 0 || site >= siteN {
		return
	}
	if d <= 0 {
		d = -1
	}
	healthMu.Lock()
	h := hEntry(name)
	h.Site[site] = d
	h.At = time.Now().Unix()
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

func hSetHist(name string, d int) {
	healthMu.Lock()
	h := hEntry(name)
	h.Hist = d
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

// hBest 节点对外的"延迟"：五个站点里最快的一个；一个都不通再退回 history。
func hBest(name string) int {
	healthMu.RLock()
	best := 0
	hist := 0
	if h := healthMap[name]; h != nil {
		for _, d := range h.Site {
			if d > 0 && (best == 0 || d < best) {
				best = d
			}
		}
		hist = h.Hist
	}
	healthMu.RUnlock()
	if best > 0 {
		return best
	}
	if hist > 0 {
		return hist
	}
	return -1
}

func hFail(name string) {
	healthMu.Lock()
	h := hEntry(name)
	h.Fail++
	if h.Fail >= 2 {
		h.Cool = time.Now().Unix() + coolSec
	}
	h.At = time.Now().Unix()
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

// hFailCount 返回节点连续失败次数：达到 2 才算"判死"，用于池子保护位判断。
func hFailCount(name string) int {
	healthMu.RLock()
	n := 0
	if h := healthMap[name]; h != nil {
		n = h.Fail
	}
	healthMu.RUnlock()
	return n
}

// hAtOf 返回节点最后一次写入健康表的时间（unix 秒），用于判断池内数据是否过期。
func hAtOf(name string) int64 {
	healthMu.RLock()
	var at int64
	if h := healthMap[name]; h != nil {
		at = h.At
	}
	healthMu.RUnlock()
	return at
}

func hOK(name string) {
	healthMu.Lock()
	h := hEntry(name)
	h.Fail, h.Cool = 0, 0
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

func hCooling(name string) bool {
	healthMu.RLock()
	c := int64(0)
	if h := healthMap[name]; h != nil {
		c = h.Cool
	}
	healthMu.RUnlock()
	return c > time.Now().Unix()
}

// 正在冷却（连续失败>=2）的节点清单，UI 用来看"为什么它没参与"
func hCoolingList() []string {
	now := time.Now().Unix()
	healthMu.RLock()
	out := make([]string, 0, 8)
	for n, h := range healthMap {
		if h.Cool > now {
			out = append(out, n)
		}
	}
	healthMu.RUnlock()
	return out
}

func hAt() string {
	healthMu.RLock()
	s := healthAt
	healthMu.RUnlock()
	return s
}

func hSetAt(s string) {
	healthMu.Lock()
	healthAt = s
	healthMu.Unlock()
}

func hReset() {
	healthMu.Lock()
	healthMap = map[string]*nodeHealth{}
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

// 全量测速前解除所有冷却：冷却只用于日常省流量，全量测试必须每个节点都真打一遍。
func hClearCoolAll() {
	healthMu.Lock()
	for _, h := range healthMap {
		h.Fail, h.Cool = 0, 0
	}
	healthMu.Unlock()
	atomic.StoreInt32(&healthDirty, 1)
}

// 该站点实测可用的节点，按综合分降序（吞吐为主、延迟为辅）。
// 旧版按延迟升序，会把"延迟最低但带宽极差"的节点排在最前面，
// 池子和切换候选都优先选到它——2026-12-06 的慢速问题就是这么来的。
func hUsable(site int, names []string) []NodeInfo {
	if site < 0 || site >= siteN {
		return nil
	}
	healthMu.RLock()
	out := make([]NodeInfo, 0, len(names))
	for _, n := range names {
		if h := healthMap[n]; h != nil && h.Site[site] > 0 {
			out = append(out, NodeInfo{Name: n, Delay: h.Site[site]})
		}
	}
	healthMu.RUnlock()
	sc := make(map[string]int, len(out))
	for _, it := range out {
		sc[it.Name] = nodeScore(it.Name, site)
	}
	sort.SliceStable(out, func(i, j int) bool { return sc[out[i].Name] > sc[out[j].Name] })
	return out
}

// 某站点是否已测过（不论通不通），用于区分"没测过"和"测过不通"。
func hKnown(site int) int {
	healthMu.RLock()
	n := 0
	for _, h := range healthMap {
		if h.Site[site] != 0 {
			n++
		}
	}
	healthMu.RUnlock()
	return n
}

func hLoad() {
	b, err := os.ReadFile(pth("health.json"))
	if err != nil {
		return
	}
	var doc healthDoc
	if json.Unmarshal(b, &doc) != nil || doc.Nodes == nil {
		return
	}
	healthMu.Lock()
	healthMap = doc.Nodes
	healthAt = doc.At
	healthMu.Unlock()
	logf("health loaded: %d 节点", len(doc.Nodes))
}

func hSave() {
	healthMu.RLock()
	doc := healthDoc{At: healthAt, Nodes: make(map[string]*nodeHealth, len(healthMap))}
	for k, v := range healthMap {
		cp := *v
		doc.Nodes[k] = &cp
	}
	healthMu.RUnlock()
	b, err := json.Marshal(doc)
	if err != nil {
		return
	}
	if err := writeFileAtomic(pth("health.json"), b, 0644); err != nil {
		// 健康表是池子的唯一真源，写不进去要留痕，否则重启后数据莫名回退无从排查
		logf("health save failed: %v", err)
	}
}

// 有变更才落盘，30 秒一次，避免每次探测都写盘。
func healthSaver() {
	for {
		time.Sleep(30 * time.Second)
		if atomic.CompareAndSwapInt32(&healthDirty, 1, 0) {
			healthMu.Lock()
			healthAt = ts("15:04")
			healthMu.Unlock()
			hSave()
		}
		// 每 30 秒刷新一次 guard 的兜底清单：aeui 一旦被杀，guard 只能靠它切换
		writeFallback()
		// 吞吐与线路状态跟着一起落盘：重启后选路不必从零重建
		speedSave()
		lockTick()
	}
}

// 从健康表还原矩阵视图：/api/matrix 与开机后的页面都靠它，
// 不再单独存 matrix.json（那会变成第二份真源）。
func healthRows(names []string) []MatrixRow {
	healthMu.RLock()
	out := make([]MatrixRow, 0, len(names))
	for _, n := range names {
		h := healthMap[n]
		if h == nil {
			continue
		}
		r := MatrixRow{Name: n}
		alive := false
		for s := 0; s < siteN; s++ {
			if d := h.Site[s]; d > 0 {
				setRowDelay(&r, s, d)
				alive = true
			} else {
				// 0（未测）与 -1（判死）在视图里统一显示为 -1，与矩阵初始值一致
				setRowDelay(&r, s, -1)
			}
		}
		if alive {
			out = append(out, r)
		}
	}
	healthMu.RUnlock()
	return out
}
