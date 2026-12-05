package main

import (
	"bufio"
	"crypto/sha1"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed page.html
var pageFS embed.FS

const (
	dataDir     = "/data/adb/autoegress"
	ctrlBase    = "http://127.0.0.1:9090"
	ctrlKey     = "ae"
	uiAddr      = "127.0.0.1:8080"
	disabledF   = "/data/adb/autoegress/run/disabled"
	proxyAddr   = "http://127.0.0.1:7890"
	testURL     = "https://www.gstatic.com/images/branding/googlelogo/2x/googlelogo_color_272x92dp.png"
	urlYT       = "https://www.youtube.com/favicon.ico"
	urlTG       = "https://web.telegram.org/"
	urlWWW      = "https://www.wikipedia.org/"
	egressURL   = "https://www.gstatic.com/generate_204"
	failRules   = "rules/direct-fail.yaml"
	failIPRules = "rules/direct-fail-ip.yaml"
	okRules     = "rules/direct-ok.yaml"
	okIPRules   = "rules/direct-ok-ip.yaml"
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

	// Kind 区分两类订阅，机制完全不同：
	//   auto  —— 覆盖同一个文件，每次拉最新一份，缓存 6 小时
	//   daily —— 每天发布一个新文件（{DATE}），最近 7 天合并，旧文件里的节点只要还能用就保留
	Kind string `json:"kind,omitempty"`

	// 健康度：由每一轮全量矩阵回写。
	// 免费源的节点经常是"端口开着、凭证失效"，单轮为 0 可能只是上游抖动，
	// 因此只有连续 badMarkRounds 轮一个节点都出不去才打僵尸标记。
	Alive   int    `json:"alive"`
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
}

type NodeInfo struct {
	Name  string `json:"name"`
	Delay int    `json:"delay"`
}

var (
	secMu   sync.RWMutex
	nodeSec = map[string]int{}

	// 端口可用性缓存：建配置反复预筛同一批节点时，省掉重复握手。
	portMu   sync.Mutex
	portOK   = map[string]int{}
	portOKAt = map[string]time.Time{}
)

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
	case "ss":
		return 0
	}
	return 1
}

func setSec(n string, v int) {
	secMu.Lock()
	nodeSec[n] = v
	secMu.Unlock()
}

func getSec(n string) int {
	secMu.RLock()
	defer secMu.RUnlock()
	if v, ok := nodeSec[n]; ok {
		return v
	}
	return 1
}

func saveSec() {
	secMu.RLock()
	b, _ := json.Marshal(nodeSec)
	secMu.RUnlock()
	writeFileAtomic(pth("nodeSec.json"), b, 0644)
}

func loadSec() {
	b, err := os.ReadFile(pth("nodeSec.json"))
	if err != nil {
		return
	}
	var m map[string]int
	if json.Unmarshal(b, &m) == nil {
		secMu.Lock()
		nodeSec = m
		secMu.Unlock()
	}
}

var mu sync.Mutex

func pth(n string) string { return filepath.Join(dataDir, n) }

