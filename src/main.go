package main

// aespeed —— 只做一件事：把节点挨个测一遍，按可行性与吞吐排名，导出成文件。
//
// 不接管系统流量：内核只起一个 mixed 探测口(7893)绑在 PROBE 组上，
// 不建 tun、不写 iptables、不改 DNS、不设常驻看护。
// 排名口径与 autoegress v5.2.3 的 rankLess 一致；差别是不再分"池内 5 / 池外 10"。
//
// 两种用法：带 -in 直接跑一轮；不带 -in 起本地界面，在页面里填来源、看实时进度。

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

func main() {
	defOut, defWork := "out", "run"
	if runtime.GOOS == "android" {
		defOut, defWork = "/sdcard/Download/aespeed", "/data/adb/aespeed"
	}
	var (
		in        = flag.String("in", "", "节点来源：订阅 URL 或本地 yaml/txt；多个用逗号分隔；留空则用已保存的订阅")
		out       = flag.String("out", defOut, "导出目录")
		coreExe   = flag.String("core", "", "mihomo 内核路径（默认在自身同目录或其上一级找）")
		timeout   = flag.Duration("timeout", 30*time.Second, "拉取订阅的超时")
		workDir   = flag.String("work", defWork, "内核运行目录（放 core.yaml 与 core.log）")
		dataDir   = flag.String("data", "", "订阅清单与缓存目录（默认取 -work 的上一级）")
		subCmd    = flag.String("sub", "", "订阅操作：list | add:<地址> | del:<序号> | pull")
		progress  = flag.String("progress", "text", "进度输出格式：text 或 json（给原生界面解析）")
		parseOnly = flag.Bool("parse-only", false, "只拉取并解析订阅，不起内核、不测速")
		dumpFile  = flag.String("dump", "", "把解析到的节点写成 yaml 文件后退出（用于比对）")
		selftest  = flag.Bool("selftest", false, "只跑排序自检，不联网、不起内核")
	)
	flag.Parse()

	subBase = *dataDir
	if subBase == "" {
		subBase = filepath.Dir(*workDir)
	}

	if *selftest {
		runSelftest()
		return
	}

	// 订阅操作：增删列拉，全都不测速。
	if *subCmd != "" {
		runSubCmd(*subCmd, *timeout, *out, *progress == "json")
		return
	}

	exe := *coreExe
	if exe == "" {
		self, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "取自身路径失败:", err)
			os.Exit(2)
		}
		exe = findCore(filepath.Dir(self))
	}

	if *parseOnly {
		var nodes []Node
		var err error
		if *in == "" {
			nodes, _, err = loadSubsNodes(*timeout)
		} else {
			nodes, err = loadAll(*in, *timeout)
		}
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "parsed", "count": len(nodes)})
		return
	}

	if *dumpFile != "" {
		var nodes []Node
		var err error
		if *in == "" {
			nodes, _, err = loadSubsNodes(*timeout)
		} else {
			nodes, err = loadAll(*in, *timeout)
		}
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		if err := writeNodesYaml(*dumpFile, nodes); err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "dumped", "count": len(nodes), "path": *dumpFile})
		return
	}

	job := runOpts{In: *in, Out: *out, CoreExe: exe, WorkDir: *workDir, Timeout: *timeout}
	if job.In == "" {
		// 没有显式来源就用已保存的订阅：拉一次，再测。
		nodes, res, err := loadSubsNodes(*timeout)
		if err != nil {
			step("订阅", err.Error())
			os.Exit(2)
		}
		okCnt := 0
		for _, r := range res {
			if r.err == "" {
				okCnt++
			}
		}
		step("订阅", fmt.Sprintf("%d 条可用 / 共 %d 条，节点 %d 个", okCnt, len(res), len(nodes)))
		job.In = writeTempNodes(nodes)
	}

	step("读节点", *in)
	asJSON := *progress == "json"
	var emitMu sync.Mutex
	onFilter := func(total, alive int) {
		if !asJSON {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		emitJSON(map[string]interface{}{"t": "filter", "total": total, "alive": alive})
	}
	res, err := runTest(job, onFilter, func(done, total int, name string, st nodeStat) {
		emitMu.Lock()
		defer emitMu.Unlock()
		if asJSON {
			emitJSON(map[string]interface{}{
				"t": "node", "no": done, "total": total, "name": name,
				"reach": st.Reach, "cover": st.Cover, "kbps": st.Mean / 1024,
			})
			return
		}
		step(fmt.Sprintf("[%d/%d] %s", done, total, name),
			fmt.Sprintf("可达%d站 吞吐%d站 %d KB/s", st.Reach, st.Cover, st.Mean/1024))
	})
	if err != nil {
		if asJSON {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
		}
		step("失败", err.Error())
		os.Exit(2)
	}
	pass, fail, paths := res.Pass, res.Fail, res.Paths
	fmt.Printf("\n合格 %d 条 / 不合格 %d 条\n", len(pass), len(fail))
	top := len(pass)
	if top > 20 {
		top = 20
	}
	for i := 0; i < top; i++ {
		it := pass[i]
		fmt.Printf("%2d. %-24s 可达%d站  %d KB/s\n", i+1, it.Name, it.Stat.Reach, it.Stat.Mean/1024)
	}
	for _, p := range paths {
		fmt.Println("已写出:", p)
	}
	if asJSON {
		list := func(items []rankItem) []map[string]interface{} {
			out := make([]map[string]interface{}, 0, len(items))
			for _, it := range items {
				sites := make([]bool, siteN)
				for j := 0; j < siteN; j++ {
					sites[j] = it.Sites[j]
				}
				out = append(out, map[string]interface{}{
					"name": it.Name, "reach": it.Stat.Reach,
					"cover": it.Stat.Cover, "kbps": it.Stat.Mean / 1024, "uri": it.URI,
					"sites": sites,
				})
			}
			return out
		}
		emitJSON(map[string]interface{}{
			"t": "done", "pass": list(pass), "fail": list(fail), "paths": paths,
		})
	}
}

