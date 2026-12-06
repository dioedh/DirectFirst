#!/system/bin/sh
SKIPUNZIP=0
set_perm_recursive $MODPATH 0 0 0755 0644
set_perm $MODPATH/bin/mihomo 0 0 0755
set_perm $MODPATH/bin/aeui 0 0 0755
set_perm $MODPATH/service.sh 0 0 0755
set_perm $MODPATH/guard.sh 0 0 0755
set_perm $MODPATH/action.sh 0 0 0755
set_perm $MODPATH/uninstall.sh 0 0 0755
set_perm $MODPATH/DirectFirst.apk 0 0 0644

# 刷入即装控制台 App（已装同签名则覆盖升级，保留桌面图标位置）
[ -f $MODPATH/DirectFirst.apk ] && pm install -r -g $MODPATH/DirectFirst.apk >/dev/null 2>&1

# 兜底：解压阶段若目标二进制正被执行，写入会失败但安装照常结束，
# 模块目录里就留着旧版本；下次开机 service.sh 又会把它复制回运行时，
# 升级等于白做。这里从安装包重新解到临时目录，再原子替换一次。
if [ -f "$MODPATH/bin/aeui" ] && [ -f "$ZIPFILE" ]; then
    _tmp="$MODPATH/.unz"
    rm -rf "$_tmp"
    unzip -o "$ZIPFILE" "bin/aeui" -d "$_tmp" >/dev/null 2>&1
    if [ -f "$_tmp/bin/aeui" ]; then
        cp -f "$_tmp/bin/aeui" "$MODPATH/bin/aeui.tmp" 2>/dev/null && \
            mv -f "$MODPATH/bin/aeui.tmp" "$MODPATH/bin/aeui" 2>/dev/null
        set_perm "$MODPATH/bin/aeui" 0 0 0755
    fi
    rm -rf "$_tmp"
fi
