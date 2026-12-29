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
| 扩展 | A 层（独立 fpk 应用）的发现与健康状态；扩展目录（可装什么）；B 层（纯 JS 库）的安装与删除 |
| 日志 | 下载/校验/切换记录 |

## 扩展

本应用既可独立使用，也可作为**扩展的主体**。扩展分两类，契约完全不同：

### A 层：独立 fpk 应用（有进程、有面板页）

扩展是另一个应用，`manifest` 里声明 `install_dep_apps = bunmgr`，运行时向本应用借，
**不打包自己的 bun 二进制**（省 150 MB/扩展）。注册方式只有一条：在扩展自己的 payload 根
放一份 `extension.json`。主体每次打开「扩展」页都重扫 `/var/apps/*/`，**只读，不写任何别人的目录**。

```bash
cp -a templates/ext-skeleton my-ext     # 改 appname / 进程 / extension.json 三处
cd my-ext && fnpack build               # 出包即装
```

判据：装完后「Bun 管理器」→「扩展」页能看到它，状态为 `就绪`。
完整契约（`apiVersion` 硬闸、状态码含义、为什么不能用共享注册目录）见 [`docs/extensions.md`](docs/extensions.md)。

### 扩展目录（「还有哪些可装」）

平台没有扩展商店：本机接入的 128 个应用源、2304 个应用里 `install_dep_apps` 类字段出现 0 次，
`app_type` 只有 `fpk`/`native`/`docker`，商店里看不出「这是谁的扩展」。所以目录挂在
本仓库 [`extensions.json`](extensions.json) 上，由 CI 写进索引的 `extensions` 段，
面板「扩展」页读它并与 `/var/apps` 做差集，给出「可装 / 已装」两栏。

- 5 分钟 TTL + 本地缓存：常态零网络，断网回退缓存，两者皆无只显示已装（空目录 ≠ 故障）
- 已装判据**只认磁盘**，目录里写的 `installed` 一概不信
- `requires` 只做 `>=`/`=`/裸版本的最小子集判定，认不出的形态判**满足**——显示层宽松、安装层严格
- 企业内网可用 `BUNMGR_CATALOG_URL` 指向自建目录

### B 层：纯 JS/TS 库（无 fpk、无进程）

等效于 Python 的 site-packages。在「扩展」页填 npm 包名即可安装，落到
`$TRIM_PKGVAR/lib/<id>/`，bun 入口 shim 通过 `NODE_PATH` 注入，于是任意脚本里：

```bash
bun -e 'import "is-number".then ? 0 : 0'   # 直接 import 到装在 lib/ 下的包
```

## 与其它 bun 应用的关系

`/usr/local/bin/bun` 是全局唯一入口。如果机器上同时装了 FnDepot 的 `bunjs`，本应用在安装时
会**记录**原指向而不是静默覆盖，卸载时按记录还原（见 `package/app/bun-link.sh`）。
两者不宜同时启用作主入口——谁最后接管，`bun` 就指向谁。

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
