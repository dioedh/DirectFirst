package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

// uiBoot 本进程启动的 unix 秒，随 /api/state 下发。
// 客户端用它判断"手上的数据是不是旧进程的"：重启后值变化，客户端可自行刷新。
var uiBoot int64

const (
	dataDir   = "/data/adb/autoegress"
	ctrlBase  = "http://127.0.0.1:9090"
	ctrlKey   = "ae"
	uiAddr    = "127.0.0.1:8080"
	disabledF = "/data/adb/autoegress/run/disabled"
	proxyAddr = "http://127.0.0.1:7890"
	// probeProxyAddr 探测专用口：内核把它整体绑到 PROBE 组，池外节点也能被
	// 切到并实测，同时不碰主出口 AUTO。
	probeProxyAddr = "http://127.0.0.1:7893"
	urlYT          = "https://www.youtube.com/favicon.ico"
	// 探针只求"这条线路此刻能不能到 Telegram"。
	// 原来用 web.telegram.org，那个域名在不少落地机上 TLS 直接被掐，
	// 结果是所有节点都被判不通、整池被踢空，而用户的 TG 客户端其实还能收消息。
	// 现在直接打媒体 CDN：TG 的图片/视频/文件全从 cdn.telesco.pe 走，
	// 而"主站通、媒体 CDN 不通"是这池子里最普遍的坏节点形态（实测 n0148：
	// telegram.org 401ms，cdn.telesco.pe 超时），探主站等于把这类节点全放行。
	urlTG  = "https://cdn.telesco.pe/file/"
	urlWWW = "https://www.wikipedia.org/"
	// GitHub 主站图标：302 到 assets 域名，跟随成功即视为"能打开 GitHub"。
	// 不用 api.github.com：它和主站不同 IP 池，会出现"接口通、网页打不开"的误判。
	urlGH     = "https://github.com/favicon.ico"
	failRules = "rules/direct-fail.yaml"

	// 国内直连名单的地址/落盘/校验口径都归 cnlist.go 统一持有，
	// 这里不再重复定义，避免两处常量各说一套。

	// 每站的备选探测目标：主目标不通时换一个域名再试。
	//
	// 单一目标的假阴性代价极高：主目标那个域名在某条线路上被阻断，
	// 整条线路就被判成"不通"，池子把它踢掉——而它其实能正常访问这个站的
	// 其他域名。TG 最典型：cdn.telesco.pe 在大量节点上全灭，路由与补池
	// 于是把 TG 池清空，用户正在跑的流量却还在走这条线。
	// 备选一律选不同域名的轻量端点，避免"同一个 CDN 挂了两条记录"。
	urlYTAlt = "https://i.ytimg.com/generate_204"
	urlGGAlt = "https://www.google.com/generate_204"
	// gstatic 的轻量 204：同族 CDN、无重定向、响应体为空，用作 Google 站首选探测点。
	urlGGSpeed = "https://www.gstatic.com/generate_204"
	// 原来的 testURL（gstatic 深路径 PNG）退为 Google 站的重量兜底：
	// 它能顺带验证"图片资源能不能下来"，但不该当首选，否则一条好线会被
	// 图片路径的抖动拖成"慢"。
	urlGGImg  = "https://www.gstatic.com/images/branding/googlelogo/2x/googlelogo_color_272x92dp.png"
	urlTGCore = "https://api.telegram.org"
	urlTGAlt  = "https://t.me/"
	urlWWWAlt = "https://en.wikipedia.org/favicon.ico"
	// GitHub 备选必须与主站同族：原来用 api.github.com，它和网页主站不同
	// IP 池，"接口通、网页打不开"会被它当成可用，与上面的取数理由正好相反。
	urlGHAlt = "https://github.githubassets.com/favicons/favicon.svg"
)

// 设备进程环境的 TZ 常是 UTC，界面时间必须固定按东八区显示。
var cstZone = time.FixedZone("CST", 8*3600)

func ts(layout string) string {
	return time.Now().In(cstZone).Format(layout)
}

type Sub struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Count    int       `json:"count"`
	Updated  string    `json:"updated"`
	Err      string    `json:"err,omitempty"`
	Disabled bool      `json:"disabled,omitempty"`
	Nodes    []SubNode `json:"nodes,omitempty"`

	// Kind 区分三类来源，机制完全不同：
	//   auto   —— 覆盖同一个文件，每次拉最新一份，缓存 6 小时
	//   daily  —— 每天发布一个新文件（{DATE}），最近 5 天合并，旧文件里的节点只要还能用就保留
	//   manual —— 用户手贴/文件导入的节点，URL 为空，节点直接存在 Proxies 里。
	//             构建时不联网，上游 404 或源站消失都影响不到它。
	Kind string `json:"kind,omitempty"`

	// Proxies 只对 manual 有效：入库时 parseProxies 的原始结果。
	// 存原样而不是存改过名的版本，是因为每次构建都会重新编号，
	// 存改名后的版本等于把上一次的编号固化，重排就会错位。
	Proxies []map[string]interface{} `json:"proxies,omitempty"`

	// 健康度：由每一轮全量矩阵回写。
	// 免费源的节点经常是"端口开着、凭证失效"，单轮为 0 可能只是上游抖动，
	// 因此只有连续 badMarkRounds 轮一个节点都出不去才打僵尸标记。
	//
	// 三个计数必须在同一口径下自洽，否则页面上的数字永远对不上：
	//   Uniq  —— 本订阅去重后真正进入节点表的节点（server:port 归第一个收录它的订阅）
	//   Alive —— Uniq 里五站至少一站能通的条数；所有订阅的 Alive 之和 = 可归属的能通节点数
	//   Shared —— 本订阅收录、但归属在别家、同样能通的条数（不重复计入总数）
	Alive int `json:"alive"`
	// AliveKnown 与 Alive 同一批节点、同一套站口径，唯一区别是不受 speedTTL
	// 限制：保鲜期一过 Alive 必然归零，但"上一轮测通过"是事实，不能在页面上
	// 退化成"不可用"。页面据此显示三态：可用 / 待复核 / 不可用。
	AliveKnown int `json:"alive_known"`
	Shared     int `json:"shared"`
	Uniq       int `json:"uniq"`
	// Own 本订阅自己拉到的唯一地址数（只在订阅内部去重）。判定与卡片都按它算：
	// 同一地址被别家先收录，不代表这份订阅没有可用的线。
	Own     int    `json:"own,omitempty"`
	Bad     int    `json:"bad"`
	Zombie  bool   `json:"zombie,omitempty"`
	LastChk string `json:"lastchk,omitempty"`
}

// SubNode 记录每条订阅自己拉到的节点明细，便于在设置面板里逐条核对。
type SubNode struct {
	Name   string `json:"name"`
	Server string `json:"server"`
	Port   int    `json:"port"`
	Type   string `json:"type"`
	Net    string `json:"net,omitempty"`
}

func toSubNodes(ps []map[string]interface{}) []SubNode {
	out := make([]SubNode, 0, len(ps))
	for _, p := range ps {
		n := SubNode{
			Name:   fmt.Sprint(p["name"]),
			Server: fmt.Sprint(p["server"]),
			Type:   fmt.Sprint(p["type"]),
		}
		switch v := p["port"].(type) {
		case float64:
			n.Port = int(v)
		case int:
			n.Port = v
		case string:
			fmt.Sscan(v, &n.Port)
		}
		if v, ok := p["network"]; ok && v != nil {
			n.Net = fmt.Sprint(v)
		}
		if n.Server == "<nil>" {
			n.Server = ""
		}
		if n.Type == "<nil>" {
			n.Type = ""
		}
		out = append(out, n)
	}
	return out
}

type Store struct {
	Subs    []Sub  `json:"subs"`
	AutoUp  bool   `json:"autoUpdate"`
	Hours   int    `json:"autoHours"`
	LastRun string `json:"lastAuto"`
	// 国内直连名单的自动更新：开关、周期（天）、上次成功时间。
	// 默认关闭：这份名单与内置 geosite:cn 记录数完全一致（各 110177 条），
	// 自动更新的边际收益极低，开着只是白白消耗节点流量。
	CNAuto  bool   `json:"cnAuto"`
	CNEvery int    `json:"cnEvery"`
	CNLast  string `json:"cnLast"`

	// 最近一轮矩阵里"五站至少一站能通"的节点名单（去重）。
	// 订阅、池、达标数三套统计都从这里取同一个集合，避免各算各的。
	LiveOK []string `json:"liveOk"`
	LiveAt string   `json:"liveAt"`

	// HealthSchema 订阅健康口径的版本号。旧口径按"归属去重 + 吞吐"记账，
	// 存量 bad/zombie 不能带进新口径，否则升级上来就挂着失效标记。
	HealthSchema int `json:"hschema,omitempty"`

	// LastFull 上次成功完成每日静默全量的本地时间。
	// 失败或结果不可信都不写：避免一次失败白等满一整天。
	LastFull string `json:"lastFull,omitempty"`
}

// secOf 读节点自身的超时秒数（mihomo 的 timeout 字段），只用于建配置与排序。
// 却每次 build 都写一次盘、每次启动都读一次文件——已整块删除。
func secOf(p map[string]interface{}) int {
	t := fmt.Sprint(p["type"])
	tls := false
	if v, ok := p["tls"].(bool); ok {
		tls = v
	}
	switch t {
	case "trojan", "hysteria2", "tuic", "anytls":
		return 3
	case "vless":
		if tls || p["reality-opts"] != nil || fmt.Sprint(p["security"]) == "reality" {
			return 3
		}
		return 1
	case "vmess":
		if tls {
			return 3
		}
		return 1
	case "ss", "ssr", "socks5":
		return 0
	case "http":
		if tls {
			return 3
		}
		return 0
	}
	return 1
}

var mu sync.Mutex

func pth(n string) string { return filepath.Join(dataDir, n) }

// 订阅类型只有两种，机制完全不同：
//
//	auto  —— 覆盖同一个文件，每次拉最新一份，缓存 6 小时
//	daily —— 每天一个新文件，最近 5 天合并，旧文件里的节点只要还能用就保留
const (
	subKindAuto   = "auto"
	subKindDaily  = "daily"
	subKindManual = "manual"

	// 每日源地址里的日期占位，展开时替换成实际日期（CST）。
	// 四种写法按源站的目录风格区分：连写 20261209、横线 2026-12-09、
	// 斜杠 2026/12/09、下划线 2026_12_09。入库时按用户地址的原始风格选占位，
	// 而不是一律折成连写——否则带横线的源站第二天必然 404。
	subDatePlaceholder = "{DATE}"  // 20261209
	subDateDash        = "{DATE-}" // 2026-12-09
	subDateSlash       = "{DATE/}" // 2026/12/09
	subDateUnder       = "{DATE_}" // 2026_12_09
)

// subDateTokens 是全部受支持的日期占位。
var subDateTokens = []string{subDatePlaceholder, subDateDash, subDateSlash, subDateUnder}

// subDateRe 匹配地址里已经写死的日期段（20xx 开头），捕获分隔符以便还原风格。
var subDateRe = regexp.MustCompile(`20\d{2}([-_/]?)\d{2}([-_/]?)\d{2}`)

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
// 已经是占位的原样返回(false)；非每日源（没有日期段）也原样返回(false)。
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
	if len(hit) == 10 { // 2026-12-09 这类带分隔符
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

// normalizeSubKind 是订阅类型的唯一判定点，按地址自动识别：
// 含日期占位、或含写死的日期段（20261209 / 2026-12-09 / 2026/12/09 / 2026_12_09），
// 一律是每日一文件型源（daily）；其余按显式 kind（缺省 auto）。
// 这样用户无论把地址粘进哪个框，都不需要自己判断类型。
func normalizeSubKind(kind, u string) string {
	// 手动来源没有地址，类型在入库时已经定了。这里的判定看的是地址，
	// 放它进来只会被当成"没有日期的固定地址"改判成 auto，构建时就会去网络拉空地址。
	if kind == subKindManual {
		return subKindManual
	}
	if kind == subKindDaily || hasDateToken(u) {
		return subKindDaily
	}
	if _, folded := foldDateToPlaceholder(u); folded {
		return subKindDaily
	}
	return subKindAuto
}

// prepareSub 是订阅入库前的唯一整形点：定类 + 去空白 + 每日源日期折成占位。
func prepareSub(kind, raw string) (k string, u string, folded bool) {
	u = strings.TrimSpace(raw)
	k = normalizeSubKind(kind, u)
	if k == subKindDaily {
		u, folded = foldDateToPlaceholder(u)
	}
	return k, u, folded
}

// normalize 把入库后的订阅对齐到当前规则（只规范 kind 与去空白，不改地址）。
func (s *Sub) normalize() {
	s.Kind, s.URL, _ = prepareSub(s.Kind, s.URL)
}

// Store 的读写只有一个入口：storeApply。
//
// 以前每个调用点都是"loadStore 拿一份快照 → 改 → saveStore 写回"，
// 两处并发时后写的那个拿着旧快照，会把先写方的改动整段盖掉。
// 现场最典型的一次：矩阵刚把每条订阅的可用数算完写盘，同一秒的自动更新
// 又用旧快照写回，界面上的可用数、去重数全部归零——数字对不上就是这么来的。
var (
	storeMu  sync.Mutex
	storeMem Store
	storeHas bool
)

func readStoreDisk() Store {
	var s Store
	b, err := os.ReadFile(pth("subs.json"))
	if err == nil && len(b) > 0 {
		if uerr := json.Unmarshal(b, &s); uerr != nil {
			// 掉电半写/手改破坏：留档再重置，不能静默当成"没有订阅"
			os.Rename(pth("subs.json"), pth("subs.json.corrupt"))
			logf("subs.json corrupt (%dB), backed up and reset", len(b))
			s = Store{}
		}
	}
	for i := range s.Subs {
		s.Subs[i].normalize()
	}
	return s
}

func cloneStore(s Store) Store {
	out := s
	out.Subs = make([]Sub, len(s.Subs))
	for i := range s.Subs {
		out.Subs[i] = s.Subs[i]
		if s.Subs[i].Nodes != nil {
			out.Subs[i].Nodes = append([]SubNode(nil), s.Subs[i].Nodes...)
		}
	}
	if s.LiveOK != nil {
		out.LiveOK = append([]string(nil), s.LiveOK...)
	}
	return out
}

// loadStore 返回不可回写的快照。要改数据必须用 storeApply。
func loadStore() Store {
	storeMu.Lock()
	defer storeMu.Unlock()
	if !storeHas {
		storeMem = readStoreDisk()
		if migrateStore(&storeMem) {
			b, _ := json.MarshalIndent(storeMem, "", "  ")
			writeFileAtomic(pth("subs.json"), b, 0644)
		}
		storeHas = true
	}
	return cloneStore(storeMem)
}

// migrateStore 旧口径的健康账一次性清零。返回是否改动过。
func migrateStore(st *Store) bool {
	if st.HealthSchema >= 2 {
		return false
	}
	for i := range st.Subs {
		st.Subs[i].Bad = 0
		st.Subs[i].Zombie = false
	}
	st.HealthSchema = 2
	return true
}

// storeApply 锁内读最新 → 就地修改 → 落盘，返回改完的副本。
func storeApply(fn func(*Store)) Store {
	storeMu.Lock()
	defer storeMu.Unlock()
	if !storeHas {
		storeMem = readStoreDisk()
		migrateStore(&storeMem)
		storeHas = true
	}
	fn(&storeMem)
	for i := range storeMem.Subs {
		storeMem.Subs[i].normalize()
	}
	b, _ := json.MarshalIndent(storeMem, "", "  ")
	writeFileAtomic(pth("subs.json"), b, 0644)
	return cloneStore(storeMem)
}

// mergeSubsMeta 把一次拉取的结果（条目数/明细/错误/更新时间）合并进最新 store。
// 只碰这几项；健康度、去重数与 live 名单由矩阵维护，拉取不能覆盖。
func mergeSubsMeta(dst *Store, src Store) {
	for i := range dst.Subs {
		if i >= len(src.Subs) || dst.Subs[i].ID != src.Subs[i].ID {
			continue
		}
		dst.Subs[i].Count = src.Subs[i].Count
		dst.Subs[i].Err = src.Subs[i].Err
		dst.Subs[i].Nodes = src.Subs[i].Nodes
		dst.Subs[i].Updated = src.Subs[i].Updated
	}
}

// mergeSubOne 把单条订阅最近一次拉取的结果合并进最新 store。
func mergeSubOne(dst *Store, id string, err error, ps []map[string]interface{}) {
	for i := range dst.Subs {
		if dst.Subs[i].ID != id {
			continue
		}
		if err != nil {
			dst.Subs[i].Err = "下载失败"
		} else {
			dst.Subs[i].Err = ""
			dst.Subs[i].Count = len(ps)
			dst.Subs[i].Nodes = toSubNodes(ps)
			dst.Subs[i].Updated = ts("01-02 15:04")
		}
		return
	}
}

// 端口缓存落盘：重启 aeui 后不用再对 700 个候选重新握手一遍。
// 只存最近 40 分钟内的结果，过期的不写，避免文件越滚越大。

func curlGet(u string, viaProxy bool) ([]byte, error) {
	args := []string{"-s", "-f", "-L", "-m", "10", u}
	if viaProxy {
		args = []string{"-x", proxyAddr, "-s", "-f", "-L", "-m", "12", u}
	}
	out, err := exec.Command("/system/bin/curl", args...).Output()
	if err != nil {
		return nil, err
	}
	if len(out) < 200 {
		return nil, fmt.Errorf("内容过短")
	}
	return out, nil
}

// 镜像前缀只对 github/raw 类地址有意义，别的源硬拼前缀只会拿到错误页。
func isGitHubHost(host string) bool {
	h := strings.ToLower(host)
	return strings.Contains(h, "github") || strings.Contains(h, "githubusercontent")
}

// curlIf 绑定指定网卡拉取。
// 实测：同一台机器 WiFi 下 raw.githubusercontent.com 全通道 000（域名级阻断），
// 而 rmnet_data2 直连 200。拉订阅走高优先级通道即可，不必切掉用户的 WiFi。
func curlIf(u, ifName string) ([]byte, error) {
	out, err := exec.Command("/system/bin/curl", "--interface", ifName, "-s", "-f", "-L", "-m", "12", u).Output()
	if err != nil {
		return nil, err
	}
	if len(out) < 200 {
		return nil, fmt.Errorf("内容过短")
	}
	return out, nil
}

// ---------- 拉取通道记忆（落盘） ----------
// 通道只在进程内记着的话，每次重启或重拉都要先把直连白等 10 秒超时，
// 才切到实际可用的移动网卡。落盘之后开机第一次拉取就能直接命中。
func chanPickPath() string { return pth("run/chanpick") }

func loadChanPick() int {
	b, err := os.ReadFile(chanPickPath())
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 1 || n > 4 {
		return 0
	}
	return n
}

func saveChanPick(k int) {
	if k <= 0 {
		return
	}
	p := chanPickPath()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		logf("chanpick: 建目录失败: %v", err)
		return
	}
	if err := writeFileAtomic(p, []byte(strconv.Itoa(k)), 0644); err != nil {
		logf("chanpick: 写入失败: %v", err)
	}
}

