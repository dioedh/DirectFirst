package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 越界读取必须返回 0，畸形包不能把进程带崩。
func TestChunkReadersBounds(t *testing.T) {
	b := []byte{1, 2, 3}
	if u16at(b, 5) != 0 || u16at(b, -1) != 0 {
		t.Fatalf("u16at 越界未归零")
	}
	if u32at(b, 1) != 0 || u32at(b, -1) != 0 {
		t.Fatalf("u32at 越界未归零")
	}
	if u16at([]byte{0x34, 0x12}, 0) != 0x1234 {
		t.Fatalf("u16at 小端解码错误")
	}
}

// 空/畸形输入必须安静地返回空，不 panic。
func TestLabelParsersTolerateGarbage(t *testing.T) {
	if s, id := manifestLabel(nil); s != "" || id != 0 {
		t.Fatalf("空 AXML 应当返回空")
	}
	if s, id := manifestLabel([]byte{0x03, 0x00, 0x08, 0x00, 0xff, 0xff, 0xff, 0xff}); s != "" || id != 0 {
		t.Fatalf("截断 AXML 应当返回空")
	}
	if arscLookup(nil, 0x7f010001) != "" {
		t.Fatalf("空 arsc 应当返回空")
	}
	if arscLookup([]byte{2, 0, 8, 0}, 0x7f010001) != "" {
		t.Fatalf("截断 arsc 应当返回空")
	}
}

// 真机 APK 验证：设 APK_TEST_DIR 指向放着 base.apk 的目录才会跑。
// 这条只在开发机上手工执行，不进装机包。
func TestApkLabelRealApks(t *testing.T) {
	dir := strings.TrimSpace(os.Getenv("APK_TEST_DIR"))
	if dir == "" {
		t.Skip("未设置 APK_TEST_DIR，跳过真机样本")
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录失败：%v", err)
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".apk") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		label := apkLabel(p)
		t.Logf("%s -> %q", e.Name(), label)
		if strings.TrimSpace(label) == "" {
			t.Errorf("%s 没解析出显示名", e.Name())
		}
	}
}
