package main

// ============================================================================
// 池子系统（整体重写版，v3）
//
// 设计原则：站点只在一处定义（health.go 的 siteXxx / siteKey / siteGroup /
// siteURL），本文件不出现任何 yt/gg/tg/www/gh 字面量。新增一个站点只需要
// 在 health.go 的四个数组里各补一项，池子、配置生成、页面、日志全部自动跟上。
//
// 旧结构是四个具名字段 YT/GG/TG/WW，每个函数都要写四遍：
// 加站点时要改 30 多个函数，漏一处就是"某个池永远是空的"这种隐性缺陷。
// 现在改成与站点索引对齐的定长数组，漏改在编译期就报错。
// ============================================================================

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// 池结构版本。v3 起 List 是定长数组；读到 v1/v2 的具名字段自动迁移。
	poolSchemaV = 3

	// 每个池的默认容量。分站池各 5 个，既能覆盖"这个站点全死"的极端情况，
	// 又不会把 mihomo 组撑得太大。
	poolCap = 5

	// 池低于这个数就认为"未满"，补池循环会加速（8 秒一拍）。
	poolFloor = 5
)

// poolCaps 每池实际容量，0 表示不限。
// 通用池（WWW）是整份配置最后一条 MATCH 的落点，要接住所有不属于
// YT/GG/TG/GH 的境外流量。旧版"不限"会让它无限膨胀，页面和兜底清单都被撑大；
// 现在给 8 个上限——比其余四池宽，但仍然是有限候选。
var poolCaps = [siteN]int{5, 5, 5, 8, 5}

// capOf 取某站的池容量，0 表示不限。
func capOf(site int) int {
	if site < 0 || site >= siteN {
		return poolCap
	}
	return poolCaps[site]
}

// isFull 池是否已到该站容量；容量为 0 的池永远不满。
func isFull(site, n int) bool {
	if c := capOf(site); c > 0 {
		return n >= c
	}
	return false
}

// Pools 是池的唯一真源。
type Pools struct {
	V         int             `json:"v"`
	List      [siteN][]string `json:"list"`
	Share     []string        `json:"share"`
	Cursor    int             `json:"cursor"`
	LastApply string          `json:"last_apply"`
}

// poolsV2 是旧格式（四具名字段），只在 loadPools 迁移时使用。
type poolsV2 struct {
	V         int      `json:"v"`
	YT        []string `json:"yt"`
	GG        []string `json:"gg"`
	TG        []string `json:"tg"`
	WW        []string `json:"www"`
	Share     []string `json:"share"`
	Cursor    int      `json:"cursor"`
	LastApply string   `json:"last_apply"`
}

var lastReload time.Time

