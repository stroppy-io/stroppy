LOCAL_BIN:=$(CURDIR)/bin
PATH:=$(LOCAL_BIN):$(PATH)
GOPROXY:=proxy.golang.org,direct
BUILD_TARGET_DIR=$(CURDIR)/build

VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo "unknown")

default: help

.PHONY: help
help: # Show help in Makefile
	@grep -E '^[a-zA-Z0-9 _-]+:.*#'  Makefile | sort | while read -r l; do printf "\033[1;32m$$(echo $$l | cut -f 1 -d':')\033[00m:$$(echo $$l | cut -f 2- -d'#')\n"; done

# List of required binaries for a local build/check.
REQUIRED_BINS = git go curl unzip docker
.PHONY: .check-bins
.check-bins: # Check for required binaries if build locally
	@echo "Checking for required binaries..."
	@missing=0; \
	for bin in $(REQUIRED_BINS); do \
		if command -v "$$bin" >/dev/null 2>&1; then \
			echo "✓ $$bin is installed in PATH"; \
		else \
			echo "✗ $$bin is NOT found"; \
			missing=1; \
		fi; \
	done; \
	if [ $$missing -eq 1 ]; then \
		echo "Error: Some required binaries are missing"; \
		exit 1; \
	else \
		echo "All required binaries are available"; \
	fi

