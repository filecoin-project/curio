---
description: Plan to move the PDP IPNI secure flag from ContextID into per-piece Advertisement Metadata for acl-pieces.
---

# Plan: IPNI secure flag as per-piece Metadata

Status: implemented on this branch.

Shipped here:
- `market/ipni/types`: a private piece ad uses metadata `0x0922` (`0x0920` plus 2, not in the multicodec table) and does not include `0x0920`. Public payload ads stay `transport-ipfs-gateway-http` (`0x0920`). Helpers: `BuildPieceMetadata`, `MetadataIsSecure`, `DecideIPNIAds`, `PieceAdIsPrivate`
- PDP v0 announce: one run publishes one ad. `open-pieces` publishes the public payload ad and `acl-pieces` publishes the private piece ad. A piece in both spaces is announced in two runs; the first does not read or update the other context. They use different ContextIDs (payload flag `0x01`, and flags `0`), so a removal of one leaves the other. A piece in neither hash space is released and scheduled again after one minute. ContextID no longer sets `ENCRYPTED`
- Legacy private ads (`flags=0x03`) are requeued once: one removal of that ContextID, then one replacement whose only entry is the piece CID and whose metadata is `0x0922`. Every advertisement uses the provider host root. Metadata `0x0922` selects `/download`; metadata `0x0920` selects `/ipfs/`
- Serve-chunker: dual-read Metadata then legacy ContextID
- Piece info UI: latest non-removal ad by `piece_cid_v2`

## Goal

Put the "secure" signal on IPNI advertisement **Metadata** for pieces that live in the `acl-pieces` hash space, instead of encoding it in **ContextID** as today.

## Current behavior

### Wire shape (PDP v0)

Curio announces one IPNI advertisement per piece. From `go-libipni`:

| Field | Role in IPNI | Curio PDP v0 today |
| --- | --- | --- |
| `ContextID` | Opaque key that identifies content metadata for update/RM | `PdpIpniContext`: `[flags byte][piece CID v2]` |
| `Metadata` | Opaque retrieval data returned to clients on indexer queries | Always `IpfsGatewayHttp{}` only |
| `Entries` | Multihash chunks | No per-entry metadata |

Flag bits in ContextID (`market/ipni/types/types.go`):

- `PDP_IPNI_FLAG_PAYLOAD` (bit 0): payload blocks vs piece announce
- `PDP_IPNI_FLAG_ENCRYPTED` (bit 1): "secure" / restricted

### Where secure is set

`tasks/indexing/task_pdp_v0_ipni.go`:

1. Load data-set / pull ACL links via `pieceacl.ByPDPPieceRefID`.
2. If any link is secured (or unresolved ACL resolves to secured), set `encrypted = true`.
3. OR `PDP_IPNI_FLAG_ENCRYPTED` into ContextID flags.
4. Use private index (`GetPrivatePieceHashRange`) when encrypted.
5. Persist ad with that ContextID; Metadata stays `IpfsGatewayHttp{}`.

So today "secure on the wire" means **ContextID bit 1**, derived from **dataset ACL**, not from hash-space membership.

### Where secure is read

`market/ipni/chunker/serve-chunker.go`:

- Load latest `ipni.context_id` for the piece.
- `encryptedPieceContext` unmarshals ContextID and checks `Encrypted()`.
- Private → reconstruct from private CQL index.

### How acl-pieces relates

Placement (`tasks/hashspace/task_place.go`) puts a piece in `acl-pieces` when `pieceacl.AnySecured(links)` (or force-ACL upload/pull). Indexing (`task_pdp_v0_indexing.go`) already keys private vs public index off `PieceInSpaces` (`inACL`), with `EverySecured` only as an unplaced fallback.

IPNI announce does **not** consult `PieceInSpaces` today. Dataset ACL and acl-pieces usually agree, but the announce path is ACL-centric rather than space-centric.

## Why Metadata is the better home

