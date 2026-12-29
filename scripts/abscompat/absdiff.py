#!/usr/bin/env python3
"""Compare Silo's Audiobookshelf-compatible API with a real Audiobookshelf
server, endpoint by endpoint.

Both servers must serve the same library (same files, same mount path) and
have an account with the same credentials. absdiff signs in to each, finds the
same books on both by their folder path, replaces every server-specific ID in
the responses with a stable token (<item:Author/Title>, <series:Name>, ...),
and diffs the two normalized documents by JSON path: missing and extra keys,
type differences (null vs "", number vs string), values, list lengths and
order. A spec file lists the calls; see specs/*.json.

Usage (python3 -I):
  absdiff.py --real URL --silo URL --creds FILE --spec specs/read.json --out DIR
             [--real-account TEST] [--silo-account TEST] [--library Audiobooks]
             [--root /audiobooks] [--only REGEX] [--allow allow.json] [--fail-on-diff]

--creds is an env file holding <ACCOUNT>_USER and <ACCOUNT>_PASS for each
account named by --real-account/--silo-account. The report goes to
DIR/report.md, the normalized response pairs to DIR/<call>.json, and the
machine-readable result to DIR/summary.json. With --allow, differences that
match an entry of the allowlist are reported as accepted; --fail-on-diff exits
1 when any other difference or a status mismatch remains.
"""
import argparse
import base64
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

# Wall-clock values: compared by type only.
TS_KEYS = {
    "addedAt", "updatedAt", "createdAt", "mtimeMs", "ctimeMs", "birthtimeMs", "lastUpdate",
    "startedAt", "finishedAt", "lastSeen", "lastScan", "accessedAt", "loadedAt", "exp", "iat",
    "progressLastUpdate", "expiresAt", "lastPlayedAt",
}
SECRET_KEYS = {"token", "accessToken", "refreshToken", "password", "pash"}


def load_env(path):
    out = {}
    with open(path) as fh:
        for line in fh:
            line = line.strip()
            if line and not line.startswith("#") and "=" in line:
                k, v = line.split("=", 1)
                out[k] = v
    return out


class Side:
    def __init__(self, name, base):
        self.name = name
        self.base = base.rstrip("/")
        self.token = None
        self.login_body = None
        self.ids = {}
        self.items = {}
        self.libs = {}

    def req(self, method, path, body=None, raw=False, headers=None, auth=True):
        hdrs = {"Accept": "application/json", "User-Agent": "absdiff/1.0"}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            hdrs["Content-Type"] = "application/json"
        if auth and self.token:
            hdrs["Authorization"] = "Bearer " + self.token
        hdrs.update(headers or {})
        r = urllib.request.Request(self.base + path, data=data, method=method, headers=hdrs)
        t0 = time.time()
        try:
            with urllib.request.urlopen(r, timeout=120) as resp:
                status, rh = resp.status, dict(resp.headers)
                if raw:
                    length = 0
                    while True:
                        chunk = resp.read(65536)
                        if not chunk:
                            break
                        length += len(chunk)
                    return {
                        "status": status,
                        "ms": int((time.time() - t0) * 1000),
                        "ctype": rh.get("Content-Type", ""),
                        "len": length,
                        "headers": rh,
                    }
                content = resp.read()
        except urllib.error.HTTPError as e:
            status, rh, content = e.code, dict(e.headers), e.read()
        except Exception as e:  # noqa: BLE001 - a dead server is a result
            return {"status": -1, "error": str(e), "ms": int((time.time() - t0) * 1000)}
        out = {"status": status, "ms": int((time.time() - t0) * 1000),
               "ctype": rh.get("Content-Type", ""), "len": len(content)}
        if raw:
            out["headers"] = rh
            return out
        try:
            out["json"] = json.loads(content) if content else None
        except ValueError:
            out["text"] = content[:300].decode("utf-8", "replace")
        return out

    def login(self, user, pw):
        r = self.req("POST", "/login", {"username": user, "password": pw}, auth=False,
                     headers={"x-return-tokens": "true"})
        if r["status"] != 200 or not isinstance(r.get("json"), dict):
            raise SystemExit(f"{self.name}: login failed ({r['status']})")
        self.login_body = r["json"]
        u = self.login_body["user"]
        self.token = u.get("accessToken") or u.get("token")


