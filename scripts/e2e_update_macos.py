#!/usr/bin/env python3
"""End-to-end test of DragZone's macOS in-app updater.

Builds the current app and a fake newer release (version 0.99.0) from this
repository, serves a GitHub-Releases-shaped feed on localhost, launches the
"installed" copy, asks it to update itself through its QA endpoint, and checks
that it relaunches from the same bundle path reporting 0.99.0 with a valid
signature. Requires macOS + Wails CLI + Xcode CLT.

Usage: python3 scripts/e2e_update_macos.py
"""
import hashlib
import http.server
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
NEXT_VERSION = "0.99.0"
WAILS = shutil.which("wails") or os.path.join(os.path.expanduser("~"), "go", "bin", "wails")


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def current_version():
    src = open(os.path.join(ROOT, "internal", "version", "version.go")).read()
    m = re.search(r'var Version = "([^"]+)"', src)
    return m.group(1) if m else "0.0.0"


def wails_build(version=None):
    env = dict(os.environ, PATH=os.path.dirname(WAILS) + os.pathsep + os.environ.get("PATH", ""))
    cmd = [WAILS, "build", "-platform", "darwin/universal", "-s", "-skipbindings", "-clean", "-trimpath"]
    if version:
        cmd += ["-ldflags", f"-X dragzone/internal/version.Version={version}"]
    r = subprocess.run(cmd, cwd=ROOT, env=env, capture_output=True, text=True)
    if r.returncode != 0:
        sys.stderr.write(r.stdout[-2000:] + "\n" + r.stderr[-2000:])
        raise RuntimeError("wails build failed")


class Feed(http.server.BaseHTTPRequestHandler):
    root = None
    tag = "v" + NEXT_VERSION

    def log_message(self, *a):
        pass

    def do_GET(self):
        if self.path == "/repos/sonedxe/dragzone/releases/latest":
            ver = self.tag.lstrip("v")
            zp = os.path.join(self.root, f"DragZone-{ver}-macos-universal.zip")
            sp = os.path.join(self.root, "SHA256SUMS.txt")
            assets = [
                {"name": f"DragZone-{ver}-macos-universal.zip", "browser_download_url": f"http://127.0.0.1:{self.server.server_port}/dl/DragZone-{ver}-macos-universal.zip", "size": os.path.getsize(zp), "content_type": "application/zip"},
                {"name": "SHA256SUMS.txt", "browser_download_url": f"http://127.0.0.1:{self.server.server_port}/dl/SHA256SUMS.txt", "size": os.path.getsize(sp), "content_type": "text/plain"},
            ]
            body = json.dumps({
                "tag_name": self.tag, "name": "DragZone " + self.tag,
                "body": "DragZone " + self.tag + "\n\nTest release produced by scripts/e2e_update_macos.py.\n- Exercises one-click self-update.",
                "html_url": "https://github.com/sonedxe/dragzone/releases/tag/" + self.tag,
                "published_at": "2026-12-26T10:00:00Z", "draft": False, "prerelease": False, "assets": assets,
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        elif self.path.startswith("/dl/"):
            p = os.path.join(self.root, os.path.basename(self.path))
            if not os.path.exists(p):
                self.send_response(404)
                self.end_headers()
                return
            data = open(p, "rb").read()
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.send_header("Content-Type", "application/octet-stream")
            self.end_headers()
            for i in range(0, len(data), 262144):
                self.wfile.write(data[i:i + 262144])
                self.wfile.flush()
        else:
            self.send_response(404)
            self.end_headers()


def qa(port, method, timeout=30, **kw):
    body = json.dumps({"method": method, **kw}).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}/qa", data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        resp = json.loads(r.read().decode())
    if not resp.get("ok"):
        raise RuntimeError(f"QA {method}: {resp.get('error')}")
    return resp.get("result")


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)
    print("  ok:", msg)


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def wait_for(desc, timeout, fn):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            v = fn()
            if v:
                return v
        except Exception as e:  # noqa
            last = e
        time.sleep(0.2)
    raise AssertionError(f"timed out waiting for {desc} ({last})")


