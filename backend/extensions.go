package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// A 层扩展发现
//
// 事实源只有一条：**扩展自己的 payload 根**。
//
//	/var/apps/<ext>/manifest              ← install_dep_apps 含 bunmgr（平台侧真话）
//	/var/apps/<ext>/target/extension.json ← 扩展随 fpk 一起装进来的注册清单
//
// 为什么不用「主体 PKGVAR 下共享注册目录」那套：2026-12-28 实测，
// `/var/apps/<app>/var` 是 `drwxrwx--- <app>:<app>`，ACL `group::--- other::---`，
// 别的应用用户连 `ls` 都被拒（Permission denied）。跨应用写只在 trimacl 放宽的
// 瞬间成立，不是可依赖的平台语义。而 payload 根是 `drwxrwxr-x`，全局可读，
// 且随 fpk 一起安装/升级/卸载——注册与注销天然与包生命周期同源，不需要任何回调维护。
//
// 判据：只读两个文件，永不写别人的目录。删掉 fpk 就等于注销，不存在残留注册。
// ---------------------------------------------------------------------------

// maxExtAPIVersion 是主体认识的最高的扩展契约版本。
// 比它大的扩展一律不加载、在面板标红：契约不兼容时"尽力兼容"只会让故障更难定位。
const maxExtAPIVersion = 1

// extManifestName 是扩展在 payload 根放的注册清单文件名。
const extManifestName = "extension.json"

// ExtPanel 是扩展在桌面的入口信息。
type ExtPanel struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// ExtCaps 是扩展声明需要主体提供的能力。主体只提供这几项，别的不给。
type ExtCaps struct {
	Runtime   bool `json:"runtime"`   // 借用主体的 bun 运行时
	StateFile bool `json:"stateFile"` // 在主体数据目录里放自己的状态文件
}

// ExtManifest 是 extension.json 的结构（A 层注册清单）。
type ExtManifest struct {
	ID           string            `json:"id"`
	DisplayName  string            `json:"displayName"`
	Version      string            `json:"version"`
	APIVersion   int               `json:"apiVersion"`
	Requires     map[string]string `json:"requires"`
	BunRange     string            `json:"bunRange"`
	Socket       string            `json:"socket"`
	Panel        ExtPanel          `json:"panel"`
	Provides     []string          `json:"provides"`
	Capabilities ExtCaps           `json:"capabilities"`
}

// Extension 是面板要展示的一条：平台 manifest + 扩展清单的交叉结果。
type Extension struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"displayName"`
	Version     string   `json:"version"`
	APIVersion  int      `json:"apiVersion"`
	BunRange    string   `json:"bunRange"`
	ProvideList []string `json:"provides"`
	PanelURL    string   `json:"panelUrl"`
	AppVersion  string   `json:"appVersion"`
	ModulePath  string   `json:"modulePath"` // /var/apps/<id>/target

	DepDeclared  bool `json:"depDeclared"`  // manifest 声明了 install_dep_apps = bunmgr
	ManifestOK   bool `json:"manifestOk"`   // extension.json 存在且可解析
	APIOK        bool `json:"apiOk"`        // 契约版本在主体支持范围内
	SocketReady  bool `json:"socketReady"`  // 声明的 socket 文件真的在
	RuntimeReady bool `json:"runtimeReady"` // 主体当前有可用 bun 运行时

	SocketPath string `json:"socketPath"`
	State      string `json:"state"`
	Note       string `json:"note"`
}

// ExtSnapshot 是 /api/extensions 的返回体。
type ExtSnapshot struct {
	Extensions    []Extension `json:"extensions"`
	MaxAPIVersion int         `json:"maxApiVersion"`
	AppsRoot      string      `json:"appsRoot"`
	LibDir        string      `json:"libDir"`
	ManifestName  string      `json:"manifestName"`
	Note          string      `json:"note"`
	// Catalog 是「可装什么」那一段。它与 Extensions（已装什么）是两条独立事实：
	// 前者来自本仓库索引，后者来自 /var/apps。面板把两者并成一张表。
	Catalog ExtCatalog `json:"catalog"`
}

// parseDepApps 从 manifest 里取 install_dep_apps，按分号切分。
//
// 分号是**唯一**有效的分隔符（2026-12-28 对照实验）：逗号 `a,b` 与空格 `a b`
// 会让整条声明被平台静默丢弃——装成功、依赖列为空、不报错。所以这里也只认分号，
// 逗号原样留在名字里，该扩展在面板上会显示「未声明依赖」，问题暴露在本地而不是发布之后。
func parseDepApps(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		i := strings.IndexByte(line, '=')
		if i < 0 {
			continue
		}
		if strings.TrimSpace(line[:i]) != "install_dep_apps" {
			continue
		}
		out := []string{}
		for _, v := range strings.Split(line[i+1:], ";") {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	return nil
}

// manifestValue 取 manifest 里某个键的值（用于读 version / display_name）。
func manifestValue(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		i := strings.IndexByte(line, '=')
		if i < 0 {
			continue
		}
		if strings.TrimSpace(line[:i]) == key {
			return strings.Trim(strings.TrimSpace(line[i+1:]), `"`)
		}
	}
	return ""
}

// payloadRoot 返回某个应用的 payload 根（/var/apps/<app>/target）。
// 不存在返回空串——不返回"看着像路径其实是错路径"的串，否则「没装」和「装了但坏了」看起来一样。
func (p Paths) payloadRoot(appname string) string {
	d := filepath.Join(p.AppsRoot, appname, "target")
	if fi, err := os.Stat(d); err == nil && fi.IsDir() {
		return d
	}
	return ""
}

