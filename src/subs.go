package main

// 订阅子系统：从 autoegress v5.2.3 原样搬来（类型判定、日期占位、缓存时效、
// 日文件多天快照合并、按域名分桶并发）。
//
// 唯一替换：原模块靠 curl 子进程 + 网卡绑定抓取（系统里才有的条件），
// 本软件跑在 App 自己的权限内，改走 Go 的 http —— 抓取口径（UA、状态码、
// 正文长度门槛、缓存优先级、失败退化顺序）完全照旧。
//
// 与测速的关系：这里只负责"把订阅拿到手、解析成节点表"，
// 一行测速逻辑都不含；测速由 probe.go 单独做，必须手动触发。

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 订阅类型只有两种，机制完全不同（与模块一致）：
//
//	auto  —— 覆盖同一个文件，每次拉最新一份，缓存 45 分钟
//	daily —— 每天一个新文件，最近 5 天合并，旧文件里的节点只要还在就保留
const (
	subKindAuto  = "auto"
	subKindDaily = "daily"

	subDatePlaceholder = "{DATE}"  // 20261209
	subDateDash        = "{DATE-}" // 2026-12-09
	subDateSlash       = "{DATE/}" // 2026/12/09
	subDateUnder       = "{DATE_}" // 2026_12_09

	// subFreshTTL 新鲜期：这段时间内直接用缓存，不再打网络。
	subFreshTTL = 45 * time.Minute
	// subCacheTTL 有效期：超过就当过期，先用旧缓存兜底再去联网。
	subCacheTTL = 6 * time.Hour
	// dailyKeepDays 日文件型保留几天。
	dailyKeepDays = 5
)

var (
	subDateTokens = []string{subDatePlaceholder, subDateDash, subDateSlash, subDateUnder}
	subDateRe     = regexp.MustCompile(`20\d{2}([-_/]?)\d{2}([-_/]?)\d{2}`)
	cstZone       = time.FixedZone("CST", 8*3600)
)

// Sub 一条订阅。
type Sub struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Kind string `json:"kind"`
}

// SubStore 订阅清单，落在数据目录的 subs.json。
type SubStore struct {
	Subs []Sub `json:"subs"`
}

// subBase 数据目录（subs.json 与 subcache/ 都在这里）。
var subBase string

func subPath(rel string) string { return filepath.Join(subBase, rel) }

// defaultSubs 随包内置的默认订阅，原样取自 autoegress v5.2.3 的模块清单。
// 只在 subs.json 不存在或为空时初始化一次；用户之后可在界面上增删。
func defaultSubs() []Sub {
	rows := [][]string{
		{"auto", "https://raw.githubusercontent.com/zhuhaiuk/free-nodes/main/clash_config.yaml"},
		{"auto", "https://raw.githubusercontent.com/haiwanai/free-nodes/main/sub.yaml"},
		{"auto", "https://raw.githubusercontent.com/Pawdroid/Free-servers/main/sub"},
		{"auto", "https://www.xrayvip.com/free.yaml"},
		{"daily", "https://raw.githubusercontent.com/free-nodes/v2rayfree/main/v{DATE}"},
		{"auto", "https://pastee.dev/r/giV1NHSV/0"},
		{"auto", "https://raw.githubusercontent.com/free-nodes/v2rayfree/main/sub"},
		{"auto", "https://sunmiao4458.github.io/free-proxy-airport/clash.yaml"},
		{"auto", "https://cdn.jsdelivr.net/gh/awesome-vpn/awesome-vpn@master/all"},
		{"auto", "https://raw.githubusercontent.com/free18/v2ray/refs/heads/main/c.yaml"},
		{"auto", "https://raw.githubusercontent.com/mahdibland/V2RayAggregator/master/Eternity.yml"},
		{"auto", "https://raw.githubusercontent.com/ermaozi/get_subscribe/main/subscribe/clash.yml"},
		{"auto", "https://raw.githubusercontent.com/chengaopan/AutoMergePublicNodes/master/list.yml"},
		{"auto", "https://raw.githubusercontent.com/snakem982/proxypool/main/source/clash-meta-2.yaml"},
		{"auto", "https://raw.githubusercontent.com/peasoft/NoMoreWalls/master/list.yml"},
	}
	out := make([]Sub, 0, len(rows))
	for _, r := range rows {
		k, u, _ := prepareSub(r[0], r[1])
		out = append(out, Sub{Name: subNameOf(u), URL: u, Kind: k})
	}
	return out
}

