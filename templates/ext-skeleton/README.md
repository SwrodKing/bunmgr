# bunmgr 扩展示例（A 层）

主体 + 扩展架构里**扩展侧**的最小骨架。复制本目录后改三处即可出包。

## 三处必改

| 位置 | 改什么 |
|---|---|
| `manifest` | `appname`（须等于目录里的扩展 id）、`display_name`、`desc` |
| `app/bin/bunmgr-ext-skeleton` | 换成你的扩展进程（任何能监听 unix socket 的程序）；文件名也要跟着 `appname` 改 |
| `app/extension.json` | 注册清单，`id` **必须与 appname 完全一致**，否则主体判 `manifest-bad` |

其余（`config/privilege`、`config/resource`、`cmd/*`、`wizard/*`、`app/ui/config`）按需调整，不做也能装。

> **`wizard/uninstall` 是有代价的**：包内一旦有它，`appcenter-cli uninstall` 会拒绝执行
> （报 `please uninstall it from Web UI`，且 `uninstall` 子命令不接受 `-e`，喂不进向导参数），
> 只能从面板卸。实测把 `/var/apps/<App>/wizard` 临时移开后立刻卸载成功。
> 扩展的注册清单随包走，卸载不需要任何回调注销，所以**绝大多数扩展不需要 `wizard/uninstall`**——
> 校本骨架默认不带它。确实要在卸载时询问什么，再加 `wizard/uninstall`。

## 出包

```bash
cd <你的扩展目录>
/usr/trim/bin/fnpack build          # 需要开发者证书；root 下会报 Developer certificate is not configured
```

## 契约要点（全部实测，2026-12-28）

1. **`install_dep_apps = bunmgr`** —— 声明依赖主体。应用中心保证「先装主体」，
   依赖未装时 `install-fpk` **硬失败**（`Required application [bunmgr] is not installed.`），
   不会自动去拉。
2. **多依赖只能用分号**：`a;b`。写成逗号 `a,b` 或空格 `a b` 时平台**静默丢弃整条声明**——
   装成功、依赖列为空、不报任何错。`tests/accept.sh` 里有静态检查兜住这个坑。
3. **平台没有卸载保护**。主体被卸掉时扩展不会被告知，也没有任何拦截。扩展必须自己
   在启动时检查主体 shim 是否可执行，不可用就降级运行而不是崩溃。
4. **不要往主体的 `$TRIM_PKGVAR` 写任何东西**。`/var/apps/bunmgr/var` 是
   `drwxrwx--- bunmgr:bunmgr`、ACL `group::--- other::---`，别的应用用户连 `ls` 都被拒。
   注册清单放在**自己 payload 根**（随 fpk 装/升级/删），主体只读扫描。
5. **借运行时的唯一稳定入口**是 `/var/apps/bunmgr/target/bin/bun`（那个 shim）。
   它每次转发到主体当前选中的版本，所以主体换版本、扩展不用重启。
   不要去直连 `/var/apps/bunmgr/var/runtime/current`——父目录权限进不去。

## 主体侧怎么看见你

主体每次打开「扩展」页都会重扫 `/var/apps/*/`，读两个文件：

- `/var/apps/<id>/manifest` 的 `install_dep_apps`（是否声明依赖主体）
- `/var/apps/<id>/target/extension.json`（注册清单）

状态判定顺序（先硬后软）：

| state | 含义 |
|---|---|
| `dep-missing` | payload 里有 `extension.json`，但 manifest 没声明依赖主体 |
| `manifest-missing` | 声明了依赖，但 payload 根没有 `extension.json` |
| `manifest-bad` | JSON 不合法，或 `id` 与包名不一致 |
| `api-too-new` | `apiVersion` 超出主体支持范围（当前上限 1） |
| `socket-missing` | 声明了 socket，但那个文件不是活的 unix socket |
| `runtime-missing` | 主体还没装好 bun 运行时 |
| `ready` | 以上都过 |

`dep-missing` 和 `manifest-missing` 都是**装上了但主体认不出来**，改完重装即可，不需要重启主体。

## `extension.json` 字段

```json
{
  "id": "与 appname 一致",
  "displayName": "面板显示名",
  "version": "0.1.0",
  "apiVersion": 1,
  "requires": { "bunmgr": ">=0.2.0" },
  "bunRange": ">=1.4.0",
  "socket": "xxx.sock",
  "panel": { "title": "面板标题", "url": "/app/<你的appname>/" },
  "provides": ["能力标识"],
  "capabilities": { "runtime": true, "stateFile": true }
}
```

`apiVersion` 是硬闸：主体只加载自己认识的版本，不认识的标红不加载，不做尽力兼容。

完整架构与实测数据见仓库 `docs/extensions.md`。
