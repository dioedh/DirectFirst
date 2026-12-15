package main

// 应用显示名：从 APK 里读出 application 的 android:label。
//
// 为什么不用现成命令：
//   - pm list packages 没有任何取显示名的选项，Android 14 上 --show-label 仍然报
//     Unknown option；
//   - dumpsys package 只给 labelRes 这个资源 id，不给可读文本；
//   - rom 里没有 aapt / aapt2，busybox 里也没有。
// 所以只能自己读 APK：AndroidManifest.xml 是二进制 XML（AXML），application 的
// android:label 要么是直接写进属性的字符串，要么是 @string 引用；后一种要拿着资源
// id 去 resources.arsc 里把字符串取出来。

import (
	"archive/zip"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"
)

const (
	chunkStringPool = 0x0001
	chunkTable      = 0x0002
	chunkXML        = 0x0003
	chunkXMLResMap  = 0x0180
	chunkXMLStartEl = 0x0102
	chunkTablePkg   = 0x0200
	chunkTableType  = 0x0201

	typeString    = 0x03
	typeReference = 0x01

	resLabel = 0x01010001 // android:label 的框架资源 id

	maxEntryBytes = 64 << 20 // 单个 zip 成员读取上限，防止异常包把内存吃满
)

// 越界一律返回 0：畸形包不能把进程带崩，解析失败就按「没有名字」处理。
func u16at(b []byte, i int) uint16 {
	if i < 0 || i+2 > len(b) {
		return 0
	}
	return binary.LittleEndian.Uint16(b[i : i+2])
}

func u32at(b []byte, i int) uint32 {
	if i < 0 || i+4 > len(b) {
		return 0
	}
	return binary.LittleEndian.Uint32(b[i : i+4])
}

// strPool 是 AXML 与 arsc 共用的字符串池，UTF-8 / UTF-16 两种编码都要认。
type strPool struct {
	b       []byte
	count   int
	utf8    bool
	offBase int
	strBase int
}

func newStrPool(b []byte, base int) *strPool {
	if base < 0 || base+28 > len(b) || u16at(b, base) != chunkStringPool {
		return nil
	}
	hsize := int(u16at(b, base+2))
	count := int(u32at(b, base+8))
	if count < 0 || count > 1<<20 {
		return nil
	}
	strStart := int(u32at(b, base+20))
	p := &strPool{
		b:       b,
		count:   count,
		utf8:    u32at(b, base+16)&0x100 != 0,
		offBase: base + hsize,
		strBase: base + strStart,
	}
	if p.offBase < 0 || p.offBase > len(b) || p.strBase < 0 || p.strBase > len(b) {
		return nil
	}
	return p
}

func (p *strPool) get(i int) string {
	if p == nil || i < 0 || i >= p.count {
		return ""
	}
	off := int(u32at(p.b, p.offBase+i*4))
	pos := p.strBase + off
	if pos < 0 || pos >= len(p.b) {
		return ""
	}
	if p.utf8 {
		// UTF-8 池里前缀是两个长度：先 UTF-16 长度，再 UTF-8 字节数，都要读掉
		n := int(p.b[pos])
		pos++
		if n&0x80 != 0 {
			if pos >= len(p.b) {
				return ""
			}
			pos++
		}
		if pos >= len(p.b) {
			return ""
		}
		u := int(p.b[pos])
		pos++
		if u&0x80 != 0 {
			if pos >= len(p.b) {
				return ""
			}
			u = (u&0x7f)<<8 | int(p.b[pos])
			pos++
		}
		if u <= 0 || pos+u > len(p.b) {
			return ""
		}
		return strings.ToValidUTF8(string(p.b[pos:pos+u]), "")
	}
	n := int(u16at(p.b, pos))
	pos += 2
	if n&0x8000 != 0 {
		n = (n&0x7fff)<<16 | int(u16at(p.b, pos))
		pos += 2
	}
	if n <= 0 || pos+n*2 > len(p.b) {
		return ""
	}
	u := make([]uint16, n)
	for k := 0; k < n; k++ {
		u[k] = u16at(p.b, pos+k*2)
	}
	return strings.ToValidUTF8(string(utf16.Decode(u)), "")
}

// manifestLabel 在 AXML 里找 application 的 label；没有就退回第一个带 label 的
// activity（少数应用只在启动页写名字）。返回直接字符串，或引用型资源的 id。
func manifestLabel(xml []byte) (string, uint32) {
	if len(xml) < 8 || u16at(xml, 0) != chunkXML {
		return "", 0
	}
	var pool *strPool
	var resIDs []uint32
	var actLabel string
	pos := 8
	for pos+8 <= len(xml) {
		ct := u16at(xml, pos)
		hsize := int(u16at(xml, pos+2))
		csize := int(u32at(xml, pos+4))
		if csize < 8 || pos+csize > len(xml) {
			break
		}
		switch ct {
		case chunkStringPool:
			pool = newStrPool(xml, pos)
		case chunkXMLResMap:
			n := (csize - 8) / 4
			if n > 0 && n <= 4096 {
				resIDs = make([]uint32, n)
				for i := 0; i < n; i++ {
					resIDs[i] = u32at(xml, pos+8+i*4)
				}
			}
		case chunkXMLStartEl:
			if pool != nil {
				el := pool.get(int(u32at(xml, pos+20)))
				if el == "application" {
					if s, id := elementLabel(xml, pos, pool, resIDs); s != "" || id != 0 {
						return s, id
					}
				}
				if el == "activity" && actLabel == "" {
					if s, _ := elementLabel(xml, pos, pool, resIDs); s != "" {
						actLabel = s
					}
				}
			}
		}
		if hsize != 0 && hsize > csize {
			break
		}
		pos += csize
	}
	return actLabel, 0
}

