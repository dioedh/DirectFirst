package main

// 站点常量与探测目标。
//
// 延迟健康表已整份删除：没有"某站延迟多少"的记录、没有历史延迟、
// 没有写入时刻、没有丢包率、没有健康表持久化。
// 一条线在某站是否可用，只看吞吐样本（speed.go 的 Real 列）。

const (
	siteYT = iota
	siteGG
	siteTG
	siteWW
	siteGH
	siteN
)

var siteKey = [siteN]string{"yt", "gg", "tg", "www", "gh"}

// siteTargets 每站的探测目标链，按"轻→重"排序，供出口巡护的单站通断探测使用。
var siteTargets = [siteN][]string{
	{urlYT, urlYTAlt},
	{urlGGAlt, urlGGSpeed, urlGGImg},
	{urlTGAlt, urlTGCore, urlTG},
	{urlWWWAlt, urlWWW},
	{urlGH, urlGHAlt},
}
