package migration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/spf13/afero"
)

// pageSize bounds how many bookmark rows are held in memory at once. With the
// content/HTML included this keeps the extra RSS well below the migration
// budget even for a 100k-bookmark library.
const pageSize = 200

// copyBufferSize is the streaming buffer used for asset copies (64 KiB).
const copyBufferSize = 64 * 1024

// ErrCancelled is returned when a migration stops because its context expired
// or was cancelled.
var ErrCancelled = errors.New("migration cancelled")

// ExportOptions controls a library export.
type ExportOptions struct {
	// OutputDir is the package directory that will be created.
	OutputDir string
	// IDs optionally restricts the snapshot to a chosen set of bookmarks.
	// An empty slice exports the whole library.
	IDs []int
	// IncludeAssets controls whether offline pages, thumbnails and ebooks
	// are copied into the package.
	IncludeAssets bool
}

// ExportProgress reports incremental progress to the caller. All callbacks are
// optional and must not block for long.
type ExportProgress struct {
	OnTotal     func(total int)
	OnBookmark  func(done, total int, item ManifestItem)
	OnAsset     func(kind string, sourceID int, size int64)
	OnCancelled func()
}

// Exporter produces a self-contained, snapshot-consistent migration package.
type Exporter struct {
	db        model.DB
	fs        afero.Fs
	buf       []byte
	outputDir string
}

// NewExporter builds an Exporter against the source database and its storage
// filesystem (the afero FS rooted at the shiori data directory).
func NewExporter(db model.DB, storageFS afero.Fs) *Exporter {
	return &Exporter{
		db:  db,
		fs:  storageFS,
		buf: make([]byte, copyBufferSize),
	}
}

