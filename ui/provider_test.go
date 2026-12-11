package main

import "testing"

// 若同步只补规则不补 provider，内核会在解析阶段 fatal，整机断网。
func TestApplyStaticAddsCNProvider(t *testing.T) {
	cfg := map[string]interface{}{
		"dns": map[string]interface{}{
			"nameserver":         dnsUpstreams(),
			"default-nameserver": dnsUpstreams(),
		},
		"rules": buildRules(),
		"rule-providers": map[string]interface{}{
			"failed": map[string]interface{}{
				"type": "file", "behavior": "domain",
				"path": "./" + failRules, "interval": 20,
			},
		},
	}
	if !applyStatic(cfg, dnsUpstreams()) {
		t.Fatal("配置缺少 cn-domain provider，却未判定为有改动")
	}
	prov, ok := cfg["rule-providers"].(map[string]interface{})
	if !ok {
		t.Fatal("rule-providers 结构被破坏")
	}
	if _, has := prov["cn-domain"]; !has {
		t.Fatal("规则链里有 RULE-SET,cn-domain 却没有补上对应 provider")
	}
	// 幂等：每分钟对齐一次，稳定时必须返回 false，否则会不断重载打断连接。
	if applyStatic(cfg, dnsUpstreams()) {
		t.Fatal("已经对齐后又判定有改动，会导致每分钟重载")
	}
}

// 完全没有 rule-providers 段的极端配置也要能修好，不能只是跳过。
func TestApplyStaticCreatesProvidersSection(t *testing.T) {
	cfg := map[string]interface{}{
		"dns": map[string]interface{}{
			"nameserver":         dnsUpstreams(),
			"default-nameserver": dnsUpstreams(),
		},
		"rules": buildRules(),
	}
	if !applyStatic(cfg, dnsUpstreams()) {
		t.Fatal("缺少整个 rule-providers 段，却未判定为有改动")
	}
	prov, ok := cfg["rule-providers"].(map[string]interface{})
	if !ok {
		t.Fatal("未创建 rule-providers 段")
	}
	if _, has := prov["cn-domain"]; !has {
		t.Fatal("未创建 cn-domain provider")
	}
}
