package main

import (
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

//go:embed all:web
var webFS embed.FS

var logger = log.New(os.Stdout, "[bunmgr] ", log.LstdFlags)

func main() {
	arg := ""
	if len(os.Args) > 1 {
		arg = os.Args[1]
	}
	switch arg {
	case "version", "-v", "--version":
		fmt.Println(buildVersion)
		return
	case "ensure-runtime":
		os.Exit(runEnsureRuntime())
	case "help", "-h", "--help":
		fmt.Println("用法：bunmgr [无参数=启动面板 | ensure-runtime | version]")
		return
	}
	runServer()
}

// runServer 起面板。唯一访问入口是 unix socket（由 fnOS 网关反代），不监听任何 TCP 端口。
func runServer() {
	a, err := newApp()
	if err != nil {
		logger.Printf("初始化失败：%v", err)
		os.Exit(1)
	}
	if err := a.paths.Ensure(); err != nil {
		logger.Printf("准备数据目录失败：%v", err)
		os.Exit(1)
	}

	// 已有实例在跑就不抢 socket（supervisor 重入时的保护）
	if _, err := net.Dial("unix", a.env.Sock); err == nil {
		logger.Printf("socket %s 已被占用，退出", a.env.Sock)
		os.Exit(1)
	}
	_ = os.Remove(a.env.Sock)
	ln, err := net.Listen("unix", a.env.Sock)
	if err != nil {
		logger.Printf("监听 %s 失败：%v", a.env.Sock, err)
		os.Exit(1)
	}
	_ = os.Chmod(a.env.Sock, 0o660)

	srv := &http.Server{Handler: a.wrap(a.handler())}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Printf("服务异常退出：%v", err)
		}
	}()
	logger.Printf("bunmgr %s 已就绪：%s", buildVersion, a.env.Sock)

	// 可选的本机回环入口（BUNMGR_HTTP_ADDR，默认不开）。
	//
	// 它存在的唯一理由：桌面访问走网关 socket，但 curl / 自动化脚本 / 验收脚本
	// 用 socket 不方便（要拼 --unix-socket），给条 127.0.0.1 上的通道省事。
	//
	// 两条护栏：
	//   1. 只允许回环地址。写成 0.0.0.0 会被拒绝——这个端口没有鉴权，
	//      暴露到 LAN 等于把「装任意版本 bun」的能力开放给同网段所有人。
	//   2. 绑不上不致命：桌面入口是 socket，TCP 只是附加通道，它失败不该拖垮面板。
	var hSrv *http.Server
	if addr := a.env.HTTPAddr; addr != "" {
		if host, _, err := net.SplitHostPort(addr); err != nil || !isLoopbackHost(host) {
			logger.Printf("拒绝监听 %q：本机回环入口只接受 127.0.0.1 / ::1 / localhost", addr)
		} else if hln, err := net.Listen("tcp", addr); err != nil {
			logger.Printf("本机回环入口 %s 绑定失败（面板不受影响）：%v", addr, err)
		} else {
			hSrv = &http.Server{Handler: a.wrap(a.handler())}
			go func() {
				if err := hSrv.Serve(hln); err != nil && err != http.ErrServerClosed {
					logger.Printf("本机回环入口退出：%v", err)
				}
			}()
			logger.Printf("本机回环入口已就绪：http://%s%s/", addr, a.env.BaseURL)
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	<-sig
	_ = srv.Close()
	if hSrv != nil {
		_ = hSrv.Close()
	}
	_ = os.Remove(a.env.Sock)
}

// isLoopbackHost 判定主机名是否只指向本机。
// 空主机（":38101"）不算——那等于监听所有网卡，是最容易误写出来的形态。
func isLoopbackHost(host string) bool {
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return strings.HasPrefix(host, "127.")
}

// runEnsureRuntime 是空壳包的「安装后自动补一次运行时」入口。
//
// 设计取舍：装完立刻可用比「空壳必须保持空」更重要，所以这里同步跑一次下载；
// 失败不当作安装失败（install_callback 不会因此退出非 0），只记日志，用户可在面板重试。
func runEnsureRuntime() int {
	a, err := newApp()
	if err != nil {
		logger.Printf("初始化失败：%v", err)
		return 1
	}
	if fileOK(a.paths.BunBin(a.store.CurrentVersion())) && a.store.CurrentVersion() != "" {
		fmt.Printf("运行时已就绪：%s\n", a.store.CurrentVersion())
		return 0
	}
	j := a.jobs.Start("install", "", "准备")
	done := make(chan error, 1)
	go func() { done <- a.doInstall(j, "latest") }()
	select {
	case err := <-done:
		a.jobs.Finish(j, err)
		if err != nil {
			fmt.Printf("自动安装运行时失败：%v\n", err)
			return 1
		}
		fmt.Printf("运行时已安装：%s\n", a.store.CurrentVersion())
		return 0
	case <-time.After(10 * time.Minute):
		a.jobs.Finish(j, fmt.Errorf("超时（10 分钟）"))
		fmt.Println("自动安装运行时超时，请打开面板手动重试")
		return 1
	}
}

func spaHandler() (http.Handler, error) {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		return nil, err
	}
	return http.FileServer(http.FS(sub)), nil
}
