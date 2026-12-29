#!/usr/bin/env bash
# ==============================================================================
# bunmgr 一站式验收
#
#   bash tests/accept.sh                # 全量：出包 → 验包 → 起面板 → 跑运行时判据
#   bash tests/accept.sh --no-build     # 跳过出包，直接用 dist-fpk/ 里现成的包
#   bash tests/accept.sh --no-download  # 跳过需要联网下载 80 MB 的用例
#
# 设计判据：每一步都要么给出可读的通过/失败，要么明确说明跳过原因。
# 不做「跑完了看起来没报错」式汇报——所有判据都是真执行 + 看输出。
#
# 全程只碰两个地方：
#   · 仓库内的 dist-fpk/ 与 .build/（构建产物）
#   · 一个临时目录（面板实例的数据根，结束时整目录删除）
# 不安装进系统，不动 /usr/local/bin，不动已装的 bunjs。
# ==============================================================================
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

BUILD=1
DOWNLOAD=1
for arg in "$@"; do
  case "$arg" in
    --no-build) BUILD=0 ;;
    --no-download) DOWNLOAD=0 ;;
    -h|--help) sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "未知参数：$arg" >&2; exit 2 ;;
  esac
done

PASS=0
FAIL=0
SKIP=0
FAILED_NAMES=()

