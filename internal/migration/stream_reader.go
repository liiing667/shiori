package migration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// manifestStreamReader yields manifest items one at a time from manifest.json
// without loading the whole document (and its embedded readable content) into
// memory. It understands the canonical manifest object emitted by
// streamManifestWriter and WriteManifest: a top-level object whose "bookmarks"
// property is an array of ManifestItem.
//
// The reader uses a streaming tokenizer to walk the array, decoding one item
// at a time. Header fields are captured into the returned header.
type manifestStreamReader struct {
	file    *os.File
	dec     *json.Decoder
	header  Manifest
	started bool
	done    bool
}

// newManifestStreamReader opens manifestPath for streaming. It reads and
// validates the header fields before any item is consumed.
func newManifestStreamReader(manifestPath string) (*manifestStreamReader, error) {
	f, err := os.Open(manifestPath)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bufio.NewReaderSize(f, 64*1024))
	r := &manifestStreamReader{file: f, dec: dec}
	if err := r.readHeader(); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// readHeader positions the decoder at the start of the bookmarks array and
// populates r.header by decoding the top-level object incrementally.
func (r *manifestStreamReader) readHeader() error {
	// Opening brace of the root object.
	tok, err := r.dec.Token()
	if err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("parse manifest: expected object, got %v", tok)
	}

	// Walk root-level keys. Everything except "bookmarks" is decoded into the
	// header struct via a raw round-trip.
	for r.dec.More() {
		keyTok, err := r.dec.Token()
		if err != nil {
			return fmt.Errorf("parse manifest key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("parse manifest: unexpected key token %v", keyTok)
		}

		if key == "bookmarks" {
			// The next token must be the opening bracket of the item array.
			arrTok, err := r.dec.Token()
			if err != nil {
				return fmt.Errorf("parse bookmarks array: %w", err)
			}
			if d, ok := arrTok.(json.Delim); !ok || d != '[' {
				return fmt.Errorf("parse manifest: expected bookmarks array, got %v", arrTok)
			}
			r.started = true
			return nil
		}

		// Decode the header value generically, then fold it into the header.
		var raw json.RawMessage
		if err := r.dec.Decode(&raw); err != nil {
			return fmt.Errorf("parse manifest header %s: %w", key, err)
		}
		if err := r.mergeHeaderField(key, raw); err != nil {
			return err
		}
	}
	return fmt.Errorf("parse manifest: bookmarks array not found")
}

// mergeHeaderField decodes a single root-level header field into r.header.
func (r *manifestStreamReader) mergeHeaderField(key string, raw json.RawMessage) error {
	switch key {
	case "format":
		return json.Unmarshal(raw, &r.header.Format)
	case "version":
		return json.Unmarshal(raw, &r.header.Version)
	case "snapshot_id":
		return json.Unmarshal(raw, &r.header.SnapshotID)
	case "created_at":
		return json.Unmarshal(raw, &r.header.CreatedAt)
	case "generated_by":
		return json.Unmarshal(raw, &r.header.GeneratedBy)
	case "bookmark_count":
		return json.Unmarshal(raw, &r.header.BookmarkCount)
	default:
		// Unknown forward-compatible fields are ignored.
		return nil
	}
}

// Header returns the manifest header read before item streaming began.
func (r *manifestStreamReader) Header() Manifest { return r.header }

// Next decodes the next bookmark item. It returns io.EOF when the array ends.
func (r *manifestStreamReader) next() (ManifestItem, error) {
	if r.done || !r.dec.More() {
		r.done = true
		return ManifestItem{}, io.EOF
	}
	var item ManifestItem
	if err := r.dec.Decode(&item); err != nil {
		return ManifestItem{}, fmt.Errorf("parse manifest item: %w", err)
	}
	return item, nil
}

// Close releases the underlying file.
func (r *manifestStreamReader) Close() error { return r.file.Close() }
