#!/usr/bin/env python3
"""A raw-protocol probe of a Kafka broker, run on the host that runs estol (python3 only, nothing installed). It is NOT a Kafka client: it
speaks two requests of the old non-flexible protocol that Kafka 3.9 still serves, Metadata v1 and ListOffsets v1.
  1. connect to the bootstrap address, ask Metadata v1 for the topic: the brokers (host, port) and the leader of each partition;
  2. connect to the address the leader ADVERTISES (what a real client does next), ask ListOffsets v1 for the latest offset
     (timestamp -1) of every partition.
Usage: kafka_probe.py HOST:PORT TOPIC. Prints "advertised HOST:PORT" and "TOPIC:PARTITION:END" lines; exit 0 only if every
partition answered without an error code, 1 otherwise (and the reason on stderr)."""
import socket, struct, sys

def s16(b): return struct.pack(">h", len(b)) + b
def rd(sock, n):
    buf = b""
    while len(buf) < n:
        c = sock.recv(n - len(buf))
        if not c: raise EOFError("connection closed")
        buf += c
    return buf
def call(sock, key, ver, corr, body):
    msg = struct.pack(">hhi", key, ver, corr) + s16(b"estol-probe") + body
    sock.sendall(struct.pack(">i", len(msg)) + msg)
    n = struct.unpack(">i", rd(sock, 4))[0]
    data = rd(sock, n)
    if struct.unpack(">i", data[:4])[0] != corr: raise ValueError("correlation id mismatch")
    return data[4:]
class R:
    def __init__(s, b): s.b, s.i = b, 0
    def take(s, f):
        n = struct.calcsize(f); v = struct.unpack_from(f, s.b, s.i); s.i += n; return v if len(v) > 1 else v[0]
    def string(s):
        n = s.take(">h"); 
        if n < 0: return None
        v = s.b[s.i:s.i + n].decode(); s.i += n; return v

def main():
    host, port = sys.argv[1].rsplit(":", 1); topic = sys.argv[2].encode()
    with socket.create_connection((host, int(port)), timeout=15) as sk:
        r = R(call(sk, 3, 1, 1, struct.pack(">i", 1) + s16(topic)))
        brokers = {}
        for _ in range(r.take(">i")):
            nid = r.take(">i"); h = r.string(); p = r.take(">i"); r.string(); brokers[nid] = (h, p)
        r.take(">i")  # controller id
        parts = []
        for _ in range(r.take(">i")):
            err = r.take(">h"); name = r.string(); r.take(">?")
            for _ in range(r.take(">i")):
                perr = r.take(">h"); pid = r.take(">i"); leader = r.take(">i")
                for _ in range(r.take(">i")): r.take(">i")
                for _ in range(r.take(">i")): r.take(">i")
                if err or perr: raise SystemExit("metadata error %d/%d for %s" % (err, perr, name))
                parts.append((pid, leader))
    if not parts: raise SystemExit("no partition: the topic is not there")
    bad = 0
    for lead in sorted({l for _, l in parts}):
        h, p = brokers[lead]; print("advertised %s:%d" % (h, p))
        with socket.create_connection((h, p), timeout=15) as sk:
            mine = [pid for pid, l in parts if l == lead]
            body = struct.pack(">i", -1) + struct.pack(">i", 1) + s16(topic) + struct.pack(">i", len(mine)) + b"".join(struct.pack(">iq", pid, -1) for pid in mine)
            r = R(call(sk, 2, 1, 2, body))
            for _ in range(r.take(">i")):
                name = r.string()
                for _ in range(r.take(">i")):
                    pid = r.take(">i"); err = r.take(">h"); r.take(">q"); off = r.take(">q")
                    print("%s:%d:%d" % (name, pid, off)); bad += err != 0
    sys.exit(1 if bad else 0)
main()
