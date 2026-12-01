#!/usr/bin/env python3
"""Wrap Markdown for reading as plain text.

    scripts/wrap-markdown.py FILE...

Prose and list items are wrapped at 78 characters. Tables stay tables: the
text inside each cell is wrapped to a column width chosen so the table fits
in 80 characters, a long cell continues on the following rows, an empty row
separates entries, and headers stay on one line so the table still renders.
Code spans and code blocks are never split. A file is written only if every
word of its prose and of every table cell is unchanged."""
import re, sys, textwrap
WIDTH, TABLE = 78, 80
SP = "\ue000"  # private-use: not whitespace to Python or textwrap

def protect(t): return re.sub(r"`[^`]*`", lambda m: m.group(0).replace(" ", SP), t)
def unprotect(t): return t.replace(SP, " ")
def words(t): return re.sub(r"\s+", " ", t).split()

def wrap(text, width, first="", rest=""):
    lines = textwrap.wrap(protect(" ".join(text.split())), width, initial_indent=first,
                          subsequent_indent=rest, break_long_words=False, break_on_hyphens=False)
    return [unprotect(l) for l in lines] or [""]

def cells(line):
    return [c.strip() for c in line.strip().strip("|").split("|")]

def blank(line): return all(c == "" for c in cells(line))

def table(lines):
    if any(blank(l) for l in lines):
        # Already wrapped: rejoin each entry's continuation rows first.
        logical = unwrap_table(lines)
        header, body = logical[0], logical[1:]
    else:
        rows = [cells(l) for l in lines]
        header, body = rows[0], rows[2:]
    n = len(header)
    allrows = [header] + body
    tok = lambda c: max((len(w) for w in protect(c).split()), default=0)
    # Headers never wrap: a Markdown table's header must be one line.
    minw = [max(max(tok(r[k]) for r in allrows), len(header[k])) for k in range(n)]
    natw = [max(len(r[k]) for r in allrows) for k in range(n)]
    budget = TABLE - (3 * n + 1)
    w = natw[:] if sum(natw) <= budget else minw[:]
    if sum(natw) > budget:
        spare = budget - sum(w)
        while spare > 0:
            need = [k for k in range(n) if w[k] < natw[k]]
            if not need: break
            k = max(need, key=lambda k: (natw[k] - w[k]) / max(natw[k], 1))
            w[k] += 1; spare -= 1
    def render(r):
        parts = [wrap(r[k], w[k]) for k in range(n)]
        h = max(len(p) for p in parts)
        return ["| " + " | ".join((parts[k][i] if i < len(parts[k]) else "").ljust(w[k])
                                  for k in range(n)) + " |" for i in range(h)]
    out = render(header) + ["|" + "|".join("-" * (x + 2) for x in w) + "|"]
    multi = any(len(render(r)) > 1 for r in body)
    for i, r in enumerate(body):
        if multi and i: out.append("| " + " | ".join(" " * x for x in w) + " |")
        out.extend(render(r))
    return out, allrows

def unwrap_table(lines):
    """Rebuild the logical rows of a wrapped table, for the check."""
    sep = next(i for i, l in enumerate(lines) if re.match(r"^\|[-|]+\|$", l))
    body = lines[sep + 1:]
    if not any(all(x == "" for x in cells(l)) for l in body):
        # No entry wrapped: one line per row, and the header may span lines.
        head = [" ".join(c).strip() for c in zip(*[cells(l) for l in lines[:sep]])]
        return [head] + [cells(l) for l in body]
    rows, cur, seen_sep = [], None, False
    for l in lines:
        if re.match(r"^\|[-| ]+\|$", l) and "-" in l:
            rows.append(cur); cur = None; seen_sep = True; continue
        c = cells(l)
        if all(x == "" for x in c):
            if cur: rows.append(cur)
            cur = None; continue
        if cur is None: cur = c
        else: cur = [(a + " " + b).strip() for a, b in zip(cur, c)]
    if cur: rows.append(cur)
    return rows

def rewrap(src):
    out, para, item, tbl, fenced = [], [], None, [], False
    prose_in, prose_out, tables = [], [], []
    def flush():
        nonlocal para, item, tbl
        if para:
            out.extend(wrap(" ".join(para), WIDTH)); prose_in.extend(para); para = []
        if item:
            m, ind, t = item
            out.extend(wrap(t, WIDTH, ind + m, ind + " " * len(m))); prose_in.append(m + t); item = None
        if tbl:
            new, logical = table(tbl); out.extend(new); tables.append((logical, new)); tbl = []
    for line in src.split("\n"):
        s = line.strip()
        if s.startswith("```"):
            flush(); fenced = not fenced; out.append(line); continue
        if fenced or (line.startswith("    ") and not item and not para):
            flush(); out.append(line); continue
        if s.startswith("|"):
            if para or item: flush()
            tbl.append(line); continue
        if not s or s.startswith("#") or s == "---":
            flush(); out.append(line); continue
        m = re.match(r"^(\s*)(- \[[ x]\] |- |\d+\. )(.*)$", line)
        if m:
            flush(); item = (m.group(2), m.group(1), m.group(3)); continue
        if item:
            item = (item[0], item[1], item[2] + " " + s); continue
        para.append(s)
    flush()
    return "\n".join(out), tables

for path in sys.argv[1:]:
    src = open(path).read()
    new, tables = rewrap(src)
    strip_tables = lambda t: "\n".join(l for l in t.split("\n") if not l.strip().startswith("|"))
    if words(strip_tables(src)) != words(strip_tables(new)):
        sys.exit(f"{path}: prose words changed; not written")
    for logical, rendered in tables:
        back = unwrap_table(rendered)
        if [[words(c) for c in r] for r in back] != [[words(c) for c in r] for r in logical]:
            sys.exit(f"{path}: table cells changed; not written\n{back}\n{logical}")
    open(path, "w").write(new)
    print(path, "wrapped; widest line", max(len(l) for l in new.split("\n")))
