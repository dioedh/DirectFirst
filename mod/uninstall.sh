#!/system/bin/sh
pkill -x mihomo 2>/dev/null
pkill -x aeui 2>/dev/null
pkill -f "/data/adb/autoegress/guard.sh" 2>/dev/null
iptables -t nat -D OUTPUT -j AE_OUT 2>/dev/null
iptables -t nat -F AE_OUT 2>/dev/null
iptables -t nat -X AE_OUT 2>/dev/null
iptables -D OUTPUT -j AE_QUIC 2>/dev/null
iptables -F AE_QUIC 2>/dev/null
iptables -X AE_QUIC 2>/dev/null
rm -rf /data/adb/autoegress
