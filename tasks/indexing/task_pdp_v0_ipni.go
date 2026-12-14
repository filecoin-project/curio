package indexing

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/ipld/go-ipld-prime"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipni/go-libipni/ingest/schema"
	"github.com/ipni/go-libipni/metadata"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multihash"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/passcall"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/market/ipni/chunker"
	"github.com/filecoin-project/curio/market/ipni/ipniculib"
	"github.com/filecoin-project/curio/market/ipni/types"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

// PieceSpaceChecker reports open-pieces and acl-pieces membership for a piece CID v2.
type PieceSpaceChecker interface {
	PieceInSpaces(ctx context.Context, pc cid.Cid) (inOpen, inACL bool, err error)
}

// pieceOpener reads a placed piece. CachedPieceReader implements it and PieceSpaceChecker.
type pieceOpener interface {
	ReadPieceOrACL(ctx context.Context, pc cid.Cid, retrieval bool) (storiface.Reader, uint64, bool, error)
}

const (
	PDP_v0_SP_ID = -2 // This is the SP ID for PDP in the IPNI table

	// unplacedIPNIWait is how long schedule leaves an unplaced piece alone.
	// Placement has not chosen open-pieces or acl-pieces yet.
	unplacedIPNIWait = time.Minute
)

type PDPV0IPNITask struct {
	db     *harmonydb.DB
	cfg    *config.CurioConfig
	max    taskhelp.Limiter
	idx    *indexstore.IndexStore
	spaces PieceSpaceChecker
	pieces pieceOpener
}

func NewPDPV0IPNITask(db *harmonydb.DB, cfg *config.CurioConfig, max taskhelp.Limiter, idx *indexstore.IndexStore, spaces PieceSpaceChecker) *PDPV0IPNITask {
	var pieces pieceOpener
	if opener, ok := spaces.(pieceOpener); ok {
		pieces = opener
	}
	return &PDPV0IPNITask{
		db:     db,
		cfg:    cfg,
		max:    max,
		idx:    idx,
		spaces: spaces,
		pieces: pieces,
	}
}

