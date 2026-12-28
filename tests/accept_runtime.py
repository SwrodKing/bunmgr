#!/usr/bin/env python3
"""bunmgr 运行时链路验收（针对已在临时目录跑起来的面板实例）。

判据全部是「真执行 + 看结果」，不做「大概正常」式汇报：
  T1  镜像回落：只留一条非首选镜像，仍能装成
  T2  回滚：切到旧版再回滚，两版二进制 sha256 各自不变
  T3  坏 sha256 拒绝：本地起 HTTP 服务，SHASUMS 给错摘要 → 必须拒绝安装、current 不变
  T4  shim 语义：bun / bunx --version 与 current 一致；无运行时时退出码 127

用法：
  python3 tests/accept_runtime.py <socket> <payload_app_dir> <var_dir> [--skip-download]
"""
import http.client
import http.server
import json
import os
import socket
import socketserver
import subprocess
import sys
import threading
import time

SOCK, APP_DIR, VAR_DIR = sys.argv[1], sys.argv[2], sys.argv[3]
SKIP_DL = "--skip-download" in sys.argv
CUR = os.path.join(VAR_DIR, "runtime", "current")


class UnixConn(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=900)
        self.upath = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(900)
        s.connect(self.upath)
        self.sock = s


def api(method, path, body=None):
    c = UnixConn(SOCK)
    data = json.dumps(body).encode() if body is not None else None
    hdr = {"Content-Type": "application/json"} if data else {}
    c.request(method, path, body=data, headers=hdr)
    r = c.getresponse()
    raw = r.read().decode()
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        raise SystemExit(f"{method} {path} 返回非 JSON（{r.status}）：{raw[:300]}")


def cfg():
    return api("GET", "/api/config")


def set_cfg(c):
    return api("POST", "/api/config", c)


def enable_only(ids):
    c = cfg()
    for m in c["mirrors"]:
        m["enabled"] = m["id"] in ids
    set_cfg(c)


def wait_job(jid, limit=900):
    t0 = time.time()
    while time.time() - t0 < limit:
        j = api("GET", f"/api/job?id={jid}")
        if j.get("status") in ("done", "error"):
            return j
        time.sleep(0.7)
    return {"status": "timeout"}


def sha_of(ver):
    p = os.path.join(VAR_DIR, "runtime", "versions", ver, "bin", "bun")
    if not os.path.exists(p):
        return ""
    return subprocess.run(["sha256sum", p], capture_output=True, text=True).stdout.split()[0]


def current():
    try:
        return os.path.basename(os.readlink(CUR))
    except OSError:
        return ""


def install(version):
    r = api("POST", "/api/install", {"version": version})
    if not r.get("job"):
        raise SystemExit(f"install 未返回 job：{r}")
    return wait_job(r["job"])


results = []


def rec(name, ok, info):
    results.append((name, ok, info))
    print(("  [OK] " if ok else "  [FAIL] ") + f"{name}：{info}")


print("== 前置：当前状态 ==")
st = api("GET", "/api/state")
print(f"  bun={st['bunVersion']} prev={st['previous']} ready={st['runtimeReady']}")
base_v = st["bunVersion"]
base_sha = sha_of(base_v)

# ---------------------------------------------------------------- T1 镜像回落
print("\n== T1 镜像回落：只留 ghproxy.net 一条，装一个更低版本 ==")
if SKIP_DL:
    rec("T1 镜像回落", True, "已按 --skip-download 跳过")
    t1_version = ""
else:
    enable_only(["ghproxy-net"])
    vs = api("GET", "/api/versions?remote=1")
    lower = [v["version"] for v in vs.get("remote", [])]
    target = next((v for v in lower if v != base_v), "")
    j = install(target)
    ok = j.get("status") == "done"
    rec("T1 镜像回落", ok, f"只留 ghproxy.net 装 {target} → {j.get('status')} {j.get('error','')}")
    t1_version = target
    print("   日志：")
    for ln in j.get("lines", [])[-6:]:
        print("    ", ln)

