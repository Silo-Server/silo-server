#!/usr/bin/env python3
"""Check a server release version and compute its Docker tags.

Release tags are vX.Y.Z, vX.Y.Z-beta.N or vX.Y.Z-rc.N. See docs/release-versioning.md.

    release_version.py check VERSION        key=value lines for $GITHUB_OUTPUT
    release_version.py docker-tags VERSION  one Docker tag per line
    release_version.py next patch|minor     the version a scheduled release takes

Both read the repository's v* tags with git.
"""

import argparse
import re
import subprocess
import sys

TAG = re.compile(r"v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(beta|rc)\.([1-9][0-9]*))?")
# Within one X.Y.Z, betas come first, then release candidates, then the release.
STAGES = ["beta", "rc", "stable"]
STABLE = STAGES.index("stable")


class ReleaseError(Exception):
    pass


class NotScheduled(ReleaseError):
    """The next release is made by hand, so a scheduled release has nothing to do."""


# next exits with this when a scheduled release should skip, and 1 on any other error.
NOT_SCHEDULED = 3


def parse(name):
    """Return a sortable key (major, minor, patch, stage, number) for a release tag, else None.

    A stable release sorts after all of its betas and release candidates.
    """
    match = TAG.fullmatch(name)
    if not match:
        return None
    major, minor, patch, stage, number = match.groups()
    return (int(major), int(minor), int(patch), STAGES.index(stage or "stable"), int(number or 0))


def text(key):
    core = f"{key[0]}.{key[1]}.{key[2]}"
    return core if is_stable(key) else f"{core}-{STAGES[key[3]]}.{key[4]}"


def is_stable(key):
    return key[3] == STABLE


def release_keys(tags):
    return sorted(key for key in map(parse, tags) if key)


def check(tags, version):
    key = parse(version)
    if not key:
        raise ReleaseError(f"Version must look like 0.24.0, 1.0.0-beta.1 or 1.0.0-rc.1, got {version!r}.")
    existing = release_keys(tags)
    if key in existing:
        raise ReleaseError(f"v{text(key)} already exists.")
    if existing and key < existing[-1]:
        raise ReleaseError(f"v{text(key)} is older than the newest release, v{text(existing[-1])}.")
    # A beta or release candidate follows the previous release of any kind; a
    # stable release follows the previous stable one.
    older = [k for k in existing if k < key and (not is_stable(key) or is_stable(k))]
    # An X.Y.0 release's notes cover everything since the last X.Y.0, the patch
    # releases in between included.
    minors = [k for k in older if k[2] == 0] if is_stable(key) and key[2] == 0 else []
    notes_from = minors or older
    return {
        "version": text(key),
        "tag": f"v{text(key)}",
        "prerelease": "false" if is_stable(key) else "true",
        "previous_tag": f"v{text(older[-1])}" if older else "",
        "notes_tag": f"v{text(notes_from[-1])}" if notes_from else "",
    }


def docker_tags(tags, version):
    """Docker tags for a published release.

    latest moves to the newest release, and to a beta or release candidate only
    while no 1.x release exists yet (those of 1.0.0). X.Y and X move only to the
    newest release in their line, so a fix to an older line never takes them
    back. Every main build moves dev instead (see docker.yml).
    """
    key = parse(version)
    if not key:
        raise ReleaseError(f"Version must look like 0.24.0, 1.0.0-beta.1 or 1.0.0-rc.1, got {version!r}.")
    existing = release_keys([*tags, f"v{text(key)}"])
    out = [text(key)]
    if is_stable(key):
        same_minor = [k for k in existing if is_stable(k) and k[:2] == key[:2]]
        if key == same_minor[-1]:
            out.append(f"{key[0]}.{key[1]}")
        same_major = [k for k in existing if is_stable(k) and k[0] == key[0]]
        if key[0] >= 1 and key == same_major[-1]:
            out.append(f"{key[0]}")
    # Of the betas and release candidates, only 1.0.0's compete for latest,
    # and only until a 1.x release exists.
    v1_released = any(is_stable(k) and k[0] >= 1 for k in existing)
    candidates = [k for k in existing if is_stable(k) or (k[:3] == (1, 0, 0) and not v1_released)]
    if candidates and key == candidates[-1]:
        out.append("latest")
    return out


def next_version(tags, part):
    """The version after the newest release, for the daily and weekly 0.x releases.

    The first release, betas, release candidates, and 1.0 and later are made by
    hand, so this refuses when there is no release yet, a prerelease is the
    newest one, or 1.0 has shipped.
    """
    existing = release_keys(tags)
    if not existing:
        raise NotScheduled("There is no release yet. Make the first one by hand.")
    newest = existing[-1]
    if not is_stable(newest):
        raise NotScheduled(f"The newest release is v{text(newest)}, a prerelease. Release the next one by hand.")
    major, minor, patch = newest[:3]
    if major >= 1:
        raise NotScheduled(f"The newest release is v{text(newest)}. Scheduled releases stop at 1.0.")
    if part == "minor":
        return f"{major}.{minor + 1}.0"
    return f"{major}.{minor}.{patch + 1}"


def git_tags():
    return subprocess.run(
        ["git", "tag", "--list", "v*"], check=True, capture_output=True, text=True
    ).stdout.split()


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=["check", "docker-tags", "next"])
    parser.add_argument("version", help="the version, or patch or minor for next")
    args = parser.parse_args(argv)
    try:
        if args.command == "check":
            for name, value in check(git_tags(), args.version).items():
                print(f"{name}={value}")
        elif args.command == "next":
            if args.version not in ("patch", "minor"):
                raise ReleaseError(f"next takes patch or minor, got {args.version!r}.")
            print(next_version(git_tags(), args.version))
        else:
            print("\n".join(docker_tags(git_tags(), args.version)))
    except ReleaseError as error:
        print(f"::error::{error}", file=sys.stderr)
        return NOT_SCHEDULED if isinstance(error, NotScheduled) else 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
