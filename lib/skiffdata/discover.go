// Package skiffdata provides Curio-PDP storage candidate discovery and path helpers.
package skiffdata

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	logging "github.com/ipfs/go-log/v2"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/paths"
	"github.com/filecoin-project/curio/lib/storiface"
)

var log = logging.Logger("skiffdata")

const (
	DefaultDataPath         = "/data"
	defaultPDPStorageWeight = 10
	maxStorageScanDepth     = 3
)

var storageDirNames = func() map[string]bool {
	names := map[string]bool{
		paths.FetchTempSubdir: true,
		paths.StashDirName:    true,
		hashfolder.DIR_OPEN:   true,
		hashfolder.DIR_ACL:    true,
	}
	for _, ft := range storiface.PathTypes {
		names[ft.String()] = true
	}
	return names
}()

// ResolveDataRoot returns the preferred storage candidate root for Curio-PDP.
// Precedence: DATA_STORAGE, SKIFF_DATA, CURIO_DATA, [Subsystems].DataPath, /data.
func ResolveDataRoot(cfg *config.CurioConfig) string {
	if v := os.Getenv("DATA_STORAGE"); v != "" {
		return v
	}
	if v := os.Getenv("SKIFF_DATA"); v != "" {
		return v
	}
	if v := os.Getenv("CURIO_DATA"); v != "" {
		return v
	}
	if cfg != nil && cfg.Subsystems.DataPath != "" {
		return cfg.Subsystems.DataPath
	}
	return DefaultDataPath
}

// DiscoverStorageCandidates lists writable folders outside the supplied stores' layouts.
func DiscoverStorageCandidates(dataRoot string, roots ...string) ([]string, error) {
	return discoverWritableStoragePaths(dataRoot, roots...)
}

// EnsurePDPSectorstore creates sectorstore.json with PDP defaults when missing.
func EnsurePDPSectorstore(storagePath string) error {
	return ensureSectorstoreJSON(storagePath)
}

// CanonicalLocalPath expands path to an absolute, symlink-resolved directory path.
func CanonicalLocalPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", xerrors.Errorf("path is empty")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", xerrors.Errorf("abs path: %w", err)
	}
	canonPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return filepath.Clean(absPath), nil
	}
	return canonPath, nil
}

// CanonicalPathUnderDataRoot expands path and requires it to be dataRoot or a subdirectory.
func CanonicalPathUnderDataRoot(path, dataRoot string) (string, error) {
	canonPath, err := CanonicalLocalPath(path)
	if err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(dataRoot)
	if err != nil {
		return "", xerrors.Errorf("abs data root: %w", err)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		canonRoot = filepath.Clean(absRoot)
	}

	rel, err := filepath.Rel(canonRoot, canonPath)
	if err != nil {
		return "", xerrors.Errorf("path %s is outside data root %s", canonPath, canonRoot)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", xerrors.Errorf("path %s is outside data root %s", canonPath, canonRoot)
	}
	return canonPath, nil
}

// internalDirs resolves the layout of each local root once, before visiting candidates.
func internalDirs(roots []string) (map[string]bool, error) {
	dirs := make(map[string]bool)
	for _, root := range roots {
		for name := range storageDirNames {
			dir, err := canonicalStoragePath(filepath.Join(root, name))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, xerrors.Errorf("resolving %s under %s: %w", name, root, err)
			}
			dirs[dir] = true
		}
	}
	return dirs, nil
}

// isInternal checks an absolute path and its ancestors, including layouts of detached stores.
func isInternal(path string, dirs map[string]bool) bool {
	for dir := path; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if dirs[dir] {
			return true
		}
		if !storageDirNames[filepath.Base(dir)] {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), paths.MetaFile)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

// resolveStorageRoot checks the supplied path and its target against the same layout.
// An internal path returns an empty root so discovery can skip it.
func resolveStorageRoot(path string, dirs map[string]bool) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", xerrors.Errorf("path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil || isInternal(abs, dirs) {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil || (abs != canon && isInternal(canon, dirs)) {
		return "", err
	}
	return canon, nil
}

// containsStorageRoot checks whether the proposed layout would claim an open
// root or clear it as stash. The paths must be canonical.
func containsStorageRoot(path string, roots []string) (bool, error) {
	if len(roots) == 0 {
		return false, nil
	}
	dirs, err := internalDirs([]string{path})
	if err != nil {
		return false, err
	}
	for dir := range dirs {
		for _, root := range roots {
			if rel, err := filepath.Rel(dir, root); err == nil && filepath.IsLocal(rel) {
				return true, nil
			}
		}
	}
	return false, nil
}

