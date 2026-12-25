#!/usr/bin/env python3
"""Fail if the project page quotes a number that its sources do not contain.

Sources: docs/benchmarks.md, docs/services.md and README.md. Checked in site/index.html:
  - every value of the benchmark data block (#bench) as a number, and the numbers in its sentences;
  - every number in the visible text and in the meta descriptions that has a decimal point or three
    digits or more, and every "N of M" pair;
  - every line of the run output, the compose profile, the pool commands, the race loop and the CLAUDE.md block, which must be copied from the README;
  - the SQL of the race, which must be the one in examples/race/redeem.sql.
A number with a unit ("7.59 s", "554 MiB", "2.3 times", "17%") must appear with that unit in the sources, so a
figure that exists elsewhere in another context does not pass. Small whole numbers (under 100) are not checked on their
own: they are counts of arms, agents and groups.
Run from anywhere: python3 scripts/check_site.py
"""
import html, json, re, sys
from pathlib import Path

root = Path(__file__).resolve().parent.parent
page = (root / "site" / "index.html").read_text()
src = "\n".join((root / f).read_text() for f in ("docs/benchmarks.md", "docs/services.md", "README.md"))
problems = []

def has(tok):  # a number as a whole token: 7.59 must not match inside 17.59 or 7.591
    # not glued to a longer number, but "7.07..8.08" (a range) is fine
    return re.search(r"(?<!\d)(?<!\d\.)" + re.escape(tok) + r"(?!\d)", src) is not None

UNIT = r"(s|MiB|GiB|times|%)(?![A-Za-z])"

def has_pair(num, unit):
    return re.search(r"(?<!\d)(?<!\d\.)" + re.escape(num) + r"\s*" + re.escape(unit) + r"(?![A-Za-z])", src) is not None

def numbers(text):
    text = re.sub(r"127\.0\.0\.1|\d+\s*[x×]\s*\d+", " ", text)
    return re.findall(r"(?<![\w.])\d+(?:\.\d+)?(?![\w])|(?<![\w.])\d+(?:\.\d+)?(?=\s*(?:s|MiB|GiB|MB|%)\b)", text)

def check_text(where, text):
    for m in re.finditer(r"(?<![\w.])(\d+(?:\.\d+)?)\s*" + UNIT, text):
        if not has_pair(m.group(1), m.group(2)):
            problems.append(f"{where}: '{m.group(1)} {m.group(2)}' is not in the sources with that unit")
    for m in re.finditer(r"(\d+) of (\d+)", text):
        if f"{m.group(1)} of {m.group(2)}" not in src:
            problems.append(f"{where}: '{m.group(0)}' is not in the sources")
    for tok in set(numbers(text)):
        big = "." in tok or len(tok) >= 3
        if big and not has(tok):
            problems.append(f"{where}: {tok} is not in the sources")

# 1. the data block
data = json.loads(re.search(r'<script type="application/json" id="bench">(.*?)</script>', page, re.S).group(1))
def walk(o, path=""):
    if isinstance(o, dict):
        for k, v in o.items():
            if k in ("v", "lo", "hi") and isinstance(v, str):
                if not has(v): problems.append(f"data {path}.{k}: {v} is not in the sources")
            elif k in ("read", "tip", "bad", "skip", "sub"):
                if isinstance(v, str): check_text(f"data {path}.{k}", v)
            else: walk(v, f"{path}.{k}")
    elif isinstance(o, list):
        for i, v in enumerate(o): walk(v, f"{path}[{i}]")
walk(data)
for i, sc in enumerate(data["scenarios"]):
    for r in sc["time"]["rows"]:
        if "v" in r and not has_pair(r["v"], sc["time"]["unit"]):
            problems.append(f"data scenarios[{i}].time: {r['v']} {sc['time']['unit']} is not in the sources with that unit")
for part in ("start", "data", "warm"):
    for g in data[part]["groups"]:
        for k in ("fresh", "lease"):
            if not has_pair(g[k]["v"], "s"): problems.append(f"data {part} {g['svc']} {k}: {g[k]['v']} s is not in the sources")
for r in data["ten"]["rows"]:
    if not has_pair(r["v"], "s"): problems.append(f"data ten: {r['v']} s is not in the sources")

# 2. visible text and meta descriptions
body = re.sub(r"<script.*?</script>|<style.*?</style>|<pre.*?</pre>|<svg.*?</svg>", " ", page, flags=re.S)
check_text("page text", html.unescape(re.sub(r"<[^>]+>", " ", body)))
for m in re.finditer(r'<meta [^>]*(?:description|og:description)[^>]*content="([^"]*)"', page):
    check_text("meta", html.unescape(m.group(1)))

# 3. terminal and CLAUDE.md blocks are quoted, not paraphrased
readme = (root / "README.md").read_text()
pres = re.findall(r"<pre[^>]*>(.*?)</pre>", page, re.S)
for block in pres[1:4] + pres[5:7]:  # the run output, the compose profile, the pool commands, the race loop and the CLAUDE.md snippet
    for line in html.unescape(re.sub(r"<[^>]+>", "", block)).splitlines():
        line = line.strip().removeprefix("$ ").strip()
        if line and line not in readme:
            problems.append(f"quoted block: '{line[:70]}' is not in README.md")

race = (root / "examples" / "race" / "redeem.sql").read_text()
if html.unescape(pres[4]).strip() not in race:
    problems.append("quoted block: the SQL is not the one in examples/race/redeem.sql")

print("\n".join(problems) if problems else "site numbers: every figure is in the sources")
sys.exit(1 if problems else 0)
