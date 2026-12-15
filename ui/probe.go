package main

// 测速引擎 v5（整份重写）。
//
// 链路：preScreenNames（screen.go，只筛 TCP 类）→ 分层实测 → statOf 排名。
//
// 一条线的一测分三步，任何一步失败立刻判死、不再往下浪费预算：
//   1. 快判：统一标尺 400ms 下载，拿不到数据就是死线（省掉三站探测）；
//   2. 覆盖：四站并发域名级轻探测（800ms），只判通不通；
//   3. 吞吐：标准窗口再测一次，写进所有可达站。
//
// 分层窗口：池候选 600ms、池外候选 500ms、全量 900ms。
// 探测预算：线级并发 4，批量期间不逐条回切出口，批末统一恢复。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// probeLineConc 线级并发。可达判定改成内核独立建连后，单节点四站是
	// 串行的，线级并发 2 已能在 6 次/秒的探测上限内跑满。
	probeLineConc = 2
	// bwSiteWindow 全量标准窗口。
	bwSiteWindow = 900
	// bwPoolWindow 池候选窗口。
	bwPoolWindow = 600
	// bwOutsideWindow 池外候选窗口。500ms 短到测不完一次 TLS 首字节
	// （实测 30 条池外候选三站全失败，池因此永远补不满），抬到 800ms。
	bwOutsideWindow = 800
	// reachWindowMs 站点轻探测首字节窗口。
	//
	// 实测本机（中国移动出口）经境外节点访问四站，首字节普遍 1.3~2.0s，
	// 1200ms 会把整批好线一起判死（n0772 用 1.2s 超时四站全 000，2.5s
	// 超时四站全通）。这个窗口必须大于真实首字节分布，否则测出来的是
	// "我们的耐心"而不是"线的能力"。
	reachWindowMs = 2500
	// bwHeadGraceMs 首字节宽限：慢线连上不算失败，只把首字节之后的
	// 时长计入采样窗口，避免"延迟 1 秒、带宽正常"的线被窗口判 0。
	bwHeadGraceMs = 4000
	// bwSecReal 采样真实走满的时长下限：到它就说明窗口跑够了，字节少也
	// 只是线慢，不是"没量出来"。
	bwSecReal = 0.5
	// bwMinBytes 又短又少的采样视为无效（只回几个字节就断），防止假活。
	bwMinBytes int64 = 12 << 10
	// bwMinBps 能充覆盖的最低速率（6KB/s），再慢的算"可达但拉不动"。
	bwMinBps int64 = 6 << 10
	// bwSampleMinSec 采样时长下限，防止极快读完把速率算爆。
	bwSampleMinSec = 0.05
	// bwFetchBytes 单次最多读这么多字节（保险丝，不是速率上限）。
	// 窗口 500ms 时 12MB 对应 24MB/s，够拉出高速线的层次；再大的线也只是
	// 记到 12MB/实际耗时，不会无限吃流量。
	bwFetchBytes int64 = 12 << 20
)

var (
	// bwMu 串行化"切 PROBE 组 → 探测"整段。PROBE 只有一个当前值，
	// 切组必须互斥；探测本身不碰主出口，无需回切。
	bwMu sync.Mutex
)

// bwScales 吞吐标尺链，逐个降级直到取到数据。
//
// 标尺必须是"客户端按窗口时间自行断开也能源源不断供数据"的源。旧清单用的
// 是几百 KB 的配置文件（list.yml 424683 字节），秒下完就 EOF，测出来的只是
// "文件大小 ÷ 最短钳制时长"——所有快线都被钳成同一个假值 8493660，吞吐维度
// 因此完全没有区分度。换成可指定字节的下行端点，读多少由窗口时间决定。
var bwScales = []string{
	"https://speed.cloudflare.com/__down?bytes=104857600",
	"https://speed.cloudflare.com/__down?bytes=26214400",
	"https://cachefly.cachefly.net/10mb.test",
}

// proxyFunc 探测专用 mixed 口：整口绑在 PROBE 组上，与主出口隔离。
func proxyFunc() func(*http.Request) (*url.URL, error) {
	u, err := url.Parse(probeProxyAddr)
	if err != nil {
		return nil
	}
	return http.ProxyURL(u)
}

