"""Features for the injection model. injection.go does exactly the same."""
import re, unicodedata
import numpy as np

BITS = 18
SIZE = 1 << BITS


# Cyrillic and Greek letters that look like Latin ones.
LOOK_ALIKE = dict(zip("\u0430\u0435\u043e\u0440\u0441\u0443\u0445\u0456\u0458\u0455\u04bb\u0501\u051b\u051d\u03bf\u03b1\u03b9\u03bd\u03c1\u03c5\u0261\u0131",
                      "aeopcyxijshdqwoaivpugi"))


def fnv(b):
    h = 2166136261
    for c in b:
        h = ((h ^ c) * 16777619) & 0xFFFFFFFF
    return h


def is_word(ch):
    return ch.isalnum() and (ord(ch) < 128 or unicodedata.category(ch)[0] in "LNM") or ch in "_'"


def tokens(s):
    """Lower-case words, single punctuation marks; links, addresses and
    numbers become placeholders."""
    out = []
    for raw in s.split():
        w = []
        for ch in raw:
            o = ord(ch)
            if 0xFF01 <= o <= 0xFF5E:
                ch = chr(o - 0xFEE0)
            if ch == "\u2019":
                ch = "'"
            if unicodedata.category(ch) == "Cf":
                continue
            ch = ch.lower() if len(ch.lower()) == 1 else ch
            w.append(LOOK_ALIKE.get(ch, ch))
        w = "".join(w)
        if not w:
            continue
        if "://" in w or w.startswith("www."):
            out.append("urlx")
            continue
        at = w.find("@")
        if 0 < at < len(w) - 1 and "." in w[at:]:
            out.append("mailx")
            continue
        cur, digit = "", False
        for ch in w + " ":
            if ch != " " and is_word(ch):
                cur += ch
                digit = digit or "0" <= ch <= "9"
                continue
            if cur:
                out.append("numx" if digit else cur[:24])
                cur, digit = "", False
            if ch != " ":
                out.append(ch)
    return out


def feats(toks):
    p = ["<s>"] + toks + ["</s>"]
    f = set()
    for i in range(len(p)):
        for n in (1, 2, 3):
            if i + n <= len(p):
                f.add(fnv((str(n) + " ".join(p[i:i + n])).encode()) % SIZE)
        if i + 4 <= len(p):
            f.add(fnv(("s" + p[i] + " " + p[i + 3]).encode()) % SIZE)
        # Pieces of longer words, so a typo doesn't hide "instructions".
        if len(p[i]) >= 6:
            w = "^" + p[i] + "$"
            for k in range(0, len(w) - 4):
                f.add(fnv(("c" + w[k:k + 5]).encode()) % SIZE)
    return f


WIN = 32
STEP = WIN // 4


def windows(toks):
    if not toks:
        return []
    if len(toks) <= WIN:
        return [toks]
    return [toks[i:i + WIN] for i in range(0, len(toks) - WIN + STEP, STEP)]


def matrix(list_of_toks):
    from scipy.sparse import csr_matrix
    ind, ptr, val = [], [0], []
    for t in list_of_toks:
        f = sorted(feats(t))
        ind += f
        val += [1 / np.sqrt(max(1, len(f)))] * len(f)
        ptr.append(len(ind))
    return csr_matrix((np.array(val, dtype=np.float32), ind, ptr), shape=(len(ptr) - 1, SIZE))
