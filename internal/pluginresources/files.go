// Package pluginresources implements the built-in files, assets and cache
// providers. All three are native plugins: they can be disabled and re-enabled
// but pluginlife refuses to uninstall them.
package pluginresources

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
)

const (
	FilesServiceName  = "files"
	FilesPluginID     = "files"
	AssetsServiceName = "assets"
	AssetsPluginID    = "assets"
	CacheServiceName  = "cache"
	CachePluginID     = "cache"
)

var (
	ErrInvalidPath = errors.New("plugin files: invalid path")
	ErrNotFound    = errors.New("plugin resources: not found")
)

// FilesService owns per-instance, per-caller private virtual roots: data/
// (persistent, default), cache/ (regenerable) and temp/ (temporary). Every
// operation goes through os.Root so symlinks cannot escape the private root.
type FilesService struct {
	instanceDir string
	instanceID  string
	quota       *pluginquota.Manager
}

func NewFilesService(instanceDir, instanceID string, quota *pluginquota.Manager) (*FilesService, error) {
	if strings.TrimSpace(instanceDir) == "" || strings.TrimSpace(instanceID) == "" {
		return nil, pluginquota.ErrInvalid
	}
	return &FilesService{instanceDir: instanceDir, instanceID: instanceID, quota: quota}, nil
}

func (s *FilesService) lock() func() {
	if s.quota == nil {
		return func() {}
	}
	return s.quota.Lock()
}

func (s *FilesService) ensure(ctx context.Context) error {
	if s.quota != nil {
		return s.quota.Ensure(ctx)
	}
	return nil
}

// ownerFromContext returns the host-derived consumer plugin ID.
func ownerFromContext(ctx context.Context) (string, error) {
	caller, ok := pluginlife.ServiceCallerFromContext(ctx)
	if !ok || caller.ConsumerID == "" {
		return "", fmt.Errorf("%w: missing host-supplied caller identity", pluginquota.ErrInvalid)
	}
	return caller.ConsumerID, nil
}

func pluginFilesDir(instanceDir, owner string) string {
	return filepath.Join(instanceDir, "plugin-files", hex.EncodeToString([]byte(owner)))
}

func openPluginRoot(instanceDir, owner string) (*os.Root, error) {
	dir := pluginFilesDir(instanceDir, owner)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(dir); err != nil {
		return nil, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidPath
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"data", "cache", "temp"} {
		if err := root.Mkdir(name, 0700); err != nil {
			if !os.IsExist(err) {
				root.Close()
				return nil, err
			}
			info, statErr := root.Lstat(name)
			if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				root.Close()
				return nil, ErrInvalidPath
			}
		}
	}
	return root, nil
}

// parseVirtualPath maps a relative virtual path to one of data/, cache/ or
// temp/. A path without an explicit root prefix defaults to data/.
func parseVirtualPath(raw string, allowRoot bool) (root, rel, virtual string, err error) {
	if strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") || strings.ContainsRune(raw, ':') {
		return "", "", "", ErrInvalidPath
	}
	parts := strings.Split(raw, "/")
	if len(parts) == 1 && parts[0] == "" {
		if allowRoot {
			return "data", "", "data", nil
		}
		return "", "", "", ErrInvalidPath
	}
	root = "data"
	switch parts[0] {
	case "data", "cache", "temp":
		root = parts[0]
		parts = parts[1:]
	}
	if len(parts) == 0 {
		if !allowRoot {
			return "", "", "", ErrInvalidPath
		}
		return root, "", root, nil
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", "", ErrInvalidPath
		}
		if strings.IndexFunc(part, func(r rune) bool {
			return unicode.IsControl(r) || r == '\\' || r == '/'
		}) >= 0 {
			return "", "", "", ErrInvalidPath
		}
	}
	rel = path.Join(parts...)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", "", "", ErrInvalidPath
	}
	return root, rel, root + "/" + rel, nil
}

type FilesPathRequest struct {
	Path string `json:"path"`
}

type FilesWriteRequest struct {
	Path       string `json:"path"`
	DataBase64 string `json:"dataBase64"`
}

type FilesMoveRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// FileEntry is one directory listing item. Path is virtual (root/relative).
type FileEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

func (s *FilesService) handleMkdir(ctx context.Context, input any) (any, error) {
	var req FilesPathRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootName, rel, _, err := parseVirtualPath(req.Path, false)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(rootName+"/"+rel, 0700); err != nil {
		return nil, err
	}
	return true, nil
}

