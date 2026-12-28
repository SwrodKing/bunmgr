package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 远端版本枚举
// ---------------------------------------------------------------------------

type remoteVersion struct {
	Version string `json:"version"`
	Pre     bool   `json:"prerelease"`
}

// listRemote 取上游全部版本。两条通道：
//  1. npmmirror registry —— 一个请求拿到全量历史（含 canary），国内可达；
//  2. GitHub Releases —— 兜底，未认证限 60 次/小时。
func (a *App) listRemote() ([]remoteVersion, error) {
	c := newHTTPClient(a.store.Config().Proxy)
	out := []remoteVersion{}

	if b, err := getBytes(c, "https://registry.npmmirror.com/"+arch.Pkg, 16<<20); err == nil {
		var meta struct {
			Versions map[string]json.RawMessage `json:"versions"`
		}
		if json.Unmarshal(b, &meta) == nil {
			for v := range meta.Versions {
				if _, _, ok := parseSemver(v); ok {
					out = append(out, remoteVersion{v, isPrerelease(v)})
				}
			}
		}
	}

	if len(out) == 0 {
		b, err := getBytes(c, "https://api.github.com/repos/oven-sh/bun/releases?per_page=100", 8<<20)
		if err != nil {
			return nil, fmt.Errorf("取版本列表失败：npmmirror 与 GitHub 均不可达（%v）", err)
		}
		var rels []struct {
			TagName string `json:"tag_name"`
			Pre     bool   `json:"prerelease"`
			Draft   bool   `json:"draft"`
		}
		if err := json.Unmarshal(b, &rels); err != nil {
			return nil, err
		}
		for _, r := range rels {
			if r.Draft {
				continue
			}
			v := strings.TrimPrefix(r.TagName, "bun-v")
			if _, _, ok := parseSemver(v); ok {
				out = append(out, remoteVersion{v, r.Pre || isPrerelease(v)})
			}
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return compareSemver(out[i].Version, out[j].Version) > 0
	})
	return out, nil
}

func (a *App) latestStable() (string, error) {
	vs, err := a.listRemote()
	if err != nil {
		return "", err
	}
	for _, v := range vs {
		if !v.Pre {
			return v.Version, nil
		}
	}
	if len(vs) > 0 {
		return vs[0].Version, nil
	}
	return "", fmt.Errorf("没取到任何版本")
}

// ---------------------------------------------------------------------------
// 校验：多校验源必须一致
// ---------------------------------------------------------------------------

// expectedAssetSum 汇总所有可用 SHASUMS256.txt，挑出本次资产那一行。
//
// 判据：**所有响应成功的校验源必须给同一个摘要**。只要有一个源给出不同值就判失败——
// 镜像被投毒或上游重传都会在这里暴露，而不是拿「第一个能用的」蒙过去。
func (a *App) expectedAssetSum(j *Job, c *http.Client, version, asset string) (string, error) {
	type hit struct{ url, sum string }
	var ok []hit
	var bad []string

	for _, u := range a.store.sumsSources(version) {
		b, err := getBytes(c, u, 1<<20)
		if err != nil {
			bad = append(bad, u+"（"+err.Error()+"）")
			continue
		}
		s := parseShasums(b, asset)
		if s == "" {
			bad = append(bad, u+"（清单里没有 "+asset+"）")
			continue
		}
		ok = append(ok, hit{u, s})
	}
	if len(ok) == 0 {
		return "", fmt.Errorf("取不到任何可用的 SHA256 校验清单，拒绝安装（%s）", strings.Join(bad, "；"))
	}
	sum := ok[0].sum
	for _, h := range ok[1:] {
		if h.sum != sum {
			return "", fmt.Errorf("校验源互相矛盾：%s 给 %s，%s 给 %s —— 拒绝安装",
				ok[0].url, sum, h.url, h.sum)
		}
	}
	a.store.logf("校验源一致（%d 个）：%s = %s", len(ok), asset, sum)
	a.jobs.Log(j, "校验源 %d 个一致", len(ok))
	if len(bad) > 0 {
		a.jobs.Log(j, "另有 %d 个校验源不可用，已跳过", len(bad))
	}
	return sum, nil
}

// ---------------------------------------------------------------------------
// 解包 / 架构核对
// ---------------------------------------------------------------------------

func elfMachine(path string) (uint16, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var h [20]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		return 0, fmt.Errorf("读取 ELF 头失败：%v", err)
	}
	if h[0] != 0x7f || h[1] != 'E' || h[2] != 'L' || h[3] != 'F' {
		return 0, fmt.Errorf("不是 ELF 可执行文件")
	}
	return binary.LittleEndian.Uint16(h[18:20]), nil
}

