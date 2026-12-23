package skiffdata

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/lib/storiface"
)

func TestIsWritableDir(t *testing.T) {
	root := t.TempDir()
	require.True(t, isWritableDir(root))

	blocked := filepath.Join(root, "blocked")
	require.NoError(t, os.MkdirAll(blocked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
	require.False(t, isWritableDir(blocked))
}

func TestDiscoverWritableStoragePaths(t *testing.T) {
	root := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(root, "hot"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "nested", "deep"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "other"), 0o755))

	got, err := discoverWritableStoragePaths(root)
	require.NoError(t, err)
	require.Equal(t, []string{
		mustCanon(t, root),
		mustCanon(t, filepath.Join(root, "hot")),
		mustCanon(t, filepath.Join(root, "nested")),
		mustCanon(t, filepath.Join(root, "nested", "deep")),
		mustCanon(t, filepath.Join(root, "other")),
	}, got)
}

func TestDiscoverWritableStoragePathsSkipsSectorLayoutDirs(t *testing.T) {
	root := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(root, "sealed", "s-t01234-1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "unsealed", "s-t01234-1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "cache", "s-t01234-1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "fetching", "tmp"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "stash"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "forest"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "yugabyte"), 0o755))

	got, err := discoverWritableStoragePaths(root)
	require.NoError(t, err)
	require.Equal(t, []string{mustCanon(t, root)}, got)
}

func TestPDPStorageInternalDirectories(t *testing.T) {
	root := mustCanon(t, t.TempDir())
	disk := filepath.Join(root, "disk2")
	open := filepath.Join(root, "open-pieces")
	acl := filepath.Join(root, "acl-pieces")
	bucket := filepath.Join(open, "00")
	fetchingDisk := filepath.Join(root, "fetching", "disk2")
	sectorFetch := filepath.Join(root, "sealed", "fetching")
	for _, dir := range []string{bucket, acl, disk, fetchingDisk, sectorFetch} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	got, err := DiscoverStorageCandidates(root)
	require.NoError(t, err)
	require.Contains(t, got, open)
	require.Contains(t, got, acl)

	require.NoError(t, EnsurePDPSectorstore(root))
	got, err = DiscoverStorageCandidates(root)
	require.NoError(t, err)
	require.Equal(t, []string{root, disk}, got)

	for _, dir := range []string{open, acl, bucket, sectorFetch} {
		require.Error(t, EnsurePDPSectorstore(dir))
		require.NoFileExists(t, filepath.Join(dir, "sectorstore.json"))
	}
	require.NoError(t, EnsurePDPSectorstore(disk))
	require.NoError(t, EnsurePDPSectorstore(fetchingDisk))
}

func TestEnsurePDPSectorstoreAllowsUnmarkedParent(t *testing.T) {
	parent := mustCanon(t, t.TempDir())
	for _, name := range []string{"open-pieces", "acl-pieces"} {
		dir := filepath.Join(parent, name)
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, EnsurePDPSectorstore(dir))
		require.FileExists(t, filepath.Join(dir, "sectorstore.json"))
	}
}

func TestPDPStorageReverseAttachment(t *testing.T) {
	for _, tc := range []struct {
		child    string
		conflict bool
	}{
		{"open-pieces", true},
		{"acl-pieces/00", true},
		{"sealed", true},
		{"disk2", false},
	} {
		t.Run(tc.child, func(t *testing.T) {
			parent := mustCanon(t, t.TempDir())
			child := filepath.Join(parent, tc.child)
			disk := filepath.Join(parent, "disk2")
			require.NoError(t, os.MkdirAll(child, 0o755))
			require.NoError(t, os.MkdirAll(disk, 0o755))
			require.NoError(t, EnsurePDPSectorstore(child))
			roots := []storiface.LocalPath{{Path: child}}

			got, err := DiscoverStorageCandidates(parent, roots...)
			require.NoError(t, err)
			require.Contains(t, got, disk)

			_, err = PreparePDPStoragePath(parent, roots)
			if tc.conflict {
				require.ErrorContains(t, err, "internal storage")
				require.NoFileExists(t, filepath.Join(parent, "sectorstore.json"))
				require.NotContains(t, got, parent)
			} else {
				require.NoError(t, err)
				require.FileExists(t, filepath.Join(parent, "sectorstore.json"))
				require.Contains(t, got, parent)
			}
		})
	}
}

