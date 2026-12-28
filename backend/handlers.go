package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// GET /api/state —— 面板首屏：一次拿全，避免前端发一串请求
// ---------------------------------------------------------------------------

func (a *App) hState(w http.ResponseWriter, r *http.Request) {
	st := a.store.State()
	cfg := a.store.Config()
	cur := a.store.CurrentVersion()
	bin := a.paths.BunBin(cur)

	size, mtime := int64(0), ""
	binSHA := ""
	if cur != "" && fileOK(bin) {
		size, mtime = statFile(bin)
		if st.Current == cur && st.SHA256 != "" {
			binSHA = st.SHA256
		} else {
			if s, _, err := sha256OfFile(bin); err == nil {
				binSHA = s
			}
		}
	}
	nodeVer := ""
	if cur != "" && fileOK(bin) {
		nodeVer = runQuick(bin, "-e", "process.stdout.write(process.versions.node)")
	}

	apiOK(w, map[string]any{
		"panelVersion": a.env.Version,
		"bunVersion":   cur,
		"previous":     st.Previous,
		"source":       st.Source,
		"sha256":       binSHA,
		"size":         size,
		"installedAt":  mtime,
		"switchedAt":   st.SwitchedAt,
		"latestSeen":   st.LatestSeen,
		"latestAt":     st.LatestAt,
		"nodeCompat":   nodeVer,
		"binPath":      bin,
		"currentLink":  a.paths.Current,
		"runtimeReady": a.runtimeReady(),
		"arch": map[string]any{
			"go": arch.GO, "upstream": arch.Arch, "platform": arch.Plat, "pkg": arch.Pkg,
			"elf": fmt.Sprintf("0x%04x", arch.ELF), "host": runtime.GOOS + "/" + runtime.GOARCH,
		},
		"paths": map[string]any{
			"var": a.paths.Var, "versions": a.paths.Versions, "log": a.paths.LogFile,
		},
		"config":    cfg,
		"links":     []linkHealth{linkStatus("bun", a.paths.AppDest), linkStatus("bunx", a.paths.AppDest)},
		"installed": a.store.InstalledVersions(),
		"busy":      a.jobs.Busy("") != nil,
	})
}