func copyOut(dst string, r io.Reader) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(dst)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(dst)
		return err
	}
	return f.Close()
}

// extractFromZip 取 zip 里的 bun 可执行文件。上游包内路径形如 bun-linux-x64/bun。
func extractFromZip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return fmt.Errorf("打开 zip 失败：%v", err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || filepath.Base(f.Name) != "bun" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		return copyOut(dst, rc)
	}
	return fmt.Errorf("zip 里找不到 bun 可执行文件")
}

// extractFromTgz 取 npm tarball 里的 package/bin/bun。
func extractFromTgz(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("解 gzip 失败：%v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || !strings.HasSuffix(h.Name, "/bin/bun") {
			continue
		}
		return copyOut(dst, tr)
	}
	return fmt.Errorf("tgz 里找不到 package/bin/bun")
}

// ---------------------------------------------------------------------------
// 下载
// ---------------------------------------------------------------------------

type fetched struct {
	sha  string // 二进制本身（不是压缩包）的 sha256
	size int64  // 二进制本身（解包后）的字节数；压缩包大小只进任务日志
}

// fetchFrom 用一条镜像把某个版本下到 dir/bun，并完成三层校验。
func (a *App) fetchFrom(j *Job, c *http.Client, m Mirror, version, dir string) (fetched, error) {
	asset := assetName(m.Kind, version)
	u := expand(m.Asset, version, m.Kind)
	pack := filepath.Join(dir, asset)

	a.jobs.Log(j, "下载 %s", u)
	sum, size, err := downloadTo(c, u, pack, sha256.New, func(done, total int64) {
		a.jobs.Progress(j, done, total)
	})
	if err != nil {
		return fetched{}, fmt.Errorf("下载失败：%v", err)
	}
	a.jobs.Log(j, "下载完成 %d 字节", size)

	// 第一层：压缩包完整性
	switch m.Kind {
	case "tgz":
		integrity, shasum, err := registryIntegrity(c, arch.Pkg, version)
		if err == nil && (integrity != "" || shasum != "") {
			if shasum != "" && !strings.EqualFold(shasum, sum) {
				return fetched{}, fmt.Errorf("registry shasum 不符：期望 %s 实际 %s", shasum, sum)
			}
			a.jobs.Log(j, "tgz 通过 registry 校验")
		} else {
			a.jobs.Log(j, "注意：registry 元数据不可达，tgz 只做了传输完整性检查")
		}
	default:
		want, err := a.expectedAssetSum(j, c, version, asset)
		if err != nil {
			return fetched{}, err
		}
		if !strings.EqualFold(want, sum) {
			return fetched{}, fmt.Errorf("sha256 不符：期望 %s 实际 %s", want, sum)
		}
	}

	// 第二层：解包
	bin := filepath.Join(dir, "bun")
	if m.Kind == "tgz" {
		err = extractFromTgz(pack, bin)
	} else {
		err = extractFromZip(pack, bin)
	}
	if err != nil {
		return fetched{}, err
	}

	// 第三层：架构 + 真跑一次
	got, err := elfMachine(bin)
	if err != nil {
		return fetched{}, err
	}
	if got != arch.ELF {
		return fetched{}, fmt.Errorf("架构不符：期望 e_machine=0x%04x（%s），包里是 0x%04x", arch.ELF, arch.Arch, got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return fetched{}, fmt.Errorf("二进制无法执行：%v（%s）", err, strings.TrimSpace(string(out)))
	}
	if v := strings.TrimSpace(string(out)); v != version {
		return fetched{}, fmt.Errorf("自报版本 %q 与目标 %q 不符", v, version)
	}
	a.jobs.Log(j, "二进制自检通过：%s", strings.TrimSpace(string(out)))

	binSHA, binSize, err := sha256OfFile(bin)
	if err != nil {
		return fetched{}, err
	}
	// size 一律记**二进制落盘字节**，不记压缩包字节：面板把它与 statFile 的结果并列显示，
	// 两个口径混用会出现「state 说 51 MB、磁盘上 152 MB」这种自相矛盾。
	a.jobs.Log(j, "压缩包 %d 字节 → 二进制 %d 字节", size, binSize)
	return fetched{sha: binSHA, size: binSize}, nil
}

// ---------------------------------------------------------------------------
// 安装 / 切换 / 回滚
// ---------------------------------------------------------------------------

func fileOK(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

func (a *App) doInstall(j *Job, want string) error {
	version := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(want), "v"))
	if version == "" || version == "latest" {
		a.jobs.Stage(j, "解析最新版本")
		v, err := a.latestStable()
		if err != nil {
			return err
		}
		version = v
	}
	if !a.jobs.setVersion(j, version) {
		return nil
	}

	mirrors := a.store.enabledMirrors()
	if len(mirrors) == 0 {
		return fmt.Errorf("没有启用的镜像，请先在「镜像」页开启一条")
	}

	c := newHTTPClient(a.store.Config().Proxy)
	stage := filepath.Join(a.paths.Versions, ".stage-"+version+"-"+randID(4))
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	var lastErr error
	var used Mirror
	var got fetched
	for _, m := range mirrors {
		a.jobs.Stage(j, "通过「"+m.Name+"」下载 "+version)
		f, err := a.fetchFrom(j, c, m, version, stage)
		if err != nil {
			lastErr = err
			a.jobs.Log(j, "镜像「%s」失败：%v", m.Name, err)
			continue
		}
		used, got = m, f
		break
	}
	if got.sha == "" {
		if lastErr == nil {
			lastErr = fmt.Errorf("所有镜像均失败")
		}
		a.store.logf("安装 %s 失败：%v", version, lastErr)
		return lastErr
	}
	a.store.logf("镜像「%s」取得 %s（%d 字节，二进制 sha256=%s）", used.Name, version, got.size, got.sha)

	// 落盘：versions/<ver>/bin/bun
	a.jobs.Stage(j, "落盘")
	dest := a.paths.BunBin(version)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(stage, "bun"), dest); err != nil {
		return fmt.Errorf("落盘失败：%v", err)
	}
	if err := os.Chmod(dest, 0o755); err != nil {
		return err
	}

	a.jobs.Stage(j, "切换")
	if err := a.switchTo(version, used.Name, got.sha, got.size); err != nil {
		return err
	}
	a.jobs.Log(j, "已切换到 %s", version)
	a.store.logf("已切换到 %s（来源：%s）", version, used.Name)
	return nil
}