// bwFetchURL 在 target 上采一段固定窗口的下载速率（B/s），失败返回 0。
//
// 采样窗口只从首字节到达时起算，首字节另给 bwHeadGraceMs 宽限；这样
// 首字节 1-2 秒的线路仍能量出真实带宽，不会被窗口直接判成 0。
func bwFetchURL(target string, windowMs int) int64 {
	if windowMs <= 0 {
		windowMs = bwSiteWindow
	}
	if target == "" {
		return 0
	}
	client := &http.Client{
		Timeout: time.Duration(windowMs+bwHeadGraceMs) * time.Millisecond,
		Transport: &http.Transport{
			Proxy:               proxyFunc(),
			MaxIdleConns:        1,
			IdleConnTimeout:     time.Second,
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 3 * time.Second,
		},
	}
	req, err := http.NewRequest("GET", target, nil)
	if err != nil {
		return 0
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 304 {
		return 0
	}
	var nread int64
	var firstAt time.Time
	buf := make([]byte, 32<<10)
	for {
		k, err := resp.Body.Read(buf)
		if k > 0 && firstAt.IsZero() {
			firstAt = time.Now()
		}
		nread += int64(k)
		if err != nil || nread >= bwFetchBytes {
			break
		}
		if !firstAt.IsZero() && time.Since(firstAt) >= time.Duration(windowMs)*time.Millisecond {
			break
		}
	}
	if firstAt.IsZero() {
		return 0
	}
	el := time.Since(firstAt).Seconds()
	// 窗口远未走满就结束：要么整份标尺被秒下完（拿"文件大小除以极短时长"
	// 冒充高速公路——旧 list.yml 424683 字节 ÷ 0.05s 恒等 8493660 即此类），
	// 要么链路半路断流。两种都量不出真实带宽，一律判"量不出"。
	// 只按"窗口是否走满"判，不看绝对字节数：否则 900ms 窗口下任何低于
	// 6MB 的正常线（≤6.7MB/s）都会被误判成测不出，池子会塌成几条。
	if el < float64(windowMs)/1000*0.5 {
		return 0
	}
	// 又短又少的采样视为无效（只回几个字节就断），防止假活。
	if el < bwSecReal && nread < bwMinBytes {
		return 0
	}
	if el < bwSampleMinSec {
		el = bwSampleMinSec
	}
	bps := int64(float64(nread) / el)
	// 慢到拉不动大流量就不要冒充可用：仍然记"可达、无吞吐"。
	if bps < bwMinBps {
		return 0
	}
	return bps
}

// nodeDelay 走 mihomo 的节点独立建连校验：直接让内核为该节点单独 dial
// 目标域名，不经过任何 selector。
//
// 这取代了旧做法（切 PROBE 组再走 7893 探测）。旧做法里"切组"与"探测"
// 之间有时间差，探测请求会串到上一条线，于是好线被整批记成全站不可达
// ——n0005 手动三站可通、n0772 四站全通，模块却都记成 X。
func nodeDelay(n, target string, timeoutMs int) bool {
	if n == "" || target == "" {
		return false
	}
	p := "/proxies/" + url.PathEscape(n) + "/delay?timeout=" + strconv.Itoa(timeoutMs) +
		"&url=" + url.QueryEscape(target)
	b, err := ctrl("GET", p, nil)
	if err != nil || len(b) == 0 {
		return false
	}
	var d struct {
		Delay int `json:"delay"`
	}
	if json.Unmarshal(b, &d) != nil {
		return false
	}
	return d.Delay > 0
}

// waitProbe 确认 PROBE 组已切到目标节点，最多等 300ms。
//
// 吞吐只能经 selector 走，这一步必须确认，否则量出来的是上一条线的速度。
func waitProbe(n string) bool {
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		if groupNow(probeGroup) == n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sampleSites 一条线的完整一测：先逐站判可达，再取一次吞吐。
//
//  1. 四站逐个用节点独立建连判可达（不经 selector，天然不串线）；
//  2. 全不可达才判死，可达站一律记"可达"；
//  3. 有站可达才切 PROBE 量一次吞吐，量到就给所有可达站写吞吐，
//     量不到就保持"可达、本轮无吞吐"。
func sampleSites(n string, sites []int, windowMs int) int64 {
	if n == "" || len(sites) == 0 {
		return 0
	}
	reach := make([]bool, siteN)
	for _, s := range sites {
		if s < 0 || s >= siteN {
			continue
		}
		reach[s] = nodeDelay(n, urlForSite(s), reachWindowMs)
	}

	alive := false
	for _, s := range sites {
		if s >= 0 && s < siteN && reach[s] {
			alive = true
			break
		}
	}
	if !alive {
		for _, s := range sites {
			speedDropSite(n, s)
		}
		return 0
	}

	// 第二步：吞吐只需要测一次，这是唯一需要切组的地方。
	bps := int64(0)
	bwMu.Lock()
	if err := setGroupNow(probeGroup, n); err == nil && waitProbe(n) {
		for _, sc := range bwScales {
			if bps = bwFetchURL(sc, windowMs); bps > 0 {
				break
			}
		}
	}
	bwMu.Unlock()

	if bps <= 0 {
		// 站点确实连得上，只是本轮量不出吞吐：如实记"可达、无吞吐"。
		for _, s := range sites {
			if s >= 0 && s < siteN && reach[s] {
				speedSetReach(n, s, 1)
			} else {
				speedDropSite(n, s)
			}
		}
		return 0
	}

	for _, s := range sites {
		if s >= 0 && s < siteN && reach[s] {
			speedSetSite(n, s, bps)
		} else {
			speedDropSite(n, s)
		}
	}
	return bps
}

// measureNode 标准窗口完整一测。
func measureNode(n string) (int, int64, int) { return measureNodeW(n, bwSiteWindow) }

// measureNodeW 指定窗口一测，返回覆盖站数与最快站吞吐。
func measureNodeW(n string, windowMs int) (int, int64, int) {
	if n == "" || !isNodeName(n) {
		return 0, 0, 0
	}
	// 只测开启的站：关掉的站排序根本不用（statSites 只统计开启站），
	// 白测一遍既费流量又拖慢整轮；全关时退回三站口径，理由同 assignPools。
	stations := poolStations
	if on := siteOnMap(); len(on) > 0 {
		stations = make([]int, 0, len(poolStations))
		for _, s := range poolStations {
			if on[siteKey[s]] {
				stations = append(stations, s)
			}
		}
		if len(stations) == 0 {
			stations = poolStations
		}
	}
	sampleSites(n, stations, windowMs)
	st := statOf(speedSnapshot(), n)
	return st.Cover, st.Top, 0
}

// measureMany 批量测，返回实际测了条数。
//
// PROBE 组只有一个当前值，真正串行的是 sampleSites 里的 bwMu；这里的
// sem 只用来限制同时进入的 goroutine 数量，避免一次性起几百个协程。
func measureMany(nodes []string, windowMs int, step func(done, total int)) int {
	var mu2 sync.Mutex
	var wg sync.WaitGroup
	done, total := 0, 0
	sem := make(chan struct{}, probeLineConc)
	for _, n := range nodes {
		if n == "" || !isNodeName(n) {
			continue
		}
		total++
		wg.Add(1)
		sem <- struct{}{}
		go func(n string) {
			defer wg.Done()
			defer func() { <-sem }()
			reach, top, _ := measureNodeW(n, windowMs)
			// 在测量点记日志，池内测速、补位测速、全量测速都能看见单条结果。
			mxStep(n, reach, top)
			mu2.Lock()
			done++
			d := done
			mu2.Unlock()
			if step != nil {
				step(d, total)
			}
		}(n)
	}
	wg.Wait()
	return total
}

// preScreenNames 按 config 里的真实 server/port/type 做 TCP 预筛。
// 配置里查不到名字的节点不做判断、原样保留（避免误杀）。
func preScreenNames(names []string) ([]string, int) {
	if len(names) == 0 {
		return names, 0
	}
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return names, 0
	}
	ps, err := parseProxies(b)
	if err != nil || len(ps) == 0 {
		return names, 0
	}
	byName := make(map[string]map[string]interface{}, len(ps))
	for _, p := range ps {
		if nm, ok := p["name"].(string); ok {
			byName[nm] = p
		}
	}
	bucket := make([]map[string]interface{}, 0, len(names))
	keep := make([]string, 0, len(names))
	for _, n := range names {
		p, ok := byName[n]
		if !ok {
			keep = append(keep, n)
			continue
		}
		bucket = append(bucket, p)
	}
	kept, dropped := preScreen(bucket)
	for _, p := range kept {
		if nm, ok := p["name"].(string); ok {
			keep = append(keep, nm)
		}
	}
	return keep, dropped
}

// probeAll 全量测速：先过 TCP 预筛，明显死掉的线不进实测，这一刀通常能砍掉九成名单。
func probeAll(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	pass, dropped := preScreenNames(names)
	if dropped > 0 {
		logf("probe pre-screen: total=%d pass=%d dropped=%d", len(names), len(pass), dropped)
	}
	mxNote("TCP 预筛：%d 条有应答，%d 条丢弃", len(pass), dropped)
	return probeAllPrescreened(pass)
}

// probeAllPrescreened 对已预筛的名单做实测量。单拆出来是因为 applyMatrix 也要拿
// 预筛丢条数：再调一次 probeAll 会把同一批 TCP 握手连做两遍。
func probeAllPrescreened(pass []string) []string {
	if len(pass) == 0 {
		return nil
	}
	before := len(pass)
	pass = gateAlive(pass)
	mxNote("活线门：%d/%d 条可建连", len(pass), before)
	if len(pass) == 0 {
		return nil
	}
	// 门过完换成实测阶段：进度重新从 0 起，分母是真正要采吞吐的条数。
	mxBegin(len(pass), "test")
	var mu2 sync.Mutex
	passedNames := make([]string, 0, len(pass))
	var wg sync.WaitGroup
	lineSem := make(chan struct{}, probeLineConc+1)
	for _, n := range pass {
		if n == "" || !isNodeName(n) {
			continue
		}
		wg.Add(1)
		lineSem <- struct{}{}
		go func(n string) {
			defer wg.Done()
			defer func() { <-lineSem }()
			reach, top, _ := measureNode(n)
			// 每条都写一行：页面"最近动态"就是靠这个让人看见测到哪、哪条不行。
			mxStep(n, reach, top)
			if reach > 0 {
				mu2.Lock()
				passedNames = append(passedNames, n)
				mu2.Unlock()
			}
		}(n)
	}
	wg.Wait()
	mxNote("实测完成：%d 条有站可达", len(passedNames))
	return passedNames
}

// matrixSane 判断本轮全量结果能不能落盘：可达条数过少，或旧池首选全部失联，
// 都说明更可能是外部网络整段异常（断 WiFi / 大面积抖动），而不是节点真全死。
// 旧池本来为空时没有可比对象，只保留"可达条数"这一条判据。
func matrixSane(snap speedSnap, names []string) bool {
	pass := 0
	for _, n := range names {
		if statOf(snap, n).Reach > 0 {
			pass++
		}
	}
	if pass < fullMinPass {
		return false
	}
	old := loadPools()
	first := poolFirst(&old)
	if len(first) == 0 {
		return true
	}
	for _, n := range first {
		if statOf(snap, n).Reach > 0 {
			return true
		}
	}
	return false
}

// applyPoolsFromDisk 开机直接用磁盘池重建组，不跑任何探测。
func applyPoolsFromDisk() int {
	if fullBusyNow() {
		return 0 // 每日全量在跑：池子正在被重排，不能拿旧快照再覆盖一次
	}
	poolOpMu.Lock()
	defer poolOpMu.Unlock()
	speedLoad()
	p := loadPools()
	// 先按磁盘原样恢复 UDP 组，再用当前配置校验成员：
	// assignPoolsBoot 的 updateUDP=false 是“保留”语义，sanitize 是“剔除已不存在节点”。
	// 旧顺序把 sanitize 放在保留之前，配置/能力表尚未就绪时会把 UDP 组先洗成 null，
	// 后面的保留逻辑就没有东西可保——热重启后 udp_total=0 的现场就是这样来的。
	if assignPoolsBoot(&p, listNodes(), speedSnapshot()) {
		savePools(p)
	}
	if p.sanitize(validNodes()) {
		savePools(p)
	}
	mu.Lock()
	err := setGroupProxies(p)
	mu.Unlock()
	if err != nil {
		logf("boot restore pools failed: %v", err)
		return 0
	}
	if n := len(poolUnion(p)); n > 0 {
		logf("boot restore pools ok %s", poolSummary(p))
		return n
	}
	logf("boot restore pools empty: 出口组回落 DIRECT，等测速筛活线")
	return 0
}

// applyMatrix 手动全量测速：重排 → 落盘 → 下发，不受追快开关限制。
func applyMatrix() (map[string]int, error) { return applyMatrixGuarded(false) }

var (
	errMatrixUnsound = fmt.Errorf("本轮结果不可信，已丢弃")
	errMatrixBusy    = fmt.Errorf("已有测速在跑")
)

// matrixBusy 全量测速总闸门：手动全量、每日静默、重拉并全量三者互斥。
// 旧字段 mxRunning 只被读、从未被写，永远 false，等于没有闸门，已删除。
var matrixBusy atomic.Bool

// mxActive 是否有测速在跑：闸门已占，或进度条已开始计时。
func mxActive() bool {
	return matrixBusy.Load() || atomic.LoadInt32(&mxProgress.run) == 1
}

// applyMatrixGuarded 先抢占闸门，避免两轮全量并发对着同一个池子重排。
// auto=true 表示无人值守的每日静默全量，重排后要过追快收敛；
// auto=false 是用户手动触发，按最新结果立即下发。
func applyMatrixGuarded(auto bool) (map[string]int, error) {
	if !matrixBusy.CompareAndSwap(false, true) {
		return nil, errMatrixBusy
	}
	defer matrixBusy.Store(false)
	return applyMatrixCore(auto)
}

// applyMatrixCore 全量测速本体。调用方必须先拿到 matrixBusy。
func applyMatrixCore(auto bool) (map[string]int, error) {
	names := listNodes()
	if len(names) == 0 {
		return nil, fmt.Errorf("没有节点")
	}
	defer mxEnd()
	mxNote("全量测速开始：%d 条", len(names))
	pass, dropped := preScreenNames(names)
	mxNote("TCP 预筛：%d 条有应答，%d 条丢弃", len(pass), dropped)
	// 进度总数用预筛后的实际待测条数：拿 828 当分母时，前两分钟一直显示
	// "0/828"，数字没意义还让人以为卡住了。
	mxBegin(len(pass), "gate")
	probeAllPrescreened(pass)

	snap := speedSnapshot()
	if !matrixSane(snap, names) {
		mxNote("结果异常：本轮结论丢弃，池表与排序保持原状")
		return nil, errMatrixUnsound
	}
	speedSaveSnap(snap)

	poolOpMu.Lock()
	p := loadPools()
	p.sanitize(validNodes())
	cand := p
	assignPools(&cand, names, snap)
	out, changed := cand, true
	if auto {
		// 每日静默全量属于自动路径：追快关着时不因为一轮测速就把在用的线换掉。
		out, changed = settlePools(p, cand, fastMode(), &autoSettle)
	} else {
		autoSettle.clear()
	}
	if changed {
		savePools(out)
	}
	poolOpMu.Unlock()

	if !changed {
		mxNote("追快关闭：当前首选仍有效，本轮测速只更新样本，不换线")
	} else {
		mu.Lock()
		err := setGroupProxies(out)
		mu.Unlock()
		if err != nil {
			mxNote("下发出口组失败：%v", err)
			return nil, err
		}
		mxNote("池表重排完成：%d 条入池，首段 %d 条", len(out.Rank), len(poolFirst(&out)))
	}
	return map[string]int{
		"total":       len(out.Rank),
		"first":       len(poolFirst(&out)),
		"probable":    len(pass),
		"screen_drop": dropped,
	}, nil
}

// ---------------- L1 可用性门 ----------------
//
// 预筛只能证明"端口有应答"，证明不了"这条线的协议能跑通"。304 条全走
// 四站吞吐是 10 分钟起步——本层用 mihomo 自带的 delay 接口做一次独立建连
// 校验：不切全局出口组、可并发、失败即淘汰，只把真正能用的线送进吞吐阶段。
//
// 约束：并发 6、每条完成后间隔 1 秒（上限 6/s），超时 2 秒。

const (
	gateConc = 6
	gateGap  = 300 * time.Millisecond
	// gateMs 活线门的单节点建连超时，须与 reachWindowMs 同量级：门比
	// 站点探测还严，就会出现"门里已判死、后面根本没机会测"的空转。
	gateMs = 3000
)

// apiAlive 活线门：只验"这个节点能不能真的连出去"。
func apiAlive(n string, timeoutMs int) bool {
	return nodeDelay(n, "http://www.gstatic.com/generate_204", timeoutMs)
}

// gateAlive 并发门：只留能真正建连跑通的线。
func gateAlive(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	res := make([]bool, len(names))
	sem := make(chan struct{}, gateConc)
	var wg sync.WaitGroup
	for i, n := range names {
		if !isNodeName(n) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, n string) {
			defer wg.Done()
			defer func() { <-sem }()
			res[i] = apiAlive(n, gateMs)
			// 这一阶段 6 并发、每条 3 秒，280 条要跑两三分钟。不写进度的话
			// 页面上就是"0/280"一直不动，等于没有反馈。
			mxGateStep(n, res[i])
			time.Sleep(gateGap)
		}(i, n)
	}
	wg.Wait()
	out := make([]string, 0, len(names))
	for i, n := range names {
		if res[i] {
			out = append(out, n)
		}
	}
	logf("probe gate: in=%d alive=%d", len(names), len(out))
	return out
}

