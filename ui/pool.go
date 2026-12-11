package main

// ============================================================================
// 池子系统（单池版，v3.8）
//
// 只有一张排名表：前 firstCap(5) 条为首选（内核出口组正在用），
// 其后为备选（已测好、随时升位）。除这 10 条以外的节点属于候选池，
// 静置不巡检，只在需要补位时被取样。
//
// 出口组由内核原生 select 承担：不做任何健康探测，也不会自行换线。
// 组内成员就是首选段前 5 条，出口停在哪条完全由 aeui 下发决定。
// ============================================================================

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// poolSchemaV 池结构版本。v7 = 单表（rank + first）。
	poolSchemaV = 7

	// accGroup 唯一出口组的名字。所有需要代理的规则都指向它。
	accGroup = "AUTO"

	// probeGroup 探测专用组：select 类型，成员是全部节点。
	//
	// 出口组 AUTO 是 fallback，成员只能是池内首选段、且不接受手动指针，
	// 池外节点用 PUT /proxies/AUTO 切不进去（返回 proxy not exist）。
	// 覆盖探测因此只能看到池内那几条，形成"好节点进不来、池里只剩单站线"
	// 的死循环。探测改走 PROBE 组 + 独立监听口，与主出口完全隔离。
	probeGroup = "PROBE"

	// probePort 探测专用 mixed 监听口，只服务 PROBE 组。
	probePort = 7893

	// poolCap 单池容量（首选 + 备选 = 10）。
	poolCap = poolAllCap
)

var (
	// poolOpMu 串行化"读池—改池—落盘"整段。
	poolOpMu     sync.Mutex
	lastReloadAt atomic.Int64
)

// markReload 记录最近一次真正把组推给 mihomo 的时刻。
func markReload() { lastReloadAt.Store(time.Now().UnixNano()) }

// sinceReload 距上次重载的时长；从未重载过返回一个很大的值。
func sinceReload() time.Duration {
	t := lastReloadAt.Load()
	if t == 0 {
		return time.Duration(1) << 62
	}
	return time.Since(time.Unix(0, t))
}

// Pools 唯一排名表：Rank 前 First 条为首选，其余为备选。
type Pools struct {
	V         int      `json:"v"`
	Rank      []string `json:"rank"`
	First     int      `json:"first"`
	Cursor    int      `json:"cursor"`
	LastApply string   `json:"last_apply"`
	// Rows 排名那一刻的覆盖与吞吐（冻结值）。页面只显示这一组，
	// 排序依据与显示数字必然同源，不会再出现"0.49M 排第 3、1.25M 排第 4"。
	Rows []rankRow `json:"rows,omitempty"`
}

// capOf 单池容量。
func capOf(site int) int { return poolAllCap }

// validNodes 当前配置里真实存在的节点名集合。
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

// sanitize 剔除名单里不在当前配置的节点（重编号后的幽灵）。
func (p *Pools) sanitize(valid map[string]bool) bool {
	if p == nil || len(valid) == 0 {
		return false
	}
	changed := false
	keep := p.Rank[:0]
	for _, n := range p.Rank {
		if valid[n] {
			keep = append(keep, n)
		} else {
			changed = true
		}
	}
	p.Rank = keep
	if p.First > len(p.Rank) {
		p.First = len(p.Rank)
		changed = true
	}
	if changed {
		logf("pool sanitize: 剔除不在当前配置里的池成员，%s", poolSummary(*p))
	}
	return changed
}

// trimValid 剔除名单里不在当前配置的节点，就地复用底层数组。
func trimValid(xs []string, valid map[string]bool, changed *bool) []string {
	if len(xs) == 0 {
		return xs
	}
	keep := xs[:0]
	for _, n := range xs {
		if valid[n] {
			keep = append(keep, n)
		} else {
			*changed = true
		}
	}
	return keep
}

// poolCounts 给 /api/state 用：池内总条数与首选/备选条数。
func poolCounts(p Pools) map[string]interface{} {
	return map[string]interface{}{
		"total": len(p.Rank),
		"first": len(poolFirst(&p)),
		"alt":   len(poolAlt(&p)),
	}
}

// poolLists 给页面用：一张表，附带状态标签。
func poolLists(p Pools) map[string]interface{} {
	return map[string]interface{}{
		"rank":  p.Rank,
		"first": poolFirst(&p),
		"alt":   poolAlt(&p),
	}
}

