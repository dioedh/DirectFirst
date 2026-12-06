package main

// 线路身份与线路级熔断。
//
// 2026-12-06 实测暴露的问题：TG 池的 5 个候选里有 4 个落在 202.50.253.0/24
// 同一个机房，该机房晚高峰整体被限速到 20~40 KB/s。池子看着有 5 个备选，
// 实际只有 2 条独立线路，切换器怎么切都在同一个瓶颈里——"冗余是假的"。
//
// 因此线路必须是一等公民：
//   - 选池时同一线路在一个池里最多 2 个成员（lineMaxPerPool）；
//   - 观测到某条线路速率过低，整条线路熔断，切换器不再往它上面送流量；
//   - 熔断会过期，避免一次晚高峰的坏运气把一条线路永久判死。
//
// 线路口径：server 的 /24 网段。同一网段基本意味着同一机房、同一出口、
// 同一批限速策略，作为"会不会一起挂"的粒度最合适。非 IPv4 的 server
// （域名、IPv6）退回 host 本身，最坏情况是粒度变细，不会把不同线路误并。

import (
	"net"
	"strings"
	"sync"
	"time"
)

const (
	// 同一线路在一个池内的成员上限。取 2 而不是 1：
	// 同一机房内不同 IP 偶尔有快有慢，留一个替补；再多就是浪费池位。
	lineMaxPerPool = 2

	// 线路级"慢"的阈值。低于这个速率的线路整体熔断。
	// 150KB/s ≈ 1.2Mbps，低于此值刷视频、下文件都会明显卡。
	lineBadBPS = 150 * 1024

	// 熔断时长。10 分钟后重新给机会，避免一次抖动锁死一条线路。
	lineBadHold = 10 * time.Minute
)

// lineMaxOf 返回某个池的单线上限。
//
// 分站池一律 2：它们只要 5 个成员，2×3 条线足够。
// 通用池不一样——它接住所有不属于四个分站的境外流量，容量比别的池宽，
// 而可用线路常常只有 2 条。按 2×2 就死死卡在 4 个，池子既补不满、
// 又每轮都判定"缺员"反复探测。通用池给 3，2 条线也能撑到 6 个，
// 同时仍保证至少两条线路，不会退化成单机房。
func lineMaxOf(site int) int {
	if site == siteWW {
		return lineMaxPerPool + 1
	}
	return lineMaxPerPool
}

type lineInfo struct {
	Now   int64 `json:"n"` // 最近一次观测速率 B/s
	Best  int64 `json:"b"` // 近期最好速率
	At    int64 `json:"a"` // 观测时间
	BadTo int64 `json:"x"` // 熔断到期（unix 秒），0 表示未熔断
}

var (
	lineMu  sync.RWMutex
	lineMap = map[string]*lineInfo{}
)

// lineKey 返回节点所属线路标识。server 为 IPv4 时取 /24，其余用 host 本身。
func lineKey(node string) string {
	ep := nodeEndpoints()[node]
	if ep == "" {
		return node
	}
	host := ep
	if i := strings.LastIndex(ep, ":"); i > 0 {
		host = ep[:i]
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return net.IPv4(v4[0], v4[1], v4[2], 0).String() + "/24"
		}
		return ip.String()
	}
	return host
}

// lineReport 记录一次线路级观测。bps 为该线路上某节点的实测速率。
func lineReport(node string, bps int64) {
	if bps <= 0 {
		return
	}
	k := lineKey(node)
	now := time.Now().Unix()
	lineMu.Lock()
	li := lineMap[k]
	if li == nil {
		li = &lineInfo{}
		lineMap[k] = li
	}
	li.Now = bps
	if bps > li.Best || now-li.At > int64(speedTTL.Seconds()) {
		li.Best = bps
	}
	li.At = now
	if bps < lineBadBPS {
		li.BadTo = now + int64(lineBadHold.Seconds())
	} else if li.BadTo > now {
		// 已经恢复，立刻解除熔断，不必等满 10 分钟
		li.BadTo = 0
	}
	lineMu.Unlock()
}

// lineBad 该线路当前是否处于熔断期。
func lineBad(node string) bool {
	k := lineKey(node)
	now := time.Now().Unix()
	lineMu.RLock()
	li := lineMap[k]
	bad := li != nil && li.BadTo > now
	lineMu.RUnlock()
	return bad
}

// lineBest 线路近期最好速率，未知返回 0。
func lineBest(node string) int64 {
	k := lineKey(node)
	lineMu.RLock()
	li := lineMap[k]
	var b int64
	if li != nil {
		b = li.Best
	}
	lineMu.RUnlock()
	return b
}

// lineBadCount 当前熔断中的线路数，切换器用它判断"是不是全线都慢"。
func lineBadCount() int {
	now := time.Now().Unix()
	lineMu.RLock()
	n := 0
	for _, li := range lineMap {
		if li.BadTo > now {
			n++
		}
	}
	lineMu.RUnlock()
	return n
}

// lineBadAll 池内所有候选是否都在熔断期：是的话熔断失效，否则无节点可用。
func lineBadAll(nodes []string) bool {
	if len(nodes) == 0 {
		return false
	}
	for _, n := range nodes {
		if !lineBad(n) {
			return false
		}
	}
	return true
}

// lineSnapshot 给页面/日志用：{线路: 速率KB/s}
func lineSnapshot() map[string]int64 {
	out := map[string]int64{}
	lineMu.RLock()
	for k, li := range lineMap {
		if li.Now > 0 {
			out[k] = li.Now / 1024
		}
	}
	lineMu.RUnlock()
	return out
}

func lineSave() {
	lineMu.RLock()
	doc := make(map[string]*lineInfo, len(lineMap))
	for k, v := range lineMap {
		cp := *v
		doc[k] = &cp
	}
	lineMu.RUnlock()
	writeJSONFile(pth("lines.json"), doc)
}

func lineLoad() {
	var doc map[string]*lineInfo
	if readJSONFile(pth("lines.json"), &doc) != nil || doc == nil {
		return
	}
	lineMu.Lock()
	lineMap = doc
	lineMu.Unlock()
}
