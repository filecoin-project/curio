package webrpc

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-state-types/builtin"

	"github.com/filecoin-project/curio/build"
	"github.com/filecoin-project/curio/lib/filecoinpayment"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/contract/FWSS"
	"github.com/filecoin-project/curio/pdp/paymentstatus"
)

type PDPDataSetListResult struct {
	Items []PDPDataSetSummary `json:"items"`
	Total int                 `json:"total"`
}

type PDPDataSetSummary struct {
	ID                        int64      `json:"id" db:"id"`
	ObjectCount               int64      `json:"objectCount" db:"object_count"`
	SizeBytes                 int64      `json:"sizeBytes" db:"size_bytes"`
	FirstUploadAt             *time.Time `json:"firstUploadAt,omitempty" db:"first_upload_at"`
	ProveAtEpoch              *int64     `json:"proveAtEpoch,omitempty" db:"prove_at_epoch"`
	ChallengeWindow           *int64     `json:"challengeWindow,omitempty" db:"challenge_window"`
	UnrecoverableFailureEpoch *int64     `json:"unrecoverableFailureEpoch,omitempty" db:"unrecoverable_proving_failure_epoch"`
	ProvingStatus             string     `json:"provingStatus"`
	Deleting                  bool       `json:"deleting,omitempty"`
}

