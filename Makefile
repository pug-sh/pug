.PHONY: install-go-deps
install-go-deps:
	go install tool

.PHONY: install-js-deps
install-js-deps:
	npm install -g @bufbuild/protoc-gen-es

.PHONY: install-dart-deps
install-dart-deps:
	dart pub global activate protoc_plugin

.PHONY: install-swift-deps
install-swift-deps:
	brew install swift-protobuf || echo "Please install swift-protobuf manually"

.PHONY: install-java-deps
install-java-deps:
	@echo "Please download the appropriate protoc-gen-grpc-java binary for your platform from:"
	@echo "https://repo1.maven.org/maven2/io/grpc/protoc-gen-grpc-java/"
	@echo "And place it in your PATH"

.PHONY: install-all-deps
install-all-deps: install-go-deps
	@echo "========================================"
	@echo "Additional SDK generation dependencies:"
	@echo "========================================"
	@echo "For TypeScript SDK generation:"
	@echo "  npm install -g protoc-gen-es"
	@echo ""
	@echo "For Dart SDK generation:"
	@echo "  dart pub global activate protoc_plugin"
	@echo ""
	@echo "For Swift SDK generation:"
	@echo "  On macOS: brew install swift-protobuf"
	@echo "  On Linux: Follow installation instructions from https://github.com/apple/swift-protobuf"
	@echo ""
	@echo "For Java SDK generation:"
	@echo "  Download from https://repo1.maven.org/maven2/io/grpc/protoc-gen-grpc-java/"
	@echo "  Or include in your Maven/Gradle build as a plugin"
	@echo "========================================"
	
.PHONY: sqlc
sqlc:
	rm -rf internal/gen/repo
	go tool sqlc generate

.PHONY: templ
templ:
	go tool templ generate

# Refreshes internal/devicenames from Google Play's device list and AppleDB. Needs network access.
.PHONY: device-names
device-names:
	appledb=$$(mktemp -d) && trap 'rm -rf "$$appledb"' EXIT && \
	git clone --quiet --depth 1 --filter=blob:none --sparse https://github.com/littlebyteorg/appledb.git "$$appledb" && \
	git -C "$$appledb" sparse-checkout set deviceFiles && \
	go run ./internal/devicenames/generate -appledb "$$appledb" -appledb-commit "$$(git -C "$$appledb" rev-parse HEAD)" \
		-out internal/devicenames

.PHONY: lint-proto
lint-proto:
	go tool buf lint

.PHONY: lint
lint: lint-conventions
	go tool golangci-lint run --allow-parallel-runners --timeout 5m \
		--max-same-issues=0 --max-issues-per-linter=0 ./...

.PHONY: lint-conventions
lint-conventions:
	go test ./internal/lint/ -count=1

.PHONY: vuln
vuln:
	go tool govulncheck ./...

# cmd/protocol counts each SDK-facing package's minor from protocol.json at
# this base: the merge base with origin/main, or PROTOCOL_BASE when set (CI
# sets HEAD^1 on a push to main). See docs/architecture/protocol.md.
protocol_base = $(if $(PROTOCOL_BASE),$(PROTOCOL_BASE),$(shell git merge-base HEAD origin/main 2>/dev/null))

.PHONY: protocol
protocol:
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
	go tool buf build --exclude-source-info --as-file-descriptor-set -o "$$tmp/image.binpb" && \
	go run ./cmd/protocol -image "$$tmp/image.binpb" -base "$(protocol_base)"

.PHONY: rpc
# protocol rewrites table.proto, so the lint and the generator run after it, in
# the recipe rather than as prerequisites, which make -j would run alongside it.
rpc: protocol
	@$(MAKE) --no-print-directory lint-proto
	go tool buf generate

.PHONY: gen-ts
gen-ts: lint-proto
	go tool buf generate

.PHONY: build
build:
	go build -o bin/pug ./cmd/pug

