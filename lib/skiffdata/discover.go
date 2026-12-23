// Package skiffdata provides Curio-PDP storage candidate discovery and path helpers.
package skiffdata

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

var sectorDirNames = func() map[string]struct{} {
	out := map[string]struct{}{
		paths.StashDirName: {},
	}
	for _, ft := range storiface.PathTypes {
		out[ft.String()] = struct{}{}
	}
	return out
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

// DiscoverStorageCandidates lists writable directories under dataRoot for UI selection.
func DiscoverStorageCandidates(dataRoot string, roots ...storiface.LocalPath) ([]string, error) {
	return discoverWritableStoragePaths(dataRoot, roots...)
}

// EnsurePDPSectorstore creates sectorstore.json with PDP defaults when missing.
func EnsurePDPSectorstore(storagePath string) error {
	_, err := PreparePDPStoragePath(storagePath, nil)
	return err
}

// PreparePDPStoragePath validates and initializes a path, returning the directory to open.
func PreparePDPStoragePath(storagePath string, roots []storiface.LocalPath) (string, error) {
	path, _, err := resolveStorageRoot(storagePath, roots)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", xerrors.Errorf("cannot attach an internal storage directory")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", xerrors.Errorf("stat path: %w", err)
	}
	if !info.IsDir() {
		return "", xerrors.Errorf("path is not a directory: %s", path)
	}
	if containsStorageRoot(path, roots) {
		return "", xerrors.Errorf("an internal storage directory already contains a storage root")
	}
	if err := ensureSectorstoreJSON(path); err != nil {
		return "", err
	}
	return path, nil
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

// pdpStorageTargets resolves the two hash spaces and their symlinked buckets once per request.
func pdpStorageTargets(roots []storiface.LocalPath) (map[string]bool, error) {
	targets := make(map[string]bool)
	for _, root := range roots {
		for _, name := range []string{hashfolder.DIR_OPEN, hashfolder.DIR_ACL} {
			space, err := canonicalStoragePath(filepath.Join(root.Path, name))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			info, err := os.Stat(space)
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				continue
			}
			targets[space] = true

			entries, err := os.ReadDir(space)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink == 0 || len(entry.Name()) != 2 {
					continue
				}
				if _, err := strconv.ParseUint(entry.Name(), 16, 8); err != nil {
					continue
				}
				target, err := canonicalStoragePath(filepath.Join(space, entry.Name()))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				targets[target] = true
			}
		}
	}
	return targets, nil
}

// resolveStorageRoot returns an empty path for an internal directory or its target.
func resolveStorageRoot(path string, roots []storiface.LocalPath) (string, map[string]bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	targets, err := pdpStorageTargets(roots)
	if err != nil {
		log.Warnw("Checking piece storage targets", "error", err)
		return "", nil, xerrors.Errorf("could not verify storage folders")
	}
	if isInternalStorageDir(abs, targets) {
		return "", nil, nil
	}
	canon, err := CanonicalLocalPath(path)
	if err != nil || (abs != canon && isInternalStorageDir(canon, targets)) {
		return "", nil, err
	}
	return canon, targets, nil
}

// isStorageLayoutDir reports whether a name is reserved directly under a storage root.
func isStorageLayoutDir(name string) bool {
	_, sector := sectorDirNames[name]
	return sector || name == hashfolder.DIR_OPEN || name == hashfolder.DIR_ACL
}

// containsStorageRoot checks an absolute path for conflicts, allowing configured parents with existing metadata.
func containsStorageRoot(path string, roots []storiface.LocalPath) bool {
	var configured, conflict bool
	for _, root := range roots {
		existing, err := filepath.Abs(root.Path)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(path, existing)
		if err != nil {
			continue
		}
		if rel == "." {
			configured = true
			continue
		}
		name, _, _ := strings.Cut(rel, string(filepath.Separator))
		if isStorageLayoutDir(name) {
			conflict = true
		}
	}
	if configured && conflict {
		info, err := os.Stat(filepath.Join(path, paths.MetaFile))
		return err != nil || !info.Mode().IsRegular()
	}
	return conflict
}

// isInternalStorageDir checks an absolute path and its ancestors against the storage layout.
func isInternalStorageDir(path string, targets map[string]bool) bool {
	for dir := path; ; dir = filepath.Dir(dir) {
		if targets[dir] {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
		if !isStorageLayoutDir(filepath.Base(dir)) {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), paths.MetaFile)); err == nil {
			return true
		}
	}
}

func isSkippedStorageDir(name string) bool {
	switch name {
	case paths.FetchTempSubdir, "yugabyte", "skiff", "forest", "forest-token":
		return true
	}
	_, ok := sectorDirNames[name]
	return ok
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

func discoverWritableStoragePaths(dataRoot string, roots ...storiface.LocalPath) ([]string, error) {
	dataRoot, targets, err := resolveStorageRoot(dataRoot, roots)
	if err != nil || dataRoot == "" {
		return nil, err
	}
	info, err := os.Stat(dataRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, xerrors.Errorf("stat data root %s: %w", dataRoot, err)
	}
	if !info.IsDir() {
		return nil, xerrors.Errorf("data root %s is not a directory", dataRoot)
	}

	var pathsOut []string
	seen := make(map[string]struct{})

	addPath := func(p string) {
		canon, err := canonicalStoragePath(p)
		if err != nil {
			canon = filepath.Clean(p)
		}
		if _, ok := seen[canon]; ok || containsStorageRoot(canon, roots) {
			return
		}
		for _, existing := range pathsOut {
			if sameStoragePath(canon, existing) {
				return
			}
		}
		seen[canon] = struct{}{}
		pathsOut = append(pathsOut, canon)
	}

	if isWritableDir(dataRoot) {
		addPath(dataRoot)
	}

	type scanEntry struct {
		path  string
		depth int
	}
	queue := []scanEntry{{path: dataRoot, depth: 0}}

	for len(queue) > 0 {
		entry := queue[0]
		queue = queue[1:]

		if entry.depth >= maxStorageScanDepth {
			continue
		}

		children, err := os.ReadDir(entry.path)
		if err != nil {
			if os.IsPermission(err) {
				continue
			}
			return nil, xerrors.Errorf("reading %s: %w", entry.path, err)
		}

		for _, child := range children {
			if !child.IsDir() {
				continue
			}
			childPath := filepath.Join(entry.path, child.Name())
			if isSkippedStorageDir(child.Name()) || isInternalStorageDir(childPath, targets) {
				continue
			}

			if isWritableDir(childPath) {
				addPath(childPath)
			}
			queue = append(queue, scanEntry{path: childPath, depth: entry.depth + 1})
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
