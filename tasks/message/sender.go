package message

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ipfs/go-cid"
	logging "github.com/ipfs/go-log/v2"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/big"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/promise"
	"github.com/filecoin-project/curio/tasks/tasknames"

	"github.com/filecoin-project/lotus/api"
	"github.com/filecoin-project/lotus/chain/types"
)

var log = logging.Logger("curio/message")

var SendLockedWait = 100 * time.Millisecond

var NBI uint64 = 10

func init() {
	if nval := os.Getenv("CURIO_NBI"); nval != "" {
		var err error
		NBI, err = strconv.ParseUint(nval, 10, 64)
		if err != nil {
			panic(xerrors.Errorf("parsing CURIO_NBI: %w", err))
		}
		if NBI < 1 {
			panic("CURIO_NBI must be at least 1")
		}
	}
}

//safetylint:concurrentsafe chain API: implementations must be safe for concurrent use.
type SenderAPI interface {
	StateAccountKey(ctx context.Context, addr address.Address, tsk types.TipSetKey) (address.Address, error)
	GasEstimateMessageGas(ctx context.Context, msg *types.Message, spec *api.MessageSendSpec, tsk types.TipSetKey) (*types.Message, error)
	GasEstimateGasPremium(ctx context.Context, nblocksincl uint64, sender address.Address, gaslimit int64, tsk types.TipSetKey) (types.BigInt, error)
	WalletBalance(ctx context.Context, addr address.Address) (big.Int, error)
	MpoolGetNonce(context.Context, address.Address) (uint64, error)
	MpoolPush(context.Context, *types.SignedMessage) (cid.Cid, error)
}

//safetylint:concurrentsafe implementations must be safe for concurrent use.
type SignerAPI interface {
	WalletSignMessage(context.Context, address.Address, *types.Message) (*types.SignedMessage, error)
}

// Sender abstracts away highly-available message sending with coordination through
// HarmonyDB. It make sure that nonces are assigned transactionally, and that
// messages are correctly broadcasted to the network. It ensures that messages
// are sent serially, and that failures to send don't cause nonce gaps.
type Sender struct {
	api SenderAPI

	maximizeFeeCap bool

	sendTask *SendTask

	db *harmonydb.DB
}

type SendTask struct {
	sendTF promise.Promise[harmonytask.AddTaskFunc]

	api    SenderAPI
	signer SignerAPI

	db *harmonydb.DB
}

