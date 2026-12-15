#!/system/bin/sh
# 卸载只回收本模块自己的东西。
#
# AE_OUT 是共享链：dns-filter 的 53→15533、ciadpi 的 1081 都住在里面。
# 整链 -F/-X 会连它们一起清掉，对方下一轮重放，卸载反而制造一场规则抖动；
# 挂载点也不动——摘掉 OUTPUT 上的 -j AE_OUT，别人的 DNS 入口当场就断。
# 本模块只在里面写过一个阶段的旧特征条目（7892 重定向、53→1053），按特征逐条删。

: "${MODPATH:=${0%/*}}"
_modid=${MODPATH##*/}

# 保留名护栏：取空、取到 . / ..、带路径分隔符或系统目录名时一律跳过，
# 避免 rm -rf /data/adb/ 或 rm -rf /data 这类灾难。
case "$_modid" in
    ""|.|..|*/*|modules|modules_update|service.d|lspd|adb|mh|bin|magisk) _modid='' ;;
esac

# 模块目录之外的脚本：Magisk 会把 boot-completed.sh 装成
# /data/adb/service.d/<id>-boot-completed.sh，uninstall 兜底脚本也在同一目录。
# 它们不随模块目录删除，按 id 精确回收，避免卸载后仍被开机拉起。
[ -n "$_modid" ] && rm -f "/data/adb/service.d/$_modid-boot-completed.sh" "/data/adb/service.d/$_modid-uninstall.sh" 2>/dev/null
# 旧版外哨兵脚本名，存在就顺手清掉
rm -f /data/adb/service.d/zz-autoegress-guard.sh 2>/dev/null

# 进程按路径杀，不按进程名一刀切：机器上可能还有别人的同名内核。
pkill -f "/data/adb/autoegress/bin/mihomo" 2>/dev/null
pkill -f "/data/adb/autoegress/bin/aeui" 2>/dev/null
pkill -f "/data/adb/autoegress/guard.sh" 2>/dev/null
pkill -f "/data/adb/autoegress/outer.sh" 2>/dev/null

# 共享链里只删本模块旧版写过的完整特征条目
_i=0
while iptables -t nat -S AE_OUT 2>/dev/null | grep -qF -- '-j REDIRECT --to-ports 7892'; do
  _l=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -F -- '-j REDIRECT --to-ports 7892' | head -1)
  iptables -t nat -D AE_OUT ${_l#-A AE_OUT } 2>/dev/null || break
  _i=$((_i + 1)); [ "$_i" -ge 20 ] && break
done
_i=0
while iptables -t nat -S AE_OUT 2>/dev/null | grep -qF -- '--dport 53 -j REDIRECT --to-ports 1053'; do
  _l=$(iptables -t nat -S AE_OUT 2>/dev/null | grep -F -- '--dport 53 -j REDIRECT --to-ports 1053' | head -1)
  iptables -t nat -D AE_OUT ${_l#-A AE_OUT } 2>/dev/null || break
  _i=$((_i + 1)); [ "$_i" -ge 20 ] && break
done

# 本模块独占的链整条删：AE_QUIC / AE_QUIC6 / AE6_OUT 只有本模块会建。
iptables -D OUTPUT -j AE_QUIC 2>/dev/null
iptables -F AE_QUIC 2>/dev/null
iptables -X AE_QUIC 2>/dev/null
ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
ip6tables -F AE_QUIC6 2>/dev/null
ip6tables -X AE_QUIC6 2>/dev/null
ip6tables -D OUTPUT -j AE6_OUT 2>/dev/null
ip6tables -F AE6_OUT 2>/dev/null
ip6tables -X AE6_OUT 2>/dev/null

# 白名单 uid 路由必须撤掉，否则应用继续被送进已停的内核，表现为整机断网。
while ip rule show 2>/dev/null | grep -qF 'lookup 2022'; do
  _r=$(ip rule show 2>/dev/null | grep -F 'lookup 2022' | head -1)
  ip rule del ${_r#*: } 2>/dev/null || break
done

# 面板壳随模块一起走：留着它只会变成一个打不开的空 WebView
pm uninstall com.autoegress.shell >/dev/null 2>&1

# 数据目录：模块所有运行期产物都在 /data/adb/<id>/，卸载整目录删掉。
[ -n "$_modid" ] && rm -rf "/data/adb/$_modid" 2>/dev/null

# Don't modify anything after this
if [ -f $INFO ]; then
  while read LINE; do
    if [ "$(echo -n $LINE | tail -c 1)" == "~" ]; then
      continue
    elif [ -f "$LINE~" ]; then
      mv -f $LINE~ $LINE
    else
      rm -f $LINE
      while true; do
        LINE=$(dirname $LINE)
        [ "$(ls -A $LINE 2>/dev/null)" ] && break 1 || rm -rf $LINE
      done
    fi
  done < $INFO
  rm -f $INFO
fi