.PHONY: install-linter
install-linter: # Install golangci-lint
	$(info Installing golangci-lint...)
	mkdir -p $(LOCAL_BIN)
	GOBIN=$(LOCAL_BIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

.PHONY: install-bin-deps
install-bin-deps: install-linter # Install binary dependencies in ./bin
	$(info Installing binary dependencies...)

.PHONY: app-deps
app-deps: # Install application dependencies
	GOPROXY=$(GOPROXY) go mod tidy

# Application configuration is plain Go under pkg/config. Regenerate the
# committed JSON Schema with `go generate ./pkg/config`; protobuf is retained
# only through external SDK dependencies.

.PHONY: linter linter_fix tests

linter: # Start linter (read-only check)
	$(LOCAL_BIN)/golangci-lint cache clean
	$(LOCAL_BIN)/golangci-lint --config $(CURDIR)/.golangci.yml run

linter_fix: # Start linter with possible fixes (NEVER run casually — rewrites the whole repo)
	$(LOCAL_BIN)/golangci-lint cache clean
	$(LOCAL_BIN)/golangci-lint --config $(CURDIR)/.golangci.yml run --fix

tests: # Run tests with coverage; pass TEST_FLAGS=-short for the CI-sized suite
	go test -race $(TEST_FLAGS) ./... -coverprofile=coverage.out
	cd test/s3proxy && go test -race $(TEST_FLAGS) ./...

.PHONY: modulecompat
modulecompat: # Run full external-module and author-tooling release checks
	go test -v -count=1 -timeout=20m ./test/modulecompat

# Macavity is the fault injector banking/inject depends on. It is built here from the
# stroppy-io fork at the commit this repository audited (865b9b42b24c, identical to
# upstream), never fetched prebuilt: the extension is a .so that has to match the
# server's ABI, so it is compiled against the headers of the server it will load into.
# Every use of MACAVITY_DIR is quoted: the build directory can sit under a path with
# spaces, and an unquoted `rm -rf` on a split path is not a risk worth taking.
MACAVITY_REPO   ?= https://github.com/stroppy-io/Macavity
MACAVITY_COMMIT ?= 865b9b42b24c
MACAVITY_DIR    ?= $(BUILD_TARGET_DIR)/macavity

.PHONY: macavity macavity-install
macavity: # Build Macavity (the fault injector banking/inject needs) from the audited fork commit
	@rm -rf "$(MACAVITY_DIR)"
	@git clone --quiet "$(MACAVITY_REPO)" "$(MACAVITY_DIR)"
	@git -C "$(MACAVITY_DIR)" checkout --quiet $(MACAVITY_COMMIT)
	$(MAKE) -C "$(MACAVITY_DIR)" USE_PGXS=1 with_llvm=no
	@echo
	@echo "Built $(MACAVITY_DIR)/macavity.so. Install it into the server with:"
	@echo "  sudo make -C $(MACAVITY_DIR) USE_PGXS=1 with_llvm=no install"

macavity-install: macavity # Build Macavity and install it into the local server's extension directory
	sudo $(MAKE) -C "$(MACAVITY_DIR)" USE_PGXS=1 with_llvm=no install

.PHONY: integration integration-optional integration-sf1 integration-load-recovery

integration: # Run mandatory tagged PostgreSQL, MySQL, CSV, and OTEL integration tests
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags=integration -count=1 -timeout=15m ./test/integration

integration-load-recovery: # Verify durable recovery against PostgreSQL, MySQL, and CockroachDB
	go test -race -tags=integration -count=1 -timeout=10m -run '^Test(DurableLoadRecovery|RecoveryDatabaseURLPreservesTLSSettings)$$' ./pkg/bench

integration-engines: # Run the borrowed-protocol engines CI provides (CockroachDB, YugabyteDB, TiDB)
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags='integration integration_optional' -count=1 -timeout=30m -run 'TestTpchLoadOn(CockroachDB|Yugabyte|TiDB)|TestTpccCockroachRemoteOrder|TestRoutineBorrowedProtocolEngines|TestTPCDSGeneratedTiDBAllQueries|TestTPCDSAnswerValidation(TiDB|Yugabyte)' ./test/integration

integration-optional: # Run optional tagged integration tests (Picodata, YDB, CockroachDB, YugabyteDB, TiDB)
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags='integration integration_optional' -count=1 -timeout=30m -run 'TestBaselinePrimaryKey|TestTpchLoadOn(Picodata|YDB|CockroachDB|Yugabyte|TiDB)|TestTpchPicodata(MotionLimit|SQLOverride)|TestTpccPicodataAtomicOrderAllocation|TestTpccCockroachRemoteOrder|TestRoutineBorrowedProtocolEngines|TestTPCDSGeneratedTiDBAllQueries|TestTPCDSAnswerValidation(TiDB|Yugabyte|YDB)|TestTPCDSYDBQualificationRows|TestTPCDSYDBGeneratedStreams|TestYDBConservativeDefaults' ./test/integration
	go test -tags='integration integration_optional' -count=1 -timeout=40m -run '^TestTPCDSYDBBenchmark$$' ./test/integration

integration-sf1: # Run the explicit heavy TPC-H SF=1 answer validation
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags='integration integration_sf1' -count=1 -timeout=75m -run TestTpchAnswersSpotCheck ./test/integration

.PHONY: integration-tpcds-sf1
integration-tpcds-sf1: # Run the complete PostgreSQL TPC-DS qualification answer check
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags='integration integration_sf1' -count=1 -timeout=75m -run '^TestTPCDSQualificationSF1$$' ./test/integration

.PHONY: integration-tpcds-mariadb
integration-tpcds-mariadb: # Run MariaDB TPC-DS queries and compare rollups against MySQL
	@test -x $(STROPPY_OUT_FILE) || { echo "error: $(STROPPY_OUT_FILE) is missing; run 'make build' first"; exit 1; }
	go test -tags='integration integration_optional' -count=1 -timeout=30m -run '^TestTPCDSMariaDB' ./test/integration


##
## Reference-data JSON regeneration (build-time, run with upstream inputs)
##

.PHONY: gen-tpcds-json gen-tpch-json

gen-tpcds-json: # Regenerate workloads/tpcds/distributions.json from upstream .dst files
	@if [ -z "$(TPCDS_TOOLS_DIR)" ]; then \
		echo "error: TPCDS_TOOLS_DIR must point to the dsdgen tools directory holding .dst files (e.g. /path/to/DSGen/tools)"; \
		exit 2; \
	fi
	go run ./cmd/dstparse -in $(TPCDS_TOOLS_DIR) -out workloads/tpcds/distributions.json

.PHONY: gen-tpcds-qualification
gen-tpcds-qualification: # Regenerate baked PostgreSQL, MySQL, MariaDB, Trino, and Impala qualification queries
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen -qualify -dialect postgres -out workloads/tpcds
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen -qualify -dialect mysql -out workloads/tpcds
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen -qualify -dialect mariadb -out workloads/tpcds
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen -qualify -dialect trino -out workloads/tpcds
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen -qualify -dialect impala -out workloads/tpcds

gen-tpcds-streams: # Generate TPC-DS query streams (DIALECT, SCALE, SEED, STREAMS, OUT)
	go run ./workloads/tpcds/dsqgen/cmd/dsqgen \
		-dialect $(or $(DIALECT),postgres) -scale $(or $(SCALE),1) \
		-seed $(or $(SEED),19620718) -streams $(or $(STREAMS),1) \
		-out $(or $(OUT),./tpcds-streams)

.PHONY: tpcds-compare
tpcds-compare: # Compare read-only TPC-DS query reports (REPORTS="-report pg=... -report trino=...")
	go run ./test/verify/tpcds_perf $(REPORTS)

gen-tpch-json: # Regenerate workloads/tpch/distributions.json and answers_sf1.json from upstream files
	@if [ -z "$(TPCH_DISTS)" ]; then \
		echo "error: TPCH_DISTS must point to upstream dists.dss"; \
		exit 2; \
	fi
	@if [ -z "$(TPCH_ANSWERS_DIR)" ]; then \
		echo "error: TPCH_ANSWERS_DIR must point to the upstream answers/ directory (q*.out / *.ans)"; \
		exit 2; \
	fi
	go run ./cmd/tpch-dists -in $(TPCH_DISTS) -out workloads/tpch/distributions.json
	go run ./cmd/tpch-answers -in $(TPCH_ANSWERS_DIR) -out workloads/tpch/answers_sf1.json


# Stroppy build section

.PHONY: build build-debug build-all pgnoop-fetch

STROPPY_BIN_NAME=stroppy
STROPPY_OUT_FILE=$(CURDIR)/build/$(STROPPY_BIN_NAME)
STROPPY_LDFLAGS=-ldflags "-s -w -X 'github.com/stroppy-io/stroppy/v6/internal/version.Version=$(VERSION)'"

# Extra go build tags (release builds pass -tags=pgnoop_embed to carry the
# pg-noop baseline server inside the stroppy binary).
GO_BUILD_TAGS ?=

# Keep in sync with internal/pgnoop.Version.
PGNOOP_VERSION=v0.2.0
PGNOOP_EMBED_DIR=$(CURDIR)/internal/pgnoop/embedded
PGNOOP_CHECKSUMS=$(CURDIR)/internal/pgnoop/release.sha256

build-debug: # Build binary stroppy (with symbols)
	@mkdir -p $(CURDIR)/build
	echo $(VERSION)
	go build -trimpath -ldflags "-X 'github.com/stroppy-io/stroppy/v6/internal/version.Version=$(VERSION)'" -o $(STROPPY_OUT_FILE) ./cmd/stroppy

build: # Build binary stroppy
	@mkdir -p $(CURDIR)/build
	echo $(VERSION)
	CGO_ENABLED=0 go build -trimpath $(GO_BUILD_TAGS) $(STROPPY_LDFLAGS) -o $(STROPPY_OUT_FILE) ./cmd/stroppy

build-all: build

pgnoop-fetch: # Fetch the host-matching pg-noop server for -tags pgnoop_embed builds
	@mkdir -p $(PGNOOP_EMBED_DIR)
	@os=$$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$$(uname -m); \
	case "$$os/$$arch" in \
		linux/x86_64)  asset=pg-noop-x86_64-unknown-linux-musl.tar.xz ;; \
		linux/aarch64) asset=pg-noop-aarch64-unknown-linux-musl.tar.xz ;; \
		darwin/x86_64) asset=pg-noop-x86_64-apple-darwin.tar.xz ;; \
		darwin/arm64)  asset=pg-noop-aarch64-apple-darwin.tar.xz ;; \
		*) echo "error: no pg-noop release asset for $$os/$$arch"; exit 1 ;; \
	esac; \
	base="https://github.com/stroppy-io/pg-noop/releases/download/$(PGNOOP_VERSION)"; \
	expected=$$(grep -F "  $$asset" $(PGNOOP_CHECKSUMS) | cut -d ' ' -f1); \
	[ -n "$$expected" ] || { echo "error: no pinned checksum for $$asset"; exit 1; }; \
	tmp=$$(mktemp -d); \
	curl -sSfL -o "$$tmp/$$asset" "$$base/$$asset" || exit 1; \
	if command -v sha256sum >/dev/null 2>&1; then \
		printf '%s  %s\n' "$$expected" "$$tmp/$$asset" | sha256sum -c - || exit 1; \
	else \
		printf '%s  %s\n' "$$expected" "$$tmp/$$asset" | shasum -a 256 -c - || exit 1; \
	fi; \
	tar -xf "$$tmp/$$asset" -C "$$tmp" || exit 1; \
	bin=$$(find "$$tmp" -name pgnoop -type f | head -1); \
	install -m 0755 "$$bin" $(PGNOOP_EMBED_DIR)/pgnoop || exit 1; \
	rm -rf "$$tmp"; \
	echo "installed $(PGNOOP_EMBED_DIR)/pgnoop"

