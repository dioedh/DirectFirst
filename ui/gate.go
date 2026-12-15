package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 直连闸门：判断"直连到底通不通"，而不是"能不能连上"。
//
// 判据是"首个响应字节何时到达"：TCP → TLS → 发出 GET → 读到第一个字节。
// TCP 握上手不等于通。抖音故障就是这样：域名被解析到境外的字节 CDN，
// ping 14ms、TCP 成功，但 TLS 起来后服务端 8 秒不发数据。旧判据（连接是否
// 建立成功）把它当成"直连可用"，于是永远不转代理，用户看到的就是
// "只有抖音没网、一直转圈"。
//
// 只有这一条判据，不再有第二个学习进程：
//   - 以前还有 learnLoop 扫 run.log 学 "dial DIRECT error"，但它只认"连不上"，
//     对"连上了不传数据"完全无感，而且和探测进程同时写同一份失败集，互相覆盖。
//   - 现在失败集只由这里装载、维护、过期，规则文件也只由这里写。
//
// 只把域名级失败推给代理，不按 IP：一个域名可能解析出十几个 CDN IP，
// 逐个判定既慢又会误伤同段其他站；域名才是规则能精确作用的单位。
//
// 探测必须自己解析：mihomo 的 DIRECT 出站用的是它自己 DNS 给出的 IP，
// 所以这里用 core 的 DNS API 拿同一份结果再对那个 IP 直连，才是同一条路。
// 不能走系统 getaddrinfo：root 流量被 AE_OUT 的 uid 0 RETURN 放过，
// 拿到的会是路由器上游的结果，测的根本不是那条直连。

const (
	// directFBMax 首字节上限。国内 CDN 正常 50-300ms；2.5s 已经明显是"连上了不走数据"。
	directFBMax = 2500 * time.Millisecond
	// gateStuckAge 连接存活超过这个时长且零字节，判为"卡死现场"，优先探测并切断。
	// 必须等于 directFBMax 而不是更短：短于判据就会切断"探测判定为可用"的连接，
	// 同一条连接先被切断、再被判可用，用户只会更卡。
	gateStuckAge = directFBMax
	// gateActiveMax 每个补漏周期最多探测几个活跃域名，控制单轮耗时。
	// 卡死现场不受这个上限约束，每 tick 都会全量检查，所以这里是补漏的加速项。
	gateActiveMax = 6
	// gateTick 卡死现场的扫描节奏。
	// 这一轮只做一次本地 /connections 查询（实测 13ms），不发起任何真实探测；
	// 它决定的是"连接卡住多久被发现并切断"这条体验硬线，不能为了省电而拉长。
	gateTick = 1 * time.Second
	// gateActiveSlow 稳态下活跃域名的补漏探测间隔。
	// 这一项才打真实 TCP/TLS，是重活：稳态每 30 秒补一次已经足够覆盖。
	gateActiveSlow = 30 * time.Second
	// gateActiveFast 失败集非空时的补漏间隔：直连面正在出问题，需要盯着看，
	// 但不能回到"每秒一次"那种连打。
	gateActiveFast = 5 * time.Second
	// gateHeartbeat 无结论变化时的心跳日志间隔。纯噪声，压到 5 分钟一条。
	gateHeartbeat = 5 * time.Minute
	// probeConc 单个补漏周期最多几条探测同时进行。
	probeConc = 8
	// probeRate 探测发起速率上限（每秒）。探测是打真实 TCP/TLS，必须限速，
	// 否则弱网一次抖动就会让几十条探测同时冲出，反过来把链路压垮。
	probeRate = 6
	// failMax 失败集总条数上限，防止异常时大面转代理。
	failMax = 48
	// failTTL 失败记录过期时间：15 分钟。
	failTTL = int64(900)
)

// gateBackoffStep 连续失败次数 → 该域名下一次重测前的冷却阶梯。
//
// 前两次不冷却：一次失败很可能只是抖动，必须立刻复核，否则会把偶发抖动
// 记成"直连不通"并把域名推到代理上。第三次起逐级放长，避免对一个真死的域名
// 无限重复探测。上限 12 分钟必须短于 failTTL(15 分钟)：记录先过期，冷却就失去意义。
var gateBackoffStep = []time.Duration{
	0,                // 0 次：正常节奏
	0,                // 1 次：下一轮立即复核
	45 * time.Second, // 2 次
	3 * time.Minute,  // 3 次
	8 * time.Minute,  // 4 次
	12 * time.Minute, // 5 次及以上
}

