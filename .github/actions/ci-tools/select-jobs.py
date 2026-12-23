#!/usr/bin/env python3
"""Skip only understood PR inputs; unknown or incomplete diffs run every job."""

import json
import os
from pathlib import PurePosixPath, Path
import re
import subprocess
import sys


GO_JOBS = ("go-lint", "go-contracts", "go-test", "go-db")
WEB_JOBS = ("web", "web-test")
# Run on every event regardless of what the diff touched.
ALWAYS_JOBS = ("repo-checks",)
SHA = re.compile(r"[0-9a-fA-F]{40}\Z")
# These are embedded by contracts/api/v2 and consumed by the Go compatibility
# gate. Web generation consumes openapi/fixtures.
GO_ONLY_CONTRACTS = frozenset("contracts/api/v2/" + name for name in (
    "breaking-approvals.json", "breaking-approvals.schema.json",
))


# Inputs and outputs that can change web/src/lib/settingsContract.ts.
WEB_SETTINGS_BINDING_EXACT = frozenset({
    "Makefile",
    "go.mod",
    "go.sum",
    "go.work",
    "go.work.sum",
    "web/package.json",
    "web/pnpm-lock.yaml",
    "web/.prettierignore",
    "web/src/lib/settingsContract.ts",
    "web/src/lib/settingsConformance.json",
})
WEB_SETTINGS_BINDING_PREFIXES = (
    ".github/",
    "scripts/",
    "tools/",
    "contracts/settings/",
    "cmd/settingsgen/",
    "internal/lang/",
    "internal/settingscontract/",
    "internal/settingskeys/",
    "web/.prettierrc",
    "web/prettier.config.",
    "web/tailwind.config.",
)

# Inputs and outputs that can change web/src/api/v2/{schema,operations}.ts.
WEB_APIV2_TYPES_EXACT = frozenset({
    "Makefile",
    "contracts/api/v2/openapi.json",
    "web/package.json",
    "web/pnpm-lock.yaml",
    "web/.prettierignore",
    "web/scripts/generate-apiv2.mjs",
    "web/src/api/v2/schema.ts",
    "web/src/api/v2/operations.ts",
})
WEB_APIV2_TYPES_PREFIXES = (
    ".github/",
    "scripts/",
    "tools/",
    "web/.prettierrc",
    "web/prettier.config.",
    "web/tailwind.config.",
)


# Paths that can break the macOS node build: module versions, files a build
# constraint selects, and the packages with a node build. The contracts job also
# builds it when new code uses a platform API or cgo.
DARWIN_BUILD = re.compile(
    r"go\.(mod|sum)\Z|Makefile\Z|web/embed\w*\.go\Z"
    r"|internal/(nodeinstall|nodebuild|imageutil)/"
    r"|(cmd|internal)/.*_(darwin|linux|unix|other|node|arm64|amd64)\.go\Z"
)


def all_jobs(reason):
    return {
        "go": True,
        "web": True,
        "darwin": True,
        "web_settings_binding": True,
        "web_apiv2_types": True,
        "reason": reason,
    }


def touches_web_settings_binding(path):
    return path in WEB_SETTINGS_BINDING_EXACT or path.startswith(WEB_SETTINGS_BINDING_PREFIXES)


def touches_web_apiv2_types(path):
    return path in WEB_APIV2_TYPES_EXACT or path.startswith(WEB_APIV2_TYPES_PREFIXES)


def classify(paths):
    if not paths:
        return all_jobs("empty diff")
    go = web = web_settings_binding = web_apiv2_types = False
    for path in paths:
        parts = PurePosixPath(path).parts
        if (not parts or path.startswith("/") or ".." in parts
                or any(ord(char) < 32 for char in path)):
            return all_jobs("unrecognized path")
        if (path == ".github/evidence.yml"
                or (path.startswith((".github/ISSUE_TEMPLATE/", ".github/DISCUSSION_TEMPLATE/")) and path.endswith((".yml", ".yaml", ".md")))
                or (path.endswith(".md") and path.startswith((".github/", "scripts/", "cmd/")))):
            continue
        if touches_web_settings_binding(path):
            web_settings_binding = True
        if touches_web_apiv2_types(path):
            web_apiv2_types = True
        if (path in GO_ONLY_CONTRACTS
                or path in {"scripts/ci/db-pins.txt", "scripts/ci/db-contracts.txt"}
                or (path.startswith("internal/apiv2/") and path.endswith(".go"))
                or (path.startswith("cmd/") and not path.startswith("cmd/settingsgen/"))):
            go = True
            continue
        # These feed both generated Go artifacts and their Web bindings, or
        # change how validation runs. Keep the entire gate for them.
        # Schemas under docs include executable fixtures whose tests glob all
        # extensions, so Markdown there must also retain validation.
        if (path.startswith((".github/", "scripts/", "contracts/", "tools/", "docs/design/schemas/"))
                or path.startswith(("internal/apiv2/", "internal/settingscontract/", "cmd/"))
                or path in {"Makefile", "go.mod", "go.sum", "go.work", "go.work.sum"}
                or path.startswith(".golangci")):
            go = web = True
        elif path.startswith("web/"):
            # Bindings and assets read by Go tests require both sets of checks.
            if (path.endswith(".go") or path.startswith((
                    "web/src/api/v2/", "web/src/settings/",
                    "web/public/images/collection-templates/",
                    "web/assets-source/collection-templates/",
                    "web/public/vendor/pdfjs/standard_fonts/"))
                    or path in {"web/index.html", "web/src/lib/settingsContract.ts",
                                "web/src/lib/settingsConformance.json",
                                "web/src/pages/admin-settings/settingsWorkerDefaults.ts"}):
                go = True
            web = True
        elif path.startswith(("internal/", "migrations/", "pkg/")) or path.endswith(".go"):
            go = True
        elif ((path.startswith("docs/") or len(parts) == 1) and path.endswith(".md")):
            pass
        elif path in {"LICENSE", "NOTICE"}:
            pass
        else:
            return all_jobs("unknown input")
    return {
        "go": go,
        "web": web,
        "darwin": go and any(DARWIN_BUILD.match(path) for path in paths),
        "web_settings_binding": web and web_settings_binding,
        "web_apiv2_types": web and web_apiv2_types,
        "reason": "complete PR diff",
    }


