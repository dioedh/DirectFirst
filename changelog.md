### v5.2.4 - 12.22.2026
* 架构彻底重构：由「自带代理出口的 Magisk 模块」改为「纯测速的原生安卓 APK」。本软件不再建 TUN、不写 iptables、不改 DNS、不做出口接管；实际代理连接交给独立的空壳代理软件处理。
* 测速口径：三站（谷歌 gstatic 204 / YouTube favicon / Telegram CDN）全部连通才入榜；榜内按平均吞吐排名，其次可达站数、再其次有读数站数，延迟不参与排名。GitHub 站由本机专用加速模块自行接管，不计入本软件口径。
* 测速流程：先并发 TCP 端口预筛淘汰不通节点，再对存活节点并行做三站探测与吞吐采样。
* 节点导出：勾选合格节点批量导出标准代理链接 TXT（一行一条），导出目录经系统文件选择器自选；节点导入同样走系统文件选择器。
* 版本号接续旧模块序列（上一版 v5.2.3），不重新从 1.0.0 起。
* 回滚计划：触发条件——新版 APK 无法解析节点、三站探测全灭，或导出的 TXT 不可用；回滚步骤——卸载当前 APK，装回上一版 v5.2.3 模块包，再跑一轮测速确认可用；恢复时间目标——10 分钟内回到可用状态。

### v5.2.3 - 12.15.2026
* 根修系统 IPv6 被模块全局掐断：mihomo 在 `ipv6:false` 时会插 `pref 9000 unreachable`，旧版 `guard.sh` 还建 `AE6_OUT` 对全部 IPv6 发 RST；两层叠加后手机有 IPv6 地址也出不了网
* `guard.sh` 改为 TUN 只接管 IPv4、IPv6 归还系统：新增 `ipv6_restore`，只删 mihomo 的 `pref 9000 unreachable` 与旧版 `AE6_OUT`，保留 Android 自己的 `32000 unreachable` 和各 per-network 表
* 2 秒级主循环补一次 `ipv6_restore`，mihomo 热加载/重启后重新插回的 IPv6 黑洞最多存在 2 秒；`rules_ok` 不再要求 `AE6_OUT`，改为发现黑洞即重建
* 关闭态/fail-open 判据同步：旧版 `AE6_OUT` 或 `9000` 黑洞任一存在即 `clear_rules`
* `features.md` 新增「系统 IPv6」verify 项；`verify.sh` 校验无 `9000 unreachable`、无 `AE6_OUT`
* 实测：删除规则后 `curl -6 https://www.baidu.com` 返回 200；恢复 `ipv6:true` 会引入 `9003 from all lookup 2022` 把全部 IPv6 吞进 TUN，故保持 TUN IPv4-only

* 补内存看护：主循环每 20 秒轮巡检对主内核逐个读 `VmRSS`，超 512 MB 即 `SIGKILL` 后 `start_core` 重启，只查 `core_pids`（排除 `bwprobe` 探测实例）
* 阈值与 `verify.ps1 -RssLimitMB 512` 对齐；实测常驻 140 MB 量级，不会误杀
* 装机后热重启 `guard.sh`（只杀进程，未重启设备），运行时 9 项 0 失败 0 提示、功能探针 10 项全过

### v5.2.1 - 12.13.2026
* 检测套件同步到 21：新增零引用死代码、`sh -n` 语法、单实例与资源看护、IPv6 与卸载残留、套件自检五段判据
* 删死代码：`guard.sh` 的 `core_port_ok`（已被查控制接口的 `core_alive` 取代）、`common/functions.sh` 的 `prop_process`（Magisk 模板遗留、无调用点）
* 删仓库垃圾：`tools/diag_net{1..5}.sh` 五个诊断脚本全仓库零引用，且 `tools` 本就不进包
* 运行时复测：9 项 0 失败 0 提示，功能探针 10 项全过，常驻进程合计约 110 MB

### v5.2.0 - 12.13.2026
* 版本位补齐（上一版 5.1.9 之后无功能改动），随 v5.2.1 一起装机
### v5.1.9 - 12.13.2026
* 根修“有节点但 YouTube 打不开”的健康漏判：`poolStations` 恢复为 GG/YT/TG/GH 四站，YouTube 不再复用 Google 的样本；`siteOnLocked` 派生 `yt=gg`，页面仍保留三个用户开关
* 首选段和 `AUTO-UDP` 增加 YouTube 保底位：候选里存在 YouTube 新鲜可达线时，即使吞吐排名靠后也换入首选末位，避免整池“GG 全绿、YT 全黑”
* 修 UDP 组热重启真空：`applyPoolsFromDisk` 改为先保留磁盘 UDP 组、再按配置校验；`assignPoolsMode` 在能力表缺成员时不再把未知当成“已实测不能 UDP”，只有旧组员全部在表内且有新鲜失败证据才清空
* 热激活后补跑池恢复：`restorePoolsAfterResume` 在 `guard apply` 后重试下发磁盘池，避免只重启内核时配置停留在空的 `AUTO-UDP`
* 面板节点/首页健康列改为四列 GG/YT/TG/GH；文档把“四个开关”统一为“三个开关 + YouTube 独立健康列”
* 新增 YouTube 保底位、能力表不完整保留 UDP 组两条回归；`udp_route_test` 的 HTTP-only 清空用例补上旧组员能力，保留原语义

