package migration

import (
	"path/filepath"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestImportRequiresConfirmation guarantees no target write happens before the
// create/merge/conflict plan is confirmed.
func TestImportRequiresConfirmation(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	pkgDir := exportPackage(t, src, false)

	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: false,
	}, ImportProgress{})
	require.Error(t, err)

	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, count, "nothing must be written before confirmation")
}

// TestImportIdempotentResume simulates an interruption after some items were
// committed, then resumes. No bookmark may be created twice.
func TestImportIdempotentResume(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	for i := 0; i < 6; i++ {
		src.seedBookmark(sampleBookmark(
			"https://site.example/"+string(rune('a'+i)),
			"Title "+string(rune('a'+i)),
		))
	}
	pkgDir := exportPackage(t, src, false)
	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)

	// First run: cancel after the third item by cancelling the context mid-way.
	ctx, cancel := contextWithCancelAfter(dst.ctx, 3)
	started := 0
	_, err = importer.Run(ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{
		OnItemStart: func(ManifestItem) {
			started++
			if started >= 3 {
				cancel()
			}
		},
	})
	require.ErrorIs(t, err, ErrCancelled)

	midCount, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, midCount)

	// Resume with a fresh context. Already-done items must be skipped, not
	// re-created.
	state, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state.Finished)

	finalCount, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 6, finalCount, "resume completes the remaining items without duplicates")

	// A third full run must be a no-op: every item is already terminal.
	state2, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)
	assert.True(t, state2.Finished)
	countAfterRerun, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, 6, countAfterRerun)
}

// TestResumeDoesNotOverwriteConfirmedTargetChange edits a bookmark after it
// was imported, then resumes; the new target edit must survive.
func TestResumeDoesNotOverwriteConfirmedTargetChange(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	book := src.seedBookmark(sampleBookmark("https://a.example/", "Original"))
	pkgDir := exportPackage(t, src, false)

	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	// The user edits the imported bookmark in the target library.
	imported, exists, err := dst.db.GetBookmark(dst.ctx, 0, book.URL)
	require.NoError(t, err)
	require.True(t, exists)
	imported.Title = "User edited title"
	require.NoError(t, dst.db.SaveBookmark(dst.ctx, imported.Bookmark))

	// Re-running the import must not touch the already-confirmed item.
	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	again, exists, err := dst.db.GetBookmark(dst.ctx, imported.ID, "")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "User edited title", again.Title)
}

// TestCheckpointRejectsForeignSnapshot ensures a checkpoint cannot resume a
// different package version.
func TestCheckpointRejectsForeignSnapshot(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)
	src.seedBookmark(sampleBookmark("https://a.example/", "A"))
	pkgDir := exportPackage(t, src, false)

	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)
	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	// Tamper the checkpoint snapshot id to simulate a foreign package.
	statePath := filepath.Join(pkgDir, StateName)
	state, err := readStateForTest(statePath)
	require.NoError(t, err)
	state.SnapshotID = "snap-tampered"
	require.NoError(t, writeStateForTest(statePath, state))

	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.Error(t, err)
}
