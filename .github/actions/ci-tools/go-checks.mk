# CI runs each target separately from the trusted CI tools checkout.
# LINT_BASE_REF, LINT_BASE_MODE, CONTRACT_BASE_REF, and TEST_GOFLAGS come from
# the workflow.
.PHONY: lint vet vet-linux vet-darwin contracts tests tests-shard test-dependencies

lint:
	@if [ "$${LINT_CHECK_GOFMT:-1}" != "0" ]; then \
		unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "::error::gofmt is required on:"; echo "$$unformatted"; exit 1; fi; \
	fi
	BASE_REF="$${LINT_BASE_REF}" LINT_CHANGED_CI=1 LINT_CHANGED_BASE_MODE="$${LINT_BASE_MODE}" LINT_SHARD="$${LINT_SHARD:-all}" CI_OPERATION=lint bash .ci-tools/scripts/lint-changed.sh

# The whole tree, so a change that breaks vet in a package it did not touch
# still fails; lint-changed reports only changed lines. The macOS node build
# is vetted too, since Linux never compiles the darwin installer, and its
# cross-build fails on a new cgo import or a gap in imageutil's node stub.
vet: vet-linux vet-darwin

vet-linux:
	@shard="$${VET_SHARD:-all}"; \
	if [ "$$shard" = "all" ]; then \
		go vet ./...; \
	else \
		idx="$${shard%%/*}"; total="$${shard#*/}"; \
		if [ "$$idx/$$total" != "$$shard" ] || ! [ "$$idx" -ge 1 ] 2>/dev/null || ! [ "$$total" -ge 1 ] 2>/dev/null || [ "$$idx" -gt "$$total" ]; then \
			echo "::error::invalid VET_SHARD: $$shard" >&2; exit 2; \
		fi; \
		listed="$$(go list ./... | LC_ALL=C sort)" || exit $$?; \
		packages="$$(printf '%s\n' "$$listed" | awk -v idx="$$((idx - 1))" -v total="$$total" '\
			BEGIN { rr = 0 } \
			{ \
				if (total >= 4) { \
					if ($$0 ~ /\/(internal\/apiv2|cmd\/silo|internal\/api|cmd\/apiv2-contract-diff|cmd\/apiv2-openapi|internal\/contractspec|internal\/plugins\/eventcontract)$$/) { a = 0 } \
					else if ($$0 ~ /\/internal\/api\/handlers$$/) { a = 1 } \
					else { a = (rr % (total - 2)) + 2; rr++ } \
				} else if (total == 3) { \
					if ($$0 ~ /\/(internal\/apiv2|cmd\/silo|internal\/api|cmd\/apiv2-contract-diff|cmd\/apiv2-openapi|internal\/contractspec|internal\/plugins\/eventcontract)$$/) { a = 0 } \
					else if ($$0 ~ /\/internal\/api\/handlers$$/) { a = 1 } \
					else { a = (rr % (total - 1)) + 1; rr++ } \
				} else { \
					a = rr % total; rr++ \
				} \
				if (a == idx) printf "%s ", $$0 \
			}')" || exit $$?; \
		if [ -z "$$packages" ]; then echo "::error::vet shard $$shard package list is empty" >&2; exit 1; fi; \
		go vet $$packages; \
	fi

vet-darwin:
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet -trimpath -tags silo_node ./cmd/silo/ ./internal/nodeinstall/ ./internal/nodebuild/ ./internal/imageutil/ ./web/
	$(MAKE) -f Makefile build-node-darwin NODE_DARWIN_OUT=/dev/null

