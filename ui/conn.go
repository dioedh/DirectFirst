package main

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"time"
)

// 连接治理与 aeui 兜底都在这个文件。
//
// 两个问题都来自同一个事实：mihomo 的连接不会自己消失。
//   - 切换组只影响新连接，旧连接留在旧节点上；旧节点死了，它们既不报错也不出数据。
//   - 长时间运行后大量"空转"连接会堆在列表里，越堆越多。

const (
	// 切换时：挂在旧节点、累计传输小于这个值、已建立超过这个时间的连接，判定为空转
	staleIdleBytes = 64 * 1024
	staleIdleAge   = 8 * time.Second

	// 定期清扫：存活超过 2 小时且累计传输小于 128KB 的，判定为长期空转
	connMaxIdleAge = 2 * time.Hour
	connIdleBytes  = 128 * 1024
	// 总量上限：超过 300 条时从最老的空转连接开始关，降到 250
	connTotalLimit  = 300
	connTotalTarget = 250
)

type connItem struct {
	ID       string
	Host     string
	Rule     string
	Network  string
	Chains   []string
	Upload   int64
	Download int64
	Start    time.Time
}

// listConns 拉一次连接列表。失败返回 nil，调用方按"没有连接"处理。
func listConns() []connItem {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		return nil
	}
	var doc struct {
		Connections []struct {
			ID       string `json:"id"`
			Metadata struct {
				Host      string `json:"host"`
				SniffHost string `json:"sniffHost"`
				Network   string `json:"network"`
			} `json:"metadata"`
			Rule     string   `json:"rule"`
			Chains   []string `json:"chains"`
			Upload   int64    `json:"upload"`
			Download int64    `json:"download"`
			Start    string   `json:"start"`
		} `json:"connections"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil
	}
	out := make([]connItem, 0, len(doc.Connections))
	for _, c := range doc.Connections {
		t, _ := time.Parse(time.RFC3339, c.Start)
		h := c.Metadata.Host
		if h == "" {
			h = c.Metadata.SniffHost
		}
		out = append(out, connItem{
			ID:       c.ID,
			Host:     h,
			Rule:     c.Rule,
			Network:  c.Metadata.Network,
			Chains:   c.Chains,
			Upload:   c.Upload,
			Download: c.Download,
			Start:    t,
		})
	}
	return out
}

func closeConn(id string) bool {
	_, err := ctrl("DELETE", "/connections/"+id, nil)
	return err == nil
}

// closeStaleOn 关闭绑定在指定节点上、且已经空转的连接。
// 切换只影响新连接，旧连接会一直挂在旧节点上；旧节点一死，这些连接既不发数据
// 也不报错，App 就卡在原地等 TCP 超时——这是"网通着但某个应用一直转圈"的直接来源。
// 切完主动关掉空转的，客户端会立刻重连到新节点。
//
// 只关空转的：传输量小且已建立 8 秒以上。8 秒足够放过正在握手的请求，
// 又不至于让死节点上的连接把 App 拖住几十秒。正在下载的连接不动，避免打断。
func closeStaleOn(node string) int {
	if node == "" {
		return 0
	}
	n := 0
	for _, c := range listConns() {
		if !hasStr(c.Chains, node) {
			continue
		}
		if c.Upload+c.Download > staleIdleBytes {
			continue
		}
		if !c.Start.IsZero() && time.Since(c.Start) < staleIdleAge {
			continue
		}
		if closeConn(c.ID) {
			n++
		}
	}
	if n > 0 {
		logf("switch: 清理旧节点 %s 空转连接 %d 条", node, n)
	}
	return n
}

// sweepConns 定期收一次长期空转的连接，并给连接总数兜上限。
// 不做这一步，跑一两天后连接列表会攒到几百条空转项，内存和遍历开销都涨。
func sweepConns() int {
	list := listConns()
	if len(list) == 0 {
		return 0
	}
	n := 0
	idle := make([]connItem, 0, len(list))
	for _, c := range list {
		free := c.Upload+c.Download < connIdleBytes
		if free && !c.Start.IsZero() && time.Since(c.Start) > connMaxIdleAge {
			if closeConn(c.ID) {
				n++
			}
			continue
		}
		if free {
			idle = append(idle, c)
		}
	}
	if len(list) > connTotalLimit && len(idle) > 0 {
		// 最老的空转优先关
		sort.SliceStable(idle, func(i, j int) bool { return idle[i].Start.Before(idle[j].Start) })
		excess := len(list) - connTotalTarget
		for _, c := range idle {
			if excess <= 0 {
				break
			}
			if closeConn(c.ID) {
				n++
				excess--
			}
		}
	}
	if n > 0 {
		logf("conn sweep: 关闭 %d 条空转连接（清理前共 %d）", n, len(list))
	}
	return n
}

// connSweeper 每 5 分钟清扫一次。
func connSweeper() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for range t.C {
		sweepConns()
	}
}

// writeFallback 给 guard 写一份"aeui 不在时可直接用"的兜底清单。
// aeui 被系统杀掉后没人做切换，而 guard 是纯 shell、解析不了 JSON，
// 就靠这份纯文本：每行 = 组名 当前节点 候选1 候选2 候选3 候选4。
// 候选按质量序（档位 → 现值 → 吞吐 → 延迟）取，与页面、选路同一套排序。
func writeFallback() {
	p := loadPools()
	var b strings.Builder
	b.WriteString(accGroup)
	b.WriteByte(' ')
	cur := groupNow(accGroup)
	if cur == "" {
		cur = "-"
	}
	b.WriteString(cur)
	n := 0
	// 池表自身已经是按同一口径排好的序（覆盖 → 吞吐 → 名字），
	// 这里直接沿用首选段的顺序，不再拿实时样本重排一次——
	// 二次排序正是当年"页面顺序与兜底顺序不一致"的来源。
	for _, nm := range poolFirstOf(p) {
		if n >= 4 {
			break
		}
		if nm == "" || nm == cur {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(nm)
		n++
	}
	b.WriteByte('\n')
	_ = os.MkdirAll(pth("run"), 0755)
	if err := writeFileAtomic(pth("run/ae_fallback.txt"), []byte(b.String()), 0644); err != nil {
		logf("fallback: 写兜底清单失败: %v", err)
	}
}

func hasStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
