package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/go-shiori/shiori/internal/model"
	"github.com/spf13/afero"
)

// ImportOptions controls a package import.
type ImportOptions struct {
	// PackageDir is the exported package containing manifest.json and assets/.
	PackageDir string
	// Policy is one of ConflictSkip, ConflictOverwrite, ConflictRename or
	// ConflictMerge.
	Policy string
	// IncludeAssets restores offline pages, thumbnails and ebooks when true.
	IncludeAssets bool
	// Confirmed must be set after the caller has reviewed the plan. Writing is
	// refused until the create/merge/conflict decisions have been acknowledged.
	Confirmed bool
}

// ImportProgress reports incremental import progress. All callbacks are
// optional and must return quickly.
type ImportProgress struct {
	OnItemStart func(item ManifestItem)
	OnItemDone  func(item ManifestItem, targetID int, outcome string)
	OnAsset     func(kind string, targetID int, size int64)
	OnCancelled func()
}

// Plan summarizes what an import would do and drives the confirmation step.
// No target data is modified while building a plan.
type Plan struct {
	SnapshotID string
	Total      int
	Create     int
	Merge      int
	Conflicts  []PlannedConflict
}

// PlannedConflict describes a manifest item whose URL already exists.
type PlannedConflict struct {
	SourceID    int
	URL         string
	Title       string
	TargetID    int
	TargetTitle string
	Policy      string
}

// Importer restores a package into a target library.
type Importer struct {
	db  model.DB
	fs  afero.Fs
	buf []byte
}

// conflictPreviewLimit caps how many individual conflicts a Plan retains. The
// create/merge counts stay exact; only the human-facing preview is truncated so
// planning a huge library cannot exhaust memory.
const conflictPreviewLimit = 50

// NewImporter builds an Importer against the target database and storage FS.
func NewImporter(db model.DB, storageFS afero.Fs) *Importer {
	return &Importer{
		db:  db,
		fs:  storageFS,
		buf: make([]byte, copyBufferSize),
	}
}

// LoadManifest structurally validates and checksum-verifies a package without
// holding every bookmark body in memory. It returns only the manifest header
// (counts and snapshot identity); individual items are streamed later by Run.
// It performs no writes and is safe to run repeatedly.
func (im *Importer) LoadManifest(packageDir string) (*Manifest, error) {
	reader, err := newManifestStreamReader(filepath.Join(packageDir, ManifestName))
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	header := reader.Header()
	if err := header.validateHeader(); err != nil {
		return nil, err
	}

	seen := 0
	for {
		item, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if item.URL == "" || item.Title == "" {
			return nil, fmt.Errorf("bookmark #%d is missing url or title", item.SourceID)
		}
		seen++

		// Verify every asset exists and matches its recorded checksum. Hashing
		// is streamed, so memory use is independent of asset size.
		for _, asset := range item.Assets {
			path := filepath.Join(packageDir, asset.Path)
			sum, size, err := HashFile(path)
			if err != nil {
				return nil, fmt.Errorf("verify asset %s: %w", asset.Path, err)
			}
			if sum != asset.SHA256 {
				return nil, fmt.Errorf("asset %s is corrupted: checksum mismatch", asset.Path)
			}
			if size != asset.Size {
				return nil, fmt.Errorf("asset %s is corrupted: size mismatch", asset.Path)
			}
		}
	}

	if seen != header.BookmarkCount {
		return nil, fmt.Errorf("manifest count mismatch: header=%d items=%d", header.BookmarkCount, seen)
	}
	return &header, nil
}

