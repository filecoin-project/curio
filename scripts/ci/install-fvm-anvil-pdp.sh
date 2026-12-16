#!/usr/bin/env bash
# Install the pinned fvm-anvil, Foundry, and FWSS sources used by TestFVMAnvilPDP.
# Prints TIMING lines for each stage. Writes FVM_ANVIL, FVM_ANVIL_SRC, and
# FILECOIN_SERVICES_CONTRACTS to GITHUB_ENV when that file is set, and always
# writes $ROOT/env.sh for a local shell.
#
# `prepare` checks out the pinned sources and prints cache keys. CI restores
# the cargo target and the forge artifact cache between `prepare` and a second
# run with no argument, which builds fvm-anvil and installs the forge wrapper.
set -euo pipefail

# fvm-anvil main at the time this job started running the chain scenario.
# Rust 1.99.1 comes from that checkout's rust-toolchain.toml.
FVM_ANVIL_REV="${FVM_ANVIL_REV:-b54b913422ca369e122f80c934b1bd6ba1ec5ef3}"
# Revisions recorded in Kubuxu/fvm-anvil tests/curio/README.md.
FILECOIN_SERVICES_REV="${FILECOIN_SERVICES_REV:-305a44723c1f0e612e294f51f5fccfc5a4812a62}"
EVM_REV="${EVM_REV:-98409233b4ed9fb79efa013fe17ad42b155adf03}"
FOUNDRY_VERSION="${FOUNDRY_VERSION:-1.9.0}"

ROOT="${FVM_ANVIL_ITEST_ROOT:-${RUNNER_TEMP:-${HOME}/.cache}/curio-fvm-anvil-itest}"
BIN="${ROOT}/bin"
SRC="${ROOT}/src"
# Keep this toolchain beside the checkouts. A distro rustc on PATH makes the
# default rustup installer refuse to run, and CI images do not have 1.99.1.
export CARGO_HOME="${ROOT}/cargo"
export RUSTUP_HOME="${ROOT}/rustup"
export PATH="${CARGO_HOME}/bin:${BIN}:${PATH}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODE="${1:-all}"
mkdir -p "${BIN}" "${SRC}"

phase_start() {
	PHASE_NAME="$1"
	PHASE_AT="$(date +%s)"
	echo "=== ${PHASE_NAME} ==="
}

phase_end() {
	local elapsed=$(( $(date +%s) - PHASE_AT ))
	echo "TIMING ${PHASE_NAME}: ${elapsed}s"
	echo "${PHASE_NAME} ${elapsed}" >> "${ROOT}/timings.txt"
}

checkout_rev() {
	local dir="$1" url="$2" rev="$3"
	if [[ -d "${dir}/.git" ]] && [[ "$(git -C "${dir}" rev-parse HEAD)" == "${rev}" ]]; then
		echo "reusing ${dir} at ${rev}"
		return 0
	fi
	rm -rf "${dir}"
	mkdir -p "${dir}"
	git -C "${dir}" init
	git -C "${dir}" remote add origin "${url}"
	if ! git -C "${dir}" fetch --depth 1 origin "${rev}"; then
		rm -rf "${dir}"
		git clone --filter=blob:none "${url}" "${dir}"
		git -C "${dir}" checkout --detach "${rev}"
		return 0
	fi
	git -C "${dir}" checkout --detach FETCH_HEAD
}

checkout_sources() {
	phase_start "fvm-anvil-source"
	checkout_rev "${SRC}/fvm-anvil" https://github.com/Kubuxu/fvm-anvil.git "${FVM_ANVIL_REV}"
	test -f "${SRC}/fvm-anvil/tests/curio/deploy_fwss.py"
	test -f "${SRC}/fvm-anvil/tests/curio/contracts/DeployFWSS.s.sol"
	phase_end

	phase_start "filecoin-services"
	checkout_rev "${SRC}/filecoin-services" https://github.com/FilOzone/filecoin-services.git "${FILECOIN_SERVICES_REV}"
	git -C "${SRC}/filecoin-services" submodule update --init --recursive
	test -f "${SRC}/filecoin-services/service_contracts/foundry.toml"
	if [[ ! -e "${SRC}/filecoin-services/service_contracts/lib/erc8167/.git" ]]; then
		echo "service_contracts/lib/erc8167 is not a git checkout" >&2
		exit 1
	fi
	phase_end
}

