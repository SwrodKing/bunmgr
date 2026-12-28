# fnOS 应用升级通道实测（2026-12-28，本机 x86_64）

本文件记录「升级一个已安装的 fpk」这件事在本机上的真实行为。三条命令都试过，
结论不是推测，是逐条跑出来的。

## 一、结论表

| 通道 | 命令 | 对已装应用的效果 | 判定 |
|---|---|---|---|
| 装 fpk | `appcenter-cli install-fpk <fpk> -e <env>` | 打印 `Application [bunmgr] is installed.`，**版本不变** | 无升级语义，不能用来升级 |
| 装本地目录 | `appcenter-cli install-local -d <dir> -e <env>` | 先 `uninstall success` 再安装，随后失败 `code 10237` | 会**先卸载**，把 `@appdata` 一起清掉，不能用来升级 |
| 面板 / 应用中心「更新」 | Web UI（或 moo 触发的官方通道） | 走平台 `update` 流程，保留 `@appdata` | 唯一正确的升级通道 |

## 二、`install-fpk` 为什么不能升级

它只判断「这个 appname 装了没有」，装了就直接返回，不比对版本，也不调用 upgrade 钩子。
实测：

```
$ appcenter-cli install-fpk bunmgr-0.1.1-x86.fpk -e bunmgr.env
[Info]Application [bunmgr] is installed.
# 之后 appcenter-cli list 仍是 0.1.0，payload 自报 0.1.0
```

这也是为什么 Moo 之类的第三方管理器对社区源**不能**简单用 `install-fpk` 做更新——
它会得到一个「成功」的返回码，但什么都没变。真正的更新语义在官方 `update` 通道里。

## 三、`install-local` 的破坏性（重要）

`appcenter-cli install-local` 的帮助里写着 `-v ... (ignored during upgrades)`，
看起来支持升级；实测它是 **uninstall + install**：

```
[Info]Application [bunmgr] uninstall success
[Info]Installation in progress with .../bunmgr.env
...
[Error]Something wrong with appcenter: code 10237
```

后果有两个，都在本机复现过：

1. **`$TRIM_PKGVAR` 被清空** —— `@appdata/bunmgr/runtime`（当时 102 MB 的 bun 运行时）
   整个消失。也就是说：走这条路「升级」，用户的运行时每次都白下一遍。
2. **`/usr/local/bin/{bun,bunx}` 被删掉** —— 卸载逻辑撤掉入口后，安装阶段失败，
   入口就悬空了。实测时 `bun` 命令一度在整个系统上不可用，只能手工用
   `TRIM_APPDEST=... TRIM_PKGVAR=... bash bun-link.sh ensure` 接回来。

推论（写进设计约束）：**任何自动化流程都不得调用 `install-local` 做升级**。

## 四、本项目的自保措施

因为「平台升级会不会保留 `@appdata`」不由我们控制，运行时不能只靠一条路径活下来：

1. 运行时放 `$TRIM_PKGVAR/runtime/versions/<ver>`，与 payload 解耦；
2. `install_callback` / `cmd/main` 启动时会检查 `runtime/current` 是否可用，
   不可用就后台补一次下载（`bunmgr ensure-runtime`）——实测重装后 10 秒内自动补齐 1.5.0；
3. 命令入口走 shim，shim 里带 `runtime-root` 指针文件，payload 换了只需重写指针；
4. 卸载向导默认 `keep`，只有用户显式选 `purge` 才删运行时。

第 2 条的实际日志（0.1.1 重装后）：

```
2026-12-28 14:30:16 - 运行时尚未安装，后台启动自动下载（进度见面板「版本」页）
2026-12-28 14:30:42 - 运行时已安装：1.5.0
```

## 五、`usr-local-linker` 与接管记录的时序

安装时要「记下 `/usr/local/bin/bun` 原来指向谁」（多半是 FnDepot 的 `bunjs`），
否则卸载后无法还原。时序实测：

1. `install_callback` 以包用户身份运行 —— **没有** `/usr/local/bin` 写权限，但**看得见**旧链接；
2. 平台 `usr-local-linker` 在安装收尾时才覆盖链接。

所以记录只能写在 `install_callback` 里（第 1 步），错过这个窗口原指向就永久丢失。
0.1.0 就是因为没做这一步，卸载后 `bun` 悬空；0.1.1 补上后实测：

```
[install] 接管记录：/usr/local/bin/bun 原指向 /var/apps/bunjs/target/bin/bun
[uninstall] 已移除命令入口 /usr/local/bin/bun（原指向 /var/apps/bunmgr/target/bin/bun）
[uninstall] 已还原被接管的命令入口：/usr/local/bin/bun → /var/apps/bunjs/target/bin/bun
```
