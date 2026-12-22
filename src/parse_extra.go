package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// absentCred 判凭据是否为占位空值。机场订阅常把缺省账号/密码写成 "null"、"nil"、
// "none" 这类字面量，与真正的空凭据一样代理侧不认；必须在解析层剔除，不能进实测凑数。
func absentCred(v interface{}) bool {
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(v))) {
	case "", "<nil>", "null", "nil", "none", "n/a", "na", "-", "*":
		return true
	}
	return false
}

// 三类此前被 collect 直接丢弃的协议：http / socks5 / ssr。
// 解析按 mihomo 的字段规范，能不能用交给三站实测，不在解析层做取舍。

// parseHTTP 解析 http:// 与 https:// 代理链接。https 走 TLS。
func parseHTTP(u *url.URL, tlsOn bool) map[string]interface{} {
	m := map[string]interface{}{
		"name": "v", "type": "http", "server": u.Hostname(), "port": urlPort(u),
	}
	if u.User != nil {
		if n := u.User.Username(); n != "" {
			m["username"] = n
		}
		if pw, ok := u.User.Password(); ok && pw != "" {
			m["password"] = pw
		}
	}
	if tlsOn {
		m["tls"] = true
		m["skip-cert-verify"] = true
	}
	return m
}

// parseSocks5 解析 socks5:// 与 socks5h://。
func parseSocks5(u *url.URL) map[string]interface{} {
	m := map[string]interface{}{
		"name": "v", "type": "socks5", "server": u.Hostname(), "port": urlPort(u),
	}
	if u.User != nil {
		if n := u.User.Username(); n != "" {
			m["username"] = n
		}
		if pw, ok := u.User.Password(); ok && pw != "" {
			m["password"] = pw
		}
	}
	return m
}

// parseHostPort 识别裸 "ip:port" 一行一条的列表（公共代理源最主流的格式）。
// 这类列表绝大多数就是 SOCKS5，按 socks5 入库，能不能用交给实测，不在解析层挑剔。
// 只认单个冒号、手写的 IPv4/主机名；IPv6 与带路径的行返回 nil，交给别的分支。
func parseHostPort(s string) map[string]interface{} {
	if strings.Count(s, ":") != 1 {
		return nil
	}
	host, portStr, _ := strings.Cut(s, ":")
	host = strings.TrimSpace(host)
	portStr = strings.TrimSpace(portStr)
	if host == "" || strings.ContainsAny(host, " \t/?#") {
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil
	}
	return map[string]interface{}{"name": "v", "type": "socks5", "server": host, "port": port}
}

// parseSSR 解析 ssr://：主体 base64(host:port:protocol:method:obfs:base64(password))，
// 后面可跟 /?remarks=&obfsparam=&protoparam=（同样 base64url）。
func parseSSR(raw string) map[string]interface{} {
	s := strings.TrimPrefix(raw, "ssr://")
	dec, ok := b64decode(s)
	if !ok {
		return nil
	}
	head, query := dec, ""
	if i := strings.Index(dec, "/?"); i >= 0 {
		head, query = dec[:i], dec[i+2:]
	}
	f := strings.Split(head, ":")
	if len(f) < 6 {
		return nil
	}
	port, _ := strconv.Atoi(f[1])
	if f[0] == "" || port <= 0 || port > 65535 {
		return nil
	}
	pw, ok := b64decode(f[5])
	if !ok || pw == "" {
		return nil
	}
	m := map[string]interface{}{
		"name": "v", "type": "ssr", "server": f[0], "port": port,
		"protocol": f[2], "cipher": f[3], "obfs": f[4], "password": pw,
	}
	q, _ := url.ParseQuery(query)
	if v := q.Get("obfsparam"); v != "" {
		if d, ok := b64decode(v); ok && d != "" {
			m["obfs-param"] = d
		}
	}
	if v := q.Get("protoparam"); v != "" {
		if d, ok := b64decode(v); ok && d != "" {
			m["protocol-param"] = d
		}
	}
	return m
}

// nodeAcceptable 挡掉内核一定加载不了的节点。
// 实测 ss-2022 的密码是标准 base64（含 '+' 或 '/'）时，mihomo 按 URL-safe 口径
// 解码会直接报 "illegal base64"，整份配置被判非法、内核起不来、guard 回退旧配置——
// 用户看到的现象就是"订阅导进去了，节点却没生效"。这类节点留给实测也没用，必须剔除。
func nodeAcceptable(p map[string]interface{}) bool {
	t := strings.ToLower(strings.TrimSpace(fmt.Sprint(p["type"])))
	// 无凭据的 http/socks5 开放代理：延时接口按代理侧 CONNECT 应答判成功，
	// 实际目标往往打不开，属于假活，直接不进实测。
	if t == "http" || t == "https" || t == "socks5" || t == "socks5h" {
		u := p["username"]
		pw := p["password"]
		if absentCred(u) || absentCred(pw) {
			return false
		}
	}
	if t != "ss" {
		return true
	}
	cipher := strings.ToLower(strings.TrimSpace(fmt.Sprint(p["cipher"])))
	if !strings.HasPrefix(cipher, "2022-") {
		return true
	}
	if absentCred(p["password"]) {
		return false
	}
	pw := strings.TrimSpace(fmt.Sprint(p["password"]))
	// 2022 密钥只接受 URL-safe 字符集，'=' '+' '/' 一律视为内核不可用。
	return !strings.ContainsAny(pw, "+/=")
}

// nodeSecret 取节点真实凭据。各协议字段名不同，指纹必须带上它，
// 否则同一台机器上不同账号的两条会被当成同一条。
func nodeSecret(p map[string]interface{}) string {
	for _, key := range []string{"uuid", "password", "auth"} {
		if v := strings.TrimSpace(fmt.Sprint(p[key])); !absentCred(v) {
			return v
		}
	}
	return ""
}

// nodeFingerprint 六元指纹：type|server|port|secret|sni|network。
// 旧键只看 server|port|type，同机不同凭据会被判重，先到先得常常留下失效那条。
func nodeFingerprint(p map[string]interface{}) string {
	server := strings.TrimSpace(fmt.Sprint(p["server"]))
	sni := ""
	for _, key := range []string{"sni", "servername"} {
		if v := strings.TrimSpace(fmt.Sprint(p[key])); v != "" && v != "<nil>" {
			sni = v
			break
		}
	}
	network := ""
	for _, key := range []string{"network", "obfs"} {
		if v := strings.TrimSpace(fmt.Sprint(p[key])); v != "" && v != "<nil>" {
			network = v
			break
		}
	}
	t := strings.ToLower(strings.TrimSpace(fmt.Sprint(p["type"])))
	return fmt.Sprintf("%s|%s|%v|%s|%s|%s", t, server, p["port"], nodeSecret(p), sni, network)
}