### v5.1.8 - 12.13.2026
* 根修停用态“有节点、代理口能通、App 全直连”：`guard.sh` 启动时先无条件 `start_core` + `apply_rules`，之后才进主循环看到 `run/disabled` 并清规则，留下 `mihomo` / TUN / 7890 活着、应用 UID 路由却被清掉的半开状态
* 启动段改为先判 `run/disabled`：停用态只起 UI、清规则、清残留主内核和 `core.lock`，不启动内核；开启态保持原启动链
* `check.local.ps1` 新增私有判据：`run/disabled` 判断行必须排在第一次 `start_core` 调用之前，防止顺序回退
* 影响面：`autoegress` 自身，不动骨架公共套件

### v5.1.7 - 12.13.2026
* 修 UDP 组假能力：订阅里 `type: http` 同时写 `udp: true` 时，mihomo 实际上报 `udp=false`，旧能力判定把它当 UDP 节点，`AUTO-UDP` 5 条全是 HTTP，QUIC 规则命中后仍落 `DIRECT`
* `proxyCapsFromConfig` 改为按协议判定：`http/https` 一律不具备 UDP，`hysteria/hysteria2/tuic/wireguard` 一律具备，其余协议才看 `udp` 键
* 开机补 TUN 依赖：磁盘 `config.yaml` 是旧版生成时，`tun.include-package` 缺 `com.google.android.gms`；新增 `ensureTunDeps()` 在恢复池后核对并重写热载，不改用户勾选
* `verify.sh` 的 `UDP 出口` 从“只看数量”改为逐个组员回查 `/proxies/<name>` 的 `udp` 能力，HTTP 假 UDP 会直接 FAIL

### 检测套件修正 - 12.13.2026（不升版本、不打包）
* `tools\detect-all.ps1` 第 9 段拿 YAML 的 `name:` 去数 JSON 运行配置，971 条节点被误报“config.yaml 无节点”；改为同时识别 `"name":` 与 `name:`，复跑 50 OK / 0 FAIL
* `tools\detect-all.ps1` 的描述判据仍在找“单一/智能/自动识别”，与本模块描述无关、必然误报；改为核对是否覆盖出口池/TUN/订阅/测速四个核心功能面
* 只改检测套件，不改 `module.prop`、不重新打包

### v5.1.6 - 12.13.2026
* v5.1.5 只防了“无候选清空”，热激活后仍可能被 1 条新鲜样本把 UDP 组从 5 缩到 1，fallback 没有顶线余量
* 开机恢复改为 `updateUDP=false`：完全按磁盘 UDP 组下发，不参与重排；运行期新候选不足旧组一半时保留旧组
* 运行期仍保留“旧成员被新鲜样本实测全死 → 清空 UDP 组 → QUIC 回落 REJECT”的故障兜底

### v5.1.5 - 12.13.2026
* 修热激活/开机恢复瞬时空 UDP 组：`applyPoolsFromDisk` 原来直接走 `assignPools`，内核控制口和样本还没齐时会因“这一拍没有 UDP 候选”把磁盘里的 `UDPRank` 清空，验收抓到 `udp_total=0`
* 新增 `assignPoolsBoot` 保留模式：开机恢复只更新、不清空 UDP 组；清空仍只发生在运行期拿到新鲜失败样本后
* 新增“开机恢复必须保留磁盘 UDP 组”单测

### v5.1.4 - 12.13.2026
* README 补登 `YouTube 接口` 功能名与验收口径，消掉 `release-check` 的“主页未覆盖已登记功能”警告
* 仅文档对齐，无运行代码改动；包内 README 同步重打