type PDPDataSetInteraction struct {
	Kind      string    `json:"kind"`
	TxHash    string    `json:"txHash,omitempty"`
	TaskID    *int64    `json:"taskId,omitempty"`
	Success   *bool     `json:"success,omitempty"`
	Err       string    `json:"err,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	Detail    string    `json:"detail,omitempty"`
}

type PDPDataSetDetail struct {
	ID                        int64                   `json:"id"`
	ObjectCount               int64                   `json:"objectCount"`
	SizeBytes                 int64                   `json:"sizeBytes"`
	FirstUploadAt             *time.Time              `json:"firstUploadAt,omitempty"`
	LifespanSeconds           *int64                  `json:"lifespanSeconds,omitempty"`
	ProveAtEpoch              *int64                  `json:"proveAtEpoch,omitempty"`
	ChallengeWindow           *int64                  `json:"challengeWindow,omitempty"`
	ProvingPeriod             *int64                  `json:"provingPeriod,omitempty"`
	UnrecoverableFailureEpoch *int64                  `json:"unrecoverableFailureEpoch,omitempty"`
	InitReady                 bool                    `json:"initReady"`
	Service                   string                  `json:"service"`
	HeadEpoch                 int64                   `json:"headEpoch"`
	ProvingStatus             string                  `json:"provingStatus"`
	ExploreURL                string                  `json:"exploreUrl,omitempty"`
	PaymentAtRisk             *PDPDataSetAtRiskDetail `json:"paymentAtRisk,omitempty"`
}

// PDPDataSetPayments is chain-derived wallet/payment state for a dataset.
// Loaded separately so the detail page can render DB fields without waiting on RPC.
type PDPDataSetPayments struct {
	Payer             string `json:"payer"`
	Payee             string `json:"payee"`
	ServiceProvider   string `json:"serviceProvider"`
	PdpRailID         string `json:"pdpRailId"`
	PdpEndEpoch       string `json:"pdpEndEpoch"`
	PaymentsRemaining *int64 `json:"paymentsRemaining,omitempty"`
	// FundingUnbounded is set when the payer's funded-until epoch is the chain
	// sentinel for funds that do not run out. PaymentsRemaining is then unset.
	FundingUnbounded bool   `json:"fundingUnbounded,omitempty"`
	AvailableFunds   string `json:"availableFunds"`
	FundedUntilEpoch string `json:"fundedUntilEpoch"`
	LockupPeriod     string `json:"lockupPeriod"`
	PaymentRate      string `json:"paymentRate"`
	// MonthlyIncome is PaymentRate over 30 days in USDFC, before fees.
	MonthlyIncome string `json:"monthlyIncome,omitempty"`
	// FundedDays is whole days until FundedUntilEpoch, unset when the payer's funds have no end.
	FundedDays       *int64     `json:"fundedDays,omitempty"`
	FundedUntilAt    *time.Time `json:"fundedUntilAt,omitempty"`
	ProvenThisPeriod *bool      `json:"provenThisPeriod,omitempty"`
	// RemovedOnChain is set when PDPVerifier no longer holds the data set as live.
	RemovedOnChain bool   `json:"removedOnChain,omitempty"`
	HeadEpoch      int64  `json:"headEpoch"`
	Error          string `json:"error,omitempty"`
}

const pdpDataSetStatsFrom = `
	FROM pdp_data_sets ds
	LEFT JOIN pdp_data_set_pieces dsp ON dsp.data_set = ds.id
	LEFT JOIN pdp_piecerefs pr ON pr.id = dsp.pdp_pieceref`

const pdpDataSetStatsSelect = `
	SELECT
		ds.id,
		COUNT(DISTINCT dsp.piece_id) FILTER (WHERE dsp.removed IS NOT TRUE) AS object_count,
		COALESCE(SUM(CASE WHEN dsp.removed IS NOT TRUE THEN dsp.sub_piece_size ELSE 0 END), 0) AS size_bytes,
		MIN(pr.created_at) AS first_upload_at,
		ds.prove_at_epoch,
		ds.challenge_window,
		ds.unrecoverable_proving_failure_epoch` + pdpDataSetStatsFrom

const pdpDataSetStatsGroupBy = `
	GROUP BY ds.id, ds.prove_at_epoch, ds.challenge_window,
	         ds.unrecoverable_proving_failure_epoch`

// Predefined page queries — harmonyquery only accepts SQL string literals (not fmt-built strings).
const (
	pdpDataSetStatsPageByIDDesc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageByIDAsc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY ds.id ASC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageByObjectsDesc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY object_count DESC, ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageByObjectsAsc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY object_count ASC, ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageBySizeDesc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY size_bytes DESC, ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageBySizeAsc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY size_bytes ASC, ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageByFirstUploadDesc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY first_upload_at DESC NULLS LAST, ds.id DESC
	LIMIT $1 OFFSET $2`
	pdpDataSetStatsPageByFirstUploadAsc = pdpDataSetStatsSelect + pdpDataSetStatsGroupBy + `
	ORDER BY first_upload_at ASC NULLS LAST, ds.id DESC
	LIMIT $1 OFFSET $2`

	pdpDataSetStatsByIDsPageByIDDesc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageByIDAsc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY ds.id ASC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageByObjectsDesc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY object_count DESC, ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageByObjectsAsc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY object_count ASC, ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageBySizeDesc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY size_bytes DESC, ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageBySizeAsc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY size_bytes ASC, ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageByFirstUploadDesc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY first_upload_at DESC NULLS LAST, ds.id DESC
	LIMIT $2 OFFSET $3`
	pdpDataSetStatsByIDsPageByFirstUploadAsc = pdpDataSetStatsSelect + `
	WHERE ds.id = ANY($1)` + pdpDataSetStatsGroupBy + `
	ORDER BY first_upload_at ASC NULLS LAST, ds.id DESC
	LIMIT $2 OFFSET $3`
)

func normalizeDataSetSortBy(sortBy string) string {
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "object_count", "objectcount", "objects":
		return "object_count"
	case "size_bytes", "sizebytes", "size":
		return "size_bytes"
	case "first_upload_at", "firstupload", "first_upload":
		return "first_upload_at"
	default:
		return "id"
	}
}

const pdpDataSetStatsByID = `
	SELECT
		ds.id,
		COUNT(DISTINCT dsp.piece_id) FILTER (WHERE dsp.removed IS NOT TRUE) AS object_count,
		COALESCE(SUM(CASE WHEN dsp.removed IS NOT TRUE THEN dsp.sub_piece_size ELSE 0 END), 0) AS size_bytes,
		MIN(pr.created_at) AS first_upload_at,
		ds.prove_at_epoch,
		ds.challenge_window,
		ds.unrecoverable_proving_failure_epoch
	FROM pdp_data_sets ds
	LEFT JOIN pdp_data_set_pieces dsp ON dsp.data_set = ds.id
	LEFT JOIN pdp_piecerefs pr ON pr.id = dsp.pdp_pieceref
	WHERE ds.id = $1
	GROUP BY ds.id, ds.prove_at_epoch, ds.challenge_window,
	         ds.unrecoverable_proving_failure_epoch`

type pdpDataSetStatsRow struct {
	ID                        int64         `db:"id"`
	ObjectCount               int64         `db:"object_count"`
	SizeBytes                 int64         `db:"size_bytes"`
	FirstUploadAt             sql.NullTime  `db:"first_upload_at"`
	ProveAtEpoch              sql.NullInt64 `db:"prove_at_epoch"`
	ChallengeWindow           sql.NullInt64 `db:"challenge_window"`
	UnrecoverableFailureEpoch sql.NullInt64 `db:"unrecoverable_proving_failure_epoch"`
}

func (a *WebRPC) PDPDataSetList(ctx context.Context, limit, offset int, filter, sortBy string, ascending bool) (PDPDataSetListResult, error) {
	out := PDPDataSetListResult{Items: []PDPDataSetSummary{}}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	sortBy = normalizeDataSetSortBy(sortBy)

	filter = strings.TrimSpace(filter)
	head := a.chainHeadEpoch(ctx)

	if looksLikeEthAddress(filter) {
		addr := common.HexToAddress(filter)
		ids, err := a.localClientDataSetIDs(ctx, addr)
		if err != nil {
			return out, err
		}
		if len(ids) == 0 {
			return out, nil
		}
		out.Total = len(ids)
		rows, err := a.selectDataSetStatsByIDsPage(ctx, ids, limit, offset, sortBy, ascending)
		if err != nil {
			return out, xerrors.Errorf("list datasets by wallet: %w", err)
		}
		out.Items = make([]PDPDataSetSummary, 0, len(rows))
		for _, row := range rows {
			out.Items = append(out.Items, summaryFromStatsRow(row, head))
		}
		return out, a.markDeleting(ctx, out.Items)
	}

	if filter != "" {
		id, err := strconv.ParseInt(filter, 10, 64)
		if err != nil {
			return out, xerrors.Errorf("filter must be a dataset ID or 0x wallet address")
		}
		var rows []pdpDataSetStatsRow
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByID, id)
		if err != nil {
			return out, xerrors.Errorf("list dataset by id: %w", err)
		}
		out.Total = len(rows)
		out.Items = make([]PDPDataSetSummary, 0, len(rows))
		for _, row := range rows {
			out.Items = append(out.Items, summaryFromStatsRow(row, head))
		}
		return out, a.markDeleting(ctx, out.Items)
	}

	err := a.Deps.DB.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_data_sets`).Scan(&out.Total)
	if err != nil {
		return out, xerrors.Errorf("count datasets: %w", err)
	}

	rows, err := a.selectDataSetStatsPage(ctx, limit, offset, sortBy, ascending)
	if err != nil {
		return out, xerrors.Errorf("list datasets: %w", err)
	}

	out.Items = make([]PDPDataSetSummary, 0, len(rows))
	for _, row := range rows {
		out.Items = append(out.Items, summaryFromStatsRow(row, head))
	}
	return out, a.markDeleting(ctx, out.Items)
}

