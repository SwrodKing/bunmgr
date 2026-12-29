#!/usr/bin/env python3
"""扩展目录（「商店」那层）的端到端验收，自包含。

判据全部是真执行 + 看结果：

  T1 取远端目录    解析 extensions 段、丢脏数据（空 id / 重复 id / 非 http 来源）
  T2 交叉与版本闸  与 /var/apps 差集；requires 不满足判 incompatible；装后翻 installed
  T3 离线回退      远端挂掉→用缓存；缓存也没了→source=none 且接口不 500

为什么自包含：目录地址（BUNMGR_CATALOG_URL）必须在**面板启动前**注入，
而模拟索引的 HTTP 端口是随机的——只有同一个进程里才能先绑端口再起面板。

用法：
  python3 tests/accept_catalog.py [面板二进制路径]
      不给路径就先编译到临时目录。
"""
import http.client
import http.server
import json
import os
import shutil
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
results = []


def rec(name, ok, info):
    results.append((name, ok))
    print(("  [OK] " if ok else "  [FAIL] ") + f"{name}：{info}")
    return ok


# ---------------------------------------------------------------- unix socket 客户端
class UnixConn(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=30)
        self.upath = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(30)
        s.connect(self.upath)
        self.sock = s


def api(sock, method, path, body=None):
    c = UnixConn(sock)
    data = json.dumps(body).encode() if body is not None else None
    hdr = {"Content-Type": "application/json"} if data else {}
    c.request(method, path, body=data, headers=hdr)
    r = c.getresponse()
    raw = r.read().decode()
    c.close()
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        raise SystemExit(f"{method} {path} 返回非 JSON（HTTP {r.status}）：{raw[:300]}")


# ---------------------------------------------------------------- 1. 面板二进制
tmpdir = tempfile.mkdtemp(prefix="bunmgr-cat.")
cleanup_paths = [tmpdir]
panel = None

if len(sys.argv) > 1:
    BIN = sys.argv[1]
    if not os.access(BIN, os.X_OK):
        raise SystemExit(f"不是可执行文件：{BIN}")
else:
    BIN_DIR = tempfile.mkdtemp(prefix="bunmgr-cat-bin.")
    cleanup_paths.append(BIN_DIR)
    BIN = os.path.join(BIN_DIR, "bunmgr")
    print("== 编译面板 ==")
    # 版本必须注入**合法 semver**：版本闸的判据是「本机版本 vs 目录 requires」，
    # 早先用 cat-test 编译，parseSemver 解析不出来 → 一律放行 → 版本闸那条判据
    # 永远显示 OK，实际一行逻辑都没跑到。用 0.2.0 才能让 >=99.0.0 真的判 incompatible。
    p = subprocess.run(
        ["go", "build", "-trimpath", "-ldflags", "-s -w -X main.buildVersion=0.2.0", "-o", BIN, "."],
        cwd=os.path.join(ROOT, "backend"),
        env={**os.environ, "GOFLAGS": "-buildvcs=false", "CGO_ENABLED": "0"},
        capture_output=True, text=True,
    )
    if p.returncode != 0:
        raise SystemExit("编译失败：\n" + p.stderr[-2000:])
    print(f"  [OK] 编译：{os.path.getsize(BIN)} 字节")


def cleanup():
    global panel
    if panel is not None and panel.poll() is None:
        panel.terminate()
        try:
            panel.wait(timeout=5)
        except subprocess.TimeoutExpired:
            panel.kill()
    for d in cleanup_paths:
        shutil.rmtree(d, ignore_errors=True)


