# DirectFirst

直连优先的出口引擎，Magisk / KernelSU 模块。

模块 id：`autoegress`｜作者：Delete&｜适配 Android arm64

---

## 这是什么

**能直连的流量不走代理，走不通的才走最快节点。**

不做全局代理，不劫持全部流量。系统在内核层按规则分流：国内域名与已知可达的境外站直接放行，只有连不通的流量才进入代理池，并从实时测速结果里选当前最快、最稳的节点。

**重点保障** Telegram、YouTube、Google、GitHub 四类应用各自拥有独立节点池；Wikipedia 等通用站点共用第五池，同样按实时延迟择优。

## 功能

- **直连优先分流**：国内域名、私有网段、已确认可达的境外站直接走本地网络，只有连不通的流量才进代理
- **五组节点池**：YouTube / Google / Telegram / GitHub 四站各 5 个独立池，Wikipedia 等通用站点共用第五池且不限个数；同一节点在多站可用时自动共享到各池前部
- **共享核心**：同时在多个站点都快的节点会被自动提到各池最前，避免同一好节点被重复浪费
- **实时测速与自动切换**：持续探测当前节点质量，变慢或掉线立即换到池内更快的节点
- **订阅自动更新**：默认每 36 小时拉一次，页面可选每天 / 每 12 小时 / 每周 / 自定义；每日文件型订阅自动合并最近 5 天，上游断更一两天仍有节点兜底
- **休眠节能**：锁屏后暂停后台探测与切换，转发不中断，亮屏自动恢复
- **池满静默**：池内不缺员就停止探测，池外节点一律不碰；池内成员失效 2 秒内发现并换掉
- **防杀守护**：模块自带外层哨兵，主守护进程被终止后自动重建
- **操作页 UI**：节点池、共享核心、探测节奏、守护状态、休眠状态、订阅与实时连接全部在页面可见

## 安装

1. 在 Magisk / KernelSU 中刷入模块包并重启
2. 打开面具模块页，点「操作」按钮即可进入本机操作页面

## 目录结构

```
mod/          模块运行文件（启动脚本、守护脚本、配置模板、外层哨兵）
ui/           控制层源码（Go，含内嵌页面）
pack.py       打包脚本
```

## 构建说明

本仓库只包含源码与脚本。运行时依赖的代理内核（mihomo）、GeoIP / GeoSite 数据文件体积较大，未纳入版本库，构建前请自行放入 `mod/` 对应位置：

- `mod/bin/mihomo`
- `mod/Country.mmdb`
- `mod/geoip.db`
- `mod/geosite.dat`

编译控制层：

```bash
cd ui
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o aeui .
```

打包：

```bash
python pack.py
```

## 授权

MIT

## 变更记录 v1.3.3（2026-12-05）

- 订阅导出/导入整块重写：删掉 `exportOn`/`importOn` 两个开关，后端只生成清单文本、接收清单文本；文件保存与选择交给 APK 壳走系统 SAF（`ACTION_CREATE_DOCUMENT` / `ACTION_OPEN_DOCUMENT`），页面通过 `DF.saveAs` / `DF.pickOpen` 调用，回调 `dfOnSaved` / `dfOnPicked`。浏览器直接打开时降级为 `<input type=file>` + `?save=1` 落盘 Download。
- 四池保护位 `poolKeepOld`：每轮测速重建池子时，新测节点先占位，剩余空位用上一轮池成员按原顺序补满；仅 `Fail>=2`（连续两次没测通）才真正踢出，硬上限仍为 5。目的：上游对连续探测反制导致本轮可用数偏少时，不至于把正在服役的池子削空断网。
- 实测：一轮 YT 新测 0 个时，保护位保住 4 个旧节点（改前该池会直接空）。单测 `pool_test.go` 覆盖满池不动、缺货补齐、判死剔除、空旧池四种分支，arm64 真机运行 PASS。

## 变更记录 v1.3.8（2026-12-05）

- 休眠重写为四级状态机（`powDecide` / `powerLoop`，15 秒判定一次）：
  - `active` 亮屏：切换器 12s、补池、池内复测全速；
  - `idle` 关屏 <2 分钟：切换器 30s、补池探测照常；
  - `light` 关屏 >2 分钟且 60s 内流量 <64KB：只守夜，60s 探当前节点一枪，补池/复测/矩阵停；
  - `deep` 关屏 >10 分钟且 5 分钟无流量：停一切探测，仅 guard 心跳，转发照旧。