func (a *WebRPC) selectDataSetStatsPage(ctx context.Context, limit, offset int, sortBy string, ascending bool) ([]pdpDataSetStatsRow, error) {
	var rows []pdpDataSetStatsRow
	var err error
	switch {
	case sortBy == "object_count" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByObjectsAsc, limit, offset)
	case sortBy == "object_count":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByObjectsDesc, limit, offset)
	case sortBy == "size_bytes" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageBySizeAsc, limit, offset)
	case sortBy == "size_bytes":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageBySizeDesc, limit, offset)
	case sortBy == "first_upload_at" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByFirstUploadAsc, limit, offset)
	case sortBy == "first_upload_at":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByFirstUploadDesc, limit, offset)
	case ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByIDAsc, limit, offset)
	default:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsPageByIDDesc, limit, offset)
	}
	return rows, err
}

func (a *WebRPC) selectDataSetStatsByIDsPage(ctx context.Context, ids []int64, limit, offset int, sortBy string, ascending bool) ([]pdpDataSetStatsRow, error) {
	var rows []pdpDataSetStatsRow
	var err error
	switch {
	case sortBy == "object_count" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByObjectsAsc, ids, limit, offset)
	case sortBy == "object_count":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByObjectsDesc, ids, limit, offset)
	case sortBy == "size_bytes" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageBySizeAsc, ids, limit, offset)
	case sortBy == "size_bytes":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageBySizeDesc, ids, limit, offset)
	case sortBy == "first_upload_at" && ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByFirstUploadAsc, ids, limit, offset)
	case sortBy == "first_upload_at":
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByFirstUploadDesc, ids, limit, offset)
	case ascending:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByIDAsc, ids, limit, offset)
	default:
		err = a.Deps.DB.Select(ctx, &rows, pdpDataSetStatsByIDsPageByIDDesc, ids, limit, offset)
	}
	return rows, err
}

