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
	// udpFirstCap UDP 出口组最多挂几条：与主出口组同宽，保持 fallback 顶线能力。
	udpFirstCap = 5
)

// poolStations 四个基线站，顺序即健康列展示顺序。
//
// YouTube 的规则开关跟随 Google（gg），但健康样本必须独立采集、独立计分：
// 同一个 Google 域名可达，不代表 www.youtube.com / googlevideo 视频链路可达。
// 把 yt 映射成 gg 会让“gstatic 能通、YouTube 打不开”的线拿到同样的覆盖分，
// 这是“有节点但 YouTube 出不去”的结构性漏判，不是某个域名的小毛病。
var poolStations = []int{siteGG, siteYT, siteTG, siteGH}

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
// 能力表从当前配置读取；读不到时按"全部不能 UDP"处理。
func assignPools(p *Pools, all []string, m speedSnap) bool {
	return assignPoolsWithCaps(p, all, m, loadNodeCaps())
}

// assignPoolsBoot 开机恢复专用：样本/能力表可能还没齐，UDP 组按磁盘原样保留，
// 不允许因为"这一拍没有候选"就清空。运行期由 assignPools 按新鲜失败样本清空。
func assignPoolsBoot(p *Pools, all []string, m speedSnap) bool {
	return assignPoolsBootWithCaps(p, all, m, loadNodeCaps())
}

func assignPoolsBootWithCaps(p *Pools, all []string, m speedSnap, caps map[string]nodeCap) bool {
	return assignPoolsMode(p, all, m, caps, false)
}

func assignPoolsWithCaps(p *Pools, all []string, m speedSnap, caps map[string]nodeCap) bool {
	return assignPoolsMode(p, all, m, caps, true)
}

// assignPoolsMode 主排名与 UDP 排名同源同门槛，各自独立截断。
//
// 主排名仍是"覆盖站数 → 平均吞吐"，决定 TCP 与 MATCH 出口；
// UDP 排名只在声明可承载 UDP 的节点里排，决定 QUIC/HTTP3 出口。
// 两条表同时更新，避免主路径换到 HTTP-only 节点后 QUIC 全网无出口。
// updateUDP=false 时只更新主表，UDP 组按磁盘原样保留，供开机恢复使用。
func assignPoolsMode(p *Pools, all []string, m speedSnap, caps map[string]nodeCap, updateUDP bool) bool {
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
		// yt 该节点在 YouTube 站有新鲜可达样本。排序仍用 st，
		// 这个标记只负责“首选段至少留一条 YouTube 能连的线”，
		// 避免四条线全过 gstatic、却全部打不开 YouTube 时整组一起失效。
		yt bool
	}
	// 排序权重只算开启的站（理由见 statSites）。三个用户开关全关时退回三站口径，
	// 并把派生的 yt 一起打开：池还要服务 MATCH 兜底的其他域，不能因为全关就把池清空。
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
	on["yt"] = on["gg"]
	minReach := 2
	if enableN < minReach {
		minReach = enableN
	}
	cands := make([]cand, 0, len(all))
	udpCands := make([]cand, 0, len(all))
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
		c := cand{n: n, st: st, yt: siteFresh(m, n, siteYT)}
		cands = append(cands, c)
		if caps[n].UDP {
			udpCands = append(udpCands, c)
		}
	}
	changed := false

	// 新候选不足当前池一半时保留原池，不重排。样本 15 分钟一批老化：22:41 测的
	// 15 条到 22:56 陆续过期、只剩 1 条还算新鲜，旧逻辑照排就把 15 条削成 1 条
	// （现场实录：池 1 条、页面显示全不可用，而出口 gstatic 204 / youtube 200 是通的）。
	// 用"一半"而不是"填满容量"，正常测速后候选远多于一半，不会被这条挡住。
	mainHold := len(p.Rank) >= firstCap && len(cands)*2 < len(p.Rank)
	if !mainHold {
		sort.SliceStable(cands, func(i, j int) bool {
			return rankLess(cands[i].n, cands[i].st, cands[j].n, cands[j].st)
		})
		n := len(cands)
		if n > poolRankCap {
			n = poolRankCap
		}
		cands = cands[:n]
		// 首选段至少保留一条 YouTube 新鲜的线。排序仍按覆盖/吞吐，
		// 只在“没有任何一条 YT 线”时把候补里最好的一条换进末位，
		// 不改变其余名次，也不把整池交给 YouTube 特判。
		if n > 0 {
			firstN := n
			if firstN > firstCap {
				firstN = firstCap
			}
			hasYT := false
			for i := 0; i < firstN; i++ {
				if cands[i].yt {
					hasYT = true
					break
				}
			}
			if !hasYT && firstN > 0 {
				for j := firstN; j < n; j++ {
					if cands[j].yt {
						cands[firstN-1], cands[j] = cands[j], cands[firstN-1]
						break
					}
				}
			}
		}
		rank := make([]string, 0, n)
		rows := make([]rankRow, 0, n)
		for _, c := range cands {
			rank = append(rank, c.n)
			rows = append(rows, rankRow{N: c.n, Cov: c.st.Reach, Bps: c.st.Mean})
		}
		first := len(rank)
		if first > firstCap {
			first = firstCap
		}
		if !sameStr(p.Rank, rank) || p.First != first || !sameRows(p.Rows, rows) {
			changed = true
		}
		p.Rank = rank
		p.First = first
		p.Rows = rows
	}

	// UDP 表独立收敛。没有 UDP 候选时不能无脑清空：样本没轮到这块时
	// 旧组还在工作；只有旧成员确实被新一轮样本测过、且全不合格，才清空。
	// 新候选不足旧组一半时也保留旧组，让 fallback 仍有顶线余量。
	if updateUDP {
		if len(udpCands) > 0 {
			if len(p.UDPRank) >= 3 && len(udpCands)*2 < len(p.UDPRank) {
				return changed
			}
			sort.SliceStable(udpCands, func(i, j int) bool {
				return rankLess(udpCands[i].n, udpCands[i].st, udpCands[j].n, udpCands[j].st)
			})
			n := len(udpCands)
			if n > udpFirstCap {
				n = udpFirstCap
			}
			udpCands = udpCands[:n]
			// QUIC 出口同样至少留一条 YouTube 新鲜的线；组里有 UDP 能力
			// 却没有 YouTube 证据时，视频仍会先撞在 QUIC 上失败。
			if n > 0 {
				hasYT := false
				for i := 0; i < n; i++ {
					if udpCands[i].yt {
						hasYT = true
						break
					}
				}
				if !hasYT {
					for j := 0; j < n; j++ {
						if udpCands[j].yt {
							udpCands[0], udpCands[j] = udpCands[j], udpCands[0]
							break
						}
					}
				}
			}
			rank := make([]string, 0, n)
			for _, c := range udpCands {
				rank = append(rank, c.n)
			}
			first := len(rank)
			if !sameStr(p.UDPRank, rank) || p.UDPFirst != first {
				changed = true
			}
			p.UDPRank = rank
			p.UDPFirst = first
		} else if len(p.UDPRank) > 0 {
			// “没有 UDP 候选”不等于“旧成员都已实测不能 UDP”。
			// 能力表来自 config.yaml：配置没读回、或某条旧成员不在表里时，
			// 这里是未知，不是失败。只有旧成员全部在能力表里、且至少一条
			// 有新鲜样本且声明 udp=false，才允许清空；否则保留磁盘组。
			known, failed := 0, false
			for _, n := range p.UDPRank {
				c, ok := caps[n]
				if !ok {
					continue
				}
				known++
				if c.UDP {
					continue
				}
				if nodeFresh(m, n) {
					failed = true
				}
			}
			if known == len(p.UDPRank) && known > 0 && failed {
				changed = true
				p.UDPRank = nil
				p.UDPFirst = 0
				logf("udp pool cleared: 旧组员全部有新鲜样本且能力表声明 udp=false")
			} else if known < len(p.UDPRank) {
				logf("udp pool preserved: 能力表不完整 known=%d/%d", known, len(p.UDPRank))
			}
		}
	}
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
// 只给手动动作（全量测速、一键重拉、池内测速）用；自动路径走 reloadPoolsAuto，
// 由追快模式决定要不要换首位。
func reloadPoolsForce() bool {
	autoSettle.clear()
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
	return len(p.Rank) > 0 || len(p.UDPRank) > 0
}