func TestPDPStorageLegacyOverlap(t *testing.T) {
	parent := storiface.LocalPath{Path: mustCanon(t, t.TempDir())}
	child := storiface.LocalPath{Path: filepath.Join(parent.Path, "open-pieces", "00")}
	require.NoError(t, os.MkdirAll(child.Path, 0o755))
	require.NoError(t, EnsurePDPSectorstore(child.Path))

	_, err := PreparePDPStoragePath(parent.Path, []storiface.LocalPath{parent, child})
	require.ErrorContains(t, err, "internal storage")
	require.NoFileExists(t, filepath.Join(parent.Path, "sectorstore.json"))

	require.NoError(t, EnsurePDPSectorstore(parent.Path))
	_, err = PreparePDPStoragePath(parent.Path, []storiface.LocalPath{child})
	require.ErrorContains(t, err, "internal storage")

	for _, roots := range [][]storiface.LocalPath{{parent, child}, {child, parent}} {
		got, err := DiscoverStorageCandidates(parent.Path, roots...)
		require.NoError(t, err)
		require.Equal(t, []string{parent.Path}, got)

		_, err = PreparePDPStoragePath(parent.Path, roots)
		require.NoError(t, err)
		_, err = PreparePDPStoragePath(child.Path, roots)
		require.ErrorContains(t, err, "internal storage")
	}
}

func TestPDPStorageInternalScanRoot(t *testing.T) {
	root := t.TempDir()
	bucket := filepath.Join(root, "acl-pieces", "ff")
	require.NoError(t, os.MkdirAll(bucket, 0o755))
	require.NoError(t, EnsurePDPSectorstore(root))
	alias := filepath.Join(t.TempDir(), "bucket")
	require.NoError(t, os.Symlink(bucket, alias))

	for _, dir := range []string{bucket, alias} {
		got, err := DiscoverStorageCandidates(dir)
		require.NoError(t, err)
		require.Empty(t, got)
	}
}

func TestPDPStorageSymlinkTargets(t *testing.T) {
	data := mustCanon(t, t.TempDir())
	root := mustCanon(t, t.TempDir())
	space := filepath.Join(data, "space")
	bucket := filepath.Join(data, "bucket")
	acl := filepath.Join(root, "acl-pieces")
	aclBucket := filepath.Join(data, "acl-bucket")
	disk := filepath.Join(data, "space2")
	for _, dir := range []string{filepath.Join(space, "00"), filepath.Join(bucket, "sub"), acl, aclBucket, disk} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, EnsurePDPSectorstore(root))
	link := filepath.Join(root, "open-pieces")
	require.NoError(t, os.Symlink(space, link))
	require.NoError(t, os.Symlink("../bucket", filepath.Join(space, "ff")))
	require.NoError(t, os.Symlink(disk, filepath.Join(space, "zz")))
	require.NoError(t, os.Symlink(aclBucket, filepath.Join(acl, "ab")))
	external := filepath.Join(t.TempDir(), "external")
	require.NoError(t, os.Symlink(aclBucket, external))

	roots := []storiface.LocalPath{{Path: root}}
	got, err := DiscoverStorageCandidates(data, roots...)
	require.NoError(t, err)
	require.Equal(t, []string{data, disk}, got)

	for _, path := range []string{
		link, space, filepath.Join(space, "00"),
		filepath.Join(link, "ff"), bucket, filepath.Join(bucket, "sub"),
		aclBucket, external,
	} {
		got, err = DiscoverStorageCandidates(path, roots...)
		require.NoError(t, err)
		require.Empty(t, got)
		_, err = PreparePDPStoragePath(path, roots)
		require.ErrorContains(t, err, "internal storage")
		require.NoFileExists(t, filepath.Join(path, "sectorstore.json"))
	}
	require.Error(t, EnsurePDPSectorstore(link))

	alias := filepath.Join(data, "alias")
	require.NoError(t, os.Symlink(disk, alias))
	path, err := PreparePDPStoragePath(alias, roots)
	require.NoError(t, err)
	require.Equal(t, disk, path)
}

func TestPDPStorageSkipsRegularFiles(t *testing.T) {
	root := t.TempDir()
	disk := mustCanon(t, t.TempDir())
	require.NoError(t, EnsurePDPSectorstore(root))
	require.NoError(t, os.WriteFile(filepath.Join(root, "open-pieces"), nil, 0o644))
	require.NoError(t, os.Symlink("open-pieces", filepath.Join(root, "acl-pieces")))

	roots := []storiface.LocalPath{{Path: root}}
	got, err := DiscoverStorageCandidates(disk, roots...)
	require.NoError(t, err)
	require.Equal(t, []string{disk}, got)
	_, err = PreparePDPStoragePath(disk, roots)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(disk, "sectorstore.json"))
}

