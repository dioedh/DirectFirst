package main

import (
	"testing"
)

// syncStatic 每分钟跑一次。若它不能做到"稳定时零改动"，
// 就会每分钟重载一次核心，表现为网络周期性卡顿。
// 同时它承担"升级后规则自动跟上"的职责，所以首次必须判定为有改动。
func TestApplyStaticIdempotent(t *testing.T) {
	up := dnsUpstreams()
	cfg := map[string]interface{}{
		"dns": map[string]interface{}{
			"nameserver":         []interface{}{"1.1.1.1"},
			"default-nameserver": []interface{}{"1.1.1.1"},
			"fake-ip-filter":     []interface{}{},
			"nameserver-policy": map[string]interface{}{
				"geosite:cn":      []interface{}{"1.1.1.1"},
				"geosite:private": []interface{}{"1.1.1.1"},
			},
		},
		"rules": []interface{}{"GEOSITE,cn,DIRECT", "MATCH,AUTO"},
	}

	if !applyStatic(cfg, up) {
		t.Fatal("首次同步应判定为有改动（规则与 DNS 都是旧的）")
	}
	if applyStatic(cfg, up) {
		t.Fatal("第二次同步应判定为无改动，否则会每分钟重载核心")
	}

	dns := cfg["dns"].(map[string]interface{})
	pol := dns["nameserver-policy"].(map[string]interface{})
	for _, k := range []string{"geosite:cn", "geosite:private"} {
		if !sameStrings(toStrings(pol[k]), cnDNS()) {
			t.Errorf("%s 应固定为 cnDNS，实际 %v", k, pol[k])
		}
	}

	// 同步之后兜底必须恢复成 MATCH,AUTO。"除直连名单外一律代理"失效的唯一入口就是这里。
	rules := toStrings(cfg["rules"])
	if len(rules) == 0 || rules[len(rules)-1] != "MATCH,"+accGroup {
		t.Fatalf("同步后兜底不是 MATCH,%s：%v", accGroup, rules)
	}
}

// 静态段必须在 proxies 存在时也能原地更新：只换 rules/dns，不动节点与分组。
func TestApplyStaticKeepsProxies(t *testing.T) {
	proxies := []interface{}{map[string]interface{}{"name": "n0001", "type": "hysteria2"}}
	groups := []interface{}{map[string]interface{}{"name": "AUTO", "type": "url-test"}}
	cfg := map[string]interface{}{
		"proxies":      proxies,
		"proxy-groups": groups,
		"dns":          map[string]interface{}{"nameserver-policy": map[string]interface{}{}},
		"rules":        []interface{}{},
	}
	applyStatic(cfg, dnsUpstreams())
	if len(cfg["proxies"].([]interface{})) != 1 {
		t.Error("applyStatic 不应改动 proxies")
	}
	if len(cfg["proxy-groups"].([]interface{})) != 1 {
		t.Error("applyStatic 不应改动 proxy-groups")
	}
}

// 假 IP 白名单只保留系统必需项。
// 曾经这里会按手写的 63 项国内域名清单派生 +.x，那是补丁式做法：
// 新增站点要人工加，漏一个就复现"连上了不传数据"。现在直连是兜底，
// 通不通由闸门实测，白名单不该再承载"哪些域名要走直连"的职责。
func TestFakeIPFilterHasNoSiteList(t *testing.T) {
	for _, v := range fakeIPFilter() {
		if v == "+.douyin.com" || v == "+.amemv.com" || v == "+.hdslb.com" {
			t.Errorf("fake-ip-filter 仍含站点清单项 %s，应只保留系统项与 geosite:cn", v)
		}
	}
	// 局域网项必须有，否则内网服务会被送进代理
	found := false
	for _, v := range fakeIPFilter() {
		if v == "*.lan" {
			found = true
		}
	}
	if !found {
		t.Error("fake-ip-filter 缺少 *.lan")
	}
}