// runQuick 跑一条短命令取 stdout（失败返回空串，不报错——它是展示用的附加信息）。
func runQuick(bin string, args ...string) string {
	out, err := runWithTimeout(bin, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ---------------------------------------------------------------------------
// GET /api/versions —— 本地已装 + 远端可选
// ---------------------------------------------------------------------------

func (a *App) hVersions(w http.ResponseWriter, r *http.Request) {
	local := a.store.InstalledVersions()
	cur := a.store.CurrentVersion()

	resp := map[string]any{
		"current": cur,
		"local":   local,
	}
	if r.URL.Query().Get("remote") == "1" {
		cfg := a.store.Config()
		vs, err := a.listRemote()
		if err != nil {
			resp["remoteError"] = err.Error()
			resp["remote"] = []remoteVersion{}
		} else {
			out := make([]remoteVersion, 0, len(vs))
			for _, v := range vs {
				if v.Pre && !cfg.Prerelease {
					continue
				}
				out = append(out, v)
			}
			resp["remote"] = out
		}
	}
	apiOK(w, resp)
}

// ---------------------------------------------------------------------------
// POST /api/check —— 检查最新版本（只写 state.LatestSeen，不动运行时）
// ---------------------------------------------------------------------------

func (a *App) hCheck(w http.ResponseWriter, r *http.Request) {
	j := a.jobs.Start("check", "", "取版本列表")
	go a.doCheck(j)
	apiOK(w, map[string]any{"job": j.ID})
}

func (a *App) doCheck(j *Job) {
	var err error
	defer func() { a.jobs.Finish(j, err) }()

	a.jobs.Stage(j, "取版本列表")
	vs, lerr := a.listRemote()
	if lerr != nil {
		err = lerr
		a.store.logf("检查新版本失败：%v", lerr)
		return
	}
	if len(vs) == 0 {
		err = fmt.Errorf("版本列表为空")
		return
	}
	latest := vs[0].Version
	for _, v := range vs {
		if !v.Pre {
			latest = v.Version
			break
		}
	}
	a.jobs.setVersion(j, latest)
	cur := a.store.CurrentVersion()
	st := a.store.State()
	st.LatestSeen = latest
	st.LatestAt = time.Now().Format(time.RFC3339)
	if serr := a.store.SetState(st); serr != nil {
		err = serr
		return
	}
	if cur == "" {
		a.jobs.Log(j, "最新稳定版 %s；本地尚未安装运行时", latest)
	} else if compareSemver(latest, cur) > 0 {
		a.jobs.Log(j, "发现新版本：%s → %s", cur, latest)
	} else {
		a.jobs.Log(j, "已是最新：%s（远端最新 %s）", cur, latest)
	}
	a.store.logf("检查完成：远端最新 %s，本地 %s", latest, cur)
}

// ---------------------------------------------------------------------------
// POST /api/install {version} —— 下载 + 校验 + 落盘 + 切换
// ---------------------------------------------------------------------------

func (a *App) hInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if err := readJSON(r, &req); err != nil {
		apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
		return
	}
	if b := a.jobs.Busy("install"); b != nil {
		apiErr(w, 409, "已有安装任务在跑（"+b.Version+"），等它结束")
		return
	}
	v := strings.TrimSpace(req.Version)
	j := a.jobs.Start("install", v, "准备")
	go func() {
		err := a.doInstall(j, v)
		if err == nil {
			// 装完顺手清一次 LatestSeen 的比较基准
			st := a.store.State()
			st.LatestSeen = ""
			_ = a.store.SetState(st)
		}
		a.jobs.Finish(j, err)
	}()
	apiOK(w, map[string]any{"job": j.ID, "version": v})
}

// ---------------------------------------------------------------------------
// POST /api/switch {version} —— 在已装版本间切换
// ---------------------------------------------------------------------------

func (a *App) hSwitch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if err := readJSON(r, &req); err != nil {
		apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
		return
	}
	v := strings.TrimSpace(strings.TrimPrefix(req.Version, "v"))
	if v == "" {
		apiErr(w, 400, "缺少 version")
		return
	}
	if !fileOK(a.paths.BunBin(v)) {
		apiErr(w, 404, v+" 未安装（先下载）")
		return
	}
	if err := a.switchTo(v, "", "", 0); err != nil {
		apiErr(w, 500, err.Error())
		return
	}
	a.store.logf("手动切换到 %s", v)
	apiOK(w, map[string]any{"current": v})
}

// ---------------------------------------------------------------------------
// POST /api/rollback
// ---------------------------------------------------------------------------

func (a *App) hRollback(w http.ResponseWriter, r *http.Request) {
	v, err := a.rollback()
	if err != nil {
		apiErr(w, 400, err.Error())
		return
	}
	apiOK(w, map[string]any{"current": v})
}

// ---------------------------------------------------------------------------
// POST /api/remove {version}
// ---------------------------------------------------------------------------

func (a *App) hRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if err := readJSON(r, &req); err != nil {
		apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
		return
	}
	if err := a.removeVersion(strings.TrimSpace(req.Version)); err != nil {
		apiErr(w, 400, err.Error())
		return
	}
	apiOK(w, nil)
}

// ---------------------------------------------------------------------------
// GET/POST /api/config —— 镜像清单与保留策略
// ---------------------------------------------------------------------------

func (a *App) hConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		apiOK(w, a.store.Config())
		return
	}
	var in Config
	if err := readJSON(r, &in); err != nil {
		apiErr(w, 400, "请求体不是合法 JSON："+err.Error())
		return
	}
	if err := validateConfig(&in); err != nil {
		apiErr(w, 400, err.Error())
		return
	}
	// 内置项的身份位（Builtin）以服务端为准：前端不能靠它绕过「内置不可删」
	old := a.store.Config()
	for i := range in.Mirrors {
		for _, o := range old.Mirrors {
			if o.ID == in.Mirrors[i].ID {
				in.Mirrors[i].Builtin = o.Builtin
				break
			}
		}
		if strings.TrimSpace(in.Mirrors[i].ID) == "" {
			in.Mirrors[i].ID = "custom-" + randID(4)
		}
		if in.Mirrors[i].Kind != "tgz" {
			in.Mirrors[i].Kind = "zip"
		}
	}
	sortMirrors(in.Mirrors)
	renumber(in.Mirrors)
	if err := a.store.SetConfig(in); err != nil {
		apiErr(w, 500, "保存失败："+err.Error())
		return
	}
	apiOK(w, a.store.Config())
}

