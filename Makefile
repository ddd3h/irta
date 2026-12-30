GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
DEV     := dev-data/local
RELEASE := irta-$(VERSION)-linux-amd64

.PHONY: build test race lint dev release loadtest clean

build: ## 本体を bin/irta に作る
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/irta ./cmd/irta

test: ## 自動テスト
	$(GO) test ./...
	node --test integrations/shared-webmail-app/irta-sso.test.mjs

race: ## 競合の検出を付けた自動テスト（gccが必要）
	$(GO) test -race ./...

lint:
	test -z "$$(gofmt -l cmd internal tools)"
	$(GO) vet ./...

dev: build ## 見本データ入りで http://localhost:18090 に起動する
	@mkdir -p $(DEV)
	@test -f $(DEV)/config.toml || printf '[site]\norganization = "Example Inc."\nbase_url = "http://localhost:18090"\n[server]\nlisten = "127.0.0.1:18090"\n[storage]\ndata_dir = "%s"\nmin_free_mb = 100\n' "$(CURDIR)/$(DEV)/data" > $(DEV)/config.toml
	@test -d $(DEV)/data || ./bin/irta seed -config $(DEV)/config.toml
	./bin/irta serve -config $(DEV)/config.toml

release: ## サーバーへ送る配布物を dist/ に作る
	rm -rf dist/$(RELEASE)
	mkdir -p dist/$(RELEASE)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(RELEASE)/irta ./cmd/irta
	cp -r deploy $(wildcard *.md) dist/$(RELEASE)/
	tar -C dist --owner=0 --group=0 -czf dist/$(RELEASE).tar.gz $(RELEASE)
	cd dist && sha256sum $(RELEASE).tar.gz > $(RELEASE).tar.gz.sha256
	@echo dist/$(RELEASE).tar.gz

loadtest: build ## 本番と同じ制限をかけた隔離環境で、メモリとCPUを測る
	GO="$(GO)" tools/loadtest/run.sh

clean:
	rm -rf bin dist
