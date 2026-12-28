package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Job 是一次长任务（下载 / 切换 / 检查）的可观测状态。
// 面板用 GET /api/job?id=... 轮询；任务只活在本进程内，进程重启后列表清空
// （要紧的状态在 state.json 与磁盘目录，Job 只承载「这次操作进行到哪」）。
type Job struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Version  string   `json:"version"`
	Status   string   `json:"status"` // running | done | error
	Stage    string   `json:"stage"`
	Progress int      `json:"progress"` // 0-100，-1 表示不确定
	Done     int64    `json:"done"`
	Total    int64    `json:"total"`
	Error    string   `json:"error"`
	Lines    []string `json:"lines"`

	startedAt time.Time
	endedAt   *time.Time
}

func (j *Job) Snapshot() map[string]any {
	m := map[string]any{
		"id": j.ID, "kind": j.Kind, "version": j.Version, "status": j.Status,
		"stage": j.Stage, "progress": j.Progress, "done": j.Done, "total": j.Total,
		"error": j.Error, "lines": append([]string{}, j.Lines...),
		"startedAt": j.startedAt.Format(time.RFC3339),
	}
	if j.endedAt != nil {
		m["endedAt"] = j.endedAt.Format(time.RFC3339)
		m["elapsedMs"] = j.endedAt.Sub(j.startedAt).Milliseconds()
	}
	return m
}

// JobManager 只保留最近若干个任务；同时启动的任务互不干扰（各自 goroutine）。
type JobManager struct {
	mu   sync.Mutex
	byID map[string]*Job
	sub  map[string]*sync.Mutex // 每个 job 一把锁，写进度用
	keep int
}

func newJobManager() *JobManager {
	return &JobManager{byID: map[string]*Job{}, sub: map[string]*sync.Mutex{}, keep: 20}
}

func randID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))[:n*2]
	}
	return hex.EncodeToString(b)
}

func (m *JobManager) Start(kind, version, stage string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := randID(6)
	j := &Job{ID: id, Kind: kind, Version: version, Status: "running",
		Stage: stage, Progress: -1, Lines: []string{}, startedAt: time.Now()}
	m.byID[id] = j
	m.sub[id] = &sync.Mutex{}
	m.pruneLocked()
	return j
}

// pruneLocked 丢掉最老的非 running 任务，保持列表可读。
func (m *JobManager) pruneLocked() {
	if len(m.byID) <= m.keep {
		return
	}
	ids := make([]string, 0, len(m.byID))
	for id := range m.byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return m.byID[ids[i]].startedAt.Before(m.byID[ids[j]].startedAt)
	})
	for _, id := range ids {
		if len(m.byID) <= m.keep {
			break
		}
		if m.byID[id].Status == "running" {
			continue
		}
		delete(m.byID, id)
		delete(m.sub, id)
	}
}

func (m *JobManager) lock(j *Job) *sync.Mutex {
	m.mu.Lock()
	l := m.sub[j.ID]
	m.mu.Unlock()
	if l == nil { // 任务已被 prune（只可能发生在这之后再写），给一把临时锁
		l = &sync.Mutex{}
	}
	return l
}

// Log 追加一行任务日志。format 用 fmt 风格：调用方遍布安装器，逐个闭包包装太啰嗦。
func (m *JobManager) Log(j *Job, format string, args ...any) {
	line := format
	if len(args) > 0 {
		line = fmt.Sprintf(format, args...)
	}
	l := m.lock(j)
	l.Lock()
	defer l.Unlock()
	j.Lines = append(j.Lines, time.Now().Format("15:04:05")+" "+line)
	if len(j.Lines) > 400 {
		j.Lines = j.Lines[len(j.Lines)-400:]
	}
}

func (m *JobManager) Stage(j *Job, stage string) {
	l := m.lock(j)
	l.Lock()
	defer l.Unlock()
	j.Stage = stage
}

func (m *JobManager) Progress(j *Job, done, total int64) {
	l := m.lock(j)
	l.Lock()
	defer l.Unlock()
	j.Done, j.Total = done, total
	if total > 0 {
		p := int(done * 100 / total)
		if p > 99 && done < total {
			p = 99
		}
		if p > 100 {
			p = 100
		}
		j.Progress = p
	} else {
		j.Progress = -1
	}
}

func (m *JobManager) Finish(j *Job, err error) {
	l := m.lock(j)
	l.Lock()
	defer l.Unlock()
	now := time.Now()
	j.endedAt = &now
	if err != nil {
		j.Status, j.Error, j.Progress = "error", err.Error(), 100
		if j.Stage == "" || j.Stage == "下载" {
			j.Stage = "失败"
		}
		return
	}
	j.Status, j.Progress, j.Stage = "done", 100, "完成"
}

func (m *JobManager) Get(id string) (map[string]any, bool) {
	m.mu.Lock()
	j := m.byID[id]
	m.mu.Unlock()
	if j == nil {
		return nil, false
	}
	l := m.lock(j)
	l.Lock()
	defer l.Unlock()
	return j.Snapshot(), true
}

func (m *JobManager) List() []map[string]any {
	m.mu.Lock()
	jobs := make([]*Job, 0, len(m.byID))
	for _, j := range m.byID {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		l := m.lock(j)
		l.Lock()
		out = append(out, j.Snapshot())
		l.Unlock()
	}
	sort.Slice(out, func(i, k int) bool {
		return out[i]["startedAt"].(string) > out[k]["startedAt"].(string)
	})
	return out
}

// Busy 报告当前是否已有同类任务在跑（防止面板连点两次下载）。
func (m *JobManager) Busy(kind string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.byID {
		if j.Status == "running" && (kind == "" || j.Kind == kind) {
			return j
		}
	}
	return nil
}
