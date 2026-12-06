package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// DNS 策略：优先用当前网络自己下发的 DNS（WiFi 是路由器、移动网是运营商），
// 它们在本地网内，公网 DNS 全挂时仍然可用；公网 DNS 只作为兜底。
//
// 这里刻意不用 DoH 作为主力：DoH 要先解析 DoH 服务器自己的域名，
// 这一步出问题就是全局 DNS 超时（全网断），比"可能被污染"严重得多。

var (
	dnsMu     sync.Mutex
	dnsCache  []string
	dnsCacheT time.Time
)

// defaultIface 返回当前默认路由的出口接口名（wlan0 / rmnet_dataN）。
func defaultIface() string {
	out, err := exec.Command("ip", "route", "show", "default").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "dev" {
				return f[i+1]
			}
		}
	}
	return ""
}

var dnsAddrRe = regexp.MustCompile(`DnsAddresses: \[ ([^\]]*) \]`)

// sysDNS 取当前默认网络下发的 IPv4 DNS。
// Android 15 上 net.dns1 已废弃（读出来是空），只能从 dumpsys connectivity
// 的 DnsAddresses 里取；取不到就返回空，调用方回退到公网 DNS，不影响可用性。
func sysDNS() []string {
	dnsMu.Lock()
	defer dnsMu.Unlock()
	if time.Since(dnsCacheT) < 30*time.Second {
		return dnsCache
	}
	dnsCacheT = time.Now()
	dnsCache = nil
	iface := defaultIface()
	if iface == "" {
		return nil
	}
	out, err := exec.Command("dumpsys", "connectivity").Output()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "InterfaceName: "+iface) {
			continue
		}
		m := dnsAddrRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, a := range strings.Split(m[1], ",") {
			a = strings.TrimPrefix(strings.TrimSpace(a), "/")
			// 只要 IPv4：ipv6 在配置里是关的，链路本地地址（含 %）不可用
			if a == "" || strings.Contains(a, ":") || strings.Contains(a, "%") {
				continue
			}
			if !validIPv4(a) || seen[a] {
				continue
			}
			seen[a] = true
			dnsCache = append(dnsCache, a)
		}
		break
	}
	return dnsCache
}

func validIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 3 {
			return false
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
		}
		if n > 255 {
			return false
		}
	}
	return true
}

// dnsUpstreams 返回当前应使用的 DNS：本网 DNS 在前，公网 DNS 兜底。
func dnsUpstreams() []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, a := range append(sysDNS(), "223.5.5.5", "119.29.29.29") {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// proxiedDNS 返回一条挂在该代理组上的 DoH 上游。
// mihomo 的 "上游#组名" 语法表示"这次查询本身走该组发出"，
// 于是污染域名能拿到真实结果，且不需要额外维护 DoH 数量。
func proxiedDNS(group string) []string {
	return []string{"https://1.1.1.1/dns-query#" + group}
}

// writeDNSList 把 DNS 白名单写给 guard.sh。
// mihomo 以 root 运行，它发出的 53 端口请求同样会命中 AE_OUT 的 REDIRECT；
// 如果不按这份列表放行，解析会被劫持回 1053，自己查自己成死循环。
func writeDNSList(up []string) {
	_ = os.MkdirAll(pth("run"), 0755)
	if err := writeFileAtomic(pth("run/dns.list"), []byte(strings.Join(up, "\n")+"\n"), 0644); err != nil {
		logf("dns: 写白名单失败: %v", err)
	}
}

// applyRules 让 guard 立即按最新白名单重建 iptables。
// 必须在 reloadCore 之前：先放行新 DNS，再让核心去用，顺序反了就是一轮死循环。
func applyRules() {
	if err := exec.Command("sh", filepath.Join(dataDir, "guard.sh"), "apply").Run(); err != nil {
		logf("dns: 重建规则失败: %v", err)
	}
}

// syncDNS 在网络变化后把系统 DNS 同步进配置。
// 只改 dns 段，不动 proxies，避免因为换了个网络就把订阅和池子重拉一遍。
func syncDNS() {
	up := dnsUpstreams()
	writeDNSList(up)
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return
	}
	var cfg map[string]interface{}
	if yaml.Unmarshal(b, &cfg) != nil {
		return
	}
	dns, ok := cfg["dns"].(map[string]interface{})
	if !ok {
		return
	}
	if sameStrings(toStrings(dns["nameserver"]), up) {
		return
	}
	dns["nameserver"] = up
	dns["default-nameserver"] = up
	if pol, ok := dns["nameserver-policy"].(map[string]interface{}); ok {
		if _, has := pol["geosite:cn"]; has {
			pol["geosite:cn"] = up
		}
		if _, has := pol["geosite:private"]; has {
			pol["geosite:private"] = up
		}
	}
	nb, err := yaml.Marshal(cfg)
	if err != nil {
		return
	}
	// 先放行新 DNS，再让核心切过去
	applyRules()
	if err := writeFileAtomic(pth("config.yaml"), nb, 0644); err != nil {
		logf("dns: 写配置失败: %v", err)
		return
	}
	logf("dns: 跟随当前网络切换到 %v", up)
	reloadCore()
}

// dnsLoop 每分钟看一次当前网络的 DNS 是否变了（WiFi/移动网切换，
// 或路由器下发的 DNS 换了），变了才同步进配置并重建白名单。
func dnsLoop() {
	syncDNS()
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for range t.C {
		syncDNS()
	}
}

func toStrings(v interface{}) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []interface{}:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func sameStrings(a, b []string) bool {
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
