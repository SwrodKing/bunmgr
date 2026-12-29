package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// /api/extensions —— A 层扩展清单 + 扩展目录
//
//   GET  /api/extensions                  已装清单 + 目录（目录受 5 分钟 TTL 约束）
//   POST /api/extensions?action=refresh   强制刷新目录（面板「刷新目录」按钮）
//
// 只读磁盘 + 只读远端索引，永不写别人的目录。删 fpk 即注销。
// ---------------------------------------------------------------------------

func (a *App) hExtensions(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if r.URL.Query().Get("action") != "refresh" {
			apiErr(w, 400, "只支持 ?action=refresh")
			return
		}
		a.hCatalogRefresh(w, r)
		return
	}
	snap := a.scanExtensions()
	apiOK(w, snap)
}

// ---------------------------------------------------------------------------
// /api/lib —— B 层库扩展的增删查
//
//   GET    /api/lib              列出
//   POST   /api/lib  {name,version,source,sha256}   从 npm registry 装
//   POST   /api/lib?action=remove {id}              删
//
// 安装走 registry：source 留空时按 {name}@{version} 从 npm 取 tarball。
// 也接受直接给 tarball URL —— 内网镜像/自建包用这条。
// ---------------------------------------------------------------------------

func (a *App) hLib(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		apiOK(w, map[string]any{
			"libs":     a.scanLibs(),
			"libDir":   a.paths.Lib,
			"nodePath": a.paths.Lib + ":" + filepath.Join(a.paths.AppDest, "lib"),
		})
		return
	case http.MethodPost:
	default:
		apiErr(w, 405, "只支持 GET / POST")
		return
	}

	if r.URL.Query().Get("action") == "remove" {
		var req struct {
			ID string `json:"id"`
		}
		if err := readJSON(r, &req); err != nil {
			apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
			return
		}
		if err := a.removeLib(req.ID); err != nil {
			apiErr(w, 400, err.Error())
			return
		}
		apiOK(w, map[string]any{"removed": req.ID})
		return
	}

	var req struct {
		Name    string `json:"name"`    // npm 包名，也用作目录名（须符合 libIDRe）
		Version string `json:"version"` // 空 = latest
		URL     string `json:"url"`     // 直接给 tarball 地址时用它，name 由 tarball 内 package.json 决定
		SHA256  string `json:"sha256"`  // 可选，给定时强校验
	}
	if err := readJSON(r, &req); err != nil {
		apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
		return
	}
	if b := a.jobs.Busy("lib"); b != nil {
		apiErr(w, 409, "已有库安装任务在跑，等它结束")
		return
	}
	name := strings.TrimSpace(req.Name)
	if req.URL == "" {
		if name == "" {
			apiErr(w, 400, "缺少 name（npm 包名）或 url（tarball 地址）")
			return
		}
		// 目录名必须能当 import 路径用：限定字符集，顺带堵住路径穿越。
		id := libDirName(name)
		if !libIDRe.MatchString(id) {
			apiErr(w, 400, fmt.Sprintf("包名 %q 规范化后是 %q，不符合库 id 规则（小写字母数字开头，只含 . _ -，≤64 字符）", name, id))
			return
		}
	} else if !strings.HasPrefix(strings.ToLower(req.URL), "http://") && !strings.HasPrefix(strings.ToLower(req.URL), "https://") {
		apiErr(w, 400, "url 必须以 http:// 或 https:// 开头")
		return
	}

	j := a.jobs.Start("lib", name, "准备")
	go func() {
		err := a.doInstallLib(j, name, strings.TrimSpace(req.Version), strings.TrimSpace(req.URL), strings.TrimSpace(req.SHA256))
		a.jobs.Finish(j, err)
	}()
	apiOK(w, map[string]any{"job": j.ID, "name": name})
}

// libDirName 把 npm 包名规范成目录名。
// 作用域包 @scope/name → scope__name（目录层级不能带 / ，否则 lib/@scope/name 会被
// 当成两层目录，NODE_PATH 下 import "@scope/name" 永远解析不到）。
func libDirName(pkg string) string {
	pkg = strings.TrimSpace(pkg)
	if strings.HasPrefix(pkg, "@") {
		if i := strings.IndexByte(pkg, '/'); i > 0 {
			return pkg[1:i] + "__" + pkg[i+1:]
		}
	}
	return pkg
}

