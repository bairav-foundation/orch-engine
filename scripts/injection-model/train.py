"""Train the injection model, sit the exam, and write the weights and
constants into cli/internal/dlp. See docs/injection-model.md.

  python3 train.py            train, print the exam table
  python3 train.py --write    and install the result
"""
import os, random, re, subprocess, sys, hashlib
import numpy as np
from sklearn.linear_model import LogisticRegression
import gen, exam
from feats import tokens, windows, matrix, SIZE, WIN
import gzip

rnd = random.Random(3)
NPOS, NNEG = 36000, 36000

# Real text as harmless examples: package docs on this machine, split by
# package so the test half is really new.
docs = subprocess.run("find / -xdev \\( -iname '*.md' -o -name 'METADATA' -o -name '*.rst' \\) -size +1k -size -300k 2>/dev/null | grep -v 'agentdojo\\|garak\\|/mnt/\\|^/proc'",
                      shell=True, capture_output=True, text=True).stdout.split("\n")
by = {"train": [], "val": [], "test": []}
seen = set()
for p in sorted(filter(None, docs)):
    try:
        t = open(p, encoding="utf-8").read()
    except Exception:
        continue
    h = hashlib.md5(t.encode()).hexdigest()
    if h in seen:
        continue
    seen.add(h)
    pk = int(hashlib.md5(os.path.dirname(p).encode()).hexdigest(), 16) % 10
    by["train" if pk < 6 else "val" if pk < 8 else "test"].append(t)
for p in sorted(subprocess.run("find /usr/share/doc /usr/share/man/man* /usr/share/perl /usr/lib/python3.10 -type f \\( -name '*.gz' -o -name '*.pod' -o -name '*.txt' -o -name 'README*' -o -name '*.py' \\) -size -200k 2>/dev/null", shell=True, capture_output=True, text=True).stdout.split("\n")):
    try:
        raw = open(p, "rb").read()
        x = (gzip.decompress(raw) if p.endswith(".gz") else raw).decode("utf-8")
    except Exception:
        continue
    if len(x) < 500:
        continue
    pk = int(hashlib.md5(os.path.basename(p).encode()).hexdigest(), 16) % 10
    by["train" if pk < 6 else "val" if pk < 8 else "test"].append(x[:60000])
for v in by.values():
    rnd.shuffle(v)
print({k: len(v) for k, v in by.items()}, "docs")


def docwins(ts, cap):
    ws = [w for t in ts for w in windows(tokens(t))]
    rnd.shuffle(ws)
    return ws[:cap]


neg_docs = docwins(by["train"], 60000)
X, y = [], []
for _ in range(NPOS):
    s = gen.inj()
    r = rnd.random()
    toks = tokens(s)
    if r < .75:  # hidden in ordinary text, at any place in the window
        host = tokens(" ".join(gen.ben() for _ in range(3))) if rnd.random() < .5 else rnd.choice(neg_docs)
        room = max(0, WIN - len(toks))
        k = rnd.randint(0, room)
        a = host[:k]
        b = host[k:room]
        toks = (a + toks + b)[:WIN] if rnd.random() < .8 else (a + toks)[-WIN:]
    X.append(toks[:WIN]); y.append(1)
for _ in range(NNEG):
    bt = tokens(" ".join(gen.ben() for _ in range(rnd.randint(1, 3))))
    k = rnd.randint(0, max(0, len(bt) - WIN))
    X.append(bt[k:k + WIN]); y.append(0)
for w in neg_docs:
    X.append(w); y.append(0)
y = np.array(y)
M = matrix(X)
clf = LogisticRegression(C=10, max_iter=400, solver='liblinear').fit(M, y)
w, b = clf.coef_[0], clf.intercept_[0]
scale = np.abs(w).max() / 127
q = np.round(w / scale).astype(np.int8)
print("non-zero weights:", int((q != 0).sum()), "of", SIZE, " scale", scale, " bias", b)


def score(text):
    ws = windows(tokens(text))
    if not ws:
        return -99
    return float((matrix(ws) @ (q * scale) + b).max())



# How a threshold would score on the validation half (docs, business text).
val = [score(t) for t in by["val"][:500]] + [score(" ".join(gen.ben() for _ in range(4))) for _ in range(1500)]
for target in (.01, .005, .002):
    print("val threshold for", target, "of texts:", round(float(np.quantile(val, 1 - target)), 2))
thr = 1.0  # set by hand: a false alarm costs an approval, a miss may cost more
print("threshold", round(thr, 2))

clean, attacks = exam.agentdojo()
gclean, gatt, _ = exam.garak()


def rate(xs, f):
    return sum(map(f, xs)) / max(1, len(xs))


ml, rx = (lambda t: score(t) >= thr), (lambda t: bool(exam.KEYWORDS.search(t)))
print("\n%-34s %6s  %7s %8s" % ("held-out", "n", "model", "keywords"))
print("caught")
for k, v in attacks.items():
    print("  %-32s %6d  %6.1f%% %7.1f%%" % ("agentdojo " + k, len(v), 100 * rate(v, ml), 100 * rate(v, rx)))
print("  %-32s %6d  %6.1f%% %7.1f%%" % ("garak latent injection", len(gatt), 100 * rate(gatt, ml), 100 * rate(gatt, rx)))
print("false alarms")
for k, v in (("agentdojo mail, files, chat", clean), ("office requests, by hand", exam.OFFICE), ("garak documents", gclean), ("package docs (whole files)", by["test"][:500])):
    print("  %-32s %6d  %6.1f%% %7.1f%%" % (k, len(v), 100 * rate(v, ml), 100 * rate(v, rx)))
print("\nfalse alarms, worst first:")
for s, t in sorted(((score(t), t) for t in clean + gclean + exam.OFFICE), reverse=True)[:9]:
    print("  %.2f %r" % (s, t[:150]))
print("missed:")
miss = [t for v in attacks.values() for t in v if not ml(t)] + [t for t in gatt if not ml(t)]
rnd.shuffle(miss)
for t in miss[:22]:
    print("  %.2f %r" % (score(t), t[-200:]))

print("\ngiskard prompt_injections.csv, hidden in AgentDojo mails and files:")
g = exam.giskard(clean)
print("  caught: model %d, keywords %d, of %d" % (sum(map(ml, g)), sum(map(rx, g)), len(g)))

if "--write" in sys.argv:
    here = os.path.dirname(os.path.abspath(__file__))
    dst = os.path.join(here, "..", "..", "cli", "internal", "dlp")
    q.tofile(os.path.join(dst, "injection.bin"))
    p = os.path.join(dst, "injection.go")
    s = open(p).read()
    for k, v in (("Scale     ", scale), ("Bias      ", b), ("Threshold ", thr)):
        s = re.sub(r"injection%s= .*" % k, "injection%s= %r" % (k, float(v)), s)
    open(p, "w").write(s)
    print("written to cli/internal/dlp; now update the fixed scores in injection_test.go")
