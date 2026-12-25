#!/usr/bin/env python3
"""Measure real two-process throughput and memory for dragzone-cli over
loopback, end to end (hash + TLS + streaming + SHA-256 verify + finalize).

Usage: python3 scripts/bench_cli.py [size_mib] [--cli path] [--random]
Prints a small JSON report and a human summary.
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

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
CLI = os.environ.get("DRAGZONE_CLI") or os.path.join(ROOT, "build", "bin", "dragzone-cli")


def free_port():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


class Node:
    def __init__(self, name, cfg, dl, port, policy):
        self.name = name
        self.proc = subprocess.Popen(
            [CLI, "run", "--config-dir", cfg, "--download-dir", dl, "--name", name, "--port", str(port),
             "--listen", "127.0.0.1", "--no-udp", "--no-mdns", "--policy", policy],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, bufsize=1)
        self.lock = threading.Condition()
        self.events = []
        self.t = {}
        threading.Thread(target=self._read, daemon=True).start()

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
                self.events.append((time.time(), ev))
                if ev.get("event") == "transfer":
                    tr = ev["transfer"]
                    self.t.setdefault(tr["id"], []).append((time.time(), tr))
                self.lock.notify_all()

    def send(self, obj):
        self.proc.stdin.write(json.dumps(obj) + "\n")
        self.proc.stdin.flush()

    def wait(self, pred, timeout=30, start=0):
        deadline = time.time() + timeout
        with self.lock:
            while True:
                for ts, ev in self.events[start:]:
                    if pred(ev):
                        return ts, ev
                rem = deadline - time.time()
                if rem <= 0:
                    raise TimeoutError(f"{self.name}: timeout; events={[e.get('event') for _, e in self.events[-5:]]}")
                self.lock.wait(rem)

    def mark(self):
        with self.lock:
            return len(self.events)

    def rss_mb(self):
        try:
            out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(self.proc.pid)], text=True).strip()
            return int(out) / 1024.0
        except Exception:
            return 0.0

    def cpu_seconds(self):
        out = subprocess.check_output(["ps", "-o", "cputime=", "-p", str(self.proc.pid)], text=True).strip()
        parts = out.split(":")
        if len(parts) == 3:
            h, m, s = parts
        else:
            h, m, s = 0, parts[0], parts[1]
        return int(h) * 3600 + int(m) * 60 + float(s)

    def stop(self):
        try:
            self.send({"cmd": "quit"})
            self.proc.wait(timeout=4)
        except Exception:
            self.proc.kill()


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    size_mib = int(args[0]) if args else 1024
    random_fill = "--random" in sys.argv
    rounds = 1
    for a in sys.argv[1:]:
        if a.startswith("--rounds="):
            rounds = int(a.split("=")[1])
    if not os.path.exists(CLI):
        print(f"missing {CLI}; build with: go build -o build/bin/dragzone-cli ./cmd/dragzone-cli", file=sys.stderr)
        return 2
    tmp = tempfile.mkdtemp(prefix="dz-bench-")
    a = b = None
    try:
        size = size_mib << 20
        src = os.path.join(tmp, "payload.bin")
        t0 = time.time()
        with open(src, "wb") as f:
            if random_fill:
                remaining = size
                while remaining > 0:
                    chunk = os.urandom(min(8 << 20, remaining))
                    f.write(chunk)
                    remaining -= len(chunk)
            else:
                f.truncate(size)
        create_s = time.time() - t0

        pa, pb = free_port(), free_port()
        a = Node("BenchA", os.path.join(tmp, "a-cfg"), os.path.join(tmp, "a-dl"), pa, "ask")
        b = Node("BenchB", os.path.join(tmp, "b-cfg"), os.path.join(tmp, "b-dl"), pb, "accept")
        a.wait(lambda e: e.get("event") == "ready")
        b.wait(lambda e: e.get("event") == "ready")
        a.send({"cmd": "connect", "addr": f"127.0.0.1:{pb}"})
        a.wait(lambda e: e.get("event") == "connected", 6)
        b.send({"cmd": "connect", "addr": f"127.0.0.1:{pa}"})
        b.wait(lambda e: e.get("event") == "connected", 6)
        # Wait until both see each other as reachable.
        deadline = time.time() + 5
        while time.time() < deadline:
            a.send({"cmd": "peers"})
            _, ev = a.wait(lambda e: e.get("event") == "peers", 2, a.mark())
            if any(p["name"] == "BenchB" and p["reachable"] for p in ev["peers"]):
                break
            time.sleep(0.05)

        results = []
        peak = {"a": 0.0, "b": 0.0}
        for r in range(rounds):
            start = a.mark()
            start_b = b.mark()
            t_send = time.time()
            a.send({"cmd": "send", "to": "BenchB", "paths": [src]})
            ts_sent, sent_ev = a.wait(lambda e: e.get("event") == "sent", 15, start)
            tid = sent_ev["ids"][0]
            # sample RSS while waiting
            done_a = done_b = None
            stop_sampling = False

            def sampler():
                while not stop_sampling:
                    peak["a"] = max(peak["a"], a.rss_mb())
                    peak["b"] = max(peak["b"], b.rss_mb())
                    time.sleep(0.05)

            th = threading.Thread(target=sampler, daemon=True)
            th.start()
            done_b = b.wait(lambda e: e.get("event") == "transfer" and e["transfer"]["id"] == tid and e["transfer"]["state"] == "done", size_mib // 10 + 60, start_b)
            done_a = a.wait(lambda e: e.get("event") == "transfer" and e["transfer"]["id"] == tid and e["transfer"]["state"] == "done", size_mib // 10 + 60, start)
            stop_sampling = True
            th.join(timeout=1)

            # Timeline from receiver events (transferring start -> done).
            with b.lock:
                hist = [(ts, tr["state"], tr["bytes"]) for ts, tr in b.t.get(tid, [])]
            done_ts = done_b[0]
            transferring = [ts for ts, st, _ in hist if st == "transferring"]
            t_start = transferring[0] if transferring else done_ts
            wire_s = max(done_ts - t_start, 1e-6)
            end_to_end = done_ts - ts_sent
            results.append({
                "round": r + 1,
                "size_mib": size_mib,
                "transfer_seconds": round(wire_s, 3),
                "transfer_mib_per_s": round(size_mib / wire_s, 1),
                "end_to_end_seconds_incl_hash_wait": round(end_to_end, 3),
                "end_to_end_mib_per_s": round(size_mib / max(end_to_end, 1e-6), 1),
            })
            print(f"round {r+1}: {size_mib} MiB in {wire_s:.3f}s = {size_mib/wire_s:.1f} MiB/s (end-to-end incl. hashing: {end_to_end:.3f}s = {size_mib/max(end_to_end,1e-6):.1f} MiB/s)")

        dst = os.path.join(tmp, "b-dl", "payload.bin")
        h_src = sha256_file(src)
        h_dst = sha256_file(dst)
        report = {
            "size_mib": size_mib,
            "file_creation_seconds": round(create_s, 2),
            "rounds": results,
            "sha256_match": h_src == h_dst,
            "peak_rss_mb_sender": round(peak["a"], 1),
            "peak_rss_mb_receiver": round(peak["b"], 1),
        }
        print(json.dumps(report, indent=2))
        return 0 if h_src == h_dst else 1
    finally:
        for n in (a, b):
            if n:
                n.stop()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