// ---------------- 过期自动补测 ----------------
//
// 结论有 15 分钟保鲜期（speedTTL）。过了这一刻，"能不能用"就从有答案变成没答案：
// 订阅卡、池表会一起归零，用户看到的是"昨天还好好的，今天全灭"，其实只是没人再测。
// 全量 1900+ 条反复测会触发上游风控（限速约束），所以只补两类：池内正在用的、
// 以及"最后一次结论是通的"。两者合计不超过 staleCap 条，测完立刻重排下发。

const (
	// staleIdle 补测间隔下限。取得比 speedTTL 短，让新结论在旧结论失效前接上，
	// 不留"全灭"空窗；又不至于每条 10 秒的健康检查都去测一轮。
	staleIdle = 12 * time.Minute
	// staleCap 单轮补测上限。只救已知活的，不铺全量。
	staleCap = 24
)

var (
	staleMu   sync.Mutex
	staleLast time.Time
	staleBusy bool
)

// staleCandidates 挑本轮该复测的节点：池内在用的优先，其次最后一次能通的。
func staleCandidates(snap speedSnap) []string {
	pick := make([]string, 0, staleCap)
	seen := map[string]bool{}
	add := func(n string) {
		if n == "" || !isNodeName(n) || seen[n] || len(pick) >= staleCap {
			return
		}
		seen[n] = true
		pick = append(pick, n)
	}
	for _, n := range poolUnion(loadPools()) {
		add(n)
	}
	for n := range snap {
		if statSitesKnown(snap, n, nil).Reach <= 0 {
			continue
		}
		add(n)
	}
	return pick
}

