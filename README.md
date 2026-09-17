# arkiv

An append-only catalog of local files, and a cold-storage archiver that packs
them into encrypted, compressed bundles in S3-compatible object storage.

arkiv is built around one idea: **nothing is ever removed.** A file that is
catalogued stays catalogued, and content that reaches a bundle stays in that
bundle forever. Deleting a file from disk does not delete it from the archive,
and it does not delete its catalog row either — the file simply stops being
seen by new scans, while remaining fully restorable.

This is a rewrite of the older single-package `archiver` in the parent
directory. See [Differences from the old archiver](#differences-from-the-old-archiver).

---

## How it works

```
  scan ──────────► catalog ──────► plan ────────► pack ────────► upload
  walk the roots   SQLite:        bin-pack into  tar → gzip →   S3 / MinIO
  hash what        files, their   target-sized   AES-256-GCM
  changed          hashes, and    bundles        frames
                   which bundle
                   holds them
                                                                    │
  restore ◄──── unpack ◄──── download ◄──── find ────────────────────┘
  files on      verify each  pull the      "which bundle holds
  disk          checksum     bundle back   a file called *holiday*?"
```

Four properties fall out of this design:

- **Content is stored once.** Files are tracked by path but archived by
  SHA-256, so two copies of the same photo occupy one slot in one bundle. Both
  paths still resolve to it.
- **Files are never split.** A file larger than the target bundle size gets a
  bundle to itself, and that bundle simply exceeds the target.
- **Rescans are cheap.** A file whose size and modification time are unchanged
  since its digest was taken is never read again.
- **Bundles are self-describing.** Every bundle starts with a manifest listing
  its contents and their digests, so a bundle plus its key is restorable even
  if the catalog is lost.

---

## Quick start

```sh
make build                 # builds bin/arkiv

bin/arkiv init             # writes arkiv.yaml and an empty catalog
$EDITOR arkiv.yaml         # set source.roots and storage.bucket

bin/arkiv scan             # walk the roots, hash new and changed files
bin/arkiv status           # what is tracked, what is pending
bin/arkiv plan             # how the pending files would be bundled
bin/arkiv archive          # scan, pack and upload in one pass
```

Getting files back:

```sh
bin/arkiv find holiday             # which bundles hold matching files
bin/arkiv fetch holiday -o ./out   # download those bundles and unpack the matches
```

Credentials come from the usual AWS environment (`AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, `AWS_PROFILE`, instance roles, …).

---

## Configuration

`arkiv init` writes a documented `arkiv.yaml`. The fields that matter most:

```yaml
database: arkiv.db

source:
  roots:
    - /home/you/Music
  exclude: [".git/", "*.tmp", "*.part"]
  min_file_size: 0

bundle:
  target_size: 20GiB     # bundles aim for this; oversize files exceed it
  min_size: 0            # hold back a trailing under-filled bundle
  compression: gzip      # gzip | none
  gzip_level: 6
  chunk_size: 1MiB       # plaintext size of one encrypted frame
  staging_dir: staging
  keep_local: false      # keep the staged bundle after a successful upload

storage:
  provider: aws          # aws | minio  (inferred from `endpoint` when unset)
  endpoint: ""           # e.g. http://127.0.0.1:9000 for MinIO
  bucket: my-archive-bucket
  region: us-east-1
  prefix: bundles/
  deep_archive: true     # request Glacier Deep Archive — AWS only
  storage_class: DEEP_ARCHIVE
  create_bucket: false   # create the bucket when missing (handy for MinIO)
  part_size: 64MiB
  concurrency: 8
  max_retries: 5

scan:
  workers: 8
```

Sizes accept `20GiB`, `512MB`, `1MiB` or a plain byte count. Relative paths
resolve against the directory holding the config file.

---

## AWS versus MinIO

The two backends are not interchangeable, and arkiv treats the difference
explicitly rather than hoping for the best.

| | AWS S3 | MinIO |
|---|---|---|
| `StorageClass: DEEP_ARCHIVE` | **always sent** when `deep_archive` is on | **never sent** |
| `ChecksumAlgorithm` / `ChecksumSHA256` | **always sent** | **never sent** |
| SHA-256 as object metadata | sent | sent |
| Warning printed | only when deep archive is *not* applied | **always** |

MinIO does not implement the Glacier storage classes. It does not ignore them
either — it rejects the request outright with `InvalidStorageClass`, and the
same is true of the AWS checksum headers. So when the provider is MinIO, those
fields are omitted entirely and the whole-object digest travels as ordinary
user metadata, where a restore still verifies against it.

Whenever the deep-archive flags end up *not* being applied — against MinIO, or
against AWS with `deep_archive: false` — arkiv prints a warning, because the
objects are then sitting in ordinary storage at ordinary prices:

```
WARNING: target is MinIO: the DEEP_ARCHIVE storage class and the AWS SHA-256
checksum headers are NOT being sent. This object is stored on ordinary local
storage, not in cold archival storage.
```

The decision lives in one pure function, `remote.BuildObjectPolicy`, so it can
be tested without touching the network — and the integration suite includes a
negative control that sends the Glacier flags to a real MinIO and asserts that
it fails. That test is what keeps the distinction honest.

One further AWS subtlety: a multipart upload must not carry a whole-object
`ChecksumSHA256`, because S3 expects a checksum-of-checksums there. arkiv sends
`ChecksumAlgorithm` (so the SDK computes per-part checksums) and keeps the
whole-object digest in metadata.

### Restoring from Deep Archive

Objects in Deep Archive cannot be read directly; they need a restore first,
which takes hours. `arkiv fetch` detects this and tells you:

```sh
arkiv fetch holiday -o ./out            # reports what needs restoring
arkiv fetch holiday -o ./out -restore   # requests the restore, then retry later
arkiv fetch holiday -o ./out -tier Bulk -days 14
```

Deep Archive supports the `Standard` (about 12 hours) and `Bulk` (about 48
hours) tiers. Re-run the same command once the restore completes.

---

## The bundle format

A bundle is a single self-contained file:

```
┌────────────────────────────────────────────────────────────┐
│ header (36 bytes, cleartext)                               │
│   magic │ version │ flags │ chunk size │ nonce prefix │ id  │
├────────────────────────────────────────────────────────────┤
│ frame 0   uint32 length │ AES-256-GCM(chunk, tag)          │
│ frame 1   …                                                │
│ frame n   final bit set, empty plaintext  ← terminator      │
└────────────────────────────────────────────────────────────┘

decrypted stream = gzip( tar( manifest, file, file, … ) )
```

- **AES-256-GCM in chunks**, not a raw stream cipher. Every frame is
  authenticated, so corruption and tampering are detected rather than
  faithfully decrypted into garbage.
- **Each frame is bound to its position** and to the header via the AEAD's
  additional data, so frames cannot be reordered, duplicated, dropped, or moved
  between bundles.
- **The final frame is explicitly marked**, so a truncated bundle is reported as
  `ErrTruncated` instead of looking like a clean end of file.
- **The nonce prefix is random per bundle**, so two bundles sharing a key never
  reuse a nonce.
- **gzip runs before encryption**, which is the only order that compresses.
- **The manifest is the first tar member**, so listing a bundle's contents costs
  a few kilobytes rather than a full download.

Each bundle gets its own random AES-256 key, stored in the catalog.
`arkiv keys` prints them. **Back up the catalog: without the keys the bundles
are unrecoverable.** Every scan makes a timestamped copy of the database first.

`bundle.Pack` and `bundle.Unpack` are exact inverses and are written against
`io.Reader`/`io.Writer` with pluggable sources and sinks, so the same code path
serves an in-memory test, a file on disk and an object being streamed out of S3.

---

## How bundles are formed

`planner.Plan` is first-fit-decreasing bin packing over the pending content:

1. Anything at least as large as `target_size` is pulled out into a bundle of
   its own, marked oversize. Files are never split, so such a bundle exceeds
   the target — that is expected and reported, not an error.
2. Everything else is packed largest-first into the first bundle with room.
3. If `min_size` is set, a trailing bundle below it is held back so the files
   wait for a later, fuller run. `-flush` overrides this.

```
$ arkiv plan -flush
BUNDLE  FILES  SIZE        NOTE
1       1      878.91 KiB  oversize: one file of 878.91 KiB exceeds the 512.00 KiB target
2       2      293.00 KiB
3       1      244.14 KiB
```

---

## Finding and restoring files

The catalog links file names to bundles *through the content hash*, which means
a partial name is enough, and deduplicated copies still resolve:

```
$ arkiv find holiday
BUNDLE  STATE     SIZE        OBJECT                         FILE
2       uploaded  37 B        bundles/000002-fa868ecc.arkiv  /srv/docs/holiday-plan.txt
2       uploaded  292.97 KiB  bundles/000002-fa868ecc.arkiv  /srv/music/holiday-song.flac (stored as /srv/docs/duplicate-of-song.flac)
```

The second row is a file whose bytes were packed under a different, identical
file's name. It is still fully restorable under its own name.

Matching is case-insensitive and covers both the base name and the full path.
A plain query matches as a substring; `*` and `?` are honoured when present.

```sh
arkiv find holiday                    # archived matches
arkiv find -all holiday               # include files not yet archived
arkiv find "*.flac"

arkiv fetch holiday -o ./out          # just the matching files
arkiv fetch holiday -o ./out -all     # every file in the matched bundles
arkiv fetch holiday -o ./out -flatten # no directory structure
arkiv fetch-bundle 3 -o ./out         # an entire bundle by number

arkiv manifest 3                      # contents, from the catalog
arkiv manifest 3 -remote              # contents, read from object storage
arkiv verify 3                        # stream it and check every checksum
```

Restored files keep their original path with the leading `/` stripped, under
the output directory. Extraction refuses any path that would escape it.

`fetch` prefers a bundle still staged locally, then a previous download in the
cache, and only then goes to object storage. A download is verified against the
checksum recorded at pack time before anything is extracted, and each file is
verified against the manifest as it is written.

Flags may appear before or after positional arguments: `arkiv fetch-bundle 3 -o
./out` and `arkiv fetch-bundle -o ./out 3` do the same thing.

---

## Commands

| Command | What it does |
|---|---|
| `init` | write a configuration file and an empty catalog |
| `scan` | walk the source roots and hash new or changed files |
| `status` | catalog and bundle statistics |
| `plan` | show how pending files would be grouped |
| `pack` | pack pending files into bundles (`-upload` to send them too) |
| `upload` | upload bundles that were packed but never uploaded |
| `archive` | scan, pack and upload in one pass |
| `find` | which bundle holds the files matching a name |
| `bundles` | list every bundle |
| `manifest` | list the files inside a bundle |
| `fetch` | download and unpack the bundles holding matching files |
| `fetch-bundle` | download and unpack an entire bundle |
| `verify` | stream a bundle and check every file against its manifest |
| `keys` | print the encryption keys |

Interrupted runs resume: a bundle that was packed but not uploaded is picked up
by the next `arkiv upload` or `arkiv archive`.

---

## The catalog

SQLite, in WAL mode, with three tables:

- `files` — one row per path: size, mtime, digest, and the size and mtime the
  digest was taken from. That last pair is what makes rescans cheap: if either
  has changed, the file is rehashed; otherwise it is not read at all.
- `bundles` — one row per bundle: its key, state, object key, checksum and
  sizes.
- `bundle_entries` — which content, at which position, in which bundle.

Content is pending when its hash appears in `files` but in no `bundle_entries`
row. Nothing is ever deleted from any of these tables.

If a file vanishes between being catalogued and being packed, the pack skips it,
reports it, and leaves the content pending rather than recording an entry for
bytes that were never written.

---

## Testing

```sh
make test              # unit tests, no MinIO required
make minio             # build a local MinIO server (a few minutes, once)
make test-integration  # the MinIO-backed suite
make test-all
```

The unit tests cover the pack/unpack round trip in memory and through the
system temp directory, tampering and truncation detection, wrong-key rejection,
bin packing, the rehash-skipping scanner, the catalog's name-to-bundle lookup,
and the AWS/MinIO policy split.

The integration tests run against a real MinIO node and cover the full journey —
scan, pack, upload, delete the local copy, find by partial name, download,
unpack, compare byte for byte — plus multipart uploads, resuming an interrupted
upload, corruption detection, fast failure on a missing bucket, and the negative
control showing MinIO really does reject `DEEP_ARCHIVE`.

The integration suite starts a MinIO binary directly and skips itself when none
is available. It looks at `ARKIV_MINIO_BIN`, then `../.tools/bin/minio`, then
`PATH`. `docker-compose.yaml` is provided for running MinIO interactively or in
container-based CI:

```sh
docker compose up -d     # MinIO on 127.0.0.1:9000, console on :9001
```

---

## Layout

```
cmd/arkiv/            CLI
internal/bundle/      the container format: pack, unpack, crypto, sinks
internal/catalog/     SQLite schema, queries, name-to-bundle search
internal/scan/        two-phase filesystem walk and hashing
internal/planner/     bin packing
internal/archive/     scan → plan → pack → upload orchestration
internal/remote/      S3/MinIO client, upload/download, storage policy
internal/restore/     locate, download and unpack
internal/integration/ MinIO-backed end-to-end tests (build tag: integration)
```

---

## Differences from the old archiver

| | old `archiver` | `arkiv` |
|---|---|---|
| Encryption | AES-256-CTR, unauthenticated | AES-256-GCM in authenticated frames |
| Corruption | decrypts to garbage silently | detected as an authentication failure |
| Truncation | looks like a clean end of file | detected explicitly |
| Compression | none | gzip before encryption |
| Rescans | rehashed every file every run | skipped when size and mtime match |
| Deduplication | none | content stored once, all paths resolve to it |
| Bundle contents | only the catalog knew | self-describing manifest inside each bundle |
| Finding a file | no lookup | partial-name search to bundle and object key |
| Retrieval | manual decrypt of a local file | locate, download, restore-aware unpack |
| Glacier restore | not handled | detected, and requestable |
| Multipart checksums | whole-object digest sent (rejected by S3) | per-part checksums, digest in metadata |
| Retries | 10 attempts on every error | permanent errors fail immediately |
| Tests | none | unit plus MinIO-backed integration suite |
| Structure | one flat package | layered packages with narrow interfaces |

The old project's bundles are not readable by arkiv: the container format is
different. The old `--decrypt` path still works for them.