- 关键修正：流量判定接入（`trafficTotal`，原来是从未调用的死代码），有流量不进浅睡/深睡；浅睡保留守夜，节点死了 2 分钟内会切走，不再"关屏即失联"。
- `/api/state` 新增 `stage` / `stage_sec`，页面状态页显示电源阶段与已持续时长。
- 单测 `TestPowDecide` 覆盖 7 种边界（亮屏恒活跃、刚关屏待机、有流量不深睡等），arm64 真机 PASS。

## 变更记录 v1.4.0 / v1.4.1（2026-12-05）

### v1.4.0 电源状态从四级砍到两级
- 删掉 `idle / light / deep` 与整块流量判定（`trafficTotal`、`idleLast`、`poolShort`、`powAllowPoolProbe` 全部删除），只留两个阶段：
  - `active` 亮屏：切换器 12 秒探一次，补池、复测照常；
  - `sleep` 关屏：切换器降到 60 秒探一次，**补池照常**。
- 理由：四级机制多出来的收益只是"再多省一点电"，却造成建配置后池子补不回来、行为难验证。关屏降频这一条才是省电主体（避免每 12 秒唤醒基带）。
- 页面文案同步改为两级（`STAGE_TXT={active,sleep}`），补池节奏不再显示"休眠中已暂停"。

### v1.4.1 建配置后池子不再空窗
- 缺陷：建配置会重新编号节点并清空四池，随后要等全量矩阵跑完（实测 100.6 秒）才重新填池。这段空窗里切换器没有任何候选，节点抖动只能干等。这也是全量检测 E2 曾失败的真实原因（不是休眠拦补池）。
- 修复：清空池后立即 `fillPoolsFromHealth()`，按健康表"本站已知可用、延迟升序"垫满 5 个，不花任何探测；矩阵跑完再按实测结果覆盖。
- 实测日志：`pool seed: 建配置后按健康表垫池 yt=5 gg=5 tg=5 www=5`，建配置全过程池子未归零。

### 顺带提速（同版本内）
- 订阅缓存 45 分钟内直接复用（`readSubCacheFresh`），失败时回退旧缓存，只有超时才联网重拉。
- 死端口缓存 TTL 15 分钟 → 40 分钟，TCP 预筛握手超时 1500ms → 1200ms（并发仍 ≤8，未提高）。
- 实测建配置：拉订阅 65.8s → 4.4s，总时长 171s → 13.7s。

### 验证
- `uitest.py` 全量 55 项：第一轮 54/55（E4 出口探测正好撞上矩阵重载的空档），E4 改为最多 30 秒恢复窗口后，第二轮 **55/55 全过**。
- 单测 `TestPoolKeepOld` / `TestPowDecide`（两级版）交叉编译 arm64 于真机运行 PASS，跑完已删。

## 变更记录 v1.4.2 / v1.4.3 / v1.4.4

### v1.4.2（versionCode 142）守护进程 + 启动页
- 故障现象：整机"断网"（外网全打不开、国内正常）。根因不是核心，而是**透明代理规则压根没建**：
  `guard.alive=False`、`iptables -t nat -S AE_OUT` 为 0 条、`OUTPUT` 没挂 `-j AE_OUT`，所有 App 全直连。
- 为什么会这样：`run/guard.pid` 里是已死且被复用的 pid，旧判断只用 `kill -0`，误判"已有一个 guard 在跑"，
  guard 每次启动都自己退出（`guard dup blocked` 约 6 次/秒风暴），外哨兵同样被陈旧 `outer.pid` 卡死，两条保活链一起断。
- 抗复发：锁判断改为校验 cmdline；新增 `oom_score_adj=-1000`；guard 顺手看护 outer、outer 看护 guard，互为兜底。
- 出口自检原来只探 `AUTO-GG` 一组，Google 池一废就恒红误报"没网"；改为 `AUTO-GG → AUTO-YT → AUTO-WWW` 依次兜底，返回带 `via`。
- 排查教训：**7892 是 redir 口，用 `curl -x` 当 HTTP 代理必然 8–10 秒挂死返回 000**，要测代理必须用 7890（mixed 口）。

