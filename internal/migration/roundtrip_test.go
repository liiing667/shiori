package migration

import (
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExportImportRoundTrip verifies that a full snapshot (metadata, readable
// content, tags and every asset kind) survives an export/import cycle,
// including titles with angle brackets and tags containing quotes.
func TestExportImportRoundTrip(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	book := src.seedBookmark(trickyBookmark())
	src.writeAsset(model.GetThumbnailPath(&book), []byte("THUMB-DATA"))
	src.writeAsset(model.GetArchivePath(&book), []byte("ARCHIVE-DATA-12345"))
	src.writeAsset(model.GetEbookPath(&book), []byte("EPUB-DATA"))

	pkgDir := filepath.Join(src.dir, "package")
	exporter := NewExporter(src.db, src.fs)
	manifest, err := exporter.Run(src.ctx, ExportOptions{
		OutputDir:     pkgDir,
		IncludeAssets: true,
	}, ExportProgress{})
	require.NoError(t, err)
	require.Len(t, manifest.Bookmarks, 1)

	// The tricky title and quoted tag must be preserved verbatim.
	item := manifest.Bookmarks[0]
	assert.Equal(t, "Title with <angle> brackets and <b>tags</b>", item.Title)
	assert.Contains(t, item.Tags, `tag with "quotes"`)
	assert.Equal(t, "body with < and > and \"quotes\"", item.Content)
	require.Len(t, item.Assets, 3)

	// Import into an empty target library with the default skip policy.
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)
	plan, err := importer.BuildPlan(dst.ctx, pkgDir, ConflictSkip)
	require.NoError(t, err)
	assert.Equal(t, 1, plan.Create)
	assert.Equal(t, 0, plan.Merge)

	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir:    pkgDir,
		Policy:        ConflictSkip,
		IncludeAssets: true,
		Confirmed:     true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state.Finished)

	// Reopen via the database exactly like a freshly restarted shiori.
	got, exists, err := dst.db.GetBookmark(dst.ctx, 0, book.URL)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "Title with <angle> brackets and <b>tags</b>", got.Title)
	assert.Equal(t, "body with < and > and \"quotes\"", got.Content)
	assert.Equal(t, "<div>q=\"x\" &lt;ok&gt;</div>", got.HTML)

	// Tags survive, including the one with quotes.
	names := tagNames(got.Tags)
	assert.Contains(t, names, `tag with "quotes"`)
	assert.Contains(t, names, "normal")

	// Assets are restored under the new target id.
	targetID := got.ID
	thumb, err := dst.readAsset(model.GetThumbnailPath(&got))
	require.NoError(t, err)
	assert.Equal(t, "THUMB-DATA", string(thumb))
	archive, err := dst.readAsset(model.GetArchivePath(&got))
	require.NoError(t, err)
	assert.Equal(t, "ARCHIVE-DATA-12345", string(archive))
	ebook, err := dst.readAsset(model.GetEbookPath(&got))
	require.NoError(t, err)
	assert.Equal(t, "EPUB-DATA", string(ebook))
	_ = targetID
}

// TestExportSelectedIDs ensures only the chosen bookmarks are snapshotted.
func TestExportSelectedIDs(t *testing.T) {
	src := newTestEnv(t)
	a := src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	src.seedBookmark(sampleBookmark("https://b.example/", "B"))
	src.seedBookmark(sampleBookmark("https://c.example/", "C"))

	pkgDir := filepath.Join(src.dir, "package")
	_, err := NewExporter(src.db, src.fs).Run(src.ctx, ExportOptions{
		OutputDir: pkgDir,
		IDs:       []int{a.ID},
	}, ExportProgress{})
	require.NoError(t, err)

	manifest, err := ReadManifest(filepath.Join(pkgDir, ManifestName))
	require.NoError(t, err)
	require.Len(t, manifest.Bookmarks, 1)
	assert.Equal(t, "https://a.example/", manifest.Bookmarks[0].URL)
}