# Package assertions belong to the tests lane; these check generated artifacts.
contracts:
	$(MAKE) -j1 -f Makefile verify-settings-bindings verify-playback-fixtures verify-route-inventory
	$(MAKE) -j1 -f Makefile verify-apiv2-openapi CONTRACT_GO_TESTS=0
	git fetch --no-tags origin "+refs/heads/$${CONTRACT_BASE_REF}:refs/remotes/origin/$${CONTRACT_BASE_REF}"
	@base="$$(git merge-base "origin/$${CONTRACT_BASE_REF}" HEAD)" && \
		entry="$$(git ls-tree "$$base" -- contracts/api/v2/openapi.json)" && \
		blob="$$(printf '%s\n' "$$entry" | awk '$$2 == "blob" { print $$3 }')" && \
		if [ -n "$$blob" ]; then git cat-file -e "$$blob"; fi
	$(MAKE) -j1 -f Makefile verify-apiv2-contract CONTRACT_GO_TESTS=0 BASE_REF="origin/$${CONTRACT_BASE_REF}"

# Go's test cache cannot see files a test's child process reads, so these
# packages always rerun; the grep fails when a new test starts go, git, or node
# outside them or the packages whose subprocess inputs are immutable.
UNCACHED := internal/jellycompat internal/pluginhost internal/plugins scripts/ci/sizeratchet scripts/ci/migrationcheck
UNCACHED_NON_APIV2 := $(filter-out cmd/silo,$(UNCACHED))
# Shard 2 runs cmd/silo uncached beside the apiv2 packages, so shard 6
# leaves it out.
SHARD2_EXTRA_PKGS := cmd/silo
# subprocess-manifest: scripts/ci/subprocess-tests.json
# deferred: no recorded occurrence; retain UNCACHED and the subprocess guard.
IMMUTABLE := internal/contractspec internal/debugserver
SHARD1_PKGS := internal/apiv2
APIV2_EXTRA_PKGS := internal/api cmd/apiv2-contract-diff cmd/apiv2-openapi internal/contractspec internal/plugins/eventcontract
SHARD2_PKGS := internal/api/handlers
SHARD3_PKGS := internal/playback internal/transcodenode internal/auth

test-dependencies:
	@variants="$$(go list -deps -test -f '{{.ImportPath}}|{{.ForTest}}' ./internal/auth/ ./internal/api/handlers/)" || exit $$?; \
	[ -n "$$variants" ] || { echo "::error::test dependency metadata is empty"; exit 1; }; \
	printf '%s\n' "$$variants" | awk -F '|' '\
	  $$2 != "" { split($$1, name, " "); \
	    if ((name[1] == "github.com/Silo-Server/silo-server/internal/api/handlers" || \
	         name[1] == "github.com/Silo-Server/silo-server/internal/apiv2") && name[1] != $$2) { \
	      print "::error::lower-layer external test recompiles " $$0; bad=1 \
	    } \
	  } END { exit bad }'

tests: test-dependencies
	@want="$$(printf '%s\n' $(wildcard $(UNCACHED) $(IMMUTABLE)) | sort -u)"; \
	got="$$(git grep -l -E '(exec\.Command(Context)?\(([^,]+, )?"(go|git|node)"|LookPath\("(go|git|node)"\))' -- '*_test.go' | sed 's@/[^/]*$$@@' | sort -u)"; \
	if [ "$$want" != "$$got" ]; then echo "::error::packages whose tests start go, git, or node changed"; echo "want: $$want"; echo "got: $$got"; exit 1; fi
	$(MAKE) -f Makefile embed-stub
	@if [ "$${GITHUB_EVENT_NAME}" = schedule ]; then \
		GOFLAGS="$${TEST_GOFLAGS}" $(MAKE) -f Makefile test-go; \
	else \
		listed="$$(go list -f '{{.ImportPath}} {{.Module.Path}}' ./...)" || exit $$?; \
		packages="$$(printf '%s\n' "$$listed" | awk -v excluded="$(UNCACHED)" '\
			BEGIN { n = split(excluded, paths, " "); for (i = 1; i <= n; i++) uncached[paths[i]] = 1 } \
		NF == 2 && !(substr($$1, length($$2) + 2) in uncached) { printf "%s ", $$1 } \
		')" || exit $$?; \
		if [ -z "$$packages" ]; then echo "::error::ordinary Go test package list is empty"; exit 1; fi; \
		GOFLAGS="$${TEST_GOFLAGS}" $(MAKE) -f Makefile test-go GO_TEST_PACKAGES="$$packages" && \
			go test -count=1 $(addprefix ./,$(UNCACHED)); \
	fi

