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
	got := poolKeepOld([]string{"f1", "f2"}, []string{"o1", "o2", "o3", "o4", "o5"}, siteYT, "YT", nil)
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
	got2 := poolKeepOld(append([]string(nil), full...), []string{"o1", "o2"}, siteYT, "YT", nil)
	if len(got2) != 5 || got2[0] != "a" || got2[4] != "e" {
		t.Fatalf("满池被改写: %v", got2)
	}

	// 3) 新测 0 个、旧池 5 个含 1 个死的 → 保 4 个，不硬凑
	got3 := poolKeepOld(nil, []string{"o1", "o2", "o3", "o4", "o5"}, siteYT, "YT", nil)
	if len(got3) != 4 {
		t.Fatalf("应为 4 个（死的踢掉），实际 %v", got3)
	}

	// 4) 旧池为空 → 原样返回
	got4 := poolKeepOld([]string{"x"}, nil, siteYT, "YT", nil)
	if len(got4) != 1 || got4[0] != "x" {
		t.Fatalf("空旧池异常: %v", got4)
	}

	// 5) 重编号后的幽灵：valid 只有 f1/f2/o1/o2，旧池里的 o3/o4 必须被丢掉
	valid := map[string]bool{"f1": true, "f2": true, "o1": true, "o2": true}
	got5 := poolKeepOld([]string{"f1", "f2"}, []string{"o1", "o2", "o3", "o4"}, siteYT, "YT", valid)
	if len(got5) != 4 {
		t.Fatalf("应保留 f1/f2/o1/o2 共 4 个，实际 %v", got5)
	}
	for _, n := range got5 {
		if !valid[n] {
			t.Fatalf("幽灵节点 %s 被补回池里: %v", n, got5)
		}
	}
}

// 池清理：不在当前配置里的成员必须全部剔除，读不到配置时不动。
func TestPoolSanitize(t *testing.T) {
	p := Pools{}
	p.List[siteYT] = []string{"n0001", "n0112", "n0003"}
	p.List[siteGH] = []string{"n0107", "n0105"}
	valid := map[string]bool{"n0001": true, "n0003": true, "n0105": true}
	if !p.sanitize(valid) {
		t.Fatalf("应报告有变更")
	}
	if len(p.List[siteYT]) != 2 || len(p.List[siteGH]) != 1 {
		t.Fatalf("幽灵未清干净: yt=%v gh=%v", p.List[siteYT], p.List[siteGH])
	}
	// 读不到配置时不能清池（开机早期 listNodes 可能为空）
	p2 := Pools{}
	p2.List[siteYT] = []string{"n0001"}
	if p2.sanitize(nil) {
		t.Fatalf("valid 为空时不应改动")
	}
	if len(p2.List[siteYT]) != 1 {
		t.Fatalf("valid 为空时被误清: %v", p2.List[siteYT])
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
