package main

// 页面读数与排序结果同源用例。
//
// 线上现场（2026-12-09）：池表把 n0149（四站均值 197K/s）排在 n0184（266K/s）前面，
// 页面却显示相反。根因是"排序读一套样本、页面读另一套"，外加可达标记不过期
// 把死线撑成满覆盖、吞吐退化为 0，排序最终退回按名字排。
//
// pools5_test.go 已把"排序 = 冻结读数"钉死；这里补最后一段：
// 页面接口拿到的读数必须逐条等于冻结读数，且顺序就是池内排名。

import "testing"

// TestPoolSpeedMatchesRank 页面接口的读数必须与排名逐位对齐。
func TestPoolSpeedMatchesRank(t *testing.T) {
	const slow, fast = "n0149", "n0184"
	for _, s := range poolStations {
		setSite(slow, s, 197000)
		setSite(fast, s, 266000)
	}

	p := Pools{V: poolSchemaV}
	assignPools(&p, []string{slow, fast}, speedSnapshot())
	if len(p.Rank) != 2 || p.Rank[0] != fast {
		t.Fatalf("排序结果不对: %v", p.Rank)
	}

	sp := poolSpeed(p)
	for i, n := range p.Rank {
		row, ok := sp[n].(map[string]interface{})
		if !ok {
			t.Fatalf("页面读数缺少第 %d 条 %s", i, n)
		}
		if got := row["reach"].(int); got != p.Rows[i].Cov {
			t.Fatalf("%s 页面覆盖 %d 与冻结读数 %d 不一致", n, got, p.Rows[i].Cov)
		}
		if got := row["bps"].(int64); got != p.Rows[i].Bps {
			t.Fatalf("%s 页面吞吐 %d 与冻结读数 %d 不一致", n, got, p.Rows[i].Bps)
		}
	}

	// 排名靠前的那条，页面读数也必须更高：两者同源时不可能反过来。
	first, ok1 := sp[p.Rank[0]].(map[string]interface{})
	second, ok2 := sp[p.Rank[1]].(map[string]interface{})
	if !ok1 || !ok2 {
		t.Fatal("页面读数缺失")
	}
	if first["bps"].(int64) < second["bps"].(int64) {
		t.Fatalf("排列在前的吞吐反而更低: %v < %v", first["bps"], second["bps"])
	}
}

// TestPoolSpeedFallsBackToSameRule 没有冻结读数时，现算也必须走同一套判定，
// 不能退回到另一份算法（历史上这里退回过实时口径，导致页面与排序打架）。
func TestPoolSpeedFallsBackToSameRule(t *testing.T) {
	const n = "n0911"
	for _, s := range poolStations[:2] {
		setSite(n, s, 300<<10)
	}
	// 池表只有排名、没有冻结读数（老格式或被裁剪过）。
	p := Pools{V: poolSchemaV, Rank: []string{n}, First: 1}
	sp := poolSpeed(p)
	row, ok := sp[n].(map[string]interface{})
	if !ok {
		t.Fatal("缺冻结读数时页面读数为空")
	}
	if got := row["reach"].(int); got != 2 {
		t.Fatalf("回退判定算出的覆盖 %d，应为 2", got)
	}
	if got := row["bps"].(int64); got != 300<<10 {
		t.Fatalf("回退判定算出的吞吐 %d，应为 %d", got, 300<<10)
	}
}
