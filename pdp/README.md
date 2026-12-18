# PDP Service API Documentation

## Base URL

All endpoints are rooted at `/pdp`.

---

## Endpoints Summary

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/pdp/ping` | Health check with JWT validation |
| POST | `/pdp/piece` | Initiate a piece upload (by pieceCid V2) |
| PUT | `/pdp/piece/upload/{uploadUUID}` | Upload piece data (classic) |
| GET | `/pdp/piece/` | Find a piece by pieceCid query param |
| GET | `/pdp/piece/{pieceCid}/status` | Get piece indexing/IPNI status |
| POST | `/pdp/piece/{pieceCid}/inclusion-proofs` | Get Merkle inclusion proofs for an authorized MSP |
| POST | `/pdp/piece/uploads` | Create a streaming upload session |
| PUT | `/pdp/piece/uploads/{uploadUUID}` | Stream piece data chunks |
| POST | `/pdp/piece/uploads/{uploadUUID}` | Finalize a streaming upload |
| POST | `/pdp/data-sets` | Create a new data set |
| POST | `/pdp/data-sets/create-and-add` | Create a data set and add pieces atomically |
| GET | `/pdp/data-sets/created/{txHash}` | Check data set creation status |
| GET | `/pdp/data-sets/{dataSetId}` | Get data set details |
| POST | `/pdp/data-sets/{dataSetId}/terminate` | Terminate data set |
| GET | `/pdp/data-sets/{dataSetId}/terminate` | Get data set termination status |
| POST | `/pdp/data-sets/{dataSetId}/pieces` | Add pieces to a data set |
| GET | `/pdp/data-sets/{dataSetId}/pieces/added/{txHash}` | Get piece addition status |
| GET | `/pdp/data-sets/{dataSetId}/pieces/{pieceId}` | Get piece details |
| DELETE | `/pdp/data-sets/{dataSetId}/pieces/{pieceId}` | Schedule piece deletion |
| POST | `/pdp/piece/pull` | Pull pieces from other SPs |

---

## Endpoints

### 1. Ping

- **Endpoint:** `GET /pdp/ping`
- **Description:** A simple endpoint to verify that the service is reachable and the JWT token is valid.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.

#### Response

- **Status Code:** `200 OK`

---

### 2. Upload a Piece

PDPv0 accepts pieces up to **64 GiB padded**, which allows at most **68,182,605,824 raw bytes (63.5 GiB)**. This limit applies to classic uploads, streaming uploads, and pulls, and includes CAR framing when uploading a CAR file. A 64 GiB raw payload exceeds the limit after padding.

The HTTP server defaults to a two-hour request read timeout, configurable through `HTTP.ReadTimeout`, and a write timeout of two hours plus one minute. Abandoned active upload claims are cleaned up after three hours. Reverse proxies must allow the same request size and duration.

Pull downloads have a two-hour timeout per attempt and a six-hour item budget, checked at scheduling boundaries. Downloads with no progress for two minutes are cancelled.

#### 2.1. Initiate Upload

- **Endpoint:** `POST /pdp/piece`
- **Description:** Initiate the process of uploading a piece using its Piece CID (CommP v2 format). If the piece already exists on the server, the server responds with `200 OK` and the piece CID.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Request Body:**

```json
{
  "pieceCid": "<CommP-v2-CID>"
}
```

- **Fields:**
    - `pieceCid`: The Piece CID in CommP **v2** format (CIDv1 with `fil-commitment-unsealed` codec and raw size encoded). This uniquely identifies the piece and encodes size information.

#### Responses

1. **Piece Already Exists**

    - **Status Code:** `200 OK`
    - **Response Body:**

      ```json
      {
        "pieceCid": "<piece-CID-v2>"
      }
      ```

2. **Piece Does Not Exist (Upload Required)**

    - **Status Code:** `201 Created`
    - **Headers:**
        - `Location`: The URL where the piece data can be uploaded via `PUT` (e.g., `/pdp/piece/upload/{uploadUUID}`).

#### Errors

- `400 Bad Request`: Invalid pieceCid format or piece size below the minimum allowed size.
- `413 Payload Too Large`: Piece size exceeds the maximum allowed size.
- `401 Unauthorized`: Missing or invalid JWT token.

---

#### 2.2. Upload Piece Data (Classic)

- **Endpoint:** `PUT /pdp/piece/upload/{uploadUUID}`
- **Description:** Upload the actual bytes of the piece to the server using the provided `uploadUUID` from the `Location` header of `POST /pdp/piece`.
- **URL Parameters:**
    - `uploadUUID`: The UUID provided in the `Location` header from the previous `POST /pdp/piece` request.
- **Request Body:** The raw bytes of the piece data.
- **Headers:**
    - `Content-Length`: The size of the piece.
    - `Content-Type`: `application/octet-stream`.

#### Response

- **Status Code:** `204 No Content`

#### Errors

- `400 Bad Request`: Piece size does not match the expected size or computed hash does not match the expected hash.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: The provided `uploadUUID` is not found.
- `409 Conflict`: Data has already been uploaded for this `uploadUUID`.
- `413 Payload Too Large`: Piece data exceeds the maximum allowed size.

---

#### 2.3. Find a Piece

- **Endpoint:** `GET /pdp/piece/`
- **Description:** Look up whether a piece exists on the server by its pieceCid.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Query Parameters:**
    - `pieceCid`: The Piece CID (must be v2 format) to look up.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "pieceCid": "<piece-CID-v2>"
}
```

#### Errors

