#!/system/bin/sh
DATA=/data/adb/autoegress
LOG=$DATA/guard.log
HB=$DATA/run/heartbeat
# fail-open 标记：aeui 判定内核不可用时写它，本脚本据此拆掉劫持、把流量放回直连。
FAILOPEN=$DATA/run/failopen
mkdir -p $DATA/run
cd $DATA || exit 1

log() { echo "$(date '+%m-%d %H:%M:%S') $*" >> $LOG; }

# 单实例锁：外哨兵、UI 总开关、手动拉起三条路径都可能启动 guard，
# 多实例会互相删/插 iptables 链，造成规则抖动。这里以 pid 文件为准做强互斥。
#
# 锁必须校验"那个 pid 到底是不是 guard"：pid 会被系统复用，只做 kill -0
# 会把别的进程当成自己，于是 guard 永远启动不了（实测 3544 被复用后整机规则全丢）。
is_guard() {
  gp=$1
  [ -n "$gp" ] || return 1
  [ -r "/proc/$gp/cmdline" ] || return 1
  # 身份只有一种形态：`sh <...>/guard.sh run`。
  # 不看"cmdline 字符串以 guard.sh 结尾"，因为 `sh -c '... guard.sh'` 这种包装进程
  # 拼起来同样以它收尾，会被当成 guard，锁就永久指向假目标（实测 pid 2422）。
  gn=$(tr -cd '\000' < "/proc/$gp/cmdline" 2>/dev/null | wc -c)
  [ "$gn" = "3" ] || return 1
  ga=$(tr '\000' '\n' < "/proc/$gp/cmdline" 2>/dev/null | sed -n '2p')
  gb=$(tr '\000' '\n' < "/proc/$gp/cmdline" 2>/dev/null | sed -n '3p')
  [ "$gb" = "run" ] || return 1
  case "$ga" in
    */guard.sh|./guard.sh|guard.sh) return 0 ;;
  esac
  return 1
}

# 别让系统在内存紧张时优先杀我们，规则一丢整机就"断网"
echo -1000 > /proc/self/oom_score_adj 2>/dev/null

PIDF=$DATA/run/guard.pid


# purge_legacy：删掉旧版留在共享链和 OUTPUT 上的条目。
# 只按特征删：7892 重定向、53->1053 劫持、QUIC 拒绝链、旧站点放行条目，带这些特征的都不是本版写的。
# 必须删净，否则升级后流量继续被送进已经不再监听的 7892/1053，表现为整机断网，
# 或者被旧站点 RETURN 直接放行、白名单里的包绕开内核。
purge_legacy() {
  _i=0
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qF -- '-j REDIRECT --to-ports 7892'; do
    _l=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -F -- '-j REDIRECT --to-ports 7892' | head -1)
    iptables -t nat -D AE_OUT ${_l#-A AE_OUT } 2>/dev/null || break
    _i=$((_i + 1)); [ "$_i" -ge 20 ] && break
  done
  _i=0
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -q -- '--dport 53 -j REDIRECT --to-ports 1053'; do
    _l=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -m1 -- '--dport 53 -j REDIRECT --to-ports 1053')
    iptables -t nat -D AE_OUT ${_l#-A AE_OUT } 2>/dev/null || break
    _i=$((_i + 1)); [ "$_i" -ge 20 ] && break
  done
  iptables -D OUTPUT -j AE_QUIC 2>/dev/null
  iptables -F AE_QUIC 2>/dev/null
  iptables -X AE_QUIC 2>/dev/null
  ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
  ip6tables -F AE_QUIC6 2>/dev/null
  ip6tables -X AE_QUIC6 2>/dev/null
  purge_out_legacy
}

