package pdpv0

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/passcall"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/contract/FWSS"
	"github.com/filecoin-project/curio/tasks/message"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

type TerminateFWSSTask struct {
	db        *harmonydb.DB
	ethClient ethchain.EthClient
	sender    *message.SenderETH
}

type terminateDataSet struct {
	ID              int64  `db:"id"`
	ClientRequested bool   `db:"client_requested_termination"`
	ExtraData       []byte `db:"termination_extra_data"`
}

func NewTerminateServiceTask(db *harmonydb.DB, ethClient ethchain.EthClient, sender *message.SenderETH) *TerminateFWSSTask {
	return &TerminateFWSSTask{
		db:        db,
		ethClient: ethClient,
		sender:    sender,
	}
}

func (t *TerminateFWSSTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var dataSet terminateDataSet
	err = t.db.QueryRow(ctx, `
		SELECT id, client_requested_termination, termination_extra_data
		FROM pdp_delete_data_set
		WHERE terminate_service_task_id = $1
	`, taskID).Scan(&dataSet.ID, &dataSet.ClientRequested, &dataSet.ExtraData)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return true, nil
		}
		return false, xerrors.Errorf("failed to select data set: %w", err)
	}

	sAddr := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService
	viewAddr, err := contract.ResolveViewAddress(ctx, sAddr, t.ethClient)
	if err != nil {
		return false, xerrors.Errorf("failed to get FWSS view address: %w", err)
	}
	fwssv, err := FWSS.NewFilecoinWarmStorageServiceStateView(viewAddr, t.ethClient)
	if err != nil {
		return false, xerrors.Errorf("failed to instantiate FWSS service state view: %w", err)
	}

	ds, err := fwssv.GetDataSet(contract.EthCallOpts(ctx), big.NewInt(dataSet.ID))
	if err != nil {
		return false, xerrors.Errorf("failed to get data set %d: %w", dataSet.ID, err)
	}

	if ds.PdpEndEpoch.Int64() != 0 {
		n, err := t.db.Exec(ctx, `UPDATE pdp_delete_data_set 
									SET after_terminate_service = TRUE,
									    terminate_service_task_id = NULL,
									    client_terminate_service_task_id = NULL,
									    service_termination_epoch = $2
									WHERE terminate_service_task_id = $1`, taskID, ds.PdpEndEpoch.Int64())
		if err != nil {
			return false, xerrors.Errorf("failed to update pdp_delete_data_set: %w", err)
		}

		if n != 1 {
			return false, xerrors.Errorf("expected to update 1 row but got %d", n)
		}
		return true, nil
	}

	state, err := readDataSetCleanupState(ctx, t.ethClient, dataSet.ID)
	if err != nil {
		return false, xerrors.Errorf("failed to read PDP cleanup state for data set %d: %w", dataSet.ID, err)
	}
	// Only the contract can authorize a client request, so it never takes this shortcut.
	if !state.Live && !dataSet.ClientRequested {
		if err := t.skipTermination(ctx, taskID, dataSet.ID); err != nil {
			return false, err
		}
		return true, nil
	}

	sender, err := getPDPOwner(ctx, t.db)
	if err != nil {
		return false, xerrors.Errorf("failed to get pdp owner: %w", err)
	}

	address := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService

	fwssABi, err := FWSS.FilecoinWarmStorageServiceMetaData.GetAbi()
	if err != nil {
		return false, xerrors.Errorf("failed to get FWSS ABI: %w", err)
	}

	var data []byte
	if dataSet.ClientRequested {
		if len(dataSet.ExtraData) == 0 {
			return false, xerrors.Errorf("client-requested termination for data set %d has empty extraData", dataSet.ID)
		}
		supported, versionErr := FWSS.SupportsClientTermination(contract.EthCallOpts(ctx), address, t.ethClient)
		if versionErr != nil {
			return false, xerrors.Errorf("failed to check FWSS version: %w", versionErr)
		}
		if !supported {
			return false, xerrors.Errorf("FWSS contract does not support client-requested termination")
		}
		data, err = fwssABi.Pack("terminateService0", big.NewInt(dataSet.ID), dataSet.ExtraData)
	} else {
		data, err = fwssABi.Pack("terminateService", big.NewInt(dataSet.ID))
	}
	if err != nil {
		return false, xerrors.Errorf("failed to pack data: %w", err)
	}

	txEth := types.NewTransaction(
		0,
		address,
		big.NewInt(0),
		0,
		nil,
		data,
	)

	txHash, err := t.sender.Send(ctx, sender, txEth, "pdp-terminate-service")
	if err != nil {
		return false, xerrors.Errorf("failed to send transaction: %w", err)
	}

	comm, err := t.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		n, err := tx.Exec(`UPDATE pdp_delete_data_set 
									SET terminate_tx_hash = $2, 
									    after_terminate_service = TRUE,
									    terminate_service_task_id = NULL,
									    client_terminate_service_task_id = NULL
									WHERE terminate_service_task_id = $1`, taskID, txHash.Hex())
		if err != nil {
			return false, xerrors.Errorf("failed to update pdp_delete_data_set: %w", err)
		}

		if n != 1 {
			return false, xerrors.Errorf("expected to update 1 row but got %d", n)
		}

		_, err = tx.Exec(`INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, $2)`, txHash.Hex(), "pending")
		if err != nil {
			return false, xerrors.Errorf("failed to insert into message_waits_eth: %w", err)
		}

		return true, nil
	}, harmonydb.OptionRetry())

	if err != nil {
		return false, err
	}

	if !comm {
		return false, xerrors.Errorf("failed to commit transaction")
	}

	return true, nil
}