// reloadPoolsAuto 自动路径：重排后用追快模式收敛，再决定是否下发。
//
// 追快开着：证据排名一变就采纳（与旧行为一致）。
// 追快关着：当前首位仍有效且未被明显超过时保持原排名，不落盘、不重载配置；
// 只有当前首位失效，或新首位覆盖更多/吞吐高出 50% 连续两拍，才换。
func reloadPoolsAuto() bool {
	poolOpMu.Lock()
	p := loadPools()
	p.sanitize(validNodes())
	cand := p
	if !assignPools(&cand, listNodes(), speedSnapshot()) {
		poolOpMu.Unlock()
		return false
	}
	sameMain := sameStr(p.Rank, cand.Rank) && p.First == cand.First
	udpChanged := !sameStr(p.UDPRank, cand.UDPRank) || p.UDPFirst != cand.UDPFirst
	if sameMain && !udpChanged {
		// 名次没动，只是冻结读数更新：落盘给页面看新数字，不重建出口组。
		// 否则每 30 秒一次吞吐采样都会触发配置重载。
		if !sameRows(p.Rows, cand.Rows) {
			savePools(cand)
		}
		poolOpMu.Unlock()
		return false
	}
	// UDP 组与主组互不影响：主排名被追快模式压住时，UDP 排名变了也要下发，
	// 否则 QUIC 会一直挂在旧组上。
	if sameMain && udpChanged {
		savePools(cand)
		poolOpMu.Unlock()
		mu.Lock()
		err := setGroupProxies(cand)
		mu.Unlock()
		if err != nil {
			logf("reload udp pool failed: %v", err)
			return false
		}
		return len(cand.UDPRank) > 0
	}
	out, changed := settlePools(p, cand, fastMode(), &autoSettle)
	if !changed {
		if !udpChanged {
			poolOpMu.Unlock()
			return false
		}
		// 主排名维持原样，但 UDP 组要跟上新样本；只改 UDP 字段后下发。
		out.UDPRank = cand.UDPRank
		out.UDPFirst = cand.UDPFirst
		changed = true
	}
	savePools(out)
	poolOpMu.Unlock()

	mu.Lock()
	err := setGroupProxies(out)
	mu.Unlock()
	if err != nil {
		logf("reload pools failed: %v", err)
		return false
	}
	logf("pool settle: %s", poolSummary(out))
	return len(out.Rank) > 0 || len(out.UDPRank) > 0
}

// siteFresh 单站是否在保鲜期内“连得上”。只看可达，不要求测出吞吐：
// 排名权重仍用 statSites 的 Reach；本函数只用于首选段的 YouTube 保底判断。
func siteFresh(m speedSnap, n string, s int) bool {
	if s < 0 || s >= siteN {
		return false
	}
	si, ok := m[n]
	if !ok {
		return false
	}
	ss := si.S[s]
	return ss.OK && ss.At > 0 && time.Since(time.Unix(ss.At, 0)) <= speedTTL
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
