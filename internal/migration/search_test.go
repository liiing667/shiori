package migration

import (
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSearchAndOfflineReadAfterReopen proves the FTS-backed content and the
// offline assets survive the migration and remain usable after reopening the
// target database, matching the acceptance criteria.
func TestSearchAndOfflineReadAfterReopen(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	book := sampleBookmark("https://article.example/", "Quarterly Report", "finance")
	book.Content = "the confidential acquisition strategy is described in this body"
	book.HTML = "<article>the confidential acquisition strategy</article>"
	saved := src.seedBookmark(book)
	src.writeAsset(model.GetArchivePath(&saved), []byte("WARC-OFFLINE-PAYLOAD"))
	src.writeAsset(model.GetThumbnailPath(&saved), []byte("IMG-PAYLOAD"))

	pkgDir := exportPackage(t, src, true)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)
	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, IncludeAssets: true, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	// Reopen the target database exactly like a restarted process.
	reopened, err := reopenDatabase(dst)
	require.NoError(t, err)

	// Full-text search over the imported readable content must hit.
	results, err := reopened.GetBookmarks(dst.ctx, model.DBGetBookmarksOptions{
		Keyword:     "acquisition",
		WithContent: true,
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "Quarterly Report", results[0].Title)
	assert.Contains(t, results[0].Content, "acquisition strategy")

	// The offline archive and image are still readable from storage.
	got := results[0]
	archive, err := dst.readAsset(model.GetArchivePath(&got))
	require.NoError(t, err)
	assert.Equal(t, "WARC-OFFLINE-PAYLOAD", string(archive))
	thumb, err := dst.readAsset(model.GetThumbnailPath(&got))
	require.NoError(t, err)
	assert.Equal(t, "IMG-PAYLOAD", string(thumb))
}

// TestManifestValidationRejectsMalformedPackage checks structural guards.
func TestManifestValidationRejectsMalformedPackage(t *testing.T) {
	dir := t.TempDir()
	manifest := &Manifest{
		Format:        PackageFormat,
		Version:       PackageVersion,
		SnapshotID:    NewSnapshotID(),
		BookmarkCount: 1,
		Bookmarks: []ManifestItem{
			{SourceID: 1, URL: "", Title: "x"}, // empty URL
		},
	}
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestName), manifest))

	_, err := ReadManifest(filepath.Join(dir, ManifestName))
	require.Error(t, err)
}
