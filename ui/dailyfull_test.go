package main

import (
	"testing"
	"time"
)

func TestFullWindow(t *testing.T) {
	cases := []struct {
		h    int
		want bool
	}{
		{0, false}, {1, false}, {2, true}, {3, true}, {4, true},
		{5, false}, {12, false}, {21, false}, {23, false},
	}
	for _, c := range cases {
		tm := time.Date(2026, 12, 11, c.h, 30, 0, 0, cstZone)
		if got := fullWindow(tm); got != c.want {
			t.Fatalf("fullWindow(%d 时)=%v，期望 %v", c.h, got, c.want)
		}
	}
}

func TestFullDue(t *testing.T) {
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, cstZone)
	layout := "2006-01-02 15:04:05"

	if !fullDue("", now) {
		t.Fatal("从未跑过应当到期")
	}
	if fullDue(now.Add(-20*time.Hour).Format(layout), now) {
		t.Fatal("20 小时前跑过，不应到期")
	}
	if fullDue(now.Add(-23*time.Hour).Format(layout), now) {
		t.Fatal("23 小时前跑过，不应到期")
	}
	if !fullDue(now.Add(-24*time.Hour).Format(layout), now) {
		t.Fatal("整 24 小时前跑过，应当到期")
	}
	if !fullDue(now.Add(-30*time.Hour).Format(layout), now) {
		t.Fatal("30 小时前跑过，应当到期")
	}
	if !fullDue("坏时间", now) {
		t.Fatal("时间解析失败应按到期处理，不能永久卡住不测")
	}
}
