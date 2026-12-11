package main

import (
	"testing"
	"time"
)

// 地址里自带日期（四种写法）或已含 {DATE} 占位的，一律识别为每日源；
// 其余按显式 kind，缺省 auto。这是"用户不需要自己判断类型"的唯一依据。
func TestNormalizeKindByURL(t *testing.T) {
	cases := []struct {
		kind, url, want string
	}{
		{"daily", "https://x.example/d/{DATE}.yaml", subKindDaily},
		{"daily", "https://x.example/sub", subKindDaily},
		{"auto", "https://x.example/d/{DATE}.yaml", subKindDaily},
		{"auto", "https://x.example/d/{DATE-}.yaml", subKindDaily},
		{"", "https://x.example/20261208.txt", subKindDaily},
		{"", "https://x.example/v2026-12-08.yaml", subKindDaily},
		{"", "https://x.example/2026/12/08/nodes.yaml", subKindDaily},
		{"", "https://x.example/2026_12_08/nodes.yaml", subKindDaily},
		{"", "https://x.example/sub", subKindAuto},
		{"auto", "https://x.example/sub?token=2026", subKindAuto},
	}
	for _, c := range cases {
		if got := normalizeSubKind(c.kind, c.url); got != c.want {
			t.Fatalf("normalizeSubKind(%q,%q)=%q 期望 %q", c.kind, c.url, got, c.want)
		}
	}
}

// 折叠必须保留原地址的分隔符风格，否则带横线的源站第二天必 404。
func TestFoldDateKeepsSeparator(t *testing.T) {
	cases := []struct {
		in, want string
		folded   bool
	}{
		{"https://a/20261209/n.yaml", "https://a/{DATE}/n.yaml", true},
		{"https://a/2026-12-09/n.yaml", "https://a/{DATE-}/n.yaml", true},
		{"https://a/2026/12/09/n.yaml", "https://a/{DATE/}/n.yaml", true},
		{"https://a/2026_12_09/n.yaml", "https://a/{DATE_}/n.yaml", true},
		{"https://a/{DATE}/n.yaml", "https://a/{DATE}/n.yaml", false},
		{"https://a/n.yaml", "https://a/n.yaml", false},
	}
	for _, c := range cases {
		got, folded := foldDateToPlaceholder(c.in)
		if got != c.want || folded != c.folded {
			t.Fatalf("foldDateToPlaceholder(%q)=(%q,%v) 期望 (%q,%v)", c.in, got, folded, c.want, c.folded)
		}
	}
}

// prepareSub 是入库唯一整形点：定类 + 去空白 + 折占位，且必须幂等。
func TestPrepareSubFoldsAndIdempotent(t *testing.T) {
	k, u, folded := prepareSub("daily", "  https://x.example/2026-12-08.yaml  ")
	if k != subKindDaily || !folded || u != "https://x.example/{DATE-}.yaml" {
		t.Fatalf("整形异常: kind=%q url=%q folded=%v", k, u, folded)
	}
	k2, u2, f2 := prepareSub(k, u)
	if k2 != k || u2 != u || f2 {
		t.Fatalf("二次整形不幂等: kind=%q url=%q folded=%v", k2, u2, f2)
	}
}

// 没有日期的固定地址必须仍然是自动订阅，不能被误折成每日源。
func TestPrepareSubAutoStaysAuto(t *testing.T) {
	k, u, folded := prepareSub("auto", " https://x.example/sub ")
	if k != subKindAuto || folded || u != "https://x.example/sub" {
		t.Fatalf("固定地址被误判: kind=%q url=%q folded=%v", k, u, folded)
	}
}

// 展开按"今天→昨天→前天"给三个候选，且各占位按原风格出日期。
func TestExpandDateURL(t *testing.T) {
	day := func(n int) time.Time { return time.Now().In(cstZone).AddDate(0, 0, -n) }
	plain := expandDateURL("https://a/plain")
	if len(plain) != 1 || plain[0] != "https://a/plain" {
		t.Fatalf("固定地址被展开: %v", plain)
	}
	d8 := expandDateURL("https://a/{DATE}/n.yaml")
	if len(d8) != 3 || d8[0] != "https://a/"+day(0).Format("20060102")+"/n.yaml" ||
		d8[2] != "https://a/"+day(2).Format("20060102")+"/n.yaml" {
		t.Fatalf("连写占位展开异常: %v", d8)
	}
	dd := expandDateURL("https://a/{DATE-}/n.yaml")
	if dd[1] != "https://a/"+day(1).Format("2006-01-02")+"/n.yaml" {
		t.Fatalf("横线占位展开异常: %v", dd)
	}
	ds := expandDateURL("https://a/{DATE/}/n.yaml")
	if ds[1] != "https://a/"+day(1).Format("2006/01/02")+"/n.yaml" {
		t.Fatalf("斜杠占位展开异常: %v", ds)
	}
}

// normalize 把旧数据按当前规则对齐：写死日期 → 占位 + 每日源，且两次调用结果一致。
func TestSubNormalizeFoldsDate(t *testing.T) {
	s := Sub{ID: "s1", Kind: "auto", URL: "https://x.example/2026-12-08.yaml"}
	for i := 0; i < 2; i++ {
		s.normalize()
		if s.Kind != subKindDaily || s.URL != "https://x.example/{DATE-}.yaml" {
			t.Fatalf("第%d次 normalize 异常: kind=%q url=%q", i+1, s.Kind, s.URL)
		}
	}
}