func (a *WebRPC) PDPDataSetDetail(ctx context.Context, id int64) (*PDPDataSetDetail, error) {
	if id <= 0 {
		return nil, xerrors.Errorf("invalid dataset id")
	}

	var row struct {
		ID                        int64         `db:"id"`
		ObjectCount               int64         `db:"object_count"`
		SizeBytes                 int64         `db:"size_bytes"`
		FirstUploadAt             sql.NullTime  `db:"first_upload_at"`
		ProveAtEpoch              sql.NullInt64 `db:"prove_at_epoch"`
		ChallengeWindow           sql.NullInt64 `db:"challenge_window"`
		ProvingPeriod             sql.NullInt64 `db:"proving_period"`
		UnrecoverableFailureEpoch sql.NullInt64 `db:"unrecoverable_proving_failure_epoch"`
		InitReady                 bool          `db:"init_ready"`
		Service                   string        `db:"service"`
	}
	err := a.Deps.DB.QueryRow(ctx, `
		SELECT
			ds.id,
			COUNT(DISTINCT dsp.piece_id) FILTER (WHERE dsp.removed IS NOT TRUE) AS object_count,
			COALESCE(SUM(CASE WHEN dsp.removed IS NOT TRUE THEN dsp.sub_piece_size ELSE 0 END), 0) AS size_bytes,
			MIN(pr.created_at) AS first_upload_at,
			ds.prove_at_epoch,
			ds.challenge_window,
			ds.proving_period,
			ds.unrecoverable_proving_failure_epoch,
			ds.init_ready,
			ds.service
		FROM pdp_data_sets ds
		LEFT JOIN pdp_data_set_pieces dsp ON dsp.data_set = ds.id
		LEFT JOIN pdp_piecerefs pr ON pr.id = dsp.pdp_pieceref
		WHERE ds.id = $1
		GROUP BY ds.id, ds.prove_at_epoch, ds.challenge_window, ds.proving_period,
		         ds.unrecoverable_proving_failure_epoch, ds.init_ready, ds.service`, id).Scan(
		&row.ID, &row.ObjectCount, &row.SizeBytes, &row.FirstUploadAt,
		&row.ProveAtEpoch, &row.ChallengeWindow, &row.ProvingPeriod,
		&row.UnrecoverableFailureEpoch,
		&row.InitReady, &row.Service)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows) {
			return nil, xerrors.Errorf("dataset %d not found", id)
		}
		return nil, xerrors.Errorf("dataset detail: %w", err)
	}

	detail := &PDPDataSetDetail{
		ID:                        row.ID,
		ObjectCount:               row.ObjectCount,
		SizeBytes:                 row.SizeBytes,
		InitReady:                 row.InitReady,
		Service:                   row.Service,
		ProveAtEpoch:              nullInt64Ptr(row.ProveAtEpoch),
		ChallengeWindow:           nullInt64Ptr(row.ChallengeWindow),
		ProvingPeriod:             nullInt64Ptr(row.ProvingPeriod),
		UnrecoverableFailureEpoch: nullInt64Ptr(row.UnrecoverableFailureEpoch),
	}
	if row.FirstUploadAt.Valid {
		t := row.FirstUploadAt.Time
		detail.FirstUploadAt = &t
		secs := int64(time.Since(t).Seconds())
		if secs < 0 {
			secs = 0
		}
		detail.LifespanSeconds = &secs
	}

	detail.HeadEpoch = a.chainHeadEpoch(ctx)
	detail.ProvingStatus = provingStatusLabel(row.ProveAtEpoch, row.ChallengeWindow, row.UnrecoverableFailureEpoch, detail.HeadEpoch)

	if base, err := urlhelper.GetExternalURL(&a.Deps.Cfg.HTTP); err == nil && base != nil && strings.TrimSpace(base.Host) != "" {
		detail.ExploreURL = strings.TrimRight(base.String(), "/") + "/explore/data-sets/" + strconv.FormatInt(id, 10)
	}

	atRisk, err := a.loadDataSetAtRiskDetail(ctx, id)
	if err != nil {
		return nil, err
	}
	detail.PaymentAtRisk = atRisk

	return detail, nil
}

func (a *WebRPC) PDPDataSetPayments(ctx context.Context, id int64) (*PDPDataSetPayments, error) {
	if id <= 0 {
		return nil, xerrors.Errorf("invalid dataset id")
	}
	out := &PDPDataSetPayments{
		AvailableFunds:   "—",
		FundedUntilEpoch: "—",
		LockupPeriod:     "—",
		PaymentRate:      "—",
	}
	out.HeadEpoch = a.chainHeadEpoch(ctx)

	// Bound chain RPCs so a stuck eth client cannot hang the UI forever.
	chainCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	a.enrichDataSetFWSS(chainCtx, id, out)
	if out.Payer == "" && out.PdpRailID == "" {
		out.Error = "chain payment data unavailable"
	}
	out.RemovedOnChain = a.dataSetRemovedOnChain(chainCtx, id)
	return out, nil
}

// dataSetRemovedOnChain reports whether PDPVerifier no longer holds the data
// set as live. A failed read counts as not removed.
func (a *WebRPC) dataSetRemovedOnChain(ctx context.Context, id int64) bool {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return false
	}
	verifier, err := contract.NewPDPVerifier(contract.ContractAddresses().PDPVerifier, eclient)
	if err != nil {
		return false
	}
	live, err := verifier.DataSetLive(contract.EthCallOpts(ctx), big.NewInt(id))
	if err != nil {
		log.Warnw("PDPDataSetPayments: DataSetLive", "id", id, "error", err)
		return false
	}
	return !live
}