// ---------- 404 记忆 ----------
// 上游某天没发文件时，四条通道的结果完全一样，都是 404。
// 不记住就会为每个不存在的日期把整条回退链走一遍，一次构建能白等一两分钟。
var missMu sync.Mutex
var missMap = map[string]time.Time{}

const missTTL = 10 * time.Minute

func isNotExist(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode() == 22 // curl -f 把 404/410 归为 22
	}
	return false
}

func missCached(u string) bool {
	missMu.Lock()
	defer missMu.Unlock()
	t, ok := missMap[u]
	return ok && time.Since(t) < missTTL
}

func markMiss(u string) {
	missMu.Lock()
	missMap[u] = time.Now()
	missMu.Unlock()
}

// flatDateTokens 把所有日期占位压成固定日期，只用于解析 host 等不关心真实日期的场合。
func flatDateTokens(u string) string {
	u = strings.ReplaceAll(u, subDateDash, "2026-01-01")
	u = strings.ReplaceAll(u, subDateSlash, "2026/01/01")
	u = strings.ReplaceAll(u, subDateUnder, "2026_01_01")
	u = strings.ReplaceAll(u, subDatePlaceholder, "20260101")
	return u
}

// expandDateURL 展开订阅地址里的日期占位（四种写法）。
// 有些仓库不覆盖同一个文件，而是每天新发一份（v20261201、v20261202…），
// 固定写死某天的 URL 隔天就 404。这里按今天→昨天→前天依次给候选，
// 上游偶尔断更一天也能自动回退，不至于整条订阅失效。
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

// isDaily 判定是否为"每日一文件"型订阅。
func isDaily(s Sub) bool {
	return s.Kind == subKindDaily
}

// dateURLAt 把日期占位替换成 N 天前的日期（CST），四种占位各按原风格展开。
func dateURLAt(u string, daysAgo int) string {
	t := time.Now().In(cstZone).AddDate(0, 0, -daysAgo)
	u = strings.ReplaceAll(u, subDateDash, t.Format("2006-01-02"))
	u = strings.ReplaceAll(u, subDateSlash, t.Format("2006/01/02"))
	u = strings.ReplaceAll(u, subDateUnder, t.Format("2006_01_02"))
	u = strings.ReplaceAll(u, subDatePlaceholder, t.Format("20060102"))
	return u
}

// readSubCacheAny 读缓存且不看时效。
// 每日文件型订阅要保留历史若干天：上游某天没更新、或当天文件是空壳时，
// 前几天拉到的节点只要还活着就该继续用，不能因为"过了 6 小时"就丢弃。
func readSubCacheAny(u string) ([]byte, bool) {
	b, err := os.ReadFile(subCachePath(u))
	if err != nil || len(b) < 200 {
		return nil, false
	}
	return b, true
}

// subFreshTTL 订阅缓存的新鲜期：这段时间内重建配置直接用本地缓存，
// 不再重新下载。订阅本身是日更的，45 分钟内反复建配置纯属白跑网络。
const subFreshTTL = 45 * time.Minute

// readSubCacheFresh 只在缓存足够新时命中。旧缓存仍可作断网兜底，
// 但不算"新鲜"，会先尝试联网更新。
func readSubCacheFresh(u string) ([]byte, bool) {
	cp := subCachePath(u)
	fi, err := os.Stat(cp)
	if err != nil || time.Since(fi.ModTime()) > subFreshTTL {
		return nil, false
	}
	return readSubCacheAny(u)
}

func saveSubCache(u string, b []byte) {
	cp := subCachePath(u)
	if cp == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(cp), 0755); err != nil {
		logf("subcache: 建目录失败: %v", err)
		return
	}
	if err := writeFileAtomic(cp, b, 0644); err != nil {
		logf("subcache: 写入失败: %v", err)
	}
}

// subCachePath 把订阅地址映射成固定的缓存文件名。
// 手机侧一旦 GitHub 全域名不可达（实测直连、镜像、代理同时 000），
// 拉订阅就彻底断供；而电脑侧通常还是通的。有了这层缓存，
// 电脑把订阅拉到手机 subcache/ 后，模块不必依赖自身出网就能重建配置。
func subCachePath(u string) string {
	h := sha1.Sum([]byte(u))
	return pth(filepath.Join("subcache", hex.EncodeToString(h[:])[:16]+".yaml"))
}

// subCacheDay 是"固定链接当日快照"的缓存名。
// 上游覆盖同一个文件时，模块自己每天另存一份，累积到 5 天后合并，
// 效果等同于上游"每天发一个新文件"，旧节点照样能留下来参与测速。
func subCacheDay(u string, daysAgo int) string {
	h := sha1.Sum([]byte(u))
	d := time.Now().In(cstZone).AddDate(0, 0, -daysAgo).Format("20060102")
	return pth(filepath.Join("subcache", hex.EncodeToString(h[:])[:16]+"_"+d+".yaml"))
}

// daySnap 是某一天的订阅快照。day 越小越新，0 表示今天。
type daySnap struct {
	day  int
	body []byte
	file string // 固定链接型才有实体文件；URL 展开型为空，不参与清理
}

// mergeDaily 按"最新优先"合并多天快照并去重。
// 同一个节点（server|port|type）在多天同时出现时，只认最近那天的那份，
// 旧日期里的那条自动丢弃；如果某个旧日期整份都被更新日期覆盖（新增为 0），
// 直接把这个快照文件删掉，避免缓存无限膨胀。
func mergeDaily(name string, snaps []daySnap) []map[string]interface{} {
	seen := map[string]bool{}
	var out []map[string]interface{}
	for _, sn := range snaps {
		ps, err := parseProxies(sn.body)
		if err != nil || len(ps) == 0 {
			continue
		}
		daySeen := map[string]bool{}
		added := 0
		for _, p := range ps {
			k := fmt.Sprintf("%v|%v|%v", p["server"], p["port"], p["type"])
			if daySeen[k] || seen[k] {
				continue
			}
			daySeen[k] = true
			seen[k] = true
			out = append(out, p)
			added++
		}
		logf("daily[%s] d%d: %d 个节点，新增 %d，被覆盖 %d", name, sn.day, len(ps), added, len(ps)-added)
		if sn.day > 0 && sn.file != "" && added == 0 {
			if os.Remove(sn.file) == nil {
				logf("daily[%s] d%d 已被完全覆盖，删除快照 %s", name, sn.day, filepath.Base(sn.file))
			}
		}
	}
	return out
}

// subCacheTTL 缓存有效期。超过就当过期，避免拿着几天前的死节点反复重建。
const subCacheTTL = 6 * time.Hour

func b64decode(s string) (string, bool) {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.StdEncoding, base64.RawURLEncoding, base64.URLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) > 0 {
			return string(b), true
		}
	}
	return "", false
}

func asStr(v interface{}) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func asInt(v interface{}) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	}
	if n, err := strconv.Atoi(asStr(v)); err == nil {
		return n
	}
	return 0
}

func parseProxies(b []byte) ([]map[string]interface{}, error) {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(b, &doc); err == nil {
		if raw, ok := doc["proxies"].([]interface{}); ok {
			out := make([]map[string]interface{}, 0, len(raw))
			for _, it := range raw {
				m, ok := it.(map[string]interface{})
				if !ok || m["server"] == nil {
					continue
				}
				out = append(out, m)
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	txt := strings.TrimSpace(string(b))
	if !strings.Contains(txt, "://") {
		if dec, ok := b64decode(txt); ok {
			txt = dec
		}
	}
	out := make([]map[string]interface{}, 0, 64)
	for _, line := range strings.Split(txt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// 两种写法并存：带协议的 URI，和公共源最常见的裸 ip:port。
		// 以前只收前者，裸列表整份被判"不是 Clash 配置"，导入必然失败。
		if strings.Contains(line, "://") {
			if m := parseURI(line); m != nil {
				out = append(out, m)
			}
			continue
		}
		if m := parseHostPort(line); m != nil {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("未识别到任何节点（支持 Clash YAML / 带协议的 URI / 裸 ip:port）")
	}
	return out, nil
}

// ---- 订阅链接解析 ----
// 每个协议一个函数，公共部分（ws-opts、传输层、端口）只实现一次。
// 原实现把三段完全相同的 ws 构造和两段相同的 type 分流抄在不同分支里，
// 加一种传输方式要改三处，漏一处就是"这个协议的 ws 节点连不上"。

// urlPort 取 URL 端口，非法返回 0。
func urlPort(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, _ := strconv.Atoi(p)
		return n
	}
	return 0
}

// wsOpts 构造 ws-opts，空值省略对应字段。
func wsOpts(path, host string) map[string]interface{} {
	ws := map[string]interface{}{}
	if path != "" {
		ws["path"] = path
	}
	if host != "" {
		ws["headers"] = map[string]interface{}{"Host": host}
	}
	return ws
}

// vmessNet 按 vmess 的 net 字段补传输细节（grpc 的服务名取自 path）。
func vmessNet(m map[string]interface{}, net, path, host string) {
	switch net {
	case "ws":
		m["network"] = "ws"
		m["ws-opts"] = wsOpts(path, host)
	case "grpc":
		m["network"] = "grpc"
		if path != "" {
			m["grpc-opts"] = map[string]interface{}{"grpc-service-name": path}
		}
	case "h2":
		m["network"] = "h2"
	case "tcp", "":
	default:
		m["network"] = net
	}
}

// queryNet 按 vless 的 type 补传输细节（grpc 的服务名取自 serviceName）。
func queryNet(m map[string]interface{}, q url.Values) {
	switch strings.ToLower(q.Get("type")) {
	case "ws":
		m["network"] = "ws"
		m["ws-opts"] = wsOpts(q.Get("path"), q.Get("host"))
	case "grpc":
		m["network"] = "grpc"
		if sn := q.Get("serviceName"); sn != "" {
			m["grpc-opts"] = map[string]interface{}{"grpc-service-name": sn}
		}
	case "tcp", "":
	default:
		m["network"] = q.Get("type")
	}
}

func parseVmess(s string) map[string]interface{} {
	raw := strings.TrimPrefix(s, "vmess://")
	if idx := strings.IndexAny(raw, "#?"); idx >= 0 {
		raw = raw[:idx]
	}
	dec, ok := b64decode(raw)
	if !ok {
		return nil
	}
	var j map[string]interface{}
	if json.Unmarshal([]byte(dec), &j) != nil {
		return nil
	}
	port := asInt(j["port"])
	if asStr(j["add"]) == "" || port == 0 || asStr(j["id"]) == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "vmess", "server": asStr(j["add"]), "port": port,
		"uuid": asStr(j["id"]), "alterId": asInt(j["aid"]), "cipher": "auto",
		"udp": true, "skip-cert-verify": true,
	}
	vmessNet(m, asStr(j["net"]), asStr(j["path"]), asStr(j["host"]))
	if asStr(j["tls"]) == "tls" {
		m["tls"] = true
		if sni := asStr(j["sni"]); sni != "" {
			m["servername"] = sni
		} else if h := asStr(j["host"]); h != "" {
			m["servername"] = h
		}
	}
	return m
}

func parseVless(u *url.URL, q url.Values) map[string]interface{} {
	uuid := u.User.Username()
	if uuid == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "vless", "server": u.Hostname(), "port": urlPort(u),
		"uuid": uuid, "udp": true, "skip-cert-verify": true,
		"client-fingerprint": "chrome",
	}
	sec := strings.ToLower(q.Get("security"))
	if sec == "tls" || sec == "reality" {
		m["tls"] = true
		if sni := q.Get("sni"); sni != "" {
			m["servername"] = sni
		}
		if sec == "reality" {
			if pbk := q.Get("pbk"); pbk != "" {
				m["reality-opts"] = map[string]interface{}{"public-key": pbk, "short-id": q.Get("sid")}
				m["client-fingerprint"] = "chrome"
			}
		}
		if fp := q.Get("fp"); fp != "" {
			m["client-fingerprint"] = fp
		}
	}
	queryNet(m, q)
	return m
}

func parseTrojan(u *url.URL, q url.Values) map[string]interface{} {
	pw := u.User.Username()
	if pw == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "trojan", "server": u.Hostname(), "port": urlPort(u),
		"password": pw, "udp": true, "skip-cert-verify": true,
	}
	// sni 优先，其次 peer：两种写法在订阅里都常见。
	if sni := q.Get("sni"); sni != "" {
		m["sni"] = sni
	} else if peer := q.Get("peer"); peer != "" {
		m["sni"] = peer
	}
	if strings.ToLower(q.Get("type")) == "ws" {
		m["network"] = "ws"
		m["ws-opts"] = wsOpts(q.Get("path"), q.Get("host"))
	}
	return m
}

func parseSS(u *url.URL) map[string]interface{} {
	ui := u.User.String()
	if dec, ok := b64decode(ui); ok {
		ui = dec
	}
	parts := strings.SplitN(ui, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil
	}
	return map[string]interface{}{
		"name": "v", "type": "ss", "server": u.Hostname(), "port": urlPort(u),
		"cipher": parts[0], "password": parts[1], "udp": true,
	}
}

func parseHy2(u *url.URL, q url.Values) map[string]interface{} {
	pw := u.User.Username()
	if pw == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "hysteria2", "server": u.Hostname(), "port": urlPort(u), "password": pw,
	}
	if sni := q.Get("sni"); sni != "" {
		m["sni"] = sni
	}
	if q.Get("insecure") == "1" || q.Get("skip-cert-verify") == "1" {
		m["skip-cert-verify"] = true
	}
	return m
}

func parseTuic(u *url.URL, q url.Values) map[string]interface{} {
	parts := strings.SplitN(u.User.String(), ":", 2)
	if len(parts) != 2 {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "tuic", "server": u.Hostname(), "port": urlPort(u),
		"uuid": parts[0], "password": parts[1], "udp": true,
		"skip-cert-verify": true,
	}
	if sni := q.Get("sni"); sni != "" {
		m["sni"] = sni
	}
	return m
}

func parseAnyTLS(u *url.URL, q url.Values) map[string]interface{} {
	pw := u.User.Username()
	if pw == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "anytls", "server": u.Hostname(), "port": urlPort(u), "password": pw,
		"udp": true, "skip-cert-verify": true,
	}
	if sni := q.Get("sni"); sni != "" {
		m["sni"] = sni
	}
	return m
}

