#!/usr/bin/env bash
# Analyze the Go packages a branch touched and report findings on changed lines.
# Local runs include committed, staged, unstaged and untracked edits.
# Gocritic runs on changed lines through .golangci.yml locally and in CI.
#
# Usage: scripts/lint-changed.sh [golangci-lint flags...]
# BASE_REF defaults to origin/main. LINT_CHANGED_BASE_MODE defaults to merge-base
# for PR/local comparisons; revision compares exactly BASE_REF (a push's before
# SHA). An unavailable comparison runs unfiltered lint over the whole tree.
set -euo pipefail

base_mode=${LINT_CHANGED_BASE_MODE:-merge-base}
ci_mode=${LINT_CHANGED_CI:-0}
lint_shard=${LINT_SHARD:-all}
case "$base_mode" in
	merge-base | revision | pr-merge) ;;
	*) echo "lint-changed: invalid LINT_CHANGED_BASE_MODE: $base_mode" >&2; exit 2 ;;
esac
case "$ci_mode" in
	0 | 1) ;;
	*) echo "lint-changed: LINT_CHANGED_CI must be 0 or 1" >&2; exit 2 ;;
esac
shard_index=0
shard_total=0
if [[ "$lint_shard" != all ]]; then
	if [[ ! "$lint_shard" =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]]; then
		echo "lint-changed: invalid LINT_SHARD: $lint_shard (want all or index/total)" >&2
		exit 2
	fi
	shard_index=${BASH_REMATCH[1]}
	shard_total=${BASH_REMATCH[2]}
	if ((shard_index > shard_total)); then
		echo "lint-changed: invalid LINT_SHARD: $lint_shard (index exceeds total)" >&2
		exit 2
	fi
fi
if [[ "$base_mode" == revision ]]; then
	base_ref=${BASE_REF-}
else
	base_ref=${BASE_REF:-origin/main}
fi

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
scratch=$(mktemp -d "${TMPDIR:-/tmp}/silo-lint-changed.XXXXXX")
trap 'rm -rf "$scratch"' EXIT

run_lint() {
	if [[ "$ci_mode" == 0 ]]; then
		golangci-lint run --enable gocritic "$@"
	else
		golangci-lint run "$@"
	fi
}

list_all_packages() {
	local out=$1 dir rel
	: >"$out"
	go list -e -f '{{.Dir}}' ./... >"$scratch/all-dirs"
	while IFS= read -r dir; do
		if [[ "$dir" == "$repo_root" ]]; then
			rel=./
		elif [[ "$dir" == "$repo_root/"* ]]; then
			rel="./${dir#"$repo_root/"}"
		else
			continue
		fi
		printf '%s\n' "$rel" >>"$out"
	done <"$scratch/all-dirs"
	LC_ALL=C sort -u -o "$out" "$out"
}

select_shard() {
	local total=$shard_total idx=$((shard_index - 1))
	local has_apiv2=0 p assigned rr=0
	local -a selected=()
	for p in "$@"; do
		if [[ "$p" == "./internal/apiv2" ]]; then
			has_apiv2=1
			break
		fi
	done
	# When linting a large set that includes internal/apiv2 across 5+ shards,
	# isolate internal/apiv2 (shard 1), internal/api/handlers (shard 2), and
	# internal/playback + cmd/silo (shard 3), and balance the rest across
	# shards 4..N. Across 4 shards, isolate internal/apiv2 + cmd/silo on
	# shard 1 and spread the remaining packages across shards 2..4.
	local isolate_mode=0
	if ((has_apiv2 == 1 && total >= 5 && $# >= 16)); then
		isolate_mode=5
	elif ((has_apiv2 == 1 && total >= 4 && $# >= 16)); then
		isolate_mode=4
	fi
	for p in "$@"; do
		if ((isolate_mode == 5)); then
			case "$p" in
				./internal/apiv2) assigned=0 ;;
				./internal/api/handlers) assigned=1 ;;
				./internal/playback | ./cmd/silo) assigned=2 ;;
				./internal/jellycompat) assigned=3 ;;
				*)
					assigned=$((rr % (total - 3) + 3))
					rr=$((rr + 1))
					;;
			esac
		elif ((isolate_mode == 4)); then
			case "$p" in
				./internal/apiv2 | ./cmd/silo) assigned=0 ;;
				./internal/api/handlers) assigned=1 ;;
				./internal/playback) assigned=2 ;;
				./internal/jellycompat) assigned=$((2 % (total - 1) + 1)) ;;
				*)
					assigned=$((rr % (total - 1) + 1))
					rr=$((rr + 1))
					;;
			esac
		else
			case "$p" in
				./internal/apiv2) assigned=0 ;;
				*)
					assigned=$((rr % total))
					rr=$((rr + 1))
					;;
			esac
		fi
		if ((assigned == idx)); then
			selected+=("$p")
		fi
	done
	shard_pkgs=("${selected[@]}")
}

