BIN := bin
GO ?= go

# 版本三元组编译期注入（-ldflags -X）：发版走 git tag + goreleaser；
# 本地构建取 git describe（无 tag 显示 dev），禁止裸 build 伪装成正式版本。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKGVER  := github.com/lifengGoogle/argus-cli/internal/contract
LDFLAGS := -s -w \
	-X $(PKGVER).CLIVersion=$(VERSION:v%=%) \
	-X $(PKGVER).BuildCommit=$(COMMIT) \
	-X $(PKGVER).BuildDate=$(DATE)

.PHONY: build test contract-check lint e2e bench fixtures release-snapshot release clean

build:
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/argus-cli ./cmd/argus-cli
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/argus-gateway ./cmd/argus-gateway
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/argus-executor ./cmd/argus-executor

test:
	$(GO) test -race ./...

# 契约一致性检查（§3.4 硬约束 1/2/3/4 + AC-02）
contract-check:
	$(GO) test -v ./internal/contract/...

lint:
	$(GO) vet ./...
	@# 依赖白名单（PHASE2-DESIGN §5.7）：二期唯一新增第三方依赖为 golang.org/x/crypto
	@deps=$$(sed -n '/^require (/,/^)/p' go.mod | grep -vE 'require \(|^\)|gopkg.in/yaml.v3|golang.org/x/crypto' | grep -v '^\s*$$'); \
	if [ -n "$$deps" ]; then echo "依赖白名单外的直接依赖:"; echo "$$deps"; exit 1; fi
	@# 依赖方向（§2.3）：contract 不得反向依赖 internal/*
	@! grep -R "argus/internal" internal/contract --include='*.go' --exclude='*_test.go'
	@# 退出码单点出口（§4.3）：internal/** 禁止调用 os.Exit(
	@! grep -R "os\.Exit(" internal --include='*.go' --exclude='*_test.go'
	@# 日志行匹配禁止 regexp（§4.3）：executor 适配器层禁止 import regexp
	@! grep -R '"regexp"' internal/executor --include='*.go'
	@# stdout 写入仅限 render 包（§4.3 E6）：internal/cli 除 render 外禁止 fmt.Print
	@! grep -R "fmt\.Print" internal/cli --include='*.go' --exclude='*_test.go'

fixtures:
	python3 -I scripts/gen_fixtures.py

e2e: build
	$(GO) test -v -count=1 ./internal/e2e/...

bench:
	$(GO) test -bench=. ./internal/executor/adapter/textlog/...

# 本地快照发布验证（不发布）：产物在 dist/，用于发版前核对构建矩阵与命名
release-snapshot:
	goreleaser release --snapshot --clean

# 正式发版：先 git tag vX.Y.Z && git push --tags，再 GITHUB_TOKEN=... make release
release:
	goreleaser release --clean

clean:
	rm -rf $(BIN) dist
