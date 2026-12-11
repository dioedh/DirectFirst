package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 国内直连名单（cn-domain）的自更新模块。
//
// 为什么必须单独成一个文件：这套东西有四个强耦合环节——下载、校验、原子替换、
// 是否允许注入规则。任何一环散在别处单独写，都会与其余三环脱节，而脱节的后果不是
// "名单旧了"，是"内核拒绝启动、整机断网"。
//
// 三条硬约束，每条都对应一次真实事故：
//  1. 只允许 type: file。http provider 会在内核解析配置阶段就要拉取，拉不到是 fatal，
//     而那一刻它只能直连、源站在境外必然失败——代理自己没起来却要先用代理下载，死锁。
//  2. 下载先落临时文件、校验通过才原子替换。失败保留旧文件，绝不先删后写。
//  3. 名单文件必须始终存在：没有真实名单时写入一条不可能命中的占位条目。
//     这样 provider 与规则永远成对——"规则引用了未注册的 provider"这个把内核直接
//     弄崩的组合根本构造不出来。是否已有真实名单，只影响 provider 的内容，不影响它的存在。

const (
	cnListURL    = "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/cn.yaml"
	cnListFile   = "rules/cn-domain.yaml"
	cnListTmp    = "rules/cn-domain.yaml.tmp"
	cnListMinCnt = 1000
	cnListMinKB  = 100
	cnProxyAddr  = "127.0.0.1:7890"
	cnDefaultDay = 7
	cnTimeLayout = "2006-01-02 15:04"

	// 占位条目：只放一个不可能存在的域名。它让 cn-domain 在"还没下载"时也可被内核解析，
	// 代价是规则链里多一条永不命中的匹配。
	cnListPlaceholder = "payload:\n    - +.aeui-no-cnlist.invalid\n"
)

var (
	cnMu     sync.Mutex
	cnErrMsg string
)

// cnZone 是展示与判期用的时区。守护进程起来时环境里没有 TZ，time.Now() 会落在 UTC，
// 直接格式化会显示成"8 小时前"——用户会以为名单没更新。
var cnZone = func() *time.Location {
	if z, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return z
	}
	return time.FixedZone("CST", 8*3600)
}()

// ensureCNListFile 保证名单文件存在。已有文件（真实或占位）就什么都不做——
// 真实名单的替换走 fetchCNList 的原子 rename，这里绝不覆盖它。
func ensureCNListFile() {
	if _, err := os.Stat(pth(cnListFile)); err == nil {
		return
	}
	os.MkdirAll(pth("rules"), 0755)
	if err := os.WriteFile(pth(cnListFile), []byte(cnListPlaceholder), 0644); err != nil {
		logf("cnlist: 写入占位失败：%v", err)
	}
}

// cnListReady 是唯一闸口：文件在、体积够、首行是 payload: 才算可用。
// 只读首行就够——整份文件的格式由 validateCNList 在落盘前已经全量验过，
// 这里再做全量扫描只会在每次重建配置时白白读 2MB。
func cnListReady() bool {
	fi, err := os.Stat(pth(cnListFile))
	if err != nil || fi.Size() < cnListMinKB*1024 {
		return false
	}
	f, err := os.Open(pth(cnListFile))
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		return t == "payload:"
	}
	return false
}

// cnListRules 返回接入规则链的条目。它恒定存在：provider 由 ensureCNListFile 保证，
// 于是这条 RULE-SET 永远有落点，不会因为"名单没准备好"就让内核启动失败。
func cnListRules() []string {
	return []string{"RULE-SET,cn-domain,DIRECT"}
}

// cnListProvider 返回 provider 定义，恒定有效。
// format: yaml 是因为要能直接在页面上展示名单内容；mrs 是二进制，前端读不出来。
// interval: 20 让内核定期重读文件——真实名单下载完原子替换后，无需重建配置即自动生效。
func cnListProvider() map[string]interface{} {
	return map[string]interface{}{
		"type": "file", "behavior": "domain", "format": "yaml",
		"path": "./" + cnListFile, "interval": 20,
	}
}