comparison=
if [[ "$base_mode" == pr-merge ]]; then
	# A pull-request merge ref is the tree CI tests, with the target as parent 1.
	if git rev-parse --verify --end-of-options 'HEAD^2^{commit}' >/dev/null 2>&1; then
		comparison=$(git rev-parse --verify --end-of-options 'HEAD^1^{commit}')
	else
		echo "lint-changed: tested PR merge unavailable; checking target merge base" >&2
		comparison=$(git merge-base "$base_ref" HEAD) || comparison=
	fi
elif [[ "$base_mode" == merge-base ]]; then
	if ! comparison=$(git merge-base "$base_ref" HEAD); then
		echo "lint-changed: cannot find merge base for $base_ref; analyzing all packages" >&2
	fi
else
	# A missing before object (for example after a force push), or an all-zero
	# before SHA on a new branch, cannot provide a safe changed-line filter.
	if ! comparison=$(git rev-parse --verify --end-of-options "${base_ref}^{commit}"); then
		echo "lint-changed: cannot resolve previous revision $base_ref; checking target merge base" >&2
		if [[ -n "${LINT_CHANGED_TARGET_REF:-}" ]]; then
			comparison=$(git merge-base "$LINT_CHANGED_TARGET_REF" HEAD) || comparison=
			# HEAD as the fallback base would hide every committed finding.
			if [[ "$comparison" == "$(git rev-parse HEAD)" ]]; then
				comparison=
			fi
		fi
	fi
