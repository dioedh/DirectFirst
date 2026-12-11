package main

// 采样账本的滚动：月账和日账必须各滚各的。
//
// 写成"只要月份变了就整体重置"会在跨月那天把当日用量一起抹掉，
// 反过来"只滚日"会让月用量无限累积。两条用例分别钉住这两种错。

import (
	"testing"
	"time"
)

func TestBudgetRollSplitsMonthAndDay(t *testing.T) {
	now := time.Now()
	curM, curD := now.Format("2006-01"), now.Format("2006-01-02")

	budgetMu.Lock()
	defer budgetMu.Unlock()

	// 情形一：月、日都过期 —— 两笔账全清
	budgetD = budgetDoc{Month: "2000-01", Bytes: 999, Mobile: 111, Day: "2000-01-01", DayBytes: 777}
	budgetRollLocked()
	if budgetD.Month != curM || budgetD.Day != curD {
		t.Fatalf("滚动后日期不对：月=%q 日=%q", budgetD.Month, budgetD.Day)
	}
	if budgetD.Bytes != 0 || budgetD.Mobile != 0 || budgetD.DayBytes != 0 {
		t.Fatalf("跨月必须清月账与日账：%+v", budgetD)
	}

	// 情形二：只在同月内跨日 —— 月账保留，日账清零
	budgetD = budgetDoc{Month: curM, Bytes: 500, Mobile: 60, Day: "2000-01-01", DayBytes: 4096}
	budgetRollLocked()
	if budgetD.Bytes != 500 || budgetD.Mobile != 60 {
		t.Fatalf("同月跨日不能清月账：%+v", budgetD)
	}
	if budgetD.DayBytes != 0 || budgetD.Day != curD {
		t.Fatalf("同月跨日必须清日账：%+v", budgetD)
	}

	// 情形三：同日重复调用必须幂等，不能把当天已用的量重复清零
	budgetD = budgetDoc{Month: curM, Bytes: 500, Day: curD, DayBytes: 4096}
	budgetRollLocked()
	if budgetD.DayBytes != 4096 {
		t.Fatalf("同日重复滚动不该清零：%+v", budgetD)
	}
}

// 日额度只约束移动数据：Wi-Fi 不花话费，额度耗尽也照常采样；
// 移动数据下额度耗尽是硬顶，必须停采。
func TestDailyCapBlocksMobileOnly(t *testing.T) {
	q := sampleQuota{Day: 0}
	if k, why := bwGateRule(powerState{Net: "wifi", Charge: true, Screen: true}, true, true, q); k == quotaDenied {
		t.Fatalf("Wi-Fi 下日额度耗尽不该停采：额度只该管移动数据（%s）", why)
	}

	k, why := bwGateRule(powerState{Net: "cell", Charge: true, Screen: true}, true, false, q)
	if k != quotaDenied {
		t.Fatal("移动数据日额度耗尽后必须停采")
	}
	if why == "" {
		t.Fatal("停采必须给出理由，页面要显示")
	}
}
