package main

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 扩展目录（「商店」那一层）
//
// 平台没有扩展商店，这不是猜测：本机 Moo 目录 2304 个应用、128 个源，
// `install_dep_apps` 一类字段出现 0 次，`app_type` 只有 fpk/native/docker，
// 没有「扩展」这一档。现实中的挂靠型应用（fnmedia-ext→trim.media 等）也只是
// 普通应用加一行 manifest 依赖——商店里看不出「这是谁的扩展」。
//
// 所以目录由本仓库的 fnpack.json 承载：顶层多一个 extensions 段，
// 主体在运行期取它，和本机已装清单做差集，得出「可装」与「已装」两栏。
//
// 数据流：
//   fnpack.json (extensions[])  ──HTTP──▶  主体  ──▶  catalog-cache.json
//                                          └──▶  /api/extensions 的 available 段
//
// 三条判据：
//   1. 目录**只读不写别人的东西**：它只是「去哪里能装到」，实际安装仍走应用中心。
//   2. 离线必须可用：取不到远端就用本地缓存，缓存也没有就只显示已装（空目录不等于故障）。
//   3. 目录不是真相：已装与否一律以 /var/apps 为准，目录里的 installed 字段一概不信。
// ---------------------------------------------------------------------------

// catalogURL 是目录的默认来源（本仓库 raw）。
//
// 为什么是 raw.githubusercontent.com 而不是别的：本机实测直连 200（4118 B），
// npmmirror 的 raw 反代对 GitHub raw 返 404，jsdelivr 也可用但多一层缓存延迟。
// 镜像清单（mirror.go）那套不适用——那套是 bun 二进制的分发通道，与索引文件无关。
const catalogURL = "https://raw.githubusercontent.com/SwrodKing/bunmgr/main/fnpack.json"

// catalogTTL 是远端目录的最小刷新间隔。
//
// 5 分钟是权衡结果：目录内容变化频率是「扩展发版」，量级是天；
// 而面板每次打开都拉一遍会让「打开扩展页」依赖网络。缓存 + TTL 让常态零网络。
const catalogTTL = 5 * time.Minute

// CatalogEntry 是 extensions 段里的一条：一个「可以装的扩展」。
type CatalogEntry struct {
	ID          string   `json:"id"`          // 必填，须等于扩展 fpk 的 appname
	DisplayName string   `json:"displayName"` // 面板显示名
	Version     string   `json:"version"`     // 目录里登记的最新版本（仅展示，不用于比对本机）
	Summary     string   `json:"summary"`     // 一句话说明
	SourceURL   string   `json:"sourceUrl"`   // 来源仓库或应用源地址
	Provides    []string `json:"provides"`
	BunRange    string   `json:"bunRange"`
	// Requires 是扩展对主体的版本要求（如 ">=0.3.0"）。
	// 主体用它判「这个扩展能不能用在我这版上」，不满足就标 incompatible。
	Requires string `json:"requires,omitempty"`
}

// CatalogFile 是 fnpack.json 里 extensions 段的外层（直接是数组）。保留结构体
// 是为了将来加 schema/updatedAt 时不破坏解析。
type CatalogFile struct {
	Extensions []CatalogEntry `json:"extensions"`
}

// catalogCache 是落盘的缓存：远端原文 + 抓取时间。
type catalogCache struct {
	FetchedAt string         `json:"fetchedAt"`
	URL       string         `json:"url"`
	Entries   []CatalogEntry `json:"entries"`
	Note      string         `json:"note,omitempty"`
}

// AvailableExt 是面板「可装」栏的一条：目录条目 + 本机现状的交叉。
type AvailableExt struct {
	CatalogEntry
	Installed bool   `json:"installed"`
	State     string `json:"state"` // installable|installed|incompatible|unknown
	Note      string `json:"note"`
}

// ExtCatalog 是 /api/extensions 里 catalog 段。
type ExtCatalog struct {
	Available []AvailableExt `json:"available"`
	URL       string         `json:"url"`
	FetchedAt string         `json:"fetchedAt"`
	Source    string         `json:"source"` // remote|cache|none
	Note      string         `json:"note"`
}

