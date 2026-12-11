package main

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 按站跟切：同一时刻只跑一条线，但这条线跟着"你现在在用哪个站"走。
//
// 为什么不做四路分流：四条线同时跑会互抢上行，同一机房出来的线尤其明显；
// 而且用户实际使用时绝大多数时刻只专注一个站。这里只维持一个出口，
// 只在"主活动站变了"且"换过去确实更快"时切一次。
//
// 判站靠 sniffer 嗅出的域名（metadata.host），不靠规则命中：实测规则经常
// 掉到 MATCH，域名才是可靠信号。5228 这类非标准端口嗅不到，判不到就不切——
// 宁可不动，也不要在看视频时把线切走。

// siteHostSuffix 域名后缀 → 站。顺序有讲究：
// youtube 必须在 google 之前（googlevideo 属 YT，不是 GG）；
// telegram 在 google 之前（t.me 不该被别的规则抢）。
var siteHostSuffix = []struct {
	site int
	suf  []string
}{
	{siteYT, []string{"youtube.com", "youtu.be", "googlevideo.com", "ytimg.com",
		"youtube-nocookie.com", "ggpht.com", "youtubei.googleapis.com"}},
	{siteTG, []string{"telegram.org", "telegram.me", "t.me", "telesco.pe",
		"tdesktop.com", "telegram-cdn.org", "cdn-telegram.org"}},
	{siteGG, []string{"google.com", "googleapis.com", "gstatic.com",
		"googleusercontent.com", "gvt1.com", "gvt2.com", "1e100.net", "withgoogle.com"}},
	{siteGH, []string{"github.com", "githubusercontent.com", "githubassets.com",
		"github.io", "github.dev", "ghcr.io", "githubstatus.com", "github.blog"}},
}

// hostSite 把域名归到站点；归不上返回 -1。
func hostSite(h string) int {
	if h == "" {
		return -1
	}
	h = strings.ToLower(h)
	if i := strings.IndexByte(h, ':'); i > 0 {
		h = h[:i]
	}
	for _, g := range siteHostSuffix {
		for _, s := range g.suf {
			if h == s || strings.HasSuffix(h, "."+s) {
				return g.site
			}
		}
	}
	return -1
}

const (
	followTick     = 3 * time.Second
	followLeadPct  = 0.60             // 主导站占窗口内流量的比例
	followMinBytes = 200 << 10        // 窗口内至少这么多字节才谈"在用"
	followDecay    = 0.85             // 每拍衰减，半衰期约 13 秒
	followLeadIdle = 30 * time.Second // 主导站这么久没流量就作废

	// 真实速率判据用的窗口。
	//
	// 为什么必须有这一组：出口"断"能被 3 秒一次的延迟探针发现，出口"变慢"
	// 却只能靠吞吐样本，而吞吐样本 15 分钟才刷一次。用户正在刷 YouTube 卡住
	// 时，模块手里拿的还是十五分钟前那个"很快"的值，于是不切——这正是
	// "明明很卡却不换线"的机制性原因。
	//
	// 这里改用 mihomo 每秒都在产的连接字节增量：不花一个字节额外流量，
	// 而且反映的是用户此刻这部手机的真实体验。
	liveActiveWin = 9 * time.Second // 这么久没有新字节就算空闲，不参与"慢"判定
)

type followState struct {
	mu       sync.Mutex
	last     map[string]int64 // 连接 id → 上次累计字节
	win      [siteN]float64
	nwin     map[string]float64 // 节点名 → 窗口内字节增量（判"这条线此刻多快"）
	activeAt time.Time          // 最近一次真的收到新字节的时刻
	lead     int
	leadAt   time.Time
}

var (
	fstate    = &followState{last: map[string]int64{}, nwin: map[string]float64{}, lead: -1}
	appOpenAt atomic.Int64
)

// markAppOpen App 每次取状态/点选都会刷新，标记"人还在用"。
func markAppOpen() { appOpenAt.Store(time.Now().Unix()) }

