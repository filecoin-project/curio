package pdpv0

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/ipfs/go-cid"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipni/go-libipni/ingest/schema"
	"github.com/ipni/go-libipni/metadata"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"github.com/yugabyte/pgx/v5"

	"github.com/filecoin-project/go-commp-utils/zerocomm"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/market/ipni/ipniculib"
	ipnitypes "github.com/filecoin-project/curio/market/ipni/types"
	"github.com/filecoin-project/curio/pdp"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

type pieceGCRemoval struct {
	piece     cid.Cid
	aggregate bool
}

type pieceGCIndexCleaner struct {
	calls  []pieceGCRemoval
	failAt int
}

func (c *pieceGCIndexCleaner) remove(piece cid.Cid, aggregate bool) error {
	c.calls = append(c.calls, pieceGCRemoval{piece: piece, aggregate: aggregate})
	if len(c.calls) == c.failAt {
		return errors.New("injected index cleanup failure")
	}
	return nil
}

func (c *pieceGCIndexCleaner) RemoveIndexes(_ context.Context, piece cid.Cid) error {
	return c.remove(piece, false)
}

func (c *pieceGCIndexCleaner) RemoveAggregateIndex(_ context.Context, piece cid.Cid) error {
	return c.remove(piece, true)
}

type pieceGCFixture struct {
	v1, v2      cid.Cid
	parkedPiece int64
	pieceRef    int64
	pdpRef      int64
	key         crypto.PrivKey
	provider    string
}

func newPieceGCFixture(t *testing.T) (*harmonydb.DB, pieceGCFixture) {
	t.Helper()
	t.Setenv("DEV_CURIO_EXTERNAL_URL", "http://127.0.0.1:12310")
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	piece := pieceGCFixture{v1: zerocomm.ZeroPieceCommitment(abi.PaddedPieceSize(notifyTestPaddedSize).Unpadded())}
	piece.v2, err = commcid.PieceCidV2FromV1(piece.v1, uint64(notifyTestRawSize))
	require.NoError(t, err)
	upload := newNotifyUploadFixture("piece-gc")
	upload.pieceCID = piece.v1.String()
	insertParkedPiece(t, db, &upload, true, false, nil)
	piece.parkedPiece, piece.pieceRef = upload.parkedPiece, upload.pieceRef
	err = db.QueryRow(t.Context(), `
		INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref, created_at, needs_save_cache)
		VALUES ('public', $1, $2, TIMEZONE('UTC', NOW()) - INTERVAL '3 hours', FALSE) RETURNING id`,
		piece.v1.String(), piece.pieceRef).Scan(&piece.pdpRef)
	require.NoError(t, err)

	piece.key, _, err = crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	keyBytes, err := crypto.MarshalPrivateKey(piece.key)
	require.NoError(t, err)
	provider, err := peer.IDFromPublicKey(piece.key.GetPublic())
	require.NoError(t, err)
	piece.provider = provider.String()
	_, err = db.Exec(t.Context(), `INSERT INTO ipni_peerid (sp_id, priv_key, peer_id) VALUES (-2, $1, $2)`, keyBytes, piece.provider)
	require.NoError(t, err)
	return db, piece
}

func insertPieceGCAdvertisement(t *testing.T, db *harmonydb.DB, piece pieceGCFixture, removal bool) {
	t.Helper()
	md, err := metadata.IpfsGatewayHttp{}.MarshalBinary()
	require.NoError(t, err)
	insertPieceGCContext(t, db, piece, ipnitypes.PDP_IPNI_FLAG_PAYLOAD, md, removal)
}

func insertPieceGCPrivateAdvertisement(t *testing.T, db *harmonydb.DB, piece pieceGCFixture) {
	t.Helper()
	md, err := ipnitypes.BuildPieceMetadata(true)
	require.NoError(t, err)
	insertPieceGCContext(t, db, piece, 0, md, false)
}