// elementLabel 取一个元素上的 android:label 属性。优先按框架资源 id 认，
// 认不到再按命名空间 + 属性名兜底。
func elementLabel(xml []byte, elPos int, pool *strPool, resIDs []uint32) (string, uint32) {
	astart := int(u16at(xml, elPos+24))
	asize := int(u16at(xml, elPos+26))
	acount := int(u16at(xml, elPos+28))
	if asize < 20 || acount <= 0 || acount > 512 {
		return "", 0
	}
	base := elPos + 16 + astart
	for i := 0; i < acount; i++ {
		off := base + i*asize
		if off+20 > len(xml) {
			break
		}
		nameIdx := int(u32at(xml, off+4))
		raw := u32at(xml, off+8)
		dtype := xml[off+15]
		data := u32at(xml, off+16)
		isLabel := false
		if nameIdx >= 0 && nameIdx < len(resIDs) && resIDs[nameIdx] == resLabel {
			isLabel = true
		} else if pool.get(nameIdx) == "label" &&
			pool.get(int(u32at(xml, off))) == "http://schemas.android.com/apk/res/android" {
			isLabel = true
		}
		if !isLabel {
			continue
		}
		if raw != 0xffffffff {
			if s := pool.get(int(raw)); s != "" {
				return s, 0
			}
		}
		switch dtype {
		case typeString:
			if s := pool.get(int(data)); s != "" {
				return s, 0
			}
		case typeReference:
			if data != 0 {
				return "", data
			}
		}
	}
	return "", 0
}

// arscLookup 按资源 id（0xPPTTEEEE）在 resources.arsc 里取字符串。
// 优先没有 locale 的默认配置，其次中文，最后任意一个能解出来的。
func arscLookup(arsc []byte, resID uint32) string {
	if resID == 0 || len(arsc) < 12 || u16at(arsc, 0) != chunkTable {
		return ""
	}
	pkgID := uint8(resID >> 24)
	typeID := uint8(resID >> 16)
	entryID := int(uint16(resID))
	var global *strPool
	var def, zh, any string
	for pos := int(u16at(arsc, 2)); pos+8 <= len(arsc); {
		ct := u16at(arsc, pos)
		hsize := int(u16at(arsc, pos+2))
		csize := int(u32at(arsc, pos+4))
		if csize < 8 || pos+csize > len(arsc) {
			break
		}
		switch ct {
		case chunkStringPool:
			if global == nil {
				global = newStrPool(arsc, pos)
			}
		case chunkTablePkg:
			if global != nil && uint8(u32at(arsc, pos+8)) == pkgID {
				d, z, a := pkgLookup(arsc, pos, csize, hsize, typeID, entryID, global)
				if def == "" {
					def = d
				}
				if zh == "" {
					zh = z
				}
				if any == "" {
					any = a
				}
			}
		}
		if hsize != 0 && hsize > csize {
			break
		}
		pos += csize
	}
	if def != "" {
		return def
	}
	if zh != "" {
		return zh
	}
	return any
}

func pkgLookup(arsc []byte, pkgPos, pkgSize, pkgH int, typeID uint8, entryID int, global *strPool) (def, zh, any string) {
	for p := pkgPos + pkgH; p+8 <= pkgPos+pkgSize; {
		ct := u16at(arsc, p)
		hsize := int(u16at(arsc, p+2))
		csize := int(u32at(arsc, p+4))
		if csize < 8 || p+csize > pkgPos+pkgSize {
			break
		}
		if ct == chunkTableType && p < len(arsc) && int(arsc[p+8]) == int(typeID) {
			v, isDef, isZh := typeEntry(arsc, p, hsize, csize, entryID, global)
			if v != "" {
				if isDef && def == "" {
					def = v
				}
				if isZh && zh == "" {
					zh = v
				}
				if any == "" {
					any = v
				}
			}
		}
		if hsize != 0 && hsize > csize {
			break
		}
		p += csize
	}
	return
}

