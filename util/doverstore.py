#!/usr/bin/env python3
"""Convert and verify closed native overview snapshots."""

import argparse
from contextlib import closing, contextmanager
import hashlib
from itertools import zip_longest
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile
import time


APPLICATION_ID = int.from_bytes(b"DOVS", "big")
VERSION = 1
PAGE_SIZE = 64
MAX_NUMBER = (1 << 63) - 1
EXPORTER = Path(__file__).resolve().parents[1] / "dbin" / "doverstore-export"
MESSAGE_ID = re.compile(rb"[ \t\r\n]*(<[^<> \t\r\n]*>)(?=[ \t\r\n]|$)")

SCHEMA = f"""
PRAGMA application_id = {APPLICATION_ID};
PRAGMA user_version = {VERSION};
CREATE TABLE snapshot (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    as_of INTEGER NOT NULL CHECK (as_of >= 0)
);
CREATE TABLE newsgroup (
    id INTEGER PRIMARY KEY,
    name BLOB NOT NULL UNIQUE,
    low INTEGER NOT NULL CHECK (low >= 0),
    high INTEGER NOT NULL CHECK (high >= 0),
    first INTEGER NOT NULL CHECK (first >= 0),
    iteration INTEGER NOT NULL CHECK (iteration >= 0)
);
CREATE TABLE article (
    id INTEGER PRIMARY KEY,
    digest BLOB NOT NULL UNIQUE CHECK (length(digest) = 32),
    message_id BLOB,
    header BLOB NOT NULL CHECK (length(header) > 0)
);
CREATE INDEX article_by_message_id ON article (message_id);
CREATE TABLE membership (
    group_id INTEGER NOT NULL REFERENCES newsgroup (id),
    number INTEGER NOT NULL CHECK (number >= 1),
    article_id INTEGER NOT NULL REFERENCES article (id),
    received INTEGER NOT NULL,
    article_size INTEGER NOT NULL,
    lines INTEGER NOT NULL,
    PRIMARY KEY (group_id, number)
) WITHOUT ROWID;
CREATE INDEX membership_by_article ON membership (article_id, group_id, number);
"""


def frame(stream):
    line = stream.readline(1024)
    if not line.endswith(b"\n"):
        raise ValueError("incomplete native export frame")
    return line[:-1].split(b"\t")


def native_rows(stream):
    while (fields := frame(stream)) != [b"E"]:
        if len(fields) != 6 or fields[0] != b"R":
            raise ValueError("invalid native overview row")
        number, received, article_size, lines, size = map(int, fields[1:])
        if not 0 < size <= 1024 * 1024:
            raise ValueError("invalid native overview payload length")
        payload = stream.read(size)
        if len(payload) != size:
            raise ValueError("truncated native overview payload")
        yield number, received, article_size, lines, payload


def native_groups(stream):
    while (fields := frame(stream)) != [b"Z"]:
        if len(fields) != 6 or fields[0] != b"G":
            raise ValueError("invalid native overview group")
        yield (fields[1], *map(int, fields[2:])), native_rows(stream)
    if stream.read(1):
        raise ValueError("trailing bytes in native overview export")


@contextmanager
def native_stream(args, as_of):
    command = [args.exporter, args.active, args.group_root, args.expire_ctl,
               args.layout, args.hash, str(as_of)]
    if args.allow_missing_indexes:
        command.append("--allow-missing-indexes")
    with subprocess.Popen(command, stdout=subprocess.PIPE) as process:
        try:
            yield process.stdout
        except BaseException:
            process.terminate()
            raise
        if process.wait():
            raise ValueError("native overview export failed")


def stored_message_id(header):
    # The last Message-ID field supplies the legacy overview index key.
    value = []
    in_field = False
    for line in header.split(b"\n"):
        if line in (b"", b"\r"):
            break
        if line.startswith((b" ", b"\t")):
            if in_field:
                value.append(line)
            continue
        name, _, field = line.partition(b":")
        in_field = name.lower() == b"message-id"
        if in_field:
            value = [field]
    match = MESSAGE_ID.match(b"\n".join(value))
    return match[1] if match else None


