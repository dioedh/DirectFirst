#!/system/bin/sh
: "${MODDIR:=${0%/*}}"
DATA=/data/adb/autoegress

mkdir -p $DATA $DATA/run
# 生命周期打点：verify.ps1 靠它判断本次开机这一阶段有没有真的跑起来。
echo "$(date +%s)" > $DATA/run/svc.start

# 原子替换：先写 .new 再 mv。cp -f 直接覆盖时掉电/磁盘满会留下半截二进制，
# 核心就再也起不来；rename 是原子的，要么旧文件完好，要么新文件完整。
copy_atomic() {
  src="$1"; dst="$2"; mode="$3"
  cp -f "$src" "$dst.new" || { rm -f "$dst.new"; return 1; }
  chmod "$mode" "$dst.new" || { rm -f "$dst.new"; return 1; }
  mv -f "$dst.new" "$dst"
}

copy_atomic $MODDIR/bin/mihomo $DATA/mihomo 755
copy_atomic $MODDIR/bin/aeui $DATA/aeui 755
# 页面是 UI 的唯一实体：每次开机都从模块同步，保证升级后看到的是新版界面。
# 临时调样式可以直接 push 到 $DATA/page.html 后刷新，重启会被模块版覆盖回正确状态。
[ -f $MODDIR/page.html ] && copy_atomic $MODDIR/page.html $DATA/page.html 644
copy_atomic $MODDIR/Country.mmdb $DATA/Country.mmdb 644
copy_atomic $MODDIR/geoip.db $DATA/geoip.db 644
copy_atomic $MODDIR/geosite.dat $DATA/geosite.dat 644
# 用户配置只在不存在时铺模板，绝不覆盖（里面是用户的节点与池）
[ -f $DATA/config.yaml ] || copy_atomic $MODDIR/config.yaml $DATA/config.yaml 644
copy_atomic $MODDIR/guard.sh $DATA/guard.sh 755
copy_atomic $MODDIR/outer.sh $DATA/outer.sh 755

# 热激活/重刷语义：上面的原子替换只换了磁盘文件，旧 aeui / mihomo 仍映射着
# 已被删除的旧 inode。只拉起 guard 的话，它们的 pgrep 检查会认为进程“还活着”，
# 页面和内核就继续跑升级前的旧版本（表现为面板还能开、但行为和日志都不对）。
# 这里在启动看护前结束旧进程，由随后的 guard 用新文件重新拉起；
# 开机阶段本来就没有这两个进程，pkill 不命中，等同于空操作。
pkill -x aeui 2>/dev/null
pkill -x mihomo 2>/dev/null

# guard 与 outer 互为兜底：任意一方被杀，另一方负责拉起
setsid sh $DATA/guard.sh run >/dev/null 2>&1 &
setsid sh $DATA/outer.sh run >/dev/null 2>&1 &