- `400 Bad Request`: Invalid or missing `pieceCid` query parameter.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Piece not found.

---

#### 2.4. Get Piece Status

- **Endpoint:** `GET /pdp/piece/{pieceCid}/status`
- **Description:** Retrieve the indexing and IPNI advertisement status for a piece.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `pieceCid`: The Piece CID (v1 or v2) to check.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "pieceCid": "<piece-CID-v2>",
  "status": "<status>",
  "indexed": <boolean>,
  "indexedAt": "<RFC3339-timestamp-or-omitted>",
  "adCreated": <boolean>,
  "adCreatedAt": "<RFC3339-timestamp-or-omitted>",
  "adCid": "<ad-CID-or-omitted>",
  "advertised": <boolean>,
  "advertisedAt": "<RFC3339-timestamp-or-omitted>",
  "synced": <boolean>,
  "syncedAt": "<RFC3339-timestamp-or-omitted>"
}
```

- **Fields:**
    - `pieceCid`: The Piece CID in v2 format.
    - `status`: Overall status string. One of:
        - `"pending"` – Not yet locally indexed.
        - `"indexing"` – Local CAR indexing task is in progress.
        - `"creating_ad"` – IPNI advertisement is being created.
        - `"announced"` – The advertisement row exists, the terminal status. Not a guarantee it's been broadcast (see `advertised`) or indexed externally (see `synced`).
    - `indexed`: Whether the piece has been indexed locally and is ready for IPNI.
    - `indexedAt`: Timestamp when local CAR indexing completed (omitted if not yet indexed).
    - `adCreated`: Whether an IPNI advertisement has been created for this piece.
    - `adCreatedAt`: Timestamp the advertisement was created (omitted if not yet created).
    - `adCid`: This piece's advertisement CID, once created. Callers who want to double-check independently can query an IPNI instance directly (e.g., `GET https://cid.contact/sync/status/ad/{adCid}`).
    - `advertised`: Whether the provider has sent an HTTP announce covering this ad.
    - `advertisedAt`: `adCreatedAt` plus the announce publish interval - a fixed estimate, not the provider's raw last-announce time, so it doesn't drift on later calls as the provider announces newer ads.
    - `synced`: Whether an IPNI instance has confirmed it fully processed this ad, per an in-memory (not persisted) cache checked on demand. A cache miss triggers a background check against the configured IPNI instance and returns `false` for this call - a later call for the same piece will see the result once that check completes. `true` is a confirmed signal - callers can act on it right away. `false` is inconclusive rather than proof the ad isn't indexed: it can also show up on the first call after a Curio restart (cache cleared) or if a later call catches an IPNI instance resync, without the ad actually losing its indexed state - poll again if that matters for your workflow.
    - `syncedAt`: When `synced` becomes true, this stores the IPNI instance's reported processing time.

#### Errors

- `400 Bad Request`: Invalid or missing `pieceCid`.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Piece not found or does not belong to this service.

---

#### 2.5. Get Piece Inclusion Proofs

