# bunmgr 架构

## 一、一句话

fpk 里只有**面板**（Go 静态二进制 ~8 MB）与**两个转发 shim**（各 ~2 KB）；bun 二进制躺在 `$TRIM_PKGVAR/runtime/versions/<ver>`，由面板下载、校验、原子切换。因此「面板自更新 bun」与「fpk 升级面板」是两条正交路径。

## 二、为什么不用「整包带 bun」

参考实现 `bekafka/FnDepot/apps/bunjs` 在打包时下载官方 zip，把 150 MB 二进制塞进 `app/bin`。后果：

| 项 | 整包带 bun | 本方案 |
|---|---|---|
| 每次发版的下载量 | 80 MB（压缩）+ 解包 150 MB | ~3.4 MB |
| 换 bun 版本 | 重打 fpk、重装应用、应用目录整体替换 | 面板点一下，`ln -sfn` 换软链 |
| bun 版本与应用版本 | 绑死 | 独立 |
| 镜像/断网重试 | 只能重装 | 面板内换源重试 |

判断依据是「变更频率不同，生命周期就该分开」：bun 每两周一版，面板一年几个版本。

## 三、目录与数据流

```
fpk (3.4 MB)
├── app/bin/bunmgr        Go 面板（CGO_ENABLED=0，无 glibc 依赖）
├── app/bin/bun           shim → runtime/current/bin/bun（exec -a 保 argv0）
├── app/bin/bunx          同源 shim，靠 argv0 走 bun x
├── app/bun-link.sh       接管/还原 /usr/local/bin 的助手
├── app/ui/               桌面入口（manifest desktop_uidir=ui → payload 根）
└── cmd/, config/, wizard/ 生命周期与网关声明
        ↓ 应用启动
$TRIM_PKGVAR(= /vol2/@appdata/bunmgr)
├── runtime/versions/<ver>/bin/bun
├── runtime/current -> versions/<ver>
├── state.json            当前/上一版/来源镜像/sha256/切换时间
├── config.json           镜像清单、保留策略、代理
└── logs/update.log       下载/校验/切换记录

/usr/local/bin/bun  -> /var/apps/bunmgr/target/bin/bun（shim）
```

请求链路：桌面入口 → 飞牛网关 → unix socket `$TRIM_APPDEST/app.sock` → Go 面板。**不监听任何 TCP 端口**（`checkport=false`，不写 `service_port`），零暴露面。

## 四、关键决策与判据

| 决策 | 取值 | 判据 |
|---|---|---|
| appname | `bunmgr`（不是 `bunjs`） | 与 FnDepot 源的 `bunjs` 并存时同名会在应用中心形成双源冲突；两个包都声明 `usr-local-linker: bin/bun`，同名会让接管顺序不可控 |
| 入口用脚本 shim | bash `exec -a` 转发 | 实测平台 `usr-local-linker` 不校验 ELF：本机 `bunjs` 的 `bin/bunx` 就是 337 字节 shell 脚本，被正常挂到 `/usr/local/bin/bunx` 并能跑；`/usr/local/bin` 下 `exiftool` 还是 perl 脚本 |
| 不用 C 转发器 | — | 脚本已被验证可行，多一个编译目标无收益 |
| 运行时落 `TRIM_PKGVAR` | 不是 payload 目录 | payload 在 fpk 升级时被整体替换；`TRIM_PKGVAR` 属应用用户可写且跨版本保留，`readlink` 与 `stat` 实测均正常 |
| 切换用软链 rename | `Symlink(tmp)+Rename` | 同目录 rename 是原子的：要么旧版本，要么新版本，不会出现 current 指向半个版本 |
| 双源交叉校验 | 全部可达校验源必须同摘要 | 单源校验只能防传输损坏，防不住镜像被换；tgz 与 zip 两条通道解出的二进制 sha256 实测逐字节相同（`323303f7…`），互为交叉源才成立 |
| 面板跑在包用户 | `run-as: package` | 面板只写 `TRIM_PKGVAR`，不需要 root；`/usr/local/bin` 的写入交给 install/upgrade 回调与平台 linker |
| 版本列表走 registry | npmmirror registry 全量，GitHub Releases 兜底 | registry 一次请求拿到全部 1455 个版本（含 canary），GitHub 未认证限 60 次/小时且国内常不可达 |
| `install_callback` 不下载 | 启动时后台 `ensure-runtime` | 平台对 install_callback 有时间上限，同步跑 80 MB 下载会把成功安装判成失败；面板启动已返回，后台补装不阻塞桌面打开 |