def canon(s):
    return re.sub(r"\s+", " ", (s or "").strip())


def book_key(full, roots):
    """The book's folder (or loose file) relative to its library folder."""
    key = canon(full.get("relPath"))
    if key:
        return key
    paths = [a["metadata"]["path"] for a in (full.get("media") or {}).get("audioFiles") or []]
    for root in roots:
        if paths and all(p.startswith(root) for p in paths):
            paths = [p[len(root):] for p in paths]
            break
    if not paths:
        return full["id"]
    if len(paths) == 1 and "/" not in paths[0]:
        return canon(paths[0])
    rel = os.path.commonpath([os.path.dirname(p) for p in paths])
    if re.search(r"/(cd|disc|disk|part|pt)\s*\d+$", rel, re.I):
        rel = os.path.dirname(rel)
    return canon(rel)


def discover(side, library, root):
    """Map every server ID the run can meet to a stable token."""
    m = {side.login_body["user"]["id"]: "<user:self>", SELF_KEY: side.login_body["user"]["id"]}
    libs = side.req("GET", "/api/libraries")["json"]
    libs = libs.get("libraries", libs) if isinstance(libs, dict) else libs
    side.libs = {lib["name"]: lib for lib in libs}
    for lib in libs:
        m[lib["id"]] = f"<lib:{lib['name']}>"
        for f in lib.get("folders", []):
            m[f["id"]] = f"<folder:{lib['name']}>"
    lib = side.libs.get(library)
    if lib is None:
        raise SystemExit(f"{side.name}: no library named {library!r}")
    roots = [f.get("fullPath", "").rstrip("/") + "/" for f in lib.get("folders", []) if f.get("fullPath")]
    roots.append(root.rstrip("/") + "/")
    r = side.req("GET", f"/api/libraries/{lib['id']}/items?limit=0")
    raw_items = (r.get("json") or {}).get("results", [])
    for a in (side.req("GET", f"/api/libraries/{lib['id']}/authors").get("json") or {}).get("authors", []):
        m[a["id"]] = f"<author:{canon(a['name'])}>"
    for s in (side.req("GET", f"/api/libraries/{lib['id']}/series?limit=0").get("json") or {}).get("results", []):
        m[s["id"]] = f"<series:{canon(s['name'])}>"
    for it in raw_items:
        full = side.req("GET", f"/api/items/{it['id']}?expanded=1").get("json") or it
        key = book_key(full, roots)
        side.items[key] = full
        m[it["id"]] = f"<item:{key}>"
        media = full.get("media") or {}
        if media.get("id") and media["id"] != it["id"]:
            m[media["id"]] = f"<media:{key}>"
        for f in (full.get("libraryFiles") or []) + (media.get("audioFiles") or []):
            m.setdefault(f["ino"], f"<ino:{key}/{f['metadata']['relPath']}>")
        md = media.get("metadata") or {}
        for a in md.get("authors") or []:
            m.setdefault(a["id"], f"<author:{canon(a['name'])}>")
        for s in md.get("series") or []:
            m.setdefault(s["id"], f"<series:{canon(s['name'])}>")
    side.lib = lib
    side.ids = m


# The ids map's entry for the signed-in user's id. Silo's numeric user id can
# equal another entity's (a library's), so a field that names a user takes
# the user token whatever the map says.
SELF_KEY = "\x00self"
USER_ID_KEYS = {"userId", "createdByUserId"}


def id_key(key):
    return key is not None and (key == "id" or key.endswith("Id") or key.endswith("Ids") or key == "ino")


