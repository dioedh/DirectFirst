//go:build linux

package main

import "syscall"

// detachAttr 让拉起的子进程脱离当前会话。
// guard / outer / mihomo 必须是独立会话进程，否则 aeui 一退出或一重启，
// 它们会被一起带走，网络直接断掉。
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
