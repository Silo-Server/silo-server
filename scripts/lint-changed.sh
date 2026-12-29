#!/usr/bin/env bash
# Lint the Go packages a branch touched and report findings on changed lines.
# Local runs include committed, staged, unstaged and untracked edits.
#
# Usage: scripts/lint-changed.sh [golangci-lint flags...]
#
# BASE_REF                   what to compare with; defaults to origin/main
# LINT_CHANGED_BASE_MODE     merge-base (default), revision for exactly BASE_REF
#                            (a push's before SHA), or pr-merge for the first
#                            parent of the merge commit CI tests
# LINT_SHARD=index/total     lint one share of the packages
set -euo pipefail

base_ref=${BASE_REF:-origin/main}
base_mode=${LINT_CHANGED_BASE_MODE:-merge-base}
lint_shard=${LINT_SHARD:-all}

shard_index=1
shard_total=1
if [[ "$lint_shard" != all ]]; then
	if [[ ! "$lint_shard" =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] || ((BASH_REMATCH[1] > BASH_REMATCH[2])); then
		echo "lint-changed: invalid LINT_SHARD: $lint_shard (want all or index/total)" >&2
		exit 2
	fi
	shard_index=${BASH_REMATCH[1]}
	shard_total=${BASH_REMATCH[2]}
fi

cd "$(git rev-parse --show-toplevel)"
scratch=$(mktemp -d "${TMPDIR:-/tmp}/silo-lint-changed.XXXXXX")
trap 'rm -rf "$scratch"' EXIT

case "$base_mode" in
	merge-base) base=$(git merge-base "$base_ref" HEAD) ;;
	revision) base=$(git rev-parse --verify --end-of-options "${base_ref}^{commit}") ;;
	pr-merge)
		if git rev-parse --verify --quiet 'HEAD^2^{commit}' >/dev/null; then
			base=$(git rev-parse --verify 'HEAD^1^{commit}')
		else
			base=$(git merge-base "$base_ref" HEAD)
		fi
		;;
	*)
		echo "lint-changed: invalid LINT_CHANGED_BASE_MODE: $base_mode" >&2
		exit 2
		;;
esac

# Untracked files join the diff through a throwaway index, so the patch covers
# them without touching the real one.
index=$(git rev-parse --git-path index)
[[ ! -f "$index" ]] || cp "$index" "$scratch/index"
export GIT_INDEX_FILE="$scratch/index"
git add --intent-to-add -- . 2>/dev/null || true
diff_args=(--color=never --no-ext-diff --no-textconv --find-renames "$base" -- '*.go')
git diff --src-prefix=a/ --dst-prefix=b/ --unified=0 "${diff_args[@]}" >"$scratch/changes.patch"
git diff --name-only --diff-filter=d -z "${diff_args[@]}" >"$scratch/files"
unset GIT_INDEX_FILE

# Findings are reported only on changed lines, so a package without a changed Go
# file has nothing to report. go test catches a change that breaks an importer.
root=$PWD
go list -e -f '{{.Dir}}' ./... >"$scratch/dirs"
while IFS= read -r -d '' file; do
	dirname "$root/$file"
done <"$scratch/files" | sort -u >"$scratch/changed-dirs"
grep -xF -f "$scratch/changed-dirs" "$scratch/dirs" >"$scratch/selected" || true

# internal/apiv2 costs about as much to compile and analyze as 40 other
# packages. Shard 1 takes it, and the other shards take their first 40 before
# shard 1 gets any more.
pkgs=()
head_start=0
count=0
if grep -qxF "$root/internal/apiv2" "$scratch/selected"; then
	head_start=$((40 * (shard_total - 1)))
fi
while IFS= read -r dir; do
	if [[ "$dir" == "$root/internal/apiv2" ]]; then
		assigned=1
	elif ((count < head_start)); then
		assigned=$((count % (shard_total - 1) + 2))
		count=$((count + 1))
	else
		assigned=$((count % shard_total + 1))
		count=$((count + 1))
	fi
	if ((assigned == shard_index)); then
		dir=${dir#"$root"}
		pkgs+=("./${dir#/}")
	fi
done <"$scratch/selected"

if ((${#pkgs[@]} == 0)); then
	if git diff --quiet "$base" -- .golangci.yml; then
		echo "lint-changed: no changed Go packages in shard $lint_shard since $base"
		exit 0
	fi
	# Only a run refuses every mistake in a changed config, so lint one small
	# package even though no line in it can have a finding.
	pkgs=(./internal/fspath)
fi

# Trimmed paths let worktrees share compiled packages and lint results. Shared cgo
# output still names the worktree that built it, so its findings would miss this
# diff: lint cgo packages with full paths. CI sets its own GOFLAGS.
if [[ -z "${CI:-}" ]]; then
	goflags=$(go env GOFLAGS)
	if [[ -n "$(go list -e -f '{{if .CgoFiles}}{{.Dir}}{{end}}' "${pkgs[@]}")" ]]; then
		export GOFLAGS="${goflags:+$goflags }-trimpath=false"
	elif [[ " $goflags" != *" -trimpath"* ]]; then
		export GOFLAGS="${goflags:+$goflags }-trimpath"
	fi
fi
echo "lint-changed: linting ${#pkgs[@]} package(s) in shard $lint_shard since $base" >&2
golangci-lint run --new-from-patch="$scratch/changes.patch" "$@" "${pkgs[@]}"