def normalize(obj, ids, key=None, parent=None):
    """Replace server IDs with tokens. Short IDs (Silo's numeric user id "2")
    are replaced only under ID-named keys, so a value like a track number is
    never mistaken for one; map keys that are IDs are replaced too."""
    if isinstance(obj, dict):
        return {(ids.get(k, k) if len(k) >= 6 else k): normalize(v, ids, k, obj) for k, v in obj.items()}
    if isinstance(obj, list):
        return [normalize(v, ids, key, parent) for v in obj]
    if isinstance(obj, str):
        if key in SECRET_KEYS:
            return "<secret>"
        if obj == ids.get(SELF_KEY) and (key in USER_ID_KEYS or (key == "id" and isinstance(parent, dict) and "username" in parent)):
            return "<user:self>"
        if obj in ids and (len(obj) >= 6 or id_key(key)):
            return ids[obj]
        for raw, tok in ids.items():
            if len(raw) >= 8 and raw in obj:
                obj = obj.replace(raw, tok)
    return obj


def tname(v):
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "bool"
    if isinstance(v, (int, float)):
        return "number"
    if isinstance(v, str):
        return "string"
    return "array" if isinstance(v, list) else "object"


def elem_id(v):
    """The identity a list element is matched by: its id, or the id of the
    entity it wraps (search hits wrap libraryItem, series hits wrap series)."""
    if not isinstance(v, dict):
        return None
    if isinstance(v.get("libraryItemId"), str) and "currentTime" in v and "isFinished" in v:
        # A mediaProgress row: its id is the server's, the book is the identity.
        return "progress:" + v["libraryItemId"] + ":" + str(v.get("episodeId") or "")
    if isinstance(v.get("id"), str):
        return v["id"]
    for k in ("libraryItem", "series", "author"):
        if isinstance(v.get(k), dict) and isinstance(v[k].get("id"), str):
            return k + ":" + v[k]["id"]
    return None


def list_key(v):
    if isinstance(v, dict):
        for k in ("id", "libraryItemId", "ino", "name", "title", "index", "time"):
            if isinstance(v.get(k), (str, int, float)):
                return str(v[k])
    return json.dumps(v, sort_keys=True, default=str)


def short(v):
    s = json.dumps(v, default=str)
    return s if len(s) <= 140 else s[:137] + "..."


def diff(a, b, path, out, where=""):
    """a is real Audiobookshelf, b is Silo. where is the id of the innermost
    list element the values sit in (an item, a series...), so an allowlist
    entry can name the one book a difference belongs to."""
    def add(*d):
        out.append(d + (where,))

    ta, tb = tname(a), tname(b)
    if ta != tb:
        add("type", path, ta, tb, short(a), short(b))
    elif ta == "object":
        for k in a:
            if k not in b:
                add("missing", f"{path}.{k}", tname(a[k]), "", short(a[k]), "")
            else:
                diff(a[k], b[k], f"{path}.{k}", out, where)
        for k in b:
            if k not in a:
                add("extra", f"{path}.{k}", "", tname(b[k]), "", short(b[k]))
    elif ta == "array":
        if len(a) != len(b):
            add("len", path, str(len(a)), str(len(b)), "", "")
        ids_a = [elem_id(x) for x in a]
        ids_b = [elem_id(x) for x in b]
        if a and b and all(isinstance(i, str) for i in ids_a + ids_b):
            if [i for i in ids_a if i in ids_b] != [i for i in ids_b if i in ids_a]:
                add("order", path, ",".join(ids_a[:6]), ",".join(ids_b[:6]), "", "")
            for i in ids_a:
                if i not in ids_b:
                    add("missing_el", path, "", "", i, "")
            for i in ids_b:
                if i not in ids_a:
                    add("extra_el", path, "", "", "", i)
            bmap = {elem_id(x): x for x in b}
            for x in a:
                if elem_id(x) in bmap:
                    diff(x, bmap[elem_id(x)], f"{path}[*]", out, elem_id(x))
            return
        aa, bb = a, b
        if a and b and list_key(a[0]) != list_key(b[0]):
            ka, kb = [list_key(x) for x in a], [list_key(x) for x in b]
            if sorted(ka) == sorted(kb):
                add("order", path, ",".join(ka[:5]), ",".join(kb[:5]), "", "")
            aa, bb = sorted(a, key=list_key), sorted(b, key=list_key)
        for x, y in zip(aa, bb):
            diff(x, y, f"{path}[*]", out, where)
    elif a != b:
        last = path.rsplit(".", 1)[-1].split("[")[0]
        if last in TS_KEYS:
            return
        if isinstance(a, (int, float)) and isinstance(b, (int, float)) and abs(a - b) < 0.0015:
            return
        add("value", path, ta, tb, short(a), short(b))