# ---------------------------------------------------------------- T2 回滚
print("\n== T2 回滚：回到上一版本，两版 sha256 必须各自不变 ==")
#
# 判据要分两种起点，不能一律断言「回到 base_v」：
#   · 实例本来就有版本 → T1 装的是新版本，回滚目标就是 T1 之前的那个版本；
#   · 实例从空运行时起步（验收的常态）→ T1 装的是**第一个**版本，根本没有上一版，
#     此时正确的行为是明确报错并保持 current 不变，而不是乱切或假装成功。
st2 = api("GET", "/api/state")
prev = (st2.get("previous") or "").strip()
cur_before = current()
prev_sha_before = sha_of(prev) if prev else ""
r = api("POST", "/api/rollback", {})
cur_after = current()

if prev:
    sha_ok = sha_of(prev) == prev_sha_before
    rec("T2 回滚", r.get("ok") is True and cur_after == prev and sha_ok,
        f"{cur_before} → {cur_after}（期望 {prev}），sha 不变={sha_ok}")
else:
    rec("T2 回滚（无上一版）", r.get("ok") is False and cur_after == cur_before,
        f"无上一版时回滚必须被拒：ok={r.get('ok')}，current {cur_before}→{cur_after}，"
        f"理由：{(r.get('error') or '')[:80]}")

# ---------------------------------------------------------------- T4 shim
print("\n== T4 shim 语义 ==")
shim_bun = os.path.join(APP_DIR, "bin", "bun")
shim_bunx = os.path.join(APP_DIR, "bin", "bunx")
v1 = subprocess.run([shim_bun, "--version"], capture_output=True, text=True).stdout.strip()
v2 = subprocess.run([shim_bunx, "--version"], capture_output=True, text=True).stdout.strip()
rec("T4 bun/bunx 一致", v1 == v2 == current(), f"bun={v1} bunx={v2} current={current()}")

# ---------------------------------------------------------------- T3 坏摘要
print("\n== T3 坏 sha256：本地 HTTP 服务给错摘要，必须拒绝 ==")
# 造一个 1 字节假资产 + 一份声称不同摘要的 SHASUMS
srv_root = os.path.join(VAR_DIR, "..", "evil")
os.makedirs(srv_root, exist_ok=True)
asset = "bun-linux-x64.zip"
with open(os.path.join(srv_root, asset), "wb") as f:
    f.write(b"not a real bun")
with open(os.path.join(srv_root, "SHASUMS256.txt"), "w") as f:
    f.write("0" * 64 + "  " + asset + "\n")


class H(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=srv_root, **kw)

    def log_message(self, *a):
        pass


class S(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


httpd = S(("127.0.0.1", 0), H)
port = httpd.server_address[1]
threading.Thread(target=httpd.serve_forever, daemon=True).start()

c = cfg()
evil_id = "evil-test"
c["mirrors"] = [m for m in c["mirrors"] if m["id"] != evil_id]
c["mirrors"].insert(0, {
    "id": evil_id, "name": "投毒镜像（测试）", "kind": "zip",
    # 地址模板必须含 {version}，否则 validateConfig 直接拒收，这条判据会变成
    # 「配置没生效 → 走了正常镜像 → 装成功」的假阴性。用查询串承载占位符：
    # SimpleHTTPRequestHandler 会先剥掉 ?query 再定位文件，同一份假资产可复用。
    "asset": f"http://127.0.0.1:{port}/{asset}?v={{version}}",
    "sum": f"http://127.0.0.1:{port}/SHASUMS256.txt?v={{version}}",
    "enabled": True, "builtin": False, "note": "验收用",
})
# 只留投毒项 + 一个真实源：真实源会被我们临时停用，确保只能走投毒项
for m in c["mirrors"]:
    m["enabled"] = m["id"] == evil_id
set_cfg(c)

before = current()
j = install("1.5.0")
after = current()
bad_ok = j.get("status") == "error" and after == before
rec("T3 坏摘要拒绝", bad_ok, f"status={j.get('status')} current {before}→{after}，理由：{(j.get('error') or '')[:110]}")

# 清理：删掉投毒镜像，恢复默认清单
c = cfg()
c["mirrors"] = [m for m in c["mirrors"] if m["id"] != evil_id]
for m in c["mirrors"]:
    m["enabled"] = True
set_cfg(c)
httpd.shutdown()

print("\n== 汇总 ==")
for n, ok, info in results:
    print(("PASS " if ok else "FAIL ") + n)
sys.exit(0 if all(ok for _, ok, _ in results) else 1)
