package migration

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/spf13/afero"
)

// readRand fills b with cryptographically secure random bytes.
func readRand(b []byte) (int, error) {
	return rand.Read(b)
}

// copyBufferCtx is an io.CopyBuffer loop that observes ctx. Because the
// context is checked before every buffered write, cancelling stops new writes
// within one buffer-sized step (well under one second). An in-flight target
// file is always a .tmp sibling which the caller discards on error, so no
// half-written asset is ever exposed.
func copyBufferCtx(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}

		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[0:nr])
			if nw < 0 || nr < nw {
				return written, errors.New("invalid write result")
			}
			written += int64(nw)
			if ew != nil {
				return written, ew
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if er != nil {
			if errors.Is(er, io.EOF) {
				return written, nil
			}
			return written, er
		}
	}
}

// copyAferoToOS copies a file held in an afero filesystem (shiori storage) to
// a regular OS path, streaming through buf and renaming into place atomically.
func copyAferoToOS(ctx context.Context, srcFS afero.Fs, srcPath, dst string, buf []byte) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o744); err != nil {
		return 0, fmt.Errorf("create destination directory: %w", err)
	}

	in, err := srcFS.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	tmpPath := dst + TempSuffix
	out, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}

	n, copyErr := copyBufferCtx(ctx, out, in, buf)
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(tmpPath)
		return n, copyErr
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return n, closeErr
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return n, err
	}
	return n, nil
}

// copyOSToAfero streams an OS file into an afero filesystem, using a temporary
// sibling file plus rename to avoid half-written assets.
func copyOSToAfero(ctx context.Context, dstFS afero.Fs, src, dstPath string, buf []byte) (int64, error) {
	if err := dstFS.MkdirAll(filepath.Dir(dstPath), 0o744); err != nil {
		return 0, fmt.Errorf("create destination directory: %w", err)
	}

	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	tmpPath := dstPath + TempSuffix
	out, err := dstFS.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}

	n, copyErr := copyBufferCtx(ctx, out, in, buf)
	closeErr := out.Close()
	if copyErr != nil {
		dstFS.Remove(tmpPath)
		return n, copyErr
	}
	if closeErr != nil {
		dstFS.Remove(tmpPath)
		return n, closeErr
	}

	if err := dstFS.Rename(tmpPath, dstPath); err != nil {
		dstFS.Remove(tmpPath)
		return n, err
	}
	return n, nil
}

// removeTempArtifacts deletes leftover .tmp files from an earlier interrupted
// run so they cannot be mistaken for finished data.
func removeTempArtifacts(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && filepath.Ext(path) == TempSuffix {
			return os.Remove(path)
		}
		return nil
	})
}
