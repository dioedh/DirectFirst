package main

// 节点吞吐观测（被动）。
//
// 旧实现只有延迟一个维度，而"延迟 306ms、实际 59KB/s"的节点在延迟排序里是第一名，
// 用户看到的就是"连着、能用、但什么都慢"。延迟测的是首字节，和带宽没有关系。
//
// 这里只做被动观测：每 12 秒读一次连接表，用每个节点在窗口内的流量增量算真实速率。
// 用户在用的时候就是真实体验值，零额外流量、零打扰、也不会因为"测速目标走了别的组"
// 而测错对象。
//
// 为什么不主动抽样：抽样必须经 mixed 端口发真实下载，而 mixed 端口按规则路由，
// 目标站点永远落到同一个组（通用池），测出来的是"这条线路对通用 CDN 的带宽"，
// 拿它去给 TG/YT 池排序会张冠李戴。要准确就得临时改组，又会打断用户现有连接。
// 所以选路靠"用起来再测"：没数据的候选按延迟和线路历史先试，12 秒内拿到真实速率，
// 慢就换下一条线路，收敛很快；配合线路熔断，同一机房不会被反复试。
//
// 观测值同时上报线路（lineReport），因为同 /24 共享出口，单点慢通常整条线慢。

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

const (
	// 速率观测有效期。超过这个时间没再观测到，就当作"未知"而不是"还快"。
	speedTTL = 30 * time.Minute

	// 低于此速率判"慢"。150KB/s ≈ 1.2Mbps，低于它刷视频、下文件都会明显卡。
	speedBadBPS = 150 * 1024

	// 高于此速率算"好"，切换时优先。
	speedGoodBPS = 800 * 1024

	// 采样窗口下限。窗口太短，增量除出来的速率全是噪声。
	speedMinWindow = 5 * time.Second

	// 采信门槛：窗口内至少这么多字节、且速率不低于这个值。
	// DNS 查询、心跳、页面小图标这类几 KB 的流量会算出一个假低速率，
	// 写进去会把一个好节点判成"慢"然后换掉——只在样本够大时采信。
	speedMinBytes  = 256 * 1024
	speedRecordBPS = 4 * 1024
)

type speedInfo struct {
	Now  int64 `json:"n"` // 最近一次观测速率 B/s
	Best int64 `json:"b"` // 近期最好速率
	At   int64 `json:"a"` // 观测时间（unix 秒）
}

var (
	speedMu  sync.RWMutex
	speedMap = map[string]*speedInfo{}
)

// speedSet 写入一次节点速率观测，并上报到线路。
// 只接受真实节点名：连接链里还会出现 DIRECT / REJECT / GLOBAL 这类伪"节点"，
// 写进来会凭空造出一条假线路，还会把直连带宽算进线路评分。
func speedSet(node string, bps int64) {
	if bps <= 0 || !isNodeName(node) {
		return
	}
	now := time.Now().Unix()
	speedMu.Lock()
	si := speedMap[node]
	if si == nil {
		si = &speedInfo{}
		speedMap[node] = si
	}
	si.Now = bps
	if bps > si.Best || now-si.At > int64(speedTTL.Seconds()) {
		si.Best = bps
	}
	si.At = now
	speedMu.Unlock()
	lineReport(node, bps)
}

// speedOf 返回节点速率与是否已知（未过期）。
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

// speedBest 节点近期最好速率；未知返回 0。
func speedBest(node string) int64 {
	speedMu.RLock()
	si := speedMap[node]
	var b int64
	if si != nil {
		b = si.Best
	}
	speedMu.RUnlock()
	return b
}

// speedForget 丢掉某节点的观测（节点重编号、换了服务器时用）。
func speedForget(node string) {
	speedMu.Lock()
	delete(speedMap, node)
	speedMu.Unlock()
}

// speedMigrate 把旧编号的观测搬到新编号。节点名按位置重排，
// 不搬的话新编号继承不到上一版同一台服务器的实测值，而且旧名残留会被
// 后来复用该编号的另一台服务器"继承"——那是错的数据，比没有更糟。
func speedMigrate(from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	speedMu.Lock()
	src := speedMap[from]
	if src != nil {
		cp := *src
		if cur := speedMap[to]; cur == nil || cur.At < cp.At {
			speedMap[to] = &cp
		}
		delete(speedMap, from)
	}
	speedMu.Unlock()
}

// speedKeepOnly 只保留指定编号的观测（重建配置后清理幽灵）。
func speedKeepOnly(keep map[string]bool) {
	speedMu.Lock()
	for k := range speedMap {
		if !keep[k] {
			delete(speedMap, k)
		}
	}
	speedMu.Unlock()
}

// ---------------- 被动采样 ----------------

var (
	snapMu    sync.Mutex
	snapAt    time.Time
	snapBytes = map[string]int64{}
)

// observeSpeeds 用两次连接表快照的差值算每个节点的真实速率。
// 只统计窗口内有流量的节点；空闲节点保留上次观测值（最多 30 分钟）。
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
	for n, b := range perNode {
		if b < speedMinBytes {
			continue
		}
		bps := int64(float64(b) / dt)
		if bps >= speedRecordBPS {
			speedSet(n, bps)
		}
	}
}

// ---------------- 持久化 ----------------

func speedSave() {
	speedMu.RLock()
	doc := make(map[string]*speedInfo, len(speedMap))
	for k, v := range speedMap {
		cp := *v
		doc[k] = &cp
	}
	speedMu.RUnlock()
	writeJSONFile(pth("speed.json"), doc)
	lineSave()
}

func speedLoad() {
	var doc map[string]*speedInfo
	if readJSONFile(pth("speed.json"), &doc) != nil || doc == nil {
		return
	}
	speedMu.Lock()
	speedMap = doc
	speedMu.Unlock()
}

// ---------------- 小工具 ----------------

func writeJSONFile(path string, v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, b, 0644)
}

func readJSONFile(path string, v interface{}) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