say()  { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok()   { PASS=$((PASS+1)); printf '  \033[32m[OK]\033[0m   %s：%s\n' "$1" "$2"; }
bad()  { FAIL=$((FAIL+1)); FAILED_NAMES+=("$1"); printf '  \033[31m[FAIL]\033[0m %s：%s\n' "$1" "$2"; }
skip() { SKIP=$((SKIP+1)); printf '  \033[33m[SKIP]\033[0m %s：%s\n' "$1" "$2"; }

TMP=""
PANEL_PID=""
cleanup() {
  if [ -n "$PANEL_PID" ] && kill -0 "$PANEL_PID" 2>/dev/null; then
    kill -TERM "$PANEL_PID" 2>/dev/null || true
    for _ in $(seq 1 20); do kill -0 "$PANEL_PID" 2>/dev/null || break; sleep 0.2; done
    kill -KILL "$PANEL_PID" 2>/dev/null || true
  fi
  [ -n "$TMP" ] && rm -rf "$TMP"
}
trap cleanup EXIT

# ------------------------------------------------------------------ 1. 出包
say "1. 出包（x86 + arm）"
if [ "$BUILD" = "1" ]; then
  for arch in amd64 arm64; do
    plat=$([ "$arch" = amd64 ] && echo x86 || echo arm)
    if ARCH="$arch" VERSION="${VERSION:-0.1.0}" CHANGELOG="${CHANGELOG:-验收构建}" \
         bash build-local.sh >"/tmp/bunmgr-build-$plat.log" 2>&1; then
      ok "出包 $plat" "$(ls -l dist-fpk/bunmgr-*-$plat.fpk | awk '{print $5" bytes"}')"
    else
      bad "出包 $plat" "见 /tmp/bunmgr-build-$plat.log"
      tail -20 "/tmp/bunmgr-build-$plat.log"
    fi
  done
else
  skip "出包" "--no-build"
fi

# ------------------------------------------------------------- 2. 包结构判据
say "2. 包结构判据（fpk 是 gzip tar，不是 zip）"
for f in dist-fpk/*.fpk; do
  [ -f "$f" ] || { bad "包存在" "dist-fpk/ 下没有 .fpk"; continue; }
  base=$(basename "$f")

  # 判据 2.1：payload 里的 bin/bun 必须是 KB 级 shim，不是 150 MB 二进制
  #
  # 不用 `awk '{...; exit}'`：awk 提前退出会让上游 tar 吃 SIGPIPE，在 `set -o pipefail`
  # 下整条管道返回非 0，`$( )` 里拿到的赋值也就失败——判据随之随机翻车。
  # 改成读全流、在 awk 里只打第一个匹配（用 !seen 守卫，不 exit）。
  size=$(tar -xzOf "$f" app.tgz 2>/dev/null | tar -tvz 2>/dev/null \
         | awk '$NF=="bin/bun" && !seen {print $3; seen=1}')
  if [ -z "$size" ]; then
    bad "$base 内 bin/bun" "找不到 bin/bun"
  elif [ "$size" -lt 8192 ]; then
    ok "$base 内 bin/bun 是 shim" "${size} 字节（< 8 KB，不是真二进制）"
  else
    bad "$base 内 bin/bun 是 shim" "${size} 字节 —— fpk 里混进了真 bun 二进制？"
  fi

  # 判据 2.2：桌面入口 ui/ 在 payload 根（fnpack 才能打成功）
  #
  # 这里踩过一个坑：原来写 `tar | tar | grep -q`，grep 命中即退出 → 上游 tar 收 SIGPIPE
  # → pipefail 下管道非 0 → 判据误报 FAIL。实测同一批包 ARM 过、x86 不过，纯属竞态。
  # 改成 grep -c（读全流）+ `|| true`：计数本身不会提前关管道。
  ui_n=$(tar -xzOf "$f" app.tgz 2>/dev/null | tar -tz 2>/dev/null | grep -c '^ui/config$' || true)
  if [ "${ui_n:-0}" -ge 1 ]; then
    ok "$base 有 ui/config" "payload 根下的桌面入口就位"
  else
    bad "$base 有 ui/config" "payload 里没有 ui/config（desktop_uidir 会指向空气）"
  fi

  # 判据 2.3：manifest 三字段已渲染
  if tar -xzOf "$f" manifest 2>/dev/null | grep -q '\${'; then
    bad "$base manifest 已渲染" "仍有未替换占位符"
  else
    ok "$base manifest 已渲染" "$(tar -xzOf "$f" manifest 2>/dev/null | awk -F= '/^appname|^version/{printf "%s=%s ", $1, $2}')"
  fi

  # 判据 2.4：install_dep_apps 的分隔符只能是分号
  #
  # 2026-12-28 对照实验（docs/extensions.md 第七节）：逗号 `a,b` 与空格 `a b`
  # 会让**整条声明被平台静默丢弃**——装成功、依赖列为空、不报任何错。
  # 这种错发布后无从察觉，只能靠静态检查堵在出包前。
  # awk 里不用 exit：它会让上游 tar 吃 SIGPIPE，pipefail 下整条命令替换非 0（同 2.1 的坑）
  deps=$(tar -xzOf "$f" manifest 2>/dev/null | awk -F= '/^install_dep_apps/ && !seen {print $2; seen=1}' | tr -d '[:space:]')
  case ",$deps," in
    ,,)
      ok "$base install_dep_apps" "未声明（主体不依赖任何应用）"
      ;;
    *,*)
      bad "$base install_dep_apps 分隔符" "含逗号：$deps —— 平台会静默丢弃整条声明，多依赖必须用分号"
      ;;
    *" "*)
      bad "$base install_dep_apps 分隔符" "含空格：$deps —— 平台会静默丢弃整条声明，多依赖必须用分号"
      ;;
    *)
      ok "$base install_dep_apps 分隔符" "合法（$deps）"
      ;;
  esac
done

# --------------------------------------------------------- 3. 起面板（临时）
say "3. 起面板实例（临时数据根，不安装进系统）"
TMP="$(mktemp -d /tmp/bunmgr-accept.XXXXXX)"
# 取**版本最新**的 x86 包，不是字典序第一个。
#
# 踩过：dist-fpk/ 里会同时躺着 0.1.0 / 0.1.1 / 0.1.2 / 0.2.0，`ls | head -1`
# 拿到的是 0.1.0——于是"验收通过"验的是三个版本之前的 payload，新代码一行没跑。
# 按版本号排序（sort -V）再取末尾，并把选中的包名打进汇总，避免再次误判。
FPK_X86=$(ls dist-fpk/*-x86.fpk 2>/dev/null | sort -V | tail -1)
if [ -z "$FPK_X86" ]; then
  bad "起面板" "没有 x86 包，无法启动"
else
  # 必须先建 $TMP/app：tar -C 不创建目标目录，缺了会报
  # "Cannot open: No such file or directory"，后面面板自然起不来。
  mkdir -p "$TMP/outer" "$TMP/app" "$TMP/var"
  tar -xzf "$FPK_X86" -C "$TMP/outer" app.tgz
  tar -xzf "$TMP/outer/app.tgz" -C "$TMP/app"
  APP="$TMP/app"
  SOCK="$TMP/app.sock"

  BUNMGR_SOCK="$SOCK" BUNMGR_BASEURL=/app/bunmgr \
  BUNMGR_VAR="$TMP/var" BUNMGR_APPDEST="$APP" \
    "$APP/bin/bunmgr" >>"$TMP/panel.log" 2>&1 &
  PANEL_PID=$!

  for _ in $(seq 1 50); do [ -S "$SOCK" ] && break; sleep 0.2; done
  if [ -S "$SOCK" ]; then
    ok "面板 socket 就位" "$SOCK（pid=$PANEL_PID）"
  else
    bad "面板 socket 就位" "10 秒内没起来，见 $TMP/panel.log"
    tail -20 "$TMP/panel.log"
  fi

  api() { curl -s --unix-socket "$SOCK" "http://x$1"; }

  if [ -S "$SOCK" ]; then
    # 判据 3.1：首屏接口
    if api /api/state | grep -q '"panelVersion"'; then
      ok "/api/state" "$(api /api/state | python3 -c 'import json,sys;d=json.load(sys.stdin);print("panel=%s bun=%r ready=%s"%(d["panelVersion"],d["bunVersion"],d["runtimeReady"]))' 2>/dev/null)"
    else
      bad "/api/state" "返回异常"
    fi

    # 判据 3.2：内置镜像清单非空且带模板占位符
    n=$(api /api/config | python3 -c 'import json,sys;print(len(json.load(sys.stdin)["mirrors"]))' 2>/dev/null)
    if [ -n "$n" ] && [ "$n" -ge 5 ]; then
      ok "内置镜像清单" "$n 条"
    else
      bad "内置镜像清单" "只有 $n 条"
    fi

    # 判据 3.3：前端可访问
    code=$(curl -s -o /dev/null -w '%{http_code}' --unix-socket "$SOCK" http://x/app/bunmgr/ 2>/dev/null)
    if [ "$code" = "200" ]; then ok "面板前端" "HTTP 200"; else bad "面板前端" "HTTP $code"; fi

    # 判据 3.4：/api/extensions 必须同时给出「已装」与「目录」两段
    #
    # 判据取字段存在性而不是条数：目录内容取决于远端索引（可能空、可能离线），
    # 而 catalog 段本身在就是契约。source 的取值域固定为 remote|cache|none，
    # 它回答的是「这份目录是哪来的」，与条数无关——两者别混成一条判据。
    cat=$(curl -s --unix-socket "$SOCK" http://x/api/extensions 2>/dev/null)
    if printf '%s' "$cat" | python3 -c '
import json,sys
d=json.load(sys.stdin)
c=d.get("catalog") or {}
assert isinstance(d.get("extensions"), list), "extensions 不是数组"
assert c.get("source") in ("remote","cache","none"), "catalog.source 非法：%r" % c.get("source")
assert isinstance(c.get("available"), list), "catalog.available 不是数组"
print("%s / %d 条可装" % (c["source"], len(c["available"])))
' >/dev/null 2>&1; then
      ok "/api/extensions 两段齐备" "$(printf '%s' "$cat" | python3 -c 'import json,sys;d=json.load(sys.stdin);c=d["catalog"];print("catalog.source=%s，已装 %d，可用 %d"%(c["source"],len(d["extensions"]),len(c["available"])))' 2>/dev/null)"
    else
      bad "/api/extensions 两段齐备" "缺 catalog 段或结构不对"
    fi
  fi

  # --------------------------------------------------- 4. 运行时链路（需联网）
  say "4. 运行时链路判据"
  if [ "$DOWNLOAD" = "0" ]; then
    skip "镜像回落 / 回滚 / shim" "--no-download"
  elif [ -S "$SOCK" ]; then
    python3 tests/accept_runtime.py "$SOCK" "$APP" "$TMP/var" || bad "运行时链路" "accept_runtime.py 退出非 0（详见上方输出）"

    # 校验拒绝单独跑：它自带 mock HTTP 服务
    python3 tests/accept_checksum.py "$SOCK" "$TMP/var" || bad "校验拒绝" "accept_checksum.py 退出非 0（详见上方输出）"
  else
    skip "运行时链路" "面板没起来"
  fi
fi

# ------------------------------------------------------------------- 汇总
say "汇总"
printf '  被测包：%s\n' "${FPK_X86:-（无）}"
printf '  PASS %d   FAIL %d   SKIP %d\n' "$PASS" "$FAIL" "$SKIP"
if [ "$FAIL" -gt 0 ]; then
  printf '  失败项：%s\n' "${FAILED_NAMES[*]}"
  exit 1
fi
echo "  全部通过"
