package main

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 配置写盘前的最后一道关：288~300 条 socks5 混在全量节点里，yaml 必须一条不丢。
// 这条用例专门盯"解析成功但配置里没有"这类隐性丢节点。
func TestMarshalKeepsSocks5Count(t *testing.T) {
	ps := make([]map[string]interface{}, 0, 300)
	for i := 0; i < 300; i++ {
		m := parseHostPort(fmt.Sprintf("10.1.%d.%d:1080", i/250, i%250))
		if m == nil {
			t.Fatalf("第 %d 条构造失败", i)
		}
		m["name"] = fmt.Sprintf("n%04d", i)
		ps = append(ps, m)
	}
	b, err := yaml.Marshal(map[string]interface{}{"proxies": ps})
	if err != nil {
		t.Fatalf("marshal 失败: %v", err)
	}
	if c := strings.Count(string(b), "type: socks5"); c != 300 {
		t.Fatalf("yaml 输出 socks5 数 = %d，期望 300", c)
	}
}

func TestParseHTTPAndSocks5(t *testing.T) {
	u, err := url.Parse("https://user:pw@1.2.3.4:8443")
	if err != nil {
		t.Fatal(err)
	}
	m := parseHTTP(u, true)
	if m["type"] != "http" || m["tls"] != true {
		t.Fatalf("http 解析错误: %v", m)
	}
	if m["username"] != "user" || m["password"] != "pw" {
		t.Fatalf("http 认证字段错误: %v", m)
	}
	if fmt.Sprint(m["port"]) != "8443" {
		t.Fatalf("http 端口错误: %v", m["port"])
	}

	u2, err := url.Parse("socks5://a:b@5.6.7.8:1080")
	if err != nil {
		t.Fatal(err)
	}
	m2 := parseSocks5(u2)
	if m2["type"] != "socks5" || m2["username"] != "a" || m2["password"] != "b" {
		t.Fatalf("socks5 解析错误: %v", m2)
	}
}

func TestParseSSR(t *testing.T) {
	pw := base64.RawURLEncoding.EncodeToString([]byte("pass123"))
	body := "example.com:8388:auth_sha1_v4:aes-256-cfb:tls1.2_ticket_auth:" + pw
	raw := "ssr://" + base64.RawURLEncoding.EncodeToString([]byte(body))
	m := parseSSR(raw)
	if m == nil {
		t.Fatal("ssr 未解析")
	}
	if m["type"] != "ssr" || m["server"] != "example.com" || fmt.Sprint(m["port"]) != "8388" {
		t.Fatalf("ssr 基础字段错误: %v", m)
	}
	if m["protocol"] != "auth_sha1_v4" || m["cipher"] != "aes-256-cfb" || m["obfs"] != "tls1.2_ticket_auth" {
		t.Fatalf("ssr 协议字段错误: %v", m)
	}
	if m["password"] != "pass123" {
		t.Fatalf("ssr 密码错误: %v", m["password"])
	}
}

// 公共订阅里的 ss-2022 密码常以 "+" 开头。序列化不加引号时内核会读错，
// 整份配置被拒、回退旧配置——这条用例把"写盘值与内存值一致"钉死。
func TestMarshalCfgKeepsPlusBase64Password(t *testing.T) {
	pw := "+Swuws7mvR4pbA6jXQMD2jNPg0A9xX/Ozu+aHYTMdvg="
	cfg := map[string]interface{}{
		"proxies": []map[string]interface{}{{
			"name": "n0001", "type": "ss", "server": "15.237.186.144", "port": 443,
			"cipher": "2022-blake3-chacha20-poly1305", "password": pw,
		}},
	}
	b, err := marshalCfg(cfg)
	if err != nil {
		t.Fatalf("marshalCfg 失败: %v", err)
	}
	if !strings.Contains(string(b), "\""+pw+"\"") {
		t.Fatalf("密码未以引号原样输出:\n%s", string(b))
	}
	var back map[string]interface{}
	if err := yaml.Unmarshal(b, &back); err != nil {
		t.Fatalf("回读失败: %v", err)
	}
	px, _ := back["proxies"].([]interface{})
	if len(px) != 1 {
		t.Fatalf("回读节点数 = %d", len(px))
	}
	if got := fmt.Sprint(px[0].(map[string]interface{})["password"]); got != pw {
		t.Fatalf("密码被改写: %s", got)
	}
}