func (t *TerminateFWSSTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (t *TerminateFWSSTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Name:      tasknames.PDPv0_TermFWSS,
		MayFollow: []string{tasknames.PDPv0_Prove},
		Cost: resources.Resources{
			Cpu: 0,
			Gpu: 0,
			Ram: 64 << 20,
		},
		MaxFailures: 10,
		RetryWait:   terminateServiceRetryWait,
		IAmBored: passcall.Every(5*time.Second, func(taskFunc harmonytask.AddTaskFunc) error {
			return t.schedule(context.Background(), taskFunc)
		}),
	}
}

func terminateServiceRetryWait(retries int) time.Duration {
	if retries <= 0 {
		return 0
	}
	return time.Duration(retries*2) * time.Second
}

func (t *TerminateFWSSTask) schedule(ctx context.Context, addTaskFunc harmonytask.AddTaskFunc) error {
	for {
		stop := true
		addTaskFunc(func(taskID harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
			n, err := tx.Exec(`WITH pending AS (
					SELECT id
					FROM pdp_delete_data_set
					WHERE terminate_service_task_id IS NULL
					  AND after_terminate_service = FALSE
					  AND (client_requested_termination OR operator_requested_deletion)
					LIMIT 1
				)
				UPDATE pdp_delete_data_set p
				SET terminate_service_task_id = $1,
				    last_task_id = $1,
				    client_terminate_service_task_id = CASE
				        WHEN p.client_requested_termination THEN $1
				        ELSE p.client_terminate_service_task_id
				    END
				FROM pending
				WHERE p.id = pending.id
				  AND p.terminate_service_task_id IS NULL
				  AND p.after_terminate_service = FALSE
				  AND (p.client_requested_termination OR p.operator_requested_deletion)`, taskID)
			if err != nil {
				return false, xerrors.Errorf("failed to update pdp_delete_data_set: %w", err)
			}
			if n == 0 {
				log.Debugw("no pending data sets to terminate service")
				return false, nil
			}
			if n != 1 {
				return false, xerrors.Errorf("updated %d rows", n)
			}

			log.Debugw("scheduled terminate service task")

			stop = false
			return true, nil
		})
		if stop {
			return nil
		}
	}
}

func (t *TerminateFWSSTask) Adder(taskFunc harmonytask.AddTaskFunc) {}

var _ harmonytask.TaskInterface = &TerminateFWSSTask{}
var _ = harmonytask.Reg(&TerminateFWSSTask{})

// skipTermination hands a data set that is gone from PDPVerifier to the
// deleteDataSet stage. It has no service to terminate and FWSS no longer
// reports when its service ended, so the current epoch is recorded.
func (t *TerminateFWSSTask) skipTermination(ctx context.Context, taskID harmonytask.TaskID, dataSetID int64) error {
	current, err := t.ethClient.BlockNumber(ctx)
	if err != nil {
		return xerrors.Errorf("failed to get current block number: %w", err)
	}

	n, err := t.db.Exec(ctx, `UPDATE pdp_delete_data_set
								SET after_terminate_service = TRUE,
								    terminate_service_task_id = NULL,
								    client_terminate_service_task_id = NULL,
								    service_termination_epoch = $2,
								    deletion_allowed = TRUE
								WHERE terminate_service_task_id = $1`, taskID, int64(current))
	if err != nil {
		return xerrors.Errorf("failed to update pdp_delete_data_set: %w", err)
	}
	if n != 1 {
		return xerrors.Errorf("expected to update 1 row but got %d", n)
	}

	log.Infow("skipped service termination for a PDP data set that is gone on chain", "dataSetId", dataSetID)
	return nil
}

// getPDPOwner returns the local PDP worker key. PDPVerifier authorizes that
// current worker for a data set even when the data set still records a former
// worker as its storage provider. The caller has a database.
func getPDPOwner(ctx context.Context, db *harmonydb.DB) (common.Address, error) {
	var owner string
	err := db.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp' LIMIT 1`).Scan(&owner)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return common.Address{}, xerrors.Errorf("no sender address with role 'pdp' found")
		}
		return common.Address{}, xerrors.Errorf("failed to get pdp owner: %w", err)
	}
	return common.HexToAddress(owner), nil
}