// Run exports the selected bookmarks. It is safe to call again with the same
// OutputDir after an interruption: partial data is discarded and a fresh
// snapshot is taken, so manifest and content always belong to one version.
func (e *Exporter) Run(ctx context.Context, opts ExportOptions, progress ExportProgress) (*Manifest, error) {
	if opts.OutputDir == "" {
		return nil, errors.New("migration: output directory is required")
	}

	// A previous aborted run may leave a half-built directory and .tmp files.
	// Remove everything so the new package cannot mix two snapshots.
	if err := os.RemoveAll(opts.OutputDir); err != nil {
		return nil, fmt.Errorf("reset output directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(opts.OutputDir, AssetsDir), model.DataDirPerm); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	snapshotID := NewSnapshotID()
	createdAt := time.Now().UTC().Format(time.RFC3339)

	// Total count comes from the same filtered set that will be paged below.
	countOpts := model.DBGetBookmarksOptions{IDs: normalizeIDs(opts.IDs)}
	total, err := e.db.GetBookmarksCount(ctx, countOpts)
	if err != nil {
		return nil, fmt.Errorf("count bookmarks: %w", err)
	}
	if progress.OnTotal != nil {
		progress.OnTotal(total)
	}
	if total == 0 {
		return nil, errors.New("migration: no bookmarks match the selection")
	}

	header := Manifest{
		Format:        PackageFormat,
		Version:       PackageVersion,
		SnapshotID:    snapshotID,
		CreatedAt:     createdAt,
		GeneratedBy:   "shiori-cli",
		BookmarkCount: 0,
	}

	e.outputDir = opts.OutputDir

	// Stream entries to a scratch file instead of holding every bookmark (with
	// its content/HTML) in memory; this bounds export RSS independently of the
	// library size.
	streamPath := filepath.Join(opts.OutputDir, ManifestName+".stream")
	writer, err := newStreamManifestWriter(streamPath, header)
	if err != nil {
		return nil, fmt.Errorf("open manifest stream: %w", err)
	}
	defer os.Remove(streamPath)

	// Page through the snapshot with keyset pagination (id > lastID), ordered
	// by the primary key. A monotonic id gives a stable, gap-free walk even
	// while the source library keeps being edited: rows deleted mid-run simply
	// vanish, and newly inserted rows always land above the current high-water
	// mark so they can neither sneak in nor displace an already-read row.
	lastID := 0
	exported := 0
	for {
		if err := ctx.Err(); err != nil {
			e.reportCancelled(progress)
			return nil, ErrCancelled
		}

		chunkMax := 0
		page, err := e.readPage(ctx, opts.IDs, lastID, &chunkMax)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			// Selection mode can return an empty page while ids remain because
			// they were deleted; the chunk watermark still has to advance.
			if opts.IDs != nil && chunkMax > lastID {
				lastID = chunkMax
				continue
			}
			break
		}

		for i := range page {
			if err := ctx.Err(); err != nil {
				e.reportCancelled(progress)
				return nil, ErrCancelled
			}

			book := page[i]
			item := ManifestItem{
				SourceID:   book.ID,
				URL:        book.URL,
				Title:      book.Title,
				Excerpt:    book.Excerpt,
				Author:     book.Author,
				Public:     book.Public,
				CreatedAt:  book.CreatedAt,
				ModifiedAt: book.ModifiedAt,
				HasContent: book.HasContent,
				Content:    book.Content,
				HTML:       book.HTML,
				Tags:       tagNames(book.Tags),
				Assets:     []ManifestAsset{},
			}

			if opts.IncludeAssets {
				assets, err := e.exportAssets(ctx, book, progress)
				if err != nil {
					return nil, fmt.Errorf("export assets for bookmark %d: %w", book.ID, err)
				}
				item.Assets = assets
			}

			if err := writer.WriteItem(item); err != nil {
				writer.Close()
				return nil, fmt.Errorf("write manifest entry: %w", err)
			}
			exported++
			lastID = book.ID

			if progress.OnBookmark != nil {
				progress.OnBookmark(exported, total, item)
			}
		}

		// Advance the watermark. For an explicit selection the chunk high-water
		// mark is authoritative (it survives deleted rows); for a full-library
		// keyset walk the last returned row is the watermark.
		if opts.IDs != nil {
			lastID = chunkMax
		}

		// A short final page means the scan is complete.
		if chunkMax == 0 || (opts.IDs == nil && len(page) < pageSize) {
			break
		}
	}

	// A concurrent edit may have removed rows after the initial count. The
	// manifest itself is authoritative; guard against an empty snapshot.
	if writer.Count() == 0 {
		writer.Close()
		os.RemoveAll(opts.OutputDir)
		return nil, errors.New("migration: no bookmarks remain in the snapshot")
	}

	// The manifest is the last thing written. Its presence is the commit
	// marker: without it, an interrupted package is treated as incomplete.
	if err := writer.Finalize(filepath.Join(opts.OutputDir, ManifestName)); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	// Read the committed manifest back so the returned object matches what is
	// on disk. This also gives end-to-end confidence that the streamed document
	// parses and validates correctly.
	committed, err := ReadManifest(filepath.Join(opts.OutputDir, ManifestName))
	if err != nil {
		return nil, fmt.Errorf("verify written manifest: %w", err)
	}
	return committed, nil
}

// readPage fetches one stable page of bookmarks (full content + tags) whose
// ids are strictly greater than lastID. When an explicit id selection exists,
// the selection is sorted and walked in fixed-size chunks, so memory stays
// bounded regardless of library size.
func (e *Exporter) readPage(ctx context.Context, ids []int, lastID int, chunkMax *int) ([]model.BookmarkDTO, error) {
	if len(ids) > 0 {
		chunk := nextIDChunk(ids, lastID, pageSize)
		if len(chunk) == 0 {
			return nil, nil
		}
		*chunkMax = chunk[len(chunk)-1]
		page, err := e.db.GetBookmarks(ctx, model.DBGetBookmarksOptions{
			IDs:         chunk,
			WithContent: true,
			OrderMethod: model.DefaultOrder,
		})
		if err != nil {
			return nil, fmt.Errorf("fetch bookmark page: %w", err)
		}
		// Rows may have been deleted between selection and read; the caller
		// tolerates missing ids and simply advances its high-water mark.
		sortBookmarksByID(page)
		return page, nil
	}

	*chunkMax = 0
	page, err := e.db.GetBookmarks(ctx, model.DBGetBookmarksOptions{
		AfterID:     lastID,
		WithContent: true,
		OrderMethod: model.DefaultOrder,
		Limit:       pageSize,
	})
	if err != nil {
		return nil, fmt.Errorf("fetch bookmark page: %w", err)
	}
	return page, nil
}

// exportAssets copies every existing asset for a bookmark and returns its
// verified descriptors. Missing assets are skipped, not treated as errors.
func (e *Exporter) exportAssets(ctx context.Context, book model.BookmarkDTO, progress ExportProgress) ([]ManifestAsset, error) {
	if err := ctx.Err(); err != nil {
		return nil, ErrCancelled
	}

	kinds := []struct {
		kind string
		path string
	}{
		{AssetKindThumbnail, model.GetThumbnailPath(&book)},
		{AssetKindArchive, model.GetArchivePath(&book)},
		{AssetKindEbook, model.GetEbookPath(&book)},
	}

	assets := make([]ManifestAsset, 0, len(kinds))
	for _, k := range kinds {
		if err := ctx.Err(); err != nil {
			return nil, ErrCancelled
		}

		exists, err := afero.Exists(e.fs, k.path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", k.path, err)
		}
		if !exists {
			continue
		}

		dst := filepath.Join(e.outputDir, AssetRelPath(book.ID, k.kind))
		size, err := copyAferoToOS(ctx, e.fs, k.path, dst, e.buf)
		if err != nil {
			return nil, fmt.Errorf("copy %s: %w", k.kind, err)
		}

		sum, _, err := HashFile(dst)
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", k.kind, err)
		}

		assets = append(assets, ManifestAsset{
			Kind:   k.kind,
			Path:   AssetRelPath(book.ID, k.kind),
			Size:   size,
			SHA256: sum,
		})
		if progress.OnAsset != nil {
			progress.OnAsset(k.kind, book.ID, size)
		}
	}
	return assets, nil
}

func (e *Exporter) reportCancelled(progress ExportProgress) {
	if progress.OnCancelled != nil {
		progress.OnCancelled()
	}
}

func tagNames(tags []model.TagDTO) []string {
	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		names = append(names, tag.Name)
	}
	return names
}

func normalizeIDs(ids []int) []int {
	if len(ids) == 0 {
		return nil
	}
	// Deduplicate and sort so keyset chunking can walk the selection in order.
	seen := make(map[int]struct{}, len(ids))
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

// nextIDChunk returns up to limit sorted ids strictly greater than lastID from
// the already-sorted selection.
func nextIDChunk(sortedIDs []int, lastID, limit int) []int {
	idx := sort.SearchInts(sortedIDs, lastID+1)
	if idx >= len(sortedIDs) {
		return nil
	}
	end := idx + limit
	if end > len(sortedIDs) {
		end = len(sortedIDs)
	}
	return sortedIDs[idx:end]
}

// sortBookmarksByID orders a page by primary key in place.
func sortBookmarksByID(bookmarks []model.BookmarkDTO) {
	sort.Slice(bookmarks, func(i, j int) bool {
		return bookmarks[i].ID < bookmarks[j].ID
	})
}