func gateBackoff(streak int) time.Duration {
	if streak <= 0 {
		return 0
	}
	if streak >= len(gateBackoffStep) {
		streak = len(gateBackoffStep) - 1
	}
	return gateBackoffStep[streak]
}

// gateActiveDelay 活跃域名补漏的间隔：失败集非空说明直连面正在出问题，加快复核。
func gateActiveDelay(failCount int) time.Duration {
	if failCount > 0 {
		return gateActiveFast
	}
	return gateActiveSlow
}

var errNoResolve = fmt.Errorf("resolve failed")

// errPeerClosed 表示对端在读到我们请求后主动关闭（优雅 FIN，即 io.EOF）。
//
// 这不是"连不通"。它恰恰证明链路双向可达：能发出请求、能收到对端的 FIN。
// 微信 CDN 就是这样——它不理会这种裸 GET，直接关连接。旧判据把 EOF 当失败，
// 会把 szlong.weixin.qq.com 这种正常国内链路推到代理上去，微信消息随之变慢。
//
// 必须与 RST 严格区分：GFW 的典型手法是握手后注入 RST（ECONNRESET），
// 那是真阻断，要继续判"不可直连"。两者在 Go 里是不同的错误，不能合并。
var errPeerClosed = fmt.Errorf("peer closed")

// probeDirect 测一个域名的直连首字节时间。
// 返回首字节耗时、命中的 IP、错误；错误非空即直连不可用。
func probeDirect(host string) (time.Duration, string, error) {
	ip := resolveReal(host)
	if ip == "" {
		return 0, "", errNoResolve
	}
	var lastErr error = errNoResolve
	// 443 优先：绝大多数站点在此。
	// 只有"443 明确拒绝"（立刻 RST）才再试 80：那种情况可能是纯 http 站。
	// 若 443 是超时，说明这条直连整体不通，80 也一定不通，再等 2.5s 纯属浪费——
	fb, err := probeOnce(host, ip, 443)
	if err == nil || errors.Is(err, errPeerClosed) {
		return fb, ip, err
	}
	lastErr = err
	if !isTimeout(err) {
		if fb2, err2 := probeOnce(host, ip, 80); err2 == nil {
			return fb2, ip, nil
		} else {
			lastErr = err2
		}
	}
	return 0, ip, lastErr
}

// isTimeout 判断错误是否为超时。超时代表"这条路整体没有响应"，
// 与"端口拒绝"是两回事：前者换端口也没用，后者可能是协议不匹配。
func isTimeout(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return strings.Contains(err.Error(), "timeout")
}

// probeOnce 直连到指定 IP 的指定端口，读到响应首字节即返回耗时。
//
// 证书不校验：判据是"服务端会不会发数据"，不是"证书好不好"，
// 自签证书或被中间设备改写的证书不该被误判成直连故障。
func probeOnce(host, ip string, port int) (time.Duration, error) {
	t0 := time.Now()
	d := &net.Dialer{Timeout: directFBMax}
	c, err := d.Dial("tcp", net.JoinHostPort(ip, fmt.Sprint(port)))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(directFBMax)); err != nil {
		return 0, err
	}

	var rc net.Conn = c
	if port == 443 {
		tc := tls.Client(c, &tls.Config{ServerName: host, InsecureSkipVerify: true})
		if err := tc.Handshake(); err != nil {
			if errors.Is(err, io.EOF) {
				return time.Since(t0), errPeerClosed
			}
			return 0, err
		}
		rc = tc
	}
	if _, err := fmt.Fprintf(rc, "GET / HTTP/1.1\r\nHost: %s\r\nUser-Agent: Mozilla/5.0\r\nAccept: */*\r\nConnection: close\r\n\r\n", host); err != nil {
		return 0, err
	}
	buf := make([]byte, 1)
	if _, err := rc.Read(buf); err != nil {
		if errors.Is(err, io.EOF) {
			return time.Since(t0), errPeerClosed
		}
		return 0, err
	}
	return time.Since(t0), nil
}

