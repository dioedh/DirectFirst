#!/system/bin/sh
DATA=/data/adb/autoegress

pgrep -x aeui >/dev/null || { setsid $DATA/aeui >/dev/null 2>&1 & sleep 1; }

am start -a android.intent.action.VIEW -d "http://127.0.0.1:8080/" >/dev/null 2>&1
echo "已打开 DirectFirst 操作页面"