func (s *SendTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {

	// get message from db

	var dbMsg struct {
		FromKey string `db:"from_key"`
		ToAddr  string `db:"to_addr"`

		UnsignedData []byte `db:"unsigned_data"`
		UnsignedCid  string `db:"unsigned_cid"`

		// may not be null if we have somehow already signed but failed to send this message
		Nonce      *uint64 `db:"nonce"`
		SignedData []byte  `db:"signed_data"`
	}

	err = s.db.QueryRow(ctx, `
		SELECT from_key, nonce, to_addr, unsigned_data, unsigned_cid, signed_data
		FROM message_sends 
		WHERE send_task_id = $1`, taskID).Scan(
		&dbMsg.FromKey, &dbMsg.Nonce, &dbMsg.ToAddr, &dbMsg.UnsignedData, &dbMsg.UnsignedCid, &dbMsg.SignedData)
	if err != nil {
		return false, xerrors.Errorf("getting message from db: %w", err)
	}

	// deserialize the message
	var msg types.Message
	err = msg.UnmarshalCBOR(bytes.NewReader(dbMsg.UnsignedData))
	if err != nil {
		return false, xerrors.Errorf("unmarshaling unsigned db message: %w", err)
	}

	// get db send lock
	for {
		// check if we still own the task
		if !stillOwned() {
			return false, xerrors.Errorf("lost ownership of task")
		}

		cn, err := s.db.Exec(ctx, `
			INSERT INTO message_send_locks (from_key, task_id, claimed_at)
			VALUES ($1, $2, CURRENT_TIMESTAMP)
			ON CONFLICT (from_key) DO UPDATE
			SET task_id = EXCLUDED.task_id, claimed_at = CURRENT_TIMESTAMP
			WHERE message_send_locks.task_id = $2`, dbMsg.FromKey, taskID)
		if err != nil {
			return false, xerrors.Errorf("acquiring send lock: %w", err)
		}
		if cn == 1 {
			break
		}

		// we didn't get the lock, wait a bit and try again
		log.Debugw("waiting for send lock", "task_id", taskID, "from", dbMsg.FromKey)
		time.Sleep(SendLockedWait)
	}

	var sendSuccess, recordResults bool
	var sendError string

	// defer release db send lock
	defer func() {
		comm, rerr := s.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			if recordResults {
				n, err1 := tx.Exec(`UPDATE message_sends SET
							 send_success = $1,
							 send_error = $2,
							 send_time = CURRENT_TIMESTAMP
						 WHERE send_task_id = $3`, sendSuccess, sendError, taskID)
				if err1 != nil {
					return false, xerrors.Errorf("recording send results: %w", err1)
				}
				if n != 1 {
					return false, xerrors.Errorf("expected to modify 1 record but modified %d", n)
				}
			}

			_, err2 := tx.Exec(`
				DELETE FROM message_send_locks
				WHERE from_key = $1 AND task_id = $2`, dbMsg.FromKey, taskID)
			if err2 != nil {
				return false, xerrors.Errorf("releasing send lock for task_id %d, from %s: %w", taskID, dbMsg.FromKey, err2)
			}
			return true, nil
		}, harmonydb.OptionRetry())
		if rerr != nil {
			done = false
			err = xerrors.Errorf("recording task status and releasing locks for taskId %d: %w", taskID, rerr)
		}
		if !comm {
			done = false
			err = xerrors.Errorf("recording task status and releasing locks for taskId %d: failed to commit the database transaction", taskID)
		}
	}()

	// assign nonce IF NOT ASSIGNED (max(api.MpoolGetNonce, db nonce+1))
	var sigMsg *types.SignedMessage

	if dbMsg.Nonce == nil {
		msgNonce, err := s.api.MpoolGetNonce(ctx, msg.From)
		if err != nil {
			return false, xerrors.Errorf("getting nonce from mpool: %w", err)
		}

		// get nonce from db
		var dbNonce *uint64
		r := s.db.QueryRow(ctx, `
			SELECT MAX(nonce) FROM message_sends WHERE from_key = $1 AND send_success = true`, msg.From.String())
		if err := r.Scan(&dbNonce); err != nil {
			return false, xerrors.Errorf("getting nonce from db: %w", err)
		}

		if dbNonce != nil && *dbNonce+1 > msgNonce {
			msgNonce = *dbNonce + 1
		}

		msg.Nonce = msgNonce

		// sign message
		sigMsg, err = s.signer.WalletSignMessage(ctx, msg.From, &msg)
		if err != nil {
			return false, xerrors.Errorf("signing message: %w", err)
		}

		data, err := sigMsg.Serialize()
		if err != nil {
			return false, xerrors.Errorf("serializing message: %w", err)
		}

		jsonBytes, err := sigMsg.MarshalJSON()
		if err != nil {
			return false, xerrors.Errorf("marshaling message: %w", err)
		}

		// write to db

		n, err := s.db.Exec(ctx, `
			UPDATE message_sends SET nonce = $1, signed_data = $2, signed_json = $3, signed_cid = $4 
			WHERE send_task_id = $5`,
			msg.Nonce, data, string(jsonBytes), sigMsg.Cid().String(), taskID)
		if err != nil {
			return false, xerrors.Errorf("updating db record: %w", err)
		}
		if n != 1 {
			log.Errorw("updating db record: expected 1 row to be affected, got %d", n)
			return false, xerrors.Errorf("updating db record: expected 1 row to be affected, got %d", n)
		}
	} else {
		// Note: this handles an unlikely edge-case:
		// We have previously signed the message but either failed to send it or failed to update the db
		// note that when that happens the likely cause is the curio process losing its db connection
		// or getting killed before it can update the db. In that case the message lock will still be held
		// so it will be safe to rebroadcast the signed message

		// deserialize the signed message
		sigMsg = new(types.SignedMessage)
		err = sigMsg.UnmarshalCBOR(bytes.NewReader(dbMsg.SignedData))
		if err != nil {
			return false, xerrors.Errorf("unmarshaling signed db message: %w", err)
		}
	}

	// send!
	_, err = s.api.MpoolPush(ctx, sigMsg)

	// persist send result
	sendSuccess = err == nil
	if err != nil {
		sendError = err.Error()
	}

	recordResults = true

	return true, nil
}