build-pgnoop: pgnoop-fetch # Build stroppy with the pg-noop baseline server embedded
	$(MAKE) build GO_BUILD_TAGS="-tags=pgnoop_embed"

.PHONY: revision
revision: # Create version tag with tag=<semver>
	@if [ -z "$(tag)" ]; then \
		echo "error: Specify version 'tag='"; \
		exit 1; \
	fi
	@if ! printf '%s\n' "$(tag)" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$$'; then \
		echo "error: tag must be SemVer without the leading 'v' (for example, 6.0.0 or 6.0.0-rc.1)"; \
		exit 1; \
	fi
	@tag_ref="refs/tags/v$(tag)"; \
	if git show-ref --verify --quiet "$$tag_ref"; then \
		echo "error: tag v$(tag) already exists locally"; \
		exit 1; \
	fi; \
	if git ls-remote --exit-code --tags origin "$$tag_ref" >/dev/null 2>&1; then \
		echo "error: tag v$(tag) already exists on origin"; \
		exit 1; \
	else \
		status=$$?; \
		if [ $$status -ne 2 ]; then \
			echo "error: unable to inspect tags on origin"; \
			exit $$status; \
		fi; \
	fi; \
	git tag -a "v$(tag)" -m "v$(tag)" && \
	git push origin "$$tag_ref:$$tag_ref"


