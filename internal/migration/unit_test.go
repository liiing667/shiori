package migration

import (
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNextIDChunk(t *testing.T) {
	ids := []int{2, 5, 9, 12, 30}
	assert.Equal(t, []int{2, 5}, nextIDChunk(ids, 0, 2))
	assert.Equal(t, []int{9, 12}, nextIDChunk(ids, 5, 2))
	assert.Equal(t, []int{30}, nextIDChunk(ids, 12, 10))
	assert.Nil(t, nextIDChunk(ids, 30, 10))
	assert.Nil(t, nextIDChunk(ids, 100, 10))
}

func TestNormalizeIDsDedupesAndSorts(t *testing.T) {
	got := normalizeIDs([]int{7, 3, 7, 1, 3})
	assert.Equal(t, []int{1, 3, 7}, got)
	assert.Nil(t, normalizeIDs(nil))
}

func TestMergeBookmarkUnionsTagsAndFillsBlanks(t *testing.T) {
	existing := model.BookmarkDTO{
		Bookmark: model.Bookmark{ID: 1, Title: "Keep", Excerpt: "", Public: 0},
		Tags:     []model.TagDTO{{Tag: model.Tag{ID: 9, Name: "old"}}},
	}
	incoming := model.BookmarkDTO{
		Bookmark: model.Bookmark{
			Title: "Incoming", Excerpt: "filled", Public: 1,
			Content: "body", HTML: "html", HasContent: true,
		},
		Tags: []model.TagDTO{
			{Tag: model.Tag{ID: 9, Name: "old"}},
			{Tag: model.Tag{Name: "new"}},
		},
	}

	merged := mergeBookmark(existing, incoming)
	assert.Equal(t, "Keep", merged.Title)
	assert.Equal(t, "filled", merged.Excerpt)
	assert.Equal(t, 1, merged.Public)
	assert.True(t, merged.HasContent)
	assert.Equal(t, "body", merged.Content)

	names := map[string]bool{}
	for _, tag := range merged.Tags {
		names[tag.Name] = true
	}
	assert.True(t, names["old"])
	assert.True(t, names["new"])
	assert.Len(t, merged.Tags, 2)
}

func TestRenamedURLIsDistinctAndParsable(t *testing.T) {
	raw := "https://example.com/path?a=1"
	renamed := renamedURL(raw, "snap-1234567890abcdef", 42)
	assert.NotEqual(t, raw, renamed)
	assert.Contains(t, renamed, "shiori_migrated=")
	assert.Contains(t, renamed, "example.com")
}

func TestRenamedTitleMarksSource(t *testing.T) {
	got := renamedTitle("My Title", "snap-abcdef123456")
	assert.Contains(t, got, "My Title")
	assert.Contains(t, got, "migrated")
}

func TestValidPolicy(t *testing.T) {
	for _, p := range []string{ConflictSkip, ConflictOverwrite, ConflictRename, ConflictMerge} {
		assert.True(t, validPolicy(p))
	}
	assert.False(t, validPolicy("nonsense"))
}

func TestItemKeyStable(t *testing.T) {
	item := ManifestItem{SourceID: 123}
	assert.Equal(t, "123", ItemKey(item))
}

func TestAssetRelAndStoragePaths(t *testing.T) {
	assert.Equal(t, "assets/archive/7", AssetRelPath(7, AssetKindArchive))
	assert.Equal(t, "assets/thumb/7", AssetRelPath(7, AssetKindThumbnail))
	assert.Equal(t, "assets/ebook/7.epub", AssetRelPath(7, AssetKindEbook))

	b := &model.BookmarkDTO{Bookmark: model.Bookmark{ID: 7}}
	assert.Equal(t, model.GetArchivePath(b), StorageRelPath(7, AssetKindArchive))
	assert.Equal(t, model.GetThumbnailPath(b), StorageRelPath(7, AssetKindThumbnail))
	assert.Equal(t, model.GetEbookPath(b), StorageRelPath(7, AssetKindEbook))
}

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	manifest := &Manifest{
		Format:     PackageFormat,
		Version:    PackageVersion,
		SnapshotID: NewSnapshotID(),
		Bookmarks: []ManifestItem{
			{SourceID: 2, URL: "https://b.example/", Title: "B"},
			{SourceID: 1, URL: "https://a.example/", Title: "A", Tags: []string{`q"t`}},
		},
	}
	path := dir + "/" + ManifestName
	require.NoError(t, WriteManifest(path, manifest))

	loaded, err := ReadManifest(path)
	require.NoError(t, err)
	// WriteManifest sorts by source id.
	assert.Equal(t, 1, loaded.Bookmarks[0].SourceID)
	assert.Equal(t, 2, loaded.Bookmarks[1].SourceID)
	assert.Equal(t, 2, loaded.BookmarkCount)
	assert.Equal(t, `q"t`, loaded.Bookmarks[0].Tags[0])
}