# purge_out_legacy：清掉旧版写进 AE_OUT 的放行条目（本版一个都不写，留着就是脏数据）。
# 旧版会写：lo 放行、uid0 全放行、内网网段放行、站点 CIDR 放行、末条「全 tcp 直连」、
# 以及把 7890/7892/9090 端口放行。这些在本版已全部删除，但升级时不会自己消失。
# 判定必须精确：dns-filter 的 53 条目（带 --dport 53 或 to-ports 15533）一律不动，
# 外部模块的 1081 条目也一律不动——共享链是别人的地盘，只收回自己写的。
purge_out_legacy() {
  for _pat in \
    '-A AE_OUT -o lo -j RETURN' \
    '-A AE_OUT -m owner --uid-owner 0 -j RETURN' \
    '-A AE_OUT -p tcp -j RETURN' \
    '-A AE_OUT -p tcp -m multiport --dports 7890,7892,9090 -j RETURN'
  do
    _i=0
    while iptables -t nat -S AE_OUT 2>/dev/null | grep -qxF -- "$_pat"; do
      iptables -t nat -D AE_OUT ${_pat#-A AE_OUT } 2>/dev/null || break
      _i=$((_i + 1)); [ "$_i" -ge 20 ] && break
    done
  done
  # 网段/CIDR 放行：只认「-d 网段（可带 -p tcp）-j RETURN」这一种完整形态，
  # 带 --dport 53 或 owner 的 DNS 条目不会被这条正则匹配到。
  _i=0
  while :; do
    _l=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -E -- '-A AE_OUT -d [0-9]+(\.[0-9]+)+/[0-9]+( -p tcp)? -j RETURN' | head -1)
    [ -z "$_l" ] && break
    iptables -t nat -D AE_OUT ${_l#-A AE_OUT } 2>/dev/null || break
    _i=$((_i + 1)); [ "$_i" -ge 40 ] && break
  done
}

# 规则层只剩一件事：把 AE_OUT 链和 OUTPUT 挂载保持存在，本模块不再往里写任何条目。
#
# 分应用接管改由 mihomo 的 tun.include-package 在内核路由层按包名完成，不再需要
# per-UID 的 REDIRECT；DNS 唯一归 dns-filter（它把 53 规则插进这条共享链）。
# 旧实现每 20 秒整链 -F 重建、写全量 7892 重定向和 53->1053 劫持：一边和 dns-filter
# 抢 53，一边把别家插进来的规则冲掉，这正是"时好时坏、有时完全上不去"的根因。

# mihomo 的 tun 路由表固定是 2022（main.go 的 tunSection 没有写 route-table）。
TUN_TABLE=2022

# tun_uid_rules_clear：只收回本模块写的 uid 规则。
# mihomo 的 auto-route 只会写 `goto 9010` 的排除规则，从不会写 `uidrange … lookup 2022`，
# 所以带 uidrange + lookup 本表的条目一定是这里补的，可以整类删除。
tun_uid_rules_clear() {
  ip rule show 2>/dev/null | grep -F "lookup $TUN_TABLE" | grep -F 'uidrange' |
  while read -r _line; do
    _pref=${_line%%:*}
    _range=$(echo "$_line" | sed -n 's/.*uidrange \([0-9]*-[0-9]*\).*/\1/p')
    [ -n "$_range" ] || continue
    ip rule del pref "$_pref" uidrange "$_range" lookup "$TUN_TABLE" 2>/dev/null
  done
}

# tun_uid_rules：把 include-package 里的应用真正送进 TUN。
#
# 实测缺陷：mihomo 在 Android 上只写了排除式规则——
#   9000: from all uidrange 0-10327 goto 9010（其余非白名单区间同理）
#   9002: not from all iif lo lookup 2022
# 白名单 uid 的空隙（如 firefox=10387、chrome=10439）没有任何 `lookup 2022`，
# 于是网卡、路由表都建好了，却没有任何应用流量进内核：测速全绿、App 全 000。
# 这里按 config.yaml 的 include-package 解析 uid 补齐；只写路由，不写端口，
# 53 仍然整条留给 dns-filter，本函数一个 53 字面都不出现。
tun_uid_rules() {
  ip route show table "$TUN_TABLE" 2>/dev/null | grep -qF 'dev Meta' || return 0
  _want=$(awk '
    /^[[:space:]]*"include-package"[[:space:]]*:/ {f=1; next}
    f && /^[[:space:]]*-/ {sub(/^[[:space:]]*-[[:space:]]*/, ""); gsub(/"/, ""); gsub(/[[:space:]]+$/, ""); print; next}
    f && /^[[:space:]]*"/ {f=0}
  ' "$DATA/config.yaml" 2>/dev/null | head -20)
  # 兼容行内写法 "include-package": ["a", "b"]
  [ -n "$_want" ] || _want=$(sed -n 's/.*"include-package"[[:space:]]*:[[:space:]]*\[\(.*\)\].*/\1/p' "$DATA/config.yaml" 2>/dev/null |
    tr ',' '\n' | tr -d ' "' | head -20)
  [ -n "$_want" ] || return 0
  tun_uid_rules_clear
  _added=0
  for _pkg in $_want; do
    case "$_pkg" in *[!A-Za-z0-9._]*) continue ;; esac
    _uid=$(pm list packages -U --user 0 2>/dev/null | grep -F "package:$_pkg uid:" |
      head -1 | sed 's/.*uid://')
    [ -n "$_uid" ] || continue
    ip rule add pref 9002 uidrange "$_uid-$_uid" lookup "$TUN_TABLE" 2>/dev/null && _added=$((_added + 1))
  done
  [ "$_added" -gt 0 ] && log "rules: tun uid rules $_added"
  return 0
}

# ipv6_blackholed：只认 mihomo 插在 pref 9000 的 IPv6 unreachable。
# Android 自己的兜底 unreachable 在 32000，不能一起删。
ipv6_blackholed() {
  ip -6 rule show 2>/dev/null | grep -q '^9000:.*unreachable'
}

# ipv6_restore：把系统 IPv6 从 mihomo/旧版 guard 的黑洞里放出来。
# 本模块 TUN 只接管 IPv4：mihomo 在 ipv6:false 时会插 pref 9000 unreachable，
# 旧版 guard 还会建 AE6_OUT 对全部 IPv6 发 RST。两者都必须清掉，否则手机
# 有 IPv6 地址也出不了网。只删 pref 9000 的 unreachable，保留 Android 自己的
# 32000 unreachable 与各 per-network 表。
ipv6_restore() {
  _ipv6_i=0
  while ipv6_blackholed && [ "$_ipv6_i" -lt 4 ]; do
    ip -6 rule del pref 9000 2>/dev/null || break
    _ipv6_i=$((_ipv6_i+1))
  done
  ip6tables -D OUTPUT -j AE6_OUT 2>/dev/null
  ip6tables -F AE6_OUT 2>/dev/null
  ip6tables -X AE6_OUT 2>/dev/null
}

apply_rules() {
  iptables -t nat -N AE_OUT 2>/dev/null
  iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' || iptables -t nat -I OUTPUT 1 -j AE_OUT

  purge_legacy
  ipv6_restore
  # ColorOS 的 Doze 很激进：息屏 1 分钟进 light idle、15 分钟进 deep idle，最长 6 小时。
  # 网卡省电开着时深睡会降频甚至断链，凌晨全量就没网可测。实测关掉后 150 秒
  # deep idle 仍 carrier=1、可 ping 外网，所以每次重建规则时顺手关掉，重启也自动恢复。
  iw dev wlan0 set power_save off 2>/dev/null
  # 网卡/路由表都就绪后补齐白名单 uid 的路由，缺一条都等于没有接管流量。
  tun_uid_rules
}

# 关闭模块时只收回本模块自己写的东西。
# AE_OUT 是共享链：dns-filter 的 `53 → 15533`、外部模块的 `1081` 条目都住在这里，
# 整链 `-F / -X` 会把它们一起清掉，对方下一轮重放，又变成互相删规则的抖动
# （上一版每 20 秒 `rules lost, reapply` 就是这么来的）。挂载点同样不动，
# 否则关掉本模块会顺带废掉别人的 DNS 接管。
# 旧版 IPv6 阻断链 AE6_OUT 必须拆掉：它会把所有 IPv6 TCP 秒拒。
# 现在 IPv6 归还系统，clear_rules 也调用 ipv6_restore 清 mihomo 的 9000 黑洞规则。
clear_rules() {
  # 关掉模块必须同时撤掉 uid 路由，否则白名单应用继续被送进已停的内核，表现为整机断网。
  tun_uid_rules_clear
  purge_out_legacy
  iptables -D OUTPUT -j AE_QUIC 2>/dev/null
  iptables -F AE_QUIC 2>/dev/null
  iptables -X AE_QUIC 2>/dev/null
  ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
  ip6tables -F AE_QUIC6 2>/dev/null
  ip6tables -X AE_QUIC6 2>/dev/null
  ipv6_restore
}

rotate_logs() {
  for f in $LOG $DATA/ui.log $DATA/run.log $DATA/core.log; do
    [ -f "$f" ] || continue
    sz=$(stat -c %s "$f" 2>/dev/null || echo 0)
    if [ "$sz" -gt 2097152 ]; then
      tail -c 65536 "$f" 2>/dev/null > "$f.t"
      cat "$f.t" > "$f" 2>/dev/null
      rm -f "$f.t"
    fi
  done
}

# 核心存活必须看内核自己的控制接口应答 /version，而不是只看端口。
#
# 只看端口是不可靠的：mihomo 用坏配置启动会立刻 fatal 退出，但 9090 的
# 连接记录还会在 netstat 里残留几个 TIME_WAIT 周期（实测 tier0 就是这样被
# 误判为成功、直接跳过了 tier1，结果内核其实已经没了）。控制接口是进程自己
# 起的 HTTP 服务，进程一死立刻不可答，没有残留可言。
core_alive() {
    curl -s -m 2 -H "Authorization: Bearer ae" http://127.0.0.1:9090/version 2>/dev/null | grep -q '"version"'
}

# 主内核 pid 列表：排除带宽探测实例。
# 探测用的是同一份 mihomo 二进制、但独立 -d 目录（bwprobe）起的临时进程，
# 它不监听 9090 控制口，也不属于"重复主内核"。主循环里的 dedup_core 每 2 秒跑一次，
# 按进程名一刀切会把探测进程秒杀，吞吐采样（选路权重的主来源）就断在这里。
core_pids() {
  for p in $(pgrep -x mihomo 2>/dev/null); do
    tr '\0' ' ' < /proc/$p/cmdline 2>/dev/null | grep -q bwprobe || echo $p
  done
}

start_core() {
  # 启动互斥：外哨兵、UI、手动拉起可能并发调到这里。
  # 两个 mihomo 同时起，第二个会 bind 失败但进程照活，端口却无人监听，
  # 结果就是全网流量被 REDIRECT 到死端口，全部秒拒（000）。必须只允许一个真正启动。
  #
  # 锁必须带寿命：aeui 起内核中途被杀时目录会留下，而它的 pid 可能被系统复用，
  # 只看 pid 存活就会把一个已死的持锁者当成活的，此后 guard 永远退让、内核再也不重启。
  # 30 秒没动过的锁一律当残留回收——三级启动最慢一轮约 12 秒，不会误伤真持锁者。
  LK=$DATA/run/core.lock
  if [ -d "$LK" ]; then
    OLPID=$(cat "$LK/pid" 2>/dev/null)
    OLAGE=$(( $(date +%s) - $(stat -c %Y "$LK" 2>/dev/null || echo 0) ))
    if [ -n "$OLPID" ] && kill -0 "$OLPID" 2>/dev/null && [ "$OLAGE" -lt 30 ]; then
      return 0
    fi
    rm -rf "$LK"
  fi
  mkdir "$LK" 2>/dev/null || return 0
  echo $$ > "$LK/pid"

  # 崩溃循环保护：配置写坏时 guard 会不停重起核心，越重启越发烫。
  # 10 分钟内起超过 5 次，先回滚最后一次成功启动过的配置；回滚后仍不满 5 次就
  # 暂停 5 分钟再试，避免把一个坏配置无限放大成整机发烫。
  NOW_S=$(date +%s)
  CRASH_F=$DATA/run/core.starts
  GU=$DATA/run/core.giveup
  if [ -f "$GU" ]; then
    GT=$(cat "$GU" 2>/dev/null); [ -z "$GT" ] && GT=0
    if [ $((NOW_S-GT)) -lt 300 ]; then
      rm -rf "$LK" 2>/dev/null
      return 0
    fi
    rm -f "$GU"
    : > "$CRASH_F"
    log "crash loop: 冷却结束，重新尝试启动"
  fi
  awk -v now="$NOW_S" '$1 > now-600' "$CRASH_F" 2>/dev/null > "$CRASH_F.tmp"
  mv -f "$CRASH_F.tmp" "$CRASH_F" 2>/dev/null
  CNT=$(wc -l < "$CRASH_F" 2>/dev/null); [ -z "$CNT" ] && CNT=0
  # 十分钟内连起五次都失败：说明三级都扛不住了（连最小配置都不行，通常是内核
  # 二进制本身有问题）。这时不能再每 20 秒重起一次把机器烧热，改成冷却 5 分钟
  # 并放行直连——直连是最后能保住的东西，比"没网"强。
  if [ "$CNT" -ge 5 ]; then
    echo "$NOW_S" > "$GU"
    date '+%s' > "$FAILOPEN" 2>/dev/null
    rm -rf "$LK" 2>/dev/null
    log "crash loop: 10 分钟 $CNT 次启动全败，冷却 5 分钟并放行直连"
    return 0
  fi
  echo "$NOW_S" >> "$CRASH_F"

  # 三级启动。级差的意义是"换一份更保守的配置再起"，不是拿同一份坏配置重试——
  # 同一份配置解析失败，重试一百次也是失败，那才是白烧电。
  #
  #   tier0 = config.yaml      正常配置
  #   tier1 = config.good      最近一次被内核吃下去、确认能起的配置
  #   tier2 = config.min.yaml  只有直连，不引用任何 provider/geosite/代理组
  #
  # tier2 的存在让"配置写坏导致内核拒绝启动"这个状态不可达：它没有任何外部
  # 依赖，解析不可能失败。代价是这一级代理全废，只保证有网。
  for tier in 0 1 2; do
    case $tier in
      0) CFG=$DATA/config.yaml ;;
      1) CFG=$DATA/config.good ;;
      2) CFG=$DATA/config.min.yaml ;;
    esac
    if [ ! -s "$CFG" ]; then
      log "core tier$tier skipped: $(basename $CFG) missing or empty"
      continue
    fi
    MAINP=$(core_pids)
    [ -n "$MAINP" ] && { echo "$MAINP" | xargs kill -9 2>/dev/null; sleep 1; }
    nohup $DATA/mihomo -d $DATA -f "$CFG" > $DATA/core.log 2>&1 &
    sleep 3
    if core_alive; then
      # 这一级起来了。tier1 用它顶替坏掉的 config.yaml；tier2 绝不回写 config.yaml,
      # 否则"只有直连"会被固化成主配置，等会儿重建完还是直连。
      case $tier in
        0) cp -f $DATA/config.yaml $DATA/config.good 2>/dev/null
           cp -f $DATA/config.yaml $DATA/config.yaml.bak 2>/dev/null ;;
        1) cp -f $DATA/config.good $DATA/config.yaml 2>/dev/null
           cp -f $DATA/config.yaml $DATA/config.yaml.bak 2>/dev/null ;;
      esac
      : > "$CRASH_F"
      rm -f "$DATA/run/rolled" 2>/dev/null
      rm -rf "$LK" 2>/dev/null
      log "core up tier=$tier cfg=$(basename $CFG) pid=$(core_pids | head -1) alive=1"
      return 0
    fi
    log "core tier=$tier failed: 内核没吃下 $(basename $CFG)"
    MAINP=$(core_pids)
    [ -n "$MAINP" ] && echo "$MAINP" | xargs kill -9 2>/dev/null
    sleep 1
  done

  # 三级全败。内核二进制或运行环境出了问题，先放行直连，别让流量闷死在没人监听的重定向端口。
  date '+%s' > "$FAILOPEN" 2>/dev/null
  rm -rf "$LK" 2>/dev/null
  log "core: 三级全部失败，已放行直连"
  return 0
}

