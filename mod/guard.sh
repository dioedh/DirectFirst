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

# off_sites 输出当前被关闭的站点键（gg/tg/gh），每行一个。
# 关闭语义是"本模块不接管该站"，由 apply_rules 在兜底重定向前放行出去。
off_sites() {
  [ -f "$DATA/settings.json" ] || return 0
  for k in gg tg gh; do
    grep -o "\"$k\":[^,}]*" "$DATA/settings.json" 2>/dev/null | grep -q 'false' && echo "$k"
  done
}

# site_cidrs 输出某站的目标 IP 段清单，空格分隔。
# 只列各站稳定、覆盖主干的段：放行是"减少接管"，漏掉的段仍按原逻辑走本模块。
site_cidrs() {
  case "$1" in
    gh) echo "140.82.112.0/20 143.55.64.0/20 192.30.252.0/22 185.199.108.0/22" ;;
    tg) echo "91.108.0.0/16 149.154.160.0/20 95.161.76.0/22" ;;
    gg) echo "142.250.0.0/15 172.217.0.0/16 216.58.192.0/19 74.125.0.0/16 108.177.0.0/17 209.85.128.0/17 216.239.32.0/19 64.233.160.0/19 66.102.0.0/20 72.14.192.0/18" ;;
  esac
}

apply_rules() {
  iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
  iptables -t nat -F AE_OUT 2>/dev/null
  iptables -t nat -X AE_OUT 2>/dev/null
  iptables -t nat -N AE_OUT || return 1
  iptables -t nat -A AE_OUT -o lo -j RETURN
  # netd 以 uid0 运行，若整体放行 root，系统 DNS 会直连并被污染（移动网络下尤甚），
  # 表现为 App 拿到错误 IP 打不开。这里把 uid0 的 53 也劫持进 mihomo 解析。
  # 白名单（mihomo 自己的 DNS）不在这里加：dns_tcp_fix 会把无 uid 限定的
  # tcp 53 -> 1053 插到链首，写在下面的白名单会被它短路。统一由 dns_whitelist
  # 在 dns_tcp_fix 之后再插到链首。
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p udp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p tcp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p udp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p tcp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -j RETURN
  iptables -t nat -A AE_OUT -p tcp -m multiport --dports 7890,7892,9090 -j RETURN
  iptables -t nat -A AE_OUT -p udp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -p tcp --dport 53 -j REDIRECT --to-ports 1053
  iptables -t nat -A AE_OUT -d 0.0.0.0/8 -j RETURN
  iptables -t nat -A AE_OUT -d 10.0.0.0/8 -j RETURN
  iptables -t nat -A AE_OUT -d 127.0.0.0/8 -j RETURN
  iptables -t nat -A AE_OUT -d 169.254.0.0/16 -j RETURN
  iptables -t nat -A AE_OUT -d 172.16.0.0/12 -j RETURN
  iptables -t nat -A AE_OUT -d 192.168.0.0/16 -j RETURN
  iptables -t nat -A AE_OUT -d 100.64.0.0/10 -j RETURN
  # 关站放行：某站开关关闭 = 本模块不接管该站，而不是替它改直连。
  # 这些站的流量在兜底重定向之前 RETURN 出去，落回 OUTPUT 链上排在本链之后的
  # 规则（专用加速模块的 ghsni/1081 等），由它们接管；没有外部模块时才是真直连。
  for s in $(off_sites); do
    for c in $(site_cidrs "$s"); do
      iptables -t nat -A AE_OUT -p tcp -d "$c" -j RETURN
    done
  done
  iptables -t nat -A AE_OUT -p tcp -j REDIRECT --to-ports 7892
  iptables -t nat -I OUTPUT 1 -j AE_OUT
  clean_bad
  dns_tcp_fix
  dns_whitelist


  iptables -D OUTPUT -j AE_QUIC 2>/dev/null
  iptables -F AE_QUIC 2>/dev/null
  iptables -X AE_QUIC 2>/dev/null
  iptables -N AE_QUIC
  iptables -A AE_QUIC -m owner --uid-owner 0 -j RETURN
  iptables -A AE_QUIC -p udp --dport 443 -j REJECT
  iptables -A OUTPUT -j AE_QUIC

  ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
  ip6tables -F AE_QUIC6 2>/dev/null
  ip6tables -X AE_QUIC6 2>/dev/null
  if ip6tables -N AE_QUIC6 2>/dev/null; then
    ip6tables -A AE_QUIC6 -m owner --uid-owner 0 -j RETURN 2>/dev/null
    ip6tables -A AE_QUIC6 -p udp --dport 443 -j REJECT --reject-with icmp6-adm-prohibited 2>/dev/null
    ip6tables -A OUTPUT -j AE_QUIC6 2>/dev/null
    log "rules: ipv6 quic reject applied"
  fi

  # IPv6 出站硬阻断：本机内核无 ip6tables nat，IPv6 会完全绕过代理直连被墙，
  # App 优先 IPv6 时表现为长时间转圈打不开。这里对公网 IPv6 直接 RST/不可达，
  # 让 App 立即回落 IPv4 走代理；放行回环、IMS 口、链路本地与 ICMPv6 保证 ND/VoLTE 正常。
  ip6tables -D OUTPUT -j AE6_OUT 2>/dev/null
  ip6tables -F AE6_OUT 2>/dev/null
  ip6tables -X AE6_OUT 2>/dev/null
  if ip6tables -N AE6_OUT 2>/dev/null; then
    ip6tables -A AE6_OUT -o lo -j RETURN 2>/dev/null
    ip6tables -A AE6_OUT -o rmnet_data1 -j RETURN 2>/dev/null
    ip6tables -A AE6_OUT -d fe80::/10 -j RETURN 2>/dev/null
    ip6tables -A AE6_OUT -p icmpv6 -j RETURN 2>/dev/null
    ip6tables -A AE6_OUT -p udp --dport 546 -j RETURN 2>/dev/null
    ip6tables -A AE6_OUT -p udp --dport 53 -j REJECT --reject-with icmp6-port-unreachable 2>/dev/null
    ip6tables -A AE6_OUT -p tcp -j REJECT --reject-with tcp-reset 2>/dev/null
    ip6tables -A AE6_OUT -p udp --dport 443 -j REJECT --reject-with icmp6-port-unreachable 2>/dev/null
    ip6tables -A AE6_OUT -j RETURN 2>/dev/null
    ip6tables -I OUTPUT 1 -j AE6_OUT 2>/dev/null
    log "rules: ipv6 egress blocked (force v4)"
  fi
  # ColorOS 的 Doze 很激进：息屏 1 分钟进 light idle、15 分钟进 deep idle，最长 6 小时。
  # 网卡省电开着时深睡会降频甚至断链，凌晨全量就没网可测。实测关掉后 150 秒
  # deep idle 仍 carrier=1、可 ping 外网，所以每次重建规则时顺手关掉，重启也自动恢复。
  iw dev wlan0 set power_save off 2>/dev/null
}