// monthlyIncome formats what a rail pays over 30 days at its per-epoch rate.
// A terminated rail keeps its rate until final settlement.
func monthlyIncome(rail filecoinpayment.PaymentsRailView, head int64) string {
	if rail.PaymentRate == nil || rail.PaymentRate.Sign() <= 0 {
		return ""
	}
	if rail.EndEpoch != nil && rail.EndEpoch.Sign() > 0 {
		if head <= 0 {
			return ""
		}
		if rail.EndEpoch.Cmp(big.NewInt(head)) <= 0 {
			return formatUsdfc(big.NewInt(0))
		}
	}
	return formatUsdfc(new(big.Int).Mul(rail.PaymentRate, big.NewInt(30*builtin.EpochsInDay)))
}

// MAX_DATED_EPOCHS is the furthest ahead of the chain head an epoch can be
// turned into a date without overflowing time.Duration.
const MAX_DATED_EPOCHS = int64(math.MaxInt64 / (time.Duration(build.BlockDelaySecs) * time.Second))

// fundsHaveNoEnd reports the chain sentinel for a payer whose funds do not run
// out: funded-until is set and does not fit in an int64.
func fundsHaveNoEnd(fundedUntil *big.Int) bool {
	return fundedUntil != nil && !fundedUntil.IsInt64()
}

// paymentsRemaining counts whole lockup periods from head until fundedUntil.
// It returns nil when fundedUntil or lockup is missing, lockup is not a
// positive int64, head is unknown, or fundedUntil is not an int64.
func paymentsRemaining(fundedUntil, lockup *big.Int, head int64) *int64 {
	if fundedUntil == nil || !fundedUntil.IsInt64() || lockup == nil || !lockup.IsInt64() || lockup.Sign() <= 0 || head <= 0 {
		return nil
	}
	remaining := fundedUntil.Int64() - head
	if remaining < 0 {
		remaining = 0
	}
	left := remaining / lockup.Int64()
	return &left
}

// fundedDays returns the whole days left until fundedUntil, or nil when the
// epoch is too far out to date, as it is for a payer whose funds have no end.
func fundedDays(fundedUntil *big.Int, head int64) *int64 {
	if fundedUntil == nil || !fundedUntil.IsInt64() || head <= 0 {
		return nil
	}
	left := max(fundedUntil.Int64()-head, 0)
	if left > MAX_DATED_EPOCHS {
		return nil
	}
	days := left / builtin.EpochsInDay
	return &days
}

func (a *WebRPC) PDPDataSetInteractions(ctx context.Context, id int64) ([]PDPDataSetInteraction, error) {
	if id <= 0 {
		return nil, xerrors.Errorf("invalid dataset id")
	}
	return a.dataSetInteractions(ctx, id)
}

func (a *WebRPC) enrichDataSetFWSS(ctx context.Context, id int64, out *PDPDataSetPayments) {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return
	}
	serviceAddr := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService
	viewAddr, err := contract.ResolveViewAddress(ctx, serviceAddr, eclient)
	if err != nil {
		log.Warnw("PDPDataSetPayments: resolve FWSS view", "error", err)
		return
	}
	fwssView, err := FWSS.NewFilecoinWarmStorageServiceStateView(viewAddr, eclient)
	if err != nil {
		return
	}

	info, err := fwssView.GetDataSet(contract.EthCallOpts(ctx), big.NewInt(id))
	if err != nil {
		log.Warnw("PDPDataSetPayments: GetDataSet", "id", id, "error", err)
		return
	}
	out.Payer = info.Payer.Hex()
	out.Payee = info.Payee.Hex()
	out.ServiceProvider = info.ServiceProvider.Hex()
	if info.PdpRailId != nil {
		out.PdpRailID = info.PdpRailId.String()
	}
	if info.PdpEndEpoch != nil {
		out.PdpEndEpoch = info.PdpEndEpoch.String()
	}

	if proven, perr := fwssView.ProvenThisPeriod(contract.EthCallOpts(ctx), big.NewInt(id)); perr == nil {
		out.ProvenThisPeriod = &proven
	}

	if info.PdpRailId == nil || info.PdpRailId.Sign() == 0 {
		return
	}

	paymentAddr, err := filecoinpayment.PaymentContractAddress()
	if err != nil {
		return
	}
	payments, err := filecoinpayment.NewPayments(paymentAddr, eclient)
	if err != nil {
		return
	}

	rail, err := payments.GetRail(contract.EthCallOpts(ctx), info.PdpRailId)
	if err != nil {
		log.Warnw("PDPDataSetPayments: GetRail", "rail", info.PdpRailId, "error", err)
		return
	}
	if rail.LockupPeriod != nil {
		out.LockupPeriod = rail.LockupPeriod.String()
	}
	if rail.PaymentRate != nil {
		out.PaymentRate = rail.PaymentRate.String()
		out.MonthlyIncome = monthlyIncome(rail, out.HeadEpoch)
	}

	acct, err := payments.GetAccountInfoIfSettled(contract.EthCallOpts(ctx), rail.Token, info.Payer)
	if err != nil {
		log.Warnw("PDPDataSetPayments: GetAccountInfoIfSettled", "error", err)
		return
	}
	if acct.AvailableFunds != nil {
		out.AvailableFunds = formatUsdfc(acct.AvailableFunds)
	}
	if fundsHaveNoEnd(acct.FundedUntilEpoch) {
		out.FundingUnbounded = true
	} else if acct.FundedUntilEpoch != nil {
		out.FundedUntilEpoch = acct.FundedUntilEpoch.String()
		out.FundedDays = fundedDays(acct.FundedUntilEpoch, out.HeadEpoch)
		if out.FundedDays != nil {
			blockDelay := time.Duration(build.BlockDelaySecs) * time.Second
			out.FundedUntilAt = epochToCalendarTime(a.chainHeadTime(ctx), out.HeadEpoch, acct.FundedUntilEpoch.Int64(), blockDelay)
		}
		out.PaymentsRemaining = paymentsRemaining(acct.FundedUntilEpoch, rail.LockupPeriod, out.HeadEpoch)
	}
}