start_ui() {
  pgrep -x aeui >/dev/null && return 0
  # 拉起失败（二进制坏了）不能每 2 秒刷一次日志，10 秒内只试一次
  NOW_S=$(date +%s)
  LAST=$(cat $DATA/run/ui.start 2>/dev/null); [ -z "$LAST" ] && LAST=0
  [ $((NOW_S-LAST)) -lt 10 ] && return 0
  echo "$NOW_S" > $DATA/run/ui.start
  nohup $DATA/aeui >/dev/null 2>&1 &
  log "ui started pid=$(pgrep -x aeui)"
}

# ---- aeui 空窗兜底 ----
# aeui 被杀后没人做切换，guard 临时接管：读 aeui 每 30 秒刷新的兜底清单
# （每行 = 组名 当前节点 候选1..4），当前节点测不通就换第一个能通的。
# 只在 aeui 确实不在时执行，aeui 一回来立刻停手，避免两边同时改组。
AE_API="http://127.0.0.1:9090"
AE_KEY="ae"

ae_curl() {
  curl -s --max-time 4 -H "Authorization: Bearer $AE_KEY" "$@" 2>/dev/null
}

# 返回延迟毫秒数；失败/超时返回空
ae_delay() {
  r=$(ae_curl "$AE_API/proxies/$1/delay?url=https%3A%2F%2Fwww.gstatic.com%2Fgenerate_204&timeout=2500")
  echo "$r" | grep -o '"delay":[0-9]*' | head -1 | cut -d: -f2
}

