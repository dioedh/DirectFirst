#!/system/bin/sh
# 「操作」按钮入口。
#
# 顺序：先等本机接口就绪（否则壳打开就是白屏），再确保壳已安装，最后拉起壳。
# 壳自己不做业务，所有数字来自 127.0.0.1:8080，页面文件是 $DATA/page.html。
: "${MODDIR:=${0%/*}}"

# 最多等 10 秒：service.sh 已经把 aeui 复制好，正常 1~2 秒就 ready。
n=0
while [ $n -lt 25 ]; do
  curl -sf -o /dev/null -m 1 http://127.0.0.1:8080/api/state && break
  sleep 0.4
  n=$((n+1))
done

# 系统清过应用数据、或模块重装后壳可能不在，就地补装（静默，失败也不弹错）。
if ! pm path com.autoegress.shell >/dev/null 2>&1; then
  pm install -r -g "$MODDIR/bin/shell.apk" >/dev/null 2>&1
fi

am start -n com.autoegress.shell/.MainActivity >/dev/null 2>&1
exit 0
