package main

// 站点权重与页面短标。
//
// 这里只剩两个纯展示用的常量：旧的综合评分（scoreMinSites / scoreUsable /
// scoreStale / nodeScore / siteScoreOf / poolAdmit / betterScore / betterNode /
// sortByScore / rankPool / stationReps / orderWithReps）已整段删除。
// 现行排名只有两档：覆盖站数 → 覆盖站平均吞吐（见 pools5.go 的 rankLess）。

// siteWeight 站点权重，下标与 siteYT…siteGH 对齐；www 为 0。
var siteWeight = [siteN]float64{0.20, 0.30, 0.40, 0.0, 0.10}

// repLabel 代表位在页面上的短标。
var repLabel = map[int]string{siteTG: "TG", siteGG: "GG", siteYT: "YT", siteGH: "GH"}
