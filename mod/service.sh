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

setsid sh $DATA/guard.sh >/dev/null 2>&1 &