- **Endpoint:** `POST /pdp/piece/{pieceCid}/inclusion-proofs`
- **Description:** Return Merkle inclusion proofs for leaves of a piece, against the piece commitment in its CID. The piece does not have to be in a data set.
- **Authentication:** Send an [MSP credential](#msp-credentials) over HTTPS with `op` set to `witness.read` and `pieceCid` set to the requested PieceCIDv2. This is required even for public pieces.
- **Restricted pieces:** The operator must also grant the MSP access to restricted pieces. This permission covers all restricted pieces at this provider without a separate `FOC-Grant` and applies only to inclusion proofs.
- **URL Parameters:**
    - `pieceCid`: The Piece CID in v2 format.
- **Request Body:**

```json
{
  "leafIndices": [<leaf-index>, ...]
}
```

- **Fields:**
    - `leafIndices`: 1 to 64 distinct indices of 32-byte leaves in the piece's padded (Fr32) tree. A piece of padded size `P` has `P / 32` leaves.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "witnesses": [
    {
      "leafIndex": <leaf-index>,
      "leaf": "0x<64-hex-digits>",
      "siblings": ["0x<64-hex-digits>", ...]
    }
  ]
}
```

- **Fields:**
    - `witnesses`: One entry per requested index, in request order.
    - `siblings`: The sibling at each level from the leaf up, excluding the root. A tree of `2^h` leaves has `h` siblings.

#### Errors

The errors below are JSON with a `code` and a `message`.

- `400 Bad Request` (`invalid_request`): Invalid request body, `pieceCid` is not a v2 Piece CID, or `leafIndices` is empty, has more than 64 entries, repeats an index, or has an index outside the piece.
- `401 Unauthorized` (`unauthenticated`): Missing or invalid MSP credential.
- `403 Forbidden` (`forbidden`): The MSP lacks permission to request inclusion proofs.
- `404 Not Found` (`not_found`): The piece is missing or unavailable to this MSP.
- `413 Payload Too Large` (`invalid_request`): The request body is larger than 4 KiB.
- `429 Too Many Requests` (`too_many_requests`): Too many inclusion-proof requests are in progress.
- `451 Unavailable For Legal Reasons` (`blocked`): The piece is on the denylist.
- `503 Service Unavailable` (`auth_unavailable`): The provider cannot verify MSP credentials.
- `503 Service Unavailable` (`witness_not_ready`): Inclusion proofs for a piece larger than 32 MiB (padded) are not ready yet. Retry later.
- `503 Service Unavailable` (`denylist_not_ready`): The denylist is not loaded yet. Retry later.
- `503 Service Unavailable` (`read_failed`): The proofs could not be generated.

---

### 3. Streaming Upload

The streaming upload API provides a way to upload large pieces in a streaming fashion without needing to know the pieceCid upfront. The workflow is:

1. Create a streaming upload session → get `uploadUUID`.
2. Stream the data via `PUT`.
3. Finalize the upload with the pieceCid to link and validate.

> **Note:** Each streaming upload is limited to **68,182,605,824 raw bytes** (64 GiB padded). The server writes it once directly to piece storage while computing CommP on-the-fly.

#### 3.1. Create Streaming Upload Session

- **Endpoint:** `POST /pdp/piece/uploads`
- **Description:** Create a new streaming upload session and get an upload URL.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Request Body:** Empty.

#### Response

- **Status Code:** `201 Created`
- **Headers:**
    - `Location`: The URL for streaming data (e.g., `/pdp/piece/uploads/{uploadUUID}`).

#### Errors

- `401 Unauthorized`: Missing or invalid JWT token.

---

#### 3.2. Stream Piece Data

- **Endpoint:** `PUT /pdp/piece/uploads/{uploadUUID}`
- **Description:** Stream raw piece bytes to the server. The server computes the CommP hash incrementally.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `uploadUUID`: The UUID from the `Location` header of `POST /pdp/piece/uploads`.
- **Request Body:** Raw bytes of the piece data.

#### Response

- **Status Code:** `204 No Content`

#### Errors

- `400 Bad Request`: Invalid UUID.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Upload session not found.
- `409 Conflict`: The upload session or calculated piece is already being written.
- `413 Payload Too Large`: Data exceeds size limit.

---

#### 3.3. Finalize Streaming Upload

- **Endpoint:** `POST /pdp/piece/uploads/{uploadUUID}`
- **Description:** Finalize a streaming upload by providing the expected pieceCid. The server validates that the uploaded data matches the given pieceCid, then records the piece for use in data sets.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `uploadUUID`: The UUID from the upload session.
- **Request Body:**

```json
{
  "pieceCid": "<CommP-v2-CID>"
}
```

#### Response

- **Status Code:** `200 OK`

#### Errors

- `400 Bad Request`: Invalid pieceCid, size mismatch, or CID does not match the uploaded data.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Upload session not found.
- `409 Conflict`: The PUT has not completed final storage yet.

---

### 4. Upload Completion

Uploads complete synchronously. A `204 No Content` response from the known-CID PUT means the piece is stored and registered for PDP. For streaming uploads, the PUT stores the piece and a `200 OK` response from finalize registers it for PDP. The service does not send upload callback requests.

---

### 5. Create a Data Set

- **Endpoint:** `POST /pdp/data-sets`
- **Description:** Create a new data set. This submits an on-chain transaction via the PDPVerifier smart contract.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Request Body:**

```json
{
  "recordKeeper": "<Ethereum-address-of-record-keeper>",
  "extraData": "<optional-hex-encoded-extra-data>"
}
```

- **Fields:**
    - `recordKeeper`: The Ethereum address of the record keeper (required).
    - `extraData`: *(Optional)* Hex-encoded additional data to pass to the contract (max 4096 bytes decoded). Can include IPFS indexing metadata.

#### Response

- **Status Code:** `201 Created`
- **Headers:**
    - `Location`: The URL to check the status of the data set creation (e.g., `/pdp/data-sets/created/{txHash}`).

#### Errors

- `400 Bad Request`: Missing or invalid `recordKeeper` address, or `extraData` exceeds size limit.
- `401 Unauthorized`: Missing or invalid JWT token.
- `403 Forbidden`: `recordKeeper` address not allowed for this service.
- `500 Internal Server Error`: Failed to process the request.

---

### 6. Create a Data Set and Add Pieces (Atomic)

- **Endpoint:** `POST /pdp/data-sets/create-and-add`
- **Description:** Create a new data set and add pieces to it in a single on-chain transaction. This is the preferred approach when you already have the pieces stored.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Request Body:**

```json
{
  "recordKeeper": "<Ethereum-address-of-record-keeper>",
  "pieces": [
    {
      "pieceCid": "<pieceCID>",
      "subPieces": [
        { "subPieceCid": "<subpieceCID1>" },
        { "subPieceCid": "<subpieceCID2>" }
      ]
    }
  ],
  "extraData": "<optional-hex-encoded-extra-data>"
}
```

- **Fields:**
    - `recordKeeper`: The Ethereum address of the record keeper (required).
    - `pieces`: An array of piece entries (same format as `POST /pdp/data-sets/{dataSetId}/pieces`). The packed Filecoin message must stay under 64 KiB (Lotus `MaxMessageSize`); oversized batches are rejected with `400 Bad Request`.
    - `extraData`: *(Optional)* Hex-encoded additional data. If it contains `withIPFSIndexing` metadata, pieces will be marked for IPFS indexing.

#### Response

- **Status Code:** `201 Created`
- **Headers:**
    - `Location`: The URL to check the status of the data set creation (e.g., `/pdp/data-sets/created/{txHash}`).

#### Errors

- `400 Bad Request`: Invalid request body, validation errors, or a batch that exceeds the Filecoin 64 KiB message limit.
- `401 Unauthorized`: Missing or invalid JWT token.
- `403 Forbidden`: `recordKeeper` address not allowed for this service.
- `500 Internal Server Error`: Failed to process the request.

---

### 7. Check Data Set Creation Status

- **Endpoint:** `GET /pdp/data-sets/created/{txHash}`
- **Description:** Retrieve the status of a data set creation (or create-and-add) transaction.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `txHash`: The transaction hash returned in the `Location` header when creating the data set.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "createMessageHash": "<transaction-hash>",
  "dataSetCreated": <boolean>,
  "service": "<service-name>",
  "txStatus": "<transaction-status>",
  "ok": <null-or-boolean>,
  "dataSetId": <data-set-id-or-omitted>,
  "confirmedTxHash": "<included-transaction-hash-or-omitted>"
}
```

