#!/usr/bin/env bash
# ==============================================================================
# bunmgr 扩展能力验收（A 层发现 + B 层库 + NODE_PATH 生效）
#
#   bash tests/accept_ext.sh
#
# 判据都是真执行 + 看输出，不碰系统安装：
#   · 起一个临时面板实例（临时数据根 + 临时应用树，结束整目录删除）
#   · 用 BUNMGR_APPS_ROOT 伪造平台应用树，逐条验发现判据
#   · 装一个真实 npm 包到 lib/，走真实 bun 运行时验 import 解析
#
# A 层的事实源只有一条：扩展自己 payload 根下的 extension.json，
# 配合 /var/apps/<ext>/manifest 的 install_dep_apps。主体只读，永不写别人的目录。
# ==============================================================================
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

PASS=0
FAIL=0
FAILED_NAMES=()

say()  { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok()   { PASS=$((PASS+1)); printf '  \033[32m[OK]\033[0m   %s：%s\n' "$1" "$2"; }
bad()  { FAIL=$((FAIL+1)); FAILED_NAMES+=("$1"); printf '  \033[31m[FAIL]\033[0m %s：%s\n' "$1" "$2"; }

# ---------------------------------------------------------------- 1. 编译
say "1. 编译面板（当前架构）"
BIN_DIR="$(mktemp -d /tmp/bunmgr-ext-bin.XXXXXX)"
if ( cd backend && GOFLAGS=-buildvcs=false CGO_ENABLED=0 go build -trimpath \
       -ldflags "-s -w -X main.buildVersion=ext-test" -o "$BIN_DIR/bunmgr" . ) 2>"$BIN_DIR/build.log"; then
  ok "编译" "$(stat -c %s "$BIN_DIR/bunmgr") 字节"
else
  bad "编译" "见 $BIN_DIR/build.log"; tail -20 "$BIN_DIR/build.log"; exit 1
fi

# 干净的清场函数必须先定义：下面任何一步都可能带 trap 退出
TMP=""
PANEL_PID=""
cleanup() {
  if [ -n "$PANEL_PID" ] && kill -0 "$PANEL_PID" 2>/dev/null; then
    kill -TERM "$PANEL_PID" 2>/dev/null
    for _ in $(seq 1 20); do kill -0 "$PANEL_PID" 2>/dev/null || break; sleep 0.2; done
    kill -9 "$PANEL_PID" 2>/dev/null
  fi
  [ -n "$TMP" ] && rm -rf "$TMP"
  [ -n "$BIN_DIR" ] && rm -rf "$BIN_DIR"
}
trap cleanup EXIT

# ---------------------------------------------------------------- 2. 起实例
say "2. 起临时面板实例（伪造应用树）"
TMP="$(mktemp -d /tmp/bunmgr-ext.XXXXXX)"
APP="$TMP/app"; VAR="$TMP/var"; APPS="$TMP/apps"; SOCK="$TMP/app.sock"
mkdir -p "$APP/bin" "$VAR" "$APPS"

# payload 里放 shim（lib 注入点就在 shim 里，必须用真文件测）
install -m 0755 package/app/bin/bun  "$APP/bin/bun"
install -m 0755 package/app/bin/bunx "$APP/bin/bunx"
printf '%s\n' "$VAR/runtime" > "$APP/runtime-root"

# 运行时：软链到真装的 bun（只读借用，不动系统）
# 链接层级必须对上 Paths.BunBin()：<versions>/<ver>/bin/bun，current 指向 <versions>/<ver>。
mkdir -p "$VAR/runtime/versions/ext-test/bin"
REAL_BUN=/var/apps/bunmgr/var/runtime/current/bin/bun
BORROWED=0
if [ -x "$REAL_BUN" ]; then
  ln -sfn "$REAL_BUN" "$VAR/runtime/versions/ext-test/bin/bun"
  ln -sfn "$VAR/runtime/versions/ext-test" "$VAR/runtime/current"
  BORROWED=1
  ok "借用运行时" "$("$VAR/runtime/versions/ext-test/bin/bun" --version 2>&1)"
else
  printf '  \033[33m[SKIP]\033[0m 借用运行时：本机没有可借用的 bun\n'
fi

BUNMGR_SOCK="$SOCK" BUNMGR_BASEURL=/app/bunmgr \
BUNMGR_VAR="$VAR" BUNMGR_APPDEST="$APP" BUNMGR_APPS_ROOT="$APPS" \
  "$BIN_DIR/bunmgr" >>"$TMP/panel.log" 2>&1 &
PANEL_PID=$!

for _ in $(seq 1 60); do [ -S "$SOCK" ] && break; sleep 0.2; done
if [ -S "$SOCK" ]; then
  ok "socket 就位" "pid=$PANEL_PID"
else
  bad "socket 就位" "见 $TMP/panel.log"; tail -20 "$TMP/panel.log"; exit 1
fi

api()  { curl -s --unix-socket "$SOCK" "http://x$1"; }
jq_()  { python3 -c "import json,sys;d=json.load(sys.stdin);print($1)" 2>/dev/null; }
state_of() { api /api/extensions | jq_ "[e[\"state\"] for e in d[\"extensions\"] if e[\"id\"]==\"$1\"][0]"; }

# 造一棵假应用树：mkapp <appname> <install_dep_apps> <extension.json 内容|空串>
mkapp() {
  local name="$1" deps="$2" ext="$3"
  mkdir -p "$APPS/$name/target"
  {
    printf 'appname                    = %s\n' "$name"
    printf 'version                    = 9.9.9\n'
    printf 'display_name               = 假应用 %s\n' "$name"
    printf 'install_dep_apps           = %s\n' "$deps"
  } > "$APPS/$name/manifest"
  if [ -n "$ext" ]; then printf '%s\n' "$ext" > "$APPS/$name/target/extension.json"; fi
}

# ---------------------------------------------------------------- 3. 基本契约
say "3. 接口契约与只读性"
n=$(api /api/extensions | jq_ 'len(d["extensions"])')
[ "$n" = "0" ] && ok "空树空态" "0 个扩展" || bad "空树空态" "返回 $n"
[ "$(api /api/extensions | jq_ 'd["appsRoot"]')" = "$APPS" ] \
  && ok "appsRoot 可覆盖" "$APPS" || bad "appsRoot 可覆盖" "没读到 BUNMGR_APPS_ROOT"
[ "$(api /api/extensions | jq_ 'd["manifestName"]')" = "extension.json" ] \
  && ok "清单名" "extension.json" || bad "清单名" "不符"

# ---------------------------------------------------------------- 4. 状态矩阵
say "4. 发现判据矩阵（每格一个事实源组合）"

mkapp dep-ok      bunmgr  '{"id":"dep-ok","displayName":"正常扩展","version":"1.0.0","apiVersion":1,"socket":"dep-ok.sock","panel":{"url":"/app/dep-ok/"},"provides":["demo"]}'
mkapp dep-nomani  bunmgr  ''
mkapp dep-badjson bunmgr  '{ this is not json'
mkapp dep-newapi  bunmgr  '{"id":"dep-newapi","apiVersion":99}'
mkapp dep-idmiss  bunmgr  '{"id":"someone-else","apiVersion":1}'
mkapp no-dep      ''      '{"id":"no-dep","apiVersion":1}'
mkapp not-bunmgr  other   '{"id":"not-bunmgr","apiVersion":1}'

[ "$(state_of dep-ok)" = "socket-missing" ] \
  && ok "声明+清单→待 socket" "socket-missing" || bad "声明+清单→待 socket" "$(state_of dep-ok)"
[ "$(state_of dep-nomani)" = "manifest-missing" ] \
  && ok "声明但无清单" "manifest-missing" || bad "声明但无清单" "$(state_of dep-nomani)"
[ "$(state_of dep-badjson)" = "manifest-bad" ] \
  && ok "坏 JSON" "manifest-bad" || bad "坏 JSON" "$(state_of dep-badjson)"
[ "$(state_of dep-newapi)" = "api-too-new" ] \
  && ok "契约版本闸" "apiVersion=99 → api-too-new" || bad "契约版本闸" "$(state_of dep-newapi)"
[ "$(state_of dep-idmiss)" = "manifest-bad" ] \
  && ok "id 与包名不一致" "manifest-bad" || bad "id 与包名不一致" "$(state_of dep-idmiss)"
[ "$(state_of no-dep)" = "dep-missing" ] \
  && ok "有清单没声明依赖" "dep-missing" || bad "有清单没声明依赖" "$(state_of no-dep)"
[ -z "$(state_of not-bunmgr)" ] \
  && ok "无关应用不入清单" "not-bunmgr 未出现" || bad "无关应用不入清单" "$(state_of not-bunmgr)"

# 坏清单不能让整个接口 500
code=$(curl -s -o /dev/null -w '%{http_code}' --unix-socket "$SOCK" http://x/api/extensions)
[ "$code" = "200" ] && ok "坏清单不拖垮接口" "HTTP $code" || bad "坏清单不拖垮接口" "HTTP $code"

dn=$(api /api/extensions | jq_ '[e["displayName"] for e in d["extensions"] if e["id"]=="dep-ok"][0]')
[ "$dn" = "正常扩展" ] && ok "displayName 解析" "$dn" || bad "displayName 解析" "$dn"

# ---------------------------------------------------------------- 5. 只读性
say "5. 主体只读扫描（不写任何别人目录）"
before=$(find "$APPS" | sort | md5sum)
for _ in 1 2 3; do api /api/extensions >/dev/null; done
after=$(find "$APPS" | sort | md5sum)
[ "$before" = "$after" ] && ok "应用树未被改动" "三次扫描后目录快照一致" \
  || bad "应用树未被改动" "目录被写了：$before vs $after"

# ---------------------------------------------------------------- 6. 就绪
say "6. 就绪判定（真 socket）"
if [ "$BORROWED" = "1" ]; then
  python3 - "$APPS/dep-ok/target/dep-ok.sock" <<'PY'
import socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sys.argv[1])
s.close()   # 进程退出后 socket 文件仍在盘上，os.Stat 依然报 ModeSocket
PY
  st=$(state_of dep-ok)
  [ "$st" = "ready" ] && ok "socket 在位 → ready" "state=$st" || bad "socket 在位 → ready" "state=$st"
  perm=$(api /api/extensions | jq_ '[e["panelUrl"] for e in d["extensions"] if e["id"]=="dep-ok"][0]')
  [ "$perm" = "/app/dep-ok/" ] && ok "panelUrl 透传" "$perm" || bad "panelUrl 透传" "$perm"
else
  printf '  \033[33m[SKIP]\033[0m socket 在位 → ready：没有可借用的运行时，runtimeOK 恒 false\n'
fi

# ---------------------------------------------------------------- 7. B 层库
say "7. B 层库安装（真下载 npm 包）"
body='{"name":"is-number","version":"7.0.0"}'
job=$(curl -s --unix-socket "$SOCK" -X POST -H 'Content-Type: application/json' \
        -d "$body" "http://x/api/lib" | jq_ 'd.get("job","")')
if [ -n "$job" ]; then
  ok "提交安装任务" "job=$job"
  s=""
  for _ in $(seq 1 120); do
    s=$(api "/api/job?id=$job" | jq_ 'd.get("status","")')
    [ "$s" != "running" ] && break
    sleep 0.3
  done
  if [ "$s" = "done" ]; then
    ok "安装完成" "$(api /api/lib | jq_ '[l["id"] for l in d["libs"]]')"
  else
    bad "安装完成" "status=$s err=$(api "/api/job?id=$job" | jq_ 'd.get("error","")')"
  fi
else
  bad "提交安装任务" "无 job 返回"
fi

libdir=$(api /api/lib | jq_ 'd["libDir"]')
[ -f "$libdir/is-number/package.json" ] && ok "落盘结构" "$libdir/is-number/package.json" || bad "落盘结构" "缺 package.json"
[ -f "$libdir/is-number/meta.json" ]    && ok "meta.json" "$(api /api/lib | jq_ '[l.get("sha256","")[:16] for l in d["libs"] if l["id"]=="is-number"][0]')" || bad "meta.json" "缺失"

# ---------------------------------------------------------------- 8. import 生效
say "8. NODE_PATH 注入：import 能否解析到 lib/"
if [ "$BORROWED" = "1" ]; then
  out=$("$APP/bin/bun" -e 'import("is-number").then(m=>console.log("RESOLVED:"+(typeof m.default==="function" ? m.default(5) : "?"))).catch(e=>console.log("FAILED:"+e.message))' 2>&1 | tail -3)
  case "$out" in
    *RESOLVED:true*) ok 'import "is-number"' "$out" ;;
    *) bad 'import "is-number"' "$out" ;;
  esac
