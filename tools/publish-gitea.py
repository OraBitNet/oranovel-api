#!/usr/bin/env python3
"""把发行包发布成 Gitea Release。

用法：
    export GITEA_TOKEN=...                       # 仓库写权限的 token
    python tools/publish-gitea.py --version v1.0.0 \\
        --files dist/jio-1.0.0-linux-amd64.tar.gz dist/jio-1.0.0-linux-amd64.tar.gz.sha256

    # 私有实例/别的仓库
    python tools/publish-gitea.py --server https://git.example.com \\
        --repo owner/repo --version v1.0.0 --files ...

行为：
  1. 若同 tag 的 Release 已存在，则复用（不重复创建）；
  2. 逐个上传附件，同名附件已存在时跳过；
  3. Release 正文默认由 --notes 指定，未指定时从 --notes-file 读取，
     都没有则用 `--version` 自动生成；正文里的 `最低版本: x.y.z` 会被
     `jio update` 识别为强制升级阈值。

只依赖标准库，CI 与本地都能直接跑。
"""
import argparse
import json
import mimetypes
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
import uuid


class Client:
    def __init__(self, server, repo, token):
        self.server = server.rstrip("/")
        self.repo = repo.strip("/")
        self.token = token

    def request(self, method, path, data=None, headers=None, raw=False):
        url = f"{self.server}/api/v1/repos/{self.repo}{path}"
        req = urllib.request.Request(url, data=data, method=method)
        req.add_header("Authorization", "token " + self.token)
        req.add_header("Accept", "application/json")
        for k, v in (headers or {}).items():
            req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
                body = resp.read()
                return json.loads(body) if (body and not raw) else body
        except urllib.error.HTTPError as e:
            detail = e.read().decode("utf-8", "replace")
            raise RuntimeError(f"{method} {path} -> {e.code}: {detail[:400]}") from None

    def get_release(self, tag):
        try:
            return self.request("GET", f"/releases/tags/{tag}")
        except RuntimeError as e:
            if "-> 404" in str(e):
                return None
            raise

    def create_release(self, tag, name, body, prerelease):
        payload = json.dumps({
            "tag_name": tag,
            "name": name,
            "body": body,
            "draft": False,
            "prerelease": prerelease,
        }).encode()
        return self.request("POST", "/releases", data=payload,
                            headers={"Content-Type": "application/json"})

    def upload_asset(self, release_id, path):
        name = os.path.basename(path)
        boundary = "----jio" + uuid.uuid4().hex
        ctype = mimetypes.guess_type(name)[0] or "application/octet-stream"
        with open(path, "rb") as f:
            content = f.read()
        parts = [
            f"--{boundary}\r\n".encode(),
            f'Content-Disposition: form-data; name="attachment"; filename="{name}"\r\n'.encode(),
            f"Content-Type: {ctype}\r\n\r\n".encode(),
            content,
            f"\r\n--{boundary}--\r\n".encode(),
        ]
        body = b"".join(parts)
        return self.request(
            "POST",
            f"/releases/{release_id}/assets?name={urllib.parse.quote(name)}",
            data=body,
            headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
        )


def main():
    ap = argparse.ArgumentParser(description="发布 Jio 发行包到 Gitea Release")
    ap.add_argument("--server", default=os.environ.get("GITEA_SERVER", "https://git.orabit.net"))
    ap.add_argument("--repo", default=os.environ.get("GITEA_REPO", "kate522/Jio-OraBit-go"))
    ap.add_argument("--token", default=os.environ.get("GITEA_TOKEN", ""))
    ap.add_argument("--version", required=True, help="tag，例如 v1.0.0")
    ap.add_argument("--files", nargs="+", required=True, help="要上传的附件")
    ap.add_argument("--name", default="", help="Release 标题，默认与 tag 相同")
    ap.add_argument("--notes", default="", help="Release 正文（更新说明）")
    ap.add_argument("--notes-file", default="", help="从文件读取正文")
    ap.add_argument("--prerelease", action="store_true")
    args = ap.parse_args()

    if not args.token:
        sys.exit("缺少 token：设置 GITEA_TOKEN 或传 --token")

    if args.notes_file:
        with open(args.notes_file, encoding="utf-8") as f:
            body = f.read()
    elif args.notes:
        body = args.notes
    else:
        body = f"Jio {args.version}\n"

    missing = [f for f in args.files if not os.path.isfile(f)]
    if missing:
        sys.exit("附件不存在：" + ", ".join(missing))

    client = Client(args.server, args.repo, args.token)
    rel = client.get_release(args.version)
    if rel is None:
        rel = client.create_release(args.version, args.name or args.version, body, args.prerelease)
        print(f"已创建 Release {args.version}（id={rel['id']}）")
    else:
        print(f"复用已有 Release {args.version}（id={rel['id']}）")

    existing = {a["name"] for a in rel.get("assets") or []}
    for path in args.files:
        name = os.path.basename(path)
        if name in existing:
            print(f"跳过（已存在）：{name}")
            continue
        asset = client.upload_asset(rel["id"], path)
        size = asset.get("size", 0)
        print(f"已上传：{name}（{size/1024/1024:.1f} MB）")

    print(f"\n完成：{args.server}/{args.repo}/releases/tag/{args.version}")


if __name__ == "__main__":
    main()
