package main

// 探测：一条线一条线地量。
//  1. 可达：把该探测口切到这条线，然后对三个站各真拉一次目标，只有拿到 2xx/3xx 才算这一站通；
//  2. 吞吐：同一探测口上采一条标尺链，量到才给可达站记吞吐。
//
// 为什么不用内核 `/proxies/<名>/delay` 判可达：该接口只证明"代理侧把请求发出去了"，
// 不证明目标真能拉回来。履约口径必须是"真拿到响应"，不是"内核说它建连成功"。
// GitHub 站由本机 github-sni-bypass 模块自行接管，本软件不计分。

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	// reachWindowMs 站点轻探测首字节窗口。境外节点首字节普遍 1.3~2.0s，
	// 窗口小于这个分布会把好线一起判死。
	reachWindowMs = 2500
	// bwSiteWindow 吞吐采样标准窗口。
	bwSiteWindow = 900
	// bwHeadGraceMs 首字节宽限：慢线连上不算失败，首字节之后的时长才计入窗口。
	bwHeadGraceMs = 4000
	// bwSecReal 采样真实走满的时长下限：到它就说明窗口跑够了，字节少也只是线慢。
	bwSecReal = 0.5
	// bwMinBytes 又短又少的采样视为无效（只回几个字节就断），防止假活。
	bwMinBytes int64 = 12 << 10
	// bwMinBps 能充覆盖的最低速率（6KB/s），再慢的算"可达但拉不动"。
	bwMinBps int64 = 6 << 10
	// bwSampleMinSec 采样时长下限，防止极快读完把速率算爆。
	bwSampleMinSec = 0.05
	// bwFetchBytes 单次最多读这么多字节（保险丝，不是速率上限）。
	bwFetchBytes int64 = 12 << 20
	// switchWait 切组后等待内核生效的有界窗口。
	switchWait = 2 * time.Second
)

// probeClient 整口走第 i 个探测端口，出口由这个口自己的 PROBE 组决定。
func probeClient(i int) *http.Client {
	pu, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", probePortOf(i)))
	return &http.Client{
		Timeout: time.Duration(bwSiteWindow+bwHeadGraceMs) * time.Millisecond,
		Transport: &http.Transport{
			Proxy:               http.ProxyURL(pu),
			MaxIdleConns:        1,
			IdleConnTimeout:     time.Second,
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 3 * time.Second,
		},
	}
}

// switchProbe 切第 i 个探测口并确认切到位。切不过去返回 false，调用方记整条失败。
func switchProbe(i int, node string) bool {
	if probeNow(i) == node {
		return true
	}
	if err := setProbe(i, node); err != nil {
		return false
	}
	deadline := time.Now().Add(switchWait)
	for {
		if probeNow(i) == node {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// measureNode 一条线的完整一测：逐站真拉判可达，再量吞吐。
// 可达按站独立判：哪站真拿到响应才算哪站，一站的成败不影响别的站。
func measureNode(worker int, name string, cl *http.Client) [siteN]siteSample {
	var out [siteN]siteSample
	if !switchProbe(worker, name) {
		// 切不过去就是这条线起不来，三站一律不通，不拿上一次的残留结果充数。
		return out
	}

	// 一级快速判活：首站 gg 经代理连 gstatic 204 都拿不到，这条线出口就是假活，
	// 直接全死返回，不再白测其余两站、不采吞吐。对齐原模块一级经代理 delay 淘汰口径。
	if !probeFetchOK(cl, siteDefs[0].Reach, reachWindowMs) {
		return out
	}
	out[0].OK = true
	alive := 1

	// 其余两站并行探测：死节点不再串行累加三站超时，等待压到单站窗口。
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := 1; i < siteN; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if probeFetchOK(cl, siteDefs[idx].Reach, reachWindowMs) {
				mu.Lock()
				out[idx].OK = true
				alive++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if alive == 0 {
		return out
	}

	// 吞吐：标尺链逐级降级，量到一条线的实际带宽才算数；
	// 三站的轻量端点只有 1KB 级，量不出带宽，所以吞吐是这条线的整体读数，
	// 不按站伪造读数——量不到就留 0，记成"可达但拉不动"。
	var bps int64
	for _, sc := range bwScales {
		if bps = bwFetchURL(cl, sc, bwSiteWindow); bps > 0 {
			break
		}
	}
	if bps > 0 {
		for i := 0; i < siteN; i++ {
			if out[i].OK {
				out[i].Bps = bps
			}
		}
	}
	return out
}

// probeFetchOK 经该探测口真拉一次目标，拿到 2xx/3xx 才算这一站通。
// 这是可达的唯一判据：内核 delay 接口只保证代理侧把请求发出，
// 实测过 delay=197ms 而真实 GET 直接连不上（code=000）的假活。
func probeFetchOK(cl *http.Client, target string, timeoutMs int) bool {
	if target == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := cl.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// 302 这类跳转算通（telesco 的 file 端点就是 302）；4xx/5xx 是目标拒绝或代理自答错误页，不算。
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// bwFetchURL 在 target 上采一段固定窗口的下载速率（B/s），失败返回 0。
// 采样窗口只从首字节到达时起算，首字节另给宽限；首字节 1~2 秒的线仍能量出真实带宽。
func bwFetchURL(cl *http.Client, target string, windowMs int) int64 {
	if windowMs <= 0 {
		windowMs = bwSiteWindow
	}
	if target == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(windowMs+bwHeadGraceMs)*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return 0
	}
	resp, err := cl.Do(req)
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
	// 窗口远未走满就结束：要么标尺被秒下完，要么半路断流，量不出真实带宽。
	if el < float64(windowMs)/1000*0.5 {
		return 0
	}
	if el < bwSecReal && nread < bwMinBytes {
		return 0
	}
	if el < bwSampleMinSec {
		el = bwSampleMinSec
	}
	bps := int64(float64(nread) / el)
	if bps < bwMinBps {
		return 0
	}
	return bps
}