func (s *SendTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	if len(ids) == 0 {
		// probably can't happen, but panicking is bad
		return []harmonytask.TaskID{}, nil
	}

	if s.signer == nil {
		// can't sign messages here
		return []harmonytask.TaskID{}, nil
	}

	return ids, nil
}

func (s *SendTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Max:  taskhelp.Max(1024),
		Name: tasknames.SendMessage,
		Cost: resources.Resources{
			Cpu: 0,
			Gpu: 0,
			Ram: 1 << 20,
		},
		Uninterruptible: true,
		MaxFailures:     1000,
		RetryWait: func(retries int) time.Duration {
			return min(time.Second*time.Duration(retries), time.Second*10)
		},
	}
}

func (s *SendTask) Adder(taskFunc harmonytask.AddTaskFunc) {
	s.sendTF.Set(taskFunc)
}

var _ harmonytask.TaskInterface = &SendTask{}
var _ = harmonytask.Reg(&SendTask{})

// NewSender creates a new Sender.
func NewSender(api SenderAPI, signer SignerAPI, db *harmonydb.DB, maximizeFeeCap bool) (*Sender, *SendTask) {
	st := &SendTask{
		api:    api,
		signer: signer,
		db:     db,
	}

	return &Sender{
		api:            api,
		db:             db,
		maximizeFeeCap: maximizeFeeCap,

		sendTask: st,
	}, st
}