- **Fields:**
    - `createMessageHash`: The original transaction hash used to create the data set (Location / wait key). May differ from the hash that lands on chain if Curio replaces the send by fee.
    - `dataSetCreated`: Whether the data set has been created (`true` or `false`).
    - `service`: The service name.
    - `txStatus`: The transaction status (`"pending"`, `"confirmed"`, etc.).
    - `ok`: `true` if the transaction was successful, `false` if it failed, or `null` if pending.
    - `dataSetId`: The ID of the created data set (only present when `dataSetCreated` is `true`).
    - `confirmedTxHash`: The hash included on chain (present once confirmed). Equals `createMessageHash` unless replace-by-fee produced a different transaction. For explorers and receipt lookups use `confirmedTxHash ?? createMessageHash`.

#### Errors

- `400 Bad Request`: Missing or invalid `txHash`.
- `401 Unauthorized`: Missing or invalid JWT token, or service label mismatch.
- `404 Not Found`: Data set creation not found for the given `txHash`.

---

### 8. Get Data Set Details

- **Endpoint:** `GET /pdp/data-sets/{dataSetId}`
- **Description:** Retrieve the details of a data set, including its pieces and the next challenge epoch.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "id": <dataSetId>,
  "nextChallengeEpoch": <epoch-number>,
  "pieces": [
    {
      "pieceId": <pieceId>,
      "pieceCid": "<pieceCID-v2>",
      "subPieceCid": "<subpieceCID-v2>",
      "subPieceOffset": <subpieceOffset>
    }
  ]
}
```

- **Fields:**
    - `id`: The ID of the data set.
    - `nextChallengeEpoch`: The next epoch at which a proof of possession challenge must be answered. `0` means the data set has not yet been initialized on-chain.
    - `pieces`: An array of piece entries (excludes removed pieces by default).
        - `pieceId`: The ID of the piece.
        - `pieceCid`: The CID of the aggregate piece (v2 format).
        - `subPieceCid`: The CID of the sub-piece (v2 format).
        - `subPieceOffset`: The byte offset of the sub-piece within the aggregate piece.

#### Errors

- `400 Bad Request`: Missing or invalid `dataSetId`.
- `401 Unauthorized`: Missing or invalid JWT token, or data set does not belong to the service.
- `404 Not Found`: Data set not found.

---

### 9. Terminate a Data Set

- **Endpoint:** `POST /pdp/data-sets/{dataSetId}/terminate`
- **Description:** Terminate the specified data set and schedule for complete removal
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
- **Request Body:**

```json
{
  "extraData": "<hex-data>"
}
```
- **Fields:**
    - `extraData`: hex data carrying a client signature authorizing the data set termination


#### Constraints and Requirements
- **Client Authorization:** A signature in the extra data must be from the data set payer as recorded in the filecoin warm storage services contract.  The signature must be over the correct data authorizing termination.


#### Response

- **Status Code:** `202 ACCEPTED`

#### Errors
- `400 Bad Request`: Invalid request body, missing fields, invalid extraData format, missing or empty extra data
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Data set not found, or already deleted on chain
- `409 Conflict`: Termination already in progress or complete
  - **Response Body:**
    ```json
    {
      "code": <0-or-1>,
      "message": <string>,
      "serviceTerminationEpoch": <chain-epoch>
    }
    ```
  - **Fields:** 
    - `code`: 0|1, 0 for termination already and completed and 1 for termination queued 
    - `message`: message describing the code in more detail
    - `serviceTerminationEpoch`: The epoch the service was terminated at

- `500 Internal Server Error`: Failed to process the request.

---

### 10. Check Data Set Termination Status

- **Endpoint:** `GET /pdp/data-sets/{dataSetId}/terminate`
- **Description:** Return the status of the ongoing dataset termination process
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
  
#### Response
- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "terminationTxHash": "<transaction-hash-or-empty-string>",
  "confirmedTxHash": "<included-transaction-hash-or-omitted>",
  "fwssTerminated": <true-or-omitted>,
  "serviceTerminationEpoch": <epoch-number-or-omitted>
}
```
- **Fields:** 
  - `terminationTxHash`: original termination transaction hash (wait key). Empty if unsent. May differ from the hash that lands on chain if Curio replaces the send by fee.
  - `confirmedTxHash`: The hash included on chain (present once confirmed). Equals `terminationTxHash` unless replace-by-fee produced a different transaction. For explorers and receipt lookups use `confirmedTxHash ?? terminationTxHash`.
  - `fwssTerminated`: true when service termination complete, otherwise omitted
  - `serviceTerminationEpoch`: epoch of termination if termination complete, otherwise omitted

#### Errors

- `400 Bad Request`: Missing or invalid data set ID
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Termination for data set not found
- `500 Internal Server Error`: Failed to process the request.
---

### 11. Add Pieces to a Data Set

- **Endpoint:** `POST /pdp/data-sets/{dataSetId}/pieces`
- **Description:** Add pieces to a data set by submitting an on-chain transaction.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
- **Request Body:**

