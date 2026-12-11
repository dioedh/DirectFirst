#!/system/bin/sh
pkill -x mihomo 2>/dev/null
pkill -x aeui 2>/dev/null
pkill -f "/data/adb/autoegress/guard.sh" 2>/dev/null
# 外哨兵独立于模块目录，必须显式杀掉，否则卸载后还会尝试拉起已删的 guard
pkill -f "/data/adb/autoegress/outer.sh" 2>/dev/null
# 老版本外哨兵脚本名，存在就顺手清掉
rm -f /data/adb/service.d/zz-autoegress-guard.sh
iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
iptables -t nat -F AE_OUT 2>/dev/null
iptables -t nat -X AE_OUT 2>/dev/null
iptables -D OUTPUT -j AE_QUIC 2>/dev/null
iptables -F AE_QUIC 2>/dev/null
iptables -X AE_QUIC 2>/dev/null
ip6tables -D OUTPUT -j AE_QUIC6 2>/dev/null
ip6tables -F AE_QUIC6 2>/dev/null
ip6tables -X AE_QUIC6 2>/dev/null
ip6tables -D OUTPUT -j AE6_OUT 2>/dev/null
ip6tables -F AE6_OUT 2>/dev/null
ip6tables -X AE6_OUT 2>/dev/null
rm -rf /data/adb/autoegress
