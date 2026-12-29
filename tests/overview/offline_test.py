#!/usr/bin/env python3
"""Test the SQLite page boundary with two connections."""

from contextlib import closing
import errno
import os
from io import BytesIO
from itertools import islice
from pathlib import Path
import sqlite3
import stat
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "util"))
from doverstore import PAGE_SIZE, SCHEMA, convert, sqlite_rows


class PublicationTest(unittest.TestCase):
    def test_sync_before_publication(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            target = root / "overview.sqlite"
            args = SimpleNamespace(as_of=123, database=target, group_root=root / "group")
            for fail, what in ((1, "the file"), (2, "its scratch directory")):
                seen = []

                def sync(fd):
                    self.assertFalse(target.exists())
                    seen.append(stat.S_IFMT(os.fstat(fd).st_mode))
                    if len(seen) == fail:
                        raise OSError(errno.EIO, "sync failed")

                with patch("doverstore.native_stream", return_value=closing(BytesIO(b"Z\n"))), \
                     patch("doverstore.os.fsync", side_effect=sync):
                    with self.assertRaisesRegex(OSError, rf"no snapshot published at .*overview\.sqlite\. "
                                                         rf"Could not sync {what}: sync failed"):
                        convert(args)
                self.assertEqual(seen, [stat.S_IFREG, stat.S_IFDIR][:fail])
                self.assertEqual(list(root.iterdir()), [])

    def test_directory_sync_failure_reports_published_snapshot(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            target = root / "overview.sqlite"
            args = SimpleNamespace(as_of=123, database=target, group_root=root / "group")
            with patch("doverstore.native_stream", return_value=closing(BytesIO(b"Z\n"))), \
                 patch("doverstore.os.fsync", side_effect=[None, None, OSError(errno.EIO, "directory sync error")]):
                with self.assertRaisesRegex(OSError, r"snapshot published at .*overview\.sqlite.*sync"):
                    convert(args)
            with closing(sqlite3.connect(target.as_uri() + "?mode=ro", uri=True)) as database:
                self.assertEqual(database.execute("SELECT as_of FROM snapshot").fetchone(), (123,))
            with self.assertRaises(FileExistsError):
                convert(args)


class KeysetTest(unittest.TestCase):
    def test_cancel_and_expire_between_pages(self):
        with tempfile.TemporaryDirectory() as scratch:
            path = Path(scratch) / "overview.sqlite"
            with closing(sqlite3.connect(path)) as writer:
                self.assertEqual(writer.execute("PRAGMA journal_mode=WAL").fetchone(), ("wal",))
                writer.executescript(SCHEMA)
                with writer:
                    writer.execute("INSERT INTO newsgroup VALUES (1, 'fixture.test', 1, 130, 1, 0)")
                    writer.execute("INSERT INTO article VALUES (1, zeroblob(32), NULL, ?)", (b"header",))
                    writer.executemany(
                        "INSERT INTO membership VALUES (1, ?, 1, 1, 100, 2)",
                        ((n,) for n in range(1, 131) if n not in (12, 66)),
                    )
                with closing(sqlite3.connect(path, isolation_level=None)) as reader:
                    rows = sqlite_rows(reader, 1, 1, 130)
                    # Fetch and hold part of one page while another connection writes.
                    self.assertEqual(next(rows)[0], 1)
                    with writer:
                        writer.execute("DELETE FROM membership WHERE number IN (2, 67, 70)")
                        writer.executemany(
                            "INSERT INTO membership VALUES (1, ?, 1, 1, 100, 2)",
                            [(12,), (66,), (131,)],
                        )
                    self.assertEqual(writer.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone(), (0, 0, 0))
                    self.assertEqual(
                        [row[0] for row in islice(rows, PAGE_SIZE - 1)],
                        [n for n in range(2, 66) if n != 12],
                    )
                    self.assertEqual([row[0] for row in rows], [n for n in range(66, 131) if n not in (67, 70)])


if __name__ == "__main__":
    unittest.main()