fi
echo "lint-changed: resolved base $comparison (requested $base_ref)" >&2
if [[ -z "$comparison" ]]; then
	if ((shard_total > 0)); then
		list_all_packages "$scratch/full-pkgs"
		mapfile -t pkgs <"$scratch/full-pkgs"
		shard_pkgs=()
		select_shard "${pkgs[@]}"
		if [[ ${#shard_pkgs[@]} -eq 0 ]]; then
			echo "lint-changed: shard $lint_shard has no packages to lint" >&2
			exit 0
		fi
		run_lint "$@" "${shard_pkgs[@]}"
		exit
	fi
	run_lint "$@" ./...
	exit
fi

# Keep command failures observable: process substitutions can silently discard
# a failed git/go command's exit status. NUL records preserve unusual filenames.
git diff --color=never --no-ext-diff --no-textconv --no-renames --name-only -z "$comparison" -- >"$scratch/tracked"
git ls-files --others --exclude-standard -z >"$scratch/untracked"
cat "$scratch/tracked" "$scratch/untracked" >"$scratch/changed"
git diff --color=never --no-ext-diff --no-textconv --no-renames --diff-filter=D --name-only -z "$comparison" -- '*.go' >"$scratch/deleted-go"

full_tree=${LINT_CHANGED_FULL_TREE:-0}
unsafe_paths=0
: >"$scratch/dirs"
while IFS= read -r -d '' file; do
	go_input=1
	case "$file" in
		go.mod | go.sum | go.work | go.work.sum | */go.mod | */go.sum | */go.work | */go.work.sum | \
		.golangci.* | */.golangci.* | .go-version | .github/actions/setup-go/* | \
		.github/actions/ci-tools/go-checks.mk | \
		scripts/lint-changed.sh | internal/routeinventory/lintrules/* | vendor/* | \
		*.c | *.cc | *.cpp | *.cxx | *.h | *.hh | *.hpp | *.s | *.S | *.swig | *.swigcxx)
			full_tree=1 ;;
		Makefile | .github/workflows/*)
			full_tree=1 ;;
		*.go)
			dir=${file%/*}
			[[ "$dir" != "$file" ]] || dir=.
			printf '%s\n' "$dir" >>"$scratch/dirs" ;;
		contracts/* | migrations/* | internal/* | cmd/* | pkg/*)
			# The nearest Go directory owns non-Go package inputs. Deletions
			# and inputs without a Go ancestor require the whole tree.
			dir=${file%/*}
			if [[ ! -f "$file" ]]; then
				full_tree=1
			else
				while ! compgen -G "$dir/*.go" >/dev/null; do
					if [[ "$dir" == . ]]; then break; fi
					if [[ "$dir" == */* ]]; then dir=${dir%/*}; else dir=.; fi
				done
				if compgen -G "$dir/*.go" >/dev/null; then
					printf '%s\n' "$dir" >>"$scratch/dirs"
				else
					full_tree=1
				fi
			fi ;;
		web/dist/*) full_tree=1 ;;
		*) go_input=0 ;;
	esac
	# Only Go inputs participate in package patterns or changed-line reporting.
	# An unusual documentation filename must not enroll unrelated Go packages.
	if [[ "$go_input" == 1 && ! "$file" =~ ^[a-zA-Z0-9_./-]+$ ]]; then
		unsafe_paths=1
	fi
done <"$scratch/changed"

if [[ "$unsafe_paths" == 1 ]]; then
	echo "lint-changed: unusual filenames require unfiltered full-tree analysis" >&2
	if ((shard_total > 0 && shard_index > 1)); then
		echo "lint-changed: shard $lint_shard defers unfiltered unusual-path analysis to shard 1/$shard_total" >&2
		exit 0
	fi
	run_lint "$@" ./...
	exit
fi

# Deleting or moving a package/declaration can break importers elsewhere. Keep
# the no-renames deletion list for package scope, but retain rename metadata in
# the patch so an unchanged move does not report inherited findings as new.
[[ ! -s "$scratch/deleted-go" ]] || full_tree=1
git diff --color=never --no-ext-diff --no-textconv --find-renames --src-prefix=a/ --dst-prefix=b/ --unified=0 "$comparison" -- '*.go' >"$scratch/changes.patch"
while IFS= read -r -d '' file; do
	[[ "$file" == *.go ]] || continue
	# --no-index returns 1 when it successfully finds a difference; other
	# failures must stop lint instead of dropping the untracked file.
	if git diff --no-index --color=never --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ --unified=0 -- /dev/null "$file" >>"$scratch/changes.patch"; then
		:
	else
		status=$?
		[[ "$status" == 1 ]] || exit "$status"
	fi
done <"$scratch/untracked"

pkgs=()
if [[ "$full_tree" == 1 ]]; then
	if ((shard_total > 0)); then
		list_all_packages "$scratch/full-pkgs"
		mapfile -t pkgs <"$scratch/full-pkgs"
	else
		pkgs=(./...)
	fi
else
	sort -u "$scratch/dirs" >"$scratch/changed-dirs"
	if [[ -s "$scratch/changed-dirs" ]]; then
		# -e leaves source/type failures for golangci-lint to report, while the
		# command's own failure still aborts. Dir handles the module root without
		# relying on module-name prefixes. ./... excludes testdata/deleted packages.
		go list -e -f '{{.Dir}}' ./... >"$scratch/packages"
		while IFS= read -r dir; do
			if [[ "$dir" == "$repo_root" ]]; then
				rel=.
			elif [[ "$dir" == "$repo_root/"* ]]; then
				rel=${dir#"$repo_root/"}
			else
				continue
			fi
			if grep -qxF -- "$rel" "$scratch/changed-dirs"; then
				[[ "$rel" != . ]] || rel=
				pkgs+=("./${rel}")
			fi
		done <"$scratch/packages"
	fi
fi

if [[ ${#pkgs[@]} -eq 0 ]]; then
	echo "lint-changed: no changed Go packages since $base_ref"
	exit 0
fi
if ((shard_total > 0)); then
	shard_pkgs=()
	select_shard "${pkgs[@]}"
	pkgs=("${shard_pkgs[@]}")
	if [[ ${#pkgs[@]} -eq 0 ]]; then
		echo "lint-changed: shard $lint_shard has no packages to lint since $base_ref" >&2
		exit 0
	fi
fi
if [[ "$full_tree" == 1 ]]; then
	if ((shard_total > 0)); then
		echo "lint-changed: shared or deleted Go inputs require full-tree analysis (shard $lint_shard: ${#pkgs[@]} package(s)) since $base_ref" >&2
	else
		echo "lint-changed: shared or deleted Go inputs require full-tree analysis since $base_ref" >&2
	fi
else
	if ((shard_total > 0)); then
		echo "lint-changed: shard $lint_shard linting ${#pkgs[@]} package(s) since $base_ref" >&2
	else
		echo "lint-changed: ${#pkgs[@]} package(s) changed since $base_ref" >&2
	fi
fi
run_lint --new-from-patch="$scratch/changes.patch" "$@" "${pkgs[@]}"
