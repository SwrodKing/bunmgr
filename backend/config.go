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

	// AppsRoot 是平台应用目录根。默认 /var/apps，可用 BUNMGR_APPS_ROOT 覆盖——
	// 验收脚本要在一个临时目录里伪造整棵应用树，没有这个开关就只能往系统目录写。
	AppsRoot string // BUNMGR_APPS_ROOT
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
		Sock:     getenv("BUNMGR_SOCK", filepath.Join(appDest, "app.sock")),
		BaseURL:  getenv("BUNMGR_BASEURL", "/app/"+appName),
		VarDir:   getenv("BUNMGR_VAR", "/var/apps/"+appName+"/var"),
		AppDest:  appDest,
		Proxy:    os.Getenv("BUNMGR_PROXY"),
		Version:  buildVersion,
		HTTPAddr: strings.TrimSpace(os.Getenv("BUNMGR_HTTP_ADDR")),
		AppsRoot: getenv("BUNMGR_APPS_ROOT", "/var/apps"),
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

	// Lib 是 B 层库扩展的落盘目录（无进程，只被 bun import）。
	//
	// A 层扩展**没有**对应的共享注册目录，这不是遗漏：实测 `/var/apps/<app>/var`
	// 是 `drwxrwx--- <app>:<app>`、ACL `group::--- other::---`，别的应用用户连 `ls`
	// 都被拒；跨应用写只在 trimacl 放宽的瞬间成立，不可依赖。扩展的注册清单放在
	// 它自己的 payload 根（`/var/apps/<ext>/target/extension.json`，全局可读），
	// 随 fpk 一起装、一起升级、一起删——主体只读扫描，两侧都不需要任何写权限。
	Lib string
	// AppsRoot 是平台的应用目录根（只读）：扫 */manifest 找声明依赖本应用的应用。
	AppsRoot string
	// Catalog 是扩展目录的本地缓存（catalog-cache.json）。
	// 目录内容来自本仓库 fnpack.json 的 extensions 段，离线时回退到这份缓存：
	// 面板必须能在没网时照常列出「可装什么」，否则一份网络故障就把整页变成空的。
	Catalog string
}

// appsRootOrDefault 从环境取应用目录根（验收脚本会在临时目录伪造整棵树）。
func appsRootOrDefault() string { return getenv("BUNMGR_APPS_ROOT", "/var/apps") }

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
		Lib:      filepath.Join(varDir, "lib"),
		AppsRoot: appsRootOrDefault(),
		Catalog:  filepath.Join(varDir, "catalog-cache.json"),
	}
}

func (p Paths) Ensure() error {
	for _, d := range []string{p.Var, p.Runtime, p.Versions, p.Logs, p.Lib} {
		// Lib 给 0o777 是刻意的：库扩展由主体自己装、但可能被别的应用（同属 AppUsers）
		// 读取或替换。写死比依赖 trimacl 的现行策略更稳——策略一变，装库失败会立刻暴露，
		// 而不是变成「看起来装上了但 import 不到」。
		mode := os.FileMode(0o755)
		if d == p.Lib {
			mode = 0o777
		}
		if err := os.MkdirAll(d, mode); err != nil {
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
	GO   string // runtime.GOARCH
	Arch string // 上游命名：x64 / aarch64
	Plat string // linux-x64 / linux-aarch64
	ELF  uint16 // e_machine
	Pkg  string // @oven/bun-linux-x64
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