##
## Smoke runs (Go-native workloads)
##

# Gate one smoke run: fail on a non-zero exit, an error log, or the final
# completed-with-errors marker. Nonfatal iteration/query errors intentionally
# exit 0, so the summary marker keeps smoke runs strict.
# $(1)=label, rest=command.
define smoke_run
	echo "== $(1) =="; \
	out=$$($(2) 2>&1); code=$$?; printf '%s\n' "$$out"; \
	if [ $$code -ne 0 ] || printf '%s' "$$out" | grep -Eq 'level=error|completed with errors'; then \
		echo "FAIL ($(1)): exit=$$code"; rc=1; \
	fi
endef

# Scenario-branch smoke on the noop driver (NO database). Every workload has
# two executor archetypes — constant-vus (DURATION set, throughput) and
# shared-iterations (power test). Setup still runs against noop, while the
# database-dependent workload step is excluded: noop cannot return rows required
# by transactions such as TPC-C new_order. This still exercises each executor,
# typed options, setup lifecycle, and iteration scheduling without manufacturing
# expected query failures. The VUS=2/ITER=1 case also guards the
# shared-iterations "iterations < VUs" floor. Third field names any additional
# data-validation step to exclude; "-" means no additional step.
.PHONY: run-scenario-smoke
run-scenario-smoke: # Tier 0: scenario-branch smoke on noop (no DB), all workloads x both branches
	@rc=0;                                                                          \
	for spec in "tpcb/tx 1 -" "tpcc/tx 1 validate_population" "tpcds 0.01 -" "tpch/tx 0.01 validate_answers"; do \
		set -- $$spec; wl=$$1; sf=$$2; skip=$$3; ns="--no-steps workload"; [ "$$skip" = "-" ] || ns="--no-steps workload,$$skip"; \
		$(call smoke_run,noop constant-vus: $$wl,./build/stroppy run $$wl -d noop --scale-factor $$sf --executor constant-vus --duration 2s --vus 2 $$ns); \
		$(call smoke_run,noop shared-iters: $$wl,./build/stroppy run $$wl -d noop --scale-factor $$sf --executor shared-iterations --vus 2 --iterations 1 $$ns); \
	done;                                                                           \
	exit $$rc