### v5.1.3 - 12.13.2026
* 根修「有节点但出不了网」：不再用全局 `REJECT UDP/443/8443` 给 HTTP-only 节点兜底。池子系统升级 v8，新增独立的 UDP 出口排名 `UDPRank/UDPFirst`，只收配置声明 `udp=true` 或协议天然承载 UDP（hysteria/hysteria2/tuic/wireguard）的节点
* 新增 `AUTO-UDP` fallback 组：QUIC/HTTP3 先投可承载 UDP 的节点；只有 UDP 组为空，或旧 UDP 成员被新一轮样本实测全不合格时，规则才落 `REJECT`，应用随即回落 TCP 走 `AUTO`
* 主排名与 UDP 排名同源同门槛、各自截断；主排名被追快模式压住时，UDP 排名变化仍单独下发，不会让 QUIC 挂在旧组
* TUN 依赖闭包：勾选任意 `com.google.android.*` 应用时，`include-package` 自动补 `com.google.android.gms`，页面仍显示用户原始勾选，修 YouTube 主包有网、GMS 请求不进 TUN 的缺口
* 验收口径：`verify.sh` 新增 `UDP 出口`（`pools.udp_first >= 1`），`油管` 改为 `YouTube 接口` 实测 `www.youtube.com` 200；`YouTube 应用首页` 降为 manual，不再用 `i.ytimg.com` 缩略图域冒充应用可用
* 单测新增 UDP/主排名分离、HTTP-only 清空 UDP 组、QUIC 条件规则、协议能力判定、YouTube 自动补 GMS 五条回归

### v5.1.2 - 12.13.2026
* 修「有节点但出不了网」：池内节点全部是 HTTP 出站（udp=false），TUN 把浏览器的 UDP/443（QUIC）按直连放出去；直连 QUIC 在境内是黑洞，Chrome / YouTube 卡在 QUIC 不回落 TCP，表现为代理明明能用却打不开网页
* 规则链最前加 `AND,((NETWORK,udp),(DST-PORT,443)),REJECT` 与 8443 两条，让 QUIC 立即失败并回落 TCP；TCP、DNS 53 与其他 UDP 不受影响
* 单测新增两条 QUIC 规则的存在与顺序断言；`mihomo -t` 校验配置语法通过

### v5.1.1 - 12.13.2026
* 修热激活不换进程：`deploy.ps1 -Activate` 只合并目录并拉起 `service.sh`，而 `service.sh` 原先只拷贝文件、拉起 guard/outer，不结束已在运行的 aeui 与 mihomo。两者继续映射被删除的旧 inode，表现为面板能开、接口正常，但实际跑的还是升级前二进制
* `service.sh` 在拉起看护前 `pkill -x aeui`、`pkill -x mihomo`，由 guard 用新文件重新拉起；开机阶段无进程，pkill 不命中，等同于空操作
* 热激活后可用 `/proc/<pid>/exe` 是否带 `(deleted)` 判定是否真的换了内存镜像

### v5.1.0 - 12.12.2026
* 追快模式做实：此前开关只存值、只回显，自动换线完全不看它。现在 30 秒守卫重排、池外新样本刷新、每日凌晨静默全量三条自动路径统一走 `settlePools` 收敛
* 关着（稳定优先）：当前首位仍有新鲜覆盖时，新首位必须覆盖站数更多、或平均吞吐高出 50% 且连续两拍（60 秒）才换；当前首位失效（不在候选、样本过期、不在配置）则立即换。开着逐轮跟随，与旧行为一致
* 手动动作（全量测速、一键重拉、池内测速、点线路切出口）不受开关限制，点了就按最新结果立即下发，并清空挑战计数
* 名次没变、只有冻结读数更新时只落盘给页面看，不重建出口组，避免每 30 秒一次采样就重载配置
* 修正设置页与源码注释里“按延迟估”“select 组”等与 v5 实际排序/组类型不符的旧文案

### v5.0.9 - 12.12.2026
* 「导出节点 YAML」从订阅页的「导入 / 导出」卡片挪到节点页，放在池容量下面、首选线路上面：看到哪条线路就手边能导，不用再翻到订阅页
* 订阅页只留「导出清单 / 导入文本」，清单文本互转与节点导出各归各页，按钮不再挤在一排

### v5.0.8 - 12.12.2026
* 「导出节点 YAML」改为系统「保存到」：点按钮拉起安卓文件选择器，目录由用户自己选；壳新增 `AEShell.saveAs(name,text)` 桥，选完由壳写入并回调 `aeshellOnSaved`，页面不再依赖固定路径
* 壳 APK 重建并纳入构建：源码移到 `src\apkshell`（Java + 清单 + `build-apk.ps1`），`src\build-src.ps1` 每次先编 aeui 再编壳，杜绝“页面改了、壳还是旧的”
* 壳不引用任何资源、不声明 LAUNCHER，仍只认 `127.0.0.1:8080`，外链一律原地丢弃；加回加载失败重试与返回键一层层退
* 壳换了签名（旧私钥已不可得）：`customize.sh` 只在 `pm install` 明确返回 `UPDATE_INCOMPATIBLE` 时卸载重装壳一次；壳不存任何数据，其他失败原因不拿卸载兜底
* 无桥场景（浏览器 / 旧壳）保留服务端落盘兜底，按钮不会点了没反应

