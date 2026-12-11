package main

// 排名层 v5（整份重写；旧 pools5.go 的"可达列 + 吞吐列"两路判定已删除）。
//
// 排序口径只有一份，就在 statOf / rankLess：
//  1. 覆盖站数（TG/GG/YT/GH 里新鲜且吞吐>0 的站数）降序
//  2. 覆盖站平均吞吐降序
//  3. 同覆盖同吞吐按名字稳定序
//
// 每个站只有一条记录 {ok,bps,at}，所以"覆盖"与"吞吐"天然同源，不会算出
// "覆盖 3 站但吞吐 0"这种退回按名字排的分裂结果。延迟不测、不排、不显示。

import (
	"sort"
	"time"
)

const (
	// firstCap 首选条数，固定 5（内核出口组在用）。
	firstCap = 5
	// altCap 备选条数，固定 10。
	altCap = 10
	// poolAllCap 池内条数（首选+备选）。
	poolAllCap = firstCap + altCap
	// poolRankCap 排名表保留条数。
	poolRankCap = poolAllCap
)

// poolStations 三个基线站，顺序即页面展示顺序。
// siteYT 不单独成站：YouTube 与 Google 同源，合并开关后探 yt 等于探 gg，
// 多一站只会白吃探测预算，并让覆盖数虚高却没有区分度。
var poolStations = []int{siteGG, siteTG, siteGH}

// nodeStat 一条线的排序键，三个字段由同一次扫描算出。
// nodeStat 一条线的统计口径。
//
// Reach 是"站能不能连上"（四站轻探测通过即可）；Cover 是"站能不能拉动
// 数据"（测出吞吐）。对外显示的"通过几站"一律用 Reach：旧口径只认吞吐，
// 标尺没拉下来就整条线显示 0 站，与实测四站全通完全对不上。
type nodeStat struct {
	Reach int   // 可达站数
	Cover int   // 测出吞吐的站数
	Mean  int64 // 覆盖站平均吞吐 B/s
	Top   int64 // 覆盖站里最快一站
}

// statOf 页面与置标的统计入口：四站全算。
func statOf(m speedSnap, n string) nodeStat { return statSites(m, n, nil) }

// statSites 只统计 on 里开启的站；on 为 nil 时不筛（四站全算）。
//
// 池表排序走筛过的口径：关掉的站不承载流量，拿它的可达数当权重，
// 会让"只对已关闭站有效"的线抢到首选位。
//
// fresh=true 只看保鲜期内（speedTTL）的结论，供入池与排序使用：过期的吞吐
// 不能再撑一条线占位。fresh=false 保留最后一次结论，只供显示层回答"这条
// 线上次通的时候是通的"，避免"没测"被当成"不通"。
func statSites(m speedSnap, n string, on map[string]bool) nodeStat {
	return statSitesAt(m, n, on, true)
}

// statSitesKnown 不看保鲜期的同口径统计：任何时刻写过 OK 就算能通。
func statSitesKnown(m speedSnap, n string, on map[string]bool) nodeStat {
	return statSitesAt(m, n, on, false)
}

// nodeFresh 本轮是否真有这只节点的保鲜期样本。
//
// 用来把"测了不通"和"根本没测到"分开：免费源动辄上千条，一轮测速跑不完，
// 没进队列的节点不能当成死节点记一次账，否则订阅会被一轮轮误标成僵尸。
func nodeFresh(m speedSnap, n string) bool {
	si, ok := m[n]
	if !ok || n == "" {
		return false
	}
	for _, s := range poolStations {
		if s < 0 || s >= siteN {
			continue
		}
		if ss := si.S[s]; ss.At > 0 && time.Since(time.Unix(ss.At, 0)) <= speedTTL {
			return true
		}
	}
	return false
}

func statSitesAt(m speedSnap, n string, on map[string]bool, fresh bool) nodeStat {
	si, ok := m[n]
	if !ok || n == "" {
		return nodeStat{}
	}
	var st nodeStat
	var sum int64
	for _, s := range poolStations {
		if s < 0 || s >= siteN {
			continue
		}
		if on != nil && !on[siteKey[s]] {
			continue
		}
		ss := si.S[s]
		if ss.At <= 0 {
			continue
		}
		if fresh && time.Since(time.Unix(ss.At, 0)) > speedTTL {
			continue
		}
		if !ss.OK {
			continue
		}
		st.Reach++
		if ss.Bps <= 0 {
			continue
		}
		st.Cover++
		sum += ss.Bps
		if ss.Bps > st.Top {
			st.Top = ss.Bps
		}
	}
	if st.Cover > 0 {
		st.Mean = sum / int64(st.Cover)
	}
	return st
}

