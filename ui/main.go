package main

import (
	"bufio"
	"embed"
	"encoding/base64"
	"encoding/json"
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
	egressURL   = "https://www.google.com/generate_204"
	failRules   = "rules/direct-fail.yaml"
	failIPRules = "rules/direct-fail-ip.yaml"
	okRules     = "rules/direct-ok.yaml"
	okIPRules   = "rules/direct-ok-ip.yaml"
)

type Sub struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Count   int    `json:"count"`
	Updated string `json:"updated"`
	Err     string `json:"err,omitempty"`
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

type liveStat struct {
	Delay int
	Ts    string
}

var (
	liveMu  sync.RWMutex
	liveMap = map[string]liveStat{}
	liveAt  string
)

var (
	secMu   sync.RWMutex
	nodeSec = map[string]int{}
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
	c, err := net.DialTimeout("tcp", net.JoinHostPort(s, strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		return -1
	}
	c.Close()
	return int(time.Since(st).Milliseconds())
}

func curlGet(u string, viaProxy bool) ([]byte, error) {
	args := []string{"-s", "-L", "-m", "20", u}
	if viaProxy {
		args = []string{"-x", proxyAddr, "-s", "-L", "-m", "20", u}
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

func download(u string) ([]byte, error) {
	if b, err := curlGet(u, true); err == nil {
		return b, nil
	}
	for _, m := range []string{"", "https://ghfast.top/", "https://gh-proxy.com/", "https://ghproxy.net/"} {
		if b, err := curlGet(m+u, false); err == nil {
			return b, nil
		}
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
	ch := make(chan subRes, len(st.Subs))
	for i, s := range st.Subs {
		go func(i int, u string) {
			b, err := download(u)
			if err != nil {
				ch <- subRes{i, nil, "下载失败"}
				return
			}
			ps, err := parseProxies(b)
			if err != nil {
				ch <- subRes{i, nil, "格式不支持"}
				return
			}
			ch <- subRes{i, ps, ""}
		}(i, s.URL)
	}
	got := make([]subRes, len(st.Subs))
	for range st.Subs {
		r := <-ch
		got[r.idx] = r
	}
	for i := range st.Subs {
		r := got[i]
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
		st.Subs[i].Updated = time.Now().Format("01-02 15:04")
		for _, p := range r.ps {
			if t := fmt.Sprint(p["type"]); t == "http" || t == "socks5" || t == "ssr" {
				continue
			}
			k := fmt.Sprintf("%v|%v|%v", p["server"], p["port"], p["type"])
			if seen[k] {
				continue
			}
			seen[k] = true
			all = append(all, p)
		}
	}
	if len(all) == 0 {
		saveStore(st)
		return 0, failed, fmt.Errorf("没有可用节点，保留原配置")
	}
	probe := make([]int, len(all))
	sem := make(chan struct{}, 150)
	var wg sync.WaitGroup
	for i := range all {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			probe[i] = tcpDelay(all[i])
		}(i)
	}
	wg.Wait()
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
	const maxNodes = 400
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
	for i, p := range all {
		n := fmt.Sprintf("n%04d", i)
		p["name"] = n
		names = append(names, n)
		setSec(n, secOf(p))
	}
	saveSec()
	cfg := map[string]interface{}{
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
	st2 := st
	nodes := listNodes()
	cur, delay := currentNode()
	nd := make([]NodeInfo, 0, len(nodes))
	liveMu.RLock()
	for _, n := range nodes {
		d := -1
		if it, ok := liveMap[n]; ok {
			d = it.Delay
		}
		nd = append(nd, NodeInfo{Name: n, Delay: d})
	}
	ts := liveAt
	liveMu.RUnlock()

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

	coolMu.Lock()
	coolList := make([]string, 0, len(coolMap))
	nowUnix := time.Now().Unix()
	for k, u := range coolMap {
		if u > nowUnix {
			coolList = append(coolList, k)
		}
	}
	coolMu.Unlock()
	sort.Strings(coolList)

	failMu.Lock()
	fd, fi := len(failSet), len(failIPSet)
	failMu.Unlock()

	p := loadPools()
	writeJSON(w, map[string]interface{}{
		"running": len(nodes) > 0,
		"current": cur,
		"delay":   delay,
		"total":   len(nodes),
		"subs":    st2.Subs,
		"nodes":   nd,
		"live_at": ts,
		"auto":    map[string]interface{}{"on": st2.AutoUp, "hours": st2.Hours, "last": st2.LastRun},
		"sleep":   sleepProbes,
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
		"guard": guardStat(),
		"fail":  map[string]interface{}{"domain": fd, "ip": fi},
	})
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
		http.Error(w, err.Error(), 500)
		return
	}
	var raw struct {
		DownloadTotal int64 `json:"downloadTotal"`
		UploadTotal   int64 `json:"uploadTotal"`
		Connections   []struct {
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
	sort.Slice(out, func(i, j int) bool {
		return out[i]["kb"].(int64) > out[j]["kb"].(int64)
	})
	if len(out) > 25 {
		out = out[:25]
	}
	writeJSON(w, map[string]interface{}{"total": len(raw.Connections), "dl": raw.DownloadTotal, "ul": raw.UploadTotal, "conn": out})
}

func subHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Op   string `json:"op"`
		ID   string `json:"id"`
		URL  string `json:"url"`
		Name string `json:"name"`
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
		id := fmt.Sprintf("s%d", time.Now().UnixNano())
		name := req.Name
		if name == "" {
			if u, err := url.Parse(req.URL); err == nil {
				name = u.Host
			} else {
				name = "订阅"
			}
		}
		st.Subs = append(st.Subs, Sub{ID: id, Name: name, URL: req.URL})
	case "del":
		out := st.Subs[:0]
		for _, s := range st.Subs {
			if s.ID != req.ID {
				out = append(out, s)
			}
		}
		st.Subs = out
	}
	saveStore(st)
	writeJSON(w, map[string]interface{}{"ok": true})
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
var (
	lastRowsMu sync.Mutex
	lastRows   []MatrixRow
)

// 取某一站点维度的延迟，返回 0 表示未测。
func rowDelay(x MatrixRow, key string) int {
	switch key {
	case "yt":
		return x.YT
	case "gg":
		return x.GG
	case "tg":
		return x.TG
	}
	return x.WW
}

// 节点是否对某站点真实可用（以最近一次矩阵为准）。
func nodeAliveFor(key, name string) bool {
	lastRowsMu.Lock()
	rows := lastRows
	lastRowsMu.Unlock()
	for _, x := range rows {
		if x.Name == name {
			return rowDelay(x, key) > 0
		}
	}
	return true // 查不到就不否决，交给探测兜底
}

var (
	probeMu     sync.Mutex
	probeTokens float64
	probeLast   = time.Now()

	coolMu  sync.Mutex
	coolMap = map[string]int64{}
	failCnt = map[string]int{}

	winMu  sync.Mutex
	winRes []bool
)

const (
	probeBaseRate   = 6.0              // 令牌桶基础速率：每秒 6 个探测请求
	probeBurst      = 12.0             // 突发上限
	probeMatrixRate = 4.0              // 矩阵批量探测期间降到 4/s，比日常更保守，避免集中打节点/订阅源
	probeMaxWait    = 12 * time.Second // 单个探测最多等令牌 12 秒。3 秒会让排队中的请求被大批判死（假阴性），
	// 限速本身不变（仍 6/s），只是允许请求多等一会儿，不增加对节点的压力
	coolSec = 1800 // 失败节点冷却 30 分钟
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
			rate = probeMatrixRate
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

func coolUntil(n string) int64 {
	coolMu.Lock()
	defer coolMu.Unlock()
	if u, ok := coolMap[n]; ok {
		return u
	}
	return 0
}

func markFail(n string) {
	coolMu.Lock()
	failCnt[n]++
	if failCnt[n] >= 2 {
		coolMap[n] = time.Now().Unix() + coolSec
	}
	coolMu.Unlock()
}

func clearCool(n string) {
	coolMu.Lock()
	delete(coolMap, n)
	delete(failCnt, n)
	coolMu.Unlock()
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

func probeNodeURL(name, target string) int {
	return probeCore(name, target, false)
}

func probeNodeURLForce(name, target string) int {
	return probeCore(name, target, true)
}

func probeCore(name, target string, force bool) int {
	if !force {
		if u := coolUntil(name); u > 0 && time.Now().Unix() < u {
			return -1
		}
		if !probeGate() {
			return -1
		}
	}
	p := "/proxies/" + url.PathEscape(name) + "/delay?url=" + url.QueryEscape(target) + "&timeout=3000"
	b, err := ctrl("GET", p, nil)
	if err != nil {
		recordProbe(false)
		markFail(name)
		return -1
	}
	var m map[string]interface{}
	if json.Unmarshal(b, &m) != nil {
		recordProbe(false)
		markFail(name)
		return -1
	}
	if v, ok := m["delay"].(float64); ok {
		d := int(v)
		// 顶到超时上限的数字不是"可用"，是没打通：按失败处理，避免假可用节点塞满池
		if d >= 2900 {
			recordProbe(false)
			markFail(name)
			return -1
		}
		recordProbe(true)
		clearCool(name)
		return d
	}
	recordProbe(false)
	markFail(name)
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
	rows := make([]MatrixRow, len(names))
	sem := make(chan struct{}, 25)
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			row := MatrixRow{Name: n, YT: -1, GG: -1, TG: -1, WW: -1}
			row.YT = probeNodeURL(n, urlYT)
			row.GG = probeNodeURL(n, testURL)
			row.TG = probeNodeURL(n, urlTG)
			row.WW = probeNodeURL(n, urlWWW)
			// 四个分站目标全灭时，用出口判活地址补测一次。
			// 某些节点会单独屏蔽 gstatic / wikipedia，但实际能出网，
			// 只看分站目标会把它误判成死节点。
			if row.YT <= 0 && row.GG <= 0 && row.TG <= 0 && row.WW <= 0 {
				if d := probeNodeURL(n, egressURL); d > 0 && d < 2900 {
					row.GG = d
				}
			}
			rows[i] = row
		}(i, n)
	}
	wg.Wait()
	lastRowsMu.Lock()
	lastRows = rows
	lastRowsMu.Unlock()
	mxMu.Lock()
	mxLast = rows
	mxLastAt = time.Now()
	mxRunning = false
	mxMu.Unlock()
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
	return nil
}

func applyMatrix() (map[string]int, error) {
	loadSec()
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
		sort.Slice(rs, func(i, j int) bool {
			si, sj := getSec(rs[i].Name), getSec(rs[j].Name)
			if si != sj {
				return si > sj
			}
			return get(rs[i]) < get(rs[j])
		})
		out := make([]string, 0, len(rs))
		for _, x := range rs {
			if getSec(x.Name) > 0 {
				out = append(out, x.Name)
			}
		}
		if len(out) >= poolFloor {
			return out
		}
		// 兜底：可用节点不足时从全量节点补，保证池内始终有候选项可切换。
		// 只补"至少某一个目标能通"的节点——把四站全死的节点补进池，
		// 会让 keepOrSet 认为"当前节点还在池内"而一直挂在死节点上，必须排除。
		for _, x := range rows {
			if getSec(x.Name) > 0 {
				continue
			}
			if x.YT <= 0 && x.GG <= 0 && x.TG <= 0 && x.WW <= 0 {
				continue
			}
			dup := false
			for _, y := range out {
				if y == x.Name {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, x.Name)
			}
			if len(out) >= poolFloor {
				break
			}
		}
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
		if cnt >= 2 && getSec(x.Name) > 0 {
			if avg := sum / cnt; avg <= 1500 {
				shares = append(shares, shareRow{x.Name, avg})
			}
		}
	}
	sort.Slice(shares, func(i, j int) bool { return shares[i].avg < shares[j].avg })
	shareList := make([]string, 0, 6)
	for _, s := range shares {
		if len(shareList) >= 6 {
			break
		}
		shareList = append(shareList, s.name)
	}
	mergePool := func(base, extra []string) []string {
		out := append([]string{}, extra...)
		for _, n := range base {
			dup := false
			for _, m := range out {
				if m == n {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, n)
			}
		}
		return out
	}
	yt = mergePool(shareList, yt)
	gg = mergePool(shareList, gg)
	tg = mergePool(shareList, tg)
	www = mergePool(shareList, www)
	mu.Lock()
	snap, snapErr := snapBegin("apply")
	err := setGroupProxies(yt, gg, tg, www, all)
	if err == nil {
		p := loadPools()
		p.YT, p.GG, p.TG, p.WW = yt, gg, tg, www
		p.Share = shareList
		p.Cursor = 0
		p.Fail = map[string]int{}
		p.LastApply = time.Now().Format("2006-01-02 15:04:05")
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

func applyHandler(w http.ResponseWriter, r *http.Request) {
	res, err := applyMatrix()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "ok_map": res})
}

func afterBuild() {
	time.Sleep(8 * time.Second)
	if _, err := applyMatrix(); err != nil {
		logf("after-build matrix failed: %v", err)
	}
}

type Pools struct {
	V         int            `json:"v"`
	YT        []string       `json:"yt"`
	GG        []string       `json:"gg"`
	TG        []string       `json:"tg"`
	WW        []string       `json:"www"`
	Share     []string       `json:"share"`
	Fail      map[string]int `json:"fail"`
	Cursor    int            `json:"cursor"`
	LastApply string         `json:"last_apply"`
}

// 状态 schema 版本。改了字段语义就 +1，loadPools 据此判断能否直接使用。
const poolSchemaV = 2

const poolCap = 8

const poolFloor = 3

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
	if p.Fail == nil {
		p.Fail = map[string]int{}
	}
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

func nodeDelays() map[string]int {
	out := map[string]int{}
	b, err := ctrl("GET", "/proxies", nil)
	if err != nil {
		return out
	}
	var m struct {
		Proxies map[string]struct {
			History []struct {
				Delay int `json:"delay"`
			} `json:"history"`
		} `json:"proxies"`
	}
	if json.Unmarshal(b, &m) != nil {
		return out
	}
	for k, v := range m.Proxies {
		if !isNodeName(k) || len(v.History) == 0 {
			continue
		}
		out[k] = v.History[len(v.History)-1].Delay
	}
	return out
}

func prunePool(list []string, delays map[string]int, fail map[string]int, changed *bool) []string {
	if len(list) <= poolFloor {
		return list
	}
	keep := make([]string, 0, len(list))
	for _, n := range list {
		d, ok := delays[n]
		if ok && d <= 0 {
			fail[n]++
		} else {
			fail[n] = 0
		}
		if ok && d <= 0 && fail[n] >= 2 {
			*changed = true
			continue
		}
		keep = append(keep, n)
	}
	if len(keep) < poolFloor {
		return list
	}
	return keep
}

func addBest(pool []string, node string, d int) ([]string, bool) {
	for _, x := range pool {
		if x == node {
			return pool, false
		}
	}
	if getSec(node) <= 0 {
		if len(pool) >= poolFloor {
			return pool, false
		}
		for _, x := range pool {
			if getSec(x) > 0 {
				return pool, false
			}
		}
	}
	if len(pool) >= poolCap {
		worst := -1
		for i, x := range pool {
			if getSec(x) <= 0 {
				worst = i
				break
			}
		}
		if worst >= 0 {
			pool[worst] = node
			return pool, true
		}
		return pool, false
	}
	pool = append(pool, node)
	return pool, true
}

func poolUsable(list []string, delays map[string]int) bool {
	for _, n := range list {
		d, ok := delays[n]
		if !ok {
			return true
		}
		if d > 0 {
			return true
		}
	}
	return false
}

func bestN(all []string, delays map[string]int, n int) []string {
	cp := append([]string{}, all...)
	sort.SliceStable(cp, func(i, j int) bool {
		di, oki := delays[cp[i]]
		dj, okj := delays[cp[j]]
		if oki != okj {
			return oki
		}
		if !oki {
			return false
		}
		// 延迟差距超过 30% 时以延迟为准；同档内优选协议等级更高的节点
		if di > 0 && dj > 0 {
			if di*100 < dj*70 {
				return true
			}
			if dj*100 < di*70 {
				return false
			}
		}
		si, sj := getSec(cp[i]), getSec(cp[j])
		if si != sj {
			return si > sj
		}
		return di < dj
	})
	if len(cp) > n {
		cp = cp[:n]
	}
	return cp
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

var (
	idleLast    int64
	idleTicks   int
	sleepProbes bool
)

func guardStat() map[string]interface{} {
	alive := false
	if out, err := exec.Command("/system/bin/pgrep", "-f", "sh /data/adb/autoegress/guard.sh").Output(); err == nil && len(strings.TrimSpace(string(out))) > 0 {
		alive = true
	}
	age := -1
	if b, err := os.ReadFile(pth("run/heartbeat")); err == nil {
		if v, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); e == nil {
			age = int(time.Now().Unix()) - int(v)
		}
	}
	return map[string]interface{}{"alive": alive, "hb_age": age}
}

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

func trafficTotal() int64 {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		return idleLast
	}
	var m struct {
		DownloadTotal int64 `json:"downloadTotal"`
		UploadTotal   int64 `json:"uploadTotal"`
	}
	if json.Unmarshal(b, &m) != nil {
		return idleLast
	}
	return m.DownloadTotal + m.UploadTotal
}

func shouldSleep() bool {
	if screenAwake() {
		idleTicks = 0
		sleepProbes = false
		return false
	}
	idleTicks++
	if idleTicks < 2 {
		return false
	}
	sleepProbes = true
	return true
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

func pickLive(exclude []string) []string {
	type nd struct {
		n string
		d int
	}
	var cands []nd
	liveMu.RLock()
	for n, s := range liveMap {
		if s.Delay <= 0 {
			continue
		}
		skip := false
		for _, e := range exclude {
			if e == n {
				skip = true
				break
			}
		}
		if !skip {
			cands = append(cands, nd{n, s.Delay})
		}
	}
	liveMu.RUnlock()
	sort.Slice(cands, func(i, j int) bool {
		si, sj := getSec(cands[i].n), getSec(cands[j].n)
		if si != sj {
			return si > sj
		}
		return cands[i].d < cands[j].d
	})
	out := make([]string, 0, 6)
	for i := 0; i < len(cands) && i < 6; i++ {
		out = append(out, cands[i].n)
	}
	return out
}

// 池内候选全死时的最后一道兜底：从最近一次全量矩阵里挑该站点最快的活节点，
// 实测确认后吸进池并返回。没有这一步，池子就是个封闭自循环——
// 移动网络下节点大面积失效时四池会整体空转，切换器永远切不出去。
func expandFromAll(key, url, now string, slowMS int) (string, int) {
	lastRowsMu.Lock()
	rows := append([]MatrixRow{}, lastRows...)
	lastRowsMu.Unlock()
	cand := make([]MatrixRow, 0, len(rows))
	for _, x := range rows {
		if x.Name == now || rowDelay(x, key) <= 0 {
			continue
		}
		cand = append(cand, x)
	}
	sort.Slice(cand, func(i, j int) bool {
		return rowDelay(cand[i], key) < rowDelay(cand[j], key)
	})
	if len(cand) > 12 {
		cand = cand[:12]
	}
	if len(cand) == 0 {
		// 冷启动兜底：aeui 刚重启时 lastRows 为空，扩池会直接失效，
		// 池内节点一旦全死就得等到下一次全量矩阵（可能几小时）。
		// 这里改用 mihomo API 的实时节点延迟做粗筛，取最快的 40 个逐个实测。
		type kv struct {
			n string
			d int
		}
		var ks []kv
		for n, d := range nodeDelays() {
			if n == now || d <= 0 {
				continue
			}
			ks = append(ks, kv{n, d})
		}
		sort.Slice(ks, func(i, j int) bool { return ks[i].d < ks[j].d })
		if len(ks) > 40 {
			ks = ks[:40]
		}
		for _, x := range ks {
			cand = append(cand, MatrixRow{Name: x.n, YT: x.d, GG: x.d, TG: x.d, WW: x.d})
		}
		if len(cand) > 0 {
			logf("expand %s: lastRows empty, fallback to live delays (%d cand)", key, len(cand))
		}
	}
	for _, x := range cand {
		dd := probeNodeURLForce(x.Name, url)
		if dd <= 0 || dd > slowMS {
			continue
		}
		// 吸进对应池，让后续轮换有候选，不再每次靠扩池
		p := loadPools()
		var list *[]string
		switch key {
		case "yt":
			list = &p.YT
		case "gg":
			list = &p.GG
		case "tg":
			list = &p.TG
		default:
			list = &p.WW
		}
		dup := false
		for _, m := range *list {
			if m == x.Name {
				dup = true
				break
			}
		}
		if !dup {
			*list = append(*list, x.Name)
			if len(*list) > poolCap {
				*list = (*list)[:poolCap]
			}
			savePools(p)
		}
		logf("expand %s: pool exhausted -> %s(%d)", key, x.Name, dd)
		return x.Name, dd
	}
	return "", 0
}

func switcherTick() {
	// 不因矩阵在跑而停摆：令牌桶已把总速率压住，叠加不会超限；
	// 但切换器停了会导致当前节点死了没人切，直接断网。
	p := loadPools()
	type gspec struct {
		name string
		key  string
		url  string
		pool []string
	}
	groups := []gspec{
		{"AUTO-YT", "yt", urlYT, p.YT},
		{"AUTO-GG", "gg", testURL, p.GG},
		{"AUTO-TG", "tg", urlTG, p.TG},
		{"AUTO-WWW", "www", urlWWW, p.WW},
	}
	for _, g := range groups {
		now := groupNow(g.name)
		if now == "" {
			continue
		}
		slowMS := slowDelayMS
		if g.name == "AUTO-WWW" {
			slowMS = 2500 // 通用站首字节普遍偏慢，放宽阈值避免每轮误判空转
		}
		d := probeNodeURLForce(now, g.url)
		bad := d <= 0 || d > slowMS
		if !bad && d > midDelayMS {
			if r := nodeRate(now); r > 0 && r < rateBadBPS {
				bad = true
				logf("rate-drop %s: %s d=%d rate=%dKB/s", g.name, now, d, r/1024)
			}
		}
		if !bad {
			swStreakMu.Lock()
			delete(swStreak, g.name)
			swStreakMu.Unlock()
			continue
		}
		// 连续失败第 2 次才真正切换：单次失败只记账，不动当前节点。
		swStreakMu.Lock()
		swStreak[g.name]++
		streak := swStreak[g.name]
		swStreakMu.Unlock()
		if streak < 2 {
			logf("hold %s: %s d=%d streak=%d", g.name, now, d, streak)
			continue
		}
		// 完全不通（d<=0 或测速顶到 3s 超时上限）走快速通道：15 秒即可换，
		// 不因 60 秒节流把用户卡在死节点上
		if d <= 0 || d >= 3000 {
			if time.Since(lastFastSwitch) < 15*time.Second {
				continue
			}
			lastFastSwitch = time.Now()
		} else if time.Since(lastSwitch) < 60*time.Second {
			continue
		}
		best, bestD := "", 0
		for _, n := range g.pool {
			if n == now {
				continue
			}
			dd := probeNodeURLForce(n, g.url)
			if dd <= 0 || dd > slowMS {
				continue
			}
			if best == "" || dd < bestD {
				best, bestD = n, dd
			}
		}
		if best == "" {
			for _, alt := range pickLive(g.pool) {
				dd := probeNodeURLForce(alt, g.url)
				if dd > 0 && dd <= slowMS {
					best, bestD = alt, dd
					break
				}
			}
		}
		// 池内全死：扩池到全网活节点，避免池子空转卡死
		if best == "" {
			best, bestD = expandFromAll(g.key, g.url, now, slowMS)
		}
		if best == "" {
			continue
		}
		if d <= 0 || d > slowMS || bestD*100 < d*70 {
			if err := setGroupNow(g.name, best); err == nil {
				lastSwitch = time.Now()
				swStreakMu.Lock()
				delete(swStreak, g.name)
				swStreakMu.Unlock()
				logf("switch %s: %s(%d) -> %s(%d)", g.name, now, d, best, bestD)
			}
		}
	}
}

func switcherLoop() {
	for {
		time.Sleep(12 * time.Second)
		if _, err := os.Stat(disabledF); err == nil {
			continue
		}
		if sleepProbes {
			continue
		}
		switcherTick()
	}
}

func poolLoop() {
	fastN := 0
	for {
		if _, err := os.Stat(disabledF); err == nil {
			time.Sleep(30 * time.Second)
			continue
		}
		p0 := loadPools()
		wait := 120 * time.Second
		batchN := 4
		full := len(p0.YT) >= poolCap && len(p0.GG) >= poolCap && len(p0.TG) >= poolCap && len(p0.WW) >= poolCap
		if full {
			// 四池全满：长时间静默，不做任何补池探测
			wait = 600 * time.Second
			batchN = 0
		} else if len(p0.YT) < poolFloor || len(p0.GG) < poolFloor || len(p0.TG) < poolFloor || len(p0.WW) < poolFloor {
			if fastN < 24 {
				wait = 30 * time.Second
				batchN = 8
				fastN++
			} else {
				fastN = 0
			}
		} else {
			fastN = 0
		}
		time.Sleep(wait)
		if _, err := os.Stat(disabledF); err == nil {
			continue
		}
		if batchN == 0 {
			continue
		}
		if shouldSleep() {
			continue
		}
		p := loadPools()
		if len(p.YT)+len(p.GG)+len(p.TG) == 0 {
			continue
		}
		delays := nodeDelays()
		changed := false
		p.YT = prunePool(p.YT, delays, p.Fail, &changed)
		p.GG = prunePool(p.GG, delays, p.Fail, &changed)
		p.TG = prunePool(p.TG, delays, p.Fail, &changed)
		p.WW = prunePool(p.WW, delays, p.Fail, &changed)
		all := listNodes()
		cand := make([]string, 0, len(all))
		for _, n := range all {
			if !inPool(p, n) {
				cand = append(cand, n)
			}
		}
		if len(cand) > 0 {
			n := batchN
			if len(cand) < n {
				n = len(cand)
			}
			batch := make([]string, 0, n)
			for k := 0; k < n; k++ {
				batch = append(batch, cand[(p.Cursor+k)%len(cand)])
			}
			p.Cursor = (p.Cursor + n) % len(cand)
			rr := make([][4]int, len(batch))
			var wg sync.WaitGroup
			for i, node := range batch {
				wg.Add(1)
				go func(i int, node string) {
					defer wg.Done()
					rr[i] = [4]int{-1, -1, -1, -1}
					rr[i][0] = probeNodeURL(node, urlYT)
					rr[i][1] = probeNodeURL(node, testURL)
					rr[i][2] = probeNodeURL(node, urlTG)
					rr[i][3] = probeNodeURL(node, urlWWW)
				}(i, node)
			}
			wg.Wait()
			liveMu.Lock()
			for i, node := range batch {
				best := rr[i][0]
				if best <= 0 {
					best = rr[i][1]
				}
				if best <= 0 {
					best = rr[i][2]
				}
				if best <= 0 {
					best = rr[i][3]
				}
				liveMap[node] = liveStat{Delay: best, Ts: time.Now().Format("15:04:05")}
			}
			liveMu.Unlock()
			for i, node := range batch {
				if rr[i][0] > 0 {
					if np, ch := addBest(p.YT, node, rr[i][0]); ch {
						p.YT = np
						changed = true
					}
				}
				if rr[i][1] > 0 {
					if np, ch := addBest(p.GG, node, rr[i][1]); ch {
						p.GG = np
						changed = true
					}
				}
				if rr[i][2] > 0 {
					if np, ch := addBest(p.TG, node, rr[i][2]); ch {
						p.TG = np
						changed = true
					}
				}
				if rr[i][3] > 0 {
					if np, ch := addBest(p.WW, node, rr[i][3]); ch {
						p.WW = np
						changed = true
					}
				}
			}
		}
		if len(p.YT) > 0 && !poolUsable(p.YT, delays) {
			p.YT = bestN(all, delays, poolCap)
			changed = true
		}
		if len(p.GG) > 0 && !poolUsable(p.GG, delays) {
			p.GG = bestN(all, delays, poolCap)
			changed = true
		}
		if len(p.TG) > 0 && !poolUsable(p.TG, delays) {
			p.TG = bestN(all, delays, poolCap)
			changed = true
		}
		if len(p.WW) > 0 && !poolUsable(p.WW, delays) {
			p.WW = bestN(all, delays, poolCap)
			changed = true
		}
		if changed {
			if time.Since(lastReload) > 3*time.Minute {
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
	}
}

func liveLoop() {
	for {
		b, err := ctrl("GET", "/proxies", nil)
		if err == nil {
			var m struct {
				Proxies map[string]struct {
					History []struct {
						Time  string `json:"time"`
						Delay int    `json:"delay"`
					} `json:"history"`
				} `json:"proxies"`
			}
			if json.Unmarshal(b, &m) == nil {
				liveMu.Lock()
				for k, v := range m.Proxies {
					if !isNodeName(k) || len(v.History) == 0 {
						continue
					}
					h := v.History[len(v.History)-1]
					liveMap[k] = liveStat{Delay: h.Delay, Ts: h.Time}
				}
				liveAt = time.Now().Format("15:04:05")
				liveMu.Unlock()
			}
		}
		time.Sleep(12 * time.Second)
	}
}

func delayHandler(w http.ResponseWriter, r *http.Request) {
	names := listNodes()
	if r.URL.Query().Get("force") != "1" {
		liveMu.RLock()
		res := make([]NodeInfo, len(names))
		for i, n := range names {
			d := -1
			if it, ok := liveMap[n]; ok {
				d = it.Delay
			}
			res[i] = NodeInfo{Name: n, Delay: d}
		}
		ts := liveAt
		liveMu.RUnlock()
		cur, d := currentNode()
		writeJSON(w, map[string]interface{}{"nodes": res, "current": cur, "delay": d, "ts": ts, "live": true})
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
	liveMu.RLock()
	ts := liveAt
	liveMu.RUnlock()
	writeJSON(w, map[string]interface{}{"nodes": res, "current": cur, "delay": d, "ts": ts, "live": false})
}

func toggleHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On bool `json:"on"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	os.MkdirAll(filepath.Dir(disabledF), 0755)
	guardSh := filepath.Join(dataDir, "guard.sh")
	if req.On {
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
	p := "/proxies/AUTO-GG/delay?url=" + url.QueryEscape(egressURL) + "&timeout=5000"
	t0 := time.Now()
	b, err := ctrl("GET", p, nil)
	cost := time.Since(t0).Milliseconds()
	ok := false
	d := 0
	if err == nil {
		var m map[string]interface{}
		if json.Unmarshal(b, &m) == nil {
			if v, ok2 := m["delay"].(float64); ok2 && v > 0 {
				ok = true
				d = int(v)
			}
		}
	}
	writeJSON(w, map[string]interface{}{"ok": ok, "ms": d, "cost": cost})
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
	fmt.Fprintf(lf, time.Now().Format("01-02 15:04:05 ")+f+"\n", a...)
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
		s.LastRun = time.Now().Format("2006-01-02 15:04:05")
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

func main() {
	os.MkdirAll(pth("run"), 0755)
	os.MkdirAll(pth("rules"), 0755)
	selfHealOnBoot()
	for _, f := range []string{failRules, failIPRules, okRules, okIPRules} {
		if _, err := os.Stat(pth(f)); err != nil {
			writeFileAtomic(pth(f), []byte("payload: []\n"), 0644)
		}
	}
	go learnLoop()
	go probeLoop()
	go verifyLoop()
	go autoLoop()
	go liveLoop()
	go poolLoop()
	go switcherLoop()
	go func() {
		time.Sleep(10 * time.Second)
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
	http.HandleFunc("/api/build", nc(buildHandler))
	http.HandleFunc("/api/delay", nc(delayHandler))
	http.HandleFunc("/api/toggle", nc(toggleHandler))
	http.HandleFunc("/api/egress", nc(egressHandler))
	http.HandleFunc("/api/auto", nc(autoHandler))
	http.HandleFunc("/api/matrix", nc(matrixHandler))
	http.HandleFunc("/api/apply", nc(applyHandler))
	http.HandleFunc("/api/conn", nc(connHandler))
	http.HandleFunc("/api/pick", nc(pickHandler))
	http.HandleFunc("/", nc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := pageFS.ReadFile("page.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	}))
	http.ListenAndServe(uiAddr, nil)
}
