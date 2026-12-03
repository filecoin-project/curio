package pdp

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/contract/FWSS"
)

type terminateTestChain struct {
	ethchain.EthClient
	t         *testing.T
	responses map[string][]byte
}

func (c *terminateTestChain) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	response, ok := c.responses[string(msg.Data)]
	require.True(c.t, ok, "unexpected contract call: %x", msg.Data)
	return response, nil
}

func (c *terminateTestChain) set(metadata *bind.MetaData, method string, result any, args ...any) {
	c.t.Helper()
	parsed, err := metadata.GetAbi()
	require.NoError(c.t, err)
	call, err := parsed.Pack(method, args...)
	require.NoError(c.t, err)
	response, err := parsed.Methods[method].Outputs.Pack(result)
	require.NoError(c.t, err)
	c.responses[string(call)] = response
}

func (c *terminateTestChain) setDataSet(dataSetID uint64, railID int64, live bool) {
	id := new(big.Int).SetUint64(dataSetID)
	zero := big.NewInt(0)
	c.set(FWSS.FilecoinWarmStorageServiceStateViewMetaData, "getDataSet", FWSS.FilecoinWarmStorageServiceDataSetInfoView{
		PdpRailId:       big.NewInt(railID),
		CacheMissRailId: zero,
		CdnRailId:       zero,
		CommissionBps:   zero,
		ClientDataSetId: zero,
		PdpEndEpoch:     zero,
		ProviderId:      zero,
		DataSetId:       id,
	}, id)
	c.set(contract.PDPVerifierMetaData, "dataSetLive", live, id)
}

func TestHandleTerminateDataSet_DeletedOnChain(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	contract.SetAddresses(contract.Addresses{FWSService: common.HexToAddress("0x00000000000000000000000000000000000f5501")})
	chain := &terminateTestChain{t: t, responses: make(map[string][]byte)}
	chain.set(contract.ContractWithViewMetaData, "viewContractAddress", common.HexToAddress("0x00000000000000000000000000000000000f5502"))
	chain.set(FWSS.FilecoinWarmStorageServiceMetaData, "VERSION", "1.7.0")

	const deleted, live = uint64(990101), uint64(990102)
	chain.setDataSet(deleted, 0, false)
	chain.setDataSet(live, 7, true)

	p := &PDPService{Auth: &NullAuth{}, db: db, ethClient: chain}
	terminate := func(dataSetID uint64) (*httptest.ResponseRecorder, int) {
		t.Helper()
		ensurePullTestDataSet(t, db, dataSetID, "public")

		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"extraData":"0x01"}`))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("dataSetId", strconv.FormatUint(dataSetID, 10))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		p.handleTerminateDataSet(rec, req)

		var queued int
		require.NoError(t, db.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_delete_data_set WHERE id = $1`, int64(dataSetID)).Scan(&queued))
		return rec, queued
	}

	rec, queued := terminate(deleted)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "already deleted on chain")
	require.Zero(t, queued)

	rec, queued = terminate(live)
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.Equal(t, 1, queued)
}