```json
{
  "pieces": [
    {
      "pieceCid": "<pieceCID>",
      "subPieces": [
        {
          "subPieceCid": "<subpieceCID1>"
        },
        {
          "subPieceCid": "<subpieceCID2>"
        }
      ]
    }
  ],
  "extraData": "<optional-hex-data>"
}
```

- **Fields:**
    - `pieces`: An array of piece entries.
        - Each piece entry contains:
            - `pieceCid`: The aggregate piece CID (must be v2 format).
            - `subPieces`: An array of subPiece entries.
                - Each subPiece entry contains:
                    - `subPieceCid`: The CID of the subPiece (v1 or v2). Must be previously uploaded.
    - `extraData`: (Optional) Additional hex-encoded data for the transaction.

#### Constraints and Requirements

- **Batch Size:** The packed Filecoin message must stay under 64 KiB (Lotus `MaxMessageSize`). The number of pieces that fit depends on piece metadata; oversized batches are rejected with `400 Bad Request`.
- **SubPieces Ordering:** The `subPieces` must be provided in order **from largest to smallest size** (by padded size). This ensures correct Merkle tree computation.
- **SubPieces Ownership:** All subPieces must belong to the service making the request and have been previously uploaded.
- **SubPiece Sizes:** Each subPiece size must be at least 128 bytes.
- **Piece CID Verification:** The server computes the piece CID from the provided subPieces using `GenerateUnsealedCID` and verifies it matches the provided `pieceCid`.
- **Data Set Status:** The data set must not have an unrecoverable proving failure.

#### Response

- **Status Code:** `201 Created`
- **Headers:**
    - `Location`: URL to poll for addition status (e.g., `/pdp/data-sets/{dataSetId}/pieces/added/{txHash}`).

#### Errors

- `400 Bad Request`: Invalid request body, missing fields, validation errors, Filecoin 64 KiB message limit exceeded, subPieces not ordered correctly, or raw size mismatch.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Data set not found or subPieces not found.
- `409 Conflict`: Data set has been terminated due to unrecoverable proving failure.
- `500 Internal Server Error`: Failed to process the request.

---

### 12. Get Piece Addition Status

- **Endpoint:** `GET /pdp/data-sets/{dataSetId}/pieces/added/{txHash}`
- **Description:** Retrieve the status of a piece addition transaction.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
    - `txHash`: The transaction hash returned in the `Location` header from `POST /pdp/data-sets/{dataSetId}/pieces`.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "txHash": "<transaction-hash>",
  "txStatus": "<transaction-status>",
  "dataSetId": <dataSetId>,
  "pieceCount": <number-of-unique-pieces>,
  "addMessageOk": <null-or-boolean>,
  "piecesAdded": <boolean>,
  "confirmedPieceIds": [<pieceId>, ...],
  "confirmedTxHash": "<included-transaction-hash-or-omitted>"
}
```

- **Fields:**
    - `txHash`: The original transaction hash (Location / wait key). May differ from the hash that lands on chain if Curio replaces the send by fee.
    - `txStatus`: The transaction status (`"pending"`, `"confirmed"`, etc.).
    - `dataSetId`: The ID of the data set.
    - `pieceCount`: Number of unique pieces in this transaction.
    - `addMessageOk`: `true` if on-chain transaction succeeded, `false` if failed, `null` if pending.
    - `piecesAdded`: Whether the pieces have been fully processed and recorded.
    - `confirmedPieceIds`: Array of assigned piece IDs (only present when confirmed and successful).
    - `confirmedTxHash`: The hash included on chain (present once confirmed). Equals `txHash` unless replace-by-fee produced a different transaction. For explorers and receipt lookups use `confirmedTxHash ?? txHash`.

#### Errors

- `400 Bad Request`: Invalid parameters.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Data set not found, or piece addition not found for given transaction.

---

### 13. Get Piece Details

- **Endpoint:** `GET /pdp/data-sets/{dataSetId}/pieces/{pieceId}`
- **Description:** Retrieve the details of a specific piece in a data set, including its sub-pieces.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
    - `pieceId`: The ID of the piece.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "pieceId": <pieceId>,
  "pieceCid": "<pieceCID>",
  "subPieces": [
    {
      "subPieceCid": "<subPieceCID>",
      "subPieceOffset": <offset>
    }
  ]
}
```

- **Fields:**
    - `pieceId`: The ID of the piece.
    - `pieceCid`: The CID of the aggregate piece.
    - `subPieces`: Ordered list of sub-pieces (by offset).
        - `subPieceCid`: The CID of the sub-piece.
        - `subPieceOffset`: The byte offset of the sub-piece.

#### Errors

- `400 Bad Request`: Invalid request.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Data set or piece not found.

---

### 14. Delete a Piece from a Data Set

- **Endpoint:** `DELETE /pdp/data-sets/{dataSetId}/pieces/{pieceId}`
- **Description:** Schedule a piece for deletion from a data set by submitting an on-chain `schedulePieceDeletions` transaction to the PDPVerifier contract. Deletion is asynchronous.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **URL Parameters:**
    - `dataSetId`: The ID of the data set.
    - `pieceId`: The ID of the piece. Used when no `pieceIds` array is supplied in the request body (see below).
- **Request Body:** *(Optional)*

```json
{
  "extraData": "<optional-hex-encoded-extra-data>",
  "pieceIds": [0, 1, 2]
}
```

