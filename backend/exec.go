package main

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// runWithTimeout 跑一条短命令并取 stdout。
//
// 为什么带超时：面板首屏要读 bun 的 node 兼容层版本，二进制损坏或架构不符时会卡死，
// 没有超时等于把整个面板拖住。8 秒足够一次 `bun -e`，超时即按失败返回。
func runWithTimeout(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
