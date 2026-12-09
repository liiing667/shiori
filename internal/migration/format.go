package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-shiori/shiori/internal/model"
)

// PackageFormat is the identifier of the shiori migration package format.
const PackageFormat = "shiori-migration"

// PackageVersion is the version of the migration package format.
const PackageVersion = 1

const (
	// ManifestName is the name of the manifest file inside a package directory.
	ManifestName = "manifest.json"
	// StateName is the name of the import checkpoint file inside a package directory.
	StateName = ".import-state.json"
	// TempSuffix is appended to files and directories while they are being written.
	TempSuffix = ".tmp"
	// AssetsDir is the directory, relative to the package root, holding assets.
	AssetsDir = "assets"
)

// Asset kinds stored alongside the manifest. They mirror the on-disk layout of
// a shiori storage directory (thumb/<id>, archive/<id>, ebook/<id>.epub).
const (
	AssetKindThumbnail = "thumbnail"
	AssetKindArchive   = "archive"
	AssetKindEbook     = "ebook"
)

// Conflict policies the user can choose for bookmarks whose URL already exists
// in the target library.
const (
	// ConflictSkip leaves the target bookmark untouched and does not import the package item.
	ConflictSkip = "skip"
	// ConflictOverwrite replaces the target bookmark with the package version.
	ConflictOverwrite = "overwrite"
	// ConflictRename keeps both, appending a suffix to the incoming bookmark's title.
	ConflictRename = "rename"
	// ConflictMerge keeps target data and fills only the missing pieces from
	// the package (union of tags, empty fields and missing assets).
	ConflictMerge = "merge"
)

// Item statuses recorded in the import checkpoint.
const (
	itemPending = "pending"
	itemDone    = "done"
	itemFailed  = "failed"
	itemSkipped = "skipped"
)

// Manifest is the single source of truth describing one frozen snapshot of a
// source library. The manifest and every referenced asset belong to the same
// snapshot and cannot drift apart.
type Manifest struct {
	Format        string         `json:"format"`
	Version       int            `json:"version"`
	SnapshotID    string         `json:"snapshot_id"`
	CreatedAt     string         `json:"created_at"`
	GeneratedBy   string         `json:"generated_by"`
	BookmarkCount int            `json:"bookmark_count"`
	Bookmarks     []ManifestItem `json:"bookmarks"`
}

// ManifestItem is one bookmark in the snapshot. Content and HTML are embedded
// so the readable body and the FTS-backed search travel with the bookmark;
// larger binary assets are referenced by relative paths.
type ManifestItem struct {
	SourceID   int             `json:"source_id"`
	URL        string          `json:"url"`
	Title      string          `json:"title"`
	Excerpt    string          `json:"excerpt"`
	Author     string          `json:"author"`
	Public     int             `json:"public"`
	CreatedAt  string          `json:"created_at"`
	ModifiedAt string          `json:"modified_at"`
	HasContent bool            `json:"has_content"`
	Content    string          `json:"content"`
	HTML       string          `json:"html"`
	Tags       []string        `json:"tags"`
	Assets     []ManifestAsset `json:"assets"`
}

// ManifestAsset describes one binary asset (offline page, thumbnail or ebook).
type ManifestAsset struct {
	Kind string `json:"kind"`
	// Path is relative to the package root.
	Path string `json:"path"`
	// Size is the asset length in bytes.
	Size int64 `json:"size"`
	// SHA256 is the lowercase hex checksum of the asset content.
	SHA256 string `json:"sha256"`
}

// ImportState is the resumable checkpoint written while importing. Every
// mutation is recorded here before the next one starts, so an interrupted or
// retried import never creates duplicate items nor overwrites target changes
// that were already confirmed.
type ImportState struct {
	Format     string `json:"format"`
	SnapshotID string `json:"snapshot_id"`
	Policy     string `json:"policy"`
	StartedAt  string `json:"started_at"`
	UpdatedAt  string `json:"updated_at"`
	// Finished means every item reached a terminal state.
	Finished bool                       `json:"finished"`
	Items    map[string]ImportItemState `json:"items"`
}

// ImportItemState tracks one manifest item through the import.
type ImportItemState struct {
	SourceID int    `json:"source_id"`
	URL      string `json:"url"`
	Status   string `json:"status"`
	// TargetID is the destination bookmark ID once it has been created.
	TargetID int `json:"target_id"`
	// Reason explains skips and failures.
	Reason string `json:"reason,omitempty"`
	// Attempts counts how many times this item was (re)tried.
	Attempts int `json:"attempts"`
}

// NewSnapshotID returns a unique, time-sortable snapshot identifier.
func NewSnapshotID() string {
	return fmt.Sprintf("snap-%d-%s", time.Now().UTC().UnixNano(), randomHex(4))
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := readRand(b); err != nil {
		// Fall back to time based entropy if the platform random source fails.
		return hex.EncodeToString([]byte(fmt.Sprintf("%x", time.Now().UnixNano())))[:n*2]
	}
	return hex.EncodeToString(b)
}

