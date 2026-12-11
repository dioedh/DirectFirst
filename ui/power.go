package main

// 设备状态与功耗档位。
//
// 采样是模块最大的流量与射频开销来源，"要不要采"取决于两件事：
// 现在是不是在花用户的移动流量、屏幕是不是亮着。两者都能用零成本的
// sysfs 读取判断，不必每秒去 dumpsys：
//
//   - Wi-Fi 是否有链路：/sys/class/net/wlan0/carrier
//   - 屏幕：/sys/class/backlight/*/brightness（0 = 灭屏）
//   - 充电：/sys/class/power_supply/battery/status
//
// 只有 backlight 读不到时才退回 dumpsys power（几十毫秒，一分钟一次可忽略）。
// 判不出来时一律按"亮屏、Wi-Fi"处理：宁可多测，也不要把检测停在一个读不到
// 状态的机型上——那会让排序长期没有数据。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	powerTTL = 55 * time.Second
	// 移动数据下的日采样上限：唯一的话费约束，只对移动数据生效。
	//
	// 用户的钱是按移动流量算的，Wi-Fi 不要钱。把 Wi-Fi 采样也记进日账，
	// 会让池子在自家网络里先停采，与本意相反。
	// 这个数字和 bwCandidates 的四层刷新周期配套算出来：
	// 15min + 30min×5 + 2h×4 + 6h×20 ≈ 19.3 次/小时 × 192KB ≈ 89MB/天，
	// 留余量取 100MB。关键是"期望用量必须低于上限"：否则额度每天都被打满，
	// 然后大半天停采，档位退化成折算值。
	// Wi-Fi 下不降档：预算由宽带带宽和手机发热兜底，不靠这个数。
	budgetDailyCap = 100 << 20
)

// sampleQuota 是采样门禁需要的全部额度，一个结构体就是门禁的全部依据。
//
// Day 是"今天移动数据还能花多少"：这是话费侧唯一的硬顶，不再设月度上限。
// Refresh 是"移动换血"批次数：仅 Wi‑Fi 模式下唯一允许的移动采样通道，
// 按批扣、不按任务扣。以前它是门禁之外的一组计数器加一个并列入口，
// 于是"能不能采"有两个答案；现在它只是这个结构里的第二个额度。
type sampleQuota struct {
	Day     int64 // 今日剩余移动采样额度（字节）
	Refresh int   // 今日剩余移动换血批次数
}

// quotaKind 一次放行的依据。判据只回答"凭什么放"，扣减由调用方按 kind 做。
type quotaKind int

const (
	quotaDenied  quotaKind = iota // 不允许
	quotaNormal                   // 常规额度或无条件放行
	quotaRefresh                  // 靠移动换血额度放行，须扣一批
)

type powerState struct {
	Net    string // "wifi" / "cell" / "none"
	Screen bool
	Charge bool
	At     time.Time
}

var (
	powerMu sync.Mutex
	powerC  powerState
)

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// netKind 判断当前承载流量的物理网络。
//
// 不能用 `ip route show default`：Android 是按网络分路由表的
// （default ... table wlan0 / table rmnet_data2 各一份），
// 主表里往往根本没有 default，查到的结果不可靠。
// 直接看网卡的 carrier 更准：Wi-Fi 连着就是 wifi，否则看移动数据链路。
func netKind() string {
	if readTrim("/sys/class/net/wlan0/carrier") == "1" {
		return "wifi"
	}
	for i := 0; i < 4; i++ {
		if readTrim(fmt.Sprintf("/sys/class/net/rmnet_data%d/carrier", i)) == "1" {
			return "cell"
		}
	}
	return "none"
}

// screenOn 读背光亮度判断亮灭屏。
// 目录名随机型变化（panel0-backlight / lcd-backlight），用通配匹配；
// 都读不到才退回 dumpsys。
func screenOn() bool {
	ms, _ := filepath.Glob("/sys/class/backlight/*/brightness")
	for _, p := range ms {
		if v := readTrim(p); v != "" {
			return v != "0"
		}
	}
	out, err := exec.Command("/system/bin/dumpsys", "power").Output()
	if err != nil {
		return true
	}
	return strings.Contains(string(out), "mWakefulness=Awake")
}

func charging() bool {
	s := readTrim("/sys/class/power_supply/battery/status")
	return s == "Charging" || s == "Full"
}

func powerRefresh() powerState {
	st := powerState{Net: netKind(), Screen: screenOn(), Charge: charging(), At: time.Now()}
	powerMu.Lock()
	powerC = st
	powerMu.Unlock()
	return st
}

func powerNow() powerState {
	powerMu.Lock()
	st := powerC
	powerMu.Unlock()
	if st.At.IsZero() || time.Since(st.At) > powerTTL {
		return powerRefresh()
	}
	return st
}

// saverTier 是否进入省电档（灭屏）。省电档只降检查频率，不停功能：
// 池子缺员、线路坏了这些事仍然要被发现，只是晚几十秒。
func saverTier() bool { return !powerNow().Screen }

// tickDur 按档位放大轮询间隔。
// 底数保持原节奏（亮屏 2 秒），灭屏时拉到 30 秒：
// 一天 4 万多次唤醒就是这么省下来的，而熄屏时用户本来就不在看。
func tickDur(base time.Duration) time.Duration {
	if !saverTier() {
		return base
	}
	if base < 30*time.Second {
		return 30 * time.Second
	}
	return base
}

