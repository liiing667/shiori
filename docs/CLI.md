Content
---

<!-- TOC -->

- [Add bookmark](#add-bookmark)

<!-- /TOC -->

Add bookmark
---

To add bookmark with CLI you can use `shiori add`.

Shiori has flags to add bookmark: `shiori add --help`

```
Bookmark the specified URL

Usage:
  shiori add url [flags]

Flags:
  -e, --excerpt string   Custom excerpt for this bookmark
  -h, --help             help for add
      --log-archival     Log the archival process
  -a, --no-archival      Save bookmark without creating offline archive
  -o, --offline          Save bookmark without fetching data from internet
  -t, --tags strings     Comma-separated tags for this bookmark
  -i, --title string     Custom title for this bookmark

Global Flags:
      --log-caller                 logrus report caller or not
      --log-level string           set logrus loglevel (default "info")
      --portable                   run shiori in portable mode
      --storage-directory string   path to store shiori data
```

Examples:

Add url:
`shiori add https://example.com`

Add url with tags:
`shiori add https://example.com -t "example-1,example-2"`

Add url with custom title:
`shiori add https://example.com --title "example example"`

Migrate a library snapshot
---

The `shiori migrate` commands move a consistent, frozen snapshot of a library
between shiori installations. Unlike the legacy Netscape `export`/`import`
pair, a migration package keeps the exact title (including angle brackets),
tag names (including quotes), the readable body and HTML used by full-text
search, and the offline page, thumbnail and ebook assets.

### Export

`shiori migrate export output-dir` writes a self-contained package directory:

- `manifest.json` – the snapshot manifest and the commit marker (written last),
- `assets/thumbnail/<id>`, `assets/archive/<id>`, `assets/ebook/<id>.epub`.

Every asset carries a SHA-256 checksum. Reads use keyset pagination and assets
are streamed, so peak extra RSS stays bounded regardless of library size. If
the source library is edited while exporting, manifest and content still
belong to the same snapshot; interrupting leaves no committed package.

Flags:

- `--ids 1,2,3` – export only the selected bookmark ids (default: all),
- `--no-assets` – export metadata and content only.

### Import

`shiori migrate import package-dir` first validates every checksum (read-only),
then prints a plan of new creates versus URL conflicts and asks for
confirmation before writing anything. Conflicts are resolved with `--policy`:

- `skip` (default) – leave the existing target bookmark untouched,
- `overwrite` – replace its metadata/content/tags but keep its stable id,
- `merge` – keep target data, union tags and fill only missing fields/assets,
- `rename` – keep both by storing the incoming bookmark under a distinct URL.

Other flags: `--no-assets`, and `-y/--yes` to skip the confirmation prompt.

The import writes an atomic checkpoint (`.import-state.json`). An interrupted
or failed run can be retried safely: completed items are never created twice,
already-confirmed target changes are never overwritten, and each asset is
staged as a `.tmp` file and atomically renamed so a corrupted item never
leaves a half-written bookmark.