func TestPDPStorageRejectsUnresolvableBucket(t *testing.T) {
	root := t.TempDir()
	disk := t.TempDir()
	space := filepath.Join(root, "acl-pieces")
	require.NoError(t, os.Mkdir(space, 0o755))
	require.NoError(t, os.Symlink("ff", filepath.Join(space, "ff")))

	roots := []storiface.LocalPath{{Path: root}}
	_, err := DiscoverStorageCandidates(disk, roots...)
	require.ErrorContains(t, err, "could not verify storage folders")
	_, err = PreparePDPStoragePath(disk, roots)
	require.ErrorContains(t, err, "could not verify storage folders")
	require.NoFileExists(t, filepath.Join(disk, "sectorstore.json"))
}

func TestDiscoverWritableStoragePathsRespectsMaxDepth(t *testing.T) {
	root := t.TempDir()

	deep := filepath.Join(root, "l1", "l2", "l3", "l4")
	require.NoError(t, os.MkdirAll(deep, 0o755))

	got, err := discoverWritableStoragePaths(root)
	require.NoError(t, err)
	require.Equal(t, []string{
		mustCanon(t, root),
		mustCanon(t, filepath.Join(root, "l1")),
		mustCanon(t, filepath.Join(root, "l1", "l2")),
		mustCanon(t, filepath.Join(root, "l1", "l2", "l3")),
	}, got)
}

func TestDiscoverWritableStoragePathsIgnoresUnreadableSubtree(t *testing.T) {
	root := t.TempDir()

	blocked := filepath.Join(root, "blocked")
	require.NoError(t, os.MkdirAll(blocked, 0o755))
	require.NoError(t, os.Chmod(blocked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })

	got, err := discoverWritableStoragePaths(root)
	require.NoError(t, err)
	require.Equal(t, []string{mustCanon(t, root)}, got)
}

func TestDiscoverWritableStoragePathsDedupesSymlinks(t *testing.T) {
	root := t.TempDir()
	hot := filepath.Join(root, "hot")
	require.NoError(t, os.MkdirAll(hot, 0o755))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(hot, link))

	got, err := discoverWritableStoragePaths(root)
	require.NoError(t, err)
	require.Equal(t, []string{mustCanon(t, root), mustCanon(t, hot)}, got)
}

func TestDiscoverWritableStoragePathsMissingRoot(t *testing.T) {
	got, err := discoverWritableStoragePaths(t.TempDir() + "/missing")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestEnsureSectorstoreJSONPreservesExisting(t *testing.T) {
	storagePath := t.TempDir()
	metaPath := filepath.Join(storagePath, "sectorstore.json")
	existingID := storiface.ID("existing-id")
	existing, err := json.MarshalIndent(storiface.LocalStorageMeta{
		ID:       existingID,
		Weight:   1,
		CanStore: true,
	}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metaPath, existing, 0o644))

	require.NoError(t, ensureSectorstoreJSON(storagePath))

	got, err := os.ReadFile(metaPath)
	require.NoError(t, err)
	require.Equal(t, existing, got)
}

func TestCanonicalLocalPath(t *testing.T) {
	root := t.TempDir()
	got, err := CanonicalLocalPath(root)
	require.NoError(t, err)
	require.Equal(t, mustCanon(t, root), got)

	_, err = CanonicalLocalPath("  ")
	require.Error(t, err)
}

func TestCanonicalPathUnderDataRoot(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "disk1")
	require.NoError(t, os.MkdirAll(child, 0o755))

	got, err := CanonicalPathUnderDataRoot(child, root)
	require.NoError(t, err)
	require.Equal(t, mustCanon(t, child), mustCanon(t, got))

	_, err = CanonicalPathUnderDataRoot(t.TempDir(), root)
	require.Error(t, err)
}

func TestResolveDataRootEnv(t *testing.T) {
	t.Setenv("DATA_STORAGE", "")
	t.Setenv("SKIFF_DATA", "")
	t.Setenv("CURIO_DATA", "")
	require.Equal(t, DefaultDataPath, ResolveDataRoot(nil))

	t.Setenv("SKIFF_DATA", "/from-skiff")
	require.Equal(t, "/from-skiff", ResolveDataRoot(nil))

	t.Setenv("DATA_STORAGE", "/from-data")
	require.Equal(t, "/from-data", ResolveDataRoot(nil))
}

func mustCanon(t *testing.T, p string) string {
	t.Helper()
	canon, err := canonicalStoragePath(p)
	require.NoError(t, err)
	return canon
}