// emitJSON 一行一条 JSON，界面按行读、按行更新。
func emitJSON(v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Println(string(b))
}

// runSubCmd 订阅操作：list / add:<地址> / del:<序号> / pull。
// 任何一种都不起内核、不测速。
func runSubCmd(cmd string, timeout time.Duration, outDir string, asJSON bool) {
	switch {
	case cmd == "list":
		store, err := loadSubs()
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		items := make([]map[string]interface{}, 0, len(store.Subs))
		for i, s := range store.Subs {
			items = append(items, map[string]interface{}{
				"no": i + 1, "url": s.URL, "kind": s.Kind, "name": s.Name,
			})
		}
		emitJSON(map[string]interface{}{"t": "subs", "items": items})
	case strings.HasPrefix(cmd, "add:"):
		s, err := addSub(strings.TrimPrefix(cmd, "add:"))
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "added", "url": s.URL, "kind": s.Kind})
	case strings.HasPrefix(cmd, "del:"):
		n, err := strconv.Atoi(strings.TrimPrefix(cmd, "del:"))
		if err != nil || n < 1 {
			emitJSON(map[string]interface{}{"t": "error", "msg": "序号不对"})
			os.Exit(2)
		}
		store, err := loadSubs()
		if err != nil || n > len(store.Subs) {
			emitJSON(map[string]interface{}{"t": "error", "msg": "没有这一条"})
			os.Exit(2)
		}
		store.Subs = append(store.Subs[:n-1], store.Subs[n:]...)
		if err := saveSubs(store); err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "deleted", "no": n})
	case cmd == "reset":
		// 恢复随包内置的 15 条订阅，覆盖当前清单。
		store := SubStore{Subs: defaultSubs()}
		if err := saveSubs(store); err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "reset", "count": len(store.Subs)})
	case cmd == "clear":
		store, err := loadSubs()
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		store.Subs = nil
		if err := saveSubs(store); err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "cleared"})
	case cmd == "export":
		p, err := exportSubs(outDir)
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "subexport", "path": p})
	case strings.HasPrefix(cmd, "import:"):
		n, err := importSubs(strings.TrimPrefix(cmd, "import:"))
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		emitJSON(map[string]interface{}{"t": "subimport", "added": n})
	case cmd == "pull":
		// 只拉取、只数节点，不测速。
		nodes, res, err := loadSubsNodes(timeout)
		if err != nil {
			emitJSON(map[string]interface{}{"t": "error", "msg": err.Error()})
			os.Exit(2)
		}
		detail := make([]map[string]interface{}, 0, len(res))
		for _, r := range res {
			d := map[string]interface{}{"no": r.idx + 1, "count": len(r.nodes)}
			if r.err != "" {
				d["error"] = r.err
			}
			detail = append(detail, d)
		}
		emitJSON(map[string]interface{}{"t": "pulled", "total": len(nodes), "detail": detail})
	default:
		emitJSON(map[string]interface{}{"t": "error", "msg": "未知订阅操作"})
		os.Exit(2)
	}
}