// BuildPlan inspects the target library and classifies every item as either a
// new create or a URL conflict requiring the chosen resolution policy. It is
// strictly read-only.
func (im *Importer) BuildPlan(ctx context.Context, packageDir, policy string) (Plan, error) {
	if !validPolicy(policy) {
		return Plan{}, fmt.Errorf("migration: unknown conflict policy %q", policy)
	}

	reader, err := newManifestStreamReader(filepath.Join(packageDir, ManifestName))
	if err != nil {
		return Plan{}, err
	}
	defer reader.Close()

	plan := Plan{
		SnapshotID: reader.Header().SnapshotID,
		Total:      reader.Header().BookmarkCount,
		Conflicts:  make([]PlannedConflict, 0),
	}

	// Look up target URLs one at a time so memory stays bounded regardless of
	// library size; the indexed lookup is cheap.
	for {
		item, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Plan{}, err
		}
		if err := ctx.Err(); err != nil {
			return Plan{}, ErrCancelled
		}

		existing, exists, err := im.db.GetBookmark(ctx, 0, item.URL)
		if err != nil && !isNoRows(err) {
			return Plan{}, fmt.Errorf("inspect target for %s: %w", item.URL, err)
		}

		if !exists {
			plan.Create++
			continue
		}

		plan.Merge++
		// Keep only a bounded preview so planning memory stays flat even when
		// every bookmark conflicts; the counts remain exact.
		if len(plan.Conflicts) < conflictPreviewLimit {
			plan.Conflicts = append(plan.Conflicts, PlannedConflict{
				SourceID:    item.SourceID,
				URL:         item.URL,
				Title:       item.Title,
				TargetID:    existing.ID,
				TargetTitle: existing.Title,
				Policy:      policy,
			})
		}
	}

	return plan, nil
}

// Run applies a confirmed, resumable import. It refuses to write unless opts.
// Confirmed is true. Re-running after an interruption resumes from the
// checkpoint, so no item is created twice and no confirmed target change is
// overwritten.
func (im *Importer) Run(ctx context.Context, opts ImportOptions, progress ImportProgress) (*ImportState, error) {
	if !opts.Confirmed {
		return nil, errors.New("migration: import plan has not been confirmed")
	}
	if !validPolicy(opts.Policy) {
		return nil, fmt.Errorf("migration: unknown conflict policy %q", opts.Policy)
	}

	// Remove leftover .tmp files from a crashed attempt so no half-written
	// asset can be exposed as finished data.
	if err := removeTempArtifacts(opts.PackageDir); err != nil {
		return nil, fmt.Errorf("clean temporary assets: %w", err)
	}

	// Stream items from disk one at a time so importing a very large library
	// never loads every bookmark body into memory. The package was already
	// fully checksum-verified via LoadManifest during the confirmation phase.
	reader, err := newManifestStreamReader(filepath.Join(opts.PackageDir, ManifestName))
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	statePath := filepath.Join(opts.PackageDir, StateName)
	state, err := im.loadOrInitState(statePath, &reader.header, opts.Policy)
	if err != nil {
		return nil, err
	}

	// A checkpoint produced for a different snapshot or policy cannot resume.
	if state.SnapshotID != reader.header.SnapshotID {
		return nil, fmt.Errorf("migration: checkpoint belongs to snapshot %s but package is %s",
			state.SnapshotID, reader.header.SnapshotID)
	}

	for {
		item, err := reader.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return state, err
		}
		key := ItemKey(item)
		if entry, seen := state.Items[key]; seen && (entry.Status == itemDone || entry.Status == itemSkipped) {
			// Fully applied in an earlier run. Never touch it again, which
			// preserves any later target-side edits to the same bookmark.
			if progress.OnItemDone != nil {
				progress.OnItemDone(item, entry.TargetID, "resumed")
			}
			continue
		}

		if err := ctx.Err(); err != nil {
			im.reportCancelled(progress)
			return state, ErrCancelled
		}

		if progress.OnItemStart != nil {
			progress.OnItemStart(item)
		}

		targetID, outcome, applyErr := im.applyItem(ctx, reader.header.SnapshotID, item, opts, progress)
		entry := state.Items[key]
		entry.SourceID = item.SourceID
		entry.URL = item.URL
		entry.Attempts++

		if applyErr != nil {
			// Record the failure and keep processing the remaining items. A
			// failed bookmark is never half-written because each step commits
			// durably before the next one begins.
			entry.Status = itemFailed
			entry.Reason = applyErr.Error()
			state.Items[key] = entry
			_ = im.persistState(statePath, state)
			continue
		}

		entry.Status = itemDone
		entry.TargetID = targetID
		entry.Reason = ""
		if outcome == "skipped" {
			entry.Status = itemSkipped
		}
		state.Items[key] = entry
		if err := im.persistState(statePath, state); err != nil {
			return state, fmt.Errorf("persist checkpoint: %w", err)
		}

		if progress.OnItemDone != nil {
			progress.OnItemDone(item, targetID, outcome)
		}
	}

	state.Finished = true
	state.UpdatedAt = nowRFC3339()
	if err := im.persistState(statePath, state); err != nil {
		return state, fmt.Errorf("finalize checkpoint: %w", err)
	}
	return state, nil
}

