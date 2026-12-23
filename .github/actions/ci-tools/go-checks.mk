# CI runs each target separately from the trusted CI tools checkout.
# LINT_BASE_REF, LINT_BASE_MODE, CONTRACT_BASE_REF and TEST_SHARD come from
# the workflow.
.PHONY: lint contracts modules generated api-compat macos-node tests-shard

lint:
	BASE_REF="$${LINT_BASE_REF}" LINT_CHANGED_BASE_MODE="$${LINT_BASE_MODE}" LINT_SHARD="$${LINT_SHARD:-all}" bash .ci-tools/scripts/lint-changed.sh

# These check generated artifacts; assertions about them belong to the tests.
# Run with --keep-going to report every stale artifact at once.
contracts: modules generated api-compat macos-node

modules:
	go mod tidy -diff
	@unformatted="$$(gofmt -l .)" || exit 1; if [ -n "$$unformatted" ]; then echo "::error::gofmt is required on:"; echo "$$unformatted"; exit 1; fi
	$(MAKE) -f Makefile verify-fork-pins
	$(MAKE) -f Makefile verify-migrations BASE_REF="origin/$${CONTRACT_BASE_REF}"

generated:
	$(MAKE) -f Makefile verify-settings-bindings verify-playback-fixtures verify-route-inventory verify-apiv2-openapi

api-compat:
	$(MAKE) -f Makefile verify-apiv2-contract CONTRACT_GO_TESTS=0 BASE_REF="origin/$${CONTRACT_BASE_REF}"

macos-node:
	$(MAKE) -f Makefile verify-darwin-node

# Shard 1 tests internal/apiv2 and the packages that import it, so only one
# runner compiles it. Shard 2 tests everything else. Go's test cache cannot
# see files a test's child process reads, so packages whose tests start go,
# git or node always rerun.
APIV2_GROUP := internal/apiv2 internal/api cmd/silo cmd/apiv2-contract-diff cmd/apiv2-openapi internal/contractspec internal/plugins/eventcontract
STARTS_TOOLS := (exec\.Command(Context)?\(([^,]+, )?"(go|git|node)"|LookPath\("(go|git|node)"\))

tests-shard:
	$(MAKE) -f Makefile embed-stub
	@case "$${TEST_SHARD:?}" in 1/2|2/2) ;; *) echo "::error::invalid TEST_SHARD: $$TEST_SHARD" >&2; exit 2 ;; esac; \
	listed="$$(go list -f '{{.ImportPath}} {{.Module.Path}}' ./...)" || exit $$?; \
	uncached="$$(git grep -hlE '$(STARTS_TOOLS)' -- '*_test.go' | sed 's@/[^/]*$$@@' | sort -u | tr '\n' ' ')"; \
	pick() { printf '%s\n' "$$listed" | awk -v shard="$$TEST_SHARD" -v group="$(APIV2_GROUP)" -v uncached="$$uncached" -v want="$$1" '\
		BEGIN { n = split(group, g, " "); for (i = 1; i <= n; i++) apiv2[g[i]] = 1; \
		        n = split(uncached, u, " "); for (i = 1; i <= n; i++) fresh[u[i]] = 1 } \
		{ dir = substr($$1, length($$2) + 2); \
		  if ((shard == "1/2") == (dir in apiv2) && (want == "fresh") == (dir in fresh)) printf "%s ", $$1 }'; }; \
	cached="$$(pick cached)"; fresh="$$(pick fresh)"; \
	[ -n "$$cached" ] || { echo "::error::Go test shard $$TEST_SHARD has no packages" >&2; exit 1; }; \
	failed=0; \
	go test $$cached || failed=1; \
	[ -z "$$fresh" ] || go test -count=1 $$fresh || failed=1; \
	exit $$failed
