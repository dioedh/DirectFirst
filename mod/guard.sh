#!/system/bin/sh
DATA=/data/adb/autoegress
LOG=$DATA/guard.log
HB=$DATA/run/heartbeat
mkdir -p $DATA/run
cd $DATA || exit 1

log() { echo "$(date '+%m-%d %H:%M:%S') $*" >> $LOG; }

# 单实例锁：外哨兵、UI 总开关、手动拉起三条路径都可能启动 guard，
# 多实例会互相删/插 iptables 链，造成规则抖动。这里以 pid 文件为准做强互斥。
PIDF=$DATA/run/guard.pid
if [ -f "$PIDF" ]; then
  OPID=$(cat "$PIDF" 2>/dev/null)
  if [ -n "$OPID" ] && [ "$OPID" != "$$" ] && kill -0 "$OPID" 2>/dev/null; then
    log "guard dup blocked: existing pid=$OPID, this=$$ exit"
    exit 0
  fi
fi
echo $$ > "$PIDF"
trap 'rm -f "$PIDF"' EXIT

apply_rules() {
  iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
  iptables -t nat -F AE_OUT 2>/dev/null
  iptables -t nat -X AE_OUT 2>/dev/null
  iptables -t nat -N AE_OUT || return 1
  iptables -t nat -A AE_OUT -o lo -j RETURN
  # netd 以 uid0 运行，若整体放行 root，系统 DNS 会直连运营商并被污染（移动网络下尤甚），
  # 表现为 App 拿到错误 IP 打不开。这里把 uid0 的 53 也劫持进 mihomo，由 fake-ip + DoH 解析；
  # 但必须放行 mihomo 自己的 bootstrap DNS（223.5.5.5 / 119.29.29.29），否则会自锁成死循环。
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p udp --dport 53 -d 223.5.5.5 -j RETURN
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p udp --dport 53 -d 119.29.29.29 -j RETURN
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p tcp --dport 53 -d 223.5.5.5 -j RETURN
  iptables -t nat -A AE_OUT -m owner --uid-owner 0 -p tcp --dport 53 -d 119.29.29.29 -j RETURN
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
  iptables -t nat -A AE_OUT -p tcp -j REDIRECT --to-ports 7892
  iptables -t nat -I OUTPUT 1 -j AE_OUT
  clean_bad
  dns_tcp_fix

  iptables -t nat -S OUTPUT | grep -q ghsni && iptables -t nat -S OUTPUT | grep ghsni | while read -r L; do iptables -t nat ${L/-A /-D }; done
  iptables -S OUTPUT | grep -q ghsni && iptables -S OUTPUT | grep ghsni | while read -r L; do iptables ${L/-A /-D }; done
  iptables -t nat -S OUTPUT | grep 1081 | while read -r L; do iptables -t nat ${L/-A /-D }; done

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

start_core() {
  # 启动互斥：外哨兵、UI、手动拉起可能并发调到这里。
  # 两个 mihomo 同时起，第二个会 bind 失败但进程照活，端口却无人监听，
  # 结果就是全网流量被 REDIRECT 到死端口，全部秒拒（000）。必须只允许一个真正启动。
  LK=$DATA/run/core.lock
  if [ -d "$LK" ]; then
    OLPID=$(cat "$LK/pid" 2>/dev/null)
    if [ -n "$OLPID" ] && kill -0 "$OLPID" 2>/dev/null; then
      return 0
    fi
    rm -rf "$LK"
  fi
  mkdir "$LK" 2>/dev/null || return 0
  echo $$ > "$LK/pid"
  pkill -9 -x mihomo 2>/dev/null
  sleep 2
  nohup $DATA/mihomo -d $DATA -f $DATA/config.yaml > $DATA/core.log 2>&1 &
  sleep 2
  rm -rf "$LK" 2>/dev/null
  log "core started pid=$(pgrep -x mihomo | head -1) port_ok=$(core_port_ok && echo 1 || echo 0)"
}

start_ui() {
  pgrep -x aeui >/dev/null && return 0
  nohup $DATA/aeui >/dev/null 2>&1 &
  log "ui started pid=$(pgrep -x aeui)"
}

dedup_core() {
  n=$(pgrep -x mihomo | wc -l)
  [ "$n" -le 1 ] && return 0
  keep=$(netstat -tlnp 2>/dev/null | grep ':7892 ' | grep LISTEN | grep -o '[0-9][0-9]*/mihomo' | cut -d/ -f1 | head -1)
  [ -z "$keep" ] && return 0
  for p in $(pgrep -x mihomo); do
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
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp .*dport 53 -j RETURN$'; do
    iptables -t nat -D AE_OUT -p tcp -m tcp --dport 53 -j RETURN 2>/dev/null || break
    log "dns_tcp_fix: removed tcp dns RETURN"
  done
  first=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -E '^-A AE_OUT' | head -1)
  case "$first" in
    *"--dport 53 -j REDIRECT --to-ports 1053"*) return 0 ;;
  esac
  while iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -p tcp .*dport 53 -j REDIRECT --to-ports 1053$'; do
    iptables -t nat -D AE_OUT -p tcp -m tcp --dport 53 -j REDIRECT --to-ports 1053 2>/dev/null || break
  done
  iptables -t nat -I AE_OUT 1 -p tcp --dport 53 -j REDIRECT --to-ports 1053 2>/dev/null
  log "dns_tcp_fix: tcp dns pinned to 1053"
}

rules_ok() {
  iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' || return 1
  iptables -t nat -S AE_OUT 2>/dev/null | grep -q 'to-ports 7892' || return 1
  iptables -t nat -S AE_OUT 2>/dev/null | grep -qE '^-A AE_OUT -j RETURN$' && return 1
  # 下面三条是后补的关键项：缺任何一条都属于"静默降级"，不报错但功能已坏
  iptables -t nat -S AE_OUT 2>/dev/null | grep -q 'to-ports 1053' || return 1   # DNS 劫持（缺了移动网络必被污染）
  iptables -S OUTPUT 2>/dev/null | grep -q -- '-j AE_QUIC' || return 1          # QUIC 阻断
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
  log "dns_prio: 5353 moved to tail"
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
while true; do
  date '+%s' > $HB

  if [ -f $DATA/run/disabled ]; then
    # 关闭态：规则必须清干净，让流量回到直连。只 sleep 会把用户永久锁在死端口上。
    if iptables -t nat -S OUTPUT 2>/dev/null | grep -q -- '-j AE_OUT' || ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT'; then
      clear_rules
      log "disabled: rules cleared -> direct"
    fi
    pgrep -x aeui >/dev/null || start_ui
    sleep 5
    continue
  fi

  # 轻检（2 秒级）：只读出口接口指纹，变化就立刻重建规则。
  # 网络切换（WiFi↔蜂窝、双卡、重连）不该让用户等 20 秒。
  NOW_IF=$(ifstate)
  if [ "$NOW_IF" != "$LAST_IF" ]; then
    log "net changed [$LAST_IF -> $NOW_IF], reapply"
    LAST_IF=$NOW_IF
    apply_rules
    dns_prio
  fi

  # 重活（约 20 秒一次）：进程看护、规则校验、日志轮转，避免每 2 秒刷一遍日志和 iptables
  tick=$((tick+1))
  if [ $tick -ge 10 ]; then
    tick=0
    pgrep -x aeui >/dev/null || start_ui
    if pgrep -x mihomo >/dev/null; then
      core_port_ok || { log "core up but 7892 dead, restart"; start_core; }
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
