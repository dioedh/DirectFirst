package main

// 样本层 v5（整份重写；旧的四数组模型 Now/At/Site/SiteAt/Reach/ReachAt 已删除）。
//
// 旧模型把"可达"与"吞吐"拆成两列、各记各的时刻（rs / sat / rat），
// 判一次覆盖要看两列是否同时新鲜；节点断了以后，旧的吞吐值仍能把死线
// 撑成"可用"。新模型每条线每站只有一条记录 {ok, bps, at}：一次写入同时
// 决定"能不能用"和"多快"，结构上不允许出现"可达但没吞吐"的半状态。
//
// 全局被动观测（Now/At）保留，只服务页面实时速率，不参与排名。

import (
	"bytes"
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// speedTTL 样本保鲜期：超过这个时间没再观测到，就当没有样本。
	speedTTL = 15 * time.Minute
	// speedMinWindow 被动采样窗口下限。
	speedMinWindow = 5 * time.Second
	// 采信门槛。
	speedMinBytes  = 256 * 1024
	speedRecordBPS = 4 * 1024
	// busyBPS 判定"正在跑大流量"的下限。
	busyBPS = 500 << 10
)

// siteSample 一条线在一个站上的唯一记录。
type siteSample struct {
	OK  bool  `json:"ok,omitempty"`
	Bps int64 `json:"b,omitempty"`
	At  int64 `json:"a,omitempty"`
}

// speedInfo 一条线的全部观测。
type speedInfo struct {
	S   [siteN]siteSample `json:"s"`
	Now int64             `json:"n,omitempty"`
	At  int64             `json:"a,omitempty"`
}

var (
	speedMu  sync.RWMutex
	speedMap = map[string]*speedInfo{}
)

func speedEntryLocked(node string) *speedInfo {
	if si := speedMap[node]; si != nil {
		return si
	}
	si := &speedInfo{}
	speedMap[node] = si
	return si
}

// speedSetReach 写站点可达标记，两种情况都把吞吐归零。
//
// 只记"本轮这一站通不通"，不沿用上一轮的吞吐：否则本轮标尺没命中、
// 只写可达时，上一轮的旧速率会被刷新成新鲜数据，撑起虚假覆盖。
func speedSetReach(node string, site int, v int8) {
	if !isNodeName(node) || site < 0 || site >= siteN {
		return
	}
	now := time.Now().Unix()
	speedMu.Lock()
	si := speedEntryLocked(node)
	si.S[site] = siteSample{OK: v > 0, At: now}
	si.At = now
	speedMu.Unlock()
}

// speedSetSite 写站点实测吞吐：这一写同时把该站标成可达。
func speedSetSite(node string, site int, bps int64) {
	if bps <= 0 || !isNodeName(node) || site < 0 || site >= siteN {
		return
	}
	now := time.Now().Unix()
	speedMu.Lock()
	si := speedEntryLocked(node)
	si.S[site] = siteSample{OK: true, Bps: bps, At: now}
	si.Now = bps
	si.At = now
	speedMu.Unlock()
}

// speedDropSite 该站本轮不通：整条记录清零，防止旧样本继续撑覆盖。
func speedDropSite(node string, site int) {
	if !isNodeName(node) || site < 0 || site >= siteN {
		return
	}
	now := time.Now().Unix()
	speedMu.Lock()
	si := speedEntryLocked(node)
	si.S[site] = siteSample{OK: false, At: now}
	si.At = now
	speedMu.Unlock()
}

// speedSet 写一次全局观测（被动采样用），不影响站点覆盖。
func speedSet(node string, bps int64) {
	if bps <= 0 || !isNodeName(node) {
		return
	}
	now := time.Now().Unix()
	speedMu.Lock()
	si := speedEntryLocked(node)
	si.Now = bps
	si.At = now
	speedMu.Unlock()
}

// speedSiteOf 该站实测吞吐，只在保鲜期内返回 true。
func speedSiteOf(node string, site int) (int64, bool) {
	if site < 0 || site >= siteN {
		return 0, false
	}
	speedMu.RLock()
	si := speedMap[node]
	var ss siteSample
	if si != nil {
		ss = si.S[site]
	}
	speedMu.RUnlock()
	if !ss.OK || ss.Bps <= 0 || ss.At <= 0 {
		return 0, false
	}
	if time.Since(time.Unix(ss.At, 0)) > speedTTL {
		return 0, false
	}
	return ss.Bps, true
}

// siteBps 该站吞吐，0 表示没有可用样本。
func siteBps(node string, site int) int64 {
	if v, ok := speedSiteOf(node, site); ok {
		return v
	}
	return 0
}

// speedOf 全局速率与是否已知。
func speedOf(node string) (int64, bool) {
	speedMu.RLock()
	si := speedMap[node]
	var bps, at int64
	if si != nil {
		bps, at = si.Now, si.At
	}
	speedMu.RUnlock()
	if si == nil || at == 0 {
		return 0, false
	}
	if time.Since(time.Unix(at, 0)) > speedTTL {
		return 0, false
	}
	return bps, true
}

// speedAtOf 最近一次任意观测时刻。
func speedAtOf(node string) time.Time {
	speedMu.RLock()
	si := speedMap[node]
	var at int64
	if si != nil {
		at = si.At
	}
	speedMu.RUnlock()
	if at == 0 {
		return time.Time{}
	}
	return time.Unix(at, 0)
}

