package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 当前在用的必须排第一，其余按名次顺延；组名与内置出站不许混进来。
func TestPickExportOrder(t *testing.T) {
	order := []string{"n0001", "n0002", "n0003", "n0004"}
	got := pickExportOrder(order, "n0003", 3)
	want := []string{"n0003", "n0001", "n0002"}
	if !sameStr(got, want) {
		t.Fatalf("now 优先失败: got %v want %v", got, want)
	}
	if g := pickExportOrder(order, "", 5); !sameStr(g, order) {
		t.Fatalf("无 now 时应按池序全取: got %v", g)
	}
	if g := pickExportOrder(order, "DIRECT", 2); !sameStr(g, order[:2]) {
		t.Fatalf("DIRECT 不该当节点导出: got %v", g)
	}
	if g := pickExportOrder(order, accGroup, 1); !sameStr(g, order[:1]) {
		t.Fatalf("组名不该当节点导出: got %v", g)
	}
}

// 导出文件必须是 Clash 能吃的完整骨架：proxies 只含选中的，两组齐全，规则兜底。
func TestBuildNodeExport(t *testing.T) {
	defs := map[string]map[string]interface{}{
		"n0001": {"name": "n0001", "type": "vless", "server": "1.2.3.4", "port": 443},
		"n0002": {"name": "n0002", "type": "trojan", "server": "5.6.7.8", "port": 8443},
		"n0003": {"name": "n0003", "type": "hysteria2", "server": "9.9.9.9", "port": 443},
	}
	b, kept, err := buildNodeExport([]string{"n0002", "n0001", "n9999"}, defs, "2026-12-12 23:00:00")
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if !sameStr(kept, []string{"n0002", "n0001"}) {
		t.Fatalf("缺失节点应被剔除: %v", kept)
	}
	var doc nodeExportDoc
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("导出的 YAML 不能回读: %v", err)
	}
	if doc.MixedPort != 7890 || doc.Mode != "rule" {
		t.Fatalf("骨架字段不对: %+v", doc)
	}
	if len(doc.Proxies) != 2 {
		t.Fatalf("proxies 条数=%d，应为 2", len(doc.Proxies))
	}
	if len(doc.ProxyGroups) != 2 || doc.ProxyGroups[0]["name"] != "PROXY" || doc.ProxyGroups[1]["name"] != accGroup {
		t.Fatalf("分组骨架不对: %+v", doc.ProxyGroups)
	}
	if len(doc.Rules) != 1 || doc.Rules[0] != "MATCH,PROXY" {
		t.Fatalf("规则不对: %v", doc.Rules)
	}
	if !strings.HasPrefix(string(b), "# autoegress 节点导出") {
		t.Fatalf("缺文件头注释")
	}
	// 导出文件不许带宿主专属段，否则导进别家会抢端口、抢控制口。
	for _, k := range []string{"tun:", "dns:", "external-controller"} {
		if strings.Contains(string(b), k) {
			t.Fatalf("导出文件混入宿主专属段 %q", k)
		}
	}
}

func TestBuildNodeExportEmpty(t *testing.T) {
	if _, _, err := buildNodeExport([]string{"n1"}, map[string]map[string]interface{}{}, ""); err == nil {
		t.Fatal("无匹配节点时应报错，不能产出空配置")
	}
}

func TestLoadProxyDefs(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	text := "proxies:\n  - name: a\n    type: ss\n    server: 1.1.1.1\n    port: 8388\n  - name: b\n    type: vless\n    server: 2.2.2.2\n    port: 443\n"
	if err := os.WriteFile(p, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
	defs, err := loadProxyDefs(p)
	if err != nil {
		t.Fatalf("读配置失败: %v", err)
	}
	if len(defs) != 2 || defs["a"]["type"] != "ss" || defs["b"]["port"] != 443 {
		t.Fatalf("解析结果不对: %+v", defs)
	}
	if _, err := loadProxyDefs(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("配置不存在时应报错")
	}
}
