#!/usr/bin/env python3
"""Behavior probes absdiff's request/response diff can't express: sign-in and
token rotation, and the Socket.IO events a client receives.

Usage (python3 -I):
  probes.py auth   --real URL --silo URL --creds FILE [--account TEST]
  probes.py socket --real URL --silo URL --creds FILE [--account TEST] [--library Audiobooks]

Both print one line per step for each server so the two columns can be read
side by side. They never print tokens or passwords. The socket probe changes
the account's progress on one book and adds and removes a bookmark.
"""
import argparse
import json
import sys
import threading
import time
import urllib.error
import urllib.request


def load_env(path):
    out = {}
    with open(path) as fh:
        for line in fh:
            if "=" in line and not line.lstrip().startswith("#"):
                k, v = line.strip().split("=", 1)
                out[k] = v
    return out


def req(base, method, path, body=None, headers=None, raw=None):
    h = {"Accept": "application/json"}
    data = raw
    if body is not None:
        data = json.dumps(body).encode()
        h["Content-Type"] = "application/json"
    h.update(headers or {})
    r = urllib.request.Request(base + path, data=data, method=method, headers=h)
    try:
        resp = urllib.request.urlopen(r, timeout=40)
        st, hd, c = resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as e:
        st, hd, c = e.code, e.headers, e.read()
    try:
        j = json.loads(c) if c else None
    except ValueError:
        j = None
    return st, hd, j, c[:60]


def present(d, *keys):
    out = []
    for k in keys:
        v = d
        for p in k.split("."):
            v = v.get(p) if isinstance(v, dict) else None
        out.append(f"{k}={'set' if v else repr(v)}")
    return " ".join(out)


def auth_probe(base, user, pw):
    lines = []
    st, _, _, raw = req(base, "POST", "/login", {"username": user, "password": "wrong-password"})
    lines.append(f"bad password: {st} {raw!r}")
    st, hd, j, _ = req(base, "POST", "/login", {"username": user, "password": pw})
    lines.append(f"login: {st} {present(j or {}, 'user.token', 'user.accessToken', 'user.refreshToken', 'accessToken', 'refreshToken')} cookie={bool(hd.get('Set-Cookie'))}")
    st, _, j, _ = req(base, "POST", "/login", {"username": user, "password": pw}, {"x-return-tokens": "true"})
    lines.append(f"login x-return-tokens: {st} {present(j or {}, 'user.token', 'user.accessToken', 'user.refreshToken', 'accessToken', 'refreshToken')}")
    u = (j or {}).get("user", {})
    access, refresh = u.get("accessToken"), u.get("refreshToken")
    for label, tok in (("access token", access), ("legacy user.token", u.get("token"))):
        if tok:
            st, *_ = req(base, "GET", "/api/me", headers={"Authorization": "Bearer " + tok})
            lines.append(f"/api/me with {label}: {st}")
    st, _, _, raw = req(base, "GET", "/api/me")
    lines.append(f"/api/me without auth: {st} {raw!r}")
    if refresh:
        st, _, j2, _ = req(base, "POST", "/auth/refresh", headers={"x-refresh-token": refresh})
        lines.append(f"refresh: {st} {present(j2 or {}, 'user.accessToken', 'user.refreshToken', 'accessToken', 'refreshToken')}")
        nu = (j2 or {}).get("user", {})
        new_refresh, new_access = nu.get("refreshToken") or refresh, nu.get("accessToken") or access
        st, *_ = req(base, "POST", "/auth/refresh", headers={"x-refresh-token": refresh})
        lines.append(f"refresh again with the rotated token: {st}")
        st, *_ = req(base, "POST", "/logout", headers={"x-refresh-token": new_refresh, "Authorization": "Bearer " + new_access})
        lines.append(f"logout: {st}")
        st, *_ = req(base, "POST", "/auth/refresh", headers={"x-refresh-token": new_refresh})
        lines.append(f"refresh after logout: {st}")
    return lines


def socket_probe(base, user, pw, library):
    lines = []
    _, _, j, _ = req(base, "POST", "/login", {"username": user, "password": pw}, {"x-return-tokens": "true"})
    tok = j["user"]["accessToken"]
    body = urllib.request.urlopen(base + "/socket.io/?EIO=4&transport=polling", timeout=20).read().decode()
    sid = json.loads(body[1:])["sid"]
    url = f"/socket.io/?EIO=4&transport=polling&sid={sid}"
    text = {"Content-Type": "text/plain;charset=UTF-8"}
    req(base, "POST", url, headers=text, raw=b"40")
    req(base, "GET", url)
    req(base, "POST", url, headers=text, raw=("42" + json.dumps(["auth", tok])).encode())
    events, stop = [], time.time() + 12

    def poll():
        while time.time() < stop:
            r = urllib.request.Request(base + url)
            try:
                b = urllib.request.urlopen(r, timeout=30).read().decode()
            except urllib.error.URLError as e:
                events.append(f"poll ended: {e}")
                return
            for p in filter(None, b.split("\x1e")):
                if p == "2":
                    req(base, "POST", url, headers=text, raw=b"3")
                elif p.startswith("42"):
                    arr = json.loads(p[2:])
                    payload = arr[1] if len(arr) > 1 else None
                    keys = sorted(payload) if isinstance(payload, dict) else type(payload).__name__
                    events.append(f"{arr[0]} {keys}")

    th = threading.Thread(target=poll)
    th.start()
    time.sleep(2)
    auth = {"Authorization": "Bearer " + tok}
    libs = req(base, "GET", "/api/libraries", headers=auth)[2]["libraries"]
    lib = next(x for x in libs if x["name"] == library)["id"]
    items = req(base, "GET", f"/api/libraries/{lib}/items?limit=0&minified=1", headers=auth)[2]["results"]
    item = next(i for i in items if "Opus" in i["media"]["metadata"]["title"])["id"]
    st, *_ = req(base, "PATCH", f"/api/me/progress/{item}", {"currentTime": 12.5, "duration": 60, "progress": 0.2}, auth)
    lines.append(f"PATCH progress: {st}")
    st, *_ = req(base, "POST", f"/api/me/item/{item}/bookmark", {"time": 5, "title": "probe"}, auth)
    lines.append(f"POST bookmark: {st}")
    th.join()
    req(base, "DELETE", f"/api/me/item/{item}/bookmark/5", headers=auth)
    lines += [f"event: {e}" for e in events]
    return lines


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("probe", choices=["auth", "socket"])
    ap.add_argument("--real", required=True)
    ap.add_argument("--silo", required=True)
    ap.add_argument("--creds", required=True)
    ap.add_argument("--account", default="TEST")
    ap.add_argument("--library", default="Audiobooks")
    a = ap.parse_args()
    env = load_env(a.creds)
    user, pw = env[a.account + "_USER"], env[a.account + "_PASS"]
    for name, base in (("real", a.real.rstrip("/")), ("silo", a.silo.rstrip("/"))):
        print(f"===== {name}")
        lines = auth_probe(base, user, pw) if a.probe == "auth" else socket_probe(base, user, pw, a.library)
        for line in lines:
            print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
