package main

import (
	"strings"
	"testing"
)

// 规则链是本模块唯一的分流事实。它的形态只有一句话：
//
//	四池固代 → other 海外站固代 → failed 转代理 → private 直连
//	→ cn 名单直连 → 国内 IP 兜底直连 → 其余代理
//
// 兜底必须是 MATCH,AUTO（走代理）：本架构的取舍是"境外站一次到位"，
// 国内侧则靠两层——geosite:cn 名单与 GEOIP,CN 属地——兜住，比境外只靠闸门一层更厚。
// 这两条直连规则都不能被删：删掉 cn 名单，所有国内站都会掉进代理；
// 删掉 GEOIP 兜底，名单漏收的国内域名就只能指望闸门在 6 秒内救场。
func TestRulesDefaultProxy(t *testing.T) {
	r := buildRules()
	if len(r) == 0 {
		t.Fatal("规则为空")
	}
	if last := r[len(r)-1]; last != "MATCH,"+accGroup {
		t.Fatalf("兜底规则是 %q，必须是 MATCH,%s（除直连名单外一律代理）", last, accGroup)
	}

	idx := func(want string) int {
		for i, v := range r {
			if v == want {
				return i
			}
		}
		return -1
	}
	cnAt := idx("GEOSITE,cn,DIRECT")
	geoAt := idx("GEOIP,CN,DIRECT")
	if cnAt < 0 {
		t.Fatalf("缺少 GEOSITE,cn,DIRECT：国内站会全部掉进代理")
	}
	if geoAt < 0 {
		t.Fatalf("缺少 GEOIP,CN,DIRECT：名单漏收的国内域名没有兜底")
	}
	if cnAt > len(r)-1 || geoAt > len(r)-1 {
		t.Fatalf("直连规则排到了兜底之后")
	}
	// cn 必须排在 GEOIP 之前：名单是精确判断，IP 属地是兜底，顺序反了会让名单失效。
	if cnAt > geoAt {
		t.Errorf("GEOSITE,cn(%d) 排在 GEOIP,CN(%d) 之后，名单被属地判断抢先", cnAt, geoAt)
	}
	// 内网直连必须在这两条之前，否则内网地址可能落在代理里。
	if privAt := idx("GEOSITE,private,DIRECT"); privAt < 0 || privAt > cnAt {
		t.Errorf("GEOSITE,private,DIRECT 缺失或排在 cn 之后（%d）", privAt)
	}
	// 直连白名单整套已删除，不能复活。
	for _, v := range r {
		if strings.HasPrefix(v, "RULE-SET,ok") {
			t.Errorf("仍有 %s：直连白名单已删除", v)
		}
	}
}

// 四个池必须排在 failed 与兜底之前。
// 它们在国内基本连不通，先试直连只会让用户多等十几秒。
func TestPoolsBeforeFallback(t *testing.T) {
	r := buildRules()
	idx := func(want string) int {
		for i, v := range r {
			if v == want {
				return i
			}
		}
		return -1
	}
	failAt := idx("RULE-SET,failed," + accGroup)
	matchAt := idx("MATCH," + accGroup)
	if failAt < 0 || matchAt < 0 {
		t.Fatalf("failed=%d match=%d，规则链结构不对", failAt, matchAt)
	}
	for _, want := range []string{
		"GEOSITE,telegram," + accGroup,
		"GEOSITE,youtube," + accGroup,
		"GEOSITE,google," + accGroup,
	} {
		at := idx(want)
		if at < 0 {
			t.Errorf("缺少 %s", want)
			continue
		}
		if at > failAt {
			t.Errorf("%s（%d）排在 failed（%d）之后，会被 dynamic 集合抢先", want, at, failAt)
		}
	}
	// 最前面两条是 QUIC 拦截（UDP 443/8443），之后第一条分流规则必须是 github。
	// 这里既保住“国外站先于 failed”的原意，也不把预置的协议层拦截误判成插队。
	const quicPrelude = 2
	if len(githubRules) > 0 && len(r) > quicPrelude && r[quicPrelude] != githubRules[0] {
		t.Errorf("GitHub 规则不在 QUIC 拦截之后的首位：r[%d]=%q", quicPrelude, r[quicPrelude])
	}
	// failed 必须排在兜底之前，否则判出的坏域名永远轮不到转代理
	if failAt > matchAt {
		t.Fatalf("failed(%d) 排在兜底(%d)之后，判出的域名无法转代理", failAt, matchAt)
	}
	// 内网必须直连，不能被兜底之外的代理规则抢走
	if at := idx("GEOSITE,private,DIRECT"); at < 0 || at > matchAt {
		t.Errorf("GEOSITE,private,DIRECT 缺失或位置不对（%d）", at)
	}
}

