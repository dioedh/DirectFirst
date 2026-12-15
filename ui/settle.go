package main

// 排名收敛层。
//
// 重新测速会算出一份"证据排名"（assignPools）。这份排名是否立刻替换当前
// 排名，由追快模式决定：
//
//   fast=true  逐轮跟随：证据排名一变就采纳，谁快用谁。
//   fast=false 稳定优先：当前首位仍有效时，新的首位必须"明显更强"才换——
//              覆盖站数更多，或平均吞吐高出 50% 且连续两拍（routeGuard 30s
//              一拍，即 60 秒）都成立；当前首位失效（不在候选里、没有新鲜
//              覆盖）则立即采纳。
//
// 手动动作（全量测速、一键重拉、池内测速、点线路切出口）不受这层限制，
// 用户点了就按最新结果立即下发，同时清空挑战计数。
//
// 收敛只决定"换不换"，不重新算排名：证据排名的口径仍只有 assignPools 一处。

import "sync"

const (
	// settleRatioNum/Den 稳定优先下的吞吐领先门槛：50%。
	settleRatioNum = 3
	settleRatioDen = 2
	// settleTicks 挑战者要连续领先的轮数（routeGuard 30 秒一拍）。
	settleTicks = 2
)

// settleState 追快关闭时的连续领先计数。只认"当前首位没变、且候选首位
// 每拍都达到明显更强"，不锁死挑战者名字：两条都比当前快时轮流领先，
// 也应该按更强的换过去，而不是永远保一条明显更慢的线。
type settleState struct {
	mu     sync.Mutex
	cur    string
	streak int
}

var autoSettle settleState

// clear 清空挑战计数。
func (s *settleState) clear() {
	s.mu.Lock()
	s.cur, s.streak = "", 0
	s.mu.Unlock()
}

// rowOf 在冻结读数里找一只节点的行；找不到说明它已不在候选内。
func rowOf(rows []rankRow, n string) (rankRow, bool) {
	for _, r := range rows {
		if r.N == n {
			return r, true
		}
	}
	return rankRow{}, false
}

// settlePools 在"当前排名"与"证据排名"之间做一次收敛。
//
// 返回 (要下发的排名, 是否发生变化)。第二个返回值为 false 时调用方必须
// 原样保留当前排名、不落盘也不重建出口组。
func settlePools(cur, cand Pools, fast bool, st *settleState) (Pools, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if len(cand.Rank) == 0 {
		// 没有可用排名（零样本或候选不足一半），assignPools 已经选择不动，
		// 这里也不该把池清空。
		st.cur, st.streak = "", 0
		return cur, false
	}
	if fast || len(cur.Rank) == 0 {
		st.cur, st.streak = "", 0
		return cand, true
	}

	curTop, candTop := cur.Rank[0], cand.Rank[0]
	if curTop == candTop {
		// 首位没变，下面几位的覆盖/吞吐刷新可以直接采纳：出口不会因此换线。
		st.cur, st.streak = "", 0
		return cand, true
	}

	curRow, ok := rowOf(cand.Rows, curTop)
	if !ok || curRow.Bps <= 0 {
		// 当前首位已经不在候选内：死了、过期了、或不在当前配置里。
		// 这类情况不能继续保它，立即采纳证据排名。
		st.cur, st.streak = "", 0
		return cand, true
	}
	topRow := cand.Rows[0]

	if topRow.Cov > curRow.Cov {
		// 多覆盖一个站是量级差距，值得断一次长连接。
		st.cur, st.streak = "", 0
		return cand, true
	}
	if topRow.Cov == curRow.Cov &&
		topRow.Bps >= curRow.Bps*settleRatioNum/settleRatioDen {
		if st.cur != curTop {
			st.cur, st.streak = curTop, 0
		}
		st.streak++
		if st.streak >= settleTicks {
			st.cur, st.streak = "", 0
			return cand, true
		}
		return cur, false
	}

	// 要么吞吐没到 50%，要么覆盖还少一站：维持当前首位。
	st.cur, st.streak = "", 0
	return cur, false
}