// resolveReal 取域名的真实 IPv4。
//
// 先问 mihomo 的 DNS API：那套上游与分流完全同源（国内固定走 cnDNS），
// 拿到的就是 DIRECT 出站真会用的地址。若它返回 fake-ip（198.18.0.0/16），
// 说明该域名在 fake-ip 路径上，那个地址只是占位符，不能拿去 dial，
// 改用 DoH 直查一次真实地址。
func resolveReal(host string) string {
	if ip := resolveViaCore(host); ip != "" && !isFakeIP(ip) {
		return ip
	}
	return resolveViaDoH(host)
}

// dnsAnswer 是 core 与 DoH 两处 DNS 应答的公共结构：CNAME 链会混在 Answer 里，
// 只取 type==1 且能被 net.ParseIP 认出的第一条 A 记录。
type dnsAnswer struct {
	Answer []struct {
		Data string `json:"data"`
		Type int    `json:"type"`
	} `json:"Answer"`
}

func firstIPv4(doc dnsAnswer) string {
	for _, a := range doc.Answer {
		if a.Type == 1 && net.ParseIP(a.Data) != nil {
			return a.Data
		}
	}
	return ""
}

func resolveViaCore(host string) string {
	b, err := ctrl("GET", "/dns/query?name="+url.QueryEscape(host)+"&type=A", nil)
	if err != nil {
		return ""
	}
	var doc dnsAnswer
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	return firstIPv4(doc)
}

