#!/system/bin/sh
# 功能验收：每行 名称|OK|说明 或 名称|FAIL|说明，全部 OK 时退出码 0。
# 名称与 features.md 里标 verify 的行逐字一致；只读检查，三项出网各发一个请求。

M=/data/adb/modules/autoegress
D=/data/adb/autoegress
C=$D/config.yaml
okn=0
badn=0

ok() { echo "$1|OK|$2"; okn=$((okn + 1)); }
fail() { echo "$1|FAIL|$2"; badn=$((badn + 1)); }

# 内核就绪：aeui 先监听 8080，mihomo 之后才完成配置；开机/热激活的十几秒里
# 直接查池、查导出、发 gstatic 请求都会得到空池或 000。这里不空等固定秒数，
# 每一轮都实际打一次代理口的 gstatic 204，拿到 204 才算内核可出网。
i=0
gg=""
while [ "$i" -lt 20 ]; do
  gg=$(curl -s -o /dev/null -w '%{http_code}' -x 127.0.0.1:7890 --max-time 4 https://www.gstatic.com/generate_204)
  [ "$gg" = "204" ] && break
  sleep 1
  i=$((i + 1))
done

# 安装与升级
if [ -r "$M/module.prop" ] && grep -q '^id=' "$M/module.prop"; then
  ok "安装与升级" "module.prop 可读且 id 存在"
else
  fail "安装与升级" "module.prop 缺失或不可读"
fi

# 数据持久化
if [ -d "$D" ]; then ok "数据持久化" "$D 存在"; else fail "数据持久化" "$D 缺失"; fi

# 面板
if ps -A | grep -q aeui && ss -tln | grep -q '127.0.0.1:8080'; then
  ok "面板" "aeui 在跑，8080 监听"
else
  fail "面板" "aeui 未运行或 8080 未监听"
fi

# 内核
if ps -A | grep -q mihomo && ss -tln | grep -q '127.0.0.1:7890' && ss -tln | grep -q '127.0.0.1:9090'; then
  ok "内核" "mihomo 在跑，7890 与 9090 监听"
else
  fail "内核" "mihomo 未运行或端口缺失"
fi

# 系统 IPv6：TUN 只接管 IPv4，IPv6 归还系统。mihomo 的 9000 黑洞或旧版 AE6_OUT
# 任意一个存在，手机即使有 IPv6 地址也出不了网。
if ! ip -6 rule show 2>/dev/null | grep -q '^9000:.*unreachable' \
  && ! ip6tables -S OUTPUT 2>/dev/null | grep -q -- '-j AE6_OUT'; then
  ok "系统 IPv6" "无 IPv6 黑洞规则与 AE6_OUT"
else
  fail "系统 IPv6" "存在 IPv6 黑洞规则或 AE6_OUT"
fi

# 出口池
if [ -s "$C" ] && grep -qE '"proxies"?:' "$C" && grep -qE '"name": "AUTO"|name: AUTO' "$C"; then
  ok "出口池" "config 含 proxies 且 AUTO 组已下发"
else
  fail "出口池" "config 缺 proxies 或 AUTO 组"
fi

# UDP 出口就绪：gstatic 204 只证明 TCP 主组可用，AUTO-UDP 可能仍在开机恢复窗口。
# 这里等池真正挂上 UDP 组员，再逐个回查能力；不等满 20 秒就拿到空组会误报。
i=0
st=""
while [ "$i" -lt 10 ]; do
  st=$(curl -s --max-time 8 'http://127.0.0.1:8080/api/state')
  printf '%s' "$st" | grep -qE '"udp_first":[[:space:]]*[1-9]' && break
  sleep 2
  i=$((i + 1))
done

# UDP 出口：必须有可承载 UDP 的组员；全 HTTP-only 时应为空并由规则落 REJECT。
# 只看数量不够：HTTP 代理被订阅标成 udp:true 时 mihomo 实际仍是 udp=false，
# 必须逐个组员回查内核上报的 udp 能力。
st=$(curl -s --max-time 8 'http://127.0.0.1:8080/api/state')
if printf '%s' "$st" | grep -qE '"udp_first":[[:space:]]*[1-9]'; then
  g=$(curl -s --max-time 8 -H 'Authorization: Bearer ae' 'http://127.0.0.1:9090/proxies/AUTO-UDP')
  names=$(printf '%s' "$g" | grep -oE '"n[0-9]{4}"' | tr -d '"' | sort -u)
  cnt=0
  bad=0
  for n in $names; do
    cnt=$((cnt + 1))
    u=$(curl -s --max-time 8 -H 'Authorization: Bearer ae' "http://127.0.0.1:9090/proxies/$n")
    printf '%s' "$u" | grep -q '"udp":true' || bad=$((bad + 1))
  done
  if [ "$cnt" -gt 0 ] && [ "$bad" -eq 0 ]; then
    ok "UDP 出口" "AUTO-UDP 组员全部 udp=true"
  else
    fail "UDP 出口" "AUTO-UDP 含 $bad/$cnt 条不支持 UDP 的节点"
  fi
else
  fail "UDP 出口" "AUTO-UDP 为空，QUIC 只能回落 REJECT"
fi

# 订阅
if [ -s "$D/subs.json" ] && grep -q '"url"' "$D/subs.json"; then
  ok "订阅" "subs.json 含订阅条目"
else
  fail "订阅" "subs.json 为空或无 url"
fi

# 节点导出
nx=$(curl -s --max-time 8 'http://127.0.0.1:8080/api/nodeexport?n=1')
if printf '%s' "$nx" | grep -q '"ok":true' && printf '%s' "$nx" | grep -q 'proxies:' && printf '%s' "$nx" | grep -q 'MATCH,PROXY'; then
  ok "节点导出" "接口返回可导入的 Clash YAML"
else
  fail "节点导出" "接口未返回可导入的 YAML"
fi

# 谷歌（gg 是上面就绪轮询的结果，不重复发请求）
if [ "$gg" = "204" ]; then ok "谷歌" "gstatic 204"; else fail "谷歌" "gstatic 返回 $gg"; fi

# YouTube 接口：必须打到主站，不再用 i.ytimg.com 的缩略图域冒充应用可用。
yt=$(curl -s -o /dev/null -w '%{http_code}' -x 127.0.0.1:7890 --max-time 8 https://www.youtube.com/)
if [ "$yt" = "200" ]; then ok "YouTube 接口" "www.youtube.com 200"; else fail "YouTube 接口" "www.youtube.com 返回 $yt"; fi

echo "合计: OK=$okn FAIL=$badn"
[ "$badn" -eq 0 ] && exit 0 || exit 1