# Real-Postgres smoke of BOTH scenario branches for the light workloads at tiny
# scale (default pg preset = localhost:5432). Constant-vus uses one VU so this
# scenario-shape gate does not become a contention/retry test; shared-iterations
# keeps VUS=2/ITER=1 to guard the iterations-below-VUs floor.
# tpch's validate_answers golden set is SF=1 only, so it is skipped at smoke
# scale; validate_population stays on for tpcc since it passes at SF=1.
# tpcds is intentionally NOT here: its fixed-cardinality dimensions do not
# shrink with SF, so even SF=0.01 is a multi-million-row load+index — too heavy
# for a free CI runner's Postgres. Its scenario branches are covered DB-free by
# run-scenario-smoke (noop) instead.
.PHONY: run-workload-branches
run-workload-branches: # Tier 1: real-Postgres smoke of both branches (tpcb/tpcc/tpch)
	@rc=0;                                                                          \
	for spec in "tpcb/tx 1 -" "tpcc/tx 1 -" "tpch/tx 0.01 validate_answers"; do \
		set -- $$spec; wl=$$1; sf=$$2; skip=$$3; ns=""; [ "$$skip" = "-" ] || ns="--no-steps $$skip"; \
		$(call smoke_run,pg constant-vus: $$wl,./build/stroppy run $$wl --scale-factor $$sf --executor constant-vus --duration 2s --vus 1 $$ns); \
		$(call smoke_run,pg shared-iters: $$wl,./build/stroppy run $$wl --scale-factor $$sf --executor shared-iterations --vus 2 --iterations 1 $$ns); \
	done;                                                                           \
	exit $$rc

##
## Baseline PostgreSQL + MySQL integration harness
##

.PHONY: tmpfs-up tmpfs-down tmpfs-clean tmpfs-psql

tmpfs-up: # Start baseline tmpfs PostgreSQL and MySQL services
	docker compose -f test/compose.tmpfs.yml up -d --wait

tmpfs-down: # Stop baseline integration services and remove their volumes
	docker compose -f test/compose.tmpfs.yml down -v

tmpfs-clean: # Recycle baseline integration services; discard all data
	$(MAKE) tmpfs-down && $(MAKE) tmpfs-up

tmpfs-psql: # Open psql shell into the tmpfs Postgres container
	docker exec -it stroppy-pg-tmpfs psql -U postgres -d stroppy

##
## Optional multi-DB tmpfs integration harness
##

.PHONY: tmpfs-all-up tmpfs-all-down tmpfs-all-clean

tmpfs-all-up: # Start the optional harness: PostgreSQL, MySQL, Picodata, YDB, CockroachDB, YugabyteDB
	docker compose -f test/compose.tmpfs-all.yml up -d --wait pg-tmpfs-all mysql-tmpfs-all picodata-tmpfs-all ydb-tmpfs-all crdb-tmpfs-all yb-tmpfs-all
	docker compose -f test/compose.tmpfs-all.yml up picodata-init

tmpfs-all-down: # Stop + remove all 4 DBs and their volumes
	docker compose -f test/compose.tmpfs-all.yml down -v

tmpfs-all-clean: # Recycle the 4-DB harness; discards all data
	$(MAKE) tmpfs-all-down && $(MAKE) tmpfs-all-up
