# 主体 + 扩展：架构与契约

## 一、结论

可以，且不需要任何未公开接口。平台自带的包间依赖字段（`install_dep_apps`）让扩展 fpk 声明
对主体的依赖，主体则在运行期**只读扫描** `/var/apps/*/` 发现扩展。所有判据本机实测
（2026-12-28，x86_64，见第二、七节）。

一条硬约束先说在前面：**主体不能往扩展的目录里写，扩展也不能往主体的目录里写。**
两侧唯一的交接面是「各自 payload 里的文件」。这决定了整个架构的形状。

## 二、平台事实（实测）

| # | 判据 | 实测结果 |
|---|---|---|
| 1 | manifest 有包间依赖字段 | 有：`install_dep_apps`（appcenter 二进制里 `InstallDepApps.ini:"install_dep_apps"`；`appcenter-cli list` 有 `DEPENDENCY APPS` 列） |
| 2 | 已有应用在用 | 4 个：`magpie→bunjs`、`topomap→nodejs_v26`、`fnmedia-ext→trim.media`、`fnmusic-ext→trim.music` |
| 3 | 主体能枚举已装应用并读 manifest | 能。`bunmgr`（uid 957）读 `/var/apps/*/manifest`，读到 33 个应用 |
| 4 | 扩展能复用主体运行时 | 能。exec `/var/apps/bunmgr/target/bin/bun`（shim）→ `1.5.0`；`moo`（uid 982）亦可 |
| 5 | 应用用户同组 | 全部 `gid=901(AppUsers)`；另有 `OfficialAppUsers(902)`、`TrimApiUsers(992)` |
| 6 | **跨应用写 PKGVAR** | **不可依赖**。`/vol2/@appdata/<app>` 是 `drwxrwx--- <app>:<app>`、ACL `group::--- other::---`，别的应用用户连 `ls` 都被拒 |
| 7 | 跨应用读 payload | 能。`/var/apps/<app>/target` → `/vol2/@appcenter/<app>` 是 `drwxrwxr-x`，全局可读 |

第 6 条踩过一次坑：应用在自己 PKGVAR 下 `mkdir` 的子目录会被 trimacl 放宽到
`drwxrwxrwx <app>:AppUsers`，于是「别的应用能写进去」看起来成立——但**父目录的
`drwxrwx---` 拦在前面**，那个放宽只在父目录 ACL 也同时松开时才有意义，属瞬时态，
不可作为架构前提。第 7 条才是稳定的：payload 全局可读，且随 fpk 一起装、升级、删。

## 三、双层模型

"扩展"有两种性质完全不同的东西，混做会把架构做歪。

### A 层：应用扩展（fpk 形态，有进程）

扩展是**独立 fpk 应用**，自带进程、socket、面板页，但**不带 bun 二进制**，运行时向主体借。

```
bunmgr（主体）                                  bunmgr-ext-xxx（扩展）
├── target/bin/bun（shim，全局可执行） ──借用──▶  exec 它，拿到「主体当前选的版本」
├── target/bin/bunmgr（面板）                    target/bin/<ext>（自己的进程）
└── 面板「扩展」页（只读扫描发现）  ◀──发现──     target/extension.json（注册清单）
```

发现靠两条事实源，取并集：

1. `/var/apps/<ext>/manifest` 的 `install_dep_apps` 含 `bunmgr`（平台侧真话，装了就一定在）；
2. `/var/apps/<ext>/target/extension.json`（扩展随 fpk 带进来的注册清单）。

注册与注销天然与包生命周期同源——删 fpk 等于注销，不存在残留注册，也不需要任何回调维护。

### B 层：库扩展（无 fpk、无进程）

扩展只是一组 JS/TS 包，落在主体的 `$TRIM_PKGVAR/lib/<id>/`，被主体的 bun 直接 `import`。
适合算法库、数据源适配器、脚本片段。

```
$TRIM_PKGVAR/lib/<id>/package.json   ← npm 包内容（解包后剥掉 package/ 前缀）
$TRIM_PKGVAR/lib/<id>/meta.json      ← 安装元数据：来源 / sha256 / 时间 / 入口
```

生效点是主体 payload 里的 bun shim：它把 `<var>/lib` 注入 `NODE_PATH`，于是任意脚本里
`import "id"` 直接解析到 `lib/<id>/`，等价于 Python 的 site-packages，零进程零 socket。

**B 层存在的理由**：A 层为装一个小算法库要发一个 fpk、创建进程、占用 socket、在应用中心
多一条待升级条目，成本与收益完全不成比例。

## 四、契约

### 4.1 扩展 fpk 必须提供（A 层）