// ItemKey returns the stable checkpoint key for a manifest item.
func ItemKey(item ManifestItem) string {
	return fmt.Sprintf("%d", item.SourceID)
}

// AssetRelPath returns the package-relative path of an asset.
func AssetRelPath(sourceID int, kind string) string {
	switch kind {
	case AssetKindEbook:
		return filepath.Join(AssetsDir, kind, fmt.Sprintf("%d.epub", sourceID))
	default:
		return filepath.Join(AssetsDir, kind, fmt.Sprintf("%d", sourceID))
	}
}

// StorageRelPath returns the path of an asset inside a shiori storage directory.
func StorageRelPath(targetID int, kind string) string {
	switch kind {
	case AssetKindThumbnail:
		return model.GetThumbnailPath(&model.BookmarkDTO{Bookmark: model.Bookmark{ID: targetID}})
	case AssetKindArchive:
		return model.GetArchivePath(&model.BookmarkDTO{Bookmark: model.Bookmark{ID: targetID}})
	case AssetKindEbook:
		return model.GetEbookPath(&model.BookmarkDTO{Bookmark: model.Bookmark{ID: targetID}})
	default:
		panic(fmt.Sprintf("migration: unknown asset kind %q", kind))
	}
	// Unreachable: the default case panics for any unknown kind.
	return ""
}

// HashFile streams a file through SHA-256 without loading it into memory,
// keeping peak RSS independent of asset size.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// WriteManifest serializes the manifest with stable key ordering and a trailing
// newline so repeated runs produce byte-identical output.
func WriteManifest(path string, manifest *Manifest) error {
	// Keep the bookmark order deterministic by source ID.
	items := append([]ManifestItem(nil), manifest.Bookmarks...)
	sort.Slice(items, func(i, j int) bool { return items[i].SourceID < items[j].SourceID })
	manifest.Bookmarks = items
	manifest.BookmarkCount = len(items)

	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp := path + TempSuffix
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadManifest loads and validates a manifest.
func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// Validate checks the structural integrity of a manifest.
func (m *Manifest) Validate() error {
	if err := m.validateHeader(); err != nil {
		return err
	}
	if len(m.Bookmarks) != m.BookmarkCount {
		return fmt.Errorf("manifest count mismatch: header=%d items=%d", m.BookmarkCount, len(m.Bookmarks))
	}

	seenIDs := make(map[int]struct{}, len(m.Bookmarks))
	for i := range m.Bookmarks {
		item := &m.Bookmarks[i]
		if item.URL == "" {
			return fmt.Errorf("bookmark #%d has empty URL", item.SourceID)
		}
		if item.Title == "" {
			return fmt.Errorf("bookmark #%d has empty title", item.SourceID)
		}
		if _, dup := seenIDs[item.SourceID]; dup {
			return fmt.Errorf("duplicate source bookmark id %d", item.SourceID)
		}
		seenIDs[item.SourceID] = struct{}{}

		seenAssets := map[string]struct{}{}
		for _, asset := range item.Assets {
			if asset.Path == "" || asset.SHA256 == "" {
				return fmt.Errorf("bookmark %d references an incomplete asset", item.SourceID)
			}
			if _, dup := seenAssets[asset.Path]; dup {
				return fmt.Errorf("bookmark %d references asset %q twice", item.SourceID, asset.Path)
			}
			seenAssets[asset.Path] = struct{}{}
		}
	}
	return nil
}

// validateHeader checks the manifest fields that do not depend on loading the
// full bookmark slice, enabling streaming validation of large packages.
func (m *Manifest) validateHeader() error {
	if m.Format != PackageFormat {
		return fmt.Errorf("unsupported package format %q", m.Format)
	}
	if m.Version != PackageVersion {
		return fmt.Errorf("unsupported package version %d", m.Version)
	}
	if strings.TrimSpace(m.SnapshotID) == "" {
		return fmt.Errorf("manifest is missing snapshot id")
	}
	return nil
}

// DTO converts a manifest item back into a bookmark DTO ready for the database.
func (it ManifestItem) DTO() model.BookmarkDTO {
	tags := make([]model.TagDTO, 0, len(it.Tags))
	for _, name := range it.Tags {
		tags = append(tags, model.TagDTO{Tag: model.Tag{Name: name}})
	}
	return model.BookmarkDTO{
		Bookmark: model.Bookmark{
			URL:        it.URL,
			Title:      it.Title,
			Excerpt:    it.Excerpt,
			Author:     it.Author,
			Public:     it.Public,
			CreatedAt:  it.CreatedAt,
			ModifiedAt: it.ModifiedAt,
			HasContent: it.HasContent,
			Content:    it.Content,
			HTML:       it.HTML,
		},
		Tags: tags,
	}
}

// AssetByKind returns the asset of the given kind, if present.
func (it ManifestItem) AssetByKind(kind string) (ManifestAsset, bool) {
	for _, asset := range it.Assets {
		if asset.Kind == kind {
			return asset, true
		}
	}
	return ManifestAsset{}, false
}
