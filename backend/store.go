package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const appName = "bunmgr"

// Mirror 是一条下载通道。模板占位符见 expand()。
type Mirror struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`     // zip | tgz
	Asset    string `json:"asset"`    // 资产 URL 模板
	Sum      string `json:"sum"`      // SHASUMS256.txt URL 模板（可空）
	Enabled  bool   `json:"enabled"`
	Priority int    `json:"priority"` // 数字小的先用
	Builtin  bool   `json:"builtin"`  // 内置项不可删，只能停用
	Note     string `json:"note"`
}

// Config 是用户可改的配置（落 config.json）。
type Config struct {
	Mirrors    []Mirror `json:"mirrors"`
	Retain     int      `json:"retain"`     // 本地保留几个版本（含当前）
	Prerelease bool     `json:"prerelease"` // 是否把 canary/beta 算进可选版本
	AutoCheck  bool     `json:"autoCheck"`  // 打开面板时自动检查新版本
	Proxy      string   `json:"proxy"`      // 全局 HTTP 代理（空=直连）
}

// State 是运行状态（落 state.json），由安装器写、面板读。
type State struct {
	Current    string `json:"current"`
	Previous   string `json:"previous"`
	Source     string `json:"source"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	SwitchedAt string `json:"switchedAt"`
	LatestSeen string `json:"latestSeen"`
	LatestAt   string `json:"latestAt"`
}

// Store 把 config/state 与一把互斥锁绑在一起：面板并发请求下单写多读。
type Store struct {
	mu   sync.Mutex
	p    Paths
	cfg  Config
	st   State
	hook func(string) // 日志旁路（活动任务收集用），可为 nil

	// state.json 的 (mtime, size)：State() 用它判断「别的进程是否改过」。
	// 零值表示还没读过，第一次调用必然重读。
	stMTime time.Time
	stSize  int64
}

func LoadStore(p Paths) (*Store, error) {
	if err := p.Ensure(); err != nil {
		return nil, err
	}
	s := &Store{p: p}
	cfg, err := loadJSON[Config](p.Config)
	if err != nil {
		return nil, err
	}
	if len(cfg.Mirrors) == 0 {
		cfg = defaultConfig()
		if err := writeJSONAtomic(p.Config, cfg); err != nil {
			return nil, err
		}
	} else {
		// 内置项以代码为准（升级后新增/更名的内置镜像要能自动出现），
		// 用户对内置项的「启用/停用/优先级」选择保留。
		cfg.Mirrors = mergeBuiltin(cfg.Mirrors, defaultConfig().Mirrors)
		normalizeConfig(&cfg)
	}
	st, _ := loadJSON[State](p.State)
	s.cfg, s.st = cfg, st
	return s, nil
}

func normalizeConfig(c *Config) {
	if c.Retain < 2 {
		c.Retain = 2
	}
	if c.Retain > 10 {
		c.Retain = 10
	}
}

func (s *Store) Config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// State 返回运行时状态。
//
// **必须按磁盘 mtime 失效重读**，不能只返回内存副本：
//   · `bunmgr ensure-runtime` 是**另一个进程**（cmd/main 的 start 分支后台起的），
//     它写 state.json 时主面板进程的内存副本还是旧的；
//   · 实测后果：自检页报「state 与磁盘一致 FAIL，state.current= 空 / 磁盘=1.5.0」，
//     面板概览也不显示来源镜像——数据是对的，只是读的是自己的旧缓存。
//
// 判据用 (mtime, size) 而不是只看内容：state.json 很小，重读成本可忽略，
// 而 mtime 粒度在 ext4 上是纳秒，足以区分两次切换。
func (s *Store) State() State {
	s.mu.Lock()
	fi, err := os.Stat(s.p.State)
	if err == nil && fi.ModTime().Equal(s.stMTime) && fi.Size() == s.stSize {
		st := s.st
		s.mu.Unlock()
		return st
	}
	s.mu.Unlock()

	if st, err := loadJSON[State](s.p.State); err == nil {
		s.mu.Lock()
		s.st = st
		if fi2, e2 := os.Stat(s.p.State); e2 == nil {
			s.stMTime, s.stSize = fi2.ModTime(), fi2.Size()
		}
		s.mu.Unlock()
		return st
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *Store) SetConfig(c Config) error {
	normalizeConfig(&c)
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return writeJSONAtomic(s.p.Config, c)
}

func (s *Store) SetState(st State) error {
	s.mu.Lock()
	s.st = st
	s.mu.Unlock()
	return writeJSONAtomic(s.p.State, st)
}

// logf 追加一行到 update.log，同时旁路给活动任务。
func (s *Store) logf(format string, args ...any) {
	line := fmt.Sprintf("%s %s", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	_ = os.MkdirAll(s.p.Logs, 0o755)
	f, err := os.OpenFile(s.p.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}
	s.mu.Lock()
	hook := s.hook
	s.mu.Unlock()
	if hook != nil {
		hook(line)
	}
}

func (s *Store) SetLogHook(h func(string)) {
	s.mu.Lock()
	s.hook = h
	s.mu.Unlock()
}

// TailLog 读日志尾部 n 行。
func (s *Store) TailLog(n int) []string {
	b, err := os.ReadFile(s.p.LogFile)
	if err != nil {
		return []string{}
	}
	lines := splitLines(string(b))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func splitLines(s string) []string {
	out := []string{}
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// InstalledVersions 列出本地已落盘的版本（目录名）。
func (s *Store) InstalledVersions() []string {
	ents, err := os.ReadDir(s.p.Versions)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) > 0 && name[0] == '.' {
			continue
		}
		if _, err := os.Stat(s.p.BunBin(name)); err == nil {
			out = append(out, name)
		}
	}
	sort.Slice(out, func(i, j int) bool { return compareSemver(out[i], out[j]) > 0 })
	return out
}

// CurrentVersion 以 current 软链为准，而不是 state.json：软链是唯一事实源，
// state 只是元数据缓存，两者可能因手工操作短暂不一致。
func (s *Store) CurrentVersion() string {
	target, err := os.Readlink(s.p.Current)
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// ---------------------------------------------------------------------------
// JSON 读写
// ---------------------------------------------------------------------------

func loadJSON[T any](path string) (T, error) {
	var v T
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return v, nil
		}
		return v, err
	}
	if len(b) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("%s: %v", path, err)
	}
	return v, nil
}

// writeJSONAtomic 先写同目录临时文件再 rename：面板/掉电中途不会留下半个 JSON。
func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