// speedPersistStale 补测结果落盘。三轮测速里只有这条路径以前漏了写盘：
// 内存里换了新结论、磁盘上还是旧样本，重启就全丢，池表会回落十几小时前的
// 记录。整轮候选都不可达按上游抖动处理——不写盘、不重排，池表保持原状，
// 否则一次断网就把整池结论改写成全灭。
func speedPersistStale(cand []string) bool {
	snap := speedSnapshot()
	ok := 0
	for _, n := range cand {
		if statOf(snap, n).Reach > 0 {
			ok++
		}
	}
	if ok == 0 {
		logf("stale refresh: 本轮 %d 条全灭，结论丢弃", len(cand))
		return false
	}
	speedSaveSnap(snap)
	logf("stale refresh: 落盘 %d 条样本，%d 条可达", len(cand), ok)
	return true
}

// maybeRefreshStale 由健康循环每 10 秒调用；只在新鲜结论撑不住时动手。
func maybeRefreshStale() {
	if disabledNow() {
		return
	}
	// 关闭态与"池内补测"开关同等处理：不铺全量、只补已知活的这条
	// 也会打真实流量，用户关掉就必须一次都不跑，不能只在日志里安静。
	if !flowItem("stale") {
		return
	}
	if fullBusyNow() {
		return // 每日全量在跑：增量补测会和全量抢同一个池子与配速
	}
	snap := speedSnapshot()
	live := 0
	for n := range snap {
		if statOf(snap, n).Reach > 0 {
			live++
		}
	}
	// 新鲜结论够撑首选段就别测：公共源越测越容易被上游拉黑。
	if live >= firstCap {
		return
	}
	staleMu.Lock()
	if staleBusy || time.Since(staleLast) < staleIdle {
		staleMu.Unlock()
		return
	}
	staleBusy = true
	staleLast = time.Now()
	staleMu.Unlock()

	cand := staleCandidates(snap)
	if len(cand) == 0 {
		staleMu.Lock()
		staleBusy = false
		staleMu.Unlock()
		return
	}
	logf("stale refresh: live=%d, re-probe %d known lines", live, len(cand))
	go func() {
		defer func() {
			staleMu.Lock()
			staleBusy = false
			staleMu.Unlock()
		}()
		measureMany(cand, bwSiteWindow, nil)
		if !speedPersistStale(cand) {
			return
		}
		if reloadPoolsAuto() {
			logf("stale refresh: pools reloaded")
		}
	}()
}