# 关闭模块时必须把本模块建的链全部清掉，否则 mihomo 已停、流量还被 REDIRECT 进
# 7892 死端口，表现为国内站也 000（0.00x 秒立即失败）。IPv6 尤其致命：
# AE6_OUT 里那条 `-p tcp -j REJECT` 会把所有 IPv6 TCP 秒拒，所以 v4/v6 必须一起清。
clear_rules() {
  iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
  iptables -t nat -F AE_OUT 2>/dev/null
  iptables -t nat -X AE_OUT 2>/dev/null
  iptables -D OUTPUT -j AE_QUIC 2>/dev/null
  iptables -F AE_QUIC 2>/dev/null
  iptables -X AE_QUIC 2>/dev/null
  ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
  ip6tables -F AE_QUIC6 2>/dev/null
  ip6tables -X AE_QUIC6 2>/dev/null
  ip6tables -D OUTPUT -j AE6_OUT 2>/dev/null
  ip6tables -F AE6_OUT 2>/dev/null
  ip6tables -X AE6_OUT 2>/dev/null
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

# 核心存活必须以端口为准：进程在但 7892 没监听 = bind 失败的空壳进程
core_port_ok() { netstat -lnpt 2>/dev/null | grep -q '127.0.0.1:7892'; }

# 更严格的一档判活：内核自己的控制接口应答 /version 才算活。
#
# 只看端口是不可靠的：mihomo 用坏配置启动会立刻 fatal 退出，但 7892 的
# 连接记录还会在 netstat 里残留几个 TIME_WAIT 周期（实测 tier0 就是这样被
# 误判为成功、直接跳过了 tier1，结果内核其实已经没了）。控制接口是进程自己
# 起的 HTTP 服务，进程一死立刻不可答，没有残留可言。
core_alive() {
  curl -s -m 2 -H "Authorization: Bearer ae" http://127.0.0.1:9090/version 2>/dev/null | grep -q '"version"'
}

# 主内核 pid 列表：排除带宽探测实例。
# 探测用的是同一份 mihomo 二进制、但独立 -d 目录（bwprobe）起的临时进程，
# 它不监听 7892/9090，也不属于"重复主内核"。主循环里的 dedup_core 每 2 秒跑一次，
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

  # 三级全败。内核二进制或运行环境出了问题，先放行直连，别让流量闷死在 7892。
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

# ---- 壳 App 入口：只由用户动作触发 ----
# App 只在两处被拉起：
#   1) 开机一次，service.sh 的 launch_app；
#   2) 面具/KSU「操作」按钮，action.sh 的 monkey。
# 这里刻意不做"进程不在就补前台"的看护。那种看护会在 App 被系统回收后、
# 只要当前停在桌面就 20 秒内重新弹出来，把人从正在做的事上打断——用户
# 只在要界面时点按钮，比"随时都在"重要。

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
  keep=$(netstat -tlnp 2>/dev/null | grep ':7892 ' | grep LISTEN | grep -o '[0-9][0-9]*/mihomo' | cut -d/ -f1 | head -1)
  [ -z "$keep" ] && return 0
  for p in $(core_pids); do
    [ "$p" != "$keep" ] && kill -9 $p 2>/dev/null
  done
}

