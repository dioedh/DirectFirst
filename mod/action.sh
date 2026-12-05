#!/system/bin/sh
# 操作按钮：拉起桌面壳 App，不再经过任何浏览器
DATA=/data/adb/autoegress
MODDIR=${0%/*}
APK=$MODDIR/DirectFirst.apk

pgrep -x aeui >/dev/null || { setsid $DATA/aeui >/dev/null 2>&1 & sleep 1; }

if ! pm list packages 2>/dev/null | grep -q com.autoegress.ui; then
  [ -f "$APK" ] && pm install -r -g "$APK" >/dev/null 2>&1
fi

if am start -n com.autoegress.ui/.MainActivity >/dev/null 2>&1; then
  echo "已打开 DirectFirst 控制台"
else
  echo "控制台 App 未安装，请手动安装模块目录下的 DirectFirst.apk"
fi
