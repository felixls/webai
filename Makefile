APP_NAME := webai
GOBIN := $(shell pwd)/bin
GOLANGCI_VERSION := v2.16.0

.PHONY: help
help: ## Show this help message
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

.PHONY: install
install: ## Install development tools (golangci-lint, air)
	@command -v $(GOBIN)/golangci-lint >/dev/null 2>&1 || GOBIN=$(GOBIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	@command -v air >/dev/null 2>&1 || GOBIN=$(GOBIN) go install github.com/air-verse/air@latest
	# Configuring git hooks path
	git config core.hooksPath .githooks
	@echo "Done. Tools installed to $(GOBIN)"

.PHONY: build
build: ## Compile the binary
	go build -o $(GOBIN)/$(APP_NAME) .

.PHONY: run
run: build ## Build and run the server
	$(GOBIN)/$(APP_NAME)

.PHONY: watch
watch: ## Hot-reload dev server (air)
	$(GOBIN)/air

.PHONY: test
test: ## Run unit tests (TEST="-run X -v" to filter/verbose)
	go test ./... $(TEST)

.PHONY: lint
lint: ## Run golangci-lint
	$(GOBIN)/golangci-lint run ./...

.PHONY: fmt
fmt: ## Apply the golangci-lint formatters (gci, gofmt, gofumpt, goimports)
	$(GOBIN)/golangci-lint fmt ./...

.PHONY: tidy
tidy: ## Run go mod tidy
	go mod tidy

.PHONY: js
js: ## Syntax-check the browser JavaScript
	node --check web/app.js

