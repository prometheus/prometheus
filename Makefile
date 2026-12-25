# Copyright The Prometheus Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Needs to be defined before including Makefile.common to auto-generate targets
UI_PATH = web/ui
BUILD_UI ?= all
UI_NODE_MODULES_PATH = $(UI_PATH)/node_modules

PROMTOOL = ./promtool
TSDB_BENCHMARK_NUM_METRICS ?= 1000
TSDB_BENCHMARK_DATASET ?= ./tsdb/testdata/20kseries.json
TSDB_BENCHMARK_OUTPUT_DIR ?= ./benchout

GOLANGCI_LINT_OPTS ?= --timeout 4m
GOYACC_VERSION ?= v0.6.0
GOLEX_VERSION ?= v1.1.0

include Makefile.common

ifeq (arm, $(GOHOSTARCH))
	PROTOC_ARCH ?= aarch_64
else
	PROTOC_ARCH ?= x86_64
endif

PROTOC_VERSION ?= 3.15.8
PROTOC_URL     ?= https://github.com/protocolbuffers/protobuf/releases/download/v$(PROTOC_VERSION)/protoc-$(PROTOC_VERSION)-linux-$(PROTOC_ARCH).zip

DOCKER_IMAGE_NAME       ?= prometheus

# Only build UI if PREBUILT_ASSETS_STATIC_DIR is not set
ifdef PREBUILT_ASSETS_STATIC_DIR
  SKIP_UI_BUILD = true
endif

.PHONY: update-npm-deps
update-npm-deps: ## Update Prometheus web UI npm dependencies to minor versions.
	@echo ">> updating npm dependencies"
	./scripts/npm-deps.sh "minor"

.PHONY: upgrade-npm-deps
upgrade-npm-deps: ## Upgrade Prometheus web UI npm dependencies to latest versions.
	@echo ">> upgrading npm dependencies"
	./scripts/npm-deps.sh "latest"

.PHONY: bump-versions
bump-versions: ## Bump the Prometheus version in CHANGELOG.md and the web UI packages.
	./scripts/bump_changelog_version.sh
	$(MAKE) ui-bump-version
	git add CHANGELOG.md

.PHONY: test-scripts
test-scripts: ## Run tests for the Prometheus release scripts.
	@echo ">> testing release scripts"
	./scripts/bump_changelog_version_test.sh

.PHONY: ui-bump-version
ui-bump-version: ## Bump Prometheus web UI version and update package files.
	version=$$(./scripts/get_module_version.sh) && ./scripts/ui_release.sh --bump-version "$${version}"
	cd web/ui && pnpm install
	cd web/ui/react-app && pnpm install
	git add "./web/ui/pnpm-lock.yaml" "./web/ui/react-app/pnpm-lock.yaml" "./**/package.json"

.PHONY: ui-install
ui-install: ## Install pnpm dependencies for Prometheus web UI.
	cd $(UI_PATH) && pnpm install
	# The old React app has been separated from the npm workspaces setup to avoid
	# issues with conflicting dependencies. This is a temporary solution until the
	# new Mantine-based UI is fully integrated and the old app can be removed.
	cd $(UI_PATH)/react-app && pnpm install

.PHONY: ui-build
ui-build: ## Build Prometheus web UI assets.
ifeq ($(BUILD_UI),mantine)
	cd $(UI_PATH) && CI="" pnpm run build:mantine-ui
else
	cd $(UI_PATH) && CI="" pnpm run build
endif

.PHONY: ui-build-module
ui-build-module: ## Build Prometheus web UI as a module.
	cd $(UI_PATH) && pnpm run build:module

.PHONY: ui-test
ui-test: ui-build-module ## Run Prometheus web UI tests.
	cd $(UI_PATH) && CI=true pnpm run test
	# The old React app has been separated from the npm workspaces setup to avoid
	# issues with conflicting dependencies. This is a temporary solution until the
	# new Mantine-based UI is fully integrated and the old app can be removed.
	cd $(UI_PATH)/react-app && CI=true pnpm run test

.PHONY: ui-lint
ui-lint: ## Lint Prometheus web UI code.
	cd $(UI_PATH) && pnpm run lint
	# The old React app has been separated from the npm workspaces setup to avoid
	# issues with conflicting dependencies. This is a temporary solution until the
	# new Mantine-based UI is fully integrated and the old app can be removed.
	cd $(UI_PATH)/react-app && pnpm run lint

.PHONY: generate-promql-functions
generate-promql-functions: ui-install ## Generate PromQL function signatures and documentation for the web UI.
	@echo ">> generating PromQL function signatures"
	@cd $(UI_PATH)/mantine-ui/src/promql/tools && $(GO) run ./gen_functions_list > ../functionSignatures.ts
	@echo ">> generating PromQL function documentation"
	@cd $(UI_PATH)/mantine-ui/src/promql/tools && $(GO) run ./gen_functions_docs $(CURDIR)/docs/querying/functions.md > ../functionDocs.tsx
	@echo ">> formatting generated files"
	@cd $(UI_PATH)/mantine-ui && pnpm exec prettier --write --print-width 120 src/promql/functionSignatures.ts src/promql/functionDocs.tsx