// Send atomically assigns a nonce, signs, and pushes a message
// to mempool.
// maxFee is only used when GasFeeCap/GasPremium fields aren't specified
//
// When maxFee is set to 0, Send will guess appropriate fee
// based on current chain conditions
//
// Send behaves much like fullnodeApi.MpoolPushMessage, but it coordinates
// through HarmonyDB, making it safe to broadcast messages from multiple independent
// API nodes
//
// Send is also currently more strict about required parameters than MpoolPushMessage
func (s *Sender) Send(ctx context.Context, msg *types.Message, mss *api.MessageSendSpec, reason string) (cid.Cid, error) {
	if mss == nil {
		return cid.Undef, xerrors.Errorf("MessageSendSpec cannot be nil")
	}
	if (mss.MsgUuid != uuid.UUID{}) {
		return cid.Undef, xerrors.Errorf("MessageSendSpec.MsgUuid must be zero")
	}

	if s.maximizeFeeCap {
		mss.MaximizeFeeCap = true
	}

	fromA, err := s.api.StateAccountKey(ctx, msg.From, types.EmptyTSK)
	if err != nil {
		return cid.Undef, xerrors.Errorf("getting key address: %w", err)
	}

	msg.From = fromA

	if msg.Nonce != 0 {
		return cid.Undef, xerrors.Errorf("Send expects message nonce to be 0, was %d", msg.Nonce)
	}

	premiumWasNull := msg.GasPremium == types.EmptyInt || types.BigCmp(msg.GasPremium, types.NewInt(0)) == 0

	msg, err = s.api.GasEstimateMessageGas(ctx, msg, mss, types.EmptyTSK)
	if err != nil {
		return cid.Undef, xerrors.Errorf("GasEstimateMessageGas error: %w", err)
	}

	if premiumWasNull {
		gasPremium, err := s.api.GasEstimateGasPremium(ctx, NBI, msg.From, msg.GasLimit, types.EmptyTSK)
		if err != nil {
			return cid.Undef, xerrors.Errorf("estimating gas price: %w", err)
		}
		msg.GasPremium = gasPremium

		// GasPremium must not exceed GasFeeCap, otherwise the message will be
		// rejected by the mpool with "GasFeeCap less than GasPremium".
		// Cap the premium rather than inflating the fee cap, so we don't
		// exceed the caller's MaxFee budget. The message may take longer to
		// be included, but it remains within the cost bounds set by
		// GasEstimateMessageGas + MaxFee.
		if types.BigCmp(msg.GasPremium, msg.GasFeeCap) > 0 {
			log.Warnw("estimated GasPremium exceeds GasFeeCap, capping premium",
				"gasPremium", msg.GasPremium, "gasFeeCap", msg.GasFeeCap, "nbi", NBI)
			msg.GasPremium = msg.GasFeeCap
		}
	}

	b, err := s.api.WalletBalance(ctx, msg.From)
	if err != nil {
		return cid.Undef, xerrors.Errorf("mpool push: getting origin balance: %w", err)
	}

	requiredFunds := big.Add(msg.Value, msg.RequiredFunds())
	if b.LessThan(requiredFunds) {
		return cid.Undef, xerrors.Errorf("mpool push: not enough funds: %s < %s", b, requiredFunds)
	}

	// push the task
	taskAdder := s.sendTask.sendTF.Val(ctx)
	if taskAdder == nil {
		if err := ctx.Err(); err != nil {
			return cid.Undef, err
		}
		return cid.Undef, xerrors.Errorf("message send task adder is not available")
	}

	unsBytes := new(bytes.Buffer)
	err = msg.MarshalCBOR(unsBytes)
	if err != nil {
		return cid.Undef, xerrors.Errorf("marshaling message: %w", err)
	}

	var sendTaskID *harmonytask.TaskID
	taskAdder(func(id harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
		_, err := tx.Exec(`insert into message_sends (from_key, to_addr, send_reason, unsigned_data, unsigned_cid, send_task_id) values ($1, $2, $3, $4, $5, $6)`,
			msg.From.String(), msg.To.String(), reason, unsBytes.Bytes(), msg.Cid().String(), id)
		if err != nil {
			return false, xerrors.Errorf("inserting message into db: %w", err)
		}

		sendTaskID = &id

		return true, nil
	})

	if sendTaskID == nil {
		return cid.Undef, xerrors.Errorf("failed to add task")
	}

	// wait for exec
	var (
		pollInterval    = 50 * time.Millisecond
		pollIntervalMul = 2
		maxPollInterval = 5 * time.Second
		pollLoops       = 0

		sigCid  cid.Cid
		sendErr error
	)

	for {
		var err error
		var sigCidStr, sendError *string
		var sendSuccess *bool

		err = s.db.QueryRow(ctx, `select signed_cid, send_success, send_error from message_sends where send_task_id = $1`, &sendTaskID).Scan(&sigCidStr, &sendSuccess, &sendError)
		if err != nil {
			return cid.Undef, xerrors.Errorf("getting cid for task: %w", err)
		}

		if sendSuccess == nil {
			time.Sleep(pollInterval)
			pollLoops++
			pollInterval *= time.Duration(pollIntervalMul)
			if pollInterval > maxPollInterval {
				pollInterval = maxPollInterval
			}

			continue
		}

		if sigCidStr == nil || sendError == nil {
			// should never happen because sendSuccess is already not null here
			return cid.Undef, xerrors.Errorf("got null values for sigCidStr or sendError, this should never happen")
		}

		if !*sendSuccess {
			sendErr = xerrors.Errorf("send error: %s", *sendError)
		} else {
			sigCid, err = cid.Parse(*sigCidStr)
			if err != nil {
				return cid.Undef, xerrors.Errorf("parsing signed cid: %w", err)
			}
		}

		break
	}

	log.Infow("sent message", "cid", sigCid, "task_id", sendTaskID, "send_error", sendErr, "poll_loops", pollLoops)

	return sigCid, sendErr
}