// writeTempNodes 把节点表落成临时 yaml，交给 runTest 按文件读。
// 为什么不直接传内存：runTest 只有一个来源入口，保持一条路径、不留第二套。
func writeNodesYaml(path string, nodes []Node) error {
	doc := map[string]interface{}{"proxies": func() []map[string]interface{} {
		out := make([]map[string]interface{}, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.Def)
		}
		return out
	}()}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

func writeTempNodes(nodes []Node) string {
	p := filepath.Join(subBase, "nodes-current.yaml")
	if err := writeNodesYaml(p, nodes); err != nil {
		return ""
	}
	return p
}

// step 每一步都打一行，过程可见。
func step(what, detail string) {
	fmt.Printf("[%s] %s  %s\n", time.Now().Format("15:04:05"), what, detail)
}

// findCore 找内核：先看自身同目录，再看自身上一级的 bin/。
// 两处都没有就原样返回第一候选，交给 startCore 报"找不到内核"。
func findCore(selfDir string) string {
	cands := []string{
		filepath.Join(selfDir, "mihomo"),
		filepath.Join(filepath.Dir(selfDir), "bin", "mihomo"),
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return cands[0]
}

// runSelftest 用合成样本验排序口径：平均吞吐优先、其次可达、再其次覆盖、最后名字。
func runSelftest() {
	samples := map[string][siteN]siteSample{
		"A-三站全通快": {{OK: true, Bps: 3 << 20}, {OK: true, Bps: 3 << 20}, {OK: true, Bps: 3 << 20}},
		"B-三站通中速": {{OK: true, Bps: 1 << 20}, {OK: true, Bps: 1 << 20}, {OK: true, Bps: 1 << 20}},
		"C-两站通慢速": {{OK: true, Bps: 256 << 10}, {OK: true, Bps: 256 << 10}, {}},
		"D-两站通无吞吐": {{OK: true}, {OK: true}, {}},
		"E-一站通":    {{OK: true, Bps: 5 << 20}, {}, {}},
	}
	pass, fail := rankAll(samples, nil)
	fmt.Println("合格:", len(pass), " 不合格:", len(fail))
	for i, it := range pass {
		fmt.Printf("%d. %-12s 可达%d 覆盖%d %d KB/s\n", i+1, it.Name, it.Stat.Reach, it.Stat.Cover, it.Stat.Mean/1024)
	}
	for _, it := range fail {
		fmt.Printf("x. %-12s 可达%d 覆盖%d\n", it.Name, it.Stat.Reach, it.Stat.Cover)
	}
}