// loadSubs 读清单。坏文件留档后重置，不静默当成"没有订阅"。
// 清单缺失或为空时，先载入内置默认订阅并落盘。
func loadSubs() (SubStore, error) {
	var s SubStore
	b, err := os.ReadFile(subPath("subs.json"))
	if err != nil {
		if os.IsNotExist(err) {
			s.Subs = defaultSubs()
			_ = saveSubs(s)
			return s, nil
		}
		return s, err
	}
	if len(b) == 0 {
		s.Subs = defaultSubs()
		_ = saveSubs(s)
		return s, nil
	}
	if e := json.Unmarshal(b, &s); e != nil {
		_ = os.Rename(subPath("subs.json"), subPath("subs.json.corrupt"))
		return SubStore{Subs: defaultSubs()}, nil
	}
	if len(s.Subs) == 0 {
		s.Subs = defaultSubs()
		_ = saveSubs(s)
	}
	for i := range s.Subs {
		s.Subs[i].Kind, s.Subs[i].URL, _ = prepareSub(s.Subs[i].Kind, s.Subs[i].URL)
	}
	return s, nil
}

func saveSubs(s SubStore) error {
	if err := os.MkdirAll(subBase, 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := subPath("subs.json.tmp")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, subPath("subs.json"))
}

// addSub 入库一条订阅：去重（同一地址只留一条），空地址拒绝。
func addSub(raw string) (Sub, error) {
	k, u, folded := prepareSub("", raw)
	if u == "" {
		return Sub{}, fmt.Errorf("地址为空")
	}
	store, err := loadSubs()
	if err != nil {
		return Sub{}, err
	}
	for _, s := range store.Subs {
		if s.URL == u {
			return s, fmt.Errorf("这条已经在列表里（第 %d 条）", indexOf(store.Subs, s.URL)+1)
		}
	}
	name := subNameOf(u)
	s := Sub{Name: name, URL: u, Kind: k}
	store.Subs = append(store.Subs, s)
	if err := saveSubs(store); err != nil {
		return s, err
	}
	if folded {
		return s, nil
	}
	return s, nil
}

func indexOf(list []Sub, u string) int {
	for i, s := range list {
		if s.URL == u {
			return i
		}
	}
	return -1
}

// subNameOf 用主机名做显示名，重名时靠序号区分。
func subNameOf(u string) string {
	if pu, err := url.Parse(u); err == nil && pu.Host != "" {
		return pu.Host
	}
	return u
}

// hasDateToken 判定地址是否已含日期占位。
func hasDateToken(u string) bool {
	for _, t := range subDateTokens {
		if strings.Contains(u, t) {
			return true
		}
	}
	return false
}

// foldDateToPlaceholder 把地址里写死的日期折成占位，保留原分隔符风格。
func foldDateToPlaceholder(u string) (string, bool) {
	if hasDateToken(u) {
		return u, false
	}
	loc := subDateRe.FindStringIndex(u)
	if loc == nil {
		return u, false
	}
	hit := u[loc[0]:loc[1]]
	sep := ""
	if len(hit) == 10 {
		sep = string(hit[4])
	}
	token := subDatePlaceholder
	switch sep {
	case "-":
		token = subDateDash
	case "/":
		token = subDateSlash
	case "_":
		token = subDateUnder
	}
	return u[:loc[0]] + token + u[loc[1]:], true
}

// normalizeSubKind 是订阅类型的唯一判定点：含占位或写死日期段即 daily。
func normalizeSubKind(kind, u string) string {
	if kind == subKindDaily || hasDateToken(u) {
		return subKindDaily
	}
	if _, folded := foldDateToPlaceholder(u); folded {
		return subKindDaily
	}
	return subKindAuto
}

// prepareSub 入库前的唯一整形点：定类 + 去空白 + 日期折成占位。
func prepareSub(kind, raw string) (k string, u string, folded bool) {
	u = strings.TrimSpace(raw)
	k = normalizeSubKind(kind, u)
	if k == subKindDaily {
		u, folded = foldDateToPlaceholder(u)
	}
	return k, u, folded
}

// expandDateURL 展开日期占位：今天→昨天→前天，上游断更一天也不至于整条失效。
func expandDateURL(u string) []string {
	if !hasDateToken(u) {
		return []string{u}
	}
	out := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		out = append(out, dateURLAt(u, i))
	}
	return out
}

// dateURLAt 把占位替换成 N 天前的日期（CST），四种占位各按原风格展开。
func dateURLAt(u string, daysAgo int) string {
	t := time.Now().In(cstZone).AddDate(0, 0, -daysAgo)
	u = strings.ReplaceAll(u, subDateDash, t.Format("2006-01-02"))
	u = strings.ReplaceAll(u, subDateSlash, t.Format("2006/01/02"))
	u = strings.ReplaceAll(u, subDateUnder, t.Format("2006_01_02"))
	u = strings.ReplaceAll(u, subDatePlaceholder, t.Format("20060102"))
	return u
}

