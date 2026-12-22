package main

// 导出：一次运行产三份文件，同一个名次口径。
// csv 给表格看，json 给程序读，txt 给人直接看或贴出去。

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// exportRow 导出表一行。
type exportRow struct {
	No    int      `json:"no"`
	Name  string   `json:"name"`
	Reach int      `json:"reach"`
	Cover int     `json:"cover"`
	KBs   int64    `json:"kbs"`
	Bps   int64    `json:"bps"`
	URI   string   `json:"uri"`
	Sites []bool   `json:"sites"`
}

func toRows(items []rankItem) []exportRow {
	out := make([]exportRow, 0, len(items))
	for i, it := range items {
		sites := make([]bool, siteN)
		for j := 0; j < siteN; j++ {
			sites[j] = it.Sites[j]
		}
		out = append(out, exportRow{
			No: i + 1, Name: it.Name,
			Reach: it.Stat.Reach, Cover: it.Stat.Cover,
			KBs: it.Stat.Mean / 1024, Bps: it.Stat.Mean, URI: it.URI,
			Sites: sites,
		})
	}
	return out
}

// exportRank 落三份文件，返回写出的路径。
func exportRank(dir, stamp, fstamp string, pass, fail []rankItem) ([]string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	pr, fr := toRows(pass), toRows(fail)

	var cb bytes.Buffer
	w := csv.NewWriter(&cb)
	_ = w.Write([]string{"序号", "节点", "可达站数", "吞吐站数", "平均吞吐KB/s"})
	for _, r := range pr {
		_ = w.Write([]string{strconv.Itoa(r.No), r.Name, strconv.Itoa(r.Reach), strconv.Itoa(r.Cover), strconv.FormatInt(r.KBs, 10)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	csvText := append([]byte("# 测速排名  生成时间: "+stamp+"  合格 "+strconv.Itoa(len(pr))+" 条 / 不合格 "+strconv.Itoa(len(fr))+" 条\n"), cb.Bytes()...)

	var tb bytes.Buffer
	fmt.Fprintf(&tb, "测速排名  生成时间: %s\n合格 %d 条 / 不合格 %d 条\n\n", stamp, len(pr), len(fr))
	for _, r := range pr {
		fmt.Fprintf(&tb, "%d. %s  可达%d站  吞吐%d站  %d KB/s\n", r.No, r.Name, r.Reach, r.Cover, r.KBs)
	}
	if len(fr) > 0 {
		tb.WriteString("\n不合格（三站均未连通）\n")
		for i, r := range fr {
			fmt.Fprintf(&tb, "%d. %s  可达%d站  吞吐%d站\n", i+1, r.Name, r.Reach, r.Cover)
		}
	}

	jb, err := json.MarshalIndent(map[string]interface{}{
		"stamp": stamp, "pass": pr, "fail": fr,
		"pass_count": len(pr), "fail_count": len(fr),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	jb = append(jb, '\n')

	files := []struct {
		name string
		data []byte
	}{
		{"rank-" + fstamp + ".csv", csvText},
		{"rank-" + fstamp + ".json", jb},
		{"rank-latest.txt", tb.Bytes()},
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, f.data, 0644); err != nil {
			return paths, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}
