# PDP in Curio Spec

This is a design document explaining the details of the subsystems of curio that implement the PDP storage provider protocol.  This is a design document describing code it does not aim to be a PDP protocol spec.  This design document does not aim to describe curio harmonyDB, harmony tasks, task scheduler though perhaps a new document describing these systems at a similar level would be useful.

This document is a work in progress.

# Overview

Curio has the capability to provide PDP protocol data storage.  It fullfills the functions of receiving uploads from users,  storing user data, providing IPFS compatible retrieval, managing the on chain dataset lifecycle and continually proving storage.  It also provides first class handling of the FWSS PDP service/application including automatic settlement of user payments.

Curio implements these functions with a user facing http handler and a variety of PDP specific harmony tasks and database schemas.  Data storage and retrieval are implemented largely by relying on existing subsystems used for storage and retrieval of filecoin PoRep storage. 

# The HTTP Handler

TODO: Structural overview, https details, service auth, ping endpoint

## Managing Datasets
TODO: creating, deleting, info
TODO: the pdp datasets table etc
## Managing Pieces
TODO: add, upload, delete, pull, info
TODO: the pdp pieceref table etc

# Storage

## Park Pieces 

## TODO: probably a few more categories to include. There's a lot more to learn about storage 

# Retrieval

## Indexing

## IPNI

## TODO: probably more categories here too

# Chain Interaction

## SenderETH and message_waits_eth

## PDP Contract Bindings
TODO: PDPVerifier, PDPProvingSchedule, ListenerService
## FWSS Contract Bindings
TODO: Registry, WarmStorageService

# Proving 
TODO: constructing and submitting proofs

# Proof Clock

The PDP protocol requires periodic proofs at a fixed frequency from a storage provider to demonstrate that data is provably stored.  To achieve this the PDPVerifier contract accepts proof messages on the `provePossession` endpoint.  The contract also needs input from the storage provider to roll the "proof clock" forward into the next proving period.  The PDPVerifier endpoint that achieves this is `nextProvingPeriod`.  Across the FWSS and PDPVerifier contracts `nextProvingPeriod` is responsible for completing piece deletions, registering faults and resetting the new challenge epoch used to generate the next challenge window's proofs.

Curio needs to manage this clock and update the proving period in a sensible way that synchronizes with proving.  It achieves this with state in the `pdp_data_sets` table and scheduling logic in three tasks: `PDPv0_InitPP` `PDPv0_Prove` and `PDPv0_ProvPeriod`.

The majority of the fields of the `pdp_data_sets` table are relevant to understand the proving clock:

```sql 
CREATE TABLE pdp_data_sets (
    ...
    challenge_request_task_id BIGINT REFERENCES harmony_task(id) ON DELETE SET NULL,
    challenge_request_msg_hash TEXT,
    proving_period BIGINT,
    challenge_window BIGINT,
    prove_at_epoch BIGINT,
    init_ready BOOLEAN NOT NULL DEFAULT FALSE,
    unrecoverable_proving_failure_epoch BIGINT,
    ...
);
```

## Proving Task

The `ProveTask` (named `PDPv0_Prove` in the database) executes the actual merkle inclusion proof generation and submission to the `provePossession` endpoint of the PDPVerifier.  They are scheduled as soon as two conditions are met: the dataset's latest `challenge_request_msg_hash` is confirmed as successful in `message_waits_eth` and the `prove_at_epoch` is in the past.  These conditions indicate that the PDPVerifier is ready for a new proof.

There is one subtle issue with this scheduling.  It may be the case that the proving task is backed up in the curio task scheduling queue either because the node was shut down and restarted or because other tasks are overloading the system.  Proving tasks can be scheduled, wake up, and actually be too late to execute in time.  To handle this case gracefully, immediately upon executing within their `Do()` function, prove tasks check that the chain is currently within an active challenge window and if not gracefully stop work.


## Next Proving Period Task

