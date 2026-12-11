package main

// 采样流量预算。
//
// 主动测速必须真下载，每次都算在用户的流量里。这里同时记三笔账：
//   - 本月总量：页面明示"这个月模块自己用了多少"；
//   - 本月移动量：硬性限额，移动数据是话费；
//   - 今日总量：原来只有"月移动额度"，Wi-Fi 下没有任何上限，
//     理论上一天能刷掉 500MB 以上。日额度把"上限"变成一个可预期的数字，
//     不管是 Wi-Fi 还是移动数据，超了就当天停主动采样，只保留被动观测。
//
// 换月 / 换日各自清零，互不累积。

import (
	"sync"
	"time"
)

type budgetDoc struct {
	Month    string `json:"m"`
	Bytes    int64  `json:"b"`  // 本月采样总流量（含 Wi-Fi，仅展示）
	Mobile   int64  `json:"c"`  // 本月走移动数据的部分（话费账）
	Day      string `json:"d"`  // 记账日，形如 2026-12-07
	DayBytes int64  `json:"db"` // 今日走移动数据的采样量；Wi-Fi 不计
}

var (
	budgetMu sync.Mutex
	budgetD  budgetDoc
)

func budgetLoad() {
	budgetMu.Lock()
	defer budgetMu.Unlock()
	var d budgetDoc
	if err := readJSONFile(pth("bwbudget.json"), &d); err == nil && d.Month != "" {
		budgetD = d
	}
	budgetRollLocked()
}

func budgetSaveLocked() {
	writeJSONFile(pth("bwbudget.json"), budgetD)
}

// budgetRollLocked 换月 / 换日清零（调用方持锁）。
//
// 月和日分别判，不能写成"月变了就整体重置"：跨月那天如果直接把日账清零，
// 当月已有的用量也会被一起抹掉，页面上的"本月用量"会突然归零。
func budgetRollLocked() {
	// 必须按设备本地时区（CST）滚，不能用裸 time.Now()：
	// Android 上 Go 的 time.Local 通常是 UTC，跨日会晚 8 小时，
	// 日额度被前一天的数据顶满，采样门禁长期停在 tight 档。
	now := time.Now().In(cstZone)
	m, d := now.Format("2006-01"), now.Format("2006-01-02")

	if budgetD.Month != m {
		budgetD.Month = m
		budgetD.Bytes = 0
		budgetD.Mobile = 0
	}
	if budgetD.Day != d {
		budgetD.Day = d
		budgetD.DayBytes = 0
	}
	budgetSaveLocked()
}

// remain 还差多少到上限（不会返回负数）。
func remain(used, cap int64) int64 {
	if left := cap - used; left > 0 {
		return left
	}
	return 0
}

// budgetDayLeft 今天还剩多少移动采样额度（字节）。只统计移动数据下的采样，
// Wi-Fi 采样不占这个额度，也不设月度上限——话费约束就这一条。
func budgetDayLeft() int64 {
	budgetMu.Lock()
	defer budgetMu.Unlock()
	budgetRollLocked()
	return remain(budgetD.DayBytes, budgetDailyCap)
}

// budgetDayTight 主动采样是否该降到"只跑前两层"。
//
// 额度是话费账，只约束移动数据；Wi-Fi 不要钱，既不记账也不降档。
// 判定集中在这里，调用方只问结果、不再自己判网络——否则每个调用点
// 都要重复一次"现在是不是 Wi-Fi"，漏一处就是一处口径错。
func budgetDayTight() bool {
	if powerNow().Net == "wifi" {
		return false
	}
	return budgetDayLeft() < budgetDailyCap/5
}

// budgetStat 给页面用：本月 / 今日 / 移动 的用量与额度（KB、MB）。
//
// 注意这里已经持着 budgetMu，只能调 *Locked / 纯函数，不能再调
// budgetDayLeft()——它会再加一次锁，sync.Mutex 不可重入，
// 一调就把整个 /api/state 卡死。
func budgetStat() map[string]interface{} {
	budgetMu.Lock()
	defer budgetMu.Unlock()
	budgetRollLocked()
	return map[string]interface{}{
		"kb":      budgetD.Bytes / 1024, // 本月总采样（含 Wi-Fi，仅诊断用）
		"daykb":   budgetD.DayBytes / 1024,
		"dleftkb": remain(budgetD.DayBytes, budgetDailyCap) / 1024,
		"dcapmb":  budgetDailyCap >> 20,
	}
}