- **Fields:**
    - `extraData`: *(Optional)* Hex-encoded additional data for the contract call (max 256 bytes decoded).
    - `pieceIds`: *(Optional)* Array of piece IDs to delete in a single batched, on-chain `schedulePieceDeletions` call. When this array is present and non-empty, it **overrides** the `pieceId` from the URL — every ID in the array is scheduled for deletion and the URL `pieceId` is ignored. When the array is omitted or empty, only the URL `pieceId` is deleted. Duplicate IDs are removed before processing.

> **Note:** All requested pieces must belong to the data set. If any one of them is not found, the entire request fails with `404 Not Found` and no deletion is scheduled.

#### Response

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "txHash": "<transaction-hash>"
}
```

- **Fields:**
    - `txHash`: The hash of the on-chain `schedulePieceDeletions` transaction.

#### Errors

- `400 Bad Request`: Invalid request, `extraData` exceeds size limit, or a piece ID is out of range.
- `401 Unauthorized`: Missing or invalid JWT token.
- `404 Not Found`: Data set not found, or one or more of the requested pieces not found ("One or more piece not found").
- `500 Internal Server Error`: Failed to send on-chain transaction.

---

### 15. Pull Piece from Another SP

- **Endpoint:** `POST /pdp/piece/pull`
- **Description:** Request that the PDP service pull a piece from another storage provider or a remote URL. If pieces are successfully downloaded, they can later be added to a dataset via the contract. This request is idempotent when calling with the same `extraData`, `dataSetId`, and `recordKeeper`.
- **Authentication:** Requires a valid JWT token in the `Authorization` header.
- **Request Body:**

```json
{
  "extraData": "<hex-encoded-string-for-auth>",
  "dataSetId": 123,
  "recordKeeper": "<Ethereum-address-of-record-keeper>",
  "pieces": [
    {
      "pieceCid": "<CommP-v2-CID>",
      "sourceUrls": [
        "https://example.com/piece/bafy...",
        "https://backup.example.com/piece/bafy..."
      ]
    }
  ]
}
```

- **Fields:**
    - `extraData`: *(Required)* Hex-encoded bytes that will be validated against the PDPVerifier contract via `eth_call`. Used for authorization and idempotency.
    - `dataSetId`: *(Optional)* The target dataset ID. If omitted or `0`, validation simulates creating a new dataset.
    - `recordKeeper`: *(Required if dataSetId is 0 or omitted)* The contract address that will receive callbacks.
    - `pieces`: *(Required)* At least one entry. Each entry needs `pieceCid` and at least one of `sourceUrl` or `sourceUrls`. Repeated `pieceCid` entries and repeated URLs for one piece are rejected. Each URL is stored as its own pull item and tried in that order. Status is reported once per piece. The eventual `addPieces` Filecoin message must stay under 64 KiB; oversized batches are rejected with `400 Bad Request`.
        - `pieceCid`: *(Required)* The piece CID in CommP v2 format.
        - `sourceUrls`: *(Optional)* HTTPS URLs for that piece, tried in order.
        - `sourceUrl`: *(Optional)* Legacy single HTTPS URL. When `sourceUrls` is also set, `sourceUrl` is tried first.

#### Response

Returns JSON with an overall status and per-piece status:

- **Status Code:** `200 OK`
- **Response Body:**

```json
{
  "status": "inProgress",
  "pieces": [
    {
      "pieceCid": "<piece-CID-v2>",
      "status": "complete"
    },
    {
      "pieceCid": "<piece-CID-v2>",
      "status": "inProgress"
    }
  ]
}
```

- **Status Values:**
    - `"pending"`: Piece is queued but download hasn't started.
    - `"inProgress"`: Download task is actively running.
    - `"retrying"`: Download task is running after one or more failures.
    - `"complete"`: Piece successfully downloaded and verified.
    - `"failed"`: Piece permanently failed after exhausting retries.

#### Errors

- `400 Bad Request`: Validation error, missing parameters, Filecoin 64 KiB message limit exceeded, invalid pieceCid format, or invalid source URL.
- `401 Unauthorized`: Missing or invalid JWT token.
- `403 Forbidden`: `recordKeeper` is not allowed.
- `500 Internal Server Error`: Failed to query or store pull task.

---

## Authentication

Inclusion proof requests use [MSP credentials](#msp-credentials). For endpoints that require a service JWT, send the token in the `Authorization` header.

```
Authorization: Bearer <JWT-token>
```

### Token Contents

The JWT token should be signed using **ECDSA** (`ES256`) or **EdDSA** (`Ed25519`) and contain the following claim:

- `service_name`: The name of the service (string). This acts as the service identifier.

### Token Verification Process

The server verifies the JWT token as follows:

1. **Extracting the Token:**
    - The server reads the `Authorization` header and extracts the token following the `Bearer` prefix.

2. **Parsing and Validating the Token:**
    - The token is parsed and validated using `ES256` (ECDSA) or `Ed25519` (EdDSA) signing methods.
    - The `service_name` claim is extracted from the token.

3. **Retrieving the Public Key:**
    - The server queries the `pdp_services` table for the public key associated with the `service_name`.
    - **Note:** The PDP Service should provide the PDP provider (SP) with the `service_name` they should use and the corresponding public key.

4. **Verifying the Signature:**
    - The public key is used to verify the token's signature.
    - If verification succeeds and the token is valid (not expired), the request is authorized.

### Error Responses

- **Missing Authorization Header:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `missing Authorization header`

- **Invalid Token Format:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `invalid Authorization header format` or `empty token`

- **Invalid Signing Method:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `unexpected signing method`

- **Missing or Invalid Claims:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `invalid token claims` or `missing service_name claim`

- **Public Key Retrieval Failure:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `failed to retrieve public key for service_id <name>`

- **Signature Verification Failure:**
    - **Status Code:** `401 Unauthorized`
    - **Message:** `invalid token`

### MSP Credentials

Operators configure trusted managed service providers (MSPs) under "Trusted MSPs" on the PDP page. Each entry specifies the issuer, Ed25519 public keys, and permissions.

The MSP verifier expects a short-lived JWT in the `Authorization: Bearer <JWT>` header.

**Header**

- `alg`: `EdDSA`.
- `kid`: the ID of a key registered for the issuer.
- `crit` must be absent.

**Claims**

- `iss`: the MSP's issuer, as registered.
- `aud`: the public URL configured on the node serving PDP requests, as a single string with the scheme, host, and any explicit port but no path (for example, `https://sp.example.com:8443`). The management UI shows its own node's value, which may differ.
- `exp`: required Unix timestamp in seconds. Fractional seconds are discarded. The credential expires at `exp` + 30 seconds. For `witness.read`, `exp` may be at most 5 minutes 30 seconds ahead.
- `nbf`: optional start time in seconds since the Unix epoch. Fractional seconds are allowed. Curio accepts a credential up to 30 seconds before this time to allow for clock skew.
- `iat`: ignored.
- `op`: the operation. `witness.read` requests inclusion proofs.
- `pieceCid`: for `witness.read`, the requested PieceCIDv2 in lowercase, unpadded base32 with the `b` prefix, even if the URL uses another encoding.

