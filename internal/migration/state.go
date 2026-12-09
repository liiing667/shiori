package migration

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-shiori/shiori/internal/model"
)

// validPolicies is the set of accepted conflict resolution policies.
var validPolicies = map[string]struct{}{
	ConflictSkip:      {},
	ConflictOverwrite: {},
	ConflictRename:    {},
	ConflictMerge:     {},
}

func validPolicy(policy string) bool {
	_, ok := validPolicies[policy]
	return ok
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// loadOrInitState reads an existing resumable checkpoint or creates a fresh
// one seeded with a pending entry for every manifest item.
func (im *Importer) loadOrInitState(statePath string, manifest *Manifest, policy string) (*ImportState, error) {
	data, err := os.ReadFile(statePath)
	if err == nil {
		var state ImportState
		if err := json.Unmarshal(data, &state); err != nil {
			return nil, fmt.Errorf("parse import checkpoint: %w", err)
		}
		if state.Items == nil {
			state.Items = map[string]ImportItemState{}
		}
		if state.Policy != policy {
			return nil, fmt.Errorf("migration: checkpoint policy %q does not match requested %q", state.Policy, policy)
		}
		return &state, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read import checkpoint: %w", err)
	}

	state := &ImportState{
		Format:     PackageFormat,
		SnapshotID: manifest.SnapshotID,
		Policy:     policy,
		StartedAt:  nowRFC3339(),
		UpdatedAt:  nowRFC3339(),
		Finished:   false,
		// The checkpoint is sparse: only terminal entries (done/skipped/failed)
		// are stored. Pending work is derived from the manifest at run time, so
		// checkpoint memory does not grow with the total library size.
		Items: make(map[string]ImportItemState),
	}
	if err := im.persistState(statePath, state); err != nil {
		return nil, err
	}
	return state, nil
}

// persistState atomically writes the checkpoint so a crash can never corrupt
// it and a retry always sees a coherent view of completed work.
func (im *Importer) persistState(statePath string, state *ImportState) error {
	state.UpdatedAt = nowRFC3339()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode checkpoint: %w", err)
	}
	data = append(data, '\n')

	tmp := statePath + TempSuffix
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write checkpoint: %w", err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("commit checkpoint: %w", err)
	}
	return nil
}

// mergeBookmark combines an existing target bookmark with an incoming snapshot
// item: target metadata is kept wherever it already has content, tags are
// unioned, and the readable content/html are taken from the first side that
// has them. The stable id and creation time always stay with the target.
func mergeBookmark(existing model.BookmarkDTO, incoming model.BookmarkDTO) model.BookmarkDTO {
	merged := existing

	if merged.Title == "" {
		merged.Title = incoming.Title
	}
	if merged.Excerpt == "" {
		merged.Excerpt = incoming.Excerpt
	}
	if merged.Author == "" {
		merged.Author = incoming.Author
	}
	if merged.Public == 0 && incoming.Public != 0 {
		merged.Public = incoming.Public
	}
	if !merged.HasContent && incoming.HasContent {
		merged.Content = incoming.Content
		merged.HTML = incoming.HTML
		merged.HasContent = true
	}

	// Union tags by name, preserving the target's existing tag entities.
	seen := make(map[string]struct{}, len(merged.Tags)+len(incoming.Tags))
	union := make([]model.TagDTO, 0, len(merged.Tags)+len(incoming.Tags))
	for _, tag := range merged.Tags {
		if _, ok := seen[tag.Name]; ok {
			continue
		}
		seen[tag.Name] = struct{}{}
		union = append(union, tag)
	}
	for _, tag := range incoming.Tags {
		if _, ok := seen[tag.Name]; ok {
			continue
		}
		seen[tag.Name] = struct{}{}
		union = append(union, tag)
	}
	merged.Tags = union
	return merged
}

// renamedURL returns a unique, still parseable URL for the incoming bookmark so
// it can coexist with the target's same-URL bookmark.
func renamedURL(raw, snapshotID string, sourceID int) string {
	marker := shortSnapshot(snapshotID)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return fmt.Sprintf("%s#shiori-migrated-%s-%d", raw, marker, sourceID)
	}

	q := parsed.Query()
	q.Set("shiori_migrated", fmt.Sprintf("%s-%d", marker, sourceID))
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// renamedTitle marks the incoming bookmark's title so users can tell the two
// same-URL bookmarks apart.
func renamedTitle(title, snapshotID string) string {
	return fmt.Sprintf("%s (migrated %s)", strings.TrimSpace(title), shortSnapshot(snapshotID))
}

// shortSnapshot returns a short, filename-safe token derived from the snapshot
// id, suitable for embedding in titles and URLs.
func shortSnapshot(snapshotID string) string {
	cleaned := strings.ReplaceAll(snapshotID, "snap-", "")
	cleaned = strings.NewReplacer("/", "", "\\", "", " ", "").Replace(cleaned)
	if len(cleaned) > 12 {
		cleaned = cleaned[:12]
	}
	return cleaned
}
