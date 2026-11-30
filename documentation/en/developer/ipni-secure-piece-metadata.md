---
description: Plan to move the PDP IPNI secure flag from ContextID into per-piece Advertisement Metadata for acl-pieces.
---

# Plan: IPNI secure flag as per-piece Metadata

Status: implemented on this branch.

Shipped here:
- `market/ipni/types`: `PieceSecure` Metadata protocol (`0x3F0001`), `BuildPieceMetadata`, `MetadataIsSecure`, `DecideIPNISecure`, `PieceAdIsPrivate`
- PDP v0 announce: secure Metadata from `acl-pieces` (ACL fallback when unplaced); ContextID no longer sets `ENCRYPTED`
- Serve-chunker: dual-read Metadata then legacy ContextID
- Piece info UI: lookup ads by `piece_cid_v2`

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

Because Curio already publishes **one ad per piece**, Advertisement.Metadata is effectively **per-piece metadata**. That is the mechanism to use; EntryChunk has no per-multihash metadata field.

## Target design

### Secure definition (product)

A piece is secure for IPNI Metadata when it is present in **`acl-pieces`**.

Fallback when not yet placed (mirroring indexing): if neither space has it, treat as secure when ACL links imply restricted placement (`AnySecured` / resolved ACL). Prefer space membership once Place has run.

### ContextID (new ads)

- Keep piece identity + payload bit only: `Flags = PDP_IPNI_FLAG_PAYLOAD` (or `0` for piece-only ads).
- Do **not** set `PDP_IPNI_FLAG_ENCRYPTED` on new advertisements.
- Keep `PdpIpniContext.Encrypted()` for dual-read of legacy ads.

### Metadata (new ads)

Compose Metadata as a protocol list via `metadata.Default.New(...)` (or a Curio `MetadataContext` with an extra protocol), not a lone `IpfsGatewayHttp{}.MarshalBinary()`.

Always include the transport protocol already used today:

- Payload ads: `IpfsGatewayHttp`
- Piece ads (if/when PDP v0 announces them): `FilecoinPieceHttp`

When secure, also include a **secure / ACL retrieval protocol**:

- Option A (recommended for first cut): Curio-local protocol registered with `WithProtocol`, empty or minimal payload, presence means secure.
- Option B: `metadata.Unknown` with a chosen multicodec code and optional payload.
- Option C (later): upstream a named protocol into `go-libipni` / multicodec table once the wire format is stable.

Open decision: allocate / reserve a multicodec code (private range vs proposed public code). Presence-only is enough for Curio's serve path; payload can stay empty initially.

### Serve / reconstruct

Replace "secure iff ContextID.Encrypted()" with:

1. Prefer Metadata: unmarshal `ipni.metadata`; secure if the secure protocol is present.
2. Else legacy: ContextID has `PDP_IPNI_FLAG_ENCRYPTED` (existing ads).

Same private-index branch as today.

### Announce path inputs

`PDPV0IPNITask` needs hash-space visibility (inject `CachedPieceReader` / `PieceInSpaces`, or a narrow interface). Decision order:

1. `inACL` from `PieceInSpaces` → secure Metadata.
2. Else if unplaced → ACL resolve path (current logic) → secure Metadata.
3. Else public Metadata only.

Private vs public hash-range selection for chunking follows the same secure boolean.

## Migration

| Concern | Approach |
| --- | --- |
| Existing ads with ENCRYPTED in ContextID | Dual-read forever-or-until-republish; do not require immediate RM |
| ContextID identity change | New ads omit ENCRYPTED bit → ContextID matches non-encrypted payload ContextID for the same piece. Spec: same ContextID + new Metadata updates indexed metadata. Avoid publishing a second ContextID family for the same piece |
| Already-published secured ContextIDs (`flags=0x03`) | Distinct ContextID from public (`0x01`). Optional follow-up: RM old encrypted ContextID and republish under payload-only ContextID + secure Metadata so indexer state converges |
| UI lookup | `web/api/webrpc/market_common.go` searches ContextIDs with flags `0` and `PAYLOAD` only, so encrypted ads are missed today. After the move, payload-only ContextID is findable; until then, also search Metadata / ENCRYPTED ContextIDs |
| PDP v1 / market paths | Out of scope for first change unless they gain acl-pieces semantics; only PDP v0 sets ENCRYPTED today |

## Implementation sketch (ordered)

1. **Types / codec**
   - Add secure Metadata protocol type + marshal helpers under `market/ipni/` (e.g. `types` or small `metadata` helper).
   - Helpers: `BuildPieceMetadata(transport Protocol, secure bool) ([]byte, error)` and `MetadataIsSecure([]byte) bool`.
   - Unit tests for round-trip alone and combined with `IpfsGatewayHttp`.

2. **Announce (`task_pdp_v0_ipni.go`)**
   - Inject space check.
   - Set secure from acl-pieces (+ unplaced ACL fallback).
   - Build Metadata via helper; ContextID without ENCRYPTED.
   - Keep private index selection keyed off the same secure bool.

3. **Serve (`serve-chunker.go`)**
   - Load `metadata` with `context_id` (or latest row fields already available).
   - `secure = MetadataIsSecure(md) || encryptedPieceContext(...)`.
   - Tests for Metadata-only, ContextID-only legacy, and neither.

4. **UI / tooling**
   - Fix piece-info IPNI ad lookup to not depend on ENCRYPTED ContextID variants.
   - Surface secure from Metadata when displaying ad details if useful.

5. **Optional cleanup**
   - Republish / RM path to retire legacy encrypted ContextIDs.
   - Deprecate writing `PDP_IPNI_FLAG_ENCRYPTED`; keep read support.

6. **Verification**
   - Unit: types, Metadata helpers, `encryptedPieceContext` dual-read.
   - Task-level: announce with acl-pieces piece produces Metadata secure bit and ContextID without ENCRYPTED; public piece unchanged transport Metadata.
   - Serve reconstruct uses private index for both legacy and new forms.
   - No schema migration required (`ipni.metadata` / `context_id` already BYTEA).

## Non-goals

- Per-multihash / EntryChunk metadata (IPNI schema does not support it).
- Changing acl-pieces placement rules or FOC-Grant retrieval HTTP behavior.
- Requiring external indexers to interpret the secure protocol for correctness of Curio's own serve path (Curio reads its DB). Indexer-visible Metadata is still useful for clients that learn to parse it.

## Risks

- **Wrong secure source:** tying Metadata only to dataset ACL while product intent is acl-pieces can disagree for mixed or mid-placement pieces. Prefer `PieceInSpaces`.
- **ContextID fork:** publishing new Metadata under a new ContextID without RM leaves dual indexer records. Prefer stable payload-only ContextID + Metadata update semantics.
- **Multicodec collision:** pick a clearly private/experimental code until upstreamed.
- **AnySecured vs EverySecured:** placement/IPNI historically use AnySecured; indexing private skip uses EverySecured when unplaced. Document which boolean the announce fallback uses (recommend AnySecured to match Place).

## Recommended first PR scope

Minimal vertical slice for PDP v0 only:

1. Secure Metadata protocol + helpers + tests.
2. Announce writes Metadata secure for acl-pieces (ACL fallback when unplaced); ContextID drops ENCRYPTED.
3. Serve dual-reads Metadata and legacy ContextID.
4. Fix piece-info ContextID lookup gap if cheap in the same PR.

Leave republish/RM of legacy encrypted ContextIDs and multicodec upstreaming as follow-ups.
