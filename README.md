# bunmgr · Bun 运行时管理器（飞牛 fnOS 应用）

在飞牛 NAS 上管理 [bun](https://github.com/oven-sh/bun) 运行时的面板应用：**fpk 包本身不含 bun 二进制**（约 150 MB），bun 由面板按镜像地址下载、多源交叉校验、原子切换，因此换版本不需要重装应用。

## 安装

应用中心 → 设置 → 应用源 → 添加：

```
https://github.com/SwrodKing/bunmgr
```

装完在桌面点「Bun 管理器」。包内**不含** bun 二进制：首次启动时面板在后台自动下载最新稳定版并切换（实测约 25 秒完成 80 MB 下载 + 校验 + 切换），也可以直接到「版本」页手动选版本。

命令行入口 `/usr/local/bin/bun` 与 `/usr/local/bin/bunx` 指向包内 shim，再由 shim 转发到当前选中的版本：

```bash
bun --version
bunx cowsay@1 hello
```

shim 与面板解耦：面板停了，`bun` 照常可用。

## 面板

| 页 | 能做什么 |
|---|---|
| 概览 | 当前版本、node 兼容层、二进制 sha256/大小、来源镜像、包版本、命令链接健康度、自检 |
| 版本 | 检查最新、选版本安装、任务进度、回滚上一版、删除旧版本 |
| 镜像 | 内置镜像启停与排序、测试连通性、添加自定义地址 |
| 日志 | 下载/校验/切换记录 |

## 镜像

默认按优先级启用（全部本机实测过）：

| 镜像 | 类型 | 说明 |
|---|---|---|
| npmmirror 二进制镜像 | zip | 国内首选；`SHASUMS256.txt` 与 GitHub 上游逐字节一致 |
| npmmirror npm 通道 | tgz | zip 全挂时兜底；包内二进制与官方 zip 同 sha256 |
| GitHub 上游 | zip | 正源与校验基准 |
| gh-proxy.com / ghproxy.net | zip | GitHub 反代 |
| ghfast.top | zip | 实测不可达，默认停用（留档便于恢复后一键开启重测） |

自定义镜像的地址模板必须含 `{version}`，可用占位符：

```
{version}  1.5.0
{tag}      bun-v1.5.0
{asset}    bun-linux-x64.zip | bun-linux-x64-1.5.0.tgz
{arch}     x64 | aarch64
{platform} linux-x64 | linux-aarch64
{pkg}      @oven/bun-linux-x64 | @oven/bun-linux-aarch64
```

校验规则：**所有可达的校验源必须给出同一个 sha256**，任一源不一致立即拒绝安装。取不到任何校验源也拒绝安装（不做 TOFU 信任）。

## 卸载

向导可选：

- **保留运行时**：`@appdata/bunmgr/runtime` 留着，重装后立刻可用
- **完全清除**：连运行时、状态、日志一起删

两种方式都会撤掉本应用建立的 `/usr/local/bin/{bun,bunx}`，并还原安装时接管的那一份。用户项目目录与 `~/.bun` 缓存不受影响。

## 本地构建

```bash
# 出包（默认带本地开发者证书签名；没有证书自动 --nosign）
ARCH=amd64 VERSION=0.1.0 CHANGELOG="首版" bash build-local.sh
# 产物：dist-fpk/bunmgr-0.1.0-x86.fpk

# 验收：出包 + 验包结构 + 起临时面板 + 跑运行时判据
bash tests/accept.sh                  # 全量（含约 80 MB 下载）
bash tests/accept.sh --no-download    # 只验包结构与面板拉起
bash tests/accept.sh --no-build       # 复用 dist-fpk/ 里现成的包
```

验收全程不装进系统：面板起在一个临时目录里，结束时整目录删除，不动 `/usr/local/bin`。

CI：打 tag 即出双架构 fpk 并更新 `fnpack.json` 索引，见 `.github/workflows/release.yml`。

## 许可

本仓库代码 MIT。分发的 bun 二进制来自 [oven-sh/bun](https://github.com/oven-sh/bun)，同样 MIT。
