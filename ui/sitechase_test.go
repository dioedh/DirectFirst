package main

import "testing"

// 判站分类：YouTube 必须先于 Google 命中（googlevideo 属 YT），
// 子域要归到主域，非目标域不能误判。
func TestHostSite(t *testing.T) {
	cases := []struct {
		host string
		want int
	}{
		{"www.youtube.com", siteYT},
		{"rr1---sn-abc.googlevideo.com", siteYT},
		{"youtubei.googleapis.com", siteYT},
		{"t.me", siteTG},
		{"cdn.telesco.pe", siteTG},
		{"accounts.google.com", siteGG},
		{"fonts.gstatic.com", siteGG},
		{"github.com", siteGH},
		{"raw.githubusercontent.com", siteGH},
		{"www.baidu.com", -1},
		{"", -1},
		{"fakeyoutube.com", -1}, // 不是子域，不能靠后缀糊弄
		{"notgithub.com", -1},
	}
	for _, c := range cases {
		if got := hostSite(c.host); got != c.want {
			t.Fatalf("%q 应判为 %d，实际 %d", c.host, c.want, got)
		}
	}
}

// 判站累加：一次快照里 YouTube 占绝对多数时，主导站必须是 YT；
// 只有直连/无域名流量时不产生主导站。
//
// 同一份快照还要按出口节点累加 nwin：那条走 n0133 的连接产生多少字节，
// nwin["n0133"] 就得是多少——实时速率判据全靠这个数，算错就会误切线。
func TestAccrueSites(t *testing.T) {
	body := `{"connections":[
	 {"id":"a","metadata":{"host":"rr1---sn-x.googlevideo.com"},"chains":["n0133","节点选择"],"upload":100,"download":400000},
	 {"id":"b","metadata":{"host":"www.youtube.com"},"chains":["n0133","节点选择"],"upload":10,"download":20000},
	 {"id":"c","metadata":{"host":"t.me"},"chains":["n0147","节点选择"],"upload":10,"download":3000},
	 {"id":"d","metadata":{"host":""},"upload":10,"download":999999},
	 {"id":"e","metadata":{"host":"www.baidu.com"},"chains":["DIRECT"],"upload":10,"download":999999}
	]}`
	last := map[string]int64{}
	var win [siteN]float64
	nwin := map[string]float64{}
	if _, err := accrueSites([]byte(body), last, &win, nwin); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if win[siteYT] < 400000 {
		t.Fatalf("YouTube 应累到 40 万字节以上，实际 %.0f", win[siteYT])
	}
	if win[siteTG] != 3010 { // 上传 10 + 下载 3000
		t.Fatalf("TG 应为 3010，实际 %.0f", win[siteTG])
	}
	if win[siteGG] != 0 || win[siteGH] != 0 {
		t.Fatalf("其余站不该被计入: GG=%.0f GH=%.0f", win[siteGG], win[siteGH])
	}
	if got := leadOf(win); got != siteYT {
		t.Fatalf("主导站应为 YT(%d)，实际 %d", siteYT, got)
	}
	// 节点口径：n0133 承载了 a+b，n0147 承载了 c；DIRECT 与无链的不记。
	if got := nwin["n0133"]; got != 420110 {
		t.Fatalf("n0133 应累到 420110 字节（400100+20010），实际 %.0f", got)
	}
	if got := nwin["n0147"]; got != 3010 {
		t.Fatalf("n0147 应累到 3010 字节，实际 %.0f", got)
	}
	// 分站键：n0147 的那条是 t.me（TG），n0133 的 a+b 是 googlevideo/youtube（YT）。
	// 这两个键是"按站判卡"的唯一数据来源，少一个 TG 的卡顿就会被 YT 的高速盖住。
	if got := nwin["n0147|"+siteKey[siteTG]]; got != 3010 {
		t.Fatalf("n0147 的 TG 分站窗口应为 3010，实际 %.0f", got)
	}
	if got := nwin["n0133|"+siteKey[siteYT]]; got != 420110 {
		t.Fatalf("n0133 的 YT 分站窗口应为 420110，实际 %.0f", got)
	}
	if _, ok := nwin["DIRECT"]; ok {
		t.Fatal("DIRECT 不该被记成节点")
	}
	// 非目标站（百度）+ 无域名的近 200 万字节要走 n0133 之外的路径，不该记到任何节点上
	if nwin["n0133"] > 500000 {
		t.Fatalf("n0133 不该包含无链/直连流量，实际 %.0f", nwin["n0133"])
	}

	// 同一批连接再读一次：没有新增字节，不该重复累加
	before := win[siteYT]
	beforeN := nwin["n0133"]
	if _, err := accrueSites([]byte(body), last, &win, nwin); err != nil {
		t.Fatalf("二次解析失败: %v", err)
	}
	if win[siteYT] >= before*2 {
		t.Fatalf("重复快照不该按总量再累一次: %.0f -> %.0f", before, win[siteYT])
	}
	// 衰减一次（0.85）后应当变小，而不是因重复快照变大
	if nwin["n0133"] > beforeN {
		t.Fatalf("重复快照不该让节点窗口变大: %.0f -> %.0f", beforeN, nwin["n0133"])
	}

	// 只有无域名/非目标站流量 → 判不出主站
	var quiet [siteN]float64
	last2 := map[string]int64{}
	body2 := `{"connections":[{"id":"z","metadata":{"host":""},"upload":1,"download":900000}]}`
	if _, err := accrueSites([]byte(body2), last2, &quiet, map[string]float64{}); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := leadOf(quiet); got != -1 {
		t.Fatalf("无目标站流量时应判不出，实际 %d", got)
	}
}