The `NextProvingPeriodTask` (named `PDPv0_ProvPeriod` in the database) is triggered for scheduling as soon as a proving challenge window is complete.  In particular these tasks wait for dataset table entries to satisfy the condition that `prove_at_epoch + challenge_window` is in the past.  

Whether or not the proof has been submitted or is still in the process of being submitted is irrelevant to these tasks.  They greedily reschedule the next periods proving window as soon as there is no benefit to wait any longer.  Note that proving and next proving period tasks do not share any task id locking logic and run independently.

After a data set is picked up for next proving period scheduling the `challenge_request_task_id` field is then assigned to this task in the usual atomic fashion to lock the dataset to this harmony task.  The task then calls the `nextProvingPeriod` method on the PDPVerifier contract.

One important value must be determined to be passed as an argument to `nextProvingPeriod` -- the `challengeEpoch`.  This is the epoch at which the next proof can be generated.  Processing `nextProvingPeriod` sets this value in the state of `PDPVerifier` effectively ticking the clock forward.  The challenge epoch is computed by referencing the service contract's (FWSS) proving schedule abstraction (its implementation of `PDPVerifier`'s `IPDPProvingSchedule` interface) which includes a `nextPDPChallengeWindowStart(id)` method.  This value is both sent to the chain via `nextProvingPeriod` AND stored in the dataset's table entry as the `prove_at_epoch`.  The `prove_at_epoch` update is stored atomically alongside the insertion of the `challenge_request_msg_hash`, i.e. the tx hash of the newly sent `nextProvingPeriod` message, into the `message_waits_eth` table.  This completes the circle setting up the condition for proving tasks to wait on a dataset only in the case where `nextProvingPeriod` has been called and confirmed and updated the challenge epoch on chain to match the local `prove_at_epoch` state.

## Initial Proving Period Task

From the PDPVerifier's perspective when PDP datasets are initialized they are not immediately registered as ready for proving.  The storage provider must make an initial call into the `nextProvingPeriod` method.  Curio handles this special case with `InitProvingPeriodTask` (named `PDPv0_InitPP` in the database).  