.PHONY: check-generated-promql-functions
check-generated-promql-functions: generate-promql-functions ## Check generated PromQL function files for the web UI are up to date.
	@echo ">> checking generated PromQL functions"
	@git diff --exit-code -- $(UI_PATH)/mantine-ui/src/promql/functionSignatures.ts $(UI_PATH)/mantine-ui/src/promql/functionDocs.tsx || (echo "Generated PromQL function files are out of date. Please run 'make generate-promql-functions' and commit the changes." && false)

.PHONY: assets
ifndef SKIP_UI_BUILD
assets: ## Build Prometheus web UI assets (Skipped if using pre-built assets).
assets: check-node-version ui-install ui-build
else
assets:
	@echo '>> skipping assets build, pre-built assets provided'
endif

.PHONY: assets-compress
assets-compress: ## Compress Prometheus web UI assets for distribution.
assets-compress: assets
	@echo '>> compressing assets'
	scripts/compress_assets.sh

.PHONY: assets-tarball
assets-tarball: ## Package Prometheus web UI assets into a tarball for distribution.
assets-tarball: assets
	@echo '>> packaging assets'
	scripts/package_assets.sh

.PHONY: protoc
protoc: ## Install the protoc Protocol Buffers compiler.
	@echo ">> Installing protoc"
	$(eval PROTOC_TMP := $(shell mktemp))
	curl -s -o $(PROTOC_TMP) -L $(PROTOC_URL) 
	unzip -u $(PROTOC_TMP) bin/protoc -d $(FIRST_GOPATH)
	chmod +x $(FIRST_GOPATH)/bin/protoc
	rm -v $(PROTOC_TMP)

.PHONY: parser
parser: ## Generate Prometheus PromQL parser Go code using goyacc.
	@echo ">> running goyacc to generate the .go file."
ifeq (, $(shell command -v goyacc 2> /dev/null))
	@echo "goyacc not installed so skipping"
	@echo "To install: \"go install golang.org/x/tools/cmd/goyacc@$(GOYACC_VERSION)\" or run \"make install-goyacc\""
else
	$(MAKE) promql/parser/generated_parser.y.go
endif

promql/parser/generated_parser.y.go: promql/parser/generated_parser.y
	@echo ">> running goyacc to generate the .go file."
	@$(FIRST_GOPATH)/bin/goyacc -l -o promql/parser/generated_parser.y.go promql/parser/generated_parser.y

.PHONY: clean-parser
clean-parser: ## Remove generated Prometheus PromQL parser files.
	@echo ">> cleaning generated parser"
ifeq (, $(shell command -v goyacc 2> /dev/null))
	@echo "goyacc not installed so skipping"
	@echo "To install: \"go install golang.org/x/tools/cmd/goyacc@$(GOYACC_VERSION)\" or run \"make install-goyacc\""
else
	@rm -f promql/parser/generated_parser.y.go
endif

.PHONY: check-generated-parser
check-generated-parser: clean-parser promql/parser/generated_parser.y.go ## Check Prometheus PromQL parser is up to date.
	@echo ">> checking generated parser"
	@git diff --exit-code -- promql/parser/generated_parser.y.go || (echo "Generated parser is out of date. Please run 'make parser' and commit the changes." && false)

.PHONY: install-goyacc
install-goyacc: ## Install goyacc tool for Prometheus PromQL parser generation.
	@echo ">> installing goyacc $(GOYACC_VERSION)"
	@go install golang.org/x/tools/cmd/goyacc@$(GOYACC_VERSION)

.PHONY: generate-textparse-lexers
generate-textparse-lexers:
	@echo ">> generating textparse lexers"
	@PATH="$(FIRST_GOPATH)/bin:$$PATH" $(GO) generate ./model/textparse

.PHONY: check-generated-textparse-lexers
check-generated-textparse-lexers: generate-textparse-lexers
	@echo ">> checking generated textparse lexers"
	@git diff --exit-code -- model/textparse/promlex.l.go model/textparse/openmetricslex.l.go || (echo "Generated textparse lexer files are out of date. Please run 'make generate-textparse-lexers' and commit the changes." && false)

.PHONY: install-golex
install-golex:
	@echo ">> installing golex $(GOLEX_VERSION)"
	@$(GO) install modernc.org/golex@$(GOLEX_VERSION)