### v5.0.7 - 12.12.2026
* 新增「节点导出」：`/api/nodeexport` 把池内最快的 5 条线（`AUTO` 当前指针排第一，其余按池内名次）导成 Clash 兼容 YAML，落 `/sdcard/Download/DirectFirst`，可直接导入别的 Clash 系加速器
* 导出文件只带节点定义、`PROXY` select 组、`AUTO` fallback 组与 `MATCH,PROXY`：不带 dns / tun / 控制口 / secret，避免和宿主加速器抢监听、抢规则
* 节点定义直接取 `config.yaml` 的 `proxies` 原文，不重建协议字段；缺失节点自动剔除，全缺时明确报错而不是产出空配置
* 面板订阅页新增「导出节点 YAML」按钮；`features.md` 增「节点导出」验证项，`verify.sh` 直连接口核对返回必须是含 `proxies` 与 `MATCH,PROXY` 的 YAML

### v5.0.6 - 12.12.2026
* 修 `uninstall.sh`：原版对整个共享链 `AE_OUT` 执行 `-F/-X`，会把 dns-filter 的 `53→15533` 与 ciadpi 的 `1081` 一起清掉，卸载本模块反而造成别家 DNS 断流；还会摘掉 `OUTPUT -j AE_OUT` 挂载点。改为只按旧版完整特征逐条删本模块写过的条目，挂载点不动
* `uninstall.sh` 补骨架口径：`: "${MODPATH:=${0%/*}}"` 兜底取 id、保留名护栏、按 id 回收 `/data/adb/service.d/<id>-boot-completed.sh` 与 `<id>-uninstall.sh`、`$INFO` 还原段；进程改按路径杀，不再按进程名一刀切误伤同名内核
* `customize.sh` 的 service.d 清理由通配符 `autoegress-*.sh` 改为 `$MODID` 精确匹配，避免扫掉同前缀的别人脚本；旧名 `zz-autoegress-*.sh` 仍作历史残留清一次
* 卸载追加撤销白名单 uid 路由（`lookup 2022`），否则应用继续被送进已停的内核，表现为整机断网
### v5.0.5 - 12.12.2026
* 收窄残留判据：新增 `own_legacy_present()`，只认旧版写过的完整组合（`REDIRECT --to-ports 7892` / `--dport 53 -j REDIRECT --to-ports 1053`）。原代码在关闭态与 fail-open 两处用裸端口 `to-ports (7892|1053)` 判断，AE_OUT 又是共享链，任何别的模块写一条 1053 都会被误判成“本模块还在接管”，进而每 2 秒白清一次，把别人的条目卷进抖动
* `rules_ok()` 改用同一判据；`purge_legacy` 不变，仍只在 `AE_OUT` 内按完整特征删老版本残留
* 修正 `core_port_ok` 周边三处过期注释（还写 7892，实际判的是控制口 9090），以及 fail-open 注释里的“塞进 7892”

### v5.0.4 - 12.12.2026
* 删除 `dns.go` 里的死代码 `writeDNSList`：它每次同步静态段都往 `run/dns.list` 写一份 DNS 白名单，而 `guard.sh` 自 v5.0.0 起已不再读这个文件（53 条目整条交给 dns-filter），写了没有任何执行者。顺带删掉 `strings` 导入与“放行 53 / 自己查自己”这类过期注释
* 明确本模块 DNS 边界：`1053` 只作 mihomo 自己的解析入口，`53` 一条不写；设备实测监听只有 `127.0.0.1:7890` 与 `127.0.0.1:1053`，`7892` 在本版不存在（旧端口只剩 `guard.sh` 的清理判据，用于升级时擦掉老版本残留）

### v5.0.3 - 12.12.2026
* `src/main.go` 的 `rulesPresent()` 判据过时：还要求 `AE_OUT` ≥8 条，而重构后本模块明确「不再往 AE_OUT 写任何条目」，导致 aeui 的第三层 watchdog 每 15 秒判一次「重建后仍缺失」、白跑重建。改为按现行三件事判活：OUTPUT 挂载在、AE_OUT 链存在、白名单开着时确有 `uidrange … lookup 2022` 路由
* 新增 `shCount` 统一处理计数命令失败，避免一次 exec 抖动就误判成规则丢失

### v5.0.2 - 12.12.2026
* 修 v5.0.1 的解析缺陷：`config.yaml` 由 `marshalCfg` 统一给键和值加双引号，实际写法是 `"include-package":` 与 `- "org.mozilla.firefox"`，上一版 awk 只认裸键，取到空列表、一条 uid 规则都没写。改为按带引号格式解析，同时保留行内 `[...]` 写法兜底
* 设备实测解析结果：`org.mozilla.firefox=10387`、`com.android.chrome=10439`、`com.google.android.youtube=10328`、`com.uptodown=10347`，与 mihomo 排除区间留出的四个空隙逐一对上

