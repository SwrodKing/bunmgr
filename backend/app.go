package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// App 把所有长期状态收在一处：环境、路径、配置、任务。
// 全局单例（main 里建一次），handler 全挂它上面。
type App struct {
	env   Env
	paths Paths
	store *Store
	jobs  *JobManager
}

func newApp() (*App, error) {
	env := loadEnv()
	p := newPaths(env.VarDir, env.AppDest)
	st, err := LoadStore(p)
	if err != nil {
		return nil, err
	}
	return &App{env: env, paths: p, store: st, jobs: newJobManager()}, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func apiOK(w http.ResponseWriter, v any) {
	m := map[string]any{"ok": true}
	if v != nil {
		b, _ := json.Marshal(v)
		var extra map[string]any
		if json.Unmarshal(b, &extra) == nil {
			for k, val := range extra {
				m[k] = val
			}
		} else {
			m["data"] = v
		}
	}
	writeJSON(w, 200, m)
}

// readJSON 解请求体；空体不算错（GET 语义的调用方可以不带）。
func readJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil && err.Error() != "EOF" {
		return err
	}
	return nil
}

// stripBase 去掉网关前缀。请求可能带 /app/bunmgr 前缀（经桌面网关），
// 也可能不带（本机直接 curl unix socket），两种都要能路由到同一条 API。
func (a *App) stripBase(p string) string {
	base := strings.TrimSuffix(a.env.BaseURL, "/")
	if base != "" && strings.HasPrefix(p, base) {
		p = strings.TrimPrefix(p, base)
	}
	if p == "" {
		p = "/"
	}
	return p
}

// wrap 统一入口：路径归一 + 访问日志（只记失败，见 AGENTS.md 的日志纪律）。
func (a *App) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.URL.Path = a.stripBase(r.URL.Path)
		sw := &statusWriter{ResponseWriter: w, code: 200}
		h.ServeHTTP(sw, r2)
		if sw.code >= 400 {
			logger.Printf("%s %s -> %d", r.Method, r.URL.Path, sw.code)
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

// handler 组装路由：/api/* 走面板接口，其余交给内嵌前端。
func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", a.hState)
	mux.HandleFunc("/api/versions", a.hVersions)
	mux.HandleFunc("/api/check", a.hCheck)
	mux.HandleFunc("/api/install", a.hInstall)
	mux.HandleFunc("/api/switch", a.hSwitch)
	mux.HandleFunc("/api/rollback", a.hRollback)
	mux.HandleFunc("/api/remove", a.hRemove)
	mux.HandleFunc("/api/config", a.hConfig)
	mux.HandleFunc("/api/mirror/probe", a.hProbe)
	mux.HandleFunc("/api/link/repair", a.hRepair)
	mux.HandleFunc("/api/job", a.hJob)
	mux.HandleFunc("/api/jobs", a.hJobs)
	mux.HandleFunc("/api/logs", a.hLogs)
	mux.HandleFunc("/api/selfcheck", a.hSelfCheck)
	// 扩展：A 层（fpk 应用）发现与 B 层（纯库）管理。
	// 两者都只读磁盘、不落中心态，删目录即注销。
	mux.HandleFunc("/api/extensions", a.hExtensions)
	mux.HandleFunc("/api/lib", a.hLib)
	// 健康端点：给 cmd/main 的就绪探测与外部脚本用。
	// 只要进程还能应答就回 ok —— 它回答的是「面板活着吗」，不是「运行时装好了吗」，
	// 后者由 /api/state 的 runtimeReady 回答，两者别混。
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"ok":true,"version":"` + a.env.Version + `"}`))
	})

	spa, err := spaHandler()
	if err != nil {
		logger.Printf("前端资源不可用：%v", err)
		spa = http.NotFoundHandler()
	}
	mux.Handle("/", spa)
	return mux
}

// setVersion 在任务开始前写目标版本，并挡掉同类的第二个并发任务。
// 返回值 false = 已有同类任务在跑，本次调用应当安静退出（面板连点两次的情形）。
func (m *JobManager) setVersion(j *Job, v string) bool {
	m.mu.Lock()
	for _, other := range m.byID {
		if other != j && other.Status == "running" && other.Kind == j.Kind {
			m.mu.Unlock()
			return false
		}
	}
	m.mu.Unlock()
	l := m.lock(j)
	l.Lock()
	j.Version = v
	l.Unlock()
	return true
}

// SetBusyErr 供安装器把「另一个任务在跑」反馈到当前任务上。
func (m *JobManager) SetBusyErr(j *Job, msg string) {
	m.Finish(j, errString(msg))
}

type errString string

func (e errString) Error() string { return string(e) }

// ---------------------------------------------------------------------------
// 链路健康：/usr/local/bin/{bun,bunx} 应当指回本应用的 shim
// ---------------------------------------------------------------------------

type linkHealth struct {
	Path   string `json:"path"`
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Note   string `json:"note"`
}

func linkStatus(name string, appDest string) linkHealth {
	p := filepath.Join("/usr/local/bin", name)
	h := linkHealth{Path: p}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		h.Note = "链接不存在或悬空"
		return h
	}
	h.Target = real
	want, _ := filepath.EvalSymlinks(filepath.Join(appDest, "bin", name))
	payload := filepath.Join(appDest, "bin", name)
	if real == payload || (want != "" && real == want) {
		h.OK = true
		h.Note = "指向本应用 shim"
		return h
	}
	h.Note = "被其它安装占用"
	return h
}

// runtimeReady 判断运行时是否落盘。
func (a *App) runtimeReady() bool {
	v := a.store.CurrentVersion()
	return v != "" && fileOK(a.paths.BunBin(v))
}

// statFile 返回大小与 mtime，供面板显示。
func statFile(p string) (int64, string) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, ""
	}
	return st.Size(), st.ModTime().Format(time.RFC3339)
}