// bwGate 主动采样的唯一门控：允许与否，以及为什么不允许。
//
// 以前 bwAllowed 与 bwHoldReason 各写一遍同样的条件，改一条规则要改两处，
// 漏一处就会出现"页面写着在采、实际没采"。收敛成一个函数后，判据只有一份。
//
// 顺序即优先级：
//  1. 用户关掉了采样；
//  2. Wi-Fi 直接放行 —— 不花话费，额度只该管移动数据；
//  3. 仅 Wi-Fi 模式且当前不是 Wi-Fi —— 充电也不放宽，流量是用户的话费；
//  4. 移动数据且没充电（仅在用户主动关掉"仅 Wi-Fi"后才会走到这里）；
//  5. 移动采样预算用完。
//
// bwGateRule 是纯判据，不读全局、不碰设备，各种组合可完整单测。
// 返回放行依据而不是 bool：调用方据此决定要不要扣换血额度。
func bwGateRule(st powerState, bwOn, wifiOnly bool, q sampleQuota) (quotaKind, string) {
	if !bwOn {
		return quotaDenied, "已手动关闭"
	}
	// Wi-Fi 不花话费：只受总开关约束。额度是"一天最多花多少流量"的硬顶，
	// 只在移动数据下生效——在 Wi-Fi 下按额度卡采样，等于拿用户的宽带当话费省，
	// 还会让池子在自家网络里反而不更新（现场就是日额度用尽后采样全停）。
	if st.Net == "wifi" {
		return quotaNormal, ""
	}
	// 仅 Wi-Fi：唯一可突破的是"移动换血"。它是用户约束的一部分，所以额度很窄——
	// 每天两批，只为让池外新节点拿到第一个样本，不至于让池子彻底僵化。
	if wifiOnly {
		if q.Refresh > 0 {
			return quotaRefresh, ""
		}
		return quotaDenied, "仅 Wi-Fi 采样（移动换血额度今日已用完）"
	}
	if st.Net == "cell" && !st.Charge {
		return quotaDenied, "移动数据，待 Wi-Fi 或充电"
	}
	// 走到这里一定是移动数据（Wi-Fi 已在上面直接放行）：只剩每日额度这一条。
	if q.Day <= 0 {
		return quotaDenied, "今日移动采样额度已用完"
	}
	return quotaNormal, ""
}

// refreshDayLimit 移动数据下每天允许的"换血批次"数，即 sampleQuota.Refresh 的上限。
//
// 为什么需要它：仅 Wi-Fi 采样是用户对流量话费的约束，不能整体放宽；但池子
// 长期不换血会僵化——池外新节点永远拿不到第一个样本，进不了池，用户看到
// 的就是"池子一直没更新"。所以留一条极窄通道：每天两批、每批最多 4 条，
// 约 3MB/天，只在有池外新节点时才用。
const refreshDayLimit = 2

var (
	refreshMu   sync.Mutex
	refreshDay  string
	refreshUsed int
)

// refreshQuotaLeft 今日剩余换血批次数，按自然日重置。它就是 sampleQuota.Refresh。
func refreshQuotaLeft() int {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	// 换血批次按 CST 自然日重置，不能走 UTC（会晚 8 小时，跨日不重置）。
	d := time.Now().In(cstZone).Format("2006-01-02")
	if refreshDay != d {
		refreshDay, refreshUsed = d, 0
	}
	return refreshDayLimit - refreshUsed
}

func refreshQuotaTake() bool {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	d := time.Now().In(cstZone).Format("2006-01-02")
	if refreshDay != d {
		refreshDay, refreshUsed = d, 0
	}
	if refreshUsed >= refreshDayLimit {
		return false
	}
	refreshUsed++
	return true
}

// sampleQuotaNow 把三路额度读成一个结构。
func sampleQuotaNow() sampleQuota {
	return sampleQuota{
		Day:     budgetDayLeft(),
		Refresh: refreshQuotaLeft(),
	}
}

// bwGate 展示用门禁：允许与否、为什么不允许。不扣任何额度。
func bwGate() (bool, string) {
	k, why := bwGateRule(powerNow(), bwEnabled(), bwWifiOnly(), sampleQuotaNow())
	return k != quotaDenied, why
}

// bwAcquire 批入口准入：按判据放行，靠换血额度放行时当场扣一批。
//
// 一次批只调一次：按任务调会把额度按任务重复扣，一天两批会变成一天八批。
func bwAcquire() (bool, string) {
	k, why := bwGateRule(powerNow(), bwEnabled(), bwWifiOnly(), sampleQuotaNow())
	switch k {
	case quotaDenied:
		return false, why
	case quotaRefresh:
		if !refreshQuotaTake() {
			return false, "移动换血额度已用完（每天 2 批）"
		}
	}
	return true, ""
}

// bwAllowed 主动采样是否允许。
func bwAllowed() bool {
	ok, _ := bwGate()
	return ok
}

// bwHoldReason 给人看的一句话：为什么现在不采。
func bwHoldReason() string {
	_, why := bwGate()
	return why
}

// powerStat 给页面用的一档状态。
func powerStat() map[string]interface{} {
	st := powerNow()
	return map[string]interface{}{
		"screen": st.Screen,
		"charge": st.Charge,
		"saver":  saverTier(),
	}
}