.PHONY: test
# If we only want to test go code we have to change the test target
# which is called by all.
ifeq ($(GO_ONLY),1)
test: common-test check-go-mod-version ## Run all Prometheus tests including Go, UI, and parser checks (To test Go only set GO_ONLY=1).
else
test: check-generated-parser common-test check-node-version ui-test ui-lint \
    check-go-mod-version test-scripts
endif

.PHONY: tarball
tarball: common-tarball ## Create Prometheus release tarball.

.PHONY: docker
docker: common-docker ## Build Prometheus Docker image.

.PHONY: build
build: assets assets-compress common-build ## Build Prometheus binaries with UI assets.

.PHONY: bench_tsdb
bench_tsdb: ## Run Prometheus TSDB benchmarks and generate profiling reports.
bench_tsdb: $(PROMU)
	@echo ">> building promtool"
	@GO111MODULE=$(GO111MODULE) $(PROMU) build --prefix $(PREFIX) promtool
	@echo ">> running benchmark, writing result to $(TSDB_BENCHMARK_OUTPUT_DIR)"
	@$(PROMTOOL) tsdb bench write --metrics=$(TSDB_BENCHMARK_NUM_METRICS) --out=$(TSDB_BENCHMARK_OUTPUT_DIR) $(TSDB_BENCHMARK_DATASET)
	@$(GO) tool pprof -svg $(PROMTOOL) $(TSDB_BENCHMARK_OUTPUT_DIR)/cpu.prof > $(TSDB_BENCHMARK_OUTPUT_DIR)/cpuprof.svg
	@$(GO) tool pprof --inuse_space -svg $(PROMTOOL) $(TSDB_BENCHMARK_OUTPUT_DIR)/mem.prof > $(TSDB_BENCHMARK_OUTPUT_DIR)/memprof.inuse.svg
	@$(GO) tool pprof --alloc_space -svg $(PROMTOOL) $(TSDB_BENCHMARK_OUTPUT_DIR)/mem.prof > $(TSDB_BENCHMARK_OUTPUT_DIR)/memprof.alloc.svg
	@$(GO) tool pprof -svg $(PROMTOOL) $(TSDB_BENCHMARK_OUTPUT_DIR)/block.prof > $(TSDB_BENCHMARK_OUTPUT_DIR)/blockprof.svg
	@$(GO) tool pprof -svg $(PROMTOOL) $(TSDB_BENCHMARK_OUTPUT_DIR)/mutex.prof > $(TSDB_BENCHMARK_OUTPUT_DIR)/mutexprof.svg

.PHONY: cli-documentation
cli-documentation: ## Generate Prometheus and promtool command-line documentation.
	$(GO) run ./cmd/prometheus/ --write-documentation > docs/command-line/prometheus.md
	$(GO) run ./cmd/promtool/ write-documentation > docs/command-line/promtool.md

.PHONY: check-go-mod-version
check-go-mod-version: ## Check Prometheus go.mod version consistency.
	@echo ">> checking go.mod version matching"
	@./scripts/check-go-mod-version.sh

.PHONY: update-features-testdata
update-features-testdata: ## Update test data for the Prometheus features API test.
	@echo ">> updating features testdata"
	@$(GO) test ./cmd/prometheus -run TestFeaturesAPI -update-features

GO_SUBMODULE_DIRS := documentation/examples/remote_storage internal/tools web/ui/mantine-ui/src/promql/tools compliance

.PHONY: update-all-go-deps
update-all-go-deps: update-go-deps ## Update all Prometheus Go dependencies including submodules.
	$(foreach dir,$(GO_SUBMODULE_DIRS),$(MAKE) update-go-deps-in-dir DIR=$(dir);)
	@echo ">> syncing Go workspace"
	@$(GO) work sync

.PHONY: update-go-deps-in-dir
update-go-deps-in-dir: ## Update Go dependencies in the Go module directory given by DIR.
	@echo ">> updating Go dependencies in ./$(DIR)/"
	# GOTOOLCHAIN prevents go get from pulling deps that require a newer Go version.
	@cd ./$(DIR) && for m in $$($(GO) list -mod=readonly -m -f '{{ if and (not .Indirect) (not .Main)}}{{.Path}}{{end}}' all); do \
		GOTOOLCHAIN=go$$($(GO) mod edit -json | jq -r .Go) $(GO) get $$m; \
	done
	@cd ./$(DIR) && $(GO) mod tidy

.PHONY: check-node-version
check-node-version: ## Check Node.js version.
	@./scripts/check-node-version.sh

.PHONY: bump-go-version
bump-go-version: ## Bump Go minor version.
	@echo ">> bumping Go minor version"
	@./scripts/bump_go_version.sh

.PHONY: generate-fuzzing-seed-corpus
generate-fuzzing-seed-corpus: ## Generate the seed corpus for Prometheus fuzz tests.
	@echo ">> Generating fuzzing seed corpus"
	@$(GO) generate -tags fuzzing ./util/fuzzing/corpus_gen
