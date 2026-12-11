package main

// 三级启动与 fail-open。
//
// 这套东西全部在内核外面：三级启动是"换一份更保守的配置再起"，fail-open 是
// "内核不可用时把劫持拆掉、让流量退回直连"。内核二进制一行都不改，所以从
// GitHub 换新版内核时这套逻辑原样生效，不需要重打任何补丁。
//
// 分工：本文件只写状态文件 run/failopen；真正拆 iptables 的是 guard.sh 的 2 秒循环。
// 两处同时改规则会互相覆盖，所以这里刻意不碰 iptables。

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	coreTierNormal int32 = 0 // 正常配置
	coreTierBackup int32 = 1 // 回退到上次验证过能起的配置
	coreTierMin    int32 = 2 // 最小配置，只有直连

	coreGoodPath = "config.good"
	coreMinPath  = "config.min.yaml"
	failopenPath = "run/failopen"

	// coreProbeTag 是带宽探测实例的标识。探测用的是同一份 mihomo 二进制、但独立
	// -d 目录（bwprobe）起的临时进程，它不在 7892/9090 上服务，也不属于
	// “重复主内核”。按进程名一刀切清理会把它一起杀掉，吞吐采样直接断掉。
	coreProbeTag = "bwprobe"

	// failopenTTL 让标记自带寿命：aeui 若被杀，标记不会把用户永久锁在直连上，
	// guard 到点自动清掉并恢复正常流程。
	failopenTTL   = 600
	coreAliveWait = 4 * time.Second

	// coreRetryDead：内核被判死之后的重新拉起间隔。守护每 20 秒也会自己拉一次，
	// 这里 30 秒是"它没拉到我才补一刀"，不是主力。
	coreRetryDead = 30 * time.Second

	// coreRetryUpgrade：内核活着但还在降级档（tier1/tier2）时，爬回完整配置的
	// 间隔。这个可以慢，因为用户体验只是"有些站走直连",不是断网。
	coreRetryUpgrade = 5 * time.Minute
)

var coreTier atomic.Int32

// minimalConfigTpl 是第三级兜底配置。
//
// 它不引用任何 rule-provider、geosite 文件或代理分组——这三类正是过往把内核
// 弄到拒绝启动的全部原因。没有任何外部依赖，它就解析不失败，于是"内核起不来"
// 这个状态不可达。代价是这一级只有直连，代理全部失效。
//
// DNS 必须是 redir-host 而不是 fake-ip：fake-ip 会把所有域名解析成 198.18.x.x 的
// 假地址，正常配置靠 fake-ip-filter 把国内域名放行回真实 IP，这一级没有那张表，
// 于是连 baidu 都拿到假 IP——实测 tier2 下全站 000。redir-host 直接返回真实地址，
// 不需要任何过滤表，这才配叫"只保证有网"。
const minimalConfigTpl = `mixed-port: 7890
redir-port: 7892
allow-lan: false
mode: rule
log-level: error
external-controller: 127.0.0.1:9090
secret: %s
geoip: true
ipv6: false
dns:
  enable: true
  listen: 127.0.0.1:1053
  ipv6: false
  enhanced-mode: redir-host
  default-nameserver:
    - 223.5.5.5
    - 119.29.29.29
  nameserver:
    - 223.5.5.5
    - 119.29.29.29
proxies: []
proxy-groups: []
rules:
  - MATCH,DIRECT
`

// coreCtrlAlive 用内核自己的控制接口判活。
//
// 不能只看 pid：配置解析失败时进程会起来然后又死，pid 一闪而过；也不能只看
// redir 端口是否监听——那只能说明进程绑上了端口，说明不了它吃下了这份配置。
// 9090 能应答 /version，才代表它真的起来了。
func coreCtrlAlive() bool {
	req, err := http.NewRequest("GET", ctrlBase+"/version", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+ctrlKey)
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// waitCoreAlive 轮询到内核应答为止。4 秒足够：正常内核起完只要 0.3~1 秒，
// 超时说明这份配置它没吃下去。
func waitCoreAlive(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if coreCtrlAlive() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// killCore 停掉主内核，为重起腾位置。
// 只杀主内核：探测实例（bwprobe）是并行的采样进程，重启主内核不该顺带打断它，
// 否则每次重启都要丢掉一轮吞吐样本。
func killCore() {
	out, _ := exec.Command("pgrep", "-x", "mihomo").Output()
	for _, p := range mainCorePids(strings.Fields(string(out))) {
		exec.Command("kill", "-9", p).Run()
	}
	time.Sleep(900 * time.Millisecond)
}

// —— 启动锁 ——
//
// 与 guard.sh 共用同一把锁：run/core.lock 是目录，里面放持锁者 pid。
// 谁 mkdir 成功谁独占启动权，另一方看到目录就退让。
// 这解决的是实测里出现过的双实例：aeui 的 restartCore 和 guard 的 start_core
// 同时起内核，后起的那份 bind 7892 失败、进程却照活，变成"有进程没端口"的空壳。
func coreLockDir() string { return pth("run/core.lock") }

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// 用 /proc 目录判活而不是 syscall.Kill：这是同一套逻辑在 Android 与
	// 主机侧单测（windows）之间唯一能共存的写法，且不会被 pid 复用骗过——
	// 目录存在就说明这个 pid 现在确实有进程。
	_, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid)))
	return err == nil
}

