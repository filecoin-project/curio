#!/usr/bin/env bash
# Install the pinned fvm-anvil used by TestFVMAnvilPDP. A snapshot cache hit
# skips Foundry and the filecoin-services checkout. A miss installs both so
# the test can deploy FWSS and export a checkpoint.
#
# `prepare` checks out fvm-anvil, fetches the actor bundle, and prints cache
# keys. It does not clone filecoin-services. CI restores the caches between
# `prepare` and either `snapshot-hit` or a run with no argument.
set -euo pipefail

# fvm-anvil main at the time this job started running the chain scenario.
# Rust 1.99.1 comes from that checkout's rust-toolchain.toml.
FVM_ANVIL_REV="${FVM_ANVIL_REV:-b54b913422ca369e122f80c934b1bd6ba1ec5ef3}"
# Revisions recorded in Kubuxu/fvm-anvil tests/curio/README.md.
FILECOIN_SERVICES_REV="${FILECOIN_SERVICES_REV:-305a44723c1f0e612e294f51f5fccfc5a4812a62}"
EVM_REV="${EVM_REV:-98409233b4ed9fb79efa013fe17ad42b155adf03}"
FOUNDRY_VERSION="${FOUNDRY_VERSION:-1.9.0}"
# deploy_fwss.py arguments in TestFVMAnvilPDP. They are baked into the snapshot.
SNAPSHOT_DEPLOY="finality-2-period-60-window-10-chain-31415926-balance-10000"
ACTOR_BUNDLE_URL="https://github.com/filecoin-project/builtin-actors/releases/download/v18.0.0/builtin-actors-mainnet.car"

ROOT="${FVM_ANVIL_ITEST_ROOT:-${RUNNER_TEMP:-${HOME}/.cache}/curio-fvm-anvil-itest}"
BIN="${ROOT}/bin"
SRC="${ROOT}/src"
ACTOR_BUNDLE="${ROOT}/builtin-actors-v18-mainnet.car"
SNAPSHOT_DIR="${ROOT}/fwss-snapshot"
# Keep this toolchain beside the checkouts. A distro rustc on PATH makes the
# default rustup installer refuse to run, and CI images do not have 1.99.1.
export CARGO_HOME="${ROOT}/cargo"
export RUSTUP_HOME="${ROOT}/rustup"
export PATH="${CARGO_HOME}/bin:${BIN}:${PATH}"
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

ensure_actor_bundle() {
	phase_start "actor-bundle"
	# Default NV28 startup downloads this CAR from GitHub. Fetch it here, with
	# retries, and pass it as --actor-bundle so a 504 during the test is not a fail.
	if [[ ! -s "${ACTOR_BUNDLE}" ]]; then
		curl -fL --retry 8 --retry-all-errors --retry-delay 2 -o "${ACTOR_BUNDLE}.partial" \
			"${ACTOR_BUNDLE_URL}"
		mv "${ACTOR_BUNDLE}.partial" "${ACTOR_BUNDLE}"
	fi
	phase_end
}

checkout_anvil() {
	phase_start "fvm-anvil-source"
	checkout_rev "${SRC}/fvm-anvil" https://github.com/Kubuxu/fvm-anvil.git "${FVM_ANVIL_REV}"
	test -f "${SRC}/fvm-anvil/tests/curio/deploy_fwss.py"
	test -f "${SRC}/fvm-anvil/tests/curio/contracts/DeployFWSS.s.sol"
	phase_end
}