# ---------------------------------------------------------------- 2. 模拟远端索引
DOC = {"extensions": [
    {"id": "cat-installable", "displayName": "可装扩展", "version": "1.0.0",
     "summary": "目录里的第一条", "sourceUrl": "https://github.com/x/cat-installable",
     "provides": ["demo"], "requires": ">=0.1.0"},
    {"id": "cat-too-new", "displayName": "需要新主体", "version": "2.0.0",
     "summary": "本机会判 incompatible", "sourceUrl": "https://github.com/x/cat-too-new",
     "requires": ">=99.0.0"},
    {"id": "cat-nosrc", "displayName": "无来源地址", "version": "1.0.0",
     "summary": "目录没给 sourceUrl"},
    # requires 不可解析：按约定必须放行（显示层宽松），不能被解析器保守地藏掉
    {"id": "cat-weirdreq", "displayName": "怪版本约束", "version": "1.0.0",
     "summary": "requires 不是 semver", "sourceUrl": "https://github.com/x/cat-weirdreq",
     "requires": "nightly"},
    # 脏数据三连：都必须被 sanitizeCatalog 挡住
    {"id": "", "displayName": "空 id"},
    {"id": "cat-installable", "displayName": "重复 id"},
    {"id": "cat-badsrc", "displayName": "坏来源", "sourceUrl": "ftp://nope/x"},
]}

SRV_ROOT = os.path.join(tmpdir, "srv")
os.makedirs(SRV_ROOT, exist_ok=True)
with open(os.path.join(SRV_ROOT, "index.json"), "w", encoding="utf-8") as f:
    json.dump(DOC, f, ensure_ascii=False)


class H(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=SRV_ROOT, **kw)

    def log_message(self, *a):
        pass