// parseURI 解析一条订阅链接，不支持或残缺返回 nil。
func parseURI(s string) map[string]interface{} {
	if strings.HasPrefix(s, "vmess://") {
		return parseVmess(s)
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || urlPort(u) == 0 {
		return nil
	}
	q := u.Query()
	switch strings.ToLower(u.Scheme) {
	case "vless":
		return parseVless(u, q)
	case "trojan":
		return parseTrojan(u, q)
	case "ss":
		return parseSS(u)
	case "hysteria2", "hy2":
		return parseHy2(u, q)
	case "tuic":
		return parseTuic(u, q)
	case "anytls":
		return parseAnyTLS(u, q)
	case "http", "https":
		return parseHTTP(u, strings.ToLower(u.Scheme) == "https")
	case "socks5", "socks5h":
		return parseSocks5(u)
	case "ssr":
		return parseSSR(s)
	}
	return nil
}

func ctrlCode(method, p string, body []byte) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		rd = &byteReader{b: body}
	}
	req, _ := http.NewRequest(method, ctrlBase+p, rd)
	req.Header.Set("Authorization", "Bearer "+ctrlKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := &http.Client{Timeout: 25 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(resp.Body)
	return b, resp.StatusCode, rerr
}

func ctrl(method, p string, body []byte) ([]byte, error) {
	b, _, err := ctrlCode(method, p, body)
	return b, err
}

type byteReader struct{ b []byte }

func (r *byteReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// reloadCore 优先让 mihomo 原地热加载配置（PUT /configs）。
// 重启进程会断开所有既有连接、让节点健康表全部作废，用户看到的就是
// "一测速/一更新网络就断一下，测好的节点全被换掉"。只有热加载被拒
// （核心版本过旧或配置语法错）才回退到重启进程。
func reloadCore() {
	body := []byte(`{"path":` + strconv.Quote(pth("config.yaml")) + `,"force":true}`)
	_, code, err := ctrlCode("PUT", "/configs", body)
	// 只看状态码不够：mihomo 对合法请求一律回 204，是否真的重建由内部流程决定。
	// 用内核实际持有的节点集做一次确认，结果不一致就重启，避免"重建成功、
	// 内核还在跑旧配置"——那样池子指向的节点在配置里根本不存在。
	if err == nil && code >= 200 && code < 300 && coreApplied() {
		logf("core hot reload ok (code=%d)", code)
		// 热加载生效 = 内核接受了这份配置，同步刷新 good 副本。
		// 不刷的话二级回退会拿到一份早就过期的配置（节点名都对不上）。
		if b, e := os.ReadFile(pth("config.yaml")); e == nil && len(b) > 0 {
			os.WriteFile(pth(coreGoodPath), b, 0644)
		}
		return
	}
	logf("core hot reload ineffective (code=%d err=%v) -> restart", code, err)
	restartCore()
}

// coreApplied 内核当前持有的节点集是否与配置文件一致。
// 配置文件里的节点名必须全部出现在 /proxies 里，缺一个就说明还在跑旧配置。
// 之所以用"覆盖"而不是"相等"：/proxies 里还有 DIRECT/REJECT 和分组，
// 它们本来就不在 proxies 列表里。
func coreApplied() bool {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return false
	}
	var cfg struct {
		Proxies []struct {
			Name string `yaml:"name"`
		} `yaml:"proxies"`
	}
	if yaml.Unmarshal(b, &cfg) != nil || len(cfg.Proxies) == 0 {
		return false
	}
	want := make(map[string]bool, len(cfg.Proxies))
	for _, p := range cfg.Proxies {
		want[p.Name] = true
	}
	body, _, err := ctrlCode("GET", "/proxies", nil)
	if err != nil {
		return false
	}
	var resp struct {
		Proxies map[string]json.RawMessage `json:"proxies"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	hit := 0
	for n := range resp.Proxies {
		if want[n] {
			hit++
		}
	}
	return hit == len(want)
}

// restartCore 统一走三级启动：正常配置起不来就回退到上次验证过的配置，
// 再不行兜底到最小配置。这样"配置写坏"最多让代理失效，不会让整机断网。
func restartCore() {
	startCoreTiered()
}

// fakeIPFilter 返回不做假 IP 的域名。
//
// fake-ip 的工作方式是：未命中的域名统一解析成 198.18.x.x 交给应用，
// 内核再按规则还原真实目标。规则判定 DIRECT 时，内核会重新解析真实 IP 再连。
//
// 这里只列"不能用假 IP"的域名，不列"要走直连"的域名。曾经有一版把手写的
// 63 项国内域名清单塞进这里，那是补丁式做法：新增站点要人工往清单里加，
// 而清单一旦漏项就复现"连上了却不传数据"——抖音故障就是这么来的。
// 现在兜底规则是 MATCH,AUTO（见 buildRules），除直连名单外一律走代理；
// 哪些算国内由 GEOSITE,cn 与 GEOIP,CN 两层决定，不再靠手写清单猜。
// fake-ip-filter 里的 geosite:cn 是这两层能生效的前提：国内域名必须拿到真实 IP，
// 否则 GEOIP,CN 看到的永远是 198.18.x，判不出属地。
func fakeIPFilter() []string {
	return []string{
		// 局域网与连通性探测：不该进入代理
		"*.lan", "*.local",
		"localhost.ptlogin2.qq.com",
		"+.msftconnecttest.com", "+.msftncsi.com",
		"time.*.com", "ntp.*.com",
		// geosite 的国内分类返回真实 IP：这类域名基本都在国内，假 IP 没有收益
		"geosite:cn",
	}
}

// baseConfig 只放运行参数（端口/DNS/嗅探/规则），节点与分组由调用方传入。
// 从 buildConfig 里抽出来，避免抓取、去重、预筛、生成配置全挤在一个函数里。
func baseConfig(all []map[string]interface{}) map[string]interface{} {
	// 探测组要挂全部节点，名字从最终 proxies 段取，保证与配置里写的一致。
	names := make([]string, 0, len(all))
	for _, p := range all {
		if nm, ok := p["name"].(string); ok && nm != "" {
			names = append(names, nm)
		}
	}
	p := loadPools()
	members := groupMembers(p)
	udpMembers := udpGroupMembers(p)
	groups := buildAccGroup(members)
	if len(udpMembers) > 0 {
		groups = append(groups, buildUDPGroup(udpMembers))
	}
	groups = append(groups, buildProbeGroup(names))
	return map[string]interface{}{
		"mixed-port":          7890,
		"tun":                 tunSection(),
		"allow-lan":           false,
		"tcp-concurrent":      true,
		"unified-delay":       true,
		"mode":                "rule",
		"log-level":           "error",
		"find-process-mode":   "always",
		"external-controller": "127.0.0.1:9090",
		"secret":              ctrlKey,
		"geoip":               true,
		"ipv6":                false,
		"dns": map[string]interface{}{
			"enable":             true,
			"listen":             "127.0.0.1:1053",
			"ipv6":               false,
			"enhanced-mode":      "fake-ip",
			"fake-ip-range":      "198.18.0.1/16",
			"default-nameserver": dnsUpstreams(),
			"fake-ip-filter":     fakeIPFilter(),
			// 明文上游而非 DoH：DoH 要先解析 doh.pub 再握手，一旦这一步出问题
			// 就是全局 DNS 超时（全网断），比"可能被污染"严重得多。
			// 地址跟随当前网络（WiFi 用路由器、移动网用运营商），公网两条兜底。
			"nameserver":        dnsUpstreams(),
			"nameserver-policy": namePolicy(),
		},
		"sniffer": map[string]interface{}{
			"enable":               true,
			"force-dns-mapping":    true,
			"parse-pure-ip":        true,
			"override-destination": true,
			"sniff": map[string]interface{}{
				"HTTP": map[string]interface{}{"ports": []string{"80", "8080-8880"}, "override-destination": true},
				"TLS":  map[string]interface{}{"ports": []string{"443", "8443"}, "override-destination": true},
				"QUIC": map[string]interface{}{"ports": []string{"443", "8443"}},
			},
			"skip-domain": []string{"+.push.apple.com", "Mijia Cloud"},
		},
		"proxies":      all,
		"proxy-groups": groupList(groups),
		// 探测专用口：只让 PROBE 组的流量走这里，主出口 AUTO 不受探测影响。
		"listeners": []interface{}{probeListener()},
		"rule-providers": map[string]interface{}{
			"failed": map[string]interface{}{
				"type": "file", "behavior": "domain",
				"path": "./" + failRules, "interval": 20,
			},
			// 必须是 type: file。http 类型会在内核解析配置阶段就联网拉取，拉不到直接
			// fatal 拒绝启动——而那一刻它只能直连、源站在境外必然失败，等于把整机网络拖垮。
			// 文件存在性由 cnlist.go 的 ensureCNListFile 保证：没有真实名单时写占位条目，
			// 所以这条 provider 与规则链里的 RULE-SET 永远成对。
			"cn-domain": cnListProvider(),
		},
		"rules": buildRulesWith(len(udpMembers) > 0),
	}
}

// tunSection 分应用接管：只有 include-package 里列出的包走 TUN，其余一律不经内核。
//
// 白名单为空时直接把 tun 关掉：mihomo 的 include-package 为空等于「不限制」，
// 开着会把整机流量都吞进内核，与「平时不占流量、需要时才接管」正好相反。
// stack 用 mips：内核自研协议栈，Android 上不依赖系统防火墙放行；
// strict-route 是 Android 下 DNS 劫持真正生效的前提（官方 TUN 文档明确要求）。
func tunSection() map[string]interface{} {
	pkgs := tunPkgsWithDeps()
	if len(pkgs) == 0 {
		return map[string]interface{}{"enable": false}
	}
	return map[string]interface{}{
		"enable":                true,
		"stack":                 "mips",
		"auto-route":            true,
		"auto-detect-interface": true,
		"strict-route":          true,
		"dns-hijack":            []string{"any:53", "tcp://any:53"},
		"include-android-user":  []int{0},
		"include-package":       pkgs,
	}
}

// marshalCfg 序列化整份配置，并给所有字符串标量补上双引号。
// 为什么必须补：公共订阅里的 ss-2022 密码大量是标准 base64，常以 "+" 开头
// （如 +Swuws7mvR4pbA6jXQMD2jNPg0A9xX/Ozu+aHYTMdvg=）。裸标量交给 mihomo
// 的解析器时，这类串会被读成另一个值，整份配置以 "decode key: illegal base64"
// 被拒——内核起不来，guard 退回旧 config.good，用户看到的现象就是"订阅导进去了，
// 节点却没生效"。字符串一律加引号后，值不再依赖解析器的标量习惯。
func marshalCfg(v interface{}) ([]byte, error) {
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return nil, err
	}
	quoteScalars(&n)
	return yaml.Marshal(&n)
}

func quoteScalars(n *yaml.Node) {
	if n == nil {
		return
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!str" && n.Style == 0 {
		n.Style = yaml.DoubleQuotedStyle
	}
	for _, c := range n.Content {
		quoteScalars(c)
	}
}

// ---- 订阅抓取 ----

// subRoute 是一条下载通道：k 是通道编号（落盘记忆用），f 执行抓取。
type subRoute struct {
	k int
	f func() ([]byte, error)
}

// subPull 承载一次构建里的全部订阅抓取。
// 拆出来的原因：原实现在 buildConfig 内用闭包做通道记忆、日期展开、缓存退化，
// 385 行里一半是抓取细节，任何改动都得通读迁移和落盘逻辑。
type subPull struct {
	chanPick int
}

func newSubPull() *subPull { return &subPull{chanPick: loadChanPick()} }

// routes 按优先级列出通道：直连 → 移动网卡 → GitHub 镜像 → 走代理。
func (p *subPull) routes(u string) []subRoute {
	rs := []subRoute{{1, func() ([]byte, error) { return curlGet(u, false) }}}
	// 移动网卡直连：WiFi 被域名级阻断时的实际可用通道
	rs = append(rs, subRoute{4, func() ([]byte, error) { return curlIf(u, "rmnet_data2") }})
	if pu, e := url.Parse(u); e == nil && isGitHubHost(pu.Host) {
		rs = append(rs, subRoute{2, func() ([]byte, error) { return curlGet("https://ghfast.top/"+u, false) }})
	}
	rs = append(rs, subRoute{3, func() ([]byte, error) { return curlGet(u, true) }})
	return rs
}

// one 拉一条地址：404 缓存 → 本地缓存 → 上次命中的通道 → 全通道轮询。
func (p *subPull) one(u string) ([]byte, error) {
	if missCached(u) {
		return nil, fmt.Errorf("404 cached")
	}
	// 缓存优先：本机出网被阻断时这是唯一可靠来源。
	if cp := subCachePath(u); cp != "" {
		if fi, err := os.Stat(cp); err == nil && time.Since(fi.ModTime()) < subCacheTTL {
			if b, err := os.ReadFile(cp); err == nil && len(b) > 200 {
				return b, nil
			}
		}
	}
	routes := p.routes(u)
	if p.chanPick != 0 {
		for _, r := range routes {
			if r.k != p.chanPick {
				continue
			}
			b, err := r.f()
			if err == nil {
				return b, nil
			}
			if isNotExist(err) {
				markMiss(u)
				return nil, err
			}
			p.chanPick = 0
			break
		}
	}
	var lastErr error
	for _, r := range routes {
		b, err := r.f()
		if err == nil {
			p.chanPick = r.k
			saveChanPick(r.k)
			return b, nil
		}
		if isNotExist(err) {
			markMiss(u)
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// pull 在 one 外层展开 {DATE}：今天→昨天→前天依次尝试。
func (p *subPull) pull(u string) ([]byte, error) {
	var lastErr error
	for _, cu := range expandDateURL(u) {
		b, err := p.one(cu)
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
func (p *subPull) fetch(s Sub) ([]map[string]interface{}, error) {
	// 手动导入的节点不来自网络：没有 URL 可拉，直接返回入库时的解析结果。
	// 这条必须在最前面，否则空 URL 会走 pull 失败，用户的节点每次重建都掉一次。
	if s.Kind == subKindManual {
		if len(s.Proxies) == 0 {
			return nil, fmt.Errorf("手动节点为空")
		}
		return s.Proxies, nil
	}
	if isDaily(s) {
		return p.fetchDaily(s)
	}
	// 缓存还新：直接用，不重复下载（重复建配置是常态，别再打 CDN）。
	if b, ok := readSubCacheFresh(s.URL); ok {
		if ps, perr := parseProxies(b); perr == nil && len(ps) > 0 {
			return ps, nil
		}
	}
	b, err := p.pull(s.URL)
	if err != nil {
		// 网络挂了但本地有旧缓存：用旧的，总比整条订阅丢失强
		if bb, ok := readSubCacheAny(s.URL); ok {
			if ps, perr := parseProxies(bb); perr == nil && len(ps) > 0 {
				return ps, nil
			}
		}
		return nil, fmt.Errorf("下载失败")
	}
	ps, perr := parseProxies(b)
	if perr != nil {
		return nil, fmt.Errorf("格式不支持")
	}
	saveSubCache(s.URL, b) // 下次 45 分钟内直接复用
	return ps, nil
}

// fetchDaily 合并最近 dailyKeepDays 天的快照。
// 上游带 {DATE} 的按日期取文件；只覆盖同一文件的由模块自己每天存一份。
func (p *subPull) fetchDaily(s Sub) ([]map[string]interface{}, error) {
	var snaps []daySnap
	if hasDateToken(s.URL) {
		// 上游按日期发新文件：四种占位各按原风格展开，有缓存读缓存，没有就联网拉。
		for d := 0; d < dailyKeepDays; d++ {
			cu := dateURLAt(s.URL, d)
			b, ok := readSubCacheAny(cu)
			if !ok {
				if bb, e := p.one(cu); e == nil {
					saveSubCache(cu, bb)
					b, ok = bb, true
				}
			}
			if ok {
				snaps = append(snaps, daySnap{day: d, body: b})
			}
		}
	} else {
		// 上游覆盖同一个文件：模块自己每天存一份快照，累积到 dailyKeepDays 天合并。
		// 只有今天允许联网拉，历史日期只读已存快照（过去的内容拉不回来）。
		for d := 0; d < dailyKeepDays; d++ {
			cp := subCacheDay(s.URL, d)
			b, e := os.ReadFile(cp)
			if e != nil || len(b) < 200 {
				if d != 0 {
					continue
				}
				bb, e2 := p.one(s.URL)
				if e2 != nil {
					continue
				}
				// 日快照写盘失败不影响本次构建（内存里已有内容），
				// 但第二天合并会少一天，必须留下痕迹。
				if err := os.MkdirAll(filepath.Dir(cp), 0755); err != nil {
					logf("daily snap: 建目录失败: %v", err)
				} else if err := writeFileAtomic(cp, bb, 0644); err != nil {
					logf("daily snap: 写快照失败: %v", err)
				}
				b = bb
			}
			snaps = append(snaps, daySnap{day: d, body: b, file: cp})
		}
	}
	psAll := mergeDaily(s.Name, snaps)
	if len(psAll) == 0 {
		return nil, fmt.Errorf("下载失败")
	}
	return psAll, nil
}

// subRes 是一条订阅的抓取结果。err 的三个特殊值：
// __skip__ 已禁用、__pending__ 未处理、其余为真实错误信息。
type subRes struct {
	idx int
	ps  []map[string]interface{}
	err string
}

// fetchAll 按域名分桶：桶内串行、桶间最多 3 路并行。
// 同一域名同一秒打多个连接会被 CDN 判成抓取并限流/断连，
// 表现就是"全部下载失败 → 节点归零"。
func (p *subPull) fetchAll(subs []Sub) []subRes {
	got := make([]subRes, len(subs))
	for i := range subs {
		got[i] = subRes{idx: i, err: "__pending__"}
	}
	buckets, order := bucketByHost(subs)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for _, h := range order {
		wg.Add(1)
		go func(h string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			for _, i := range buckets[h] {
				ps, err := p.fetch(subs[i])
				if err != nil {
					got[i] = subRes{idx: i, err: err.Error()}
				} else {
					got[i] = subRes{idx: i, ps: ps}
				}
				time.Sleep(400 * time.Millisecond)
			}
		}(h)
	}
	wg.Wait()
	// 禁用的订阅不进分桶，必须显式标记，否则会以 __pending__ 混进失败清单。
	for i := range subs {
		if subs[i].Disabled {
			got[i] = subRes{idx: i, err: "__skip__"}
		}
	}
	return got
}

// bucketByHost 按域名分组，order 保持首次出现顺序。
func bucketByHost(subs []Sub) (map[string][]int, []string) {
	buckets := map[string][]int{}
	var order []string
	for i, s := range subs {
		if s.Disabled {
			continue
		}
		host := ""
		if pu, e := url.Parse(flatDateTokens(s.URL)); e == nil {
			host = pu.Host
		}
		if _, ok := buckets[host]; !ok {
			order = append(order, host)
		}
		buckets[host] = append(buckets[host], i)
	}
	return buckets, order
}

// collect 把抓取结果写回订阅状态，按配额去重汇总候选。
// 每条订阅最多 quota 个候选：不设配额时大源（2000+）会把预筛拖到十几分钟，
// 小源则完全进不来。
//
// 同时返回 src：每个候选节点来自哪条订阅。预筛靠它按订阅分名额，
// 不再让排在前面的订阅把探测名额吃光。
func collect(st *Store, got []subRes) (all []map[string]interface{}, src []int, failed []string) {
	seen := map[string]bool{}
	hostCap := map[string]int{}
	for i := range st.Subs {
		r := got[i]
		if r.err == "__skip__" {
			st.Subs[i].Err = ""
			continue
		}
		if r.err != "" || r.ps == nil {
			if r.err != "" && r.err != "__pending__" {
				st.Subs[i].Err = r.err
			} else {
				st.Subs[i].Err = "无节点"
			}
			failed = append(failed, st.Subs[i].Name)
			continue
		}
		st.Subs[i].Err = ""
		st.Subs[i].Count = len(r.ps)
		st.Subs[i].Nodes = toSubNodes(r.ps)
		// 手动节点没有"更新"这个概念：时间留在导入那一刻，重建不该把它刷成现在。
		if st.Subs[i].Kind != subKindManual {
			st.Subs[i].Updated = ts("01-02 15:04")
		}
		// 配额必须大于单源的实际节点量，否则大源会被截断在配额处：
		// 实测 ermaozi 有 400 台，截到 120 就把后面那批可用节点整段丢掉了，
		// 重建后池里可用从 17 掉到 4。这里按"整源收进来、预筛再筛"的思路放宽。
		quota := 300
		// 每日文件型订阅是多天合并，配额再放宽一档
		if isDaily(st.Subs[i]) {
			quota = 400
		}
		cnt := 0
		for _, p := range r.ps {
			if cnt >= quota {
				break
			}
			if !nodeAcceptable(p) {
				continue
			}
			// 同机同端口最多留 3 份不同凭据：救回被旧键误判丢弃的好配置，
			// 又不让一台机器刷出几十条候选把测速预算吃光。
			host := fmt.Sprintf("%v:%v", p["server"], p["port"])
			if hostCap[host] >= 3 {
				continue
			}
			k := nodeFingerprint(p)
			if seen[k] {
				continue
			}
			seen[k] = true
			hostCap[host]++
			all = append(all, p)
			src = append(src, i)
			cnt++
		}
	}
	return all, src, failed
}

// prescreen 用 TCP 握手筛掉死节点，再按时段偏好与延迟排序、截断到上限。
//
// 当死节点跳过，排在前面的订阅（节点最多）会把名额吃满，后面的订阅一个都探不到，
// 新加的源永远 0 存活——"加了源也没用"的根在这里。现在先把名额均分给每条订阅，
// 组内按协议偏好排序，跨订阅轮转发枪，任何一家都不会被别家挤掉。
//
// 按协议分派：TCP 系做握手；UDP 系（QUIC）直接放行，交给真实连接与吞吐
// 测速判定。用 TCP 去筛 UDP 协议是口径错误，会把整类节点判死。

// assignNodeNames 按位置重新编号。编号是槽位身份，不做任何跨编号搬运：
// 仍在本轮编号表里的槽位保留其测量与池位，越界的编号一律裁掉。
func assignNodeNames(all []map[string]interface{}) []string {
	names := make([]string, 0, len(all))
	keep := make(map[string]bool, len(all))
	for i, p := range all {
		n := fmt.Sprintf("n%04d", i)
		p["name"] = n
		names = append(names, n)
		keep[n] = true
	}
	// 只清理越界槽位：防止池/手选指向一个本轮已经不存在的编号。
	speedKeepOnly(keep)
	return names
}

// buildConfig 重建配置。编排：抓取 → 汇总 → 预筛 → 编号迁移 → 落盘 → 事务验证。
func buildConfig() (int, []string, error) {
	// 每次生成配置前确认名单文件在位。这是内核能否启动的前置条件，
	// 不能依赖"上次启动时写过"——中途被清理掉也一样要能起得来。
	ensureCNListFile()
	st := loadStore()
	p := newSubPull()

	tPull := time.Now()
	got := p.fetchAll(st.Subs)
	okN := 0
	for _, r := range got {
		if r.err == "" && len(r.ps) > 0 {
			okN++
		}
	}
	logf("build: 拉订阅 %.1fs，成功 %d/%d", time.Since(tPull).Seconds(), okN, len(st.Subs))

	all, _, failed := collect(&st, got)
	if len(all) == 0 {
		storeApply(func(dst *Store) { mergeSubsMeta(dst, st) })
		return 0, failed, fmt.Errorf("没有可用节点，保留原配置")
	}

	// 预筛已整段删除：不再做 TCP 握手筛查，全量节点直接进配置，
	// 能不能用只由四站吞吐样本决定。
	logf("build: 节点 %d（无预筛）", len(all))
	if len(all) == 0 {
		storeApply(func(dst *Store) { mergeSubsMeta(dst, st) })
		return 0, failed, fmt.Errorf("节点端口全不可达，保留原配置")
	}

	// 编号即槽位身份：assignNodeNames 会重排编号并裁掉越界槽位（有副作用，
	// 返回值是名单，出口组不再依赖它——组员由池首选段决定）。
	assignNodeNames(all)
	logf("build: 节点 %d 个，编号按槽位重排", len(all))

	cfg := baseConfig(all)
	out, err := marshalCfg(cfg)
	if err != nil {
		return 0, failed, err
	}
	snap, snapErr := snapBegin("build")
	if err := writeFileAtomic(pth("config.yaml"), out, 0644); err != nil {
		return 0, failed, err
	}
	// 只把本次拉取的结果合并进最新 store：健康度、去重数、可用数都是矩阵写的，
	// 重建配置时不能拿旧快照把它们整段盖掉。
	storeApply(func(dst *Store) {
		for i := range dst.Subs {
			if i >= len(st.Subs) || dst.Subs[i].ID != st.Subs[i].ID {
				continue
			}
			dst.Subs[i].Count = st.Subs[i].Count
			dst.Subs[i].Err = st.Subs[i].Err
			dst.Subs[i].Nodes = st.Subs[i].Nodes
			dst.Subs[i].Updated = st.Subs[i].Updated
		}
	})
	reloadCore()
	// 构建同样走事务验证：配置读不回来或核心起不来就退回构建前的状态
	if verr := txnVerify(); verr != nil {
		logf("build verify failed: %v -> rollback", verr)
		if snapErr == nil {
			snapRollback(snap)
		}
		reloadCore()
		return 0, failed, verr
	}
	return len(all), failed, nil
}

func isNodeName(s string) bool {
	if len(s) < 5 || s[0] != 'n' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func listNodes() []string {
	b, err := ctrl("GET", "/proxies", nil)
	if err != nil {
		return nil
	}
	var m struct {
		Proxies map[string]interface{} `json:"proxies"`
	}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	out := make([]string, 0, len(m.Proxies))
	for k := range m.Proxies {
		if isNodeName(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// nodeListTTL 页面轮询复用节点名单的缓存窗口。
//
// /proxies 实测 231KB、单次十几毫秒；页面 5 秒轮询一次，一天要解析近两万次，
// 而"节点名单"在这十几秒里几乎不可能变。这层缓存只服务给人看的计数，
// 池下发与测速这些决策路径仍然直接调 listNodes，不吃这层缓存。
// listNodes 失败时返回 nil，这里不缓存 nil，避免核心短暂不可答时把空名单钉住。
const nodeListTTL = 15 * time.Second

var (
	nodeListMu  sync.Mutex
	nodeListVal []string
	nodeListAt  time.Time
)

func nodesCached() []string {
	nodeListMu.Lock()
	defer nodeListMu.Unlock()
	if nodeListVal != nil && time.Since(nodeListAt) < nodeListTTL {
		return nodeListVal
	}
	v := listNodes()
	if v == nil {
		return nil
	}
	nodeListVal, nodeListAt = v, time.Now()
	return v
}

// 节点名 -> server:port，从 config.yaml 读，按文件修改时间缓存。
// 全量测速先用它对端口做一次 TCP 预筛，端口都不通的节点不用再白等 5 个 URL。
var (
	epMu  sync.Mutex
	epAt  time.Time
	epMap = map[string]string{}
)

func currentNode() (string, int) {
	b, err := ctrl("GET", "/proxies/"+accGroup, nil)
	if err != nil {
		return "", 0
	}
	var p map[string]interface{}
	if json.Unmarshal(b, &p) != nil {
		return "", 0
	}
	now, _ := p["now"].(string)
	if now == "" {
		return "", 0
	}
	if b2, err := ctrl("GET", "/proxies/"+url.PathEscape(now), nil); err == nil {
		var n map[string]interface{}
		if json.Unmarshal(b2, &n) == nil {
			if hs, ok := n["history"].([]interface{}); ok && len(hs) > 0 {
				if m, ok := hs[len(hs)-1].(map[string]interface{}); ok {
					if d, ok := m["delay"].(float64); ok {
						return now, int(d)
					}
				}
			}
		}
	}
	return now, 0
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func stateHandler(w http.ResponseWriter, r *http.Request) {
	markAppOpen()
	st := loadStore()
	nodes := nodesCached()
	cur, delay := currentNode()
	liveTS := ""

	probeMu.Lock()
	tk := probeTokens
	probeMu.Unlock()

	failMu.Lock()
	fd := len(failSet)
	failMu.Unlock()

	rv := map[string]interface{}{
		"on":    false,
		"stage": "",
		"msg":   "",
		"start": "",
		"end":   "",
		"done":  int(atomic.LoadInt32(&mxDone)),
		"total": int(atomic.LoadInt32(&mxTotal)),
	}

	p := loadPools()
	liveCnt, liveAtTxt := liveStats()
	nodeq, siteOk, siteMeta := siteSnapshot(p)
	// 订阅节点明细单独走 /api/subnodes，state 只带计数，避免每次轮询都传几百条节点。
	// 订阅卡的计数按当前样本现算：矩阵回写的 s.Alive 是那一刻的快照，
	// 直接拿来显示会让早就失效的节点继续挂在"可用"上。
	cfgSet, spName := cfgNodeSet()
	subsLite := subLiveCounts(st, cfgSet, spName)
	writeJSON(w, map[string]interface{}{
		// running 是"真实在出网"的唯一判定：总开关关掉（run/disabled 在位）
		// 就是停用，节点表非空不代表在跑。以前只判 len(nodes)>0，订阅有几百条
		// 就永远为真，页面绿灯在关闭态下照样亮，这就是"显示开着但打不开"的由来。
		"running": !disabledNow() && len(nodes) > 0,
		// 测速轨迹与实时进度：页面"最近动态"和标题旁的进度靠这两个字段，
		// 以前一个都没有，点测速后页面上什么都看不到。
		"rvlog":     mxLogList(),
		"mx":        mxState(),
		"current":   cur,
		"delay":     delay,
		"total":     len(nodes),
		"subs":      subsLite,
		"live_at":   liveTS,
		"auto":      map[string]interface{}{"on": st.AutoUp, "hours": st.Hours, "last": st.LastRun},
		"sleep":     powStageOf() != "active",
		"stage":     powStageOf(),
		"stage_sec": powStageSec(),
		"revive":    rv,
		"probe": map[string]interface{}{
			"rate":   probeBaseRate,
			"tokens": int(tk*100) / 100,
			"burst":  probeBurst,
		},
		"cool": map[string]interface{}{
			"count": 0,
			"nodes": []string{},
		},
		"pools":     poolCounts(p),
		"pool_list": poolLists(p),
		// 池子最近一次真正落盘调整（修剪/补位）的时间：没有调整时保持旧值。
		// 页面用它证明"池在动"，而不是拿可用节点数当池子是否新鲜的判据。
		"pool_apply": p.LastApply,
		// 每池按选路内核排好的顺序、每个节点的档位与实测吞吐：
		// 页面直接照这个显示，不再自己按延迟排。
		"rank":       poolRank(p),
		"pool_probe": poolProbeList(p),
		// 按站跟切：当前判定在用哪个站、最近窗口各站流量
		"follow": siteFollowState(),
		"nodeq":  nodeq,
		// 每池当前节点的实测速率（KB/s）与覆盖线路数：选路质量直接可见
		"speed": poolSpeed(p),
		"lines": poolLineN(p),
		"route": routeState(),
		// 各站点最后一次实测可用的节点清单（不看保鲜期）：用来区分"可用但没进池"和"真的不通"
		"site_ok": siteOk,
		// 每站最近样本时间与新鲜度：页面据此把灯显示为 通 / 未测 / 断
		"site_meta": siteMeta,
		// 订阅三层总账与"能通"名单：页面用它把
		// "条目 → 去重入表 → 能通 → 达标 → 入池"一次说清，
		// 不再让每条订阅各报一个数、再让人去猜为什么加起来对不上。
		"substat": subStatOf(subsLite),
		// 存活只认保鲜期内的实测结论，时间取最近一次采样；订阅检查留下的快照不再参与显示。
		"live":  map[string]interface{}{"count": liveCnt, "at": liveAtTxt},
		"guard": guardStat(),
		// 设备与省电状态：页面要能直接回答"为什么现在没在测速"。
		// policy 是给人看的一句话（空串表示正在正常测），net 用来渲染
		// "Wi-Fi / 移动数据"，power 是此刻的档位。
		"net":    powerNow().Net,
		"power":  powerStat(),
		"policy": bwHoldReason(),
		"budget": budgetStat(),
		"cfg":    settingsStat(),
		"fail":   map[string]interface{}{"domain": fd},
		// 本进程启动时刻。客户端用它判断"手上的数据是不是旧进程的"，
		// 部署新二进制后进程重启，这个值就变，客户端据此刷新，避免显示升级前的旧数据。
		"ui_boot": uiBoot,
	})
}

// 手动把某个分组切到指定节点。只允许池内或共享池内的节点，
// 避免 UI 把全网任意节点写进分组后直接用不了。
func connHandler(w http.ResponseWriter, r *http.Request) {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		// 以前这里回纯文本 500，页面 c.conn 直接 undefined 报错。
		// 统一回 JSON：页面显示"核心未响应"而不是崩在渲染里。
		writeJSON(w, map[string]interface{}{
			"ok": false, "msg": "核心未响应", "total": 0, "dl": 0, "ul": 0,
			"conn": []map[string]interface{}{},
		})
		return
	}
	var raw struct {
		DownloadTotal int64 `json:"downloadTotal"`
		UploadTotal   int64 `json:"uploadTotal"`
		Connections   []struct {
			ID       string `json:"id"`
			Start    string `json:"start"`
			Metadata struct {
				Process   string `json:"process"`
				Host      string `json:"host"`
				SniffHost string `json:"sniffHost"`
				DestIP    string `json:"destinationIP"`
				DestPort  string `json:"destinationPort"`
				UID       int    `json:"uid"`
			} `json:"metadata"`
			Chains   []string `json:"chains"`
			Rule     string   `json:"rule"`
			Download int64    `json:"download"`
			Upload   int64    `json:"upload"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	out := make([]map[string]interface{}, 0, len(raw.Connections))
	for _, c := range raw.Connections {
		h := c.Metadata.SniffHost
		if h == "" {
			h = c.Metadata.Host
		}
		node := ""
		proxy := false
		for _, ch := range c.Chains {
			if isNodeName(ch) {
				node = ch
				proxy = true
			}
		}
		out = append(out, map[string]interface{}{
			"id":    c.ID,
			"start": c.Start,
			"proc":  c.Metadata.Process,
			"host":  h,
			"dest":  c.Metadata.DestIP + ":" + c.Metadata.DestPort,
			"chain": strings.Join(c.Chains, ">"),
			"node":  node,
			"proxy": proxy,
			"rule":  c.Rule,
			"kb":    (c.Download + c.Upload) / 1024,
		})
	}
	// 新连接排在前面：日志按出现顺序追加，前端不必自己再排
	sort.Slice(out, func(i, j int) bool {
		return out[i]["start"].(string) > out[j]["start"].(string)
	})
	if len(out) > 60 {
		out = out[:60]
	}
	writeJSON(w, map[string]interface{}{"total": len(raw.Connections), "dl": raw.DownloadTotal, "ul": raw.UploadTotal, "conn": out})
}

// 单条订阅重新拉取。异步执行，且网络下载在锁外，避免把 UI 轮询和删除请求一起堵死。
func refreshSub(id string) {
	mu.Lock()
	var target string
	st := loadStore()
	for i := range st.Subs {
		if st.Subs[i].ID == id {
			target = st.Subs[i].URL
			break
		}
	}
	mu.Unlock()
	if target == "" {
		return
	}
	// 与构建走同一条抓取路径：同一条订阅，手动刷新和自动构建必须行为一致。
	b, err := newSubPull().pull(target)

	mu.Lock()
	defer mu.Unlock()
	for _, s := range loadStore().Subs {
		if s.ID != id {
			continue
		}
		storeApply(func(dst *Store) {
			if err != nil {
				mergeSubOne(dst, id, err, nil)
				return
			}
			if ps, perr := parseProxies(b); perr != nil || len(ps) == 0 {
				mergeSubOne(dst, id, fmt.Errorf("格式不支持"), nil)
				return
			} else {
				mergeSubOne(dst, id, nil, ps)
			}
		})
		return
	}
}

func subHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Op   string `json:"op"`
		ID   string `json:"id"`
		URL  string `json:"url"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	st := loadStore()
	switch req.Op {
	case "add":
		if strings.TrimSpace(req.URL) == "" {
			http.Error(w, "empty url", 400)
			return
		}
		// 入库前统一整形：定类 + 每日源日期折叠。去重必须拿整形后的地址比，
		// 否则用户把同一条源今天的日期改一下再填一次，会被当成两条不同的订阅。
		kind, subURL, folded := prepareSub(req.Kind, req.URL)
		for _, s := range st.Subs {
			if s.URL == subURL {
				writeJSON(w, map[string]interface{}{"ok": true, "dup": true, "id": s.ID, "kind": s.Kind})
				return
			}
		}
		id := fmt.Sprintf("s%d", time.Now().UnixNano())
		name := req.Name
		if name == "" {
			if u, err := url.Parse(subURL); err == nil {
				name = u.Host
			} else {
				name = "订阅"
			}
		}
		storeApply(func(dst *Store) {
			dst.Subs = append(dst.Subs, Sub{ID: id, Name: name, URL: subURL, Kind: kind})
		})
		go refreshSub(id)
		writeJSON(w, map[string]interface{}{"ok": true, "id": id, "kind": kind, "folded": folded})
		return
	case "refresh":
		writeJSON(w, map[string]interface{}{"ok": true})
		go refreshSub(req.ID)
		return
	case "del":
		storeApply(func(dst *Store) {
			out := dst.Subs[:0]
			for _, s := range dst.Subs {
				if s.ID != req.ID {
					out = append(out, s)
				}
			}
			dst.Subs = out
		})
		// 删掉的来源必须立刻从配置里退场：它拉过的节点还挂在 config 里的话，
		// 会继续占槽位直到下一次全量重建。这里只重建配置，不跑矩阵测速。
		go func() {
			mu.Lock()
			_, _, err := buildConfig()
			mu.Unlock()
			if err != nil {
				logf("sub del: 重建失败 %v（保留原配置）", err)
				return
			}
			logf("sub del: 已按剩余来源重建配置")
		}()
	case "ren":
		storeApply(func(dst *Store) {
			for i := range dst.Subs {
				if dst.Subs[i].ID == req.ID {
					if n := strings.TrimSpace(req.Name); n != "" {
						dst.Subs[i].Name = n
					}
				}
			}
		})
	case "upd":
		if u := strings.TrimSpace(req.URL); u != "" {
			storeApply(func(dst *Store) {
				for i := range dst.Subs {
					if dst.Subs[i].ID == req.ID {
						dst.Subs[i].URL = u
						dst.Subs[i].Err = ""
					}
				}
			})
			go refreshSub(req.ID)
		}
	case "off", "on":
		storeApply(func(dst *Store) {
			for i := range dst.Subs {
				if dst.Subs[i].ID == req.ID {
					dst.Subs[i].Disabled = req.Op == "off"
					if req.Op == "on" {
						dst.Subs[i].Err = ""
					}
				}
			}
		})
	case "cleanzombie":
		// 只清被标记的，不碰用户还没确认的
		storeApply(func(dst *Store) {
			out := dst.Subs[:0]
			for _, s := range dst.Subs {
				if !s.Zombie {
					out = append(out, s)
				}
			}
			dst.Subs = out
		})
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

// subNodesHandler 返回单条订阅自己拉到的节点明细，供设置面板展示。
func subNodesHandler(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	st := loadStore()
	for _, s := range st.Subs {
		if s.ID == id {
			out := s.Nodes
			if out == nil {
				out = []SubNode{}
			}
			writeJSON(w, map[string]interface{}{"ok": true, "count": len(out), "nodes": out, "updated": s.Updated, "err": s.Err})
			return
		}
	}
	writeJSON(w, map[string]interface{}{"ok": false, "nodes": []SubNode{}})
}

func buildHandler(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	total, failed, err := buildConfig()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "total": total, "failed": failed})
	go afterBuild()
}

// MatrixRow 全量矩阵的一行：四站，与 poolStations 逐位对应。
// YouTube 是独立健康列：它跟随 gg 开关，但不再复用 gg 的样本。
type MatrixRow struct {
	Name string `json:"name"`
	GG   int    `json:"gg"`
	YT   int    `json:"yt"`
	TG   int    `json:"tg"`
	GH   int    `json:"gh"`
}

// 最近一次全量矩阵结果。池子是有限的，节点大面积失效时池内会全死，
// 必须能从这一刻的全网活节点里扩池，否则切换器永远切不出去。

var (
	probeMu     sync.Mutex
	probeTokens float64
	probeLast   = time.Now()
)

const (
	probeBaseRate   = 6.0              // 令牌桶基础速率：每秒 6 个探测请求
	probeBurst      = 12.0             // 突发上限
	probeMatrixRate = 4.0              // 必须拿到结论的档位固定 4/s：更低只是排队，不会更安全
	probeMaxWait    = 12 * time.Second // 单个探测最多等令牌 12 秒。3 秒会让排队中的请求被大批判死（假阴性），
	// 限速本身不变（仍 6/s），只是允许请求多等一会儿，不增加对节点的压力

	// dailyKeepDays 每日文件型订阅的合并保留天数。
	// 上游每天发一份，5 天足够覆盖偶发断更（断 1~2 天仍有老节点兜底），
	// 又不会把过期节点留太久。
	dailyKeepDays = 5
)

// probeBudgetMode 令牌桶档位。同一时刻只有一个探测源在打，档位只决定"速率与退避"。
//
// 以前是给每个调用方各开一个 bool，各自在 probeGate 里
// 叠一个 if——几个标志互相不知道对方存在，谁先置位谁生效，顺序一变速率就变。
// 现在收成一个档位：所有"必须拿到结论"的路径都写 probeBudgetMust，一处判断。
type probeBudgetMode int32

const (
	probeBudgetNormal probeBudgetMode = iota // 日常巡检：6/s + 失败退避
	probeBudgetMust                          // 必须拿到结论：4/s + 不吃退避
)

// probeBudgetActive 当前档位，0 = 日常。
//
// 为什么要 probeBudgetMust：池内复核是"判死与补位"的唯一证据来源。节点大面死亡时
// 失败率必然高，退避会把速率压到 1/s，一轮 2 条 × 4 站都测不完，wrote=0 不作结论，
// Bad 计数永远推不到第二轮——池冻结在旧结论里：坏线退不掉、好线补不进。
// 这不是放宽限速：池内复核只有池大小 × 4 个请求，比全量矩阵小一个量级。
var probeBudgetActive int32

func probeBudget() float64 {
	if probeBudgetMode(atomic.LoadInt32(&probeBudgetActive)) == probeBudgetMust {
		return probeMatrixRate
	}
	return probeBaseRate
}

func probeGate() bool {
	deadline := time.Now().Add(probeMaxWait)
	for {
		rate := probeBudget()
		probeMu.Lock()
		now := time.Now()
		probeTokens += now.Sub(probeLast).Seconds() * rate
		if probeTokens > probeBurst {
			probeTokens = probeBurst
		}
		probeLast = now
		if probeTokens >= 1 {
			probeTokens--
			probeMu.Unlock()
			return true
		}
		probeMu.Unlock()
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 矩阵探测是全模块最重的操作（全量节点 × 4 目标，受令牌桶限速约 200 秒起）。
// 必须有结果缓存 + 并发合并：否则 UI 刷新、开机 apply、切换器同时要数据时会重复跑，
// 互相拖死并让手机长时间高负载。
var (
	mxMu sync.Mutex
	// 是否有测速在跑由 matrixBusy（probe.go）判定：旧的 mxRunning 布尔只读不写，
	// 永远 false，已删除，避免再拿它当闸门。
	mxLast   []MatrixRow
	mxLastAt time.Time

	// 全量测速进度，供“一键重拉并测速”按钮显示
	mxDone  int32
	mxTotal int32
)

// 连续多少轮全量矩阵一个节点都出不去，才在 UI 上打僵尸标记。
// 免费源抖动大，单轮为 0 很常见（上游轮换、限速排队），一轮就标会误伤。
const badMarkRounds = 2

// subHealthSync 把一轮全量矩阵的结果回写到每条订阅上。
//
// 口径在这里一次定死，页面不再各自推算：
//
//	Uniq   —— 本订阅去重后真正进入节点表的节点。server:port 归"第一个收录它"的订阅，
//	          同一条订阅内部重复的地址也只算一台。
//	Alive  —— Uniq 中五站至少一站能通的条数。所有订阅的 Alive 之和 = 可归属的能通节点数，
//	          订阅卡上的可用加起来必须等于总账里的这个数。
//	Shared —— 本订阅收录、归属在别家、同样能通的条数。只作参考，不进总数。
//
// 能通与达标是两件事：能通=五站任一拿到过正延迟；达标=综合分够、能当出口。
//
// 写盘走 storeApply：矩阵结果必须落在"最新一份 store"上，不能被别的写路径用旧快照覆盖。
func subHealthSync(rows []MatrixRow) {
	if len(rows) == 0 {
		return
	}
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return
	}
	var cfg map[string]interface{}
	if yaml.Unmarshal(b, &cfg) != nil {
		return
	}
	nodeKey := map[string]string{}
	cfgSet := map[string]bool{}
	if ps, ok := cfg["proxies"].([]interface{}); ok {
		for _, p := range ps {
			m, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			sp := fmt.Sprintf("%v:%v", m["server"], m["port"])
			nodeKey[fmt.Sprint(m["name"])] = sp
			cfgSet[sp] = true
		}
	}

	avail := map[string]bool{}
	tested := map[string]bool{}
	liveNames := make([]string, 0, len(rows))
	snap := speedSnapshot()
	for _, r := range rows {
		sp, ok := nodeKey[r.Name]
		if !ok {
			continue
		}
		// 能连上就算可用：Cover 要求测出吞吐，而 YouTube 的 204 只有几十字节，
		// 拿它判死会把"能连但量不出带宽"的线全打成不可用。
		if statOf(snap, r.Name).Reach > 0 {
			avail[sp] = true
			liveNames = append(liveNames, r.Name)
		}
		if nodeFresh(snap, r.Name) {
			tested[sp] = true
		}
	}

	// 整轮一条新鲜样本都没有：不改任何订阅账，避免把"没测"记成"死了"。
	if len(tested) == 0 {
		return
	}
	now := ts("01-02 15:04")
	zombies := 0
	storeApply(func(st *Store) {
		owner := map[string]int{}
		for i := range st.Subs {
			for _, n := range st.Subs[i].Nodes {
				sp := fmt.Sprintf("%s:%d", n.Server, n.Port)
				if _, ok := owner[sp]; !ok {
					owner[sp] = i
				}
			}
		}
		for i := range st.Subs {
			s := &st.Subs[i]
			raw := map[string]bool{}
			other := map[string]bool{}
			for _, n := range s.Nodes {
				sp := fmt.Sprintf("%s:%d", n.Server, n.Port)
				if !cfgSet[sp] {
					continue
				}
				raw[sp] = true
				if owner[sp] != i {
					other[sp] = true
				}
			}
			// 可用按"本订阅自己的地址"统计：别人先收录的重复条目，照样算它能用。
			al, sh, tn := 0, 0, 0
			for sp := range raw {
				if !tested[sp] {
					continue
				}
				tn++
				if avail[sp] {
					al++
				}
			}
			for sp := range other {
				if avail[sp] {
					sh++
				}
			}
			s.Uniq = len(raw)
			s.Own = len(raw)
			s.Alive = al
			s.Shared = sh
			s.LastChk = now
			if s.Disabled || s.Err != "" || len(s.Nodes) == 0 {
				continue
			}
			if len(raw) == 0 {
				s.Bad = 0
				s.Zombie = false
				continue
			}
			// 覆盖不足不记账：一轮只测到零头就判"全死"，等于把漏测记成死源。
			need := len(raw)
			if need > 20 {
				need = 20
			}
			need = (need + 1) / 2
			if tn < need {
				continue
			}
			if al == 0 {
				s.Bad++
			} else {
				s.Bad = 0
			}
			s.Zombie = s.Bad >= badMarkRounds
			if s.Zombie {
				zombies++
			}
		}
		st.LiveOK = liveNames
		st.LiveAt = now
	})
	logf("sub health: %d subs, %d zombie, live %d", len(liveNames), zombies, len(liveNames))
}

var (
	cfgSetMu    sync.Mutex
	cfgSetStamp string
	cfgSetVal   map[string]bool
	spNameVal   map[string]string
)

// cfgNodeSet 返回 config.yaml 里真正在表内的节点：server:port 集合与
// server:port → 节点名 的反查表。节点进表时会被改名为 n0000 这样的序号名，
// 订阅里保留的是原始名，所以只能靠 server:port 把两边对上。
// 按文件 mtime+大小缓存，避免页面每两秒轮询都重新解析一遍 yaml。
func cfgNodeSet() (map[string]bool, map[string]string) {
	path := pth("config.yaml")
	stamp := ""
	if fi, err := os.Stat(path); err == nil {
		stamp = fmt.Sprintf("%d-%d", fi.ModTime().UnixNano(), fi.Size())
	}
	cfgSetMu.Lock()
	defer cfgSetMu.Unlock()
	if stamp != "" && stamp == cfgSetStamp && cfgSetVal != nil {
		return cfgSetVal, spNameVal
	}
	cfgSet := map[string]bool{}
	spName := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		var cfg map[string]interface{}
		if yaml.Unmarshal(b, &cfg) == nil {
			if ps, ok := cfg["proxies"].([]interface{}); ok {
				for _, p := range ps {
					m, ok := p.(map[string]interface{})
					if !ok {
						continue
					}
					sp := fmt.Sprintf("%v:%v", m["server"], m["port"])
					cfgSet[sp] = true
					if _, ok := spName[sp]; !ok {
						spName[sp] = fmt.Sprint(m["name"])
					}
				}
			}
		}
	}
	cfgSetStamp, cfgSetVal, spNameVal = stamp, cfgSet, spName
	return cfgSet, spName
}

// subLiveCounts 用当前样本现算每条订阅的去重数、可归属能通数、共享能通数。
//
// 订阅卡上的 alive 不能读全量矩阵回写的旧快照：矩阵可能几小时没跑，
// 快照会让已经失效的节点一直显示"可用"，页面就和真实可用性对不上。
// 这里按 speedTTL 口径现算；矩阵只负责打僵尸标记，不负责给人看的数字。
func subLiveCounts(st Store, cfgSet map[string]bool, spName map[string]string) []Sub {
	out := make([]Sub, 0, len(st.Subs))
	snap := speedSnapshot()
	owner := map[string]int{}
	for i := range st.Subs {
		for _, n := range st.Subs[i].Nodes {
			sp := fmt.Sprintf("%s:%d", n.Server, n.Port)
			if !cfgSet[sp] {
				continue
			}
			if _, ok := owner[sp]; !ok {
				owner[sp] = i
			}
		}
	}
	for i := range st.Subs {
		s := st.Subs[i]
		seen := map[string]bool{}
		mine, shared, mineKnown := 0, 0, 0
		for _, n := range st.Subs[i].Nodes {
			sp := fmt.Sprintf("%s:%d", n.Server, n.Port)
			if !cfgSet[sp] || seen[sp] {
				continue
			}
			seen[sp] = true
			name, ok := spName[sp]
			if !ok {
				continue
			}
			// 能通与否看可达（Reach），不看吞吐（Cover）：公共 socks5 的标尺
			// 经常拉不下来，按吞吐判会把"确实能连出去"的线算成 0 条，
			// 卡片就变成"全部不可用"——这正是用户看到的假象。
			fresh := statOf(snap, name)
			// 同一批节点、同一套站口径，再算一遍不看保鲜期的结论：页面据此
			// 把"测过、现在没复核"显示成待复核，而不是不可用。
			known := statSitesKnown(snap, name, nil)
			// 按本订阅自己的地址记账：同一地址被别家先收录，同样算它能用。
			if fresh.Reach > 0 {
				mine++
			}
			if known.Reach > 0 {
				mineKnown++
			}
			if owner[sp] != i && fresh.Reach > 0 {
				shared++
			}
		}
		s.Uniq = len(seen)
		s.Own = len(seen)
		s.Alive = mine
		s.AliveKnown = mineKnown
		s.Shared = shared
		s.Nodes = nil
		// 手动节点的原文只该留在 store 里给构建用；state 是页面轮询的接口，
		// 把几十条带 uuid 的完整节点塞进去，每次都白扛几百 KB，也把凭证摊到前端。
		s.Proxies = nil
		out = append(out, s)
	}
	return out
}

// subStatOf 汇总订阅层的三个数：条目总数、去重后入表、可归属的能通数。
// 这三个数与每张订阅卡上的 count / uniq / alive 是同一套字段求和，页面不需要自己加。
func subStatOf(subs []Sub) map[string]interface{} {
	entries, uniq, avail, shared, known := 0, 0, 0, 0, 0
	for _, s := range subs {
		entries += s.Count
		uniq += s.Uniq
		avail += s.Alive
		known += s.AliveKnown
		shared += s.Shared
	}
	return map[string]interface{}{
		"entries":     entries,
		"uniq":        uniq,
		"avail":       avail,
		"avail_known": known,
		"shared":      shared,
	}
}

// 全量矩阵实现见 matrix.go（runMatrix）。

func matrixHandler(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	// force=1 供 UI“重测”按钮绕过缓存
	if force {
		mxMu.Lock()
		mxLastAt = time.Time{}
		mxMu.Unlock()
	}
	// 非阻塞：全量矩阵受限速约束要数分钟，页面刷新不能被它挂住，
	// 更不能在已有实例跑的时候再把 UI 请求合并成空数据（会白屏）。
	mxMu.Lock()
	rows := mxLast
	mxMu.Unlock()
	running := mxActive()
	// 只有显式重测才启动全量矩阵。
	// 过期状态，导致每次刷新页面都再触发一轮全量探测：既浪费流量，又构成
	// 实质上的连续快打，有触发上游风控封节点的风险。
	// 开机与首次进入都不再自动探测——节点池已由 applyPoolsFromDisk 从磁盘恢复。
	if !running && force {
		running = true
		go func() {
			if _, err := applyMatrixGuarded(false); err != nil {
				logf("matrix: %v", err)
			}
		}()
	}
	if rows == nil {
		rows = []MatrixRow{}
	}
	// 统计口径与池表、排序完全一致：遍历 poolStations（GG/YT/TG/GH）。
	// 页面若只画三个开关列，这里多出的 yt 计数也不会被消费；
	// 但排序层与矩阵层必须看到同一个四站口径。
	okCnt := make(map[string]int, len(poolStations))
	for _, s := range poolStations {
		okCnt[siteKey[s]] = 0
	}
	snap := speedSnapshot()
	for _, x := range rows {
		for _, s := range poolStations {
			if siteCovered(snap, x.Name, s) {
				okCnt[siteKey[s]]++
			}
		}
	}
	writeJSON(w, map[string]interface{}{"rows": rows, "running": running, "ok": okCnt})
}

// refullHandler 重拉全部订阅 → 重建配置 → 全量测速。异步跑，页面轮询进度。
// 重拉与测速共用 matrixBusy 这一把闸门：重拉期间也不许再点全量，否则两边会
// 对着同一份 pools.json 重排。
func refullHandler(w http.ResponseWriter, r *http.Request) {
	if mxActive() {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "已有测速在跑，等它结束再试"})
		return
	}
	go refullRun()
	writeJSON(w, map[string]interface{}{"ok": true, "msg": "已开始重拉并全量测速"})
}

func refullRun() {
	t0 := time.Now()
	if !matrixBusy.CompareAndSwap(false, true) {
		logf("refull: 已有测速在跑，放弃")
		return
	}
	defer matrixBusy.Store(false)

	mxMu.Lock()
	mxLastAt = time.Time{}
	mxMu.Unlock()
	// 重拉阶段没有逐条进度，先用一个 pull 阶段占住进度条，页面据此显示"重拉订阅中"。
	mxBegin(0, "pull")
	mxNote("正在重拉全部订阅并重建配置")
	defer mxEnd()

	mu.Lock()
	total, failed, err := buildConfig()
	mu.Unlock()
	if err != nil {
		logf("refull: 重拉失败 %v", err)
		return
	}
	if total == 0 {
		logf("refull: 重拉后无可用节点，跳过测速")
		return
	}
	logf("refull: 重拉完成 nodes=%d failedSubs=%d，开始全量测速", total, len(failed))

	if _, err := applyMatrixCore(false); err != nil {
		logf("refull: 测速未完成 %v", err)
		return
	}
	logf("refull: 完成 %d 节点，用时 %s", total, time.Since(t0).Round(time.Second))
}

// 一键救急：重拉全部订阅 → 全量测速 → 自动把可用节点灌进五个池并切过去。
// 整个过程异步跑，页面轮询 state.revive 看进度，绝不让请求挂着。

// 测速期间每 5 秒打一条进度，停止不动就说明卡住了

// reviveRun 只做全量测速 + 重排五池，不联网重拉订阅。
// 订阅拉取统一交给自动更新（autoUpdate），避免手动重拉和自动更新抢同一批源。

// poolTestHandler 池内测速：只测池内那几条（首选 + 备选），测完立刻重排下发。
// 与全量测速（/api/revive）共用同一个探测引擎，区别只在范围。
func poolTestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "只接受 POST"})
		return
	}
	if mxActive() {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "已有测速在跑，等它结束再试"})
		return
	}
	poolOpMu.Lock()
	p := loadPools()
	// 池空不再直接拒绝：以前这里提示"先跑一次全量测速"，可用户只看得见
	// 池内测速按钮，池一空就永远点不动，只能靠碰上一次全量测速才恢复。
	// 现在池空即把整表候选按容量取一批实测补位，自己走回来。
	emptyPool := len(p.Rank) == 0
	var fill []string
	if emptyPool {
		all := listNodes()
		if len(all) == 0 {
			poolOpMu.Unlock()
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "没有节点可测，先拉一次订阅"})
			return
		}
		// 补测温窗口比池内小：只为把线挑出来，不追求精确值。
		// 上限取池容量的 3 倍，避免一次把上千条全测一遍。
		limit := poolAllCap * 3
		if len(all) < limit {
			limit = len(all)
		}
		fill = append([]string{}, all[:limit]...)
	}
	// 池内 15 条（5 首选 + 10 备选）固定在场，窗口 1200ms；
	// 池外候选只在 all=1 时补测，用于补位选人，不进排名表。
	inside := fill
	windowMs := bwOutsideWindow
	if !emptyPool {
		inside = append([]string{}, p.Rank...)
		if len(inside) > poolAllCap {
			inside = inside[:poolAllCap]
		}
		windowMs = bwSiteWindow
	}
	poolOpMu.Unlock()
	seen := make(map[string]bool, len(inside))
	for _, n := range inside {
		seen[n] = true
	}
	var outside []string
	for _, n := range listNodes() {
		if !seen[n] {
			outside = append(outside, n)
		}
	}
	need := 0
	if r.URL.Query().Get("all") == "1" {
		need = len(outside)
	}
	// 池缺员时自动补候选。池内测速只给池内刷样本，池一旦缩水，样本就只覆盖
	// 池内，重排只能选回这几条，永远长不回来——实测现场：池掉到 6 条后连测
	// 两次仍是 6 条、再也没回过 15。缺口按容量算，一个空位补三条候选，池外
	// 候选按"最久没测"优先，逐轮推进，不重复烧同一批线。
	if need == 0 && !emptyPool {
		if miss := (firstCap + altCap) - poolAliveCount(p); miss > 0 {
			need = miss * 3
			if need > poolAllCap*3 {
				need = poolAllCap * 3
			}
			sm := speedSnapshot()
			sort.SliceStable(outside, func(i, j int) bool {
				// 曾经在排在前面的站通过一次的先测，其次最久没测的。
				// 纯按"最久没测"排会一头扎进订阅前部那批废线里，30 条测完
				// 一条可用的都没捞到（实测 n0015/n0022 直测都 ERR）。
				hi, hj := sm[outside[i]].S[siteGG].OK, sm[outside[j]].S[siteGG].OK
				if hi != hj {
					return hi
				}
				return sm[outside[i]].At < sm[outside[j]].At
			})
		}
	}
	if need > len(outside) {
		need = len(outside)
	}
	mxBegin(len(inside)+need, "test")
	defer mxEnd()
	mxNote("池内测速开始：%d 条", len(inside))
	t0 := time.Now()
	probed := measureMany(inside, windowMs, nil)
	if emptyPool {
		logf("pool test: 池空，补测候选 %d 条，耗时 %dms", probed, time.Since(t0).Milliseconds())
	} else {
		logf("pool test: 测 %d 条，耗时 %dms", probed, time.Since(t0).Milliseconds())
	}
	mxNote("池内测速完成：%d 条，耗时 %dms", probed, time.Since(t0).Milliseconds())
	// 池外不实测：直接吃磁盘上已有样本排序，省掉每条线 4 站 × 600ms 的串行开销。
	// 只有显式 all=1 才全量补测池外。
	if need > 0 {
		mxNote("补测池外候选：%d 条", need)
		probed += measureMany(outside[:need], bwOutsideWindow, nil)
	}
	// 先取一份冻结样本落盘：内存、磁盘、排名严格同源。
	snap := speedSnapshot()
	speedSaveSnap(snap)
	// 重排并下发一次即可。这里以前还挂了个 go applyMatrix()，等于用户点一次
	// "池内测速"，测完 15 条立刻又跑一轮 828 条全量探测：页面上进度重新从
	// 0 开始跳，用户以为没完没了；每点一次还多烧约 20MB 流量。
	reloadPoolsForce()
	cur := loadPools()
	alive := poolAliveCount(cur)
	logf("pool test: 测 %d 条，可用 %d，%s", probed, alive, poolSummary(cur))
	writeJSON(w, map[string]interface{}{
		"ok": true, "probed": probed, "alive": alive,
		"total": len(cur.Rank), "first": len(poolFirst(&cur)),
	})
}
func applyHandler(w http.ResponseWriter, r *http.Request) {
	res, err := applyMatrix()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "ok_map": res})
}

// ===== 订阅导入 / 导出（重写版）=====
// 后端只做两件事：把订阅清单生成成文本、接收用户选中的文本。
// 文件存到哪儿由前端决定（浏览器走系统下载），后端只负责生成文本与接收文本。
// 旧的 exportOn / importOn 两个"允许"开关连同它们的判断全部删除。

func subsExportText() (string, int) {
	mu.Lock()
	st := loadStore()
	subs := append([]Sub(nil), st.Subs...)
	mu.Unlock()
	var b strings.Builder
	b.WriteString("# DirectFirst 订阅清单 " + ts("2006-01-02 15:04") + "\n")
	b.WriteString("# 每行：名称<TAB>类型(auto/daily)<TAB>链接\n")
	n := 0
	for _, s := range subs {
		k := s.Kind
		if k == "" {
			k = "auto"
		}
		b.WriteString(s.Name + "\t" + k + "\t" + s.URL + "\n")
		n++
	}
	return b.String(), n
}

// exportHandler 默认只回清单文本，交给前端弹系统"保存到"选择器；
// 带 ?save=1 才落盘 Download（没有原生壳时的兜底）。
func exportHandler(w http.ResponseWriter, r *http.Request) {
	text, n := subsExportText()
	name := "subs-" + ts("20060102-1504") + ".txt"
	if r.URL.Query().Get("save") == "1" {
		dir := "/sdcard/Download/DirectFirst"
		if err := os.MkdirAll(dir, 0755); err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "建目录失败：" + err.Error()})
			return
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0644); err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "写文件失败：" + err.Error()})
			return
		}
		logf("export: 订阅 %d 条 -> %s", n, p)
		writeJSON(w, map[string]interface{}{"ok": true, "subs": n, "name": name, "path": p})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "subs": n, "name": name, "text": text})
}

// importHandler 接收用户选中文件的内容（前端读文本再 POST 上来）。
// 每行支持：名称<TAB>类型<TAB>链接、名称<TAB>链接、裸链接；# 开头是注释。
func importHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "只接受 POST"})
		return
	}
	var req struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "请求格式不对"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "文件是空的"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "手动节点"
	}
	// 同一个入口收两种内容：节点代码（ss:// …）与订阅地址（http(s)://）。
	// 按内容分流，不靠用户先选类型——节点链接粘进订阅框里也不该报"没有订阅链接"。
	if nodeTextHasNodes(text) {
		importNodeText(w, name, text)
		return
	}
	importSubText(w, name, text)
}

// nodeTextHasNodes 判断这段文本是节点本身还是订阅地址。
// 两条判据：clash 的 proxies: 段，或者非 http(s) 的节点 scheme 行。
func nodeTextHasNodes(text string) bool {
	if strings.Contains(text, "proxies:") {
		return true
	}
	for _, ln := range strings.Split(text, "\n") {
		s := strings.TrimSpace(strings.TrimSuffix(ln, "\r"))
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		low := strings.ToLower(s)
		if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
			continue
		}
		if isNodeURI(low) {
			return true
		}
	}
	return false
}

func isNodeURI(low string) bool {
	for _, p := range []string{
		"ss://", "ssr://", "vmess://", "vless://", "trojan://",
		"hysteria2://", "hysteria://", "hy2://", "tuic://", "socks5://",
	} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// importNodeText 把节点代码直接入库成一条 manual 来源。
// 同名来源再导一次是合并而不是新建，同一批节点重复贴不会堆出一串重复条目。
func importNodeText(w http.ResponseWriter, name, text string) {
	ps, err := parseProxies([]byte(text))
	if err != nil || len(ps) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "没认出节点：每行一条 ss:// vmess:// vless:// trojan:// hysteria2:// 链接，或 clash 的 proxies: 配置"})
		return
	}
	fresh := dedupeNodes(ps)
	if len(fresh) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "节点缺少 server 或 port"})
		return
	}
	id, added, total := "", 0, 0
	mu.Lock()
	storeApply(func(dst *Store) {
		idx := -1
		for i := range dst.Subs {
			if dst.Subs[i].Kind == subKindManual && dst.Subs[i].Name == name {
				idx = i
				break
			}
		}
		if idx < 0 {
			id = fmt.Sprintf("s%d", time.Now().UnixNano())
			dst.Subs = append(dst.Subs, Sub{
				ID: id, Name: name, Kind: subKindManual,
				Count: len(fresh), Updated: ts("01-02 15:04"),
				Proxies: fresh, Nodes: toSubNodes(fresh),
			})
			added, total = len(fresh), len(fresh)
			return
		}
		old := dst.Subs[idx].Proxies
		id = dst.Subs[idx].ID
		have := map[string]bool{}
		for _, p := range old {
			have[nodeSP(p)] = true
		}
		out := append([]map[string]interface{}{}, old...)
		for _, p := range fresh {
			k := nodeSP(p)
			if have[k] {
				continue
			}
			have[k] = true
			out = append(out, p)
		}
		dst.Subs[idx].Proxies = out
		dst.Subs[idx].Count = len(out)
		dst.Subs[idx].Nodes = toSubNodes(out)
		dst.Subs[idx].Updated = ts("01-02 15:04")
		added, total = len(out)-len(old), len(out)
	})
	mu.Unlock()
	logf("import: 节点 %s 识别 %d 条，新增 %d，共 %d", name, len(fresh), added, total)
	go importRun("导入节点")
	writeJSON(w, map[string]interface{}{"ok": true, "kind": subKindManual, "id": id, "added": added, "total": total})
}

// dedupeNodes 过滤缺 server/port 的条目并按 server:port 去重，顺手给没名字的补一个。
func dedupeNodes(ps []map[string]interface{}) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(ps))
	seen := map[string]bool{}
	for _, p := range ps {
		srv := strings.TrimSpace(fmt.Sprint(p["server"]))
		if srv == "" || srv == "<nil>" {
			continue
		}
		port := 0
		switch v := p["port"].(type) {
		case float64:
			port = int(v)
		case int:
			port = v
		case string:
			fmt.Sscan(v, &port)
		}
		if port <= 0 || port > 65535 {
			continue
		}
		k := nodeFingerprint(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		if nm := strings.TrimSpace(fmt.Sprint(p["name"])); nm == "" || nm == "<nil>" {
			p["name"] = srv + ":" + strconv.Itoa(port)
		}
		out = append(out, p)
	}
	return out
}

func nodeSP(p map[string]interface{}) string {
	port := 0
	switch v := p["port"].(type) {
	case float64:
		port = int(v)
	case int:
		port = v
	case string:
		fmt.Sscan(v, &port)
	}
	return fmt.Sprintf("%v:%d", p["server"], port)
}

// importSubText 订阅地址清单：每行 名称 / 类型 / 链接，空格或 TAB 分隔。
func importSubText(w http.ResponseWriter, name, text string) {
	type cand struct{ name, kind, u string }
	var cands []cand
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(strings.TrimSuffix(ln, "\r"))
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		var u, nm, kind string
		for _, f := range strings.Fields(ln) {
			switch {
			case strings.HasPrefix(f, "http://"), strings.HasPrefix(f, "https://"):
				if u == "" {
					u = f
				}
			case f == "daily", f == "auto":
				kind = f
			default:
				if nm == "" {
					nm = f
				}
			}
		}
		if u == "" {
			continue
		}
		if nm == "" {
			if pu, e := url.Parse(u); e == nil {
				nm = pu.Host
			} else {
				nm = "导入订阅"
			}
		}
		// 导入同样走整形：文件里写死日期的每日源要在入库时就折成占位，
		// 否则导入当天能用、第二天全变 404。定类与折叠都在 prepareSub 里完成。
		kind, u, _ = prepareSub(kind, u)
		cands = append(cands, cand{nm, kind, u})
	}
	if len(cands) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "没认出可导入的内容：订阅要 http/https 开头，节点要 ss:// vmess:// vless:// 这类链接"})
		return
	}
	mu.Lock()
	st := loadStore()
	have := map[string]bool{}
	for _, s := range st.Subs {
		have[s.URL] = true
	}
	added, skipped := 0, 0
	for _, c := range cands {
		if have[c.u] {
			skipped++
			continue
		}
		have[c.u] = true
		st.Subs = append(st.Subs, Sub{
			ID:   fmt.Sprintf("s%d", time.Now().UnixNano()+int64(added)),
			Name: c.name, URL: c.u, Kind: c.kind,
		})
		added++
	}
	if added > 0 {
		storeApply(func(dst *Store) {
			dst.Subs = append(dst.Subs, st.Subs[len(st.Subs)-added:]...)
		})
	}
	total := len(st.Subs)
	mu.Unlock()
	if added == 0 {
		writeJSON(w, map[string]interface{}{"ok": true, "added": 0, "skipped": skipped, "total": total, "msg": "这些订阅已经在列表里了"})
		return
	}
	logf("import: %s 新增 %d 条，跳过 %d 条，共 %d 条", name, added, skipped, total)
	go importRun("导入订阅")
	writeJSON(w, map[string]interface{}{"ok": true, "added": added, "skipped": skipped, "total": total})
}

func importRun(label string) {

	logf("import: %s 重建配置", label)
	var total int
	var buildErr error
	func() {
		mu.Lock()
		defer mu.Unlock()
		total, _, buildErr = buildConfig()
	}()
	// 配置没建成，后面的测速只会对着旧配置或空节点表跑：
	// 结果不准，applyMatrix 还会把池子覆盖成无效节点。直接终止并报错。
	if buildErr != nil {
		logf("import: 重建失败 %v", buildErr)
		return
	}
	if total == 0 {
		logf("import: 重建后无可用节点")
		return
	}
	mxMu.Lock()
	mxLastAt = time.Time{}
	mxMu.Unlock()
	logf("import: 已重建 %d 个节点，开始测速", total)
	_, err := applyMatrix()
	if err != nil {
		logf("import: 测速失败 %v", err)
		return
	}
	logf("import: %s 完成 %d 节点", label, total)
}

// afterBuild 建配置后的收尾：只用健康表把空位垫上并立即写进组，
// 不跑全量矩阵。全库重测一遍既耗电耗流量，又会让池子换血、出口空窗，
// 与"池内节点不动、缺员才按需补"的策略冲突；真缺员交给 poolLoop 补池时再测。
func afterBuild() {
	time.Sleep(2 * time.Second)
	if n := applyPoolsFromDisk(); n == 0 {
		logf("after-build: 池仍为空，等待按需补池")
	}
}

// 原子写：先写同目录临时文件并 fsync，再 rename 覆盖。
// 直接 os.WriteFile 是"先截断再写"，Android 上随时可能被 LMK 杀掉或掉电，
// 122KB 的 config.yaml 一旦写到一半就是半个文件，mihomo 起不来、整模块报废。
func writeFileAtomic(path string, b []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ===== 事务层：快照 → 应用 → 验证 → 失败回滚 =====
// 目的：任何一次改配置/改池如果写坏了、reload 失败、核心起不来，都能自动退回上一份
// 可用快照，而不是把用户丢在一个半坏的状态里。这是整个稳定性改造的地基。

const snapKeep = 3

var snapFiles = []string{"config.yaml", "pools.json"}

// 保存当前可用状态为快照，返回快照目录
func snapBegin(tag string) (string, error) {
	dir := filepath.Join(dataDir, "snap", time.Now().Format("20060102-150405")+"-"+tag)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	saved := 0
	for _, f := range snapFiles {
		b, err := os.ReadFile(pth(f))
		if err != nil {
			continue
		}
		if err := writeFileAtomic(filepath.Join(dir, f), b, 0644); err != nil {
			return "", err
		}
		saved++
	}
	if saved == 0 {
		return "", fmt.Errorf("nothing to snapshot")
	}
	pruneSnaps()
	return dir, nil
}

// snapDirs 列出快照目录下的全部快照名（未排序，调用方按需排序）。
func snapDirs() []string {
	es, err := os.ReadDir(filepath.Join(dataDir, "snap"))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range es {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

func pruneSnaps() {
	names := snapDirs()
	if len(names) <= snapKeep {
		return
	}
	root := filepath.Join(dataDir, "snap")
	sort.Strings(names)
	for _, n := range names[:len(names)-snapKeep] {
		os.RemoveAll(filepath.Join(root, n))
	}
}

// 回滚到指定快照；返回错误表示连回滚都没成功（此时需要人工介入，必须响亮记录）
func snapRollback(dir string) error {
	if dir == "" {
		return fmt.Errorf("no snapshot")
	}
	var bad []string
	for _, f := range snapFiles {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		if err := writeFileAtomic(pth(f), b, 0644); err != nil {
			bad = append(bad, f)
		}
	}
	if len(bad) > 0 {
		logf("ROLLBACK FAILED files=%v snap=%s", bad, filepath.Base(dir))
		return fmt.Errorf("rollback failed: %v", bad)
	}
	logf("rollback ok -> %s", filepath.Base(dir))
	return nil
}

// 事务验证：改完之后必过的硬指标。任一不过就回滚，不允许静默降级。
func txnVerify() error {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return fmt.Errorf("config unreadable: %v", err)
	}
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("config unparsable: %v", err)
	}
	gs, ok := cfg["proxy-groups"].([]interface{})
	if !ok || len(gs) < 1 {
		return fmt.Errorf("proxy-groups incomplete (%d)", len(gs))
	}
	px, ok := cfg["proxies"].([]interface{})
	if !ok || len(px) == 0 {
		return fmt.Errorf("proxies empty")
	}
	// 核心刚 restartCore 完可能还没监听，给 6 次共约 4 秒的窗口再判定
	coreOK := false
	for i := 0; i < 6; i++ {
		if _, err := ctrl("GET", "/version", nil); err == nil {
			coreOK = true
			break
		}
		time.Sleep(700 * time.Millisecond)
	}
	if !coreOK {
		return fmt.Errorf("core api down")
	}
	// /version 只证明进程活着，不证明它吃下了这份配置：内核会因为一条坏节点
	// 拒绝整份配置，但进程本身照样应答。此时节点表是空的，用户看到的是
	// "配置在、代理全废"。这里补一条硬校验，空节点表一律判失败、走回滚。
	if body, err := ctrl("GET", "/proxies", nil); err == nil {
		var doc struct {
			Proxies map[string]interface{} `json:"proxies"`
		}
		if json.Unmarshal(body, &doc) == nil && len(doc.Proxies) == 0 {
			return fmt.Errorf("core loaded 0 proxies")
		}
	}
	return nil
}

// 开机自愈：config.yaml 不可解析时，从 snap 里最近一份可用快照恢复。
// 场景是掉电/写完瞬间被杀/存储损坏——原子写已把概率压到极低，但真坏了要能自己爬起来。
func selfHealOnBoot() {
	b, err := os.ReadFile(pth("config.yaml"))
	ok := false
	if err == nil && len(b) > 0 {
		var cfg map[string]interface{}
		if yaml.Unmarshal(b, &cfg) == nil {
			if gs, g := cfg["proxy-groups"].([]interface{}); g && len(gs) >= 1 {
				ok = true
			}
		}
	}
	if ok {
		return
	}
	root := filepath.Join(dataDir, "snap")
	names := snapDirs()
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		sb, rerr := os.ReadFile(filepath.Join(root, n, "config.yaml"))
		if rerr != nil || len(sb) == 0 {
			continue
		}
		var cfg map[string]interface{}
		if yaml.Unmarshal(sb, &cfg) != nil {
			continue
		}
		if gs, g := cfg["proxy-groups"].([]interface{}); !g || len(gs) < 1 {
			continue
		}
		if werr := writeFileAtomic(pth("config.yaml"), sb, 0644); werr == nil {
			logf("boot self-heal: config restored from snap/%s", n)
			return
		}
	}
	logf("boot self-heal: config unusable and no valid snapshot, will rebuild on next build")
}

// 电源状态只有两级，刻意不做多级：
//
//	active 亮屏：切换器 12s 探一次，补池、复测照常
//	sleep  关屏：切换器降到 60s 探一次（节点死了最多 1 分钟被切走），补池照常
//
// 之前试过 idle/light/deep 四级 + 流量判定，收益只有"再多省一点电"，
// 代价是建完配置池子补不回来、逻辑难验证。砍成两级，行为可预测。
const (
	powTickInterval = 15 * time.Second
)

var (
	powMu       sync.Mutex
	powStage    = "active"
	powSince    = time.Now()
	powOffSince time.Time // 关屏起始时刻，仅用于日志
)

func guardStat() map[string]interface{} {
	// 用 pid 文件 + argv 校验判身份，不用 pgrep -f：
	// pgrep 匹配的是拼成一整串的 argv，`sh -c '... guard.sh'` 那种包装进程会被误认成 guard。
	alive := guardAlive()
	age := -1
	if b, err := os.ReadFile(pth("run/heartbeat")); err == nil {
		if v, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); e == nil {
			age = int(time.Now().Unix()) - int(v)
		}
	}
	return map[string]interface{}{"alive": alive, "hb_age": age}
}

// screenAwake 读 dumpsys power 的 mWakefulness，非 Awake 视为关屏。
func screenAwake() bool {
	out, err := exec.Command("/system/bin/dumpsys", "power").Output()
	if err != nil {
		logf("dumpsys power failed: %v", err)
		return true
	}
	s := string(out)
	i := strings.Index(s, "mWakefulness=")
	if i < 0 {
		return true
	}
	tail := s[i+len("mWakefulness="):]
	if len(tail) > 8 {
		tail = tail[:8]
	}
	return strings.HasPrefix(tail, "Awake")
}

func powStageOf() string {
	powMu.Lock()
	defer powMu.Unlock()
	return powStage
}

func powStageSec() int {
	powMu.Lock()
	defer powMu.Unlock()
	return int(time.Since(powSince).Seconds())
}

// powDecide 纯判定：亮屏 active，关屏 sleep。抽成纯函数便于单测。
func powDecide(awake bool) string {
	if awake {
		return "active"
	}
	return "sleep"
}

// powerLoop 每 15 秒看一次屏幕状态。
func powerLoop() {
	for {
		time.Sleep(powTickInterval)
		powSync()
	}
}

func powSync() {
	awake := screenAwake()

	powMu.Lock()
	defer powMu.Unlock()

	want := powDecide(awake)
	if !awake && powOffSince.IsZero() {
		powOffSince = time.Now()
	}
	if awake {
		powOffSince = time.Time{}
	}
	if want != powStage {
		logf("power: %s -> %s（屏%s）", powStage, want,
			map[bool]string{true: "亮", false: "灭"}[awake])
		powStage = want
		powSince = time.Now()
	}
}

func groupNow(group string) string {
	return groupNowDepth(group, 0)
}

// groupNowDepth 把"组当前值"一路落到真实节点。
//
// 出口组改成 url-test 之后，AUTO 的 now 是子组名（池·通用），子组的 now
// 池里出现"池·通用"这种假成员。这里一次解析到真节点。
func groupNowDepth(group string, depth int) string {
	b, err := ctrl("GET", "/proxies/"+url.PathEscape(group), nil)
	if err != nil {
		return ""
	}
	var m struct {
		Now string `json:"now"`
	}
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	now := m.Now
	if now == "" || isNodeName(now) || depth >= 3 {
		return now
	}
	switch now {
	case "DIRECT", "REJECT", "REJECT-DROP", "PASS", "COMPATIBLE":
		return now
	}
	return groupNowDepth(now, depth+1)
}

func setGroupNow(group, node string) error {
	b, err := json.Marshal(map[string]string{"name": node})
	if err != nil {
		return err
	}
	_, err = ctrl("PUT", "/proxies/"+group, b)
	return err
}

// observeLoop 同步 mihomo 的连接历史（只作显示兜底），并做被动采样。
// 切换判定已整体移交 route.go 的 routeGuard，这里不做任何切换。
// 被动采样零流量开销（读连接表算增量），灭屏时也没有用户流量可采，
// 所以节奏跟 tickDur 走：亮屏 12 秒、灭屏 30 秒，省的是唤醒次数。
func observeLoop() {
	for {
		time.Sleep(tickDur(12 * time.Second))
		if _, err := os.Stat(disabledF); err == nil {
			continue
		}
		// 吞吐采样关掉后连连接表都不读：页面上该节点的速率显示会停在
		// 上一次样本（15 分钟保鲜期内有效），过期归零，正是"停采样"的语义。
		if !flowItem("sample") {
			continue
		}
		observeSpeeds()
	}
}

// delayHandler 只回传节点清单与当前出口。延迟探测已整段删除，
// 这里不再打任何探测请求，也不再返回延迟数值。

// standDown 是"停用"的唯一实现：写标记 → 停内核 → 清兜底状态 → 清规则。
//
// 兜底状态必须一起清干净，否则"关了又开"会踩自己的脚：
//
//	run/failopen    —— 留着它 guard 会继续拆规则，重开后先直连十几秒；
//	run/core.giveup —— 留着它 guard 自主拉起内核时会被 5 分钟冷却挡住；
//	run/core.starts —— 启动计数不清，重开几次更容易凑到"崩溃循环"阈值；
//	run/core.lock   —— 上一次起内核留下的锁目录，会让下一次启动直接退让。
func standDown() {
	os.MkdirAll(filepath.Dir(disabledF), 0755)
	writeFileAtomic(disabledF, []byte("1"), 0644)
	exec.Command("pkill", "-x", "mihomo").Run()
	for _, f := range []string{failopenPath, "run/core.giveup", "run/core.starts"} {
		os.Remove(pth(f))
	}
	os.RemoveAll(pth("run/core.lock"))
	// 必须立即清规则：内核已停还留着 REDIRECT，国内站会变成秒失败，用户要的
	// "关掉就能恢复上网"就失效了。旧版 AE6_OUT 与 mihomo 的 IPv6 9000 黑洞也要
	// 一起清，否则关闭模块后系统 IPv6 仍然出不去。
	exec.Command("sh", filepath.Join(dataDir, "guard.sh"), "clear").Run()
}

// restorePoolsAfterResume 热激活后的池恢复：核心刚起时配置/能力表可能还没就绪，
// 逐次重试，直到磁盘池重新写回出口组；没有 UDP 节点时不会无限等。
func restorePoolsAfterResume() {
	for i := 0; i < 3; i++ {
		if applyPoolsFromDisk() > 0 {
			if len(loadPools().UDPRank) > 0 {
				return
			}
		}
		time.Sleep(2 * time.Second)
	}
}

func toggleHandler(w http.ResponseWriter, r *http.Request) {
	// 必须显式带 on 字段：以前空 body 会被解成 on=false，
	// 一次误请求就把模块关掉、清掉规则，手机直接断网。
	var req struct {
		On *bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.On == nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "缺少 on 字段（true/false）"})
		return
	}
	guardSh := filepath.Join(dataDir, "guard.sh")
	if *req.On {
		os.Remove(disabledF)
		restartCore()
		// 规则由 guard 统一维护，这里调它的一次性子命令重建，避免 Go 侧再抄一份规则
		go func() {
			time.Sleep(1500 * time.Millisecond)
			exec.Command("sh", guardSh, "apply").Run()
			// 热激活只重启内核，不会自动跑开机恢复；配置里若还是上一次的
			// 空 AUTO-UDP，YouTube 的 QUIC 会先撞 REJECT。恢复事务在这里补跑。
			restorePoolsAfterResume()
		}()
	} else {
		standDown()
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

// 出口自检的结果缓存。页面连点、检测套件连续调用都不该变成连打。
var egressCache struct {
	mu   sync.Mutex
	at   time.Time
	body map[string]interface{}
}

// egressPickHandler 手动把出口指定到出口组内的某一条。
//
// 出口组是 fallback，内核不接受"设置当前成员"（实测 PUT 204 但 now 不动），
// 所以手动换线做成"把该节点挪到首选段首位再下发"：fallback 取名单第一个
// 健康成员，首位变了出口就跟着变，且这条真不通时内核会自己顶下一条。
// 只接受出口组成员，避免把出口指到一条没实测过的线导致全网断掉。
func egressPickHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "只接受 POST"})
		return
	}
	var in struct {
		Node string `json:"node"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Node == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "缺少 node"})
		return
	}
	poolOpMu.Lock()
	p := loadPools()
	if !hasStr(groupMembers(p), in.Node) {
		poolOpMu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "该节点不在出口组内，先跑一次池内测速"})
		return
	}
	rank := make([]string, 0, len(p.Rank))
	rank = append(rank, in.Node)
	for _, n := range p.Rank {
		if n != in.Node {
			rank = append(rank, n)
		}
	}
	if !sameStr(p.Rank, rank) {
		p.Rank = rank
		savePools(p)
	}
	poolOpMu.Unlock()
	// 手动点线是明确指令，清掉追快挑战计数，避免旧计数把刚选的线又顶掉。
	autoSettle.clear()

	if err := setGroupProxies(p); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": err.Error()})
		return
	}
	logf("egress pick: %s（置为首选第一条并下发）", in.Node)
	go applyPoolsAfterPick()
	writeJSON(w, map[string]interface{}{"ok": true, "node": in.Node})
}

