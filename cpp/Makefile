CXX      := g++
SRC      := fastdu.cpp
BIN      := fastdu
BIN_PGO  := fastdu-pgo

# Baseline maximum-optimization flags.
# -march=native: only valid if you build and run on the SAME machine
#   (or a machine with an identical/compatible microarchitecture).
#   For distributing a binary across a fleet, use a specific target
#   like -march=x86-64-v3 or -march=skylake-avx512 instead.
COMMON_FLAGS := -O3 -march=native -mtune=native -flto=auto -fno-plt \
                -funroll-loops -fomit-frame-pointer -DNDEBUG \
                -pthread -Wall -Wextra

.PHONY: all clean pgo bench

all: $(BIN)

$(BIN): $(SRC)
	$(CXX) $(COMMON_FLAGS) $(SRC) -o $(BIN)

# Profile-Guided Optimization build. Two-stage:
#   1. Instrumented build, run against a representative directory tree
#      (ideally the same kind of workload you'll run in production —
#      profile data is only as good as how representative the run is).
#   2. Re-optimized build consuming the collected profile.
pgo: $(SRC)
	$(CXX) $(COMMON_FLAGS) -fprofile-generate $(SRC) -o $(BIN)-instrumented
	@echo ">> Running instrumented binary against \$$PGO_TRAINING_DIR (default: /usr)"
	./$(BIN)-instrumented $${PGO_TRAINING_DIR:-/usr} $$(nproc) > /dev/null
	$(CXX) $(COMMON_FLAGS) -fprofile-use -fprofile-correction $(SRC) -o $(BIN_PGO)
	rm -f $(BIN)-instrumented *.gcda
	@echo ">> Built $(BIN_PGO) with profile-guided optimization"

clean:
	rm -f $(BIN) $(BIN_PGO) $(BIN)-instrumented *.gcda

# Quick benchmark against a target directory (default: current dir).
# Requires hyperfine (https://github.com/sharkdp/hyperfine) for statistically
# sound repeated-run measurement; falls back to `time` if unavailable.
bench: $(BIN)
	@DIR=$${BENCH_DIR:-.}; \
	if command -v hyperfine >/dev/null 2>&1; then \
		hyperfine --warmup 2 --min-runs 10 \
			"./$(BIN) $$DIR $$(nproc)" \
			"./$(BIN) $$DIR 1" \
			"du -sb $$DIR"; \
	else \
		echo "hyperfine not found, using plain time:"; \
		time ./$(BIN) $$DIR $$(nproc); \
	fi