### v5.0.1 - 12.12.2026
* 修「有节点却出不了网」的根因之一：mihomo 的 auto-route 在 Android 上只写排除式规则（非白名单 uid `goto 9010`），白名单 uid 的空隙（firefox 10387、chrome 10439 等）没有一条 `uidrange … lookup 2022`，网卡和路由表都建好了却没有任何应用流量进内核。`guard.sh` 新增 `tun_uid_rules`，按 `config.yaml` 的 `include-package` 解析 uid 补规则，每轮 apply 先清后建，幂等
* `clear_rules` 同步撤掉 uid 路由：关模块后白名单应用不再被送进已停的内核
* 只做路由，不写任何端口规则：`guard.sh` 新代码里没有 53 字面，53 入口仍整条归 dns-filter 独占，`1053` 不再出现
* 实测过程中另发现 DNS 侧断点不属本模块：dns-filter 日志 `mosdns 内存 5463256kB 超过 256MB，判定异常：摘劫持 + 停止`，全机解析失败（`curl: (6) Could not resolve host`），已按用户要求留给 dns-filter 处理

### v5.0.0 - 12.12.2026
* 设置页重排成四类：自动流量、分站代理、分应用接管、换线与采样；每类统一为「可点的标题行 + 卡片」，点标题收起/展开整组，箭头跟着翻——自动流量原来只能靠透明度变灰、收不回去的问题一并解决
* 每个开关下面都写明它究竟做什么、什么时候触发、关掉之后会影响什么；自动流量、分站代理、分应用接管默认收起，换线与采样默认展开
* 追快模式正名为「追快模式」并按后端真实语义写明（默认关，坏了才切）；「吞吐采样」正名为「主动测速」（默认开，关掉只剩被动观测）；仅 Wi-Fi 采样补上「移动网每天两批换血额度」这层实际规则
* 分站代理、分应用接管去掉卡内那行「展开/收起」，折叠动作收口到标题行，全页只剩一种折叠写法
* `build.ps1` 修掉带 `v` 前缀的版本号无法递增的问题（规范第 11.4 条允许前缀原样保留，原来按 `.` 切第一段得到 `v4` 直接崩）

### v4.9.9 - 12.12.2026
* 入口改成骨架 13.0 允许的唯一例外：随模块携带一个薄 WebView 壳（`bin/shell.apk`，`com.autoegress.shell`），`action.sh` 用 `am start -n com.autoegress.shell/.MainActivity` 拉起。点「操作」直接进全屏面板，没有地址栏、没有标签页、没有任何浏览器界面
* 壳不声明 `LAUNCHER`，桌面和应用列表里都找不到它，用户可见入口仍然只有面具的「操作」按钮；壳无后台服务、无常驻进程，退出即结束
* `action.sh` 彻底不用 `-a VIEW -d http`：先探活面板（不通就拉起 aeui 并等它真 LISTEN），再用 `-n` 拉起壳；壳没装时回显面板地址并提示重刷
* `customize.sh` 装机时静默 `pm install -r -d` 装壳；`uninstall.sh` 卸载模块时一并 `pm uninstall`，不留空壳
* 检测第 11 段按新规范重写：`webroot/` 判 FAIL、`bin\shell.apk` 缺失判 FAIL、出现 `-a VIEW -d http` 判 FAIL、没有 `am start -n com.autoegress.shell/` 判 FAIL

### v4.9.8 - 12.12.2026
* 「操作」按钮改为点一次直达面板：探活 `127.0.0.1:8080`，不通就先拉起 aeui 并等它真的 LISTEN，再 `am start` 打开 `http://127.0.0.1:8080/`。不再有任何中间页、不再起第二个 httpd
* 只有用户点按钮才会弹出，平时不自动弹；面板没起来时直接报错并指向 `ui.log`，不跳空白页
* 检测第 11 段改成「恰好一次 am start 且目标只能是 `http://127.0.0.1:8080/`」：次数不对、指向别处、出现 `httpd`/`busybox`/`webroot`/`1808x` 都判 FAIL

### v4.9.7 - 12.12.2026
* 检测套件加反向判死：模块里出现 `webroot/` 直接 FAIL；`action.sh` 去掉注释后若仍含 `am start` / `httpd` / `busybox` 也 FAIL。以后任何人（包括我）再按旧规范加回浏览器入口，检测就会先拦下来
* 页面体检段去掉 webroot 分支，只扫 aeui 下发的那张 `page.html`
* `customize.sh` 里「入口页由 busybox httpd 从 webroot/ 起」的旧注释改成纯函数入口的真实描述

