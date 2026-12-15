package main

import "testing"

// 空白名单必须把 tun 关掉：mihomo 的 include-package 为空等于「不限制」，
// 开着会把整机流量吞进内核，和「平时不占流量」正好相反。
func TestTunSectionEmptyDisables(t *testing.T) {
	setMu.Lock()
	old := setD.TunPkgs
	setD.TunPkgs = nil
	setMu.Unlock()
	defer func() { setMu.Lock(); setD.TunPkgs = old; setMu.Unlock() }()

	m := tunSection()
	if en, _ := m["enable"].(bool); en {
		t.Fatalf("空白名单时 tun 必须关闭")
	}
	if _, ok := m["include-package"]; ok {
		t.Fatalf("空白名单时不应写 include-package")
	}
}

// 非空白名单：只接管列出的包，用户限定 0（机主）。
func TestTunSectionWithPkgs(t *testing.T) {
	setMu.Lock()
	old := setD.TunPkgs
	setD.TunPkgs = []string{"com.android.chrome", "org.telegram.messenger"}
	setMu.Unlock()
	defer func() { setMu.Lock(); setD.TunPkgs = old; setMu.Unlock() }()

	m := tunSection()
	if en, _ := m["enable"].(bool); !en {
		t.Fatalf("有白名单时必须开启 tun")
	}
	pkgs, _ := m["include-package"].([]string)
	if len(pkgs) != 2 || pkgs[0] != "com.android.chrome" {
		t.Fatalf("include-package 必须原样带上白名单，实际 %v", m["include-package"])
	}
	if u, _ := m["include-android-user"].([]int); len(u) != 1 || u[0] != 0 {
		t.Fatalf("include-android-user 必须是 [0]，实际 %v", m["include-android-user"])
	}
	if _, ok := m["dns-hijack"]; !ok {
		t.Fatalf("必须写 dns-hijack，否则 tun 内 DNS 不归内核")
	}
}

// 包名直接进 config.yaml，非法字符会把配置写成非法 YAML，必须提前拒绝。
func TestPkgNameValid(t *testing.T) {
	good := []string{"com.android.chrome", "org.telegram.messenger", "a_b.c1"}
	for _, p := range good {
		if !pkgNameValid(p) {
			t.Errorf("合法包名被拒：%s", p)
		}
	}
	bad := []string{"", "com.android chrome", "com;reboot", "包名", "a\nb", "a\"b"}
	for _, p := range bad {
		if pkgNameValid(p) {
			t.Errorf("非法包名被放行：%q", p)
		}
	}
}

// YouTube 只勾主包时流量会经 GMS 发出，include-package 必须自动补 GMS，
// 否则 TUN 看不到请求，表现为"应用有网但接口不通"。
func TestTunSectionAddsGMSForGoogleApp(t *testing.T) {
	setMu.Lock()
	old := setD.TunPkgs
	setD.TunPkgs = []string{"com.google.android.youtube"}
	setMu.Unlock()
	defer func() { setMu.Lock(); setD.TunPkgs = old; setMu.Unlock() }()

	pkgs, _ := tunSection()["include-package"].([]string)
	if len(pkgs) != 2 || pkgs[0] != "com.google.android.youtube" || pkgs[1] != gmsPkg {
		t.Fatalf("YouTube 必须自动补 %s，实际 %v", gmsPkg, pkgs)
	}
}
