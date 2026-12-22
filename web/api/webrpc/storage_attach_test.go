package webrpc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/deps"
	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/paths"
)

func TestIntegration_StorageAttachLocalRejectsInternalPaths(t *testing.T) {
	ctx := t.Context()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	cfg := &paths.BasicLocalStorage{PathToJSON: filepath.Join(t.TempDir(), "storage.json")}
	local, err := paths.NewLocal(ctx, cfg, paths.NewDBIndex(nil, db), "http://127.0.0.1:0/remote")
	require.NoError(t, err)
	rpc := &WebRPC{Deps: &deps.Deps{DB: db, Cfg: config.DefaultCurioConfig(), LocalStore: local, LocalPaths: cfg}}

	data, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("DATA_STORAGE", data)
	// The scan encounters the link target before the storage root.
	root := filepath.Join(data, "store")
	pieces := filepath.Join(data, "disk")
	other := filepath.Join(data, "disk2")
	for _, dir := range []string{root, filepath.Join(pieces, "00"), other} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, rpc.StorageAttachLocal(ctx, root))
	require.NoError(t, os.Symlink("../disk", filepath.Join(root, "open-pieces")))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(pieces, "01")))

	candidates, err := rpc.StorageCandidates(ctx)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, c := range candidates {
		got[c.Path] = c.Attached
	}
	require.Equal(t, map[string]bool{data: false, root: true, other: false}, got)

	aclBucket := filepath.Join(root, "acl-pieces", "ff")
	require.NoError(t, os.MkdirAll(aclBucket, 0o755))
	alias := filepath.Join(t.TempDir(), "bucket")
	require.NoError(t, os.Symlink(aclBucket, alias))
	for _, path := range []string{
		filepath.Join(root, "open-pieces"), filepath.Join(root, "open-pieces", "00"),
		pieces, filepath.Join(pieces, "00"), filepath.Join(pieces, "01"),
		filepath.Join(root, "acl-pieces"), aclBucket, alias, filepath.Join(root, "sealed"),
	} {
		require.ErrorContains(t, rpc.StorageAttachLocal(ctx, path), "internal storage", path)
		require.NoFileExists(t, filepath.Join(path, paths.MetaFile))
	}

	require.NoError(t, rpc.StorageAttachLocal(ctx, other))
	parent := t.TempDir()
	custom := filepath.Join(parent, "open-pieces")
	require.NoError(t, os.Mkdir(custom, 0o755))
	require.NoError(t, rpc.StorageAttachLocal(ctx, custom))
	require.ErrorContains(t, rpc.StorageAttachLocal(ctx, parent), "internal storage")
	require.NoFileExists(t, filepath.Join(parent, paths.MetaFile))

	storage, err := cfg.GetStorage()
	require.NoError(t, err)
	require.Len(t, storage.StoragePaths, 3)
}
