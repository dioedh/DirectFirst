package main

import "testing"

// 移动换血额度必须严格受每日批数限制：放行 2 批之后第 3 批不许再取。
func TestRefreshQuotaDayLimit(t *testing.T) {
	refreshMu.Lock()
	prevDay, prevUsed := refreshDay, refreshUsed
	refreshDay, refreshUsed = "", 0
	refreshMu.Unlock()
	t.Cleanup(func() {
		refreshMu.Lock()
		refreshDay, refreshUsed = prevDay, prevUsed
		refreshMu.Unlock()
	})

	if got := refreshQuotaLeft(); got != refreshDayLimit {
		t.Fatalf("初始剩余批次应为 %d，实际 %d", refreshDayLimit, got)
	}
	for i := 0; i < refreshDayLimit; i++ {
		if !refreshQuotaTake() {
			t.Fatalf("第 %d 批应当放行", i+1)
		}
	}
	if refreshQuotaTake() {
		t.Fatal("额度用完后仍放行：一天会超出预算")
	}
	if got := refreshQuotaLeft(); got != 0 {
		t.Fatalf("额度用完后剩余应为 0，实际 %d", got)
	}
}
