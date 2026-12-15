##########################################################################################
#
# MMT Extended Config Script
#
##########################################################################################

##########################################################################################
# Replace list
##########################################################################################
# 本模块不替换任何系统目录，只做运行时接管，REPLACE 保持为空。
REPLACE="
"

##########################################################################################
# 安装前清理
##########################################################################################
# service.d 在模块目录之外，升级替换碰不到，旧版留下的兜底脚本会一直跟着开机跑。
# 安装开始时按 MODID 精确删一遍，和 uninstall.sh 保持两边对称；
# 通配符会把同前缀的别人脚本一起扫掉，所以不用 `autoegress-*.sh`。
if [ -n "$MODID" ]; then
  rm -f "/data/adb/service.d/$MODID-boot-completed.sh" 2>/dev/null
  rm -f "/data/adb/service.d/$MODID-uninstall.sh" 2>/dev/null
fi
# 旧版外哨兵脚本名，存在就顺手清掉
rm -f /data/adb/service.d/zz-autoegress-*.sh 2>/dev/null

##########################################################################################
# Permissions
##########################################################################################
set_permissions() {
  set_perm_recursive $MODPATH 0 0 0755 0644
  set_perm $MODPATH/bin/mihomo 0 0 0755
  set_perm $MODPATH/bin/aeui 0 0 0755
  # 「操作」按钮由 magisk 直接执行 action.sh，没有执行位会 Permission denied。
  set_perm $MODPATH/action.sh 0 0 0755
  set_perm $MODPATH/service.sh 0 0 0755
  set_perm $MODPATH/guard.sh 0 0 0755
  set_perm $MODPATH/outer.sh 0 0 0755
  set_perm $MODPATH/uninstall.sh 0 0 0755
  # 兜底：解压阶段若 aeui 正被执行，写入会失败，模块目录留下旧二进制，
  # 下次开机 service.sh 又会把它复制回运行时，升级等于白做。
  # 这里从安装包重新解到临时目录，再原子替换一次。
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

  # 入口只有管理器里的「操作」按钮，走 action.sh 拉起随模块携带的薄 WebView 壳
  # （com.autoegress.shell，不声明 LAUNCHER，桌面与应用列表里都没有它）。
  # 面板由 aeui 常驻直服，没有 webroot/、不起第二个 httpd。
  if [ -f "$MODPATH/bin/shell.apk" ]; then
    # 5.0.8 起壳换了签名（旧私钥已不可得）。Android 不允许签名不一致的覆盖安装；
    # 壳本身不存任何用户数据，所以只在这种明确的不兼容错误上卸载重装一次。
    # 其他失败（空间不足等）保持原样，不拿卸载当万能兜底。
    _ao=$(pm install -r -d "$MODPATH/bin/shell.apk" 2>&1)
    case "$_ao" in
      *UPDATE_INCOMPATIBLE*)
        pm uninstall com.autoegress.shell >/dev/null 2>&1
        pm install -d "$MODPATH/bin/shell.apk" >/dev/null 2>&1
        ;;
    esac
  fi

  # 安装器会把 .sh 里的注释和 shebang 一起剥掉，magisk 直接 exec action.sh 会
  # 报 Exec format error。这里从原始 zip 重新解出一份完整脚本并补执行位。
  if [ -f "$ZIPFILE" ]; then
    _ta="$MODPATH/.unza"
    rm -rf "$_ta"
    unzip -o "$ZIPFILE" "action.sh" -d "$_ta" >/dev/null 2>&1
    if [ -f "$_ta/action.sh" ]; then
      cp -f "$_ta/action.sh" "$MODPATH/action.sh.new" 2>/dev/null && \
        mv -f "$MODPATH/action.sh.new" "$MODPATH/action.sh" 2>/dev/null
      set_perm "$MODPATH/action.sh" 0 0 0755
    fi
    rm -rf "$_ta"
  fi

  # 页面是 UI 的唯一实体：安装完立刻铺到运行时目录，不必等重启。
  if [ -f "$MODPATH/page.html" ]; then
    mkdir -p /data/adb/autoegress
    cp -f "$MODPATH/page.html" /data/adb/autoegress/page.html 2>/dev/null
  fi
}

##########################################################################################
# MMT Extended Logic - Don't modify anything after this
##########################################################################################

SKIPUNZIP=1
unzip -qjo "$ZIPFILE" 'common/functions.sh' -d $TMPDIR >&2
. $TMPDIR/functions.sh