def expand(template, ctx, quote=True):
    def rep(m):
        v = str(ctx[m.group(1)])
        return urllib.parse.quote(v, safe="") if quote else v
    return re.sub(r"\{(\w+)\}", rep, template)


def expand_body(obj, ctx):
    if isinstance(obj, dict):
        return {k: expand_body(v, ctx) for k, v in obj.items()}
    if isinstance(obj, list):
        return [expand_body(v, ctx) for v in obj]
    if isinstance(obj, str):
        m = re.fullmatch(r"\{(\w+)\}", obj)
        return ctx[m.group(1)] if m else expand(obj, ctx, False)
    return obj


def b64(s):
    return base64.b64encode(s.encode()).decode()


# One timestamp for the run, so {now} names the same value on both servers.
RUN_NOW = int(time.time() * 1000)


def context(side, aliases):
    ctx = {"lib": side.lib["id"], "year": time.gmtime().tm_year, "now": RUN_NOW,
           "user": side.login_body["user"]["id"]}
    for alias, key in aliases.items():
        it = side.items.get(key)
        if not it:
            continue
        media = it.get("media") or {}
        md = media.get("metadata") or {}
        ctx[alias] = it["id"]
        ctx[alias + "_dur"] = media.get("duration")
        if md.get("authors"):
            ctx[alias + "_author"] = md["authors"][0]["id"]
            ctx[alias + "_author_f"] = "authors." + b64(md["authors"][0]["id"])
            # The ABS apps percent-encode the base64 value themselves, so the
            # padding reaches the server encoded twice.
            ctx[alias + "_author_fq"] = "authors." + urllib.parse.quote(b64(md["authors"][0]["id"]), safe="")
        if md.get("series"):
            ctx[alias + "_series"] = md["series"][0]["id"]
            ctx[alias + "_series_f"] = "series." + b64(md["series"][0]["id"])
            ctx[alias + "_series_fq"] = "series." + urllib.parse.quote(b64(md["series"][0]["id"]), safe="")
        if media.get("audioFiles"):
            ctx[alias + "_ino"] = media["audioFiles"][0]["ino"]
    return ctx


def capture(resp, path):
    v = resp.get("json")
    for part in path.split("."):
        if isinstance(v, list) and part.isdigit():
            v = v[int(part)] if int(part) < len(v) else None
        elif isinstance(v, dict):
            v = v.get(part)
        else:
            return None
    return v


def load_allow(path):
    if not path:
        return []
    with open(path) as fh:
        rules = json.load(fh)
    return [(re.compile(call), r) for call, lst in rules.items() if not call.startswith("_") for r in lst]


def path_glob(pattern):
    """A JSON-path glob: * matches anything (dots and brackets included);
    every other character, [ and ] too, is literal."""
    return re.compile(".*".join(re.escape(part) for part in pattern.split("*")))