clean_bad() {
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -j RETURN$'; do
    iptables -t nat -D AE_OUT -j RETURN 2>/dev/null || break
    log "clean_bad: removed unconditional RETURN"
  done
  # 外部模块（DNS 净化器一类）会往链首插无 uid 限定的 tcp 53 RETURN，短路我们的劫持。
  # 只删这种"无条件"写法，带 -d / --uid-owner 的是我们自己要保留的精确规则。
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp -m tcp --dport 53 -j RETURN$'; do
    iptables -t nat -D AE_OUT -p tcp -m tcp --dport 53 -j RETURN 2>/dev/null || break
    log "clean_bad: removed foreign tcp dns RETURN"
  done
}

dns_tcp_fix() {
  # 只有 dns-filter 真的接管了 TCP DNS（tcp 53 -> 5353）才让权。
  # 注意不能用「链里出现 --to-ports 5353」判断：我们自己链尾就有一条 udp 53 -> 5353 兜底，
  # 那样会让本函数从开机起就一直提前 return，外部插进来的 tcp 53 RETURN 永远清不掉。
  if iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp .*--dport 53 -j REDIRECT --to-ports 5353'; then
    return 0
  fi
  # 清掉外部模块插进来的无条件 tcp 53 RETURN；带 -d / --uid-owner 的是我们自己的精确规则，不匹配
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp .*dport 53 -j RETURN$'; do
    iptables -t nat -D AE_OUT -p tcp -m tcp --dport 53 -j RETURN 2>/dev/null || break
    log "dns_tcp_fix: removed tcp dns RETURN"
  done
  # 已存在就不再动它的位置：顺序由 dns_whitelist 保证（白名单永远在它之前）。
  # 旧实现要求「tcp 53 必须在第 1 条」，每轮都把它重插到链首，反而把白名单挤下去，
  # rules_ok 判定规则丢失 → 每 20 秒重建一次链，规则抖动且日志刷屏。
  if iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp .*--dport 53 -j REDIRECT --to-ports 1053$'; then
    return 0
  fi
  iptables -t nat -I AE_OUT 1 -p tcp --dport 53 -j REDIRECT --to-ports 1053 2>/dev/null
  log "dns_tcp_fix: tcp dns pinned to 1053"
}

# dns_whitelist：把 mihomo 自己的 DNS 放行规则插到链首。
# 必须在 dns_tcp_fix 之后调用：后者往第 1 位插无 uid 限定的 tcp 53 -> 1053，
# 白名单写在其后就会被短路，mihomo 解析自锁成死循环。
# 列表来源 run/dns.list（aeui 按当前网络写入：本网 DNS + 公网兜底）；
# 文件不存在时退回两条公网，保证首次开机也能用。
dns_whitelist() {
  if [ -s "$DATA/run/dns.list" ]; then
    WL=$(tr '\n' ' ' < "$DATA/run/dns.list")
  else
    WL="223.5.5.5 119.29.29.29"
  fi
  for dip in $WL; do
    iptables -t nat -I AE_OUT 1 -m owner --uid-owner 0 -p tcp --dport 53 -d "$dip" -j RETURN
    iptables -t nat -I AE_OUT 1 -m owner --uid-owner 0 -p udp --dport 53 -d "$dip" -j RETURN
  done
}