// poolList 返回某站点池的指针。越界时退回最后一个站点，
// 保证调用方永远拿到合法切片，不会 panic。
// validNodes 当前配置里真实存在的节点名集合。
// 返回 nil 表示读不到配置（开机早期 / 内核还没写出 config），调用方此时不要清池。
func validNodes() map[string]bool {
	names := listNodes()
	if len(names) == 0 {
		return nil
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// sanitize 剔除非当前配置里的池成员。
// 节点每次重建配置都会按位置重新编号（n0000…n0105），上一版的 n0112 在新配置里
// 可能根本不存在。这类"幽灵"不会自己消失：它没有健康记录，prunePool 认为"没测过"
// 不会踢，切换器拿它当候选却永远探不通，表现为某个池看着是满的、实际一半是死的。
func (p *Pools) sanitize(valid map[string]bool) bool {
	if len(valid) == 0 {
		return false
	}
	changed := false
	for s := 0; s < siteN; s++ {
		keep := p.List[s][:0]
		for _, n := range p.List[s] {
			if valid[n] {
				keep = append(keep, n)
			} else {
				changed = true
			}
		}
		p.List[s] = keep
	}
	if changed {
		logf("pool sanitize: 剔除不在当前配置里的池成员，%s", poolSummary(*p))
	}
	return changed
}

func poolList(p *Pools, site int) *[]string {
	if site < 0 || site >= siteN {
		site = siteN - 1
	}
	return &p.List[site]
}

func poolTotal(p Pools) int {
	n := 0
	for s := 0; s < siteN; s++ {
		n += len(p.List[s])
	}
	return n
}

// poolCounts 给 /api/state 用：{key: 数量, key_now: 当前节点}
func poolCounts(p Pools) map[string]interface{} {
	m := make(map[string]interface{}, siteN*2)
	for s := 0; s < siteN; s++ {
		m[siteKey[s]] = len(p.List[s])
		m[siteKey[s]+"_now"] = groupNow(siteGroup[s])
	}
	return m
}

// poolLists 给 /api/state 用：{key: [节点名...]}
func poolLists(p Pools) map[string]interface{} {
	m := make(map[string]interface{}, siteN)
	for s := 0; s < siteN; s++ {
		m[siteKey[s]] = p.List[s]
	}
	return m
}

// poolSpeed 每池当前节点的实测速率（KB/s），0 表示还没观测到。
// 页面靠它直接回答"现在这条选得对不对"。
func poolSpeed(p Pools) map[string]interface{} {
	m := make(map[string]interface{}, siteN)
	for s := 0; s < siteN; s++ {
		cur := groupNow(siteGroup[s])
		var kb int64
		if bps, ok := speedOf(cur); ok {
			kb = bps / 1024
		}
		m[siteKey[s]] = kb
	}
	return m
}

// poolLineN 每池覆盖的独立线路数。低于 2 说明池子实际没有冗余。
func poolLineN(p Pools) map[string]interface{} {
	m := make(map[string]interface{}, siteN)
	for s := 0; s < siteN; s++ {
		m[siteKey[s]] = poolLines(p.List[s])
	}
	return m
}

// poolSummary 给日志用："yt=5 gg=5 tg=5 www=5 gh=5"
func poolSummary(p Pools) string {
	s := ""
	for i := 0; i < siteN; i++ {
		if i > 0 {
			s += " "
		}
		s += fmt.Sprintf("%s=%d", siteKey[i], len(p.List[i]))
	}
	return s
}

// resLine 把 applyMatrix 的返回排成 "YT 5 / GG 5 / TG 5 / WW 5 / GH 5"，给 UI 文案用。
func resLine(res map[string]int) string {
	parts := make([]string, 0, siteN)
	for s := 0; s < siteN; s++ {
		parts = append(parts, fmt.Sprintf("%s %d", strings.ToUpper(siteKey[s]), res[siteKey[s]]))
	}
	return strings.Join(parts, " / ")
}

func inPool(p Pools, n string) bool {
	for s := 0; s < siteN; s++ {
		for _, x := range p.List[s] {
			if x == n {
				return true
			}
		}
	}
	return false
}

func capList(l []string, site int, changed *bool) []string {
	if c := capOf(site); c > 0 && len(l) > c {
		*changed = true
		return l[:c]
	}
	return l
}

// ---------------- 选池评分 ----------------
//
// 选池不再只看延迟。2026-12-06 实测：延迟 306ms 的节点只有 59KB/s，
// 延迟 511ms 的反而有 89KB/s，纯按延迟排会把用户锁死在最慢的那条线上。
// 现在吞吐占 80% 权重、延迟占 20%，延迟超过 1500ms 直接不进池。

// scoreOf 把吞吐与延迟合成一个分数，越大越好。
// 吞吐用对数刻度：32KB/s → 0 分，2MB/s → 100 分。
// 线性刻度下几十 KB 的差距只值 1~2 分，会被 200ms 的延迟差直接盖过去——
// 那正是"59KB/s@306ms 赢过 89KB/s@511ms"的原因，必须用对数放大低速区的差异。
func scoreOf(bps int64, d int) int {
	const (
		capBPS   = int64(2 << 20)
		floorBPS = int64(32 << 10)
	)
	if bps < floorBPS {
		bps = floorBPS
	}
	if bps > capBPS {
		bps = capBPS
	}
	thr := int(100 * math.Log2(float64(bps)/float64(floorBPS)) / math.Log2(float64(capBPS)/float64(floorBPS)))
	if thr < 0 {
		thr = 0
	}
	lat := 0
	if d > 0 && d < 1500 {
		lat = (1500 - d) * 100 / 1500
	}
	return thr*4 + lat
}

// nodeScore 节点在该站的综合分。
// 吞吐未知时用线路最好值兜底；线路也没记录就给中性值，
// 让新节点有机会进场，否则"未知"永远排在有记录的后面。
func nodeScore(node string, site int) int {
	bps, known := speedOf(node)
	if !known {
		if b := lineBest(node); b > 0 {
			bps = b
		} else {
			bps = 250 * 1024
		}
	}
	d, _ := hSite(node, site)
	return scoreOf(bps, d)
}

// lineQuotaOK 该节点所在线路在 pool 里是否还有名额。
func lineQuotaOK(pool []string, node string, limit int) bool {
	k := lineKey(node)
	n := 0
	for _, x := range pool {
		if x != node && lineKey(x) == k {
			n++
		}
	}
	return n < limit
}

// trimLines 纠正存量池的线路超额：某条线路成员超过 lineMaxPerPool 时，
// 用它分数最低的成员换成一个池外、其他线路、该站可用的节点。
//
// 为什么需要单独一段：addBest/pickRanked 只约束"新进来的"，管不到旧版本
// 已经塞进去的同机房成员。2026-12-06 升级后池里仍留着 3 个 202.50.253.x，
// 不主动纠正的话，新逻辑要到池子自然换血才生效。
func trimLines(p *Pools, all []string, changed *bool) {
	for site := 0; site < siteN; site++ {
		for pass := 0; pass < 6; pass++ {
			list := p.List[site]
			count := make(map[string]int, len(list))
			for _, n := range list {
				count[lineKey(n)]++
			}
			violated := ""
			for k, c := range count {
				if c > lineMaxOf(site) {
					violated = k
					break
				}
			}
			if violated == "" {
				break
			}
			// 池外是否有别的线路可用：没有就别换，换了只会把池子搞小
			rep := ""
			for _, n := range all {
				if hasStr(list, n) || lineKey(n) == violated {
					continue
				}
				if d, known := hSite(n, site); known && d > 0 {
					rep = n
					break
				}
			}
			if rep == "" {
				break
			}
			worst, worstScore := -1, 1<<30
			for i, n := range list {
				if lineKey(n) != violated {
					continue
				}
				if s := nodeScore(n, site); s < worstScore {
					worst, worstScore = i, s
				}
			}
			if worst < 0 {
				break
			}
			drop := list[worst]
			next := make([]string, 0, len(list))
			next = append(next, list[:worst]...)
			next = append(next, list[worst+1:]...)
			next = append(next, rep)
			p.List[site] = next
			*changed = true
			logf("line trim %s: 同线 %s 超额，换成 %s", siteKey[site], drop, rep)
		}
	}
}
// poolLines 池内覆盖了几条独立线路。
func poolLines(list []string) int {
	seen := map[string]bool{}
	for _, n := range list {
		seen[lineKey(n)] = true
	}
	return len(seen)
}

// pickRanked 按综合分选池，并强制线路多样：
// 先用"每线 2 个"的配额排一轮，不够放宽到 3，最后才不限。
// 这样池里覆盖的是几条真正独立的出口，而不是同一机房的兄弟 IP。
// 处于熔断期的线路排到最后，只有在健康线路凑不够时才启用。
func pickRanked(cands []NodeInfo, site, limit int) []string {
	if limit <= 0 {
		limit = 8
	}
	healthy := make([]NodeInfo, 0, len(cands))
	bad := make([]NodeInfo, 0, 4)
	for _, c := range cands {
		if lineBad(c.Name) {
			bad = append(bad, c)
		} else {
			healthy = append(healthy, c)
		}
	}
	sc := make(map[string]int, len(cands))
	for _, c := range cands {
		sc[c.Name] = nodeScore(c.Name, site)
	}
	sort.SliceStable(healthy, func(i, j int) bool { return sc[healthy[i].Name] > sc[healthy[j].Name] })
	sort.SliceStable(bad, func(i, j int) bool { return sc[bad[i].Name] > sc[bad[j].Name] })

	out := make([]string, 0, limit)
	seen := map[string]bool{}
	add := func(list []NodeInfo, quota int) {
		for _, c := range list {
			if len(out) >= limit {
				return
			}
			if seen[c.Name] {
				continue
			}
			if !lineQuotaOK(out, c.Name, quota) {
				continue
			}
			seen[c.Name] = true
			out = append(out, c.Name)
		}
	}
	// 第一轮按严格配额选。只有在"池里连两条线路都凑不齐"时才逐级放宽：
	// 有跨线路候选时绝不放宽，否则放宽的额度会被同一机房立刻占满，
	// 池子又变回"看着 5 个、实际 1 条线"。
	add(healthy, lineMaxOf(site))
	if poolLines(out) < 2 && len(out) < limit {
		add(healthy, lineMaxOf(site)+1)
	}
	if len(out) < 2 && len(out) < limit {
		add(healthy, 1<<20)
	}
	if len(out) >= limit {
		return out
	}
	for _, q := range []int{lineMaxOf(site), 1 << 20} {
		add(bad, q)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// prunePool 只按这一站的实测结果剪：测过不通(-1)立刻踢，没测过(0)不动。
// 这是"不可用节点必须立刻出池"的唯一入口。
func prunePool(list []string, site int, changed *bool) []string {
	if len(list) == 0 {
		return list
	}
	keep := make([]string, 0, len(list))
	for _, n := range list {
		if d, known := hSite(n, site); known && d < 0 {
			*changed = true
			continue
		}
		keep = append(keep, n)
	}
	return keep
}

// addBest 把一个节点补进池。带两条约束：
//  1. 线路配额：同一线路最多 lineMaxPerPool 个，防止整池挤在一个机房；
//  2. 分数门槛：池满时只替换"已测死"或"综合分明显更低"的成员，
//     新节点不如池里最差的就不进，避免补池循环把池子反复冲刷。
func addBest(pool []string, node string, site int) ([]string, bool) {
	for _, x := range pool {
		if x == node {
			return pool, false
		}
	}
	limit := capOf(site)
	if limit <= 0 {
		limit = 8
	}
	quota := lineMaxOf(site)
	if len(pool) < quota {
		quota = len(pool) + 1
	}
	if !lineQuotaOK(pool, node, quota) {
		return pool, false
	}
	if isFull(site, len(pool)) || len(pool) >= limit {
		worst := -1
		worstScore := 1 << 30
		dead := false
		for i, x := range pool {
			if d, known := hSite(x, site); known && d < 0 {
				worst, dead = i, true
				break
			}
			if s := nodeScore(x, site); s < worstScore {
				worst, worstScore = i, s
			}
		}
		if worst < 0 {
			return pool, false
		}
		if !dead && nodeScore(node, site) <= worstScore {
			return pool, false
		}
		pool[worst] = node
		return pool, true
	}
	return append(pool, node), true
}

func poolUsable(list []string, site int) bool {
	for _, n := range list {
		if d, known := hSite(n, site); known && d > 0 {
			return true
		}
	}
	return false
}

// bestN 挑该站最好的 n 个节点。排序与线路约束统一走 pickRanked，
// 不再有"延迟差 30% 才比较"这类和经验绑死的阈值。
func bestN(all []string, site, n int) []string {
	return pickRanked(hUsable(site, all), site, n)
}

// rowDelay 读矩阵行的某站点延迟。表驱动后新增站点只改这里和 health.go。
func rowDelay(r MatrixRow, s int) int {
	switch s {
	case siteYT:
		return r.YT
	case siteGG:
		return r.GG
	case siteTG:
		return r.TG
	case siteWW:
		return r.WW
	case siteGH:
		return r.GH
	}
	return 0
}

func setRowDelay(r *MatrixRow, s, d int) {
	switch s {
	case siteYT:
		r.YT = d
	case siteGG:
		r.GG = d
	case siteTG:
		r.TG = d
	case siteWW:
		r.WW = d
	case siteGH:
		r.GH = d
	}
}

// ---------------- 持久化 ----------------

func loadPools() Pools {
	var p Pools
	b, err := os.ReadFile(pth("pools.json"))
	if err == nil {
		if json.Unmarshal(b, &p) == nil && p.V >= poolSchemaV {
			// 新格式。补齐越界长度，防止手改文件后数组短一截。
			p.V = poolSchemaV
			return p
		}
		// 旧格式或损坏：先按 v2 具名字段迁移，迁移不了才重置。
		var old poolsV2
		if json.Unmarshal(b, &old) == nil && (len(old.YT)+len(old.GG)+len(old.TG)+len(old.WW)) > 0 {
			p = Pools{V: poolSchemaV, Share: old.Share, Cursor: old.Cursor, LastApply: old.LastApply}
			p.List[siteYT] = old.YT
			p.List[siteGG] = old.GG
			p.List[siteTG] = old.TG
			p.List[siteWW] = old.WW
			logf("pools.json 旧格式 v%d 已迁移到 v%d（%s）", old.V, poolSchemaV, poolSummary(p))
			savePools(p)
			return p
		}
		// 真损坏（半截 JSON / 掉电写坏）：留档后回退空池。
		os.Rename(pth("pools.json"), pth("pools.json.corrupt"))
		logf("pools.json corrupt (%dB), backed up and reset", len(b))
		p = Pools{}
	}
	p.V = poolSchemaV
	return p
}

func savePools(p Pools) {
	p.V = poolSchemaV
	b, _ := json.Marshal(p)
	writeFileAtomic(pth("pools.json"), b, 0644)
}

// nodeAlive 单节点对外延迟：所有站点里最快的那个。只用于展示与兜底。
func nodeAlive(n string) (int, bool) {
	healthMu.RLock()
	var h *nodeHealth
	if x := healthMap[n]; x != nil {
		cp := *x
		h = &cp
	}
	healthMu.RUnlock()
	if h == nil {
		return 0, false
	}
	best, known := 0, false
	for _, d := range h.Site {
		if d != 0 {
			known = true
		}
		if d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	if !known {
		return 0, false
	}
	if best > 0 {
		return best, true
	}
	return -1, true
}

// ---------------- 落到 mihomo 配置 ----------------

// setGroupProxies 把每个池写进对应 AUTO-* 组的候选列表，然后热重载。
// 组名、池、顺序全部由 siteN 循环给出，不再逐组 switch。
func setGroupProxies(p Pools, all []string) error {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return err
	}
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return err
	}
	groupOf := make(map[string]int, siteN)
	for s := 0; s < siteN; s++ {
		groupOf[siteGroup[s]] = s
	}
	if gs, ok := cfg["proxy-groups"].([]interface{}); ok {
		for _, g := range gs {
			gm, ok := g.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := gm["name"].(string)
			s, ok := groupOf[name]
			if !ok {
				continue
			}
			pick := p.List[s]
			if len(pick) == 0 {
				pick = all
			}
			gm["type"] = "select"
			delete(gm, "url")
			delete(gm, "interval")
			delete(gm, "tolerance")
			delete(gm, "timeout")
			delete(gm, "expected-status")
			delete(gm, "lazy")
			gm["proxies"] = pick
		}
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(pth("config.yaml"), out, 0644); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"path": pth("config.yaml")})
	ctrl("PUT", "/configs?force=true", body)
	// force 重载会把组选择重置为第一个候选，而第一个往往就是刚换掉的死节点。
	restoreAllChoices(p)
	return nil
}

func restoreAllChoices(p Pools) {
	for s := 0; s < siteN; s++ {
		restoreGroupChoice(siteGroup[s], p.List[s])
	}
}

// restoreGroupChoice 重载后重新挑一个组内节点。
// 旧实现按 nodeAlive（跨站最快延迟）选，重启/重载后会挑到"延迟最低但带宽最差"的节点，
// 用户每次重启都要重新经历一遍卡顿。现在按该站综合分选，与切换器同一套判据。
func restoreGroupChoice(group string, list []string) {
	site := -1
	for s := 0; s < siteN; s++ {
		if siteGroup[s] == group {
			site = s
			break
		}
	}
	best := ""
	bestScore := -1
	for _, n := range list {
		if d, ok := nodeAlive(n); ok && d <= 0 {
			continue // 已知不通的不选
		}
		sc := 0
		if site >= 0 {
			sc = nodeScore(n, site)
		} else if d, ok := nodeAlive(n); ok {
			sc = 100000 - d
		}
		if sc > bestScore {
			best, bestScore = n, sc
		}
	}
	if best == "" {
		return
	}
	b, _ := json.Marshal(map[string]string{"name": best})
	ctrl("PUT", "/proxies/"+group, b)
}

// ---------------- 开机恢复 ----------------

// migratePoolsEndpoints 重建配置后把池成员按 server:port 换成新编号。
// 同一台服务器只是换了顺序号，成员身份没变，池子继续可用，不需要清空重扫；
// 找不到对应服务器的成员留给后续 sanitize 清理。
func migratePoolsEndpoints(oldEP, ep2new map[string]string) int {
	p := loadPools()
	moved := 0
	swap := func(n string) string {
		ep := oldEP[n]
		if ep == "" {
			return n
		}
		if nn, ok := ep2new[ep]; ok && nn != n {
			return nn
		}
		return n
	}
	for s := 0; s < siteN; s++ {
		seen := make(map[string]bool, len(p.List[s]))
		out := make([]string, 0, len(p.List[s]))
		for _, n := range p.List[s] {
			nn := swap(n)
			if seen[nn] {
				continue
			}
			seen[nn] = true
			if nn != n {
				moved++
			}
			out = append(out, nn)
		}
		p.List[s] = out
	}
	seen := make(map[string]bool, len(p.Share))
	out := make([]string, 0, len(p.Share))
	for _, n := range p.Share {
		nn := swap(n)
		if seen[nn] {
			continue
		}
		seen[nn] = true
		out = append(out, nn)
	}
	p.Share = out
	if moved > 0 {
		savePools(p)
	}
	return moved
}

// applyPoolsFromDisk 开机直接用磁盘池重建组，不跑矩阵。
func applyPoolsFromDisk() int {
	p := loadPools()
	if p.sanitize(validNodes()) {
		savePools(p)
	}
	total := poolTotal(p)
	if total == 0 {
		return 0
	}
	mu.Lock()
	err := setGroupProxies(p, nil)
	mu.Unlock()
	if err != nil {
		logf("boot restore pools failed: %v", err)
		return 0
	}
	logf("boot restore pools ok %s", poolSummary(p))
	return total
}

// fillPoolsFromHealth 只用健康表垫池，不做探测。建配置后过渡用。
func fillPoolsFromHealth() {
	p := loadPools()
	all := listNodes()
	changed := p.sanitize(validNodes())
	for site := 0; site < siteN; site++ {
		list := poolList(&p, site)
		for _, it := range hUsable(site, all) {
			if isFull(site, len(*list)) {
				break
			}
			if np, ch := addBest(*list, it.Name, site); ch {
				*list = np
				changed = true
			}
		}
	}
	if changed {
		savePools(p)
		logf("pool seed: 建配置后按健康表垫池 %s", poolSummary(p))
	}
}

// ---------------- 全量测速结果应用 ----------------

// poolKeepOld 决定"这一轮测速结果"怎么落进池子，分两种情形：
//
//  1. 新测已经够填满池子：直接采用新测结果。这是"该换就换"的语义——
//     新测的都是刚验证过能通的，旧成员里坏掉的、慢的都该让位；
//     如果这时还让旧成员优先占位，池子会永远锁死在最初那 5 个，新测永远进不来。
//  2. 新测不够填满：用旧成员先占位、新测补空位。这是"别把池子洗没"的语义——
//     一轮不充分的测速（网络抖动、限速跳过）不该把 5 个的池子缩成 1~2 个。
//
// 旧成员必须在新配置里真实存在（重编号幽灵不算），且本站实测 -1
// 或连续失败 2 次的才踢；本次没测到的旧成员照留，交给探测兜底。
func poolKeepOld(fresh, old []string, site int, label string, valid map[string]bool) []string {
	if len(old) == 0 {
		return fresh
	}
	limit := capOf(site)
	if limit <= 0 {
		// 通用池不封顶，但也不能无限膨胀：取旧数量与新测数量的较大者
		limit = len(old)
		if len(fresh) > limit {
			limit = len(fresh)
		}
	}
	// 新测满员：本轮覆盖充分，结果可信，整池交给新测。
	if len(fresh) >= limit {
		return fresh
	}
	out := make([]string, 0, limit)
	seen := make(map[string]bool, limit)
	add := func(n string) bool {
		if len(out) >= limit || seen[n] {
			return false
		}
		seen[n] = true
		out = append(out, n)
		return true
	}
	kept := 0
	for _, n := range old {
		if len(out) >= limit {
			break
		}
		// 旧成员必须是新配置里真实存在的名字，否则就是重编号后的幽灵，不能补回来
		if len(valid) > 0 && !valid[n] {
			continue
		}
		// 本站已经实测不通(-1)的绝不补回：只保"这次没测到"的，
		// 不保"测过确实打不开"的，否则每次重排都会把死节点重新塞进池里。
		if d, known := hSite(n, site); known && d < 0 {
			continue
		}
		if hFailCount(n) >= 2 {
			continue
		}
		if add(n) {
			kept++
		}
	}
	for _, n := range fresh {
		if len(out) >= limit {
			break
		}
		add(n)
	}
	if kept > 0 {
		logf("apply: %s 池优先保留旧节点 %d 个（新测补 %d 个）", label, kept, len(out)-kept)
	}
	return out
}

// applyMatrix 全量测速 → 每站各出一池 → 共享核心插队 → 写盘 → 热重载 → 事务校验。
func applyMatrix() (map[string]int, error) {
	loadSec()
	oldP := loadPools()
	rows := matrixRun()
	if len(rows) == 0 {
		return nil, fmt.Errorf("没有节点")
	}
	all := make([]string, 0, len(rows))
	for _, x := range rows {
		all = append(all, x.Name)
	}

	// 每站独立选池：只收该站实测能通、且延迟在门槛内的，
	// 交给 pickRanked 按"吞吐为主 + 线路多样"排序。
	fresh := make([][]string, siteN)
	for s := 0; s < siteN; s++ {
		rs := make([]NodeInfo, 0, len(rows))
		for _, x := range rows {
			if d := rowDelay(x, s); d > 0 && d < 1500 {
				rs = append(rs, NodeInfo{Name: x.Name, Delay: d})
			}
		}
		fresh[s] = pickRanked(rs, s, capOf(s))
	}

	// 共享核心：覆盖 ≥2 个站、平均延迟 ≤1500 的节点，五个池共用并排最前。
	// 这类节点是"哪都能打"的骨干，池里留一个就不至于某站全灭时无候选。
	type shareRow struct {
		name string
		avg  int
	}
	var shares []shareRow
	for _, x := range rows {
		cnt, sum := 0, 0
		for s := 0; s < siteN; s++ {
			if d := rowDelay(x, s); d > 0 {
				cnt++
				sum += d
			}
		}
		if cnt >= 2 {
			if avg := sum / cnt; avg <= 1500 {
				shares = append(shares, shareRow{x.Name, avg})
			}
		}
	}
	sort.Slice(shares, func(i, j int) bool { return shares[i].avg < shares[j].avg })
	// 共享骨干也要跨线路：五个池共用这一份，全挤在一个机房等于五个池一起挂。
	shareList := make([]string, 0, poolCap)
	shareLines := map[string]bool{}
	for _, s := range shares {
		if len(shareList) >= poolCap {
			break
		}
		if shareLines[lineKey(s.name)] {
			continue
		}
		shareLines[lineKey(s.name)] = true
		shareList = append(shareList, s.name)
	}

	// 共享骨干与本池候选合并后再统一排序：共享节点不再无条件占前排，
	// 线路配额与吞吐评分一起生效，避免"骨干"把整池又拉回同一个机房。
	mergePool := func(base []string, site int) []string {
		seen := map[string]bool{}
		cands := make([]NodeInfo, 0, len(base)+len(shareList))
		for _, l := range [][]string{shareList, base} {
			for _, n := range l {
				if seen[n] {
					continue
				}
				seen[n] = true
				d, _ := hSite(n, site)
				if d <= 0 {
					d = 1500
				}
				cands = append(cands, NodeInfo{Name: n, Delay: d})
			}
		}
		return pickRanked(cands, site, capOf(site))
	}

	np := Pools{V: poolSchemaV, Share: shareList}
	valid := validNodes()
	for s := 0; s < siteN; s++ {
		list := mergePool(fresh[s], s)
		list = poolKeepOld(list, oldP.List[s], s, siteKey[s], valid)
		np.List[s] = list
	}
	np.Cursor = 0
	np.LastApply = ts("2006-01-02 15:04:05")

	mu.Lock()
	snap, snapErr := snapBegin("apply")
	err := setGroupProxies(np, all)
	if err == nil {
		lastReload = time.Now()
		savePools(np)
	}
	mu.Unlock()
	if err != nil {
		if snapErr == nil {
			snapRollback(snap)
		}
		return nil, err
	}
	// 事务校验：配置写坏 / 组缺失 / 核心不可用，整体回退。
	if verr := txnVerify(); verr != nil {
		logf("apply verify failed: %v -> rollback", verr)
		if snapErr == nil {
			snapRollback(snap)
		}
		reloadCore()
		return nil, verr
	}

	// 每组当前的节点如果还在新池里、且这一站确实可用，就不动；否则换池首。
	keepOrSet := func(s int) {
		list := np.List[s]
		if len(list) == 0 {
			return
		}
		gname := siteGroup[s]
		cur := groupNow(gname)
		if cur != "" {
			in := false
			for _, n := range list {
				if n == cur {
					in = true
					break
				}
			}
			if in && nodeAliveFor(siteKey[s], cur) {
				return
			}
		}
		setGroupNow(gname, list[0])
	}
	for s := 0; s < siteN; s++ {
		keepOrSet(s)
	}

	logf("matrix applied: %s share=%d", poolSummary(np), len(shareList))
	res := map[string]int{"share": len(shareList)}
	for s := 0; s < siteN; s++ {
		res[siteKey[s]] = len(np.List[s])
	}
	return res, nil
}

// ---------------- 运行期维护 ----------------

func verifyPoolMembers(p *Pools) {
	const poolVerifyTTL = 180
	now := time.Now().Unix()
	seen := make(map[string]bool)
	var names []string
	for site := 0; site < siteN; site++ {
		for _, n := range p.List[site] {
			if seen[n] {
				continue
			}
			if hCooling(n) {
				continue
			}
			// 该站已有可用值且记录新鲜才跳过；本站是 0（没测到）也补测，
			// 否则节点整体刚在别的站测过，这一站永远是空白。
			if d, known := hSite(n, site); known && d > 0 {
				if at := hAtOf(n); at > 0 && now-at < poolVerifyTTL {
					continue
				}
			}
			seen[n] = true
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return
	}
	if len(names) > 4 {
		names = names[:4]
	}
	var wg sync.WaitGroup
	for _, node := range names {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			for site := 0; site < siteN; site++ {
				d := probeCoreT(node, siteURL[site], true, 4000)
				if d < 0 {
					d = probeCoreT(node, siteURL[site], true, 2500) // 复核一枪
				}
				switch {
				case d > 0:
					hSetSite(node, site, d)
				case d < 0:
					hSetSite(node, site, -1)
				}
			}
		}(node)
	}
	wg.Wait()
	logf("pool verify: 复测 %d 个池内节点", len(names))
}

// poolHasDead 池内是否存在"这一站已测死"的成员。
// 池满且都活时主循环会静默 5 分钟，光靠轮次修剪最多让死节点在池里待 5 分钟，
// 切换器却已经把它判死——两边结论打架，用户看到的就是"明明不可用还挂在池里"。
// 所以睡眠改成分段，每 2 秒快查一次，发现死成员立刻醒。
func poolHasDead(p Pools) bool {
	for s := 0; s < siteN; s++ {
		for _, n := range p.List[s] {
			if d, known := hSite(n, s); known && d < 0 {
				return true
			}
		}
	}
	return false
}

// poolNeedsSync 比 poolHasDead 多一条：不限容量的池如果可用候选比池内还多，
// 说明有新测通的节点没进来，也要提前结束静默，否则要干等 5 分钟才补。
func poolNeedsSync(p Pools, all []string) bool {
	if poolHasDead(p) {
		return true
	}
	for s := 0; s < siteN; s++ {
		if c := capOf(s); c > 0 && len(p.List[s]) < c && hasOutside(s, p.List[s], all) {
			return true
		}
		if len(p.List[s]) >= 2 && poolLines(p.List[s]) < 2 && hasOtherLine(s, p.List[s], all) {
			return true
		}
	}
	return false
}

// poolSweeper 独立修剪协程：每 2 秒把"本站已实测为 -1"的成员踢出池并落盘。
// 这条检查原来挂在 poolLoop 的睡眠段里，一旦主循环卡在全量矩阵或候选探测上，
// 死节点就能赖在池里好几分钟，用户看到的就是"明明不可用还挂着"。
// 拆成独立协程后，不管主循环在干什么，死成员最多 2 秒出池。
func poolSweeper() {
	for {
		time.Sleep(2 * time.Second)
		p := loadPools()
		changed := false
		for s := 0; s < siteN; s++ {
			p.List[s] = prunePool(p.List[s], s, &changed)
		}
		if !changed {
			continue
		}
		mu.Lock()
		if err := setGroupProxies(p, listNodes()); err == nil {
			lastReload = time.Now()
			logf("pool sweep: 踢出实测不通的成员 %s", poolSummary(p))
		}
		mu.Unlock()
		savePools(p)
	}
}

// poolLoop 补池主循环（整段重写版）。
//
// 机制：
//  1. 池内成员维持既有节奏：poolSweeper 每 2 秒静默剔除实测不通的，
//     切换器 12 秒判活，本循环只负责补位、限容、落盘与重载。
//  2. 池外节点一律不主动扫。只有当某个池出现缺员时——有上限的池没填满、
//     池内成员实测不可用、通用池低于够用线——才按需探测池外候选，
//     一批最多 4 个，补满立刻停。
//  3. 池满且全可用时静默 10 分钟；静默期只盯池内成员，一旦有成员被判死
//     立刻醒来剔除，绝不去碰池外。
//
// 这样池外探测只发生在缺员期，避免长期全库扫描带来的耗电和上游封锁。
func poolLoop() {
	for {
		if _, err := os.Stat(disabledF); err == nil {
			time.Sleep(30 * time.Second)
			continue
		}
		if atomic.LoadInt32(&matrixActive) == 1 {
			time.Sleep(10 * time.Second)
			continue
		}

		p := loadPools()
		changed := p.sanitize(validNodes())
		verifyPoolMembers(&p)
		before := poolTotal(p)
		all := listNodes()

		// 1) 池内修剪 + 限容：有上限的池裁到上限，然后纠正线路超额。
		for site := 0; site < siteN; site++ {
			l := poolList(&p, site)
			*l = prunePool(*l, site, &changed)
			*l = capList(*l, site, &changed)
		}
		trimLines(&p, all, &changed)
		kicked := poolTotal(p) < before

		// 2) 用已知健康表直接补位，不产生任何探测。
		supplement := func() {
			for site := 0; site < siteN; site++ {
				l := poolList(&p, site)
				for _, it := range hUsable(site, all) {
					if isFull(site, len(*l)) {
						break
					}
					if np, ch := addBest(*l, it.Name, site); ch {
						*l = np
						changed = true
					}
				}
			}
		}
		supplement()

		// 3) 缺员判定：只认"池内不够用 / 线路不够散"，不看池外还有多少没测。
		need := needMore(&p, all)

		// 4) 缺员才探池外，一批 4 个，补满即停。
		if need {
			probeOutsiders(&p, all)
			supplement()
			need = needMore(&p, all)
		}

		// 5) 有变化就重载进 mihomo，并落盘。
		if changed {
			bad := false
			for site := 0; site < siteN; site++ {
				if !poolUsable(p.List[site], site) {
					bad = true
					break
				}
			}
			if bad || kicked || time.Since(lastReload) > 60*time.Second {
				mu.Lock()
				if err := setGroupProxies(p, all); err == nil {
					lastReload = time.Now()
					logf("pool updated: %s", poolSummary(p))
				}
				mu.Unlock()
			} else {
				logf("pool changed, reload deferred")
			}
		}
		mu.Lock()
		savePools(p)
		mu.Unlock()

		// 6) 睡眠：缺员 8 秒，池满静默 10 分钟；静默期只盯池内成员。
		wait := 10 * time.Minute
		if kicked || need {
			wait = 8 * time.Second
		}
		watchPool(&p, wait)
	}
}

// needMore 判断是否有池缺员。三条判据：
//  1. 有上限的池没填满，且池外确实还有该站可用的节点可补（补不动就不算缺）；
//  2. 池内成员实测全部不可用；
//  3. 池里有 2 个以上成员却全挤在同一条线路上，而别条线路还有可用节点。
//
// 第 3 条是 2026-12-06 那个问题的根：5 个候选 4 个同机房，看着满员，
// 实际上一条线路挂了整池就没了，必须主动换成跨线路的成员。
func needMore(p *Pools, all []string) bool {
	for site := 0; site < siteN; site++ {
		list := p.List[site]
		if c := capOf(site); c > 0 {
			if len(list) < c && hasOutside(site, list, all) {
				return true
			}
		} else if len(list) < poolFloor {
			return true
		}
		if !poolUsable(list, site) {
			return true
		}
		if len(list) >= 2 && poolLines(list) < 2 && hasOtherLine(site, list, all) {
			return true
		}
	}
	return false
}

// hasOutside 池外是否还有该站实测可用的节点。
// 只查健康表，不做探测、不排序，够轻，可以每 2 秒调。
func hasOutside(site int, list, all []string) bool {
	for _, n := range all {
		if hasStr(list, n) {
			continue
		}
		if d, known := hSite(n, site); known && d > 0 {
			return true
		}
	}
	return false
}

// hasOtherLine 池外是否存在"线路与池内都不同、且该站可用"的节点。
func hasOtherLine(site int, list, all []string) bool {
	cur := make(map[string]bool, len(list))
	for _, n := range list {
		cur[lineKey(n)] = true
	}
	for _, n := range all {
		if cur[lineKey(n)] {
			continue
		}
		if d, known := hSite(n, site); known && d > 0 {
			return true
		}
	}
	return false
}

// probeOutsiders 缺员期按需探测：池内没测过的排最前，其余是池外未测节点。
// 一批最多 4 个，每个测 5 站，全部走 probeCoreT 的统一节流；探测完由调用方补池。
func probeOutsiders(p *Pools, all []string) {
	cand := make([]string, 0, len(all))
	for _, n := range all {
		if hCooling(n) {
			continue
		}
		pending := false
		for site := 0; site < siteN; site++ {
			if d, _ := hSite(n, site); d == 0 {
				pending = true
				break
			}
		}
		if !pending {
			continue
		}
		if inPool(*p, n) {
			cand = append([]string{n}, cand...) // 池内的排最前
		} else {
			cand = append(cand, n)
		}
	}
	if len(cand) == 0 {
		return
	}
	n := 4
	if len(cand) < n {
		n = len(cand)
	}
	batch := make([]string, 0, n)
	for k := 0; k < n; k++ {
		batch = append(batch, cand[(p.Cursor+k)%len(cand)])
	}
	p.Cursor = (p.Cursor + n) % len(cand)
	var wg sync.WaitGroup
	for _, node := range batch {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			best := 0
			for site := 0; site < siteN; site++ {
				d := probeCoreT(node, siteURL[site], false, 5000)
				switch {
				case d > 0:
					hSetSite(node, site, d)
					if best == 0 || d < best {
						best = d
					}
				case d < 0:
					hSetSite(node, site, -1)
				}
			}
			if best > 0 {
				hOK(node)
			} else {
				hFail(node)
			}
		}(node)
	}
	wg.Wait()
}

// watchPool 睡眠 wait 时长，但只盯池内成员：一旦出现被判死的立刻醒来剔除并重载。
// 只读内存池，不读盘、不探测池外，2 秒一次开销可忽略。
func watchPool(p *Pools, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		if !poolNeedsSync(*p, listNodes()) {
			continue
		}
		changed := false
		for s := 0; s < siteN; s++ {
			p.List[s] = prunePool(p.List[s], s, &changed)
		}
		if changed {
			mu.Lock()
			if err := setGroupProxies(*p, listNodes()); err == nil {
				lastReload = time.Now()
				logf("pool kick: 静默期就地踢死节点 %s", poolSummary(*p))
			}
			mu.Unlock()
			savePools(*p)
		}
		deadline = time.Now()
	}
}

