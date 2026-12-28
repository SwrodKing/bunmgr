#!/usr/bin/env bash
# ==============================================================================
# bunmgr · 本地出包（与 FnFactory 的 _build-fpk.yml 等价）
#
#   ARCH=amd64 VERSION=0.1.0 bash build-local.sh
#   ARCH=arm64 VERSION=0.1.0 CHANGELOG="首版" bash build-local.sh
#
# 与 FnDepot/apps/bunjs 的 build-local.sh 的区别：不下载 bun 二进制，
# 只编 Go 面板 + 铺 shim，所以出包是秒级、产物体积几 MB。
# ==============================================================================
set -euo pipefail

ARCH="${ARCH:-amd64}"
VERSION="${VERSION:?VERSION is required (例如 0.1.0)}"
CHANGELOG="${CHANGELOG:-本地构建}"

APP_KEY="bunmgr"

case "$ARCH" in
  amd64) PLATFORM="x86" ;;
  arm64) PLATFORM="arm" ;;
  *) echo "unsupported ARCH=$ARCH（只支持 amd64 / arm64）" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

# 图标是二进制，仓库里只存 base64（tools/icons/*.b64）。
# 打包前必须先还原，否则 fnpack 会因为 app/ui/images 缺失或 ICON.PNG 是文本而报错。
# 幂等：已经是真 PNG 时本脚本什么都不做。
bash "$ROOT/tools/prepare-icons.sh"

WORK="$ROOT/.build"
WS="$WORK/workspace"
APP_DIR="$WS/$APP_KEY"
DIST="$ROOT/dist-fpk"

FNPACK_BIN="${FNPACK_BIN:-}"
if [ -z "$FNPACK_BIN" ]; then
  for c in /usr/local/bin/fnpack /usr/trim/bin/fnpack "$(command -v fnpack || true)"; do
    [ -n "$c" ] && [ -x "$c" ] && { FNPACK_BIN="$c"; break; }
  done
fi
[ -n "$FNPACK_BIN" ] && [ -x "$FNPACK_BIN" ] || {
  echo "找不到 fnpack（用 FNPACK_BIN 指定）" >&2; exit 3; }

log() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

# ── 1. 组装工作区 ─────────────────────────────────────────────────────────────
log "assembling workspace"
rm -rf "$WS"
mkdir -p "$WS"
cp -a "$ROOT/package" "$APP_DIR"
mkdir -p "$APP_DIR/app"

# ── 2. payload（面板 + shim，不含 bun）────────────────────────────────────────
log "producing payload (ARCH=$ARCH VERSION=$VERSION)"
ARCH="$ARCH" PLATFORM="$PLATFORM" VERSION="$VERSION" PAYLOAD_DIR="$APP_DIR/app" \
  bash "$ROOT/packaging/build.sh"

# ── 3. 权限归一：fnpack 直接 exec cmd/*；git 只记 644/755，不归一就在干净检出上翻车 ──
log "normalizing permissions"
chmod 0755 "$APP_DIR"/cmd/* 2>/dev/null || true
chmod 0755 "$APP_DIR/app/bin/"* "$APP_DIR/app/bun-link.sh" 2>/dev/null || true
chmod 0644 "$APP_DIR"/manifest "$APP_DIR"/config/* "$APP_DIR"/wizard/* "$APP_DIR"/ICON*.PNG 2>/dev/null || true
chmod 0644 "$APP_DIR"/app/ui/config "$APP_DIR"/app/ui/images/* 2>/dev/null || true

# ── 4. 渲染 manifest 占位符 ───────────────────────────────────────────────────
log "rendering manifest"
# changelog 不能含换行（manifest 是逐行 key=value），压成单行
CL="$(printf '%s' "$CHANGELOG" | tr '\n' ' ' | sed 's/  */ /g')"
python3 - "$APP_DIR/manifest" "$VERSION" "$PLATFORM" "$CL" <<'PY'
import sys
path, version, platform, changelog = sys.argv[1:5]
text = open(path, encoding="utf-8").read()
text = (text.replace("${VERSION}", version)
            .replace("${PLATFORM}", platform)
            .replace("${CHANGELOG}", changelog))
leftover = [t for t in ("${VERSION}", "${PLATFORM}", "${CHANGELOG}") if t in text]
if leftover:
    print("::error::manifest 仍有未替换占位符: " + ", ".join(leftover), file=sys.stderr)
    raise SystemExit(1)