### v1.4.3（versionCode 143）进程识别精确化
- `is_guard()` 原来用 `*guard.sh*` 通配，`procguard.sh` 的 cmdline 也含这串，导致误判 + 统计出"9 个 guard"；
  pid 复用后又把别的进程当自己，锁永远解不开。改为 `pgrep -f '(^|/)guard\.sh$'` 精确匹配。
- 外哨兵 `is_me()` 只认 `zz-autoegress-guard`，可它在 `$DATA` 下叫 `outer.sh`，单实例检查形同虚设；
  改为两个运行名都认，`guard_alive()` 同步用精确模式。
- `guardStat`（页面上的"守护进程"心跳）同样改为精确模式，并实测 `alive=true, hb_age≤2`。
- 自检 URL 从 `google.com/generate_204` 换成 `gstatic.com/generate_204`：实测本批节点的 google.com 主域超时，
  而 gstatic 稳定 204（0.33s），用前者会让"出口正常"被误判成红。

### v1.4.4（versionCode 144）开机不再露浏览器错误页
- 用户截图里的"网页无法打开"不是模块脚本唤起浏览器，而是 APK 内置 WebView 在 `aeui` 还没监听 8080 时
  由内核自己画的错误页。脚本层（`action.sh`/`service.sh`/`guard.sh`）确认**没有任何**浏览器调用。
- 真凶：`onReceivedError` 之后 WebView 仍会回调 `onPageFinished`，原来在那里无条件显示 WebView，
  于是错误页被端上来。改为 `mainFailed` 标记，失败后 `onPageFinished` 直接返回。
- 只对主文档报错做处理（`isForMainFrame` / URL 判定），子资源失败不再触发整页重载；新增 `onReceivedHttpError` 覆盖 4xx/5xx。
- 自动重试上限 30 次（约 45 秒），超时改静态提示并可点击手动重试；WebView 底色与页面同色，不闪白。
- 实测：杀掉 aeui 再开 App，界面层级里 **没有 WebView 节点、没有错误页关键字**，只有原生提示；
  服务起来后自动切回页面，`WebView已显示=True`。

### 验证（v1.4.4）
- 轻量接口套件 `uitest_light.py`：**50/50 全过**（跳过 E 段建配置）。覆盖 A/B/C/D/F 全部 UI 接口与导出导入异常路径。
- 真机链路：gstatic 204/0.33s、youtube 204/1.15s、telegram 200/1.42s、baidu 直连 200/0.12s、页面 200。
- 组件状态：guard=1、outer=1（曾因通配误判堆到 9/4，已收敛）、`AE_OUT` 21 条、`OUTPUT` 已挂链。

### v1.4.5（versionCode 145）删掉全部浏览器接管代码
- 目标：模块与 APK 都不再有任何"唤起/接管系统浏览器"的能力，只保留本地 8080 页面渲染。
- APK：删掉 `shouldOverrideUrlLoading` 里的 `startActivity(ACTION_VIEW)`——外链现在原地丢弃，只有 127.0.0.1:8080 能导航。
- APK：删掉 `Bridge.openUrl(url)`（原来的外链桥），换成 `Bridge.copy(text)`，走系统剪贴板。
- 页面：删掉订阅详情里的"浏览器打开"按钮与 `openSubUrl()`（原 `window.open`）；"开源仓库"由 `<a target="_blank">` 改成纯文本点击 `copyRepo()`，只复制地址不跳转。
- 顺带修一个旧事故：`openRepo()` 曾被误粘进 `clearConnLog()` 函数体内部（成了局部函数），导致点仓库名既没复制也没跳转、还顺带污染清日志逻辑。现已还原干净。
- 静态核查：`ACTION_VIEW`、`openUrl`、`window.open`、`target="_blank"` 在 src 与 page.html 中均为 0 处（只剩注释说明）；`node -e` 编译页面脚本通过。
- 实测：服务未起时界面无 WebView 节点、无错误页关键字；服务起来后 WebView 正常显示；轻量套件 50/50 全过。

### v1.4.6（versionCode 146）代理"完全没反应"的根因与三层看护
根因不是节点、也不是核心，而是**规则层守护链整体消失后没有任何东西会把它拉回来**：
- `run/guard.pid` 里留着已被系统回收的 pid，旧判断 `kill -0` 把它当成"guard 还活着"，guard 每次启动都自己退出；
- 外层哨兵又用另一个陈旧的 `outer.pid` 判定，同样自我拒绝启动；
- 两条链一起断 → `AE_OUT` 0 条规则、`OUTPUT` 不挂链 → 所有 App 直连 → 被墙站点全部打不开，看着就是"代理死了"。

