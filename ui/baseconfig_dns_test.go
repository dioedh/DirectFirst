package main

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 校验 baseConfig 生成的 DNS 段确实带上了"经代理解析"的策略。
// 这不是补丁验证，而是防止配置生成与文件写入之间再被谁覆盖掉。
func TestBaseConfigDNSPolicy(t *testing.T) {
	cfg := baseConfig(nil, nil)
	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(b)
	for _, want := range []string{
		"telesco.pe",
		"dns-query#AUTO-TG",
		"dns-query#AUTO-GG",
		"dns-query#AUTO-GH",
		"geosite:telegram",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("生成配置缺少 %q", want)
		}
	}
	t.Logf("dns 段长度 %d", len(s))
}