tests-shard:
	@shard="$${TEST_SHARD:?TEST_SHARD is required}"; \
	case "$$shard" in \
		1/6) \
			$(MAKE) -f Makefile embed-stub && \
			if [ "$${GITHUB_EVENT_NAME}" = schedule ]; then \
				GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test $(addprefix ./,$(SHARD1_PKGS)); \
			else \
				go run ./.ci-tools/scripts/ci/parpkg -workers 4 -shard 1/2 ./internal/apiv2; \
			fi ;; \
		2/6) \
			$(MAKE) -f Makefile embed-stub && \
			if [ "$${GITHUB_EVENT_NAME}" = schedule ]; then \
				GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test ./cmd/silo $(addprefix ./,$(APIV2_EXTRA_PKGS)); \
			else \
				go run ./.ci-tools/scripts/ci/parpkg -workers 4 -shard 2/2 ./internal/apiv2 && \
				go test -count=1 ./cmd/silo $(addprefix ./,$(APIV2_EXTRA_PKGS)); \
			fi ;; \
		3/6) \
			$(MAKE) -f Makefile embed-stub && \
			if [ "$${GITHUB_EVENT_NAME}" = schedule ]; then \
				GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test $(addprefix ./,$(SHARD2_PKGS)); \
			else \
				go run ./.ci-tools/scripts/ci/parpkg -workers 4 ./internal/api/handlers; \
			fi ;; \
		4/6) \
			$(MAKE) -f Makefile embed-stub && \
			GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test $(addprefix ./,$(SHARD3_PKGS)) ;; \
		5/6) \
			$(MAKE) -f .ci-tools/.github/actions/ci-tools/go-checks.mk test-dependencies && \
			want="$$(printf '%s\n' $(wildcard $(UNCACHED) $(IMMUTABLE)) | sort -u)" && \
			got="$$(git grep -l -E '(exec\.Command(Context)?\(([^,]+, )?"(go|git|node)"|LookPath\("(go|git|node)"\))' -- '*_test.go' | sed 's@/[^/]*$$@@' | sort -u)" && \
			if [ "$$want" != "$$got" ]; then echo "::error::packages whose tests start go, git, or node changed"; echo "want: $$want"; echo "got: $$got"; exit 1; fi && \
			$(MAKE) -f Makefile embed-stub && \
			if [ "$${GITHUB_EVENT_NAME}" = schedule ]; then \
				GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test $(addprefix ./,$(UNCACHED_NON_APIV2)) && \
				go test -race -count=1 ./internal/database/queryattr/; \
			else \
				go test -count=1 $(addprefix ./,$(UNCACHED_NON_APIV2)) && \
				go test -race -count=1 ./internal/database/queryattr/; \
			fi ;; \
		6/6) \
			$(MAKE) -f Makefile embed-stub && \
			listed="$$(go list -f '{{.ImportPath}} {{.Module.Path}}' ./...)" && \
			packages="$$(printf '%s\n' "$$listed" | awk -v excluded="$(UNCACHED) $(SHARD1_PKGS) $(SHARD2_EXTRA_PKGS) $(APIV2_EXTRA_PKGS) $(SHARD2_PKGS) $(SHARD3_PKGS)" '\
				BEGIN { n = split(excluded, paths, " "); for (i = 1; i <= n; i++) skip[paths[i]] = 1 } \
				NF == 2 && !(substr($$1, length($$2) + 2) in skip) { printf "%s ", $$1 } \
			')" && \
			if [ -z "$$packages" ]; then echo "::error::Go test shard 6/6 package list is empty"; exit 1; fi && \
			GOFLAGS="$${GOFLAGS:+$${GOFLAGS} }$${TEST_GOFLAGS}" go test $$packages ;; \
		*) \
			echo "::error::invalid TEST_SHARD: $$shard (want 1/6..6/6)" >&2; exit 2 ;; \
	esac
