GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
DEV     := dev-data/local
RELEASE := irta-$(VERSION)-linux-amd64

.PHONY: build test race lint dev check-env cloudflare-ips release loadtest clean

build: ## 本体を bin/irta に作る
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/irta ./cmd/irta

test: ## 自動テスト
	$(GO) test ./...
	node --test integrations/shared-webmail-app/irta-sso.test.mjs

race: ## 競合の検出を付けた自動テスト（gccが必要）
	$(GO) test -race ./...

lint:
	test -z "$$(gofmt -l cmd deploy internal tools)"
	$(GO) vet ./...

dev: build ## 見本データ入りで http://localhost:18090 に起動する
	@mkdir -p $(DEV)
	@test -f $(DEV)/.env || printf 'IRTA_ORGANIZATION=Example Inc.\nIRTA_BASE_URL=http://localhost:18090\nIRTA_LISTEN=127.0.0.1:18090\nIRTA_DATA_DIR=%s\nIRTA_MIN_FREE_MB=100\n' "$(CURDIR)/$(DEV)/data" > $(DEV)/.env
	@test -d $(DEV)/data || ./bin/irta seed -config $(DEV)/.env
	./bin/irta serve -config $(DEV)/.env

check-env: build ## 本番用に書いた .env を確かめ、有効になる内容を表示する
	./bin/irta check-config -config .env

cloudflare-ips: ## Cloudflareの接続元の一覧を取り直す。git diff で変化を確かめる
	curl -fsS https://www.cloudflare.com/ips-v4 https://www.cloudflare.com/ips-v6 -w '\n' | grep . > deploy/cloudflare-ips.txt.new
	mv deploy/cloudflare-ips.txt.new deploy/cloudflare-ips.txt

release: ## サーバーへ送る配布物を dist/ に作る
	rm -rf dist/$(RELEASE)
	mkdir -p dist/$(RELEASE)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(RELEASE)/irta ./cmd/irta
	cp -r deploy .env.example $(wildcard *.md) dist/$(RELEASE)/
	rm dist/$(RELEASE)/deploy/embed.go
	tar -C dist --owner=0 --group=0 -czf dist/$(RELEASE).tar.gz $(RELEASE)
	cd dist && sha256sum $(RELEASE).tar.gz > $(RELEASE).tar.gz.sha256
	@echo dist/$(RELEASE).tar.gz

loadtest: build ## 本番と同じ制限をかけた隔離環境で、メモリとCPUを測る
	GO="$(GO)" tools/loadtest/run.sh

clean:
	rm -rf bin dist
