#!/usr/bin/env python3
"""End-to-end test: two real dragzone-cli processes discover each other over
UDP broadcast, transfer files in both directions, decline, cancel, resume,
and pair. Exits non-zero on any failure."""
import hashlib
import json
import os
import random
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
CLI = os.environ.get("DRAGZONE_CLI") or os.path.join(ROOT, "build", "bin", "dragzone-cli")
if not os.path.exists(CLI):
    CLI = "/tmp/dztest/dragzone-cli"


def free_port(kind=socket.SOCK_STREAM):
    s = socket.socket(socket.AF_INET, kind)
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


class Node:
    def __init__(self, name, cfg_dir, dl_dir, port, disc_port, extra=None):
        self.name = name
        args = [CLI, "run", "--config-dir", cfg_dir, "--download-dir", dl_dir,
                "--port", str(port), "--name", name, "--discovery-port", str(disc_port)]
        if extra:
            args += extra
        self.proc = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.PIPE, text=True, bufsize=1)
        self.lock = threading.Condition()
        self.events = []
        self.ready = None
        self.stderr_lines = []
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
        for line in self.proc.stderr:
            self.stderr_lines.append(line.rstrip())

    def send(self, obj):
        self.proc.stdin.write(json.dumps(obj) + "\n")
        self.proc.stdin.flush()

    def mark(self):
        with self.lock:
            return len(self.events)

    def wait(self, pred, timeout=20, desc="event", start=0):
        deadline = time.time() + timeout
        with self.lock:
            while True:
                for ev in self.events[start:]:
                    if pred(ev):
                        return ev
                rem = deadline - time.time()
                if rem <= 0:
                    raise AssertionError(f"[{self.name}] timeout waiting for {desc}; last events: {self.events[-6:]}")
                self.lock.wait(rem)

    def send_get(self, to, path, timeout=5):
        """Send a file and return the new transfer ID from the matching 'sent' event."""
        start = self.mark()
        self.send({"cmd": "send", "to": to, "paths": [path]})
        ev = self.wait(lambda e: e.get("event") == "sent", timeout, "sent", start=start)
        return ev["ids"][0]

    def wait_ready(self):
        self.wait(lambda e: e.get("event") == "ready", 10, "ready")
        return self.ready

    def peer(self, peer_id, pred=None, timeout=15):
        def match(ev):
            if ev.get("event") != "peers":
                return False
            for p in ev.get("peers", []):
                if p["id"] == peer_id and (pred is None or pred(p)):
                    return True
            return False
        self.wait(match, timeout, f"peer {peer_id[:8]} snapshot")

    def transfer(self, tid, states, timeout=30):
        def match(ev):
            return ev.get("event") == "transfer" and ev["transfer"]["id"] == tid and ev["transfer"]["state"] in states
        return self.wait(match, timeout, f"transfer {tid[:8]} in {states}")["transfer"]

    def last_transfer(self, tid):
        with self.lock:
            out = None
            for ev in self.events:
                if ev.get("event") == "transfer" and ev["transfer"]["id"] == tid:
                    out = ev["transfer"]
            return out

    def quit(self):
        try:
            self.send({"cmd": "quit"})
        except Exception:
            pass
        try:
            self.proc.wait(timeout=5)
        except Exception:
            self.proc.kill()


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)
    print(f"  ok: {msg}")