// loadCatalog 取目录：优先远端（受 TTL 限制），失败回退缓存，都没有就空。
//
// 返回值里的 Source 是判据：面板据此告诉用户「这是最新的」还是「这是离线缓存」，
// 不能让用户以为看到的是实时数据。
func (a *App) loadCatalog(force bool) ExtCatalog {
	cached, hasCache := readCatalogCache(a.paths.Catalog)
	url := a.catalogSourceURL()

	needFetch := force || !hasCache
	if !needFetch {
		if t, err := time.Parse(time.RFC3339, cached.FetchedAt); err == nil {
			needFetch = time.Since(t) > catalogTTL
		} else {
			needFetch = true
		}
	}

	if needFetch {
		entries, fetchErr := fetchCatalog(url, a.store.Config().Proxy)
		if fetchErr == nil {
			c := catalogCache{
				FetchedAt: time.Now().Format(time.RFC3339),
				URL:       url,
				Entries:   entries,
			}
			_ = writeJSONAtomic(a.paths.Catalog, c)
			// entries 必须原样带回：面板要的是内容，不是"抓到了"这件事。
			// 早先这里漏了 Available，结果刷新成功却显示空目录——最难查的那类 bug：
			// 状态码 200、Source=remote、列表空，看起来像"远端目录本来就是空的"。
			return ExtCatalog{Available: toAvailable(entries), URL: url, FetchedAt: c.FetchedAt,
				Source: "remote", Note: ""}
		}
		if !hasCache {
			// 既没网也没缓存：不是故障，是「目录不可用」。面板显示已装即可，
			// 但要把原因带出去，否则用户会以为是「真的没有可装的扩展」。
			return ExtCatalog{URL: url, Source: "none", Note: "取目录失败且无本地缓存：" + fetchErr.Error()}
		}
		// 有缓存但刷新失败：继续用缓存，把失败原因记在 note 里
		return ExtCatalog{Available: toAvailable(cached.Entries), URL: cached.URL,
			FetchedAt: cached.FetchedAt, Source: "cache",
			Note: "刷新失败，用 " + cached.FetchedAt + " 的缓存：" + fetchErr.Error()}
	}

	return ExtCatalog{Available: toAvailable(cached.Entries), URL: cached.URL,
		FetchedAt: cached.FetchedAt, Source: "cache", Note: cached.Note}
}

// toAvailable 把目录条目先铺成面板结构；与已装清单的交叉在 crossCatalog 里做。
func toAvailable(entries []CatalogEntry) []AvailableExt {
	out := make([]AvailableExt, 0, len(entries))
	for _, e := range entries {
		out = append(out, AvailableExt{CatalogEntry: e, State: "installable"})
	}
	return out
}

// catalogSourceURL 允许用环境变量覆盖目录地址（企业内网自建目录时用）。
func (a *App) catalogSourceURL() string {
	if u := strings.TrimSpace(os.Getenv("BUNMGR_CATALOG_URL")); u != "" {
		return u
	}
	return catalogURL
}

func readCatalogCache(path string) (catalogCache, bool) {
	var c catalogCache
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return c, false
	}
	if json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, len(c.Entries) > 0
}

// fetchCatalog 拉远端索引并取 extensions 段。
//
// 索引文件是「应用源索引」，extensions 是附加段：老版本索引没有这个键，
// 此时返回空数组而不是报错——目录为空是合法状态。
func fetchCatalog(url, proxy string) ([]CatalogEntry, error) {
	c := newHTTPClient(proxy)
	b, err := getBytes(c, url, 1<<20)
	if err != nil {
		return nil, err
	}
	// 兼容两种写法：裸数组，或 {"extensions":[...]}
	var arr []CatalogEntry
	if json.Unmarshal(b, &arr) == nil && arr != nil {
		return sanitizeCatalog(arr), nil
	}
	var f CatalogFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return sanitizeCatalog(f.Extensions), nil
}