def store_article(database, header):
    digest = hashlib.sha256(header).digest()
    cursor = database.execute(
        "INSERT INTO article (digest, message_id, header) VALUES (?, ?, ?) "
        "ON CONFLICT (digest) DO NOTHING",
        (digest, stored_message_id(header), header),
    )
    if cursor.rowcount == 1:
        return cursor.lastrowid
    article_id, existing = database.execute(
        "SELECT id, header FROM article WHERE digest = ?", (digest,)
    ).fetchone()
    if existing != header:
        raise ValueError("different overview headers have the same SHA-256")
    return article_id


def check_destination(target):
    for suffix in ("", "-wal", "-shm", "-journal"):
        path = target.with_name(target.name + suffix)
        if os.path.lexists(path):
            raise FileExistsError(f"destination file already exists: {path}")


def convert(args):
    as_of = int(time.time()) if args.as_of is None else args.as_of
    if not 0 <= as_of <= MAX_NUMBER:
        raise ValueError("invalid as-of time")
    target = args.database.parent.resolve() / args.database.name
    if target.is_relative_to(args.group_root.resolve()):
        raise ValueError("put the SQLite file outside the native group tree")
    check_destination(target)
    groups = rows = 0
    with tempfile.TemporaryDirectory(prefix=".doverstore-", dir=target.parent) as scratch:
        temporary = Path(scratch) / "overview.sqlite"
        temporary.touch(mode=0o600, exist_ok=False)
        with closing(sqlite3.connect(temporary)) as database:
            if database.execute("PRAGMA journal_mode=WAL").fetchone() != ("wal",):
                raise ValueError("could not enable SQLite WAL")
            # Only checkpoints need a sync while the WAL is private. Keep
            # per-group transactions even when the spool is very large.
            database.execute("PRAGMA synchronous=NORMAL")
            database.execute("PRAGMA foreign_keys=ON")
            database.executescript(SCHEMA)
            with native_stream(args, as_of) as stream:
                for group, membership in native_groups(stream):
                    with database:
                        group_id = database.execute(
                            "INSERT INTO newsgroup (name, low, high, first, iteration) "
                            "VALUES (?, ?, ?, ?, ?)", group
                        ).lastrowid
                        for number, received, size, lines, header in membership:
                            article_id = store_article(database, header)
                            database.execute(
                                "INSERT INTO membership VALUES (?, ?, ?, ?, ?, ?)",
                                (group_id, number, article_id, received, size, lines),
                            )
                            rows += 1
                    groups += 1
            with database:
                database.execute("INSERT INTO snapshot VALUES (1, ?)", (as_of,))
            if database.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone() != (0, 0, 0):
                raise ValueError("could not checkpoint finished SQLite snapshot")
            if database.execute("PRAGMA journal_mode=DELETE").fetchone() != ("delete",):
                raise ValueError("could not close SQLite snapshot in rollback journal mode")
        # Sync the closed, checkpointed file and its directory before making
        # the snapshot visible. Then persist the new link in the parent.
        for what, path, flags in (("the file", temporary, os.O_RDWR),
                                  ("its scratch directory", scratch, os.O_RDONLY | os.O_DIRECTORY)):
            descriptor = os.open(path, flags)
            try:
                os.fsync(descriptor)
            except OSError as error:
                raise OSError(error.errno,
                              f"no snapshot published at {target}. Could not sync {what}: "
                              f"{error.strerror}") from error
            finally:
                os.close(descriptor)
        check_destination(target)
        directory = os.open(target.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.link(temporary, target.name, dst_dir_fd=directory)
            try:
                os.fsync(directory)
            except OSError as error:
                raise OSError(error.errno,
                              f"snapshot published at {target}. Could not sync its parent directory: "
                              f"{error.strerror}") from error
        finally:
            os.close(directory)
    print(f"converted {groups} groups and {rows} rows")


def read_page(database, group_id, after, last):
    """Copy one page and close its statement before returning any bytes."""
    with closing(database.execute(
        "SELECT m.number, m.received, m.article_size, m.lines, a.header, a.message_id, a.digest "
        "FROM membership AS m JOIN article AS a ON a.id = m.article_id "
        "WHERE m.group_id = ? AND m.number > ? AND m.number <= ? "
        "ORDER BY m.number LIMIT ?",
        (group_id, after, last, PAGE_SIZE),
    )) as cursor:
        return cursor.fetchall()


def sqlite_rows(database, group_id, first, last):
    after = first - 1
    while after < last:
        page = read_page(database, group_id, after, last)
        yield from page
        if len(page) < PAGE_SIZE:
            break
        after = page[-1][0]


def verify(args):
    path = args.database.resolve()
    uri = path.as_uri() + "?mode=ro"
    if not any(os.path.lexists(path.with_name(path.name + suffix)) for suffix in ("-wal", "-journal")):
        # A closed snapshot has no journal to replay. This also permits
        # archives published in WAL mode by earlier versions of the converter.
        uri += "&immutable=1"
    groups = rows = 0
    with closing(sqlite3.connect(uri, uri=True, isolation_level=None)) as database:
        app_id = database.execute("PRAGMA application_id").fetchone()
        version = database.execute("PRAGMA user_version").fetchone()
        if app_id != (APPLICATION_ID,) or version != (VERSION,):
            raise ValueError("unsupported SQLite overview format")
        snapshot = database.execute("SELECT as_of FROM snapshot WHERE id = 1").fetchone()
        if snapshot is None:
            raise ValueError("incomplete SQLite overview snapshot")
        if database.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
            raise ValueError("SQLite integrity check failed")
        indexes = {
            "article_by_message_id": ("article", ("message_id",)),
            "membership_by_article": ("membership", ("article_id", "group_id", "number")),
        }
        for name, (table, columns) in indexes.items():
            full_index = any(row[1] == name and not row[4]
                             for row in database.execute(f"PRAGMA index_list({table})"))
            found = tuple((row[2], row[4]) for row in database.execute(f"PRAGMA index_xinfo({name})") if row[5])
            if not full_index or found != tuple((column, "BINARY") for column in columns):
                raise ValueError(f"missing or incompatible SQLite overview index {name}")
        if database.execute("PRAGMA foreign_key_check").fetchone() is not None:
            raise ValueError("SQLite overview contains broken references")
        with native_stream(args, snapshot[0]) as stream:
            for (name, *bounds), native in native_groups(stream):
                group = database.execute(
                    "SELECT id, low, high, first, iteration FROM newsgroup WHERE name = ?",
                    (name,),
                ).fetchone()
                if group is None or list(group[1:]) != bounds:
                    raise ValueError(f"{name!r}: group missing or bounds differ")
                # Compare all stored numbers so a row inserted into a hole, or
                # outside the group's active bounds, is also a mismatch.
                for expected, found in zip_longest(native, sqlite_rows(database, group[0], 1, MAX_NUMBER)):
                    if expected is None or found is None or expected != found[:5]:
                        want = expected[0] if expected else None
                        got = found[0] if found else None
                        raise ValueError(f"{name!r}: row mismatch at native {want}, SQLite {got}")
                    header, message_id, digest = found[4:]
                    if message_id != stored_message_id(header) or digest != hashlib.sha256(header).digest():
                        raise ValueError(f"{name!r}: article index differs for row {found[0]}")
                    rows += 1
                groups += 1
        if database.execute("SELECT COUNT(*) FROM newsgroup").fetchone() != (groups,):
            raise ValueError("SQLite overview has extra groups")
        if database.execute(
            "SELECT 1 FROM article AS a WHERE NOT EXISTS "
            "(SELECT 1 FROM membership WHERE article_id = a.id) LIMIT 1"
        ).fetchone() is not None:
            raise ValueError("SQLite overview has an unreferenced article")
    print(f"verified {groups} groups and {rows} rows")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in ("convert", "verify"):
        sub = commands.add_parser(command)
        sub.add_argument("--active", required=True, type=Path)
        sub.add_argument("--group-root", required=True, type=Path)
        sub.add_argument("--expire-ctl", required=True, type=Path)
        sub.add_argument("--layout", required=True)
        sub.add_argument("--hash", default="crc", choices=("crc", "prime"))
        sub.add_argument("--exporter", default=EXPORTER, type=Path)
        sub.add_argument("--allow-missing-indexes", action="store_true",
                         help="allow nonempty active ranges with no overview index")
        sub.add_argument("database", type=Path)
        if command == "convert":
            sub.add_argument("--as-of", type=int, help="Unix timestamp for the legacy read age limit")
    args = parser.parse_args()
    try:
        (convert if args.command == "convert" else verify)(args)
    except (OSError, ValueError, sqlite3.Error) as error:
        parser.exit(1, f"doverstore: {error}\n")


if __name__ == "__main__":
    main()