// doInstallLib 是库安装的完整一轮：取元数据 → 下载 → 校验 → 解包 → 写 meta。
func (a *App) doInstallLib(j *Job, name, version, tarballURL, wantSHA string) error {
	c := newHTTPClient(a.store.Config().Proxy)

	// 1. 解析下载地址与版本
	a.jobs.Stage(j, "解析包地址")
	if tarballURL == "" {
		if version == "" || version == "latest" {
			version = "latest"
		}
		u, v, err := npmTarballURL(c, name, version)
		if err != nil {
			return err
		}
		tarballURL, version = u, v
	} else if version == "" {
		version = "unknown"
	}
	a.jobs.Log(j, "包 %s@%s", name, version)

	// 2. 落临时文件（必须在同一文件系统内 rename：Var 下临时目录）
	tmpDir := filepath.Join(a.paths.Var, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	tgz := filepath.Join(tmpDir, "pkg.tgz")

	a.jobs.Stage(j, "下载")
	a.jobs.Log(j, "下载 %s", tarballURL)
	sha, size, err := downloadTo(c, tarballURL, tgz, sha256.New, func(done, total int64) {
		a.jobs.Progress(j, done, total)
	})
	if err != nil {
		return fmt.Errorf("下载失败：%v", err)
	}
	a.jobs.Log(j, "下载完成 %d 字节 sha256=%s", size, sha)
	if wantSHA != "" && !strings.EqualFold(wantSHA, sha) {
		return fmt.Errorf("sha256 不符：期望 %s 实际 %s", wantSHA, sha)
	}

	// 3. 解包到临时目录，读 package.json 定名，再原子搬到 lib/<id>
	a.jobs.Stage(j, "解包")
	stage := filepath.Join(tmpDir, "stage")
	meta, err := installLibFromTgz(tgz, stage)
	if err != nil {
		return err
	}

	pkgName := ""
	if b, err := os.ReadFile(filepath.Join(stage, "package.json")); err == nil {
		var pkg pkgJSON
		if json.Unmarshal(b, &pkg) == nil {
			pkgName = pkg.Name
		}
	}
	if pkgName == "" {
		pkgName = name
	}
	id := libDirName(pkgName)
	if !libIDRe.MatchString(id) {
		return fmt.Errorf("包名 %q 规范化后是 %q，不符合库 id 规则", pkgName, id)
	}

	dst := filepath.Join(a.paths.Lib, id)
	// 先删旧目录再 rename：升级就是「整目录替换」，不留上一版的残余文件
	if err := os.RemoveAll(dst); err != nil {
		return fmt.Errorf("清旧版本失败：%v", err)
	}
	if err := os.MkdirAll(a.paths.Lib, 0o777); err != nil {
		return err
	}
	if err := os.Rename(stage, dst); err != nil {
		return fmt.Errorf("落盘失败：%v", err)
	}

	// 4. 写 meta.json
	meta.ID = id
	meta.Source = tarballURL
	meta.SHA256 = sha
	meta.InstalledAt = nowStamp()
	if meta.Version == "" {
		meta.Version = version
	}
	if err := writeJSONAtomic(filepath.Join(dst, "meta.json"), meta); err != nil {
		return fmt.Errorf("写 meta.json 失败：%v", err)
	}

	a.jobs.Log(j, "已安装 %s@%s → %s（入口 %s）", id, meta.Version, dst, meta.Entry)
	a.store.logf("库扩展已安装：%s@%s（%s）", id, meta.Version, dst)
	return nil
}

// removeLib 删 lib/<id>。id 必须过字符集校验：这是唯一一处按用户输入删目录的地方，
// 放松一格就等于把 `../runtime` 交给请求方。
func (a *App) removeLib(id string) error {
	id = strings.TrimSpace(id)
	if !libIDRe.MatchString(id) {
		return fmt.Errorf("库 id %q 不合法", id)
	}
	dst := filepath.Join(a.paths.Lib, id)
	fi, err := os.Stat(dst)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("库 %s 不存在", id)
	}
	if err := os.RemoveAll(dst); err != nil {
		return fmt.Errorf("删除失败：%v", err)
	}
	a.store.logf("库扩展已删除：%s", id)
	return nil
}

// npmTarballURL 查 registry 拿某个版本的 tarball 地址。
//
// 用 npmmirror 而不是 registry.npmjs.org：本项目的用户群在国内，
// 而 registry 元数据只是几百 KB 的 JSON，镜像给的 dist.tarball 直指镜像自己的 CDN，
// 后续那个大文件也就跟着走国内线路了。
func npmTarballURL(c *http.Client, name, version string) (string, string, error) {
	if !strings.Contains(name, "/") {
		// 非作用域包：/pkg 即可，返回全量版本表
	} else if !strings.HasPrefix(name, "@") {
		return "", "", fmt.Errorf("包名 %q 不合法（作用域包必须以 @ 开头）", name)
	}
	metaURL := "https://registry.npmmirror.com/" + name
	b, err := getBytes(c, metaURL, 8<<20)
	if err != nil {
		return "", "", fmt.Errorf("取 registry 元数据失败（%s）：%v", metaURL, err)
	}
	var d struct {
		DistTags map[string]string `json:"dist-tags"`
		Versions map[string]struct {
			Version string `json:"version"`
			Dist    struct {
				Tarball   string `json:"tarball"`
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return "", "", fmt.Errorf("registry 元数据不是合法 JSON：%v", err)
	}
	if version == "latest" || version == "" {
		version = d.DistTags["latest"]
	}
	v, ok := d.Versions[version]
	if !ok || v.Dist.Tarball == "" {
		return "", "", fmt.Errorf("registry 里找不到 %s@%s", name, version)
	}
	return v.Dist.Tarball, v.Version, nil
}
