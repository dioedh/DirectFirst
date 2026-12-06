package main

import (
	"testing"
	"time"
)

// 选池必须跨线路：同一条 /24 在池里最多 lineMaxPerPool 个。
// 2026-12-06 的现场是 5 个候选 4 个同机房，整池被一条线路的限速拖死。
func TestPickRankedLineQuota(t *testing.T) {
	epMu.Lock()
	epMap = map[string]string{
		"a": "1.1.1.1:443", "b": "1.1.1.2:443", "c": "1.1.1.3:443",
		"d": "2.2.2.2:443", "e": "3.3.3.3:443",
	}
	epAt = time.Time{}
	epMu.Unlock()

	healthMu.Lock()
	healthMap = map[string]*nodeHealth{}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		h := &nodeHealth{}
		h.Site[siteYT] = 300
		healthMap[n] = h
	}
	healthMu.Unlock()

	speedMu.Lock()
	speedMap = map[string]*speedInfo{}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		speedMap[n] = &speedInfo{Now: 1 << 20, Best: 1 << 20, At: time.Now().Unix()}
	}
	speedMu.Unlock()

	lineMu.Lock()
	lineMap = map[string]*lineInfo{}
	lineMu.Unlock()

	cands := []NodeInfo{{Name: "a", Delay: 300}, {Name: "b", Delay: 300}, {Name: "c", Delay: 300}, {Name: "d", Delay: 300}, {Name: "e", Delay: 300}}
	got := pickRanked(cands, siteYT, 5)
	sameLine := 0
	for _, n := range got {
		if n == "a" || n == "b" || n == "c" {
			sameLine++
		}
	}
	if sameLine > lineMaxPerPool {
		t.Fatalf("同一线路进了 %d 个，超过配额 %d：%v", sameLine, lineMaxPerPool, got)
	}
	if len(got) != 4 {
		t.Fatalf("应选出 4 个（1.1.1.0/24 限 2 + 另外两条各 1），实际 %v", got)
	}
}

// 评分必须吞吐优先：2MB/s 的节点要显著高于 100KB/s 的节点，
// 且同等吞吐下延迟越低越好。
func TestScoreOf(t *testing.T) {
	fast := scoreOf(2<<20, 400)
	slow := scoreOf(100*1024, 400)
	if fast <= slow {
		t.Fatalf("2MB/s 分数 %d 不应低于 100KB/s 分数 %d", fast, slow)
	}
	lowLat := scoreOf(1<<20, 100)
	highLat := scoreOf(1<<20, 1200)
	if lowLat <= highLat {
		t.Fatalf("低延迟分数 %d 不应低于高延迟分数 %d", lowLat, highLat)
	}
	// 吞吐差距要能压过延迟差距：59KB/s@306ms 必须输给 89KB/s@511ms
	if scoreOf(89*1024, 511) <= scoreOf(59*1024, 306) {
		t.Fatalf("吞吐更高的节点被延迟更低的慢节点压过")
	}
}