### v4.9.6 - 12.12.2026
* 「操作」按钮改回纯函数入口：不起 busybox httpd、不 `am start`、不开浏览器，只做两件事——面板进程不在就用同一套方式拉起来，然后把面板/内核/守护/接管范围四项状态回显到管理器
* 删掉上一版按骨架规范加的 `webroot/index.html` 跳转页与整套 httpd 端口递推入口。规范第 13 条那套入口是给"没有常驻面板的模块"用的兜底，与本模块既定的"废弃浏览器唤起、只留面具纯函数入口"相冲突，规范让路
* 面板仍由 aeui 在 127.0.0.1:8080 常年提供，不再有任何自动弹浏览器或装 APK 的行为
* 清掉 guard.sh 里关于壳 App 入口的残留注释（壳应用已在 v4.9.5 移除）

### v4.9.5 - 12.12.2026
* 分应用接管列表改显示应用名：后端按 `pm list packages -3 -f` 拿到每个包的 APK 路径，直接解包内 `AndroidManifest.xml`（二进制 AXML）取 `application` 的 `android:label`，是 `@string` 引用时再解 `resources.arsc` 按资源 id 取字符串（优先默认配置、其次中文）；名字取不到才退回包名。面板主行显示应用名、下面小字显示包名，筛选框同时按两者匹配——之前只显示包名，勾选时根本认不出是哪个应用
* 解析结果进程内缓存，开机时后台预热一遍，列表打开不再卡等；`pm` 不支持 `--show-label`、`dumpsys` 只给资源 id、机器上没有 aapt，所以自己解包是唯一干净做法
* 入口改成骨架规范那套：`webroot/index.html` + `action.sh`（busybox httpd 起在 127.0.0.1，端口从 18080 起逐个试，占到哪个用哪个）；页面本体仍由 aeui 在 8080 下发，跳转页先探活再跳，面板没起来会给出提示而不是白屏
* 彻底删掉旧入口：`bin/shell.apk` 与壳应用源码目录一并移除，`customize.sh` 里补装壳、设壳权限两段删掉。模块不再安装任何 APK，管理器里的「操作」按钮是唯一入口

### v4.9.4 - 12.12.2026
* 页面按骨架页面模板对齐（发布规范第 13 条）：补 `color-scheme` 与明暗两套 `theme-color`、顶部安全区 `env(safe-area-inset-top)`、`overscroll-behavior`、`touch-action: manipulation`、`-webkit-text-size-adjust`，高度改 `100dvh`
* 开关滑块从「改 `left` + `transition: all`」改成「只动 `transform` + 强 ease-out」，按压反馈统一 `scale(0.97)` / `scale(0.96)`，`:active` 即时响应；`:hover` 全部包进 `@media (hover: hover) and (pointer: fine)`
* 输入框与文本域字号提到 16px，聚焦不再把整页放大；数字统一 `tabular-nums`，刷新时不左右跳；正文宽度收到 65ch
* 可点控件补 `-webkit-touch-callout: none` 与 `user-select: none`，长按不再弹菜单或选中文字；补 `prefers-reduced-motion` 降级（保留颜色/透明度反馈）
* 检测套件 `tools\check.ps1` 从 suite 6 同步到 suite 8：补上骨架新增的「页面体检」段（禁缩放 / `transition: all` / `ease-in` / `scale(0)` / 外链资源 5 项判 FAIL），并把扫描范围扩到本模块根目录的 `page.html`（aeui 直接下发的那张，原来的体检只扫 `webroot/` 会漏掉它）
* 第 11 段「有页面没有 action.sh」「action.sh 首行不是 shebang」由 WARN 升为 FAIL，与骨架套件一致

### v4.9.3 - 12.12.2026
* 修关闭/失败放行路径的共享链冲突：`clear_rules` 原来整链 `-F AE_OUT` + `-X AE_OUT` + 删 `OUTPUT -j AE_OUT` 挂载，关一次总开关就会把 dns-filter 的 `53 → 15533` 与外部模块的 `1081` 条目一起清掉，对方重放后继续互删；现在关闭态只收回本模块自己写的东西（旧版残留条目 + 独占的 v6 链），`AE_OUT` 挂载与别人的条目一律不动
* 关闭态与 failopen 的判定改成本模块独占特征（`AE6_OUT` 存在、`AE_OUT` 里还有 `to-ports 7892/1053`），不再拿共享链的挂载当「还在接管」的证据——那个挂载永远在，旧写法会每 2 秒白清一次
* 至此本模块对 `AE_OUT` 只剩「挂载 + 只清自己条目」，与 dns-filter、GitHub 加速模块的规则可以长期共存

