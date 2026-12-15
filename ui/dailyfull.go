package main

import (
	"sync/atomic"
	"time"
)

// 每日静默全量：只在凌晨窗口、WiFi 承载、屏幕熄灭时启动一轮完整矩阵。
//
// 启动后不因亮屏或超出窗口中止——一旦开始就按完整一轮跑完。中途真正断网
// 这类外部故障由 matrixSane 在写结论前拦下，不会污染池表，也不会把可用池清空。

const (
	fullWinStart = 2 // 02:00
	fullWinEnd   = 5 // 05:00（左闭右开）
	fullEvery    = 24 * time.Hour
	fullTick     = time.Minute
	fullMinPass  = 3 // 一轮至少这么多条可达，结果才算可信
)

// fullBusy 全量进行中：期间冻结池恢复与配置重建、暂停增量补测，
// 避免测速和重排互相踩，或把正在用的池子在测速中途改掉。
var fullBusy atomic.Bool

func fullBusyNow() bool { return fullBusy.Load() }

// fullWindow 当前是否落在凌晨窗口。
func fullWindow(t time.Time) bool {
	h := t.Hour()
	return h >= fullWinStart && h < fullWinEnd
}

// fullDue 距上次成功全量是否已满 24 小时；从未跑过视为到期。
// 失败不记时间：否则一次失败要白等满一天。
func fullDue(last string, now time.Time) bool {
	if last == "" {
		return true
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", last, cstZone)
	if err != nil {
		return true
	}
	return now.Sub(t) >= fullEvery
}

// mxIsRunning 是否有测速在跑（全量、重拉并全量、手动重测共用一把闸门）。
// 手动优先级更高，每日全量给它让路。
func mxIsRunning() bool { return mxActive() }

// dailyFullLoop 每分钟检查一次触发条件。四个条件必须同时成立：
// 凌晨窗口、WiFi 承载、屏幕熄灭、距上次成功满 24 小时；另有"无矩阵在跑"。
// 不满足就什么都不做，等下一分钟，绝不用移动数据跑。
func dailyFullLoop() {
	t := time.NewTicker(fullTick)
	defer t.Stop()
	for range t.C {
		// 总开关或"每日全量"逐项开关关掉时，连条件判断都不做：
		// 每分钟醒一次只读一个布尔，但日志与窗口检查没必要再跑。
		if disabledNow() || !flowItem("full") || mxIsRunning() || fullBusyNow() {
			continue
		}
		now := time.Now()
		if !fullWindow(now) {
			continue
		}
		st := powerNow()
		if st.Net != "wifi" || st.Screen {
			continue
		}
		if !fullDue(loadStore().LastFull, now) {
			continue
		}
		fullBusy.Store(true)
		logf("daily-full: start")
		go dailyFullRun()
	}
}

func dailyFullRun() {
	defer fullBusy.Store(false)
	t0 := time.Now()
	if _, err := applyMatrixGuarded(true); err != nil {
		// 不记 LastFull：本轮失败或结果不可信，下一个窗口内会再试。
		logf("daily-full: 放弃本轮：%v", err)
		return
	}
	storeApply(func(dst *Store) { dst.LastFull = ts("2006-01-02 15:04:05") })
	logf("daily-full: done %s", time.Since(t0).Round(time.Second))
}
