.PHONY: setup test-pg test-sqlite test-all build clean

UPSTREAM_VERSION := $(shell cat UPSTREAM_VERSION)

setup:
	@if [ -d pocketbase ]; then echo "pocketbase/ already exists. Run 'make clean' first to re-setup."; exit 1; fi
	./scripts/setup.sh pocketbase

# PG_TEST_URL must name a disposable server: the tests create and drop
# databases on it. There is deliberately no default address.
test-pg:
	@test -n "$$PG_TEST_URL" || { echo "PG_TEST_URL is not set: point it at a disposable PostgreSQL server"; exit 1; }
	GOWORK=off go test -tags postgres -count=1 -race ./pgpb/ ./pgbackup/ ./cmd/pgpb-backup/
	@deps=$$(GOWORK=off go list -tags "postgres,no_default_driver" -deps ./examples/basic/) || exit 1; \
	if printf '%s\n' "$$deps" | grep -Eq '^modernc\.org/sqlite(/|$$)'; then echo "SQLite linked into server"; exit 1; fi
	cd pocketbase && GOWORK=off go test -tags postgres -count=1 -race -run Postgres ./migrations/ ./core/ ./tools/dbutils/
	cd pocketbase && GOWORK=off go test -count=1 -race ./tools/logger/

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
