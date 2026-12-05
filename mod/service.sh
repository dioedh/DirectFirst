#!/system/bin/sh
MODDIR=${0%/*}
DATA=/data/adb/autoegress

mkdir -p $DATA
cp -f $MODDIR/bin/mihomo $DATA/mihomo
chmod 755 $DATA/mihomo
cp -f $MODDIR/bin/aeui $DATA/aeui
chmod 755 $DATA/aeui
cp -f $MODDIR/Country.mmdb $DATA/Country.mmdb
cp -f $MODDIR/geoip.db $DATA/geoip.db
cp -f $MODDIR/geosite.dat $DATA/geosite.dat
[ -f $DATA/config.yaml ] || cp -f $MODDIR/config.yaml $DATA/config.yaml
cp -f $MODDIR/guard.sh $DATA/guard.sh
chmod 755 $DATA/guard.sh

# 外层哨兵也放一份到 DATA：它和 guard 互为兜底，任意一方被杀，另一方负责拉起
cp -f $MODDIR/outer.sh $DATA/outer.sh
chmod 755 $DATA/outer.sh

setsid sh $DATA/guard.sh run >/dev/null 2>&1 &
setsid sh $DATA/outer.sh run >/dev/null 2>&1 &

# 桌面壳 App 自检：模块升级/重刷后没装就自动装回，桌面图标不会丢
if [ -f $MODDIR/DirectFirst.apk ]; then
  pm list packages 2>/dev/null | grep -q com.autoegress.ui || pm install -r -g $MODDIR/DirectFirst.apk >/dev/null 2>&1
fi
