package migration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func contextWithCancelAfter(parent context.Context, after int) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	return ctx, cancel
}

// readStateForTest / writeStateForTest manipulate checkpoints in tests.
func readStateForTest(path string) (*ImportState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state ImportState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func writeStateForTest(path string, state *ImportState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// TestExportCancellationStopsWrites verifies that after cancellation no
// manifest commit marker exists and the package is treated as incomplete.
func TestExportCancellationStopsWrites(t *testing.T) {
	src := newTestEnv(t)
	for i := 0; i < 5; i++ {
		b := src.seedBookmark(sampleBookmark(
			"https://site.example/"+string(rune('a'+i)), "T"))
		src.writeAsset(model.GetArchivePath(&b), []byte("payload"))
	}

	pkgDir := filepath.Join(src.dir, "package")
	ctx, cancel := context.WithCancel(src.ctx)
	cancel() // already cancelled before starting

	start := time.Now()
	_, err := NewExporter(src.db, src.fs).Run(ctx, ExportOptions{
		OutputDir: pkgDir, IncludeAssets: true,
	}, ExportProgress{})
	require.ErrorIs(t, err, ErrCancelled)
	assert.Less(t, time.Since(start), time.Second, "cancelled export must stop promptly")

	// The manifest (commit marker) must not exist for a cancelled export.
	_, err = os.Stat(filepath.Join(pkgDir, ManifestName))
	assert.True(t, os.IsNotExist(err))
}

// TestImportCancellationStopsNewWrites checks the 1-second stop requirement and
// ensures a resume after cancellation converges without duplicates.
func TestImportCancellationStopsNewWrites(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	for i := 0; i < 8; i++ {
		src.seedBookmark(sampleBookmark(
			"https://site.example/"+string(rune('a'+i)),
			"Title "+string(rune('a'+i))))
	}
	pkgDir := exportPackage(t, src, false)
	importer := NewImporter(dst.db, dst.fs)

	ctx, cancel := context.WithCancel(dst.ctx)
	// Cancel almost immediately.
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := importer.Run(ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	elapsed := time.Since(start)
	require.ErrorIs(t, err, ErrCancelled)
	assert.Less(t, elapsed, time.Second, "no new writes after cancellation within 1s")

	// Resume and verify full convergence.
	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state.Finished)
	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 8, count)
}

// TestCorruptAssetIsRejected proves a tampered asset fails integrity checks and
// cannot leave a half-written bookmark.
func TestCorruptAssetIsRejected(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	book := src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	src.writeAsset(model.GetThumbnailPath(&book), []byte("original-thumb"))
	pkgDir := exportPackage(t, src, true)

	// Tamper the packaged thumbnail bytes without updating the manifest.
	manifest, err := ReadManifest(filepath.Join(pkgDir, ManifestName))
	require.NoError(t, err)
	asset, ok := manifest.Bookmarks[0].AssetByKind(AssetKindThumbnail)
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, asset.Path), []byte("TAMPERED"), 0o644))

	importer := NewImporter(dst.db, dst.fs)
	_, err = importer.LoadManifest(pkgDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "corrupted")

	// Nothing should have been written to the target.
	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

// TestNoHalfAssetAfterFailure ensures a failed asset copy leaves only .tmp
// artifacts that are cleaned on the next run, never a final asset at its path.
func TestNoHalfAssetAfterFailure(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	book := src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	src.writeAsset(model.GetThumbnailPath(&book), []byte("thumb-bytes"))
	pkgDir := exportPackage(t, src, true)

	ctx, cancel := context.WithCancel(dst.ctx)
	cancel()
	importer := NewImporter(dst.db, dst.fs)
	_, _ = importer.Run(ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})

	// No final thumbnail may exist at the destination storage path.
	targetRel := StorageRelPath(1, AssetKindThumbnail)
	assert.False(t, dst.assetExists(targetRel))

	// Re-running with a valid context succeeds end to end.
	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state.Finished)
}
