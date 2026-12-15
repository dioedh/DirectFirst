#!/system/bin/sh
# 「操作」按钮：只在用户点按时把面板打开，平时绝不自动弹。
#
# 打开方式是模块自带的薄 WebView 壳（com.autoegress.shell）：全屏页面，
# 没有地址栏、没有标签页、没有任何浏览器界面，用户看到的只有面板本身。
# 壳不声明 LAUNCHER，桌面和应用列表里都找不到它，唯一入口是这里的按钮。
# 不起 httpd、不读 webroot、不做中间跳转页。

: "${MODDIR:=${0%/*}}"
DATA=/data/adb/autoegress
[ -f "$DATA/aeui" ] || DATA=$MODDIR
LOG="$DATA/run/action.log"
PANEL='http://127.0.0.1:8080/'
mkdir -p "$DATA/run" 2>/dev/null

say() {
    echo "$1"
    echo "$(date '+%m-%d %H:%M:%S') $1" >> "$LOG" 2>/dev/null
}

probe() {
    curl -sf -o /dev/null -m 1 'http://127.0.0.1:8080/api/state' 2>/dev/null
}

if ! probe; then
    if ! pgrep -x aeui >/dev/null 2>&1; then
        nohup "$DATA/aeui" >/dev/null 2>&1 &
    fi
    n=0
    while [ "$n" -lt 20 ]; do
        probe && break
        sleep 0.2
        n=$((n + 1))
    done
fi

if ! probe; then
    say "面板没起来，地址 $PANEL 打不开；看 $DATA/ui.log"
    exit 1
fi

# 壳（随模块携带的薄 WebView）在就拉起它：全屏页面、无地址栏、无任何浏览器界面。
# 规范 13.0 只允许这一种「点操作直接看到页面」的做法，且必须用 -n 指定活动，
# 不许用 -a VIEW -d http 走浏览器。
if pm path com.autoegress.shell >/dev/null 2>&1; then
    am start -n com.autoegress.shell/.MainActivity >/dev/null 2>&1
    say "已在应用内打开面板（壳，无浏览器界面）"
else
    say "面板在跑：$PANEL；壳没装上，重刷一次模块"
fi
exit 0