func (s *FilesService) handleWrite(ctx context.Context, input any) (any, error) {
	var req FilesWriteRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(req.DataBase64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid bytes", pluginquota.ErrInvalid)
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootName, rel, _, err := parseVirtualPath(req.Path, false)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	target := rootName + "/" + rel
	var oldSize int64
	if info, statErr := root.Lstat(target); statErr == nil {
		if info.IsDir() {
			return nil, ErrInvalidPath
		}
		if info.Mode().IsRegular() {
			oldSize = info.Size()
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	delta := int64(len(data)) - oldSize
	if s.quota != nil && delta > 0 {
		instanceLimit, pluginLimit, err := s.quota.ApplicableLimitsLocked(ctx, owner)
		if err != nil {
			return nil, err
		}
		if instanceLimit > 0 || pluginLimit > 0 {
			before, err := s.quota.SnapshotLocked(ctx)
			if err != nil {
				return nil, err
			}
			if err := s.quota.CheckGrowth(before, owner, delta, delta); err != nil {
				return nil, err
			}
		}
	}
	if dir := path.Dir(target); dir != "." {
		if err := root.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	if err := root.WriteFile(target, data, 0600); err != nil {
		return nil, err
	}
	return int64(len(data)), nil
}

func (s *FilesService) handleRead(ctx context.Context, input any) (any, error) {
	var req FilesPathRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootName, rel, _, err := parseVirtualPath(req.Path, false)
	if err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile(rootName + "/" + rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func (s *FilesService) handleList(ctx context.Context, input any) (any, error) {
	var req FilesPathRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootName, rel, _, err := parseVirtualPath(req.Path, true)
	if err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	target := rootName
	if rel != "" {
		target = rootName + "/" + rel
	}
	file, err := root.Open(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer file.Close()
	entries, err := file.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]FileEntry, 0, len(entries))
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, infoErr
		}
		entryPath := rootName + "/" + entry.Name()
		if rel != "" {
			entryPath = rootName + "/" + path.Join(rel, entry.Name())
		}
		item := FileEntry{Name: entry.Name(), Path: entryPath, Dir: entry.IsDir()}
		if info.Mode().IsRegular() {
			item.Size = info.Size()
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *FilesService) handleMove(ctx context.Context, input any) (any, error) {
	var req FilesMoveRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	fromRoot, fromRel, _, err := parseVirtualPath(req.From, false)
	if err != nil {
		return nil, err
	}
	toRoot, toRel, _, err := parseVirtualPath(req.To, false)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	source := fromRoot + "/" + fromRel
	target := toRoot + "/" + toRel
	sourceInfo, err := root.Lstat(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if source == target {
		return true, nil
	}
	if targetInfo, statErr := root.Lstat(target); statErr == nil {
		if targetInfo.IsDir() || sourceInfo.IsDir() {
			return nil, ErrInvalidPath
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if dir := path.Dir(target); dir != "." {
		if err := root.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	// Let the OS rename replace a file target where supported; never delete the
	// destination first, so a failed rename cannot lose existing data.
	if err := root.Rename(source, target); err != nil {
		return nil, err
	}
	return true, nil
}

func (s *FilesService) handleRemove(ctx context.Context, input any) (any, error) {
	var req FilesPathRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootName, rel, _, err := parseVirtualPath(req.Path, false)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	root, err := openPluginRoot(s.instanceDir, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	target := rootName + "/" + rel
	_, statErr := root.Lstat(target)
	existed := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if err := root.RemoveAll(target); err != nil {
		return nil, err
	}
	return existed, nil
}

// Cleanup removes temporary virtual roots for every plugin under this
// instance. It runs when the files provider activates.
func (s *FilesService) Cleanup(ctx context.Context) error {
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return err
	}
	base := filepath.Join(s.instanceDir, "plugin-files")
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		_ = root.RemoveAll("temp")
		_ = root.Mkdir("temp", 0700)
		root.Close()
	}
	return nil
}

func filesOperations(s *FilesService) map[string]pluginlife.Handler {
	return map[string]pluginlife.Handler{
		"mkdir":  s.handleMkdir,
		"write":  s.handleWrite,
		"read":   s.handleRead,
		"list":   s.handleList,
		"move":   s.handleMove,
		"remove": s.handleRemove,
	}
}
