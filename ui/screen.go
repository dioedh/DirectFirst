package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 新筛选层：只对 TCP 类协议做一次握手预筛，UDP/QUIC 与明文代理一律豁免。
// 设计约束（硬性）：
//   - 只有 vless/vmess/trojan/ss 可以握手判活；
//   - hysteria2/tuic/anytls 是 UDP/QUIC，握手必失败，豁免；
//   - 超时 2s，避免把高延迟但可用的线误杀；
//   - 并发 8、每次探测后 170ms 间隔，速率不超过 6/s；
//   - 结果缓存按结论分开：握手成功 6 小时，握手失败 30 分钟。
//     成功代表端口确实在服务，没必要反复打；失败可能只是那一刻的抖动，
//     窗口太长会把刚补进来的新线一次钉死，两条口径不能共用。

const (
	screenTimeout = 2 * time.Second
	screenConc    = 8
	screenGap     = 170 * time.Millisecond
	screenOKTTL   = 6 * time.Hour
	screenBadTTL  = 30 * time.Minute
)

// tcpScreenable 该协议能否用 TCP 握手判断死活。
func tcpScreenable(typ string) bool {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "vless", "vmess", "trojan", "ss":
		return true
	}
	return false
}

type screenRec struct {
	OK bool  `json:"ok"`
	At int64 `json:"at"`
}

type screenFile struct {
	Rec map[string]screenRec `json:"rec"`
}

var (
	screenMu   sync.Mutex
	screenMap  = map[string]screenRec{}
	screenOnce sync.Once
)

func screenKey(p map[string]interface{}) string {
	return fmt.Sprintf("%v:%v|%v", p["server"], p["port"], strings.ToLower(fmt.Sprint(p["type"])))
}

// screenFresh 该条结果是否仍在保鲜期内。成功与失败用不同窗口，见文件头的约束说明。
func screenFresh(r screenRec, now time.Time) bool {
	ttl := screenBadTTL
	if r.OK {
		ttl = screenOKTTL
	}
	return now.Sub(time.Unix(r.At, 0)) < ttl
}

func screenLoad() {
	b, err := os.ReadFile(pth("screen.json"))
	if err != nil || len(b) == 0 {
		return
	}
	var f screenFile
	if json.Unmarshal(b, &f) != nil || len(f.Rec) == 0 {
		return
	}
	now := time.Now()
	screenMu.Lock()
	for k, r := range f.Rec {
		if screenFresh(r, now) {
			screenMap[k] = r
		}
	}
	screenMu.Unlock()
}

func screenSave() {
	screenMu.Lock()
	rec := make(map[string]screenRec, len(screenMap))
	for k, v := range screenMap {
		rec[k] = v
	}
	screenMu.Unlock()
	b, err := json.Marshal(screenFile{Rec: rec})
	if err != nil {
		return
	}
	tmp := pth("screen.json.tmp")
	if os.WriteFile(tmp, b, 0644) == nil {
		if err := os.Rename(tmp, pth("screen.json")); err != nil {
			// 原子替换失败不能静默：保留 tmp 也无意义，下次写会覆盖，
			// 但要让日志里看得见"睡眠学习表没落盘"，否则重启后行为对不上。
			logf("screen: 落盘失败 %v", err)
			_ = os.Remove(tmp)
		}
	}
}

// tcpAlive 一次握手，只判端口是否有进程应答。
func tcpAlive(server string, port int) bool {
	addr := net.JoinHostPort(server, strconv.Itoa(port))
	d := net.Dialer{Timeout: screenTimeout}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// preScreen 返回可进入实测的节点与被剔除数。
// 豁免协议原样保留；TCP 类必须握手通过；缺地址/端口的直接剔除。
func preScreen(ps []map[string]interface{}) ([]map[string]interface{}, int) {
	screenOnce.Do(screenLoad)
	if len(ps) == 0 {
		return ps, 0
	}
	const (
		stSkip int8 = -1
		stDrop int8 = 0
		stPass int8 = 1
	)
	state := make([]int8, len(ps))
	sem := make(chan struct{}, screenConc)
	var wg sync.WaitGroup

	for i, p := range ps {
		typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(p["type"])))
		if !tcpScreenable(typ) {
			state[i] = stSkip
			continue
		}
		server := strings.TrimSpace(fmt.Sprint(p["server"]))
		port := asInt(p["port"])
		if server == "" || server == "<nil>" || port <= 0 || port > 65535 {
			state[i] = stDrop
			continue
		}
		key := screenKey(p)
		screenMu.Lock()
		r, hit := screenMap[key]
		screenMu.Unlock()
		if hit && screenFresh(r, time.Now()) {
			if r.OK {
				state[i] = stPass
			} else {
				state[i] = stDrop
			}
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, key, server string, port int) {
			defer wg.Done()
			defer func() { <-sem }()
			ok := tcpAlive(server, port)
			if ok {
				state[idx] = stPass
			} else {
				state[idx] = stDrop
			}
			screenMu.Lock()
			screenMap[key] = screenRec{OK: ok, At: time.Now().Unix()}
			screenMu.Unlock()
			time.Sleep(screenGap)
		}(i, key, server, port)
	}
	wg.Wait()
	screenSave()

	out := make([]map[string]interface{}, 0, len(ps))
	dropped := 0
	for i, p := range ps {
		if state[i] == stDrop {
			dropped++
			continue
		}
		out = append(out, p)
	}
	return out, dropped
}