### v4.9.2 - 12.12.2026
* 重做「分应用代理」，改名为「分应用接管」，实现方式整体换掉：上一版用 per-UID iptables 白名单（`appuids.txt` + 7892 重定向），线上一轮净增 12 条规则、20 秒一轮越堆越多；这版改为 mihomo 原生 TUN，`auto-route` + `include-android-user:[0]` + `include-package:[勾选的包名]`，按包名在路由层接管，**本模块不再写任何 iptables 重定向规则**
* 默认白名单为空 → `tun.enable=false`，内核不接管任何流量（「平时不占流量、按需才接管」的默认态）
* 规则层删净旧逻辑：`AE_OUT` 里 `53 → 1053`（含 4 条重复 uid0 规则）、全量 `tcp → 7892`、`dns_whitelist` / `dns_prio` / `dns_tcp_fix` / `clean_bad` / `off_sites` / `site_cidrs` 六个函数与全部调用点一并删除，不再保留兼容分支
* `AE_OUT` 退化为共享链宿主：只保留挂载点与 v6 阻断链 `AE6_OUT`，其余模块（dns-filter）插进来的规则原样共存，不再被本模块 `-F`
* 启动时 `purge_legacy()` 清上一版残留：`to-ports 7892`、`--dport 53 → 1053`、`AE_QUIC` / `AE_QUIC6` 链，按 `-D` 返回值循环，不靠字符串 grep
* `redir-port: 7892` 从主配置与最小兜底配置中删除；`rules_ok` / `core_port_ok` / `dedup_core` 判活口径统一改 `127.0.0.1:9090`
* aeui 新增 `/api/apps`（`pm list packages -3` 返回已装三方包名 + 当前白名单）；`/api/cfg` 支持 `tun_pkgs`，去重后逐条校验包名（只允许字母数字点下划线，防写坏 config.yaml）
* 保存白名单后立刻重写 `config.yaml` 的 `tun.include-package` 并热载内核（走 `reloadConfigRules`：重算 → 落盘 → 快照 → reload → 校验，失败回滚），不重启手机、不重拉订阅
* 设置页「分应用接管」面板：展开才加载列表、包名搜索、逐项勾选、整表提交，空名单显示「未接管（全机直连）」
* 入口脚本与验收项同步：`verify.sh` 内核判活改 7890 + 9090；`features.md` 内核与分应用两项按新实现重写

### v4.8.9 - 12.12.2026
* （已作废，仅留档）设置页「分应用代理」用 per-UID iptables 白名单实现，装机后规则抖动、与 dns-filter 抢 53 入口，被本版整体替换

### v4.8.8 - 12.12.2026
* 设置页新增「自动流量」：总开关 + 5 项逐项开关（每日全量 / 池内补测 / 直连面探测 / 吞吐采样 / 卡死扫描）
* 后端 settings.json 新增 `flow_off` 与 `flow_off_items`；缺键一律按开启，升级后行为不变
* 五项循环入口各自接 `flowItem` 判断，总开关关掉时一律不执行；首页手动按钮不受影响
* `/api/cfg` 扩展 `flow_on` / `flow_items`，键做白名单校验，拼错的键整个请求拒绝、不落半保存状态
* 删除 `src\main.go.bak.20261210`（违反「禁止 `_old` / `bak` 命名」的旧源码备份）
* 补测结论落盘：`stale refresh` 以前只更新内存并重排，不写 `speed.json`，重启后整轮结果丢失、池表回落十几小时前的旧样本；现在测完即冻结落盘，内存/磁盘/排序同源
* 补测整轮全灭（候选全部不可达）判为上游抖动，结论丢弃、不写盘不重排，池表保持原状
* 检测套件同步骨架 suite 7：功能段首次 FAIL 后等 8 秒复测一次，两次都失败才判失败——内核 failopen 重启有约十秒出站空窗，原来的单次判定会把抖动记成功能缺陷；复测转绿时首轮原因写进说明，不隐瞒
* 补回缺失的 `tools\deploy.ps1`（README 与骨架技能都写「每模块自带」，autoegress 实际一直缺），装机仍走 Magisk 官方安装器

### v4.8.6 - 12.11.2026
* 首页两个测速按钮改为：「全量测速（全部节点）」与「重拉节点并全量测」；原「池内测速（15 条）」入口删除
* 新增 `/api/refull`：重拉全部订阅 → 重建配置 → 全量测速，全程异步，页面按 mx 进度收尾
* 修全量进度误报：旧前端按固定 3 次轮询就报「完成」，全量实际要跑几分钟；现在轮询到 `mx.run=false` 才收尾
* 修测速互斥：旧字段 `mxRunning` 只读不写、永远 false，手动全量、每日静默、重拉可并发；改由 `matrixBusy` 原子闸门统一串行
* 检测套件同步骨架 suite 5（`check.ps1` / `verify.ps1`）

### v4.8.5 - 12.11.2026
* 深睡网络保持：规则重建时关闭 wlan0 网卡省电，避免 ColorOS 深睡（Doze）降频/断链导致凌晨全量无网可测
* 实测：强制 deep idle 150 秒，carrier=1、ping 外网 3/3，省电始终保持 off