// activeIdle 距离上一次真的收到新流量的时长；从没收到过算很久。
// 探测分档只认这个信号，不认"App 有没有被打开"：人可能在用别的 App 走代理。
func activeIdle() time.Duration {
	fstate.mu.Lock()
	at := fstate.activeAt
	fstate.mu.Unlock()
	if at.IsZero() {
		return time.Hour
	}
	return time.Since(at)
}

// siteLead 供主巡检使用：当前主导站，判不到返回 -1。
func siteLead() int {
	fstate.mu.Lock()
	defer fstate.mu.Unlock()
	if fstate.lead >= 0 && time.Since(fstate.leadAt) < followLeadIdle {
		return fstate.lead
	}
	return -1
}

// accrueSites 把一次连接快照的增量按站累进 win、按出口节点累进 nwin，
// 并就地维护 last。返回本拍新增的总字节数。
// 抽成纯函数是为了能用真实结构的 JSON 做单测——判站、判节点算错，后面全是空谈。
//
// 两个窗口刻意分开记：
//   - win 只统计五个判定站的流量，用来判"你现在在用哪个站"；
//   - nwin 统计全部流量（含 B 站、App 更新这些不归站的），用来判"这条线
//     此刻实际有多快"。卡不卡跟站归属无关，只跟字节有关。
func accrueSites(b []byte, last map[string]int64, win *[siteN]float64, nwin map[string]float64) (int64, error) {
	var m struct {
		Connections []struct {
			ID       string `json:"id"`
			Metadata struct {
				Host      string `json:"host"`
				SniffHost string `json:"sniffHost"`
			} `json:"metadata"`
			Chains   []string `json:"chains"`
			Upload   int64    `json:"upload"`
			Download int64    `json:"download"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return 0, err
	}
	for i := 0; i < siteN; i++ {
		win[i] *= followDecay
	}
	for k := range nwin {
		nwin[k] *= followDecay
	}
	var fresh int64
	alive := make(map[string]bool, len(m.Connections))
	for _, c := range m.Connections {
		tot := c.Upload + c.Download
		d := tot - last[c.ID]
		if d < 0 {
			d = 0 // 连接被重建，计数归零
		}
		last[c.ID] = tot
		alive[c.ID] = true
		fresh += d

		// chains[0] 就是这条连接实际走的那条线（selector 直连节点时即节点名）。
		// 只取第一个，避免把策略组和 GLOBAL 一起记进来。
		//
		// 同时按"节点 × 站点"记一份：nwin 只分节点，一条线的总速率会被
		// "别的站跑得快"稀释掉——现场 n0132 在 YT 有 300KB/s、TG 只有 1KB/s，
		// 节点总速率永远健康，TG 的卡顿从来没有机会触发判慢。
		// 判慢要能按站生效，就必须在这一层分出站来。
		h := c.Metadata.Host
		if h == "" {
			h = c.Metadata.SniffHost
		}
		s := hostSite(h)
		if d > 0 && len(c.Chains) > 0 {
			if name := c.Chains[0]; name != "" && name != "DIRECT" && name != "REJECT" {
				nwin[name] += float64(d)
				if s >= 0 {
					nwin[name+"|"+siteKey[s]] += float64(d)
				}
			}
		}

		if s < 0 {
			continue
		}
		win[s] += float64(d)
	}
	// 连接已经结束的，下次从 0 起算，避免 id 表无限长
	for id := range last {
		if !alive[id] {
			delete(last, id)
		}
	}
	return fresh, nil
}

// liveDownRate 当前出口此刻的真实下行速率（B/s），以及用户是否真的在用网。
//
// nwin 是"每拍增量按 followDecay 衰减累加"的结果，稳态下
// nwin = d/(1-followDecay)，而 d 是每拍(followTick)的字节数，
// 所以速率 = nwin*(1-followDecay)/followTick。
//
// seen 表示这条线在窗口里确实有过字节。刚切过去、或用户没在用它的时候
// 窗口是空的，此时速率是 0 但绝不能当"很慢"——否则刚切完就会立刻再切一次。
//
// busy 只看"最近有没有真的新字节进来"，不看衰减后的窗口：一次 8MB 的下载
// 结束后，窗口按 0.85 一拍一拍地衰减，若拿它当"正在用网"，就会出现
// "下载完了反而被判成网速很慢、把线切走"的荒唐结论。
func liveDownRate(node string) (bps float64, busy, seen bool) {
	fstate.mu.Lock()
	v := fstate.nwin[node]
	at := fstate.activeAt
	fstate.mu.Unlock()
	if node == "" {
		return 0, false, false
	}
	k := (1 - followDecay) / followTick.Seconds()
	return v * k, time.Since(at) < liveActiveWin, v > 0
}

// liveDownRateSite 该节点在该站此刻的真实速率（B/s）。
//
// 与 liveDownRate 的区别：只看这条站。用它判"这个站在当前出口上是不是卡"，
// 不会被同节点别的站的高速稀释——n0132 的 YT 300KB/s 不该证明它的 TG 没问题。
// seen=false 表示这个站上此刻没有该节点的流量（用户没在用、或刚切过去），
// 这时不能据此判慢，调用方应退回节点总速率或不作结论。
func liveDownRateSite(node string, site int) (bps float64, busy, seen bool) {
	if node == "" || site < 0 || site >= siteN {
		return 0, false, false
	}
	fstate.mu.Lock()
	v := fstate.nwin[node+"|"+siteKey[site]]
	at := fstate.activeAt
	fstate.mu.Unlock()
	k := (1 - followDecay) / followTick.Seconds()
	return v * k, time.Since(at) < liveActiveWin, v > 0
}

// leadOf 从各站窗口流量里判主导站。没有明显主站返回 -1。
func leadOf(win [siteN]float64) int {
	best, bestV, sum := -1, 0.0, 0.0
	for i := 0; i < siteN; i++ {
		if siteWeight[i] <= 0 {
			continue // 通用站不参与主导判定
		}
		sum += win[i]
		if win[i] > bestV {
			best, bestV = i, win[i]
		}
	}
	if best < 0 || sum < followMinBytes || bestV/sum < followLeadPct {
		return -1
	}
	return best
}

// sample 读一次连接表，把增量按站累进窗口。
func (f *followState) sample() {
	b, err := ctrl("GET", "/connections", nil)
	if err != nil {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := accrueSites(b, f.last, &f.win, f.nwin)
	if err != nil {
		return
	}
	if n > 0 {
		f.activeAt = time.Now()
	}

	best := leadOf(f.win)
	if best < 0 {
		// 没有明显主站：保留一会儿旧的，超时就作废
		if f.lead >= 0 && time.Since(f.leadAt) > followLeadIdle {
			f.lead = -1
		}
		return
	}
	if best != f.lead {
		f.lead, f.leadAt = best, time.Now()
	}
}

// siteShort 站点短标，与页面代表位一致。
func siteShort(site int) string {
	if s, ok := repLabel[site]; ok {
		return s
	}
	return "?"
}

// siteFollowLoop 后台跟切循环。每 3 秒采一次连接表。
func siteFollowLoop() {
	t := time.NewTicker(followTick)
	defer t.Stop()
	for range t.C {
		if disabledNow() {
			continue
		}
		fstate.sample()
	}
}

// siteFollowState 下发给页面：当前判定在用哪个站、跟到哪条线。
func siteFollowState() map[string]interface{} {
	fstate.mu.Lock()
	lead, at := fstate.lead, fstate.leadAt
	win := fstate.win
	fstate.mu.Unlock()
	out := map[string]interface{}{"site": "", "win": map[string]int{}}
	if lead >= 0 {
		out["site"] = siteShort(lead)
		out["sec"] = int(time.Since(at).Seconds())
	}
	w := map[string]int{}
	for i := 0; i < siteN; i++ {
		if siteWeight[i] > 0 {
			w[siteShort(i)] = int(win[i] / 1024) // KB
		}
	}
	out["win"] = w
	// 当前出口此刻的真实下行速率（KB/s）。诊断和页面都用它：
	// 用"模块认为多快"和"用户实际体感"对不上时，先看这个数。
	if cur := groupNow(accGroup); cur != "" {
		if bps, _, seen := liveDownRate(cur); seen {
			out["rate"] = int(bps / 1024)
		}
	}
	return out
}
