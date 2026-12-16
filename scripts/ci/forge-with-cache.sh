#!/usr/bin/env bash
# Front for the real forge binary. `forge build` reuses a stamped compiler
# cache when CURIO_FWSS_FORGE_CACHE and CURIO_FWSS_FORGE_STAMP are set.
# Foundry invalidates entries whose source hashes differ, so a stale stamp
# still recompiles changed files. Other forge commands run unchanged.
set -euo pipefail

real="${CURIO_FORGE_BIN:-}"
if [[ -z "${real}" || ! -x "${real}" ]]; then
	echo "CURIO_FORGE_BIN must be the real forge binary" >&2
	exit 1
fi

cache="${CURIO_FWSS_FORGE_CACHE:-}"
stamp="${CURIO_FWSS_FORGE_STAMP:-}"
# Only the top-level FWSS `forge build`. `make erc8167` runs
# `forge build src/interfaces/Implementation.sol` inside lib/erc8167, and
# seeding that package would delete the assembler JSON vm.getCode reads.
if [[ "${1:-}" != "build" || $# -ne 1 || -z "${cache}" || -z "${stamp}" || ! -f foundry.toml || ! -f script/lib/FWSSDeployer.sol ]]; then
	exec "${real}" "$@"
fi

# Keep the solc download beside the cached artifacts. Foundry's svm crate
# reads XDG_DATA_HOME, defaulting to ~/.local/share.
export XDG_DATA_HOME="${cache}/xdg"
mkdir -p "${XDG_DATA_HOME}"

hit=0
if [[ -f "${cache}/STAMP" && "$(cat "${cache}/STAMP")" == "${stamp}" && -d "${cache}/out" && -d "${cache}/cache" ]]; then
	echo "CURIO forge cache hit ${stamp}" >&2
	rm -rf out cache
	cp -a "${cache}/out" out
	cp -a "${cache}/cache" cache
	hit=1
else
	echo "CURIO forge cache miss ${stamp}" >&2
fi

"${real}" "$@"

# A hit still runs forge, which recompiles anything the stamp failed to cover.
# Save only when this build had to compile, so a pure hit does not recopy.
if [[ "${hit}" -eq 0 ]]; then
	mkdir -p "${cache}"
	rm -rf "${cache}/out" "${cache}/cache"
	cp -a out "${cache}/out"
	cp -a cache "${cache}/cache"
	printf '%s\n' "${stamp}" > "${cache}/STAMP"
	echo "CURIO forge cache saved ${stamp}" >&2
fi