// validateConfig 只拦「明显不能用」的输入，不做过度格式约束：
// 自定义镜像可能走内网 http，硬要求 https 会把它挡在门外。
func validateConfig(c *Config) error {
	ids := map[string]bool{}
	for i := range c.Mirrors {
		m := &c.Mirrors[i]
		m.Name = strings.TrimSpace(m.Name)
		m.Asset = strings.TrimSpace(m.Asset)
		m.Sum = strings.TrimSpace(m.Sum)
		if m.Name == "" {
			return fmt.Errorf("第 %d 条镜像缺少名称", i+1)
		}
		if m.Asset == "" {
			return fmt.Errorf("镜像「%s」缺少下载地址模板", m.Name)
		}
		if !strings.Contains(m.Asset, "{version}") {
			return fmt.Errorf("镜像「%s」的地址模板必须含 {version} 占位符（否则永远下同一个文件）", m.Name)
		}
		low := strings.ToLower(m.Asset)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return fmt.Errorf("镜像「%s」的地址必须以 http:// 或 https:// 开头", m.Name)
		}
		if m.Sum != "" && !strings.Contains(m.Sum, "{version}") {
			return fmt.Errorf("镜像「%s」的校验地址必须含 {version} 占位符", m.Name)
		}
		if m.ID != "" {
			if ids[m.ID] {
				return fmt.Errorf("镜像 ID 重复：%s", m.ID)
			}
			ids[m.ID] = true
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// POST /api/mirror/probe {id?} —— 连通性探测
// ---------------------------------------------------------------------------

func (a *App) hProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Sum  string `json:"sum"`
		Name string `json:"name"`
	}
	_ = readJSON(r, &req)

	cfg := a.store.Config()
	version := a.store.CurrentVersion()
	if version == "" {
		st := a.store.State()
		version = st.LatestSeen
	}
	if version == "" {
		version = "1.5.0"
	}

	targets := []Mirror{}
	switch {
	case strings.TrimSpace(req.URL) != "":
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = "临时地址"
		}
		targets = append(targets, Mirror{
			ID: "ad-hoc", Name: name, Kind: kindOf(req.URL),
			Asset: strings.TrimSpace(req.URL), Sum: strings.TrimSpace(req.Sum),
		})
	case strings.TrimSpace(req.ID) != "":
		for _, m := range cfg.Mirrors {
			if m.ID == req.ID {
				targets = append(targets, m)
			}
		}
		if len(targets) == 0 {
			apiErr(w, 404, "没有这条镜像："+req.ID)
			return
		}
	default:
		targets = cfg.Mirrors
	}

	c := newHTTPClient(cfg.Proxy)
	out := make([]map[string]any, 0, len(targets))
	for _, m := range targets {
		u := expand(m.Asset, version, m.Kind)
		res := map[string]any{"id": m.ID, "name": m.Name, "url": u, "urlTemplate": m.Asset, "kind": m.Kind}
		code, size, err := headOnce(c, u)
		res["status"], res["size"], res["ok"] = code, size, err == nil && code >= 200 && code < 400
		if err != nil {
			res["error"] = err.Error()
		}
		if strings.TrimSpace(m.Sum) != "" {
			su := expand(m.Sum, version, "zip")
			sres := map[string]any{"url": su}
			scode, ssize, serr := headOnce(c, su)
			sres["status"], sres["size"] = scode, ssize
			sres["ok"] = serr == nil && scode >= 200 && scode < 400
			if serr != nil {
				sres["error"] = serr.Error()
			}
			res["sum"] = sres
		}
		out = append(out, res)
	}
	apiOK(w, map[string]any{"version": version, "mirrors": out})
}

func kindOf(u string) string {
	if strings.Contains(strings.ToLower(u), ".tgz") || strings.HasSuffix(strings.ToLower(u), ".tar.gz") {
		return "tgz"
	}
	return "zip"
}

// ---------------------------------------------------------------------------
// POST /api/link/repair —— 重建 /usr/local/bin 软链
// ---------------------------------------------------------------------------