ae_guard() {
  pgrep -x aeui >/dev/null && return 0
  [ -s $DATA/run/ae_fallback.txt ] || return 0
  NOW_S=$(date +%s)
  LAST=$(cat $DATA/run/ae_guard.ts 2>/dev/null); [ -z "$LAST" ] && LAST=0
  [ $((NOW_S-LAST)) -lt 20 ] && return 0
  echo "$NOW_S" > $DATA/run/ae_guard.ts
  while read -r g cur c1 c2 c3 c4; do
    [ -n "$g" ] || continue
    [ "$cur" = "-" ] && continue
    d=$(ae_delay "$cur")
    [ -n "$d" ] && continue
    for cand in $c1 $c2 $c3 $c4; do
      d=$(ae_delay "$cand")
      if [ -n "$d" ]; then
        ae_curl -X PUT -d "{\"name\":\"$cand\"}" "$AE_API/proxies/$g" >/dev/null
        log "ae-guard: $g 当前 $cur 不通，切到 $cand (${d}ms)"
        # 同步更新本地清单：aeui 长期不在时清单不会刷新，
        # 不改这里就会每 20 秒对着同一个死节点重复切一次。
        awk -v g="$g" -v c="$cand" '$1==g{$2=c}1' $DATA/run/ae_fallback.txt > $DATA/run/af.tmp 2>/dev/null \
          && mv -f $DATA/run/af.tmp $DATA/run/ae_fallback.txt
        break
      fi
    done
  done < $DATA/run/ae_fallback.txt
}

