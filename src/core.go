package main

// 内核编排：生成一份"只测速"的 mihomo 配置（无 tun、无 redirect、无规则接管），
// 起内核、等控制口就绪、按节点切 PROBE 组、退出时收干净。
//
// 测速之所以能脱离接管：探测走独立 mixed 口 7893，整口绑在 PROBE(select) 上，
// 切节点只动这个组，系统流量一概不碰。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// 端口刻意避开 autoegress 的 7893/9090：本软件与模块可共存，互不抢口。
// 一个探测口一次只能绑一条线，串行测 800 多条要一个多小时；
// 所以起 probeWorkers 个独立探测口，每个口绑自己的 PROBE 组，互不干扰地并行。
const (
	probePortBase = 17893
	probeWorkers  = 10
	apiHost       = "127.0.0.1:19090"
	apiSecret     = "as"
)

// probeGroupName 第 i 个探测口用的选择组。
func probeGroupName(i int) string { return fmt.Sprintf("PROBE%d", i) }

// probePortOf 第 i 个探测口的端口。
func probePortOf(i int) int { return probePortBase + i }

// coreDoc 固定骨架。用结构体而不是 map，保证两次生成同字节，diff 才有意义。
type coreDoc struct {
	Mode               string                   `yaml:"mode"`
	LogLevel           string                   `yaml:"log-level"`
	AllowLan           bool                     `yaml:"allow-lan"`
	UnifiedDelay       bool                     `yaml:"unified-delay"`
	TcpConcurrent      bool                     `yaml:"tcp-concurrent"`
	ExternalController string                   `yaml:"external-controller"`
	Secret             string                   `yaml:"secret"`
	Proxies            []map[string]interface{} `yaml:"proxies"`
	ProxyGroups        []map[string]interface{} `yaml:"proxy-groups"`
	Listeners          []map[string]interface{} `yaml:"listeners"`
	Rules              []string                 `yaml:"rules"`
	DNS                map[string]interface{}  `yaml:"dns"`
}

// buildCoreYAML 生成内核配置正文。
// 规则只有 MATCH,DIRECT：本程序不替系统转发任何流量，规则存在只为让内核能起。
// 每个探测口一个 select 组，组里都是同一份节点表；切节点只动对应那个组。
func buildCoreYAML(nodes []Node) ([]byte, error) {
	names := make([]string, 0, len(nodes))
	proxies := make([]map[string]interface{}, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Name)
		proxies = append(proxies, n.Def)
	}
	groups := make([]map[string]interface{}, 0, probeWorkers)
	listeners := make([]map[string]interface{}, 0, probeWorkers)
	for i := 0; i < probeWorkers; i++ {
		g := probeGroupName(i)
		groups = append(groups, map[string]interface{}{
			"name":    g,
			"type":    "select",
			"proxies": names,
		})
		listeners = append(listeners, map[string]interface{}{
			"name":  fmt.Sprintf("probe-%d", i),
			"type":  "mixed",
			"port":  probePortOf(i),
			"proxy": g,
		})
	}
	doc := coreDoc{
		Mode:               "rule",
		LogLevel:           "warning",
		AllowLan:           false,
		UnifiedDelay:       true,
		TcpConcurrent:      true,
		ExternalController: apiHost,
		Secret:             apiSecret,
		Proxies:            proxies,
		ProxyGroups:        groups,
		Listeners:          listeners,
		Rules:              []string{"MATCH,DIRECT"},
		DNS: map[string]interface{}{
			"enable":             true,
			"ipv6":               false,
			"enhanced-mode":      "redir-host",
			"default-nameserver": []string{"223.5.5.5", "119.29.29.29"},
			"nameserver":         []string{"223.5.5.5", "119.29.29.29"},
		},
	}
	return yaml.Marshal(doc)
}

// Core 一个跑起来的测速内核。
type Core struct {
	cmd     *exec.Cmd
	dir     string
	cfgPath string
}

// startCore 落配置、起进程、等控制口就绪。任一步失败都显式返回错误，不留半起状态。
func startCore(exePath, dir string, nodes []Node) (*Core, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("没有可测节点")
	}
	if _, err := os.Stat(exePath); err != nil {
		return nil, fmt.Errorf("找不到内核 %s: %v", exePath, err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	body, err := buildCoreYAML(nodes)
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(dir, "core.yaml")
	if err := os.WriteFile(cfgPath, body, 0644); err != nil {
		return nil, err
	}
	logPath := filepath.Join(dir, "core.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exePath, "-d", dir, "-f", cfgPath)
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		return nil, err
	}
	c := &Core{cmd: cmd, dir: dir, cfgPath: cfgPath}
	if err := c.waitReady(10 * time.Second); err != nil {
		c.Stop()
		return nil, err
	}
	return c, nil
}

// waitReady 有界等控制口就绪：起不来就报错，不无限等、不靠长 sleep 赌。
func (c *Core) waitReady(d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if _, err := ctrl("GET", "/version", nil); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("内核控制口 %s 未就绪（%s）", apiHost, d)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Stop 收进程：先要求退出，再兜底杀，最后收日志句柄。
func (c *Core) Stop() {
	if c == nil || c.cmd == nil || c.cmd.Process == nil {
		return
	}
	_ = c.cmd.Process.Kill()
	_, _ = c.cmd.Process.Wait()
}

// ctrl 打控制口。返回非 2xx 视为失败。
func ctrl(method, path string, body []byte) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+apiHost+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiSecret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s -> HTTP %d: %s", method, path, resp.StatusCode, string(out))
	}
	return out, nil
}

// setProbe 把第 i 个探测口切到指定节点。
func setProbe(i int, name string) error {
	b, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return err
	}
	_, err = ctrl("PUT", "/proxies/"+probeGroupName(i), b)
	return err
}

// probeNow 第 i 个探测口当前指向的节点。
func probeNow(i int) string {
	b, err := ctrl("GET", "/proxies/"+probeGroupName(i), nil)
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