// 解析上游只能用可信公网 DNS：不能混入"当前网络下发"的路由器/运营商 DNS，
// 也不能退回单一上游。路由器优选插件与运营商递归会把国内 CDN 解析到
// 海外接入点，正是抖音故障的来源；单上游挂掉则会让全部解析一起失败。
func TestCNDNSIsPublic(t *testing.T) {
	got := cnDNS()
	if len(got) < 3 {
		t.Fatalf("cnDNS 至少 3 条冗余（分属不同运营商），实际 %v", got)
	}
	banned := map[string]bool{
		"114.114.114.114": true, // 运营商递归，CDN 调度不准
		"192.168.1.1":     true, // 路由器，常带优选/加速插件
	}
	seen := map[string]bool{}
	for _, a := range got {
		if seen[a] {
			t.Errorf("cnDNS 有重复上游 %s", a)
		}
		seen[a] = true
		if banned[a] {
			t.Errorf("cnDNS 含本网/运营商上游 %s", a)
		}
		if !isPublicIPv4(a) {
			t.Errorf("cnDNS 含非公网单播地址 %s", a)
		}
	}
	// 解析链只有这一份：dnsUpstreams 必须与 cnDNS 完全同源，不得再混本网 DNS
	up := dnsUpstreams()
	if len(up) != len(got) {
		t.Fatalf("dnsUpstreams 应与 cnDNS 同源，实际 %v vs %v", up, got)
	}
	for i := range up {
		if up[i] != got[i] {
			t.Fatalf("dnsUpstreams[%d]=%s 与 cnDNS[%d]=%s 不一致", i, up[i], i, got[i])
		}
	}
}

// isPublicIPv4 判断是否为公网单播 IPv4：排除回环、私网、链路本地、组播与保留段。
func isPublicIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	n := [4]int{}
	for i, p := range parts {
		if p == "" || len(p) > 3 {
			return false
		}
		v := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
			v = v*10 + int(c-'0')
		}
		if v > 255 {
			return false
		}
		n[i] = v
	}
	switch {
	case n[0] == 0 || n[0] == 10 || n[0] == 127:
		return false
	case n[0] == 172 && n[1] >= 16 && n[1] <= 31:
		return false
	case n[0] == 192 && n[1] == 168:
		return false
	case n[0] == 169 && n[1] == 254:
		return false
	case n[0] >= 224:
		return false
	}
	return true
}

// 池内节点是 HTTP 出站、udp=false，QUIC 只能被拒绝后回落 TCP。
// 这两条必须存在，且必须排在所有代理规则之前，否则 UDP/443 又会被直连黑洞吞掉。
func TestBuildRulesRejectsQUICFirst(t *testing.T) {
	r := buildRules()
	wants := []string{
		"AND,((NETWORK,udp),(DST-PORT,443)),REJECT",
		"AND,((NETWORK,udp),(DST-PORT,8443)),REJECT",
	}
	proxyAt := -1
	for i, v := range r {
		if strings.Contains(v, ","+accGroup) {
			proxyAt = i
			break
		}
	}
	if proxyAt < 0 {
		t.Fatalf("规则链里没有代理组规则：%v", r)
	}
	for _, want := range wants {
		at := -1
		for i, v := range r {
			if v == want {
				at = i
				break
			}
		}
		if at < 0 {
			t.Fatalf("缺少 QUIC 拦截规则 %q", want)
		}
		if at > proxyAt {
			t.Fatalf("QUIC 拦截规则 %q 排在代理规则之后（%d > %d）", want, at, proxyAt)
		}
	}
}
