package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// pageHandler 是壳 APK 与浏览器的唯一页面入口。
//
// 页面刻意放在磁盘（dataDir/page.html）而不是编译进二进制：
// 调样式、改字段、加卡片都不用重编 aeui，push 一个新文件、刷新即可生效。
// 磁盘上没有（或明显被截断）时才退回内置的最小页，保证壳打开不是白屏。
func pageHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	b, err := os.ReadFile(filepath.Join(dataDir, "page.html"))
	if err == nil && len(b) > 512 {
		_, _ = w.Write(b)
		return
	}
	_, _ = io.WriteString(w, fallbackPage)
}

// fallbackPage 只在 page.html 缺失时出现，作用是让人一眼知道"服务活着、页面丢了"。
const fallbackPage = `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>智能节点</title></head>
<body style="margin:0;background:#111214;color:#e6e6e6;font:14px/1.6 -apple-system,Roboto,sans-serif;padding:24px">
<div style="font-size:16px;font-weight:600;margin-bottom:8px">服务已就绪</div>
<div style="color:#8b8d93">页面文件 dataDir/page.html 缺失，当前是内置兜底页。</div>
<div style="color:#8b8d93;margin-top:8px">接口：http://127.0.0.1:8080/api/state</div>
</body></html>`
