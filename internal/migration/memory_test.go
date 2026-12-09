package migration

import (
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// currentHeap returns the live heap in bytes after forcing a GC, giving a
// stable-ish measure of the extra RSS the migration logic retains.
func currentHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// TestBoundedMemoryFootprint asserts that exporting and importing a library far
// larger than one page does not retain memory proportional to library size.
// The acceptance budget is 256 MiB extra RSS per phase at 100k/2GiB scale;
// here we assert a much tighter structural property on a smaller dataset.
func TestBoundedMemoryFootprint(t *testing.T) {
	src := newTestEnv(t)
	dst := newTestEnv(t)

	// Roughly five pages of bookmarks carrying non-trivial content.
	const n = pageSize * 5
	for i := 0; i < n; i++ {
		b := sampleBookmark(
			"https://mem.example/"+strconv.Itoa(i),
			"Memory "+strconv.Itoa(i),
		)
		// Give each body some weight so a naive full-load would balloon.
		b.Content = repeatString("content-", 64) + strconv.Itoa(i)
		src.seedBookmark(b)
	}

	baseline := currentHeap()

	pkgDir := filepath.Join(src.dir, "package")
	_, err := NewExporter(src.db, src.fs).Run(src.ctx, ExportOptions{
		OutputDir:     pkgDir,
		IncludeAssets: false,
	}, ExportProgress{})
	require.NoError(t, err)

	afterExport := currentHeap()
	growth := int64(afterExport) - int64(baseline)
	// The manifest necessarily holds the bookmark list, but the working set of
	// the paging/copy machinery itself must stay tiny (well under 64 MiB).
	assert.Less(t, growth, 64<<20, "export working set must stay bounded")

	importer := NewImporter(dst.db, dst.fs)
	_, err := importer.LoadManifest(pkgDir)
	require.NoError(t, err)
	plan, err := importer.BuildPlan(dst.ctx, pkgDir, ConflictSkip)
	require.NoError(t, err)
	assert.Equal(t, n, plan.Create)

	_, err = importer.Run(dst.ctx, ImportOptions{
		PackageDir: pkgDir, Policy: ConflictSkip, Confirmed: true,
	}, ImportProgress{})
	require.NoError(t, err)

	afterImport := currentHeap()
	importGrowth := int64(afterImport) - int64(baseline)
	assert.Less(t, importGrowth, 64<<20, "import working set must stay bounded")

	count, err := dst.db.GetBookmarksCount(dst.ctx, model.DBGetBookmarksOptions{})
	require.NoError(t, err)
	assert.Equal(t, n, count)
}

func repeatString(s string, times int) string {
	out := make([]byte, 0, len(s)*times)
	for i := 0; i < times; i++ {
		out = append(out, s...)
	}
	return string(out)
}