func (a *WebRPC) dataSetInteractions(ctx context.Context, id int64) ([]PDPDataSetInteraction, error) {
	type txRow struct {
		TxHash     string         `db:"tx_hash"`
		SendReason sql.NullString `db:"send_reason"`
		SendTime   time.Time      `db:"send_time"`
		Success    sql.NullBool   `db:"tx_success"`
	}

	// Cap piece-add hashes — joining every historical add against message_sends_eth
	// with LOWER(TRIM(...)) was scanning huge sets (26s+). Prefer create/challenge
	// plus a small recent sample.
	// Restrict to send_success=TRUE so the planner can use the existing partial
	// idx_message_sends_eth_signed_hash_norm (reorg-check index). Dataset-linked
	// hashes are from broadcast sends, so this matches what we want to show.
	// Interaction Success is on-chain outcome (message_waits_eth.tx_success), not
	// broadcast success (message_sends_eth.send_success).
	var txs []txRow
	err := a.Deps.DB.Select(ctx, &txs, `
		WITH hashes AS (
			SELECT LOWER(TRIM(BOTH FROM create_message_hash)) AS h
			FROM pdp_data_sets
			WHERE id = $1 AND create_message_hash IS NOT NULL AND create_message_hash != ''
			UNION
			SELECT LOWER(TRIM(BOTH FROM challenge_request_msg_hash))
			FROM pdp_data_sets
			WHERE id = $1 AND challenge_request_msg_hash IS NOT NULL AND challenge_request_msg_hash != ''
			UNION
			SELECT LOWER(TRIM(BOTH FROM add_message_hash))
			FROM (
				SELECT add_message_hash
				FROM pdp_data_set_pieces
				WHERE data_set = $1 AND add_message_hash IS NOT NULL
				ORDER BY piece_id DESC
				LIMIT 15
			) recent_pieces
			UNION
			SELECT LOWER(TRIM(BOTH FROM add_message_hash))
			FROM (
				SELECT DISTINCT add_message_hash
				FROM pdp_data_set_piece_adds
				WHERE data_set = $1 AND add_message_hash IS NOT NULL
				LIMIT 15
			) recent_adds
		)
		SELECT mse.signed_hash AS tx_hash,
		       mse.send_reason,
		       mse.send_time,
		       mwe.tx_success
		FROM hashes h
		JOIN message_sends_eth mse
		  ON mse.send_success = TRUE
		 AND mse.signed_hash IS NOT NULL
		 AND LOWER(TRIM(BOTH FROM mse.signed_hash)) = h.h
		LEFT JOIN message_waits_eth mwe
		  ON mwe.signed_tx_hash = h.h
		ORDER BY mse.send_time DESC
		LIMIT 10`, id)
	if err != nil {
		return nil, xerrors.Errorf("interaction txs: %w", err)
	}

	out := make([]PDPDataSetInteraction, 0, 15)
	for _, tx := range txs {
		kind := "eth-tx"
		if tx.SendReason.Valid && tx.SendReason.String != "" {
			kind = tx.SendReason.String
		}
		inter := PDPDataSetInteraction{
			Kind:      kind,
			TxHash:    tx.TxHash,
			Timestamp: tx.SendTime,
		}
		if tx.Success.Valid {
			v := tx.Success.Bool
			inter.Success = &v
		}
		out = append(out, inter)
	}

	type proveRow struct {
		TaskID  int64     `db:"task_id"`
		Result  bool      `db:"result"`
		Err     string    `db:"err"`
		WorkEnd time.Time `db:"work_end"`
	}
	var proves []proveRow
	// pdp_prove_tasks only exists while the prove task is in-flight (CASCADE delete on
	// harmony_task completion). Do NOT join it to harmony_task_history in one statement:
	// ORDER BY h.work_end LIMIT N makes the planner scan all of history probing for
	// matches (minutes when the dataset has no in-flight prove rows).
	var proveTaskIDs []int64
	err = a.Deps.DB.Select(ctx, &proveTaskIDs, `
		SELECT task_id FROM pdp_prove_tasks WHERE data_set = $1`, id)
	if err != nil {
		return nil, xerrors.Errorf("prove task ids: %w", err)
	}
	if len(proveTaskIDs) > 0 {
		err = a.Deps.DB.Select(ctx, &proves, `
			SELECT h.task_id,
			       (h.result AND (h.err IS NULL OR h.err = '')) AS result,
			       COALESCE(h.err, '') AS err,
			       h.work_end
			FROM harmony_task_history h
			WHERE h.task_id = ANY($1)
			ORDER BY h.work_end DESC
			LIMIT 10`, proveTaskIDs)
		if err != nil {
			return nil, xerrors.Errorf("prove interactions: %w", err)
		}
	}
	if len(proves) == 0 {
		// Completed proves: recover dataset from err text ("dataset <id>") over a
		// name+time window that can use harmony_task_history work_end/name indexes.
		// Filter in Go — ILIKE '%dataset N%' can't use those indexes well either.
		// Successful completed proves have empty err so they cannot be recovered here.
		var recent []proveRow
		err = a.Deps.DB.Select(ctx, &recent, `
			SELECT h.task_id,
			       (h.result AND (h.err IS NULL OR h.err = '')) AS result,
			       COALESCE(h.err, '') AS err,
			       h.work_end
			FROM harmony_task_history h
			WHERE h.name IN ('PDPv0_Prove', 'PDPProve')
			  AND h.work_end > CURRENT_TIMESTAMP - INTERVAL '14 days'
			  AND h.err IS NOT NULL AND h.err <> ''
			ORDER BY h.work_end DESC
			LIMIT 500`)
		if err != nil {
			return nil, xerrors.Errorf("prove history interactions: %w", err)
		}
		for _, p := range recent {
			dsID, ok := parseDataSetIDFromErr(p.Err)
			if !ok || dsID != id {
				continue
			}
			proves = append(proves, p)
			if len(proves) >= 10 {
				break
			}
		}
	}
	for _, p := range proves {
		succ := p.Result
		tid := p.TaskID
		out = append(out, PDPDataSetInteraction{
			Kind:      "prove",
			TaskID:    &tid,
			Success:   &succ,
			Err:       cleanHistoryErr(p.Err),
			Timestamp: p.WorkEnd,
		})
	}

	// Sort newest first and cap.
	sort.Slice(out, func(i, j int) bool {
		return out[i].Timestamp.After(out[j].Timestamp)
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out, nil
}

// chainHeadEpoch returns the Filecoin head height for proving-status labels.
// Prefer this over NetSummary, which aggregates peers/bandwidth across all nodes.
func (a *WebRPC) chainHeadEpoch(ctx context.Context) int64 {
	head, err := a.Deps.Chain.ChainHead(ctx)
	if err != nil || head == nil {
		return 0
	}
	return int64(head.Height())
}

func (a *WebRPC) fwssView(ctx context.Context) (*FWSS.FilecoinWarmStorageServiceStateView, error) {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, err
	}
	serviceAddr := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService
	viewAddr, err := contract.ResolveViewAddress(ctx, serviceAddr, eclient)
	if err != nil {
		return nil, err
	}
	return FWSS.NewFilecoinWarmStorageServiceStateView(viewAddr, eclient)
}

// clientDataSetIDPageSize is how many on-chain dataset IDs to fetch per eth_call.
// IDs-only ClientDataSets is cheap; keep pages modest to stay under EthCallTimeout.
const clientDataSetIDPageSize = 200

// localClientDataSetIDs pages ClientDataSets (IDs only) for payer and keeps those
// present in this SP's pdp_data_sets table.
func (a *WebRPC) localClientDataSetIDs(ctx context.Context, client common.Address) ([]int64, error) {
	view, err := a.fwssView(ctx)
	if err != nil {
		return nil, xerrors.Errorf("FWSS view: %w", err)
	}

	local := make([]int64, 0)
	for offset := 0; ; offset += clientDataSetIDPageSize {
		page, err := view.ClientDataSets(
			contract.EthCallOpts(ctx),
			client,
			big.NewInt(int64(offset)),
			big.NewInt(int64(clientDataSetIDPageSize)),
		)
		if err != nil {
			return nil, xerrors.Errorf("ClientDataSets: %w", err)
		}
		if len(page) == 0 {
			break
		}

		ids := make([]int64, 0, len(page))
		for _, id := range page {
			if id != nil {
				ids = append(ids, id.Int64())
			}
		}
		if len(ids) > 0 {
			var found []int64
			err = a.Deps.DB.Select(ctx, &found, `SELECT id FROM pdp_data_sets WHERE id = ANY($1)`, ids)
			if err != nil {
				return nil, xerrors.Errorf("filter datasets by wallet: %w", err)
			}
			local = append(local, found...)
		}

		if len(page) < clientDataSetIDPageSize {
			break
		}
	}
	return local, nil
}

// PDPDataSetFindByTxHash resolves a create tx hash to a local dataset id.
func (a *WebRPC) PDPDataSetFindByTxHash(ctx context.Context, txHash string) (int64, error) {
	txHash = strings.TrimSpace(txHash)
	if !looksLikeTxHash(txHash) {
		return 0, xerrors.Errorf("invalid tx hash")
	}
	norm := strings.ToLower(txHash)

	var id int64
	err := a.Deps.DB.QueryRow(ctx, `
		SELECT id FROM pdp_data_sets
		WHERE LOWER(TRIM(BOTH FROM create_message_hash)) = $1
		LIMIT 1`, norm).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows) {
			return 0, xerrors.Errorf("no dataset found for create tx %s", norm)
		}
		return 0, xerrors.Errorf("lookup dataset by tx hash: %w", err)
	}
	return id, nil
}

