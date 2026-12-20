# DirectFirst

单池智能出口模块：按 谷歌（Google）/ 油管（YouTube）/ Telegram / GitHub 四站可达与吞吐自动选线，出口断线由内核自动顶下一条。

## 功能

- 出口池：单一智能池，容量 15（首选 5 + 备选 10）；排名只认覆盖站数与平均吞吐，延迟不参与排名、页面也不显示
- UDP 出口：QUIC/HTTP3 单独排一张 UDP 出口表，只收配置声明可承载 UDP 的节点；有可用组就走组，组空才 REJECT 回落 TCP，兜底不再常开盖住主路径
- 深睡网络保持：规则重建时关 wlan0 网卡省电，ColorOS 深睡下 WiFi 不再降频或断链，凌晨全量有网可测
- 每日静默全量：凌晨 2–5 点、连 WiFi、熄屏三项同时满足时静默跑一轮全量，24 小时一次；期间冻结池，结果异常整轮不生效
- 订阅失效标记：连续两轮"实测覆盖足够但 0 可用"才标「已失效」，只做提示，拉取照常
- 自动顶线：出口组为 fallback，当前线路不通时内核自动切下一条；手动点选即置顶生效
- 追快模式：开=名次一变就跟随；关=稳定优先，当前线仍可用时，新线要覆盖更多站或平均吞吐高出 50% 连续 1 分钟才切；手动测速与点线不受限
- 订阅：只有一个添加入口，粘贴地址自动识别类型；带日期的归每日更新、按天替换，其余归自动订阅
- 分站开关：Google / YouTube / GitHub / Telegram 四站独立开关；关闭的站不再被本模块接管，直接放行给外部的专用加速模块
- YouTube 接口：经 7890 实测 `www.youtube.com` 返回 200；只证明主站可达，应用首页仍需人工打开确认
- 分应用接管：只接管勾选的应用；勾选 Google 系应用时自动补 GMS 运行依赖，避免主包有网、接口却因 GMS 不在 TUN 内而不通
- 测速与重拉：首页「全量测速」对全部节点做预筛与四站矩阵并重排下发；「重拉节点并全量测」先重拉全部订阅、重建配置再全量测
- 节点导出：节点页一键把池内最快的 5 条线（当前在用的排第一）导成 Clash 兼容 YAML；点按钮后拉起系统「保存到」，导出目录自己选
- 系统 IPv6：TUN 只接管 IPv4，IPv6 归还系统；自动清掉 mihomo 的 `pref 9000 unreachable` 与旧版 `AE6_OUT`，手机保留自己的 IPv6 出网能力
- 热重启：只重启 aeui / mihomo / guard 进程，不重启手机
- 数据持久化：配置、日志、快照落在 /data/adb/autoegress，升级不丢

## 订阅源

1. https://raw.githubusercontent.com/zhuhaiuk/free-nodes/main/clash_config.yaml
2. https://raw.githubusercontent.com/haiwanai/free-nodes/main/sub.yaml
3. https://raw.githubusercontent.com/Pawdroid/Free-servers/main/sub
4. https://www.xrayvip.com/free.yaml
5. https://raw.githubusercontent.com/free-nodes/v2rayfree/main/v{DATE}
6. https://pastee.dev/r/giV1NHSV/0
7. https://raw.githubusercontent.com/free-nodes/v2rayfree/main/sub
8. https://sunmiao4458.github.io/free-proxy-airport/clash.yaml
9. https://cdn.jsdelivr.net/gh/awesome-vpn/awesome-vpn@master/all
10. https://raw.githubusercontent.com/free18/v2ray/refs/heads/main/c.yaml
11. https://raw.githubusercontent.com/mahdibland/V2RayAggregator/master/Eternity.yml
12. https://raw.githubusercontent.com/ermaozi/get_subscribe/main/subscribe/clash.yml
13. https://raw.githubusercontent.com/chengaopan/AutoMergePublicNodes/master/list.yml
14. https://raw.githubusercontent.com/snakem982/proxypool/main/source/clash-meta-2.yaml
15. https://raw.githubusercontent.com/peasoft/NoMoreWalls/master/list.yml

## 安装与升级

1. 用 Magisk / KernelSU / APatch 刷入 zip；升级时直接覆盖刷入，配置、订阅与日志保留在 /data/adb/autoegress
2. 重启后在模块管理器点「操作」进入面板；
3. 在订阅框粘贴节点地址，点首页测速筛出可用线路。

## 验收

模块根目录 `verify.sh` 按 `名称|OK|说明` 输出，全部 OK 时退出码 0；功能清单见 `features.md`。
