#!/usr/bin/env python3
"""Fail when tracked paths collide on a case-insensitive file system.

Linux checks out Foo.ts beside foo.ts without complaint; macOS and Windows
builds then fail. JS and TS modules also collide once the extension an import
omits is removed (Tabs.tsx and tabs.ts, or Tabs/index.ts and tabs.ts).
"""
import collections
import re
import subprocess
import sys

MODULE_EXTENSION = re.compile(r"(?:\.d\.ts|\.[cm]?js|\.jsx|\.tsx?)$")


def collisions(files):
    names = collections.defaultdict(set)
    for file in files:
        parts = file.split("/")
        for end in range(1, len(parts) + 1):
            name = "/".join(parts[:end])
            names[name.casefold()].add(name)
    imports = collections.defaultdict(dict)
    for file in files:
        module = MODULE_EXTENSION.sub("", file)
        if module != file:
            # An index module also answers to its directory's name.
            for name in {module, module.removesuffix("/index")}:
                imports[name.casefold()][file] = name
    found = {tuple(sorted(group)) for group in names.values() if len(group) > 1}
    found |= {tuple(sorted(group)) for group in imports.values() if len(set(group.values())) > 1}
    return sorted(found)


def main():
    listed = subprocess.run(["git", "ls-files", "-z", "--full-name", "--", ":/"], check=True, stdout=subprocess.PIPE)
    found = collisions([path for path in listed.stdout.decode().split("\0") if path])
    for group in found:
        print("::error::paths collide on macOS and Windows: " + ", ".join(group))
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main())
