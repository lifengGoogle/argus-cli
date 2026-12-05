BIN := bin
GO ?= go

.PHONY: build test contract-check lint e2e bench fixtures clean

build:
	$(GO) build -o $(BIN)/argus-cli ./cmd/argus-cli
	$(GO) build -o $(BIN)/argus-gateway ./cmd/argus-gateway
	$(GO) build -o $(BIN)/argus-executor ./cmd/argus-executor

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

clean:
	rm -rf $(BIN)
