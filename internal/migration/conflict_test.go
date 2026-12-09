package migration

import (
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func exportPackage(t *testing.T, env *testEnv, includeAssets bool) string {
	t.Helper()
	pkgDir := filepath.Join(env.dir, "package")
	_, err := NewExporter(env.db, env.fs).Run(env.ctx, ExportOptions{
		OutputDir:     pkgDir,
		IncludeAssets: includeAssets,
	}, ExportProgress{})
	require.NoError(t, err)
	return pkgDir
}

// TestConflictSkip leaves the pre-existing target bookmark untouched.
func TestConflictSkip(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	src.seedBookmark(sampleBookmark("https://x.example/", "Source Title", "src-tag"))
	// Target already has the same URL with different data.
	target := dst.seedBookmark(sampleBookmark("https://x.example/", "Target Title", "dst-tag"))
	dst.writeAsset(model.GetThumbnailPath(&target), []byte("TARGET-THUMB"))

	pkgDir := exportPackage(t, src, true)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)

	plan, err := importer.BuildPlan(dst.ctx, pkgDir, ConflictSkip)
	require.NoError(t, err)
	assert.Equal(t, 0, plan.Create)
	assert.Equal(t, 1, plan.Merge)

	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	got, exists, err := dst.db.GetBookmark(dst.ctx, target.ID, "")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "Target Title", got.Title)
	assert.Contains(t, tagNames(got.Tags), "dst-tag")
	assert.NotContains(t, tagNames(got.Tags), "src-tag")

	// No duplicate bookmark and the target's asset is untouched.
	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	thumb, err := dst.readAsset(model.GetThumbnailPath(&target))
	require.NoError(t, err)
	assert.Equal(t, "TARGET-THUMB", string(thumb))

	assert.Equal(t, itemSkipped, state.Items[ItemKey(manifest.Bookmarks[0])].Status)
}

// TestConflictOverwrite replaces metadata/content/tags but keeps the id.
func TestConflictOverwrite(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	saved := src.seedBookmark(sampleBookmark("https://x.example/", "Source Title", "src-tag"))
	src.writeAsset(model.GetThumbnailPath(&saved), []byte("SRC-THUMB"))
	target := dst.seedBookmark(sampleBookmark("https://x.example/", "Target Title", "dst-tag"))

	pkgDir := exportPackage(t, src, true)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)

	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictOverwrite, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	got, exists, err := dst.db.GetBookmark(dst.ctx, target.ID, "")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, target.ID, got.ID, "stable id must be preserved")
	assert.Equal(t, "Source Title", got.Title)
	assert.Equal(t, saved.Content, got.Content)
	names := tagNames(got.Tags)
	assert.Contains(t, names, "src-tag")
	assert.NotContains(t, names, "dst-tag")

	// The asset now reflects the source content at the same target path.
	thumb, err := dst.readAsset(model.GetThumbnailPath(&target))
	require.NoError(t, err)
	assert.Equal(t, "SRC-THUMB", string(thumb))
}

// TestConflictRename keeps both bookmarks by giving the incoming one a unique
// URL and marked title.
func TestConflictRename(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	src.seedBookmark(sampleBookmark("https://x.example/", "Source Title"))
	dst.seedBookmark(sampleBookmark("https://x.example/", "Target Title"))

	pkgDir := exportPackage(t, src, false)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)

	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictRename, IncludeAssets: false, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	all, err := dst.db.GetBookmarks(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	require.Len(t, all, 2)

	titles := []string{all[0].Title, all[1].Title}
	assert.Contains(t, titles, "Target Title")
	var renamed string
	for _, b := range all {
		if b.Title != "Target Title" {
			renamed = b.Title
		}
	}
	assert.Contains(t, renamed, "Source Title")
	assert.Contains(t, renamed, "migrated")
}

// TestConflictMerge fills only missing target fields and unions tags.
func TestConflictMerge(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	incoming := sampleBookmark("https://x.example/", "Source Title", "shared", "src-only")
	incoming.Excerpt = "source excerpt"
	saved := src.seedBookmark(incoming)

	existing := sampleBookmark("https://x.example/", "Target Title", "shared", "dst-only")
	existing.Excerpt = "" // target lacks an excerpt, so it should be filled
	existing.Content = "" // and lacks readable content
	existing.HasContent = false
	target := dst.seedBookmark(existing)

	pkgDir := exportPackage(t, src, false)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)

	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictMerge, IncludeAssets: false, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	got, exists, err := dst.db.GetBookmark(dst.ctx, target.ID, "")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "Target Title", got.Title, "existing target title is preserved")
	assert.Equal(t, "source excerpt", got.Excerpt, "empty target field is filled")
	assert.Equal(t, saved.Content, got.Content, "missing content is filled")

	names := tagNames(got.Tags)
	assert.Contains(t, names, "shared")
	assert.Contains(t, names, "src-only")
	assert.Contains(t, names, "dst-only")
}