func (a *App) hRepair(w http.ResponseWriter, r *http.Request) {
	out := []string{}
	for _, name := range []string{"bun", "bunx"} {
		link := filepath.Join("/usr/local/bin", name)
		want := filepath.Join(a.paths.AppDest, "bin", name)
		if _, err := os.Stat(want); err != nil {
			out = append(out, name+"：payload 里没有 "+want)
			continue
		}
		if real, err := filepath.EvalSymlinks(link); err == nil && real == want {
			out = append(out, name+"：已正确指向 "+want)
			continue
		}
		if err := os.Symlink(want, link); err != nil {
			out = append(out, name+"：建立失败（"+err.Error()+"）——面板以应用身份运行，通常无 /usr/local/bin 写权限，请用包内 bun-link.sh 或重启应用交平台处理")
			continue
		}
		out = append(out, name+"：已重建 → "+want)
	}
	apiOK(w, map[string]any{"actions": out})
}

// ---------------------------------------------------------------------------
// GET /api/job?id=  /  GET /api/jobs
// ---------------------------------------------------------------------------

func (a *App) hJob(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		apiErr(w, 400, "缺少 id")
		return
	}
	s, ok := a.jobs.Get(id)
	if !ok {
		apiErr(w, 404, "任务已结束且被回收（或 id 有误）")
		return
	}
	apiOK(w, s)
}

func (a *App) hJobs(w http.ResponseWriter, r *http.Request) {
	apiOK(w, map[string]any{"jobs": a.jobs.List()})
}

// ---------------------------------------------------------------------------
// GET /api/logs?lines=200
// ---------------------------------------------------------------------------

func (a *App) hLogs(w http.ResponseWriter, r *http.Request) {
	n := 200
	if s := r.URL.Query().Get("lines"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 && v <= 2000 {
			n = v
		}
	}
	apiOK(w, map[string]any{"lines": a.store.TailLog(n)})
}

// ---------------------------------------------------------------------------
// GET /api/selfcheck —— 面板自检（判据全部可执行，不做「大概正常」式汇报）
// ---------------------------------------------------------------------------

func (a *App) hSelfCheck(w http.ResponseWriter, r *http.Request) {
	type check struct {
		Name string `json:"name"`
		OK   bool   `json:"ok"`
		Info string `json:"info"`
	}
	out := []check{}

	// 1. 数据目录可写
	probe := filepath.Join(a.paths.Var, ".write-probe")
	werr := os.WriteFile(probe, []byte("ok"), 0o644)
	_ = os.Remove(probe)
	out = append(out, check{"数据目录可写", werr == nil, a.paths.Var + tern(werr == nil, "", "（"+errStr(werr)+"）")})

	// 2. current 软链与 state 是否一致
	cur := a.store.CurrentVersion()
	st := a.store.State()
	if cur == "" {
		out = append(out, check{"运行时已安装", false, "current 软链不存在"})
	} else {
		ok := fileOK(a.paths.BunBin(cur))
		out = append(out, check{"运行时已安装", ok, "current → " + cur})
		out = append(out, check{"state 与磁盘一致", st.Current == cur,
			"state.current=" + st.Current + "，磁盘=" + cur})
		// 3. 真跑一次
		v := runQuick(a.paths.BunBin(cur), "--version")
		out = append(out, check{"二进制可执行", v == cur, "bun --version → " + tern(v == "", "(失败)", v)})
	}

	// 4. 两条命令入口
	for _, h := range []linkHealth{linkStatus("bun", a.paths.AppDest), linkStatus("bunx", a.paths.AppDest)} {
		out = append(out, check{"/usr/local/bin/" + filepath.Base(h.Path), h.OK, h.Target + tern(h.Note == "", "", "（"+h.Note+"）")})
	}

	// 5. 至少一条启用的镜像
	ms := a.store.enabledMirrors()
	out = append(out, check{"已启用镜像 ≥ 1", len(ms) > 0, fmt.Sprintf("%d 条", len(ms))})

	allOK := true
	for _, c := range out {
		if !c.OK {
			allOK = false
		}
	}
	apiOK(w, map[string]any{"ok": allOK, "checks": out})
}

func tern(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// 保持 sort 用于 hVersions 的稳定输出（远端已排序，这里给本地兜底）
var _ = sort.Strings
