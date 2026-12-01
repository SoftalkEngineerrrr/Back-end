.PHONY: fmt vet test test-integration build clean tidy

APP_DIR := judge-backend

fmt:
	cd $(APP_DIR) && gofmt -w .

vet:
	cd $(APP_DIR) && go vet ./...

test:
	cd $(APP_DIR) && go test -race -v ./...

test-integration:
	cd $(APP_DIR) && go test -tags=integration -race -v ./tests/integration/...

build:
	cd $(APP_DIR) && mkdir -p bin && \
		go build -o bin/api ./cmd/api && \
		go build -o bin/worker ./cmd/worker && \
		go build -o bin/server ./cmd/server

tidy:
	cd $(APP_DIR) && go mod tidy

clean:
	rm -rf $(APP_DIR)/bin
