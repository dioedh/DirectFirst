package main

import "testing"

// UDP 排名必须独立于主排名：主排名可以选最快的 HTTP 节点，
// 但 QUIC 出口只能从声明可承载 UDP 的节点里选。
func TestAssignPoolsSeparatesUDP(t *testing.T) {
	const (
		httpFast = "n1001"
		udpSlow  = "n1002"
		udpFast  = "n1003"
	)
	setupEvidence(t, nil, map[string]int64{
		httpFast: 900 << 10,
		udpSlow:  300 << 10,
		udpFast:  700 << 10,
	})
	caps := map[string]nodeCap{
		httpFast: {Type: "http", UDP: false},
		udpSlow:  {Type: "ss", UDP: true},
		udpFast:  {Type: "vless", UDP: true},
	}
	p := Pools{V: poolSchemaV}
	assignPoolsWithCaps(&p, []string{httpFast, udpSlow, udpFast}, speedSnapshot(), caps)

	if len(p.Rank) != 3 || p.Rank[0] != httpFast {
		t.Fatalf("主排名应按吞吐选最快的 HTTP 节点，实际 %v", p.Rank)
	}
	if len(p.UDPRank) != 2 {
		t.Fatalf("UDP 排名只应收可 UDP 节点，实际 %v", p.UDPRank)
	}
	if p.UDPRank[0] != udpFast || p.UDPRank[1] != udpSlow {
		t.Fatalf("UDP 排名应按吞吐排 udpFast→udpSlow，实际 %v", p.UDPRank)
	}
	if p.UDPFirst != 2 {
		t.Fatalf("UDP 首选数应等于组员数 2，实际 %d", p.UDPFirst)
	}
}

// 全部是 HTTP-only 时 UDP 组必须为空：规则层据此落 REJECT，
// 不能留一个空组让内核拒绝加载。
func TestAssignPoolsNoUDPExit(t *testing.T) {
	const a, b = "n1101", "n1102"
	setupEvidence(t, nil, map[string]int64{a: 500 << 10, b: 400 << 10, "old": 100 << 10})
	caps := map[string]nodeCap{
		a:     {Type: "http", UDP: false},
		b:     {Type: "http", UDP: false},
		"old": {Type: "http", UDP: false},
	}
	p := Pools{V: poolSchemaV, UDPRank: []string{"old"}, UDPFirst: 1}
	assignPoolsWithCaps(&p, []string{a, b}, speedSnapshot(), caps)

	if len(p.UDPRank) != 0 || p.UDPFirst != 0 {
		t.Fatalf("HTTP-only 池必须清空 UDP 组，实际 %v first=%d", p.UDPRank, p.UDPFirst)
	}
}

// 开机恢复时样本可能还没轮到 UDP 节点，不能因为"这一拍没候选"清空磁盘组；
// 运行期有新鲜失败样本时才允许清空（见上一条）。
func TestAssignPoolsBootKeepsUDPOnEmpty(t *testing.T) {
	const a, b = "n1201", "n1202"
	setupEvidence(t, nil, map[string]int64{a: 500 << 10, b: 400 << 10})
	caps := map[string]nodeCap{
		a: {Type: "http", UDP: false},
		b: {Type: "http", UDP: false},
	}
	p := Pools{V: poolSchemaV, UDPRank: []string{"old"}, UDPFirst: 1}
	assignPoolsBootWithCaps(&p, []string{a, b}, speedSnapshot(), caps)

	if len(p.UDPRank) != 1 || p.UDPRank[0] != "old" || p.UDPFirst != 1 {
		t.Fatalf("开机恢复必须保留磁盘 UDP 组，实际 %v first=%d", p.UDPRank, p.UDPFirst)
	}
}

// 能力表缺这条旧组员时，不能把它当成“已实测不能 UDP”而清空；
// 热重启后 config.yaml 可能还没就绪，UDP 组必须先留着。
func TestAssignPoolsKeepsUDPWhenCapsIncomplete(t *testing.T) {
	const a, b = "n1301", "n1302"
	setupEvidence(t, nil, map[string]int64{a: 500 << 10, b: 400 << 10})
	caps := map[string]nodeCap{
		a: {Type: "http", UDP: false},
		b: {Type: "http", UDP: false},
	}
	p := Pools{V: poolSchemaV, UDPRank: []string{"old"}, UDPFirst: 1}
	assignPoolsWithCaps(&p, []string{a, b}, speedSnapshot(), caps)

	if len(p.UDPRank) != 1 || p.UDPRank[0] != "old" || p.UDPFirst != 1 {
		t.Fatalf("能力表不完整时必须保留旧 UDP 组，实际 %v first=%d", p.UDPRank, p.UDPFirst)
	}
}

// 有 UDP 出口时 QUIC 投 AUTO-UDP；没有时才 REJECT。
func TestBuildRulesQUICFallback(t *testing.T) {
	withUDP := buildRulesWith(true)
	if len(withUDP) < 2 ||
		withUDP[0] != "AND,((NETWORK,udp),(DST-PORT,443)),"+udpGroup ||
		withUDP[1] != "AND,((NETWORK,udp),(DST-PORT,8443)),"+udpGroup {
		t.Fatalf("有 UDP 出口时 QUIC 应投 %s，实际 %v", udpGroup, withUDP[:2])
	}
	noUDP := buildRulesWith(false)
	if len(noUDP) < 2 ||
		noUDP[0] != "AND,((NETWORK,udp),(DST-PORT,443)),REJECT" ||
		noUDP[1] != "AND,((NETWORK,udp),(DST-PORT,8443)),REJECT" {
		t.Fatalf("无 UDP 出口时 QUIC 应 REJECT，实际 %v", noUDP[:2])
	}
}

// 能力判定不能只看 udp 键：hysteria2 协议天然承载 UDP，解析器没写键也必须算。
func TestProxyCapsFromConfig(t *testing.T) {
	cfg := map[string]interface{}{
		"proxies": []interface{}{
			map[string]interface{}{"name": "h2", "type": "hysteria2"},
			map[string]interface{}{"name": "ss", "type": "ss", "udp": true},
			map[string]interface{}{"name": "http", "type": "http"},
			map[string]interface{}{"name": "httpudp", "type": "http", "udp": true},
			map[string]interface{}{"name": "tuic", "type": "tuic"},
		},
	}
	caps := proxyCapsFromConfig(cfg)
	if !caps["h2"].UDP {
		t.Fatalf("hysteria2 必须视为可 UDP")
	}
	if !caps["ss"].UDP {
		t.Fatalf("显式 udp=true 的 ss 必须视为可 UDP")
	}
	if caps["http"].UDP {
		t.Fatalf("HTTP 默认不能承载 UDP")
	}
	if caps["httpudp"].UDP {
		t.Fatalf("HTTP 即使订阅写了 udp:true 也不能承载 UDP")
	}
	if !caps["tuic"].UDP {
		t.Fatalf("tuic 必须视为可 UDP")
	}
}