checkout_filecoin_services() {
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

# The parent filecoin-services commit records its submodule gitlinks, so the
# rev covers those sources without a checkout. That lets a snapshot hit skip
# the clone. DeployFWSS.s.sol and the actor bundle are hashed because they
# change the checkpoint without changing the fvm-anvil rev.
compute_stamps() {
	local deploy_hash bundle_hash rust_ver
	deploy_hash="$(sha256sum "${SRC}/fvm-anvil/tests/curio/contracts/DeployFWSS.s.sol" | awk '{print $1}')"
	bundle_hash="$(sha256sum "${ACTOR_BUNDLE}" | awk '{print $1}')"
	rust_ver="$(awk -F'"' '/channel/ {print $2; exit}' "${SRC}/fvm-anvil/rust-toolchain.toml")"
	if [[ -z "${rust_ver}" ]]; then
		echo "rust-toolchain.toml has no channel" >&2
		exit 1
	fi
	SNAPSHOT_STAMP="curio-fwss-snapshot-v1-foundry-${FOUNDRY_VERSION}-fs-${FILECOIN_SERVICES_REV}-evm-${EVM_REV}-anvil-${FVM_ANVIL_REV}-bundle-${bundle_hash}-deploy-${deploy_hash}-${SNAPSHOT_DEPLOY}"
	CARGO_STAMP="curio-fvm-anvil-cargo-v1-${FVM_ANVIL_REV}-rust-${rust_ver}"
	echo "SNAPSHOT_CACHE_KEY ${SNAPSHOT_STAMP}"
	echo "CARGO_CACHE_KEY ${CARGO_STAMP}"
}

write_env() {
	local with_contracts="$1"
	cat > "${ROOT}/env.sh" <<EOF
export FVM_ANVIL=${SRC}/fvm-anvil/target/release/fvm-anvil
export FVM_ANVIL_SRC=${SRC}/fvm-anvil
export FVM_ANVIL_ACTOR_BUNDLE=${ACTOR_BUNDLE}
export CURIO_FWSS_SNAPSHOT_DIR=${SNAPSHOT_DIR}
export CURIO_FWSS_SNAPSHOT_STAMP=${SNAPSHOT_STAMP}
export CURIO_ITEST_ANVIL=1
export PATH=${BIN}:\$PATH
EOF
	if [[ "${with_contracts}" == "yes" ]]; then
		echo "export FILECOIN_SERVICES_CONTRACTS=${SRC}/filecoin-services/service_contracts" >> "${ROOT}/env.sh"
	fi

	if [[ -n "${GITHUB_ENV:-}" ]]; then
		{
			echo "FVM_ANVIL=${SRC}/fvm-anvil/target/release/fvm-anvil"
			echo "FVM_ANVIL_SRC=${SRC}/fvm-anvil"
			echo "FVM_ANVIL_ACTOR_BUNDLE=${ACTOR_BUNDLE}"
			echo "CURIO_FWSS_SNAPSHOT_DIR=${SNAPSHOT_DIR}"
			echo "CURIO_FWSS_SNAPSHOT_STAMP=${SNAPSHOT_STAMP}"
			echo "CURIO_ITEST_ANVIL=1"
			if [[ "${with_contracts}" == "yes" ]]; then
				echo "FILECOIN_SERVICES_CONTRACTS=${SRC}/filecoin-services/service_contracts"
			fi
		} >> "${GITHUB_ENV}"
	fi
	if [[ -n "${GITHUB_PATH:-}" ]]; then
		echo "${BIN}" >> "${GITHUB_PATH}"
	fi
	if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
		{
			echo "snapshot-cache-key=${SNAPSHOT_STAMP}"
			echo "cargo-cache-key=${CARGO_STAMP}"
		} >> "${GITHUB_OUTPUT}"
	fi
}

install_apt() {
	phase_start "apt"
	if ! command -v gcc >/dev/null || ! command -v autoconf >/dev/null || ! command -v libtool >/dev/null || ! command -v curl-config >/dev/null; then
		sudo DEBIAN_FRONTEND=noninteractive apt-get update -y
		sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
			build-essential autoconf automake libtool pkg-config \
			ca-certificates curl git python3 libcurl4-openssl-dev
	fi
	phase_end
}

install_foundry() {
	phase_start "foundry"
	# Drop the forge-cache wrapper from earlier revisions of this job.
	if [[ -x "${BIN}/forge.bin" ]]; then
		mv -f "${BIN}/forge.bin" "${BIN}/forge"
	fi
	if [[ ! -x "${BIN}/forge" ]] || ! "${BIN}/forge" --version 2>/dev/null | grep -q "${FOUNDRY_VERSION}"; then
		tmp="$(mktemp)"
		curl -fsSL -o "${tmp}" \
			"https://github.com/foundry-rs/foundry/releases/download/v${FOUNDRY_VERSION}/foundry_v${FOUNDRY_VERSION}_linux_amd64.tar.gz"
		tar -xzf "${tmp}" -C "${BIN}"
		rm -f "${tmp}"
		chmod +x "${BIN}/forge" "${BIN}/cast" "${BIN}/anvil" "${BIN}/chisel"
	fi
	export PATH="${BIN}:${PATH}"
	"${BIN}/forge" --version
	cast --version
	phase_end
}

install_evm() {
	phase_start "evm"
	# The binary path is stable, so a bumped EVM_REV must rebuild. The stamp
	# lives beside the binary because checkout_rev replaces the source tree.
	if [[ ! -x "${BIN}/evm" ]] || ! cmp -s "${BIN}/evm.built-rev" <(printf '%s' "${EVM_REV}"); then
		checkout_rev "${SRC}/evm" https://github.com/wjmelements/evm.git "${EVM_REV}"
		git -C "${SRC}/evm" submodule update --init --recursive
		make -C "${SRC}/evm" bin/evm
		install "${SRC}/evm/bin/evm" "${BIN}/evm"
		printf '%s' "${EVM_REV}" > "${BIN}/evm.built-rev"
	fi
	test -x "${BIN}/evm"
	phase_end
}

install_rust() {
	phase_start "rust"
	if [[ ! -x "${CARGO_HOME}/bin/rustup" ]]; then
		curl --proto '=https' --tlsv1.2 -fsSL https://sh.rustup.rs | \
			RUSTUP_INIT_SKIP_PATH_CHECK=yes sh -s -- -y --no-modify-path --profile minimal --default-toolchain none
	fi
	rustup toolchain install 1.99.1 --profile minimal
	rustup show
	phase_end
}

build_anvil() {
	phase_start "fvm-anvil-build"
	if [[ ! -x "${SRC}/fvm-anvil/target/release/fvm-anvil" ]] || ! cmp -s "${SRC}/fvm-anvil/.built-rev" <(printf '%s' "${FVM_ANVIL_REV}"); then
		# Release rustc is memory-heavy. Two jobs fits the 16GB CI runner.
		export CARGO_BUILD_JOBS="${CARGO_BUILD_JOBS:-2}"
		cargo build --manifest-path "${SRC}/fvm-anvil/Cargo.toml" --release -p fvm-anvil
		printf '%s' "${FVM_ANVIL_REV}" > "${SRC}/fvm-anvil/.built-rev"
	fi
	"${SRC}/fvm-anvil/target/release/fvm-anvil" --help >/dev/null
	phase_end
}

: > "${ROOT}/timings.txt"
total_at="$(date +%s)"

if [[ "${MODE}" == "prepare" ]]; then
	checkout_anvil
	ensure_actor_bundle
	compute_stamps
	write_env no
	echo "TIMING install-fvm-anvil-pdp prepare: $(( $(date +%s) - total_at ))s"
	exit 0
fi

if [[ "${MODE}" == "snapshot-hit" ]]; then
	install_apt
	checkout_anvil
	ensure_actor_bundle
	compute_stamps
	install_rust
	build_anvil
	write_env no
	echo "TIMING install-fvm-anvil-pdp snapshot-hit: $(( $(date +%s) - total_at ))s"
	echo "wrote ${ROOT}/env.sh"
	exit 0
fi

if [[ "${MODE}" != "all" ]]; then
	echo "unknown mode ${MODE} (want prepare, snapshot-hit, or all)" >&2
	exit 1
fi

install_apt
install_foundry
install_evm
checkout_anvil
checkout_filecoin_services
ensure_actor_bundle
compute_stamps
install_rust
build_anvil
write_env yes

echo "TIMING install-fvm-anvil-pdp total: $(( $(date +%s) - total_at ))s"
echo "wrote ${ROOT}/env.sh"
