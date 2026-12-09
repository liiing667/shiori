package migration

import (
	"encoding/json"
	"fmt"
	"os"
)

// streamManifestWriter emits manifest entries one at a time to a temporary
// file instead of buffering every bookmark (with its content/HTML) in memory.
// This keeps export RSS flat regardless of how many bookmarks are exported.
//
// While writing, the temp file holds a sequence of JSON envelopes (one header,
// then one item per line). Finalize streams those values back into a single,
// well-formed manifest.json without ever holding the whole library in memory.
type streamManifestWriter struct {
	tmp    *os.File
	enc    *json.Encoder
	header Manifest
	count  int
}

type streamEnvelope struct {
	Header *Manifest     `json:"header,omitempty"`
	Item   *ManifestItem `json:"item,omitempty"`
}

// streamHeaderOnly is the manifest header fields without the bookmark slice,
// used when embedding header fields into the streamed output document.
type streamHeaderOnly struct {
	Format        string `json:"format"`
	Version       int    `json:"version"`
	SnapshotID    string `json:"snapshot_id"`
	CreatedAt     string `json:"created_at"`
	GeneratedBy   string `json:"generated_by"`
	BookmarkCount int    `json:"bookmark_count"`
}

// newStreamManifestWriter opens a temporary writer next to the final manifest.
func newStreamManifestWriter(tmpPath string, header Manifest) (*streamManifestWriter, error) {
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	w := &streamManifestWriter{
		tmp:    f,
		enc:    json.NewEncoder(f),
		header: header,
	}
	if err := w.enc.Encode(streamEnvelope{Header: &header}); err != nil {
		f.Close()
		return nil, err
	}
	return w, nil
}

// WriteItem appends a single bookmark entry and flushes it so memory is freed.
func (w *streamManifestWriter) WriteItem(item ManifestItem) error {
	if err := w.enc.Encode(streamEnvelope{Item: &item}); err != nil {
		return err
	}
	w.count++
	return nil
}

// Count returns how many items have been streamed so far.
func (w *streamManifestWriter) Count() int { return w.count }

// Close releases the temporary file handle.
func (w *streamManifestWriter) Close() error { return w.tmp.Close() }

// Finalize reads the streamed values back and writes a single canonical
// manifest.json atomically, streaming through buffered encoding so even this
// assembly step never holds the whole library in memory.
func (w *streamManifestWriter) Finalize(finalPath string) error {
	if err := w.tmp.Close(); err != nil {
		return err
	}

	in, err := os.Open(w.tmp.Name())
	if err != nil {
		return err
	}
	defer in.Close()

	finalTmp := finalPath + TempSuffix
	out, err := os.OpenFile(finalTmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	commit := func(closeOut bool) error {
		if closeOut {
			out.Close()
		}
		if err := os.Rename(finalTmp, finalPath); err != nil {
			os.Remove(finalTmp)
			return err
		}
		return os.Remove(in.Name())
	}
	fail := func(err error) error {
		out.Close()
		os.Remove(finalTmp)
		return err
	}

	dec := json.NewDecoder(in)

	// Document opening.
	if _, err := fmt.Fprint(out, "{\n  "); err != nil {
		return fail(err)
	}

	headerWritten := false
	itemCount := 0
	firstItem := true

	for dec.More() {
		var env streamEnvelope
		if err := dec.Decode(&env); err != nil {
			return fail(err)
		}

		if env.Header != nil {
			h := *env.Header
			h.BookmarkCount = w.count
			// Serialize only the header fields (omitting the bookmark slice) so
			// they can be embedded directly into the top-level manifest object
			// without emitting a duplicate "bookmarks" key.
			raw, err := json.MarshalIndent(streamHeaderOnly{
				Format:        h.Format,
				Version:       h.Version,
				SnapshotID:    h.SnapshotID,
				CreatedAt:     h.CreatedAt,
				GeneratedBy:   h.GeneratedBy,
				BookmarkCount: h.BookmarkCount,
			}, "", "  ")
			if err != nil {
				return fail(err)
			}
			// Drop opening '{' and closing '}' so fields merge into this object.
			inner := raw[1 : len(raw)-1]
			if _, err := out.Write(inner); err != nil {
				return fail(err)
			}
			if _, err := fmt.Fprint(out, ",\n  \"bookmarks\": ["); err != nil {
				return fail(err)
			}
			headerWritten = true
			continue
		}
		if env.Item == nil {
			continue
		}
		if !firstItem {
			if _, err := fmt.Fprint(out, ","); err != nil {
				return fail(err)
			}
		}
		firstItem = false
		raw, err := json.MarshalIndent(env.Item, "    ", "  ")
		if err != nil {
			return fail(err)
		}
		if _, err := fmt.Fprintf(out, "\n    %s", raw); err != nil {
			return fail(err)
		}
		itemCount++
	}

	if !headerWritten {
		return fail(fmt.Errorf("migration: streamed manifest is missing its header"))
	}
	if itemCount != w.count {
		return fail(fmt.Errorf("migration: streamed item count mismatch %d vs %d", itemCount, w.count))
	}

	if _, err := fmt.Fprint(out, "\n  ]\n}\n"); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(finalTmp)
		return err
	}
	return commit(false)
}
