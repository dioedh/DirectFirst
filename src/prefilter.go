package main

// 端口预筛：起内核之前先并发 TCP 连一次 server:port。
//
// 连不上的节点，让内核挨个去等三站超时也一定不合格，只是白等。
// 模块 v5.2.3 的全量测速本来就有这一步（先用 server:port 做 TCP 预筛，
// 端口都不通的节点不用再白等五个 URL），这里按同一口径搬到软件里。

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// prefilterDialTimeout 单次 TCP 连接超时。预筛只判"端口通不通"，
	// 不做握手、不发数据，所以给得比站点探测短。
	prefilterDialTimeout = 2 * time.Second
	// prefilterConcurrency 同时在连的地址数。
	prefilterConcurrency = 64
)

// nodeAddr 取节点的 server:port。缺字段或端口非法返回空串，直接判不可用。
func nodeAddr(p map[string]interface{}) string {
	server := strings.TrimSpace(fmt.Sprint(p["server"]))
	if server == "" || server == "<nil>" {
		return ""
	}
	port := 0
	switch v := p["port"].(type) {
	case int:
		port = v
	case int64:
		port = int(v)
	case float64:
		port = int(v)
	default:
		port, _ = strconv.Atoi(strings.TrimSpace(fmt.Sprint(v)))
	}
	if port <= 0 || port > 65535 {
		return ""
	}
	return net.JoinHostPort(server, strconv.Itoa(port))
}

// dialAlive 只做一次 TCP 连接，连上就关。
func dialAlive(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, prefilterDialTimeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// prefilterNodes 并发预筛，按原顺序返回 (可用, 不可用)。
// 同一 server:port 上的多个节点只连一次，靠结果表回填，避免重复拨号。
func prefilterNodes(nodes []Node) ([]Node, []Node) {
	addrs := make([]string, len(nodes))
	uniq := make(map[string]bool, len(nodes))
	for i, n := range nodes {
		a := nodeAddr(n.Def)
		addrs[i] = a
		if a != "" {
			uniq[a] = true
		}
	}

	aliveOf := make(map[string]bool, len(uniq))
	var mu sync.Mutex
	sem := make(chan struct{}, prefilterConcurrency)
	var wg sync.WaitGroup
	for a := range uniq {
		wg.Add(1)
		sem <- struct{}{}
		go func(addr string) {
			defer wg.Done()
			defer func() { <-sem }()
			ok := dialAlive(addr)
			mu.Lock()
			aliveOf[addr] = ok
			mu.Unlock()
		}(a)
	}
	wg.Wait()

	alive := make([]Node, 0, len(nodes))
	dead := make([]Node, 0, len(nodes))
	for i, n := range nodes {
		if addrs[i] != "" && aliveOf[addrs[i]] {
			alive = append(alive, n)
			continue
		}
		dead = append(dead, n)
	}
	return alive, dead
}