A credential is also refused when the MSP is disabled, the key is revoked, or the operator has not granted the operation.

**Revocation**

The verifier checks the allowlist on each key lookup. Revoking or restoring a key, or disabling an MSP, takes effect on the next lookup on every node and persists across restarts.

A revoked key and its key ID cannot be registered again for the same MSP. Restoring the key means trusting it again, so previously issued credentials may become valid again.

---

## Piece CID Computation from SubPieces

When adding pieces to a data set using the `POST /pdp/data-sets/{dataSetId}/pieces` endpoint, the server performs validation and computation of the piece CID from the provided subPieces.

### Piece Computation Process

1. **Validating SubPieces:**
    - Ensure that all subPieces are owned by the requesting service.
    - The subPieces must have been previously uploaded and stored on the server.

2. **Ordering SubPieces:**
    - **Important:** SubPieces must be ordered from **largest to smallest padded size**.
    - This ordering ensures that no padding is required between the subPieces, aligning them correctly for piece computation.

3. **Piece Sizes and Alignment:**
    - Each subPiece corresponds to a data segment with a padded size that is a power of two (e.g., 128 bytes, 256 bytes, 512 bytes).
    - The concatenation of the subPieces must not require padding to align correctly.

4. **Computing the Piece CID:**
    - The server uses the `https://github.com/filecoin-project/go-commp-utils/v2 PieceAggregateCommp`  function to compute the piece CID from the subPieces.
    - This function emulates the computation performed in the Filecoin proofs implementation.
    - The process involves stacking the subPieces and combining them using a Merkle tree hash function.

5. **Validation of Computed Piece CID:**
    - The computed piece CID is compared with the `pieceCid` provided in the request.
    - The raw size encoded in the provided pieceCid (v2) must match the sum of all subPiece raw sizes.
    - If there is any mismatch, the request is rejected.

### Constraints and Requirements

- **SubPieces Ownership:** All subPiece CIDs must belong to the requesting service.
- **SubPieces Existence:** All subPiece CIDs must be valid and previously stored on the server.
- **Ordering of SubPieces:** Must be ordered from largest to smallest (descending padded size). No subPiece can be larger than the preceding one.
- **SubPiece Sizes:** Each subPiece padded size must be a power of two and at least 128 bytes.
- **Raw Size Consistency:** Sum of subPiece raw sizes must equal the raw size encoded in the aggregate `pieceCid` (v2).

### Error Responses

- **Invalid SubPiece Order:**
    - **Status Code:** `400 Bad Request`
    - **Message:** `subPieces must be in descending order of size, piece <N> <CID> is larger than prev subPiece <CID>`

- **SubPiece Not Found or Unauthorized:**
    - **Status Code:** `400 Bad Request`
    - **Message:** `subPiece CID <CID> not found or does not belong to service <name>`

- **Piece CID Mismatch:**
    - **Status Code:** `400 Bad Request`
    - **Message:** `provided PieceCid does not match generated PieceCid: <provided> != <generated>`

- **Raw Size Mismatch:**
    - **Status Code:** `400 Bad Request`
    - **Message:** `raw size mismatch: expected <N>, got <M>`

### Piece Computation Function

```go
func PieceAggregateCommp(proofType abi.RegisteredSealProof, pieceInfos []abi.PieceInfo) (cid.Cid, error)
```

Where:

- `pieceInfos` is a list of pieces (subPieces) with their padded sizes and CIDs.
- The function builds a CommP tree from the subPieces, combining them correctly according to their sizes and alignment.

---

## Data Models

### PieceCid V2 Format

The PDP API uses CommP **v2** CIDs in external-facing fields. A CommP v2 CID encodes both the commitment hash and the raw (unpadded) piece size:

- **Codec:** `fil-commitment-unsealed` (0xf101)
- **Multihash:** `sha2-256-trunc254-padded` with the raw size appended
- **Version:** CIDv1

This allows the recipient to know both the content hash and the raw size from the CID alone.

### PieceEntry

Represents a piece entry in a data set.

```json
{
  "pieceId": <pieceID>,
  "pieceCid": "<pieceCID-v2>",
  "subPieceCid": "<subPieceCID-v2>",
  "subPieceOffset": <subPieceOffset>
}
```