func insertPieceGCContext(t *testing.T, db *harmonydb.DB, piece pieceGCFixture, flags ipnitypes.PdpIpniFlags, md []byte, removal bool) {
	t.Helper()
	pi := ipnitypes.PdpIpniContext{PieceCID: piece.v2, Flags: flags}
	contextID, err := pi.Marshal()
	require.NoError(t, err)
	var prev *string
	err = db.QueryRow(t.Context(), `SELECT head FROM ipni_head WHERE provider = $1`, piece.provider).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) {
		prev = nil
	} else {
		require.NoError(t, err)
	}
	ad := schema.Advertisement{
		Provider:  piece.provider,
		Addresses: []string{"/ip4/127.0.0.1/tcp/12310/http"},
		ContextID: contextID,
		Metadata:  md,
		Entries:   schema.NoEntries,
		IsRm:      removal,
	}
	if prev != nil {
		prevCID, err := cid.Parse(*prev)
		require.NoError(t, err)
		ad.PreviousID = cidlink.Link{Cid: prevCID}
	}
	require.NoError(t, ad.Sign(piece.key))
	node, err := ad.ToNode()
	require.NoError(t, err)
	link, err := ipniculib.NodeToLink(node, schema.Linkproto)
	require.NoError(t, err)
	var inserted bool
	err = db.QueryRow(t.Context(), `SELECT insert_ad_and_update_head_checked($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		link.(cidlink.Link).Cid.String(), contextID, md, piece.v2.String(), piece.v1.String(), notifyTestPaddedSize,
		removal, piece.provider, ad.Addresses[0], ad.Signature, ad.Entries.String(), prev).Scan(&inserted)
	require.NoError(t, err)
	require.True(t, inserted)
}

func assertPieceGCState(t *testing.T, db *harmonydb.DB, piece pieceGCFixture, refsRemain bool, removalAds int) {
	t.Helper()
	var pdpRef, parkedRef bool
	var ads int
	err := db.QueryRow(t.Context(), `SELECT
		EXISTS(SELECT 1 FROM pdp_piecerefs WHERE id = $1),
		EXISTS(SELECT 1 FROM parked_piece_refs WHERE ref_id = $2),
		(SELECT count(*) FROM ipni WHERE piece_cid = $3 AND is_rm = TRUE)`,
		piece.pdpRef, piece.pieceRef, piece.v1.String()).Scan(&pdpRef, &parkedRef, &ads)
	require.NoError(t, err)
	require.Equal(t, refsRemain, pdpRef, "PDP reference")
	require.Equal(t, refsRemain, parkedRef, "parked reference")
	require.Equal(t, removalAds, ads, "removal advertisements")
}

func insertSharedPieceGCReference(t *testing.T, db *harmonydb.DB, piece pieceGCFixture) int64 {
	t.Helper()
	var id int64
	err := db.QueryRow(t.Context(), `WITH ref AS (
		INSERT INTO parked_piece_refs (piece_id, long_term) VALUES ($1, TRUE) RETURNING ref_id
	) INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref, created_at, needs_save_cache)
		SELECT 'public', $2, ref_id, TIMEZONE('UTC', NOW()), FALSE FROM ref RETURNING id`, piece.parkedPiece, piece.v1.String()).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestPieceGCRemovesPublicAndPrivateContextsSeparately(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	insertPieceGCAdvertisement(t, db, piece, false)
	insertPieceGCPrivateAdvertisement(t, db, piece)

	pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	assertPieceGCState(t, db, piece, true, 2)

	var publicRm, privateRm bool
	err = db.QueryRow(t.Context(), `SELECT is_rm FROM (
			SELECT DISTINCT ON (context_id) context_id, is_rm
			FROM ipni WHERE piece_cid = $1
			ORDER BY context_id, order_number DESC
		) latest WHERE get_byte(context_id, 0) = $2`, piece.v1.String(), int(ipnitypes.PDP_IPNI_FLAG_PAYLOAD)).Scan(&publicRm)
	require.NoError(t, err)
	err = db.QueryRow(t.Context(), `SELECT is_rm FROM (
			SELECT DISTINCT ON (context_id) context_id, is_rm
			FROM ipni WHERE piece_cid = $1
			ORDER BY context_id, order_number DESC
		) latest WHERE get_byte(context_id, 0) = 0`, piece.v1.String()).Scan(&privateRm)
	require.NoError(t, err)
	require.True(t, publicRm)
	require.True(t, privateRm)

	pieces, err = processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	assertPieceGCState(t, db, piece, true, 2)
}

func TestPieceGCLeavesCompletedPieceForParkCleanup(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	_, err := db.Exec(t.Context(), `INSERT INTO hash_space_disk (storage_id, capacity)
		VALUES ('piece-gc-test-disk', 1024)`)
	require.NoError(t, err)
	insertPieceGCAdvertisement(t, db, piece, false)

	pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	cleaner := &pieceGCIndexCleaner{}
	require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
	require.Equal(t, []pieceGCRemoval{{piece: piece.v1}, {piece: piece.v2}, {piece: piece.v2, aggregate: true}}, cleaner.calls)
	assertPieceGCState(t, db, piece, false, 1)

	var complete, unclaimed bool
	var refs, queued, tasks int
	err = db.QueryRow(t.Context(), `SELECT complete, cleanup_task_id IS NULL, ref_count,
		(SELECT count(*) FROM hash_space_delete),
		(SELECT count(*) FROM harmony_task WHERE name = $2)
		FROM parked_pieces WHERE id = $1`, piece.parkedPiece, tasknames.HashSpaceDrop).
		Scan(&complete, &unclaimed, &refs, &queued, &tasks)
	require.NoError(t, err, "PDP GC must leave the parked piece for PiecePark cleanup")
	require.True(t, complete)
	require.True(t, unclaimed)
	require.Zero(t, refs)
	require.Zero(t, queued, "PDP GC must not queue hashspace deletion")
	require.Zero(t, tasks, "PDP GC must not create a hashspace deletion task")
}

func TestPieceGCIndexFailuresRetainReferencesForRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{name: "legacy indexes", failAt: 1},
		{name: "v2 indexes", failAt: 2},
		{name: "aggregate indexes", failAt: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, piece := newPieceGCFixture(t)
			insertPieceGCAdvertisement(t, db, piece, false)
			cfg, keepHours := &config.HTTPConfig{}, config.NewDynamic(2)
			pieces, err := processIPNICleanup(t.Context(), db, cfg, keepHours)
			require.NoError(t, err)
			require.Len(t, pieces, 1)
			assertPieceGCState(t, db, piece, true, 1)

			want := []pieceGCRemoval{{piece: piece.v1}, {piece: piece.v2}, {piece: piece.v2, aggregate: true}}
			cleaner := &pieceGCIndexCleaner{failAt: tc.failAt}
			err = processIndexCleanup(t.Context(), db, cleaner, pieces)
			require.ErrorContains(t, err, "injected index cleanup failure")
			require.Equal(t, want[:tc.failAt], cleaner.calls)
			assertPieceGCState(t, db, piece, true, 1)

			pieces, err = processIPNICleanup(t.Context(), db, cfg, keepHours)
			require.NoError(t, err)
			require.Len(t, pieces, 1)
			assertPieceGCState(t, db, piece, true, 1)
			cleaner.failAt, cleaner.calls = 0, nil
			require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
			require.Equal(t, want, cleaner.calls)
			assertPieceGCState(t, db, piece, false, 1)
		})
	}
}

func TestPieceGCAdvertisementAndSharedReferenceGuards(t *testing.T) {
	for _, tc := range []struct {
		name        string
		advertise   bool
		removal     bool
		shared      bool
		removalAds  int
		deleteIndex bool
	}{
		{name: "existing removal", advertise: true, removal: true, removalAds: 1, deleteIndex: true},
		{name: "no advertisement"},
		{name: "shared reference", advertise: true, shared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, piece := newPieceGCFixture(t)
			if tc.advertise {
				insertPieceGCAdvertisement(t, db, piece, tc.removal)
			}
			var sharedID int64
			if tc.shared {
				sharedID = insertSharedPieceGCReference(t, db, piece)
			}
			pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
			require.NoError(t, err)
			assertPieceGCState(t, db, piece, !tc.shared, tc.removalAds)
			cleaner := &pieceGCIndexCleaner{}
			require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
			if tc.deleteIndex {
				require.Equal(t, []pieceGCRemoval{{piece: piece.v1}, {piece: piece.v2}, {piece: piece.v2, aggregate: true}}, cleaner.calls)
			} else {
				require.Empty(t, cleaner.calls)
			}
			assertPieceGCState(t, db, piece, false, tc.removalAds)
			if tc.shared {
				var exists bool
				require.NoError(t, db.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pdp_piecerefs WHERE id = $1)`, sharedID).Scan(&exists))
				require.True(t, exists)
			}
		})
	}
}

