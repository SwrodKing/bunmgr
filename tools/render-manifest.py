#!/usr/bin/env python3
"""把包模板里的 manifest 占位符渲染成最终值。

与 FnFactory 的 render-manifest.py 同口径（${VERSION}/${PLATFORM}/${CHANGELOG}），
差别只有一处：本项目的 appname 由脚本参数给出，不依赖目录名——本地出包时目录
叫 package/ 而不是 <appname>/。

环境变量（与 FnFactory 一致，便于两条流水线共用 build.sh）：
    APP_KEY   目标 appname
    VERSION   包版本（x.y.z 或 x.y.z-r）
    PLATFORM  x86 / arm
    CHANGELOG 更新日志（多行会被压成单行：manifest 是逐行 key=value）
"""

import os
import re
import sys


def die(msg: str) -> None:
    print(f"::error::{msg}", file=sys.stderr)
    raise SystemExit(1)


def field(text: str, name: str) -> str:
    for line in text.splitlines():
        s = line.strip()
        if not s or s.startswith("#") or "=" not in s:
            continue
        k, v = s.split("=", 1)
        if k.strip() != name:
            continue
        v = v.strip()
        if len(v) >= 2 and v[0] == v[-1] and v[0] in "'\"":
            v = v[1:-1]
        return v
    return ""


def main() -> None:
    if len(sys.argv) != 2:
        die("usage: render-manifest.py <manifest>")
    path = sys.argv[1]

    app = os.environ.get("APP_KEY", "").strip()
    version = os.environ.get("VERSION", "").strip()
    platform = os.environ.get("PLATFORM", "").strip()
    if not (app and version and platform):
        die("APP_KEY / VERSION / PLATFORM 必须非空")

    changelog = " · ".join(
        ln.strip() for ln in os.environ.get("CHANGELOG", "").splitlines() if ln.strip()
    ) or f"版本 {version}"

    text = open(path, encoding="utf-8").read().replace("\r\n", "\n")
    text = (text.replace("${VERSION}", version)
                .replace("${PLATFORM}", platform)
                .replace("${CHANGELOG}", changelog))

    if re.search(r"\$\{[A-Z_]+\}", text):
        die("manifest 仍有未替换占位符")

    if field(text, "appname") != app:
        die(f"manifest appname={field(text, 'appname')!r} != {app!r}")
    if field(text, "version") != version:
        die(f"manifest version={field(text, 'version')!r} != {version!r}")
    if field(text, "platform") != platform:
        die(f"manifest platform={field(text, 'platform')!r} != {platform!r}")

    for i, line in enumerate(text.splitlines(), 1):
        s = line.strip()
        if s and not s.startswith("#") and "=" not in s:
            die(f"manifest 第 {i} 行不是 key=value：{s!r}")

    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        fh.write(text)
    os.replace(tmp, path)
    print(f"✓ manifest: appname={app} version={version} platform={platform} changelog={changelog!r}")


if __name__ == "__main__":
    main()
