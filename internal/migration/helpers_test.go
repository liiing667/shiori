package migration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/database"
	"github.com/go-shiori/shiori/internal/model"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
)

// testEnv bundles a source-style database and an afero storage FS rooted in a
// temporary directory, mirroring how shiori wires dependencies at runtime.
type testEnv struct {
	t   *testing.T
	ctx context.Context
	db  model.DB
	fs  afero.Fs
	dir string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()

	root := t.TempDir()
	dbPath := filepath.Join(root, "shiori.db")
	db, err := database.OpenSQLiteDatabase(ctx, dbPath)
	require.NoError(t, err)
	require.NoError(t, db.Migrate(ctx))

	storageDir := filepath.Join(root, "storage")
	require.NoError(t, os.MkdirAll(storageDir, 0o744))
	fs := afero.NewBasePathFs(afero.NewOsFs(), storageDir)

	t.Cleanup(func() { _ = db.WriterDB().Close() })

	return &testEnv{t: t, ctx: ctx, db: db, fs: fs, dir: root}
}

// seedBookmark inserts a bookmark with metadata, content and tags.
func (e *testEnv) seedBookmark(b model.BookmarkDTO) model.BookmarkDTO {
	e.t.Helper()
	saved, err := e.db.SaveBookmarks(e.ctx, true, b)
	require.NoError(e.t, err)
	require.Len(e.t, saved, 1)
	return saved[0]
}

// writeAsset stores bytes at the given storage-relative path.
func (e *testEnv) writeAsset(rel string, data []byte) {
	e.t.Helper()
	require.NoError(e.t, afero.WriteFile(e.fs, rel, data, 0o644))
}

func (e *testEnv) readAsset(rel string) ([]byte, error) {
	return afero.ReadFile(e.fs, rel)
}

func (e *testEnv) assetExists(rel string) bool {
	ok, err := afero.Exists(e.fs, rel)
	require.NoError(e.t, err)
	return ok
}

// reopenDatabase closes and re-opens the environment's SQLite database to
// emulate a process restart, returning the fresh handle.
func reopenDatabase(e *testEnv) (model.DB, error) {
	if err := e.db.WriterDB().Close(); err != nil {
		return nil, err
	}
	db, err := database.OpenSQLiteDatabase(e.ctx, filepath.Join(e.dir, "shiori.db"))
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(e.ctx); err != nil {
		return nil, err
	}
	e.db = db
	return db, nil
}

func sampleBookmark(url, title string, tags ...string) model.BookmarkDTO {
	tagDTOs := make([]model.TagDTO, 0, len(tags))
	for _, name := range tags {
		tagDTOs = append(tagDTOs, model.TagDTO{Tag: model.Tag{Name: name}})
	}
	return model.BookmarkDTO{
		Bookmark: model.Bookmark{
			URL:        url,
			Title:      title,
			Excerpt:    "excerpt for " + title,
			Author:     "author-" + title,
			Content:    "readable body of " + title,
			HTML:       "<p>html of " + title + "</p>",
			HasContent: true,
		},
		Tags: tagDTOs,
	}
}

// trickyBookmark exercises the legacy export bugs: angle brackets in the
// title and quotes inside a tag name.
func trickyBookmark() model.BookmarkDTO {
	return model.BookmarkDTO{
		Bookmark: model.Bookmark{
			URL:        "https://example.com/tricky",
			Title:      "Title with <angle> brackets and <b>tags</b>",
			Excerpt:    "excerpt",
			Author:     "author",
			Content:    "body with < and > and \"quotes\"",
			HTML:       "<div>q=\"x\" &lt;ok&gt;</div>",
			HasContent: true,
		},
		Tags: []model.TagDTO{
			{Tag: model.Tag{Name: `tag with "quotes"`}},
			{Tag: model.Tag{Name: "normal"}},
		},
	}
}
