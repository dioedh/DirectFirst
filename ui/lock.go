package main

// 手动选择锁。
//
// 2026-12-06 实测：页面把 TG 切到带宽更好的 n0040，接口返回 ok，
// 不到 1 秒就被切换器按延迟判优拉回 n0142——用户的手动选择形同虚设。
// 根因是 pick 只发一次组切换，没有任何"这是我选的，别动"的信号。
//
// 现在每次手动选择写一把 10 分钟的锁：锁内切换器不动这一组，
// 唯一例外是节点被实测彻底不通（那时不动等于断网，必须换）。
// 锁落盘，aeui 被系统杀掉重启后仍然有效，不会刚选完就被重启冲掉。

import (
	"sync"
	"time"
)

const lockHold = 10 * time.Minute

type lockItem struct {
	N     string `json:"n"`
	Until int64  `json:"u"`
}

var (
	lockMu  sync.RWMutex
	lockMap = map[string]*lockItem{}
)

func lockSet(group, node string) {
	if group == "" || node == "" {
		return
	}
	lockMu.Lock()
	lockMap[group] = &lockItem{N: node, Until: time.Now().Add(lockHold).Unix()}
	doc := make(map[string]*lockItem, len(lockMap))
	for k, v := range lockMap {
		cp := *v
		doc[k] = &cp
	}
	lockMu.Unlock()
	writeJSONFile(pth("lock.json"), doc)
}

// lockActive 返回该组当前是否被手动锁定，以及锁定的节点。
func lockActive(group string) (string, bool) {
	now := time.Now().Unix()
	lockMu.RLock()
	li := lockMap[group]
	var n string
	ok := false
	if li != nil && li.Until > now {
		n, ok = li.N, true
	}
	lockMu.RUnlock()
	return n, ok
}

func lockClear(group string) {
	lockMu.Lock()
	delete(lockMap, group)
	lockMu.Unlock()
}

// lockTick 清掉过期锁，避免文件无限增长。
func lockTick() {
	now := time.Now().Unix()
	lockMu.Lock()
	changed := false
	for k, v := range lockMap {
		if v.Until <= now {
			delete(lockMap, k)
			changed = true
		}
	}
	lockMu.Unlock()
	if changed {
		lockMu.RLock()
		doc := make(map[string]*lockItem, len(lockMap))
		for k, v := range lockMap {
			cp := *v
			doc[k] = &cp
		}
		lockMu.RUnlock()
		writeJSONFile(pth("lock.json"), doc)
	}
}

func lockLoad() {
	var doc map[string]*lockItem
	if readJSONFile(pth("lock.json"), &doc) != nil || doc == nil {
		return
	}
	lockMu.Lock()
	lockMap = doc
	lockMu.Unlock()
}
