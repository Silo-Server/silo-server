# CI runs each target separately from the trusted CI tools checkout.
# LINT_BASE_REF, LINT_BASE_MODE, CONTRACT_BASE_REF and TEST_SHARD come from
# the workflow.
.PHONY: lint contracts modules generated api-compat macos-node tests-shard

lint:
	BASE_REF="$${LINT_BASE_REF}" LINT_CHANGED_BASE_MODE="$${LINT_BASE_MODE}" LINT_SHARD="$${LINT_SHARD:-all}" bash .ci-tools/scripts/lint-changed.sh

# These check generated artifacts; assertions about them belong to the tests.
# They don't depend on each other, so they run side by side. --keep-going
# reports every stale artifact at once, and --output-sync keeps the output of
# each check together.
contracts:
	$(MAKE) -f $(firstword $(MAKEFILE_LIST)) --jobs=4 --keep-going --output-sync=target modules generated api-compat macos-node

modules:
	go mod tidy -diff
	@unformatted="$$(gofmt -l .)" || exit 1; if [ -n "$$unformatted" ]; then echo "::error::gofmt is required on:"; echo "$$unformatted"; exit 1; fi
	$(MAKE) -f Makefile verify-fork-pins
	$(MAKE) -f Makefile verify-migrations BASE_REF="origin/$${CONTRACT_BASE_REF}"

# verify-apiv2-openapi is missing on purpose. An internal/apiv2 test makes the
# same comparison, and generating the document here compiles most of the tree.
generated:
	$(MAKE) -f Makefile verify-settings-bindings verify-playback-fixtures verify-route-inventory

api-compat:
	$(MAKE) -f Makefile verify-apiv2-contract CONTRACT_GO_TESTS=0 BASE_REF="origin/$${CONTRACT_BASE_REF}"

macos-node:
	$(MAKE) -f Makefile verify-darwin-node

# internal/apiv2 is the slowest package to compile and its own tests need a
# second build of it, so shard 1 tests its importers and shard 2 tests the
# package itself. The other shards split the rest. A pull request onto a
# branch from before December 2026 has a Makefile without test-shard: it gets
# the older targets, which run the same tests more slowly.
tests-shard:
	@if grep -q '^test-shard:' Makefile; then \
		$(MAKE) -f Makefile test-shard TEST_SHARD="$${TEST_SHARD:?}"; \
	else \
		{ [ "$${TEST_SHARD%/*}" != 1 ] || env -u SILO_TEST_DATABASE_URL $(MAKE) -f Makefile test-go; } && \
		$(MAKE) -f Makefile test-db-pins CI_DB_PINS_SHARD="$${TEST_SHARD:?}"; \
	fi