- **Fields:**
    - `pieceId`: The ID of the piece.
    - `pieceCid`: The CID of the aggregate piece (v2 format).
    - `subPieceCid`: The CID of the subPiece (v2 format).
    - `subPieceOffset`: The byte offset of the subPiece within the aggregate piece.

---

## Common Errors

- **400 Bad Request:** The request is invalid or missing required parameters.
- **401 Unauthorized:** Missing or invalid JWT token.
- **403 Forbidden:** The operation is not permitted (e.g., recordKeeper not whitelisted for public service).
- **404 Not Found:** The requested resource was not found.
- **409 Conflict:** The request could not be completed due to a conflict with the current state of the resource.
- **413 Payload Too Large:** The uploaded data exceeds the maximum allowed size.
- **500 Internal Server Error:** An unexpected error occurred on the server.
- **501 Not Implemented:** The endpoint exists in the routing but is not yet implemented.

Error responses typically include an error message in the response body.

---

## Example Usage

### Uploading a Piece (Classic)

1. **Initiate Upload:**

   **Request:**

   ```http
   POST /pdp/piece HTTP/1.1
   Host: example.com
   Authorization: Bearer <JWT-token>
   Content-Type: application/json

   {
     "pieceCid": "<CommP-v2-CID>"
   }
   ```

   **Possible Responses:**

    - **Piece Already Exists:**

      ```http
      HTTP/1.1 200 OK
      Content-Type: application/json
 
      {
        "pieceCid": "<piece-CID-v2>"
      }
      ```

    - **Upload Required:**

      ```http
      HTTP/1.1 201 Created
      Location: /pdp/piece/upload/{uploadUUID}
      ```

2. **Upload Piece Data:**

   **Request:**

   ```http
   PUT /pdp/piece/upload/{uploadUUID} HTTP/1.1
   Host: example.com
   Content-Type: application/octet-stream
   Content-Length: 12345

   <binary piece data>
   ```

   **Response:**

   ```http
   HTTP/1.1 204 No Content
   ```

### Uploading a Piece (Streaming)

1. **Create Upload Session:**

   ```http
   POST /pdp/piece/uploads HTTP/1.1
   Host: example.com
   Authorization: Bearer <JWT-token>

   HTTP/1.1 201 Created
   Location: /pdp/piece/uploads/{uploadUUID}
   ```

2. **Stream Data:**

   ```http
   PUT /pdp/piece/uploads/{uploadUUID} HTTP/1.1
   Host: example.com
   Authorization: Bearer <JWT-token>
   Content-Type: application/octet-stream

   <binary piece data>

   HTTP/1.1 204 No Content
   ```

3. **Finalize Upload:**

   ```http
   POST /pdp/piece/uploads/{uploadUUID} HTTP/1.1
   Host: example.com
   Authorization: Bearer <JWT-token>
   Content-Type: application/json

   {
     "pieceCid": "<CommP-v2-CID>"
   }

   HTTP/1.1 200 OK
   ```

### Creating a Data Set

**Request:**

```http
POST /pdp/data-sets HTTP/1.1
Host: example.com
Authorization: Bearer <JWT-token>
Content-Type: application/json

{
  "recordKeeper": "0x1234567890abcdef..."
}
```

**Response:**

```http
HTTP/1.1 201 Created
Location: /pdp/data-sets/created/0xabc123...
```

### Creating a Data Set and Adding Pieces (Atomic)

**Request:**

```http
POST /pdp/data-sets/create-and-add HTTP/1.1
Host: example.com
Authorization: Bearer <JWT-token>
Content-Type: application/json

{
  "recordKeeper": "0x1234567890abcdef...",
  "pieces": [
    {
      "pieceCid": "<pieceCID>",
      "subPieces": [
        { "subPieceCid": "<subPieceCID1>" },
        { "subPieceCid": "<subPieceCID2>" }
      ]
    }
  ]
}
```

**Response:**

```http
HTTP/1.1 201 Created
Location: /pdp/data-sets/created/0xabc123...
```

### Adding Pieces to a Data Set

**Request:**

```http
POST /pdp/data-sets/{dataSetId}/pieces HTTP/1.1
Host: example.com
Authorization: Bearer <JWT-token>
Content-Type: application/json

{
  "pieces": [
    {
      "pieceCid": "<pieceCID>",
      "subPieces": [
        { "subPieceCid": "<subPieceCID1>" },
        { "subPieceCid": "<subPieceCID2>" },
        { "subPieceCid": "<subPieceCID3>" }
      ]
    }
  ]
}
```

**Response:**

```http
HTTP/1.1 201 Created
Location: /pdp/data-sets/{dataSetId}/pieces/added/0xabc123...
```

### Deleting a Piece

**Request:**

```http
DELETE /pdp/data-sets/{dataSetId}/pieces/{pieceId} HTTP/1.1
Host: example.com
Authorization: Bearer <JWT-token>
Content-Type: application/json

{}
```

To delete several pieces from the data set in a single batched transaction, supply a `pieceIds` array in the body (which overrides the `pieceId` in the URL):

```http
DELETE /pdp/data-sets/{dataSetId}/pieces/{pieceId} HTTP/1.1
Host: example.com
Authorization: Bearer <JWT-token>
Content-Type: application/json

{
  "pieceIds": [0, 1, 2]
}
```

**Response:**

```http
HTTP/1.1 200 OK
Content-Type: application/json

{
  "txHash": "0xabc123..."
}
```