// ss-2022 的密钥只接受 URL-safe base64；标准 base64 会让内核整份配置报错。
func TestNodeAcceptableRejectsStdBase64_2022Key(t *testing.T) {
	bad := map[string]interface{}{"type": "ss", "cipher": "2022-blake3-chacha20-poly1305", "password": "+Swuws7mvR4pbA6jXQMD2jNPg0A9xX/Ozu+aHYTMdvg="}
	if nodeAcceptable(bad) {
		t.Fatal("含 +/ 的 2022 密钥必须剔除")
	}
	ok := map[string]interface{}{"type": "ss", "cipher": "2022-blake3-aes-128-gcm", "password": "Zm9vYmFyYmF6cXV4MTIzNDU2Nzg5MGFiY2RlZmdoaWo"}
	if !nodeAcceptable(ok) {
		t.Fatal("URL-safe 密钥应保留")
	}
	plain := map[string]interface{}{"type": "ss", "cipher": "aes-256-gcm", "password": "abc+/=="}
	if !nodeAcceptable(plain) {
		t.Fatal("非 2022 的 cipher 不受此规则约束")
	}
	if !nodeAcceptable(map[string]interface{}{"type": "socks5", "server": "1.2.3.4", "port": 1080}) {
		t.Fatal("socks5 节点应保留")
	}
}

func TestParseProxiesAcceptsBareHostPort(t *testing.T) {
	raw := []byte("107.174.30.94:1080\n# 注释行\n\n172.104.210.252:1080\n46.8.98.68:1080\n")
	ps, err := parseProxies(raw)
	if err != nil {
		t.Fatalf("裸 ip:port 列表应可解析，实际报错: %v", err)
	}
	if len(ps) != 3 {
		t.Fatalf("应解析出 3 条，实际 %d", len(ps))
	}
	for _, p := range ps {
		if p["type"] != "socks5" || fmt.Sprint(p["server"]) == "" || fmt.Sprint(p["server"]) == "<nil>" {
			t.Fatalf("裸 ip:port 应转成 socks5 节点: %v", p)
		}
	}
	if fmt.Sprint(ps[0]["port"]) != "1080" {
		t.Fatalf("端口错误: %v", ps[0]["port"])
	}
	if ps[0]["server"] != "107.174.30.94" {
		t.Fatalf("server 错误: %v", ps[0]["server"])
	}
}

func TestParseHostPortEdges(t *testing.T) {
	for _, bad := range []string{"", "1.2.3.4", "1.2.3.4:0", "1.2.3.4:70000", "1.2.3.4:abc", "2001:db8::1:1080", "a/b:1080"} {
		if m := parseHostPort(bad); m != nil {
			t.Fatalf("非法输入 %q 不应被识别: %v", bad, m)
		}
	}
	m := parseHostPort("proxy.example.com:7890")
	if m == nil || m["type"] != "socks5" || fmt.Sprint(m["port"]) != "7890" {
		t.Fatalf("合法主机名:端口应识别: %v", m)
	}
}

func TestParseProxiesAcceptsMix(t *testing.T) {
	raw := []byte("socks5://5.6.7.8:1080\n107.174.30.94:1080\n")
	ps, err := parseProxies(raw)
	if err != nil || len(ps) != 2 {
		t.Fatalf("混合写法应两条都收: err=%v n=%d", err, len(ps))
	}
}

func TestParseProxiesRejectsGarbage(t *testing.T) {
	if _, err := parseProxies([]byte("<html>404</html>")); err == nil {
		t.Fatal("无节点内容必须报错，不能静默返回空列表")
	}
}

func nodeOf(server string, port int, typ, secret, sni, net string) map[string]interface{} {
	return map[string]interface{}{
		"server": server, "port": port, "type": typ,
		"password": secret, "sni": sni, "network": net,
	}
}

func TestFingerprintKeepsDifferentSecret(t *testing.T) {
	a := nodeOf("h1.example.com", 443, "vless", "uuid-a", "sni.example.com", "ws")
	b := nodeOf("h1.example.com", 443, "vless", "uuid-b", "sni.example.com", "ws")
	if nodeFingerprint(a) == nodeFingerprint(b) {
		t.Fatal("同机不同凭据必须判为不同节点，当前指纹把它们合并了")
	}
	c := nodeOf("h1.example.com", 443, "vless", "uuid-a", "sni.example.com", "ws")
	if nodeFingerprint(a) != nodeFingerprint(c) {
		t.Fatal("完全相同的节点指纹应一致")
	}
	d := nodeOf("h1.example.com", 443, "vless", "uuid-a", "other.example.com", "ws")
	if nodeFingerprint(a) == nodeFingerprint(d) {
		t.Fatal("SNI 不同应视为不同节点")
	}
	e := nodeOf("h1.example.com", 443, "vless", "uuid-a", "sni.example.com", "grpc")
	if nodeFingerprint(a) == nodeFingerprint(e) {
		t.Fatal("传输方式不同应视为不同节点")
	}
}
