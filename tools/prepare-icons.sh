#!/usr/bin/env bash
# ==============================================================================
# 把 tools/icons/*.b64 还原成真正的 PNG。
#
# 为什么图标要以 base64 入库：
#   PNG 是二进制，而本项目的代码同步通道（soul-gh 的文件 API）只接受文本内容。
#   把图标 base64 化后入库，CI 在打包前用本脚本还原，得到的就是合法二进制 PNG。
#   —— 这不是权宜之计：任何「只能传文本」的同步通道都需要一个等价的还原步骤。
#
# 幂等：目标文件已存在且内容一致时不动它（避免每次 CI 都产生一次无意义改动）。
#
#   bash tools/prepare-icons.sh            # 仓库根执行
#   bash tools/prepare-icons.sh --check    # 只报告缺哪个，不写盘
# ==============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="$ROOT/tools/icons"
CHECK=0
[ "${1:-}" = "--check" ] && CHECK=1

# 目标一律是**二进制路径**；对应关系写死在这里，减少一层猜测。
pairs=(
  "ICON.PNG.b64:package/ICON.PNG"
  "ICON_256.PNG.b64:package/ICON_256.PNG"
  "icon_64.png.b64:package/app/ui/images/icon_64.png"
  "icon_256.png.b64:package/app/ui/images/icon_256.png"
  "ICON.PNG.b64:assets/bunmgr/ICON.PNG"
  "ICON_256.PNG.b64:assets/bunmgr/ICON_256.PNG"
)

miss=0
for p in "${pairs[@]}"; do
  src="$SRC/${p%%:*}"
  dst="$ROOT/${p##*:}"
  if [ ! -f "$src" ]; then
    echo "缺少 base64 源：$src" >&2
    miss=$((miss + 1))
    continue
  fi
  if [ "$CHECK" = "1" ]; then
    [ -s "$dst" ] || { echo "缺少未还原的图标：${dst#$ROOT/}" >&2; miss=$((miss + 1)); }
    continue
  fi
  mkdir -p "$(dirname "$dst")"
  tmp="$dst.tmp.$$"
  base64 -d < "$src" > "$tmp"
  if [ -f "$dst" ] && cmp -s "$tmp" "$dst"; then
    rm -f "$tmp"
    continue
  fi
  mv -f "$tmp" "$dst"
  echo "还原 ${dst#$ROOT/}（$(stat -c%s "$dst") 字节）"
done

[ "$miss" -eq 0 ] || exit 1
[ "$CHECK" = "1" ] && echo "图标齐全" || true
exit 0
