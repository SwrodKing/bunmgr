package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// buildVersion 由 -ldflags "-X main.buildVersion=x.y.z" 注入。
var buildVersion = "dev"

// Env 是进程级运行环境。全部来自环境变量，来源只有两处：
//   - cmd/main（fnOS 生命周期脚本，提供 TRIM_PKGVAR / TRIM_APPDEST）
//   - install_callback（安装后补运行时，显式传同样的变量）
//
// 不读 /var/apps 之外的任何硬编码路径：应用可能被装到任意存储卷。
type Env struct {
	Sock    string // BUNMGR_SOCK      唯一访问入口（unix socket）
	BaseURL string // BUNMGR_BASEURL   网关前缀，如 /app/bunmgr
	VarDir  string // BUNMGR_VAR       = $TRIM_PKGVAR，可写数据目录
	AppDest string // BUNMGR_APPDEST   = $TRIM_APPDEST，payload 目录
	Proxy   string // BUNMGR_PROXY     可选 HTTP 代理（形如 http://127.0.0.1:7890）
	Version string // 面板版本（= buildVersion）

	// HTTPAddr 是可选的本机回环 TCP 入口（形如 127.0.0.1:38101）。
	// 桌面访问走网关 socket，与它互不依赖；它只服务 curl / 自动化脚本。
	// 空值 = 不开这条通道（默认就是这样，少一个暴露面）。
	HTTPAddr string // BUNMGR_HTTP_ADDR
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadEnv() Env {
	appDest := getenv("BUNMGR_APPDEST", "/var/apps/"+appName+"/target")
	e := Env{
		Sock:    getenv("BUNMGR_SOCK", filepath.Join(appDest, "app.sock")),
		BaseURL: getenv("BUNMGR_BASEURL", "/app/"+appName),
		VarDir:  getenv("BUNMGR_VAR", "/var/apps/"+appName+"/var"),
		AppDest: appDest,
		Proxy:    os.Getenv("BUNMGR_PROXY"),
		Version:  buildVersion,
		HTTPAddr: strings.TrimSpace(os.Getenv("BUNMGR_HTTP_ADDR")),
	}
	return e
}

// Paths 把「数据目录 → 各子路径」的换算集中到一处，其它模块只拿 Paths。
type Paths struct {
	Var      string
	Runtime  string
	Versions string
	Current  string
	State    string
	Config   string
	Logs     string
	LogFile  string
	AppDest  string
}

func newPaths(varDir, appDest string) Paths {
	rt := filepath.Join(varDir, "runtime")
	logs := filepath.Join(varDir, "logs")
	return Paths{
		Var:      varDir,
		Runtime:  rt,
		Versions: filepath.Join(rt, "versions"),
		Current:  filepath.Join(rt, "current"),
		State:    filepath.Join(varDir, "state.json"),
		Config:   filepath.Join(varDir, "config.json"),
		Logs:     logs,
		LogFile:  filepath.Join(logs, "update.log"),
		AppDest:  appDest,
	}
}

func (p Paths) Ensure() error {
	for _, d := range []string{p.Var, p.Runtime, p.Versions, p.Logs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// BunBin 返回某个版本的可执行文件路径。
//
// 空版本返回空串，不返回 versions/bin/bun 这种「看着像路径其实是错路径」的串：
// 调用方普遍是 fileOK(p.BunBin(cur))，错路径会让「未安装」与「装了但坏了」看起来一样。
func (p Paths) BunBin(version string) string {
	if version == "" {
		return ""
	}
	return filepath.Join(p.Versions, version, "bin", "bun")
}

// ---------------------------------------------------------------------------
// 架构换算：本进程只能跑本机架构，所以只关心一条换算表。
// ---------------------------------------------------------------------------

type archInfo struct {
	GO     string // runtime.GOARCH
	Arch   string // 上游命名：x64 / aarch64
	Plat   string // linux-x64 / linux-aarch64
	ELF    uint16 // e_machine
	Pkg    string // @oven/bun-linux-x64
}

var arch = func() archInfo {
	switch runtime.GOARCH {
	case "arm64":
		return archInfo{GO: "arm64", Arch: "aarch64", Plat: "linux-aarch64", ELF: 0xB7,
			Pkg: "@oven/bun-linux-aarch64"}
	default:
		return archInfo{GO: "amd64", Arch: "x64", Plat: "linux-x64", ELF: 0x3E,
			Pkg: "@oven/bun-linux-x64"}
	}
}()