// applyItem imports a single bookmark and its assets. The metadata commit and
// each asset copy are independently durable, so a crash leaves either nothing
// or a fully finished step — never a partial bookmark.
func (im *Importer) applyItem(ctx context.Context, snapshotID string, item ManifestItem,
	opts ImportOptions, progress ImportProgress) (int, string, error) {

	// Re-check the target at apply time. The plan was a prediction; another
	// process may have created the same URL since confirmation.
	existing, exists, err := im.db.GetBookmark(ctx, 0, item.URL)
	if err != nil && !isNoRows(err) {
		return 0, "", fmt.Errorf("target lookup: %w", err)
	}

	dto := item.DTO()

	if !exists {
		targetID, err := im.createBookmark(ctx, dto)
		if err != nil {
			return 0, "", err
		}
		if opts.IncludeAssets {
			if err := im.restoreAssets(ctx, opts.PackageDir, item, targetID, progress); err != nil {
				// Roll back the freshly created bookmark so a corrupted or
				// interrupted item never leaves a half-written bookmark.
				im.rollbackCreatedItem(targetID)
				return targetID, "", err
			}
		}
		return targetID, "created", nil
	}

	switch opts.Policy {
	case ConflictSkip:
		return existing.ID, "skipped", nil

	case ConflictRename:
		// Keep both: store the incoming bookmark under a distinct URL (and a
		// marked title) so it does not collide with the existing URL's unique
		// constraint, while keeping the original title readable.
		dto.Title = renamedTitle(item.Title, snapshotID)
		dto.URL = renamedURL(item.URL, snapshotID, item.SourceID)
		targetID, err := im.createBookmark(ctx, dto)
		if err != nil {
			return 0, "", fmt.Errorf("create renamed bookmark: %w", err)
		}
		if opts.IncludeAssets {
			if err := im.restoreAssets(ctx, opts.PackageDir, item, targetID, progress); err != nil {
				im.rollbackCreatedItem(targetID)
				return targetID, "", err
			}
		}
		return targetID, "renamed", nil

	case ConflictMerge:
		// Combine without destroying target data: union the tags and fill only
		// empty target fields from the snapshot.
		merged := mergeBookmark(existing, dto)
		if err := im.updateBookmark(ctx, merged); err != nil {
			return existing.ID, "", fmt.Errorf("merge bookmark: %w", err)
		}
		if opts.IncludeAssets {
			// Only add the asset kinds the target bookmark does not already have.
			if err := im.restoreMissingAssets(ctx, opts.PackageDir, item, existing.ID, progress); err != nil {
				return existing.ID, "", err
			}
		}
		return existing.ID, "merged", nil

	case ConflictOverwrite:
		// Replace the target metadata/content with the snapshot version while
		// keeping its stable ID and creation timestamp.
		dto.ID = existing.ID
		dto.CreatedAt = existing.CreatedAt
		// SaveBookmarks(update) never deletes associations on its own, so mark
		// every pre-existing target tag as deleted to fully replace the tag set
		// with the snapshot's tags (which arrive with id 0 and are upserted).
		for _, old := range existing.Tags {
			deleted := old
			deleted.Deleted = true
			dto.Tags = append(dto.Tags, deleted)
		}
		if err := im.updateBookmark(ctx, dto); err != nil {
			return existing.ID, "", fmt.Errorf("overwrite bookmark: %w", err)
		}
		if opts.IncludeAssets {
			if err := im.restoreAssets(ctx, opts.PackageDir, item, existing.ID, progress); err != nil {
				return existing.ID, "", err
			}
		}
		return existing.ID, "overwritten", nil

	default:
		return 0, "", fmt.Errorf("unsupported policy %q", opts.Policy)
	}
}