class S(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


httpd = S(("127.0.0.1", 0), H)
port = httpd.server_address[1]
threading.Thread(target=httpd.serve_forever, daemon=True).start()
CAT_URL = f"http://127.0.0.1:{port}/index.json"
print(f"== 模拟远端索引：{CAT_URL} ==")

# ---------------------------------------------------------------- 3. 起面板
APP = os.path.join(tmpdir, "app")
VAR = os.path.join(tmpdir, "var")
APPS = os.path.join(tmpdir, "apps")
SOCK = os.path.join(tmpdir, "app.sock")
for d in (os.path.join(APP, "bin"), VAR, APPS):
    os.makedirs(d, exist_ok=True)

panel = subprocess.Popen(
    [BIN],
    env={
        **os.environ,
        "BUNMGR_SOCK": SOCK,
        "BUNMGR_BASEURL": "/app/bunmgr",
        "BUNMGR_VAR": VAR,
        "BUNMGR_APPDEST": APP,
        "BUNMGR_APPS_ROOT": APPS,
        "BUNMGR_CATALOG_URL": CAT_URL,
    },
    stdout=open(os.path.join(tmpdir, "panel.log"), "wb"),
    stderr=subprocess.STDOUT,
)

for _ in range(80):
    if os.path.exists(SOCK):
        break
    if panel.poll() is not None:
        raise SystemExit("面板启动即退出，见 " + os.path.join(tmpdir, "panel.log"))
    time.sleep(0.1)
if not os.path.exists(SOCK):
    raise SystemExit("面板 8 秒内没建 socket，见 " + os.path.join(tmpdir, "panel.log"))
print(f"  [OK] socket 就位：pid={panel.pid}")

try:
    # ------------------------------------------------------------ T1 目录解析
    print("\n== T1 取远端目录 ==")
    r = api(SOCK, "POST", "/api/extensions?action=refresh", {})
    cat = r.get("catalog") or {}
    avail = cat.get("available") or []
    ids = sorted(a["id"] for a in avail)

    rec("来源判据", cat.get("source") == "remote",
        f"source={cat.get('source')} note={(cat.get('note') or '')[:80]}")
    rec("拿到条目",
        ids == ["cat-badsrc", "cat-installable", "cat-nosrc", "cat-too-new", "cat-weirdreq"],
        f"{ids}")
    rec("空 id 被丢", "" not in ids, "空 id 未出现在结果里")
    dup = [a for a in avail if a["id"] == "cat-installable"]
    rec("重复 id 去重", len(dup) == 1, f"cat-installable 出现 {len(dup)} 次")

    badsrc = next((a for a in avail if a["id"] == "cat-badsrc"), None)
    rec("非 http 来源被清空",
        badsrc is not None and (badsrc.get("sourceUrl") or "") == "",
        f"sourceUrl={badsrc.get('sourceUrl')!r}" if badsrc else "条目缺失")

    # ------------------------------------------------------------ T2 交叉与版本闸
    print("\n== T2 与本机已装清单交叉 ==")
    st = {a["id"]: a for a in avail}
    rec("可装判据", st.get("cat-installable", {}).get("state") == "installable",
        f"state={st.get('cat-installable', {}).get('state')}")
    rec("版本闸", st.get("cat-too-new", {}).get("state") == "incompatible",
        f"requires=>=99.0.0 → {st.get('cat-too-new', {}).get('state')}："
        f"{(st.get('cat-too-new', {}).get('note') or '')[:60]}")
    rec("无来源有提示", "来源" in (st.get("cat-nosrc", {}).get("note") or ""),
        st.get("cat-nosrc", {}).get("note", ""))
    # 显示层宽松：认不出的 requires 一律放行，宁可让应用中心在装时报错，
    # 也不要把可能能用的扩展藏掉。这一条与上面那条一起，才框住版本闸的两侧。
    rec("不可解析的 requires 放行",
        st.get("cat-weirdreq", {}).get("state") == "installable",
        f"requires=nightly → {st.get('cat-weirdreq', {}).get('state')}")

    # 造一个真扩展进伪造应用树 → 目录条目必须翻成 installed
    ext_dir = os.path.join(APPS, "cat-installable")
    os.makedirs(os.path.join(ext_dir, "target"), exist_ok=True)
    with open(os.path.join(ext_dir, "manifest"), "w", encoding="utf-8") as f:
        f.write("appname = cat-installable\nversion = 1.0.0\ninstall_dep_apps = bunmgr\n")
    with open(os.path.join(ext_dir, "target", "extension.json"), "w", encoding="utf-8") as f:
        json.dump({"id": "cat-installable", "displayName": "可装扩展",
                   "version": "1.0.0", "apiVersion": 1}, f)

    r = api(SOCK, "GET", "/api/extensions")
    st = {a["id"]: a for a in (r.get("catalog") or {}).get("available") or []}
    rec("装后判 installed", st.get("cat-installable", {}).get("state") == "installed",
        f"state={st.get('cat-installable', {}).get('state')}")
    rec("已装条目仍在目录里", st.get("cat-installable", {}).get("installed") is True,
        "installed=True")
    rec("扩展段同时可见",
        any(e.get("id") == "cat-installable" for e in (r.get("extensions") or [])),
        f"{[e.get('id') for e in (r.get('extensions') or [])]}")

    # ------------------------------------------------------------ T3 离线回退
    print("\n== T3 远端不可达时的回退 ==")
    httpd.shutdown()
    httpd.server_close()

    r = api(SOCK, "POST", "/api/extensions?action=refresh", {})
    cat = r.get("catalog") or {}
    rec("回退到缓存", cat.get("source") == "cache",
        f"source={cat.get('source')} note={(cat.get('note') or '')[:100]}")
    rec("缓存仍有内容", len(cat.get("available") or []) >= 5,
        f"{len(cat.get('available') or [])} 条")

    cache_path = os.path.join(VAR, "catalog-cache.json")
    rec("缓存已落盘", os.path.isfile(cache_path), cache_path)

    # 缓存也删掉 → 必须 source=none，且接口照常应答
    if os.path.isfile(cache_path):
        os.remove(cache_path)
    r = api(SOCK, "POST", "/api/extensions?action=refresh", {})
    cat = r.get("catalog") or {}
    rec("无缓存时不崩", r.get("ok") is True, f"ok={r.get('ok')}")
    rec("无缓存判 none", cat.get("source") == "none",
        f"source={cat.get('source')} note={(cat.get('note') or '')[:100]}")

    try:
        api(SOCK, "GET", "/api/extensions")
        rec("GET 仍可答", True, "GET /api/extensions 未抛错")
    except SystemExit as exc:
        rec("GET 仍可答", False, str(exc)[:120])

finally:
    cleanup()

# ---------------------------------------------------------------- 汇总
print("\n== 汇总 ==")
bad = [n for n, ok in results if not ok]
print(f"  PASS {len(results) - len(bad)}   FAIL {len(bad)}")
if bad:
    print("  失败项：" + "、".join(bad))
    sys.exit(1)
sys.exit(0)
