package main

// 节点来源：订阅链接、本地 yaml、本地 txt 三种输入，最后收敛成同一份 Node 列表。
// 解析只负责"把一行变成内核能加载的定义"，能不能用交给测速，不在解析层做取舍。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Node 一条待测节点：名字 + 原样交给内核的定义 + 反推/保留的标准分享链接（导出用）。
type Node struct {
	Name string
	Def  map[string]interface{}
	URI  string
}

// b64decode 容错解码：标准字母表与 URL-safe 都试，去掉空白后再试一次。
func b64decode(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	cands := []string{s, strings.Join(strings.Fields(s), "")}
	for _, c := range cands {
		for _, enc := range []*base64.Encoding{
			base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding,
		} {
			if b, err := enc.DecodeString(c); err == nil && len(b) > 0 {
				return string(b), true
			}
		}
	}
	return "", false
}

// urlPort 取链接端口；没写端口时按 scheme 的默认值。
func urlPort(u *url.URL) int {
	if p := u.Port(); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 && v <= 65535 {
			return v
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return 443
	case "http":
		return 80
	}
	return 0
}

// fetchURL 取回订阅正文。
func fetchURL(raw string, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "clash.meta")
	c := &http.Client{Timeout: timeout}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, 0, 1<<20)
	tmp := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > 32<<20 {
				return buf, nil
			}
		}
		if err != nil {
			break
		}
	}
	return buf, nil
}

// loadNodes 从文件或订阅链接取节点，自动判形态。
func loadNodes(pathOrURL string, timeout time.Duration) ([]Node, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(pathOrURL, "http://") || strings.HasPrefix(pathOrURL, "https://") {
		raw, err = fetchURL(pathOrURL, timeout)
	} else {
		raw, err = os.ReadFile(pathOrURL)
	}
	if err != nil {
		return nil, err
	}
	return collectNodes(string(raw)), nil
}

// collectNodes 把整份正文解成节点表：先按 yaml 认，再按整段 base64 认，最后按逐行 URI 认。
func collectNodes(content string) []Node {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	// 一、本身就是 clash 配置形态（带 proxies 段）。
	if ns := nodesFromYAML(content); len(ns) > 0 {
		return dedupeNodes(ns)
	}
	// 二、整段 base64（多数机场订阅的形态）。
	if dec, ok := b64decode(content); ok {
		if ns := nodesFromYAML(dec); len(ns) > 0 {
			return dedupeNodes(ns)
		}
		content = dec
	}
	// 三、逐行 URI。
	return dedupeNodes(nodesFromLines(content))
}

// nodesFromYAML 只在真的有 proxies 段时才算数，避免把普通文本误判成配置。
func nodesFromYAML(s string) []Node {
	var doc struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if yaml.Unmarshal([]byte(s), &doc) != nil || len(doc.Proxies) == 0 {
		return nil
	}
	out := make([]Node, 0, len(doc.Proxies))
	for _, p := range doc.Proxies {
		nm, _ := p["name"].(string)
		if nm == "" || !nodeAcceptable(p) {
			continue
		}
		out = append(out, Node{Name: nm, Def: p, URI: defToURI(p)})
	}
	return out
}

// nodesFromLines 逐行解析 URI 列表。
func nodesFromLines(s string) []Node {
	out := make([]Node, 0, 64)
	seq := 0
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		def := parseLine(line)
		if def == nil || !nodeAcceptable(def) {
			continue
		}
		seq++
		nm := strings.TrimSpace(fmt.Sprint(def["name"]))
		if nm == "" || nm == "<nil>" || nm == "v" {
			nm = fmt.Sprintf("n%04d", seq)
		}
		def["name"] = nm
		out = append(out, Node{Name: nm, Def: def, URI: line})
	}
	return out
}

