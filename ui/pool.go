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
// YT/GG/TG/GH 的境外流量，只留 5 个候选太薄，改成不限；
// 另外四个池必须按本站实测筛选，5 个够用，也便于控制探测开销。
var poolCaps = [siteN]int{5, 5, 5, 0, 5}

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
	V         int              `json:"v"`
	List      [siteN][]string  `json:"list"`
	Share     []string         `json:"share"`
	Cursor    int              `json:"cursor"`
	LastApply string           `json:"last_apply"`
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

// addBest 补一个节点进池。池满时只替换"这一站已测死"的成员，
// 都活着就不动，避免每轮重载把组选择重置。
func addBest(pool []string, node string, site int) ([]string, bool) {
	for _, x := range pool {
		if x == node {
			return pool, false
		}
	}
	if isFull(site, len(pool)) {
		worst := -1
		for i, x := range pool {
			if d, known := hSite(x, site); known && d < 0 {
				worst = i
				break
			}
		}
		if worst < 0 {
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

// bestN 挑该站最快 n 个：延迟差 30% 以内再比协议等级（TLS 优先）。
func bestN(all []string, site, n int) []string {
	ls := hUsable(site, all)
	sort.SliceStable(ls, func(i, j int) bool {
		di, dj := ls[i].Delay, ls[j].Delay
		if di*100 < dj*70 {
			return true
		}
		if dj*100 < di*70 {
			return false
		}
		si, sj := getSec(ls[i].Name), getSec(ls[j].Name)
		if si != sj {
			return si > sj
		}
		return di < dj
	})
	out := make([]string, 0, n)
	for i := 0; i < len(ls) && i < n; i++ {
		out = append(out, ls[i].Name)
	}
	return out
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

func restoreGroupChoice(group string, list []string) {
	best := ""
	bestD := 1 << 30
	for _, n := range list {
		if d, ok := nodeAlive(n); ok && d > 0 && d < bestD {
			best, bestD = n, d
		}
	}
	if best == "" {
		return
	}
	b, _ := json.Marshal(map[string]string{"name": best})
	ctrl("PUT", "/proxies/"+group, b)
}

// ---------------- 开机恢复 ----------------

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

// poolKeepOld 保护位：新测的排前面，空位用上一轮成员按原顺序补满。
// 连续两次没测通的才真踢，避免一次抖动清空池。
func poolKeepOld(fresh, old []string, site int, label string, valid map[string]bool) []string {
	if len(old) == 0 || isFull(site, len(fresh)) {
		return fresh
	}
	seen := make(map[string]bool, len(fresh))
	for _, n := range fresh {
		seen[n] = true
	}
	kept := 0
	for _, n := range old {
		if isFull(site, len(fresh)) {
			break
		}
		// 旧成员必须是新配置里真实存在的名字，否则就是重编号后的幽灵，不能补回来
		if len(valid) > 0 && !valid[n] {
			continue
		}
		// 本站已经实测不通(-1)的绝不补回：保护位只保"这次没测到"的，
		// 不保"测过确实打不开"的，否则每次重排都会把死节点重新塞进池里。
		if d, known := hSite(n, site); known && d < 0 {
			continue
		}
		if seen[n] || hFailCount(n) >= 2 {
			continue
		}
		seen[n] = true
		fresh = append(fresh, n)
		kept++
	}
	if kept > 0 {
		logf("apply: %s 池保留旧节点 %d 个（新测 %d 个，连续两次不通才踢）", label, kept, len(fresh)-kept)
	}
	return fresh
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

	// 每站独立排序：只收该站实测能通的，按延迟升序，同延迟 TLS 优先。
	fresh := make([][]string, siteN)
	for s := 0; s < siteN; s++ {
		rs := make([]MatrixRow, 0, len(rows))
		for _, x := range rows {
			if rowDelay(x, s) > 0 {
				rs = append(rs, x)
			}
		}
		sort.Slice(rs, func(i, j int) bool {
			si, sj := getSec(rs[i].Name), getSec(rs[j].Name)
			if si != sj {
				return si > sj
			}
			return rowDelay(rs[i], s) < rowDelay(rs[j], s)
		})
		for i := 0; i < len(rs) && !isFull(s, i); i++ {
			fresh[s] = append(fresh[s], rs[i].Name)
		}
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
	shareList := make([]string, 0, poolCap)
	for _, s := range shares {
		if len(shareList) >= poolCap {
			break
		}
		shareList = append(shareList, s.name)
	}

	// 共享节点优先，整池总量按该站容量封顶（容量 0 的池不封）。
	mergePool := func(base []string, site int) []string {
		capHint := capOf(site)
		if capHint <= 0 {
			capHint = len(base) + len(shareList)
		}
		out := make([]string, 0, capHint)
		seen := map[string]bool{}
		push := func(list []string) {
			for _, n := range list {
				if isFull(site, len(out)) {
					return
				}
				if seen[n] {
					continue
				}
				seen[n] = true
				out = append(out, n)
			}
		}
		push(shareList)
		push(base)
		return out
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
		restartCore()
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
		if capOf(s) == 0 && len(hUsable(s, all)) > len(p.List[s]) {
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

		// 1) 池内修剪 + 限容：有上限的池裁到上限，通用池不裁。
		for site := 0; site < siteN; site++ {
			l := poolList(&p, site)
			*l = prunePool(*l, site, &changed)
			*l = capList(*l, site, &changed)
		}
		kicked := poolTotal(p) < before

		all := listNodes()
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

		// 3) 缺员判定：只认"池内不够用"，不看池外还有多少没测。
		need := needMore(&p)

		// 4) 缺员才探池外，一批 4 个，补满即停。
		if need {
			probeOutsiders(&p, all)
			supplement()
			need = needMore(&p)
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

// needMore 判断是否有池缺员：
//   - 有上限的池按上限判；
//   - 通用池（容量 0）只要求达到够用线 poolFloor，不要求收满全部候选，
//     否则它永远判不满，会一直扫全库池外节点；
//   - 任一池内成员实测不可用，同样算缺员（需要补）。
func needMore(p *Pools) bool {
	for site := 0; site < siteN; site++ {
		if c := capOf(site); c > 0 {
			if len(p.List[site]) < c {
				return true
			}
		} else if len(p.List[site]) < poolFloor {
			return true
		}
		if !poolUsable(p.List[site], site) {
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

func buildRules() []string {
	r := make([]string, 0, 32)
	r = append(r, githubRules...)
	r = append(r,
		"RULE-SET,ok,DIRECT",
		"RULE-SET,ok-ip,DIRECT",
		"GEOSITE,telegram,AUTO-TG",
		"GEOSITE,youtube,AUTO-YT",
		"GEOSITE,google,AUTO-GG",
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
