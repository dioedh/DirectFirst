#!/system/bin/sh
pkill -x mihomo 2>/dev/null
pkill -x aeui 2>/dev/null
pkill -f "/data/adb/autoegress/guard.sh" 2>/dev/null
# 外哨兵不随模块目录一起消失，必须显式杀掉并删除，否则卸载后会一直尝试拉起已删的 guard
pkill -f "zz-autoegress-guard" 2>/dev/null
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
