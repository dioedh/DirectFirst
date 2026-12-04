#!/system/bin/sh
DATA=/data/adb/autoegress
LOG=$DATA/guard.log
HB=$DATA/run/heartbeat
mkdir -p $DATA/run
cd $DATA || exit 1

log() { echo "$(date '+%m-%d %H:%M:%S') $*" >> $LOG; }

apply_rules() {
  iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
  iptables -t nat -F AE_OUT 2>/dev/null
  iptables -t nat -X AE_OUT 2>/dev/null
  iptables -t nat -N AE_OUT || return 1
  iptables -t nat -A AE_OUT -o lo -j RETURN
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
}

rotate_logs() {
  for f in $LOG $DATA/ui.log $DATA/run.log; do
    [ -f "$f" ] || continue
    sz=$(stat -c %s "$f" 2>/dev/null || echo 0)
    if [ "$sz" -gt 2097152 ]; then
      tail -c 65536 "$f" 2>/dev/null > "$f.t"
      cat "$f.t" > "$f" 2>/dev/null
      rm -f "$f.t"
    fi
  done
}

start_core() {
  pkill -x mihomo 2>/dev/null
  sleep 1
  nohup $DATA/mihomo -d $DATA -f $DATA/config.yaml > $DATA/run.log 2>&1 &
  sleep 2
  log "core started pid=$(pgrep -x mihomo)"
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
}

dns_tcp_fix() {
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

while true; do
  date '+%s' > $HB
  pgrep -x aeui >/dev/null || start_ui
  if [ -f $DATA/run/disabled ]; then
    sleep 20
    continue
  fi
  pgrep -x mihomo >/dev/null || { log "core dead, restart"; start_core; }
  dedup_core
  clean_bad
  dns_tcp_fix
  rules_ok || { log "rules lost, reapply"; apply_rules; }
  dns_prio
  rotate_logs
  sleep 20
done