def main():
    if sys.platform != "darwin":
        print("this test only runs on macOS", file=sys.stderr)
        return 2
    if not os.path.exists(WAILS):
        print(f"wails CLI not found at {WAILS}", file=sys.stderr)
        return 2
    cur = current_version()
    print(f"current version {cur}; fake next version {NEXT_VERSION}")
    tmp = tempfile.mkdtemp(prefix="dz-update-e2e-")
    feed_srv = None
    app_proc = None
    try:
        install_dir = os.path.join(tmp, "install")
        os.makedirs(install_dir)
        qa_port = free_port()

        print("1) building current app")
        wails_build(None)
        shutil.copytree(os.path.join(ROOT, "build", "bin", "DragZone.app"), os.path.join(install_dir, "DragZone.app"), symlinks=True)

        print(f"2) building fake next app ({NEXT_VERSION}) and preparing feed")
        wails_build(NEXT_VERSION)
        feed_root = os.path.join(tmp, "feed")
        os.makedirs(feed_root)
        shutil.copytree(os.path.join(ROOT, "build", "bin", "DragZone.app"), os.path.join(feed_root, "DragZone.app"), symlinks=True)
        zip_name = f"DragZone-{NEXT_VERSION}-macos-universal.zip"
        subprocess.run(["zip", "-qry", os.path.join(feed_root, zip_name), "DragZone.app"], cwd=feed_root, check=True)
        zip_path = os.path.join(feed_root, zip_name)
        with open(os.path.join(feed_root, "SHA256SUMS.txt"), "w") as f:
            f.write(f"{sha256_file(zip_path)}  {zip_name}\n")

        Feed.root = feed_root
        feed_srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Feed)
        threading.Thread(target=feed_srv.serve_forever, daemon=True).start()
        feed_url = f"http://127.0.0.1:{feed_srv.server_port}"

        env = dict(os.environ,
                   DRAGZONE_CONFIG_DIR=os.path.join(tmp, "cfg"),
                   DRAGZONE_DOWNLOAD_DIR=os.path.join(tmp, "dl"),
                   DRAGZONE_QA_CONTROL=f"127.0.0.1:{qa_port}",
                   DRAGZONE_UPDATE_API=feed_url,
                   DRAGZONE_LISTEN="127.0.0.1")
        exe = os.path.join(install_dir, "DragZone.app", "Contents", "MacOS", "DragZone")

        def start():
            p = subprocess.Popen([exe], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            wait_for("app ready", 20, lambda: qa(qa_port, "state", timeout=2)["status"]["listening"])
            return p

        print("3) launching installed app")
        app_proc = start()
        old_pid = app_proc.pid
        info = wait_for("update check", 15, lambda: (lambda i: i if i and i.get("available") else None)(qa(qa_port, "update_info", timeout=2)))
        check(info["current_version"] == cur and info["latest_version"] == NEXT_VERSION, f"{cur} sees {NEXT_VERSION} as available")
        check(info["asset_name"] == zip_name and info["can_install"] is True, f"universal asset selected ({info['asset_name']})")
        ai = qa(qa_port, "app_info")
        check(ai["universal"] is True, "running app is a universal binary")
        check(ai["version"] == cur and ai["protocol"] == 1, "app info reports current version and DZP/1")

        print("4) installing update (download -> SHA-256 verify -> extract -> codesign -> swap -> relaunch)")
        qa(qa_port, "install_update", timeout=120)
        wait_for("old app exit", 20, lambda: app_proc.poll() is not None)
        st = wait_for("relaunched app", 25, lambda: (lambda s: s if s["device"]["app_version"] == NEXT_VERSION else None)(qa(qa_port, "state", timeout=2)))
        new_pid = subprocess.check_output(["pgrep", "-f", os.path.join(install_dir, "DragZone.app", "Contents", "MacOS", "DragZone")], text=True).split()
        check(any(int(p) != old_pid for p in new_pid), "app relaunched as a new process from the same bundle path")
        check(st["device"]["app_version"] == NEXT_VERSION, f"relaunched app reports version {NEXT_VERSION}")
        ai2 = qa(qa_port, "app_info")
        check(ai2["version"] == NEXT_VERSION and ai2["universal"] is True, "updated bundle is still universal")

        bundle = os.path.join(install_dir, "DragZone.app")
        check(subprocess.run(["codesign", "--verify", "--deep", "--strict", bundle], capture_output=True).returncode == 0, "updated bundle passes codesign verification")
        out = subprocess.check_output(["lipo", "-archs", os.path.join(bundle, "Contents", "MacOS", "DragZone")], text=True)
        check("arm64" in out and "x86_64" in out, "updated executable contains arm64 and x86_64")
        check(not os.path.exists(bundle + ".updating-backup"), "backup bundle removed after swap")

        up = wait_for("up-to-date check on new version", 12, lambda: (lambda i: i if i and i.get("up_to_date") else None)(qa(qa_port, "update_info", timeout=2)))
        check(up["current_version"] == NEXT_VERSION and up["available"] is False, "new version reports itself up to date")

        print("ALL UPDATE E2E CHECKS PASSED")
        return 0
    except Exception as e:
        print("UPDATE E2E FAILED:", e, file=sys.stderr)
        return 1
    finally:
        if feed_srv:
            feed_srv.shutdown()
        try:
            qa(qa_port, "quit", timeout=3)
        except Exception:
            pass
        time.sleep(0.6)
        subprocess.run(["pkill", "-f", os.path.join(tmp, "install", "DragZone.app", "Contents", "MacOS", "DragZone")], capture_output=True)
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