// poolSpeed 给页面用：每条线的覆盖数、平均吞吐。
// Rows 是排序那一刻冻结的读数，与排名同源；缺它时按同一口径现算，不换第二套算法。
func poolSpeed(p Pools) map[string]interface{} {
	m := make(map[string]interface{}, len(p.Rank))
	if len(p.Rows) > 0 {
		for _, r := range p.Rows {
			m[r.N] = map[string]interface{}{"bps": r.Bps, "top": r.Bps, "reach": r.Cov}
		}
		return m
	}
	for _, n := range p.Rank {
		st := rankLive(n)
		m[n] = map[string]interface{}{"bps": st.Mean, "top": st.Top, "reach": st.Reach}
	}
	return m
}

// poolLineN 给页面胶囊用。
func poolLineN(p Pools) map[string]interface{} {
	return map[string]interface{}{"n": len(p.Rank), "cap": poolAllCap}
}

// poolRank 给页面用：排序结果与切分位置。
func poolRank(p Pools) map[string]interface{} {
	return map[string]interface{}{
		"rank":  p.Rank,
		"first": p.First,
		"n":     len(p.Rank),
	}
}

// siteSnapshot 给页面用：四个基线站各自有多少条池内线可用。
// 判定与排序共用 siteCovered：可达与吞吐都新鲜才算这一站可用。
// siteSnapshot 给页面用：每个基线站有哪几条池内线"最后一次实测可用"，
// 外加该站最近样本时间与是否仍新鲜。
// 名单走 siteLastOK（不看保鲜期）：线路还在池里下发，样本老化不等于断，
// 灯只反映"上次测通了"；新鲜度单独给出，页面据此把灯分成通 / 未测 / 断。
// 计数走 siteCovered（新鲜且达标），保留严格口径。
func siteSnapshot(p Pools) (map[string]interface{}, map[string]interface{}, map[string]interface{}) {
	snap := speedSnapshot()
	cntM := make(map[string]interface{}, len(poolStations))
	det := make(map[string]interface{}, len(poolStations))
	meta := make(map[string]interface{}, len(poolStations))
	for _, s := range poolStations {
		cnt, staleN := 0, 0
		freshAny := false
		atMax := int64(0)
		names := make([]string, 0, len(p.Rank))
		for _, n := range p.Rank {
			at, fresh := siteRecent(snap, n, s)
			if at > atMax {
				atMax = at
			}
			if fresh {
				freshAny = true
			}
			if !siteLastOK(snap, n, s) {
				continue
			}
			names = append(names, n)
			if siteCovered(snap, n, s) {
				cnt++
			} else {
				staleN++
			}
		}
		k := siteKey[s]
		cntM[k] = cnt
		det[k] = names
		meta[k] = map[string]interface{}{
			"at": atMax, "fresh": freshAny, "n": len(names), "stale": staleN,
		}
	}
	return cntM, det, meta
}

// poolFingerprint 池表指纹：排名与切分位置任一变化就算变。
func poolFingerprint(p Pools) string {
	var b strings.Builder
	b.Grow(512)
	b.WriteString("r:")
	for i, n := range p.Rank {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
	}
	b.WriteString("|f:")
	b.WriteString(fmt.Sprint(p.First))
	return b.String()
}

// poolSummary 给日志/页面用。
func poolSummary(p Pools) string {
	return fmt.Sprintf("total=%d first=%d alt=%d", len(p.Rank), len(poolFirst(&p)), len(poolAlt(&p)))
}

// resLine 给 UI 文案用。

// inPool 该节点是否在排名表里。
func inPool(p Pools, n string) bool {
	_, ok := indexIn(p.Rank, n)
	return ok
}

func indexIn(xs []string, n string) (int, bool) {
	for i, x := range xs {
		if x == n {
			return i, true
		}
	}
	return -1, false
}

// 池内只按 覆盖站数 → 覆盖站平均吞吐 → 名字 排序（见 pools5.go 的 rankLess），
// 不再有"死/未知"状态机，也没有第二条通往排序的入口。

// poolProbeList 本轮应复测的成员（池内全部）。
func poolProbeList(p Pools) []string {
	return append([]string{}, p.Rank...)
}

// rowDelay / setRowDelay 保留给页面展示接口字段。