// applyPoolsAfterPick 下发后等内核重建组，再把实际出口回读出来落日志。
func applyPoolsAfterPick() {
	time.Sleep(2 * time.Second)
	if now := groupNow(accGroup); now != "" {
		logf("egress pick: 内核出口现在是 %s", now)
	}
}

func egressHandler(w http.ResponseWriter, r *http.Request) {
	// 单池只有一个出口组。
	//
	// 这里以前直接打 /proxies/AUTO/delay 做自检：那是一次同步测速，而模块自己的
	// 吞吐采样、矩阵探测走的是同一批 mihomo delay 接口，并且都受令牌桶限流。
	// 自检绕过节流插队，两边一挤就排队超时，实测连调 8 次有 2 次返回 ok=false
	// ——页面就报"出口不可用"，纯属假警报。
	//
	// 现在按代价从低到高三级，且不再绕过任何节流：
	//   1) 当前节点最近 10 分钟有过成功吞吐（bwprobe 每轮 4 个，池 20 个约 2 分钟
	//      轮一遍，2 分钟窗口会经常漏）→ 直接算通，一次网络请求都不发；
	//   2) 否则用 probeSite 直接读样本层结论，不发网络请求；
	//   3) 样本层没有吞吐结论时按不通处理，再用真实代理流量兜底。
	egressCache.mu.Lock()
	defer egressCache.mu.Unlock()
	if egressCache.body != nil && time.Since(egressCache.at) < 5*time.Second {
		writeJSON(w, egressCache.body)
		return
	}

	t0 := time.Now()
	ok := false
	d := 0
	via := ""
	src := ""

	cur := groupNow(accGroup)
	switch {
	case cur == "":
		src = "no-node"
	case speedFresh(cur, 30*time.Minute):
		// 30 分钟内采到过成功吞吐就算通。bwprobe 每轮 4 个、池 10 个，
		// 约 5 分钟轮一遍，10 分钟窗口经常漏，漏了就得去打 delay（然后超时误报）。
		ok, via, src = true, accGroup, "traffic"
	default:
		switch dly := probeSite(cur, siteTG); {
		case dly > 0:
			ok, d, via, src = true, dly, accGroup, "probe"
		case dly < 0:
			// 探测失败不等于出口挂了：mihomo 的 delay 接口在模块自己采样时
			// 会排队超时（实测同一节点 TG 档 3、实测 120K，探测照样返回失败）。
			// 再看一眼有没有真实代理流量在跑，有就是通的。
			if proxiedTrafficRecent(2 * time.Minute) {
				ok, via, src = true, accGroup, "conn"
			} else {
				src = "probe-fail"
			}
		}
	}

	body := map[string]interface{}{"ok": ok, "ms": d, "cost": time.Since(t0).Milliseconds(),
		"via": via, "src": src}
	egressCache.at, egressCache.body = time.Now(), body
	writeJSON(w, body)
}

