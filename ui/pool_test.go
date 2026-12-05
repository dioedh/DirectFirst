package main

import (
	"testing"
)

// 池子保护位：只有"新测节点不够 5 个"时才用旧成员补，且连续两次不通的必须踢掉。
func TestPoolKeepOld(t *testing.T) {
	healthMu.Lock()
	healthMap = map[string]*nodeHealth{}
	for _, n := range []string{"o1", "o2", "o3", "o4"} {
		h := &nodeHealth{}
		h.Site[siteYT] = 300
		healthMap[n] = h
	}
	dead := &nodeHealth{}
	dead.Site[siteYT] = -1
	dead.Fail = 2
	healthMap["o5"] = dead
	healthMu.Unlock()

	// 1) 新测 2 个，旧池 5 个（其中 o5 已判死）→ 补到 5 个，o5 不进
	got := poolKeepOld([]string{"f1", "f2"}, []string{"o1", "o2", "o3", "o4", "o5"}, siteYT, "YT")
	want := []string{"f1", "f2", "o1", "o2", "o3"}
	if len(got) != len(want) {
		t.Fatalf("长度不对: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 位应为 %s，实际 %s（全量 %v）", i, want[i], got[i], got)
		}
	}

	// 2) 新测已满 5 个 → 完全不动
	full := []string{"a", "b", "c", "d", "e"}
	got2 := poolKeepOld(append([]string(nil), full...), []string{"o1", "o2"}, siteYT, "YT")
	if len(got2) != 5 || got2[0] != "a" || got2[4] != "e" {
		t.Fatalf("满池被改写: %v", got2)
	}

	// 3) 新测 0 个、旧池 5 个含 1 个死的 → 保 4 个，不硬凑
	got3 := poolKeepOld(nil, []string{"o1", "o2", "o3", "o4", "o5"}, siteYT, "YT")
	if len(got3) != 4 {
		t.Fatalf("应为 4 个（死的踢掉），实际 %v", got3)
	}

	// 4) 旧池为空 → 原样返回
	got4 := poolKeepOld([]string{"x"}, nil, siteYT, "YT")
	if len(got4) != 1 || got4[0] != "x" {
		t.Fatalf("空旧池异常: %v", got4)
	}
}

func TestPowDecide(t *testing.T) {
	cases := []struct {
		name  string
		awake bool
		want  string
	}{
		{"亮屏 = 全速", true, "active"},
		{"关屏 = 降频", false, "sleep"},
	}
	for _, c := range cases {
		if got := powDecide(c.awake); got != c.want {
			t.Fatalf("%s: 期望 %s，实际 %s", c.name, c.want, got)
		}
	}
}
