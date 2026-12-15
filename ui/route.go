package main

// ============================================================================
// 出口状态
//
// 换线已不在内核侧发生：出口组是 select，不做健康探测、不自行换线。
// 这里只保留两件事——把当前出口状态给页面看、以及给出口状态打静默日志。
// ============================================================================

import (
	"os"
	"time"
)

// disabledNow 总开关：存在 disabled 文件就整体停手。
// 标记文件必须与 guard.sh、toggle 写入的位置一致（run/disabled）。
// 旧位置 dataDir/disabled 从来没人写，查它等于永远查到"开着"，
// 关闭态下 routeGuard 会照旧插手重排与下发，与 guard 的清空规则互相打架。
func disabledNow() bool {
	_, err := os.Stat(disabledF)
	return err == nil
}

// routeGuard 轻量守卫：每 30 秒按最新证据重排一次。
// 只按排序收敛，不做判死、不主动踢线；要不要换首位由追快模式决定
// （见 settlePools）：关着时只保当前线，明显更强才切。
func routeGuard() {
	for {
		time.Sleep(30 * time.Second)
		if disabledNow() {
			continue
		}
		reloadPoolsAuto()
	}
}

// routeState 给页面用：当前出口、固定、多久前换过线。
func routeState() map[string]interface{} {
	p := loadPools()
	now := groupNow(accGroup)
	return map[string]interface{}{
		"group":  accGroup,
		"now":    now,
		"sw_age": sinceReload().Seconds(),
		"total":  len(p.Rank),
		"first":  len(poolFirst(&p)),
	}
}

// probeSite 单站探测适配层：只读样本层结论。>0 表示该站有吞吐，-1 表示不通。
func probeSite(n string, s int) int {
	if siteBps(n, s) > 0 {
		return 1
	}
	return -1
}