// loadPools 读池表。结构版本不符就归档重建，不留兼容分支。
func loadPools() Pools {
	var p Pools
	b, err := os.ReadFile(pth("pools.json"))
	if err != nil {
		return Pools{V: poolSchemaV}
	}
	if json.Unmarshal(b, &p) != nil || p.V != poolSchemaV {
		os.Rename(pth("pools.json"), pth("pools.json.oldfmt"))
		logf("pools.json 非当前格式(v=%d, %dB)，已归档为 pools.json.oldfmt 并重建", p.V, len(b))
		return Pools{V: poolSchemaV}
	}
	if p.First <= 0 {
		p.First = firstCap
	}
	if p.First > len(p.Rank) {
		p.First = len(p.Rank)
	}
	return p
}

// savePools 池成员落盘的唯一入口，时间戳也在这里盖。
var (
	saveMu      sync.Mutex
	lastSavedFP string
)

func savePools(p Pools) {
	p.V = poolSchemaV
	fp := poolFingerprint(p)
	saveMu.Lock()
	changed := fp != lastSavedFP
	if changed {
		p.LastApply = ts("2006-01-02 15:04:05")
		lastSavedFP = fp
	}
	saveMu.Unlock()
	b, _ := json.Marshal(p)
	writeFileAtomic(pth("pools.json"), b, 0644)
}

// poolUnion 出口组的完整候选：首选在前、备选在后。
// 只用于判空与计数，不再用于生成出口组成员（组员见 groupMembers）。
func poolUnion(p Pools) []string {
	out := make([]string, 0, len(p.Rank))
	seen := make(map[string]bool, len(p.Rank))
	for _, n := range p.Rank {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// groupMembers 出口组唯一成员来源：首选段前 groupMax 条。
//
// 这是"组内只挂首选段"的唯一实现点——配置生成（buildAccGroup）与池变更下发
// （setGroupProxies）都调它，所以两条路径写出的组永远一致。备选段在这里被
// 彻底排除：它只做补位来源，补进首选段之后才可能进组。
func groupMembers(p Pools) []string {
	first := poolFirst(&p)
	n := len(first)
	if n > groupMax {
		n = groupMax
	}
	out := make([]string, 0, n+1)
	if n > 0 {
		out = append(out, first[:n]...)
	}
	return out
}

// setGroupProxies 重建出口组并下发一次配置。
//
// 出口组是内核原生 fallback：成员顺序就是出口优先级，首位是首选。
// 手动换线不靠"设置当前成员"（fallback 不接受手动指针，实测 PUT 返回 204
// 但 now 不动），而是把目标节点挪到成员首位再下发，语义与页面点击一致。
func setGroupProxies(p Pools) error {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return err
	}
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return err
	}
	members := groupMembers(p)
	if len(members) == 0 {
		members = []string{"DIRECT"}
	}
	// 探测组必须在每次下发配置时一起重建，否则 reload 后 PROBE 组会消失、
	// 专用口没有可挂的组。
	names := proxyNamesFromConfig(cfg)
	cfg["proxy-groups"] = []interface{}{
		map[string]interface{}{
			"name":             accGroup,
			"type":             "fallback",
			"url":              "https://www.gstatic.com/generate_204",
			"interval":         300,
			"timeout":          2000,
			"max-failed-times": 3,
			"lazy":             false,
			"proxies":          members,
		},
		buildProbeGroup(names),
	}
	cfg["listeners"] = []interface{}{probeListener()}
	out, err := marshalCfg(cfg)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(pth("config.yaml"), out, 0644); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"path": pth("config.yaml")})
	ctrl("PUT", "/configs?force=true", body)
	markReload()
	return nil
}

// fillPoolsFromHealth 建配置后按健康表零探测垫池。

// poolSweeper 巡检拍子：只负责"按最新证据重排 + 变化即下发"。

// sweepOnce 一轮收敛：重排一次，有变化就下发。

// poolPass 返回下一拍间隔：固定 60 秒。

// poolNeedsSync 池表与当前证据是否已经不一致。判定与排序同一口径，
// 拿一份冻结样本重排一次，比对排名与切分位置是否变化。
func poolNeedsSync(p Pools, all []string) bool {
	np := p
	assignPools(&np, all, speedSnapshot())
	return !sameStr(p.Rank, np.Rank) || p.First != np.First
}

// poolsUsable 池内是否至少有一条可用。判定与排序同源，不留第二套计数。
func poolsUsable(p Pools) bool { return poolAliveCount(p) > 0 }

