package main

import (
	"net/http"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// pkgNameValid 只允许字母数字点下划线。包名会写进 config.yaml 的 include-package，
// 带空格、引号、换行的值会把配置写成非法 YAML，内核整份拒绝加载。
func pkgNameValid(p string) bool {
	if p == "" || len(p) > 128 {
		return false
	}
	for _, c := range p {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}

// appsHandler 应用列表：给设置页勾选，同时回传当前白名单。
// 每项带 pkg 和 label：pkg 是勾选与写配置的唯一键，label 只给人看。
func appsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{
		"ok":   true,
		"apps": installedApps(),
		"on":   tunPkgsList(),
	})
}

// gmsPkg Google 移动服务的包名。YouTube/Google 系应用只把主包纳入 TUN 时，
// 网络请求会经 GMS 的进程发出，TUN 看不到主包流量；不在白名单里就表现为
// "应用有网但内部接口不通"。
const gmsPkg = "com.google.android.gms"

// tunPkgsWithDeps 在用户勾选上补齐运行依赖，只写进 config 的 include-package，
// 不改用户设置。当前唯一硬依赖是 Google 系应用 → GMS。
func tunPkgsWithDeps() []string {
	list := tunPkgsList()
	if len(list) == 0 {
		return list
	}
	hasGMS := false
	needGMS := false
	for _, p := range list {
		if p == gmsPkg {
			hasGMS = true
			continue
		}
		if strings.HasPrefix(p, "com.google.android.") {
			needGMS = true
		}
	}
	if needGMS && !hasGMS {
		list = append(list, gmsPkg)
		logf("tun: Google 应用依赖已补齐 %s", gmsPkg)
	}
	return list
}

// applyTunPkgs 把白名单写进 config.yaml 的 tun.include-package 并热载内核。
// 走 reloadConfigRules：它按 baseConfig 重写整份配置，tun 段随之更新；
// 节点列表从当前 config.yaml 原样取回，不重拉订阅。
func applyTunPkgs() {
	if err := reloadConfigRules(); err != nil {
		logf("apps: 重写配置失败 %v", err)
	}
}

// ensureTunDeps 开机和热激活后的兜底：磁盘里的 config.yaml 是上一版生成的，
// 代码已经会给 Google 应用补 GMS，但旧配置不会自己变成新的。这里只读
// tun.include-package，发现用户勾选所需的依赖缺项才重写并热载，避免每次
// 启动都把整份配置无谓重刷。
func ensureTunDeps() {
	want := tunPkgsWithDeps()
	if len(want) == 0 {
		return
	}
	b, err := os.ReadFile(pth("config.yaml"))
	if err != nil {
		return
	}
	var cur struct {
		Tun struct {
			IncludePackage []string `yaml:"include-package"`
		} `yaml:"tun"`
	}
	if yaml.Unmarshal(b, &cur) != nil {
		return
	}
	have := map[string]bool{}
	for _, p := range cur.Tun.IncludePackage {
		have[p] = true
	}
	missing := false
	for _, p := range want {
		if !have[p] {
			missing = true
			break
		}
	}
	if !missing {
		return
	}
	logf("tun: 配置缺少依赖，重建 include-package")
	applyTunPkgs()
}
