package main

// 采样门控判据：用户要求"只在 Wi-Fi 下采样"，这里把各种情形钉死。
// 关键是第 3 条：仅 Wi-Fi 模式下，即使插着电、即使预算充足，移动数据也不采——
// 采样是真下载，花的是用户的话费，不能因为"反正充着电"就被放开。
//
// 话费约束只剩一条：每日移动采样额度（Day）。没有月度上限，
// Wi-Fi 既不记账也不受这条额度约束。
//
// 唯一例外是"移动换血"：仅 Wi-Fi 模式下每天两批，只为让池外新节点拿到第一个样本。
// 它是 sampleQuota 的一个额度项，不再是并列的第二个入口。

import "testing"

func TestBwGateRule(t *testing.T) {
	const plenty = int64(1) << 40
	cases := []struct {
		name     string
		net      string
		charge   bool
		bwOn     bool
		wifiOnly bool
		q        sampleQuota
		want     quotaKind
	}{
		{"Wi-Fi 允许", "wifi", false, true, true, sampleQuota{plenty, 0}, quotaNormal},
		{"关闭采样一律不采", "wifi", true, false, true, sampleQuota{plenty, 2}, quotaDenied},
		{"仅WiFi下移动数据不采（即使充电）", "cell", true, true, true, sampleQuota{plenty, 0}, quotaDenied},
		{"仅WiFi下断网不采", "none", true, true, true, sampleQuota{plenty, 0}, quotaDenied},
		{"仅WiFi下换血额度放行", "cell", true, true, true, sampleQuota{plenty, 2}, quotaRefresh},
		{"放开后移动数据+充电可采", "cell", true, true, false, sampleQuota{plenty, 0}, quotaNormal},
		{"放开后移动数据+未充电不采", "cell", false, true, false, sampleQuota{plenty, 2}, quotaDenied},
		{"放开后移动数据日额度耗尽不采", "cell", true, true, false, sampleQuota{0, 2}, quotaDenied},
		// 额度只约束移动数据：Wi-Fi 不花话费，日额度用完也照常采样。
		{"Wi-Fi 且今日额度用完仍可采", "wifi", false, true, true, sampleQuota{0, 0}, quotaNormal},
		{"移动数据日额度耗尽不采", "cell", true, true, false, sampleQuota{0, 2}, quotaDenied},
	}
	for _, c := range cases {
		st := powerState{Net: c.net, Charge: c.charge, Screen: true}
		got, why := bwGateRule(st, c.bwOn, c.wifiOnly, c.q)
		if got != c.want {
			t.Fatalf("%s: 期望 %v，实际 %v（理由=%q）", c.name, c.want, got, why)
		}
		if got == quotaDenied && why == "" {
			t.Fatalf("%s: 不允许时必须给出理由", c.name)
		}
	}
}
