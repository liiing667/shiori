package migration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCorruptPackageFailsBeforeAnyWrite proves the whole-package validation in
// Run aborts before a single target write when any asset checksum is wrong.
func TestCorruptPackageFailsBeforeAnyWrite(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	book := src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	src.writeAsset(model.GetThumbnailPath(&book), []byte("good-thumb"))
	pkgDir := exportPackage(t, src, true)

	manifest, err := ReadManifest(filepath.Join(pkgDir, ManifestName))
	require.NoError(t, err)
	asset, ok := manifest.Bookmarks[0].AssetByKind(AssetKindThumbnail)
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, asset.Path), []byte("BAD"), 0o644))

	importer := NewImporter(dst.db, dst.fs)
	_, runErr := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.Error(t, runErr)
	assert.Contains(t, runErr.Error(), "corrupted")

	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, count, "validation failure must not write any bookmark")

	// No checkpoint should have been created either, since failure precedes it.
	_, statErr := os.Stat(filepath.Join(pkgDir, StateName))
	assert.True(t, os.IsNotExist(statErr))
}

// TestRollbackCreatedItemRemovesRowAndAssets verifies the rollback helper used
// when an asset restore fails after a bookmark row was created.
func TestRollbackCreatedItemRemovesRowAndAssets(t *testing.T) {
	dst := newTestEnv(t)

	saved := dst.seedBookmark(sampleBookmark("https://a.example/", "Target"))
	dst.writeAsset(model.GetThumbnailPath(&saved), []byte("thumb"))
	dst.writeAsset(model.GetArchivePath(&saved), []byte("archive"))

	importer := NewImporter(dst.db, dst.fs)
	importer.rollbackCreatedItem(saved.ID)

	_, exists, err := dst.db.GetBookmark(dst.ctx, saved.ID, "")
	require.NoError(t, err)
	assert.False(t, exists, "rollback must delete the bookmark row")
	assert.False(t, dst.assetExists(model.GetThumbnailPath(&saved)))
	assert.False(t, dst.assetExists(model.GetArchivePath(&saved)))
}

// TestRepairedPackageImportsAfterValidationFailure shows that once the damaged
// asset is restored (with matching checksums), the package imports cleanly.
func TestRepairedPackageImportsAfterValidationFailure(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	book := src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	src.writeAsset(model.GetThumbnailPath(&book), []byte("good-thumb"))
	pkgDir := exportPackage(t, src, true)

	manifest, err := ReadManifest(filepath.Join(pkgDir, ManifestName))
	require.NoError(t, err)
	asset, ok := manifest.Bookmarks[0].AssetByKind(AssetKindThumbnail)
	require.True(t, ok)

	// Damage then repair the bytes, recomputing the manifest checksum.
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, asset.Path), []byte("BAD"), 0o644))
	importer := NewImporter(dst.db, dst.fs)
	_, err = importer.LoadManifest(pkgDir)
	require.Error(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, asset.Path), []byte("good-thumb"), 0o644))
	sum, size, err := HashFile(filepath.Join(pkgDir, asset.Path))
	require.NoError(t, err)
	manifest.Bookmarks[0].Assets[0].SHA256 = sum
	manifest.Bookmarks[0].Assets[0].Size = size
	require.NoError(t, WriteManifest(filepath.Join(pkgDir, ManifestName), manifest))

	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state.Finished)
	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}