dedup_core() {
  n=$(core_pids | wc -l)
  [ "$n" -le 1 ] && return 0
  keep=$(netstat -tlnp 2>/dev/null | grep ':9090 ' | grep LISTEN | grep -o '[0-9][0-9]*/mihomo' | cut -d/ -f1 | head -1)
  [ -z "$keep" ] && return 0
  for p in $(core_pids); do
    [ "$p" != "$keep" ] && kill -9 $p 2>/dev/null
  done
}

# own_legacy_present：共享链里是否还留着我版特征条目。
# 只认旧版写过的完整组合（7892 重定向 / 53→1053 劫持），不按裸端口号匹配：
# AE_OUT 是共享链，别的模块（dns-filter 的 15533、ciadpi 的 1081）也住在这里。
# 若拿 `to-ports (7892|1053)` 这种裸端口去判，任何人写一条 1053 都会被我当成
# "自己还在接管"，于是每 2 秒白清一次，把别人的条目一起卷进抖动。
own_legacy_present() {
  iptables -t nat -S AE_OUT 2>/dev/null | grep -qF -- '-j REDIRECT --to-ports 7892' && return 0
  iptables -t nat -S AE_OUT 2>/dev/null | grep -qF -- '--dport 53 -j REDIRECT --to-ports 1053' && return 0
  return 1
}

