package main

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// 测速轨迹：页面"最近动态"的唯一数据源。
//
// 以前页面读的 rvlog 后端根本没返回，测速时页面上永远"暂无动态"——
// 不知道在测哪条、测到第几个、结果是好是坏。现在预筛、活线门、逐条实测、
// 池表重排每个阶段都往这个环形缓冲写一条，页面直接照最新几条显示。
const mxLogCap = 24

type mxLogItem struct {
	At  string `json:"at"`
	Msg string `json:"msg"`
}

var mxLogBox struct {
	mu    sync.Mutex
	items []mxLogItem
}

var mxProgress struct {
	run   int32
	done  int32
	total int32
	phase atomic.Value // string：gate 活线门 / test 实测
	cur   atomic.Value // string
}

func mxLogAdd(format string, a ...interface{}) {
	// 必须走 cstZone：裸 time.Now() 在设备上给的是 UTC，页面上"最近动态"
	// 的时间会整整差 8 小时（22:36 的测速显示成 14:36）。
	it := mxLogItem{At: ts("15:04:05"), Msg: fmt.Sprintf(format, a...)}
	mxLogBox.mu.Lock()
	mxLogBox.items = append(mxLogBox.items, it)
	if len(mxLogBox.items) > mxLogCap {
		mxLogBox.items = mxLogBox.items[len(mxLogBox.items)-mxLogCap:]
	}
	mxLogBox.mu.Unlock()
}

// mxLogList 返回按时间正序的副本，页面自己决定显示几条、怎么截断。
func mxLogList() []mxLogItem {
	mxLogBox.mu.Lock()
	defer mxLogBox.mu.Unlock()
	out := make([]mxLogItem, len(mxLogBox.items))
	copy(out, mxLogBox.items)
	return out
}

// mxBegin 进入一个阶段：进度归零、标明总条数与阶段名。
//
// 阶段必须分开计。活线门与实测是同一批候选的两道工序，共用一个计数器会让
// done 越过 total（实测每推一条又加一次），页面上出现 298/282 这种数字。
func mxBegin(total int, phase string) {
	mxProgress.phase.Store(phase)
	atomic.StoreInt32(&mxProgress.run, 1)
	atomic.StoreInt32(&mxProgress.done, 0)
	atomic.StoreInt32(&mxProgress.total, int32(total))
}

// mxEnd 收尾。必须 defer 调用：中途出错也不能把页面永远停在"测速中"。
func mxEnd() {
	atomic.StoreInt32(&mxProgress.run, 0)
}

// mxStep 记一条单节点结果并推进 done。cur 走原子值，页面 5 秒一轮询不会撞锁。
func mxStep(n string, reach int, top int64) {
	mxProgress.cur.Store(n)
	atomic.AddInt32(&mxProgress.done, 1)
	switch {
	case reach <= 0:
		mxLogAdd("%s 不可达", n)
	case top > 0:
		mxLogAdd("%s %d/%d 站 · %s", n, reach, len(poolStations), mxBand(top))
	default:
		mxLogAdd("%s %d/%d 站（无吞吐）", n, reach, len(poolStations))
	}
}

// mxGateStep 记一条活线门结果。这一层是 6 并发 × 3 秒的建连校验，
// 逐条写会把环形缓冲全占满（实测结果才是要看的），所以按 10 条汇总一次，
// "当前在测哪条"由 mxState 的 cur 实时给出。
func mxGateStep(n string, ok bool) {
	mxProgress.cur.Store(n)
	d := atomic.AddInt32(&mxProgress.done, 1)
	if d%10 != 0 {
		return
	}
	mxLogAdd("活线门 %d/%d · 当前 %s", d, atomic.LoadInt32(&mxProgress.total), n)
}

// mxNote 只写一行说明，不推进度：阶段切换、汇总用。
func mxNote(format string, a ...interface{}) { mxLogAdd(format, a...) }

func mxBand(bps int64) string {
	if bps <= 0 {
		return "0"
	}
	if bps >= 1<<20 {
		return fmt.Sprintf("%.1fMB/s", float64(bps)/(1<<20))
	}
	return fmt.Sprintf("%.0fKB/s", float64(bps)/(1<<10))
}

func mxState() map[string]interface{} {
	cur, _ := mxProgress.cur.Load().(string)
	phase, _ := mxProgress.phase.Load().(string)
	return map[string]interface{}{
		"run":   atomic.LoadInt32(&mxProgress.run) == 1,
		"done":  int(atomic.LoadInt32(&mxProgress.done)),
		"total": int(atomic.LoadInt32(&mxProgress.total)),
		"phase": phase,
		"cur":   cur,
	}
}