.PHONY: build-all
build-all: build
	go build -o bin/pug-migrate-clickhouse ./cmd/migrate/clickhouse
	go build -o bin/pug-migrate-nats ./cmd/migrate/nats
	go build -o bin/pug-migrate-postgres ./cmd/migrate/postgres
	go build -o bin/pug-server ./cmd/server
	go build -o bin/pug-scheduler ./cmd/scheduler
	go build -o bin/pug-worker-demo ./cmd/workers/demo
	go build -o bin/pug-worker-email ./cmd/workers/email
	go build -o bin/pug-worker-events ./cmd/workers/events
	go build -o bin/pug-worker-profile-identify ./cmd/workers/profile/identify
	go build -o bin/pug-worker-profile-alias ./cmd/workers/profile/alias
	go build -o bin/pug-worker-profile-upsert ./cmd/workers/profile/upsert
	go build -o bin/pug-cron-usage ./cmd/cron/usage
	go build -o bin/pug-cron-purge ./cmd/cron/purge
	go build -o bin/pug-cron-erasure ./cmd/cron/erasure
	go build -o bin/pug-cron-bursts ./cmd/cron/bursts
	go build -o bin/pug-cron-notes ./cmd/cron/notes
	go build -o bin/pug-cron-alerts ./cmd/cron/alerts
	go build -o bin/pug-cron-weekly ./cmd/cron/weekly
	go build -o bin/pug-cron-releases ./cmd/cron/releases
	go build -o bin/pug-cron-ideas ./cmd/cron/ideas
	go build -o bin/pug-cron-retention ./cmd/cron/retention
	go build -o bin/pug-cron-billing-reconcile ./cmd/cron/billing-reconcile
	go build -o bin/pug-cron-billing-meter ./cmd/cron/billing-meter
	go build -o bin/pug-cron-expired-tokens ./cmd/cron/expired-tokens
	go build -o bin/pug-cron-affiliates ./cmd/cron/affiliates
	go build -o bin/pug-cron-tiles ./cmd/cron/tiles
	go build -o bin/pug-cron-recordings ./cmd/cron/recordings
	go build -o bin/pug-cron-self-analytics ./cmd/cron/self-analytics
	go build -o bin/pug-cron-repair-rollups ./cmd/cron/repair-rollups
	go build -o bin/pug-cron-endpoints ./cmd/cron/endpoints

.PHONY: fmt
fmt:
	rg --files -g '*.go' -g '!internal/gen/**' | xargs -r goimports -w

# internal/lint is gated by `make lint` (its own CI job); running it here as well
# only adds the suite's most CPU-hungry package to the run.
TEST_PKGS = $(shell go list ./... | grep -v '/internal/lint$$')

# By itself Go stops a package after 10 minutes, which internal/core/insights can need on a slow machine.
.PHONY: test
test:
	go test $(TEST_PKGS) -race -count=1 -shuffle=on -timeout 20m

.PHONY: cover
cover:
	go test $(TEST_PKGS) -race -count=1 -shuffle=on -timeout 20m -covermode=atomic -coverpkg=./... -coverprofile=coverage.out

.PHONY: psql
psql:
	docker compose -f infra/dev/docker-compose.yaml exec postgres psql -U postgres -d pug

.PHONY: chql
chql:
	docker compose -f infra/dev/docker-compose.yaml exec clickhouse clickhouse-client -d pug

.PHONY: infra infra-up infra-up-fg infra-down
infra: infra-up

infra-up:
	docker compose -f infra/dev/docker-compose.yaml up -d
	@echo "Infra is up. Logs default to stdout. For OTLP/HyperDX: make clickstack, then set OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317 in .env."

infra-up-fg:
	docker compose -f infra/dev/docker-compose.yaml up

infra-down:
	docker compose -f infra/dev/docker-compose.yaml down

.PHONY: clickstack clickstack-down
clickstack:
	docker compose -f infra/dev/docker-compose.yaml -f infra/dev/docker-compose.clickstack.yaml up -d

clickstack-down:
	docker compose -f infra/dev/docker-compose.yaml -f infra/dev/docker-compose.clickstack.yaml down