// parseLine 单行分发。认不出的行返回 nil，静默跳过不算缺陷（名单里常混着注释和广告）。
func parseLine(line string) map[string]interface{} {
	low := strings.ToLower(line)
	switch {
	case strings.HasPrefix(low, "ssr://"):
		return parseSSR(line)
	case strings.HasPrefix(low, "ss://"):
		return parseSS(line)
	case strings.HasPrefix(low, "vmess://"):
		return parseVmess(line)
	case strings.HasPrefix(low, "vless://"):
		return parseVless(line)
	case strings.HasPrefix(low, "trojan://"):
		return parseTrojan(line)
	case strings.HasPrefix(low, "hysteria2://"), strings.HasPrefix(low, "hy2://"):
		return parseHy2(line)
	case strings.HasPrefix(low, "socks5://"), strings.HasPrefix(low, "socks5h://"):
		u, err := url.Parse(line)
		if err != nil {
			return nil
		}
		return parseSocks5(u)
	case strings.HasPrefix(low, "http://"), strings.HasPrefix(low, "https://"):
		u, err := url.Parse(line)
		if err != nil || u.Hostname() == "" || !isProxyHTTP(u) {
			return nil
		}
		return parseHTTP(u, strings.HasPrefix(low, "https://"))
	}
	return parseHostPort(line)
}

// isProxyHTTP 普通网址（订阅地址、广告链接）不是代理，靠"有没有端口和凭据"区分。
func isProxyHTTP(u *url.URL) bool {
	if u.Port() == "" {
		return false
	}
	return u.User != nil
}

// fragName 取 # 后面的名字并解码。
func fragName(u *url.URL) string {
	if u.Fragment == "" {
		return ""
	}
	if d, err := url.QueryUnescape(u.Fragment); err == nil {
		return d
	}
	return u.Fragment
}

// parseSS 两种写法：ss://base64(method:pass)@host:port#name 与 ss://base64(method:pass@host:port)#name。
func parseSS(line string) map[string]interface{} {
	body := strings.TrimPrefix(line, "ss://")
	name := ""
	if i := strings.Index(body, "#"); i >= 0 {
		name = fragName(&url.URL{Fragment: body[i+1:]})
		body = body[:i]
	}
	query := ""
	if i := strings.Index(body, "?"); i >= 0 {
		query, body = body[i+1:], body[:i]
	}
	hostPart := ""
	if dec, ok := b64decode(body); ok && strings.Contains(dec, "@") {
		// 整段加密：base64(method:pass@host:port)
		at := strings.LastIndex(dec, "@")
		hostPart = dec[at+1:]
		cred := dec[:at]
		if m := strings.SplitN(cred, ":", 2); len(m) == 2 {
			d := map[string]interface{}{
				"name": name, "type": "ss", "server": hostOf(hostPart),
				"port": portOf(hostPart), "cipher": m[0], "password": m[1],
			}
			applySSQuery(d, query)
			return d
		}
		return nil
	}
	// 未加密形态：ss://base64(method:pass)@host:port
	at := strings.LastIndex(body, "@")
	if at < 0 {
		return nil
	}
	cred := body[:at]
	hostPart = body[at+1:]
	dec, ok := b64decode(cred)
	if !ok {
		return nil
	}
	m := strings.SplitN(dec, ":", 2)
	if len(m) != 2 {
		return nil
	}
	d := map[string]interface{}{
		"name": name, "type": "ss", "server": hostOf(hostPart),
		"port": portOf(hostPart), "cipher": m[0], "password": m[1],
	}
	applySSQuery(d, query)
	return d
}

// applySSQuery 只搬 sip002 里内核认得的几个开关。
func applySSQuery(d map[string]interface{}, query string) {
	if query == "" {
		return
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return
	}
	if pl := q.Get("plugin"); pl != "" {
		parts := strings.Split(pl, ";")
		d["plugin"] = parts[0]
		opts := map[string]interface{}{}
		for _, p := range parts[1:] {
			if k, v, ok := strings.Cut(p, "="); ok {
				opts[k] = v
			} else {
				opts[p] = true
			}
		}
		if len(opts) > 0 {
			d["plugin-opts"] = opts
		}
	}
}

// hostOf / portOf 拆 host:port（含 [v6]:port）。
func hostOf(hp string) string {
	if strings.HasPrefix(hp, "[") {
		if i := strings.LastIndex(hp, "]"); i > 0 {
			return hp[1:i]
		}
		return hp
	}
	if i := strings.LastIndex(hp, ":"); i > 0 {
		return hp[:i]
	}
	return hp
}

