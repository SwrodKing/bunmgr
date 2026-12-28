# fnOS 打包踩坑

## 一、`desktop_uidir=ui` 是相对 payload 根，不是包模板根

第一次 `fnpack build` 直接失败：

```
Packing failed. Compress /tmp/fnpack.build-xxx/app.tgz file error :
  lstat /tmp/fnpack.build-xxx/app/ui: no such file or directory
```

原因是把 `ui/` 放在了包模板根（`package/ui`），而 `desktop_uidir=ui` 解析的是 **payload 根**（`<workspace>/<appname>/app/ui`）。

判据来自本机三个已装应用，`ui/` 全部位于 payload 根：

```
/vol2/@appcenter/moo/ui          ← payload 根（moo 的 payload 根就是 @appcenter/moo）
/vol2/@appcenter/Terminal/ui
/vol2/@appcenter/FnComponent/ui
```

正确布局：

```
package/                     ← 包模板根（manifest/cmd/config/wizard/ICON）
package/app/                 ← payload 根
package/app/bin/bunmgr
package/app/bin/bun
package/app/ui/config
package/app/ui/images/icon_64.png
```

## 二、`config/resource` 里的路径同样相对 payload 根

`{"usr-local-linker": {"bin": ["bin/bun", "bin/bunx"]}}` 指的是 `app/bin/bun`，不是 `package/bin/bun`。

## 三、`fnpack` 会静默丢东西

`fnpack build <dir>` 只把 `app/` 打进包，包根多出来的内容不报错、不告警地丢掉。所以任何要进 payload 的文件必须放 `app/` 下，否则「本地看着有、装完找不到」。

另：`.fpk` 是 **gzip 包着的 tar**，不是 zip。用 `zipfile` 去读会报 `BadZipFile`：

```bash
tar xzf bunmgr-0.1.0-x86.fpk -O ./app.tgz | tar tz   # 看 payload 清单
tar xzf bunmgr-0.1.0-x86.fpk -O ./manifest           # 看渲染后的 manifest
```

## 四、权限位必须由打包脚本归一

fnpack 安装时直接 `exec cmd/*`，权限不对就起不来。git 只记录 644/755 两档，本地 `chmod +x` 若未被跟踪，干净检出上会变 644。故 `build-local.sh` 与 `packaging/build.sh` 都在打包副本上强制 `chmod 0755`，不依赖检出环境。

## 五、`manifest` 的 changelog 不能带换行

manifest 是逐行 `key=value`，多行 changelog 会把后面的行解析坏。渲染时压成单行（`tr '\n' ' '`）。

## 六、Go 侧别名与需求

- 面板必须 `CGO_ENABLED=0`：本机 fnOS 已装应用里用 CGO 的都得跟着 glibc 版本走，静态编译后 `check-glibc.sh` 恒过。
- 二进制架构回验不能省：`od -An -tx1 -j18 -N2` 读 ELF `e_machine`（x64 `3e00` / arm64 `b700`），与 manifest `platform` 对齐。错包安装时不报错，只在 `exec` 时炸。