// groupMax 出口组最多挂几条线。
//
// select 组不做健康探测、不会自行换线，成员只用于"可被指定的出口清单"。
// 只挂首选段的前几条：备选段永远不进组，它只负责补位（首选掉一条，就从
// 备选提拔一条进首选），避免"用着用着换到一条没实测过的线"。
const groupMax = 5

// buildAccGroup 生成唯一出口组（fallback）。成员的选取由 groupMembers 决定，
// 这里只负责把成员挂进组；成员为空才用 DIRECT 兜底，保证内核永远能启动。
//
// 组类型是 fallback：内核按名单顺序取第一个通过健康检查的成员，前一条
// 连续 max-failed-times 次不通就用下一条。出口选定后不会因重排自己乱换，
// 只在"当前这条真的不通"时顶上下一条，全组死光也不会把流量钉在一条死线上。
// 健康检查 300 秒一轮、失败 3 次才换，避免抖动来回切。
func buildAccGroup(members []string) []map[string]interface{} {
	if len(members) == 0 {
		members = []string{"DIRECT"}
	}
	return []map[string]interface{}{{
		"name":             accGroup,
		"type":             "fallback",
		"url":              "https://www.gstatic.com/generate_204",
		"interval":         300,
		"timeout":          2000,
		"max-failed-times": 3,
		"lazy":             false,
		"proxies":          members,
	}}
}

// buildProbeGroup 探测专用组：select 类型，成员是全部节点。
//
// select 组可以用 PUT /proxies/PROBE 切到任意成员，这是池外节点能被实测的
// 前提；fallback 出口组做不到这一点。
func buildProbeGroup(names []string) map[string]interface{} {
	if len(names) == 0 {
		names = []string{"DIRECT"}
	}
	return map[string]interface{}{
		"name":    probeGroup,
		"type":    "select",
		"proxies": names,
	}
}

// probeListener 探测专用 mixed 口，流量强制走 PROBE 组。
func probeListener() map[string]interface{} {
	return map[string]interface{}{
		"name":  "probe-in",
		"type":  "mixed",
		"port":  probePort,
		"proxy": probeGroup,
	}
}

