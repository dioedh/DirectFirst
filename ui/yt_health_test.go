package main

import "testing"

// YouTube 必须是独立健康维度：一条线过了 gstatic，不代表视频主站能打开。
// 五条高吞吐线都没有 YouTube 样本时，首选段仍必须把候选里唯一有 YouTube
// 新鲜样本的线换进来；否则会出现“排名全绿、YouTube 全黑”的假健康池。
func TestAssignPoolsReservesYouTube(t *testing.T) {
	const ytNode = "n3006"
	fast := []string{"n3001", "n3002", "n3003", "n3004", "n3005"}
	speeds := map[string]int64{ytNode: 120 << 10}
	for i, n := range fast {
		speeds[n] = int64(900-i*100) << 10
	}
	setupEvidence(t, nil, speeds)

	// 五条快线只有 Google/Telegram/GitHub 三站，YouTube 站点判死。
	for _, n := range fast {
		speedDropSite(n, siteYT)
	}
	// YouTube 线保留 YT，但少 Telegram 一站，吞吐也最低：按原排序会落到第 6。
	speedDropSite(ytNode, siteTG)

	p := Pools{V: poolSchemaV}
	assignPoolsWithCaps(&p, append(fast, ytNode), speedSnapshot(), map[string]nodeCap{
		fast[0]: {Type: "http"},
		fast[1]: {Type: "http"},
		fast[2]: {Type: "http"},
		fast[3]: {Type: "http"},
		fast[4]: {Type: "http"},
		ytNode:  {Type: "vless", UDP: true},
	})

	if len(p.Rank) != len(fast)+1 {
		t.Fatalf("排名条数 %d，应为 %d", len(p.Rank), len(fast)+1)
	}
	if p.First != firstCap {
		t.Fatalf("首选段 %d，应为 %d", p.First, firstCap)
	}
	found := false
	for _, n := range p.Rank[:p.First] {
		if n == ytNode {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("首选段没有保留 YouTube 线: rank=%v", p.Rank)
	}
	if p.Rows[p.First-1].N != ytNode {
		t.Fatalf("YouTube 保底位没有落在首选末位: rows=%+v", p.Rows)
	}
}