// PDPDataSetRequestDeletion queues a dataset for deletion on the operator's
// behalf. A pipeline row that nobody requested is taken over; a dataset whose
// deletion a client or the operator already requested is rejected.
func (a *WebRPC) PDPDataSetRequestDeletion(ctx context.Context, id int64) error {
	if id <= 0 {
		return xerrors.Errorf("invalid dataset id")
	}

	var exists bool
	err := a.Deps.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pdp_data_sets WHERE id = $1)`, id).Scan(&exists)
	if err != nil {
		return xerrors.Errorf("lookup dataset: %w", err)
	}
	if !exists {
		return xerrors.Errorf("dataset %d not found", id)
	}

	n, err := a.Deps.DB.Exec(ctx, `
		INSERT INTO pdp_delete_data_set (id, operator_requested_deletion, termination_requested_at)
		VALUES ($1, TRUE, NOW())
		ON CONFLICT (id) DO UPDATE
		SET operator_requested_deletion = TRUE,
		    termination_requested_at = NOW()
		WHERE pdp_delete_data_set.client_requested_termination = FALSE
		  AND pdp_delete_data_set.operator_requested_deletion = FALSE`, id)
	if err != nil {
		return xerrors.Errorf("request dataset deletion: %w", err)
	}
	paymentstatus.DefaultResolver.Invalidate(id)
	if n == 0 {
		return xerrors.Errorf("deletion of dataset %d was already requested", id)
	}
	return nil
}

func summaryFromStatsRow(row pdpDataSetStatsRow, head int64) PDPDataSetSummary {
	s := PDPDataSetSummary{
		ID:                        row.ID,
		ObjectCount:               row.ObjectCount,
		SizeBytes:                 row.SizeBytes,
		ProveAtEpoch:              nullInt64Ptr(row.ProveAtEpoch),
		ChallengeWindow:           nullInt64Ptr(row.ChallengeWindow),
		UnrecoverableFailureEpoch: nullInt64Ptr(row.UnrecoverableFailureEpoch),
	}
	if row.FirstUploadAt.Valid {
		t := row.FirstUploadAt.Time
		s.FirstUploadAt = &t
	}
	s.ProvingStatus = provingStatusLabel(row.ProveAtEpoch, row.ChallengeWindow, row.UnrecoverableFailureEpoch, head)
	return s
}

func provingStatusLabel(proveAt, window sql.NullInt64, unrecoverable sql.NullInt64, head int64) string {
	if unrecoverable.Valid {
		return "unrecoverable"
	}
	if !proveAt.Valid {
		return "uninit"
	}
	start := proveAt.Int64
	w := int64(0)
	if window.Valid {
		w = window.Int64
	}
	deadline := start + w
	if head < start {
		return "scheduled"
	}
	if head <= deadline {
		return "in-window"
	}
	return "overdue"
}

func looksLikeEthAddress(s string) bool {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	if looksLikeTxHash(s) {
		return false
	}
	return common.IsHexAddress(s)
}

func looksLikeTxHash(s string) bool {
	if len(s) != 66 {
		return false
	}
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	for _, c := range s[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