// validateCNList 全量校验下载内容。纯函数，便于单测。
// 校验点针对的都是"看似成功实则有害"的失败：HTML 错误页、被截断的半个文件、
// 换了一份完全不同的规则集（条目数会离谱）。
func validateCNList(b []byte) (int, error) {
	if len(b) < cnListMinKB*1024 {
		return 0, fmt.Errorf("体积过小（%dB）", len(b))
	}
	n := 0
	first := true
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if first {
			if t != "payload:" {
				return 0, fmt.Errorf("首行不是 payload:（%.30s）", t)
			}
			first = false
			continue
		}
		if !strings.HasPrefix(t, "- ") {
			return 0, fmt.Errorf("非法行（%.40s）", t)
		}
		if strings.TrimSpace(strings.TrimPrefix(t, "- ")) == "" {
			return 0, fmt.Errorf("存在空条目")
		}
		n++
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if n < cnListMinCnt {
		return 0, fmt.Errorf("条目过少（%d 条）", n)
	}
	return n, nil
}

// fetchCNList 下载并落盘。必须走内核的代理口：源站在境外，直连必然失败。
// 任何一步出错都只删临时文件，旧名单原封不动。
func fetchCNList() (int, error) {
	pu, err := url.Parse("http://" + cnProxyAddr)
	if err != nil {
		return 0, err
	}
	cl := &http.Client{
		Timeout:   90 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
	}
	req, err := http.NewRequest("GET", cnListURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("状态码 %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, err
	}

	n, verr := validateCNList(b)
	if verr != nil {
		os.Remove(pth(cnListTmp))
		return 0, verr
	}
	if werr := os.WriteFile(pth(cnListTmp), b, 0644); werr != nil {
		os.Remove(pth(cnListTmp))
		return 0, werr
	}
	// 同目录 rename 是原子的：中途断电不会留下半个文件把内核弄崩。
	if rerr := os.Rename(pth(cnListTmp), pth(cnListFile)); rerr != nil {
		os.Remove(pth(cnListTmp))
		return 0, rerr
	}

	cnMu.Lock()
	cnErrMsg = ""
	cnMu.Unlock()

	storeApply(func(s *Store) {
		s.CNLast = time.Now().In(cnZone).Format(cnTimeLayout)
	})

	logf("cnlist: 更新成功 %d 条 / %dKB", n, len(b)/1024)
	return n, nil
}

// cnDueByTime 是纯时间判断：从未成功过，或距上次成功已超过周期，才算到期。
// 抽成纯函数是因为"周期对不对"必须能独立验证——否则它和文件状态纠缠在一起，
// 测试环境里永远走不到周期分支，等于这段逻辑从来没被测过。
func cnDueByTime(last string, every int, now time.Time) bool {
	if every <= 0 {
		every = cnDefaultDay
	}
	if last == "" {
		return true
	}
	t, err := time.ParseInLocation(cnTimeLayout, last, cnZone)
	if err != nil {
		return true
	}
	return now.Sub(t) >= time.Duration(every)*24*time.Hour
}

// cnListDue 判断这次该不该下。开关关着永不下；文件缺失视为到期（首次必须能下，
// 失败后由每小时一次的检查自然重试，不会变成每秒重试）。
func cnListDue(s Store) bool {
	if !s.CNAuto {
		return false
	}
	if !cnListReady() {
		return true
	}
	return cnDueByTime(s.CNLast, s.CNEvery, time.Now())
}

// cnListLoop 每小时看一眼，真正下载频率由设置的周期决定。
// 不做"精确到天"的定时器：那样改了设置要等旧周期走完才生效，而每小时检查一次的代价
// 只是一次 stat，改完最多一小时内生效。
//
// 下载后不需要自己重载配置：静态段同步（syncStatic）本来就会用 buildRules 重建 rules，
// 新的 cnListReady() 结果会在下一次同步时自动接上。
func cnListLoop() {
	// 等代理就绪再第一次检查，避免开机瞬间下载必失败并污染"上次成功时间"。
	time.Sleep(90 * time.Second)
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if s := loadStore(); cnListDue(s) {
			if _, err := fetchCNList(); err != nil {
				cnMu.Lock()
				cnErrMsg = err.Error()
				cnMu.Unlock()
				logf("cnlist: 更新失败（保留旧名单，不影响分流）：%v", err)
			}
		}
		<-tick.C
	}
}

