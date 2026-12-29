#!/bin/bash
# ==============================================================================
# bunmgr 就地替换 payload（root 执行）—— 已装实例升级的免面板通道
#
#   sudo bash tools/payload-upgrade.sh <新版本号> [fpk 路径]
#
# 例：sudo bash tools/payload-upgrade.sh 0.3.0
#     默认从 dist-fpk/bunmgr-<ver>-<arch>.fpk 取包；也可显式给路径。
#
# 为什么不用平台通道：三条都实测过（见 docs/pitfalls/upgrade-channel.md）
#   · 面板 / 应用中心「更新」(update/task)：唯一正确通道，但要面板会话 cookie；
#   · appcenter-cli install-fpk：对已装应用静默空转（版本不变、钩子不跑、返回 0）；
#   · appcenter-cli install-local：先 uninstall 再 install，$TRIM_PKGVAR 整目录被清
#     （150 MB 运行时归零、接管记录被删）——实测破坏性，自动化流程禁调。
#
# 本脚本只换 payload 里的文件，runtime/versions、state.json、config.json、
# preserved-usr-local-bin-* 全在原处不动。代价是应用中心的版本记录不变（它记的是
# 安装时那份 manifest），面板自报版本会如实变成新版本——两者不一致是这条通道的已知边界。
#
# trimacl 会把 /vol2/@appcenter/** 下的文件抹成 0666（连 root 都 exec 不了），
# 所以顺序必须是：install(复制) → chown 属主 → chmod 0755 → chown 0 交回平台。
# ==============================================================================
set -u

VERSION="${1:-}"
FPK="${2:-}"

AC=/usr/trim/bin/appcenter-cli
APPNAME=bunmgr
APPDIR=/var/apps/$APPNAME/target          # 平台固定软链，不写死 @appcenter 的真实卷
BACKUP_ROOT=/var/apps/$APPNAME/var/payload-backup
LOG=/var/apps/$APPNAME/var/upgrade.log

say() { printf '%s %s\n' "$(date '+%F %T')" "$*" | tee -a "$LOG"; }

die() { say "FATAL $*"; exit 1; }

[ -n "$VERSION" ] || die "用法：$0 <新版本号> [fpk 路径]"

# ── 0. 定位 fpk 并解出 payload ─────────────────────────────────────────────────
ARCH=$(uname -m | sed 's/x86_64/x86/;s/aarch64/arm/')
if [ -z "$FPK" ]; then
  ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  FPK="$ROOT/dist-fpk/$APPNAME-$VERSION-$ARCH.fpk"
fi
[ -f "$FPK" ] || die "找不到 fpk：$FPK（先出包，或显式给路径）"

WORK=$(mktemp -d /tmp/$APPNAME-upgrade.XXXXXX) || die "建临时目录失败"
trap 'rm -rf "$WORK"' EXIT

tar -xzf "$FPK" -C "$WORK" app.tgz 2>/dev/null || die "$FPK 里没有 app.tgz（不是 fpk？）"
mkdir -p "$WORK/app"
tar -xzf "$WORK/app.tgz" -C "$WORK/app" || die "解 app.tgz 失败"
NEW="$WORK/app"

[ -x "$NEW/bin/$APPNAME" ] || die "新 payload 缺 bin/$APPNAME"
NEWVER="$("$NEW/bin/$APPNAME" version 2>/dev/null)"
say "目标版本：$NEWVER（来自 $(basename "$FPK")）"
[ "$NEWVER" = "$VERSION" ] || die "payload 自报 $NEWVER，与要求的 $VERSION 不符（包拿错了？）"

# ── 1. 停应用 ─────────────────────────────────────────────────────────────────
say "停止 $APPNAME"
"$AC" stop "$APPNAME" >>"$LOG" 2>&1
sleep 2
for _ in $(seq 1 15); do
  pgrep -f "$APPDIR/bin/$APPNAME" >/dev/null || break
  sleep 1
done
if pgrep -f "$APPDIR/bin/$APPNAME" >/dev/null; then
  say "WARN 进程仍在，强制结束"
  pkill -TERM -f "$APPDIR/bin/$APPNAME" 2>/dev/null
  sleep 2
  pkill -KILL -f "$APPDIR/bin/$APPNAME" 2>/dev/null
  sleep 1