Curio waits for the `init_ready` flag to be set for a data set table entry.  This is triggered via the `DataSetWatch` chain scheduler callback when the first piece is added to the dataset.  Then the task executes essentially the same logic as that described above in the _Next Proving Period Task_ section.  The only significant difference is the init task's reference to the `initChallengeWindowStart` parameter in service contract's `getPDPConfig()` return type (as per `PDPVerifier`'s `IPDPProvingSchedule` interface).

## Retries and unrecoverable errors

Curio classifies contract reverts from `provePossession` and `nextProvingPeriod` before deciding how to proceed. Known terminal proving errors mark `unrecoverable_proving_failure_epoch`. Unless a deletion of the data set is already in progress, Curio also records it in `pdp_data_set_review` and alerts the operator, who decides whether to delete it. Non-terminal contract reverts are handled by their specific category or surfaced through alerting while Harmony task retry controls subsequent attempts.

Scheduling of the three proving-clock tasks only checks that `unrecoverable_proving_failure_epoch` is unset in addition to the normal scheduling conditions already described.


# Dataset Termination

## FWSS Termination

## TODO: more categories

# Payment Settlement

Curio provides automated settlement of payments made to a storage providers' addresses on the filecoin-pay payment system.  It accomplishes this through the coordinated efforts of two components: the `Settle` task and the `SettleWatcher` curio chain schedule callback.

Because the full settlement of payments is an important precondition for the full termination of an FWSS managed PDP data set this subsystem interacts closely with the PDP data set termination pipeline.

## Settle Task 

The settle task is scheduled hourly through the IAmBored entrypoint using `SingletonTaskAdder`. The settlement watcher can request an earlier pass after a partial settlement is confirmed. Upon waking up the settle task queries the `eth_keys` table for the first keys it finds with role == `pdp`. The task then queries the provider registry to learn the payee address. `Settle` task then delegates to the `filecoinpayment` library method `SettleLockupPeriod` to attempt to settle all rails in need of settlement that are paying out to the payee address using the FWSS contract as the rail's operator contract.

`SettleLockupPeriod` queries Filecoin Pay for rails paying the provider and selects those managed by a configured operator. Settlement is sent as rarely as possible:

1. **Empty rails are never settled.** An active rail with a zero payment rate and an empty rate-change queue owes nothing; Filecoin Pay skips that zero-rate gap automatically when the rate next rises. Payment status uses the same rule, so a dataset on an empty rail is not unpaid and does not raise payment-default or deletion warnings while `settledUpTo` stays behind.
2. **Lockup horizon:** an active rail is settled regardless of amount once the chain head is strictly later than `settledUpTo + lockupPeriod - 1 day`. This keeps a one-day safety buffer before the lockup period becomes the only remaining payment guarantee. Rails with a lockup period of one day or less are considered on every pass. The horizon is measured from `settledUpTo`, the last epoch accounted for by Pay, rather than from the time the last transaction was sent.
3. **Early only for gas size:** each queued rate change costs a separate validator call inside `settleRail`, so a rail with queued changes could outgrow one transaction if left to its horizon. For an active rail with a non-empty rate-change queue, the task estimates the gas of settling to the resolver's target and settles early once the estimate reaches `MAX_DEFERRED_SETTLE_GAS` (a quarter of the block gas limit) or the estimate runs out of gas. Rails whose estimate stays below that are remembered by `(settledUpTo, queue size, settle target)` and are not re-estimated until one of those changes. The settle target can advance while the queue length stays the same, which brings previously unsettleable rate changes into the call. Rails with an empty queue never settle early, since waiting does not grow their settlement's gas meaningfully.

Rails therefore settle roughly once per lockup period, one day before lockup protection runs out, unless rate-change churn makes the settlement too large first.

Terminated rails are considered on every pass until Filecoin Pay finalizes them. The operator's resolver determines how far a selected rail can settle; it can defer a rail even when the interval has elapsed. For more about termination and lockup periods, see the filecoin-pay [documentation](https://github.com/FilOzone/filecoin-pay/blob/main/README.md#per-rail-lockup-the-guarantee-mechanism).

The task sends a separate `settleRail` transaction for each selected rail and atomically records its hash in `message_waits_eth` and `filecoin_payment_transactions`. Later passes skip rails that still appear in `filecoin_payment_transactions`, until the watcher finishes processing those transactions and removes their tracking rows. This prevents another settlement from being queued while the previous attempt is outstanding. Each out-of-gas estimate reduces the remaining epoch range to 75% of its previous size, rounded down, before trying again. If gas estimation requires a smaller settlement range than the resolver's target, the tracking row has `retry = TRUE` so the watcher can request another pass after confirmation.

## Settle Watcher

The settle is a chain handler triggered on new blocks.  It waits for `filecoin_payment_transactions` table entries to be marked as confirmed by `message_waits_eth` and then verifies that settlement worked correctly and runs follow on work.

If the settle transaction fails on chain then watcher logs an error. Each rail is checked for two end of life conditions:
1. The rail is unpaid past its lockup period. The watcher alerts the operator, with a different message once it has been unpaid for a further 30 days. Terminating the service is the operator's decision.
2. The rail has previously been terminated and is now finalized, i.e. settled through the entire lockup period.  In this case the watcher calls `allowDataSetDeletion` to unlock the final gate of the service termination pipeline for a data set whose deletion was requested.

For a more complete description of the fwss service termination pipeline see [the section above](#fwss-termination)

After processing a settlement verification without error, the watcher removes the associated entry from `filecoin_payment_transactions`. If the entry has `retry = TRUE`, it also sets `run_now_request` for the `Settle` singleton in the same database transaction. This requests another pass without waiting for the hourly interval. That pass reads current rail state and applies the usual eligibility and resolver checks, so it does not guarantee an immediate transaction for every partially settled rail. If verification returns an error, the tracking entry remains for retry, including when scheduling dataset deletion fails.

## Income Task

`PDPv0_Income` records Filecoin Pay payments to the PDP and cache-miss rails of data sets owned by this node's PDP keys in `pdp_income_events`, whoever sent the transaction. Records start at the chain head of the task's first run and trail the chain by `ChainFinality` (about 7.5 hours).

If four runs fail to read payment events at one height but the chain node still returns the latest finalized heights, the task skips to those heights and records the skipped range in `pdp_income_gaps`; income paid in that range is not recorded.

# PDP Harmony Tasks

All PDP-related functionality is implemented as harmony tasks and chain-handler watchers. Tasks implement the `TaskInterface` and are scheduled by the harmony task engine. Chain-handler watchers are registered via `chainsched.AddHandler` and fire on every new chain head.

### Scheduling Mechanisms

Harmony tasks are created through three trigger mechanisms:

- **Chain handlers** — Registered via `chainsched.AddHandler`, these callbacks fire on every chain head change. They inspect on-chain state (e.g. transaction receipts, epoch thresholds) and call `AddTask` to insert work into the harmony_task queue when conditions are met. The proving-cycle tasks (InitPP, ProvPeriod, Prove) use this mechanism so they respond immediately to new tipsets.
- **IAmBored** — An optional callback in `TaskTypeDetails` that the task engine invokes when a machine has spare capacity and no queued work exists for that task type. A `passcall.Every(duration, ...)` wrapper rate-limits invocations. Tasks like TerminateFWSS (1 min) and DeleteDataSet (1 hour) use this mechanism. Settle uses `SingletonTaskAdder` with a one-hour interval and supports earlier runs requested by its watcher.
- **Polling** — Some tasks use a dedicated poller goroutine that periodically queries the database for pending work and calls `AddTask`. PullPiece uses this pattern because its trigger is a database-backed pull request rather than a chain event.

All three mechanisms funnel through `harmonytask.AddTask()`, which atomically inserts a task record. The main poller loop (every 3s) then discovers unowned tasks and assigns them to machines with available resources.

## Registered Tasks

| Task Name | Struct | File | Trigger |
|-----------|--------|------|---------|
| `PDPv0_InitPP` | `InitProvingPeriodTask` | `tasks/pdpv0/task_init_pp.go` | Chain handler |
| `PDPv0_ProvPeriod` | `NextProvingPeriodTask` | `tasks/pdpv0/task_next_pp.go` | Chain handler |
| `PDPv0_Prove` | `ProveTask` | `tasks/pdpv0/task_prove.go` | Chain handler |
| `PDPv0_Notify` | `PDPNotifyTask` | `tasks/pdpv0/notify_task.go` | IAmBored (5s, rollout compatibility only) |
| `PDPv0_PullPiece` | `PDPPullPieceTask` | `tasks/pdpv0/task_pull_piece.go` | Polling (10s) |
| `PDPv0_Indexing` | `PDPIndexingTask` | `tasks/indexing/task_pdp_v0_indexing.go` | IAmBored (3s) |
| `PDPv0_IPNI` | `PDPIPNITask` | `tasks/indexing/task_pdp_v0_ipni.go` | IAmBored (30s) |
| `PDPv0_TermFWSS` | `TerminateFWSSTask` | `tasks/pdpv0/task_terminate_fwss.go` | IAmBored (1 min) |
| `PDPv0_DelDataSet` | `DeleteDataSetTask` | `tasks/pdpv0/task_delete_data_set.go` | IAmBored (1 hour) |
| `Settle` | `SettleTask` | `tasks/pay/settle_task.go` | IAmBored (1 hour, or earlier on a watcher request) |
| `PDPv0_Income` | `IncomeTask` | `tasks/pay/income_task.go` | IAmBored (1 hour) |

## Chain-Handler Watchers

These are not harmony tasks but chain-event handlers registered via `chainsched.AddHandler`. They fire on every new chain head and process pending on-chain transactions.

| Watcher | File | Description |
|---------|------|-------------|
| `DataSetWatch` | `tasks/pdpv0/dataset_watch.go` | Runs `processPendingDataSetCreates` then `processPendingDataSetPieceAdds` sequentially. Extracts `DataSetCreated` and `PiecesAdded` events from transaction receipts. Sets `init_ready=TRUE` on first piece addition. |
| `TerminateServiceWatcher` | `tasks/pdpv0/watch_fwss_terminate.go` | Monitors `terminateService` transaction completion. Retrieves `PdpEndEpoch` from the FWSS contract and updates `service_termination_epoch` in `pdp_delete_data_set`. |
| `DataSetDeleteWatcher` | `tasks/pdpv0/watch_data_set_delete.go` | Monitors `deleteDataSet` transaction completion. Verifies dataset is no longer live on-chain, then deletes the `pdp_data_sets` row (CASCADE deletes pieces and prove tasks). |
| `PieceDeleteWatcher` | `tasks/pdpv0/watch_piece_delete.go` | Cleans up orphaned PDP piece refs and, when appropriate, publishes IPNI removal advertisements. The earlier liveness-driven deletion of `pdp_data_set_pieces` rows is currently disabled while removed-piece proving behavior is investigated. |
| `SettleWatcher` | `tasks/pay/watcher.go` | Monitors settlement transaction completion. Verifies settlement status on-chain via the FWSS contract. Alerts the operator about defaulting rails and, once a terminated rail is finalized, unlocks a requested dataset deletion via `allowDataSetDeletion`. |

# Task Dependency Tree

The sections below describe how tasks and watchers connect to form the PDP lifecycle. Each step produces a database state or on-chain event that the next step consumes.

## Piece Ingestion

There are three paths for getting pieces into the system:

**Known-CID direct upload path:**
1. The client posts the PieceCID. If a complete long-term copy already exists, the handler creates its `parked_piece_refs` and `pdp_piecerefs` rows immediately.
2. Otherwise, the client PUTs the bytes to the returned upload URL. The handler claims a `parked_pieces` row, writes the request body once directly to final piece storage while computing CommP, and validates the declared size and PieceCID.
3. After the write succeeds, one database transaction marks the parked piece complete, creates `pdp_piecerefs`, and deletes the upload row. The legacy `notify` request field is accepted for compatibility but this path does not call the URL or schedule a notify task.

During the upload-pipeline rollout, a compatibility-only PDP v0 task publishes completed uploads left by the previous scratch-backed pipeline. It never calls notification URLs, and the direct upload transaction above cannot create work for it. The historical PDP v0 task name remains registered temporarily so tasks assigned before the upgrade can finish. Operators must stop old upload ingress and wait for accepted scratch-backed uploads to reach final storage before restarting Curio because scratch files are deleted when storage paths reopen.

**Streaming upload path:**
1. The client creates an upload session and PUTs bytes without declaring a PieceCID. The handler claims a provisional `parked_pieces` identity for that session, then streams the request once directly into final piece storage while calculating CommP and the raw size.
2. After the PieceCID is known, one transaction promotes the provisional row to the calculated identity. If a matching complete piece already exists, the session is pointed at that piece and the unreferenced provisional copy is left for normal parked-piece cleanup.
3. The client finalizes with the calculated PieceCID. The handler validates it, creates `pdp_piecerefs`, and deletes the streaming session in one transaction. It does not use scratch space, create an intermediate `pdp_piece_uploads` row, or schedule a notify task.

**Pull path:**
1. Client submits a pull request via HTTP, creating a row in `pdp_piece_pull_items`.
2. **PDPv0_PullPiece** downloads the piece from the external URL, computes and verifies CommP, and stores the result in `parked_pieces` + `pdp_piecerefs`.

**Indexing and IPNI advertisement (both paths):**
1. Once a piece is in `pdp_piecerefs` with `needs_indexing = TRUE`, **PDPv0_Indexing** reads the piece data as a CAR, builds a block-level index in the index store, and sets `needs_ipni = TRUE`.
2. **PDPv0_IPNI** then creates an IPNI advertisement (signed ad chain entry with chunked multihash blocks) and publishes it so the piece is discoverable via IPNI.

## Dataset Creation and Proving Cycle

1. Client calls `createDataSet()` via HTTP. This sends an on-chain transaction and records the hash in `pdp_data_set_creates`.
2. When the transaction lands, **DataSetWatch** extracts the `DataSetCreated` event from the receipt, records the `dataSetId`, then processes any pending piece additions and sets `init_ready = TRUE`.
3. **PDPv0_InitPP** picks up datasets where `init_ready = TRUE` and `prove_at_epoch IS NULL`. It calls `PDPVerifier.nextProvingPeriod()` and records the resulting `prove_at_epoch` and `challenge_request_msg_hash`.
4. Once the challenge request transaction lands and `prove_at_epoch` is reached, **PDPv0_Prove** builds SHA-256 Merkle tree proofs and submits them via `PDPVerifier.provePossession()`. It then resets `challenge_request_msg_hash` to NULL.
5. After the challenge window closes (`prove_at_epoch + challenge_window <= current_height`), **PDPv0_ProvPeriod** calls `PDPVerifier.nextProvingPeriod()` to start the next cycle, setting new `prove_at_epoch` and `challenge_request_msg_hash` values.
6. Steps 4-5 repeat indefinitely for each dataset.

## Payment Settlement and Termination

1. **Settle** periodically calls `filecoinpayment.SettleLockupPeriod()` and writes the transaction to `filecoin_payment_transactions` + `message_waits_eth`.
2. When the transaction lands, **SettleWatcher** verifies settlement on-chain, inspects each rail's status, and alerts the operator about a defaulting rail.
3. **PDPv0_ChainSync** periodically reads each data set from the FWSS contract, and from PDPVerifier when FWSS has no record of it, at a height `ChainFinality` epochs behind the head. A data set whose service was terminated, or that is no longer live in PDPVerifier, is recorded in `pdp_data_set_review` and raises one alert, unless a deletion of the data set is already in progress.

**When a client or the operator requests deletion:**
4. The client's `POST /pdp/data-sets/{dataSetId}/terminate` or the operator's `PDPDataSetRequestDeletion` Web RPC call creates a `pdp_delete_data_set` row.
5. **PDPv0_TermFWSS** picks it up, calls `FWSS.terminateService()`. A data set that is no longer live in PDPVerifier has no service to terminate: the row goes straight to step 7 with the current epoch as `service_termination_epoch`.
6. When that transaction lands, **TerminateServiceWatcher** retrieves `PdpEndEpoch` from the FWSS contract and sets `service_termination_epoch`.
7. Once `service_termination_epoch <= current_block` and `deletion_allowed = TRUE`, **PDPv0_DelDataSet** calls `PDPVerifier.deleteDataSet()`. A data set already deleted on chain is not deleted again: Curio finishes its cleanup on chain if needed, then removes the local data.
8. When the delete transaction lands, **DataSetDeleteWatcher** verifies the dataset is no longer live on-chain and deletes the `pdp_data_sets` row (CASCADE removes pieces and prove tasks).

The dataset page and the Deletions tab of the DataSets page show how far a deletion has got. They read it with the `PDPDataSetDeletion` and `PDPDataSetDeletions` Web RPC calls.

## Piece Removal

Piece removal is intentionally split into three distinct phases: enqueue the deletion on-chain, fold that deletion into the next proving-period transition, and only then clean up local indexing / piece-reference state.

1. Client calls `DELETE /pdp/data-sets/{dataSetId}/pieces/{pieceId}`. The handler verifies service ownership, packs `PDPVerifier.schedulePieceDeletions(setId, [pieceId], extraData)`, sends the transaction with `SenderETH`, inserts the tx into `message_waits_eth`, and stores that tx hash in `pdp_data_set_pieces.rm_message_hash`.
2. The delete request does not immediately remove the matching rows from `pdp_data_set_pieces`. Until the request is observed later in the lifecycle, the piece still exists locally with `removed = FALSE`.
3. At the end of **PDPv0_ProvPeriod**, `processPendingPieceDeletes()` scans the current dataset for rows with `rm_message_hash IS NOT NULL`, `removed = FALSE`, and a confirmed tx in `message_waits_eth`.
4. For each such row, Curio resolves the result as follows:
   - If the delete tx failed, or if the receipt state is otherwise unusable, Curio clears `rm_message_hash` and leaves the piece live locally.
   - If `PDPVerifier.getScheduledRemovals(setId)` still contains the piece id, Curio sets `pdp_data_set_pieces.removed = TRUE`.
   - If the piece id is no longer in the scheduled-removals queue, Curio calls `PDPVerifier.pieceLive(setId, pieceId)`. If the piece is already non-live on-chain, Curio also sets `removed = TRUE`. If it is still live, Curio treats the local delete tracking as stale, clears `rm_message_hash`, and logs a warning. This is the path that protects against the issue discussed in [#924](https://github.com/filecoin-project/curio/issues/924) / [PR #947 comment](https://github.com/filecoin-project/curio/pull/947#issuecomment-3922533942), where fast task execution and short reorgs can otherwise create repeated log spam.
5. `removed = TRUE` is only a local tombstone. It does not by itself delete the matching `pdp_data_set_pieces` rows, and it does not decrement `pdp_piecerefs.data_set_refcount` because that refcount is maintained by `INSERT` / `DELETE` / `pdp_pieceref`-changing `UPDATE` triggers on `pdp_data_set_pieces`.
6. There is code in `tasks/pdpv0/watch_piece_delete.go` to do the next step: `_processPendingCleanup()` re-checks `pieceLive()` and deletes `pdp_data_set_pieces` rows whose pieces are no longer live on-chain. Those physical `DELETE`s are what would fire the refcount trigger and make the piece eligible for ref-based cleanup. However, that cleanup is currently disabled in the watcher registration because the team is still investigating observations that removed pieces can correlate with proving failures and excessive ETH RPC load.
7. **PDPv0_PieceGC** operates on orphaned `pdp_piecerefs` rows where `data_set_refcount = 0` and the ref is at least `Subsystems.PDPUnclaimedUploadKeepHours` hours old (default 2; live-reloadable, minimum 1). For each orphan it deletes the `pdp_piecerefs` row and its `parked_piece_refs` row. When the orphaned ref was also the last PDP reference for that `piece_cid`, and the prior advertisement state shows that a removal still needs to be announced, Curio publishes an IPNI removal advertisement and removes the local index entry for the piece.
8. In practice this means that ordinary per-piece removal currently stops at `removed = TRUE` from the local dataset-row perspective. The later orphan cleanup path still runs for rows that become unreferenced through some other mechanism, most notably whole-dataset deletion, where deleting the `pdp_data_sets` row cascades through `pdp_data_set_pieces`, drops the piece refcounts, and then allows the orphan cleanup logic to remove `pdp_piecerefs`, `parked_piece_refs`, IPNI state, and indexes.

TODO: Confirm the intended steady-state once `_processPendingCleanup()` is re-enabled or replaced. The current implementation deliberately leaves removed rows in `pdp_data_set_pieces` while this behavior is being debugged.

## Error Recovery

**PDPv0_Prove failures:**
- **Transient errors** — Harmony retries the task automatically (up to 5 attempts).
- **Contract reverts** — Exponential backoff: 100 blocks * 2^(failures-1), capped at 28800 blocks. After 5 consecutive failures the error is marked unrecoverable.
- **Unrecoverable errors** — Sets `unrecoverable_proving_failure_epoch` and the dataset stops proving.

**PDPv0_ProvPeriod recovery:**
- If `ProvingPeriodNotInitialized` is detected, the dataset is reset to init state (`init_ready = TRUE`, `prove_at_epoch = NULL`) and picked up again by **PDPv0_InitPP**.
