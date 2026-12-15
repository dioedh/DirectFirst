package main

import "testing"

// poolOf 造一份只用于收敛判定的池：Rank 按给定行的顺序，First 取满。
func poolOf(rows ...rankRow) Pools {
	p := Pools{V: poolSchemaV, Rows: rows}
	for _, r := range rows {
		p.Rank = append(p.Rank, r.N)
	}
	p.First = len(p.Rank)
	if p.First > firstCap {
		p.First = firstCap
	}
	return p
}

func TestSettleFastFollowsImmediately(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	cand := poolOf(rankRow{N: "b", Cov: 3, Bps: 120}, rankRow{N: "a", Cov: 3, Bps: 100})
	out, ok := settlePools(cur, cand, true, &autoSettle)
	if !ok || out.Rank[0] != "b" {
		t.Fatalf("追快开着应立刻采纳：ok=%v top=%v", ok, out.Rank)
	}
}

func TestSettleStableHoldsSmallGain(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	cand := poolOf(rankRow{N: "b", Cov: 3, Bps: 110}, rankRow{N: "a", Cov: 3, Bps: 100})
	for i := 0; i < 4; i++ {
		out, ok := settlePools(cur, cand, false, &autoSettle)
		if ok {
			t.Fatalf("第 %d 拍 10%% 领先不该换线", i+1)
		}
		if out.Rank[0] != "a" {
			t.Fatalf("保持时首位应是 a，得到 %v", out.Rank)
		}
	}
}

func TestSettleStableSwitchesAfterTwoTicks(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	cand := poolOf(rankRow{N: "b", Cov: 3, Bps: 150}, rankRow{N: "a", Cov: 3, Bps: 100})
	if _, ok := settlePools(cur, cand, false, &autoSettle); ok {
		t.Fatal("第一拍不该换，需连续两拍")
	}
	out, ok := settlePools(cur, cand, false, &autoSettle)
	if !ok || out.Rank[0] != "b" {
		t.Fatalf("连续两拍 50%% 领先应换线：ok=%v top=%v", ok, out.Rank)
	}
}

func TestSettleStableSwitchesOnMoreCoverage(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 2, Bps: 500})
	cand := poolOf(rankRow{N: "b", Cov: 3, Bps: 20}, rankRow{N: "a", Cov: 2, Bps: 500})
	out, ok := settlePools(cur, cand, false, &autoSettle)
	if !ok || out.Rank[0] != "b" {
		t.Fatalf("多覆盖一个站应立即换：ok=%v top=%v", ok, out.Rank)
	}
}

func TestSettleStableSwitchesWhenCurrentGone(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	cand := poolOf(rankRow{N: "b", Cov: 3, Bps: 50})
	out, ok := settlePools(cur, cand, false, &autoSettle)
	if !ok || out.Rank[0] != "b" {
		t.Fatalf("当前首位失效应立即换：ok=%v top=%v", ok, out.Rank)
	}
}

func TestSettleSwitchesWithRotatingChallengers(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	b := poolOf(rankRow{N: "b", Cov: 3, Bps: 160}, rankRow{N: "a", Cov: 3, Bps: 100})
	c := poolOf(rankRow{N: "c", Cov: 3, Bps: 160}, rankRow{N: "a", Cov: 3, Bps: 100})
	if _, ok := settlePools(cur, b, false, &autoSettle); ok {
		t.Fatal("挑战者第一拍不该换")
	}
	out, ok := settlePools(cur, c, false, &autoSettle)
	if !ok || out.Rank[0] != "c" {
		t.Fatalf("两拍都明显更快，换人不该清零：ok=%v top=%v", ok, out.Rank)
	}
}

func TestSettleSameTopAdoptsCandidate(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100}, rankRow{N: "b", Cov: 3, Bps: 90})
	cand := poolOf(rankRow{N: "a", Cov: 3, Bps: 220}, rankRow{N: "c", Cov: 3, Bps: 80})
	out, ok := settlePools(cur, cand, false, &autoSettle)
	if !ok || out.Rank[0] != "a" || len(out.Rows) != 2 {
		t.Fatalf("首位没变时应采纳新读数与成员：ok=%v out=%v", ok, out.Rank)
	}
}

func TestSettleEmptyCandidateKeepsPool(t *testing.T) {
	autoSettle.clear()
	cur := poolOf(rankRow{N: "a", Cov: 3, Bps: 100})
	if out, ok := settlePools(cur, Pools{}, false, &autoSettle); ok || len(out.Rank) != 1 {
		t.Fatalf("空候选不能把池清空：ok=%v out=%v", ok, out.Rank)
	}
}
