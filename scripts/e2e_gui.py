#!/usr/bin/env python3
"""End-to-end test of the real desktop app (DragZone.app binary, real Wails
window and engine) together with a separate dragzone-cli process.

Drives the app through its QA control endpoint (DRAGZONE_QA_CONTROL, localhost
only, enabled only when the env var is set) and drives the CLI through its
JSON stdin/stdout protocol. Uses loopback-only listeners so it also runs on
machines without Local Network permission or mDNS.

Usage:
  python3 scripts/e2e_gui.py
Env:
  DRAGZONE_APP   path to the built app binary (default: build/bin/DragZone.app/Contents/MacOS/DragZone)
  DRAGZONE_CLI   path to dragzone-cli (default: build/bin/dragzone-cli, built if missing)
"""
import hashlib
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
APP = os.environ.get("DRAGZONE_APP") or os.path.join(ROOT, "build", "bin", "DragZone.app", "Contents", "MacOS", "DragZone")
CLI = os.environ.get("DRAGZONE_CLI") or os.path.join(ROOT, "build", "bin", "dragzone-cli")


def free_port():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)
    print(f"  ok: {msg}")


class QA:
    def __init__(self, port):
        self.url = f"http://127.0.0.1:{port}/qa"

    def call(self, method, **kw):
        body = json.dumps({"method": method, **kw}).encode()
        req = urllib.request.Request(self.url, data=body, headers={"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as r:
            resp = json.loads(r.read().decode())
        if not resp.get("ok"):
            raise RuntimeError(f"QA {method} failed: {resp.get('error')}")
        return resp.get("result")

    def state(self):
        return self.call("state")


class Cli:
    def __init__(self, cfg, dl, port, name="Work Laptop"):
        self.name = name
        self.proc = subprocess.Popen(
            [CLI, "run", "--config-dir", cfg, "--download-dir", dl, "--name", name,
             "--port", str(port), "--listen", "127.0.0.1", "--no-udp", "--no-mdns", "--policy", "ask"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, bufsize=1)
        self.lock = threading.Condition()
        self.events = []
        self.ready = None
        threading.Thread(target=self._read, daemon=True).start()
        threading.Thread(target=self._read_err, daemon=True).start()

    def _read(self):
        for line in self.proc.stdout:
            line = line.strip()
            if not line:
                continue
            try:
                ev = json.loads(line)
            except Exception:
                continue
            with self.lock:
                self.events.append(ev)
                if ev.get("event") == "ready":
                    self.ready = ev
                self.lock.notify_all()

    def _read_err(self):
        for _ in self.proc.stderr:
            pass

    def send(self, obj):
        self.proc.stdin.write(json.dumps(obj) + "\n")
        self.proc.stdin.flush()

    def wait(self, pred, timeout=20, desc="event", start=0):
        deadline = time.time() + timeout
        with self.lock:
            while True:
                for ev in self.events[start:]:
                    if pred(ev):
                        return ev
                rem = deadline - time.time()
                if rem <= 0:
                    raise AssertionError(f"[{self.name}] timeout waiting for {desc}; recent: {[e.get('event') for e in self.events[-8:]]}")
                self.lock.wait(rem)

    def mark(self):
        with self.lock:
            return len(self.events)

    def wait_ready(self, timeout=10):
        self.wait(lambda e: e.get("event") == "ready", timeout, "ready")
        return self.ready

    def transfer_state(self, tid, states, timeout=30, start=0):
        ev = self.wait(lambda e: e.get("event") == "transfer" and e["transfer"]["id"] == tid and e["transfer"]["state"] in states,
                       timeout, f"transfer {tid[:8]} in {states}", start=start)
        return ev["transfer"]

    def stop(self):
        try:
            self.send({"cmd": "quit"})
            self.proc.wait(timeout=4)
        except Exception:
            self.proc.kill()


def main():
    if not os.path.exists(APP):
        print(f"app binary not found: {APP}", file=sys.stderr)
        return 2
    if not os.path.exists(CLI):
        print(f"dragzone-cli not found: {CLI} (build with: go build -o build/bin/dragzone-cli ./cmd/dragzone-cli)", file=sys.stderr)
        return 2
    tmp = tempfile.mkdtemp(prefix="dz-gui-e2e-")
    app_proc = None
    cli = None
    try:
        app_cfg, app_dl = os.path.join(tmp, "app-cfg"), os.path.join(tmp, "app-dl")
        cli_cfg, cli_dl = os.path.join(tmp, "cli-cfg"), os.path.join(tmp, "cli-dl")
        os.makedirs(app_dl); os.makedirs(cli_dl)
        qa_port, gui_port, cli_port = free_port(), free_port(), free_port()
        env = dict(os.environ,
                   DRAGZONE_CONFIG_DIR=app_cfg, DRAGZONE_DOWNLOAD_DIR=app_dl,
                   DRAGZONE_QA_CONTROL=f"127.0.0.1:{qa_port}", DRAGZONE_LISTEN="127.0.0.1",
                   DRAGZONE_PORT=str(gui_port),
                   DRAGZONE_UPDATE_API="http://127.0.0.1:9")  # unreachable feed: no external update calls in this test
        qa = QA(qa_port)

        def start_app():
            proc = subprocess.Popen([APP], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            deadline = time.time() + 20
            while True:
                try:
                    state = qa.state()
                    if state["status"]["listening"]:
                        qa.call("app_info")  # second call: make sure the new process is fully serving
                        return proc, state
                except Exception:
                    pass
                if time.time() > deadline:
                    proc.kill()
                    raise AssertionError("app did not become ready")
                time.sleep(0.15)

        def stop_app(proc):
            try:
                urllib.request.urlopen(urllib.request.Request(qa.url, data=b'{"method":"quit"}', headers={"Content-Type": "application/json"}), timeout=3).read()
            except Exception:
                pass
            try:
                proc.wait(timeout=6)
            except Exception:
                proc.kill()
                proc.wait(timeout=3)

        app_proc, st = start_app()
        gui_id = st["device"]["id"]
        gui_addr = st["status"]["primary_address"]
        print(f"app ready: id {gui_id[:8]} addr {gui_addr}")

        cli = Cli(cli_cfg, cli_dl, cli_port)
        cli_ready = cli.wait_ready()
        cli_id = cli_ready["device"]["id"]
        print(f"cli ready: id {cli_id[:8]} port {cli_port}")

        # Loopback manual connections in both directions.
        cli.send({"cmd": "connect", "addr": gui_addr})
        cli.wait(lambda e: e.get("event") == "connected", 6, "cli connected to app")
        qa.call("connect", addr=f"127.0.0.1:{cli_port}")

        def app_peer():
            for p in qa.call("peers"):
                if p["id"] == cli_id:
                    return p
            return None

        deadline = time.time() + 6
        while time.time() < deadline:
            p = app_peer()
            if p and p["reachable"]:
                break
            time.sleep(0.1)
        check(app_peer()["reachable"] and app_peer()["state"] == "unverified", "app and CLI reach each other (unverified)")

        # Files
        src = os.path.join(tmp, "src")
        os.makedirs(src)
        files = {}
        for name, size in [("report.pdf", 3 << 20), ("statement.docx", 1 << 20), ("tiny.txt", 23), ("notes.txt", 77), ("asset.glb", 12 << 20)]:
            p = os.path.join(src, name)
            with open(p, "wb") as f:
                f.write(os.urandom(size))
            files[name] = (p, sha256_file(p))

        # 1) CLI -> app, explicit accept through the engine decision API.
        print("1) CLI sends report.pdf to the app (accept)")
        start = cli.mark()
        cli.send({"cmd": "send", "to": "Mina", "paths": [files["report.pdf"][0]]})
        sent_id = cli.wait(lambda e: e.get("event") == "sent", 5, "sent", start=start)["ids"][0]
        deadline = time.time() + 10
        while time.time() < deadline:
            offers = qa.state()["offers"]
            if offers:
                break
            time.sleep(0.05)
        check(len(qa.state()["offers"]) == 1 and qa.state()["offers"][0]["file_name"] == "report.pdf", "incoming offer visible to the app UI")
        qa.call("accept", id=sent_id)
        cli.transfer_state(sent_id, {"done"}, 20, start)
        deadline = time.time() + 10
        while time.time() < deadline:
            t = [x for x in qa.state()["transfers"] if x["id"] == sent_id]
            if t and t[0]["state"] == "done":
                break
            time.sleep(0.05)
        t = [x for x in qa.state()["transfers"] if x["id"] == sent_id][0]
        check(t["state"] == "done" and t["peer_trusted"] is False, "transfer done, untrusted flag recorded")
        check(sha256_file(os.path.join(app_dl, "report.pdf")) == files["report.pdf"][1], "app received report.pdf byte-identical (SHA-256)")

        # 2) App -> CLI.
        print("2) App sends asset.glb to CLI (accept)")
        start = cli.mark()
        tid = qa.call("send", peer=cli_id, paths=[files["asset.glb"][0]])[0]
        offer = cli.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == tid, 10, "cli offer", start=start)["offer"]
        check(offer["file_name"] == "asset.glb" and offer["size"] == 12 << 20 and offer["peer_name"] == "Mina", "CLI sees offer with sender, filename, size")
        cli.send({"cmd": "accept", "transfer_id": tid})
        cli.transfer_state(tid, {"done"}, 25, start)
        deadline = time.time() + 10
        while time.time() < deadline:
            tr = [x for x in qa.state()["transfers"] if x["id"] == tid][0]
            if tr["state"] == "done":
                break
            time.sleep(0.05)
        check(tr["state"] == "done", "app reports delivered")
        check(sha256_file(os.path.join(cli_dl, "asset.glb")) == files["asset.glb"][1], "CLI received asset.glb byte-identical")

        # 3) Decline.
        print("3) CLI sends tiny.txt; app declines")
        start = cli.mark()
        cli.send({"cmd": "send", "to": "Mina", "paths": [files["tiny.txt"][0]]})
        tid3 = cli.wait(lambda e: e.get("event") == "sent", 5, "sent", start=start)["ids"][0]
        deadline = time.time() + 10
        while time.time() < deadline and not any(o["transfer_id"] == tid3 for o in qa.state()["offers"]):
            time.sleep(0.05)
        qa.call("reject", id=tid3)
        rej = cli.transfer_state(tid3, {"rejected"}, 10, start)
        check("declined" in rej["detail"].lower(), f"CLI told the transfer was declined ({rej['detail']!r})")
        check(not os.path.exists(os.path.join(app_dl, "tiny.txt")), "declined file not written")

        # 4) Pairing (both users approve; same code).
        print("4) Pairing: app verifies the CLI with a 6-digit code")
        start_a, start_c = cli.mark(), cli.mark()
        sid = qa.call("pair", peer=cli_id)
        deadline = time.time() + 8
        while time.time() < deadline:
            a_prompts, c_prompts = qa.state()["pair_prompts"], [e for e in cli.events[start_c:] if e.get("event") == "pair_prompt"]
            if a_prompts and c_prompts:
                break
            time.sleep(0.05)
        a_prompt = qa.state()["pair_prompts"][0]
        c_prompt = [e for e in cli.events[start_c:] if e.get("event") == "pair_prompt"][0]["pair_prompt"]
        check(a_prompt["code"] == c_prompt["code"] and len(a_prompt["code"]) == 7, f"both show the same code {a_prompt['code']}")
        qa.call("pair_respond", session_id=sid, approve=True)
        cli.send({"cmd": "pair_respond", "session_id": sid, "approve": True})
        cli.wait(lambda e: e.get("event") == "pair_closed" and e["pair_closed"]["ok"], 6, "cli pairing ok", start_c)
        deadline = time.time() + 6
        while time.time() < deadline:
            p = app_peer()
            if p and p["trusted"] and p["state"] == "ready":
                break
            time.sleep(0.05)
        p = app_peer()
        check(p["trusted"] and p["state"] == "ready", "app now shows the CLI as verified + ready")
        check(any(t["device_id"] == cli_id for t in qa.state()["trusted"]), "trusted peer persisted in app state")

        # 5) Auto-accept from trusted device.
        print("5) Trusted device + auto-accept policy")
        qa.call("settings", patch={"auto_accept_trusted": True})
        start = cli.mark()
        cli.send({"cmd": "send", "to": "Mina", "paths": [files["notes.txt"][0]]})
        tid5 = cli.wait(lambda e: e.get("event") == "sent", 5, "sent", start=start)["ids"][0]
        cli.transfer_state(tid5, {"done"}, 15, start)
        deadline = time.time() + 8
        while time.time() < deadline:
            tr = [x for x in qa.state()["transfers"] if x["id"] == tid5]
            if tr and tr[0]["state"] == "done":
                break
            time.sleep(0.05)
        st = qa.state()
        check(tr[0]["state"] == "done" and tr[0]["peer_trusted"] is True, "trusted transfer auto-accepted")
        check(not any(o["transfer_id"] == tid5 for o in st["offers"]), "no user prompt was needed")
        check(sha256_file(os.path.join(app_dl, "notes.txt")) == files["notes.txt"][1], "auto-accepted file intact")

        # 6) Conflict naming on the receiver.
        print("6) Same file again -> conflict-safe name")
        cli.send({"cmd": "send", "to": "Mina", "paths": [files["notes.txt"][0]]})
        deadline = time.time() + 10
        while time.time() < deadline:
            t = [x for x in qa.state()["transfers"] if x["file_name"] == "notes.txt" and x["state"] == "done" and x.get("saved_name") == "notes (1).txt"]
            if t:
                break
            time.sleep(0.05)
        check(bool(t), "second copy saved as 'notes (1).txt' without overwriting")
        check(sha256_file(os.path.join(app_dl, "notes.txt")) == files["notes.txt"][1], "original received file untouched")

        # 7) Untrust + explicit prompt again; cancel at the app during transfer.
        print("7) Untrust, then cancel a large transfer mid-flight")
        qa.call("untrust", peer=cli_id)
        qa.call("settings", patch={"auto_accept_trusted": False})
        big = os.path.join(src, "big-archive.bin")
        with open(big, "wb") as f:
            f.truncate(700 << 20)  # sparse zero file, fast to create
        start = cli.mark()
        cli.send({"cmd": "send", "to": "Mina", "paths": [big]})
        tid7 = cli.wait(lambda e: e.get("event") == "sent", 8, "sent big", start=start)["ids"][0]
        deadline = time.time() + 15
        while time.time() < deadline and not any(o["transfer_id"] == tid7 for o in qa.state()["offers"]):
            time.sleep(0.05)
        qa.call("accept", id=tid7)
        # wait until some bytes flowed, then cancel at the receiver
        deadline = time.time() + 10
        while time.time() < deadline:
            tr = [x for x in qa.state()["transfers"] if x["id"] == tid7]
            if tr and tr[0]["state"] in ("transferring", "done") and (tr[0]["bytes"] > 0 or tr[0]["state"] == "done"):
                break
            time.sleep(0.02)
        qa.call("cancel", id=tid7)
        recv = [x for x in qa.state()["transfers"] if x["id"] == tid7][0]
        sent_final = cli.transfer_state(tid7, {"cancelled", "failed", "done"}, 15, start)
        if recv["state"] == "done":
            print("  note: fast loopback finished before cancel landed; verifying hash instead")
            check(sha256_file(os.path.join(app_dl, "big-archive.bin")) == sha256_file(big), "completed big file intact")
        else:
            check(recv["state"] == "cancelled", f"receiver cancelled ({recv['state']})")
            check(sent_final["state"] == "cancelled", f"sender informed of cancellation ({sent_final['detail']!r})")
            check(not os.path.exists(os.path.join(app_dl, "big-archive.bin")), "no final file after cancel")
            pdir = os.path.join(app_dl, ".dragzone-partial")
            check(not os.listdir(pdir), "no partial files left after cancel")

        # 8) History persists across a full app restart; Clear history works.
        print("8) History survives an app restart; Clear history empties it")
        before = {t["id"]: t for t in qa.state()["transfers"] if t["state"] in ("done", "rejected", "cancelled", "failed")}
        check(len(before) >= 4, f"{len(before)} finished transfers recorded before restart")
        stop_app(app_proc)
        app_proc = None
        app_proc, st2 = start_app()
        check(st2["device"]["id"] == gui_id, "restarted app kept the same device identity")
        after = {t["id"]: t for t in st2["transfers"]}
        missing = [tid for tid in before if tid not in after]
        check(not missing, f"all {len(before)} history entries restored after restart")
        rep = after[sent_id]
        check(rep["state"] == "done" and rep["direction"] == "receive" and rep["saved_path"] == os.path.join(app_dl, "report.pdf"),
              "restored entry keeps state, direction and saved path")
        dup = [t for t in after.values() if t.get("saved_name") == "notes (1).txt"]
        check(len(dup) == 1 and dup[0]["state"] == "done" and dup[0]["bytes"] == dup[0]["size"] and dup[0]["peer_trusted"] is True,
              "restored entry keeps conflict name, verified flag and byte count")
        check(os.path.exists(os.path.join(app_cfg, "history.json")), "history.json exists in the config directory")
        mode = os.stat(os.path.join(app_cfg, "history.json")).st_mode & 0o777
        check(mode == 0o600, f"history.json permissions are 0600 (got {oct(mode)})")
        # The restarted app still sees the CLI as a peer (CLI connects to it again).
        cli.send({"cmd": "connect", "addr": gui_addr})
        cli.wait(lambda e: e.get("event") == "connected", 6, "cli reconnected after app restart", start=cli.mark())
        qa.call("connect", addr=f"127.0.0.1:{cli_port}")
        deadline = time.time() + 6
        while time.time() < deadline:
            p = app_peer()
            if p and p["reachable"]:
                break
            time.sleep(0.1)
        check(bool(app_peer() and app_peer()["reachable"]), "peer reachable again after app restart")
        check(not any(p["trusted"] for p in qa.call("peers") if p["id"] == cli_id), "the peer untrusted in step 7 stays untrusted after restart")

        # Clear history via the same engine method the UI button calls.
        qa.call("clear_history")
        left = [t for t in qa.state()["transfers"] if t["state"] in ("done", "rejected", "cancelled", "failed")]
        check(left == [], "Clear history removed every finished transfer")
        hf = json.load(open(os.path.join(app_cfg, "history.json")))
        check(hf.get("entries") == [] or hf.get("entries") is None, "history.json emptied on disk")
        stop_app(app_proc)
        app_proc = None
        app_proc, st3 = start_app()
        left3 = [t for t in st3["transfers"] if t["state"] in ("done", "rejected", "cancelled", "failed")]
        check(left3 == [], "cleared history stays empty after another restart")

        # The third launch starts with an empty peer table again: reconnect both ways.
        cli.send({"cmd": "connect", "addr": gui_addr})
        cli.wait(lambda e: e.get("event") == "connected", 6, "cli reconnected for folder test", start=cli.mark())
        qa.call("connect", addr=f"127.0.0.1:{cli_port}")
        deadline = time.time() + 6
        while time.time() < deadline:
            p = app_peer()
            if p and p["reachable"]:
                break
            time.sleep(0.1)
        check(bool(app_peer() and app_peer()["reachable"]), "peer reachable for the folder test")

        # 9) Dropping a folder compresses it to ZIP and sends the archive.
        print("9) Folder is compressed to ZIP and delivered")
        folder = os.path.join(src, "Project Folder")
        os.makedirs(os.path.join(folder, "nested"), exist_ok=True)
        with open(os.path.join(folder, "readme.txt"), "w") as f:
            f.write("hello from a folder")
        nested_data = os.urandom(300000)
        with open(os.path.join(folder, "nested", "data.bin"), "wb") as f:
            f.write(nested_data)
        start = cli.mark()
        tid9 = qa.call("send", peer=cli_id, paths=[folder])[0]
        offer9 = cli.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == tid9, 15, "folder offer", start=start)["offer"]
        check(offer9["file_name"] == "Project Folder.zip" and offer9["size"] > 0, f"folder offered as {offer9['file_name']} ({offer9['size']} bytes)")
        cli.send({"cmd": "accept", "transfer_id": tid9})
        cli.transfer_state(tid9, {"done"}, 25, start)
        recv9 = cli_dl_path = os.path.join(cli_dl, "Project Folder.zip")
        with zipfile.ZipFile(cli_dl_path) as zf:
            names = zf.namelist()
            readme = zf.read("Project Folder/readme.txt").decode()
            nested = zf.read("Project Folder/nested/data.bin")
        check("Project Folder/readme.txt" in names and "Project Folder/nested/data.bin" in names, f"ZIP contains the folder tree ({len(names)} entries)")
        check(readme == "hello from a folder" and nested == nested_data, "ZIP entry contents match the original folder")
        deadline = time.time() + 8
        while time.time() < deadline:
            tr9 = [x for x in qa.state()["transfers"] if x["id"] == tid9]
            if tr9 and tr9[0]["state"] == "done":
                break
            time.sleep(0.05)
        check(tr9[0]["state"] == "done" and tr9[0]["file_name"] == "Project Folder.zip", "sender history records the delivered ZIP")
        check(os.path.isdir(folder) and open(os.path.join(folder, "readme.txt")).read() == "hello from a folder", "original folder is untouched")

        print("ALL GUI+CLI E2E CHECKS PASSED")
        return 0
    except Exception as e:
        print("GUI E2E FAILED:", e, file=sys.stderr)
        return 1
    finally:
        if cli:
            cli.stop()
        if app_proc:
            try:
                urllib.request.urlopen(urllib.request.Request(QA(qa_port).url, data=b'{"method":"quit"}', headers={"Content-Type": "application/json"}), timeout=3).read()
            except Exception:
                pass
            try:
                app_proc.wait(timeout=5)
            except Exception:
                app_proc.kill()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
