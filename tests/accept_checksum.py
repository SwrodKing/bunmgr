#!/usr/bin/env python3
"""T3 验收：校验环节必须拒绝「资产被换」与「清单被投毒」两种情况。

两个子用例，对应校验链上两个不同的闸口：

  T3a  资产是假的，清单来自 GitHub 上游（真摘要）→ 期望命中「sha256 不符」
  T3b  资产是假的，清单也由投毒镜像自己给（假摘要）→ 期望命中「校验源互相矛盾」
       或「sha256 不符」（取决于 GitHub 直连此刻是否可达，两者都算拒绝）

判据（三条同时成立才算通过）：
  1. 任务 status == "error"
  2. current 软链没变
  3. 版本目录 versions/<目标版本>/ 没有被创建

用法：
  python3 tests/accept_checksum.py <socket> <var_dir>
"""
import http.client
import http.server
import json
import os
import socket
import socketserver
import sys
import threading

SOCK, VAR_DIR = sys.argv[1], sys.argv[2]
TARGET = "1.4.4"          # 未安装的版本：一旦误装成功，三条判据都会暴露
FAKE = b"#!/bin/sh\nexec /bin/false\n" * 4096


class UnixConn(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=300)
        self.upath = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(300)
        s.connect(self.upath)
        self.sock = s


def api(method, path, body=None):
    c = UnixConn(SOCK)
    data = json.dumps(body).encode() if body is not None else None
    hdr = {"Content-Type": "application/json"} if data else {}
    c.request(method, path, body=data, headers=hdr)
    r = c.getresponse()
    raw = r.read().decode()
    return json.loads(raw) if raw.strip() else {}


def current():
    p = os.path.join(VAR_DIR, "runtime", "current")
    try:
        return os.path.basename(os.readlink(p))
    except OSError:
        return ""


def version_dir(v):
    return os.path.join(VAR_DIR, "runtime", "versions", v)


def wait_job(jid, limit=180):
    import time
    t0 = time.time()
    while time.time() - t0 < limit:
        j = api("GET", "/api/job?id=" + jid)
        if j.get("status") in ("done", "error"):
            return j
        time.sleep(0.5)
    return {"status": "timeout", "error": "wait_job 超时"}


class Handler(http.server.BaseHTTPRequestHandler):
    sums = b""
    hits = []

    def do_GET(self):
        Handler.hits.append(self.path)
        if self.path.endswith("SHASUMS256.txt"):
            body = Handler.sums
        elif self.path.endswith(".zip"):
            body = FAKE
        else:
            self.send_response(404)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


httpd = Server(("127.0.0.1", 0), Handler)
PORT = httpd.server_address[1]
threading.Thread(target=httpd.serve_forever, daemon=True).start()

orig = api("GET", "/api/config")
results = []


def rec(name, ok, info):
    results.append((name, ok))
    print(("  [OK] " if ok else "  [FAIL] ") + name + "：" + info)


def use_evil(sum_url):
    """只启用投毒镜像。资产 URL 必须含 {version}（面板的配置校验强制要求），
    所以 mock server 用后缀匹配，任何路径都能中。"""
    c = json.loads(json.dumps(orig))
    c["mirrors"] = [{
        "id": "evil-test", "name": "投毒镜像（验收用）", "kind": "zip",
        "asset": "http://127.0.0.1:%d/bun-v{version}/bun-linux-x64.zip" % PORT,
        "sum": sum_url, "enabled": True, "builtin": False, "note": "验收用，结束后自动移除",
    }]
    r = api("POST", "/api/config", c)
    assert r.get("ok") is True, "写入投毒镜像配置失败：%s" % r


def run_case(tag, sum_bytes, sum_url_tpl):
    Handler.sums = sum_bytes
    Handler.hits = []
    use_evil(sum_url_tpl)
    before = current()
    r = api("POST", "/api/install", {"version": TARGET})
    if not r.get("job"):
        rec(tag, False, "install 未返回 job：%s" % json.dumps(r, ensure_ascii=False))
        return
    j = wait_job(r["job"])
    after = current()
    made_dir = os.path.isdir(version_dir(TARGET))
    ok = (j.get("status") == "error" and after == before and not made_dir)
    rec(tag, ok, "status=%s current %s→%s 版本目录被建=%s 请求数=%d\n          理由：%s" % (
        j.get("status"), before, after, made_dir, len(Handler.hits),
        (j.get("error") or "")[:200]))
    for ln in (j.get("lines") or [])[-5:]:
        print("          " + ln)


print("== T3 前置：当前 current = %r ==" % current())
print("== 投毒镜像端口 %d，假资产 %d 字节 ==" % (PORT, len(FAKE)))

# ---- T3a：资产假、清单真（清单来自 GitHub 上游，投毒镜像不给 sum）----------
print("\n== T3a 假资产 + 上游真清单 ==")
run_case("T3a sha 不符必须拒绝", b"", "")

# ---- T3b：资产假、清单也假（投毒镜像自带错摘要）--------------------------
print("\n== T3b 假资产 + 投毒清单 ==")
bad_sums = ("0" * 64 + "  bun-linux-x64.zip\n").encode()
run_case("T3b 清单投毒必须拒绝", bad_sums,
         "http://127.0.0.1:%d/bun-v{version}/SHASUMS256.txt" % PORT)

# ---- 还原 ---------------------------------------------------------------
r = api("POST", "/api/config", orig)
print("\n== 还原配置：%s ==" % ("ok" if r.get("ok") else r))
httpd.shutdown()

print("\n== 汇总 ==")
for n, ok in results:
    print(("PASS " if ok else "FAIL ") + n)
sys.exit(0 if results and all(ok for _, ok in results) else 1)
