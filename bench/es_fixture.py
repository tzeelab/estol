#!/usr/bin/env python3
"""The Elasticsearch data of services_seed.sh and services_snapshot.sh, so that both load exactly the same documents.

  es_fixture.py gen DIR SCALE   write DIR/mapping.json and DIR/bulk<index>.ndjson: 5 indexes of 5000 * SCALE documents
  es_fixture.py load DIR PORT   create the indexes on 127.0.0.1:PORT and load the files, then refresh and flush

The load is one client on one kept-alive connection, one `_bulk` request of 5000 documents after the other (Elasticsearch
refuses a request above 100 MB by default). Several clients in parallel would load faster; that was not tried.
"""
import http.client, json, sys
from pathlib import Path

INDEXES, BATCH = 5, 5000
cmd, d, arg = sys.argv[1], Path(sys.argv[2]), int(sys.argv[3])

if cmd == "gen":
    for x in range(INDEXES):
        with open(d / f"bulk{x}.ndjson", "w") as f:
            for n in range(5000 * arg):
                f.write('{"index":{}}\n')
                f.write(json.dumps({"id": n, "user": f"user{n % 1000}", "title": f"title {n} of the quick brown fox", "price": n * 0.5,
                                    "created": "2025-01-01T00:00:00Z", "tags": ["a", f"t{n % 7}"], "body": "lorem ipsum dolor sit amet " * 4}) + "\n")
    (d / "mapping.json").write_text(json.dumps({
        "settings": {"number_of_shards": 1, "number_of_replicas": 0},
        "mappings": {"properties": {"id": {"type": "integer"}, "user": {"type": "keyword"}, "title": {"type": "text"}, "price": {"type": "float"},
                                    "created": {"type": "date"}, "tags": {"type": "keyword"}, "body": {"type": "text"}}}}))
elif cmd == "load":
    c = http.client.HTTPConnection("127.0.0.1", arg, timeout=300)

    def call(method, path, body=None, kind="application/json"):
        c.request(method, path, body, {"Content-Type": kind} if body else {})
        r = c.getresponse(); out = r.read()
        if r.status >= 300: sys.exit(f"{method} {path}: {r.status} {out[:300]!r}")
        return out

    for x in range(INDEXES):
        call("PUT", f"/idx{x}", (d / "mapping.json").read_bytes())
        with open(d / f"bulk{x}.ndjson", "rb") as f:
            while True:
                batch = b"".join(line for _, line in zip(range(2 * BATCH), f))
                if not batch: break
                if json.loads(call("POST", f"/idx{x}/_bulk?filter_path=errors", batch, "application/x-ndjson"))["errors"]:
                    sys.exit(f"idx{x}: _bulk reported errors")
    call("POST", "/_refresh"); call("POST", "/_flush?wait_if_ongoing=true")
else:
    sys.exit(__doc__)