open(path, "w", encoding="utf-8").write(text)
print(f"✓ manifest: version={version} platform={platform} changelog={changelog!r}")
PY

# ── 5. fnpack build ───────────────────────────────────────────────────────────
log "packing"
cp "$FNPACK_BIN" "$WS/fnpack"
chmod +x "$WS/fnpack"
mkdir -p "$DIST"

# 签名参数按 **fnpack 自身能力** 决定，不按版本号猜。
#
# 两个实测事实：
#   · 本机 fnpack 1.3.3：有 `cert` 子命令，认 `--nosign`
#   · FnFactory 携带的 1.2.3（CI 用的那份）：**没有** `cert` 子命令，也**不认** `--nosign`，
#     直接 `fnpack build <app>` 就是「打包但不签名」（实测产物无 META-INF）
# 按版本号写死会在两个环境之一必然翻车，所以这里探 help 的能力位。
FN_HELP="$("$FNPACK_BIN" build --help 2>&1 || true)"
SIGN_ARGS=()
if [ -n "${FNPACK_KEY:-}" ] && [ -n "${FNPACK_CERT:-}" ]; then
  SIGN_ARGS=(--key "$FNPACK_KEY" --cert "$FNPACK_CERT")
elif printf '%s' "$FN_HELP" | grep -q -- '--nosign' \
     && ! "$FNPACK_BIN" cert status 2>/dev/null | grep -q "Developer certificate is ready"; then
  # 认 --nosign 且本机没有已导入证书 → 显式声明不签名
  SIGN_ARGS=(--nosign)
fi
log "fnpack 签名参数：[${SIGN_ARGS[*]:-（无，按 fnpack 默认）}]"

( cd "$WS" && ./fnpack build "$APP_KEY" "${SIGN_ARGS[@]}" ) | tee "$WORK/fnpack.log"
grep -q 'Packing successfully' "$WORK/fnpack.log" || {
  echo "fnpack 没有报告 Packing successfully" >&2; exit 4; }

FPK="$(find "$WS" -maxdepth 1 -name '*.fpk' -printf '%p\n' | head -1)"
[ -n "$FPK" ] || { echo "fnpack 未产出 .fpk" >&2; exit 5; }

OUT="$DIST/${APP_KEY}-${VERSION}-${PLATFORM}.fpk"
mv -f "$FPK" "$OUT"

log "done"
ls -l "$OUT"
sha256sum "$OUT"
echo
echo "包内 bun 入口检查（应当只有 2 KB 级 shim，不是 150 MB 二进制）："
# fpk 是 **gzip 包的 tar**（不是 zip）：外层 tar 里含 manifest/cmd/config/wizard/ICON*.PNG
# 与一个 app.tgz，payload 全在 app.tgz 里。用 zipfile 打开必然 BadZipFile——
# 这个坑在本项目里踩过一次，判据写着，别再退回去。
python3 - "$OUT" <<'PY'
import sys, tarfile, io
with tarfile.open(sys.argv[1], "r:gz") as outer:
    names = outer.getnames()
    if "app.tgz" not in names:
        print("  !! 外层没有 app.tgz，包不完整"); raise SystemExit(1)
    inner = outer.extractfile("app.tgz").read()
with tarfile.open(fileobj=io.BytesIO(inner), mode="r:gz") as app:
    hits = 0
    for m in app.getmembers():
        # 成员名相对 payload 根，形如 "bin/bun"（**没有**前导目录），
        # 所以 endswith("/bin/bun") 匹配不到它自己——判据要按「路径尾部两段」比。
        if m.name.lstrip("./") in ("bin/bun", "bin/bunx"):
            print(f"  {m.size:>9}  {m.name}")
            hits += 1
            # 判据：必须是几十 KB 以内的脚本；150 MB 说明又把真二进制塞回包里了
            if m.size > 64 * 1024:
                print(f"  !! {m.name} 有 {m.size} 字节，像是真二进制，不是 shim"); raise SystemExit(1)
    if hits != 2:
        print(f"  !! 期望 2 个入口（bun/bunx），实际 {hits}"); raise SystemExit(1)
print("  ✓ 两个入口都是 shim，payload 不含 bun 二进制")
PY