rules_ok() {
  iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' || return 1
  # 共享链里不允许再出现本模块的旧条目：出现即说明 purge_legacy 没跑干净，
  # 流量会被送进已不再监听的 7892/1053。
  own_legacy_present && return 1
  iptables -S OUTPUT 2>/dev/null | grep -q -- '-j AE_QUIC' && return 1
  # 系统 IPv6 不允许被黑洞：mihomo 的 pref 9000 unreachable 与旧版 AE6_OUT
  # 出现任意一个都说明 IPv6 又被掐了，交给 apply_rules 里的 ipv6_restore 清。
  ipv6_blackholed && return 1
  ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT' && return 1
  return 0
}

# 一次性子命令：供 UI 总开关直接调用，避免在 Go 里维护一份规则副本
case "$1" in
  apply)
    apply_rules
    log "manual apply (module on)"
    exit 0
    ;;
  clear)
    clear_rules
    log "manual clear (module off)"
    exit 0
    ;;
esac

# 单实例判定不能只看 pid 文件：pid 文件会被覆盖/清空，两个不同入口（绝对路径与
# 相对路径）拉起的 guard 就会同时活着，各自重建 iptables 链、各自看护进程，规则互相打断。
# 启动时直接枚举所有真实 guard 进程，只要已经有活着的就让路。
#
# 这段必须排在 apply/clear 之后：那两个是总开关要调的一次性动作，主体 guard
# 正在运行也必须能执行。排在前面时，打开开关的 apply 会被当成重复进程直接退出，
# 规则建不起来，整机停在直连（实测 YouTube 打不开就是这个）。
for gpid in $(pgrep -f 'guard\.sh run' 2>/dev/null); do
  [ "$gpid" = "$$" ] && continue
  is_guard "$gpid" || continue
  log "guard dup blocked: running pid=$gpid, this=$$ exit"
  exit 0
