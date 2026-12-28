package main

import (
	"sort"
	"strings"
)

// defaultConfig 的内置镜像清单。
//
// 全部地址在 2026-12 于本机实测过（见 docs/pitfalls/mirrors.md）：
//   - npmmirror 二进制镜像：200，且 SHASUMS256.txt 与 GitHub 上游逐字节一致
//   - npmmirror npm 通道：tgz 内 package/bin/bun 与官方 zip 内二进制 sha256 相同
//   - gh-proxy.com / ghproxy.net：206
//   - ghfast.top：000（不可达），故默认停用，留档作反例
func defaultConfig() Config {
	gh := "https://github.com/oven-sh/bun/releases/download/bun-v{version}"
	return Config{
		Retain:     2,
		Prerelease: false,
		AutoCheck:  true,
		Mirrors: []Mirror{
			{
				ID: "npmmirror-bin", Name: "npmmirror 二进制镜像", Kind: "zip",
				Asset:   "https://registry.npmmirror.com/-/binary/bun/bun-v{version}/{asset}",
				Sum:     "https://registry.npmmirror.com/-/binary/bun/bun-v{version}/SHASUMS256.txt",
				Enabled: true, Priority: 1, Builtin: true,
				Note: "国内首选。实测 SHASUMS256.txt 与 GitHub 上游完全一致，可直接作校验源。",
			},
			{
				ID: "npmmirror-npm", Name: "npmmirror npm 通道", Kind: "tgz",
				Asset:   "https://registry.npmmirror.com/{pkg}/-/bun-linux-{arch}-{version}.tgz",
				Sum:     "",
				Enabled: true, Priority: 2, Builtin: true,
				Note: "zip 通道全挂时的兜底。包内 package/bin/bun 与官方 zip 内二进制同 sha256；该通道无 SHASUMS，只作独立源。",
			},
			{
				ID: "github", Name: "GitHub 上游（正源）", Kind: "zip",
				Asset:   gh + "/{asset}",
				Sum:     gh + "/SHASUMS256.txt",
				Enabled: true, Priority: 3, Builtin: true,
				Note: "权威来源。国内可能不可达，作为校验基准与最后兜底。",
			},
			{
				ID: "gh-proxy", Name: "gh-proxy.com 加速", Kind: "zip",
				Asset:   "https://gh-proxy.com/" + gh + "/{asset}",
				Sum:     "https://gh-proxy.com/" + gh + "/SHASUMS256.txt",
				Enabled: true, Priority: 4, Builtin: true,
				Note: "GitHub 反代，实测 206。",
			},
			{
				ID: "ghproxy-net", Name: "ghproxy.net 加速", Kind: "zip",
				Asset:   "https://ghproxy.net/" + gh + "/{asset}",
				Sum:     "https://ghproxy.net/" + gh + "/SHASUMS256.txt",
				Enabled: true, Priority: 5, Builtin: true,
				Note: "GitHub 反代，实测 206。",
			},
			{
				ID: "ghfast-top", Name: "ghfast.top 加速（实测不可达）", Kind: "zip",
				Asset:   "https://ghfast.top/" + gh + "/{asset}",
				Sum:     "https://ghfast.top/" + gh + "/SHASUMS256.txt",
				Enabled: false, Priority: 6, Builtin: true,
				Note: "本机 HEAD 探测返回 000（连接失败），默认停用；留着是因为镜像偶有恢复，面板可一键开启重测。",
			},
		},
	}
}

// mergeBuiltin 让内置清单以代码为准，同时保留用户对内置项的选择。
func mergeBuiltin(cur, want []Mirror) []Mirror {
	byID := map[string]Mirror{}
	order := []string{}
	for _, m := range cur {
		byID[m.ID] = m
		order = append(order, m.ID)
	}
	out := []Mirror{}
	for _, w := range want {
		if old, ok := byID[w.ID]; ok {
			w.Enabled = old.Enabled
			w.Priority = old.Priority
			if strings.TrimSpace(old.Name) != "" {
				w.Name = old.Name
			}
			delete(byID, w.ID)
		}
		out = append(out, w)
	}
	// 用户自定义项原样保留，排在后面
	for _, id := range order {
		if m, ok := byID[id]; ok && !m.Builtin {
			out = append(out, m)
		}
	}
	sortMirrors(out)
	renumber(out)
	return out
}

func sortMirrors(ms []Mirror) {
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].Priority != ms[j].Priority {
			return ms[i].Priority < ms[j].Priority
		}
		return ms[i].ID < ms[j].ID
	})
}

func renumber(ms []Mirror) {
	for i := range ms {
		ms[i].Priority = i + 1
	}
}

// expand 把模板里的占位符替换成具体值。
//
//	{version}  1.5.0
//	{tag}      bun-v1.5.0
//	{asset}    bun-linux-x64.zip（zip 通道）/ bun-linux-x64-1.5.0.tgz（tgz 通道）
//	{arch}     x64 | aarch64
//	{platform} linux-x64 | linux-aarch64
//	{pkg}      @oven/bun-linux-x64 | @oven/bun-linux-aarch64
func expand(tpl, version string, kind string) string {
	asset := assetName(kind, version)
	r := strings.NewReplacer(
		"{version}", version,
		"{tag}", "bun-v"+version,
		"{asset}", asset,
		"{arch}", arch.Arch,
		"{platform}", arch.Plat,
		"{pkg}", arch.Pkg,
	)
	return r.Replace(tpl)
}

func assetName(kind, version string) string {
	if kind == "tgz" {
		return "bun-linux-" + arch.Arch + "-" + version + ".tgz"
	}
	return "bun-" + arch.Plat + ".zip"
}

// enabledMirrors 返回按优先级排序的启用项。
func (s *Store) enabledMirrors() []Mirror {
	c := s.Config()
	out := []Mirror{}
	for _, m := range c.Mirrors {
		if m.Enabled && strings.TrimSpace(m.Asset) != "" {
			out = append(out, m)
		}
	}
	sortMirrors(out)
	return out
}

// sumsSources 汇总所有可用校验源：启用的镜像自带的 + 始终尝试的 GitHub 直连。
// 返回时去重且保序。
func (s *Store) sumsSources(version string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(u string) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	for _, m := range s.enabledMirrors() {
		if strings.TrimSpace(m.Sum) != "" {
			add(expand(m.Sum, version, "zip"))
		}
	}
	// 无论内置清单被怎么改，GitHub 直连始终算一个校验源（可达时）。
	add("https://github.com/oven-sh/bun/releases/download/bun-v" + version + "/SHASUMS256.txt")
	return out
}