func TestPieceGCNewReferenceProtectsIndexesBetweenPhases(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	insertPieceGCAdvertisement(t, db, piece, false)
	pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	sharedID := insertSharedPieceGCReference(t, db, piece)
	cleaner := &pieceGCIndexCleaner{}
	require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
	require.Empty(t, cleaner.calls)
	assertPieceGCState(t, db, piece, false, 1)
	var exists bool
	require.NoError(t, db.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pdp_piecerefs WHERE id = $1)`, sharedID).Scan(&exists))
	require.True(t, exists)
}

func TestPieceGCTwoEligibleReferencesCleanIndexesOnce(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	insertPieceGCAdvertisement(t, db, piece, false)
	sharedID := insertSharedPieceGCReference(t, db, piece)
	_, err := db.Exec(t.Context(), `UPDATE pdp_piecerefs SET created_at = TIMEZONE('UTC', NOW()) - INTERVAL '3 hours' WHERE id = $1`, sharedID)
	require.NoError(t, err)

	assertCounts := func(wantRefs, wantAds int) {
		t.Helper()
		var pdpRefs, parkedRefs, ads int
		err := db.QueryRow(t.Context(), `SELECT
			(SELECT count(*) FROM pdp_piecerefs WHERE piece_cid = $1),
			(SELECT count(*) FROM parked_piece_refs WHERE piece_id = $2),
			(SELECT count(*) FROM ipni WHERE piece_cid = $1 AND is_rm = TRUE)`,
			piece.v1.String(), piece.parkedPiece).Scan(&pdpRefs, &parkedRefs, &ads)
		require.NoError(t, err)
		require.Equal(t, wantRefs, pdpRefs, "PDP references")
		require.Equal(t, wantRefs, parkedRefs, "parked references")
		require.Equal(t, wantAds, ads, "removal advertisements")
	}
	assertCounts(2, 0)
	pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	assertCounts(1, 1)

	cleaner := &pieceGCIndexCleaner{}
	require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
	require.Equal(t, []pieceGCRemoval{{piece: piece.v1}, {piece: piece.v2}, {piece: piece.v2, aggregate: true}}, cleaner.calls)
	assertCounts(0, 1)
}

func TestPieceGCPendingAddProtectsReferencesBetweenPhases(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	insertPieceGCAdvertisement(t, db, piece, false)
	pieces, err := processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Len(t, pieces, 1)
	assertPieceGCState(t, db, piece, true, 1)

	const PENDING_HASH = "0x0000000000000000000000000000000000000000000000000000000000000001"
	_, err = db.Exec(t.Context(), `INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, 'pending')`, PENDING_HASH)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO pdp_data_set_piece_adds (
		piece, add_message_hash, add_message_index, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref
	) VALUES ($1, $2, 0, $1, 0, $3, $4)`, piece.v1.String(), PENDING_HASH, notifyTestPaddedSize, piece.pdpRef)
	require.NoError(t, err)

	cleaner := &pieceGCIndexCleaner{}
	require.NoError(t, processIndexCleanup(t.Context(), db, cleaner, pieces))
	require.Empty(t, cleaner.calls)
	assertPieceGCState(t, db, piece, true, 1)
	pieces, err = processIPNICleanup(t.Context(), db, &config.HTTPConfig{}, config.NewDynamic(2))
	require.NoError(t, err)
	require.Empty(t, pieces)
}

