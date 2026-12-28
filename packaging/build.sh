#!/usr/bin/env bash
# ==============================================================================
# bunmgr · payload 生产线（由 FnFactory 的 _build-fpk.yml 或本地 build-local.sh 调用）
#
# 与 FnDepot/apps/bunjs 的 build.sh 的最大差别：**不下载 bun**。
#   bunjs  : 打包时下 80 MB zip → 解出 150 MB 二进制塞进 app/bin
#   bunmgr : 只编面板（Go 静态，~8 MB）+ 铺两个 shim（各 ~2 KB）
#
# 因此每次发版 fpk 只有几 MB，而 bun 运行时的更新完全交给面板——
# 换版本不重装应用，这是本项目的核心设计。
#
# 输入（CI 与本脚本同契约）：
#   ARCH        amd64 | arm64
#   PLATFORM    x86 | arm          （只影响 manifest，由调用方渲染）
#   VERSION     包版本（注入 -X main.buildVersion）
#   PAYLOAD_DIR 产物目录，本脚本把 app/ 的内容直接铺到这里
# ==============================================================================
set -euo pipefail

ARCH="${ARCH:?ARCH is required (amd64|arm64)}"
VERSION="${VERSION:?VERSION is required}"
PAYLOAD_DIR="${PAYLOAD_DIR:?PAYLOAD_DIR is required}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

case "$ARCH" in
  amd64) GOARCH_TARGET=amd64; ELF_WANT=3e00 ;;
  arm64) GOARCH_TARGET=arm64; ELF_WANT=b700 ;;
  *) echo "unsupported ARCH=$ARCH" >&2; exit 2 ;;
esac

log() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

GO="${GO:-}"
if [ -z "$GO" ]; then
  for c in /usr/local/bin/go /usr/lib/go/bin/go "$(command -v go || true)"; do
    [ -n "$c" ] && [ -x "$c" ] && { GO="$c"; break; }
  done
fi
[ -n "$GO" ] && [ -x "$GO" ] || { echo "找不到 go 工具链" >&2; exit 3; }
"$GO" version

# ── 1. 编译面板（纯静态：CGO_ENABLED=0，无 glibc 依赖，check-glibc.sh 恒过）──────
log "building bunmgr ($GOARCH_TARGET) version=$VERSION"
mkdir -p "$PAYLOAD_DIR/bin"
OUT="$PAYLOAD_DIR/bin/bunmgr"

( cd "$ROOT/backend" && \
  GOOS=linux GOARCH="$GOARCH_TARGET" CGO_ENABLED=0 \
  GOCACHE="${GOCACHE:-/tmp/gocache-bunmgr}" GOPATH="${GOPATH:-/tmp/gopath-bunmgr}" \
  GOFLAGS=-buildvcs=false \
  "$GO" build -trimpath -ldflags "-s -w -X main.buildVersion=${VERSION}" -o "$OUT" . )
chmod 0755 "$OUT"

# 架构回验：manifest 的 platform 与二进制 e_machine 必须同源，
# 错包在安装时不会报错，只在 exec 时炸——所以在这里堵住。
ELF_MACHINE="$(od -An -tx1 -j18 -N2 "$OUT" | tr -d ' \n')"
if [ "$ELF_MACHINE" != "$ELF_WANT" ]; then
  echo "二进制架构不符：期望 $ELF_WANT（$GOARCH_TARGET），实际 0x$ELF_MACHINE" >&2
  exit 4
fi
log "elf e_machine=0x$ELF_MACHINE OK"

# ── 2. 铺两个 shim 与入口助手（内容已在 package/app 下，直接拷）────────────────
log "installing shims"
install -m 0755 "$ROOT/package/app/bin/bun"     "$PAYLOAD_DIR/bin/bun"
install -m 0755 "$ROOT/package/app/bin/bunx"    "$PAYLOAD_DIR/bin/bunx"
install -m 0755 "$ROOT/package/app/bun-link.sh" "$PAYLOAD_DIR/bun-link.sh"

# ── 2.5 桌面入口 ui/：必须在 payload 根（= $PAYLOAD_DIR/ui），不是包模板根 ─────
# manifest 的 desktop_uidir=ui 是相对 **payload 根** 解析的，fnpack 打包时会去
# <workspace>/<appname>/app/ui 找；放错层会直接打包失败（lstat app/ui: no such file）。
# 判据来自本机已装的 moo / Terminal / FnComponent：三者的 ui/ 都在 /vol2/@appcenter/<app>/ui。
log "installing desktop entry (ui/)"
install -d "$PAYLOAD_DIR/ui/images"
install -m 0644 "$ROOT/package/app/ui/config" "$PAYLOAD_DIR/ui/config"
install -m 0644 "$ROOT/package/app/ui/images/icon_64.png"  "$PAYLOAD_DIR/ui/images/icon_64.png"
install -m 0644 "$ROOT/package/app/ui/images/icon_256.png" "$PAYLOAD_DIR/ui/images/icon_256.png"

# ── 3. 自检：产物齐全且能执行（CI 上只会跑 --version / version，不碰运行时）────
#
# 交叉编译时**不能**直接执行目标架构的二进制：x86 宿主上跑 arm64 产物会报
# 「cannot execute binary file: Exec format error」，把一次本来成功的构建判成失败。
# 判据是「宿主架构 == 目标架构」而不是「有没有 qemu」——CI 的 build job 也是原生
# runner，两条路径行为一致，不引入额外依赖。
HOST_ARCH="$(uname -m)"
case "$GOARCH_TARGET:$HOST_ARCH" in
  amd64:x86_64|arm64:aarch64|arm64:arm64)
    PANEL_VER="$("$OUT" version)"
    [ "$PANEL_VER" = "$VERSION" ] || {
      echo "面板自报版本 $PANEL_VER != $VERSION" >&2; exit 5; }
    log "panel self-check OK (executed): $PANEL_VER"
    ;;
  *)
    # 跨架构：从二进制里找注入的版本串，证明 -ldflags 真的生效了。
    # 只查字符串不改判据强度——「能否在本机执行」本就不该在异架构上要求。
    if ! grep -aqF -- "$VERSION" "$OUT"; then
      echo "跨架构自检失败：二进制里找不到版本串 $VERSION（-ldflags 未生效？）" >&2
      exit 5
    fi
    log "panel self-check OK (cross $GOARCH_TARGET on $HOST_ARCH): version string present"
    ;;
esac

for f in "$PAYLOAD_DIR/bin/bun" "$PAYLOAD_DIR/bin/bunx"; do
  # shim 在无运行时时必须给出指引并以非 0 退出——这就是「空壳装好但未下载」的预期行为，
  # 所以这里只验证它能被 bash 解析并走到那条分支，不要求退出码为 0。
  bash -n "$f" || { echo "shim 语法错误：$f" >&2; exit 6; }
done

log "payload ready: $(du -sh "$PAYLOAD_DIR" | awk '{print $1}')"
find "$PAYLOAD_DIR" -type f -printf '%10s  %p\n' | sed "s|$PAYLOAD_DIR|app|"
