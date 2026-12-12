---
description: >-
  Operate Dockerized Curio-PDP: start the stack, attach storage, fund a wallet,
  and register with FWSS. Build flags and make targets are at the end.
---

# Curio-PDP

Curio-PDP is the Dockerized PDP-only storage provider. It runs PDP proving and the FWSS registration flow without PoRep, sealing, or the MK20 market.

This is a **supported Getting Started path**, not an experimental feature. Use it when you want a PDP provider and do not need a full Curio sealing cluster.

For PDP on a full Curio cluster (alpha), see [Enable PDP](experimental-features/Enable-PDP.md).

***

## Hardware and disks

Review [hardware requirements](experimental-features/Enable-PDP.md#hardware-requirements) before you start (RAM, CPU, capacity, public HTTPS domain). GPU is not required.

**Start the Docker stack on fast storage** (NVMe/SSD). Yugabyte, Forest, and the Curio repo need low-latency disks. Put `YUGABYTE_DATA`, `FOREST_DATA`, and `SKIFF_REPO_DATA` on that fast volume — or run Compose from an NVMe path so the defaults under `docker/skiff/data/` land there.

**Piece payloads can live on slow disk.** Map HDD (or other bulk storage) into the container data folder with `SKIFF_STORAGE` (mounted at `/data`). Attach those paths in the admin GUI. Indexes stay in Yugabyte on the fast disk; only the piece files belong on the slow volume.

***

## Prerequisites

* **Docker** and **Docker Compose**
* Fast disk for the stack (see [Hardware and disks](#hardware-and-disks))
* Optional slow disk for piece data, mapped into `/data`
* Optional public **HTTPS domain** when exposing the PDP HTTP API (`HTTP.DomainName`)
* FIL/tFIL to fund the PDP signing wallet before FWSS registration

The compose stack ships with Forest. You can still point `FULLNODE_API_INFO` at an external Lotus or Forest node instead.

## Published images

Release builds are on Docker Hub as **`filecoin/curio-pdp`**:

| Tag | Network |
|-----|---------|
| `filecoin/curio-pdp:<version>` / `:latest` | Mainnet |
| `filecoin/curio-pdp:<version>-calibnet` / `:calibnet` | Calibration |

The bundled `docker/skiff/.env` defaults to `filecoin/curio-pdp:latest` for mainnet. `:latest` moves on each stable release. Set `SKIFF_IMAGE` in `.env` (or the environment) to pin a release or select calibration. The updater recreates Curio-PDP when that tag changes. Use `:dev` only when [building locally](#how-its-built).

***

## Main steps

### 1. Clone and start

Run Compose from **fast storage**. On the host that will run the stack:

```bash
git clone https://github.com/filecoin-project/curio.git
cd curio/docker/skiff
```

The bundled `.env` selects the published mainnet image and stores data under `./data/`. No edits are needed for the default startup. To use different disks or an external chain node, [configure `.env`](#3-configure-dockerskiffenv-optional) before starting.

Start:

```bash
docker compose up -d
docker compose ps
docker compose logs -f
```

Stop:

```bash
docker compose down
```

`up -d` starts Forest, Yugabyte, Curio-PDP, and the updater. `ps` shows health; `logs -f` follows all of them (Ctrl-C stops the follow, not the containers).

**Calibration network:**

```bash
SKIFF_IMAGE=filecoin/curio-pdp:calibnet docker compose -f docker-compose.yaml -f docker-compose.calibnet.yaml up -d
```

This starts:

* **Forest** — Filecoin chain node (official `ghcr.io/chainsafe/forest:latest`, the latest stable release); first start downloads a snapshot (mainnet is large)
* **Yugabyte** — YSQL and YCQL on the Compose network `skiff-net` only (not published on the host)
* **Curio-PDP** — local admin GUI on `127.0.0.1:4701`; public PDP API on `80`/`443`
* **Updater** — hourly check that recreates Curio-PDP and Forest when their image tags change. It does not upgrade Yugabyte. See [Updating components](#updating-components).
* **Forest libp2p** — public TCP and QUIC (UDP) so other Filecoin nodes can dial the chain node

{% hint style="warning" %}
**Public firewall:** open TCP **80** and **443** for the PDP API, and Forest's public libp2p ports. Forest listens on TCP and on QUIC over UDP. The image default is an ephemeral port for each (`/ip4/0.0.0.0/tcp/0` and `/ip4/0.0.0.0/udp/0/quic-v1`). Pin both with `--p2p-listen-address` (for example `/ip4/0.0.0.0/tcp/1347` and `/ip4/0.0.0.0/udp/1347/quic-v1`), publish that TCP port and UDP port on the Forest service, and allow both through the firewall. Forest RPC (`2345`) and the healthcheck (`2346`) stay on the Compose network.

The admin GUI on port `4701` requires a first-run username and password. Keep it on localhost or behind SSH. The Compose file maps host `127.0.0.1:4701` for the same reason. Use SSH port forwarding if you need remote GUI access (see [Admin GUI over SSH](#2-admin-gui-over-ssh)).
{% endhint %}

HarmonyDB migrations run on connect. Curio starts once Forest RPC accepts connections; wallet balance and FWSS registration need Forest to finish syncing.

### 2. Admin GUI over SSH

The GUI is bound to localhost on the Docker host. From your laptop (`$HOST` is that machine):

```bash
killall ssh   # optional; closes all local SSH sessions, including other tunnels
ssh -fN -L 4701:127.0.0.1:4701 $USER@$HOST
ssh $USER@$HOST
```

`-fN` forwards the port in the background with no remote shell. Then open **https://127.0.0.1:4701** on the laptop (self-signed cert warning is expected). The second `ssh` is a normal session on the host.

On the Docker host itself, browse **https://127.0.0.1:4701** directly.

### 3. Configure `docker/skiff/.env` (optional)

Copy or edit `docker/skiff/.env` **before** starting the stack if you need non-default disks or an external chain node.

**Disks.** Defaults write everything under `./data/` in the compose directory. Split fast vs slow storage like this:

```bash
# Fast disk (NVMe/SSD) — database, chain, Curio repo
YUGABYTE_DATA=/mnt/nvme/curio-pdp/yugabyte
FOREST_DATA=/mnt/nvme/curio-pdp/forest
FOREST_TOKEN_DATA=/mnt/nvme/curio-pdp/forest-token
SKIFF_REPO_DATA=/mnt/nvme/curio-pdp/skiff

# Slow disk (HDD) — piece payloads, visible inside the container as /data
SKIFF_STORAGE=/mnt/hdd/curio-pdp-pieces
```

You can also bind extra slow-disk directories under `SKIFF_STORAGE` on the host so they appear as folders under `/data` for the GUI to attach.

**Chain node.** Leave `FULLNODE_API_INFO` empty to use the bundled Forest service. To use an external Lotus/Forest instead:

```bash
# Lotus on the Docker host (macOS / Windows / Linux with host-gateway)
FULLNODE_API_INFO=/dns4/host.docker.internal/tcp/1234/http

# Lotus on another host on your LAN
FULLNODE_API_INFO=/ip4/192.168.1.50/tcp/1234/http
```

See [Skiff binary — Chain API](skiff-binary.md#chain-api) for config-layer alternatives (`[APIs].ChainApiInfo`).

### 4. Select storage folders (admin GUI)

Open **https://127.0.0.1:4701** → **Storage** (or **PDP Guide** → Select storage folders).

1. Attach any existing directory Curio-PDP should use — enter a custom path, or pick a suggested folder under `/data` (compose bind-mounts `SKIFF_STORAGE` there; that can be slow disk).
2. Paths are **not** auto-registered.
3. Attached paths get a `sectorstore.json` and are persisted in the repo `storage.json`.

### 5. PDP signing wallet (admin GUI)

Curio-PDP needs a **PDP signing key** stored in HarmonyDB (`eth_keys` with `role=pdp`) before FWSS registration. Configure it through the admin GUI — the key is **not** set in `.env`. Open the GUI as in [Admin GUI over SSH](#2-admin-gui-over-ssh).

Go to **PDP** → wallet section.

| Action | When to use |
|--------|-------------|
| **Create** | Generate a new secp256k1 key on this node; the private key is shown **once** — save it before closing the dialog |
| **Import** | Paste a hex private key for an existing 0x address you already control |

Only one PDP key is allowed per cluster. After create or import, fund the displayed **0x address** with enough FIL/tFIL for registration and ongoing on-chain messages (see [Enable PDP — Import your Filecoin Wallet Private Key](experimental-features/Enable-PDP.md#import-your-filecoin-wallet-private-key) for recommended amounts and a Lotus delegated-wallet import workflow).

{% hint style="info" %}
On first visit the GUI asks you to create an admin username and password. Every page and API then requires that login. Change the password from the sidebar. Prefer localhost or an SSH tunnel. The GUI is HTTPS-only: with `HTTP.DomainName` and Curio-terminated TLS, `https://<DomainName>:4701` uses the public API certificate; otherwise (including `https://127.0.0.1:4701`) a self-signed certificate is presented.
{% endhint %}

The wallet private key is stored in Yugabyte and survives container restarts as long as `YUGABYTE_DATA` is preserved. Back up Yugabyte before redeploying (see [Yugabyte backup](administration/yugabyte-backup.md)).

### 6. Register with FWSS

In the GUI **Register** tab, complete provider registration, then verify with:

```bash
pdptool ping --service-url https://your-domain.com --service-name public
```

***

## Configuration

Curio-PDP reads **only the `base` layer** at runtime. Do not rely on separate `pdp` or `gui` layers — put operational settings in `base` (or let auto-seed populate defaults and edit via the GUI).

Typical `base` values:

* `Subsystems.EnablePDP = true` (forced on)
* `Subsystems.EnableWebGui = true`
* `Subsystems.GuiAddress = "127.0.0.1:4701"` (never bind the GUI to `0.0.0.0` on a host reachable from the internet)
* `HTTP.Enable = false` until a domain is configured for the public API

On the public firewall, open **TCP 80 and 443** for FWSS registration and client traffic, and the bundled Forest libp2p ports (TCP and QUIC UDP) described above. See [Curio HTTP server](curio-market/curio-http-server.md) for built-in Let's Encrypt TLS, or [Optional TLS offloading and filtering](curio-market/optional-tls-offloading.md) for a reverse proxy that offloads TLS, keeps Curio hosts private, and can filter traffic.

Chain API: bundled Forest via compose, or set `FULLNODE_API_INFO` / `[APIs].ChainApiInfo` (see [Skiff binary — Chain API](skiff-binary.md#chain-api)).

On first start, Curio-PDP **auto-seeds the `base` config layer** with PDP defaults (`EnablePDP`, `EnableWebGui`, `GuiAddress`, `StorageRPCSecret`). If a separate `pdp` layer already exists from a prior full-Curio setup, it is merged into `base` once at startup.

## Storage

Curio-PDP stores piece payloads on local disk. Attach folders in the admin GUI (**Storage** page) by entering any existing path, or by selecting a suggested candidate under `/data`. Paths are persisted in `$CURIO_REPO_PATH/storage.json`.

`/data` is the `SKIFF_STORAGE` bind mount. That volume can be slow disk; keep Yugabyte and Forest on fast disk as described in [Hardware and disks](#hardware-and-disks).

On a full Curio cluster that also seals sectors, keep PDP data off certain disks with the `"piece"` DenyTypes filter. Or add a dedicated storage location with AllowTypes: ["piece"]. See [Separate PDP / parked pieces from sealed storage](storage-configuration.md#separate-pdp-parked-pieces).

Missing `sectorstore.json` files are created when you attach a folder.

Suggested candidates are scanned under `/data` by default. To change that scan root (without limiting custom attach):

```bash
DATA_STORAGE=/var/lib/curio-data ./curio
```

You can also set `[Subsystems].DataPath` in the `base` config layer, or pass `--data=/var/lib/curio-data`.

## Updating components

`docker compose up -d` starts an `updater` service pinned to [Watchtower](https://github.com/nicholas-fedor/watchtower) `nickfedor/watchtower:1.25.0`.  Once an hour the updater pulls the image tags `skiff` and `skiff-forest` are already running and, when a tag has changed, recreates that container with the same configuration, port bindings, and storage mounts. The check uses `--stop-timeout 5m`, so Docker waits five minutes for a container to stop before killing it. The updater, `skiff`, and `skiff-forest` share the scope `curio-pdp`. Container names still select which containers are updated. The scope also limits the startup check for a second Watchtower, so this updater leaves an instance that manages other apps on the same host running.

| Component | Policy |
|-----------|--------|
| Curio-PDP (`skiff`) | Automatic, through the tag in `SKIFF_IMAGE` |
| Forest (`skiff-forest`) | Automatic, through `ghcr.io/chainsafe/forest:latest` (ChainSafe's latest stable release) |
| Yugabyte | Pinned. Upgrade through the procedure below |

The updater mounts the host Docker socket. That socket can start and stop every container on the host.

Pulling this Compose file and running `up -d` turns automatic updates on for Curio-PDP and Forest. To stay on the current images, set `SKIFF_IMAGE` and `FOREST_IMAGE` to those version tags before the next `up -d`. `docker compose stop updater` pauses checks until the next `up -d`.

| Tag | When it changes |
|-----|-----------------|
| `filecoin/curio-pdp:latest` | Each stable GitHub release. Default `SKIFF_IMAGE`. |
| `filecoin/curio-pdp:<version>` | Only if that exact tag is published again. |
| `filecoin/curio-pdp:calibnet` | Each stable GitHub release, calibration build. With the bundled `.env`, set `SKIFF_IMAGE=filecoin/curio-pdp:calibnet` explicitly when using the calibnet overlay. |
| `filecoin/curio-pdp:<version>-calibnet` | Only if that exact tag is published again. |

A pinned version updates only when that tag's digest changes. For calibration, set `SKIFF_IMAGE=filecoin/curio-pdp:calibnet` (the overlay's default when that variable is unset). The updater follows the image on each running container, so a new `SKIFF_IMAGE` or `FOREST_IMAGE` takes effect after Compose recreates that container.

Image updates do not re-read the Compose file. Port, environment, volume, and command changes need a separate `docker compose up -d`.

{% hint style="warning" %}
Recreating `skiff` pauses PDP proving, the public API, and the admin GUI until the process is serving again. Startup runs database migrations. Restoring an older image does not undo those migrations. Back up Yugabyte before a new Curio-PDP tag is applied, including an automatic one. See [Yugabyte backup](administration/yugabyte-backup.md).
{% endhint %}

Run the commands below from `curio/docker/skiff` with the stack already running. They apply immediately and do not wait for the hourly check.

### Forest

The default image is `ghcr.io/chainsafe/forest:latest`, ChainSafe's [latest stable release](https://docs.forest.chainsafe.io/knowledge_base/docker_tips/#tags). The updater recreates `skiff-forest` within an hour of that tag moving. Chain data stays on the Forest volume. The restart interrupts Forest RPC until the container is healthy again. From `curio/docker/skiff`, fetch and apply an update immediately:

```bash
docker compose up -d --no-deps --pull always forest
```

For calibration network:

```bash
docker compose -f docker-compose.yaml -f docker-compose.calibnet.yaml up -d --no-deps --pull always forest
```

To pin a specific release instead, set `FOREST_IMAGE=ghcr.io/chainsafe/forest:<version-tag>` in `.env`. Updates briefly interrupt Forest RPC while the container restarts.

### YugabyteDB

The updater does not recreate Yugabyte. The database image stays pinned, and replacing that image or the installed binaries does not complete a database upgrade. Follow the [official upgrade procedure](https://docs.yugabyte.com/stable/manage/upgrade-deployment/), including the applicable AutoFlags promotion and YSQL catalog upgrade commands. These steps are not automated by this stack.

Upgrading from the previous `2024.1` default to `2025.2` also requires a PostgreSQL 11 to 15 [YSQL major upgrade](https://docs.yugabyte.com/stable/manage/ysql-major-upgrade-yugabyted/). First upgrade to a supported 2024.2 release (2024.2.3.0 or later), then complete the major upgrade procedure, including finalization. Switching back to the old image does not undo a completed major upgrade.

Before upgrading, back up YSQL and any YCQL index data and verify recovery. Pin the existing image with `YUGABYTE_IMAGE` in `.env` until ready. Keep Curio stopped during the database upgrade; afterward, verify database connectivity and Curio task processing and index reads and writes.

### Curio-PDP (Skiff)

With the updater running, `skiff` follows `SKIFF_IMAGE` within an hour of that tag moving. The default is `filecoin/curio-pdp:latest`, which moves on each stable release. Calibration uses `filecoin/curio-pdp:calibnet`. Set `SKIFF_IMAGE` in `.env` to the tag for your network; the repository's `:dev` setting is for local builds.

To apply a tag immediately, set it and recreate `skiff`. For mainnet, set:

```bash
SKIFF_IMAGE=filecoin/curio-pdp:latest
```

Then fetch and apply the update:

```bash
docker compose up -d --no-deps --no-build --pull always skiff
docker compose ps skiff
docker compose logs --tail=100 -f skiff
```

For calibration, set `SKIFF_IMAGE=filecoin/curio-pdp:calibnet` in `.env`, then run:

```bash
docker compose -f docker-compose.yaml -f docker-compose.calibnet.yaml up -d --no-deps --no-build --pull always skiff
docker compose -f docker-compose.yaml -f docker-compose.calibnet.yaml ps skiff
docker compose -f docker-compose.yaml -f docker-compose.calibnet.yaml logs --tail=100 -f skiff
```

To select a specific release, use `filecoin/curio-pdp:<version>` for mainnet or `filecoin/curio-pdp:<version>-calibnet` for calibration, then run the same update command. Keep the image network consistent with your Forest node.

The update recreates the Skiff container using the existing bind-mounted repo and storage paths. Review the release notes before moving a tag the updater follows.

For a locally built image, update your source checkout to the desired revision, then rebuild from the repository root. Stop the updater so a later registry check cannot replace the local tag:

```bash
make docker/curio-pdp
SKIFF_IMAGE=filecoin/curio-pdp:dev docker compose -f docker/skiff/docker-compose.yaml up -d --no-deps --no-build --pull never --force-recreate skiff
docker compose -f docker/skiff/docker-compose.yaml stop updater
```

For a local calibration build:

```bash
make docker/curio-pdp-calibnet
SKIFF_IMAGE=filecoin/curio-pdp:calibnet-dev docker compose -f docker/skiff/docker-compose.yaml -f docker/skiff/docker-compose.calibnet.yaml up -d --no-deps --no-build --pull never --force-recreate skiff
docker compose -f docker/skiff/docker-compose.yaml -f docker/skiff/docker-compose.calibnet.yaml stop updater
```

## Troubleshooting

| Symptom | Check |
|---------|--------|
| Forest still syncing / wallet balance Err | Wait for snapshot import + sync; `docker compose -f curio/docker/skiff/docker-compose.yaml logs -f forest` |
| Curio-PDP cannot reach chain node | Bundled Forest: check `forest` health and token volume; external: use `host.docker.internal` or LAN IP, not `127.0.0.1` inside the container |
| Alert: PDP wallet not configured | [PDP signing wallet](#5-pdp-signing-wallet-admin-gui) → Create or Import; verify `eth_keys` has `role=pdp` |
| Yugabyte connection errors | `docker compose -f curio/docker/skiff/docker-compose.yaml ps`; Curio-PDP uses `CURIO_DB_HOST=yugabyte` on `skiff-net`; see [Yugabyte troubleshooting](administration/yugabyte-troubleshooting.md) |
| No storage paths | **Storage** → enter a path or Attach a suggested folder under `/data`; write permissions on selected folders |
| Registration fails | Wallet funded; `HTTP.DomainName` / TLS; chain node synced and reachable |
| Startup warning about missing key | Expected until wallet is configured; clears after key insert |

***

## How it's built

This section is for people building Curio-PDP from source. Operators using published images can stop above.

### Data stores

| Deployment | HarmonyDB (tasks, config, PDP state) | Piece index (multihash → offset) |
|------------|--------------------------------------|----------------------------------|
| **Full Curio** | Yugabyte (YSQL) | Yugabyte YCQL / Cassandra-compatible |
| **Curio-PDP** | **Yugabyte (YSQL)** | **Yugabyte YCQL** |
| **Tests / CI** | Postgres | Scylla (CQL) |

Curio-PDP omits PoRep/sealing, MK20 market code, and `filecoin-ffi`. The compose stack still runs **Dockerized Yugabyte** (YSQL + YCQL) and **Forest**. Piece payload files live on disk; index data lives in Yugabyte YCQL and must be backed up with the database (see [Yugabyte backup](administration/yugabyte-backup.md)).

Build flags, Go tags, and native-binary options: [Skiff binary](skiff-binary.md). Make targets: [Build and Make Variables](developer/make-variables.md).

### Local image and `make` targets

From a clone:

```bash
make docker/curio-pdp   # filecoin/curio-pdp:dev
make skiff/up           # build :dev, stop updater, compose up skiff
make skiff/calibnet/up
```

```bash
make curio-pdp          # native binary (synonym: make skiff)
make calibnet-curio-pdp
```

The bundled `.env` and Compose defaults use the published mainnet image. The `make skiff/up` and `make skiff/calibnet/up` targets build and select their local `:dev` and `:calibnet-dev` images explicitly. They stop the updater, then run `up -d skiff`, which starts Forest and Yugabyte and leaves the updater stopped.

### Native binary (optional)

If running Curio-PDP outside Docker, start Yugabyte (and a chain node) first, then:

```bash
export CURIO_DB_HOST=127.0.0.1
export CURIO_DB_PORT=5433
export CURIO_DB_USER=yugabyte
export CURIO_DB_PASSWORD=yugabyte
export CURIO_DB_NAME=yugabyte
export CURIO_REPO_PATH=~/.curio
export SKIFF_MACHINE_HOST=127.0.0.1:skiff
export FULLNODE_API_INFO=/ip4/127.0.0.1/tcp/2345/http
./curio   # curio-pdp build
```

Compose does not publish Yugabyte on the host. For a native binary against the Compose DB, add host port mappings for `5433`/`9042` or run the binary on `skiff-net`.

### Moving between deployment profiles

Full Curio and Curio-PDP both use **Yugabyte (YSQL + YCQL)**. CI uses Postgres + Scylla and is not an operator deployment profile.

To move **relational PDP state and piece indexes**:

1. Back up Yugabyte YSQL and YCQL (see [Yugabyte backup](administration/yugabyte-backup.md)).
2. Restore into the target Yugabyte instance.
3. Copy **piece files** separately; payloads are not in the database dump.
4. If the imported DB has a separate `pdp` config layer, Curio-PDP merges it into `base` on next startup.

There is no dedicated migration tool — Yugabyte backup/restore plus file copy is sufficient.
