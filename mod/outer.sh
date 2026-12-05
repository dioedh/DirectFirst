#!/system/bin/sh
# DirectFirst 外层哨兵：只保证 guard.sh 活着，不碰任何规则
# 单实例 + 心跳校验：guard 心跳超过 90 秒未更新视为僵死，强杀后重建

DG=/data/adb/autoegress
PIDF=$DG/run/outer.pid
mkdir -p "$DG/run"
echo -1000 > /proc/self/oom_score_adj 2>/dev/null

is_me() {
  mp=$1
  [ -n "$mp" ] || return 1
  [ -r "/proc/$mp/cmdline" ] || return 1
  # 身份唯一形态：`sh <...>/outer.sh run`。不看整串 cmdline，
  # 否则 `sh -c '...outer.sh'` 这种包装进程会被误认成自己，锁就废了。
  mn=$(tr -cd '\000' < "/proc/$mp/cmdline" 2>/dev/null | wc -c)
  [ "$mn" = "3" ] || return 1
  ma=$(tr '\000' '\n' < "/proc/$mp/cmdline" 2>/dev/null | sed -n '2p')
  mb=$(tr '\000' '\n' < "/proc/$mp/cmdline" 2>/dev/null | sed -n '3p')
  [ "$mb" = "run" ] || return 1
  case "$ma" in
    */outer.sh|./outer.sh|outer.sh) return 0 ;;
  esac
  return 1
}

guard_alive() {
  # 用 guard 自己写的 pid 文件 + argv 校验，不用 pgrep 的字符串匹配
  gp=$(cat "$DG/run/guard.pid" 2>/dev/null)
  [ -n "$gp" ] || return 1
  [ -r "/proc/$gp/cmdline" ] || return 1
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

# 身份唯一形态：不带 run 的启动就地换成 run 重新执行，不再保留两条分支
if [ "$1" != "run" ]; then
  exec sh "$DG/outer.sh" run
fi
echo $$ > "$PIDF"

i=0
while [ $i -lt 60 ]; do
  [ "$(getprop sys.boot_completed)" = "1" ] && break
  sleep 2
  i=$((i+1))
done

while true; do
  # 关闭态也要保活 guard：guard 自己按 disabled 标记维持"规则清空/直连"，
  # 这里若跳过不管，用户关闭期间 guard 一死，重新开启就得等 60 秒才恢复代理。
  if guard_alive; then
    if [ "$(hb_age)" -gt 90 ]; then
      kill -9 "$(cat "$DG/run/guard.pid" 2>/dev/null)" 2>/dev/null
      echo "$(date +%s) outer: guard heartbeat stale, killed" >> "$DG/guard.log"
      sleep 2
    fi
  fi
  if ! guard_alive; then
    setsid sh "$DG/guard.sh" run >/dev/null 2>&1 < /dev/null &
    echo "$(date +%s) outer: guard restarted" >> "$DG/guard.log"
  fi
  sleep 40
done