// subCachePath 把地址映射成固定缓存文件名。
func subCachePath(u string) string {
	h := sha1.Sum([]byte(u))
	return subPath(filepath.Join("subcache", hex.EncodeToString(h[:])[:16]+".yaml"))
}

// subCacheDay 是"固定链接当日快照"的缓存名：自己每天存一份，5 天后合并。
func subCacheDay(u string, daysAgo int) string {
	h := sha1.Sum([]byte(u))
	d := time.Now().In(cstZone).AddDate(0, 0, -daysAgo).Format("20060102")
	return subPath(filepath.Join("subcache", hex.EncodeToString(h[:])[:16]+"_"+d+".yaml"))
}

func readSubCacheAny(u string) ([]byte, bool) {
	b, err := os.ReadFile(subCachePath(u))
	if err != nil || len(b) < 200 {
		return nil, false
	}
	return b, true
}

func readSubCacheFresh(u string) ([]byte, bool) {
	fi, err := os.Stat(subCachePath(u))
	if err != nil || time.Since(fi.ModTime()) > subFreshTTL {
		return nil, false
	}
	return readSubCacheAny(u)
}

func saveSubCache(u string, b []byte) error {
	cp := subCachePath(u)
	if cp == "" {
		return fmt.Errorf("空缓存路径")
	}
	if err := os.MkdirAll(filepath.Dir(cp), 0755); err != nil {
		return err
	}
	tmp := cp + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, cp)
}

// daySnap 某一天的订阅快照。day 越小越新，0 表示今天。
type daySnap struct {
	day  int
	body []byte
	file string // 固定链接型才有实体文件
}

// mergeDaily 按"最新优先"合并多天快照：同一节点(server|port|type)只认最近那天那份；
// 某天整份都被更新日期覆盖时删掉该快照，避免缓存膨胀。
func mergeDaily(name string, snaps []daySnap) []Node {
	seen := map[string]bool{}
	var out []Node
	for _, sn := range snaps {
		ns := collectNodes(string(sn.body))
		if len(ns) == 0 {
			continue
		}
		daySeen := map[string]bool{}
		added := 0
		for _, n := range ns {
			k := nodeKey(n)
			if daySeen[k] || seen[k] {
				continue
			}
			daySeen[k] = true
			seen[k] = true
			out = append(out, n)
			added++
		}
		if sn.day > 0 && sn.file != "" && added == 0 {
			_ = os.Remove(sn.file)
		}
	}
	return out
}

// nodeKey 去重键：server|port|type。
func nodeKey(n Node) string {
	return fmt.Sprintf("%v|%v|%v", n.Def["server"], n.Def["port"], n.Def["type"])
}

// subGet 一次下载。UA 与模块一致；非 200 与过短正文都当失败。
func subGet(u string, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "clash.meta")
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if len(b) < 200 {
		return nil, fmt.Errorf("正文过短 %dB", len(b))
	}
	return b, nil
}

// one 拉一条地址：新鲜缓存 → 联网 → （每日源另算）。
func one(u string, timeout time.Duration) ([]byte, error) {
	if b, ok := readSubCacheFresh(u); ok {
		return b, nil
	}
	b, err := subGet(u, timeout)
	if err != nil {
		// 网络挂了但本地有旧缓存：用旧的，总比整条订阅丢失强
		if bb, ok := readSubCacheAny(u); ok {
			return bb, nil
		}
		return nil, err
	}
	_ = saveSubCache(u, b)
	return b, nil
}

// pull 在 one 外层展开 {DATE}：今天→昨天→前天依次尝试。
func pull(u string, timeout time.Duration) ([]byte, error) {
	var lastErr error
	for _, cu := range expandDateURL(u) {
		b, err := one(cu, timeout)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("下载失败")
	}
	return nil, lastErr
}

// fetch 抓一条订阅：日文件型合并多天快照，普通型缓存优先、失败退化旧缓存。
func fetch(s Sub, timeout time.Duration) ([]Node, error) {
	if s.Kind == subKindDaily {
		return fetchDaily(s, timeout)
	}
	if b, ok := readSubCacheFresh(s.URL); ok {
		if ns := collectNodes(string(b)); len(ns) > 0 {
			return ns, nil
		}
	}
	b, err := pull(s.URL, timeout)
	if err != nil {
		if bb, ok := readSubCacheAny(s.URL); ok {
			if ns := collectNodes(string(bb)); len(ns) > 0 {
				return ns, nil
			}
		}
		return nil, err
	}
	ns := collectNodes(string(b))
	if len(ns) == 0 {
		return nil, fmt.Errorf("没有可用节点")
	}
	return ns, nil
}

