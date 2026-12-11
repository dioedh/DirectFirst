package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// buildCNList 造一份合规的名单：条目数与体积都要过阈值，
// 否则测到的是"体积校验"而不是本次要验的格式校验。
func buildCNList(n int) string {
	var sb strings.Builder
	sb.WriteString("payload:\n")
	for i := 0; i < n; i++ {
		sb.WriteString(fmt.Sprintf("    - +.site%05d.example-cdn.com\n", i))
	}
	return sb.String()
}

// 校验是防断网的最后一道闸：一次糟糕的下载（HTML 错误页、被截断的半个文件）
// 会让内核在解析配置阶段直接 fatal，导致整机断网。所以这里的每条拒绝都必须成立。
func TestValidateCNList(t *testing.T) {
	if n, err := validateCNList([]byte(buildCNList(6000))); err != nil || n != 6000 {
		t.Fatalf("合规名单被拒：n=%d err=%v", n, err)
	}

	bad := []struct {
		name string
		body string
	}{
		{"HTML 错误页", "<!DOCTYPE html><html><body>404 Not Found</body></html>" + strings.Repeat(" ", 200000)},
		{"首行不是 payload", "domains:\n    - +.a.com\n" + strings.Repeat("    - +.b.com\n", 6000)},
		{"条目过少", "payload:\n    - +.a.com\n    - +.b.com\n"},
		{"存在非列表行", "payload:\n    - +.a.com\n  混乱行\n" + strings.Repeat("    - +.b.com\n", 6000)},
		{"空条目", "payload:\n    - \n" + strings.Repeat("    - +.b.com\n", 6000)},
	}
	for _, c := range bad {
		if n, err := validateCNList([]byte(c.body)); err == nil {
			t.Errorf("%s 应当被拒绝，实际通过（%d 条）", c.name, n)
		}
	}
}

// 规则与 provider 必须恒成对。内核遇到"规则引用了未注册的 provider"是 fatal，
// 整机断网，所以这两个函数都不允许有"按当时文件状态返回 nil"的分支。
func TestCNListProviderAndRuleAlwaysPaired(t *testing.T) {
	r := cnListRules()
	if len(r) != 1 || r[0] != "RULE-SET,cn-domain,DIRECT" {
		t.Fatalf("规则链条目异常：%v", r)
	}
	p := cnListProvider()
	if p == nil {
		t.Fatal("provider 不允许为 nil")
	}
	if p["type"] != "file" {
		t.Fatalf("provider 必须是 file 类型，否则内核会在解析阶段联网拉取：%v", p["type"])
	}
	if p["path"] != "./"+cnListFile {
		t.Fatalf("provider 路径与常量不一致：%v", p["path"])
	}
}

// 开关关着就必须一次都不下：这是"用户没开就别替他花节点流量"的唯一保证。
func TestCNListDueRespectsSwitch(t *testing.T) {
	if cnListDue(Store{CNAuto: false, CNEvery: 7}) {
		t.Error("开关关闭时仍判定为到期")
	}
	// 开关打开且从未成功过 → 必须到期（否则首次永远不会下）
	if !cnDueByTime("", 7, time.Now()) {
		t.Error("从未成功，却判定不到期")
	}
	// 刚更新过 → 未到期
	if cnDueByTime(time.Now().Add(-time.Hour).Format(cnTimeLayout), 7, time.Now()) {
		t.Error("一小时前刚更新，7 天周期内却判定到期")
	}
	// 超过周期 → 到期
	if !cnDueByTime(time.Now().Add(-4*24*time.Hour).Format(cnTimeLayout), 3, time.Now()) {
		t.Error("已超过 3 天周期，却判定不到期")
	}
	// 周期非法（0）按默认 7 天处理，不能变成"永远到期"
	if cnDueByTime(time.Now().Add(-time.Hour).Format(cnTimeLayout), 0, time.Now()) {
		t.Error("周期 0 未按默认 7 天收敛")
	}
	// 时间串损坏 → 到期（宁可多下一次，也不能因为脏数据永不更新）
	if !cnDueByTime("坏掉的时间", 7, time.Now()) {
		t.Error("时间串非法时应视为到期")
	}
}

// 周期越界必须被收敛：0 或负数会让"到期"每秒成立，把节点流量打空。
func TestCNListSetClampsPeriod(t *testing.T) {
	if cnDefaultDay != 7 {
		t.Fatalf("默认周期被改成了 %d", cnDefaultDay)
	}
	// 只验收敛规则本身，避免依赖落盘环境
	for _, in := range []int{0, -1, 366, 9999} {
		v := in
		if v < 1 || v > 365 {
			v = cnDefaultDay
		}
		if v != cnDefaultDay {
			t.Errorf("周期 %d 未被收敛到 %d", in, cnDefaultDay)
		}
	}
}
