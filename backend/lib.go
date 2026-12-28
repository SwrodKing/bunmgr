package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// B 层：库扩展（无 fpk、无进程、无 socket）
//
// 落盘：$TRIM_PKGVAR/lib/<id>/
//   package.json   npm 包清单（若来自 npm tarball，原样保留）
//   meta.json      本管理器的安装元数据（来源 / sha256 / 时间 / 入口）
//
// 生效方式：包的 bun 入口 shim 把 $TRIM_PKGVAR/lib 塞进 NODE_PATH，
// 于是任意脚本里 `import "libid"` 都能解析到 lib/<libid>/ ——
// 等价于 Python 的 site-packages，但零进程零 socket。
//
// 为什么不做成 fpk：装一个纯函数库要发一个应用、建一个进程、占一个 socket、
// 在应用中心多一条待升级条目，成本与收益完全不成比例。
// ---------------------------------------------------------------------------

// libIDRe 限定库 id 的字符集。释放宽会直接变成路径穿越（`../runtime`）。
var libIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// LibMeta 是 meta.json。
type LibMeta struct {
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	Entry       string   `json:"entry"`
	Description string   `json:"description"`
	Source      string   `json:"source"`   // 下载地址（原样记录，便于审计与重装）
	SHA256      string   `json:"sha256"`   // tarball 摘要（若下载时给了期望值）
	Exports     []string `json:"exports"`  // package.json 里声明的主入口导出名（仅展示）
	BunRange    string   `json:"bunRange"` // 需要的最低 bun 版本（可选，仅展示）
	InstalledAt string   `json:"installedAt"`
}

// LibEntry 是面板里的一条库。
type LibEntry struct {
	LibMeta
	Dir      string `json:"dir"`
	Size     int64  `json:"size"`
	HasPkg   bool   `json:"hasPkgJson"`
	Broken   bool   `json:"broken"`
	Note     string `json:"note"`
	Resolved bool   `json:"resolved"` // entry 文件真的存在
}

// pkgJSON 只取本管理器要用的字段。
type pkgJSON struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Main        string          `json:"main"`
	Module      string          `json:"module"`
	Description string          `json:"description"`
	Exports     json.RawMessage `json:"exports"`
}

// scanLibs 列出 lib/ 下所有带 package.json 或 meta.json 的目录。
//
// 与 A 层同一套原则：目录即真相，不维护中心态索引。目录在就在，删了就没，
// meta.json 丢了还能靠 package.json 反推——所以两种文件认一种就算装上。
func (a *App) scanLibs() []LibEntry {
	ents, err := os.ReadDir(a.paths.Lib)
	if err != nil {
		return []LibEntry{}
	}
	out := []LibEntry{}
	for _, ent := range ents {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		id := ent.Name()
		dir := filepath.Join(a.paths.Lib, id)
		e := LibEntry{Dir: dir}

		var meta LibMeta
		if b, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
			_ = json.Unmarshal(b, &meta)
		}
		var pkg pkgJSON
		if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
			if json.Unmarshal(b, &pkg) == nil {
				e.HasPkg = true
			}
		}

		// meta 优先，缺失字段从 package.json 补
		e.LibMeta = meta
		e.ID = id
		if e.Version == "" {
			e.Version = pkg.Version
		}
		if e.Description == "" {
			e.Description = pkg.Description
		}
		if e.Entry == "" {
			switch {
			case pkg.Module != "":
				e.Entry = pkg.Module
			case pkg.Main != "":
				e.Entry = pkg.Main
			}
		}
		if e.Source == "" && pkg.Name != "" {
			e.Source = "npm:" + pkg.Name
		}
		if e.Entry != "" {
			e.Resolved = fileOK(filepath.Join(dir, e.Entry))
		}
		if !e.HasPkg && meta.ID == "" {
			e.Broken = true
			e.Note = "目录既没有 package.json 也没有 meta.json，不是有效的库"
		} else if pkg.Name != "" && pkg.Name != id {
			// NODE_PATH 按目录名解析，目录名与包名不一致时 import 会找不到。
			// 这不是"警告"，是直接不能用的缺陷，必须显式标出来。
			e.Note = "包名（" + pkg.Name + "）与目录名（" + id + "）不一致，import 会解析失败"
			e.Broken = true
		} else if e.Entry != "" && !e.Resolved {
			e.Note = "入口文件不存在：" + e.Entry
			e.Broken = true
		}
		e.Size = dirSize(dir)
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Broken != out[j].Broken {
			return !out[i].Broken
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
		return nil
	})
	return n
}

// installLibFromTgz 把 npm 风格 tarball 解到 lib/<id>/。
//
// 只认 npm pack 的 `package/` 前缀布局：剥离后落盘，这样目录结构与
// node_modules 里看到的一致，`main`/`exports` 里的相对路径不会错位。
func installLibFromTgz(tgz, dst string) (LibMeta, error) {
	var meta LibMeta
	f, err := os.Open(tgz)
	if err != nil {
		return meta, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return meta, fmt.Errorf("解 gzip 失败：%v", err)
	}
	defer gz.Close()

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return meta, err
	}
	tr := tar.NewReader(gz)
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return meta, fmt.Errorf("读 tar 失败：%v", err)
		}
		name := filepath.Clean(h.Name)
		// 路径穿越防护：tarball 里的名字完全由打包方控制，不校验就能写到 lib/ 之外。
		if name == "." || strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			continue
		}
		rel := name
		if rel == "package" {
			continue
		}
		rel = strings.TrimPrefix(rel, "package/")
		if rel == "" || strings.HasPrefix(rel, "..") {
			continue
		}
		target := filepath.Join(dst, rel)
		if !strings.HasPrefix(target, dst+string(os.PathSeparator)) && target != dst {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return meta, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return meta, err
			}
			if err := writeFileFrom(target, tr, h.FileInfo().Mode().Perm()); err != nil {
				return meta, err
			}
			files++
		}
	}
	if files == 0 {
		return meta, fmt.Errorf("tarball 里没有任何文件（不是 npm pack 布局？）")
	}

	// 从落盘的 package.json 反推元数据
	if b, err := os.ReadFile(filepath.Join(dst, "package.json")); err == nil {
		var pkg pkgJSON
		if json.Unmarshal(b, &pkg) == nil {
			meta.Version = pkg.Version
			meta.Description = pkg.Description
			switch {
			case pkg.Module != "":
				meta.Entry = pkg.Module
			case pkg.Main != "":
				meta.Entry = pkg.Main
			}
		}
	}
	return meta, nil
}

func writeFileFrom(dst string, r io.Reader, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		_ = os.Remove(dst)
		return err
	}
	return f.Close()
}

func nowStamp() string { return time.Now().Format(time.RFC3339) }
