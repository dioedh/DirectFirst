package main

import (
	"strings"
	"testing"
)

// withSiteOn 临时改写分站开关，测试结束后恢复。
func withSiteOn(t *testing.T, m map[string]bool) {
	t.Helper()
	setMu.Lock()
	old := setD
	setD = settingsDoc{SiteOn: m}
	setMu.Unlock()
	t.Cleanup(func() {
		setMu.Lock()
		setD = old
		setMu.Unlock()
	})
}

// 缺键必须按开启：老配置升级后行为不能变。
func TestSiteOnDefaultsOpen(t *testing.T) {
	withSiteOn(t, nil)
	all := siteOnMap()
	for _, k := range siteOnKeys {
		if !all[k] {
			t.Fatalf("%s 缺键时应为开启", k)
		}
	}
	if n := siteEnabledCount(); n != len(siteOnKeys) {
		t.Fatalf("缺键时开启数应为 %d，实际 %d", len(siteOnKeys), n)
	}
}

// 关掉 GitHub：GitHub 族规则必须整族改直连，其余站仍进代理组。
func TestBuildRulesGithubOff(t *testing.T) {
	withSiteOn(t, map[string]bool{"gh": false})
	rules := buildRules()

	var ghProxy, ghDirect int
	for _, r := range rules {
		if strings.Contains(r, "github") || strings.Contains(r, "ghcr.io") ||
			strings.Contains(r, "140.82.112") || strings.Contains(r, "192.30.252") {
			if strings.Contains(r, ","+accGroup) {
				ghProxy++
			} else {
				ghDirect++
			}
		}
	}
	if ghProxy != 0 {
		t.Fatalf("GitHub 关了还有 %d 条规则走向代理组", ghProxy)
	}
	if ghDirect < 5 {
		t.Fatalf("GitHub 直连规则只有 %d 条，域名与 IP 段应整族覆盖", ghDirect)
	}

	found := false
	for _, r := range rules {
		if r == "GEOSITE,telegram,"+accGroup {
			found = true
		}
	}
	if !found {
		t.Fatal("关 GitHub 不应影响 Telegram 规则")
	}
}

// 关掉 Telegram：三条 IP-CIDR 也要一起直连，不能留下"域名直连、IP 仍进代理"。
func TestBuildRulesTelegramOffCoversIP(t *testing.T) {
	withSiteOn(t, map[string]bool{"tg": false})
	rules := buildRules()

	for _, r := range rules {
		if strings.Contains(r, "91.108.") || strings.Contains(r, "149.154.160") ||
			strings.Contains(r, "95.161.76") {
			if strings.Contains(r, ","+accGroup) {
				t.Fatalf("TG 关了但 IP 段仍进代理组：%s", r)
			}
		}
	}
}

// 四站全关：所有基线站规则都必须是直连，且不能有漏网的代理组规则混进来。
func TestBuildRulesAllOff(t *testing.T) {
	withSiteOn(t, map[string]bool{"tg": false, "gg": false, "gh": false})
	rules := buildRules()

	for _, r := range rules {
		if !strings.HasPrefix(r, "GEOSITE,private") &&
			!strings.HasPrefix(r, "GEOSITE,cn") &&
			!strings.HasPrefix(r, "GEOIP,CN") &&
			!strings.HasPrefix(r, "MATCH") &&
			!strings.HasPrefix(r, "RULE-SET,failed") &&
			strings.Contains(r, "GEOSITE,") &&
			strings.Contains(r, ","+accGroup) {
			t.Fatalf("四站全关后这条仍走代理：%s", r)
		}
	}
	last := rules[len(rules)-1]
	if last != "MATCH,"+accGroup {
		t.Fatalf("兜底规则应保持 MATCH,%s，实际 %s", accGroup, last)
	}
}

// 关掉的站 DNS 必须跟规则一起直连：只改规则不改解析，等于关了还占着代理。
func TestNamePolicyFollowsSwitch(t *testing.T) {
	withSiteOn(t, map[string]bool{"tg": false})
	pol := namePolicy()

	tg := strings.Join(pol["geosite:telegram"].([]string), ",")
	if tg != strings.Join(cnDNS(), ",") {
		t.Fatalf("TG 关了 DNS 仍走代理侧上游：%s", tg)
	}
	for _, d := range []string{"+.telesco.pe", "+.telegram.org", "+.t.me"} {
		if strings.Join(pol[d].([]string), ",") != strings.Join(cnDNS(), ",") {
			t.Fatalf("TG 关了 %s 的 DNS 仍是代理上游", d)
		}
	}
	// 没关的站不受影响
	gg := strings.Join(pol["geosite:google"].([]string), ",")
	if gg == strings.Join(cnDNS(), ",") {
		t.Fatal("只关了 TG，Google 的 DNS 不该变")
	}
}

// 池表排序只按开启的站算：关掉的站不承载流量，不能拿它的可达数当权重。
func TestAssignPoolsIgnoresDisabledSite(t *testing.T) {
	withSiteOn(t, map[string]bool{"gh": false})

	// a：TG/GG 可达且有吞吐 —— 关掉 GH 后应只在开启站里算 2 站。
	// 名字必须与其它用例错开：speed 表是进程级全局，同名会串样本。
	const a = "n1901"
	for _, s := range poolStations {
		speedSetReach(a, s, 0)
	}
	setSite(a, siteTG, 100<<10)
	setSite(a, siteGG, 100<<10)

	st := statSites(speedSnapshot(), a, siteOnMap())
	if st.Reach != 2 {
		t.Fatalf("只算开启站应得 2，实际 %d", st.Reach)
	}
	// 页面口径仍按四站
	if got := statOf(speedSnapshot(), a).Reach; got != 2 {
		t.Fatalf("四站全算应为 2，实际 %d", got)
	}
}
