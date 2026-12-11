package main

// 测试辅助：把延迟/吞吐/线路三类证据重置成指定内容，用例结束恢复。
// 原先寄生在 pool_lines_test.go 里，那份旧池测试整体作废后，这里独立出来。

import (
	"fmt"
	"testing"
	"time"
)

// setupEvidence 把四张证据表重置成指定内容，并在用例结束时恢复原样。
func setupEvidence(t *testing.T, delays map[string]int, speeds map[string]int64) {
	t.Helper()

	epMu.Lock()
	prevEp, prevEpAt := epMap, epAt
	epMap = map[string]string{}
	for n := range delays {
		epMap[n] = d2ep(n)
	}
	epAt = time.Time{}
	epMu.Unlock()
	t.Cleanup(func() {
		epMu.Lock()
		epMap, epAt = prevEp, prevEpAt
		epMu.Unlock()
	})

	// 速率证据必须同时写 BestAt；五个站写入同一份实测（健康延迟表已删除）。
	now := time.Now().Unix()
	speedMu.Lock()
	prevSpeed := speedMap
	speedMap = map[string]*speedInfo{}
	for n, b := range speeds {
		si := &speedInfo{Now: b, At: now}
		for s := 0; s < siteN; s++ {
			si.S[s] = siteSample{OK: true, Bps: b, At: now}
		}
		speedMap[n] = si
	}
	speedMu.Unlock()
	t.Cleanup(func() {
		speedMu.Lock()
		speedMap = prevSpeed
		speedMu.Unlock()
	})

}

// d2ep 给测试节点分配固定 server，用来控制线路归属。
func d2ep(n string) string {
	switch n {
	case "a", "b", "c":
		return "1.1.1.1:443"
	case "d":
		return "2.2.2.2:443"
	case "e":
		return "3.3.3.3:443"
	case "slow":
		return "4.4.4.4:443"
	case "fast":
		return "5.5.5.5:443"
	case "dead":
		return "6.6.6.6:443"
	}
	var h uint32 = 2166136261
	for i := 0; i < len(n); i++ {
		h = (h ^ uint32(n[i])) * 16777619
	}
	return fmt.Sprintf("%d.%d.%d.1:443", byte(h), byte(h>>8), byte(h>>16))
}