```
manifest                 # install_dep_apps = bunmgr    ← 关键一行
extension.json           # 放在 app/ 下，最终落到 payload 根
config/privilege         # run-as=package
config/resource          # 自己的资源声明（通常 {}）
cmd/{main,install_callback,uninstall_callback,install_init,upgrade_callback,config_*}
wizard/{install,uninstall}
app/ui/config            # desktop_uidir 入口，gatewaySocket=<id>.sock
app/bin/<id>             # 扩展进程本体
```

脚手架：`templates/ext-skeleton/`，复制后改三处（manifest 的 appname / `app/bin/<id>` 的进程 /
`app/extension.json` 的 id）即可出包。

### 4.2 `extension.json`（注册清单）

```json
{
  "id": "bunmgr-ext-mirror",
  "displayName": "镜像源扩展",
  "version": "0.1.0",
  "apiVersion": 1,
  "requires": { "bunmgr": ">=0.2.0" },
  "bunRange": ">=1.4.0",
  "socket": "bunmgr-ext-mirror.sock",
  "panel": { "title": "镜像源", "url": "/app/bunmgr-ext-mirror/" },
  "provides": ["mirrors"],
  "capabilities": { "runtime": true, "stateFile": true }
}
```

`id` 必须与 `appname` 完全一致（不一致 → `manifest-bad`）。
`apiVersion` 是硬闸：主体只认 `1 ≤ apiVersion ≤ maxApiVersion`（当前 1），超出即
`api-too-new` 并拒绝加载，不做「尽力兼容」。

### 4.3 发现与状态矩阵

主体每次 `/api/extensions` 重扫，不缓存、不轮询、不写任何别人的目录。

| 状态 | 判据 |
|---|---|
| `ready` | 声明依赖 ✓ 清单 ✓ 契约 ✓ socket 在 ✓ 运行时在 ✓ |
| `dep-missing` | payload 里有 `extension.json`，但 manifest 没声明依赖本主体（拿不到运行时） |
| `manifest-missing` | 声明了依赖，但 payload 根没有 `extension.json` |
| `manifest-bad` | 清单不是合法 JSON，或 `id` 与包名不一致 |
| `api-too-new` | 契约版本超出主体支持范围（排在「应用是否存在」之前：这是重装扩展也修不了的死结） |
| `socket-missing` | 清单声明了 socket，但该文件不存在（扩展进程没起来） |
| `runtime-missing` | 主体自己还没装好 bun 运行时 |

归属判据：`install_dep_apps` 非空且不含 `bunmgr` 的应用**一律跳过**——那是别家管理器的孩子，
各家可以撞同名 `extension.json`，按文件名归属会把别人的孩子挂到自己名下。

### 4.4 库扩展清单（B 层）

```json
{
  "id": "is-number",
  "version": "7.0.0",
  "entry": "index.js",
  "description": "...",
  "source": "https://registry.npmmirror.com/is-number/-/is-number-7.0.0.tgz",
  "sha256": "<tarball 摘要>",
  "installedAt": "2026-12-28T18:20:00+08:00"
}
```

库 id 限定 `^[a-z0-9][a-z0-9._-]{0,63}$`。作用域包 `@scope/name` 规范成 `scope__name`
（目录层级不能带 `/`，否则 `NODE_PATH` 下 `import "@scope/name"` 永远解析不到）。
目录名与 `package.json` 的 `name` 不一致时判 `broken`——那不是警告，是直接不能用。

## 五、主体提供的能力

| 能力 | 接口 | 说明 |
|---|---|---|
| 扩展发现 | `GET /api/extensions` | 只读扫 `/var/apps/*/`，返回状态矩阵 |
| **扩展目录** | `GET /api/extensions` 的 `catalog` 段 / `POST ?action=refresh` | 「还能装什么」。平台没有扩展商店（2304 个应用、128 个源里 `install_dep_apps` 出现 0 次），所以目录挂本仓库索引的 `extensions` 段，主体运行期取它并与 `/var/apps` 做差集 |
| 库管理 | `GET/POST /api/lib` | 装（从 registry 或直给 tarball）/ 列 / 删 |
| 运行时借用 | `/var/apps/bunmgr/target/bin/bun` | shim 自己找当前版本，主体换版本扩展不用重启 |
| 面板 | 「扩展」页 | A 层清单 + 扩展目录 + B 层增删 |

目录的四条判据（`backend/catalog.go`）：

1. **只读不写别人的东西**：目录只回答「去哪里能装到」，实际安装仍走应用中心。
2. **离线必须可用**：远端取不到就用 `catalog-cache.json`，缓存也没有就只显示已装——
   空目录不等于故障，`source` 字段（`remote|cache|none`）如实告诉面板这份目录是哪来的。
3. **目录不是真相**：已装与否**只认 `/var/apps`**，目录里的任何 `installed` 标志一概不信。
4. **显示层宽松、安装层严格**：`requires` 认不出的形态判**放行**，宁可让应用中心在装时报错，
   也不要把可能能用的扩展藏掉。反之 `requires` 可解析且不满足时判 `incompatible`。