def accepted(rules, call, d):
    """The reason an allowlist entry gives for difference d, or None. An entry
    matches the call by regex, the path by glob, optionally the kind, and
    optionally (within) a substring of the list element the difference sits
    in, or of the missing/extra element itself."""
    kind, path = d[0], d[1]
    where = " ".join(str(x) for x in (d[6] if len(d) > 6 else "", d[4], d[5]))
    for call_re, r in rules:
        if not call_re.search(call) or not path_glob(r["path"]).fullmatch(path):
            continue
        if r.get("kind", kind) != kind:
            continue
        if "within" in r and r["within"] not in where:
            continue
        return r.get("why", "allowed")
    return None


HEADERS = ["Content-Type", "Content-Length", "Accept-Ranges", "Content-Disposition", "Cache-Control", "Location"]


def render(lines, name, diffs, rules):
    groups = {}
    for d in diffs:
        g = groups.setdefault(d[:2] + (accepted(rules, name, d),), [0, d, set()])
        g[0] += 1
        if d[0] == "value" and len(g[2]) < 3:
            g[2].add(f"{d[4]} vs {d[5]}")
    open_count = 0
    for (kind, p, why), (n, d, examples) in groups.items():
        cnt = f" x{n}" if n > 1 else ""
        text = {
            "missing": f"MISSING in silo `{p}` ({d[2]}){cnt} real={d[4]}",
            "extra": f"extra in silo `{p}` ({d[3]}){cnt} silo={d[5]}",
            "type": f"TYPE `{p}` real={d[2]} silo={d[3]}{cnt} e.g. {d[4]} vs {d[5]}",
            "len": f"len `{p}` real={d[2]} silo={d[3]}{cnt}",
            "order": f"order `{p}` real={d[2]} | silo={d[3]}",
            "missing_el": f"MISSING element in silo `{p}` {d[4]}",
            "extra_el": f"extra element in silo `{p}` {d[5]}",
        }.get(kind, f"value `{p}`{cnt} e.g. " + " ; ".join(sorted(examples)))
        if why:
            lines.append(f"- (accepted: {why}) {text}")
        else:
            open_count += 1
            lines.append(f"- {text}")
    return open_count


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--real", required=True)
    ap.add_argument("--silo", required=True)
    ap.add_argument("--creds", required=True)
    ap.add_argument("--spec", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--real-account", default="TEST")
    ap.add_argument("--silo-account", default="TEST")
    ap.add_argument("--library", default="Audiobooks")
    ap.add_argument("--root", default="/audiobooks", help="library folder path both servers use")
    ap.add_argument("--only")
    ap.add_argument("--allow")
    ap.add_argument("--fail-on-diff", action="store_true")
    a = ap.parse_args()

    env = load_env(a.creds)
    real, silo = Side("real", a.real), Side("silo", a.silo)
    real.login(env[a.real_account + "_USER"], env[a.real_account + "_PASS"])
    silo.login(env[a.silo_account + "_USER"], env[a.silo_account + "_PASS"])
    discover(real, a.library, a.root)
    discover(silo, a.library, a.root)
    with open(a.spec) as fh:
        spec = json.load(fh)
    aliases = spec.get("items", {})
    ctx = {"real": context(real, aliases), "silo": context(silo, aliases)}
    unmatched = [k for k in aliases.values() if k not in real.items or k not in silo.items]
    rules = load_allow(a.allow)
    os.makedirs(a.out, exist_ok=True)
    results = []
    for c in [{"name": "POST /login", "method": "LOGIN"}] + spec["calls"]:
        if a.only and not re.search(a.only, c["name"]):
            continue
        if c["method"] == "LOGIN":
            ra, sa = {"status": 200, "json": real.login_body}, {"status": 200, "json": silo.login_body}
        else:
            try:
                req = {side: (expand(c["path"], ctx[side]),
                              expand_body(c["body"], ctx[side]) if "body" in c else None) for side in ctx}
            except KeyError as e:
                results.append({"name": c["name"], "skipped": f"no value for {e}"})
                continue
            kw = dict(raw=c.get("raw", False), headers=c.get("headers"), auth=c.get("auth", True))
            ra = real.req(c["method"], *req["real"], **kw)
            sa = silo.req(c["method"], *req["silo"], **kw)
        for var, jp in (c.get("capture") or {}).items():
            for side, resp in ((real, ra), (silo, sa)):
                v = capture(resp, jp)
                if v is not None:
                    ctx[side.name][var] = v
                    if isinstance(v, str):
                        side.ids[v] = f"<cap:{var}>"
        res = {"name": c["name"], "real_status": ra["status"], "silo_status": sa["status"],
               "real_ms": ra.get("ms"), "silo_ms": sa.get("ms")}
        if c.get("raw"):
            res["real_len"], res["silo_len"] = ra.get("len"), sa.get("len")
            res["headers"] = {k: [ra.get("headers", {}).get(k), sa.get("headers", {}).get(k)] for k in HEADERS}
        else:
            nr, ns = normalize(ra.get("json"), real.ids), normalize(sa.get("json"), silo.ids)
            d = []
            if ra.get("json") is not None or sa.get("json") is not None:
                diff(nr, ns, "$", d)
            res["diffs"] = d
            if ra.get("text") is not None or sa.get("text") is not None:
                res["text"] = [ra.get("text"), sa.get("text")]
            slug = re.sub(r"[^A-Za-z0-9]+", "_", c["name"]).strip("_")
            with open(os.path.join(a.out, slug + ".json"), "w") as fh:
                json.dump({"real": nr, "silo": ns}, fh, indent=1, default=str)
        results.append(res)

    lines = [f"# absdiff {os.path.basename(a.spec)}", "", f"unmatched books: {unmatched}", ""]
    open_total = 0
    for r in results:
        if "skipped" in r:
            lines += [f"## {r['name']}", f"skipped: {r['skipped']}", ""]
            open_total += 1
            continue
        status_ok = r["real_status"] == r["silo_status"] and r["real_status"] != -1
        status_why = None if status_ok else accepted(
            rules, r["name"], ("status", "$", "", "", str(r["real_status"]), str(r["silo_status"]), ""))
        if not status_ok and not status_why:
            open_total += 1
        flag = "" if status_ok else (f"  (accepted: {status_why})" if status_why else "  **STATUS DIFFERS**")
        lines.append(f"## {r['name']}  real={r['real_status']} silo={r['silo_status']}{flag}")
        if r.get("text") and r["text"][0] != r["text"][1]:
            lines.append(f"- text real={r['text'][0]!r} silo={r['text'][1]!r}")
            if not status_why:
                open_total += 1
        header_lines = [f"header {k}: real={rv!r} silo={sv!r}" for k, (rv, sv) in (r.get("headers") or {}).items()
                        if rv != sv and k != "Content-Length"]
        if "real_len" in r and r["real_len"] != r["silo_len"]:
            header_lines.append(f"body length real={r['real_len']} silo={r['silo_len']}")
        if header_lines:
            hwhy = accepted(rules, r["name"], ("headers", "$", "", "", "", "", ""))
            if not hwhy:
                open_total += 1
            lines += [(f"- (accepted: {hwhy}) " if hwhy else "- ") + h for h in header_lines]
        open_total += render(lines, r["name"], r.get("diffs", []), rules)
        lines.append("")
    lines.insert(2, f"open differences: {open_total}")
    with open(os.path.join(a.out, "report.md"), "w") as fh:
        fh.write("\n".join(lines) + "\n")
    with open(os.path.join(a.out, "summary.json"), "w") as fh:
        json.dump({"unmatched": unmatched, "open": open_total, "results": results}, fh, indent=1, default=str)
    print(f"{os.path.join(a.out, 'report.md')}: {open_total} open differences")
    return 1 if a.fail_on_diff and (open_total or unmatched) else 0


if __name__ == "__main__":
    sys.exit(main())