done
if [ -f "$PIDF" ]; then
  OPID=$(cat "$PIDF" 2>/dev/null)
  if [ -n "$OPID" ] && [ "$OPID" != "$$" ] && is_guard "$OPID"; then
    log "guard dup blocked: existing pid=$OPID, this=$$ exit"
    exit 0
  fi
  log "guard stale lock: pid=$OPID 不是 guard，清掉重建"
fi
echo $$ > "$PIDF"
trap 'rm -f "$PIDF"' EXIT

# 常驻态只认 run 标记。被别的入口以老方式（sh guard.sh）拉起时，
# 就地换成唯一形态重新执行，不再维护"带不带 run 都能当守护"的分支。
if [ "$1" != "run" ]; then
  exec sh "$DATA/guard.sh" run
fi

i=0
while [ $i -lt 90 ]; do
  [ "$(getprop sys.boot_completed)" = "1" ] && break
  sleep 2
  i=$((i+1))
done

if [ -f $DATA/run/disabled ]; then
  # 停用态启动：不能先起内核再进主循环。否则会出现内核/TUN/7890 都活着、
  # 应用 UID 路由却被停用分支清掉的半开状态，表现为"有节点、代理口能通，App 全直连"。
  for p in $(core_pids); do kill -9 "$p" 2>/dev/null; done
  rm -rf "$DATA/run/core.lock"
  clear_rules
  start_ui
  log "disabled at boot: core/rules stopped"
else
  start_core
  apply_rules
  start_ui
  log "guard up"
fi

# guard 与 outer 互为兜底：outer 负责拉起 guard，guard 也顺手看护 outer，
# 否则一个被系统杀掉后另一个也死，就再没人重建规则（实测整机"断网"就是这个）。
keep_outer() {
  # argv 判定：只认 `sh <...>/outer.sh run`，包装进程冒充不了
  opid=$(pgrep -f 'outer\.sh run$' 2>/dev/null | head -1)
  if [ -n "$opid" ] && is_outer "$opid"; then return 0; fi
  [ -x "$DATA/outer.sh" ] || return 0
  setsid sh "$DATA/outer.sh" run >/dev/null 2>&1 < /dev/null &
  log "guard: outer 不在，已拉起"
}

# outer 的身份校验与 is_guard 同构：argv 必须正好是 `sh <...>/outer.sh [run]`
is_outer() {
  op=$1
  [ -n "$op" ] || return 1
  [ -r "/proc/$op/cmdline" ] || return 1
  on=$(tr -cd '\000' < "/proc/$op/cmdline" 2>/dev/null | wc -c)
  [ "$on" -ge 2 ] && [ "$on" -le 3 ] || return 1
  oa=$(tr '\000' '\n' < "/proc/$op/cmdline" 2>/dev/null | sed -n '2p')
  case "$oa" in
    */outer.sh|./outer.sh|outer.sh) return 0 ;;
  esac
  return 1
}

ifstate() {
  # Android 的默认路由放在 per-network 表（table wlan0 / table rmnet_data1），
  # main 表里没有 default，用 `ip route show default` 永远取不到东西，
  # 会导致 LAST_IF/NOW_IF 恒等、"net changed" 分支形同虚设。
  # 必须扫全部表，从 default 行里取 dev 后面的接口名。
  ip route show table all 2>/dev/null \
    | awk '/^default/ {for(i=1;i<=NF;i++) if($i=="dev") print $(i+1)}' \
    | sort -u | tr '\n' ','
}
LAST_IF=$(ifstate)

