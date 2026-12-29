# 仓库规则与目录地图

本文件写给后续维护者与 AI 代理。改代码前先读这里，能少踩一半坑。

## 一、这个仓库在做什么

把 bun 运行时做成一个**飞牛 fnOS 面板应用**：fpk 里只装管理器（Go 面板 + 两个命令入口 shim），
bun 二进制由面板在运行时下载、校验、原子切换。核心约束：

> **fpk 里永远不含 bun 二进制。**

这条约束不是洁癖，是设计支点：它让「换 bun 版本」与「升级应用」彻底解耦——
换版本不重装 fpk，升 fpk 不动运行时。

## 二、目录地图

| 路径 | 作用 | 改动注意 |
|---|---|---|
| `backend/` | Go 面板服务（纯标准库，无第三方依赖） | 加依赖前先想清楚：`CGO_ENABLED=0` + 无外部模块是本项目能秒级出包的原因 |
| `backend/web/index.html` | 面板前端（单文件，无构建步骤） | 必须保持「无 npm 构建」：CI 里没有 node，靠 `go:embed` 直接打进二进制 |
| `package/` | fpk 包模板（manifest / cmd / config / wizard / app） | `desktop_uidir=ui` 相对 **payload 根**，即 `package/app/ui`，不是 `package/ui`。放错层 fnpack 直接失败 |
| `package/app/bin/bun{,.x}` | 转发 shim | 两个文件内容必须一致，靠 `argv[0]` 区分 bun / bunx |
| `package/app/ui/` | 桌面入口配置与图标 | 图标必须同时有 `icon_64.png` 与 `icon_256.png` |
| `packaging/build.sh` | payload 生产线（CI 与本地同一个脚本） | 只编 Go + 铺 shim，禁止在此下载 bun |
| `build-local.sh` | 本地出包（等价 `_build-fpk.yml`） | 出包后自动做 payload 自检 |
| `tests/` | 验收脚本 | 判据必须是「真执行 + 看结果」，不接受「大概正常」 |
| `tools/gen-index.py` | 生成 `fnpack.json` 索引 | 摘要只从 Release 下载的 .fpk 现算，缺文件即退出 1 |
| `docs/` | 架构与踩坑 | 新踩的坑写进 `docs/pitfalls/`，同一问题只记一条 |
| `templates/ext-skeleton/` | 扩展脚手架（复制即出包） | 只做演示，不是可用功能；改它要同步 `docs/extensions.md` 的契约表 |
| `backend/extensions.go` | A 层扩展发现（只读扫 `/var/apps`） | 绝不要改成往 `$TRIM_PKGVAR/extensions/` 共享目录写——跨应用写不成立，见 `docs/extensions.md` 第二节第 6 条 |
| `backend/lib.go` + `ext_handlers.go` | B 层库扩展（装/删/扫） | `libIDRe` 是唯一防线：放松一格就等于把 `../runtime` 交给请求方 |
| `backend/catalog.go` | 扩展目录（「商店」那层） | 平台没有扩展商店（2304 个应用里 `install_dep_apps` 出现 0 次），目录挂在本仓库索引的 `extensions` 段；已装判据只认 `/var/apps` |
| `extensions.json` | 扩展目录源文件（人改这个） | 别手改 `fnpack.json` 的 `extensions`——索引由 CI 生成，会被下次发版覆盖 |
| `tools/payload-upgrade.sh` | 已装实例就地换 payload（root 跑） | 唯一可用且不毁数据的升级通道：`install-fpk` 静默空转、`install-local` 会清 PKGVAR。代价是应用中心版本记录不变 |

## 三、三条不可回退的判据

改任何代码都不能让这三条失效，`tests/accept.sh` 会逐条验：

1. **多源校验一致才允许切换**。所有可达的 `SHASUMS256.txt` 必须给出同一个 sha256；
   任一源不同立即拒绝安装。禁止"取第一个能用的"。
2. **`/usr/local/bin/{bun,bunx}` 只指向 payload 里的 shim**，绝不覆盖别人的同名命令
   （接管前先记录原指向，卸载时还原）。
3. **运行时状态只认磁盘**：`runtime/current` 软链是唯一事实源，`state.json` 只是元数据缓存。
   两者不一致时以软链为准。

## 四、本地开发

```bash
# 出包（x86 / arm 各一次）
ARCH=amd64 VERSION=0.1.0 CHANGELOG="说明" bash build-local.sh
ARCH=arm64 VERSION=0.1.0 CHANGELOG="说明" bash build-local.sh

# 只编后端
cd backend && CGO_ENABLED=0 go build -o /tmp/bunmgr .

# 全量验收（会起一个临时面板实例，不碰系统安装）
bash tests/accept.sh

# 扩展能力验收（A 层发现判据矩阵 + B 层库装删 + NODE_PATH import）
bash tests/accept_ext.sh

# 扩展目录验收（远端索引解析 / 差集 / 版本闸 / 离线回退，自包含）
python3 tests/accept_catalog.py

# 扩展脚手架出包（复制 templates/ext-skeleton/ 后改三处）
cd templates/ext-skeleton && fnpack build
```

## 五、发版

```bash
git tag v0.1.1 && git push origin v0.1.1
```

CI 用 `bekafka/FnFactory/.github/workflows/_build-fpk.yml@v8` 在双架构原生 runner 出 payload，
单 x86 runner 统一 fnpack 打包，上传 Release，最后 `tools/gen-index.py` 写回本仓库 `fnpack.json`。
应用源地址就是本仓库地址。

## 六、不要做的事

- 不要把 bun 二进制塞进 `package/app/`（会把包撑到 150 MB，发版变成大文件下载）
- 不要在 `packaging/build.sh` 里用 `-tags` 或第三方模块（CI 不做 `go mod download`）
- 不要改 `package/config/privilege` 的 `run-as: package`——面板不需要 root，
  需要写 `/usr/local/bin` 的那一步交给平台 `usr-local-linker`
- 不要在日志里打完整 URL 查询串或镜像凭据（`docs/architecture.md` 的日志纪律）
