package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// bundleCache fetches code bundles by digest, verifies them and extracts them
// once into <dir>/<sha256>.
type bundleCache struct {
	dir   string
	fetch func(ctx context.Context, digest string) ([]byte, error)
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newBundleCache(dir string, fetch func(context.Context, string) ([]byte, error)) *bundleCache {
	return &bundleCache{dir: dir, fetch: fetch, locks: map[string]*sync.Mutex{}}
}

func validDigest(d string) bool {
	if !strings.HasPrefix(d, "sha256:") || len(d) != 71 {
		return false
	}
	_, err := hex.DecodeString(d[7:])
	return err == nil
}

// Path returns the directory holding the bundle's files, fetching it if needed.
func (c *bundleCache) Path(ctx context.Context, digest string) (string, error) {
	if !validDigest(digest) {
		return "", fmt.Errorf("invalid bundle digest %q", digest)
	}
	target := filepath.Join(c.dir, digest[7:])
	if isDir(target) {
		return target, nil
	}
	c.mu.Lock()
	l := c.locks[digest]
	if l == nil {
		l = &sync.Mutex{}
		c.locks[digest] = l
	}
	c.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	if isDir(target) {
		return target, nil
	}
	data, err := c.fetch(ctx, digest)
	if err != nil {
		return "", fmt.Errorf("fetch bundle %s: %w", digest, err)
	}
	sum := sha256.Sum256(data)
	if actual := "sha256:" + hex.EncodeToString(sum[:]); actual != digest {
		return "", fmt.Errorf("bundle digest mismatch: expected %s, got %s", digest, actual)
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return "", err
	}
	tmp := target + ".partial"
	_ = os.RemoveAll(tmp)
	if err := extract(data, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return target, nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// extract unpacks a tar.gz bundle into dest. Only regular files and
// directories are allowed, at relative paths that stay inside dest: absolute
// paths, "..", links and device files are refused.
func extract(data []byte, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid bundle: %w", err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid bundle: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("unsafe path in bundle: %s", h.Name)
		}
		p := filepath.Join(dest, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsafe entry in bundle: %s (links and special files are not allowed)", h.Name)
		}
	}
}