// speedFresh 最近 d 时间内是否观测到过吞吐。
func speedFresh(node string, d time.Duration) bool {
	t := speedAtOf(node)
	return !t.IsZero() && time.Since(t) <= d
}

// globalSample 全局口径的同一个数（KB/s）。
func globalSample(node string) int {
	if bps, ok := speedOf(node); ok && bps > 0 {
		return int(bps / 1024)
	}
	return 0
}

// speedKeepOnly 只保留指定节点名的观测。
func speedKeepOnly(keep map[string]bool) {
	speedMu.Lock()
	for k := range speedMap {
		if !keep[k] {
			delete(speedMap, k)
		}
	}
	speedMu.Unlock()
}

// speedLatestAt 全表最近一次写入时刻，页面"数据多新"只认它。
func speedLatestAt() time.Time {
	speedMu.RLock()
	defer speedMu.RUnlock()
	var maxAt int64
	for _, si := range speedMap {
		if si == nil {
			continue
		}
		if si.At > maxAt {
			maxAt = si.At
		}
		for s := 0; s < siteN; s++ {
			if si.S[s].At > maxAt {
				maxAt = si.S[s].At
			}
		}
	}
	if maxAt == 0 {
		return time.Time{}
	}
	return time.Unix(maxAt, 0)
}

// liveStats 实时可用统计，与排序同一口径（statOf）。
func liveStats() (int, string) {
	ts := ""
	if at := speedLatestAt(); !at.IsZero() {
		ts = at.In(cstZone).Format("01-02 15:04")
	}
	// 池内成员就是模块当下真正在用的线：样本过了 TTL 只代表"这段时间没测"，
	// 不代表线废。原来按"15 分钟内测过"统计，一过 TTL 首页就显示 0/828，
	// 用户以为节点全废（实测那一刻出口 gstatic 204、youtube 200 都是通的）。
	if n := len(loadPools().Rank); n > 0 {
		return n, ts
	}
	return aliveCount(speedSnapshot(), listNodes()), ts
}

// speedSnap 冻结样本表：排序、落盘、显示读同一份。
type speedSnap map[string]speedInfo

func speedSnapshot() speedSnap {
	speedMu.RLock()
	m := make(speedSnap, len(speedMap))
	for k, si := range speedMap {
		if si != nil {
			m[k] = *si
		}
	}
	speedMu.RUnlock()
	return m
}

func speedSaveSnap(m speedSnap) {
	writeJSONFile(pth("speed.json"), map[string]speedInfo(m))
}

// speedLoad 载入样本。旧模型格式（rs / sat / ss 数组）不兼容，整份作废。
func speedLoad() {
	b, err := os.ReadFile(pth("speed.json"))
	if err != nil || len(b) == 0 {
		return
	}
	if bytes.Contains(b, []byte(`"rs"`)) || bytes.Contains(b, []byte(`"sat"`)) || bytes.Contains(b, []byte(`"ss"`)) {
		_ = os.Remove(pth("speed.json"))
		return
	}
	var doc map[string]speedInfo
	if json.Unmarshal(b, &doc) != nil || doc == nil {
		return
	}
	speedMu.Lock()
	speedMap = make(map[string]*speedInfo, len(doc))
	for k, v := range doc {
		cp := v
		speedMap[k] = &cp
	}
	speedMu.Unlock()
}

// ---------------- 被动采样 ----------------

var (
	snapMu    sync.Mutex
	snapAt    time.Time
	snapBytes = map[string]int64{}
	busyAt    atomic.Int64
)

// observeSpeeds 用两次连接表快照的差值算每个节点的真实速率。
func observeSpeeds() {
	list := listConns()
	now := time.Now()
	snapMu.Lock()
	defer snapMu.Unlock()
	if len(list) == 0 {
		snapAt = time.Time{}
		snapBytes = map[string]int64{}
		return
	}
	if snapAt.IsZero() {
		snapAt = now
		for _, c := range list {
			snapBytes[c.ID] = c.Upload + c.Download
		}
		return
	}
	dt := now.Sub(snapAt).Seconds()
	if dt < speedMinWindow.Seconds() {
		return
	}
	perNode := map[string]int64{}
	next := make(map[string]int64, len(list))
	for _, c := range list {
		cur := c.Upload + c.Download
		next[c.ID] = cur
		if len(c.Chains) == 0 {
			continue
		}
		if prev, ok := snapBytes[c.ID]; ok && cur > prev {
			perNode[c.Chains[0]] += cur - prev
		}
	}
	snapBytes = next
	snapAt = now
	var totalBPS int64
	for n, b := range perNode {
		bps := int64(float64(b) / dt)
		totalBPS += bps
		if b < speedMinBytes {
			continue
		}
		if bps >= speedRecordBPS {
			speedSet(n, bps)
		}
	}
	if totalBPS >= busyBPS {
		busyAt.Store(now.Unix())
	}
}

// busyRecently 最近 45 秒内是否跑过大流量。
func busyRecently() bool {
	t := busyAt.Load()
	return t > 0 && time.Now().Unix()-t < 45
}

// ---------------- 小工具 ----------------

func writeJSONFile(path string, v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		logf("json: 序列化失败 %s: %v", path, err)
		return
	}
	if err := writeFileAtomic(path, b, 0644); err != nil {
		// 样本文件写不进去，重启后就只能从空样本开始重测；必须留痕。
		logf("json: 落盘失败 %s: %v", path, err)
	}
}

func readJSONFile(path string, v interface{}) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