else
  printf '  \033[33m[SKIP]\033[0m import 生效：没有可借用的运行时\n'
fi

# ---------------------------------------------------------------- 9. 删除与护栏
say "9. 库删除与路径穿越防护"
curl -s --unix-socket "$SOCK" -X POST -H 'Content-Type: application/json' \
  -d '{"id":"is-number"}' "http://x/api/lib?action=remove" >/dev/null
[ -d "$libdir/is-number" ] && bad "删除库" "目录仍在" || ok "删除库" "目录已清"

out=$(curl -s --unix-socket "$SOCK" -X POST -H 'Content-Type: application/json' \
  -d '{"id":"../../runtime"}' "http://x/api/lib?action=remove")
case "$out" in
  *'不合法'*) ok "路径穿越防护" "../../runtime 被拒" ;;
  *) bad "路径穿越防护" "$out" ;;
esac
[ -d "$VAR/runtime/current" ] && ok "运行时未被删" "$VAR/runtime/current" || bad "运行时未被删" "被删了"

# ---------------------------------------------------------------- 汇总
say "汇总"
printf '  PASS=%d  FAIL=%d\n' "$PASS" "$FAIL"
if [ "$FAIL" -gt 0 ]; then
  printf '  失败项：%s\n' "${FAILED_NAMES[*]}"
  exit 1
fi
exit 0
