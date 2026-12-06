// Package middleware implements ARTEX's CloudWeGo Eino ADK middlewares:
// guard/interrupt approval, settlement wrap-up, compaction+413 reactive retry,
// skill-gated toolsearch, worker finalizer tracking, and sidequestion capture.
package middleware

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/plantask"
	"github.com/cloudwego/eino/adk/middlewares/reduction"
)

// LocalFSBackend stores offloaded tool outputs (reduction) and persistent task
// files (plantask) safely under a root directory on local disk.
type LocalFSBackend struct {
	root string
}

var (
	_ reduction.Backend = (*LocalFSBackend)(nil)
	_ plantask.Backend  = (*LocalFSBackend)(nil)
)

// NewLocalFSBackend constructs a directory-confined filesystem backend.
func NewLocalFSBackend(root string) *LocalFSBackend {
	return &LocalFSBackend{root: root}
}

func (b *LocalFSBackend) resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" || p == "." {
		return b.root, nil
	}
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(b.root, p)
		if err == nil && filepath.IsLocal(rel) {
			return p, nil
		}
		// Treat leading slash as virtual path under b.root (used by Eino plantask/reduction).
		p = strings.TrimLeft(p, `/\`)
	}
	cleaned := filepath.Clean(filepath.Join(b.root, p))
	rel, err := filepath.Rel(b.root, cleaned)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q escapes backend root", p)
	}
	return cleaned, nil
}

func (b *LocalFSBackend) Write(_ context.Context, req *filesystem.WriteRequest) error {
	if req == nil {
		return nil
	}
	full, err := b.resolve(req.FilePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(req.Content), 0o600)
}

func (b *LocalFSBackend) Read(_ context.Context, req *filesystem.ReadRequest) (*filesystem.FileContent, error) {
	if req == nil {
		return &filesystem.FileContent{}, nil
	}
	full, err := b.resolve(req.FilePath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	return &filesystem.FileContent{Content: string(data)}, nil
}

func (b *LocalFSBackend) LsInfo(_ context.Context, req *filesystem.LsInfoRequest) ([]filesystem.FileInfo, error) {
	dir := b.root
	if req != nil && req.Path != "" {
		resolved, err := b.resolve(req.Path)
		if err != nil {
			return nil, err
		}
		dir = resolved
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]filesystem.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, _ := e.Info()
		fi := filesystem.FileInfo{
			Path:  filepath.ToSlash(filepath.Join(req.Path, e.Name())),
			IsDir: e.IsDir(),
		}
		if info != nil {
			fi.Size = info.Size()
			fi.ModifiedAt = info.ModTime().UTC().Format("2006-01-02T15:04:05Z")
		}
		out = append(out, fi)
	}
	return out, nil
}

func (b *LocalFSBackend) Delete(_ context.Context, req *plantask.DeleteRequest) error {
	if req == nil {
		return nil
	}
	full, err := b.resolve(req.FilePath)
	if err != nil {
		return err
	}
	err = os.Remove(full)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
