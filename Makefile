.PHONY: up down lint test check-oracles mutation spec check-adapters

MUTATION_PKG := ./internal/checker
# percent: plan phase 3, both for efficacy (killed of those tested) and for coverage
MUTATION_KILL_SCORE := 90
# every mutant meets the same generated cases
MUTATION_SEED := 1
GREMLINS := go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.10.2
# plan section 4
QUINT_VERSION := 0.35.1
QUINT := npx --yes @informalsystems/quint@$(QUINT_VERSION)
SPEC_INVARIANTS := everyEffectHasARequest droppedHasNoEffect committedHasEffect pendingIsNeverQuiesced \
	noCommitAfterQuiesced countNeverDecreases doubleNeverDeduplicates \
	killPreNeverCommits lateCommitOnlyAfterRelease postFaultsCommitBeforeTheBarrier

up:
	docker compose up -d --wait

# the stores are throwaway, so their anonymous volumes go with them
down:
	docker compose down --volumes --remove-orphans

lint:
	@out="$$(gofmt -l .)" || exit 1; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	golangci-lint run

# -count=1: a cached pass would not draw new generated cases
test:
	go test -race -count=1 ./...

# phase 5: builds the adapter images and runs every column, minutes. Not in CI.
check-adapters:
	./scripts/check-adapters.sh

check-oracles:
	go test -count=1 ./internal/checker/... -rapid.checks=10000

# needs make up, the SQL oracle runs against postgres-ledger
mutation:
	RAPID_SEED=$(MUTATION_SEED) RAPID_NOFAILFILE=true $(GREMLINS) unleash \
		--threshold-efficacy $(MUTATION_KILL_SCORE) --threshold-mutant-coverage $(MUTATION_KILL_SCORE) $(MUTATION_PKG)

# random simulation, not a proof. Needs node, no JVM.
spec:
	$(QUINT) typecheck spec/ledger.qnt
	$(QUINT) run spec/ledger.qnt --max-samples=1000000 --max-steps=30 --invariants $(SPEC_INVARIANTS)
