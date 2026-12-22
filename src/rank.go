package main

// 排序口径：平均吞吐高者前 → 可达站数多者前 → 有吞吐读数站数多者前 → 名字稳定序。
// 合格门槛只看可达：三站连得上才进榜，吞吐只决定排名前后。
// GitHub 站由本机 github-sni-bypass 模块自行接管，不纳入本软件计分。

import "sort"

const (
	// siteN 计分站数。
	siteN = 3
)

// siteDef 一个计分站：Reach 是内核 delay 接口探测的轻量目标。
type siteDef struct {
	Key   string
	Reach string
}

// siteDefs 三站。目标与 v5.2.3 对齐：只取 favicon / 204 / CDN 这类轻量端点，
// 不打首页——首页反爬重，代理请求常回 403/404，会把好线误判成死线。
var siteDefs = [siteN]siteDef{
	{"gg", "https://www.gstatic.com/generate_204"},
	{"yt", "https://www.youtube.com/favicon.ico"},
	{"tg", "https://cdn.telesco.pe/file/"},
}

// bwScales 吞吐标尺链，逐个降级直到取到数据（与 v5.2.3 同口径）。
// 标尺必须是"客户端按窗口时间自行断开也能源源不断供数据"的源。
var bwScales = []string{
	"https://speed.cloudflare.com/__down?bytes=104857600",
	"https://speed.cloudflare.com/__down?bytes=26214400",
	"https://cachefly.cachefly.net/10mb.test",
}

// siteSample 一条线在一个站上的唯一记录：一次写入同时决定"通不通"和"多快"。
type siteSample struct {
	OK  bool
	Bps int64
}

// nodeStat 一条线的排序键。
type nodeStat struct {
	Reach int   // 可达站数
	Cover int   // 有吞吐读数的站数
	Mean  int64 // Cover 站的平均吞吐
}

// statSites 按样本算排序键。
func statSites(s [siteN]siteSample) nodeStat {
	var st nodeStat
	var sum int64
	for i := 0; i < siteN; i++ {
		if !s[i].OK {
			continue
		}
		st.Reach++
		if s[i].Bps <= 0 {
			continue
		}
		st.Cover++
		sum += s[i].Bps
	}
	if st.Cover > 0 {
		st.Mean = sum / int64(st.Cover)
	}
	return st
}

// rankLess 排序口径：平均吞吐高者前 → 可达站数多者前 → 有吞吐读数站数多者前 → 名字稳定序。
func rankLess(an string, a nodeStat, bn string, b nodeStat) bool {
	if a.Mean != b.Mean {
		return a.Mean > b.Mean
	}
	if a.Reach != b.Reach {
		return a.Reach > b.Reach
	}
	if a.Cover != b.Cover {
		return a.Cover > b.Cover
	}
	return an < bn
}

// rankItem 入榜的一行：名字 + 冻结读数 + 标准分享链接（导出用）+ 每站成败明细。
type rankItem struct {
	Name  string
	Stat  nodeStat
	URI   string
	Sites [siteN]bool
}

// rankAll 全量排序：过门槛的全进榜，不截断、不分段。
func rankAll(samples map[string][siteN]siteSample, uriOf map[string]string) ([]rankItem, []rankItem) {
	pass := make([]rankItem, 0, len(samples))
	fail := make([]rankItem, 0, len(samples))
	for nm, s := range samples {
		st := statSites(s)
		var sites [siteN]bool
		for i := 0; i < siteN; i++ {
			sites[i] = s[i].OK
		}
		it := rankItem{Name: nm, Stat: st, URI: uriOf[nm], Sites: sites}
		// 合格门槛：三站全连得上才进榜。两站及以下可达的线可用性不足，不进榜。
		if st.Reach < 3 {
			fail = append(fail, it)
			continue
		}
		pass = append(pass, it)
	}
	sort.SliceStable(pass, func(i, j int) bool {
		return rankLess(pass[i].Name, pass[i].Stat, pass[j].Name, pass[j].Stat)
	})
	sort.SliceStable(fail, func(i, j int) bool {
		return rankLess(fail[i].Name, fail[i].Stat, fail[j].Name, fail[j].Stat)
	})
	return pass, fail
}
