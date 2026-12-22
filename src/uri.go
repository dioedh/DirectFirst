package main

// 把内核定义反推成标准分享链接，导出 TXT 时逐行写入，供其他代理软件按文件导入。
// 没有通用 URI 标准的协议（anytls / wireguard）返回空，导出时跳过。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

func uStr(p map[string]interface{}, k string) string {
	v, ok := p[k]
	if !ok || v == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == "" || s == "<nil>" || s == "nil" || s == "null" {
		return ""
	}
	return s
}

// defToURI 按协议把定义还原成标准链接；缺关键字段或协议无通用标准时返回空。
func defToURI(p map[string]interface{}) string {
	typ := strings.ToLower(uStr(p, "type"))
	server := uStr(p, "server")
	port := uStr(p, "port")
	if server == "" || port == "" {
		return ""
	}
	name := url.PathEscape(uriName(p))
	host := server + ":" + port
	switch typ {
	case "ss":
		cred := uStr(p, "cipher") + ":" + uStr(p, "password")
		b := base64.StdEncoding.EncodeToString([]byte(cred))
		return "ss://" + b + "@" + host + "#" + name
	case "trojan":
		return "trojan://" + uStr(p, "password") + "@" + host + sniQ(p) + "#" + name
	case "hysteria2", "hy2":
		return "hysteria2://" + uStr(p, "password") + "@" + host + sniQ(p) + "#" + name
	case "hysteria":
		return "hysteria://" + uStr(p, "password") + "@" + host + sniQ(p) + "#" + name
	case "http":
		return userPw("http", p, host, name)
	case "socks5", "socks5h":
		return userPw("socks5", p, host, name)
	case "vless":
		return vlessURI(p, host, name)
	case "vmess":
		return vmessURI(p, host, name)
	}
	return ""
}

func uriName(p map[string]interface{}) string { return uStr(p, "name") }

func sniQ(p map[string]interface{}) string {
	sni := uStr(p, "sni")
	if sni == "" {
		sni = uStr(p, "servername")
	}
	if sni == "" {
		return ""
	}
	return "?sni=" + url.QueryEscape(sni)
}

func userPw(scheme string, p map[string]interface{}, host, name string) string {
	u := uStr(p, "username")
	pw := uStr(p, "password")
	auth := u
	if pw != "" {
		auth += ":" + pw
	}
	if auth != "" {
		host = auth + "@" + host
	}
	return scheme + "://" + host + "#" + name
}

func vlessURI(p map[string]interface{}, host, name string) string {
	q := url.Values{}
	sec := ""
	if t, _ := p["tls"].(bool); t {
		sec = "tls"
	}
	if ro, ok := p["reality-opts"].(map[string]interface{}); ok {
		if _, has := ro["public-key"]; has {
			sec = "reality"
		}
	}
	if sec != "" {
		q.Set("security", sec)
	}
	if sni := uStr(p, "sni"); sni != "" {
		q.Set("sni", sni)
	} else if sni := uStr(p, "servername"); sni != "" {
		q.Set("sni", sni)
	}
	if net := uStr(p, "network"); net != "" {
		q.Set("type", net)
	}
	if f := uStr(p, "flow"); f != "" {
		q.Set("flow", f)
	}
	// REALITY 必须走 uTLS，缺 fp 的链接在 sing-box 系客户端（Karing 等）会被直接拒：
	// "uTLS is required by reality client"。normalizeTLS 已保证 REALITY 节点带 client-fingerprint。
	if fp := uStr(p, "client-fingerprint"); fp != "" {
		q.Set("fp", fp)
	}
	if ro, ok := p["reality-opts"].(map[string]interface{}); ok {
		if v := uStr(ro, "public-key"); v != "" {
			q.Set("pbk", v)
		}
		if v := uStr(ro, "short-id"); v != "" {
			q.Set("sid", v)
		}
	}
	if ws, ok := p["ws-opts"].(map[string]interface{}); ok {
		if v := uStr(ws, "path"); v != "" {
			q.Set("path", v)
		}
	}
	if gr, ok := p["grpc-opts"].(map[string]interface{}); ok {
		if v := uStr(gr, "grpc-service-name"); v != "" {
			q.Set("serviceName", v)
		}
	}
	u := "vless://" + uStr(p, "uuid") + "@" + host
	if qs := q.Encode(); qs != "" {
		u += "?" + qs
	}
	return u + "#" + name
}

func vmessURI(p map[string]interface{}, host, name string) string {
	m := map[string]interface{}{
		"v":    "2",
		"ps":   uriName(p),
		"add":  uStr(p, "server"),
		"port": uStr(p, "port"),
		"id":   uStr(p, "uuid"),
		"aid":  uStr(p, "alterId"),
		"scy":  "auto",
		"net":  defaultNet(uStr(p, "network")),
	}
	if t, _ := p["tls"].(bool); t {
		m["tls"] = "tls"
	}
	if sni := uStr(p, "servername"); sni != "" {
		m["sni"] = sni
	}
	if ws, ok := p["ws-opts"].(map[string]interface{}); ok {
		if v := uStr(ws, "path"); v != "" {
			m["path"] = v
		}
		if h, ok := ws["headers"].(map[string]interface{}); ok {
			if hv := uStr(h, "Host"); hv != "" {
				m["host"] = hv
			}
		}
	}
	b, _ := json.Marshal(m)
	return "vmess://" + base64.StdEncoding.EncodeToString(b)
}

func defaultNet(net string) string {
	if net == "" {
		return "tcp"
	}
	return net
}