// proxiedTrafficRecent 最近一段时间内是否有走代理的真实连接在传数据。
// 出口自检的兜底判据：mihomo 的 delay 接口在自身采样并发下会超时，
// 但只要还有真实流量在跑，出口就是通的——这比"再测一次"可信得多。
func proxiedTrafficRecent(d time.Duration) bool {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		return false
	}
	var m struct {
		Connections []struct {
			Chains   []string `json:"chains"`
			Upload   int64    `json:"upload"`
			Download int64    `json:"download"`
			Start    string   `json:"start"`
		} `json:"connections"`
	}
	if json.Unmarshal(b, &m) != nil {
		return false
	}
	cut := time.Now().Add(-d)
	for _, c := range m.Connections {
		if c.Upload+c.Download <= 0 {
			continue
		}
		proxied := false
		for _, ch := range c.Chains {
			if ch == accGroup || strings.HasPrefix(ch, "n") {
				proxied = true
				break
			}
		}
		if !proxied {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, c.Start); err == nil && t.After(cut) {
			return true
		}
	}
	return false
}

var (
	failMu  sync.Mutex
	failSet = map[string]bool{}
	failTs  = map[string]int64{}
	probed  = map[string]int64{}
	// failStreak 连续失败次数，只用于退避节奏，不落盘、不参与显示。
	// 进程重启后归零：重启本身就是一次"重新观察"，从头计数是正确的。
	failStreak = map[string]int{}
)

