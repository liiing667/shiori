package migration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStreamManifestRoundTrip ensures the streaming writer produces a manifest
// that ReadManifest accepts, with every item preserved exactly once and
// special characters (angle brackets, quotes) intact.
func TestStreamManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "manifest.stream")
	final := filepath.Join(dir, ManifestName)

	header := Manifest{
		Format:      PackageFormat,
		Version:     PackageVersion,
		SnapshotID:  NewSnapshotID(),
		CreatedAt:   "2026-01-01T00:00:00Z",
		GeneratedBy: "test",
	}
	writer, err := newStreamManifestWriter(tmp, header)
	require.NoError(t, err)

	items := []ManifestItem{
		{
			SourceID: 1,
			URL:      "https://a.example/",
			Title:    "Title with <angle> brackets",
			Tags:     []string{`tag with "quotes"`, "plain"},
			Content:  "body <html> & stuff",
			Assets:   []ManifestAsset{},
		},
		{
			SourceID: 2,
			URL:      "https://b.example/",
			Title:    "Second",
			Tags:     []string{"x"},
			Assets:   []ManifestAsset{},
		},
	}
	for _, it := range items {
		require.NoError(t, writer.WriteItem(it))
	}
	require.Equal(t, 2, writer.Count())
	require.NoError(t, writer.Finalize(final))

	loaded, err := ReadManifest(final)
	require.NoError(t, err)
	assert.Equal(t, 2, loaded.BookmarkCount)
	require.Len(t, loaded.Bookmarks, 2)
	assert.Equal(t, "Title with <angle> brackets", loaded.Bookmarks[0].Title)
	assert.Equal(t, `tag with "quotes"`, loaded.Bookmarks[0].Tags[0])
	assert.Equal(t, "body <html> & stuff", loaded.Bookmarks[0].Content)
	assert.Equal(t, 2, loaded.Bookmarks[1].SourceID)
	assert.Equal(t, header.SnapshotID, loaded.SnapshotID)

	// The scratch stream file must be removed after finalization.
	assert.False(t, fileExistsForTest(tmp))
}

// TestStreamManifestEmptyGuards ensures finalizing without items still yields a
// valid, empty bookmark array and a correct zero count.
func TestStreamManifestEmptyGuards(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "manifest.stream")
	final := filepath.Join(dir, ManifestName)

	writer, err := newStreamManifestWriter(tmp, Manifest{
		Format: PackageFormat, Version: PackageVersion, SnapshotID: NewSnapshotID(),
	})
	require.NoError(t, err)
	require.NoError(t, writer.Finalize(final))

	loaded, err := ReadManifest(final)
	require.NoError(t, err)
	assert.Equal(t, 0, loaded.BookmarkCount)
	assert.Empty(t, loaded.Bookmarks)
}

func fileExistsForTest(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