// rankLess 唯一排序口径：可达站多者前 → 平均吞吐高者前 → 吞吐站多者前 → 名字稳定序。
func rankLess(an string, a nodeStat, bn string, b nodeStat) bool {
	if a.Reach != b.Reach {
		return a.Reach > b.Reach
	}
	if a.Mean != b.Mean {
		return a.Mean > b.Mean
	}
	if a.Cover != b.Cover {
		return a.Cover > b.Cover
	}
	return an < bn
}

// poolFirst 首选段（内核组在用）。
func poolFirst(p *Pools) []string {
	if p == nil || p.First <= 0 || len(p.Rank) == 0 {
		return nil
	}
	if p.First > len(p.Rank) {
		return p.Rank
	}
	return p.Rank[:p.First]
}

// poolAlt 备选段。
func poolAlt(p *Pools) []string {
	if p == nil || p.First < 0 || p.First >= len(p.Rank) {
		return nil
	}
	return p.Rank[p.First:]
}

func poolFirstOf(p Pools) []string { return poolFirst(&p) }

func sameStr(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// rankRow 排名表里一行的冻结读数，排序依据与页面数字同源。
type rankRow struct {
	N   string `json:"n"`
	Cov int    `json:"c"`
	Bps int64  `json:"b"`
}

// freshSampleCount 全局新鲜样本条数（四站范围内，不按开关过滤）。
// 只用来判断"现在到底有没有样本可依"，不参与排序。
func freshSampleCount(m speedSnap) int {
	cnt := 0
	for _, si := range m {
		for _, s := range poolStations {
			ss := si.S[s]
			if ss.At <= 0 || !ss.OK {
				continue
			}
			if time.Since(time.Unix(ss.At, 0)) > speedTTL {
				continue
			}
			cnt++
		}
	}
	return cnt
}

// assignPools 用给到的样本重算排名表，幂等。全模块唯一的排序落点。
func assignPools(p *Pools, all []string, m speedSnap) bool {
	if p == nil {
		return false
	}
	// 一条新鲜样本都没有时绝不重排。排序的唯一依据就是样本，零样本重排
	// 只会算出空池——routeGuard 每 30 秒做一次成员校验，顺手把重排也做了，
	// 样本一过期（15 分钟）就会把整池洗空：用户什么都没点，池自己没了。
	if freshSampleCount(m) == 0 {
		return false
	}
	type cand struct {
		n  string
		st nodeStat
	}
	// 排序权重只算开启的站（理由见 statSites）。四站全关时退回四站口径：
	// 池还要服务 MATCH 兜底的其他域，不能因为四个开关都关就把池清空。
	on := siteOnMap()
	enableN := 0
	for _, k := range siteOnKeys {
		if on[k] {
			enableN++
		}
	}
	if enableN == 0 {
		for _, k := range siteOnKeys {
			on[k] = true
		}
		enableN = len(siteOnKeys)
	}
	minReach := 2
	if enableN < minReach {
		minReach = enableN
	}
	cands := make([]cand, 0, len(all))
	seen := make(map[string]bool, len(all))
	for _, n := range all {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		st := statSites(m, n, on)
		// 入池门槛：开启的站里至少 minReach 站连得上，且至少一站真能拉动数据。
		// 只认吞吐会把"四站全通但标尺没拉下来"的线全扔掉；只认可达又会
		// 把卡死的线放进来。关掉的站不参与计数，否则关一格就等于白送一格门槛。
		if st.Reach < minReach || st.Cover == 0 {
			continue
		}
		cands = append(cands, cand{n: n, st: st})
	}
	// 新候选不足当前池一半时保留原池，不重排。样本 15 分钟一批老化：22:41 测的
	// 15 条到 22:56 陆续过期、只剩 1 条还算新鲜，旧逻辑照排就把 15 条削成 1 条
	// （现场实录：池 1 条、页面显示全不可用，而出口 gstatic 204 / youtube 200 是通的）。
	// 用"一半"而不是"填满容量"，正常测速后候选远多于一半，不会被这条挡住。
	if len(p.Rank) >= firstCap && len(cands)*2 < len(p.Rank) {
		return false
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return rankLess(cands[i].n, cands[i].st, cands[j].n, cands[j].st)
	})
	n := len(cands)
	if n > poolRankCap {
		n = poolRankCap
	}
	rank := make([]string, 0, n)
	rows := make([]rankRow, 0, n)
	for _, c := range cands[:n] {
		rank = append(rank, c.n)
		rows = append(rows, rankRow{N: c.n, Cov: c.st.Reach, Bps: c.st.Mean})
	}
	first := len(rank)
	if first > firstCap {
		first = firstCap
	}
	changed := !sameStr(p.Rank, rank) || p.First != first || !sameRows(p.Rows, rows)
	p.Rank = rank
	p.First = first
	p.Rows = rows
	return changed
}