const failTSPath = "rules/direct-fail-ts.json"

func loadFailTs() {
	b, err := os.ReadFile(pth(failTSPath))
	if err != nil {
		return
	}
	json.Unmarshal(b, &failTs)
}

func saveFailTs() {
	b, _ := json.Marshal(failTs)
	writeFileAtomic(pth(failTSPath), b, 0644)
}

// expireFail 回收过期失败记录。
// 以前还维护一份 IP 级失败集（域名解析不出、只能按 /32 记），现在删掉了：
// 默认全直连之后，一个 IP 不可达会直接表现为"访问它的域名首字节超时"，
// 闸门按域名处理即可，不必再维护第二份坐标不同的集合。
func expireFail() {
	now := time.Now().Unix()
	chDomain, chTs := false, false
	failMu.Lock()
	for k := range failSet {
		ts, ok := failTs[k]
		if !ok {
			failTs[k] = now
			chTs = true
			continue
		}
		if now-ts > failTTL {
			delete(failSet, k)
			delete(failTs, k)
			delete(failStreak, k)
			chDomain = true
		}
	}
	failMu.Unlock()
	if chDomain {
		okSaveFail(failRules, failSet)
	}
	if chDomain || chTs {
		saveFailTs()
	}
	if chDomain {
		logf("fail ttl: expired entries removed")
	}
}