## 五、命令入口的三层

1. **payload 固定文件** `app/bin/bun`（shim）— 平台 `usr-local-linker` 只认这个
2. **`/usr/local/bin/bun`** — 平台建立的软链，指向 1
3. **`runtime/current/bin/bun`** — 真二进制，由面板换

shim 找运行时的两条线索：`app/runtime-root` 指针文件（install/upgrade 写入），退路是 `/var/apps/bunmgr/var/runtime`。都找不到时打印指引并以 **127** 退出（shell 语义的「命令不可用」），不静默成功。

`argv[0]` 必须原样传递：bun 靠它判断自己是否被当作 `bunx` 调用。故必须 `exec -a`（bash 内建），不能用 `sh`。

## 六、校验链（三层）

| 层 | 内容 | 失败后果 |
|---|---|---|
| 1. 压缩包完整性 | zip：所有可达 `SHASUMS256.txt` 必须同摘要；tgz：registry 的 `shasum` / SRI | 拒绝安装 |
| 2. 解包 | zip 取 `bun-linux-<plat>/bun`；tgz 固定取 `package/bin/bun` | 拒绝安装 |
| 3. 身份确认 | ELF `e_machine`（x64 `0x3e` / arm64 `0xb7`）+ 真跑 `--version` 必须等于目标版本 | 拒绝安装 |

第 3 层同时挡住两类静默错误：manifest 架构写错、上游重传换了二进制。

## 七、任务模型

长任务（check/install）在 goroutine 里跑，`GET /api/job?id=` 轮询；进度按下载字节算，最近 400 行日志挂在任务上。同类任务并发启动被拒（返 409），面板连点不会跑出两份下载。

任务只活在进程内：进程重启后列表清空。要紧状态全在 `state.json` 与磁盘目录，进程重启不丢。

## 八、升级边界

| 操作 | 换什么 | 不动什么 |
|---|---|---|
| 面板自更新 bun | `runtime/versions/*` + `current` | payload、命令链接 |
| fpk 升级 | payload（面板/shim/manifest/ui） | `runtime/`、`config.json`、`state.json` |
| 卸载（keep） | 撤命令入口 | `runtime/` |
| 卸载（purge） | 撤命令入口 | 全清 |

`upgrade_callback` 会 `kill -TERM` 旧面板进程，交给平台按新 payload 重新拉起；运行时一行不碰。

## 九、验收判据

静态（`tests/accept.sh`，无需联网）：

| # | 判据 | 通过条件 |
|---|---|---|
| 1 | `fnpack build` | 退出 0 且日志含 `Packing successfully` |
| 2 | 包内无 bun 二进制 | `bin/bun` < 4 KB（shim），`app.tgz` 内无 >10 MB 文件 |
| 3 | 架构同源 | manifest `platform` 与面板二进制 `e_machine` 对应 |
| 4 | 空壳行为 | 无运行时时 shim 打印指引、退出码 127 |
| 5 | 面板拉起 | 指向 socket 的 `GET /api/state` 返回 200 且 `runtimeReady=false` |
| 6 | 前端可达 | `GET /` 返回 200 且 body 里出现 `/api/` |
| 7 | 自检接口 | `/api/selfcheck` 给出逐项判断，未通过项带原因 |

运行时（`--full`，真实联网）：

| # | 判据 | 实测结果 |
|---|---|---|
| T1 | 镜像回落：只留 ghproxy.net 一条仍能装成 | PASS（1.4.5，932 s，校验 2 源一 致后切换） |
| T2 | 回滚：两版二进制 sha256 各自不变 | PASS（1.5.0 ↔ 1.4.5） |
| T3a | 假资产 + 上游真清单 → 拒绝 | PASS（`sha256 不符`，`current` 不变，版本目录未创建） |
| T3b | 假资产 + 投毒清单 → 拒绝 | PASS（`校验源互相矛盾`） |
| T4 | `bun`/`bunx --version` 与 current 一致 | PASS（1.5.0 / 1.5.0 / 1.5.0） |