tick=0
was_disabled=0
while true; do
  date '+%s' > $HB

  if [ -f $DATA/run/disabled ]; then
    # 关闭态：规则必须清干净，让流量回到直连。只 sleep 会把用户永久锁在死端口上。
    # 旧版 AE6_OUT 与 mihomo 的 IPv6 9000 黑洞都要看：留着时 mihomo 已停，
    # 部分 App 仍会一直转圈。
    was_disabled=1
    # 只认本模块独占的 v6 状态与自己的旧特征条目（完整组合，不按裸端口）：AE_OUT 是共享链，
    # 它的挂载永远在，拿它当「还在接管」的证据会导致每 2 秒清一次、清不到头。
    if ipv6_blackholed \
      || ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT' \
      || own_legacy_present; then
      clear_rules
      log "disabled: rules cleared -> direct"
    fi
    pgrep -x aeui >/dev/null || start_ui
    sleep 5
    continue
  fi

  # 从关闭态回到开启态：标记被删掉不会命中下面任何分支，主循环必须自己补一次
  # 重建。少了这一步，规则停在空链上，看着"已开启"实际整机直连。
  if [ "$was_disabled" = "1" ]; then
    was_disabled=0
    apply_rules
    log "resume: rules reapplied after disabled cleared"
  fi

  if [ -f "$FAILOPEN" ]; then
    # fail-open：内核起不来或已经死了，此时劫持链还在就是"闷死"——流量被塞进
    # 已停的内核却没人接，连直连都出不去。这里主动拆掉劫持，退回真直连：
    # 宁可境外站打不开，也不能整机没网。
    #
    # 标记里是时间戳，超过 10 分钟视为残留（aeui 可能已被杀），自动作废。
    fo_age=$(( $(date +%s) - $(cat "$FAILOPEN" 2>/dev/null || echo 0) ))
    if [ "$fo_age" -lt 600 ]; then
      # 判据同关闭态：只看本模块独占的 v6 状态与自己留下的旧特征条目，
      # 不去看共享链 AE_OUT 的挂载（它永远在，看了就会每 2 秒白清一次）。
      if ipv6_blackholed \
        || ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT' \
        || own_legacy_present; then
        clear_rules
        log "failopen: core unhealthy, rules cleared -> direct"
      fi
      pgrep -x aeui >/dev/null || start_ui
      sleep 2
      continue
    fi
    rm -f "$FAILOPEN"
    log "failopen: stale marker removed, resume proxy mode"
  fi

  # 轻检（2 秒级）：只读出口接口指纹，变化就立刻重建规则。
  # 网络切换（WiFi↔蜂窝、双卡、重连）不该让用户等 20 秒。
  # aeui 也放这里查：它被系统杀掉后，20 秒级才拉起意味着这段时间没人做切换。
  NOW_IF=$(ifstate)
  if [ "$NOW_IF" != "$LAST_IF" ]; then
    log "net changed [$LAST_IF -> $NOW_IF], reapply"
    LAST_IF=$NOW_IF
    apply_rules
  fi
  pgrep -x aeui >/dev/null || start_ui
  # mihomo 每次热加载/重启都会把 IPv6 的 pref 9000 unreachable 重新插回来；
  # 2 秒级直接清掉，避免系统 IPv6 在配置更新后被黑洞最多 20 秒。
  ipv6_restore

  # 重活（约 20 秒一次）：进程看护、规则校验、日志轮转，避免每 2 秒刷一遍日志和 iptables
  tick=$((tick+1))
  if [ $tick -ge 10 ]; then
    tick=0
    keep_outer
    # 锁文件自愈：pid 文件被清掉/内容被改后，锁就形同虚设，下一轮会冒出第二个 guard。
    # 每轮对一次，比等它打架再收拾便宜。
    [ "$(cat "$PIDF" 2>/dev/null)" = "$$" ] || { echo $$ > "$PIDF"; log "pidfile 自愈: 重写为 $$"; }
    pgrep -x aeui >/dev/null || start_ui
    # 内存看护：配置失控或自环时 mihomo 会持续涨 RSS，涨到把设备拖死之前先杀掉重启。
    # 阈值 512 MB，与 verify.ps1 的 -RssLimitMB 一致；正常高峰在 140 MB 量级（实测 110~140）。
    # 只查 core_pids：带宽探测实例（bwprobe）是临时进程，不该按主内核的阈值杀。
    for cp in $(core_pids); do
      crss=$(awk '/^VmRSS/{print $2}' "/proc/$cp/status" 2>/dev/null)
      [ -n "$crss" ] || continue
      if [ "$crss" -gt 524288 ]; then
        log "core RSS ${crss}kB > 512MB, kill and restart"
        kill -9 "$cp" 2>/dev/null
        sleep 1
        start_core
      fi
    done
    # aeui 不在时临时接管切换；后台跑，测延迟最多十几秒，不能卡住主循环
    ae_guard &
    if [ -n "$(core_pids)" ]; then
      core_alive || { log "core not answering /version, restart"; start_core; }
    else
      log "core dead, restart"; start_core
    fi
    dedup_core
    rules_ok || { log "rules lost, reapply"; apply_rules; }
    rotate_logs
  fi

  sleep 2
done