// ---------------- 页面数据 ----------------

// siteOKLists 按站点列出实测可用节点（不受 poolCap 限制），带该站实测延迟。
// UI 靠它区分"能用但没进前 5"和"这一站真的不通"。
func siteOKLists() map[string]interface{} {
	names := listNodes()
	out := map[string]interface{}{}
	for s := 0; s < siteN; s++ {
		k := siteKey[s]
		list := hUsable(s, names)
		namesOut := make([]string, 0, len(list))
		dl := make(map[string]int, len(list))
		for _, it := range list {
			namesOut = append(namesOut, it.Name)
			dl[it.Name] = it.Delay
		}
		out[k] = namesOut
		out[k+"_d"] = dl
		out[k+"_known"] = hKnown(s)
	}
	return out
}

// ---------------- 配置生成 ----------------

// buildProxyGroups 按站点表生成 AUTO-* 组，站点增删不用再改这里。
func buildProxyGroups(names []string) []map[string]interface{} {
	gs := make([]map[string]interface{}, 0, siteN)
	for s := 0; s < siteN; s++ {
		gs = append(gs, map[string]interface{}{
			"name": siteGroup[s], "type": "select", "proxies": names,
		})
	}
	return gs
}

// githubRules 必须排在直连学习表（RULE-SET,ok）之前。
// 直连学习表是按"曾经直连成功过的域名"动态长出来的，GitHub 在国内部分时段
// 确实能直连，一旦被记进 ok 集合，后面所有分站规则永远轮不到，
// GitHub 池就变成摆设——这正是要放在最前面的原因。
//
// 域名规则用 DOMAIN-SUFFIX 而不是 GEOSITE,github：geosite 分类缺失会让整份
// 配置加载失败（mihomo 对未知分类直接报错），而域名后缀是确定性匹配。
var githubRules = []string{
	"DOMAIN-SUFFIX,github.com,AUTO-GH",
	"DOMAIN-SUFFIX,githubusercontent.com,AUTO-GH",
	"DOMAIN-SUFFIX,githubassets.com,AUTO-GH",
	"DOMAIN-SUFFIX,github.io,AUTO-GH",
	"DOMAIN-SUFFIX,github.dev,AUTO-GH",
	"DOMAIN-SUFFIX,github.blog,AUTO-GH",
	"DOMAIN-SUFFIX,githubstatus.com,AUTO-GH",
	"DOMAIN-SUFFIX,ghcr.io,AUTO-GH",
	// GitHub 官方 meta 里的 web / pages / raw 段，no-resolve 避免为匹配再查一次 DNS
	"IP-CIDR,140.82.112.0/20,AUTO-GH,no-resolve",
	"IP-CIDR,143.55.64.0/20,AUTO-GH,no-resolve",
	"IP-CIDR,192.30.252.0/22,AUTO-GH,no-resolve",
	"IP-CIDR,185.199.108.0/22,AUTO-GH,no-resolve",
}

