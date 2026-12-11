package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 第三级兜底配置是"内核一定起得来"的唯一保证，所以它必须：
//   - 能被 YAML 正常解析；
//   - 不引用 rule-provider / geosite / 代理组（这三类正是过去把内核弄崩的全部原因）；
//   - 端口与 guard 的判活、劫持口径一致。
//
// 任何一条破了，兜底就名存实亡——而且是最难发现的那种：平时用不到，真出事时才露。
func TestMinimalConfigIsSafe(t *testing.T) {
	b := []byte(fmt.Sprintf(minimalConfigTpl, ctrlKey))
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("最小配置无法解析：%v", err)
	}

	// 端口必须与劫持/判活口径一致：guard 用 7892 判内核是否在岗，
	// AE_OUT 也把 tcp 全量 REDIRECT 到 7892。写成别的端口等于内核起来了但没人用。
	if p, _ := cfg["redir-port"].(int); p != 7892 {
		t.Fatalf("redir-port 必须为 7892，实际 %v", cfg["redir-port"])
	}
	if p, _ := cfg["mixed-port"].(int); p != 7890 {
		t.Fatalf("mixed-port 必须为 7890，实际 %v", cfg["mixed-port"])
	}

	// 规则只能是单条 MATCH,DIRECT
	rules, _ := cfg["rules"].([]interface{})
	if len(rules) != 1 {
		t.Fatalf("最小配置规则条数必须为 1，实际 %v", rules)
	}
	if s, _ := rules[0].(string); s != "MATCH,DIRECT" {
		t.Fatalf("最小配置末条必须是 MATCH,DIRECT，实际 %q", s)
	}
	for _, r := range rules {
		s, _ := r.(string)
		if strings.Contains(s, "RULE-SET") || strings.Contains(s, "GEOSITE") || strings.Contains(s, "GEOIP") {
			t.Fatalf("最小配置不得引用外部规则集：%s", s)
		}
	}

	// 不允许出现任何 provider
	if v, has := cfg["rule-providers"]; has {
		if m, ok := v.(map[string]interface{}); !ok || len(m) > 0 {
			t.Fatalf("最小配置不得注册 rule-providers：%v", v)
		}
	}
	// 代理组必须为空
	if v, has := cfg["proxy-groups"]; has {
		if arr, ok := v.([]interface{}); ok && len(arr) > 0 {
			t.Fatalf("最小配置不得含代理组：%v", v)
		}
	}

	// DNS 必须 redir-host：fake-ip 会把国内域名也变成 198.18.x.x 假地址，
	// 而这一级没有 fake-ip-filter 放行表，等于所有站都打不开。
	dns, _ := cfg["dns"].(map[string]interface{})
	if dns == nil {
		t.Fatalf("最小配置必须有 dns 段")
	}
	if s, _ := dns["enhanced-mode"].(string); s != "redir-host" {
		t.Fatalf("最小配置 DNS 必须是 redir-host，实际 %q", s)
	}
}

// 层级数值一旦被改动，日志与页面上的"当前降级到第几级"就会错位。
func TestCoreTierOrder(t *testing.T) {
	if !(coreTierNormal < coreTierBackup && coreTierBackup < coreTierMin) {
		t.Fatalf("层级顺序异常：normal=%d backup=%d min=%d", coreTierNormal, coreTierBackup, coreTierMin)
	}
}

// 模块里随包分发的 config.min.yaml 必须和代码里的模板同源。
//
// 两边是两处独立的起点：guard.sh 的 tier2 读磁盘那一份，aeui 的 tier2 在文件
// 缺失时才用模板写。它们一旦漂移，就会出现"守护拉得起内核、UI 拉起来的却没有
// 劫持端口"这种没人查得清的鬼状态。这里用同一个校验函数把它们钉在一起。
// 随包内容目录随仓库布局变化：旧工程是 ../mod，单仓多模块是 ..（模块根）。
// 统一在这里探测，测试不再与某一种目录布局耦合。
func shippedDir(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"../mod", ".."} {
		if _, err := os.Stat(filepath.Join(cand, "config.min.yaml")); err == nil {
			return cand
		}
	}
	t.Fatalf("找不到随包 config.min.yaml（已尝试 ../mod 与 ..）")
	return ""
}

func TestShippedMinConfigMatchesCode(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(shippedDir(t), "config.min.yaml"))
	if err != nil {
		t.Fatalf("模块里缺少 config.min.yaml（三级兜底的最后一档就没了）：%v", err)
	}
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("随包 config.min.yaml 无法解析：%v", err)
	}
	if p, _ := cfg["redir-port"].(int); p != 7892 {
		t.Fatalf("随包最小配置 redir-port 必须 7892，实际 %v", cfg["redir-port"])
	}
	if p, _ := cfg["mixed-port"].(int); p != 7890 {
		t.Fatalf("随包最小配置 mixed-port 必须 7890，实际 %v", cfg["mixed-port"])
	}
	if s, _ := cfg["secret"].(string); s != ctrlKey {
		t.Fatalf("随包最小配置 secret 必须与 ctrlKey 一致（%s），实际 %q", ctrlKey, s)
	}
	dns, _ := cfg["dns"].(map[string]interface{})
	if dns == nil {
		t.Fatalf("随包最小配置必须有 dns 段")
	}
	// fake-ip 会把国内域名也解析成 198.18.x.x，这一级没有 fake-ip-filter 表兜底，
	// 结果就是 tier2 下所有站都打不开（实测 baidu 000）。必须 redir-host。
	if s, _ := dns["enhanced-mode"].(string); s != "redir-host" {
		t.Fatalf("最小配置 DNS 必须是 redir-host，实际 %q", s)
	}
	if _, has := dns["fake-ip-range"]; has {
		t.Fatalf("redir-host 下不应残留 fake-ip-range")
	}
	if v, has := cfg["rule-providers"]; has {
		t.Fatalf("随包最小配置不得注册 rule-providers：%v", v)
	}
	rules, _ := cfg["rules"].([]interface{})
	if len(rules) != 1 {
		t.Fatalf("随包最小配置规则条数必须 1，实际 %d", len(rules))
	}
	if s, _ := rules[0].(string); s != "MATCH,DIRECT" {
		t.Fatalf("随包最小配置末条必须 MATCH,DIRECT，实际 %q", s)
	}
}

// 探测实例不能被当成"重复主内核"清理：mainCorePids 对读不到 cmdline 的 pid
// （进程刚退出、/proc 不可读）按主内核保留，宁可少杀一次也不漏空壳；
// 对真实存在的探测进程必须剔除。这里验前半段语义。
func TestMainCorePidsKeepsUnknown(t *testing.T) {
	got := mainCorePids([]string{"999901", "999902", "999903"})
	if len(got) != 3 {
		t.Fatalf("读不到 cmdline 的 pid 应全部保留，实际保留 %d 个", len(got))
	}
	empty := mainCorePids(nil)
	if len(empty) != 0 {
		t.Fatalf("空输入应返回空，实际 %d", len(empty))
	}
}