def git(*args):
    return subprocess.run(["git", *args], check=True, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE).stdout


def plan(event_name, event):
    if event_name != "pull_request":
        return all_jobs("full push or manual validation")
    try:
        pr = event["pull_request"]
        base, head = pr["base"]["sha"], pr["head"]["sha"]
        count = pr["changed_files"]
        if (not isinstance(base, str) or not isinstance(head, str)
                or not SHA.fullmatch(base) or not SHA.fullmatch(head)
                or type(count) is not int or count <= 0):
            return all_jobs("incomplete PR metadata")
        if git("rev-parse", "--is-shallow-repository").strip() != b"false":
            return all_jobs("incomplete checkout history")
        git("cat-file", "-e", base + "^{commit}")
        git("cat-file", "-e", head + "^{commit}")
        git("merge-base", "--is-ancestor", head, "HEAD")
        diff = git("diff", "--name-only", "--no-renames", "-z", base + "..." + head, "--")
        if not diff.endswith(b"\0"):
            return all_jobs("empty or incomplete diff")
        paths = diff[:-1].decode("utf-8").split("\0")
        # --no-renames includes both the deleted and added sides. GitHub can
        # count a rename once, so a larger local count is still complete.
        if len(paths) < count:
            return all_jobs("incomplete changed-file count")
        result = classify(paths)
        result["paths"] = paths
        return result
    except (KeyError, TypeError, ValueError, UnicodeError, OSError, subprocess.CalledProcessError):
        return all_jobs("PR comparison unavailable")


def check_results(needs):
    errors = []
    selection = needs.get("select", {})
    if selection.get("result") != "success":
        errors.append("job selection did not succeed")
    for job in ALWAYS_JOBS:
        result = needs.get(job, {}).get("result")
        if result != "success":
            errors.append(job + " ended with " + str(result))
    outputs = selection.get("outputs", {})
    for group, jobs in (("go", GO_JOBS), ("web", WEB_JOBS)):
        selected = outputs.get(group)
        if selected not in {"true", "false"}:
            errors.append(group + " selection is missing or invalid")
        for job in jobs:
            result = needs.get(job, {}).get("result")
            if result != "success" and not (selected == "false" and result == "skipped"):
                errors.append(job + " ended with " + str(result))
    return errors


def main():
    if len(sys.argv) != 2 or sys.argv[1] not in {"plan", "check"}:
        raise SystemExit("expected plan or check")
    if sys.argv[1] == "check":
        needs = json.loads(os.environ["CI_JOB_RESULTS"])
        errors = check_results(needs)
        if errors:
            cancelled_jobs = sorted(job for job, outcome in needs.items()
                                    if outcome.get("result") == "cancelled")
            if cancelled_jobs:
                print("Cancelled CI jobs: " + ", ".join(cancelled_jobs))
            for error in errors:
                print("::error::" + error)
            # A distinct nonzero status preserves cancellation evidence without
            # turning an unexpectedly cancelled required child into success.
            if cancelled_jobs and all(error.endswith(" ended with cancelled")
                                      for error in errors):
                return 2
            return 1
        print("Every selected CI job passed.")
        return 0
    try:
        event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
        result = plan(os.environ.get("GITHUB_EVENT_NAME", ""), event)
    except (KeyError, OSError, ValueError, TypeError):
        result = all_jobs("event metadata unavailable")
    print(json.dumps(result, sort_keys=True))
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        for group in ("go", "web", "darwin", "web_settings_binding", "web_apiv2_types"):
            output.write(group + "=" + str(result[group]).lower() + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