// extraSiteRules 覆盖 geosite 里没有独立分类、或国内 CDN 会让 GEOIP,CN
// 误判成直连的境外站点。全部用 DOMAIN-SUFFIX 硬编码，不用 GEOSITE：
// mihomo 遇到不存在的 geosite 分类会让整份配置加载失败，域名后缀是确定性匹配。
// 这些站点没有专属池，统一走通用池 AUTO-WWW。
var extraSiteRules = []string{
	// Reddit
	"DOMAIN-SUFFIX,reddit.com,AUTO-WWW",
	"DOMAIN-SUFFIX,redd.it,AUTO-WWW",
	"DOMAIN-SUFFIX,redditmedia.com,AUTO-WWW",
	"DOMAIN-SUFFIX,redditstatic.com,AUTO-WWW",
	// Wikipedia / Wikimedia
	"DOMAIN-SUFFIX,wikipedia.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikimedia.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wiktionary.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikibooks.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikisource.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikinews.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikiquote.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikiversity.org,AUTO-WWW",
	"DOMAIN-SUFFIX,wikivoyage.org,AUTO-WWW",
	"DOMAIN-SUFFIX,mediawiki.org,AUTO-WWW",
	// X / Twitter
	"DOMAIN-SUFFIX,x.com,AUTO-WWW",
	"DOMAIN-SUFFIX,twitter.com,AUTO-WWW",
	"DOMAIN-SUFFIX,twimg.com,AUTO-WWW",
	"DOMAIN-SUFFIX,t.co,AUTO-WWW",
	// Discord
	"DOMAIN-SUFFIX,discord.com,AUTO-WWW",
	"DOMAIN-SUFFIX,discordapp.com,AUTO-WWW",
	"DOMAIN-SUFFIX,discordapp.net,AUTO-WWW",
	"DOMAIN-SUFFIX,discord.gg,AUTO-WWW",
	"DOMAIN-SUFFIX,discord.media,AUTO-WWW",
	"DOMAIN-SUFFIX,discordstatus.com,AUTO-WWW",
	// OpenAI / ChatGPT
	"DOMAIN-SUFFIX,openai.com,AUTO-WWW",
	"DOMAIN-SUFFIX,chatgpt.com,AUTO-WWW",
	"DOMAIN-SUFFIX,oaistatic.com,AUTO-WWW",
	"DOMAIN-SUFFIX,oaiusercontent.com,AUTO-WWW",
	"DOMAIN-SUFFIX,sora.com,AUTO-WWW",
	// Anthropic / Claude
	"DOMAIN-SUFFIX,anthropic.com,AUTO-WWW",
	"DOMAIN-SUFFIX,claude.ai,AUTO-WWW",
	// Spotify
	"DOMAIN-SUFFIX,spotify.com,AUTO-WWW",
	"DOMAIN-SUFFIX,scdn.co,AUTO-WWW",
	"DOMAIN-SUFFIX,spotifycdn.com,AUTO-WWW",
	"DOMAIN-SUFFIX,spotify.link,AUTO-WWW",
	// Netflix
	"DOMAIN-SUFFIX,netflix.com,AUTO-WWW",
	"DOMAIN-SUFFIX,nflxvideo.net,AUTO-WWW",
	"DOMAIN-SUFFIX,nflximg.net,AUTO-WWW",
	"DOMAIN-SUFFIX,nflxext.com,AUTO-WWW",
	"DOMAIN-SUFFIX,nflxso.net,AUTO-WWW",
	// Meta
	"DOMAIN-SUFFIX,instagram.com,AUTO-WWW",
	"DOMAIN-SUFFIX,cdninstagram.com,AUTO-WWW",
	"DOMAIN-SUFFIX,facebook.com,AUTO-WWW",
	"DOMAIN-SUFFIX,fbcdn.net,AUTO-WWW",
	"DOMAIN-SUFFIX,whatsapp.com,AUTO-WWW",
	"DOMAIN-SUFFIX,whatsapp.net,AUTO-WWW",
	// TikTok
	"DOMAIN-SUFFIX,tiktok.com,AUTO-WWW",
	"DOMAIN-SUFFIX,tiktokcdn.com,AUTO-WWW",
	// Twitch / Vimeo / SoundCloud
	"DOMAIN-SUFFIX,twitch.tv,AUTO-WWW",
	"DOMAIN-SUFFIX,ttvnw.net,AUTO-WWW",
	"DOMAIN-SUFFIX,vimeo.com,AUTO-WWW",
	"DOMAIN-SUFFIX,soundcloud.com,AUTO-WWW",
	// Steam
	"DOMAIN-SUFFIX,steampowered.com,AUTO-WWW",
	"DOMAIN-SUFFIX,steamcommunity.com,AUTO-WWW",
	"DOMAIN-SUFFIX,steamstatic.com,AUTO-WWW",
	// 内容社区
	"DOMAIN-SUFFIX,medium.com,AUTO-WWW",
	"DOMAIN-SUFFIX,quora.com,AUTO-WWW",
	"DOMAIN-SUFFIX,pinterest.com,AUTO-WWW",
	"DOMAIN-SUFFIX,tumblr.com,AUTO-WWW",
}

func buildRules() []string {
	r := make([]string, 0, 32+len(extraSiteRules))
	r = append(r, githubRules...)
	r = append(r,
		"RULE-SET,ok,DIRECT",
		"RULE-SET,ok-ip,DIRECT",
		"GEOSITE,telegram,AUTO-TG",
		"GEOSITE,youtube,AUTO-YT",
		"GEOSITE,google,AUTO-GG",
	)
	// 补充站点放在 GEOSITE 之后：先让 geosite 的宽分类命中，
	// 避免域名后缀和分类里已有的条目抢顺序。
	r = append(r, extraSiteRules...)
	r = append(r,
		"IP-CIDR,91.108.0.0/16,AUTO-TG,no-resolve",
		"IP-CIDR,149.154.160.0/20,AUTO-TG,no-resolve",
		"IP-CIDR,95.161.76.0/22,AUTO-TG,no-resolve",
		"RULE-SET,failed,AUTO-WWW",
		"RULE-SET,failed-ip,AUTO-WWW",
		"GEOSITE,cn,DIRECT",
		"GEOSITE,private,DIRECT",
		"GEOIP,CN,DIRECT",
		"MATCH,AUTO-WWW",
	)
	return r
}
