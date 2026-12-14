#!/usr/bin/env python3
"""本地验证「Gitea Release 更新检查」的模拟服务。

实现更新检查需要的两个只读接口：
  GET /api/v1/repos/{owner}/{repo}/releases/latest
  GET /api/v1/repos/{owner}/{repo}/releases
以及附件下载 /dl/{name}。

控制面：
  /ctl/set?tag=v1.2.0&notes=...   覆盖最新发布（内存态，无需重启）
  /ctl/reset                      回到默认数据
"""
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

PLATFORM = os.environ.get("MOCK_PLATFORM", "linux-amd64")
VERSION = os.environ.get("MOCK_VERSION", "1.2.0")

DEFAULT_STATE = {
    "tag": "v" + VERSION,
    "body": "修复若干问题，优化下载令牌校验。\n最低版本: 1.1.0",
    "assets": [
        f"jio-{VERSION}-linux-amd64.tar.gz",
        f"jio-{VERSION}-linux-arm64.tar.gz",
        f"jio-{VERSION}-windows-amd64.zip",
        f"jio-{VERSION}-darwin-arm64.tar.gz",
    ],
}
STATE = json.loads(json.dumps(DEFAULT_STATE))


def release_payload(server, rel):
    return {
        "tag_name": rel["tag"],
        "name": rel["tag"],
        "body": rel["body"],
        "html_url": f"{server}/o/r/releases/tag/{rel['tag']}",
        "draft": False,
        "prerelease": False,
        "created_at": "2026-11-12T00:00:00Z",
        "published_at": "2026-11-12T00:00:00Z",
        "assets": [
            {
                "name": name,
                "size": 1024,
                "browser_download_url": f"{server}/dl/{name}",
            }
            for name in rel["assets"]
        ],
    }


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        sys.stderr.write("[mock-gitea] " + fmt % args + "\n")

    def _reply(self, status, payload=None, raw=None):
        body = raw if raw is not None else json.dumps(payload, ensure_ascii=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/octet-stream" if raw is not None else "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _server(self):
        return f"http://{self.headers.get('Host', '127.0.0.1')}"

    def do_GET(self):
        global STATE
        parsed = urlparse(self.path)
        path = parsed.path
        server = self._server()

        if path.endswith("/releases/latest"):
            self._reply(200, release_payload(server, STATE))
            return
        if path.endswith("/releases"):
            self._reply(200, [release_payload(server, STATE)])
            return
        if path.startswith("/dl/"):
            name = path[len("/dl/"):]
            # 返回一个真实可解的 tar.gz（内含名为 jio 的文件），便于验证 --self 解包。
            if name.endswith(".tar.gz"):
                self._reply(200, raw=make_targz(name))
            else:
                self._reply(200, raw=b"pretend-binary")
            return
        if path == "/ctl/reset":
            STATE = json.loads(json.dumps(DEFAULT_STATE))
            self._reply(200, STATE)
            return
        if path == "/ctl/set":
            q = parse_qs(parsed.query)
            if "tag" in q:
                STATE["tag"] = q["tag"][0]
            if "notes" in q:
                STATE["body"] = q["notes"][0]
            if "assets" in q:
                STATE["assets"] = [a for a in q["assets"][0].split(",") if a]
            self._reply(200, STATE)
            return
        self._reply(404, {"error": "not found"})

    do_POST = do_GET


def make_targz(name):
    """构造一个只含 `jio` 的 tar.gz，内容为脚本文本（仅用于链路验证）。"""
    import io
    import tarfile

    data = b"#!/bin/sh\necho jio-mock-release\n"
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        info = tarfile.TarInfo("jio")
        info.size = len(data)
        info.mode = 0o755
        tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 9099
    print(f"mock gitea on :{port} tag={STATE['tag']}", file=sys.stderr)
    HTTPServer(("127.0.0.1", port), Handler).serve_forever()