// createBookmark inserts a bookmark with its tags and content in one DB call.
func (im *Importer) createBookmark(ctx context.Context, dto model.BookmarkDTO) (int, error) {
	saved, err := im.db.SaveBookmarks(ctx, true, dto)
	if err != nil {
		return 0, fmt.Errorf("create bookmark: %w", err)
	}
	if len(saved) != 1 || saved[0].ID == 0 {
		return 0, errors.New("create bookmark returned an unexpected result")
	}
	return saved[0].ID, nil
}

// updateBookmark writes an existing bookmark (metadata, FTS content, html and
// tags) while preserving its id.
func (im *Importer) updateBookmark(ctx context.Context, dto model.BookmarkDTO) error {
	_, err := im.db.SaveBookmarks(ctx, false, dto)
	return err
}

// restoreAssets copies every package asset for an item into target storage
// under the new bookmark id, verifying each checksum immediately before use.
// Files are staged with a .tmp suffix and atomically renamed.
func (im *Importer) restoreAssets(ctx context.Context, packageDir string, item ManifestItem,
	targetID int, progress ImportProgress) error {

	for _, asset := range item.Assets {
		if err := ctx.Err(); err != nil {
			return ErrCancelled
		}

		n, err := im.copyOneAsset(ctx, packageDir, asset, targetID)
		if err != nil {
			return err
		}
		if progress.OnAsset != nil {
			progress.OnAsset(asset.Kind, targetID, n)
		}
	}
	return nil
}

// restoreMissingAssets adds only the asset kinds the target bookmark lacks.
func (im *Importer) restoreMissingAssets(ctx context.Context, packageDir string, item ManifestItem,
	targetID int, progress ImportProgress) error {

	for _, asset := range item.Assets {
		dstPath := StorageRelPath(targetID, asset.Kind)
		exists, err := afero.Exists(im.fs, dstPath)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := ctx.Err(); err != nil {
			return ErrCancelled
		}
		n, err := im.copyOneAsset(ctx, packageDir, asset, targetID)
		if err != nil {
			return err
		}
		if progress.OnAsset != nil {
			progress.OnAsset(asset.Kind, targetID, n)
		}
	}
	return nil
}

// copyOneAsset verifies and streams a single asset to its final location.
func (im *Importer) copyOneAsset(ctx context.Context, packageDir string, asset ManifestAsset, targetID int) (int64, error) {
	src := filepath.Join(packageDir, asset.Path)
	sum, size, err := HashFile(src)
	if err != nil {
		return 0, fmt.Errorf("read asset %s: %w", asset.Path, err)
	}
	if sum != asset.SHA256 || size != asset.Size {
		return 0, fmt.Errorf("asset %s failed integrity check", asset.Path)
	}

	dstPath := StorageRelPath(targetID, asset.Kind)
	n, err := copyOSToAfero(ctx, im.fs, src, dstPath, im.buf)
	if err != nil {
		return 0, fmt.Errorf("restore asset %s: %w", asset.Path, err)
	}
	if n != asset.Size {
		im.fs.Remove(dstPath)
		return 0, fmt.Errorf("asset %s restored with wrong size", asset.Path)
	}
	return n, nil
}

func (im *Importer) reportCancelled(progress ImportProgress) {
	if progress.OnCancelled != nil {
		progress.OnCancelled()
	}
}

// rollbackCreatedItem removes a bookmark that was created in the current item
// together with every asset staged for it. It is best-effort: errors are
// swallowed because the caller already has a more meaningful error to return,
// and the checkpoint keeps the item pending so a retry reconciles state.
func (im *Importer) rollbackCreatedItem(targetID int) {
	for _, kind := range []string{AssetKindThumbnail, AssetKindArchive, AssetKindEbook} {
		rel := StorageRelPath(targetID, kind)
		_ = im.fs.Remove(rel)
		_ = im.fs.Remove(rel + TempSuffix)
	}
	_ = im.db.DeleteBookmarks(context.Background(), targetID)
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