func okSaveFail(rel string, set map[string]bool) {
	saveRuleFile(rel, set, "")
}

func logf(f string, a ...interface{}) {
	lf, err := os.OpenFile(pth("ui.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer lf.Close()
	fmt.Fprintf(lf, ts("01-02 15:04:05 ")+f+"\n", a...)
}

func loadRuleFile(rel string, set map[string]bool) {
	b, err := os.ReadFile(pth(rel))
	if err != nil {
		return
	}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "- ") {
			h := strings.Trim(strings.TrimPrefix(l, "- "), "\"'")
			if h != "" {
				set[h] = true
			}
		}
	}
}

func saveRuleFile(rel string, set map[string]bool, suffix string) {
	failMu.Lock()
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	failMu.Unlock()
	if len(names) == 0 {
		os.MkdirAll(filepath.Dir(pth(rel)), 0755)
		writeFileAtomic(pth(rel), []byte("payload: []\n"), 0644)
		return
	}
	if len(names) > 800 {
		names = names[:800]
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString("payload:\n")
	for _, n := range names {
		sb.WriteString("  - \"" + n + suffix + "\"\n")
	}
	os.MkdirAll(filepath.Dir(pth(rel)), 0755)
	writeFileAtomic(pth(rel), []byte(sb.String()), 0644)
}

// isCNHost 曾经用来判断"这个域名算不算国内站"，供三处使用：DNS 白名单派生、
// 直连规则生成、失败学习排除。它依赖一份手写的 63 项域名清单，那份清单本身
// 就是针对抖音故障补出来的补丁——新增站点要人工加，漏一个就复现同样的症状。
//
// 现在整个判断被删掉了，归属交给两层客观依据：GEOSITE,cn（社区维护的域名库）
// 与 GEOIP,CN（IP 属地）。都判不出来的域名走代理兜底，不存在"漏一个就坏"的手写清单。

// 这里曾经是 learnLoop：每 10 秒扫 run.log，把 "dial DIRECT ... error" 的域名
// 学进代理集。它已经被直连闸门（gate.go）取代并删除，原因是它有三处结构性缺陷：
//
//  1. 只认"连不上"。握手成功但不传数据的连接（抖音那次就是这样，
//     TCP 通了、ping 14ms、TLS 起来后 8 秒没响应）在日志里没有 error 行，
//     它永远学不到，用户看到的就是"只有某个 App 没网"。
//  2. 判据与 DNS 层脱节。它显式跳过 dns resolve failed，又把国内域名
//     整类排除在外，导致故障域名恰好落在两个豁免的交集里。
//  3. 双份状态。失败集被两个进程（日志扫描与探测）同时写，规则文件也跟着写，
//     互相覆盖时谁都不知道最终是哪个版本。
//
// 现在的分工是单一路径：规则兜底 MATCH,DIRECT（默认全直连），
// 四个池（Telegram/Google/YouTube/GitHub）与其所属的海外站固定走代理，
// 其余任何域名是否直连只由一条判据决定——直连能否在 directFBMax 内拿到首字节。
// 判不过就只把这个域名推到代理，恢复后自动拉回，状态只由 directGate 一处维护。

func autoHandler(w http.ResponseWriter, r *http.Request) {
	s := loadStore()
	if r.Method == "POST" {
		var req struct {
			On    bool `json:"on"`
			Hours int  `json:"hours"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if req.Hours < 1 {
			req.Hours = 6
		}
		if req.Hours > 168 {
			req.Hours = 168
		}
		s.AutoUp = req.On
		s.Hours = req.Hours
		storeApply(func(dst *Store) {
			dst.AutoUp = req.On
			dst.Hours = req.Hours
		})
		logf("auto-update set: on=%v hours=%d", s.AutoUp, s.Hours)
	}
	writeJSON(w, map[string]interface{}{"on": s.AutoUp, "hours": s.Hours, "last": s.LastRun})
}

// autoLoop 订阅自动更新（整段重写版）。
//
// 节奏：每 5 分钟看一次，只有距上次成功拉取超过设定小时数才真拉。
// 默认 36 小时——上游有时一天不更新，24 小时会白拉一次；
// 36 小时既跟得上一天一更的源，又不会在断更日空转。
func autoLoop() {
	const tick = 5 * time.Minute
	const defaultHours = 36
	for {
		time.Sleep(tick)
		if fullBusyNow() {
			// 每日全量在跑：重建配置会连带重排池子，推迟到下一轮再拉。
			continue
		}
		st := loadStore()
		if !st.AutoUp {
			continue
		}
		hours := st.Hours
		if hours <= 0 {
			hours = defaultHours
		}
		if !autoDue(st.LastRun, hours) {
			continue
		}
		logf("auto-update start")
		mu.Lock()
		total, failed, err := buildConfig()
		mu.Unlock()
		if err != nil {
			logf("auto-update failed: %v", err)
			continue
		}
		// 只有成功才记时间。失败也记会让下次真正更新再等满一个周期，
		// 用户看到的就是"订阅明明没拉到，却要等一天多"。
		storeApply(func(dst *Store) { dst.LastRun = ts("2006-01-02 15:04:05") })
		logf("auto-update ok: nodes=%d failedSubs=%d", total, len(failed))
		go afterBuild()
	}
}

// autoDue 判断距上次自动更新是否已超过设定小时数。
// 从未跑过（last 为空）或时间解析失败，都视为到期，立即拉一次。
func autoDue(last string, hours int) bool {
	if last == "" {
		return true
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", last, cstZone)
	if err != nil {
		return true
	}
	return time.Since(t) >= time.Duration(hours)*time.Hour
}

// procArgs 读 /proc/<pid>/cmdline 的真实 argv。
// 不能用 pgrep -f 判身份：它匹配的是"把 argv 用空格拼起来的整串"，
// 一个 `sh -c '... guard.sh'` 的包装进程整串也以 guard.sh 收尾，
// 会被当成 guard（实测 pid 2422），于是锁永久指向假目标。
func procArgs(pid int) []string {
	if pid <= 0 {
		return nil
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(b) == 0 {
		return nil
	}
	parts := strings.Split(string(b), "\x00")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isScript 判断某 pid 是不是"直接跑某个脚本"的进程。
// 只认唯一形态：`sh <...>/<名字>.sh run`，参数正好 3 个。
// 老的无 run 形态、一次性 apply/clear、以及 `sh -c '...'` 包装进程全部不认，
// 这样守护链的身份不会被别的进程冒名顶替。
func isScript(pid int, name string) bool {
	a := procArgs(pid)
	if len(a) != 3 || a[2] != "run" {
		return false
	}
	return filepath.Base(a[1]) == name
}

// readPid 读 pid 文件，非数字或不存在返回 0。
func readPid(f string) int {
	b, err := os.ReadFile(f)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// guardAlive 用 pid 文件 + argv 校验判断 guard 是否真在跑。
func guardAlive() bool {
	return isScript(readPid(pth("run/guard.pid")), "guard.sh")
}

// outerAlive 外层哨兵只有一种运行名：outer.sh。
func outerAlive() bool {
	return isScript(readPid(pth("run/outer.pid")), "outer.sh")
}

// shCount 跑一条 shell 计数命令，失败按 0 处理。watchdog 每 15 秒查一次，
// 不能因为一次 exec 失败就误判成"规则丢了"去重建。
func shCount(cmd string) int {
	out, err := exec.Command("/system/bin/sh", "-c", cmd).Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// rulesPresent 只读判断"接管是否真的在位"。本版规则层只有三件事，缺任何一件都算丢：
//  1. OUTPUT 上挂着 AE_OUT 入口；
//  2. AE_OUT 链本身存在（本模块不再往里写条目，dns-filter 的 53 与外部模块的 1081 住在这里，
//     所以不能再用"条目数 ≥8"判活——那条判据来自旧版自写 21 条规则的实现，早已过时，
//     留着会让 watchdog 每 15 秒都判"缺失"并做一次无意义的重建）；
//  3. 分应用接管开着时，白名单 uid 必须真有 `uidrange … lookup 2022` 路由，
//     否则网卡起来了流量也进不了内核（mihomo 只写排除式规则，不会补这一半）。
func rulesPresent() bool {
	if shCount("iptables -t nat -S OUTPUT 2>/dev/null | grep -c -- '-j AE_OUT'") == 0 {
		return false
	}
	if shCount("iptables -t nat -S AE_OUT 2>/dev/null | wc -l") == 0 {
		return false
	}
	if len(tunPkgsList()) > 0 {
		if shCount("ip rule show 2>/dev/null | grep -F 'lookup 2022' | grep -c uidrange") == 0 {
			return false
		}
	}
	return true
}

// ruleWatchdog 第三层看护。前两层是 outer.sh → guard.sh 两条 shell 链，
// 但它们会一起被系统回收（实测过一个 OOM 窗口后两条链同时消失，pid 文件残留，
// 于是整机没有任何规则，所有 App 直连，用户看到的就是"代理一点反应都没有"）。
// aeui 是常驻的 Go 进程、还负责出页面，让它兜最后这一层：
//  1. 每 15 秒确认规则在位；
//  2. 连续两次缺失才动手，避免和 guard 的 reapply 打架；
//  3. 先一次性 apply，再把 guard / outer 拉起，恢复原有看护链；
//  4. 关闭态（run/disabled）不插手，用户主动关掉就该是直连。
func ruleWatchdog() {
	miss := 0
	var lastFix time.Time
	for {
		time.Sleep(tickDur(15 * time.Second))
		if _, err := os.Stat(disabledF); err == nil {
			miss = 0
			continue
		}
		if rulesPresent() {
			miss = 0
			continue
		}
		miss++
		if miss < 2 || time.Since(lastFix) < 30*time.Second {
			continue
		}
		lastFix = time.Now()
		logf("watchdog: 规则缺失（连续 %d 次），重建", miss)
		exec.Command("sh", filepath.Join(dataDir, "guard.sh"), "apply").Run()
		spawnIfMissing("guard", "guard.sh")
		spawnIfMissing("outer", "outer.sh")
		if rulesPresent() {
			logf("watchdog: 规则已恢复")
			miss = 0
		} else {
			logf("watchdog: 重建后仍缺失，等下一轮")
		}
	}
}

// spawnIfMissing 用 argv 校验判断守护脚本是否真在跑，不在就用 setsid 拉起。
// 身份只有一种形态：`sh <...>/<名字>.sh run`，认不出就不算活着，直接补一个。
func spawnIfMissing(kind, name string) {
	alive := guardAlive
	if kind == "outer" {
		alive = outerAlive
	}
	if alive() {
		return
	}
	p := filepath.Join(dataDir, name)
	if _, err := os.Stat(p); err != nil {
		return
	}
	c := exec.Command("sh", p, "run")
	c.SysProcAttr = detachAttr()
	if err := c.Start(); err != nil {
		logf("watchdog: 拉起 %s 失败: %v", name, err)
		return
	}
	logf("watchdog: %s 不在，已拉起", name)
}

func main() {
	// 手机内存紧张：把堆增长压到 50%，并给运行时一个硬上限。
	// 默认 GOGC=100 在几百节点 + 健康表 + 速度表的结构下会把峰值抬得过高，
	// 而本进程的分配几乎都是短命的小对象，收紧一点换来的是更稳的常驻内存。
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(128 << 20)

	// 进程启动戳：每次部署新二进制都不同，页面靠它认出"自己已经过期"。
	uiBoot = time.Now().Unix()
	os.MkdirAll(pth("run"), 0755)
	os.MkdirAll(pth("rules"), 0755)
	selfHealOnBoot()
	speedLoad()    // 吞吐观测：选路权重的主来源
	settingsLoad() // 追快/采样开关：默认"稳定优先、允许采样"
	budgetLoad()   // 本月采样流量：跨重启累计，不当成每次从零
	powerRefresh() // 网络/屏幕/充电状态：采样门控与省电档的判据
	for _, f := range []string{failRules} {
		if _, err := os.Stat(pth(f)); err != nil {
			writeFileAtomic(pth(f), []byte("payload: []\n"), 0644)
		}
	}
	ensureCNListFile()
	ensureMinConfig()
	go directGate()
	go cnListLoop()
	go coreHealthLoop()
	go autoLoop()
	go routeGuard()
	go siteFollowLoop()
	go powerLoop()
	go observeLoop()
	go dailyFullLoop()
	go ruleWatchdog()
	go dnsLoop()
	go connSweeper()
	// 应用显示名要解每个 APK 的清单与资源表，几十个包加起来是秒级开销。
	// 开机先在后台算一遍，等用户点进设置页时列表已经是现成的。
	go warmAppLabels()
	go func() {
		// 开机立刻用磁盘池恢复，不跑全量矩阵，避免"开机重扫"的等待。
		// 核心由 guard 先拉起，但可能仍在初始化；失败就重试，最多 3 次共 6 秒。
		for i := 0; i < 3; i++ {
			if n := applyPoolsFromDisk(); n > 0 {
				ensureTunDeps()
				return
			}
			time.Sleep(2 * time.Second)
		}
		logf("boot pools empty, waiting for lazy build")
	}()
	nc := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
			h(w, r)
		}
	}
	http.HandleFunc("/api/state", nc(stateHandler))
	http.HandleFunc("/api/sub", nc(subHandler))
	http.HandleFunc("/api/subnodes", nc(subNodesHandler))
	http.HandleFunc("/api/build", nc(buildHandler))
	http.HandleFunc("/api/toggle", nc(toggleHandler))
	http.HandleFunc("/api/egress", nc(egressHandler))
	http.HandleFunc("/api/egress/pick", nc(egressPickHandler))
	http.HandleFunc("/api/auto", nc(autoHandler))
	http.HandleFunc("/api/matrix", nc(matrixHandler))
	http.HandleFunc("/api/refull", nc(refullHandler))
	http.HandleFunc("/api/apply", nc(applyHandler))
	http.HandleFunc("/api/export", nc(exportHandler))
	http.HandleFunc("/api/nodeexport", nc(nodeExportHandler))
	http.HandleFunc("/api/import", nc(importHandler))
	http.HandleFunc("/api/pooltest", nc(poolTestHandler))
	http.HandleFunc("/api/conn", nc(connHandler))
	http.HandleFunc("/api/cfg", nc(cfgHandler))
	http.HandleFunc("/api/apps", nc(appsHandler))
	http.HandleFunc("/api/sites", nc(sitesHandler))
	http.HandleFunc("/api/cn", nc(cnHandler))
	http.HandleFunc("/api/cnlist", nc(cnListHandler))
	// 页面入口：壳 APK 与浏览器都打这里，内容来自磁盘 page.html。
	http.HandleFunc("/", nc(pageHandler))
	// 单一入口：本机回环 TCP 127.0.0.1:8080，只给数据接口。
	// 主 goroutine 必须阻塞在这里，否则 main 返回会把整个进程带走。
	logf("tcp ui ready %s", uiAddr)
	if err := http.ListenAndServe(uiAddr, nil); err != nil {
		logf("ui listen %s failed: %v", uiAddr, err)
		os.Exit(1)
	}
}

// cfgHandler 运行开关：追快模式、主动测速、仅 Wi-Fi 采样、自动流量。
// 字段都用指针：空 body 或少了字段时不做任何改动，
// 避免一次误请求把测速关掉、让判档退化成按延迟猜。
func cfgHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Fast      *bool            `json:"fast"`
		Bw        *bool            `json:"bw"`
		WifiOnly  *bool            `json:"wifi_only"`
		FlowOn    *bool            `json:"flow_on"`
		FlowItems map[string]*bool `json:"flow_items"`
		TunPkgs   *[]string        `json:"tun_pkgs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		(req.Fast == nil && req.Bw == nil && req.WifiOnly == nil &&
			req.FlowOn == nil && len(req.FlowItems) == 0 && req.TunPkgs == nil) {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "需要 fast / bw / wifi_only / flow_on / flow_items / tun_pkgs 之一"})
		return
	}
	// 先校验全部键再写：不能改了一半才发现键拼错，留下半保存状态。
	for k, v := range req.FlowItems {
		if v != nil && !flowKeyValid(k) {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "不认识的流量项：" + k})
			return
		}
	}
	// 白名单整表提交：去重后再校验，重复项不该让整次请求失败。
	if req.TunPkgs != nil {
		seen := make(map[string]bool, len(*req.TunPkgs))
		clean := make([]string, 0, len(*req.TunPkgs))
		for _, p := range *req.TunPkgs {
			if p == "" || seen[p] {
				continue
			}
			if !pkgNameValid(p) {
				writeJSON(w, map[string]interface{}{"ok": false, "msg": "非法包名：" + p})
				return
			}
			seen[p] = true
			clean = append(clean, p)
		}
		req.TunPkgs = &clean
	}
	if req.Fast != nil {
		setFastMode(*req.Fast)
	}
	if req.Bw != nil {
		setBwEnabled(*req.Bw)
	}
	if req.WifiOnly != nil {
		setBwWifiOnly(*req.WifiOnly)
	}
	if req.FlowOn != nil {
		setFlowOn(*req.FlowOn)
	}
	for k, v := range req.FlowItems {
		if v == nil {
			continue
		}
		if err := setFlowItem(k, *v); err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": err.Error()})
			return
		}
	}
	if req.TunPkgs != nil {
		setTunPkgs(*req.TunPkgs)
		// 立刻重写 config.yaml 的 include-package 并热载：勾选/取消要当场生效。
		go applyTunPkgs()
	}
	logf("cfg: 追快=%v 采样=%v 仅WiFi=%v 自动流量=%v", fastMode(), bwEnabled(), bwWifiOnly(), flowOn())
	writeJSON(w, map[string]interface{}{
		"ok":        true,
		"fast":      fastMode(),
		"bw":        bwEnabled(),
		"wifi_only": bwWifiOnly(),
		"flow":      settingsStat()["flow"],
		"tun_pkgs":  tunPkgsList(),
	})
}