// scanExtensions 扫描平台应用目录，产出面板要的扩展清单。
//
// 判定顺序（先硬后软）：没声明依赖 → 没扩展清单 → 清单坏 → 契约过新 → socket 没起 → 缺运行时。
// 契约闸排在 socket 之前：契约不兼容重装扩展也没用，而 socket 可能只是进程没起来。
func (a *App) scanExtensions() ExtSnapshot {
	runtimeOK := a.runtimeReady()
	out := []Extension{}

	ents, err := os.ReadDir(a.paths.AppsRoot)
	if err != nil {
		return ExtSnapshot{
			Extensions: out, MaxAPIVersion: maxExtAPIVersion,
			AppsRoot: a.paths.AppsRoot, LibDir: a.paths.Lib, ManifestName: extManifestName,
			Note: "读不到应用目录：" + err.Error(),
		}
	}

	for _, ent := range ents {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		if id == appName {
			continue
		}
		mp := filepath.Join(a.paths.AppsRoot, id, "manifest")
		root := a.paths.payloadRoot(id)
		if root == "" {
			continue
		}
		deps := parseDepApps(mp)

		// 只有两种应用进清单：声明依赖本主体的，或 payload 里带了扩展清单的。
		// 前者是本主体认得的孩子，后者是「自带扩展清单但忘了声明依赖」——后者要报出来，
		// 否则它装上了却永远拿不到主体运行时，用户只会看到"扩展开不了"。
		declared := false
		for _, d := range deps {
			if d == appName {
				declared = true
				break
			}
		}
		// 声明了依赖、但依赖的不是本主体：那是别家管理器的扩展，一条都不该出现在这里。
		// 判据必须是「deps 非空且不含本应用」而不是「payload 里有没有 extension.json」——
		// 各家可以撞同名清单文件，按文件名归属会把别人的孩子挂到自己名下。
		if len(deps) > 0 && !declared {
			continue
		}
		mpath := filepath.Join(root, extManifestName)
		raw, mErr := os.ReadFile(mpath)
		hasManifest := mErr == nil
		if !declared && !hasManifest {
			continue
		}

		e := Extension{
			ID: id, ModulePath: root,
			DepDeclared:  declared,
			AppVersion:   manifestValue(mp, "version"),
			RuntimeReady: runtimeOK,
		}
		displayName := manifestValue(mp, "display_name")

		var m ExtManifest
		var parseErr error
		if hasManifest {
			parseErr = json.Unmarshal(raw, &m)
			if parseErr == nil {
				e.ManifestOK = true
			}
		}

		if e.ManifestOK {
			e.DisplayName = m.DisplayName
			e.Version = m.Version
			e.APIVersion = m.APIVersion
			e.BunRange = m.BunRange
			e.ProvideList = m.Provides
			e.PanelURL = m.Panel.URL
			e.APIOK = m.APIVersion >= 1 && m.APIVersion <= maxExtAPIVersion
			if m.Socket != "" {
				e.SocketPath = filepath.Join(root, m.Socket)
				if fi, err := os.Stat(e.SocketPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
					e.SocketReady = true
				}
			}
		}
		if e.DisplayName == "" {
			e.DisplayName = displayName
		}
		if e.DisplayName == "" {
			e.DisplayName = id
		}
		if e.Version == "" {
			e.Version = e.AppVersion
		}

		switch {
		case !declared:
			e.State = "dep-missing"
			e.Note = "payload 里有 " + extManifestName + "，但 manifest 没声明 install_dep_apps = " + appName +
				"（声明缺失时扩展拿不到主体运行时，应用中心也不会阻止卸载主体）"
		case !hasManifest:
			e.State = "manifest-missing"
			e.Note = "声明依赖本应用，但 payload 根没有 " + extManifestName + "（期望路径 " + mpath + "）"
		case parseErr != nil:
			e.State = "manifest-bad"
			e.Note = extManifestName + " 不是合法 JSON：" + parseErr.Error()
		case m.ID != "" && m.ID != id:
			e.State = "manifest-bad"
			e.Note = extManifestName + " 的 id（" + m.ID + "）与包名（" + id + "）不一致"
		case !e.APIOK:
			e.State = "api-too-new"
			e.Note = "扩展契约版本 " + strconv.Itoa(e.APIVersion) + " 超出主体支持的 " + strconv.Itoa(maxExtAPIVersion) + "，不加载"
		case m.Socket != "" && !e.SocketReady:
			e.State = "socket-missing"
			e.Note = "socket 不存在：" + e.SocketPath + "（扩展进程没起来？）"
		case !runtimeOK:
			e.State = "runtime-missing"
			e.Note = "主体还没装好 bun 运行时，需要运行时的扩展此刻不可用"
		default:
			e.State = "ready"
		}
		out = append(out, e)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].State == "ready") != (out[j].State == "ready") {
			return out[i].State == "ready"
		}
		return out[i].ID < out[j].ID
	})

	// 目录与已装清单在这里交叉：Catalog 段回答「还能装什么」，
	// Extensions 段回答「装了什么、健不健康」。两者都由本函数一次产出，
	// 面板只需一次请求就能画出完整的一页。
	cat := crossCatalog(a.loadCatalog(false), out, a.env.Version)

	return ExtSnapshot{
		Extensions:    out,
		MaxAPIVersion: maxExtAPIVersion,
		AppsRoot:      a.paths.AppsRoot,
		LibDir:        a.paths.Lib,
		ManifestName:  extManifestName,
		Catalog:       cat,
	}
}
