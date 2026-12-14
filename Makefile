.PHONY: setup test-pg test-sqlite test-all build clean

UPSTREAM_VERSION := $(shell cat UPSTREAM_VERSION)
UPSTREAM_COMMIT := $(shell cat UPSTREAM_COMMIT)
# overlay-only dependencies added to the generated pocketbase/go.mod
# (versions follow the root go.mod so both modules resolve the same code)
OVERLAY_DEPS := github.com/getsentry/sentry-go github.com/jackc/pgx/v5

setup:
	@if [ -d pocketbase ]; then echo "pocketbase/ already exists. Run 'make clean' first to re-setup."; exit 1; fi
	git clone --depth 1 --branch $(UPSTREAM_VERSION) https://github.com/pocketbase/pocketbase.git pocketbase
	test "$$(git -C pocketbase rev-parse HEAD)" = "$(UPSTREAM_COMMIT)"
	rm -rf pocketbase/.git
	@echo "Removing files replaced by build-tag pairs..."
	rm -f pocketbase/core/db_table.go
	@echo "Applying _overlay files..."
	cp -r _overlay/* pocketbase/
	@echo "Applying patches..."
	@for p in $$(find patches -name '*.patch' -type f); do \
		target="pocketbase/$$(echo $$p | sed 's|^patches/||; s|\.patch$$||')"; \
		patch -p0 "$$target" < "$$p" || exit 1; \
	done
	@echo "Adding overlay dependencies to pocketbase/go.mod..."
	@for m in $(OVERLAY_DEPS); do \
		v=$$(awk -v m="$$m" '$$1==m {print $$2}' go.mod); \
		test -n "$$v" || { echo "missing $$m in go.mod"; exit 1; }; \
		(cd pocketbase && go mod edit -require="$$m@$$v") || exit 1; \
	done
	cd pocketbase && GOWORK=off go mod tidy
	@echo "Setup complete. PocketBase $(UPSTREAM_VERSION) with PostgreSQL _overlay."

# PG_TEST_URL must name a disposable server: the tests create and drop
# databases on it. There is deliberately no default address.
test-pg:
	@test -n "$$PG_TEST_URL" || { echo "PG_TEST_URL is not set: point it at a disposable PostgreSQL server"; exit 1; }
	GOWORK=off go test -tags postgres -count=1 -race ./pgpb/
	cd pocketbase && GOWORK=off go test -tags postgres -count=1 -race -run Postgres ./migrations/ ./core/ ./tools/dbutils/

# pocketbase/ is its own module, so its suite runs from inside it
test-sqlite:
	cd pocketbase && GOWORK=off go test -count=1 -race ./...

test-all: test-pg test-sqlite

build:
	go build -tags "postgres,no_default_driver" -o pg-pocketbase ./examples/basic/

clean:
	rm -rf pocketbase/

sync-upstream:
	@echo "Current pinned version: $(UPSTREAM_VERSION)"
	@echo ""
	@echo "To update:"
	@echo "  1. Edit UPSTREAM_VERSION with the new tag"
	@echo "  2. make clean && make setup"
	@echo "  3. Verify patches applied cleanly"
	@echo "  4. make test-all"
	@echo ""
	@echo "If a patch fails, the upstream file changed. Manually resolve:"
	@echo "  1. Clone fresh upstream at new version"
	@echo "  2. Compare against _overlay/ and patches/"
	@echo "  3. Update patch files"
	@echo "  4. Re-run make setup && make test-all"
