# 功能清单

供 `tools\release-check.ps1` 与 `check.ps1` 对账。标 `verify` 的功能，`verify.sh` 里必须有同名 `名称|OK|` / `名称|FAIL|` 输出；只能人工确认的标 `manual`。

| 功能 | 由谁保证 | 说明 |
|---|---|---|
| 安装与升级 | verify | module.prop 可读且 id 存在 |
| 数据持久化 | verify | /data/adb/autoegress 存在，升级不丢配置与日志 |
| 出口池 | verify | config 含 proxies 且 AUTO 出口组已下发 |
| UDP 出口 | verify | `/api/state` 的 `pools.udp_first >= 1`，即 `AUTO-UDP` 已挂可承载 UDP 的节点；全 HTTP-only 时组为空、QUIC 规则落 REJECT（逼应用回落 TCP） |
| 节点导出 | verify | /api/nodeexport 返回可导入的 Clash YAML：池内最快 5 条、当前在用的排第一，不含 dns/tun/控制口 |
| 导出位置自选 | manual | 节点页的导出按钮经壳的 `AEShell.saveAs` 拉起系统「保存到」，目录由用户选；壳没有桥时退回服务端落 /sdcard/Download/DirectFirst，需人工点一次确认保存框出现并能写入所选目录 |
| 面板 | verify | aeui 进程在跑、8080 监听 |
| 内核 | verify | mihomo 进程在跑、7890 与 9090 监听 |
| 订阅 | verify | subs.json 含订阅条目 |
| 谷歌 | verify | 经 7890 访问 gstatic 返回 204 |
| YouTube 接口 | verify | 经 7890 访问 www.youtube.com 返回 200；只证明主站接口可达，不代表应用首页已加载 |
| YouTube 应用首页 | manual | 需人工打开 YouTube 应用，确认首页缩略图与视频页都能加载；GMS 依赖已自动补进 TUN |
| 深睡网络保持 | manual | 规则重建时关 wlan0 网卡省电，ColorOS 深睡下 WiFi 不再降频/断链，需人工强制 deep idle 实测 |
| 每日静默全量 | manual | 凌晨 2–5 点、连 WiFi、熄屏三项同时满足才跑，24 小时一轮；测速期间冻结池，结果不可信整轮丢弃，需人工看日志 daily-full |
| 订阅失效标记 | manual | 连续两轮"实测覆盖足够但 0 可用"才标「已失效」，只做显示，拉取照常 |
| 自动顶线 | manual | 出口组为 fallback，断线由内核切换，需人工断一条确认 |
| 订阅识别与去重 | manual | 粘贴地址自动识别类型并去重入库，需人贴一条真实订阅确认 |
| 每日更新按天替换 | manual | 带日期的订阅按天替换同名前一条，需人工核对订阅卡 |
| 分应用接管 | manual | 设置页勾选的应用才进内核：由 mihomo 原生 TUN（auto-route + include-package）在路由层按包名接管，本模块不写任何 iptables 重定向；白名单空 = tun 关闭 = 全机直连（默认态，不占流量）；勾选 Google 系应用时自动补 `com.google.android.gms` 运行依赖，页面仍显示用户原始勾选；列表显示应用名（解 APK 的 AndroidManifest 与 resources.arsc 取 label），包名只作勾选键；需人工勾选一次并核对 `ip rule`、`ip link`、config.yaml 的 tun 段 |
| 系统 IPv6 | verify | TUN 只接管 IPv4，IPv6 归还系统；不得存在 mihomo 的 `pref 9000 unreachable` 或旧版 `AE6_OUT`，否则手机有 IPv6 地址也出不了网 |
| 分站开关 | manual | Google（含 YouTube）/Telegram/GitHub 三个开关切换后写回配置；健康/排名列独立显示 GG/YT/TG/GH 四站，YouTube 跟随 Google 开关但不再复用 Google 样本 |
| 关站放行 | manual | 关闭某站后该站流量直接落回直连（TUN 只接管白名单包，关站不再需要 RETURN 兜底），需人工核对 config 规则与实测 |
| 全量测速 | manual | 首页「全量测速」对全部节点预筛 + 四站矩阵，跑完重排下发，需人工触发看进度 |
| 重拉并全量测 | manual | 首页「重拉节点并全量测」先重拉全部订阅并重建配置，再全量测速，需人工触发看结果 |
| 热重启 | manual | 只重启 aeui/mihomo/guard，不重启手机 |
| 自动流量开关 | manual | 设置页总开关关掉后，每日全量、池内补测、直连面探测、吞吐采样、卡死扫描五项自动动作全部停止，手动按钮不受影响，需人工点一次并看日志确认 |
| 应用内面板入口 | manual | 依据：规范 13.0 唯一例外 + 用户要求「点操作进面板、但不出现任何浏览器界面」。随模块携带薄 WebView 壳（`bin/shell.apk`，`com.autoegress.shell`，不声明 LAUNCHER、无后台服务），`action.sh` 用 `am start -n` 拉起，全屏显示 `127.0.0.1:8080` 面板；不装第二个 httpd、不用 `-a VIEW -d http` |