// CanonicalStorageRoot checks for layout conflicts before attaching a local directory.
func CanonicalStorageRoot(path string, roots []string) (string, error) {
	dirs, err := internalDirs(roots)
	if err != nil {
		return "", err
	}
	canon, err := resolveStorageRoot(path, dirs)
	if err != nil {
		return "", xerrors.Errorf("resolving storage path: %w", err)
	}
	if canon == "" {
		return "", xerrors.Errorf("cannot attach %s: internal storage directory", path)
	}
	overlap, err := containsStorageRoot(canon, roots)
	if err != nil {
		return "", err
	}
	if overlap {
		return "", xerrors.Errorf("cannot attach %s: an internal storage directory contains a storage root", path)
	}
	return canon, nil
}

// isSkippedStorageDir preserves the scan exclusions even outside storage roots.
func isSkippedStorageDir(name string) bool {
	switch name {
	case "yugabyte", "skiff", "forest", "forest-token":
		return true
	case hashfolder.DIR_OPEN, hashfolder.DIR_ACL:
		return false
	}
	return storageDirNames[name]
}

func canonicalStoragePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func sameStoragePath(a, b string) bool {
	if a == b {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

func isWritableDir(dir string) bool {
	f, err := os.CreateTemp(dir, ".skiff-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// discoverWritableStoragePaths prunes internal subtrees before probing write access.
func discoverWritableStoragePaths(dataRoot string, roots ...string) ([]string, error) {
	dirs, err := internalDirs(roots)
	if err != nil {
		return nil, err
	}
	dataRoot, err = resolveStorageRoot(dataRoot, dirs)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || dataRoot == "" {
		return nil, err
	}
	info, err := os.Stat(dataRoot)
	if err != nil {
		return nil, xerrors.Errorf("stat data root %s: %w", dataRoot, err)
	}
	if !info.IsDir() {
		return nil, xerrors.Errorf("data root %s is not a directory", dataRoot)
	}

	var pathsOut []string
	type scanEntry struct {
		path  string
		depth int
	}
	queue := []scanEntry{{path: dataRoot, depth: 0}}

	for len(queue) > 0 {
		entry := queue[0]
		queue = queue[1:]

		if isInternal(entry.path, dirs) {
			continue
		}
		// A conflicting parent can still contain other usable mounts.
		checkParent := entry.depth == maxStorageScanDepth
		if entry.depth < maxStorageScanDepth {
			children, err := os.ReadDir(entry.path)
			if os.IsPermission(err) {
				continue
			}
			if err != nil {
				return nil, xerrors.Errorf("reading %s: %w", entry.path, err)
			}
			for _, child := range children {
				name := child.Name()
				checkParent = checkParent || storageDirNames[name]
				if child.IsDir() && !isSkippedStorageDir(name) {
					queue = append(queue, scanEntry{path: filepath.Join(entry.path, name), depth: entry.depth + 1})
				}
			}
		}

		if checkParent {
			overlap, err := containsStorageRoot(entry.path, roots)
			if err != nil {
				return nil, err
			}
			if overlap {
				continue
			}
		}
		if !isWritableDir(entry.path) {
			continue
		}
		duplicate := slices.ContainsFunc(pathsOut, func(p string) bool { return sameStoragePath(p, entry.path) })
		if !duplicate {
			pathsOut = append(pathsOut, entry.path)
		}
	}

	sort.Strings(pathsOut)
	return pathsOut, nil
}

func defaultPDPStorageMeta() storiface.LocalStorageMeta {
	return storiface.LocalStorageMeta{
		ID:       storiface.ID(uuid.New().String()),
		Weight:   defaultPDPStorageWeight,
		CanStore: true,
		CanSeal:  true,
	}
}

func ensureSectorstoreJSON(storagePath string) error {
	metaPath := filepath.Join(storagePath, paths.MetaFile)
	_, err := os.Stat(metaPath)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return xerrors.Errorf("statting %s: %w", metaPath, err)
	}

	meta := defaultPDPStorageMeta()
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return xerrors.Errorf("marshaling storage metadata: %w", err)
	}
	if err := os.WriteFile(metaPath, b, 0o644); err != nil {
		return xerrors.Errorf("persisting storage metadata (%s): %w", metaPath, err)
	}

	log.Infof("initialized %s at %s", paths.MetaFile, metaPath)
	return nil
}