IPNI semantics ([IPNI.md](https://github.com/ipni/specs/blob/main/IPNI.md)):

- **ContextID** uniquely identifies content metadata for a provider (update / remove key).
- **Metadata** is provider-specific retrieval data returned on client queries and passed back at retrieval time.

"This piece needs ACL / FOC-Grant retrieval" is retrieval policy. Keeping it in ContextID:

- Couples identity to ACL state (secured and public ads for the same piece get different ContextIDs because the flags byte differs).
- Uses scarce ContextID budget (max 64 bytes; already flags + piece CIDv2).
- Diverges from IPNI's intended split: identity key vs retrieval blob.

Each advertisement's Metadata is the retrieval blob for that ContextID. A piece in both hash spaces has two advertisements, each with its own ContextID and Metadata. EntryChunk has no per-multihash metadata field.

## Target design

### Secure definition (product)

A piece is secure for IPNI Metadata when it is present in **`acl-pieces`**.

Fallback when not yet placed (mirroring indexing): if neither space has it, treat as secure when ACL links imply restricted placement (`AnySecured` / resolved ACL). Prefer space membership once Place has run.

### ContextID (new ads)

- Keep piece identity + payload bit only: `Flags = PDP_IPNI_FLAG_PAYLOAD` (or `0` for piece-only ads).
- Do **not** set `PDP_IPNI_FLAG_ENCRYPTED` on new advertisements.
- Keep `PdpIpniContext.Encrypted()` for dual-read of legacy ads.

### Metadata (new ads)

Publish one transport protocol:

- Public payload ads: `transport-ipfs-gateway-http` (`0x0920`, `IpfsGatewayHttp`) on the host root. Entries are the public CAR index. `/ipfs/` serves them. ContextID is flags `0x01` plus the piece CID.
- Private piece ads: metadata `0x0922` only and a single entry (the piece CID). These ads do not publish payload multihashes and do not include `0x0920`. ContextID is flags `0` plus the piece CID. A piece in both `open-pieces` and `acl-pieces` has both ads. Removing one ContextID does not remove the other. The provider address is the host root on every ad. Clients choose `/download/{pieceCid}` from metadata `0x0922` and `/ipfs/` from `0x0920`.

`0x0930` stays `transport-filecoin-piece-http` and is not the private signal. `0x0922` is unassigned in the multicodec table. Presence of `0x0922` means the provider has that piece at `/download/{pieceCid}`. There is no secure bit in ContextID.

### Serve / reconstruct

Replace "secure iff ContextID.Encrypted()" with:

1. Prefer Metadata: unmarshal `ipni.metadata`; secure if the secure protocol is present.
2. Else legacy: ContextID has `PDP_IPNI_FLAG_ENCRYPTED` (existing ads).

Same private-index branch as today.

### Announce path inputs

`PDPV0IPNITask` needs hash-space visibility (inject `CachedPieceReader` / `PieceInSpaces`, or a narrow interface). Decision order:

1. `inOpen` → public payload ad (`0x0920`, ContextID flags `0x01`).
2. `inACL` → private piece ad (`0x0922`, ContextID flags `0`). Retrieval is `/download`; the provider address stays the host root.
3. Both → the private ad on this run, then another run for the public ad. Either ContextID can be removed without removing the other.
4. Neither space → placement has not finished. Clear the claim, set `ipni_not_before`, and let the scheduler try again. Do not read data-set ACL.

Private-index chunking is not used for the ad. A private ad is the piece CID only. Indexing still uses `EverySecured` as its own unplaced fallback.

## Migration

| Concern | Approach |
| --- | --- |
| Existing ads with ENCRYPTED in ContextID | Serve still dual-reads. The IPNI task requeues a piece whose latest ad is `flags=0x03` and publishes one removal plus one replacement |
| ContextID identity change | New ads and the replacement omit the ENCRYPTED bit. The removal drops the old ContextID so the indexer does not keep both |
| Already-published secured ContextIDs (`flags=0x03`) | Removed, then republished under the payload-only ContextID with secure Metadata. Pieces are not re-evaluated later; they do not move between spaces |
| UI lookup | Piece info returns the latest non-removal ad for `piece_cid_v2` |
| PDP v1 / market paths | Out of scope for first change unless they gain acl-pieces semantics; only PDP v0 sets ENCRYPTED today |

## Implementation sketch (ordered)

1. **Types / codec**
   - Add secure Metadata protocol type + marshal helpers under `market/ipni/` (e.g. `types` or small `metadata` helper).
   - Helpers: `BuildPieceMetadata(transport Protocol, secure bool) ([]byte, error)` and `MetadataIsSecure([]byte) bool`.
   - Unit tests for round-trip alone and combined with `IpfsGatewayHttp`.

2. **Announce (`task_pdp_v0_ipni.go`)**
   - Inject space check.
   - Set announcements from hash-space membership once the piece is placed. A public piece publishes the payload index and `0x0920`. A private piece publishes the piece CID only, with metadata `0x0922`. Both use the provider host root. A piece in both spaces publishes both, under different ContextIDs.
   - An unplaced piece is not announced. The claim is released until `ipni_not_before`.
   - The public ContextID is `0x01 || piece CID`. The private ContextID is `0x00 || piece CID`. Neither sets ENCRYPTED.

3. **Serve (`serve-chunker.go`)**
   - Load `metadata` with `context_id` (or latest row fields already available).
   - `secure = MetadataIsSecure(md) || encryptedPieceContext(...)`.
   - Tests for Metadata-only, ContextID-only legacy, and neither.

4. **UI / tooling**
   - Fix piece-info IPNI ad lookup to not depend on ENCRYPTED ContextID variants.
   - Surface secure from Metadata when displaying ad details if useful.

5. **Legacy private ads**
   - Requeue piecerefs whose latest ad has context flags `0x03`.
   - Publish one removal of that ContextID and one replacement (piece context, piece-CID entry, metadata `0x0922`). The provider address stays the host root.
   - Keep reading `PDP_IPNI_FLAG_ENCRYPTED`; do not write it.

6. **Verification**
   - Unit: types, Metadata helpers, `encryptedPieceContext` dual-read.
   - Task-level: an acl-pieces piece produces one piece-CID entry, metadata `0x0922`, ContextID flags `0`, and the provider host root. A public piece keeps `0x0920`, the payload index, ContextID flags `0x01`, and the same host root. A piece in both spaces produces both, and a removal of one ContextID leaves the other.
   - Serve reconstruct uses private index for both legacy and new forms.
   - No schema migration required (`ipni.metadata` / `context_id` already BYTEA).

## Non-goals

- Per-multihash / EntryChunk metadata (IPNI schema does not support it).
- Changing acl-pieces placement rules or FOC-Grant retrieval HTTP behavior.
- Requiring external indexers to interpret the secure protocol for correctness of Curio's own serve path (Curio reads its DB). Indexer-visible Metadata is still useful for clients that learn to parse it.

## Risks

- **Wrong secure source:** announcing before placement can disagree with the space Place eventually chooses. Wait for `PieceInSpaces` instead of reading data-set ACL.
- **ContextID fork:** public and private ads are supposed to be two ContextIDs. Publishing both kinds under one ContextID replaces the other instead of leaving it removable on its own.
- **Multicodec collision:** pick a clearly private/experimental code until upstreamed.
- **AnySecured vs EverySecured:** placement uses AnySecured. Indexing still uses EverySecured when a piece is unplaced. Announce does not. It waits until the piece is in a hash space. NULL acl is not resolved from chain on this path.

## Recommended first PR scope

Minimal vertical slice for PDP v0 only:

1. Secure Metadata protocol + helpers + tests.
2. Announce writes a private piece ad for acl-pieces after placement, and waits when the piece is in neither space. ContextID drops ENCRYPTED.
3. Serve dual-reads Metadata and legacy ContextID.
4. Fix piece-info ContextID lookup gap if cheap in the same PR.

Leave republish/RM of legacy encrypted ContextIDs and multicodec upstreaming as follow-ups.
