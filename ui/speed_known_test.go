package main

import (
	"testing"
	"time"
)

// 样本过了保鲜期：排序口径（fresh）必须归零，显示口径（known）必须保留结论。
// 这条分歧正是页面"订阅全灭、实际还有线能连"的根因，两边都不能松。
func TestStatSitesKnownKeepsExpired(t *testing.T) {
	old := time.Now().Add(-30 * time.Minute).Unix()
	var s [siteN]siteSample
	s[siteGG] = siteSample{OK: true, At: old}
	s[siteGH] = siteSample{OK: true, At: old}
	m := speedSnap{"n0001": speedInfo{S: s, At: old}}

	if got := statOf(m, "n0001"); got.Reach != 0 {
		t.Fatalf("保鲜期外的样本不该进入排序口径，Reach=%d", got.Reach)
	}
	if got := statSitesKnown(m, "n0001", nil); got.Reach != 2 {
		t.Fatalf("显示口径应保留过期结论，Reach=%d want 2", got.Reach)
	}
}

// 新鲜样本两个口径必须一致：不能出现"排序说能用、显示说不能用"。
func TestStatSitesKnownMatchesFreshWhenNew(t *testing.T) {
	now := time.Now().Unix()
	var s [siteN]siteSample
	s[siteGG] = siteSample{OK: true, Bps: 8192, At: now}
	m := speedSnap{"n0001": speedInfo{S: s, At: now}}

	fresh := statOf(m, "n0001")
	known := statSitesKnown(m, "n0001", nil)
	if fresh.Reach != known.Reach || fresh.Cover != known.Cover {
		t.Fatalf("新鲜样本下口径不一致 fresh=%+v known=%+v", fresh, known)
	}
}

// 从没写过的节点两个口径都是零，不能被 known 口径"凭空点亮"。
func TestStatSitesKnownEmpty(t *testing.T) {
	m := speedSnap{}
	if got := statSitesKnown(m, "n0001", nil); got.Reach != 0 || got.Cover != 0 {
		t.Fatalf("无样本节点不该有任何结论，got=%+v", got)
	}
}