func portOf(hp string) int {
	i := strings.LastIndex(hp, ":")
	if i < 0 {
		return 0
	}
	v, _ := strconv.Atoi(strings.TrimSpace(hp[i+1:]))
	if v <= 0 || v > 65535 {
		return 0
	}
	return v
}

// parseVmess vmess://base64(json)。
func parseVmess(line string) map[string]interface{} {
	dec, ok := b64decode(strings.TrimPrefix(line, "vmess://"))
	if !ok {
		return nil
	}
	var v map[string]interface{}
	if json.Unmarshal([]byte(dec), &v) != nil {
		return nil
	}
	str := func(k string) string {
		if x, ok := v[k]; ok {
			return strings.TrimSpace(fmt.Sprint(x))
		}
		return ""
	}
	port, _ := strconv.Atoi(str("port"))
	if str("add") == "" || port <= 0 {
		return nil
	}
	d := map[string]interface{}{
		"name": str("ps"), "type": "vmess", "server": str("add"), "port": port,
		"uuid": str("id"), "alterId": atoiOr(str("aid"), 0), "cipher": "auto",
	}
	if tls := str("tls"); tls == "tls" {
		d["tls"] = true
		if sni := str("sni"); sni != "" {
			d["servername"] = sni
		} else if h := str("host"); h != "" {
			d["servername"] = h
		}
	}
	net := str("net")
	if net != "" && net != "tcp" {
		d["network"] = net
	}
	switch net {
	case "ws":
		opts := map[string]interface{}{"path": defaultStr(str("path"), "/")}
		if h := str("host"); h != "" {
			opts["headers"] = map[string]interface{}{"Host": h}
		}
		d["ws-opts"] = opts
	case "grpc":
		d["grpc-opts"] = map[string]interface{}{"grpc-service-name": str("path")}
	}
	return d
}

// parseVless vless://uuid@host:port?...#name。
func parseVless(line string) map[string]interface{} {
	u, err := url.Parse(line)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	q := u.Query()
	d := map[string]interface{}{
		"name": fragName(u), "type": "vless", "server": u.Hostname(), "port": urlPort(u),
		"uuid": u.User.Username(), "udp": true,
	}
	if sec := q.Get("security"); sec == "tls" || sec == "reality" {
		d["tls"] = true
		if sni := q.Get("sni"); sni != "" {
			d["servername"] = sni
		}
		if sec == "reality" {
			opts := map[string]interface{}{}
			if v := q.Get("pbk"); v != "" {
				opts["public-key"] = v
			}
			if v := q.Get("sid"); v != "" {
				opts["short-id"] = v
			}
			if len(opts) > 0 {
				d["reality-opts"] = opts
			}
		}
	}
	if net := q.Get("type"); net == "ws" || net == "grpc" {
		d["network"] = net
		if net == "ws" {
			d["ws-opts"] = map[string]interface{}{"path": defaultStr(q.Get("path"), "/")}
		} else {
			d["grpc-opts"] = map[string]interface{}{"grpc-service-name": q.Get("serviceName")}
		}
	}
	if f := q.Get("flow"); f != "" {
		d["flow"] = f
	}
	return d
}

// parseTrojan trojan://pass@host:port?...#name。
func parseTrojan(line string) map[string]interface{} {
	u, err := url.Parse(line)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	pw := ""
	if u.User != nil {
		pw = u.User.Username()
	}
	if pw == "" {
		return nil
	}
	q := u.Query()
	d := map[string]interface{}{
		"name": fragName(u), "type": "trojan", "server": u.Hostname(), "port": urlPort(u),
		"password": pw, "udp": true, "skip-cert-verify": true,
	}
	if sni := q.Get("sni"); sni != "" {
		d["sni"] = sni
	}
	if net := q.Get("type"); net == "ws" || net == "grpc" {
		d["network"] = net
		if net == "ws" {
			d["ws-opts"] = map[string]interface{}{"path": defaultStr(q.Get("path"), "/")}
		} else {
			d["grpc-opts"] = map[string]interface{}{"grpc-service-name": q.Get("serviceName")}
		}
	}
	return d
}