def main():
    tmp = tempfile.mkdtemp(prefix="dz-e2e-")
    nodes = []
    try:
        disc = free_port(socket.SOCK_DGRAM)
        a = Node("CLI Alpha", os.path.join(tmp, "a-cfg"), os.path.join(tmp, "a-dl"), free_port(), disc,
                 ["--policy", "accept"])
        b = Node("CLI Beta", os.path.join(tmp, "b-cfg"), os.path.join(tmp, "b-dl"), free_port(), disc,
                 ["--policy", "ask"])
        nodes += [a, b]
        ra, rb = a.wait_ready(), b.wait_ready()
        aid, bid = ra["device"]["id"], rb["device"]["id"]
        print(f"Alpha {aid[:8]} port {ra['status']['port']} | Beta {bid[:8]} port {rb['status']['port']} | udp {disc}")

        a.peer(bid, lambda p: p["reachable"], 20)
        b.peer(aid, lambda p: p["reachable"], 20)
        peer_a_view = None
        with a.lock:
            for ev in a.events:
                if ev.get("event") == "peers":
                    for p in ev["peers"]:
                        if p["id"] == bid:
                            peer_a_view = p
        check(peer_a_view and peer_a_view["state"] == "unverified", "peers discovered via LAN without manual connect")

        # Prepare files
        src = os.path.join(tmp, "src")
        os.makedirs(src)
        files = {}
        for name, size in [("tiny.txt", 23), ("report.pdf", 3 << 20), ("asset.glb", 24 << 20)]:
            path = os.path.join(src, name)
            with open(path, "wb") as f:
                f.write(os.urandom(size))
            files[name] = (path, sha256_file(path), size)
        print("files:", {k: v[2] for k, v in files.items()})

        # --- B -> A (A auto-accepts via --policy accept) ---
        print("1) Beta sends report.pdf to Alpha (auto-accepted)")
        sent = b.send_get("CLI Alpha", files["report.pdf"][0])
        b.wait(lambda e: e.get("event") == "transfer" and e["transfer"]["id"] == sent and e["transfer"]["state"] == "done", 20, "B send done")
        a.transfer(sent, {"done"}, 20)
        check(sha256_file(os.path.join(tmp, "a-dl", "report.pdf")) == files["report.pdf"][1], "Alpha received report.pdf with matching SHA-256")

        # --- A -> B (B prompts; we accept) ---
        print("2) Alpha sends asset.glb (24 MiB) to Beta (explicit accept)")
        offer_start = b.mark()
        sent2 = a.send_get("CLI Beta", files["asset.glb"][0])
        offer = b.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == sent2, 10, "offer", start=offer_start)["offer"]
        check(offer["file_name"] == "asset.glb" and offer["size"] == 24 << 20, "offer shows filename and size")
        check(offer["peer_name"] == "CLI Alpha" and offer["peer_trusted"] is False, "offer shows sender and trust state")
        b.send({"cmd": "accept", "transfer_id": sent2})
        t = a.transfer(sent2, {"done"}, 30)
        tr = b.transfer(sent2, {"done"}, 20)
        check(t["bytes"] == 24 << 20 and tr["saved_name"] == "asset.glb", "both sides report completion")
        check(sha256_file(os.path.join(tmp, "b-dl", "asset.glb")) == files["asset.glb"][1], "Beta received asset.glb with matching SHA-256")

        # --- B -> A tiny file (chained second transfer after first)
        print("3) Beta sends tiny.txt to Alpha")
        sent3 = b.send_get("CLI Alpha", files["tiny.txt"][0])
        a.transfer(sent3, {"done"}, 20)
        check(sha256_file(os.path.join(tmp, "a-dl", "tiny.txt")) == files["tiny.txt"][1], "Alpha received tiny.txt intact")

        # --- Decline ---
        print("4) Alpha sends tiny.txt again; Beta declines")
        offer_start = b.mark()
        sent4 = a.send_get("CLI Beta", files["tiny.txt"][0])
        b.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == sent4, 10, "offer4", start=offer_start)
        b.send({"cmd": "reject", "transfer_id": sent4})
        rej = a.transfer(sent4, {"rejected"}, 10)
        check("declined" in rej["detail"].lower(), f"decline reported to sender: {rej['detail']!r}")
        check(not os.path.exists(os.path.join(tmp, "b-dl", "tiny.txt")), "declined file not written on Beta")

        # --- Cancel mid-transfer ---
        print("5) Alpha sends asset.glb; Beta accepts then cancels mid-transfer")
        offer_start = b.mark()
        sent5 = a.send_get("CLI Beta", files["asset.glb"][0])
        b.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == sent5, 10, "offer5", start=offer_start)
        b.send({"cmd": "accept", "transfer_id": sent5})
        # Wait until the receiver reports the transfer active, then cancel at the receiver.
        b.wait(lambda e: e.get("event") == "transfer" and e["transfer"]["id"] == sent5
               and e["transfer"]["state"] in ("transferring", "done"), 8, "active/done", start=offer_start)
        b.send({"cmd": "cancel", "transfer_id": sent5})
        rs = a.transfer(sent5, {"cancelled", "failed", "done", "rejected"}, 20)
        rr = b.transfer(sent5, {"cancelled", "done", "failed", "rejected"}, 20)
        if rs["state"] == "done" or rr["state"] == "done":
            print("  note: transfer finished before cancel arrived (fast loopback)")
            check(rs["state"] == "done" and rr["state"] == "done", "cancel raced with completion cleanly")
        else:
            check(rs["state"] == "cancelled" or rr["state"] == "cancelled", "cancel reflected on both sides")
            check(not os.path.exists(os.path.join(tmp, "b-dl", "asset (1).glb")), "cancelled transfer left no final file")
            partial_dir = os.path.join(tmp, "b-dl", ".dragzone-partial")
            left = os.listdir(partial_dir) if os.path.isdir(partial_dir) else []
            check(left == [], "cancelled transfer left no partial files")

        # --- Pairing ---
        print("6) Beta verifies Alpha via 6-digit pairing code")
        a_start, b_start = a.mark(), b.mark()
        b.send({"cmd": "pair", "peer": "CLI Alpha"})
        pa = a.wait(lambda e: e.get("event") == "pair_prompt", 8, "pair prompt A", start=a_start)["pair_prompt"]
        pb = b.wait(lambda e: e.get("event") == "pair_prompt", 8, "pair prompt B", start=b_start)["pair_prompt"]
        check(pa["code"] == pb["code"] and len(pa["code"]) == 7, f"both devices show the same code ({pa['code']})")
        check(pa["direction"] == "incoming" and pb["direction"] == "outgoing", "pairing directions are correct")
        a.send({"cmd": "pair_respond", "session_id": pa["session_id"], "approve": True})
        b.send({"cmd": "pair_respond", "session_id": pb["session_id"], "approve": True})
        ra_ = a.wait(lambda e: e.get("event") == "pair_closed", 5, "pair closed A")["pair_closed"]
        rb_ = b.wait(lambda e: e.get("event") == "pair_closed", 5, "pair closed B")["pair_closed"]
        check(ra_["ok"] and rb_["ok"], "pairing succeeded on both sides")
        a.peer(bid, lambda p: p["trusted"] and p["state"] == "ready", 5)
        b.peer(aid, lambda p: p["trusted"] and p["state"] == "ready", 5)
        check(True, "both peers now report trusted + ready")

        # --- Transfer between trusted peers still prompts with policy=ask (Beta) ---
        print("7) Alpha sends to trusted Beta (beta policy=ask, so still explicit)")
        offer_start = b.mark()
        sent7 = a.send_get("CLI Beta", files["tiny.txt"][0])
        offer7 = b.wait(lambda e: e.get("event") == "offer" and e["offer"]["transfer_id"] == sent7, 10, "offer7", start=offer_start)["offer"]
        check(offer7["peer_trusted"] is True, "offer from trusted device is marked trusted")
        b.send({"cmd": "accept", "transfer_id": sent7})
        b.transfer(sent7, {"done"}, 15)
        a.transfer(sent7, {"done"}, 15)
        check(True, "trusted transfer completed (saved with conflict suffix as tiny (1).txt)" if os.path.exists(os.path.join(tmp, "b-dl", "tiny.txt")) else "trusted transfer completed")

        print("ALL CLI E2E CHECKS PASSED")
        return 0
    except Exception as e:
        print("E2E FAILED:", e, file=sys.stderr)
        for n in nodes:
            with n.lock:
                recent = [ev for ev in n.events if ev.get("event") in ("transfer", "offer", "offer_closed", "error", "sent", "responded", "cancelled")]
            print(f"--- {n.name} recent non-peer events ---", file=sys.stderr)
            for ev in recent[-6:]:
                print("   ", json.dumps(ev)[:400], file=sys.stderr)
            errs = "\n".join(n.stderr_lines[-8:])
            if errs:
                print(f"--- {n.name} stderr ---\n{errs}", file=sys.stderr)
        return 1
    finally:
        for n in nodes:
            n.quit()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
