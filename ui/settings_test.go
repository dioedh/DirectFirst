package main

// 设置层契约：
//  1. 没有任何配置文件时，默认"采样开 + 仅 Wi-Fi"，并立刻把这份默认写盘；
//  2. 文件存在时原样解码，三个字段全在就是标准形态，不替任何旧文件补字段；
//  3. 用户显式关掉后（wifi_only=false 落盘），重新加载必须保持 false。

import (
	"os"
	"path/filepath"
	"testing"
)

// withSettings 把设置文件指向临时路径，并清空设置层的内存状态。
func withSettings(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	old := settingsPath
	settingsPath = func() string { return filepath.Join(dir, "settings.json") }
	t.Cleanup(func() {
		settingsPath = old
		setMu.Lock()
		setLoaded = false
		setD = settingsDoc{Bw: true, WifiOnly: true}
		setMu.Unlock()
	})
	setMu.Lock()
	setLoaded = false
	setD = settingsDoc{Bw: true, WifiOnly: true}
	setMu.Unlock()
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("写临时 settings.json 失败: %v", err)
		}
	}
}

func TestSettingsDefaultWifiOnly(t *testing.T) {
	withSettings(t, "")
	settingsLoad()
	if !bwWifiOnly() {
		t.Fatal("没有配置文件时应默认仅 Wi-Fi 采样")
	}
	if !bwEnabled() {
		t.Fatal("没有配置文件时应默认开启采样")
	}
	if fastMode() {
		t.Fatal("没有配置文件时追快模式应默认关闭")
	}
	if _, err := os.Stat(settingsPath()); err != nil {
		t.Fatal("首次加载应把默认值写盘")
	}
}

func TestSettingsKeepExplicitOff(t *testing.T) {
	withSettings(t, `{"fast":true,"bw":true,"wifi_only":false}`)
	settingsLoad()
	if bwWifiOnly() {
		t.Fatal("文件里 wifi_only=false 必须原样生效")
	}
	if !fastMode() {
		t.Fatal("追快模式 fast=true 应保留")
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	withSettings(t, "")
	settingsLoad()
	setBwWifiOnly(false)
	setMu.Lock()
	setLoaded = false
	setMu.Unlock()
	settingsLoad()
	if bwWifiOnly() {
		t.Fatal("落盘后重新加载，wifi_only=false 应保持")
	}
}
