package main

import (
	"sort"
	"strconv"
	"strings"
)

// parseSemver 把 "1.5.0" / "v1.5.0" / "1.5.0-canary.20261227.1" 拆成
// (三段数字, 预发布后缀)。ok=false 表示不像版本号（例如 release 名不是版本）。
func parseSemver(v string) (nums [3]int, pre string, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nums, pre, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nums, pre, false
		}
		nums[i] = n
	}
	return nums, pre, true
}

// compareSemver 返回 -1 / 0 / 1。
// 正式版 > 同号预发布版；两个预发布按字符串比（canary.20261227.1 的字典序与时间序一致）。
func compareSemver(a, b string) int {
	na, pa, oka := parseSemver(a)
	nb, pb, okb := parseSemver(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if na[i] != nb[i] {
			if na[i] < nb[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa == pb:
		return 0
	case pa == "": // a 是正式版
		return 1
	case pb == "":
		return -1
	case pa < pb:
		return -1
	}
	return 1
}

func isPrerelease(v string) bool {
	_, pre, ok := parseSemver(v)
	return ok && pre != ""
}

func sortVersionsDesc(vs []string) {
	sort.SliceStable(vs, func(i, j int) bool { return compareSemver(vs[i], vs[j]) > 0 })
}

// dedupVersions 去重并降序排列，顺带丢掉解析不出来的串。
func dedupVersions(vs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
		if v == "" || seen[v] {
			continue
		}
		if _, _, ok := parseSemver(v); !ok {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sortVersionsDesc(out)
	return out
}
