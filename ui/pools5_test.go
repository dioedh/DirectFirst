package main

// 排序口径的回归用例。全部走唯一入口 assignPools / statOf，
// 不再有"实时版"与"快照版"两条路可比对——那正是被重写掉的旧实现。

import (
	"fmt"
	"testing"
)

// setSite 造一条"该站覆盖成立"的证据：可达标记与吞吐样本同时写入。
//
// 真实测速（sampleSites）就是先判该站可达、再写吞吐，两列一起新鲜才算覆盖。
// 只写吞吐不写可达，测出来是"样本存在但覆盖为 0"；只写可达不写吞吐，
// 是"连得上但一字节都跑不动"。两种残缺都不该算覆盖。
func setSite(n string, s int, bps int64) {
	if bps <= 0 {
		return
	}
	speedSetReach(n, s, 1)
	speedSetSite(n, s, bps)
}

// TestStatOfCountsCoveredOnly 覆盖由单条记录决定：写吞吐即成立，判死即作废。
//
// 旧模型把"可达"与"吞吐"拆成两列，只写吞吐会被算成 0 站覆盖——那正是
// 死线靠旧吞吐撑覆盖的结构缺陷。新模型每条记录自带 ok，写入即一致。
func TestStatOfCountsCoveredOnly(t *testing.T) {
	const full, reachOnly, bpsOnly = "n0801", "n0802", "n0803"

	for _, s := range poolStations {
		setSite(full, s, 500<<10)
	}
	// 只写可达标记、没有吞吐：连得上但跑不动，不算覆盖。
	for _, s := range poolStations {
		speedSetReach(reachOnly, s, 1)
	}
	// 写吞吐：同一条记录同时成立，必须算覆盖。
	for _, s := range poolStations {
		speedSetSite(bpsOnly, s, 800<<10)
	}
	// 写过后再判死：旧样本立刻作废，不得残留覆盖。
	speedDropSite(bpsOnly, siteGG)

	m := speedSnapshot()
	if got, want := statOf(m, full).Cover, len(poolStations); got != want {
		t.Fatalf("四站齐备的线覆盖算成 %d，应为 %d", got, want)
	}
	if got := statOf(m, reachOnly).Cover; got != 0 {
		t.Fatalf("只有可达标记、没有吞吐样本却记了 %d 站覆盖", got)
	}
	if got, want := statOf(m, bpsOnly).Cover, len(poolStations)-1; got != want {
		t.Fatalf("写吞吐后判死一站，覆盖算成 %d，应为 %d", got, want)
	}
	if got := statOf(m, "不存在").Cover; got != 0 {
		t.Fatalf("样本里没有的线算出了覆盖 %d", got)
	}
	// 可达站数必须与吞吐站数分开算：标尺没拉下来不代表站连不上。
	if got, want := statOf(m, full).Reach, len(poolStations); got != want {
		t.Fatalf("四站吞吐的线可达算成 %d，应为 %d", got, want)
	}
	if got := statOf(m, reachOnly).Reach; got != len(poolStations) {
		t.Fatalf("四站只可达的线可达算成 %d，应为 %d", got, len(poolStations))
	}
	if got, want := statOf(m, bpsOnly).Reach, len(poolStations)-1; got != want {
		t.Fatalf("判死一站后可达算成 %d，应为 %d", got, want)
	}
}

// TestAssignPoolsReachBeatsCover 四站可达、只有一站测出吞吐的慢线，
// 仍要排在两站有吞吐的快线前面：覆盖站点优先是既定口径，吞吐只在同
// 覆盖档内比较。
func TestAssignPoolsReachBeatsCover(t *testing.T) {
	const slow, fast = "n0821", "n0822"
	for _, s := range poolStations {
		speedSetReach(slow, s, 1)
	}
	speedSetSite(slow, siteGH, 20<<10)
	for _, s := range poolStations[:2] {
		speedSetSite(fast, s, 900<<10)
	}
	var p Pools
	if !assignPools(&p, []string{fast, slow}, speedSnapshot()) {
		t.Fatalf("排名应当变化，却判为未变")
	}
	if len(p.Rank) != 2 || p.Rank[0] != slow {
		t.Fatalf("排名 %v，四站可达的线应排第一", p.Rank)
	}
	if want := len(poolStations); p.Rows[0].Cov != want {
		t.Fatalf("页面显示通过 %d 站，应为 %d", p.Rows[0].Cov, want)
	}
}