// sanitizeCatalog 收敛目录里的脏数据。
//
// 目录是别人可以改的文件（仓库 main 分支），不能假设它干净：
//   - id 会进 URL 与比较逻辑，必须是合法包名形态；
//   - 空 id / 重复 id 直接丢，避免面板出现点不动的幽灵条目；
//   - sourceUrl 非 http(s) 的话留着也没用（面板要拿它拼「添加源」指引）。
func sanitizeCatalog(in []CatalogEntry) []CatalogEntry {
	seen := map[string]bool{}
	out := make([]CatalogEntry, 0, len(in))
	for _, e := range in {
		e.ID = strings.TrimSpace(e.ID)
		if e.ID == "" || seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		e.DisplayName = strings.TrimSpace(e.DisplayName)
		if e.DisplayName == "" {
			e.DisplayName = e.ID
		}
		e.Summary = strings.TrimSpace(e.Summary)
		e.SourceURL = strings.TrimSpace(e.SourceURL)
		if e.SourceURL != "" {
			low := strings.ToLower(e.SourceURL)
			if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
				e.SourceURL = ""
			}
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// crossCatalog 把目录条目和本机已装清单做差集，得出面板要的两栏。
//
// 已装判据**只认 /var/apps**（scanExtensions 的结果），不信目录里的任何 installed 标志：
// 目录是别人维护的静态文件，本机装没装只有本机知道。
func crossCatalog(cat ExtCatalog, installed []Extension, appVer string) ExtCatalog {
	byID := map[string]Extension{}
	for _, e := range installed {
		byID[e.ID] = e
	}
	out := make([]AvailableExt, 0, len(cat.Available))
	for _, av := range cat.Available {
		ce := av.CatalogEntry
		if e, ok := byID[ce.ID]; ok {
			av.Installed = true
			av.State = "installed"
			// 版本只做提示：应用中心才是升级的通道，这里不声称"可升级"，
			// 因为目录里的 version 不一定等于应用中心能拿到的版本。
			if e.Version != "" && ce.Version != "" && e.Version != ce.Version {
				av.Note = "本机 " + e.Version + "，目录登记 " + ce.Version
			}
			out = append(out, av)
			continue
		}
		if ce.Requires != "" && !versionSatisfies(appVer, ce.Requires) {
			av.State = "incompatible"
			av.Note = "需要 Bun 管理器 " + ce.Requires + "，本机是 " + appVer
			out = append(out, av)
			continue
		}
		av.State = "installable"
		if ce.SourceURL == "" {
			av.Note = "目录没给来源地址，需自行找到该扩展的 fpk"
		}
		out = append(out, av)
	}
	cat.Available = out
	return cat
}

// versionSatisfies 判断 appVer 是否满足 requires 这种简单约束（`>=1.2.3` / `=1.2.3` / 裸版本号）。
//
// 刻意只支持最小子集：目录是数据文件，写复杂语义的约束既难验证也容易写错。
// 认不出的形态一律判**满足**——宁可让用户看到一条装不上的扩展并在安装时由应用中心报错，
// 也不要因为解析器保守而把能用的扩展藏掉。这是「显示层宽松、安装层严格」的分工。
func versionSatisfies(appVer, requires string) bool {
	req := strings.TrimSpace(requires)
	if req == "" {
		return true
	}
	op := ""
	for _, cand := range []string{">=", "<=", "==", ">", "<", "="} {
		if strings.HasPrefix(req, cand) {
			op = cand
			req = strings.TrimSpace(strings.TrimPrefix(req, cand))
			break
		}
	}
	req = strings.TrimSpace(strings.TrimPrefix(req, "v"))
	appVer = strings.TrimSpace(strings.TrimPrefix(appVer, "v"))
	if req == "" || appVer == "" {
		return true
	}
	// 两边都必须是可解析的版本号才比较。
	//
	// 不能直接丢给 compareSemver：它对不可解析的串返回 -1（「a 更小」），
	// 于是 `cat-test >= 0.1.0` 判 **不满足**，把能用的扩展显示成「版本不符」。
	// 实测就是这么撞上的：验收用 -X main.buildVersion=cat-test 编译，
	// 目录里 requires=">=0.1.0" 的条目全被判 incompatible。开发构建、CI 快照、
	// 手工打的分支包都会落到这一类，所以这里按注释的约定走——不可判即放行。
	if _, _, ok := parseSemver(req); !ok {
		return true
	}
	if _, _, ok := parseSemver(appVer); !ok {
		return true
	}
	cmp := compareSemver(appVer, req)
	switch op {
	case ">=":
		return cmp >= 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case "<":
		return cmp < 0
	case "=", "==":
		return cmp == 0
	}
	return true
}

// hCatalog 是 POST /api/extensions?action=refresh 的实现：
// 强制刷新远端目录（面板「刷新目录」按钮），其余请求走 hExtensions 的缓存路径。
func (a *App) hCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	cat := a.loadCatalog(true)
	installed := a.scanExtensions().Extensions
	cat = crossCatalog(cat, installed, a.env.Version)
	apiOK(w, map[string]any{"catalog": cat})
}