// typeEntry 在 RES_TABLE_TYPE 里定位一个条目：三种偏移表（普通 32 位、16 位、稀疏）
// 都要处理，条目本身还可能是 bag（复杂资源），那种直接放弃。
func typeEntry(arsc []byte, tPos, tH, tSize, eid int, global *strPool) (string, bool, bool) {
	if eid < 0 || tPos+20 > len(arsc) {
		return "", false, false
	}
	flags := arsc[tPos+9]
	count := int(u32at(arsc, tPos+12))
	start := int(u32at(arsc, tPos+16))
	if count <= 0 || eid >= count {
		return "", false, false
	}
	offArr := tPos + tH
	eoff := -1
	switch {
	case flags&0x02 != 0: // 偏移表是 16 位，单位 4 字节
		if offArr+eid*2+2 > len(arsc) {
			return "", false, false
		}
		eoff = int(u16at(arsc, offArr+eid*2)) * 4
	case flags&0x01 != 0: // 稀疏表：每项 (idx, offset)
		for k := 0; k < count; k++ {
			o := offArr + k*4
			if o+4 > len(arsc) {
				break
			}
			if int(u16at(arsc, o)) == eid {
				eoff = int(u16at(arsc, o+2)) * 4
				break
			}
		}
		if eoff == 0 {
			eoff = -1
		}
	default:
		if offArr+eid*4+4 > len(arsc) {
			return "", false, false
		}
		raw := u32at(arsc, offArr+eid*4)
		if raw == 0xffffffff {
			return "", false, false
		}
		eoff = int(raw)
	}
	if eoff < 0 {
		return "", false, false
	}
	ep := tPos + start + eoff
	if ep+8 > len(arsc) || ep >= tPos+tSize {
		return "", false, false
	}
	if u16at(arsc, ep+2)&0x01 != 0 { // bag：没有可直接读的字符串
		return "", false, false
	}
	vp := ep + int(u16at(arsc, ep))
	if vp+8 > len(arsc) {
		return "", false, false
	}
	if arsc[vp+3] != typeString {
		return "", false, false
	}
	s := global.get(int(u32at(arsc, vp+4)))
	if s == "" {
		return "", false, false
	}
	isDef, isZh := false, false
	if u32at(arsc, tPos+20) >= 12 && tPos+32 <= len(arsc) {
		l0, l1 := arsc[tPos+28], arsc[tPos+29]
		isDef = l0 == 0 && l1 == 0
		isZh = l0 == 'z' && l1 == 'h'
	}
	return s, isDef, isZh
}

func readZipEntry(f *zip.File) []byte {
	rc, err := f.Open()
	if err != nil {
		return nil
	}
	defer rc.Close()
	buf, err := io.ReadAll(io.LimitReader(rc, maxEntryBytes))
	if err != nil {
		return nil
	}
	return buf
}

// cleanLabel 去掉控制字符、压掉多余空白。显示名会进 HTML，长度也收一下。
func cleanLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	s = strings.TrimSpace(b.String())
	rs := []rune(s)
	if len(rs) > 40 {
		s = string(rs[:40])
	}
	return s
}

var labelCache sync.Map // apk 路径 -> 显示名（空串表示解析过但没取到）

func apkLabel(path string) string {
	if v, ok := labelCache.Load(path); ok {
		return v.(string)
	}
	l := apkLabelUncached(path)
	labelCache.Store(path, l)
	return l
}

func apkLabelUncached(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		return ""
	}
	var man, arsc []byte
	for _, e := range zr.File {
		switch e.Name {
		case "AndroidManifest.xml":
			man = readZipEntry(e)
		case "resources.arsc":
			arsc = readZipEntry(e)
		}
		if man != nil && arsc != nil {
			break
		}
	}
	if man == nil {
		return ""
	}
	if s, rid := manifestLabel(man); s != "" {
		return cleanLabel(s)
	} else if rid != 0 && arsc != nil {
		if v := arscLookup(arsc, rid); v != "" {
			return cleanLabel(v)
		}
	}
	return ""
}

// appInfo 是面板列表的一行。TUN 认包名，显示靠 label；label 取不到就退回包名，
// 宁可显示英文也不留空白。
type appInfo struct {
	Pkg   string `json:"pkg"`
	Label string `json:"label"`
}

// installedApps 一次拿全：pm 的 -f 会把 apk 路径一起给出来，
// 格式是 package:<apk 路径>=<包名>，路径里可能带 ==，所以从最后一个 = 切。
func installedApps() []appInfo {
	out, err := exec.Command("sh", "-c", "pm list packages -3 -f").Output()
	if err != nil {
		logf("apps: pm list packages 失败：%v", err)
		return nil
	}
	list := make([]appInfo, 0, 96)
	for _, ln := range strings.Split(string(out), "\n") {
		ln = strings.TrimSpace(ln)
		if !strings.HasPrefix(ln, "package:") {
			continue
		}
		body := strings.TrimPrefix(ln, "package:")
		apk, pkg := "", body
		if i := strings.LastIndex(body, "="); i > 0 {
			apk, pkg = body[:i], body[i+1:]
		}
		if !pkgNameValid(pkg) {
			continue
		}
		l := pkg
		if apk != "" {
			if s := apkLabel(apk); s != "" {
				l = s
			}
		}
		list = append(list, appInfo{Pkg: pkg, Label: l})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Label != list[j].Label {
			return list[i].Label < list[j].Label
		}
		return list[i].Pkg < list[j].Pkg
	})
	return list
}

// warmAppLabels 在后台把名字先解析一遍，面板第一次打开就不用等。
func warmAppLabels() {
	installedApps()
}
