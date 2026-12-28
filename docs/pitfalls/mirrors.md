# 镜像实测与踩坑

全部数据来自本机（fnOS，x86_64）2026-12-28 实测。

## 一、可用性

| 镜像 | 探测结果 | 结论 |
|---|---|---|
| `registry.npmmirror.com/-/binary/bun/bun-v{version}/` | 200；`SHASUMS256.txt` 与 GitHub 上游**逐字节一致** | 可作校验源，不只是下载源 |
| `registry.npmmirror.com/@oven/bun-linux-x64` | 200；1455 个版本含 canary | 版本枚举首选（一次请求拿全量） |
| `github.com/oven-sh/bun/releases/download/bun-v{version}/` | 200 | 正源；未认证 API 限 60 次/小时 |
| `ghproxy.net/https://github.com/...` | 200 / 206 | 可用，但慢：80 MB 用 932 s |
| `gh-proxy.com/https://github.com/...` | HEAD 时 TLS 握手超时（`net/http: TLS handshake timeout`） | 间歇可用，优先级排后 |
| `ghfast.top/https://github.com/...` | 连接失败；DNS `no such host` | 默认停用，留档 |

npm 包名不是 `@oven/bun-linux-{arch}` 一律 404 —— 上游是按架构拆开的子包：`@oven/bun-linux-x64` / `@oven/bun-linux-aarch64`。用 `@oven/bun`（主包）拿不到二进制。

## 二、tgz 与 zip 是同一个二进制

```
官方 zip 解出      : 323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63  (159201928 B)
npmmirror npm tgz  : 323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63  (159201928 B)
```

这条实测把 tgz 从「独立兜底源」提升为「交叉校验源」：两条通道互为摘要对照，任一镜像被投毒都会被拦下。

tgz 内路径固定为 `package/bin/bun`，不用遍历。

## 三、压缩包大小 ≠ 二进制大小

| 版本 | zip | npm tgz | 解包后二进制 |
|---|---|---|---|
| 1.4.5 | 51336055 | — | 159201928 |
| 1.5.0 | 79855488 | 80756368 | 159201928 |

所以 `state.json` 的 `size` 一律记**二进制落盘字节**，压缩包大小只进任务日志。混用会让面板显示与 `ls -l` 对不上（早期版本踩过）。

## 四、占位符校验不能省

自定义镜像的地址模板若不含 `{version}`，同一 URL 会永远返回同一个文件；面板把「缺 `{version}`」判为配置错误并拒绝保存。这条校验在验收 T3 里直接挡下过一次写错模板的操作。

## 五、国内网络下的两个反直觉点

1. **GitHub 直连有时比反代快**：ghproxy.net 932 s 传完 80 MB，而 npmmirror 同尺寸 4 s。所以默认优先级是 npmmirror 在前、反代在后。
2. **反代对 HEAD 不友好**：`gh-proxy.com` HEAD 超时，但 GET 可能正常。连通性测试用 HEAD + `Range: bytes=0-0` 双探，两者都失败才判不可达。

## 六、校验策略不做妥协

- 取不到任何 `SHASUMS256.txt` → **拒绝安装**，不退回「相信下载内容」。
- 多个校验源互相矛盾 → **拒绝安装**，不取「第一个能用的」。
- tgz 通道没有 `SHASUMS256.txt`，改用 registry 的 `dist.shasum` / `dist.integrity`；registry 不可达时该通道只做传输完整性检查，日志里明写，不假装已校验。
