package main

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// newHTTPClient 是关键的性能/稳定性开关：
//   - 不走环境代理（fnOS 上 HTTP_PROXY 可能是给别的服务设的）；代理只认面板配置
//   - 连接超时短（镜像挂了要快速落到下一个），整体不设超时（150 MB 慢慢传也算成功）
func newHTTPClient(proxy string) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
	}
	if p := strings.TrimSpace(proxy); p != "" {
		if u, err := url.Parse(p); err == nil && u.Host != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Transport: tr}
}

// getBytes 取一个小文件（版本清单 / SHASUMS / registry metadata）。
func getBytes(c *http.Client, rawurl string, limit int64) ([]byte, error) {
	req, err := http.NewRequest("GET", rawurl, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "bunmgr (fnOS)")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ---------------------------------------------------------------------------
// 下载：流式写盘 + 边写边算 sha256 / sha512，进度回调。
// ---------------------------------------------------------------------------

type digestFn func() hash.Hash

func downloadTo(c *http.Client, rawurl, dest string, algo digestFn, prog func(done, total int64)) (string, int64, error) {
	req, err := http.NewRequest("GET", rawurl, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "bunmgr (fnOS)")
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", 0, err
	}
	h := algo()
	total := resp.ContentLength
	var done int64
	buf := make([]byte, 256<<10)
	last := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				os.Remove(tmp)
				return "", 0, werr
			}
			h.Write(buf[:n])
			done += int64(n)
			if prog != nil && time.Since(last) > 120*time.Millisecond {
				last = time.Now()
				prog(done, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			os.Remove(tmp)
			return "", 0, rerr
		}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", 0, err
	}
	if prog != nil {
		prog(done, total)
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), done, nil
}

// ---------------------------------------------------------------------------
// 校验清单解析
// ---------------------------------------------------------------------------

// parseShasums 从 SHASUMS256.txt 里挑出指定文件名那一行。
// 每行形如 "<sha256>  <name>"，有实现会在名字前加 '*'。
func parseShasums(body []byte, asset string) string {
	for _, line := range strings.Split(string(body), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 {
			continue
		}
		name := strings.TrimPrefix(f[len(f)-1], "*")
		if name == asset {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

// registryIntegrity 取 npm registry 里某个包的 dist.integrity / shasum。
// tgz 通道没有 SHASUMS256.txt，用 registry 元数据做包级校验：
// 它锚定的是「registry 记录」，不是上游签名；但足以拦住传输损坏与镜像内文件被替换。
func registryIntegrity(c *http.Client, pkg, version string) (integrity, shasum string, err error) {
	u := "https://registry.npmmirror.com/" + pkg + "/" + version
	b, err := getBytes(c, u, 1<<20)
	if err != nil {
		return "", "", err
	}
	var meta struct {
		Dist struct {
			Integrity string `json:"integrity"`
			Shasum    string `json:"shasum"`
		} `json:"dist"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return "", "", err
	}
	return meta.Dist.Integrity, meta.Dist.Shasum, nil
}

// checkIntegrity 校验 "sha512-<base64>" 形式的 SRI。
func checkIntegrity(integrity, actualSHA512Hex string) bool {
	i := strings.TrimSpace(integrity)
	if i == "" {
		return false
	}
	algo, b64, ok := strings.Cut(i, "-")
	if !ok || algo != "sha512" {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return false
	}
	return hex.EncodeToString(want) == strings.ToLower(actualSHA512Hex)
}

// headOnce 用 HEAD 探一条 URL 的可达性，返回状态码与 Content-Length。
//
// 为什么先用 HEAD：面板「测试连通性」要能秒回，150 MB 的资产不能真拉。
// 有些镜像不放行 HEAD（405/403），此时退回 GET + Range: bytes=0-0，
// 语义仍是「拿到 2xx 就说明这条 URL 通」。
func headOnce(c *http.Client, rawurl string) (int, int64, error) {
	req, err := http.NewRequest("HEAD", rawurl, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "bunmgr (fnOS)")
	resp, err := c.Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusForbidden {
		return headViaRange(c, rawurl)
	}
	return resp.StatusCode, resp.ContentLength, nil
}

func headViaRange(c *http.Client, rawurl string) (int, int64, error) {
	req, err := http.NewRequest("GET", rawurl, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "bunmgr (fnOS)")
	req.Header.Set("Range", "bytes=0-0")
	resp, err := c.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	total := resp.ContentLength
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, e := strconv.ParseInt(cr[i+1:], 10, 64); e == nil {
				total = n
			}
		}
	}
	return resp.StatusCode, total, nil
}

func sha256OfFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sha512OfFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
