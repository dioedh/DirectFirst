package main

// 节点导出：把池内最快的几条线导成一份别的 Clash 系客户端能直接导入的 YAML。
//
// 只做一件事：挑节点、取原始定义、套最小骨架。不重建任何协议字段——
// 内核正在用的那份定义就是唯一真源，手抄一遍等于给每种协议各留一个漏字段的机会。
// 导出文件不带 dns / tun / 控制口 / secret：导入到别的加速器后由宿主自己管这些，
// 带上只会和对方的监听和规则打架。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	nodeExportDefault = 5
	nodeExportMax     = 20
	// nodeExportDir 与订阅导出同址：用户在文件管理器只需要记一个目录。
	nodeExportDir = "/sdcard/Download/DirectFirst"
)

// nodeExportDoc 导出文件的固定骨架。用结构体而不是 map 落 YAML：
// map 的键序随实现变，同一份配置两次导出会得到不同文件，diff 就没意义了。
type nodeExportDoc struct {
	MixedPort   int                      `yaml:"mixed-port"`
	AllowLan    bool                     `yaml:"allow-lan"`
	Mode        string                   `yaml:"mode"`
	LogLevel    string                   `yaml:"log-level"`
	Proxies     []map[string]interface{} `yaml:"proxies"`
	ProxyGroups []map[string]interface{} `yaml:"proxy-groups"`
	Rules       []string                 `yaml:"rules"`
}

// pickExportOrder 决定导出顺序：当前真正在用的排第一，其余按池内排名。
// 纯函数，不读设备状态，便于单测。
func pickExportOrder(order []string, now string, n int) []string {
	if n <= 0 {
		n = nodeExportDefault
	}
	out := make([]string, 0, n)
	seen := make(map[string]bool, n)
	// 组名与内置出站不是节点，混进来导出的文件在别家客户端里必然导入失败。
	skip := func(nm string) bool {
		return nm == "" || nm == "DIRECT" || nm == "REJECT" || nm == accGroup || nm == probeGroup
	}
	add := func(nm string) {
		if skip(nm) || seen[nm] {
			return
		}
		seen[nm] = true
		out = append(out, nm)
	}
	add(now)
	for _, nm := range order {
		if len(out) >= n {
			break
		}
		add(nm)
	}
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// activeNode 读出口组当前指针。控制口不通不算导出失败：调用方退回池内排名。
func activeNode() string {
	b, err := ctrl("GET", "/proxies/"+accGroup, nil)
	if err != nil {
		return ""
	}
	var v struct {
		Now string `json:"now"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	return v.Now
}

// loadProxyDefs 从 config.yaml 取节点定义。只读不改：导出的字段必须与内核
// 正在用的完全一致（ws-opts、reality-opts、sni 少一个就导不进去）。
func loadProxyDefs(path string) (map[string]map[string]interface{}, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	defs := make(map[string]map[string]interface{}, len(cfg.Proxies))
	for _, p := range cfg.Proxies {
		if nm, ok := p["name"].(string); ok && nm != "" {
			defs[nm] = p
		}
	}
	return defs, nil
}

// buildNodeExport 生成可被 Clash 系客户端直接导入的最小配置。
func buildNodeExport(names []string, defs map[string]map[string]interface{}, stamp string) ([]byte, []string, error) {
	picked := make([]map[string]interface{}, 0, len(names))
	kept := make([]string, 0, len(names))
	for _, nm := range names {
		if d, ok := defs[nm]; ok {
			picked = append(picked, d)
			kept = append(kept, nm)
		}
	}
	if len(kept) == 0 {
		return nil, nil, fmt.Errorf("池内节点在配置里都找不到，先重建一次配置")
	}
	doc := nodeExportDoc{
		MixedPort: 7890,
		AllowLan:  false,
		Mode:      "rule",
		LogLevel:  "info",
		Proxies:   picked,
		ProxyGroups: []map[string]interface{}{
			{"name": "PROXY", "type": "select", "proxies": kept},
			{
				"name":             accGroup,
				"type":             "fallback",
				"url":              "https://www.gstatic.com/generate_204",
				"interval":         300,
				"timeout":          2000,
				"max-failed-times": 3,
				"proxies":          kept,
			},
		},
		Rules: []string{"MATCH,PROXY"},
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	head := "# autoegress 节点导出\n" +
		"# 生成时间: " + stamp + "\n" +
		"# 内容: 池内最快 " + strconv.Itoa(len(kept)) + " 条，当前在用的排第一\n" +
		"# 用法: Clash 系客户端 -> 配置/订阅 -> 导入本文件\n"
	return append([]byte(head), b...), kept, nil
}

// nodeExportHandler 导出接口。save=1 落盘，否则回文本给页面预览。
func nodeExportHandler(w http.ResponseWriter, r *http.Request) {
	n := nodeExportDefault
	if q := strings.TrimSpace(r.URL.Query().Get("n")); q != "" {
		if v, err := strconv.Atoi(q); err == nil && v > 0 {
			n = v
		}
	}
	if n > nodeExportMax {
		n = nodeExportMax
	}
	p := loadPools()
	names := pickExportOrder(poolUnion(p), activeNode(), n)
	if len(names) == 0 {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "池内没有可用节点，先在首页跑一次全量测速"})
		return
	}
	defs, err := loadProxyDefs(pth("config.yaml"))
	if err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": "读配置失败：" + err.Error()})
		return
	}
	text, kept, err := buildNodeExport(names, defs, ts("2006-01-02 15:04:05"))
	if err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "msg": err.Error()})
		return
	}
	fname := fmt.Sprintf("nodes-top%d-%s.yaml", len(kept), ts("20060102-1504"))
	if r.URL.Query().Get("save") == "1" {
		if err := os.MkdirAll(nodeExportDir, 0755); err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "建目录失败：" + err.Error()})
			return
		}
		path := filepath.Join(nodeExportDir, fname)
		if err := os.WriteFile(path, text, 0644); err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "msg": "写文件失败：" + err.Error()})
			return
		}
		logf("node export: %d 条 -> %s", len(kept), path)
		writeJSON(w, map[string]interface{}{"ok": true, "n": len(kept), "name": fname, "path": path, "names": kept})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "n": len(kept), "name": fname, "names": kept, "text": string(text)})
}