func (P *PDPV0IPNITask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var tasks []struct {
		ID       int64  `db:"id"`
		PieceCID string `db:"piece_cid"`
		Size     int64  `db:"piece_padded_size"`
		RawSize  int64  `db:"piece_raw_size"`
		Prov     string `db:"peer_id"`
		Epoch    int64  `db:"ipni_epoch"`
	}

	err = P.db.Select(ctx, &tasks, `
									SELECT
										pr.id,
										pr.piece_cid,
										pp.piece_padded_size,
										pp.piece_raw_size,
										ipni_peer.peer_id,
										pr.ipni_epoch
									FROM
										pdp_piecerefs pr
									JOIN parked_piece_refs ppr ON pr.piece_ref = ppr.ref_id
									JOIN parked_pieces pp ON ppr.piece_id = pp.id
									CROSS JOIN ipni_peerid ipni_peer
									WHERE
										pr.ipni_task_id = $1
										AND ipni_peer.sp_id = $2`, taskID, PDP_v0_SP_ID)
	if err != nil {
		return false, xerrors.Errorf("getting ipni task params: %w", err)
	}

	if len(tasks) != 1 {
		return false, xerrors.Errorf("expected 1 ipni task params, got %d", len(tasks))
	}

	task := tasks[0]

	pcid, err := cid.Parse(task.PieceCID)
	if err != nil {
		return false, xerrors.Errorf("parsing piece CID: %w", err)
	}

	// Convert to PieceCIDv2 for IPNI ContextID
	pcidV2, err := commcid.PieceCidV2FromV1(pcid, uint64(task.RawSize))
	if err != nil {
		return false, xerrors.Errorf("converting piece CID to v2: %w", err)
	}

	var latestIsRm bool
	var latestCtx []byte
	err = P.db.QueryRow(ctx, `SELECT is_rm, context_id FROM ipni
		WHERE piece_cid = $1 AND piece_size = $2 AND provider = $3
		ORDER BY order_number DESC LIMIT 1`, task.PieceCID, task.Size, task.Prov).Scan(&latestIsRm, &latestCtx)
	hasLatest := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, xerrors.Errorf("checking if piece is already published: %w", err)
	}

	// Legacy private ads used flags 0x03. Replace each once. The replacement is
	// the private context only; a public ad is a later run.
	legacy := hasLatest && !latestIsRm && types.ContextEncrypted(latestCtx, pcidV2)

	want, unplaced, err := P.pieceAds(ctx, pcidV2)
	if err != nil {
		return false, err
	}
	if unplaced {
		if !legacy {
			return P.deferUnplaced(ctx, taskID, task.ID, task.PieceCID)
		}
		want = types.IPNIAds{Private: true}
	}

	pubCtx, err := types.PayloadContextID(pcidV2)
	if err != nil {
		return false, xerrors.Errorf("marshaling public context: %w", err)
	}
	privCtx, err := types.PieceContextID(pcidV2)
	if err != nil {
		return false, xerrors.Errorf("marshaling private context: %w", err)
	}
	privRootCtx, err := types.PrivateRootContextID(pcidV2)
	if err != nil {
		return false, xerrors.Errorf("marshaling private root context: %w", err)
	}
	pubPieceCtx, err := types.PublicPieceContextID(pcidV2)
	if err != nil {
		return false, xerrors.Errorf("marshaling public piece context: %w", err)
	}

	// One run publishes one ad. Removals of a context whose copy is gone come
	// first. A payload-context row with metadata 0x0922 is the previous private
	// format, not a finished public payload ad.
	var step ipniStep
	var publicAd, privateAd, privateRootAd, publicPieceAd contextAd
	if legacy {
		// The replacement is the private piece CID. The root ad is the next run.
		step = ipniStep{publish: true, kind: adPrivatePiece, private: true, again: true}
	} else {
		view, err := P.loadIPNIView(ctx, task.PieceCID, task.Size, task.Prov, pubCtx, privCtx, privRootCtx, pubPieceCtx)
		if err != nil {
			return false, err
		}
		publicAd = view.payload
		privateAd = view.privatePiece
		privateRootAd = view.privateRoot
		publicPieceAd = view.publicPiece
		step = planIPNIStep(want, view)
	}
	if step.noop {
		_, err = P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			if err := P.recordCompletion(tx, taskID, task.ID, false, task.Epoch); err != nil {
				return false, xerrors.Errorf("recording IPNI task completion: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return false, err
		}
		ilog.Infow("IPNI task already published", "task_id", taskID, "piece_cid", task.PieceCID)
		return true, nil
	}

	// 0x0922 selects /download/{pieceCid}. Every ad for this provider carries the
	// host root, so a later public ad cannot replace the retrieval address.
	var iContext []byte
	var md []byte
	var explicit []multihash.Multihash
	var slot int
	switch step.kind {
	case adPrivatePiece:
		iContext = privCtx
		if step.publish {
			explicit = []multihash.Multihash{pcidV2.Hash()}
			slot = ipniSlotPrivatePiece
			md, err = types.BuildPieceMetadata(true)
		} else {
			md = privateAd.metadata
		}
	case adPrivateRoot:
		iContext = privRootCtx
		if step.publish {
			root, rerr := P.readCarRoot(ctx, pcidV2)
			if rerr != nil {
				return false, rerr
			}
			explicit = []multihash.Multihash{root.Hash()}
			slot = ipniSlotPrivateRoot
			md, err = types.BuildPieceMetadata(true)
		} else {
			md = privateRootAd.metadata
		}
	case adPublicPiece:
		iContext = pubPieceCtx
		if step.publish {
			explicit = []multihash.Multihash{pcidV2.Hash()}
			slot = ipniSlotPublicPiece
			md, err = metadata.FilecoinPieceHttp{}.MarshalBinary()
		} else {
			md = publicPieceAd.metadata
		}
	default:
		iContext = pubCtx
		if step.publish {
			md, err = types.BuildPieceMetadata(false)
		} else {
			md = publicAd.metadata
		}
	}
	if err != nil {
		return false, xerrors.Errorf("marshaling metadata: %w", err)
	}
	if !step.publish && len(md) == 0 {
		md, err = types.BuildPieceMetadata(false)
		if err != nil {
			return false, xerrors.Errorf("marshaling removal metadata: %w", err)
		}
	}

	// Note: Till now we were saving everything with pcid1 and from now on it would be pcid2
	// server-chunker is backward compatible-aware so older pcid1 should still be served fine
	var lnk ipld.Link
	if step.publish {
		if step.kind == adPayload {
			lnk, err = P.chunkPieceEntries(ctx, pcidV2, false, stillOwned)
		} else {
			lnk, err = P.chunkExplicit(ctx, pcidV2, explicit, slot, stillOwned)
		}
		if err != nil {
			return false, err
		}
		if lnk == nil {
			return false, nil
		}
	} else {
		lnk = schema.NoEntries
	}

	for range ipniHeadCASRetries {
		if !stillOwned() {
			return false, nil
		}

		var prev string
		err = P.db.QueryRow(ctx, `SELECT head FROM ipni_head WHERE provider = $1`, task.Prov).Scan(&prev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, xerrors.Errorf("querying previous head: %w", err)
		}

		var privKey []byte
		err = P.db.QueryRow(ctx, `SELECT priv_key FROM ipni_peerid WHERE sp_id = $1`, PDP_v0_SP_ID).Scan(&privKey)
		if err != nil {
			return false, xerrors.Errorf("failed to get private ipni-libp2p key: %w", err)
		}

		pkey, err := crypto.UnmarshalPrivateKey(privKey)
		if err != nil {
			return false, xerrors.Errorf("unmarshaling private key: %w", err)
		}

		host, err := urlhelper.GetExternalURL(&P.cfg.HTTP)
		if err != nil {
			return false, xerrors.Errorf("getting external URL for IPNI: %w", err)
		}
		addr, err := urlhelper.FromURLWithPort(host)
		if err != nil {
			return false, xerrors.Errorf("converting URL to multiaddr: %w", err)
		}
		addrs := []string{addr.String()}
		if legacy {
			ilog.Infow("Replacing legacy encrypted IPNI ad", "piece", pcidV2, "provider", task.Prov, "addr", addr.String(), "task", taskID, "kind", step.kind)
		} else if !step.publish {
			ilog.Infow("Removing IPNI context", "piece", pcidV2, "provider", task.Prov, "addr", addr.String(), "task", taskID, "kind", step.kind)
		} else {
			ilog.Infow("Announcing piece to IPNI", "piece", pcidV2, "provider", task.Prov, "addr", addr.String(), "task", taskID, "kind", step.kind)
		}

		var publicMD []byte
		if legacy {
			publicMD, err = types.BuildPieceMetadata(false)
			if err != nil {
				return false, xerrors.Errorf("marshaling removal metadata: %w", err)
			}
		}

		comm, err := P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			chainPrev := prev
			if legacy {
				// Removal retires the encrypted ContextID. The ad below is the private one.
				rmAddr, err := urlhelper.FromURLWithPort(host)
				if err != nil {
					return false, xerrors.Errorf("converting removal URL to multiaddr: %w", err)
				}
				rm := schema.Advertisement{
					Provider:  task.Prov,
					Entries:   schema.NoEntries,
					ContextID: latestCtx,
					Metadata:  publicMD,
					IsRm:      true,
					Addresses: []string{rmAddr.String()},
				}
				rmCID, inserted, err := insertSignedAd(tx, pkey, chainPrev, &rm, pcidV2.String(), task.PieceCID, task.Size)
				if err != nil {
					return false, err
				}
				if !inserted {
					return false, nil
				}
				chainPrev = rmCID
			}

			adv := schema.Advertisement{
				Provider:  task.Prov,
				Entries:   lnk,
				ContextID: iContext,
				Metadata:  md,
				IsRm:      !step.publish && !legacy,
				Addresses: addrs,
			}
			_, inserted, err := insertSignedAd(tx, pkey, chainPrev, &adv, pcidV2.String(), task.PieceCID, task.Size)
			if err != nil {
				return false, err
			}
			if !inserted {
				return false, nil
			}

			if err := P.recordCompletion(tx, taskID, task.ID, step.again, task.Epoch); err != nil {
				return false, xerrors.Errorf("recording IPNI task completion: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return false, xerrors.Errorf("store IPNI success: %w", err)
		}

		if comm {
			ilog.Infow("IPNI task complete", "task_id", taskID, "piece_cid", task.PieceCID, "private", step.private, "publish", step.publish, "again", step.again)
			return true, nil
		}
	}
	return false, xerrors.Errorf("failed to publish piece to IPNI after %d attempts", ipniHeadCASRetries)
}

// chunkPieceEntries builds the advertisement entries for pcidV2.
// When private is set, the only entry is the piece CID and the chunk is marked
// as a piece announcement. Otherwise the entries are the public payload index.
// A nil link with a nil error means the caller lost task ownership before the write.
func (P *PDPV0IPNITask) chunkPieceEntries(ctx context.Context, pcidV2 cid.Cid, private bool, stillOwned func() bool) (ipld.Link, error) {
	chk := chunker.NewInitialChunker()
	if private {
		if err := chk.Accept([]multihash.Multihash{pcidV2.Hash()}); err != nil {
			return nil, xerrors.Errorf("adding private piece CID to chunk: %w", err)
		}
	} else if err := chunkPublicPayload(ctx, chk, pcidV2, P.idx.GetPieceHashRange); err != nil {
		return nil, err
	}

	if !stillOwned() {
		return nil, nil
	}

	lnk, err := chk.Finish(ctx, P.db, pcidV2, private)
	if err != nil {
		return nil, xerrors.Errorf("chunking IPNI entries: %w", err)
	}
	return lnk, nil
}

// chunkExplicit writes one explicit multihash chain for pcidV2 at slot.
// The caller passes the entry hashes and a slot that does not collide with another chain.
// A nil link with a nil error means the caller lost task ownership before the write.
func (P *PDPV0IPNITask) chunkExplicit(ctx context.Context, pcidV2 cid.Cid, entries []multihash.Multihash, slot int, stillOwned func() bool) (ipld.Link, error) {
	if len(entries) == 0 {
		return nil, xerrors.Errorf("explicit IPNI chunk for %s has no entries", pcidV2)
	}
	chk := chunker.NewInitialChunker()
	if err := chk.Accept(entries); err != nil {
		return nil, xerrors.Errorf("adding explicit entries to chunk: %w", err)
	}
	if !stillOwned() {
		return nil, nil
	}
	lnk, err := chk.FinishSlot(ctx, P.db, pcidV2, true, slot)
	if err != nil {
		return nil, xerrors.Errorf("chunking explicit IPNI entries: %w", err)
	}
	return lnk, nil
}

// chunkPublicPayload feeds the public CAR index into chk, one entries chunk at a time.
// The caller passes a piece CID v2 and the public hash-range reader. An empty index is an error.
func chunkPublicPayload(ctx context.Context, chk *chunker.InitialChunker, pcidV2 cid.Cid, hashRange func(context.Context, cid.Cid, multihash.Multihash, int64, bool) ([]multihash.Multihash, error)) error {
	offset := multihash.Multihash{0}
	ostr := offset.String()

	for {
		mhs, err := hashRange(ctx, pcidV2, offset, chunker.EntriesChunkSize+1, false)
		if err != nil {
			return xerrors.Errorf("getting piece hashes: %w", err)
		}

		if offset.String() == ostr && len(mhs) == 0 {
			return xerrors.Errorf("no index record found for piece %s", pcidV2.String())
		}

		if len(mhs) <= chunker.EntriesChunkSize && len(mhs) > 0 {
			if err = chk.Accept(mhs); err != nil {
				return xerrors.Errorf("adding index to chunk: %w", err)
			}
			return nil
		}

		if len(mhs) == chunker.EntriesChunkSize+1 {
			if err = chk.Accept(mhs[:len(mhs)-1]); err != nil {
				return xerrors.Errorf("adding index to chunk: %w", err)
			}
			offset = mhs[len(mhs)-1]
			continue
		}

		return xerrors.Errorf("number of index records is not expected: %d", len(mhs))
	}
}

// pieceAds reports which announcements pcidV2 should have.
// unplaced is set when the piece is in neither hash space. The caller waits
// for placement instead of guessing from data-set ACL. The caller passes a piece CID v2.
func (P *PDPV0IPNITask) pieceAds(ctx context.Context, pcidV2 cid.Cid) (ads types.IPNIAds, unplaced bool, err error) {
	if P.spaces == nil {
		return types.IPNIAds{}, false, xerrors.Errorf("piece spaces are not configured")
	}
	inOpen, inACL, err := P.spaces.PieceInSpaces(ctx, pcidV2)
	if err != nil {
		return types.IPNIAds{}, false, xerrors.Errorf("checking piece hash spaces: %w", err)
	}
	if !inOpen && !inACL {
		return types.IPNIAds{}, true, nil
	}
	return types.DecideIPNIAds(inOpen, inACL), false, nil
}

// contextAd is the latest advertisement for one ContextID from one provider.
type contextAd struct {
	found    bool
	isRm     bool
	secure   bool
	metadata []byte
}

// live reports whether indexers still have this context.
func (a contextAd) live() bool { return a.found && !a.isRm }

// payloadPublished reports whether this context is a live public payload ad.
// A live ad with metadata 0x0922 is the previous private format on the payload context.
func (a contextAd) payloadPublished() bool { return a.live() && !a.secure }

// adKind selects which IPNI context this run writes.
type adKind int

const (
	adPayload adKind = iota
	adPrivatePiece
	adPrivateRoot
	adPublicPiece
)

// ipniView is the latest fixed-context ads for one piece.
type ipniView struct {
	payload      contextAd
	privatePiece contextAd
	privateRoot  contextAd
	publicPiece  contextAd
}

// ipniStep is the one advertisement this run publishes.
// publish is false for a removal. private is set for a private piece or private root context.
// again means another run is still owed. noop means the wanted ads are already published.
type ipniStep struct {
	publish bool
	private bool
	again   bool
	noop    bool
	kind    adKind
}

// latestContext reads the newest ad for contextID from provider.
// The caller passes the v1 piece CID, padded size, signing provider, and one ContextID.
func (P *PDPV0IPNITask) latestContext(ctx context.Context, pieceCID string, pieceSize int64, provider string, contextID []byte) (contextAd, error) {
	var isRm bool
	var md []byte
	err := P.db.QueryRow(ctx, `SELECT is_rm, metadata FROM ipni
		WHERE piece_cid = $1 AND piece_size = $2 AND context_id = $3 AND provider = $4
		ORDER BY order_number DESC LIMIT 1`, pieceCID, pieceSize, contextID, provider).Scan(&isRm, &md)
	if errors.Is(err, pgx.ErrNoRows) {
		return contextAd{}, nil
	}
	if err != nil {
		return contextAd{}, xerrors.Errorf("checking IPNI context for piece %s: %w", pieceCID, err)
	}
	return contextAd{found: true, isRm: isRm, secure: types.MetadataIsSecure(md), metadata: md}, nil
}

// planIPNIStep chooses the one advertisement this run publishes.
// view holds the latest fixed contexts for this provider. The caller has already applied
// the legacy 0x03 replacement. Removals come first. Piece CID and private root ads come
// before the public 0x0920 payload index.
func planIPNIStep(want types.IPNIAds, view ipniView) ipniStep {
	var queue []ipniStep
	add := func(step ipniStep) {
		queue = append(queue, step)
	}
	if view.payload.live() && !want.Public {
		add(ipniStep{kind: adPayload})
	}
	if view.publicPiece.live() && !want.Public {
		add(ipniStep{kind: adPublicPiece})
	}
	if view.privatePiece.live() && !want.Private {
		add(ipniStep{kind: adPrivatePiece, private: true})
	}
	if view.privateRoot.live() && !want.Private {
		add(ipniStep{kind: adPrivateRoot, private: true})
	}
	if want.Private && !view.privatePiece.live() {
		add(ipniStep{publish: true, kind: adPrivatePiece, private: true})
	}
	if want.Private && !view.privateRoot.live() {
		add(ipniStep{publish: true, kind: adPrivateRoot, private: true})
	}
	if want.Public && !view.publicPiece.live() {
		add(ipniStep{publish: true, kind: adPublicPiece})
	}
	if want.Public && !view.payload.payloadPublished() {
		add(ipniStep{publish: true, kind: adPayload})
	}
	if len(queue) == 0 {
		return ipniStep{noop: true}
	}
	queue[0].again = len(queue) > 1
	return queue[0]
}

// deferUnplaced releases the IPNI claim and sets ipni_not_before so schedule
// tries again after unplacedIPNIWait. The caller owns taskID, the piece is in
// neither hash space, and no advertisement was written. done is true when the
// harmony task should end; the piecerefs row stays needs_ipni.
func (P *PDPV0IPNITask) deferUnplaced(ctx context.Context, taskID harmonytask.TaskID, id int64, pieceCID string) (bool, error) {
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs
		SET ipni_task_id = NULL,
		    ipni_not_before = NOW() + ($3 * INTERVAL '1 second')
		WHERE id = $1 AND ipni_task_id = $2 AND needs_ipni = TRUE`,
		id, taskID, int64(unplacedIPNIWait.Seconds()))
	if err != nil {
		return false, xerrors.Errorf("deferring unplaced IPNI piece: %w", err)
	}
	if n != 1 {
		return false, nil
	}
	ilog.Infow("IPNI waiting for piece placement", "task_id", taskID, "piece_cid", pieceCID, "wait", unplacedIPNIWait)
	return true, nil
}

// insertSignedAd chains adv onto prev and inserts it when ipni_head is still prev.
// The caller has set Provider, Addresses, Entries, ContextID, Metadata, and IsRm,
// and holds the transaction. An empty prev is the provider's first advertisement.
func insertSignedAd(tx *harmonydb.Tx, pkey crypto.PrivKey, prev string, adv *schema.Advertisement, pieceCIDV2, pieceCID string, pieceSize int64) (string, bool, error) {
	adv.PreviousID = nil
	if prev != "" {
		prevCID, err := cid.Parse(prev)
		if err != nil {
			return "", false, xerrors.Errorf("parsing previous CID: %w", err)
		}
		adv.PreviousID = cidlink.Link{Cid: prevCID}
	}
	if err := adv.Sign(pkey); err != nil {
		return "", false, xerrors.Errorf("signing the advertisement: %w", err)
	}
	if err := adv.Validate(); err != nil {
		return "", false, xerrors.Errorf("validating the advertisement: %w", err)
	}
	adNode, err := adv.ToNode()
	if err != nil {
		return "", false, xerrors.Errorf("converting advertisement to node: %w", err)
	}
	ad, err := ipniculib.NodeToLink(adNode, schema.Linkproto)
	if err != nil {
		return "", false, xerrors.Errorf("converting advertisement to link: %w", err)
	}
	adCID := ad.(cidlink.Link).Cid.String()
	var inserted bool
	err = tx.QueryRow(`SELECT insert_ad_and_update_head_checked($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		adCID, adv.ContextID, adv.Metadata, pieceCIDV2, pieceCID, pieceSize, adv.IsRm, adv.Provider, strings.Join(adv.Addresses, "|"),
		adv.Signature, adv.Entries.String(), nullableText(prev)).Scan(&inserted)
	if err != nil {
		return "", false, xerrors.Errorf("adding advertisement to the database: %w", err)
	}
	return adCID, inserted, nil
}

// recordCompletion clears the IPNI claim on id. keep leaves needs_ipni set so
// another run can publish the other context. epoch is the ipni_epoch read with
// the claim. A placement that bumped the epoch keeps needs_ipni and only the
// claim is cleared. The caller owns taskID for that row.
func (P *PDPV0IPNITask) recordCompletion(tx *harmonydb.Tx, taskID harmonytask.TaskID, id int64, keep bool, epoch int64) error {
	n, err := tx.Exec(`UPDATE pdp_piecerefs SET needs_ipni = $3, ipni_task_id = NULL, ipni_not_before = NULL, advertisement_created_at = NOW()
									WHERE id = $1 AND ipni_task_id = $2 AND ipni_epoch = $4`, id, taskID, keep, epoch)
	if err != nil {
		return xerrors.Errorf("store indexing success: updating pipeline: %w", err)
	}
	if n == 1 {
		return nil
	}
	n, err = tx.Exec(`UPDATE pdp_piecerefs SET ipni_task_id = NULL
		WHERE id = $1 AND ipni_task_id = $2 AND ipni_epoch <> $3`, id, taskID, epoch)
	if err != nil {
		return xerrors.Errorf("releasing IPNI claim after a new placement: %w", err)
	}
	if n == 1 {
		return nil
	}
	return xerrors.Errorf("store indexing success: updated %d rows", n)
}

func (P *PDPV0IPNITask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (P *PDPV0IPNITask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Name:      tasknames.PDPv0_IPNI,
		MayFollow: []string{tasknames.PDPv0_Indexing},
		Cost: resources.Resources{
			Cpu: 0,
			Ram: 1 << 30,
		},
		MaxFailures: 3,
		IAmBored: passcall.Every(30*time.Second, func(taskFunc harmonytask.AddTaskFunc) error {
			return P.schedule(context.Background(), taskFunc)
		}),
		Max: P.max,
	}
}

func (P *PDPV0IPNITask) schedule(ctx context.Context, taskFunc harmonytask.AddTaskFunc) error {
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs SET ipni_task_id = NULL
		WHERE needs_ipni = TRUE AND ipni_task_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM harmony_task t WHERE t.id = ipni_task_id)`)
	if err != nil {
		return xerrors.Errorf("reclaiming stranded PDP IPNI piecerefs: %w", err)
	}
	if n > 0 {
		ilog.Infow("reclaimed stranded PDP IPNI piecerefs", "count", n)
	}

	n, err = P.requeueLegacyPrivateAds(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		ilog.Infow("requeued legacy encrypted IPNI ads", "count", n)
	}

	n, err = P.requeueStaleSecurePayloadAds(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		ilog.Infow("requeued previous private IPNI ads on the payload context", "count", n)
	}

	n, err = P.requeueMissingIdentityAds(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		ilog.Infow("requeued pieces missing a piece-CID or root IPNI ad", "count", n)
	}

	// schedule submits
	for {
		stop := true
		taskFunc(func(id harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
			var pendings []struct {
				ID int64 `db:"id"`
			}

			err := tx.Select(&pendings, `SELECT id FROM pdp_piecerefs
												WHERE ipni_task_id IS NULL
												AND needs_ipni = TRUE
												AND needs_indexing = FALSE
												AND (ipni_not_before IS NULL OR ipni_not_before <= NOW())
												ORDER BY created_at ASC LIMIT 1;`)
			if err != nil {
				return false, xerrors.Errorf("getting PDP pending indexing tasks: %w", err)
			}

			if len(pendings) == 0 {
				ilog.Debug("No pending PDP IPNI tasks found")
				return false, nil
			}

			// Setup PDP IPNI private key if this is our first IPNI task
			if _, err := PDPInitProvider(tx); err != nil {
				return false, xerrors.Errorf("initializing PDP IPNI provider: %w", err)
			}

			pending := pendings[0]
			n, err := tx.Exec(`UPDATE pdp_piecerefs SET ipni_task_id = $1
						 WHERE ipni_task_id IS NULL AND id = $2
						   AND (ipni_not_before IS NULL OR ipni_not_before <= NOW())`, id, pending.ID)
			if err != nil {
				return false, xerrors.Errorf("updating PDP ipni task id: %w", err)
			}
			if n == 0 {
				return false, nil // Another task already claimed this piece
			}

			ilog.Debugf("PDP IPNI task scheduled for pending IPNI task %d", pending.ID)

			stop = false
			return true, nil
		})
		if stop {
			return nil
		}
	}
}

func (P *PDPV0IPNITask) Adder(taskFunc harmonytask.AddTaskFunc) {}

// legacyEncryptedContextByte is PDP_IPNI_FLAG_PAYLOAD|PDP_IPNI_FLAG_ENCRYPTED.
// ipni_legacy_encrypted_context uses the same literal.
const legacyEncryptedContextByte = int(types.PDP_IPNI_FLAG_PAYLOAD | types.PDP_IPNI_FLAG_ENCRYPTED)

// requeueLegacyPrivateAds marks piecerefs whose latest ad from this provider
// still has the encrypted ContextID byte so the task publishes one removal and
// one replacement. A migrated piece's latest ad drops that byte, so it no longer matches.
func (P *PDPV0IPNITask) requeueLegacyPrivateAds(ctx context.Context) (int, error) {
	// $1 is legacyEncryptedContextByte, the same flags byte as ipni_legacy_encrypted_context.
	// $2 is the PDP v0 provider. Another provider's context bytes do not match.
	n, err := P.db.Exec(ctx, `
		WITH legacy AS (
			SELECT piece_cid, piece_size, max(order_number) AS order_number
			FROM ipni
			WHERE is_rm = FALSE
			  AND provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $2)
			  AND octet_length(context_id) >= 1
			  AND get_byte(context_id, 0) = $1
			GROUP BY piece_cid, piece_size
		)
		UPDATE pdp_piecerefs pr
		SET needs_ipni = TRUE
		FROM parked_piece_refs ppr, parked_pieces pp, legacy l
		WHERE pr.piece_ref = ppr.ref_id
		  AND pp.id = ppr.piece_id
		  AND l.piece_cid = pr.piece_cid
		  AND l.piece_size = pp.piece_padded_size
		  AND pr.needs_ipni = FALSE
		  AND pr.ipni_task_id IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM ipni newer
			WHERE newer.piece_cid = l.piece_cid
			  AND newer.piece_size = l.piece_size
			  AND newer.provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $2)
			  AND newer.order_number > l.order_number
		  )`, legacyEncryptedContextByte, PDP_v0_SP_ID)
	if err != nil {
		return 0, xerrors.Errorf("requeueing legacy encrypted IPNI ads: %w", err)
	}
	return n, nil
}

// requeueStaleSecurePayloadAds marks pieces whose latest payload-context ad from
// this provider is still the previous private format (metadata 0x0922). That row
// is not a finished public payload ad, including when a newer piece-context ad
// already exists and the piece sits in both spaces. The caller runs this from schedule.
func (P *PDPV0IPNITask) requeueStaleSecurePayloadAds(ctx context.Context) (int, error) {
	md, err := types.BuildPieceMetadata(true)
	if err != nil {
		return 0, xerrors.Errorf("marshaling previous private metadata: %w", err)
	}
	n, err := P.db.Exec(ctx, `
		WITH stale AS (
			SELECT piece_cid, piece_size
			FROM (
				SELECT DISTINCT ON (piece_cid, piece_size)
					piece_cid, piece_size, metadata, is_rm
				FROM ipni
				WHERE provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $2)
				  AND octet_length(context_id) >= 1
				  AND get_byte(context_id, 0) = $1
				ORDER BY piece_cid, piece_size, order_number DESC
			) latest
			WHERE is_rm = FALSE
			  AND metadata = $3
		)
		UPDATE pdp_piecerefs pr
		SET needs_ipni = TRUE
		FROM parked_piece_refs ppr, parked_pieces pp, stale s
		WHERE pr.piece_ref = ppr.ref_id
		  AND pp.id = ppr.piece_id
		  AND s.piece_cid = pr.piece_cid
		  AND s.piece_size = pp.piece_padded_size
		  AND pr.needs_ipni = FALSE
		  AND pr.ipni_task_id IS NULL`, int(types.PDP_IPNI_FLAG_PAYLOAD), PDP_v0_SP_ID, md)
	if err != nil {
		return 0, xerrors.Errorf("requeueing previous private payload-context ads: %w", err)
	}
	return n, nil
}

// requeueMissingIdentityAds marks pieces that already have a live piece or payload ad
// but are missing the matching piece-CID or private root context. The caller runs this from schedule.
func (P *PDPV0IPNITask) requeueMissingIdentityAds(ctx context.Context) (int, error) {
	n, err := P.requeueMissingFlag(ctx, 0, int(types.PDP_IPNI_FLAG_ROOT))
	if err != nil {
		return 0, err
	}
	nPiece, err := P.requeueMissingFlag(ctx, int(types.PDP_IPNI_FLAG_PAYLOAD), int(types.PDP_IPNI_FLAG_PAYLOAD|types.PDP_IPNI_FLAG_PIECE))
	if err != nil {
		return 0, err
	}
	return n + nPiece, nil
}

// requeueMissingFlag sets needs_ipni when the latest haveFlag context is live and no live
// wantFlag context exists for that piece. The caller passes flag bytes for this PDP provider.
func (P *PDPV0IPNITask) requeueMissingFlag(ctx context.Context, haveFlag, wantFlag int) (int, error) {
	n, err := P.db.Exec(ctx, `
		WITH have AS (
			SELECT piece_cid, piece_size
			FROM (
				SELECT DISTINCT ON (piece_cid, piece_size)
					piece_cid, piece_size, is_rm
				FROM ipni
				WHERE provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $3)
				  AND octet_length(context_id) >= 1
				  AND get_byte(context_id, 0) = $1
				ORDER BY piece_cid, piece_size, order_number DESC
			) latest
			WHERE is_rm = FALSE
		),
		got AS (
			SELECT piece_cid, piece_size
			FROM (
				SELECT DISTINCT ON (piece_cid, piece_size)
					piece_cid, piece_size, is_rm
				FROM ipni
				WHERE provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $3)
				  AND octet_length(context_id) >= 1
				  AND get_byte(context_id, 0) = $2
				ORDER BY piece_cid, piece_size, order_number DESC
			) latest
			WHERE is_rm = FALSE
		)
		UPDATE pdp_piecerefs pr
		SET needs_ipni = TRUE
		FROM parked_piece_refs ppr, parked_pieces pp, have h
		WHERE pr.piece_ref = ppr.ref_id
		  AND pp.id = ppr.piece_id
		  AND h.piece_cid = pr.piece_cid
		  AND h.piece_size = pp.piece_padded_size
		  AND pr.needs_ipni = FALSE
		  AND pr.ipni_task_id IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM got g
			WHERE g.piece_cid = h.piece_cid AND g.piece_size = h.piece_size
		  )`, haveFlag, wantFlag, PDP_v0_SP_ID)
	if err != nil {
		return 0, xerrors.Errorf("requeueing IPNI ads missing flag %d: %w", wantFlag, err)
	}
	return n, nil
}

// loadIPNIView reads the latest fixed contexts.
// The caller passes the v1 piece CID, padded size, provider, and each fixed ContextID.
func (P *PDPV0IPNITask) loadIPNIView(ctx context.Context, pieceCID string, pieceSize int64, provider string, payload, privatePiece, privateRoot, publicPiece []byte) (ipniView, error) {
	var view ipniView
	var err error
	view.payload, err = P.latestContext(ctx, pieceCID, pieceSize, provider, payload)
	if err != nil {
		return ipniView{}, err
	}
	view.privatePiece, err = P.latestContext(ctx, pieceCID, pieceSize, provider, privatePiece)
	if err != nil {
		return ipniView{}, err
	}
	view.privateRoot, err = P.latestContext(ctx, pieceCID, pieceSize, provider, privateRoot)
	if err != nil {
		return ipniView{}, err
	}
	view.publicPiece, err = P.latestContext(ctx, pieceCID, pieceSize, provider, publicPiece)
	if err != nil {
		return ipniView{}, err
	}
	return view, nil
}

// The ipni provider key for pdp is at PDP_v0_SP_ID
func PDPInitProvider(tx *harmonydb.Tx) (peer.ID, error) {
	var peerID string
	err := tx.QueryRow(`SELECT peer_id FROM ipni_peerid WHERE sp_id = $1`, PDP_v0_SP_ID).Scan(&peerID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", xerrors.Errorf("failed to get private libp2p key: %w", err)
		}

		// generate the ipni provider key
		pk, _, err := crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return "", xerrors.Errorf("failed to generate a new key: %w", err)
		}

		privKey, err := crypto.MarshalPrivateKey(pk)
		if err != nil {
			return "", xerrors.Errorf("failed to marshal the private key: %w", err)
		}

		pid, err := peer.IDFromPublicKey(pk.GetPublic())
		if err != nil {
			return "", xerrors.Errorf("getting peer ID: %w", err)
		}
		peerID = pid.String()

		n, err := tx.Exec(`INSERT INTO ipni_peerid (priv_key, peer_id, sp_id) VALUES ($1, $2, $3)`, privKey, peerID, PDP_v0_SP_ID)
		if err != nil {
			return "", xerrors.Errorf("failed to insert the key into DB: %w", err)
		}

		if n == 0 {
			return "", xerrors.Errorf("failed to insert the key into db")
		}
	}
	pid, err := peer.Decode(peerID)
	if err != nil {
		return "", xerrors.Errorf("decoding peer ID: %w", err)
	}
	return pid, nil
}

var _ harmonytask.TaskInterface = &PDPV0IPNITask{}
var _ = harmonytask.Reg(&PDPV0IPNITask{})