# Stamp for the FWSS forge artifacts. Foundry still recompiles any file whose
# content hash differs, so a restored cache cannot change bytecode. The stamp
# misses when the compiler, the pinned sources, or DeployFWSS.s.sol change.
compute_stamps() {
	local deploy_hash subs_hash rust_ver
	deploy_hash="$(sha256sum "${SRC}/fvm-anvil/tests/curio/contracts/DeployFWSS.s.sol" | awk '{print $1}')"
	subs_hash="$(git -C "${SRC}/filecoin-services" submodule status --recursive | awk '{print $1}' | sha256sum | awk '{print $1}')"
	rust_ver="$(awk -F'"' '/channel/ {print $2; exit}' "${SRC}/fvm-anvil/rust-toolchain.toml")"
	if [[ -z "${rust_ver}" ]]; then
		echo "rust-toolchain.toml has no channel" >&2
		exit 1
	fi
	FORGE_STAMP="curio-fwss-forge-v1-foundry-${FOUNDRY_VERSION}-fs-${FILECOIN_SERVICES_REV}-evm-${EVM_REV}-anvil-${FVM_ANVIL_REV}-deploy-${deploy_hash}-subs-${subs_hash}"
	CARGO_STAMP="curio-fvm-anvil-cargo-v1-${FVM_ANVIL_REV}-rust-${rust_ver}"
	echo "FORGE_CACHE_KEY ${FORGE_STAMP}"
	echo "CARGO_CACHE_KEY ${CARGO_STAMP}"
}

write_cache_env() {
	cat > "${ROOT}/env.sh" <<EOF
export FVM_ANVIL=${SRC}/fvm-anvil/target/release/fvm-anvil
export FVM_ANVIL_SRC=${SRC}/fvm-anvil
export FVM_ANVIL_ACTOR_BUNDLE=${ROOT}/builtin-actors-v18-mainnet.car
export FILECOIN_SERVICES_CONTRACTS=${SRC}/filecoin-services/service_contracts
export CURIO_FORGE_BIN=${BIN}/forge.bin
export CURIO_FWSS_FORGE_CACHE=${ROOT}/forge-cache
export CURIO_FWSS_FORGE_STAMP=${FORGE_STAMP}
export PATH=${BIN}:\$PATH
EOF

	if [[ -n "${GITHUB_ENV:-}" ]]; then
		{
			echo "FVM_ANVIL=${SRC}/fvm-anvil/target/release/fvm-anvil"
			echo "FVM_ANVIL_SRC=${SRC}/fvm-anvil"
			echo "FVM_ANVIL_ACTOR_BUNDLE=${ROOT}/builtin-actors-v18-mainnet.car"
			echo "FILECOIN_SERVICES_CONTRACTS=${SRC}/filecoin-services/service_contracts"
			echo "CURIO_FORGE_BIN=${BIN}/forge.bin"
			echo "CURIO_FWSS_FORGE_CACHE=${ROOT}/forge-cache"
			echo "CURIO_FWSS_FORGE_STAMP=${FORGE_STAMP}"
		} >> "${GITHUB_ENV}"
	fi
	if [[ -n "${GITHUB_PATH:-}" ]]; then
		echo "${BIN}" >> "${GITHUB_PATH}"
	fi
	if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
		{
			echo "forge-cache-key=${FORGE_STAMP}"
			echo "cargo-cache-key=${CARGO_STAMP}"
		} >> "${GITHUB_OUTPUT}"
	fi
}

: > "${ROOT}/timings.txt"
total_at="$(date +%s)"

if [[ "${MODE}" == "prepare" ]]; then
	checkout_sources
	compute_stamps
	write_cache_env
	echo "TIMING install-fvm-anvil-pdp prepare: $(( $(date +%s) - total_at ))s"
	exit 0
fi

if [[ "${MODE}" != "all" ]]; then
	echo "unknown mode ${MODE} (want prepare or all)" >&2
	exit 1
fi

phase_start "apt"
if ! command -v gcc >/dev/null || ! command -v autoconf >/dev/null || ! command -v libtool >/dev/null || ! command -v curl-config >/dev/null; then
	sudo DEBIAN_FRONTEND=noninteractive apt-get update -y
	sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
		build-essential autoconf automake libtool pkg-config \
		ca-certificates curl git python3 libcurl4-openssl-dev
