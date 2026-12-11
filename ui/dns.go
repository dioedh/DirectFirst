package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DNS 策略：解析链只有国内可信公共 DNS，固定不变。
//
// 旧做法是"优先用本网下发的 DNS（WiFi 是路由器、移动网是运营商），公网兜底"。
// 实测这一步是有害的：mihomo 对 nameserver 列表并发查询、取最先返回的那份，
// 而路由器插件与运营商递归常给出跨网甚至境外的 CDN 地址，响应又比公共 DNS 快，
// 于是错误答案稳定抢先。抖音 api.amemv.com / www.iesdouyin.com 解析直接失败
// （核心侧 500），用户感知就是"只有抖音没网"；www.douyin.com 则被解析到境外
// 字节 CDN 的 103.216.136.164。本网 DNS 因此整条退出解析链，不留兜底——
// 它给的是错答案，不是不可达，兜底反而把错误答案固化下来。
//
// 这里刻意不用 DoH 作为主力：DoH 要先解析 DoH 服务器自己的域名，
// 这一步出问题就是全局 DNS 超时（全网断），比"可能被污染"严重得多。

// cnDNS 是国内域名唯一使用的解析上游：阿里 + 腾讯 + 百度，分属三家不同运营商。
//
// 不用"当前网络下发的 DNS"（路由器/运营商）解析国内站，原因有两个：
//  1. 路由器常带"DNS 优选/加速"插件，会把国内 CDN 解析到海外接入点；
//  2. 运营商 114 这类递归对 CDN 调度不准，容易给出跨网甚至境外 IP。
//
// 症状很具体：域名解析到境外、TCP 能连上、然后长时间无响应，用户感知就是
// "只有某个 App 没网"。三家都是国内 CDN 的权威解析方，就近结果最准。
func cnDNS() []string {
	return []string{"223.5.5.5", "119.29.29.29", "1.12.12.12", "180.76.76.76"}
}

// dnsUpstreams 就是 cnDNS()：解析链只有这一份，不再混入本网 DNS。
// 独立成函数是为了语义清楚——nameserver / default-nameserver 取它，
// nameserver-policy 的 geosite:cn / private 也取 cnDNS()，两边同源。
func dnsUpstreams() []string {
	return append([]string{}, cnDNS()...)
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

// syncStatic 把"由代码派生"的静态段写回配置：rules 与 dns 的策略段。
//
// 为什么要这么做：proxies/groups 来自订阅（变化慢，重建要拉订阅加预筛），
// rules/DNS 来自代码（随版本变）。两者混在同一个 config.yaml 里，于是升级
// 二进制后规则仍是旧的那份——本次抖音故障正是如此：dns 段被网络同步改写
//
// 处理原则：代码是静态段的唯一事实源。每次进来重算一遍，一致就不落盘、
// 不重载（幂等，不打扰正在跑的连接）；不一致才写回并 reload。
func syncStatic() {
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
	if !applyStatic(cfg, up) {
		return
	}

	// 序列化必须与 buildConfig 同源：走 marshalCfg 的 quoteScalars。直接用
	// yaml.Marshal 时，ss-2022 密码这类含 '+' '/' 的字符串会被写成裸标量，
	// 内核读到变形串后整份配置被拒，guard 只能回退旧配置——这条路径每分钟
	// 都可能触发（dnsLoop），是此前"导进去但节点不生效"的另一个入口。
	nb, err := marshalCfg(cfg)
	if err != nil {
		return
	}
	// 先放行新 DNS，再让核心切过去：顺序反了就是一轮自己查自己的死循环
	applyRules()
	if err := writeFileAtomic(pth("config.yaml"), nb, 0644); err != nil {
		logf("cfg: 写配置失败: %v", err)
		return
	}
	logf("cfg: 静态段已同步（rules %d 条，DNS %v）", len(toStrings(cfg["rules"])), up)
	reloadCore()
}

// applyStatic 把静态段写进 cfg，返回是否发生了改动。
// 纯函数：不碰文件、不重载核心，因此可以直接单测幂等性——
// 每分钟调一次，稳定时必须返回 false，否则会不断重载打断连接。
func applyStatic(cfg map[string]interface{}, up []string) bool {
	dns, ok := cfg["dns"].(map[string]interface{})
	if !ok {
		return false
	}
	changed := false
	if !sameStrings(toStrings(dns["nameserver"]), up) {
		dns["nameserver"] = up
		dns["default-nameserver"] = up
		changed = true
	}
	// 国内/局域网域名固定走 cnDNS()，不跟随本网 DNS：
	// 路由器优选与运营商递归会把国内 CDN 解析到海外接入点。
	if pol, ok := dns["nameserver-policy"].(map[string]interface{}); ok {
		for _, k := range []string{"geosite:cn", "geosite:private"} {
			if _, has := pol[k]; has && !sameStrings(toStrings(pol[k]), cnDNS()) {
				pol[k] = cnDNS()
				changed = true
			}
		}
	}
	if !sameStrings(toStrings(dns["fake-ip-filter"]), fakeIPFilter()) {
		dns["fake-ip-filter"] = fakeIPFilter()
		changed = true
	}
	if !sameStrings(toStrings(cfg["rules"]), buildRules()) {
		cfg["rules"] = buildRules()
		changed = true
	}
	// rule-providers 同样是静态段：名单文件会被定时更新、也可能被清理，
	// 这里保证 cn-domain 的 provider 与规则链里的 RULE-SET 同时存在。
	// 只补规则不补 provider，内核会在解析阶段 fatal 拒绝启动（整机断网）——
	if prov, ok := cfg["rule-providers"].(map[string]interface{}); ok {
		if cur, has := prov["cn-domain"]; !has || !sameProvider(cur, cnListProvider()) {
			prov["cn-domain"] = cnListProvider()
			changed = true
		}
	} else {
		cfg["rule-providers"] = map[string]interface{}{"cn-domain": cnListProvider()}
		changed = true
	}
	return changed
}

// sameProvider 比较两个 provider 定义是否等价。只比会影响内核行为的字段，
// 不整体 deep-equal：map 里的值可能是 float64（YAML 读回来的数字），
// 直接比较类型会永远不相等，导致每分钟都误判为"有改动"并重载。
func sameProvider(a, b interface{}) bool {
	am, ok1 := a.(map[string]interface{})
	bm, ok2 := b.(map[string]interface{})
	if !ok1 || !ok2 {
		return false
	}
	for _, k := range []string{"type", "behavior", "format", "path"} {
		as, _ := am[k].(string)
		bs, _ := bm[k].(string)
		if as != bs {
			return false
		}
	}
	if af, ok := numOf(am["interval"]); ok {
		bf, ok2 := numOf(bm["interval"])
		if !ok2 || af != bf {
			return false
		}
	} else if _, ok := numOf(bm["interval"]); ok {
		return false
	}
	return true
}

// numOf 把 YAML 读回来的数字统一成 float64 再比，兼容 int / float64 两种来源。
func numOf(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// dnsLoop 每分钟对齐一次静态段：网络 DNS、DNS 策略、假 IP 白名单、规则表。
// 这些都可能变（切网、升级版本），一致时 syncStatic 直接返回，不产生任何抖动。
func dnsLoop() {
	syncStatic()
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for range t.C {
		syncStatic()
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
