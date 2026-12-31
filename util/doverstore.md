# Offline SQLite overview conversion

The offline tool builds one SQLite database from a consistent copy of a
stopped reader's `dactive.kp`, group tree and `dexpire.ctl`. Keep that copy
unchanged through conversion and verification. Supply the reader's
`readergrouphash` value explicitly. Supply `--hash` if the reader's
`hash` setting differs from `crc`. It affects the CRC layout and MD5
layouts with numeric directories. If that setting has a compatibility
method after a slash, use the first method. The exporter uses
the native index ABI, so build it on a system that can read the source's byte
order and layout.
Python 3.9 or newer with
SQLite 3.24 or newer is required.

Use GNU make (`gmake` where the system `make` is BSD make).

```sh
./configure
make dbin/doverstore-export
python3 util/doverstore.py convert --layout crc \
  --active /snapshot/dactive.kp --group-root /snapshot/group \
  --expire-ctl /snapshot/dexpire.ctl /new/overview.sqlite
python3 util/doverstore.py verify --layout crc \
  --active /snapshot/dactive.kp --group-root /snapshot/group \
  --expire-ctl /snapshot/dexpire.ctl /new/overview.sqlite
```

The exporter opens its source files read-only. Use a fresh destination
outside the group tree and reserve it for the converter until publication.
The command refuses existing database, WAL, shared memory, or journal files
at the destination. Conversion uses WAL and `synchronous=NORMAL`.
It commits groups in a private temporary database, then records completion,
checkpoints, switches back to rollback journal mode and closes the file.
It syncs the file and its directory before publishing the self-contained
file without replacing an existing destination. The
destination directory must support hard links. If syncing that directory
fails after publication, conversion reports the error and the path at
which the finished snapshot remains available for verification.
The converter is an opt-in build target. It creates a mode 0600 file. Run
conversion as news or give the verified file to news before serving it.

The format has SQLite application ID `DOVS` and `user_version` 1. A snapshot
records its conversion time so verification uses the same legacy read-age
cutoff. Each group keeps its active `NB` and `NE`, the lower bound used by
`GROUP`, and the index iteration. An article keeps its exact header bytes
and the last Message-ID field when readable. Memberships store their own
64-bit article number, receive time, byte count and line count. Identical
headers share a record. Separate header variants of the same Message-ID
retain separate records, so conversion preserves their payload bytes.

The native walk covers every active group, including empty groups. When the
active range exceeds the number of index slots, it visits existing data
blocks and skips the gaps between them. Missing,
cancelled, expired, track-only and age-hidden rows remain holes. The exporter
uses the default legacy point-read rules, including a 1 byte to 64 MiB
uncompressed size range for gzip extents. It warns and skips rows from
extents outside that range. It reports unsupported index headers.
Conversion and verification fail if a nonempty active range lacks
a matching index. Check the source path, layout and hash, or pass
`--allow-missing-indexes` to accept those gaps explicitly on each command.
Verification compares group bounds and the ordered numbers, metadata and
header bytes of every row. It also checks SQLite integrity, references,
required indexes, article index keys and completion.

For independent verification, build `dbin/ovlegacy-test` with GNU make and
repeat `verify` with `--exporter dbin/ovlegacy-test` and source paths from a
disposable, writable copy of the same snapshot. This invokes `SelectGroup()`
and `OverStoreReadPoint()` from the legacy reader. The reference check opens
some files read-write and looks up each number from `NB` through `NE`, so it
is practical only for short numeric spans. The integration test uses it for
the parity fixture, then checks the wide sparse case with the normal tool.

When the reader has `msgidhash siphash`, set `OVLEGACY_SIPHASH=1` in the
environment of that `verify` with `ovlegacy-test`. Any value selects siphash,
also `0`, so leave the variable unset for the other methods.
`doverstore-export` needs no such setting.

## Page visibility

A numbered SQLite read uses an inclusive upper bound fixed at the start,
with a cursor that advances by the last number returned. Each page reads at
most 64 rows on an autocommit connection and ends its statement before any
rows are consumed. An already fetched page keeps the rows it copied. Later
pages see deletions and insertions committed before their query runs, for
numbers above the cursor and within the original bound. They never revisit
earlier numbers. A short page ends the scan. Offline verification expects a
stable database throughout.

## Tool checks

`python3 tests/overview/offline_test.py` holds a partially consumed page
while a second connection changes memberships and checkpoints the WAL.
To run the native parity check after building the regular test binaries and
`dbin/ovlegacy-test`, set `DIABLO_OVERVIEW_TOOL` to the absolute path of
`util/doverstore.py` and run `TestOfflineOverviewSQLite` from `tests/e2e`.

## Serve a verified snapshot with dreaderd

The default build and the default setting, `readeroverstore legacy`, use
the native overview files. To include the optional snapshot reader, install
the SQLite development files (3.24 or newer) before building.

```sh
./configure --with-sqlite
make
make dbin/doverstore-export
```

If `readernocem` is on, drain the NoCeM queue before the conversion. As the
user that dreaderd runs as, run `dnocem -Q /news/nocem/reader -r`. If
`path_nocem` in the reader's `diablo.config` is not `/news/nocem`, use `reader`
in that directory. If dreaderd gets another `diablo.config`, with `-C` or from
`DIABLO_CONFIG_PATH`, add `-C` with the full path of that file: it can name
another active file. Then `ls` of the same queue directory must show no file.
The snapshot reader leaves the queue alone.

Convert and verify the stopped reader's data as above. Keep the original
tree for rollback. Use a private working copy of the matching `dactive.kp`
and `dexpire.ctl` for the reader. It still opens the active file read-write
for normal KPDB operation. Stop feeds and expiry jobs for this copy. In
the reader's `diablo.config` set

```
readeroverstore sqlite
readeroverdb /new/overview.sqlite
```

Restart dreaderd to switch stores. The path must be absolute. Use a closed,
single-file DOVS v1 database from the current converter. The reader opens
it read-only, with a connection per reader process. Do not write, replace
or remove it or change the active data while serving. An unsupported build,
a missing completion record, a wrong format, a WAL, shared memory or journal
sidecar, or mismatched active group names or watermarks prevents startup.
These checks do not replace offline verification of all rows and indexes.

In this mode dreaderd disables posting and incoming feeds. If the readerdef
allows only posting or incoming feeds, dreaderd returns 502 before the client
can log in. For clients that should read, set `read yes` or require a login.
Overview comes from the snapshot, including the original numbers and holes.
The current read-age limit can hide more rows as time passes. Body retrieval
still needs the normal spool service. To roll back, stop the reader and
restore the legacy setting and matching native files before restarting.

For the reader parity test, also build `dbin/ovlegacy-test` and set
`E2E_SQLITE_READER=1` alongside `DIABLO_OVERVIEW_TOOL` for
`TestOfflineOverviewSQLite`.