// TestAssignPoolsNeedsReachAndBps 只有一站可达的线、或完全拉不动的线不
// 许入池：前者不够用，后者是卡死。
func TestAssignPoolsNeedsReachAndBps(t *testing.T) {
	const one, dead = "n0831", "n0832"
	speedSetSite(one, siteTG, 500<<10)
	for _, s := range poolStations {
		speedSetReach(dead, s, 1)
	}
	var p Pools
	assignPools(&p, []string{one, dead}, speedSnapshot())
	if len(p.Rank) != 0 {
		t.Fatalf("不该入池的线进了排名表：%v", p.Rank)
	}
}

// TestStatOfMeanAndTop 均值只对覆盖站求，最快站单独给出。
func TestStatOfMeanAndTop(t *testing.T) {
	const n = "n0812"
	setSite(n, siteTG, 100<<10)
	setSite(n, siteGG, 400<<10)
	setSite(n, siteGH, 700<<10)

	st := statOf(speedSnapshot(), n)
	if st.Cover != 3 {
		t.Fatalf("覆盖算成 %d，应为 3", st.Cover)
	}
	if want := int64((100 + 400 + 700) << 10 / 3); st.Mean != want {
		t.Fatalf("平均吞吐 %d，应为 %d", st.Mean, want)
	}
	if st.Top != 700<<10 {
		t.Fatalf("最快站吞吐 %d，应为 %d", st.Top, 700<<10)
	}
}

// TestRankLessTwoTiers 排序只有两档：覆盖 → 平均吞吐 → 名字。延迟不参与。
func TestRankLessTwoTiers(t *testing.T) {
	const wide, fast, mid = "n0821", "n0822", "n0823"
	for _, s := range poolStations[:3] {
		setSite(wide, s, 100<<10)
	}
	for _, s := range poolStations[:2] {
		setSite(fast, s, 900<<10)
		setSite(mid, s, 500<<10)
	}
	m := speedSnapshot()
	w, f, mi := statOf(m, wide), statOf(m, fast), statOf(m, mid)

	if !rankLess(wide, w, fast, f) {
		t.Fatal("覆盖站数没有排在吞吐之前")
	}
	if !rankLess(fast, f, mid, mi) {
		t.Fatal("同覆盖下吞吐更高的没排前面")
	}
	// 同覆盖同吞吐只能按名字稳定序。
	const a, b = "n0824", "n0825"
	for _, s := range poolStations[:2] {
		setSite(a, s, 600<<10)
		setSite(b, s, 600<<10)
	}
	sa, sb := statOf(speedSnapshot(), a), statOf(speedSnapshot(), b)
	if !rankLess(a, sa, b, sb) {
		t.Fatal("同覆盖同吞吐时没有退回名字稳定序")
	}
	if rankLess(b, sb, a, sa) {
		t.Fatal("同覆盖同吞吐时顺序不稳定")
	}
}

// TestAssignPoolsRankAndRowsAgree 排名与冻结读数必须逐位同源。
func TestAssignPoolsRankAndRowsAgree(t *testing.T) {
	const slow, fast = "n0149", "n0184"
	for _, s := range poolStations {
		setSite(slow, s, 197000)
		setSite(fast, s, 266000)
	}

	p := Pools{V: poolSchemaV}
	assignPools(&p, []string{slow, fast}, speedSnapshot())

	if len(p.Rank) != 2 {
		t.Fatalf("两条合格线没都进池: %v", p.Rank)
	}
	if p.Rank[0] != fast {
		t.Fatalf("同覆盖下吞吐更高的没排首位: %v", p.Rank)
	}
	if len(p.Rows) != len(p.Rank) {
		t.Fatalf("冻结读数条数与排名不一致: rows=%d rank=%d", len(p.Rows), len(p.Rank))
	}
	for i, r := range p.Rows {
		if r.N != p.Rank[i] {
			t.Fatalf("第 %d 行读数归属错位: rows=%s rank=%s", i, r.N, p.Rank[i])
		}
		if r.Cov != len(poolStations) {
			t.Fatalf("覆盖数没写进冻结读数: %+v", r)
		}
	}
	// 页面读的就是这份读数：同覆盖下吞吐必须逐条递减。
	for i := 1; i < len(p.Rows); i++ {
		if p.Rows[i-1].Bps < p.Rows[i].Bps {
			t.Fatalf("页面读数没有按吞吐递减: %v", p.Rows)
		}
	}
}

