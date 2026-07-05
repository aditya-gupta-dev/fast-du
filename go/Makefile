BIN := fastdu

.PHONY: all clean bench deps

all: $(BIN)

# CGO disabled: we make zero use of cgo, and disabling it removes the small
# but nonzero overhead of the cgo runtime bridge plus produces a static
# binary. -s -w strip debug info/symbol table (smaller binary, marginally
# faster process startup, irrelevant for a long scan but free to take).
$(BIN): fastdu.go go.mod go.sum
	CGO_ENABLED=0 go build -ldflags="-s -w" -o $(BIN) fastdu.go

# golang.org/x/sys is fetched via its GitHub mirror through a replace
# directive in go.mod, because this build environment's network egress
# allowlist includes github.com/codeload.github.com but not golang.org
# (which the module's canonical import path would otherwise need for
# go-import meta tag discovery). If you're building somewhere with normal
# network access, you can drop the replace directive from go.mod and this
# will work identically against the canonical proxy.
deps:
	GOPROXY=direct GOSUMDB=off go mod tidy

clean:
	rm -f $(BIN)

# Compares all three GC modes back-to-back on a warm page cache, which is
# the only way to get a meaningful comparison — see README for why the
# difference is small for this specific workload.
bench: $(BIN)
	@DIR=$${BENCH_DIR:-.}; \
	echo "warming page cache..."; \
	./$(BIN) -path $$DIR -threads $$(nproc) > /dev/null; \
	echo "--- default ---"; \
	GOGC=100 ./$(BIN) -path $$DIR -threads $$(nproc) -gcmode=default; \
	echo "--- GOGC=off ---"; \
	./$(BIN) -path $$DIR -threads $$(nproc) -gcmode=off; \
	echo "--- off + memory limit ---"; \
	./$(BIN) -path $$DIR -threads $$(nproc) -gcmode=limited -memlimit-mb=256; \
	echo "--- single-threaded baseline ---"; \
	./$(BIN) -path $$DIR -threads 1 -gcmode=off; \
	echo "--- du -sb for reference ---"; \
	du -sb $$DIR