// reloadConfigRules 只重算规则与 DNS，不拉订阅、不重测。
//
// 分站开关这类"节点和样本都没变、只是分流策略变了"的改动走这条：订阅拉取
// 要跑五六个源，几十秒起步，而开关本身应该点了就生效。节点列表从当前
// config.yaml 原样取回，不依赖内核状态，内核正好在重启也能用。
func reloadConfigRules() error {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return err
	}
	var cur struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(b, &cur); err != nil {
		return err
	}
	if len(cur.Proxies) == 0 {
		return fmt.Errorf("当前配置里没有节点")
	}
	cfg := baseConfig(cur.Proxies)
	// 与 buildConfig 用同一套序列化：分站开关会把整份配置重写一遍，
	// 用标准 yaml.Marshal 就在这条路径上重新埋回"密码被改写成裸标量、
	// 内核拒绝整份配置"的坑（v4.7.2 事故同源）。
	out, err := marshalCfg(cfg)
	if err != nil {
		return err
	}
	snap, snapErr := snapBegin("rules")
	if err := writeFileAtomic(pth("config.yaml"), out, 0644); err != nil {
		return err
	}
	reloadCore()
	// 与构建同样走事务验证：新规则读不回来或核心起不来就退回改前那份。
	if verr := txnVerify(); verr != nil {
		logf("rules verify failed: %v -> rollback", verr)
		if snapErr == nil {
			snapRollback(snap)
		}
		reloadCore()
		return verr
	}
	return nil
}

// sitesHandler 分站代理开关：GET 读四站状态，POST 改（只改传入的键）。
//
// 关掉的站整族改直连（规则 + IP-CIDR + DNS），交给外部专用加速模块接管；
// 开着的站维持进代理池。改完立刻重算规则并热载内核。
func sitesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		writeJSON(w, map[string]interface{}{"ok": true, "sites": siteOnMap()})
		return
	}
	var req map[string]bool
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "需要 gg / tg / gh 字段（yt 跟随 gg）"})
		return
	}
	// "all" 是总开关的快捷写法：一次定三个用户开关，yt 由 gg 派生。
	if v, ok := req["all"]; ok {
		delete(req, "all")
		for _, k := range siteOnKeys {
			req[k] = v
		}
	}
	m, err := applySiteOn(req)
	if err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": err.Error()})
		return
	}
	if e := reloadConfigRules(); e != nil {
		logf("sites: 重算规则失败 %v", e)
		writeJSON(w, map[string]interface{}{"ok": false, "sites": m, "msg": "规则下发失败：" + e.Error()})
		return
	}
	logf("sites: GG=%v YT=%v TG=%v GH=%v", m["gg"], m["yt"], m["tg"], m["gh"])
	writeJSON(w, map[string]interface{}{"ok": true, "sites": m})
}