fi
phase_end

phase_start "foundry"
# A previous install left the real binary at forge. Keep that inode only long
# enough to move it aside; the name forge is the cache wrapper after this.
if [[ -x "${BIN}/forge" && ! -x "${BIN}/forge.bin" ]]; then
	if "${BIN}/forge" --version 2>/dev/null | grep -q "${FOUNDRY_VERSION}"; then
		mv "${BIN}/forge" "${BIN}/forge.bin"
	else
		rm -f "${BIN}/forge"
	fi
fi
if [[ ! -x "${BIN}/forge.bin" ]] || ! "${BIN}/forge.bin" --version 2>/dev/null | grep -q "${FOUNDRY_VERSION}"; then
	tmp="$(mktemp)"
	curl -fsSL -o "${tmp}" \
		"https://github.com/foundry-rs/foundry/releases/download/v${FOUNDRY_VERSION}/foundry_v${FOUNDRY_VERSION}_linux_amd64.tar.gz"
	tar -xzf "${tmp}" -C "${BIN}"
	rm -f "${tmp}"
	mv "${BIN}/forge" "${BIN}/forge.bin"
	chmod +x "${BIN}/forge.bin" "${BIN}/cast" "${BIN}/anvil" "${BIN}/chisel"
fi
install -m 0755 "${SCRIPT_DIR}/forge-with-cache.sh" "${BIN}/forge"
export PATH="${BIN}:${PATH}"
export CURIO_FORGE_BIN="${BIN}/forge.bin"
"${BIN}/forge.bin" --version
cast --version
phase_end

phase_start "evm"
if [[ ! -x "${BIN}/evm" ]]; then
	checkout_rev "${SRC}/evm" https://github.com/wjmelements/evm.git "${EVM_REV}"
	git -C "${SRC}/evm" submodule update --init --recursive
	make -C "${SRC}/evm" bin/evm
	install "${SRC}/evm/bin/evm" "${BIN}/evm"
fi
test -x "${BIN}/evm"
phase_end

checkout_sources
compute_stamps

phase_start "rust"
if [[ ! -x "${CARGO_HOME}/bin/rustup" ]]; then
	curl --proto '=https' --tlsv1.2 -fsSL https://sh.rustup.rs | \
		RUSTUP_INIT_SKIP_PATH_CHECK=yes sh -s -- -y --no-modify-path --profile minimal --default-toolchain none
fi
rustup toolchain install 1.99.1 --profile minimal
rustup show
phase_end

phase_start "actor-bundle"
# Default NV28 startup downloads this CAR from GitHub. Fetch it here, with
# retries, and pass it as --actor-bundle so a 504 during the test is not a fail.
ACTOR_BUNDLE="${ROOT}/builtin-actors-v18-mainnet.car"
if [[ ! -s "${ACTOR_BUNDLE}" ]]; then
	curl -fL --retry 8 --retry-all-errors --retry-delay 2 -o "${ACTOR_BUNDLE}.partial" \
		https://github.com/filecoin-project/builtin-actors/releases/download/v18.0.0/builtin-actors-mainnet.car
	mv "${ACTOR_BUNDLE}.partial" "${ACTOR_BUNDLE}"
fi
phase_end

phase_start "fvm-anvil-build"
if [[ ! -x "${SRC}/fvm-anvil/target/release/fvm-anvil" ]] || ! cmp -s "${SRC}/fvm-anvil/.built-rev" <(printf '%s' "${FVM_ANVIL_REV}"); then
	# Release rustc is memory-heavy. Two jobs fits the 16GB CI runner.
	export CARGO_BUILD_JOBS="${CARGO_BUILD_JOBS:-2}"
	cargo build --manifest-path "${SRC}/fvm-anvil/Cargo.toml" --release -p fvm-anvil
	printf '%s' "${FVM_ANVIL_REV}" > "${SRC}/fvm-anvil/.built-rev"
fi
"${SRC}/fvm-anvil/target/release/fvm-anvil" --help >/dev/null
phase_end

write_cache_env

echo "TIMING install-fvm-anvil-pdp total: $(( $(date +%s) - total_at ))s"
echo "wrote ${ROOT}/env.sh"