// cnListMeta 供页面展示：是否可用、条数、体积、上次成功时间、最近一次错误。
func cnListMeta() map[string]interface{} {
	items := 0
	sizeKB := 0
	mtime := ""
	if fi, err := os.Stat(pth(cnListFile)); err == nil {
		sizeKB = int(fi.Size() / 1024)
		mtime = fi.ModTime().In(cnZone).Format(cnTimeLayout)
	}
	if cnListReady() {
		items = cnListCount()
	}
	cnMu.Lock()
	errMsg := cnErrMsg
	cnMu.Unlock()
	s := loadStore()
	every := s.CNEvery
	if every <= 0 {
		every = cnDefaultDay
	}
	return map[string]interface{}{
		"enabled": s.CNAuto,
		"every":   every,
		"ready":   cnListReady(),
		"items":   items,
		"sizeKB":  sizeKB,
		"mtime":   mtime,
		"last":    s.CNLast,
		"err":     errMsg,
	}
}

// cnListCount 数条目。文件可达 2MB、11 万行，所以结果缓存在内存里，
// 只有文件变化（mtime 变）才重数——页面每次刷新都扫一遍是没必要的开销。
var cnCountCache struct {
	mu    sync.Mutex
	mtime time.Time
	n     int
}

func cnListCount() int {
	fi, err := os.Stat(pth(cnListFile))
	if err != nil {
		return 0
	}
	cnCountCache.mu.Lock()
	defer cnCountCache.mu.Unlock()
	if fi.ModTime().Equal(cnCountCache.mtime) && cnCountCache.n > 0 {
		return cnCountCache.n
	}
	f, err := os.Open(pth(cnListFile))
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t == "" || t == "payload:" {
			continue
		}
		if strings.HasPrefix(t, "- ") {
			n++
		}
	}
	cnCountCache.mtime, cnCountCache.n = fi.ModTime(), n
	return n
}

// cnListItems 按关键字分页查询名单，供页面展示"到底有哪些站"。
// 匹配是子串包含，不区分大小写：用户记不住 `+.xn--zfr164b` 这种 punycode，
// 通常只会敲 `taobao` 或 `bilibili`。
func cnListItems(q string, page, size int) ([]string, int, error) {
	if !cnListReady() {
		return nil, 0, fmt.Errorf("名单尚未下载")
	}
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 50
	}
	q = strings.ToLower(strings.TrimSpace(q))

	all := make([]string, 0, 128)
	f, err := os.Open(pth(cnListFile))
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 1<<20)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(t, "- ") {
			continue
		}
		h := strings.TrimSpace(strings.TrimPrefix(t, "- "))
		if h == "" {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(h), q) {
			continue
		}
		all = append(all, h)
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	sort.Strings(all)
	total := len(all)
	start := (page - 1) * size
	if start >= total {
		return []string{}, total, nil
	}
	end := start + size
	if end > total {
		end = total
	}
	return all[start:end], total, nil
}

// cnListSet 写入开关与周期。周期只接受 1..365 天，越界按默认 7 天收敛——
// 一个手滑输入 0 会让"到期判断"每秒都成立，把节点流量打空。
func cnListSet(enabled bool, every int) {
	if every < 1 || every > 365 {
		every = cnDefaultDay
	}
	storeApply(func(s *Store) {
		s.CNAuto, s.CNEvery = enabled, every
	})
}

// cnHandler 负责名单设置的读写，以及"立即更新"这个动作。
// 立即更新是异步的：下载要 90 秒上限，同步等会让页面转圈到超时。
func cnHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req struct {
			Auto  *bool `json:"auto"`
			Every int   `json:"every"`
			Fetch bool  `json:"fetch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.Fetch {
			go func() {
				if _, err := fetchCNList(); err != nil {
					cnMu.Lock()
					cnErrMsg = err.Error()
					cnMu.Unlock()
					logf("cnlist: 手动更新失败（旧名单继续生效）：%v", err)
				}
			}()
			writeJSON(w, map[string]interface{}{"ok": true, "msg": "已开始更新"})
			return
		}
		auto := cnListMeta()["enabled"].(bool)
		if req.Auto != nil {
			auto = *req.Auto
		}
		cnListSet(auto, req.Every)
		writeJSON(w, cnListMeta())
		return
	}
	writeJSON(w, cnListMeta())
}

// cnListHandler 提供"名单里到底有哪些站"的查询，支持关键字与分页。
func cnListHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	items, total, err := cnListItems(q, page, size)
	out := map[string]interface{}{"total": total, "items": items}
	if err != nil {
		out["error"] = err.Error()
	}
	writeJSON(w, out)
}