// TestAssignPoolsCoverBeatsSpeed 覆盖多的必须压倒吞吐快的。
func TestAssignPoolsCoverBeatsSpeed(t *testing.T) {
	const wide, quick = "n0901", "n0902"
	for _, s := range poolStations {
		setSite(wide, s, 1000)
	}
	for _, s := range poolStations[:2] {
		setSite(quick, s, 900000)
	}
	p := Pools{V: poolSchemaV}
	assignPools(&p, []string{quick, wide}, speedSnapshot())
	if len(p.Rank) < 2 || p.Rank[0] != wide {
		t.Fatalf("覆盖 3 站的慢线没排到覆盖 2 站的快线前面: %v", p.Rank)
	}
}

// TestAssignPoolsZeroReachStaysOut 零覆盖一律不进池，避免死线占槽。
func TestAssignPoolsZeroReachStaysOut(t *testing.T) {
	const dead = "n0903"
	// 只留可达标记：等价于连得上但跑不动，覆盖必须为 0。
	for _, s := range poolStations {
		speedSetReach(dead, s, 1)
	}
	p := Pools{V: poolSchemaV}
	assignPools(&p, []string{dead}, speedSnapshot())
	if len(p.Rank) != 0 {
		t.Fatalf("零覆盖节点进了池: %v", p.Rank)
	}
	if len(p.Rows) != 0 {
		t.Fatalf("池空却留下了冻结读数: %v", p.Rows)
	}
}

// TestAssignPoolsCapsAndFirst 池容量与首选拔位按常量强制执行。
func TestAssignPoolsCapsAndFirst(t *testing.T) {
	names := make([]string, 0, poolRankCap+5)
	for i := 0; i < poolRankCap+5; i++ {
		// 必须用真实命名格式（n + 四位数字），否则写入样本时会被 isNodeName 拒掉。
		n := fmt.Sprintf("n2%03d", i)
		names = append(names, n)
		// 覆盖数随序号递减，保证入池顺序确定。
		for _, s := range poolStations[:2+i%2] {
			setSite(n, s, int64(400-i*10)<<10)
		}
	}
	p := Pools{V: poolSchemaV}
	assignPools(&p, names, speedSnapshot())
	if len(p.Rank) != poolRankCap {
		t.Fatalf("池内条数 %d，应为 %d", len(p.Rank), poolRankCap)
	}
	if p.First != firstCap {
		t.Fatalf("首选条数 %d，应为 %d", p.First, firstCap)
	}
	if len(poolFirst(&p)) != firstCap || len(poolAlt(&p)) != altCap {
		t.Fatalf("首选/备选切分不对: first=%d alt=%d", len(poolFirst(&p)), len(poolAlt(&p)))
	}
}

// TestAssignPoolsIdempotent 同一份样本重复重排必须完全静默（changed=false）。
func TestAssignPoolsIdempotent(t *testing.T) {
	const a, b2 = "n0861", "n0862"
	for _, s := range poolStations[:2] {
		setSite(a, s, 300<<10)
		setSite(b2, s, 200<<10)
	}
	m := speedSnapshot()
	p := Pools{V: poolSchemaV}
	if !assignPools(&p, []string{a, b2}, m) {
		t.Fatal("首次重排没有报告变化")
	}
	if assignPools(&p, []string{a, b2}, m) {
		t.Fatal("同一份样本二次重排仍报告变化：排名不稳定")
	}
}

// TestAliveCountUsesSameRule 可用条数与排序同一口径。
func TestAliveCountUsesSameRule(t *testing.T) {
	const ok1, reachOnly = "n0871", "n0872"
	setSite(ok1, siteTG, 100<<10)
	for _, s := range poolStations {
		speedSetReach(reachOnly, s, 1)
	}
	m := speedSnapshot()
	if got := aliveCount(m, []string{ok1, reachOnly, "不存在"}); got != 1 {
		t.Fatalf("可用条数算成 %d，应为 1", got)
	}
}
