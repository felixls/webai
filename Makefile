APP_NAME := webai
GOBIN := $(shell pwd)/bin
GOLANGCI_VERSION := v2.16.0

.PHONY: help
help: ## Show this help message
	@grep -hE '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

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

.PHONY: icons
icons: ## Rasterise web/favicon.svg into the PNG icons the manifest needs
	rsvg-convert -w 32  -h 32  -o web/favicon-32x32.png   web/favicon.svg
	rsvg-convert -w 180 -h 180 -o web/apple-touch-icon.png web/favicon.svg
	rsvg-convert -w 192 -h 192 -o web/icon-192x192.png    web/favicon.svg
	rsvg-convert -w 512 -h 512 -o web/icon-512x512.png    web/favicon.svg

.PHONY: js
js: ## Syntax-check the browser JavaScript
	node --check web/app.js

.PHONY: pybox-build
pybox-build: ## Build the pybox sandbox image
	podman build -t pybox -f services/pybox/Containerfile .

.PHONY: pybox-run
pybox-run: ## Run the pybox container in the background (restart always)
	podman rm -f pybox 2>/dev/null || true
	podman run -d --name pybox --restart always -p 8091:8091 pybox

.PHONY: pybox-check
pybox-check: ## Smoke-test services/pybox/server.py on a spare port
	python3 scripts/pybox-check.py

.PHONY: bg
bg: build ## Run the server in the background (dev helper)
	@pkill -x webai 2>/dev/null || true
	@nohup ./bin/webai > /tmp/webai.log 2>&1 & sleep 1; echo started

.PHONY: fecheck
fecheck: ## Drive the deep-research flow in agent-browser (dev helper)
	agent-browser open http://localhost:8090
	sleep 1
	agent-browser click "#deep-research"
	agent-browser fill "#input" "linux gaming handhelds"
	agent-browser click "#send"
	sleep 3
	agent-browser eval "document.querySelector('#chat').innerText.slice(0, 600)"
	agent-browser screenshot /tmp/webai-deep.png
	agent-browser close

