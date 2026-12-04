#!/system/bin/sh
# DirectFirst 外层哨兵：只保证 guard.sh 活着，不碰任何规则
# 单实例 + 心跳校验：guard 心跳超过 90 秒未更新视为僵死，强杀后重建

DG=/data/adb/autoegress
PIDF=$DG/run/outer.pid
mkdir -p "$DG/run"

is_me() {
  [ -n "$1" ] || return 1
  [ -r "/proc/$1/cmdline" ] || return 1
  case "$(tr '\000' ' ' < "/proc/$1/cmdline" 2>/dev/null)" in
    *zz-autoegress-guard*) return 0 ;;
  esac
  return 1
}

guard_alive() {
  pgrep -f "^sh /data/adb/autoegress/guard\.sh" >/dev/null 2>&1
}

hb_age() {
  now=$(date +%s)
  t=$(cat "$DG/run/heartbeat" 2>/dev/null || echo 0)
  case "$t" in
    ''|*[!0-9]*) t=0 ;;
  esac
  echo $((now - t))
}

if [ -f "$PIDF" ]; then
  old=$(cat "$PIDF" 2>/dev/null)
  if [ "$old" != "$$" ] && is_me "$old"; then
    exit 0
  fi
fi
echo $$ > "$PIDF"

i=0
while [ $i -lt 60 ]; do
  [ "$(getprop sys.boot_completed)" = "1" ] && break
  sleep 2
  i=$((i+1))
done

while true; do
  if [ -f "$DG/run/disabled" ]; then
    sleep 60
    continue
  fi
  if guard_alive; then
    if [ "$(hb_age)" -gt 90 ]; then
      pkill -f "^sh /data/adb/autoegress/guard\.sh" 2>/dev/null
      echo "$(date +%s) outer: guard heartbeat stale, killed" >> "$DG/guard.log"
      sleep 2
    fi
  fi
  if ! guard_alive; then
    setsid sh "$DG/guard.sh" >/dev/null 2>&1 < /dev/null &
    echo "$(date +%s) outer: guard restarted" >> "$DG/guard.log"
  fi
  sleep 40
done
