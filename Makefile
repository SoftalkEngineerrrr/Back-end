.PHONY: fmt vet test test-integration build seed infra-up infra-down clean

BACKEND_DIR := judge-backend

fmt:
	cd $(BACKEND_DIR) && gofmt -w .

vet:
	cd $(BACKEND_DIR) && go vet ./...

test:
	cd $(BACKEND_DIR) && go test -race -v ./...

test-integration:
	cd $(BACKEND_DIR) && go test -tags=integration -race -v ./tests/integration/...

build:
	cd $(BACKEND_DIR) && mkdir -p bin && \
		go build -o bin/api ./cmd/api && \
		go build -o bin/worker ./cmd/worker && \
		go build -o bin/server ./cmd/server && \
		go build -o bin/seed ./cmd/seed

seed:
	cd $(BACKEND_DIR) && go run ./cmd/seed

infra-up:
	docker compose -f deploy/docker-compose.yml up -d mysql rabbitmq

infra-down:
	docker compose -f deploy/docker-compose.yml down

clean:
	rm -rf $(BACKEND_DIR)/bin