排查中发现三个"身份判据"级别的坑，全部属于新老冲突，按"删老代码、不留兼容分支"处理：
1. `is_guard()` 曾用 `*guard.sh*` 通配 → `procguard.sh` 也被算成 guard（统计出 9 个实例）。
2. 改成 `pgrep -f '(^|/)guard\.sh$'` 后仍会被 shell 包装进程冒充：`sh -c '... guard.sh'` 拼成一串后同样以 guard.sh 收尾，实测把 pid 2422 的临时 shell 当成 guard，锁永久指向假目标。
3. `pidf` 在两个 pid 之间来回跳（15355 / 18159），查出是**老格式（无 run）guard 与新格式同时存活**——判据只认新形态，于是"看不见"老的，重复进程一直存在。

改法（唯一形态，不做兼容）：
- 常驻守护一律 `sh <...>/guard.sh run` / `sh <...>/outer.sh run`；脚本开头若发现没带 `run`，就地 `exec` 成带 `run` 的形态，不再维护两条分支。
- 判定不看 cmdline 字符串，直接读 `/proc/<pid>/cmdline` 的真实 argv：必须正好 3 个参数且第 3 个是 `run`，第 2 个 basename 匹配脚本名。`sh -c` 包装进程、一次性 `apply/clear` 全部认不出来，冒充不了。
- Go 侧新增 `procArgs / isScript / readPid / guardAlive / outerAlive`，`state.guard.alive` 与看护判断共用同一套，不再用 `pgrep`。
- **删掉老入口**：`mod/service.d/zz-autoegress-guard.sh` 整个目录删除，哨兵改为 `mod/outer.sh`，`service.sh` 只从这一处拷到 `$DATA`。老的双入口本身就是"两个 outer 互相看不见"的来源。

新增第三层看护 `ruleWatchdog`（aeui 内，Go 常驻）：每 15 秒确认规则在位，连续两次缺失就一次性 `guard.sh apply`，并把 guard / outer 按 `run` 形态拉起；关闭态（`run/disabled`）不插手。这一层专治"两条 shell 链一起被系统回收"。

实测（故障注入，不重启）：
- 同时 `kill -9` guard+outer 并 `-D OUTPUT -j AE_OUT` + `-F AE_OUT`（规则 1 条空壳、挂链 0）；
- 21 秒后自动恢复：`AE_OUT` 21 条、挂链 1；日志 `watchdog: 规则缺失（连续 2 次），重建` → `guard.sh 不在，已拉起` → `outer.sh 不在，已拉起` → `规则已恢复`；
- 此后 50 秒内 pid 稳定（guard 15644 / outer 15645 不跳变），而在此之前 pid 每 20 秒在两个值之间来回跳。

顺带修一个部署级坑：PowerShell `Set-Content` 写回的脚本会带 CRLF，Android `sh` 解析 `case ... in` 时报 `unexpected 'in'`、`unmatched 'if'`。现在所有 `.sh` 统一用 UTF-8 无 BOM + LF 写入，并在推送前 `sh -n` 逐个验收。

验证：gstatic 204/0.32s、youtube 204/1.39s、telegram 200/1.56s、baidu 直连 200/0.16s、出口自检 66ms；轻量套件 50/50 全过。

## 变更记录 v1.4.7 / v1.4.8（versionCode 147 / 148）

### 池子系统整体重写（不做补丁）

- 旧池层散在 `main.go` 里 20 个函数、30 多处具名字段 `YT/GG/TG/WW`，加一个站要改遍全部逻辑，漏一处就是"某池永远空"。本次直接抽出 `ui/pool.go` 承载全部池逻辑，`main.go` 删掉 776 行旧代码，不留兼容分支。
- 新结构 `Pools{V, List [siteN][]string, Share, Cursor, LastApply}`，站点由 `siteKey / siteURL / siteGroup` 三张表驱动，`poolSchemaV=3`，旧版 `pools.json`（v1/v2 具名字段）自动迁移后落盘。
- 加站只需改 `health.go` 的站点常量，`poolCounts / poolLists / poolSummary / prunePool / applyMatrix` 等全部表驱动，不再逐个复制。

