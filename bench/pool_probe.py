#!/usr/bin/env python3
"""Write probes for pool_bench.sh, host side, standard library only. Exit 0 = the write was accepted, 1 = not (reason on stderr).

  pool_probe.py es-prepare PORT   create index `probe`           pool_probe.py es-write PORT   index one document (refresh=true)
  pool_probe.py kafka-prepare PORT   Metadata v1 for topic `probe` (auto-create), wait until its partition has a leader
  pool_probe.py kafka-write PORT     Produce v3, acks=1, one record to `probe`; the answer must carry error 0
Every call is ONE attempt on a fresh connection with a 3 s timeout (the caller retries and counts the attempts)."""
import http.client, struct, sys, time, socket

def es(method, path, body=None):
    c = http.client.HTTPConnection("127.0.0.1", int(sys.argv[2]), timeout=3)
    c.request(method, path, body, {"Content-Type": "application/json"} if body else {})
    r = c.getresponse(); out = r.read(); c.close()
    if r.status >= 300: raise RuntimeError("%s %s: %d %s" % (method, path, r.status, out[:120]))

def crc32c(b):
    t = crc32c.t
    if not t:
        for i in range(256):
            c = i
            for _ in range(8): c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
            t.append(c)
    c = 0xFFFFFFFF
    for x in b: c = t[(c ^ x) & 0xFF] ^ (c >> 8)
    return c ^ 0xFFFFFFFF
crc32c.t = []

def varint(n):  # zigzag
    n = (n << 1) ^ (n >> 63); out = b""
    while True:
        b = n & 0x7F; n >>= 7
        if n: out += bytes([b | 0x80])
        else: return out + bytes([b])

def rd(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c: raise EOFError("connection closed")
        b += c
    return b

def kafka(api, ver, body):
    s = socket.create_connection(("127.0.0.1", int(sys.argv[2])), timeout=3)
    try:
        m = struct.pack(">hhih", api, ver, 9, 4) + b"estl" + body
        s.sendall(struct.pack(">i", len(m)) + m)
        return rd(s, struct.unpack(">i", rd(s, 4))[0])
    finally: s.close()

def kafka_prepare():
    r = kafka(3, 1, struct.pack(">ih", 1, 5) + b"probe")      # Metadata v1, topics = ["probe"]
    o = 4; n = struct.unpack(">i", r[o:o+4])[0]; o += 4
    for _ in range(n):
        o += 4; l = struct.unpack(">h", r[o:o+2])[0]; o += 2 + l; o += 4; l = struct.unpack(">h", r[o:o+2])[0]; o += 2 + max(l, 0)
    o += 4; nt = struct.unpack(">i", r[o:o+4])[0]; o += 4
    if nt != 1: raise RuntimeError("no topic in the answer")
    terr = struct.unpack(">h", r[o:o+2])[0]; o += 2; l = struct.unpack(">h", r[o:o+2])[0]; o += 2 + l + 1
    if terr: raise RuntimeError("topic error %d" % terr)
    np_ = struct.unpack(">i", r[o:o+4])[0]; o += 4
    if np_ < 1: raise RuntimeError("no partition")
    perr, _, leader = struct.unpack(">hii", r[o:o+10])
    if perr or leader < 0: raise RuntimeError("partition error %d leader %d" % (perr, leader))

def kafka_write():
    now = int(time.time() * 1000); val = b"x" * 100
    rec = b"\x00" + varint(0) + varint(0) + varint(-1) + varint(len(val)) + val + varint(0)
    rec = varint(len(rec)) + rec
    tail = struct.pack(">hiqqqhii", 0, 0, now, now, -1, -1, -1, 1) + rec     # attributes .. records count, then the record
    crc = crc32c(tail)
    batch = struct.pack(">qiibI", 0, len(tail) + 9, -1, 2, crc) + tail         # baseOffset, batchLength, leaderEpoch, magic, crc
    body = struct.pack(">hhi", -1, 1, 5000) + struct.pack(">i", 1) + struct.pack(">h", 5) + b"probe" + struct.pack(">ii", 1, 0) + struct.pack(">i", len(batch)) + batch
    r = kafka(0, 3, body)                                                      # Produce v3
    o = 4 + 4; l = struct.unpack(">h", r[o:o+2])[0]; o += 2 + l + 4 + 4        # responses[1]: topic, partitions[1]: index
    err = struct.unpack(">h", r[o:o+2])[0]
    if err: raise RuntimeError("produce error %d" % err)

try:
    {"es-prepare": lambda: es("PUT", "/probe", '{"settings":{"number_of_replicas":0}}'), "es-write": lambda: es("PUT", "/probe/_doc/1?refresh=true", '{"a":1}'),
     "kafka-prepare": kafka_prepare, "kafka-write": kafka_write}[sys.argv[1]]()
except Exception as e:
    print("%s: %s" % (type(e).__name__, str(e)[:160]), file=sys.stderr); sys.exit(1)