### v4.8.4 - 12.11.2026
* 每日静默全量：凌晨 02:00–05:00、WiFi 承载、屏幕熄灭三项同时成立才启动一轮完整测速，24 小时内只跑一次
* 测速期间冻结池：暂停开机恢复池、订阅重建与增量补测，整轮结束一次性重排下发
* 结果侧保护：本轮可达少于 3 条，或旧池首选 5 条全灭时判为外部网络异常，整轮结论丢弃，池表与排序保持原状
* 触发不用移动数据、不要求充电；失败不记时间，下一个窗口内重试

### v4.8.3 - 12.11.2026
* 关站语义重构：关闭的站由本模块放行，不再替它改直连；不再删除外部加速模块的 ghsni/1081 规则
* 验收脚本改用骨架认可的 ok/fail 封装，名称与 features.md 逐字对齐（原 p/f 写法对账不上，判 FAIL）
* 生命周期脚本补 svc.start 打点、MODDIR 改兜底写法，动态检测能判执行状态
* 检测套件同步骨架新版 check.ps1 与 verify.ps1（suite 4）

### v4.4.2 - 12.9.2026
* 排序模块整段重写：删掉实时版与快照版两套并行实现，只保留唯一口径
* 覆盖判定收紧：可达标记与吞吐样本必须同时新鲜，旧标记不再把死线撑成满覆盖
* 页面读数、可用统计、入池准入、兜底清单全部与排序同源，不再各算一套
* 顺带修正：覆盖有值但吞吐为 0 时排序退回按名字的错误

### v3.7 - 4.24.2024
* Magisk v27 fix

### v3.6 - 2.16.2024
* Update magisk delta support (now called kitsune)
* Add support for APatch
* Add support for magisk atomic mounting (in theory)

### v3.5 - 9.11.2023
* Define SERVICED, POSTFSDATAD, and SYSTEM_ROOT if not already defined - were removed or renamed in magisk 26.2 and 26.3 for no good reason :/

### v3.4 - 9.3.2023
* Bug fix for boot-completed scripts

### v3.3 - 8.13.2023
* Updates for KSU
  * min ksu version now v0.6.6
  * added support for boot-completed scripts

### v3.2 - 8.11.2023
* Bug fixes for custom partitions

### v3.1 - 7.25.2023
* Add override for extra partitions in event you have workaround for support for regular magisk installs

### v3.0 - 7.10.2023
* Add support for KSU modules
* Add support for magisk delta
* Add support for other partitions - note that you need magisk delta or ksu installed to use these
* Make debug default behavior, remove flag
* Fix uninstall script so it'll clean up files outside of module folder if user manually deletes module folder

### v2.1 - 5.24.2023
* Update variables for magisk 26

### v2.0 - 1.29.2022
* Update for magisk 24
  * Added zygisk module support
* Misc fixes

### v1.8 - 11.21.2021
* Fix for magisk canary
* Minimum magisk version now 20.4

### v1.7 - 9.9.2021
* Small fix for magisk canary

### v1.6 - 9.12.2020
* Updates for latest magisk - minmagisk is 20 now
* Added back ro.build.product to device_check for older roms
* Moved credits so it'll work with latest magisk mod template

### v1.5 - 3.27.2020
* Have debug log be part of regular log, remove superfluous stuff, module dev can just add what they want
* Removed addon runtime confusion - all scripts are install.sh now
* Added manufacturer option to device_check
* Fixes for Magisk 20.4

### v1.4 - 2.20.2020
* Add more vendor perms
* Fixed uninstall.sh script install behavior - it'll install if there's files outside of modpath or if there's custom logic at the top of it
* Misc bug fixes

### v1.3 - 1.22.2020
* Move debug log to same location as magisk log - Download folder
* Add proper chcon for vendor files - fixes various issues with audioflinger and maybe more with android Q
* Remove empty folders after moving files for DYNLIB
* Fix api check bug

### v1.2 - 1.17.2020
* Fixed bug in debug log
* Fixed DYNLIB so it won't move empty files (replacements) to vendor
* Magisk manager only installs now - will automatically remove module if flashed in recovery
* Removed extra crap that was needed for recovery installs
* Removed common/uninstall and upgrade scripts, no need for them anymore
* Removed mount_part function - no need for it now since recovery is no longer supported - just remount partition as rw
* More in line with regular magisk module template now - flashing zip always installs/upgrades mod. To uninstall, use magisk manager

### v1.1 - 1.11.2020
* No longer use .core - it'll be deprecated soon
* Fix for uninstall
* Fix bug in debug function during uninstalls
* Misc fixes

### v1.0 - 1.4.2020
* Initial release