// fetchDaily 合并最近 dailyKeepDays 天的快照。
func fetchDaily(s Sub, timeout time.Duration) ([]Node, error) {
	var snaps []daySnap
	if hasDateToken(s.URL) {
		for d := 0; d < dailyKeepDays; d++ {
			cu := dateURLAt(s.URL, d)
			b, ok := readSubCacheAny(cu)
			if !ok {
				if bb, e := one(cu, timeout); e == nil {
					b, ok = bb, true
				}
			}
			if ok {
				snaps = append(snaps, daySnap{day: d, body: b})
			}
		}
	} else {
		// 上游覆盖同一文件：自己每天存一份快照；只有今天允许联网。
		for d := 0; d < dailyKeepDays; d++ {
			cp := subCacheDay(s.URL, d)
			b, e := os.ReadFile(cp)
			if e != nil || len(b) < 200 {
				if d != 0 {
					continue
				}
				bb, e2 := one(s.URL, timeout)
				if e2 != nil {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(cp), 0755); err == nil {
					_ = os.WriteFile(cp, bb, 0644)
				}
				b = bb
			}
			snaps = append(snaps, daySnap{day: d, body: b, file: cp})
		}
	}
	ns := mergeDaily(s.Name, snaps)
	if len(ns) == 0 {
		return nil, fmt.Errorf("下载失败")
	}
	return ns, nil
}

// subRes 一条订阅的抓取结果。
type subRes struct {
	idx   int
	nodes []Node
	err   string
}

// fetchAll 按域名分桶：桶内串行、桶间最多 3 路并行。
// 同一域名同一秒打多个连接会被 CDN 判成抓取并限流，表现就是"全部下载失败"。
func fetchAll(subs []Sub, timeout time.Duration) []subRes {
	got := make([]subRes, len(subs))
	for i := range subs {
		got[i] = subRes{idx: i, err: "未处理"}
	}
	buckets, order := bucketByHost(subs)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for _, host := range order {
		wg.Add(1)
		go func(idxs []int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			for _, i := range idxs {
				ns, err := fetch(subs[i], timeout)
				if err != nil {
					got[i] = subRes{idx: i, err: err.Error()}
					continue
				}
				got[i] = subRes{idx: i, nodes: ns}
			}
		}(buckets[host])
	}
	wg.Wait()
	return got
}

// bucketByHost 按主机名分桶，保持首次出现顺序。
func bucketByHost(subs []Sub) (map[string][]int, []string) {
	buckets := map[string][]int{}
	var order []string
	for i, s := range subs {
		host := ""
		if pu, err := url.Parse(s.URL); err == nil {
			host = pu.Host
		}
		if _, ok := buckets[host]; !ok {
			order = append(order, host)
		}
		buckets[host] = append(buckets[host], i)
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i] < order[j] })
	return buckets, order
}

// exportSubs 把当前订阅清单导出成一行一条 URL 的文本文件，返回路径。
func exportSubs(dir string) (string, error) {
	store, err := loadSubs()
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, s := range store.Subs {
		sb.WriteString(s.URL + "\n")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "subs-export.txt")
	if err := os.WriteFile(p, []byte(sb.String()), 0644); err != nil {
		return "", err
	}
	return p, nil
}

// importSubs 从文本文件逐行读取订阅地址并入清单，返回新加入条数。
func importSubs(file string) (int, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	store, err := loadSubs()
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	for _, s := range store.Subs {
		have[s.URL] = true
	}
	added := 0
	for _, line := range strings.Split(string(b), "\n") {
		u := strings.TrimSpace(line)
		u = strings.TrimPrefix(u, "- ")
		if u == "" || strings.HasPrefix(u, "#") || have[u] {
			continue
		}
		k, u, _ := prepareSub("", u)
		store.Subs = append(store.Subs, Sub{Name: subNameOf(u), URL: u, Kind: k})
		have[u] = true
		added++
	}
	if err := saveSubs(store); err != nil {
		return 0, err
	}
	return added, nil
}

// loadSubsNodes 把清单里全部订阅拉下来合并去重，返回节点表与逐条结果。
func loadSubsNodes(timeout time.Duration) ([]Node, []subRes, error) {
	store, err := loadSubs()
	if err != nil {
		return nil, nil, err
	}
	if len(store.Subs) == 0 {
		return nil, nil, fmt.Errorf("订阅列表是空的")
	}
	res := fetchAll(store.Subs, timeout)
	var all []Node
	for _, r := range res {
		all = append(all, r.nodes...)
	}
	return dedupeNodes(all), res, nil
}