// sameRows 冻结读数是否逐条一致。
func sameRows(a, b []rankRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// aliveCount 给定名单里有结论（覆盖>0）的条数。
func aliveCount(m speedSnap, names []string) int {
	cnt := 0
	for _, n := range names {
		if statOf(m, n).Cover > 0 {
			cnt++
		}
	}
	return cnt
}

// poolAliveCount 池内仍在保鲜期内的条数。
func poolAliveCount(p Pools) int {
	names := poolUnion(p)
	if len(names) == 0 {
		return 0
	}
	return aliveCount(speedSnapshot(), names)
}

// rankLive 单条线的当前排序键（页面/路由临时查询用）。
func rankLive(n string) nodeStat { return statOf(speedSnapshot(), n) }

// ---------------- 池下发 ----------------

// reloadPoolsForce 重排一次并无条件下发到内核出口组。
func reloadPoolsForce() bool {
	poolOpMu.Lock()
	p := loadPools()
	p.sanitize(validNodes())
	assignPools(&p, listNodes(), speedSnapshot())
	savePools(p)
	poolOpMu.Unlock()

	mu.Lock()
	err := setGroupProxies(p)
	mu.Unlock()
	if err != nil {
		logf("reload pools failed: %v", err)
		return false
	}
	return len(p.Rank) > 0
}

// reloadPoolsAfterVerify 只在下发内容确有变化时才下发，返回是否变化。
func reloadPoolsAfterVerify() bool {
	p := loadPools()
	if !poolNeedsSync(p, listNodes()) {
		return false
	}
	return reloadPoolsForce()
}

// siteCovered 单站是否"有效覆盖"：同一条记录里可达、吞吐>0、且仍新鲜。
// 页面统计与排序共用这一条判定，不允许另立口径。
func siteCovered(m speedSnap, n string, s int) bool {
	if s < 0 || s >= siteN {
		return false
	}
	si, ok := m[n]
	if !ok {
		return false
	}
	ss := si.S[s]
	if !ss.OK || ss.Bps <= 0 || ss.At <= 0 {
		return false
	}
	return time.Since(time.Unix(ss.At, 0)) <= speedTTL
}

// siteLastOK 单站"最后一次实测结论可用"：可达且测到过吞吐，不看保鲜期。
// 页面灯用这条：线路还在池里下发时，样本老化不代表该站断了，
// 否则一次夜间隔上十几小时没测，三盏灯就会一起灭成"全不可用"。
func siteLastOK(m speedSnap, n string, s int) bool {
	if s < 0 || s >= siteN {
		return false
	}
	si, ok := m[n]
	if !ok {
		return false
	}
	ss := si.S[s]
	return ss.OK && ss.Bps > 0 && ss.At > 0
}

// siteRecent 单站最近一次样本（任何结论）是否仍在保鲜期内：
// 页面据此把灯分成"通 / 未测 / 断"三态，过期只算未测，不能当成断。
func siteRecent(m speedSnap, n string, s int) (at int64, fresh bool) {
	if s < 0 || s >= siteN {
		return 0, false
	}
	si, ok := m[n]
	if !ok {
		return 0, false
	}
	ss := si.S[s]
	if ss.At <= 0 {
		return 0, false
	}
	return ss.At, time.Since(time.Unix(ss.At, 0)) <= speedTTL
}