**不给扩展的能力**（刻意）：不能改主体 `config.json`、不能调用主体的 install 接口、
不能写主体 `runtime/`。扩展只能读运行时、只能写自己的目录。

## 六、扩展侧必须自己做的三件事

1. **借运行时用 shim，不要拼路径**。主体的 PKGVAR 别的应用用户进不去（第二节 #6），
   唯一稳定入口是 `/var/apps/bunmgr/target/bin/bun`。
2. **借不到运行时不能拒绝启动**。主体可能刚装、还在后台下运行时。正确做法是降级：
   面板照常提供，只把依赖运行时的功能标为不可用。
3. **自备卸载意识**。平台没有任何卸载保护（第七节 #2/#4），主体被卸掉后扩展会留在原地，
   运行时借不到、面板入口 404。扩展应在启动时检测主体 shim 是否存在并如实降级。

## 七、依赖语义实测结论（最小 fpk 对照实验）

判据取 `appcenter-cli install-fpk` 的报错文案 `Required application [X] is not installed.`
里的方括号内容——它直接打印平台解析出的应用名，比 `list` 的 `DEPENDENCY APPS` 显示列可靠
（显示列对无效声明一律显示空白，无法区分"没声明"与"声明了但解析失败"）。

| # | 待验 | 实测结论 |
|---|---|---|
| 1 | 多值分隔符 | **只有分号 `;` 有效**。`a;b` → `Required application [a] is not installed.`；`a,b` 与 `a b` → **安装成功，整条声明被静默丢弃，不报任何错** |
| 2 | 有依赖方时能否卸载被依赖方 | **无任何保护**。`Uninstall checking` 只打印一行就继续，`Application [victim] uninstall success`，包目录已删，依赖方的依赖列变成悬空名字 |
| 3 | 依赖未装时 `install-fpk` | **硬失败**，不自动拉依赖。返回码仍是 0，只能靠文案判定 |
| 4 | 生命周期脚本能否阻断卸载 | **不能**。`uninstall_init` 与 `uninstall_callback` 双双 `exit 1`，卸载照样执行完毕 |
| 5 | CLI 卸载为何报「请从 Web UI 卸载」 | **成因是包内有 `wizard/uninstall`**。`appcenter-cli uninstall` 不接受 `-e`（`unknown shorthand flag: 'e'`），喂不进向导参数，于是拒绝执行。把 `/var/apps/<App>/wizard` 临时移开后立刻 `uninstall success`——是**缺参数通道**，不是权限或保护机制 |

### 7.1 由此推出的硬约束

1. **多依赖必须用分号**，禁止逗号/空格。失效是静默的，发布后无从察觉，
   故 `tests/accept.sh` 里有静态检查：`install_dep_apps` 含 `,` 或空格分隔多名即判失败。
2. **卸载保护不存在，只能靠面板告知**。主体不能假设"有扩展在用就不会被卸掉"，
   也不存在任何能在卸载时拦一道的钩子。「扩展」页把每个扩展的注册与应用状态都显示出来，
   让用户在卸载主体前看得见依赖它的东西。
3. **扩展必须自备降级路径**（第六节第 2、3 条）。
4. **发现不许只依赖一个事实源**。注册清单可能因 fpk 重装丢失，`manifest` 可能因手工改动
   与 payload 不一致——两者取并集，缺一侧只标状态，不判注销。
5. **不是每个扩展都需要 `wizard/`**。第 5 条的作用是双向的：带 `wizard/uninstall` 的包
   CLI 卸不掉（只能走 Web UI），自动化流水线与排障都得改成「先移开 wizard 再卸」。
   扩展若没有必须在卸载时询问的东西（多数没有——注册清单随包走，不需要回调注销），
   就别提供 `wizard/uninstall`；要提供，就得接受「CLI 装得上、卸不掉」。

## 八、为什么不做另一种拓扑

| 备选 | 否掉的理由 |
|---|---|
| 扩展全塞进主体 fpk，靠配置开关 | `uninstall_callback` 一次只能撤整包，做不到单扩展卸载；且任一扩展升级都连带重发主体 |
| 扩展做成主体进程内的 Go 插件（`.so`） | Go 插件对版本/编译参数极度敏感，主体一升级全部失效；且没有沙箱，一个崩溃拖垮面板 |
| 扩展纯 JS 跑在主体进程内 | 与 A 层比少了独立进程隔离与独立启停；与 B 层比又多了执行权。只应作为 B 层 |
| 主体 PKGVAR 下共享注册目录 | 跨应用写不可依赖（第二节 #6），父目录 `drwxrwx---` 拦住一切 |
| 自建注册中心 | 平台已有依赖语义与宫格入口，自建一套只会与"应用中心看到什么"分裂 |
