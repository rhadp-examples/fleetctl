# The examples' own targets: their Rust workspace, and the state they keep
# under build/. The scenarios themselves are the scripts of bin/, as
# README.md walks through them.
#
#   make -C examples check   format, lint and test ticker, tocker and watchdog
#   make -C examples clean   delete build/ and target/ (not what was pushed,
#                            nor the devices of the root .vms/)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z0-9_-]+:.*##' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*##"}; {printf "  %-8s %s\n", $$1, $$2}'

.PHONY: check
check: ## cargo fmt --check, clippy -D warnings and the tests of the example workloads, and shellcheck of bin/ where it is installed
	cargo fmt --all --check
	cargo clippy --workspace --all-targets -- -D warnings
	cargo test --workspace
	@if command -v shellcheck >/dev/null; then shellcheck -x bin/lib.sh bin/connect bin/images bin/os-image bin/release bin/device bin/status; \
		else echo "shellcheck is not installed: bin/ is not checked" >&2; fi

.PHONY: clean
clean: ## Delete build/ (records, secrets, disks) and target/
	rm -rf build target