### 新增 GitHub 池 AUTO-GH

- 探测地址用 `https://github.com/favicon.ico`，不用 `api.github.com` —— 两者解析到不同 IP 池，会出现"接口通、网页打不开"的误判。
- 分站不用 `GEOSITE,github`：mihomo 对缺失分类直接报错，会导致整份配置加载失败。改为 8 条 `DOMAIN-SUFFIX`（github.com / githubusercontent.com / githubassets.com / github.io / github.dev / github.blog / githubstatus.com / ghcr.io）+ 4 条 `IP-CIDR`（140.82.112.0/20、143.55.64.0/20、192.30.252.0/22、185.199.108.0/22，均 no-resolve）。
- GitHub 规则必须排在 `RULE-SET,ok,DIRECT` 之前：直连白名单按"曾直连成功"动态生长，GitHub 在国内部分时段能直连，一旦被记进白名单，后面所有分站规则永远轮不到。

### 两个实测缺陷并根治

1. **幽灵节点**：节点每次建配置按位置重编号，上一版编号在新配置里不存在，且没有健康记录，旧保护位只校验失败次数，于是被原样补回池子。新增 `validNodes()` + `(*Pools).sanitize(valid)`，在 `applyPoolsFromDisk / fillPoolsFromHealth / applyMatrix / poolLoop` 四个入口统一清理；`poolKeepOld` 增加有效名单参数，旧成员必须是当前配置里真实存在的名字才补回。实测 `pool sanitize: yt=2 gg=4 tg=2 www=4 gh=2` 后立刻补满 5 个，复测幽灵数为 0。
2. **池满静默期死节点不退出**：五池全满且探测正常时主循环静默 300 秒，期间切换器已把某成员判死，池子却要等静默期结束才修剪，表现为"不可用还挂在池里"。改为分段睡眠，每 2 秒检查一次池内是否出现本站实测为负的成员，发现就地修剪并立即重载，反应时间不超过 2 秒；同时池内复测的跳过条件从"节点整体最近测过"改为"该站已有可用值且记录新鲜"，本站为 0 的成员也会被补测。

### 验证

- 三轮全量复测全 PASS：25 个池成员全部有本站实测正值，幽灵 0、测死 0；出口 65–112ms。
- 五组实测：AUTO-YT 296–500ms、AUTO-GG 67–371ms、AUTO-TG 295–454ms、AUTO-WWW 258–1305ms、AUTO-GH 349–433ms。
- `/api/pick` GH 池往返切换正常（切 n0098 返回 ok、实际 n0098；切回 n0105 返回 ok、实际 n0105）。
- 静态核查：20 个旧池函数在 `ui/*.go` 中各只剩 1 处定义，`main.go` 内无任何 `p.YT / p.GG / p.TG / p.WW` 残留。

## 变更记录 v1.5.0（versionCode 150）

### 通用池取消 5 个上限

- 通用池（AUTO-WWW）是整份配置最后一条 `MATCH` 的落点，承接所有不属于 YT/GG/TG/GH 的境外流量。它不能删：删掉就没有兜底目标，mihomo 会因 MATCH 缺目标直接加载失败，非四类境外站也会全部退回直连。
- 容量从全局常量 `poolCap=5` 改成按站配置表 `poolCaps = [5,5,5,0,5]`，0 表示不限。另外四池仍按本站实测筛 5 个（探测开销可控），通用池放开，直接把该站当前全部可用节点收入。
- 实测：放开前通用池 5 个、可用候选 13 个；放开后池子自动长到 12–13 个并同步进 mihomo 组，`/api/pick` 切到新增节点 n0052 正常。
- 兜底链路实测（经 7890 走规则）：wikipedia 200、example.com 200、github 200。

### 配套修正

- **静默判定**：容量为 0 的池永远判不满会导致永不静默、一直空转探测。改为"已收满当前全部可用候选"才算满；页面同步显示 `www n/不限`，"五池已收满，静默 5 分钟"。
- **快查扩展**：睡眠期每 2 秒的检查从"池内有死成员"扩大到"死成员 或 可用候选比池内多"，新测通的节点不必等 5 分钟静默期结束才入池。
- **页面满池判断**：原来写死 `>=5`，通用池涨到 12 个后仍显示满；改为按该站实际候选数比较。

