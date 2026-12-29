#!/usr/bin/env python3
"""生成 / 更新本仓库的 fnOS 应用源索引 fnpack.json。

设计判据：

  · 索引里的每个 releases.<version>.packages.<platform> 必须带 **真实 sha256 与字节数**，
    因为应用中心装包时会校验；写占位值等于把错误转移到用户机器上。
  · 摘要来源只有一个：CI 从 Release 下载下来的 .fpk 现算（`.release/SHA256SUMS`）。
    不从别处抄，也不接受缺失——缺了就退出 1，不发一份半成品索引。
  · 旧版本的条目原样保留（用户可能故意装旧版回滚），只新增/覆盖本次版本。

输入（环境变量）：
    VERSION   本次版本（x.y.z）
    CHANGELOG 更新日志
    TAG       Release tag（默认 v<VERSION>）
    REPO      owner/repo（默认从 GITHUB_REPOSITORY 取）
    ASSET_DIR 资产目录（默认 .release）

用法：
    VERSION=0.1.1 TAG=v0.1.1 REPO=me/bunmgr python3 tools/gen-index.py
"""

import hashlib
import json
import os
import sys
from datetime import datetime, timezone

APP = "bunmgr"
ASSET_DIR = os.environ.get("ASSET_DIR", ".release")
INDEX_PATH = os.environ.get("INDEX_PATH", "fnpack.json")


def die(msg: str) -> None:
    print(f"::error::{msg}", file=sys.stderr)
    raise SystemExit(1)


def sha256_of(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main() -> None:
    version = os.environ.get("VERSION", "").strip()
    if not version:
        die("VERSION 必须非空")
    tag = os.environ.get("TAG", "").strip() or f"v{version}"
    repo = os.environ.get("REPO", "").strip() or os.environ.get("GITHUB_REPOSITORY", "").strip()
    if not repo or "/" not in repo:
        die(f"REPO 非法：{repo!r}（要 owner/repo）")

    changelog = " · ".join(
        ln.strip() for ln in os.environ.get("CHANGELOG", "").splitlines() if ln.strip()
    ) or f"版本 {version}"

    # ── 1. 采集本次发布的两个架构包 ────────────────────────────────────────────
    packages = {}
    for platform in ("x86", "arm"):
        name = f"{APP}-{version}-{platform}.fpk"
        path = os.path.join(ASSET_DIR, name)
        if not os.path.isfile(path):
            die(f"缺少资产 {path}（CI 应当从 Release 下载；本地生成请先放好）")
        packages[platform] = {
            "download_url": f"https://github.com/{repo}/releases/download/{tag}/{name}",
            "sha256": sha256_of(path),
            "size": os.path.getsize(path),
        }

    # ── 2. 读旧索引（保留历史版本）─────────────────────────────────────────────
    index = {}
    if os.path.isfile(INDEX_PATH):
        with open(INDEX_PATH, encoding="utf-8") as fh:
            try:
                index = json.load(fh)
            except json.JSONDecodeError as exc:
                die(f"{INDEX_PATH} 不是合法 JSON：{exc}")

    index.setdefault("schema_version", "2")
    index["source_info"] = {
        "name": "bunmgr",
        "author": repo.split("/")[0],
        "homepage": f"https://github.com/{repo}",
        "description": (
            "Bun 运行时管理器：面板里下载 / 校验 / 切换 bun，包本身不含 150 MB 二进制。"
            "换 bun 版本不需要重装应用。"
        ),
    }

    apps = index.setdefault("apps", {})
    app = apps.setdefault(APP, {})
    app.update({
        "display_name": "Bun 管理器",
        "desc": (
            "把 bun 运行时的「下载 / 校验 / 切换 / 回滚」做成飞牛面板。"
            "fpk 只含面板与两个命令入口 shim，bun 二进制由面板按镜像地址下载、"
            "多源 sha256 交叉校验后原子切换；镜像可在面板里启停、排序、自定义。"
        ),
        "platform": ["arm", "x86"],
        "categories": ["系统工具"],
        "icon_url": "assets/bunmgr/ICON.PNG",
        "run_as": "package",
        "is_docker": False,
        "install_type": "",
        "distributor": repo.split("/")[0],
        "distributor_url": f"https://github.com/{repo}",
        "maintainer": repo.split("/")[0],
        "maintainer_url": f"https://github.com/{repo}",
        "source_author": "oven-sh",
        "source_author_url": "https://github.com/oven-sh/bun",
        # 面板走网关 unix socket，不占端口；这里留空让应用中心不做端口检查
        "service_port": "",
        "readme_url": "assets/bunmgr/README.md",
    })

    releases = app.setdefault("releases", {})
    releases[version] = {
        "changelog": changelog,
        "updated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "packages": packages,
    }

    # ── 3. 扩展目录（extensions 段）───────────────────────────────────────────
    #
    # 平台没有扩展商店（2304 个应用、128 个源里 install_dep_apps 出现 0 次），
    # 所以目录挂在本索引的 extensions 段：主体在运行期取它，与 /var/apps 做差集，
    # 得出「可装」与「已装」两栏。
    #
    # 源文件是仓库根的 extensions.json（人改这个，不手改 fnpack.json）：
    # 索引由 CI 生成，直接写进 fnpack.json 会在下次发版时被覆盖。
    # 文件不存在 = 目录为空，不是错误。
    ext_path = os.environ.get("EXTENSIONS_PATH", "extensions.json")
    if os.path.isfile(ext_path):
        with open(ext_path, encoding="utf-8") as fh:
            try:
                ext = json.load(fh)
            except json.JSONDecodeError as exc:
                die(f"{ext_path} 不是合法 JSON：{exc}")
        entries = ext.get("extensions", ext) if isinstance(ext, dict) else ext
        if not isinstance(entries, list):
            die(f"{ext_path} 里的 extensions 必须是数组")
        index["extensions"] = entries
    else:
        index.setdefault("extensions", [])

    with open(INDEX_PATH, "w", encoding="utf-8") as fh:
        json.dump(index, fh, indent=2, ensure_ascii=False)
        fh.write("\n")

    print(f"✓ {INDEX_PATH}: {APP} {version}  "
          + " ".join(f"{p}={v['size']}B/{v['sha256'][:12]}" for p, v in packages.items())
          + f"  扩展目录 {len(index.get('extensions') or [])} 条")


if __name__ == "__main__":
    main()