func readPidFile(p string) int {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// coreLockAcquire 抢启动锁。抢不到就退让，不硬排队：
// guard 正在起内核时它 20 秒内会拉起来，aeui 再插一脚只会造出第二个实例。
// wait 只给"锁刚被释放"留一点余量。
//
// 残留回收顺序必须与 guard.sh 一致，否则两边会互相当对方是残留而同时启动：
//   - 持锁 pid 已不存在 → 回收
//   - 锁目录 30 秒没动过 → 回收（aeui 崩在中途时没人来删它）
func coreLockAcquire(wait time.Duration) bool {
	p := coreLockDir()
	deadline := time.Now().Add(wait)
	for {
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.Mkdir(p, 0755); err == nil {
			os.WriteFile(filepath.Join(p, "pid"), []byte(strconv.Itoa(os.Getpid())), 0644)
			return true
		}
		if !pidAlive(readPidFile(filepath.Join(p, "pid"))) {
			os.RemoveAll(p)
			continue
		}
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > 30*time.Second {
			os.RemoveAll(p)
			continue
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func coreLockRelease() { os.RemoveAll(coreLockDir()) }

// killExtraCore 保证只剩一个内核实例。
//
// 双实例的后果比"多占点内存"严重：第二份 bind 7892 失败后进程照活，端口仍归
// 第一份，表面上 pgrep 有内核、实际谁在服务说不清。留下 pid 最小的那个
// （最早启动、通常已经绑好端口），其余一律杀掉。
func killExtraCore() {
	out, _ := exec.Command("pgrep", "-x", "mihomo").Output()
	pids := mainCorePids(strings.Fields(string(out)))
	if len(pids) <= 1 {
		return
	}
	for _, p := range pids[1:] {
		exec.Command("kill", "-9", p).Run()
	}
	logf("core: %d main instances found, kept pid %s, killed %d", len(pids), pids[0], len(pids)-1)
}

// mainCorePids 从 mihomo 进程里筛出真正在服务的主内核。
// 判据是 cmdline 里有没有探测目录名：主内核是 “-d <dataDir>”，
// 探测实例是 “-d <dataDir>/bwprobe”。读不到 cmdline 的（进程刚退、权限异常）
// 按主内核处理，宁可少杀一次也不漏掉真正的空壳。
func mainCorePids(pids []string) []string {
	main := make([]string, 0, len(pids))
	for _, p := range pids {
		b, err := os.ReadFile("/proc/" + p + "/cmdline")
		if err == nil && strings.Contains(string(b), coreProbeTag) {
			continue
		}
		main = append(main, p)
	}
	return main
}

// ensureMinConfig 保证最小配置始终在磁盘上。
//
// guard.sh 的 tier2 直接读这个文件起内核，它不在就等于三级缺了最后一档；
// 模块升级时若没带上这个文件，这一级会静默跳过，保底能力就悄悄消失了。
// 已存在就不覆盖：那是用户/安装脚本给的，内容与这里一致。
func ensureMinConfig() {
	minCfg := pth(coreMinPath)
	if _, err := os.Stat(minCfg); err == nil {
		return
	}
	if err := os.WriteFile(minCfg, []byte(fmt.Sprintf(minimalConfigTpl, ctrlKey)), 0644); err == nil {
		logf("core: config.min.yaml created")
	}
}

// startCoreProc 用指定配置起一份内核。参数与 guard.sh 保持一致（-d dataDir -f cfg），
// 否则内核会去找 ./config.yaml，读到的是另一份文件。
func startCoreProc(cfg string) {
	cmd := exec.Command(filepath.Join(dataDir, "mihomo"), "-d", dataDir, "-f", cfg)
	cmd.SysProcAttr = detachAttr()
	lf, _ := os.OpenFile(pth("run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if lf != nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
	}
	if err := cmd.Start(); err == nil {
		go func() {
			cmd.Wait()
			if lf != nil {
				lf.Close()
			}
		}()
	} else {
		// 起不来时没有人会走上面那条 goroutine，句柄必须在这里关掉：
		// 三级回退每失败一次漏一个 fd，长时间反复启动会把进程的 fd 耗光。
		if lf != nil {
			lf.Close()
		}
		logf("core: start %s failed: %v", cfg, err)
	}
}

// startCoreTiered 按三级顺序启动，返回最终生效的层级。
//
// 关键点：每一级失败都是"换一份配置"，不是"拿同一份再试一次"。同一份坏配置
// 重试只会再失败一次，那才是真正的无用功。
func startCoreTiered() int32 {
	// guard.sh 正在起内核时不要插一脚：两边共用 run/core.lock，抢不到就退让。
	if !coreLockAcquire(4 * time.Second) {
		logf("core start: skipped, guard holds core.lock")
		return coreTier.Load()
	}
	defer coreLockRelease()

	// 一级：正常配置
	killCore()
	startCoreProc(pth("config.yaml"))
	if waitCoreAlive(coreAliveWait) {
		coreTier.Store(coreTierNormal)
		killExtraCore()
		// 只有确认能起的配置才配存为 good：这样二级拿到的永远是验证过的，不是"上次写下的"。
		if b, err := os.ReadFile(pth("config.yaml")); err == nil {
			os.WriteFile(pth(coreGoodPath), b, 0644)
		}
		logf("core start: tier0 ok")
		return coreTierNormal
	}
	logf("core start: tier0 failed, core did not accept config.yaml")

	// 二级：换成上次验证过能起的配置
	if b, err := os.ReadFile(pth(coreGoodPath)); err == nil && len(b) > 0 {
		os.WriteFile(pth("config.yaml"), b, 0644)
		killCore()
		startCoreProc(pth("config.yaml"))
		if waitCoreAlive(coreAliveWait) {
			coreTier.Store(coreTierBackup)
			killExtraCore()
			logf("core start: tier1 ok (rolled back to config.good)")
			return coreTierBackup
		}
		logf("core start: tier1 failed, config.good also rejected")
	} else {
		logf("core start: tier1 skipped, no config.good")
	}

	// 三级：最小配置，只有直连
	// 优先用随模块分发的那份（guard.sh 的 tier2 用的是同一个文件，两边必须是
	// 同一份内容，否则"aeui 起得来、guard 起不来"这种鬼状态没人查得清）。
	minCfg := pth(coreMinPath)
	if _, err := os.Stat(minCfg); err != nil {
		os.WriteFile(minCfg, []byte(fmt.Sprintf(minimalConfigTpl, ctrlKey)), 0644)
	}
	killCore()
	startCoreProc(minCfg)
	if waitCoreAlive(coreAliveWait) {
		coreTier.Store(coreTierMin)
		killExtraCore()
		logf("core start: tier2 ok (direct only)")
		return coreTierMin
	}
	coreTier.Store(coreTierMin)
	logf("core start: tier2 failed, core is not running")
	return coreTierMin
}

// markFailopen 写放行标记。guard 看到它就拆劫持、把流量放回直连。
// 内容带时间戳，guard 靠它判断标记是否已经过期（aeui 被杀时不会永久直连）。
func markFailopen() {
	os.MkdirAll(pth("run"), 0755)
	os.WriteFile(pth(failopenPath), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0644)
}

func clearFailopen() {
	if _, err := os.Stat(pth(failopenPath)); err == nil {
		os.Remove(pth(failopenPath))
		logf("failopen: core healthy again, handed back to proxy mode")
	}
}

// coreHealthLoop 每 10 秒探一次内核。
//
// 连续 3 次（约 30 秒）才判死：刚重启内核的那几秒必然探不到，不能被当成故障
// 而反复拆规则——那样规则会抖动，用户看到的是"网络一会儿通一会儿不通"。
func coreHealthLoop() {
	var fails int
	var lastTry time.Time
	health := time.NewTicker(10 * time.Second)
	defer health.Stop()

	for range health.C {
		if disabledNow() {
			// 关闭态本来就不该有代理，标记必须清掉，否则下次开启会白白直连一分钟。
			clearFailopen()
			fails = 0
			continue
		}
		if coreCtrlAlive() {
			fails = 0
			clearFailopen()
			// 内核活着才谈得上复测：结论一旦过了保鲜期，页面和池表会一起归零。
			// 这里只补"已知能通"的少数条（见 maybeRefreshStale），不铺全量。
			maybeRefreshStale()
			// 内核健康就说明"现在这份 config.yaml 是被它吃下去的"，这就是验证过的证据。
			// 没有 good 副本时当场存一份，否则首次出事时二级回退是空的。
			if _, err := os.Stat(pth(coreGoodPath)); err != nil {
				if b, e := os.ReadFile(pth("config.yaml")); e == nil && len(b) > 0 {
					if os.WriteFile(pth(coreGoodPath), b, 0644) == nil {
						logf("core: config.good seeded from running config")
					}
				}
			}
			if t := coreTier.Load(); t != coreTierNormal {
				// 内核活着但还在降级档：说明它靠最小配置撑着，应该尽快重试完整配置。
				if time.Since(lastTry) > coreRetryUpgrade {
					lastTry = time.Now()
					go func() { logf("core: retry full config from tier %d", t); startCoreTiered() }()
				}
			}
			continue
		}

		fails++
		if fails < 3 {
			continue
		}
		// 内核确实不可用：放行直连，别让流量闷死在劫持里。
		markFailopen()
		logf("failopen: core unhealthy for %d checks, traffic released to direct", fails)
		// 这里是"内核已经死了、用户在直连硬撑"，不能等 5 分钟——5 分钟就是五分钟
		// 境外站打不开。30 秒一次重试，让代理尽快回来。
		if time.Since(lastTry) > coreRetryDead {
			lastTry = time.Now()
			go func() { startCoreTiered() }()
		}
	}
}