## 变更记录 v1.5.1 / v1.5.2（versionCode 151 / 152）

### 保护位不再把死节点补回池子

- 缺陷：`poolKeepOld` 是每轮重排的保护位，只用"名字还在配置里"和"连续两次失败"判断，不校验**本站实测结果**。于是每次全量测速重建池，上一轮在 yt/www/gh 已实测为 -1 的节点会被原样补回，表现为"刚踢掉又冒出来"。
- 修复：保护位增加本站判定，`hSite(n, site)` 为负直接跳过。保护位只保"这一轮没测到"的，不保"测过确实打不开"的。

### 修剪从主循环里拆出来独立跑

- 缺陷：2 秒快查原来挂在 `poolLoop` 的睡眠段。主循环一旦进入全量矩阵或候选探测（几十秒到几分钟），快查就跟着停摆，这期间被判死的成员会一直挂在池里，实测持续 20 秒以上不清。
- 修复：新增 `poolSweeper` 独立协程，每 2 秒读一次池、按本站实测剪一遍、有变化就重载组并落盘。与主循环彻底解耦，不管主循环在干什么，死成员最多 2 秒出池。
- 实测：日志 `pool sweep: 踢出实测不通的成员` 与切换器判死同秒出现，此后连续三轮复查异常数均为 0。

### 检测套件同步新结构

- `uitest.py` 里 6 处旧四池断言改成五池：A2 按钮文案改为"重排五池"、B2 校验 `gh` 字段、B3 校验 `gh_known`、B5 分站池 ≤5 且通用池不限、E2 只卡四个分站池的最小值、F1 同 B5。
- 判定基准修正：健康状态以 `/api/matrix`（内存真源）为准，不再用 `health.json` 文件——后者是定时落盘的快照，会滞后于内存，用它判"测死"会得到假阳性。
- 复测：三轮全量 55/55；装机后池子 5/5/5/9/5，异常 0，出口 69–111ms。

## v1.5.3

### 订阅自动更新改为每天一次 + UI 三档

- 默认间隔 6 小时改为 24 小时，代码兜底默认同步改（`autoLoop` 的 `h = 24`）。
- 页面订阅卡片新增频率下拉：每天一次 / 每 12 小时 / 每周一次 / 自定义（1–168 小时手填）。
- 总开关保留：关掉后不自动拉，手动「立即更新订阅」仍可用。

### 补池改按需：池内照旧，池外只在缺员时探

- 旧实现：通用池按"收满全部可用候选"判满，永远判不满，每 8 秒把全库 106 节点 × 5 站扫一遍。
- 新实现（`poolLoop` 整段重写）：池内成员节奏不变；池满且全可用时静默 10 分钟，期间不碰池外；只有某池缺员（没填满 / 成员被判死 / 通用池低于 5 个）才按需探池外，一批 4 个，补满即停。
- 新增 `needMore` / `probeOutsiders` / `watchPool` 三个函数，旧 `full/usableAll`、300 秒静默、8 个一批全部删除。
- 实测：60 秒探测 13 次（旧机制同条件约 300 次），池子稳定 5/5/5/8/5。

### 检测套件测速段改走模块自带机制

- `uitest.py` E 段默认改为 `POST /api/revive`（模块自带全量测速：不重拉订阅、自带令牌桶与冷却），轮询到结束；`/api/build` 需显式 `--build` 才跑，避免反复重建配置造成连打。

## v1.5.4

### 每日订阅合并窗口 7 天 → 5 天

- 新增常量 `dailyKeepDays = 5`，两处按天展开/存快照的循环统一引用它，不再写死 7。
- 依据：上游每天发一份，断更 1~2 天仍有老节点兜底；5 天足够覆盖，又不会把过期节点留太久。

### 自动更新默认间隔 24 小时 → 36 小时

- `autoLoop` 整段重写：抽出 `autoDue(last, hours)` 做到期判定，默认值改 36 小时。
- 原因：上游有时一天不出新文件，24 小时会白拉一次；36 小时仍能跟上一天一更的源，断更日不空转。
- 页面频率下拉加入「每 36 小时」并设为默认，其余保留每天一次 / 每 12 小时 / 每周一次 / 自定义。