rules_ok() {  iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' || return 1
  iptables -t nat -S AE_OUT 2>/dev/null | grep -q 'to-ports 7892' || return 1
  iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -j RETURN$' && return 1
  # 下面三条是后补的关键项：缺任何一条都属于"静默降级"，不报错但功能已坏
  iptables -t nat -S AE_OUT 2>/dev/null | grep -q 'to-ports 1053' || return 1   # DNS 劫持（缺了移动网络必被污染）
  # 白名单必须仍在链首：它一旦被挤到 REDIRECT 之后，mihomo 解析就自锁，整机 000
  iptables -t nat -S AE_OUT 2>/dev/null | grep -E '^-A AE_OUT' | head -1 | grep -q -- '--uid-owner 0' || return 1
  iptables -S OUTPUT 2>/dev/null | grep -q -- '-j AE_QUIC' || return 1          # QUIC 阻断
  # 关闭的站必须在兜底重定向前有放行段：缺了等于"关了站还把流量抢进代理"，功能已坏
  for _s in $(off_sites); do
    _c=$(site_cidrs "$_s" | awk '{print $1}')
    [ -n "$_c" ] || continue
    iptables -t nat -S AE_OUT 2>/dev/null | grep -q -- "-p tcp -d $_c -j RETURN" || return 1
  done
  ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT' || return 1         # IPv6 出站阻断（缺了 v6 全绕过代理）
  return 0
}

dns_prio() {
  iptables -t nat -S AE_OUT 2>/dev/null | grep -q 'to-ports 5353' || return 0
  last=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -E '^-A AE_OUT' | tail -1)
  case "$last" in
    *"--dport 53 -j REDIRECT --to-ports 5353"*) return 0 ;;
  esac
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p udp .*dport 53 -j REDIRECT --to-ports 5353$'; do
    iptables -t nat -D AE_OUT -p udp -m udp --dport 53 -j REDIRECT --to-ports 5353 2>/dev/null || break
  done
  iptables -t nat -A AE_OUT -p udp --dport 53 -j REDIRECT --to-ports 5353 2>/dev/null
  # 不写日志：规则重建后这一条必然被重新排到链尾，是稳定周期行为。
  # 以前每 21 秒记一条，一天涨约 4000 行，把真正的异常淹没在噪声里。
}

# 一次性子命令：供 UI 总开关直接调用，避免在 Go 里维护一份规则副本
case "$1" in
  apply)
    apply_rules
    dns_prio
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

start_core
apply_rules
dns_prio
start_ui
log "guard up"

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
    # 四条链都要看：漏掉 QUIC/QUIC6 时，mihomo 已停但 udp443 仍被 REJECT，
    # 关闭状态下部分 App 会一直转圈。
    was_disabled=1
    if iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' \
      || iptables -S OUTPUT 2>/dev/null | grep -q -- '-j AE_QUIC' \
      || ip6tables -S OUTPUT 2>/dev/null | grep -qE -- '-j AE(6_OUT|_QUIC6)'; then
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
    dns_prio
    log "resume: rules reapplied after disabled cleared"
  fi

  if [ -f "$FAILOPEN" ]; then
    # fail-open：内核起不来或已经死了，此时劫持链还在就是"闷死"——流量被塞进
    # 7892 却没人接，连直连都出不去。这里主动拆掉劫持，退回真直连：
    # 宁可境外站打不开，也不能整机没网。
    #
    # 标记里是时间戳，超过 10 分钟视为残留（aeui 可能已被杀），自动作废。
    fo_age=$(( $(date +%s) - $(cat "$FAILOPEN" 2>/dev/null || echo 0) ))
    if [ "$fo_age" -lt 600 ]; then
      if iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' \
        || iptables -S OUTPUT 2>/dev/null | grep -q -- '-j AE_QUIC'; then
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
    dns_prio
  fi
  pgrep -x aeui >/dev/null || start_ui

  # 重活（约 20 秒一次）：进程看护、规则校验、日志轮转，避免每 2 秒刷一遍日志和 iptables
  tick=$((tick+1))
  if [ $tick -ge 10 ]; then
    tick=0
    keep_outer
    # 锁文件自愈：pid 文件被清掉/内容被改后，锁就形同虚设，下一轮会冒出第二个 guard。
    # 每轮对一次，比等它打架再收拾便宜。
    [ "$(cat "$PIDF" 2>/dev/null)" = "$$" ] || { echo $$ > "$PIDF"; log "pidfile 自愈: 重写为 $$"; }
    pgrep -x aeui >/dev/null || start_ui
    # aeui 不在时临时接管切换；后台跑，测延迟最多十几秒，不能卡住主循环
    ae_guard &
    if [ -n "$(core_pids)" ]; then
      core_alive || { log "core not answering /version, restart"; start_core; }
    else
      log "core dead, restart"; start_core
    fi
    dedup_core
    clean_bad
    dns_tcp_fix
    rules_ok || { log "rules lost, reapply"; apply_rules; }
    dns_prio
    rotate_logs
  fi

  sleep 2
done
