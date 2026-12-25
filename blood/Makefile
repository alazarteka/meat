.PHONY: build check test

build:
	mkdir -p bin
	blood build -o bin/meat

check:
	blood check
	blood lint

test: check build
	blood test --release
	python3 tests/regression.py
	python3 tests/integration.py
	python3 tests/cache.py
	python3 tests/agent.py
	python3 tests/cli.py
	python3 tests/live.py
