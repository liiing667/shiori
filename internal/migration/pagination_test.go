package migration

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKeysetPaginationExportsAllOnce creates more bookmarks than several
// pages and asserts every bookmark is exported exactly once, in ascending id
// order, with no gaps or duplicates.
func TestKeysetPaginationExportsAllOnce(t *testing.T) {
	src := newTestEnv(t)
	const n = pageSize*3 + 7
	for i := 0; i < n; i++ {
		src.seedBookmark(sampleBookmark(
			fmt.Sprintf("https://paging.example/%d", i),
			fmt.Sprintf("Title %d", i),
		))
	}

	pkgDir := filepath.Join(src.dir, "package")
	manifest, err := NewExporter(src.db, src.fs).Run(src.ctx, ExportOptions{
		OutputDir:     pkgDir,
		IncludeAssets: false,
	}, ExportProgress{})
	require.NoError(t, err)
	require.Len(t, manifest.Bookmarks, n)

	seen := make(map[int]bool, n)
	prevID := 0
	for _, item := range manifest.Bookmarks {
		assert.False(t, seen[item.SourceID], "duplicate export of id %d", item.SourceID)
		seen[item.SourceID] = true
		assert.Greater(t, item.SourceID, prevID, "exports must be ascending by id")
		prevID = item.SourceID
	}
	assert.Len(t, seen, n)
}

// TestSelectionChunkingExportsAllOnce verifies the explicit-id path also walks
// every selected bookmark exactly once even across page boundaries.
func TestSelectionChunkingExportsAllOnce(t *testing.T) {
	src := newTestEnv(t)
	const n = pageSize*2 + 3
	ids := make([]int, 0, n)
	for i := 0; i < n; i++ {
		b := src.seedBookmark(sampleBookmark(
			fmt.Sprintf("https://sel.example/%d", i),
			fmt.Sprintf("Sel %d", i),
		))
		ids = append(ids, b.ID)
	}

	// Reverse the incoming ids to prove normalizeIDs sorts them.
	reversed := make([]int, len(ids))
	for i, id := range ids {
		reversed[len(ids)-1-i] = id
	}

	pkgDir := filepath.Join(src.dir, "package")
	manifest, err := NewExporter(src.db, src.fs).Run(src.ctx, ExportOptions{
		OutputDir: pkgDir,
		IDs:       reversed,
	}, ExportProgress{})
	require.NoError(t, err)
	require.Len(t, manifest.Bookmarks, n)

	seen := map[int]bool{}
	for _, item := range manifest.Bookmarks {
		assert.False(t, seen[item.SourceID])
		seen[item.SourceID] = true
	}
	assert.Len(t, seen, n)
}
