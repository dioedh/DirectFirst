package main

// 一次完整测速：读节点 → 端口预筛 → 起内核 → 多口并行量 → 排名 → 导出。
// CLI 与界面共用这一条路径，界面只是把同一份进度同时画出来。

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// runOpts 一次测速的全部输入。
type runOpts struct {
	In      string
	Out     string
	CoreExe string
	WorkDir string
	Timeout time.Duration
}

// progressFn 每测完一条回调一次；界面用它刷新，CLI 用它打行。
// 多口并行时会从多个 goroutine 同时调用，回调方自己保证串行。
type progressFn func(done, total int, name string, st nodeStat)

// runResult 一轮测速的落盘结果与预筛口径。
type runResult struct {
	Pass  []rankItem
	Fail  []rankItem
	Paths []string
	Total int // 解析出来的节点总数
	Alive int // 过端口预筛、真正送去实测的条数
}

// loadAll 按逗号拆多个来源，逐个拉取后合并去重。
func loadAll(spec string, timeout time.Duration) ([]Node, error) {
	var out []Node
	for _, src := range strings.Split(spec, ",") {
		src = strings.TrimSpace(src)
		if src == "" {
			continue
		}
		part, err := loadNodes(src, timeout)
		if err != nil {
			return nil, fmt.Errorf("读节点失败(%s): %w", src, err)
		}
		out = append(out, part...)
	}
	return dedupeNodes(out), nil
}

// runTest 跑一轮，返回合格与不合格两段排名，并写出导出文件。
//
// 两级过滤：先用 TCP 端口预筛砍掉连不上的（省掉每条三站满超时），
// 再让 probeWorkers 个探测口并行测剩下的，最后统一按 rankLess 排名。
func runTest(o runOpts, onFilter func(total, alive int), pf progressFn) (runResult, error) {
	var res runResult

	nodes, err := loadAll(o.In, o.Timeout)
	if err != nil {
		return res, err
	}
	if len(nodes) == 0 {
		return res, fmt.Errorf("一条节点都没解析出来")
	}
	res.Total = len(nodes)

	alive, dead := prefilterNodes(nodes)
	res.Alive = len(alive)
	step("端口预筛", fmt.Sprintf("%d 条节点，端口通 %d 条，不通 %d 条", len(nodes), len(alive), len(dead)))
	if onFilter != nil {
		onFilter(len(nodes), len(alive))
	}

	samples := make(map[string][siteN]siteSample, len(alive))
	if len(alive) > 0 {
		core, err := startCore(o.CoreExe, o.WorkDir, alive)
		if err != nil {
			return res, fmt.Errorf("起内核失败: %w", err)
		}
		defer core.Stop()

		var (
			mu   sync.Mutex
			next int
			done int
			wg   sync.WaitGroup
		)
		workers := probeWorkers
		if workers > len(alive) {
			workers = len(alive)
		}
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				cl := probeClient(worker)
				for {
					mu.Lock()
					if next >= len(alive) {
						mu.Unlock()
						return
					}
					n := alive[next]
					next++
					mu.Unlock()

					var s [siteN]siteSample
					s = measureNode(worker, n.Name, cl)

					mu.Lock()
					samples[n.Name] = s
					done++
					d := done
					mu.Unlock()

					if pf != nil {
						pf(d, len(alive), n.Name, statSites(s))
					}
				}
			}(w)
		}
		wg.Wait()
	}

	uriOf := make(map[string]string, len(nodes))
	for _, n := range nodes {
		uriOf[n.Name] = n.URI
	}
	res.Pass, res.Fail = rankAll(samples, uriOf)
	stamp := time.Now().Format("2006-01-02 15:04:05")
	fstamp := time.Now().Format("20060102-1504")
	res.Paths, err = exportRank(o.Out, stamp, fstamp, res.Pass, res.Fail)
	return res, err
}