// resolveViaDoH 用腾讯 DNS 的 JSON 接口直查。
// 只在 core 的 DNS API 不可用或只给 fake-ip 时兜底：它是一个 IP，不需要再解析，
// 因此不会出现"解析 DNS 服务器自己的域名"那个死循环。
func resolveViaDoH(host string) string {
	cl := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequest("GET", "https://1.12.12.12/dns-query?name="+url.QueryEscape(host)+"&type=A", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("accept", "application/dns-json")
	resp, err := cl.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var doc dnsAnswer
	if json.NewDecoder(resp.Body).Decode(&doc) != nil {
		return ""
	}
	return firstIPv4(doc)
}

func isFakeIP(ip string) bool {
	return strings.HasPrefix(ip, "198.18.")
}

// judgeDirect 把一次探测归为"可直连"。
// 纯函数，便于单测：错误、零耗时、超过上限，都算不可直连。
func judgeDirect(fb time.Duration, err error, max time.Duration) bool {
	// 对端优雅关闭：TCP 双向已通，只是不服务这个裸请求。链路是可用的。
	if errors.Is(err, errPeerClosed) {
		return true
	}
	if err != nil || fb <= 0 {
		return false
	}
	return fb <= max
}

// directGate 是闸门唯一的编排者，两条节奏分开跑。
//
// 旧实现把"卡死扫描"和"活跃域名补漏"都塞进 1 秒的 ticker。卡死扫描本来只有
// 一次本地 /connections，很便宜；但补漏是打真实 TCP/TLS，等于每秒对一个域名
// 发起一次探测。日志被压成 60 秒一条，所以从日志上完全看不出来，实际一天上万次。
// 现在卡死仍按 gateTick 走（那条体验硬线不动），补漏按 gateActiveDelay 走。
func directGate() {
	loadRuleFile(failRules, failSet)
	loadFailTs()
	// 首轮把卡死现场和活跃域名都过一遍，保证开机后立刻进入工作状态。
	directGateOnce(true)
	t := time.NewTicker(gateTick)
	defer t.Stop()
	lastActive := time.Now()
	for range t.C {
		expireFail()
		// 两项都关掉时直接下一拍：失败集过期照旧做（纯本地），
		// 但不发起任何探测，也不读连接表。
		if !flowItem("stuck") && !flowItem("gate") {
			continue
		}
		doActive := flowItem("gate") && time.Since(lastActive) >= gateActiveDelay(failCount())
		if doActive {
			lastActive = time.Now()
		}
		directGateOnce(doActive)
	}
}

// failCount 失败集当前条数。只取一个快照，给节奏判断用。
func failCount() int {
	failMu.Lock()
	n := len(failSet)
	failMu.Unlock()
	return n
}

// directGateOnce 一轮判定：先测现场卡死的域名，再测用户正在访问的其他域名。
//
// 探测并发执行但限速：并发上限 probeConc，发起速率 probeRate/秒。
// 串行版一轮最多 10 个域名 × 2.5s = 25s，比 gateTick 长一个数量级，
// ticker 的每次触发都会被丢弃，"周期"实际等于单轮耗时，闸门等于失控。
// lastGateLogAt 上一次 gate 心跳日志的时间，用于把心跳压成 5 分钟一条。
var lastGateLogAt time.Time

func directGateOnce(withActive bool) {
	t0 := time.Now()
	// 卡死扫描与活跃补漏是两个独立开关：关掉哪一项，哪一项的候选集合就是空，
	// 另一项照常工作。规则写入在函数末尾，与候选是否为空无关。
	var stuck []string
	if flowItem("stuck") {
		stuck = stuckHosts()
	}
	cands := append([]string{}, stuck...)
	if withActive {
		cands = append(cands, activeHosts(gateActiveMax)...)
	}

	now := time.Now()
	seen := map[string]bool{}
	list := make([]string, 0, len(cands))
	for _, h := range cands {
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		// 卡死现场不参与退避：它正在真实地卡住用户，必须每轮检查并切断。
		if !hasStr(stuck, h) {
			failMu.Lock()
			streak, last := failStreak[h], failTs[h]
			failMu.Unlock()
			if last > 0 && now.Sub(time.Unix(last, 0)) < gateBackoff(streak) {
				continue
			}
		}
		failMu.Lock()
		probed[h] = time.Now().Unix()
		failMu.Unlock()
		list = append(list, h)
	}

	var dirty int32
	if len(list) > 0 {
		sem := make(chan struct{}, probeConc)
		lim := time.NewTicker(time.Second / probeRate)
		defer lim.Stop()
		var wg sync.WaitGroup

		for _, h := range list {
			<-lim.C
			sem <- struct{}{}
			wg.Add(1)
			go func(h string) {
				defer wg.Done()
				defer func() { <-sem }()

				fb, ip, err := probeDirect(h)
				if judgeDirect(fb, err, directFBMax) {
					if directOK(h, fb, ip) {
						atomic.AddInt32(&dirty, 1)
					}
					return
				}
				if directBad(h, fb, ip, err) {
					atomic.AddInt32(&dirty, 1)
				}
				// 卡死现场必须顺手切掉：只写规则不会让已经卡住的连接自己活过来，
				// 关掉它客户端才会立刻重连，重连时命中 failed 规则走代理。
				if hasStr(stuck, h) {
					dropHostConns(h)
				}
			}(h)
		}
		wg.Wait()

		if atomic.LoadInt32(&dirty) > 0 {
			failMu.Lock()
			snapshot := make(map[string]bool, len(failSet))
			for k, v := range failSet {
				snapshot[k] = v
			}
			failMu.Unlock()
			saveRuleFile(failRules, snapshot, "")
			saveFailTs()
		}
	}
	evictFail()
	// 日志只在"结论有变化"时打一条，平时每 5 分钟打一次心跳。
	// 之前每轮都打：ui.log 一天被刷几万行，用户想看的测速/换线记录全被顶掉。
	if n := atomic.LoadInt32(&dirty); n > 0 {
		logf("gate: 本轮 %d 个候选，%d 条结论变化，耗时 %dms", len(list), n, time.Since(t0).Milliseconds())
	} else if time.Since(lastGateLogAt) >= gateHeartbeat {
		lastGateLogAt = time.Now()
		logf("gate: 心跳，本轮 %d 个候选，无变化（补漏间隔 %v）", len(list), gateActiveDelay(failCount()))
	}
}

// stuckHosts 从内核连接表挑出"挂在 DIRECT 上、存活够久、一个字节都没动"的域名。
func stuckHosts() []string {
	var out []string
	for _, c := range listConns() {
		if !validHost(c.Host) {
			continue
		}
		if !isDirectChain(c.Chains) {
			continue
		}
		if c.Upload+c.Download > 0 {
			continue
		}
		if !c.Start.IsZero() && time.Since(c.Start) < gateStuckAge {
			continue
		}
		out = append(out, c.Host)
	}
	return out
}

// activeHosts 取用户最近在访问的域名（不看它当前走直连还是代理）。
// 这是闸门的覆盖面来源：不需要任何"哪些站算国内"的清单，
// 用户实际访问什么就测什么，没访问过的站也不需要提前判定。
func activeHosts(limit int) []string {
	list := listConns()
	sort.SliceStable(list, func(i, j int) bool { return list[i].Start.After(list[j].Start) })
	seen := map[string]bool{}
	out := make([]string, 0, limit)
	for _, c := range list {
		if len(out) >= limit {
			break
		}
		if !validHost(c.Host) || seen[c.Host] {
			continue
		}
		seen[c.Host] = true
		out = append(out, c.Host)
	}
	return out
}

// validHost 只接受带点的域名，排除空值、纯 IP、以及 [::1] 这类 IPv6 字面量。
func validHost(h string) bool {
	if h == "" || strings.HasPrefix(h, "[") || net.ParseIP(h) != nil {
		return false
	}
	return strings.Contains(h, ".")
}

// isDirectChain 判断这条连接是否直连出站：链里没有任何节点名。
// mihomo 对 DIRECT 出站通常给空链或只给 "DIRECT" 一项。
func isDirectChain(chains []string) bool {
	for _, ch := range chains {
		if isNodeName(ch) || ch == accGroup {
			return false
		}
	}
	return true
}

// directOK 把一个域名拉回直连。返回是否真的发生了状态变化——
// 落盘由调用方在轮末统一做，这里只改内存，否则并发判定时会互相覆盖文件。
func directOK(h string, fb time.Duration, ip string) bool {
	failMu.Lock()
	_, wasBad := failSet[h]
	changed := false
	if wasBad {
		delete(failSet, h)
		delete(failTs, h)
		changed = true
	}
	// 恢复即清零退避：连续失败的计数只对"同一段故障"有意义。
	delete(failStreak, h)
	failMu.Unlock()
	if changed {
		logf("gate: %s (%s) 直连恢复（首字节 %dms），拉回直连", h, ip, fb.Milliseconds())
	}
	return changed
}

func directBad(h string, fb time.Duration, ip string, err error) bool {
	failMu.Lock()
	already := failSet[h]
	failSet[h] = true
	failTs[h] = time.Now().Unix()
	failStreak[h]++
	failMu.Unlock()
	if already {
		return false
	}
	reason := "首字节超时"
	if err != nil {
		reason = err.Error()
	}
	logf("gate: %s (%s) 直连不可用（%dms / %s），转代理", h, ip, fb.Milliseconds(), reason)
	return true
}

// dropHostConns 关掉该域名所有卡在直连上的连接。
func dropHostConns(h string) int {
	n := 0
	for _, c := range listConns() {
		if c.Host != h || !isDirectChain(c.Chains) {
			continue
		}
		if c.Upload+c.Download > 0 {
			continue
		}
		if closeConn(c.ID) {
			n++
		}
	}
	if n > 0 {
		logf("gate: 关闭 %s 卡死连接 %d 条", h, n)
	}
	return n
}

// failExcess 返回应被淘汰的失败记录键（最旧优先）。纯函数，便于单测。
func failExcess(set map[string]bool, ts map[string]int64, max int) []string {
	excess := len(set) - max
	if excess <= 0 {
		return nil
	}
	type kv struct {
		k  string
		ts int64
	}
	all := make([]kv, 0, len(set))
	for k := range set {
		all = append(all, kv{k, ts[k]})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ts < all[j].ts })
	out := make([]string, 0, excess)
	for i := 0; i < excess; i++ {
		out = append(out, all[i].k)
	}
	return out
}

// evictFail 给失败集兜总上限：超出按最旧淘汰。
// 不加上限的话，一次大面积网络抖动会把几十个域名一起推到代理，
// 那时"默认直连"这条基本盘就没了。
func evictFail() {
	failMu.Lock()
	drop := failExcess(failSet, failTs, failMax)
	if len(drop) == 0 {
		failMu.Unlock()
		return
	}
	for _, k := range drop {
		delete(failSet, k)
		delete(failTs, k)
		delete(failStreak, k)
	}
	failMu.Unlock()
	saveRuleFile(failRules, failSet, "")
	saveFailTs()
	logf("gate: 失败记录超上限，淘汰 %d 条", len(drop))
}