fi
say "进程已停：$(pgrep -cf "$APPDIR/bin/$APPNAME" 2>/dev/null || echo 0) 个"

# ── 2. 备份旧 payload（放 PKGVAR 内，避开 trimacl 的 0666 抹平）────────────────
OLDVER="$("$APPDIR/bin/$APPNAME" version 2>/dev/null || echo unknown)"
say "当前已装版本：$OLDVER"
BK="$BACKUP_ROOT/$OLDVER"
mkdir -p "$BK" || die "建备份目录失败：$BK"
for f in bin/$APPNAME bin/bun bin/bunx bun-link.sh ui/config; do
  src="$APPDIR/$f"
  [ -f "$src" ] || continue
  dst="$BK/$(echo "$f" | tr / -)"
  [ -f "$dst" ] || cp -a "$src" "$dst" 2>/dev/null
done
say "备份完成：$BK（$(ls "$BK" | wc -l) 个文件）"

# ── 3. 替换文件（只换程序，不碰 runtime-root 与 app.sock）─────────────────────
for f in bin/$APPNAME bin/bun bin/bunx bun-link.sh; do
  [ -f "$NEW/$f" ] || { say "WARN 新 payload 缺 $f，跳过"; continue; }
  install -m 0755 "$NEW/$f" "$APPDIR/$f" || die "复制 $f 失败"
  say "已替换 $f"
done
mkdir -p "$APPDIR/ui/images"
[ -f "$NEW/ui/config" ] && install -m 0644 "$NEW/ui/config" "$APPDIR/ui/config"
for p in icon_64.png icon_256.png; do
  [ -f "$NEW/ui/images/$p" ] && install -m 0644 "$NEW/ui/images/$p" "$APPDIR/ui/images/$p"
done

# ── 4. 修属主与权限（trimacl 会抹成 0666，root 也 exec 不了）──────────────────
for f in bin/$APPNAME bin/bun bin/bunx bun-link.sh; do
  [ -f "$APPDIR/$f" ] || continue
  chown "$APPNAME:$APPNAME" "$APPDIR/$f" 2>/dev/null
  chmod 0755 "$APPDIR/$f"
done
chown 0:0 "$APPDIR/bin/$APPNAME" 2>/dev/null
say "权限已修：$(stat -c '%a %U:%G' "$APPDIR/bin/$APPNAME")"

# ── 5. 自检：落盘后能跑且自报新版本；不符即回滚 ───────────────────────────────
RUNVER="$("$APPDIR/bin/$APPNAME" version 2>&1)"
say "落盘后可执行版本：$RUNVER"
if [ "$RUNVER" != "$VERSION" ]; then
  say "FATAL 落盘后版本不符（$RUNVER ≠ $VERSION），回滚到 $OLDVER"
  for f in bin/$APPNAME bin/bun bin/bunx bun-link.sh; do
    src="$BK/$(echo "$f" | tr / -)"
    [ -f "$src" ] && { cp -a "$src" "$APPDIR/$f"; chmod 0755 "$APPDIR/$f"; }
  done
  chown 0:0 "$APPDIR/bin/$APPNAME" 2>/dev/null
  "$AC" start "$APPNAME" >>"$LOG" 2>&1
  die "已回滚，应用已尝试重启"
fi

# ── 6. 起应用 ─────────────────────────────────────────────────────────────────
say "启动 $APPNAME"
"$AC" start "$APPNAME" >>"$LOG" 2>&1
sleep 3
for _ in $(seq 1 20); do
  [ -S "$APPDIR/app.sock" ] && break
  sleep 1
done
say "socket：$([ -S "$APPDIR/app.sock" ] && echo 就位 || echo 缺失)"

# 回环入口端口从 config.env 读，不写死（安装时可被向导改过）
PORT=$(sed -n 's/^BUNMGR_HTTP_PORT=//p' /var/apps/$APPNAME/var/config.env 2>/dev/null | head -n 1 | tr -d '[:space:]')
if [ -n "$PORT" ]; then
  say "healthz：$(curl -s -m 5 "http://127.0.0.1:$PORT/app/$APPNAME/healthz" 2>&1 | head -c 120)"
else
  say "没有 config.env 的端口记录，跳过 healthz（桌面入口走网关 socket，不受影响）"
fi
say "完成：$OLDVER → $VERSION（应用中心里的版本记录不变属预期，见脚本头注释）"