func loadStore() Store {
	var s Store
	if b, err := os.ReadFile(pth("subs.json")); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

func saveStore(s Store) {
	b, _ := json.MarshalIndent(s, "", "  ")
	writeFileAtomic(pth("subs.json"), b, 0644)
}

func fetch(target string, viaProxy bool) ([]byte, error) {
	tr := &http.Transport{}
	if viaProxy {
		pu, _ := url.Parse(proxyAddr)
		tr.Proxy = http.ProxyURL(pu)
	}
	c := &http.Client{Timeout: 8 * time.Second, Transport: tr}
	req, _ := http.NewRequest("GET", target, nil)
	req.Header.Set("User-Agent", "clash-verge/1.7.0")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func tcpDelay(p map[string]interface{}) int {
	s := fmt.Sprint(p["server"])
	port := 0
	switch v := p["port"].(type) {
	case int:
		port = v
	case float64:
		port = int(v)
	case string:
		port, _ = strconv.Atoi(v)
	}
	if s == "" || s == "<nil>" || port <= 0 {
		return -1
	}
	st := time.Now()
	// 单枪 TCP 只等 1.5 秒。
	// 3 秒超时在 1000+ 候选上等于把预筛拉成十几分钟，而跨境节点正常握手都在 500ms 内，
	// 1.5 秒足够区分"活着"和"黑洞"。
	key := net.JoinHostPort(s, strconv.Itoa(port))
	// 端口可用性缓存 30 分钟：同一批订阅反复建配置时，端口开着这件事
	// 不会几分钟就变，没必要每次都重新握手 600 次（那是建配置慢的主因）。
	portMu.Lock()
	if d, ok := portOK[key]; ok {
		// 通的结果留 30 分钟；不通的只留 15 分钟——
		// 死地址占候选的八成，不缓存的话每次建配置都要重新打它们一遍。
		ttl := 40 * time.Minute
		if d < 0 {
			ttl = 40 * time.Minute
		}
		if time.Since(portOKAt[key]) < ttl {
			portMu.Unlock()
			return d
		}
	}
	portMu.Unlock()
	c, err := net.DialTimeout("tcp", key, 1200*time.Millisecond)
	if err != nil {
		portMu.Lock()
		portOK[key], portOKAt[key] = -1, time.Now()
		portMu.Unlock()
		return -1
	}
	c.Close()
	d := int(time.Since(st).Milliseconds())
	portMu.Lock()
	portOK[key] = d
	portOKAt[key] = time.Now()
	portMu.Unlock()
	return d
}

// 端口缓存落盘：重启 aeui 后不用再对 700 个候选重新握手一遍。
// 只存最近 40 分钟内的结果，过期的不写，避免文件越滚越大。
func savePortCache() {
	portMu.Lock()
	type ent struct {
		D int   `json:"d"`
		T int64 `json:"t"`
	}
	m := map[string]ent{}
	for k, d := range portOK {
		if time.Since(portOKAt[k]) < 40*time.Minute {
			m[k] = ent{D: d, T: portOKAt[k].Unix()}
		}
	}
	portMu.Unlock()
	if len(m) == 0 {
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	writeFileAtomic(pth("portok.json"), b, 0644)
}

func loadPortCache() {
	b, err := os.ReadFile(pth("portok.json"))
	if err != nil {
		return
	}
	type ent struct {
		D int   `json:"d"`
		T int64 `json:"t"`
	}
	m := map[string]ent{}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	portMu.Lock()
	for k, v := range m {
		portOK[k] = v.D
		portOKAt[k] = time.Unix(v.T, 0)
	}
	n := len(portOK)
	portMu.Unlock()
	logf("port cache loaded: %d 条", n)
}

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
	_ = os.MkdirAll(filepath.Dir(chanPickPath()), 0755)
	writeFileAtomic(chanPickPath(), []byte(strconv.Itoa(k)), 0644)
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

// expandDateURL 展开订阅地址里的 {DATE} 占位。
// 有些仓库不覆盖同一个文件，而是每天新发一份（v20261201、v20261202…），
// 固定写死某天的 URL 隔天就 404。这里按今天→昨天→前天依次给候选，
// 上游偶尔断更一天也能自动回退，不至于整条订阅失效。
func expandDateURL(u string) []string {
	if !strings.Contains(u, "{DATE}") {
		return []string{u}
	}
	out := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		out = append(out, dateURLAt(u, i))
	}
	return out
}

// isDaily 判定是否为"每日一文件"型订阅。
// 兼容老数据：早期没有 kind 字段，按地址里是否带 {DATE} 推断。
func isDaily(s Sub) bool {
	if s.Kind == "daily" {
		return true
	}
	return s.Kind == "" && strings.Contains(s.URL, "{DATE}")
}

// dateURLAt 把 {DATE} 替换成 N 天前的日期（CST）。
func dateURLAt(u string, daysAgo int) string {
	d := time.Now().In(cstZone).AddDate(0, 0, -daysAgo).Format("20060102")
	return strings.ReplaceAll(u, "{DATE}", d)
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
	_ = os.MkdirAll(filepath.Dir(cp), 0755)
	writeFileAtomic(cp, b, 0644)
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
// 上游覆盖同一个文件时，模块自己每天另存一份，累积到 7 天后合并，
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

func download(u string) ([]byte, error) {
	var lastErr error
	for _, cu := range expandDateURL(u) {
		if b, err := downloadOne(cu); err == nil {
			return b, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("下载失败")
	}
	return nil, lastErr
}

func downloadOne(u string) ([]byte, error) {
	// 缓存优先：本机出网被阻断时，这是唯一能拿到订阅的途径。
	if cp := subCachePath(u); cp != "" {
		if fi, err := os.Stat(cp); err == nil && time.Since(fi.ModTime()) < subCacheTTL {
			if b, err := os.ReadFile(cp); err == nil && len(b) > 200 {
				return b, nil
			}
		}
	}
	// 直连优先：节点全死时代理必然失败，先直连能省掉十几秒空等。
	if b, err := curlGet(u, false); err == nil {
		return b, nil
	}
	if pu, err := url.Parse(u); err == nil && isGitHubHost(pu.Host) {
		for _, m := range []string{"https://gh-proxy.com/", "https://ghfast.top/", "https://ghproxy.net/"} {
			if b, err := curlGet(m+u, false); err == nil {
				return b, nil
			}
		}
	}
	if b, err := curlGet(u, true); err == nil {
		return b, nil
	}
	if b, err := fetch(u, false); err == nil && len(b) > 200 {
		return b, nil
	}
	return nil, fmt.Errorf("下载失败")
}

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
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "://") {
			continue
		}
		if m := parseURI(line); m != nil {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("不是 Clash 配置")
	}
	return out, nil
}

func parseURI(s string) map[string]interface{} {
	if strings.HasPrefix(s, "vmess://") {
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
		switch asStr(j["net"]) {
		case "ws":
			m["network"] = "ws"
			ws := map[string]interface{}{}
			if p := asStr(j["path"]); p != "" {
				ws["path"] = p
			}
			if h := asStr(j["host"]); h != "" {
				ws["headers"] = map[string]interface{}{"Host": h}
			}
			m["ws-opts"] = ws
		case "grpc":
			m["network"] = "grpc"
			if p := asStr(j["path"]); p != "" {
				m["grpc-opts"] = map[string]interface{}{"grpc-service-name": p}
			}
		case "h2":
			m["network"] = "h2"
		case "tcp", "":
		default:
			m["network"] = asStr(j["net"])
		}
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
	u, err := url.Parse(s)
	if err != nil {
		return nil
	}
	port := 0
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	host := u.Hostname()
	if host == "" || port == 0 {
		return nil
	}
	q := u.Query()
	switch strings.ToLower(u.Scheme) {
	case "vless":
		uuid := u.User.Username()
		if uuid == "" {
			return nil
		}
		m := map[string]interface{}{
			"name": "v", "type": "vless", "server": host, "port": port,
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
		switch strings.ToLower(q.Get("type")) {
		case "ws":
			m["network"] = "ws"
			ws := map[string]interface{}{}
			if p := q.Get("path"); p != "" {
				ws["path"] = p
			}
			if h := q.Get("host"); h != "" {
				ws["headers"] = map[string]interface{}{"Host": h}
			}
			m["ws-opts"] = ws
		case "grpc":
			m["network"] = "grpc"
			if sn := q.Get("serviceName"); sn != "" {
				m["grpc-opts"] = map[string]interface{}{"grpc-service-name": sn}
			}
		case "tcp", "":
		default:
			m["network"] = q.Get("type")
		}
		return m
	case "trojan":
		pw := u.User.Username()
		if pw == "" {
			return nil
		}
		m := map[string]interface{}{
			"name": "v", "type": "trojan", "server": host, "port": port,
			"password": pw, "udp": true, "skip-cert-verify": true,
		}
		if sni := q.Get("sni"); sni != "" {
			m["sni"] = sni
		} else if peer := q.Get("peer"); peer != "" {
			m["sni"] = peer
		}
		if strings.ToLower(q.Get("type")) == "ws" {
			m["network"] = "ws"
			ws := map[string]interface{}{}
			if p := q.Get("path"); p != "" {
				ws["path"] = p
			}
			if h := q.Get("host"); h != "" {
				ws["headers"] = map[string]interface{}{"Host": h}
			}
			m["ws-opts"] = ws
		}
		return m
	case "ss":
		ui := u.User.String()
		if dec, ok := b64decode(ui); ok {
			ui = dec
		}
		parts := strings.SplitN(ui, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil
		}
		return map[string]interface{}{
			"name": "v", "type": "ss", "server": host, "port": port,
			"cipher": parts[0], "password": parts[1], "udp": true,
		}
	case "hysteria2", "hy2":
		pw := u.User.Username()
		if pw == "" {
			return nil
		}
		m := map[string]interface{}{
			"name": "v", "type": "hysteria2", "server": host, "port": port, "password": pw,
		}
		if sni := q.Get("sni"); sni != "" {
			m["sni"] = sni
		}
		if q.Get("insecure") == "1" || q.Get("skip-cert-verify") == "1" {
			m["skip-cert-verify"] = true
		}
		return m
	case "tuic":
		ui := u.User.String()
		parts := strings.SplitN(ui, ":", 2)
		if len(parts) != 2 {
			return nil
		}
		m := map[string]interface{}{
			"name": "v", "type": "tuic", "server": host, "port": port,
			"uuid": parts[0], "password": parts[1], "udp": true,
			"skip-cert-verify": true,
		}
		if sni := q.Get("sni"); sni != "" {
			m["sni"] = sni
		}
		return m
	case "anytls":
		pw := u.User.Username()
		if pw == "" {
			return nil
		}
		m := map[string]interface{}{
			"name": "v", "type": "anytls", "server": host, "port": port, "password": pw,
			"udp": true, "skip-cert-verify": true,
		}
		if sni := q.Get("sni"); sni != "" {
			m["sni"] = sni
		}
		return m
	}
	return nil
}

func ctrl(method, p string, body []byte) ([]byte, error) {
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
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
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

func restartCore() {
	exec.Command("sh", "-c", "pkill -x mihomo").Run()
	time.Sleep(900 * time.Millisecond)
	cmd := exec.Command(filepath.Join(dataDir, "mihomo"), "-d", dataDir, "-f", pth("config.yaml"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	lf, _ := os.OpenFile(pth("run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if lf != nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
	}
	if err := cmd.Start(); err == nil {
		go func() {
			cmd.Wait()
			if lf != nil {
				lf.Close()
			}
		}()
	}
}

// baseConfig 只放运行参数（端口/DNS/嗅探/规则），节点与分组由调用方传入。
// 从 buildConfig 里抽出来，避免抓取、去重、预筛、生成配置全挤在一个函数里。
func baseConfig(all []map[string]interface{}, names []string) map[string]interface{} {
	return map[string]interface{}{
		"mixed-port":          7890,
		"redir-port":          7892,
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
			"default-nameserver": []string{"223.5.5.5", "119.29.29.29"},
			"fake-ip-filter": []string{"*.lan", "*.local", "localhost.ptlogin2.qq.com",
				"+.msftconnecttest.com", "+.msftncsi.com", "time.*.com", "ntp.*.com",
				"+.qq.com", "+.tencent.com", "+.weixin.com", "+.wechat.com",
				"+.alipay.com", "+.taobao.com", "+.tmall.com", "+.jd.com",
				"+.bilibili.com", "+.douyin.com", "+.bytedance.com", "+.amap.com",
				"+.12306.cn", "+.dingtalk.com", "+.aliyun.com", "+.baidu.com",
				"+.xiaomi.com", "+.mi.com", "+.apple.com", "+.icloud.com"},
			// 明文上游而非 DoH：DoH 要先解析 doh.pub 再握手，一旦这一步出问题
			// 就是全局 DNS 超时（全网断），比"可能被污染"严重得多。
			"nameserver": []string{"223.5.5.5", "119.29.29.29"},
			"nameserver-policy": map[string]interface{}{
				"geosite:cn":      []string{"223.5.5.5", "119.29.29.29"},
				"geosite:private": []string{"223.5.5.5", "119.29.29.29"},
			},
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
		"proxies": all,
		"proxy-groups": []map[string]interface{}{{
			"name": "AUTO-YT", "type": "select", "proxies": names,
		}, {
			"name": "AUTO-GG", "type": "select", "proxies": names,
		}, {
			"name": "AUTO-TG", "type": "select", "proxies": names,
		}, {
			"name": "AUTO-WWW", "type": "select", "proxies": names,
		}},
		"rule-providers": map[string]interface{}{
			"ok": map[string]interface{}{
				"type": "file", "behavior": "domain",
				"path": "./" + okRules, "interval": 20,
			},
			"ok-ip": map[string]interface{}{
				"type": "file", "behavior": "ipcidr",
				"path": "./" + okIPRules, "interval": 20,
			},
			"failed": map[string]interface{}{
				"type": "file", "behavior": "domain",
				"path": "./" + failRules, "interval": 20,
			},
			"failed-ip": map[string]interface{}{
				"type": "file", "behavior": "ipcidr",
				"path": "./" + failIPRules, "interval": 20,
			},
		},
		"rules": []string{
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
		},
	}
}

func buildConfig() (int, []string, error) {
	st := loadStore()
	var all []map[string]interface{}
	seen := map[string]bool{}
	var failed []string

	type subRes struct {
		idx int
		ps  []map[string]interface{}
		err string
	}
	// 通道记忆：首条订阅把"直连 / 移动网卡 / 镜像 / 代理"里能用的那条试出来，
	// 后续订阅直接走它；上次成功的通道落盘保存，重启后第一步就能命中。
	chanPick := loadChanPick()
	pullOne := func(u string) ([]byte, error) {
		// 已经确认过 404 的地址，10 分钟内不再重试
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
		type route struct {
			k int
			f func() ([]byte, error)
		}
		routes := []route{{1, func() ([]byte, error) { return curlGet(u, false) }}}
		// 移动网卡直连：WiFi 被域名级阻断时的实际可用通道
		routes = append(routes, route{4, func() ([]byte, error) { return curlIf(u, "rmnet_data2") }})
		if pu, e := url.Parse(u); e == nil && isGitHubHost(pu.Host) {
			routes = append(routes, route{2, func() ([]byte, error) { return curlGet("https://ghfast.top/"+u, false) }})
		}
		routes = append(routes, route{3, func() ([]byte, error) { return curlGet(u, true) }})
		if chanPick != 0 {
			for _, r := range routes {
				if r.k == chanPick {
					b, err := r.f()
					if err == nil {
						return b, nil
					}
					if isNotExist(err) {
						markMiss(u)
						return nil, err
					}
					chanPick = 0
					break
				}
			}
		}
		var lastErr error
		for _, r := range routes {
			b, err := r.f()
			if err == nil {
				chanPick = r.k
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

	// pull 在 pullOne 外面套一层日期展开：{DATE} 按今天→昨天→前天依次尝试
	pull := func(u string) ([]byte, error) {
		var lastErr error
		for _, cu := range expandDateURL(u) {
			b, err := pullOne(cu)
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

	// 串行拉取订阅，绝不并发。
	// N 条订阅同时开 goroutine，等于在同一瞬间对同一个域名打 N 个连接，
	// CDN 会直接判成抓取并限流/断连，表现就是"全部下载失败 → 节点归零"。
	got := make([]subRes, 0, len(st.Subs))
	for i := range st.Subs {
		got = append(got, subRes{i, nil, "__pending__"})
	}
	// 每条订阅的抓取封装成函数：内容逻辑不变，只是从"串行等"改成"分桶并行"。
	fetch := func(i int, s Sub) subRes {
		if s.Disabled {
			return subRes{i, nil, "__skip__"}
		}
		if isDaily(s) {
			var snaps []daySnap
			if strings.Contains(s.URL, "{DATE}") {
				// 上游按日期发新文件：直接按日期展开，有缓存读缓存，没有就拉。
				for d := 0; d < 7; d++ {
					cu := dateURLAt(s.URL, d)
					b, ok := readSubCacheAny(cu)
					if !ok {
						if bb, e := pullOne(cu); e == nil {
							saveSubCache(cu, bb)
							b, ok = bb, true
						}
					}
					if !ok {
						continue
					}
					snaps = append(snaps, daySnap{day: d, body: b})
				}
			} else {
				// 上游覆盖同一个文件：模块自己每天存一份快照，累积到 7 天合并。
				// 只有今天允许联网拉，历史日期只读已存的快照（过去的内容拉不回来）。
				for d := 0; d < 7; d++ {
					cp := subCacheDay(s.URL, d)
					b, e := os.ReadFile(cp)
					if e != nil || len(b) < 200 {
						if d != 0 {
							continue
						}
						bb, e2 := pullOne(s.URL)
						if e2 != nil {
							continue
						}
						_ = os.MkdirAll(filepath.Dir(cp), 0755)
						writeFileAtomic(cp, bb, 0644)
						b = bb
					}
					snaps = append(snaps, daySnap{day: d, body: b, file: cp})
				}
			}
			psAll := mergeDaily(s.Name, snaps)
			if len(psAll) == 0 {
				return subRes{i, nil, "下载失败"}
			}
			return subRes{i, psAll, ""}
		}
		// 缓存还新：直接用，不重复下载（重复建配置是常态，别再打 CDN）。
		if b, ok := readSubCacheFresh(s.URL); ok {
			if ps, perr := parseProxies(b); perr == nil && len(ps) > 0 {
				return subRes{i, ps, ""}
			}
		}
		b, err := pull(s.URL)
		if err != nil {
			// 网络挂了但本地有旧缓存：用旧的，总比整条订阅丢失强
			if bb, ok := readSubCacheAny(s.URL); ok {
				if ps, perr := parseProxies(bb); perr == nil && len(ps) > 0 {
					return subRes{i, ps, ""}
				}
			}
			return subRes{i, nil, "下载失败"}
		}
		ps, perr := parseProxies(b)
		if perr != nil {
			return subRes{i, nil, "格式不支持"}
		}
		saveSubCache(s.URL, b) // 下次 45 分钟内直接复用
		return subRes{i, ps, ""}
	}

	// 按域名分桶：同一域名的订阅仍然一条一条拉（同一秒对同一 CDN 打多个连接
	// 会被判成抓取，直接断供），不同域名之间最多 3 路并行。
	// 以前 10 条订阅全串行，单条最坏 4 条通道 × 10 秒，建配置要 4 分钟。
	buckets := map[string][]int{}
	var order []string
	for i, s := range st.Subs {
		if s.Disabled {
			continue
		}
		host := ""
		if pu, e := url.Parse(strings.ReplaceAll(s.URL, "{DATE}", "20260101")); e == nil {
			host = pu.Host
		}
		if _, ok := buckets[host]; !ok {
			order = append(order, host)
		}
		buckets[host] = append(buckets[host], i)
	}
	tPull := time.Now()
	var bwg sync.WaitGroup
	bsem := make(chan struct{}, 3)
	for _, h := range order {
		bwg.Add(1)
		go func(h string) {
			defer bwg.Done()
			bsem <- struct{}{}
			defer func() { <-bsem }()
			for _, i := range buckets[h] {
				got[i] = fetch(i, st.Subs[i])
				time.Sleep(400 * time.Millisecond)
			}
		}(h)
	}
	bwg.Wait()
	okN := 0
	for _, r := range got {
		if r.err == "" && len(r.ps) > 0 {
			okN++
		}
	}
	logf("build: 拉订阅 %.1fs，成功 %d/%d", time.Since(tPull).Seconds(), okN, len(st.Subs))

	for i := range st.Subs {
		r := got[i]
		if r.err == "__skip__" {
			continue
		}
		if r.err != "" || r.ps == nil {
			if r.err != "" {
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
		st.Subs[i].Updated = ts("01-02 15:04")
		// 每条订阅最多贡献 quota 个候选。
		// 不做配额时，大源（2000+ 节点）会把预筛拖到十几分钟，而小源完全进不来；
		// 有了配额，各家都有代表，预筛总量也可控。
		quota := 120
		// 每日文件型订阅是多天合并，配额放宽，否则最近几天的新节点会被截断
		if isDaily(st.Subs[i]) {
			quota = 300
		}
		cnt := 0
		for _, p := range r.ps {
			if cnt >= quota {
				break
			}
			if t := fmt.Sprint(p["type"]); t == "http" || t == "socks5" || t == "ssr" {
				continue
			}
			k := fmt.Sprintf("%v|%v|%v", p["server"], p["port"], p["type"])
			if seen[k] {
				continue
			}
			seen[k] = true
			all = append(all, p)
			cnt++
		}
	}
	if len(all) == 0 {
		saveStore(st)
		return 0, failed, fmt.Errorf("没有可用节点，保留原配置")
	}
	// 预筛并发必须压住：150 并发 TCP 同时发出就是连打，
	// 运营商会把整段出口打进黑洞，结果是"全部超时→候选节点归零"。
	// 8 并发 + 每枪之间节流，600 个节点约两分钟，换来的是不被链路封锁。
	probe := make([]int, len(all))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	tPre := time.Now()
	// 预筛是为了"凑够能用的候选"，不是为了把所有节点都握手一遍。
	// 已经摸到 150 个活节点就不再往下打，剩下的直接当不活处理——
	// 这样 600 个候选的最坏耗时从两分钟掉到几十秒，且不增加任何探测密度。
	var aliveN int32
	for i := range all {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if atomic.LoadInt32(&aliveN) >= 150 {
				probe[i] = -1
				return
			}
			probe[i] = tcpDelay(all[i])
			if probe[i] >= 0 {
				atomic.AddInt32(&aliveN, 1)
			}
			time.Sleep(80 * time.Millisecond)
		}(i)
	}
	wg.Wait()
	logf("build: 预筛 %.1fs，候选 %d，存活 %d", time.Since(tPre).Seconds(), len(all), atomic.LoadInt32(&aliveN))
	savePortCache()
	type cand struct {
		p map[string]interface{}
		d int
	}
	cands := make([]cand, 0, len(all))
	for i := range all {
		if probe[i] >= 0 {
			cands = append(cands, cand{p: all[i], d: probe[i]})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		si, sj := secOf(cands[i].p), secOf(cands[j].p)
		if si != sj {
			return si > sj
		}
		return cands[i].d < cands[j].d
	})
	// 上限决定了"每轮能测到多少节点"。400 的旧值在接入大源后会被前几条订阅吃满，
	// 后排订阅的节点根本进不了配置，新源等于白加。放宽到 600，矩阵约多花 50 秒。
	const maxNodes = 600
	kept := make([]map[string]interface{}, 0, maxNodes)
	for i := 0; i < len(cands) && i < maxNodes; i++ {
		kept = append(kept, cands[i].p)
	}
	all = kept
	if len(all) == 0 {
		saveStore(st)
		return 0, failed, fmt.Errorf("节点端口全不可达，保留原配置")
	}
	names := make([]string, 0, len(all))
	// 旧编号是按上一版配置的顺序编的，直接 hReset 会把"哪台服务器能用"
	// 全部清掉，重建后池子里全是从未测过的节点，出口断一到两分钟。
	// 改成按 server:port 迁移：同一台服务器换了个编号，实测结果继续有效。
	oldEP := nodeEndpoints()
	ep2old := make(map[string]string, len(oldEP))
	for on, ep := range oldEP {
		if ep != "" {
			ep2old[ep] = on
		}
	}
	keep := make(map[string]bool, len(all))
	migrated := 0
	for i, p := range all {
		n := fmt.Sprintf("n%04d", i)
		p["name"] = n
		names = append(names, n)
		setSec(n, secOf(p))
		keep[n] = true
		ep := fmt.Sprintf("%v:%v", p["server"], p["port"])
		if on, ok := ep2old[ep]; ok {
			hMigrate(on, n)
			migrated++
		}
	}
	hKeepOnly(keep)
	logf("build: 健康迁移 %d/%d 个节点", migrated, len(all))
	saveSec()
	cfg := baseConfig(all, names)
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return 0, failed, err
	}
	snap, snapErr := snapBegin("build")
	if err := writeFileAtomic(pth("config.yaml"), out, 0644); err != nil {
		return 0, failed, err
	}
	saveStore(st)
	restartCore()
	// 构建同样走事务验证：配置读不回来或核心起不来就退回构建前的状态
	if verr := txnVerify(); verr != nil {
		logf("build verify failed: %v -> rollback", verr)
		if snapErr == nil {
			snapRollback(snap)
		}
		restartCore()
		return 0, failed, verr
	}
	// 节点已按新顺序重新编号，旧池里的名字指向的已是别的节点，池必须清空。
	// 以前这里按"任意站点的延迟"把同一批节点灌进四个池，等于四个池全是同一个判断，
	// 分站就失去意义。现在清空后交给 poolLoop 按站点实测逐个补，补不到就空着。
	if len(names) > 0 {
		p := loadPools()
		p.YT, p.GG, p.TG, p.WW = nil, nil, nil, nil
		p.Share = nil
		p.Cursor = 0
		savePools(p)
		// 清空后立刻按健康表垫一层，别让池子空等全量矩阵（要 100 秒左右），
		// 那段时间切换器一个候选都没有，节点抖动就只能干等。
		fillPoolsFromHealth()
	}
	return len(all), failed, nil
}

// fillPoolsFromHealth 只用健康表里"本站已知可用"的节点垫池，不做任何探测。
// 建配置后当过渡用；矩阵跑完会按实测结果覆盖成更优的组合。
func fillPoolsFromHealth() {
	p := loadPools()
	all := listNodes()
	changed := false
	for site := 0; site < siteN; site++ {
		list := poolList(&p, site)
		for _, it := range hUsable(site, all) {
			if len(*list) >= poolCap {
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
		logf("pool seed: 建配置后按健康表垫池 yt=%d gg=%d tg=%d www=%d",
			len(p.YT), len(p.GG), len(p.TG), len(p.WW))
	}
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

// 节点名 -> server:port，从 config.yaml 读，按文件修改时间缓存。
// 全量测速先用它对端口做一次 TCP 预筛，端口都不通的节点不用再白等 5 个 URL。
var (
	epMu  sync.Mutex
	epAt  time.Time
	epMap = map[string]string{}
)

func nodeEndpoints() map[string]string {
	fi, err := os.Stat(pth("config.yaml"))
	epMu.Lock()
	defer epMu.Unlock()
	if err == nil && fi.ModTime().Equal(epAt) && len(epMap) > 0 {
		return epMap
	}
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return epMap
	}
	var cfg map[string]interface{}
	if yaml.Unmarshal(b, &cfg) != nil {
		return epMap
	}
	m := map[string]string{}
	if ps, ok := cfg["proxies"].([]interface{}); ok {
		for _, p := range ps {
			pm, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			name := fmt.Sprint(pm["name"])
			srv := fmt.Sprint(pm["server"])
			port := 0
			switch v := pm["port"].(type) {
			case int:
				port = v
			case float64:
				port = int(v)
			case string:
				port, _ = strconv.Atoi(v)
			}
			if name == "" || srv == "" || port <= 0 {
				continue
			}
			m[name] = net.JoinHostPort(srv, strconv.Itoa(port))
		}
	}
	epMap = m
	if err == nil {
		epAt = fi.ModTime()
	}
	return epMap
}

// 全量测速的节点顺序：池内节点优先（先让四个池恢复可用），
// 其次有历史实测的，最后是从没测过的长尾。总量不变，只是先出结果。
func orderForTest(names []string) []string {
	p := loadPools()
	first := make(map[string]bool, 32)
	for site := 0; site < siteN; site++ {
		for _, n := range *poolList(&p, site) {
			first[n] = true
		}
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if first[n] {
			out = append(out, n)
		}
	}
	for _, n := range names {
		if first[n] {
			continue
		}
		if d, known := hSite(n, siteGG); known && d > 0 {
			out = append(out, n)
			first[n] = true
		}
	}
	for _, n := range names {
		if !first[n] {
			out = append(out, n)
		}
	}
	return out
}

func currentNode() (string, int) {
	b, err := ctrl("GET", "/proxies/AUTO-GG", nil)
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
	st := loadStore()
	nodes := listNodes()
	cur, delay := currentNode()
	nd := make([]NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		nd = append(nd, NodeInfo{Name: n, Delay: hBest(n)})
	}
	liveTS := hAt()

	f := backoffFactor()
	winMu.Lock()
	winN := len(winRes)
	winBad := 0
	for _, r := range winRes {
		if !r {
			winBad++
		}
	}
	winMu.Unlock()
	probeMu.Lock()
	tk := probeTokens
	probeMu.Unlock()

	coolList := hCoolingList()
	sort.Strings(coolList)

	failMu.Lock()
	fd, fi := len(failSet), len(failIPSet)
	failMu.Unlock()

	rvMu.Lock()
	rv := map[string]interface{}{
		"on":    rvOn,
		"stage": rvStage,
		"msg":   rvMsg,
		"start": rvStart,
		"end":   rvEnd,
		"done":  int(atomic.LoadInt32(&mxDone)),
		"total": int(atomic.LoadInt32(&mxTotal)),
	}
	rvMu.Unlock()

	p := loadPools()
	// 订阅节点明细单独走 /api/subnodes，state 只带计数，避免每次轮询都传几百条节点。
	subsLite := make([]Sub, len(st.Subs))
	copy(subsLite, st.Subs)
	for i := range subsLite {
		subsLite[i].Nodes = nil
		// 老数据没有 kind，按地址里是否带 {DATE} 归一化，避免 UI 分错组
		if subsLite[i].Kind == "" && strings.Contains(subsLite[i].URL, "{DATE}") {
			subsLite[i].Kind = "daily"
		}
	}
	writeJSON(w, map[string]interface{}{
		"running":   len(nodes) > 0,
		"current":   cur,
		"delay":     delay,
		"total":     len(nodes),
		"subs":      subsLite,
		"nodes":     nd,
		"live_at":   liveTS,
		"auto":      map[string]interface{}{"on": st.AutoUp, "hours": st.Hours, "last": st.LastRun},
		"sleep":     powStageOf() != "active",
		"stage":     powStageOf(),
		"stage_sec": powStageSec(),
		"revive":    rv,
		"probe": map[string]interface{}{
			"factor":  f,
			"rate":    probeBaseRate / f,
			"samples": winN,
			"fail":    winBad,
			"tokens":  int(tk*100) / 100,
			"burst":   probeBurst,
		},
		"cool": map[string]interface{}{
			"count": len(coolList),
			"nodes": coolList,
		},
		"pools": map[string]interface{}{
			"yt": len(p.YT), "gg": len(p.GG), "tg": len(p.TG), "www": len(p.WW),
			"yt_now": groupNow("AUTO-YT"), "gg_now": groupNow("AUTO-GG"), "tg_now": groupNow("AUTO-TG"), "www_now": groupNow("AUTO-WWW"),
		},
		"share": p.Share,
		"pool_list": map[string]interface{}{
			"yt": p.YT, "gg": p.GG, "tg": p.TG, "www": p.WW,
		},
		// 各站点实测可用节点清单（不限池上限）：用来区分"可用但没进池"和"真的不通"
		"site_ok": siteOKLists(),
		"guard":   guardStat(),
		"fail":    map[string]interface{}{"domain": fd, "ip": fi},
		"rvlog":   rvLogSnapshot(),
	})
}

// siteOKLists 按站点列出实测可用节点（不受 poolCap 限制），并带上该站实测延迟。
// UI 用它区分"这一站确实能用、只是没挤进前 5"和"这一站真的连不通"。
// 数据只来自健康表，不再读矩阵缓存——两者曾经各存一份，结论会打架。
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

// 手动把某个分组切到指定节点。只允许池内或共享池内的节点，
// 避免 UI 把全网任意节点写进分组后直接用不了。
func pickHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "POST only", 405)
		return
	}
	var req struct {
		G string `json:"g"`
		N string `json:"n"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.N == "" {
		http.Error(w, "bad request", 400)
		return
	}
	group := map[string]string{"yt": "AUTO-YT", "gg": "AUTO-GG", "tg": "AUTO-TG", "www": "AUTO-WWW"}[req.G]
	if group == "" {
		http.Error(w, "unknown group", 400)
		return
	}
	p := loadPools()
	var pool []string
	switch req.G {
	case "yt":
		pool = p.YT
	case "gg":
		pool = p.GG
	case "tg":
		pool = p.TG
	case "www":
		pool = p.WW
	}
	allowed := false
	for _, n := range pool {
		if n == req.N {
			allowed = true
			break
		}
	}
	if !allowed {
		for _, n := range p.Share {
			if n == req.N {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		http.Error(w, "node not in pool", 400)
		return
	}
	if err := setGroupNow(group, req.N); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	logf("pick %s -> %s", group, req.N)
	writeJSON(w, map[string]interface{}{"ok": true, "group": group, "node": req.N})
}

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
	b, err := download(target)

	mu.Lock()
	defer mu.Unlock()
	st = loadStore()
	for i := range st.Subs {
		if st.Subs[i].ID != id {
			continue
		}
		if err != nil {
			st.Subs[i].Err = "下载失败"
		} else if ps, perr := parseProxies(b); perr != nil || len(ps) == 0 {
			st.Subs[i].Err = "格式不支持"
		} else {
			st.Subs[i].Err = ""
			st.Subs[i].Count = len(ps)
			st.Subs[i].Nodes = toSubNodes(ps)
			st.Subs[i].Updated = ts("01-02 15:04")
		}
		saveStore(st)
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
		if req.URL == "" {
			http.Error(w, "empty url", 400)
			return
		}
		for _, s := range st.Subs {
			if s.URL == req.URL {
				writeJSON(w, map[string]interface{}{"ok": true, "dup": true, "id": s.ID})
				return
			}
		}
		id := fmt.Sprintf("s%d", time.Now().UnixNano())
		name := req.Name
		if name == "" {
			if u, err := url.Parse(req.URL); err == nil {
				name = u.Host
			} else {
				name = "订阅"
			}
		}
		kind := req.Kind
		if kind != "daily" && kind != "auto" {
			kind = "auto"
			if strings.Contains(req.URL, "{DATE}") {
				kind = "daily"
			}
		}
		st.Subs = append(st.Subs, Sub{ID: id, Name: name, URL: req.URL, Kind: kind})
		saveStore(st)
		go refreshSub(id)
		writeJSON(w, map[string]interface{}{"ok": true, "id": id})
		return
	case "refresh":
		writeJSON(w, map[string]interface{}{"ok": true})
		go refreshSub(req.ID)
		return
	case "del":
		out := st.Subs[:0]
		for _, s := range st.Subs {
			if s.ID != req.ID {
				out = append(out, s)
			}
		}
		st.Subs = out
	case "ren":
		for i := range st.Subs {
			if st.Subs[i].ID == req.ID {
				if n := strings.TrimSpace(req.Name); n != "" {
					st.Subs[i].Name = n
				}
			}
		}
	case "upd":
		for i := range st.Subs {
			if st.Subs[i].ID == req.ID {
				if u := strings.TrimSpace(req.URL); u != "" {
					st.Subs[i].URL = u
					st.Subs[i].Err = ""
					go refreshSub(req.ID)
				}
			}
		}
	case "off", "on":
		for i := range st.Subs {
			if st.Subs[i].ID == req.ID {
				st.Subs[i].Disabled = req.Op == "off"
				if req.Op == "on" {
					st.Subs[i].Err = ""
				}
			}
		}
	case "cleanzombie":
		// 只清被标记的，不碰用户还没确认的
		out := st.Subs[:0]
		for _, s := range st.Subs {
			if !s.Zombie {
				out = append(out, s)
			}
		}
		st.Subs = out
	}
	saveStore(st)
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

type MatrixRow struct {
	Name string `json:"name"`
	YT   int    `json:"yt"`
	GG   int    `json:"gg"`
	TG   int    `json:"tg"`
	WW   int    `json:"ww"`
}

// 最近一次全量矩阵结果。池子是有限的，节点大面积失效时池内会全死，
// 必须能从这一刻的全网活节点里扩池，否则切换器永远切不出去。
// 取某一站点维度的延迟，返回 0 表示未测。只用于矩阵视图。
// 节点对某站点是否可用：读唯一健康表。没测过的不否决，交给探测兜底。
func nodeAliveFor(key, name string) bool {
	site := siteIndex(key)
	if site < 0 {
		return true
	}
	d, known := hSite(name, site)
	if !known {
		return true
	}
	return d > 0
}

var (
	probeMu     sync.Mutex
	probeTokens float64
	probeLast   = time.Now()

	winMu  sync.Mutex
	winRes []bool
)

const (
	probeBaseRate   = 6.0              // 令牌桶基础速率：每秒 6 个探测请求
	probeBurst      = 12.0             // 突发上限
	probeMatrixRate = 4.0              // 矩阵批量探测期间降到 4/s，比日常更保守，避免集中打节点/订阅源
	probeMaxWait    = 12 * time.Second // 单个探测最多等令牌 12 秒。3 秒会让排队中的请求被大批判死（假阴性），
	// 限速本身不变（仍 6/s），只是允许请求多等一会儿，不增加对节点的压力
	coolSec = 300 // 失败节点冷却 5 分钟：30 分钟太长，一次抖动就会让好节点半小时不参与
)

// probeGate 令牌桶，平滑探测速率，防止瞬时并发形成"一次全压"
// 矩阵批量探测进行中。为 1 时：全局速率压到 probeMatrixRate，且其他探测循环让路，
// 保证任何时刻只有一个探测源在打，绝不叠加成"快打"。
var matrixActive int32

func probeGate() bool {
	deadline := time.Now().Add(probeMaxWait)
	for {
		f := backoffFactor()
		rate := probeBaseRate
		if atomic.LoadInt32(&matrixActive) == 1 {
			// 矩阵是全量测速，节点大面死亡时失败率必然高，若再吃退避惩罚会降到 1/s，
			// 6 分钟的活拖成 20 多分钟。这里固定 4/s：仍在 6/s 上限内，不构成连打。
			rate = probeMatrixRate
			f = 1.0
		}
		probeMu.Lock()
		now := time.Now()
		probeTokens += now.Sub(probeLast).Seconds() * (rate / f)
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

func recordProbe(ok bool) {
	winMu.Lock()
	winRes = append(winRes, ok)
	if len(winRes) > 100 {
		winRes = winRes[len(winRes)-100:]
	}
	winMu.Unlock()
}

// backoffFactor 全局失败率越高，探测越慢（1.0 ~ 6.0）
func backoffFactor() float64 {
	winMu.Lock()
	defer winMu.Unlock()
	if len(winRes) < 30 {
		return 1.0
	}
	bad := 0
	for _, r := range winRes {
		if !r {
			bad++
		}
	}
	rate := float64(bad) / float64(len(winRes))
	if rate < 0.3 {
		return 1.0
	}
	f := 1.0 + (rate-0.3)*8
	if f > 6 {
		f = 6
	}
	return f
}

// 全量测速专用：给偏慢的节点留足 5 秒，避免把能用的判成不可用
func probeCore(name, target string, force bool) int {
	return probeCoreT(name, target, force, 3000)
}

// probeCoreT 允许指定单次探测超时。全量测速用更宽的 5000ms：
// 免费节点 RTT 常 1.5-2.5s，3s 超时会把"其实能用但偏慢"的节点判死，
// 表现就是用户说的"TG 里能用、这儿显示不可用"。
func probeCoreT(name, target string, force bool, timeoutMs int) int {
	atomic.AddInt32(&mxProbes, 1)
	if !force && hCooling(name) {
		return 0
	}
	// force 只跳过“冷却”，不跳过令牌桶：否则切换器每 12 秒对整池裸打，
	// 叠加补池探测就会变成连打，容易被节点侧风控直接封掉。
	if !probeGate() {
		return 0 // 被限速/排队跳过，不是节点失败，不写健康表
	}
	p := "/proxies/" + url.PathEscape(name) + "/delay?url=" + url.QueryEscape(target) + "&timeout=" + strconv.Itoa(timeoutMs)
	b, err := ctrl("GET", p, nil)
	if err != nil {
		recordProbe(false)
		return -1
	}
	var m map[string]interface{}
	if json.Unmarshal(b, &m) != nil {
		recordProbe(false)
		return -1
	}
	if v, ok := m["delay"].(float64); ok {
		d := int(v)
		// 顶到超时上限的数字不是"可用"，是没打通：按失败处理，避免假可用节点塞满池
		if d >= timeoutMs-100 {
			recordProbe(false)
			return -1
		}
		recordProbe(true)
		return d
	}
	recordProbe(false)
	return -1
}

// 矩阵探测是全模块最重的操作（全量节点 × 4 目标，受令牌桶限速约 200 秒起）。
// 必须有结果缓存 + 并发合并：否则 UI 刷新、开机 apply、切换器同时要数据时会重复跑，
// 互相拖死并让手机长时间高负载。
var (
	mxMu      sync.Mutex
	mxRunning bool
	mxLast    []MatrixRow
	mxLastAt  time.Time

	// 全量测速进度，供“一键重拉并测速”按钮显示
	mxDone   int32
	mxTotal  int32
	mxRound  int32 // 测速轮次，用于给"上轮全灭"的节点轮换复检站点
	mxProbes int32 // 一轮测速实际发出的探测次数（分段计时用）
)

// 切换判定要"连续失败"才成立。
// 单次探测失败很容易发生在限速排队、矩阵批量探测、WiFi/蜂窝切换的瞬间，
// 一失败就换节点会造成来回抽搐：既让用户感到断流，又平白消耗节点连接，
// 频繁换 IP 反而更容易被上游风控盯上。
var (
	swStreak   = map[string]int{}
	swStreakMu sync.Mutex
)

const mxTTL = 5 * time.Minute

// 连续多少轮全量矩阵一个节点都出不去，才在 UI 上打僵尸标记。
// 免费源抖动大，单轮为 0 很常见（上游轮换、限速排队），一轮就标会误伤。
const badMarkRounds = 2

// subHealthSync 把一轮全量矩阵的结果回写到每条订阅上。
// 匹配口径是 server:port：订阅里的原始节点与 config.yaml 里的节点同名不同名前缀，
// 只有地址端口是稳定的对应关系。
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
	nodeKey := map[string]string{} // 配置里的节点名 -> server:port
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
	for _, r := range rows {
		sp, ok := nodeKey[r.Name]
		if !ok {
			continue
		}
		if r.YT > 0 || r.GG > 0 || r.TG > 0 || r.WW > 0 {
			avail[sp] = true
		}
	}

	st := loadStore()
	now := ts("01-02 15:04")
	for i := range st.Subs {
		s := &st.Subs[i]
		inCfg, al := 0, 0
		for _, n := range s.Nodes {
			sp := fmt.Sprintf("%s:%d", n.Server, n.Port)
			if !cfgSet[sp] {
				continue
			}
			inCfg++
			if avail[sp] {
				al++
			}
		}
		s.Alive = al
		s.LastChk = now
		// 停用、拉取失败、没有节点明细的订阅不参与判定
		if s.Disabled || s.Err != "" || len(s.Nodes) == 0 {
			continue
		}
		// inCfg==0 表示这条订阅的节点全部被前面的订阅去重认领了。
		// 去重不等于没贡献：节点确实在配置里，只是记在了认领方名下，
		// 可用性也已经体现在那一方的 alive 上。这种情况本订阅无法判定，
		// 不能当成 0 可用，更不能误标——直接撤销标记、按未判定处理。
		if inCfg == 0 {
			s.Bad = 0
			s.Zombie = false
			continue
		}
		if al == 0 {
			s.Bad++
		} else {
			s.Bad = 0
		}
		s.Zombie = s.Bad >= badMarkRounds
	}
	saveStore(st)
	logf("sub health: %d subs marked, %d zombie", len(st.Subs), func() int {
		n := 0
		for _, s := range st.Subs {
			if s.Zombie {
				n++
			}
		}
		return n
	}())
}

// 全量测速专用：0 表示被限速排队跳过，不是节点失败，必须重试再判，
// 否则并发一挤就会把好节点记成"不通"。
func probeURLRetry(name, target string) int {
	// 只重试一次：原来 3 次 × 5 秒 + 每次最多等 12 秒令牌，
	// 单个节点能吃掉 50 秒以上，是全量测速另一个时间黑洞。
	for i := 0; i < 2; i++ {
		if d := probeCoreT(name, target, false, 5000); d != 0 {
			return d
		}
	}
	return 0
}

func matrixRun() []MatrixRow {
	mxMu.Lock()
	if mxRunning {
		old := mxLast
		mxMu.Unlock()
		return old
	}
	if len(mxLast) > 0 && time.Since(mxLastAt) < mxTTL {
		old := mxLast
		mxMu.Unlock()
		return old
	}
	mxRunning = true
	mxMu.Unlock()

	atomic.StoreInt32(&matrixActive, 1)
	defer atomic.StoreInt32(&matrixActive, 0)

	names := listNodes()
	if len(names) == 0 {
		// 节点表空（配置正在重建、或模块被关掉时核心拉不到 proxies）时
		// 绝不能跑一轮"0 个节点"的矩阵：那会刷新时间戳、误导四池判断。
		mxMu.Lock()
		mxRunning = false
		mxMu.Unlock()
		logf("matrix skip: 节点表为空，本轮不测")
		return nil
	}
	names = orderForTest(names)
	t0 := time.Now()
	atomic.StoreInt32(&mxProbes, 0)
	rows := make([]MatrixRow, len(names))
	for i := range rows {
		rows[i] = MatrixRow{Name: names[i], YT: -1, GG: -1, TG: -1, WW: -1}
	}
	atomic.StoreInt32(&mxDone, 0)
	atomic.StoreInt32(&mxTotal, int32(len(names)))
	// 25 并发配合 4/s 令牌桶时，令牌一放就是十几个连接同时打出去，
	// 突发峰值足以让链路侧判定为扫描。压到 6，限速由 probeGate 统一把关。
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup

	// 第零段：端口预筛。一个节点一次 TCP，8 并发、2 秒超时，与建配置同一档。
	// 端口都不通的节点根本不可能代理成功，直接判死；
	// 否则它们要在第一段白等 5 个 URL × 5 秒，这才是全量测速慢的元凶。
	ep := nodeEndpoints()
	deadNode := make([]bool, len(names))
	tsem := make(chan struct{}, 8)
	for i := range names {
		if ep[names[i]] == "" {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tsem <- struct{}{}
			defer func() { <-tsem }()
			c, err := net.DialTimeout("tcp", ep[names[i]], 2*time.Second)
			if err != nil {
				deadNode[i] = true
				return
			}
			c.Close()
			time.Sleep(60 * time.Millisecond)
		}(i)
	}
	wg.Wait()
	t1 := time.Now() // TCP 预筛结束

	// 判活顺序：Google(gstatic) → Telegram → YouTube → 通用站点。
	// 只拿 Google 判生死会把"gstatic 被墙但别的站通"的节点直接判死，
	// 后面三个站一枪不打，就出现"TG 明明能用却显示不可用"。
	// egressURL(google generate_204) 不再单列：和 gstatic 同一家，
	// 多打这一枪只会让每个 Google 不通的节点多等 5 秒。
	probeList := []struct {
		site int
		url  string
	}{
		{siteGG, testURL},
		{siteTG, urlTG},
		{siteYT, urlYT},
		{siteWW, urlWWW},
	}
	// 上轮四站全灭的节点本轮只打一枪，站点按"测速轮次"轮换：
	// 每按一次全量测速轮次 +1，四轮之内一定换站复检到（不是抽样，节点全都测）。
	round := int(atomic.AddInt32(&mxRound, 1))
	setDelay := func(row *MatrixRow, site, d int) { // 同时写进唯一健康表
		switch site {
		case siteGG:
			row.GG = d
		case siteTG:
			row.TG = d
		case siteYT:
			row.YT = d
		case siteWW:
			row.WW = d
		}
		hSetSite(row.Name, site, d)
	}

	// 第一段：判活。命中哪个站就记哪个站的延迟，命中即停，不再浪费探测。
	alive := make([]bool, len(names))
	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if deadNode[i] {
				for site := 0; site < siteN; site++ {
					hSetSite(names[i], site, -1)
				}
				hFail(names[i])
				atomic.AddInt32(&mxDone, 1)
				return
			}
			deadBefore := true
			for s := 0; s < siteN; s++ {
				if d, ok := hSite(names[i], s); !ok || d != -1 {
					deadBefore = false
					break
				}
			}
			tries := probeList
			if deadBefore {
				k := (round + i) % len(probeList)
				tries = probeList[k : k+1]
			}
			// 单节点判活总预算 14 秒：余额不足就不再开新枪。
			// 死节点原来要 5 站 × 5 秒（25 秒）全等一遍，是全量测速慢的主因。
			// 单节点预算：上轮全灭的 14 秒（只打一枪，够用）；
			// 上轮还活着的给 20 秒，四个站每个 5 秒都能轮到，
			// 避免"刚变慢一下"的好节点被预算截断记成不通。
			bud := 14
			for s := 0; s < siteN; s++ {
				if d, ok := hSite(names[i], s); ok && d > 0 {
					bud = 20
					break
				}
			}
			budget := time.Now().Add(time.Duration(bud) * time.Second)
			hit := false
			for _, p := range tries {
				left := int(time.Until(budget).Milliseconds())
				if left < 600 {
					break
				}
				if left > 5000 {
					left = 5000
				}
				d := probeCoreT(names[i], p.url, false, left)
				if d == 0 {
					d = probeCoreT(names[i], p.url, false, left) // 限速跳过，重试一次
				}
				if d < 0 && !deadBefore {
					hSetSite(names[i], p.site, -1) // 真失败才算这一站不通
				}
				if d > 0 {
					setDelay(&rows[i], p.site, d)
					hit = true
					break
				}
			}
			alive[i] = hit
			// 节点级成败：四个站点一个都不通才算死，避免"只通 TG"被整体冷却
			if hit {
				hOK(names[i])
			} else {
				hFail(names[i])
			}
			atomic.AddInt32(&mxDone, 1)
		}(i)
	}
	wg.Wait()
	t2 := time.Now() // 判活结束

	// 第二段：活着的节点把剩下三个站测全（Google 已在判活段测过，不重复打）
	aliveN := 0
	for _, a := range alive {
		if a {
			aliveN++
		}
	}
	if aliveN > 0 {
		atomic.StoreInt32(&mxTotal, int32(len(names)+aliveN*3))
		sites := []struct {
			site int
			url  string
		}{{siteYT, urlYT}, {siteTG, urlTG}, {siteWW, urlWWW}}
		for i := range names {
			if !alive[i] {
				continue
			}
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				for _, st := range sites {
					// 分站补测超时压到 3 秒：这一段占了整轮一半时间，
					// 全是"已经能用的节点在别的站上挂住干等"。3 秒还不通的站，
					// 就算真通也不是能用的延迟，记 -1 不影响实际体验。
					d := probeCoreT(names[i], st.url, false, 3500)
					if d == 0 {
						d = probeCoreT(names[i], st.url, false, 3500)
					}
					if d < 0 {
						hSetSite(names[i], st.site, -1)
					} else if d > 0 {
						setDelay(&rows[i], st.site, d)
					}
					atomic.AddInt32(&mxDone, 1)
				}
			}(i)
		}
		wg.Wait()
	}
	t3 := time.Now() // 分站补测结束
	// 一轮矩阵跑完才有真实可用性，此时把结果按 server:port 回写到各订阅
	subHealthSync(rows)

	// 健康表已经按站写好了（setDelay 里同步落表），这里只管时间戳
	hSetAt(ts("15:04"))

	mxMu.Lock()
	mxLast = rows
	mxLastAt = time.Now()
	mxRunning = false
	mxMu.Unlock()
	// 分段计时：提速必须靠数据定位，不能靠猜。
	// s0=TCP 预筛 / s1=判活 / s2=分站补测 / probes=实际发出的探测次数
	logf("matrix timing: s0=%.1fs s1=%.1fs s2=%.1fs total=%.1fs probes=%d alive=%d",
		t1.Sub(t0).Seconds(), t2.Sub(t1).Seconds(), t3.Sub(t2).Seconds(),
		t3.Sub(t0).Seconds(), atomic.LoadInt32(&mxProbes), aliveN)
	return rows
}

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
	running := mxRunning
	rows := mxLast
	mxMu.Unlock()
	// 只有显式重测才启动全量矩阵。
	// 早期按 5 分钟 TTL 自动重跑，而一轮全量矩阵要十几分钟，缓存永远处于
	// 过期状态，导致每次刷新页面都再触发一轮全量探测：既浪费流量，又构成
	// 实质上的连续快打，有触发上游风控封节点的风险。
	// 开机与首次进入都不再自动探测——节点池已由 applyPoolsFromDisk 从磁盘恢复。
	if !running && force {
		running = true
		go matrixRun()
	}
	if rows == nil {
		rows = []MatrixRow{}
	}
	yt, gg, tg, www := 0, 0, 0, 0
	for _, x := range rows {
		if x.YT > 0 {
			yt++
		}
		if x.GG > 0 {
			gg++
		}
		if x.TG > 0 {
			tg++
		}
		if x.WW > 0 {
			www++
		}
	}
	writeJSON(w, map[string]interface{}{"rows": rows, "running": running, "ok": map[string]int{"yt": yt, "gg": gg, "tg": tg, "www": www}})
}

// 开机恢复：直接用磁盘上的池重建组，不跑矩阵。
// 全量矩阵受限速约束要数分钟，开机时跑它等于开局几分钟没有可用池。
// 池是状态真源，磁盘有就直接用；矩阵只用于“重测刷新”。
func applyPoolsFromDisk() int {
	p := loadPools()
	total := len(p.YT) + len(p.GG) + len(p.TG) + len(p.WW)
	if total == 0 {
		return 0
	}
	mu.Lock()
	err := setGroupProxies(p.YT, p.GG, p.TG, p.WW, nil)
	mu.Unlock()
	if err != nil {
		logf("boot restore pools failed: %v", err)
		return 0
	}
	logf("boot restore pools ok yt=%d gg=%d tg=%d www=%d", len(p.YT), len(p.GG), len(p.TG), len(p.WW))
	return total
}

func setGroupProxies(yt, gg, tg, www, all []string) error {
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return err
	}
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return err
	}
	if gs, ok := cfg["proxy-groups"].([]interface{}); ok {
		for _, g := range gs {
			gm, ok := g.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := gm["name"].(string)
			var pick []string
			switch name {
			case "AUTO-YT":
				pick = yt
			case "AUTO-GG":
				pick = gg
			case "AUTO-TG":
				pick = tg
			case "AUTO-WWW":
				pick = www
			default:
				continue
			}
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
	// force 重载会把每个组的当前选择重置成第一个候选，而第一个往往就是刚被换掉的死节点。
	// 重载后立刻按实测延迟把四个组拨回可用节点，否则会出现“刚切好又被重置”的循环。
	restoreGroupChoice("AUTO-YT", yt)
	restoreGroupChoice("AUTO-GG", gg)
	restoreGroupChoice("AUTO-TG", tg)
	restoreGroupChoice("AUTO-WWW", www)
	return nil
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

// 保护位：新测出的节点先占位，空位用上一轮池里的成员按原顺序补满。
// 只有连续两次没测通（Fail>=2）的才真正踢出，避免一次探测抖动就把池子清空。
func poolKeepOld(fresh, old []string, site int, label string) []string {
	if len(old) == 0 || len(fresh) >= poolCap {
		return fresh
	}
	seen := make(map[string]bool, len(fresh))
	for _, n := range fresh {
		seen[n] = true
	}
	kept := 0
	for _, n := range old {
		if len(fresh) >= poolCap {
			break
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

func applyMatrix() (map[string]int, error) {
	loadSec()
	// 先记下当前四池，一会儿当"保护位"用：测速结果偏少时不至于把池子削空
	oldP := loadPools()
	rows := matrixRun()
	if len(rows) == 0 {
		return nil, fmt.Errorf("没有节点")
	}
	all := make([]string, 0, len(rows))
	for _, x := range rows {
		all = append(all, x.Name)
	}
	sortRows := func(get func(MatrixRow) int) []string {
		rs := make([]MatrixRow, 0, len(rows))
		for _, x := range rows {
			if get(x) > 0 {
				rs = append(rs, x)
			}
		}
		// 同延迟下优先 TLS 系节点，但不再因为"没有 TLS"就把节点排除进池：
		// 纯 SS 只要能通这一站，就该进这一站的池，否则大量可用节点被白扔。
		sort.Slice(rs, func(i, j int) bool {
			si, sj := getSec(rs[i].Name), getSec(rs[j].Name)
			if si != sj {
				return si > sj
			}
			return get(rs[i]) < get(rs[j])
		})
		out := make([]string, 0, len(rs))
		for _, x := range rs {
			out = append(out, x.Name)
		}
		// 不再兜底补"别的站能通"的节点：对该站点来说它就是连不通的，
		// 进池只会让 keepOrSet 挂在死节点上反复切。宁可为空也不放不可用节点。
		return out
	}
	yt := sortRows(func(x MatrixRow) int { return x.YT })
	gg := sortRows(func(x MatrixRow) int { return x.GG })
	tg := sortRows(func(x MatrixRow) int { return x.TG })
	www := sortRows(func(x MatrixRow) int { return x.WW })
	if len(yt) > poolCap {
		yt = yt[:poolCap]
	}
	if len(gg) > poolCap {
		gg = gg[:poolCap]
	}
	if len(tg) > poolCap {
		tg = tg[:poolCap]
	}
	if len(www) > poolCap {
		www = www[:poolCap]
	}
	// 共享核心：至少覆盖 3 个目标、TLS 系、平均延迟达标的最快节点，四组共用并排在最前
	type shareRow struct {
		name string
		avg  int
	}
	var shares []shareRow
	for _, x := range rows {
		cnt, sum := 0, 0
		if x.YT > 0 {
			cnt++
			sum += x.YT
		}
		if x.GG > 0 {
			cnt++
			sum += x.GG
		}
		if x.TG > 0 {
			cnt++
			sum += x.TG
		}
		if x.WW > 0 {
			cnt++
			sum += x.WW
		}
		// 共享核心：至少覆盖 2 个目标、平均延迟达标的最快节点，四组共用并排在最前。
		// 不要求必须 TLS：能同时通多个站的节点就该共享。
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
	// 共享节点排在前面，但整池总量硬卡在 poolCap，超出的直接丢弃，
	// 不允许"共享 6 个 + 各站 5 个"这种叠加把池撑爆。
	mergePool := func(base, extra []string) []string {
		out := make([]string, 0, poolCap)
		seen := map[string]bool{}
		push := func(list []string) {
			for _, n := range list {
				if len(out) >= poolCap {
					return
				}
				if seen[n] {
					continue
				}
				seen[n] = true
				out = append(out, n)
			}
		}
		push(extra)
		push(base)
		return out
	}
	yt = mergePool(shareList, yt)
	gg = mergePool(shareList, gg)
	tg = mergePool(shareList, tg)
	www = mergePool(shareList, www)
	yt = poolKeepOld(yt, oldP.YT, siteYT, "YT")
	gg = poolKeepOld(gg, oldP.GG, siteGG, "GG")
	tg = poolKeepOld(tg, oldP.TG, siteTG, "TG")
	www = poolKeepOld(www, oldP.WW, siteWW, "WW")
	mu.Lock()
	snap, snapErr := snapBegin("apply")
	err := setGroupProxies(yt, gg, tg, www, all)
	if err == nil {
		p := loadPools()
		p.YT, p.GG, p.TG, p.WW = yt, gg, tg, www
		p.Share = shareList
		p.Cursor = 0
		p.LastApply = ts("2006-01-02 15:04:05")
		lastReload = time.Now()
		savePools(p)
	}
	mu.Unlock()
	if err != nil {
		if snapErr == nil {
			snapRollback(snap)
		}
		return nil, err
	}
	// 事务验证：配置写坏 / 组缺失 / 核心不可用，一律整体回退到应用前的快照
	if verr := txnVerify(); verr != nil {
		logf("apply verify failed: %v -> rollback", verr)
		if snapErr == nil {
			snapRollback(snap)
		}
		restartCore()
		return nil, verr
	}
	keepOrSet := func(gname, key, first string, list []string) {
		cur := groupNow(gname)
		if cur != "" {
			inPool := false
			for _, n := range list {
				if n == cur {
					inPool = true
					break
				}
			}
			// 只在新池内、且对该站点确实可用，才保持不动；
			// 若它已从可用列表里掉出去，直接换池首，避免挂在死节点上等切换器
			if inPool && nodeAliveFor(key, cur) {
				return
			}
		}
		setGroupNow(gname, first)
	}
	if len(yt) > 0 {
		keepOrSet("AUTO-YT", "yt", yt[0], yt)
	}
	if len(gg) > 0 {
		keepOrSet("AUTO-GG", "gg", gg[0], gg)
	}
	if len(tg) > 0 {
		keepOrSet("AUTO-TG", "tg", tg[0], tg)
	}
	if len(www) > 0 {
		keepOrSet("AUTO-WWW", "www", www[0], www)
	}
	logf("matrix applied: yt=%d gg=%d tg=%d www=%d share=%d", len(yt), len(gg), len(tg), len(www), len(shareList))
	return map[string]int{"yt": len(yt), "gg": len(gg), "tg": len(tg), "www": len(www), "share": len(shareList)}, nil
}

// 一键救急：重拉全部订阅 → 全量测速 → 自动把可用节点灌进四个池并切过去。
// 整个过程异步跑，页面轮询 state.revive 看进度，绝不让请求挂着。
var (
	rvMu    sync.Mutex
	rvOn    bool
	rvStage string
	rvMsg   string
	rvStart string
	rvEnd   string
)

func rvSet(stage, msg string) {
	rvMu.Lock()
	rvStage, rvMsg = stage, msg
	rvMu.Unlock()
	rvLogAdd(stage, msg, int(atomic.LoadInt32(&mxDone)), int(atomic.LoadInt32(&mxTotal)))
}

// rvLog 任务进度历史：常驻显示在页面上，用来判断"到底卡在哪/有没有出错"
type rvLogItem struct {
	T     string `json:"t"`
	Stage string `json:"stage"`
	Msg   string `json:"msg"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
}

var (
	rvLogMu sync.Mutex
	rvLog   []rvLogItem
)

func rvLogAdd(stage, msg string, done, total int) {
	rvLogMu.Lock()
	defer rvLogMu.Unlock()
	if n := len(rvLog); n > 0 {
		l := rvLog[n-1]
		if l.Stage == stage && l.Msg == msg && l.Done == done && l.Total == total {
			return
		}
	}
	rvLog = append(rvLog, rvLogItem{T: ts("15:04:05"), Stage: stage, Msg: msg, Done: done, Total: total})
	if len(rvLog) > 40 {
		rvLog = rvLog[len(rvLog)-40:]
	}
}

func rvLogSnapshot() []rvLogItem {
	rvLogMu.Lock()
	defer rvLogMu.Unlock()
	out := make([]rvLogItem, len(rvLog))
	copy(out, rvLog)
	return out
}

// 测速期间每 5 秒打一条进度，停止不动就说明卡住了
func startRvTicker(label string) func() {
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				d := int(atomic.LoadInt32(&mxDone))
				tot := int(atomic.LoadInt32(&mxTotal))
				if tot > 0 {
					rvLogAdd("test", fmt.Sprintf("%s：已测 %d/%d", label, d, tot), d, tot)
				}
			case <-stop:
				return
			}
		}
	}()
	return func() { close(stop) }
}

func reviveHandler(w http.ResponseWriter, r *http.Request) {
	// 只接受 POST：以前 GET 也能启动一轮全量测速，
	// 浏览器预取、页面刷新、随手打开链接都会误触发，白打几百次探测。
	if r.Method != "POST" {
		w.WriteHeader(405)
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "只接受 POST"})
		return
	}
	rvMu.Lock()
	if rvOn {
		rvMu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true, "running": true})
		return
	}
	rvOn, rvStage, rvMsg, rvStart, rvEnd = true, "test", "正在全量测速", ts("15:04"), ""
	rvMu.Unlock()
	go reviveRun()
	writeJSON(w, map[string]interface{}{"ok": true, "running": true})
}

// reviveRun 只做全量测速 + 重排四池，不联网重拉订阅。
// 订阅拉取统一交给自动更新（autoUpdate），避免手动重拉和自动更新抢同一批源。
func reviveRun() {
	defer func() {
		rvMu.Lock()
		rvOn = false
		rvEnd = ts("15:04")
		rvMu.Unlock()
	}()
	before := loadPools()
	// 旧测速结果作废，冷却表整体清空，保证真的一节点一测
	mxMu.Lock()
	mxLastAt = time.Time{}
	mxMu.Unlock()
	hClearCoolAll()

	rvSet("test", "开始全量测速（不重拉订阅，约 3-6 分钟）")
	stopTick := startRvTicker("全量测速")
	res, err := applyMatrix()
	stopTick()
	if err != nil {
		rvSet("fail", "测速/应用失败："+err.Error())
		return
	}
	after := loadPools()
	chg := 0
	for _, pair := range [][2][]string{
		{before.YT, after.YT}, {before.GG, after.GG}, {before.TG, after.TG}, {before.WW, after.WW},
	} {
		m := map[string]bool{}
		for _, x := range pair[0] {
			m[x] = true
		}
		for _, x := range pair[1] {
			if !m[x] {
				chg++
			}
		}
	}
	logf("speedtest: 全量测速完成，新进池%d", chg)
	rvSet("done", fmt.Sprintf("全量测速完成，新进池 %d 个 ｜ YT %d / GG %d / TG %d / WW %d",
		chg, res["yt"], res["gg"], res["tg"], res["www"]))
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
// 文件存到哪儿由手机端决定（APK 壳调系统"保存到"选择器），
// 只有浏览器直接打开时才兜底写 Download 目录。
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
		if kind == "" {
			kind = "auto"
			if strings.Contains(u, "{DATE}") {
				kind = "daily"
			}
		}
		cands = append(cands, cand{nm, kind, u})
	}
	if len(cands) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "文件里没有订阅链接（要 http/https 开头）"})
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
		saveStore(st)
	}
	total := len(st.Subs)
	mu.Unlock()
	if added == 0 {
		writeJSON(w, map[string]interface{}{"ok": true, "added": 0, "skipped": skipped, "total": total, "msg": "这些订阅已经在列表里了"})
		return
	}
	logf("import: %s 新增 %d 条，跳过 %d 条，共 %d 条", req.Name, added, skipped, total)
	rvMu.Lock()
	busy := rvOn
	if !busy {
		rvOn, rvStage, rvMsg, rvStart, rvEnd = true, "fetch", "导入订阅，正在联网拉取", ts("15:04"), ""
	}
	rvMu.Unlock()
	if !busy {
		go importRun("导入订阅")
	}
	writeJSON(w, map[string]interface{}{"ok": true, "added": added, "skipped": skipped, "total": total})
}

func importRun(label string) {
	defer func() {
		rvMu.Lock()
		rvOn = false
		rvEnd = ts("15:04")
		rvMu.Unlock()
	}()
	rvSet("fetch", label+"：正在重建配置")
	var total int
	func() {
		mu.Lock()
		defer mu.Unlock()
		total, _, _ = buildConfig()
	}()
	mxMu.Lock()
	mxLastAt = time.Time{}
	mxMu.Unlock()
	hClearCoolAll()
	rvSet("test", fmt.Sprintf("已重建 %d 个节点，开始全量测速（约 3-6 分钟）", total))
	stopTick := startRvTicker("导入后测速")
	res, err := applyMatrix()
	stopTick()
	if err != nil {
		rvSet("fail", "测速/应用失败："+err.Error())
		return
	}
	rvSet("done", fmt.Sprintf("%s 完成：%d 个节点 ｜ YT %d / GG %d / TG %d / WW %d",
		label, total, res["yt"], res["gg"], res["tg"], res["www"]))
}

func afterBuild() {
	time.Sleep(8 * time.Second)
	if _, err := applyMatrix(); err != nil {
		logf("after-build matrix failed: %v", err)
	}
}

type Pools struct {
	V         int      `json:"v"`
	YT        []string `json:"yt"`
	GG        []string `json:"gg"`
	TG        []string `json:"tg"`
	WW        []string `json:"www"`
	Share     []string `json:"share"`
	Cursor    int      `json:"cursor"`
	LastApply string   `json:"last_apply"`
}

// 状态 schema 版本。改了字段语义就 +1，loadPools 据此判断能否直接使用。
const poolSchemaV = 2

const poolCap = 5

const poolFloor = 5

var lastReload time.Time

func loadPools() Pools {
	var p Pools
	b, err := os.ReadFile(pth("pools.json"))
	if err == nil {
		if json.Unmarshal(b, &p) != nil {
			// 真损坏（半截 JSON / 掉电写坏）：留档后回退默认，绝不让坏状态带着跑
			os.Rename(pth("pools.json"), pth("pools.json.corrupt"))
			logf("pools.json corrupt (%dB), backed up and reset", len(b))
			p = Pools{}
		} else if p.V > 0 && p.V != poolSchemaV {
			// 已知的旧版本：能读就用，补齐版本号，避免误清用户池
			logf("pools.json old schema v%d -> v%d", p.V, poolSchemaV)
		}
	}
	p.V = poolSchemaV
	return p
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

func pruneSnaps() {
	root := filepath.Join(dataDir, "snap")
	es, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var names []string
	for _, e := range es {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) <= snapKeep {
		return
	}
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
	if !ok || len(gs) < 4 {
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
			if gs, g := cfg["proxy-groups"].([]interface{}); g && len(gs) >= 4 {
				ok = true
			}
		}
	}
	if ok {
		return
	}
	root := filepath.Join(dataDir, "snap")
	es, _ := os.ReadDir(root)
	var names []string
	for _, e := range es {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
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
		if gs, g := cfg["proxy-groups"].([]interface{}); !g || len(gs) < 4 {
			continue
		}
		if werr := writeFileAtomic(pth("config.yaml"), sb, 0644); werr == nil {
			logf("boot self-heal: config restored from snap/%s", n)
			return
		}
	}
	logf("boot self-heal: config unusable and no valid snapshot, will rebuild on next build")
}

func savePools(p Pools) {
	b, _ := json.Marshal(p)
	writeFileAtomic(pth("pools.json"), b, 0644)
}

// 节点对外延迟快照：四个站点里最快的那个。仅用于展示与日志，
// 判活/进出池一律按站点查 hSite，不能用这个合并值顶替。
// 单节点对外延迟。ok=false 表示一个站点都没测过。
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

// 池修剪只看这一站的实测结果：测过不通(-1)立刻踢，没测过(0)不算死。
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

// 补池只替换"这一站已经测死不用的"节点，池满且都活着就不动，
// 避免每轮都重载配置（重载会把组选择重置回第一个候选）。
func addBest(pool []string, node string, site int) ([]string, bool) {
	for _, x := range pool {
		if x == node {
			return pool, false
		}
	}
	if len(pool) >= poolCap {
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
	pool = append(pool, node)
	return pool, true
}

func poolUsable(list []string, site int) bool {
	for _, n := range list {
		if d, known := hSite(n, site); known && d > 0 {
			return true
		}
	}
	return false
}

// 该站实测可用里挑最快的 n 个：延迟差 30% 以内再比协议等级。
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

func inPool(p Pools, n string) bool {
	for _, x := range p.YT {
		if x == n {
			return true
		}
	}
	for _, x := range p.GG {
		if x == n {
			return true
		}
	}
	for _, x := range p.TG {
		if x == n {
			return true
		}
	}
	for _, x := range p.WW {
		if x == n {
			return true
		}
	}
	return false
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
	powProbeAt  = time.Now() // 上一次切换/守夜探测时间
	powOffSince time.Time    // 关屏起始时刻，仅用于日志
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

// powProbeEvery 切换/守夜探测间隔：亮屏 12 秒，关屏 60 秒。
func powProbeEvery() time.Duration {
	if powStageOf() == "sleep" {
		return 60 * time.Second
	}
	return 12 * time.Second
}

func powProbeDue() bool {
	every := powProbeEvery()
	powMu.Lock()
	defer powMu.Unlock()
	if time.Since(powProbeAt) < every {
		return false
	}
	powProbeAt = time.Now()
	return true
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
		powProbeAt = time.Time{} // 阶段变了立刻允许一次探测，别让关屏瞬间的切换拖到 60 秒后
	}
}

func groupNow(group string) string {
	b, err := ctrl("GET", "/proxies/"+group, nil)
	if err != nil {
		return ""
	}
	var m struct {
		Now string `json:"now"`
	}
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	return m.Now
}

func setGroupNow(group, node string) error {
	b, err := json.Marshal(map[string]string{"name": node})
	if err != nil {
		return err
	}
	_, err = ctrl("PUT", "/proxies/"+group, b)
	return err
}

var lastSwitch time.Time
var lastFastSwitch time.Time

// 该站点最快的几个备用节点（不看池），按延迟升序，延迟接近时优先 TLS。
func pickLive(site int, exclude []string) []string {
	ls := hUsable(site, listNodes())
	skip := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		skip[e] = true
	}
	cands := make([]NodeInfo, 0, len(ls))
	for _, it := range ls {
		if !skip[it.Name] {
			cands = append(cands, it)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].Delay*100 < cands[j].Delay*70 {
			return true
		}
		if cands[j].Delay*100 < cands[i].Delay*70 {
			return false
		}
		si, sj := getSec(cands[i].Name), getSec(cands[j].Name)
		if si != sj {
			return si > sj
		}
		return cands[i].Delay < cands[j].Delay
	})
	out := make([]string, 0, 6)
	for i := 0; i < len(cands) && i < 6; i++ {
		out = append(out, cands[i].Name)
	}
	return out
}

// 池内全死时的兜底：从该站点"已知可用但没入池"的节点里按延迟取最快 12 个，
// 逐个实测确认，确认可用就吸进池。没有已知可用的就返回空，等 poolLoop 下一轮补。
// 不再用"任意站点的延迟"或 lastRows 兜底——那会把只通别的站的节点塞进这一站。
func expandFromAll(site int, now string, slowMS int) (string, int) {
	cand := make([]NodeInfo, 0, 12)
	for _, it := range hUsable(site, listNodes()) {
		if it.Name != now {
			cand = append(cand, it)
		}
	}
	if len(cand) > 12 {
		cand = cand[:12]
	}
	for _, it := range cand {
		dd := probeCoreT(it.Name, siteURL[site], true, 5000)
		if dd < 0 {
			hSetSite(it.Name, site, -1)
			continue
		}
		if dd == 0 {
			continue
		}
		hSetSite(it.Name, site, dd)
		if dd > slowMS {
			continue
		}
		p := loadPools()
		list := poolList(&p, site)
		if np, ch := addBest(*list, it.Name, site); ch {
			*list = np
			savePools(p)
		}
		logf("expand %s: pool exhausted -> %s(%d)", siteKey[site], it.Name, dd)
		return it.Name, dd
	}
	return "", 0
}

func switcherTick() {
	// 不因矩阵在跑而停摆：令牌桶已把总速率压住，叠加不会超限；
	// 但切换器停了会导致当前节点死了没人切，直接断网。
	p := loadPools()
	for site := 0; site < siteN; site++ {
		gname := siteGroup[site]
		now := groupNow(gname)
		if now == "" {
			continue
		}
		slowMS := slowDelayMS
		if site == siteWW {
			slowMS = 2500 // 通用站首字节普遍偏慢，放宽阈值避免每轮误判空转
		}
		d := probeCoreT(now, siteURL[site], true, 5000)
		if d > 0 {
			hSetSite(now, site, d)
		}
		bad := d <= 0 || d > slowMS
		if !bad && d > midDelayMS {
			if r := nodeRate(now); r > 0 && r < rateBadBPS {
				bad = true
				logf("rate-drop %s: %s d=%d rate=%dKB/s", gname, now, d, r/1024)
			}
		}
		if !bad {
			swStreakMu.Lock()
			delete(swStreak, gname)
			swStreakMu.Unlock()
			continue
		}
		// 连续失败第 2 次才真正切换：单次失败只记账，不动当前节点。
		swStreakMu.Lock()
		swStreak[gname]++
		streak := swStreak[gname]
		swStreakMu.Unlock()
		if streak < 2 && d > 0 {
			logf("hold %s: %s d=%d streak=%d", gname, now, d, streak)
			continue
		}
		// 完全不通走快速通道：15 秒即可换，不因 60 秒节流把用户卡在死节点上
		if d <= 0 {
			if time.Since(lastFastSwitch) < 15*time.Second {
				continue
			}
			lastFastSwitch = time.Now()
		} else if time.Since(lastSwitch) < 60*time.Second {
			continue
		}

		// 候选只从"这一站实测可用"的池内节点里挑，先按健康表排序，再实测前 3 个确认
		pool := *poolList(&p, site)
		type candT struct {
			n string
			d int
		}
		var cands []candT
		for _, n := range pool {
			if n == now {
				continue
			}
			if dd, known := hSite(n, site); known && dd > 0 {
				cands = append(cands, candT{n, dd})
			}
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
		if len(cands) > 3 {
			cands = cands[:3]
		}
		best, bestD := "", 0
		for _, c := range cands {
			dd := probeCoreT(c.n, siteURL[site], true, 5000)
			if dd < 0 {
				hSetSite(c.n, site, -1)
				continue
			}
			if dd == 0 {
				continue
			}
			hSetSite(c.n, site, dd)
			if dd > slowMS {
				continue
			}
			if best == "" || dd < bestD {
				best, bestD = c.n, dd
			}
		}
		// 池内没有可用的，才向"该站已知可用"的其它节点借
		if best == "" {
			for _, alt := range pickLive(site, pool) {
				dd := probeCoreT(alt, siteURL[site], true, 5000)
				if dd < 0 {
					hSetSite(alt, site, -1)
					continue
				}
				if dd > 0 && dd <= slowMS {
					hSetSite(alt, site, dd)
					best, bestD = alt, dd
					break
				}
			}
		}
		if best == "" {
			best, bestD = expandFromAll(site, now, slowMS)
		}
		if best == "" {
			continue
		}
		if d <= 0 || d > slowMS || bestD*100 < d*70 {
			if err := setGroupNow(gname, best); err == nil {
				lastSwitch = time.Now()
				swStreakMu.Lock()
				delete(swStreak, gname)
				swStreakMu.Unlock()
				logf("switch %s: %s(%d) -> %s(%d)", gname, now, d, best, bestD)
			}
		}
	}
}

// 12 秒一拍：先同步 mihomo history（仅显示兜底），再跑切换判定。
func switcherLoop() {
	for {
		time.Sleep(12 * time.Second)
		if _, err := os.Stat(disabledF); err == nil {
			continue
		}
		syncHistory()
		// 12 秒一拍保持唤醒响应；深睡直接跳过，浅睡/待机靠 powProbeDue 限频
		if !powProbeDue() {
			continue
		}
		switcherTick()
	}
}

// 池内复测：池成员的健康数据超过 poolVerifyTTL 没更新就重测一遍。
// 以前只有全量测速和"当前选中节点"会写健康表，池里非当前成员死了也没人发现，
// 于是一直挂在池里直到下次全量测速——这是"不可用节点不立即踢出"的根因。
// 复测走同一个令牌桶，单轮最多 6 个节点，四站各一枪，失败再补一枪才算死。
// TTL 取 180 秒：死节点最长 3 分钟内被发现踢出，又不至于把探测频率拉高到引发上游反制。
func verifyPoolMembers(p *Pools) {
	const poolVerifyTTL = 180
	now := time.Now().Unix()
	seen := make(map[string]bool)
	var names []string
	for site := 0; site < siteN; site++ {
		for _, n := range *poolList(p, site) {
			if seen[n] {
				continue
			}
			if at := hAtOf(n); at > 0 && now-at < poolVerifyTTL {
				continue
			}
			if hCooling(n) {
				continue
			}
			seen[n] = true
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return
	}
	if len(names) > 6 {
		names = names[:6]
	}
	var wg sync.WaitGroup
	for _, node := range names {
		wg.Add(1)
		go func(node string) {
			defer wg.Done()
			for site := 0; site < siteN; site++ {
				d := probeCoreT(node, siteURL[site], true, 4000)
				if d < 0 {
					// 复核一枪：单次超时可能只是抖动，连续两次不通才算死
					d = probeCoreT(node, siteURL[site], true, 2500)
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

// 补池：每站独立判断。修剪按本站实测，补充只收本站实测可用的节点，
// 补不到就空着等下一轮（用户明确要求：宁可不占位，也不塞连不通的）。
func poolLoop() {
	for {
		if _, err := os.Stat(disabledF); err == nil {
			time.Sleep(30 * time.Second)
			continue
		}
		// 全量测速期间让路：两路同时探测会抢令牌桶，把真能用的节点挤成"跳过"
		if atomic.LoadInt32(&matrixActive) == 1 {
			time.Sleep(10 * time.Second)
			continue
		}
		p := loadPools()
		// 先把池里数据过期的成员实测一遍，死了的下面 prune 立刻踢
		verifyPoolMembers(&p)
		before := poolTotal(p)
		changed := false
		wasIn := map[string]bool{}
		for site := 0; site < siteN; site++ {
			for _, n := range *poolList(&p, site) {
				wasIn[n] = true
			}
		}

		p.YT = prunePool(p.YT, siteYT, &changed)
		p.GG = prunePool(p.GG, siteGG, &changed)
		p.TG = prunePool(p.TG, siteTG, &changed)
		p.WW = prunePool(p.WW, siteWW, &changed)
		p.YT, p.GG = capList(p.YT, &changed), capList(p.GG, &changed)
		p.TG, p.WW = capList(p.TG, &changed), capList(p.WW, &changed)
		kicked := poolTotal(p) < before

		all := listNodes()
		// 已知可用、只是没进池的，直接补，不花探测
		supplement := func() {
			for site := 0; site < siteN; site++ {
				list := poolList(&p, site)
				for _, it := range hUsable(site, all) {
					if len(*list) >= poolCap {
						break
					}
					if np, ch := addBest(*list, it.Name, site); ch {
						*list = np
						changed = true
					}
				}
			}
		}
		supplement()

		full := true
		for site := 0; site < siteN; site++ {
			if len(*poolList(&p, site)) < poolCap {
				full = false
			}
		}
		usableAll := true
		for site := 0; site < siteN; site++ {
			if !poolUsable(*poolList(&p, site), site) {
				usableAll = false
			}
		}

		wait := 30 * time.Second
		if full && usableAll {
			wait = 300 * time.Second // 满且都活：长静默，别乱动
		} else if kicked || !full {
			wait = 8 * time.Second // 刚踢人或还有空位：尽快补
		}

		// 只要有空位、或某个站点还没有可用节点，就实测一批候选。
		// 候选优先取池内还没测过的节点（它们占着位子却没验证），其余按游标轮转。
		// 每批最多 8 个 × 4 站点，配合令牌桶 ≤6/s，不会连打。
		if !full || !usableAll {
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
				if pending {
					if inPool(p, n) {
						cand = append([]string{n}, cand...) // 池内的排最前
					} else {
						cand = append(cand, n)
					}
				}
			}
			if len(cand) > 0 {
				n := 8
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
						// 整节点没有任何站点可通才算失败，避免"只通 TG"的节点被冷却
						if best > 0 {
							hOK(node)
						} else {
							hFail(node)
						}
					}(node)
				}
				wg.Wait()
				supplement()
			}
		}

		if changed {
			bad := false
			for site := 0; site < siteN; site++ {
				if !poolUsable(*poolList(&p, site), site) {
					bad = true
				}
			}
			// 这一轮真的把节点踢出池了：必须立刻重载，否则死节点还留在 mihomo 组里
			kickedNow := false
			still := map[string]bool{}
			for site := 0; site < siteN; site++ {
				for _, n := range *poolList(&p, site) {
					still[n] = true
				}
			}
			for n := range wasIn {
				if !still[n] {
					kickedNow = true
					break
				}
			}
			if kickedNow {
				logf("pool kick: 本轮踢出死节点并立即重载")
			}
			if bad || kickedNow || time.Since(lastReload) > 60*time.Second {
				mu.Lock()
				if err := setGroupProxies(p.YT, p.GG, p.TG, p.WW, all); err == nil {
					lastReload = time.Now()
					logf("pool updated: yt=%d gg=%d tg=%d www=%d", len(p.YT), len(p.GG), len(p.TG), len(p.WW))
				}
				mu.Unlock()
			} else {
				logf("pool changed, reload deferred")
			}
		}
		mu.Lock()
		savePools(p)
		mu.Unlock()

		time.Sleep(wait)
	}
}

func poolList(p *Pools, site int) *[]string {
	switch site {
	case siteYT:
		return &p.YT
	case siteGG:
		return &p.GG
	case siteTG:
		return &p.TG
	}
	return &p.WW
}

func poolTotal(p Pools) int {
	return len(p.YT) + len(p.GG) + len(p.TG) + len(p.WW)
}

func capList(l []string, changed *bool) []string {
	if len(l) > poolCap {
		*changed = true
		return l[:poolCap]
	}
	return l
}

// 从 mihomo 拉一次各节点的 history，只写显示兜底值，不参与判活。
// 原来单独一个 12 秒循环，现在并进 switcherLoop 同一拍，少一个常驻协程。
func syncHistory() {
	b, err := ctrl("GET", "/proxies", nil)
	if err != nil {
		return
	}
	var m struct {
		Proxies map[string]struct {
			History []struct {
				Time  string `json:"time"`
				Delay int    `json:"delay"`
			} `json:"history"`
		} `json:"proxies"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	for k, v := range m.Proxies {
		if !isNodeName(k) || len(v.History) == 0 {
			continue
		}
		hSetHist(k, v.History[len(v.History)-1].Delay)
	}
	hSetAt(ts("15:04:05"))
}

func delayHandler(w http.ResponseWriter, r *http.Request) {
	names := listNodes()
	if r.URL.Query().Get("force") != "1" {
		res := make([]NodeInfo, len(names))
		for i, n := range names {
			res[i] = NodeInfo{Name: n, Delay: hBest(n)}
		}
		tsNow := hAt()
		cur, d := currentNode()
		writeJSON(w, map[string]interface{}{"nodes": res, "current": cur, "delay": d, "ts": tsNow, "live": true})
		return
	}
	res := make([]NodeInfo, len(names))
	sem := make(chan struct{}, 12)
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d := -1
			if probeGate() {
				p := "/proxies/" + url.PathEscape(n) + "/delay?url=" + url.QueryEscape(testURL) + "&timeout=4000"
				if b, err := ctrl("GET", p, nil); err == nil {
					var m map[string]interface{}
					if json.Unmarshal(b, &m) == nil {
						if v, ok := m["delay"].(float64); ok {
							d = int(v)
						}
					}
				}
				recordProbe(d > 0)
			}
			res[i] = NodeInfo{Name: n, Delay: d}
		}(i, n)
	}
	wg.Wait()
	cur, d := currentNode()
	tsNow := hAt()
	writeJSON(w, map[string]interface{}{"nodes": res, "current": cur, "delay": d, "ts": tsNow, "live": false})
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
	on := *req.On
	os.MkdirAll(filepath.Dir(disabledF), 0755)
	guardSh := filepath.Join(dataDir, "guard.sh")
	if on {
		os.Remove(disabledF)
		restartCore()
		// 规则由 guard 统一维护，这里调它的一次性子命令重建，避免 Go 侧再抄一份规则
		go func() {
			time.Sleep(1500 * time.Millisecond)
			exec.Command("sh", guardSh, "apply").Run()
		}()
	} else {
		writeFileAtomic(disabledF, []byte("1"), 0644)
		exec.Command("sh", "-c", "pkill -x mihomo").Run()
		// 必须立即清规则：mihomo 已停还留着 REDIRECT 的话，国内站会变成 0.00x 秒秒失败，
		// 用户要的"关掉就能恢复上网"就失效了。IPv6 那条 AE6_OUT 尤其不能漏。
		exec.Command("sh", guardSh, "clear").Run()
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func egressHandler(w http.ResponseWriter, r *http.Request) {
	// 出口自检不能只看一个站点：Google 那一池全废的时候，明明 YouTube/维基都通，
	// 页面也会一直报"出口不可用"（实测踩过）。三个池依次试，任一通就算出口正常。
	t0 := time.Now()
	ok := false
	d := 0
	via := ""
	for _, g := range []string{"AUTO-GG", "AUTO-YT", "AUTO-WWW"} {
		p := "/proxies/" + g + "/delay?url=" + url.QueryEscape(egressURL) + "&timeout=5000"
		b, err := ctrl("GET", p, nil)
		if err != nil {
			continue
		}
		var m map[string]interface{}
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if v, ok2 := m["delay"].(float64); ok2 && v > 0 {
			ok = true
			d = int(v)
			via = g
			break
		}
	}
	writeJSON(w, map[string]interface{}{"ok": ok, "ms": d, "cost": time.Since(t0).Milliseconds(), "via": via})
}

var (
	failMu    sync.Mutex
	failSet   = map[string]bool{}
	failIPSet = map[string]bool{}
	failTs    = map[string]int64{}
	okSet     = map[string]bool{}
	okIPSet   = map[string]bool{}
	probed    = map[string]int64{}
	learnOff  int64
)

const (
	failTTLSec  = 3600 // 直连失败记录只保留 1 小时，缩短本地访问足迹
	failTSPath  = "rules/direct-fail-ts.json"
	rateBadBPS  = 50 * 1024 // 在用节点实际速率低于 50KB/s 判定降速
	slowDelayMS = 800       // 延迟超过 800ms 判定变慢
	midDelayMS  = 300       // 超过 300ms 才值得做速率判定
)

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

func expireFail() {
	now := time.Now().Unix()
	chDomain, chIP, chTs := false, false, false
	failMu.Lock()
	for k := range failSet {
		ts, ok := failTs[k]
		if !ok {
			failTs[k] = now
			chTs = true
			continue
		}
		if now-ts > failTTLSec {
			delete(failSet, k)
			delete(failTs, k)
			chDomain = true
		}
	}
	for k := range failIPSet {
		ts, ok := failTs[k]
		if !ok {
			failTs[k] = now
			chTs = true
			continue
		}
		if now-ts > failTTLSec {
			delete(failIPSet, k)
			delete(failTs, k)
			chIP = true
		}
	}
	failMu.Unlock()
	if chDomain {
		okSaveFail(failRules, failSet)
	}
	if chIP {
		okSaveFail(failIPRules, failIPSet)
	}
	if chDomain || chIP || chTs {
		saveFailTs()
	}
	if chDomain || chIP {
		logf("fail ttl: expired entries removed")
	}
}

func okSaveFail(rel string, set map[string]bool) {
	saveRuleFile(rel, set, "")
}

type connItem struct {
	Chains   []string `json:"chains"`
	Download int64    `json:"download"`
	Upload   int64    `json:"upload"`
	Start    string   `json:"start"`
}

// nodeRate 读内核真实连接，算出该节点当前平均速率（字节/秒）；无足够流量返回 0 表示不判定
func nodeRate(node string) int64 {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		return 0
	}
	var raw struct {
		Connections []connItem `json:"connections"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return 0
	}
	var bytes int64
	var maxSec float64
	for _, c := range raw.Connections {
		inChain := false
		for _, ch := range c.Chains {
			if ch == node {
				inChain = true
				break
			}
		}
		if !inChain {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, c.Start)
		if err != nil {
			continue
		}
		el := time.Since(t).Seconds()
		if el < 3 {
			continue
		}
		bytes += c.Download + c.Upload
		if el > maxSec {
			maxSec = el
		}
	}
	if bytes < 200*1024 || maxSec <= 0 {
		return 0
	}
	return int64(float64(bytes) / maxSec)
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

// 国内站点后缀：这些域名直连失败也不学进代理池，避免把国内流量整体推上代理
var cnHostSuffix = []string{
	".cn", ".baidu.com", ".qq.com", ".weixin.qq.com", ".tencent.com", ".gtimg.cn",
	".taobao.com", ".tmall.com", ".alicdn.com", ".aliyun.com", ".alipay.com", ".tbcdn.cn",
	".jd.com", ".360buyimg.com", ".bilibili.com", ".hdslb.com", ".douyin.com", ".bytedance.com",
	".snssdk.com", ".amemv.com", ".heytapmobi.com", ".heytapdownload.com", ".allawntech.com",
	".xiaomi.com", ".mi.com", ".huawei.com", ".hicloud.com", ".meituan.com", ".dianping.com",
	".163.com", ".126.net", ".sina.com.cn", ".weibo.com", ".zhihu.com", ".kuaishou.com",
	".iqiyi.com", ".youku.com", ".ctrip.com", ".12306.cn", ".amap.com", ".autonavi.com",
}

func isCNHost(host string) bool {
	h := strings.ToLower(host)
	for _, s := range cnHostSuffix {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

func learnLoop() {
	logPath := pth("run.log")
	loadRuleFile(failRules, failSet)
	loadRuleFile(failIPRules, failIPSet)
	loadRuleFile(okRules, okSet)
	loadRuleFile(okIPRules, okIPSet)
	loadFailTs()
	for {
		time.Sleep(10 * time.Second)
		expireFail()
		st, err := os.Stat(logPath)
		if err != nil {
			continue
		}
		sz := st.Size()
		if sz < learnOff {
			learnOff = 0
		}
		if learnOff == 0 && sz > 300*1024 {
			learnOff = sz - 300*1024
		}
		if sz <= learnOff {
			continue
		}
		f, err := os.Open(logPath)
		if err != nil {
			continue
		}
		f.Seek(learnOff, 0)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 8192), 2*1024*1024)
		changed := false
		changedIP := false
		for sc.Scan() {
			line := sc.Text()
			if !strings.Contains(line, "dial DIRECT") || !strings.Contains(line, "error:") {
				continue
			}
			// DNS 故障不是"直连不通"：学进代理后节点同样解析失败，会把国内站永久推到代理上打死
			if strings.Contains(line, "dns resolve failed") {
				continue
			}
			i := strings.Index(line, " --> ")
			if i < 0 {
				continue
			}
			rest := line[i+5:]
			j := strings.Index(rest, " error:")
			if j < 0 {
				continue
			}
			addr := rest[:j]
			k := strings.LastIndex(addr, ":")
			if k <= 0 {
				continue
			}
			host := addr[:k]
			if host == "" || strings.HasPrefix(host, "[") || !strings.Contains(host, ".") {
				continue
			}
			if ip := net.ParseIP(host); ip != nil {
				c := ip.String() + "/32"
				failMu.Lock()
				if !failIPSet[c] {
					failIPSet[c] = true
					failTs[c] = time.Now().Unix()
					changedIP = true
				}
				failMu.Unlock()
				continue
			}
			failMu.Lock()
			if !isCNHost(host) && !failSet[host] {
				failSet[host] = true
				failTs[host] = time.Now().Unix()
				changed = true
			}
			failMu.Unlock()
		}
		f.Close()
		learnOff = sz
		if changed {
			saveRuleFile(failRules, failSet, "")
			failMu.Lock()
			n := len(failSet)
			failMu.Unlock()
			logf("learned direct-fail domain, total=%d", n)
		}
		if changedIP {
			saveRuleFile(failIPRules, failIPSet, "")
			failMu.Lock()
			n := len(failIPSet)
			failMu.Unlock()
			logf("learned direct-fail ip, total=%d", n)
		}
	}
}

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
		saveStore(s)
		logf("auto-update set: on=%v hours=%d", s.AutoUp, s.Hours)
	}
	writeJSON(w, map[string]interface{}{"on": s.AutoUp, "hours": s.Hours, "last": s.LastRun})
}

func autoLoop() {
	for {
		time.Sleep(5 * time.Minute)
		s := loadStore()
		if !s.AutoUp {
			continue
		}
		h := s.Hours
		if h <= 0 {
			h = 6
		}
		if s.LastRun != "" {
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", s.LastRun, time.Local); err == nil {
				if time.Since(t).Hours() < float64(h) {
					continue
				}
			}
		}
		logf("auto-update start")
		mu.Lock()
		total, failed, err := buildConfig()
		mu.Unlock()
		s = loadStore()
		s.LastRun = ts("2006-01-02 15:04:05")
		saveStore(s)
		if err != nil {
			logf("auto-update failed: %v", err)
		} else {
			logf("auto-update ok: nodes=%d failedSubs=%d", total, len(failed))
			go afterBuild()
		}
	}
}

func probeLoop() {
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	for {
		time.Sleep(60 * time.Second)
		b, err := ctrl("GET", "/connections", nil)
		if err != nil {
			continue
		}
		var m struct {
			Connections []struct {
				Metadata struct {
					Host      string `json:"host"`
					SniffHost string `json:"sniffHost"`
				} `json:"metadata"`
			} `json:"connections"`
		}
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		cnt := 0
		for _, c := range m.Connections {
			h := c.Metadata.Host
			if h == "" {
				h = c.Metadata.SniffHost
			}
			if h == "" || net.ParseIP(h) != nil || !strings.Contains(h, ".") {
				continue
			}
			failMu.Lock()
			skip := okSet[h] || failSet[h]
			last := probed[h]
			failMu.Unlock()
			if skip || time.Now().Unix()-last < 1800 {
				continue
			}
			failMu.Lock()
			probed[h] = time.Now().Unix()
			failMu.Unlock()
			req, e := http.NewRequest("HEAD", "https://"+h+"/", nil)
			if e != nil {
				continue
			}
			req.Header.Set("User-Agent", "Mozilla/5.0")
			resp, e := cl.Do(req)
			if e == nil {
				resp.Body.Close()
				failMu.Lock()
				okSet[h] = true
				failMu.Unlock()
				saveRuleFile(okRules, okSet, "")
				logf("probe direct OK: %s", h)
			}
			cnt++
			if cnt >= 12 {
				break
			}
		}
	}
}

func verifyLoop() {
	cl := &http.Client{Timeout: 6 * time.Second, Transport: &http.Transport{}}
	for {
		time.Sleep(10 * time.Minute)
		failMu.Lock()
		names := make([]string, 0, len(okSet))
		for k := range okSet {
			names = append(names, k)
		}
		failMu.Unlock()
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		removed := 0
		for i, n := range names {
			if i >= 20 {
				break
			}
			req, err := http.NewRequest("HEAD", "https://"+n+"/", nil)
			if err != nil {
				continue
			}
			req.Header.Set("User-Agent", "Mozilla/5.0")
			resp, err := cl.Do(req)
			if err != nil {
				failMu.Lock()
				delete(okSet, n)
				failMu.Unlock()
				removed++
				continue
			}
			resp.Body.Close()
		}
		if removed > 0 {
			saveRuleFile(okRules, okSet, "")
			logf("verify removed %d direct-ok", removed)
		}
	}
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

// rulesPresent 只读判断透明代理规则是否还在：必须有 OUTPUT 挂链，且 AE_OUT 里真有条目。
// 只看链存在不够——链被清空但没删时 iptables -S 仍能列出链名，实际流量已经全直连。
func rulesPresent() bool {
	out, err := exec.Command("/system/bin/sh", "-c",
		"iptables -t nat -S OUTPUT 2>/dev/null | grep -c -- '-j AE_OUT'").Output()
	if err != nil {
		return false
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(string(out))); n == 0 {
		return false
	}
	out2, err := exec.Command("/system/bin/sh", "-c",
		"iptables -t nat -S AE_OUT 2>/dev/null | wc -l").Output()
	if err != nil {
		return false
	}
	m, _ := strconv.Atoi(strings.TrimSpace(string(out2)))
	return m >= 8 // 正常 21 条；这里只要求"不是空壳"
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
		time.Sleep(15 * time.Second)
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
// 启动一律带 "run" 标记，让身份只有一种形态；旧格式（无 run）也能被 isScript 认出来，
// 所以升级瞬间不会因为"认不出老进程"又叠一个上去。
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
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		logf("watchdog: 拉起 %s 失败: %v", name, err)
		return
	}
	logf("watchdog: %s 不在，已拉起", name)
}

func main() {
	os.MkdirAll(pth("run"), 0755)
	os.MkdirAll(pth("rules"), 0755)
	selfHealOnBoot()
	hLoad() // 健康表是唯一真源，必须在任何探测循环启动前恢复
	loadPortCache()
	for _, f := range []string{failRules, failIPRules, okRules, okIPRules} {
		if _, err := os.Stat(pth(f)); err != nil {
			writeFileAtomic(pth(f), []byte("payload: []\n"), 0644)
		}
	}
	go learnLoop()
	go probeLoop()
	go verifyLoop()
	go autoLoop()
	go poolLoop()
	go powerLoop()
	go switcherLoop()
	go healthSaver()
	go ruleWatchdog()
	go func() {
		time.Sleep(10 * time.Second)
		// 用健康表还原矩阵视图，让"该站可用"清单与开机后的行数据都有内容
		if rows := healthRows(listNodes()); len(rows) > 0 {
			mxMu.Lock()
			mxLast = rows
			mxLastAt = time.Now().Add(-mxTTL - time.Second)
			mxMu.Unlock()
			logf("boot health view: %d 行", len(rows))
		}
		// 开机先用磁盘池恢复（状态真源），不跑全量矩阵
		if n := applyPoolsFromDisk(); n == 0 {
			logf("boot pools empty, waiting for lazy build")
		}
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
	http.HandleFunc("/api/delay", nc(delayHandler))
	http.HandleFunc("/api/toggle", nc(toggleHandler))
	http.HandleFunc("/api/egress", nc(egressHandler))
	http.HandleFunc("/api/auto", nc(autoHandler))
	http.HandleFunc("/api/matrix", nc(matrixHandler))
	http.HandleFunc("/api/apply", nc(applyHandler))
	http.HandleFunc("/api/export", nc(exportHandler))
	http.HandleFunc("/api/import", nc(importHandler))
	http.HandleFunc("/api/revive", nc(reviveHandler))
	http.HandleFunc("/api/conn", nc(connHandler))
	http.HandleFunc("/api/pick", nc(pickHandler))
	http.HandleFunc("/", nc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := pageFS.ReadFile("page.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	}))
	http.ListenAndServe(uiAddr, nil)
}
