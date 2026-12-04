#!/system/bin/sh
SKIPUNZIP=0
set_perm_recursive $MODPATH 0 0 0755 0644
set_perm $MODPATH/bin/mihomo 0 0 0755
set_perm $MODPATH/bin/aeui 0 0 0755
set_perm $MODPATH/service.sh 0 0 0755
set_perm $MODPATH/guard.sh 0 0 0755
set_perm $MODPATH/action.sh 0 0 0755
set_perm $MODPATH/uninstall.sh 0 0 0755