// parseHy2 hysteria2://pass@host:port?sni=#name。
func parseHy2(line string) map[string]interface{} {
	u, err := url.Parse(line)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	pw := ""
	if u.User != nil {
		pw = u.User.Username()
	}
	q := u.Query()
	d := map[string]interface{}{
		"name": fragName(u), "type": "hysteria2", "server": u.Hostname(), "port": urlPort(u),
		"password": pw, "skip-cert-verify": true,
	}
	if sni := q.Get("sni"); sni != "" {
		d["sni"] = sni
	}
	return d
}

func atoiOr(s string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return v
	}
	return def
}

func defaultStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// tlsProxyTypes 这些协议的配置里带 skip-cert-verify 字段，其余写了会被内核当成未知字段拒收。
var tlsProxyTypes = map[string]bool{
	"vmess": true, "vless": true, "trojan": true,
	"tuic": true, "hysteria": true, "hysteria2": true, "anytls": true,
}

// normalizeTLS 给走 TLS 的节点补 skip-cert-verify，给 REALITY 节点补客户端指纹。
// 探速只判"这条线能不能把请求送出去"，不校验对方证书；而免费节点普遍用 IP 直连或自签证书，
// 校验必挂（core.log 里成片的 x509: cannot validate certificate for <IP> because it doesn't
// contain any IP SANs），不跳过就会把大量本来可用的节点误判成死线。
// REALITY 走的是 uTLS 握手，内核强制要求 client-fingerprint，缺了直接
// "REALITY is based on uTLS, please set a client-fingerprint" 判死。
func normalizeTLS(d map[string]interface{}) {
	t, _ := d["type"].(string)
	if !tlsProxyTypes[strings.ToLower(t)] {
		return
	}
	d["skip-cert-verify"] = true
	if ro, ok := d["reality-opts"].(map[string]interface{}); ok {
		// YAML 会把纯数字的 short-id 当整数（0123 甚至被读成八进制 83），内核要的是十六进制字符串。
		for _, k := range []string{"public-key", "short-id"} {
			if v, has := ro[k]; has && v != nil {
				ro[k] = fmt.Sprint(v)
			}
		}
		if _, has := d["client-fingerprint"]; !has {
			d["client-fingerprint"] = "chrome"
		}
	}
}

// normalizeTransport 给 ws/grpc 节点补空选项兜底。
// 上游 YAML 透传时偶尔 network: ws 而 ws-opts: null，path 没写进去，
// 内核按根路径拨号必然被拒；这里补默认 path，grpc 服务名留空。
func normalizeTransport(d map[string]interface{}) {
	net, _ := d["network"].(string)
	switch net {
	case "ws":
		opts, _ := d["ws-opts"].(map[string]interface{})
		if opts == nil {
			opts = map[string]interface{}{}
		}
		if p, ok := opts["path"]; !ok || fmt.Sprint(p) == "" {
			opts["path"] = "/"
		}
		d["ws-opts"] = opts
	case "grpc":
		opts, _ := d["grpc-opts"].(map[string]interface{})
		if opts == nil {
			opts = map[string]interface{}{}
		}
		if s, ok := opts["grpc-service-name"]; !ok || fmt.Sprint(s) == "" {
			opts["grpc-service-name"] = ""
		}
		d["grpc-opts"] = opts
	}
}

// dedupeNodes 六元指纹去重：同机不同凭据算两条，先到先得。
// 指纹不同但名字相同的两条都要保留，内核要求代理名唯一，重名加 #2/#3 后缀。
func dedupeNodes(ns []Node) []Node {
	seen := make(map[string]bool, len(ns))
	gateSeen := make(map[string]bool, len(ns))
	nameCount := make(map[string]int, len(ns))
	out := make([]Node, 0, len(ns))
	for _, n := range ns {
		normalizeTLS(n.Def)
		normalizeTransport(n.Def)
		fp := nodeFingerprint(n.Def)
		if seen[fp] {
			continue
		}
		if g := nodeAddr(n.Def); g != "" {
			if gateSeen[g] {
				continue
			}
			gateSeen[g] = true
		}
		seen[fp] = true
		nameCount[n.Name]++
		if c := nameCount[n.Name]; c > 1 {
			n.Name = fmt.Sprintf("%s #%d", n.Name, c)
			n.Def["name"] = n.Name
		}
		out = append(out, n)
	}
	return out
}