// proxyNamesFromConfig 从配置已有的 proxies 段抽节点名，用于建探测组。
func proxyNamesFromConfig(cfg map[string]interface{}) []string {
	ps, ok := cfg["proxies"].([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(ps))
	for _, raw := range ps {
		m, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if nm, ok := m["name"].(string); ok && nm != "" {
			out = append(out, nm)
		}
	}
	return out
}

// urlForSite 内核健康检查用的目标：取该站目标链里最轻的那个。
func urlForSite(s int) string {
	if s >= 0 && s < siteN {
		for _, u := range siteTargets[s] {
			if u != "" {
				return u
			}
		}
	}
	return "https://www.gstatic.com/generate_204"
}

// githubRules 必须排在最前，且不受动态学习结果影响。
var githubRules = []string{
	"DOMAIN-SUFFIX,github.com," + accGroup,
	"DOMAIN-SUFFIX,githubusercontent.com," + accGroup,
	"DOMAIN-SUFFIX,githubassets.com," + accGroup,
	"DOMAIN-SUFFIX,github.io," + accGroup,
	"DOMAIN-SUFFIX,github.dev," + accGroup,
	"DOMAIN-SUFFIX,github.blog," + accGroup,
	"DOMAIN-SUFFIX,githubstatus.com," + accGroup,
	"DOMAIN-SUFFIX,ghcr.io," + accGroup,
	"IP-CIDR,140.82.112.0/20," + accGroup + ",no-resolve",
	"IP-CIDR,143.55.64.0/20," + accGroup + ",no-resolve",
	"IP-CIDR,192.30.252.0/22," + accGroup + ",no-resolve",
	"IP-CIDR,185.199.108.0/22," + accGroup + ",no-resolve",
}

// extraSiteRules 覆盖 geosite 里没有独立分类、或国内 CDN 会让 GEOIP,CN 误判成直连的境外站点。
var extraSiteRules = []string{
	"DOMAIN-SUFFIX,reddit.com," + accGroup,
	"DOMAIN-SUFFIX,redd.it," + accGroup,
	"DOMAIN-SUFFIX,redditmedia.com," + accGroup,
	"DOMAIN-SUFFIX,redditstatic.com," + accGroup,
	"DOMAIN-SUFFIX,wikipedia.org," + accGroup,
	"DOMAIN-SUFFIX,wikimedia.org," + accGroup,
	"DOMAIN-SUFFIX,wiktionary.org," + accGroup,
	"DOMAIN-SUFFIX,wikibooks.org," + accGroup,
	"DOMAIN-SUFFIX,wikisource.org," + accGroup,
	"DOMAIN-SUFFIX,wikinews.org," + accGroup,
	"DOMAIN-SUFFIX,wikiquote.org," + accGroup,
	"DOMAIN-SUFFIX,wikiversity.org," + accGroup,
	"DOMAIN-SUFFIX,wikivoyage.org," + accGroup,
	"DOMAIN-SUFFIX,mediawiki.org," + accGroup,
	"DOMAIN-SUFFIX,x.com," + accGroup,
	"DOMAIN-SUFFIX,twitter.com," + accGroup,
	"DOMAIN-SUFFIX,twimg.com," + accGroup,
	"DOMAIN-SUFFIX,t.co," + accGroup,
	"DOMAIN-SUFFIX,discord.com," + accGroup,
	"DOMAIN-SUFFIX,discordapp.com," + accGroup,
	"DOMAIN-SUFFIX,discordapp.net," + accGroup,
	"DOMAIN-SUFFIX,discord.gg," + accGroup,
	"DOMAIN-SUFFIX,discord.media," + accGroup,
	"DOMAIN-SUFFIX,discordstatus.com," + accGroup,
	"DOMAIN-SUFFIX,openai.com," + accGroup,
	"DOMAIN-SUFFIX,chatgpt.com," + accGroup,
	"DOMAIN-SUFFIX,oaistatic.com," + accGroup,
	"DOMAIN-SUFFIX,oaiusercontent.com," + accGroup,
	"DOMAIN-SUFFIX,sora.com," + accGroup,
	"DOMAIN-SUFFIX,anthropic.com," + accGroup,
	"DOMAIN-SUFFIX,claude.ai," + accGroup,
	"DOMAIN-SUFFIX,spotify.com," + accGroup,
	"DOMAIN-SUFFIX,scdn.co," + accGroup,
	"DOMAIN-SUFFIX,spotifycdn.com," + accGroup,
	"DOMAIN-SUFFIX,spotify.link," + accGroup,
	"DOMAIN-SUFFIX,netflix.com," + accGroup,
	"DOMAIN-SUFFIX,nflxvideo.net," + accGroup,
	"DOMAIN-SUFFIX,nflximg.net," + accGroup,
	"DOMAIN-SUFFIX,nflxext.com," + accGroup,
	"DOMAIN-SUFFIX,nflxso.net," + accGroup,
	"DOMAIN-SUFFIX,instagram.com," + accGroup,
	"DOMAIN-SUFFIX,cdninstagram.com," + accGroup,
	"DOMAIN-SUFFIX,facebook.com," + accGroup,
	"DOMAIN-SUFFIX,fbcdn.net," + accGroup,
	"DOMAIN-SUFFIX,whatsapp.com," + accGroup,
	"DOMAIN-SUFFIX,whatsapp.net," + accGroup,
	"DOMAIN-SUFFIX,tiktok.com," + accGroup,
	"DOMAIN-SUFFIX,tiktokcdn.com," + accGroup,
	"DOMAIN-SUFFIX,twitch.tv," + accGroup,
	"DOMAIN-SUFFIX,ttvnw.net," + accGroup,
	"DOMAIN-SUFFIX,vimeo.com," + accGroup,
	"DOMAIN-SUFFIX,soundcloud.com," + accGroup,
	"DOMAIN-SUFFIX,steampowered.com," + accGroup,
	"DOMAIN-SUFFIX,steamcommunity.com," + accGroup,
	"DOMAIN-SUFFIX,steamstatic.com," + accGroup,
	"DOMAIN-SUFFIX,medium.com," + accGroup,
	"DOMAIN-SUFFIX,quora.com," + accGroup,
	"DOMAIN-SUFFIX,pinterest.com," + accGroup,
	"DOMAIN-SUFFIX,tumblr.com," + accGroup,
}

// direct 把一条指向代理组的规则改写成直连。
//
// 关掉的站必须整族一起改：只改域名不改 IP-CIDR，会留下"域名走了直连、
// App 直接用 IP 却仍被劫进代理池"的半开状态——用户看到的就是"关了还在跑代理"。
func direct(r string) string {
	return strings.Replace(r, ","+accGroup, ",DIRECT", 1)
}

// ruleFor 按站的开关决定一条规则进代理组还是直连。
func ruleFor(r string, on bool) string {
	if on {
		return r
	}
	return direct(r)
}

// siteDNSUpstream 某站的解析上游：走代理就用代理侧 DoH，直连就用本机 DNS。
func siteDNSUpstream(on bool) []string {
	if on {
		return proxiedDNS(accGroup)
	}
	return cnDNS()
}

// namePolicy 各分类的 DNS 上游。
//
// 三个开关的 DNS 必须与出口规则严格同步：站走代理，解析也走代理；站直连，
// 解析也直连。只改规则不改解析，就成了"域名已判直连、解析却仍经代理池"——
// 关掉等于没关，还白占一条代理线，且解析出的 IP 与直连规则互相打架。
//
// 国内域名不走"当前网络下发 DNS"：路由器优选/运营商递归会把国内站解析到
// 海外接入点，连得上但不响应，App 表现为转圈没网。
//
// 需要代理的站只挂一条 DoH，不做多上游 fallback 矩阵——那条路一旦上游抖动
// 就是全网 DNS 超时，比被污染更糟。
func namePolicy() map[string]interface{} {
	on := siteOnMap()
	m := map[string]interface{}{
		"geosite:cn":       cnDNS(),
		"geosite:private":  cnDNS(),
		"geosite:telegram": siteDNSUpstream(on["tg"]),
		"geosite:google":   siteDNSUpstream(on["gg"]),
		// YouTube 与 Google 共用一个开关：gg 关，youtube 的解析也一起回直连，
		// 不允许出现"规则直连、解析还挂代理 DoH"的半开状态。
		"geosite:youtube": siteDNSUpstream(on["gg"]),
		"geosite:github":  siteDNSUpstream(on["gh"]),
	}
	// telesco.pe 是 TG 的媒体 CDN，独立域名、不在 telegram 分类里，
	// 但它正是图片/视频下载走的那条路；三个域名一律跟 TG 开关。
	for _, d := range []string{"+.telesco.pe", "+.telegram.org", "+.t.me"} {
		m[d] = siteDNSUpstream(on["tg"])
	}
	return m
}

// buildRules 生成规则链：基线站与海外站走代理，内网与国内直连，兜底 MATCH,AUTO。
//
// 三个开关（Google 含 YouTube / Telegram / GitHub）各控制一族规则：关掉的站
// 整族改 DIRECT，交给外部专用加速模块接管。探测与池表测的是同一组站——
// 测几个站就排几个站，不再出现"测四站、只按两站排序"的口径分裂。
func buildRules() []string {
	on := siteOnMap()
	r := make([]string, 0, 24+len(extraSiteRules))
	for _, x := range githubRules {
		r = append(r, ruleFor(x, on["gh"]))
	}
	r = append(r,
		ruleFor("GEOSITE,telegram,"+accGroup, on["tg"]),
		ruleFor("GEOSITE,youtube,"+accGroup, on["gg"]),
		ruleFor("GEOSITE,google,"+accGroup, on["gg"]),
	)
	r = append(r, extraSiteRules...)
	r = append(r,
		ruleFor("IP-CIDR,91.108.0.0/16,"+accGroup+",no-resolve", on["tg"]),
		ruleFor("IP-CIDR,149.154.160.0/20,"+accGroup+",no-resolve", on["tg"]),
		ruleFor("IP-CIDR,95.161.76.0/22,"+accGroup+",no-resolve", on["tg"]),
		"RULE-SET,failed,"+accGroup,
		"GEOSITE,private,DIRECT",
	)
	r = append(r, cnListRules()...)
	r = append(r,
		"GEOSITE,cn,DIRECT",
		"GEOIP,CN,DIRECT",
		"MATCH,"+accGroup,
	)
	return r
}

// commitPools 把新池一次落地：落盘 → 下发。全模块唯一的"池生效"入口。
func commitPools(p Pools) {
	poolOpMu.Lock()
	savePools(p)
	poolOpMu.Unlock()

	mu.Lock()
	err := setGroupProxies(p)
	mu.Unlock()
	if err != nil {
		logf("commitPools: 下发失败 %v", err)
		return
	}
	logf("commitPools: %s", poolSummary(p))
}
