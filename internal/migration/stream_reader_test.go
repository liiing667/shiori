package migration

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStreamReaderYieldsAllItems writes a manifest with the streaming
// writer then reads it back item by item, asserting exact-once delivery and
// preserved special characters without loading the whole document.
func TestManifestStreamReaderYieldsAllItems(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "manifest.stream")
	final := filepath.Join(dir, ManifestName)

	header := Manifest{
		Format: PackageFormat, Version: PackageVersion,
		SnapshotID: NewSnapshotID(), CreatedAt: "2026-01-01T00:00:00Z",
	}
	writer, err := newStreamManifestWriter(tmp, header)
	require.NoError(t, err)

	const n = 5
	wantIDs := make([]int, 0, n)
	for i := 1; i <= n; i++ {
		item := ManifestItem{
			SourceID: i,
			URL:      "https://e.example/" + string(rune('a'+i)),
			Title:    "Title <" + string(rune('a'+i)) + ">",
			Tags:     []string{`q"t`},
			Content:  "body",
			Assets:   []ManifestAsset{},
		}
		require.NoError(t, writer.WriteItem(item))
		wantIDs = append(wantIDs, i)
	}
	require.NoError(t, writer.Finalize(final))

	reader, err := newManifestStreamReader(final)
	require.NoError(t, err)
	defer reader.Close()

	assert.Equal(t, header.SnapshotID, reader.Header().SnapshotID)
	assert.Equal(t, n, reader.Header().BookmarkCount)

	gotIDs := make([]int, 0, n)
	firstTitle := ""
	for {
		item, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		gotIDs = append(gotIDs, item.SourceID)
		if firstTitle == "" {
			firstTitle = item.Title
		}
		assert.Contains(t, item.Tags, `q"t`)
	}
	assert.Equal(t, wantIDs, gotIDs)
	assert.Contains(t, firstTitle, "<")
	assert.Contains(t, firstTitle, ">")
}

// TestManifestStreamReaderRejectsNonObject ensures malformed input fails loudly
// rather than silently producing zero items.
func TestManifestStreamReaderRejectsNonObject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestName)
	require.NoError(t, os.WriteFile(path, []byte(`[1,2,3]`), 0o644))

	_, err := newManifestStreamReader(path)
	require.Error(t, err)
}

// TestManifestStreamReaderHandlesCanonicalManifest ensures the reader also
// consumes manifests produced by the non-streaming WriteManifest path.
func TestManifestStreamReaderHandlesCanonicalManifest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestName)
	manifest := &Manifest{
		Format:     PackageFormat,
		Version:    PackageVersion,
		SnapshotID: NewSnapshotID(),
		Bookmarks: []ManifestItem{
			{SourceID: 1, URL: "https://one.example/", Title: "One", Assets: []ManifestAsset{}},
			{SourceID: 2, URL: "https://two.example/", Title: "Two", Assets: []ManifestAsset{}},
		},
	}
	require.NoError(t, WriteManifest(path, manifest))

	reader, err := newManifestStreamReader(path)
	require.NoError(t, err)
	defer reader.Close()

	ids := []int{}
	for {
		item, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		ids = append(ids, item.SourceID)
	}
	assert.Equal(t, []int{1, 2}, ids)
}