// switchTo 把 current 软链原子指向某个已安装版本。
func (a *App) switchTo(version, source, sha string, size int64) error {
	bin := a.paths.BunBin(version)
	if !fileOK(bin) {
		return fmt.Errorf("版本 %s 未安装（缺 %s）", version, bin)
	}
	prev := a.store.CurrentVersion()
	tmp := a.paths.Current + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("versions", version), tmp); err != nil {
		return fmt.Errorf("建软链失败：%v", err)
	}
	if err := os.Rename(tmp, a.paths.Current); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("切换失败：%v", err)
	}

	st := a.store.State()
	st.Previous = prev
	st.Current = version
	if source != "" {
		st.Source = source
	}
	if sha != "" {
		st.SHA256 = sha
	}
	if size > 0 {
		st.Size = size
	}
	st.SwitchedAt = time.Now().Format(time.RFC3339)
	if err := a.store.SetState(st); err != nil {
		return err
	}
	a.pruneVersions()
	return nil
}

// pruneVersions 只按「当前 + 上一版 + retain 个较新版本」保留。
func (a *App) pruneVersions() {
	retain := a.store.Config().Retain
	cur := a.store.CurrentVersion()
	prev := a.store.State().Previous

	keep := map[string]bool{}
	if cur != "" {
		keep[cur] = true
	}
	if prev != "" {
		keep[prev] = true
	}
	n := 0
	for _, v := range a.store.InstalledVersions() {
		if keep[v] {
			continue
		}
		if n < retain {
			n++
			keep[v] = true
		}
	}
	for _, v := range a.store.InstalledVersions() {
		if keep[v] {
			continue
		}
		dir := filepath.Join(a.paths.Versions, v)
		if err := os.RemoveAll(dir); err == nil {
			a.store.logf("清理旧版本 %s", v)
		}
	}
}

func (a *App) rollback() (string, error) {
	prev := a.store.State().Previous
	if prev == "" {
		return "", fmt.Errorf("没有可回滚的上一版本")
	}
	if !fileOK(a.paths.BunBin(prev)) {
		return "", fmt.Errorf("上一版本 %s 的二进制已不存在", prev)
	}
	cur := a.store.CurrentVersion()
	// 回滚不应把 previous 又写回自己
	if err := a.switchTo(prev, "", "", 0); err != nil {
		return "", err
	}
	st := a.store.State()
	st.Previous = cur
	_ = a.store.SetState(st)
	return prev, nil
}

func (a *App) removeVersion(v string) error {
	if v == a.store.CurrentVersion() {
		return fmt.Errorf("%s 是当前版本，先切到别的版本再删", v)
	}
	dir := filepath.Join(a.paths.Versions, v)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("%s 未安装", v)
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	a.store.logf("手动删除版本 %s", v)
	return nil
}
