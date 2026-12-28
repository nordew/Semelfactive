.PHONY: up down lint test

up:
	docker compose up -d --wait

# the stores are throwaway, so their anonymous volumes go with them
down:
	docker compose down --volumes --remove-orphans

lint:
	@out="$$(gofmt -l .)" || exit 1; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	golangci-lint run

test:
	go test -race ./...
