//go:build windows

package main

import "syscall"

// detachAttr Windows 没有 setsid，用新建进程组达到同样的隔离效果。
// 这份实现只为让工程能在本机编译、跑单元测试，实际交付目标始终是 linux/arm64。
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