func TestClearAddIntentWhenRemovedPieceIsLast(t *testing.T) {
	db, piece := newPieceGCFixture(t)
	ctx := t.Context()
	svc := "intent-gc"
	_, err := db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES ($1, $2)`, []byte("intent-gc-key"), svc)
	require.NoError(t, err)

	var dataSetID int64
	err = db.QueryRow(ctx, `SELECT COALESCE(MAX(id), 1000000) + 1 FROM pdp_data_sets`).Scan(&dataSetID)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO pdp_data_sets (id, service, create_message_hash) VALUES ($1, $2, $3)`, dataSetID, svc, "0xintent-gc-create")
	require.NoError(t, err)

	const hash = "0xintentremoved"
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_piece_add_intents (service, data_set, extra_data_hash, signed_hash)
		VALUES ($1, $2, $3, $4)
	`, svc, dataSetID, []byte{9}, hash)
	require.NoError(t, err)

	insertPiece := func(pieceID int64, removed bool) {
		t.Helper()
		_, err := db.Exec(ctx, `
			INSERT INTO pdp_data_set_pieces (
				data_set, piece, add_message_hash, add_message_index, piece_id,
				sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, removed
			) VALUES ($1, $2, $3, 0, $4, $2, 0, $5, $6, $7)
		`, dataSetID, piece.v1.String(), hash, pieceID, notifyTestPaddedSize, piece.pdpRef, removed)
		require.NoError(t, err)
	}
	insertPiece(1, true)
	insertPiece(2, false)

	_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		return true, pdp.ClearAddIntentForRemovedPiece(tx, dataSetID, 1)
	}, harmonydb.OptionRetry())
	require.NoError(t, err)

	var intents int64
	err = db.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_piece_add_intents WHERE signed_hash = $1`, hash).Scan(&intents)
	require.NoError(t, err)
	require.Equal(t, int64(1), intents)

	_, err = db.Exec(ctx, `UPDATE pdp_data_set_pieces SET removed = TRUE WHERE data_set = $1 AND piece_id = 2`, dataSetID)
	require.NoError(t, err)
	_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		return true, pdp.ClearAddIntentForRemovedPiece(tx, dataSetID, 2)
	}, harmonydb.OptionRetry())
	require.NoError(t, err)

	err = db.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_piece_add_intents WHERE signed_hash = $1`, hash).Scan(&intents)
	require.NoError(t, err)
	require.Equal(t, int64(0), intents)

	var piecesLeft int64
	err = db.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_data_set_pieces WHERE data_set = $1`, dataSetID).Scan(&piecesLeft)
	require.NoError(t, err)
	require.Equal(t, int64(0), piecesLeft)
}
