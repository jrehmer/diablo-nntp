#!/usr/bin/env python3
"""DOVS live writer, including a real dropped response and process restart."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager, ExitStack
import struct
import time
import ast
import hashlib
import os
import signal
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import unittest
import zlib

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "util"))
import doverstore as store
root = Path(__file__).resolve().parents[2]
writer = root / "dbin" / "doverwriter"
driver = root / "obj" / "writer-test"
frame = struct.Struct("!4sQQI")
RECEIPTS = "SELECT count(*) FROM article WHERE length(request)=32"


def read_header(path, group_id, number):
    with closing(sqlite3.connect(path)) as db:
        row = db.execute("SELECT s.header FROM membership m LEFT JOIN staging s ON s.article_id=m.article_id "
                         "WHERE m.group_id=? AND m.number=?", (group_id, number)).fetchone()
        if not row:
            return None
        if row[0] is not None:
            return row[0]
    with closing(sqlite3.connect(str(path) + ".blocks")) as bdb:
        blk = bdb.execute("SELECT last_num,data FROM block WHERE group_id=? AND first_num<=? "
                          "ORDER BY first_num DESC LIMIT 1", (group_id, number)).fetchone()
        if not blk or blk[0] < number:
            return None
        raw = zlib.decompress(blk[1][4:])
        off = 0
        while off + 12 <= len(raw):
            n, l = struct.unpack("!QI", raw[off:off+12])
            if n == number:
                return raw[off+12:off+12+l]
            off += 12 + l
    return None


def article(mid=b"<one@test.invalid>", groups=(b"G0 a", b"G0 b"), extra=b""):
    fields = [b"F", b"120", b"4", mid, b"+news", *groups]
    return b"\0".join(fields) + b"\0\0Message-ID: " + mid + b"\r\n" + extra


class Live(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.snapshot = root / "snapshot"
        self.path = root / "live"
        with closing(sqlite3.connect(self.snapshot)) as db:
            db.executescript(store.SCHEMA)
            db.execute("INSERT INTO snapshot VALUES (1,0)")
            db.executemany("INSERT INTO newsgroup VALUES (?,?,1,0,1,0)", [(1, b"a"), (2, b"b")])
            db.commit()
        subprocess.run([writer, "init", self.snapshot, self.path], check=True, timeout=8)

    def invoke(self, mode, now, limit=256, offers=(), env=None, timeout=15):
        payload = b"".join(struct.pack("!I", len(o))+o for o in offers)
        return subprocess.run([driver, self.path, mode, str(now), str(limit)],
                              input=payload, capture_output=True, timeout=timeout, env=env)

    def commit(self, offers, now=None, mode="batch", cutoff=0, env=None):
        result = self.invoke(mode, int(time.time()) if now is None else now, cutoff, offers, env)
        if mode == "crash":
            self.assertEqual(result.returncode, -signal.SIGKILL)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        if mode == "full":
            self.assertIn(b"database or disk is full", result.stderr)
        self.assertEqual(len(result.stdout), len(offers))
        return [bytes([v]) for v in result.stdout]

    def expire(self, cutoff, limit=256, env=None):
        result = self.invoke("expire", cutoff, limit, env=env)
        self.assertEqual(result.returncode, 0, result.stderr)
        n, more = map(int, result.stdout.split())
        return n, bool(more)

    def blocked(self, limit=64*1024*1024):
        result = self.invoke("blocked", limit)
        self.assertEqual(result.returncode, 0, result.stderr)
        return bool(int(result.stdout))

    def test_owner_and_version(self):
        def refused(why, *args):
            result = subprocess.run([writer, *args], capture_output=True, timeout=6)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(why, result.stderr)
        refused(b"live must not exist", "init", self.snapshot, self.path)
        # a snapshot is no live store, and init that was killed leaves the blocks file alone
        old = self.path.with_name("old")
        for path in (old, Path(str(old) + ".blocks")):
            path.write_bytes(self.snapshot.read_bytes())
        refused(b"no complete DOVS 4 store", "serve", old, "--keep-all")
        old.unlink()
        refused(b"old.blocks must not exist", "init", self.snapshot, old)
        with self.server():
            refused(b"another writer", "serve", self.path, "--keep-all")
            self.assertEqual(self.request(b""), b"O")

    def test_atomic_batch(self):
        first = article()
        with closing(sqlite3.connect(self.path)) as db:
            conflict = article(b"<two@test.invalid>", (b"G0 a", b"G1 b"))
            high = article(b"<wide@test.invalid>", (b"G2199023255784 a",))
            self.assertEqual(self.commit([
                first, first, first + b"X: changed\r\n", conflict, b"F", high,
                article(b"<bad@test.invalid>", (b"G0 b", b"G0 unknown"))
            ]), [b"O", b"O", b"R", b"R", b"R", b"O", b"T"])
            self.assertEqual(db.execute("SELECT high FROM newsgroup ORDER BY id").fetchall(),
                             [(2199023255784,), (1,)])
            self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (3,))
            self.assertIn(b"Xref: news a:1 b:1\r\n", read_header(self.path, 1, 1))
            self.assertEqual(db.execute("PRAGMA foreign_key_check").fetchall(), [])

    def test_missing_cancel_uses_index(self):
        for start in range(0, 256, 16):
            batch = [article(b"<%d@test.invalid>" % i, (b"G0 a",))
                     for i in range(start, start + 16)]
            self.assertEqual(self.commit(batch), [b"O"] * len(batch))
        result = self.invoke("cancel-steps", 100)
        self.assertEqual(result.returncode, 0, result.stderr)
        # Allow variation in SQLite bytecode, but not a visit to every member.
        steps = int(result.stdout)
        self.assertGreater(steps, 0)
        self.assertLess(steps, 256)

    def test_cancel_races_and_partial_crosspost(self):
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(self.commit([article()]), [b"O"])
            def replace(spec):
                return article(b"<replace@test.invalid>", (b"G0 a", spec))
            target = b"<one@test.invalid>"
            stale = replace(b"C1 a " + b"0"*64 + b" " + target)
            missed = replace(b"Na " + target)
            self.assertEqual(self.commit([stale, missed]), [b"T", b"T"])
            self.assertEqual(db.execute("SELECT sum(high) FROM newsgroup").fetchone(), (2,))
            digest = db.execute("SELECT hex(digest) FROM article").fetchone()[0].encode()
            good = replace(b"C1 a " + digest + b" " + target)
            self.assertEqual(self.commit([good, good, article()]), [b"O", b"O", b"R"])
            self.assertEqual(db.execute("SELECT low,high,first FROM newsgroup ORDER BY id").fetchall(),
                             [(2, 2, 2), (1, 1, 1)])
            self.assertEqual(db.execute("SELECT group_id,number FROM membership ORDER BY group_id")
                             .fetchall(), [(1, 2), (2, 1)])
            early = article(b"<cancel@test.invalid>", (b"Na <later@test.invalid>",
                                                        b"P<later@test.invalid>"))
            self.assertEqual(self.commit([early, article(b"<later@test.invalid>")]),
                             [b"O", b"R"])
            self.assertEqual(db.execute("PRAGMA foreign_key_check").fetchall(), [])

    def test_empty_slave_bounds(self):
        with closing(sqlite3.connect(self.path)) as db:
            for i, n in enumerate((2199023255784, 3199023255784)):
                mid = b"<%d@test.invalid>" % i
                self.assertEqual(self.commit([article(mid, (b"G%d a" % n,))], 100), [b"O"])
                self.assertEqual(db.execute("SELECT low,high,first FROM newsgroup WHERE id=1")
                                 .fetchone(), (n, n, n))
                self.assertEqual(self.expire(101), (1, True))
                self.assertEqual(db.execute("SELECT low,high,first FROM newsgroup WHERE id=1")
                                 .fetchone(), (n + 1, n, n + 1))
            self.assertEqual(self.commit([article()], 102), [b"O"])
            self.assertEqual(db.execute("SELECT low,high,first FROM newsgroup WHERE id=1")
                             .fetchone(), (n + 1, n + 1, n + 1))

    def test_pinned_wal(self):
        self.assertEqual(self.invoke("policy", 1).returncode, 0)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(self.path)) as reader:
            reader.execute("BEGIN")
            reader.execute("SELECT count(*) FROM membership").fetchone()
            self.assertEqual(self.commit([article()]), [b"O"])
            self.assertTrue(self.blocked(1))
            self.assertFalse(self.blocked())
            reader.rollback()
            self.assertFalse(self.blocked(1))
            self.assertEqual(reader.execute("SELECT count(*) FROM membership").fetchone(), (2,))

    def test_wal_with_a_reader_in_a_statement(self):
        self.assertEqual(self.commit([article()]), [b"O"])
        with closing(sqlite3.connect(self.path, check_same_thread=False)) as reader:
            reader.execute("BEGIN")
            reader.execute("SELECT count(*) FROM membership").fetchone()
            self.assertEqual(self.commit([article(b"<two@test.invalid>")]), [b"O"])
            with ThreadPoolExecutor() as pool:      # it ends while the writer waits
                pool.submit(lambda: (time.sleep(.2), reader.rollback()))
                self.assertFalse(self.blocked(1))

    def test_expire_while_reading(self):
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(self.path)) as reader:
            self.assertEqual(self.commit([article()], 100), [b"O"])
            self.assertEqual(self.commit([article(b"<live@test.invalid>", (b"G0 a",))], 101), [b"O"])
            reader.execute("BEGIN")
            self.assertEqual(reader.execute("SELECT count(*) FROM membership").fetchone(), (3,))
            self.assertEqual(self.expire(100), (0, False))
            self.assertEqual(self.expire(101, 1), (1, True))
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (1,))
            self.assertEqual(self.expire(101), (0, False))
            self.assertEqual(reader.execute("SELECT count(*) FROM membership").fetchone(), (3,))
            reader.rollback()
            self.assertEqual(reader.execute("SELECT low,high,first FROM newsgroup ORDER BY id")
                             .fetchall(), [(2, 2, 2), (2, 1, 2)])
            self.assertEqual(reader.execute(RECEIPTS).fetchone(), (1,))
            self.assertEqual(self.commit([article()]), [b"O"])
            self.assertEqual(reader.execute("SELECT high FROM newsgroup ORDER BY id").fetchall(),
                             [(3,), (2,)])
            self.assertEqual(reader.execute("PRAGMA integrity_check").fetchall(), [("ok",)])
            self.assertEqual(reader.execute("PRAGMA foreign_key_check").fetchall(), [])

    def recovery_batch(self):
        # Large enough to force page allocation even with the smaller
        # records and all indexes already in the database.
        return [article(b"<small@test.invalid>"),
                article(b"<large@test.invalid>", extra=(b"X-Test: " + b"a"*800 + b"\r\n") * 500)]

    def check_recovery(self):
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT high FROM newsgroup ORDER BY id").fetchall(),
                             [(1,), (1,)])
            self.assertEqual(db.execute(RECEIPTS).fetchone(), (1,))
            self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (2,))
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (1,))
            for _ in range(2):
                self.assertEqual(self.commit(self.recovery_batch()), [b"O", b"O"])
            self.assertEqual(db.execute("SELECT high FROM newsgroup ORDER BY id").fetchall(),
                             [(3,), (3,)])
            self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (6,))
            self.assertEqual(db.execute(RECEIPTS).fetchone(), (3,))
            self.assertEqual(db.execute("PRAGMA integrity_check").fetchall(), [("ok",)])
            self.assertEqual(db.execute("PRAGMA foreign_key_check").fetchall(), [])

    def test_full_during_batch(self):
        self.assertEqual(self.commit([article()]), [b"O"])
        self.assertEqual(self.commit(self.recovery_batch(), mode="full"), [b"T", b"T"])
        self.check_recovery()

    def test_crash_before_commit(self):
        self.assertEqual(self.commit([article()]), [b"O"])
        self.commit(self.recovery_batch(), mode="crash")
        self.assertGreater(Path(str(self.path) + "-wal").stat().st_size, 32)
        self.check_recovery()

    def test_commit_failure(self):
        self.assertEqual(self.commit([article()], mode="deny"), [b"T"])
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT sum(high) FROM newsgroup").fetchone(), (0,))
            for table in ("membership", "lookup", "run", "article"):
                self.assertEqual(db.execute("SELECT count(*) FROM " + table).fetchone(), (0,))

    @contextmanager
    def server(self):
        proc = subprocess.Popen([writer, "serve", self.path, "--retention-days", "30"],
                                stdout=subprocess.PIPE)
        try:
            self.assertEqual(proc.stdout.readline(), b"READY DOVS 4 WAL FULL\n")
            yield proc
        finally:
            proc.terminate()
            proc.wait(timeout=8)
            proc.stdout.close()

    def request(self, body, lost=False, wrong=False):
        st = self.path.stat()
        prefix = frame.pack(b"DOW2", st.st_dev, st.st_ino + int(wrong), len(body))
        with socket.socket(socket.AF_UNIX) as client:
            client.settimeout(8)
            client.connect(str(self.path) + ".sock")
            client.sendall(prefix[:6])
            client.sendall(prefix[6:] + body)
            if not lost:
                return client.recv(1)

    def test_failed_rollback_is_a_failure(self):
        # The service manager starts the writer again only after a failure.
        proc = subprocess.Popen([driver, self.path, "serve-stuck", "0", "0"],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(proc.kill)
        self.assertEqual(proc.stdout.readline(), b"READY DOVS 4 WAL FULL\n")
        self.assertEqual(self.request(article()), b"T")
        err = proc.communicate(timeout=8)[1]
        self.assertEqual(proc.returncode, 1, err)
        self.assertIn(b"a rollback failed: not authorized", err)
        with self.server() as proc:
            self.assertEqual(self.request(article()), b"O")
        self.assertEqual(proc.returncode, 0)    # SIGTERM

    def test_protocol_limits(self):
        st = self.path.stat()
        with self.server():
            for n in (1024*1024+1, 0xffffffff):
                with socket.socket(socket.AF_UNIX) as client:
                    client.settimeout(8)
                    client.connect(str(self.path) + ".sock")
                    client.sendall(frame.pack(b"DOW2", st.st_dev, st.st_ino, n))
                    self.assertEqual(client.recv(1), b"T")
            for bad in (b"F\0", b"F\0\0", article(extra=b"\0"),
                        article(groups=(b"G1 a", b"G2 a")),
                        article(groups=(b"G9223372036854775808 a",)),
                        article(groups=(b"C1",)),
                        article(groups=tuple(b"G0 g%d" % i for i in range(4097))),
                        article(extra=b"X: " + b"a"*524288)):
                self.assertEqual(self.request(bad), b"R")
            line = b"X: " + b"z"*470000 + b"\r\n"
            self.assertEqual(self.request(article(extra=line)), b"O")
            with closing(sqlite3.connect(self.path)) as db:
                self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (2,))
                self.assertEqual(read_header(self.path, 1, 1),
                                 b"Message-ID: <one@test.invalid>\r\n"+line+b"Xref: news a:1 b:1\r\n")

    def test_ordered_vector(self):
        st = self.path.stat()
        def vector(items, suffix=b"", lost=False):
            body = b"".join(struct.pack("!I", len(x)) + x for x in items) + suffix
            with socket.socket(socket.AF_UNIX) as s:
                s.settimeout(8)
                s.connect(str(self.path) + ".sock")
                s.sendall(frame.pack(b"DOW3", st.st_dev, st.st_ino, len(body)))
                s.sendall(body[:3])
                s.sendall(body[3:])
                if not lost:
                    return s.makefile("rb").read()

        items = [article(b"<vec%d@test.invalid>" % i) for i in range(64)]
        with self.server(), closing(sqlite3.connect(self.path)) as db:
            for bad, suffix in [(items[:1], b""), (items, b"x"),
                                (items[:2], b"\0\0\0\0"), (items + items[:1], b"")]:
                self.assertEqual(vector(bad, suffix), b"T")
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (0,))
            self.assertEqual(vector([items[0], b"bad", items[1]]), b"ORO")
            unavailable = article(b"<missing@test.invalid>", (b"G0 unknown",))
            self.assertEqual(vector([items[2], unavailable, items[3]]), b"OTT")
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (3,))
            vector(items, lost=True)
            self.assertEqual(vector(items), b"O"*64)
        with self.server(), closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(vector(items), b"O"*64)
            self.assertEqual(db.execute(RECEIPTS).fetchone(), (64,))
            self.assertEqual(db.execute("SELECT number,message_id FROM membership m "
                                        "JOIN article a ON a.id=m.article_id WHERE group_id=1 "
                                        "ORDER BY number").fetchall(),
                             [(i+1, b"<vec%d@test.invalid>" % i) for i in range(64)])

    def test_backlog_shares_a_commit(self):
        # Stage a real burst while the process is parked. No timing guesses
        # about overlap between clients or how long a disk commit takes.
        st = self.path.stat()
        with self.server() as proc, ExitStack() as stack:
            proc.send_signal(signal.SIGSTOP)
            clients = []
            try:
                _, status = os.waitpid(proc.pid, os.WUNTRACED)
                self.assertTrue(os.WIFSTOPPED(status))
                unavailable = article(b"<missing@test.invalid>", (b"G0 unknown",))
                for i in range(33):     # ordered feeds of 32, and single offers in between
                    items = [article(b"<burst%d.%d@test.invalid>" % (i, k)) for k in range(1 if i % 4 else 32)]
                    if i == 8:          # stops this feed only
                        items[16] = unavailable
                    body = items[0] if i % 4 else b"".join(struct.pack("!I", len(x)) + x for x in items)
                    client = stack.enter_context(socket.socket(socket.AF_UNIX))
                    clients.append((client, b"O"*16 + b"T"*16 if i == 8 else b"O"*len(items)))
                    client.settimeout(8)
                    client.connect(str(self.path) + ".sock")
                    client.sendall(frame.pack(b"DOW2" if i % 4 else b"DOW3", st.st_dev, st.st_ino, len(body)) + body)
            finally:
                proc.send_signal(signal.SIGCONT)
            for client, answer in clients:
                self.assertEqual(client.makefile("rb").read(), answer)
            proc.terminate()
            self.assertEqual(proc.wait(timeout=8), 0)
            totals = ast.literal_eval(proc.stdout.read().decode().splitlines()[-1].split(" ", 1)[1])
            accepted = sum(answer.count(b"O") for _, answer in clients)
            self.assertEqual((totals["accepted"], totals["batches"]), (accepted, 1))
            with closing(sqlite3.connect(self.path.as_uri() + "?mode=ro", uri=True)) as db:
                rows = db.execute("SELECT message_id FROM membership m JOIN article a ON a.id=m.article_id "
                                  "WHERE group_id=1 ORDER BY number").fetchall()
                self.assertEqual(len(rows), accepted)
                for i in range(0, 33, 4):   # each feed in its own order
                    mine = [r[0] for r in rows if r[0].startswith(b"<burst%d." % i)]
                    self.assertEqual(mine, [b"<burst%d.%d@test.invalid>" % (i, k) for k in range(len(mine))])

    def test_expiry_in_the_feed_s_commit(self):
        ids = [b"<%d@test.invalid>" % i for i in range(8)]
        self.assertEqual(self.commit([article(i) for i in ids[:5]], 100), [b"O"] * 5)
        with closing(sqlite3.connect(self.path)) as db:
            left = []
            for i in ids[5:]:           # two old ones go with each new one
                self.assertEqual(self.commit([article(i)], 200, cutoff=101), [b"O"])
                left.append(db.execute("SELECT count(*),min(received) FROM article").fetchone())
            self.assertEqual(left, [(4, 100), (3, 100), (3, 200)])
            self.assertEqual(db.execute("SELECT low,high,first FROM newsgroup").fetchall(), [(6, 8, 6)] * 2)
            # A refused batch takes its old articles back too.
            self.assertEqual(self.commit([article(b"<new@test.invalid>")], 300, "deny", cutoff=201), [b"T"])
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (3,))
            self.assertEqual(db.execute("PRAGMA foreign_key_check").fetchall(), [])

    def test_runs(self):
        # Runs of one article: 16 become one of 16, then of 256 and 4096.
        env = dict(os.environ, RUN_BITS="0")
        ids = [b"<%d@test.invalid>" % i for i in range(9000)]
        with closing(sqlite3.connect(self.path)) as db:
            def state():
                self.assertEqual(db.execute("SELECT count(*) FROM (SELECT article FROM lookup GROUP BY article "
                    "HAVING count(*)>1)").fetchone(), (0,))
                self.assertEqual(db.execute("SELECT count(*) FROM article WHERE id NOT IN (SELECT article "
                    "FROM lookup JOIN run ON run.id=run)").fetchone(), (0,))
                self.assertEqual(db.execute("SELECT count(*) FROM lookup WHERE run NOT IN "
                    "(SELECT id FROM run)").fetchone(), (0,))
                return dict(db.execute("SELECT 3-(id&3),count(*) FROM run GROUP BY 1").fetchall())
            levels = set()
            for n in range(0, 9000, 100):
                # The last 3840 are known at least, and one with another text is refused.
                offers = [article(i, (b"G0 a",)) for i in ids[max(0, n-3800):max(0, n-3700)] + ids[n:n+100]]
                offers += [article(ids[n], (b"G0 b",))]
                self.assertEqual(self.commit(offers, 1000 + n, env=env), [b"O"] * (len(offers)-1) + [b"R"])
                runs = state()
                levels.update(runs)
                self.assertLess(sum(runs.values()), 700)
            self.assertEqual(db.execute("SELECT count(*),max(number) FROM membership").fetchone(), (9000, 9000))
            self.assertEqual(levels, {0, 1, 2, 3})
            # An old article's key goes with its run.
            self.assertEqual(self.commit([article(b"<new@test.invalid>")], 20000, cutoff=7000, env=env), [b"O"])
            for _ in range(120):
                result = self.invoke("expire", 7000, 128, env=env)
                self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(db.execute("SELECT count(*),min(number) FROM membership WHERE group_id=1").fetchone(),
                             (3001, 6001))
            state()
            self.assertEqual(db.execute("SELECT count(*) FROM lookup WHERE article<4096").fetchone(), (0,))
            self.assertEqual(db.execute("PRAGMA integrity_check").fetchall(), [("ok",)])

    def test_check_after_a_failed_commit(self):
        # It fails behind the end of a part of 256, and the articles before it stay known.
        offers = [article(b"<%d@test.invalid>" % i) for i in range(400)]
        self.assertEqual(self.commit(offers, mode="again", env=dict(os.environ, RUN_BITS="0")), [b"O"] * 400)
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*),max(id) FROM article").fetchone(), (400, 399))

    def test_restart_after_a_clock_that_was_ahead(self):
        env = dict(os.environ, RUN_BITS="0")
        ahead = [article(b"<ahead%d@test.invalid>" % i) for i in range(40)]
        later = [article(b"<later%d@test.invalid>" % i) for i in range(600)]
        self.assertEqual(self.commit(ahead, 9000, env=env), [b"O"] * 40)
        self.assertEqual(self.commit(later, 1000, env=env), [b"O"] * 600)
        # The later ones go first. Each call of the driver is a restart.
        self.assertEqual(self.invoke("expire", 2000, 1000, env=env).stdout.split()[0], b"600")
        for _ in range(2):      # new, then known
            self.assertEqual(set(self.commit(later, 3000, env=env)), {b"O"})
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (640,))
            self.assertEqual(db.execute("SELECT count(*) FROM article WHERE id NOT IN "
                "(SELECT article FROM lookup JOIN run ON run.id=run)").fetchone(), (0,))
            # Dead runs go although older articles stay, and more is set until then.
            for _ in range(3000):
                if self.invoke("expire", 4000, 256, env=env).stdout.split()[1] == b"0":
                    break
            self.assertEqual(db.execute("SELECT count(*) FROM article").fetchone(), (40,))
            self.assertEqual(db.execute("SELECT count(*) FROM lookup WHERE article>255").fetchone(), (0,))

    def test_converted_articles(self):
        old = [(i, b"<old%d@test.invalid>" % i) for i in (1, 2, 3)]
        with closing(sqlite3.connect(self.snapshot)) as db:
            db.executemany("INSERT INTO article VALUES (?,?,?,?)", [
                (i, hashlib.sha256(m).digest(), m, b"Message-ID: " + m + b"\r\n") for i, m in old])
            db.executemany("INSERT INTO membership VALUES (?,?,?,?,120,4)", [
                (1, 1, 1, 50), (1, 2, 2, 60), (2, 1, 2, 60), (2, 2, 3, 70)])
            db.execute("UPDATE newsgroup SET high=2")
            db.execute("UPDATE snapshot SET as_of=1000")
            db.commit()
        self.path = self.path.with_name("converted")
        subprocess.run([writer, "init", self.snapshot, self.path], check=True, timeout=8)
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT id,message_id,received,length(request) FROM article").fetchall(),
                             [(i-4, m, 40+10*i, 0) for i, m in old])
            again = [article(m, (b"G0 a",)) for _, m in old]
            # For two days the feed may offer the last ones again.
            self.assertEqual(self.commit(again, 1000 + 2*86400 - 1), [b"R"] * 3)
            self.assertEqual(self.commit([article()], 1000), [b"O"])
            self.assertEqual(db.execute("SELECT high FROM newsgroup").fetchall(), [(3,), (3,)])
            digest = db.execute("SELECT hex(digest) FROM article WHERE id=-2").fetchone()[0].encode()
            self.assertEqual(self.commit([article(b"<c@test.invalid>", (b"C2 a " + digest + b" " + old[1][1],))]), [b"O"])
            self.assertEqual(db.execute("SELECT group_id FROM membership WHERE article_id=-2").fetchall(), [(2,)])
            self.assertEqual(self.expire(71), (3, True))
            self.assertEqual(self.expire(71), (0, True))
            self.assertEqual(self.expire(71), (0, False))
            self.assertEqual(db.execute("SELECT id FROM run").fetchall(), [(3,)])
            self.assertEqual(db.execute("SELECT low,first FROM newsgroup").fetchall(), [(3, 3)] * 2)

    def test_lost_reply_and_recovery(self):
        with self.server() as proc:
            self.assertEqual(self.request(b"", wrong=True), b"T")
            self.request(article(), lost=True)
            with closing(sqlite3.connect(self.path.as_uri() + "?mode=ro", uri=True)) as reader:
                for _ in range(50):
                    if reader.execute("SELECT count(*) FROM membership").fetchone() == (2,):
                        break
                    self.request(b"")
                else:
                    self.fail("commit not visible before crash")
            proc.kill()
            proc.wait(timeout=8)
        with self.server():
            with ThreadPoolExecutor(max_workers=8) as pool:
                results = list(pool.map(self.request, [article()] * 32))
            self.assertEqual(results, [b"O"] * 32)
            with closing(sqlite3.connect(self.path.as_uri() + "?mode=ro", uri=True)) as db:
                self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (2,))
                self.assertEqual(db.execute("SELECT sum(high) FROM newsgroup").fetchone(), (2,))
                self.assertEqual(db.execute("PRAGMA integrity_check").fetchone(), ("ok",))

    def test_pack_partial_and_crashes(self):
        # Pack partial blocks, append to them, verify crosspost staging cleanup,
        # and survive SIGKILL at both pack-mid and exp-mid between the two files.
        first = [article(b"<p%d@test.invalid>" % i) for i in range(5)]
        self.assertEqual(self.commit(first, 1000), [b"O"] * 5)
        self.assertEqual(self.invoke("pack", 1000).returncode, 0)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(db.execute("SELECT count(*) FROM staging").fetchone(), (0,))
            self.assertEqual(bdb.execute("SELECT group_id,first_num,last_num FROM block ORDER BY group_id").fetchall(),
                             [(1, 1, 5), (2, 1, 5)])
        # Append 5 more within BLOCK_SPAN: partial block grows in place (same first_num).
        second = [article(b"<q%d@test.invalid>" % i) for i in range(5)]
        self.assertEqual(self.commit(second, 1100), [b"O"] * 5)
        # Kill right between blocks.db commit and live.db commit (pack-mid).
        res = self.invoke("pack-crash", 1100)
        self.assertEqual(res.returncode, -signal.SIGKILL)
        # Restart reconciles pack_gen and packs cleanly without losing or duplicating rows.
        self.assertEqual(self.invoke("pack", 1100).returncode, 0)
        for num in range(1, 11):
            self.assertIn(b"Xref: news a:%d b:%d\r\n" % (num, num), read_header(self.path, 1, num))
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT group_id,first_num,last_num FROM block ORDER BY group_id").fetchall(),
                             [(1, 1, 10), (2, 1, 10)])
        # Kill right between live.db expiry commit and blocks.db purge commit (exp-mid).
        res = self.invoke("exp-crash", 2000, 256)
        self.assertEqual(res.returncode, -signal.SIGKILL)
        # Restart purges the expired blocks and restores matching exp_gen.
        while self.expire(2000)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT count(*) FROM block").fetchone(), (0,))
            self.assertEqual(db.execute("SELECT pack_gen,exp_gen FROM snapshot").fetchone(),
                             bdb.execute("SELECT pack_gen,exp_gen FROM meta").fetchone())
            self.assertEqual(db.execute("PRAGMA integrity_check").fetchone(), ("ok",))
            self.assertEqual(bdb.execute("PRAGMA integrity_check").fetchone(), ("ok",))

    def test_full_in_blocks_only(self):
        # Disk full in .blocks fails packing cleanly while live.db keeps accepting into staging.
        for g in (b"G0 a", b"G0 b"):
            offers = []
            for i in range(120):
                # Two 55+ KiB incompressible blocks exceed a single 64 KiB page and force allocation.
                blob = b"".join(hashlib.sha512(b"%s:%d:%d" % (g, i, k)).hexdigest().encode() for k in range(10))
                offers.append(article(b"<fb%s-%d@test.invalid>" % (g[-1:], i), (g,), extra=b"X-Pad: " + blob + b"\r\n"))
            self.assertEqual(self.commit(offers, 1000), [b"O"] * 120)
        res = self.invoke("full-blocks", 1000)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(int(res.stdout), -1)
        # live.db still accepts new offers and all headers remain readable from staging.
        self.assertEqual(self.commit([article(b"<after@test.invalid>", (b"G0 a",))], 1001), [b"O"])
        self.assertIn(b"<fba-0@test.invalid>", read_header(self.path, 1, 1))
        self.assertIn(b"<after@test.invalid>", read_header(self.path, 1, 121))
        # Once disk space returns, packing succeeds cleanly.
        self.assertEqual(self.invoke("pack", 1001).returncode, 0)
        self.assertIn(b"<fba-0@test.invalid>", read_header(self.path, 1, 1))

    def test_pairing_mismatch_refused(self):
        bpath = Path(str(self.path) + ".blocks")
        saved = bpath.read_bytes()
        # Missing .blocks refused
        bpath.unlink()
        self.assertNotEqual(subprocess.run([writer, "serve", self.path, "--keep-all"],
                                           capture_output=True, timeout=6).returncode, 0)
        bpath.write_bytes(saved)
        # Different-time .blocks (pack_gen behind by 1) refused
        with closing(sqlite3.connect(self.path)) as db:
            db.execute("UPDATE snapshot SET pack_gen=5")
            db.commit()
        self.assertNotEqual(subprocess.run([writer, "serve", self.path, "--keep-all"],
                                           capture_output=True, timeout=6).returncode, 0)
        # Different-time .blocks (exp_gen ahead by 1) refused
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(bpath)) as bdb:
            db.execute("UPDATE snapshot SET pack_gen=0,exp_gen=1")
            bdb.execute("UPDATE meta SET exp_gen=2")
            db.commit(); bdb.commit()
        self.assertNotEqual(subprocess.run([writer, "serve", self.path, "--keep-all"],
                                           capture_output=True, timeout=6).returncode, 0)
        # Token mismatch (another init) refused
        with closing(sqlite3.connect(bpath)) as bdb:
            bdb.execute("UPDATE meta SET exp_gen=1,token=zeroblob(16)")
            bdb.commit()
        self.assertNotEqual(subprocess.run([writer, "serve", self.path, "--keep-all"],
                                           capture_output=True, timeout=6).returncode, 0)

    def test_old_range_read_count(self):
        # Interleave 100 articles of group a with 900 articles of group b (10x scatter).
        # Headers in the order they came need more than 100 page reads for 100 of group a,
        # packed blocks 1-2 blocks (<= 15 VFS reads total).
        pad = b"Subject: " + b"x" * 1000 + b"\r\n"
        for batch in range(10):
            offers = []
            for j in range(100):
                idx = batch * 100 + j
                g = (b"G0 a",) if j % 10 == 0 else (b"G0 b",)
                offers.append(article(b"<rc%d@test.invalid>" % idx, g, extra=pad))
            self.assertEqual(self.commit(offers, 1000 + batch), [b"O"] * 100)
        self.assertEqual(self.invoke("pack", 1010).returncode, 0)
        res = self.invoke("read-count", 0, 100)
        self.assertEqual(res.returncode, 0, res.stderr)
        reads = int(res.stdout)
        self.assertGreater(reads, 0)
        self.assertLessEqual(reads, 15)

    def test_per_group_expiry_crosspost_and_crash(self):
        # 3-day and 10-year groups with a crosspost between them, default fallback,
        # startup refusal naming the longest pattern, 'a' log notice, and exp-mid crash.
        root = self.path.parent
        snap = root / "pg-snap"
        self.path = root / "pg-live"
        with closing(sqlite3.connect(snap)) as db:
            db.executescript(store.SCHEMA)
            db.execute("INSERT INTO snapshot VALUES (1,0)")
            db.executemany("INSERT INTO newsgroup VALUES (?,?,1,0,1,0)",
                           [(1, b"short.a"), (2, b"long.b"), (3, b"def.c")])
            db.commit()
        subprocess.run([writer, "init", snap, self.path], check=True, timeout=8)
        ctl = root / "dexpire.ctl"
        ctl.write_text("# test policy\nshort.*:x3:a100\nlong.b:x3650\n")
        # Retention shorter than longest x is refused and names the group pattern.
        bad = subprocess.run([writer, "serve", self.path, "--retention-days", "30", "--expire-ctl", ctl],
                             capture_output=True, text=True, timeout=6)
        self.assertNotEqual(bad.returncode, 0)
        self.assertIn("long.b", bad.stderr)
        # Valid retention starts and plainly logs that 'a' is not applied yet.
        proc = subprocess.Popen([writer, "serve", self.path, "--retention-days", "3650", "--expire-ctl", ctl],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            self.assertEqual(proc.stdout.readline().strip(), "READY DOVS 4 WAL FULL")
            proc.terminate()
            _, err = proc.communicate(timeout=8)
            self.assertIn("'a'", err)
            self.assertIn("not applied", err)
        finally:
            if proc.poll() is None:
                proc.kill(); proc.wait(timeout=8)
        env = {**os.environ, "EXPIRE_CTL": str(ctl), "DEFAULT_DAYS": "3650"}
        t0 = 1_000_000_000
        offers = [
            article(b"<short@test.invalid>", (b"G0 short.a",)),
            article(b"<cross@test.invalid>", (b"G0 short.a", b"G0 long.b")),
            article(b"<long@test.invalid>", (b"G0 long.b",)),
            article(b"<def@test.invalid>", (b"G0 def.c",)),
            article(b"<cancel@test.invalid>", (b"P<gone@test.invalid>",)),
        ]
        self.assertEqual(self.commit(offers, t0, env=env), [b"O"] * 5)
        self.assertEqual(self.invoke("pack", t0, env=env).returncode, 0)
        # Exact 3-day boundary: strict older-than keeps all rows.
        self.assertEqual(self.expire(t0 + 3 * 86400, env=env), (0, False))
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone(), (5,))
        # Kill between live.db commit and blocks.db purge while expiring short.a at day 3+1s.
        res = self.invoke("exp-crash", t0 + 3 * 86400 + 1, 256, env=env)
        self.assertEqual(res.returncode, -signal.SIGKILL)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(db.execute("SELECT count(*) FROM membership WHERE group_id=1").fetchone(), (0,))
            self.assertGreater(bdb.execute("SELECT count(*) FROM block WHERE group_id=1").fetchone()[0], 0)
        # Restart reconciles exp_gen, purges short.a block, keeps long.b, def.c and crosspost article.
        while self.expire(t0 + 3 * 86400 + 1, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(db.execute("SELECT group_id,count(*) FROM membership GROUP BY group_id ORDER BY group_id").fetchall(),
                             [(2, 2), (3, 1)])
            self.assertEqual(bdb.execute("SELECT group_id FROM block ORDER BY group_id").fetchall(), [(2,), (3,)])
            self.assertIn(b"<cross@test.invalid>", read_header(self.path, 2, 1))
            self.assertIsNone(read_header(self.path, 1, 2))
            self.assertEqual(db.execute("SELECT count(*) FROM article WHERE message_id=X'3c73686f727440746573742e696e76616c69643e'").fetchone(), (0,))
            self.assertEqual(db.execute("SELECT count(*) FROM article WHERE message_id=X'3c63726f737340746573742e696e76616c69643e'").fetchone(), (1,))
            self.assertEqual(db.execute("SELECT exp_gen FROM snapshot").fetchone(), bdb.execute("SELECT exp_gen FROM meta").fetchone())
        # Exact 10-year boundary keeps long.b and def.c; +1s removes everything cleanly.
        self.assertEqual(self.expire(t0 + 3650 * 86400, env=env), (0, False))
        while self.expire(t0 + 3650 * 86400 + 1, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            for tbl in ("membership", "staging", "article", "lookup", "run"):
                self.assertEqual(db.execute(f"SELECT count(*) FROM {tbl}").fetchone(), (0,), tbl)
            self.assertEqual(bdb.execute("SELECT count(*) FROM block").fetchone(), (0,))
            self.assertEqual(db.execute("PRAGMA integrity_check").fetchone(), ("ok",))
            self.assertEqual(bdb.execute("PRAGMA integrity_check").fetchone(), ("ok",))

    def test_failed_purge_keeps_exp_gen_within_one(self):
        # Two failed purgeBlocks() calls must not push snapshot.exp_gen > meta.exp_gen + 1.
        self.assertEqual(self.commit([article(b"<pfa%d@test.invalid>" % i, (b"G0 a",)) for i in range(64)], 1000), [b"O"] * 64)
        self.assertEqual(self.commit([article(b"<pfb%d@test.invalid>" % i, (b"G0 b",)) for i in range(64)], 1050), [b"O"] * 64)
        self.assertEqual(self.invoke("pack", 1050).returncode, 0)
        # 64 commits of 1 offer expire 2 old articles each: 1..32 finish group a, 33..64 finish group b.
        feed = [article(b"<pf-new%d@test.invalid>" % i, (b"G0 b",)) for i in range(64)]
        res = self.invoke("purge-fail", 2000, 1100, feed)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(res.stdout, b"O" * 64)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            leg = db.execute("SELECT exp_gen FROM snapshot").fetchone()[0]
            beg = bdb.execute("SELECT exp_gen FROM meta").fetchone()[0]
            self.assertLessEqual(leg - beg, 1, (leg, beg))
        # Restart with space restored must succeed and reconcile exp_gen.
        self.assertEqual(self.invoke("policy", 2000).returncode, 0)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(db.execute("SELECT exp_gen FROM snapshot").fetchone(),
                             bdb.execute("SELECT exp_gen FROM meta").fetchone())

    def test_failed_second_pack_commit_reconciles_before_next_pack(self):
        # Failed db COMMIT in packPass() leaves orphan block (11..40);
        # reconcilePack() must remove it before packing late numbers (5, 12, 25).
        first = [article(b"<f2-%d@test.invalid>" % n, (b"G%d a" % n,))
                 for n in range(11, 41) if n not in (12, 25)]
        late = [article(b"<f2-%d@test.invalid>" % n, (b"G%d a" % n,)) for n in (12, 25, 5)]
        payload = (b"".join(struct.pack("!I", len(o)) + o for o in first) +
                   struct.pack("!I", 0) +
                   b"".join(struct.pack("!I", len(o)) + o for o in late))
        # "1": the pass after the failed one cannot read the groups. It must not go on.
        for unread in ("0", "1"):
            path = self.path.with_name("live" + unread)
            subprocess.run([writer, "init", self.snapshot, path], check=True, timeout=8)
            res = subprocess.run([driver, path, "pack-fail2", "1000", unread],
                                 input=payload, capture_output=True, timeout=15)
            self.assertEqual(res.returncode, 0, res.stderr)
            for n in (5, 11, 12, 25, 40):
                hdr = read_header(path, 1, n)
                self.assertIsNotNone(hdr, f"missing header for #{n}")
                self.assertIn(b"<f2-%d@test.invalid>" % n, hdr)

    def test_expired_headers_do_not_count_as_staged(self):
        offers = [article(b"<sc%d@test.invalid>" % i, (b"G0 a",)) for i in range(41)]
        result = self.invoke("staged-cap", 1000, 20, offers)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.split(), [b"0", b"1"])

    def test_wide_commits_pack_by_article_count(self):
        # 25 commits of 1,024 articles (25,600 total) must trigger packing
        # during the feed rather than waiting 32 commits and leaving staging unbounded.
        offers = [article(b"<wp%d@test.invalid>" % i, (b"G0 a" if i % 2 == 0 else b"G0 b",))
                  for i in range(25 * 1024)]
        res = self.invoke("wide-pack", 1000, 1024, offers)
        self.assertEqual(res.returncode, 0, res.stderr)
        with closing(sqlite3.connect(self.path)) as db:
            left = db.execute("SELECT count(*) FROM staging").fetchone()[0]
            self.assertLessEqual(left, 4096, f"staging grew unbounded: {left}")

    def test_quiet_group_packs_across_time_and_trims_on_expiry(self):
        # Quiet group receiving 1 article/day stays in staging until PACK_AGE (4h),
        # fills one block across 10 days (no 1-hour split), trims its oldest block
        # when low passes half of it, and initialize() packs 5 years into one block.
        t0 = 1_000_000_000
        self.assertEqual(self.commit([article(b"<q0@test.invalid>", (b"G0 a",))], t0), [b"O"])
        # 1 minute old: stays in staging, 0 blocks written.
        res = self.invoke("pack-live", t0 + 60)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(int(res.stdout), 0)
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT count(*) FROM block").fetchone(), (0,))
        # 4 hours old: packs into 1 partial block.
        self.assertGreater(int(self.invoke("pack-live", t0 + 4 * 3600).stdout), 0)
        # 9 more days, 1 article/day: all 10 land in the SAME block (1..10).
        for d in range(1, 10):
            ts = t0 + d * 86400
            self.assertEqual(self.commit([article(b"<q%d@test.invalid>" % d, (b"G0 a",))], ts), [b"O"])
            self.assertGreater(int(self.invoke("pack-live", ts + 4 * 3600).stdout), 0)
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT first_num,last_num FROM block WHERE group_id=1").fetchall(), [(1, 10)])
        for n in range(1, 11):
            self.assertIn(b"<q%d@test.invalid>" % (n - 1), read_header(self.path, 1, n))

        # initialize() packs 100 articles spanning 5 years into ONE full block,
        # and expiry trims it once low passes half (51..100).
        snap = self.path.parent / "years-snap"
        self.path = self.path.parent / "years-live"
        with closing(sqlite3.connect(snap)) as db:
            db.executescript(store.SCHEMA)
            db.execute("INSERT INTO snapshot VALUES (1,0)")
            db.execute("INSERT INTO newsgroup VALUES (1,X'61',1,100,1,0)")
            for i in range(1, 101):
                mid = b"<yr%d@test.invalid>" % i
                hdr = b"Message-ID: " + mid + b"\r\nSubject: y\r\n"
                db.execute("INSERT INTO article VALUES (?,?,?,?)", (i, hashlib.sha256(hdr).digest(), mid, hdr))
                db.execute("INSERT INTO membership VALUES (1,?,?,?,100,2)", (i, i, t0 + i * 18 * 86400))
            db.commit()
        subprocess.run([writer, "init", snap, self.path], check=True, timeout=8)
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT first_num,last_num FROM block WHERE group_id=1").fetchall(), [(1, 100)])
        # Expire 1..49 (low becomes 50 < trimAt 51): hidden via membership, block still (1..100).
        self.expire(t0 + 49 * 18 * 86400 + 1)
        self.assertIsNone(read_header(self.path, 1, 49))
        self.assertIn(b"<yr50@test.invalid>", read_header(self.path, 1, 50))
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT first_num,last_num FROM block WHERE group_id=1").fetchall(), [(1, 100)])
        # Expire 50 (low becomes 51 == trimAt): block trimmed to (51..100), dead prefix gone from disk.
        self.expire(t0 + 50 * 18 * 86400 + 1)
        with closing(sqlite3.connect(self.path)) as db, closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT first_num,last_num,first_rcvd FROM block WHERE group_id=1").fetchall(),
                             [(51, 100, t0 + 51 * 18 * 86400)])
            self.assertEqual(db.execute("SELECT exp_gen FROM snapshot").fetchone(),
                             bdb.execute("SELECT exp_gen FROM meta").fetchone())
        for n in range(51, 101):
            self.assertIn(b"<yr%d@test.invalid>" % n, read_header(self.path, 1, n))
        # Expire the rest: 0 blocks left.
        self.expire(t0 + 101 * 18 * 86400)
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT count(*) FROM block").fetchone(), (0,))

    def test_trim_after_pack_crash_keeps_next_block(self):
        # Pack 1-10, lengthen to 1-20 with crash before db COMMIT,
        # pack 11-220 (creates 11.. block behind 1-20), then expire 1-10 so 1-20 trims.
        # Trimming 1-20 must not overwrite or hide the next block.
        self.assertEqual(self.commit([article(b"<tr%d@test.invalid>" % i, (b"G0 a",)) for i in range(1, 11)], 1000), [b"O"] * 10)
        self.assertEqual(self.invoke("pack", 1000).returncode, 0)
        self.assertEqual(self.commit([article(b"<tr%d@test.invalid>" % i, (b"G0 a",)) for i in range(11, 21)], 1100), [b"O"] * 10)
        self.assertEqual(self.invoke("pack-crash", 1100).returncode, -signal.SIGKILL)
        self.assertEqual(self.commit([article(b"<tr%d@test.invalid>" % i, (b"G0 a",)) for i in range(21, 221)], 1200), [b"O"] * 200)
        while int(self.invoke("pack", 1200).stdout) > 0:
            pass
        while self.expire(1050)[1]:
            pass
        for n in range(11, 221):
            hdr = read_header(self.path, 1, n)
            self.assertIsNotNone(hdr, f"missing header for #{n}")
            self.assertIn(b"<tr%d@test.invalid>" % n, hdr)

    def test_future_clock_article_does_not_block_per_group_expiry(self):
        # One article a year ahead must not block 27,000+
        # expired articles behind it under --expire-ctl, and must not expire on its own.
        ctl = self.path.parent / "future-dexpire.ctl"
        ctl.write_text("*:x3\n")
        env = {**os.environ, "EXPIRE_CTL": str(ctl), "DEFAULT_DAYS": "30"}
        t0 = 1_700_000_000
        self.assertEqual(self.commit([article(b"<fc-old%d@test.invalid>" % i, (b"G0 a",)) for i in range(5)], t0, env=env), [b"O"] * 5)
        self.assertEqual(self.commit([article(b"<fc-fut@test.invalid>", (b"G0 a",))], t0 + 365 * 86400, env=env), [b"O"])
        for d in range(30):
            ts = t0 + 60 + d * 86400
            self.assertEqual(self.commit([article(b"<fc-d%d-%d@test.invalid>" % (d, k), (b"G0 a",)) for k in range(100)], ts, env=env), [b"O"] * 100)
        now = t0 + 30 * 86400
        while self.expire(now, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db:
            left = db.execute("SELECT count(*) FROM membership WHERE group_id=1").fetchone()[0]
            too_old = db.execute("SELECT count(*) FROM membership WHERE group_id=1 AND received<?", (now - 3 * 86400,)).fetchone()[0]
        self.assertEqual(too_old, 0)
        self.assertEqual(left, 300)
        # A group with ONLY an ahead-of-clock article must NOT expire on its own.
        self.assertEqual(self.commit([article(b"<fc-b0@test.invalid>", (b"G0 b",))], t0 + 365 * 86400, env=env), [b"O"])
        while self.expire(now, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership WHERE group_id=2").fetchone()[0], 1)

    def test_clock_behind_at_start_does_not_wipe_store(self):
        # Clock 1 year behind at start across multiple groups with expiry on and
        # new articles arriving at the wrong time must delete nothing; when clock recovers, expiry resumes.
        ctl = self.path.parent / "behind-dexpire.ctl"
        ctl.write_text("*:x3\n")
        env = {**os.environ, "EXPIRE_CTL": str(ctl), "DEFAULT_DAYS": "30"}
        t_real = 2_000_000_000  # > wall clock so loadState() marks groups for initial check
        t_wrong = t_real - 365 * 86400
        self.assertEqual(self.commit([article(b"<cb-a%d@test.invalid>" % i, (b"G0 a",)) for i in range(20)], t_real, env=env), [b"O"] * 20)
        self.assertEqual(self.commit([article(b"<cb-b%d@test.invalid>" % i, (b"G0 b",)) for i in range(20)], t_real, env=env), [b"O"] * 20)
        # Boot with clock 1 year behind: expiry pass + incoming offers with expiry enabled delete nothing.
        self.assertEqual(self.expire(t_wrong, env=env), (0, True))     # looks at one group in a commit
        self.assertEqual(self.commit([article(b"<cb-wa%d@test.invalid>" % i, (b"G0 a",)) for i in range(5)],
                                     t_wrong, cutoff=t_wrong, env=env), [b"O"] * 5)
        self.assertEqual(self.commit([article(b"<cb-wb%d@test.invalid>" % i, (b"G0 b",)) for i in range(5)],
                                     t_wrong + 3600, cutoff=t_wrong + 3600, env=env), [b"O"] * 5)
        self.assertEqual(self.expire(t_wrong + 7200, env=env), (0, True))
        self.assertEqual(self.invoke("retire-steps", t_wrong + 7200, 0, [article(b"<cb-wb0@test.invalid>", (b"G0 b",))],
                                     env=env).stdout.count(b"\n"), 2)
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership").fetchone()[0], 50)
        # Clock recovers to t_real + 4 days: fresh articles stay, old and wrong-clock articles expire normally.
        t_ok = t_real + 4 * 86400
        self.assertEqual(self.commit([article(b"<cb-ok%d@test.invalid>" % i, (b"G0 a", b"G0 b")) for i in range(3)],
                                     t_ok, env=env), [b"O"] * 3)
        while self.expire(t_ok, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT group_id,count(*) FROM membership GROUP BY group_id ORDER BY group_id").fetchall(),
                             [(1, 3), (2, 3)])

    def test_long_future_prefix_expires_with_due_tail(self):
        # 2,000 consecutive ahead-of-clock articles followed by normal ones must wait
        # until the first normal article is due, then drain cleanly across multiple batches.
        ctl = self.path.parent / "prefix-dexpire.ctl"
        ctl.write_text("*:x3\n")
        env = {**os.environ, "EXPIRE_CTL": str(ctl), "DEFAULT_DAYS": "30"}
        t0 = 1_700_000_000
        for b in range(4):
            self.assertEqual(self.commit([article(b"<lp-f%d@test.invalid>" % (b * 500 + i), (b"G0 a",)) for i in range(500)],
                                         t0 + 365 * 86400, env=env), [b"O"] * 500)
        self.assertEqual(self.commit([article(b"<lp-old%d@test.invalid>" % i, (b"G0 a",)) for i in range(50)], t0, env=env), [b"O"] * 50)
        self.assertEqual(self.commit([article(b"<lp-new%d@test.invalid>" % i, (b"G0 a",)) for i in range(10)], t0 + 29 * 86400, env=env), [b"O"] * 10)
        # Before the first normal article is due (day 1): nothing expires, including the 2,000 ahead rows.
        self.assertEqual(self.expire(t0 + 86400, env=env), (0, False))
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership WHERE group_id=1").fetchone()[0], 2060)
        # Once the normal tail is due (day 30): all 2,000 ahead + 50 old rows expire, 10 fresh remain.
        while self.expire(t0 + 30 * 86400, env=env)[1]:
            pass
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership WHERE group_id=1").fetchone()[0], 10)

    def days(self, rule):
        ctl = self.path.parent / "dexpire.ctl"
        ctl.write_text(rule)
        return {**os.environ, "EXPIRE_CTL": str(ctl), "DEFAULT_DAYS": "30"}

    def numbers(self, group=1):
        with closing(sqlite3.connect(self.path)) as db:
            return [n for n, in db.execute("SELECT number FROM membership WHERE group_id=? ORDER BY number", (group,))]

    def test_due_article_between_two_ahead_expires(self):
        # Numbers 1 and 3 came with the clock a year ahead, 2 with the right one.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        for n, at in (1, t + 365*day), (3, t + 365*day), (2, t):
            self.assertEqual(self.commit([article(b"<a%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        self.assertEqual(self.expire(t + 2*day, env=env), (0, False))
        self.expire(t + 4*day, env=env)
        self.assertEqual(self.numbers(), [3])
        self.expire(t + 40*day, env=env)
        self.assertEqual(self.numbers(), [3])

    def cancel(self, name, mid, number, group=b"a"):
        with closing(sqlite3.connect(self.path)) as db:
            digest = db.execute("SELECT hex(digest) FROM article WHERE message_id=?", (mid,)).fetchone()[0].encode()
        return article(name, (b"C%d " % number + group + b" " + digest + b" " + mid,))

    def test_clock_set_back_while_the_writer_runs(self):
        # The first look sets the date of the group to t + 3 days. Then the clock goes back ten days, and
        # only another group gets articles. A day later 2, which is 20 days old at t, has to go, and 1 with it.
        t, day = 2_000_000_000, 86400
        env = self.days("*:x3\n")
        for n, at in (1, t), (2, t - 20*day):
            self.assertEqual(self.commit([article(b"<b%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        env["TIMES"] = "%d %d %d" % (t, t - 10*day, t - 9*day + 60)
        res = self.invoke("in-turn", 0, 0, [article(b"<o%d@test.invalid>" % i, (b"G0 b",)) for i in range(3)], env=env)
        self.assertEqual((res.stdout, self.numbers()), (b"OOO", []))

    def test_clock_set_back_when_the_update_fails_once(self):
        # As above, but the first check after the change fails. The clock runs on, and the next check does it.
        t, day = 2_000_000_000, 86400
        env = self.days("*:x3\n")
        for n, at in (1, t), (2, t - 20*day):
            self.assertEqual(self.commit([article(b"<b%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        env.update(TIMES="%d %d %d %d" % (t, t - 10*day, t - 10*day + 3600, t - 9*day + 7200), FAIL_CHECK="1")
        res = self.invoke("in-turn", 0, 0, [article(b"<o%d@test.invalid>" % i, (b"G0 b",)) for i in range(4)], env=env)
        self.assertEqual(res.stderr.count(b"not authorized"), 1, res.stderr)
        self.assertEqual((res.stdout, self.numbers()), (b"OOOO", []))

    def test_cancel_after_the_clock_was_set_back(self):
        # 1 came with the clock almost a day ahead and holds 2 back. 3 is newer and has the earlier date.
        # After the cancel of 1 number 2 is due at once.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        for n, at in (1, t + 9*day//10), (2, t - 2*day):
            self.assertEqual(self.commit([article(b"<s%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        res = self.invoke("in-turn", t, 55*day//100, [
            article(b"<sweep@test.invalid>", (b"G0 b",)), article(b"<s3@test.invalid>", (b"G3 a",)),
            self.cancel(b"<cancel@test.invalid>", b"<s1@test.invalid>", 1)], env=env)
        self.assertEqual((res.stdout, self.numbers()), (b"OOO", [3]))

    def test_cancel_does_not_read_a_group_ahead_of_the_clock(self):
        # One look at the whole group, then not again for each cancel, but on the next day.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        self.assertEqual(self.commit([article(b"<g%d@test.invalid>" % i, (b"G0 a",)) for i in range(1, 1001)],
                                     t + 365*day, env=env), [b"O"] * 1000)
        cancels = [self.cancel(b"<c%d@test.invalid>" % n, b"<g%d@test.invalid>" % n, n) for n in range(1, 5)]
        res = self.invoke("in-turn", t, 60, [article(b"<sweep@test.invalid>", (b"G0 b",)), *cancels], env=env)
        steps = [int(n) for n in res.stderr.split()]
        self.assertEqual(res.stdout, b"OOOOO")
        self.assertGreater(steps[0], 2500)
        self.assertLess(max(steps[1:]), 1500)
        res = self.invoke("in-turn", t, day + 60, [article(b"<day%d@test.invalid>" % i, (b"G0 b",)) for i in range(2)], env=env)
        self.assertGreater(min(int(n) for n in res.stderr.split()), 2500)
        self.assertEqual(self.numbers(), list(range(5, 1001)))

    def test_article_that_was_ahead_too_at_the_first_look(self):
        # 2 is two days ahead of the first sweep and due at the second one, in the same process.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        for n, at in (1, t + 365*day), (3, t + 365*day), (2, t + 2*day):
            self.assertEqual(self.commit([article(b"<w%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        self.assertEqual(self.expire(t, env=env), (0, False))
        res = self.invoke("in-turn", t, 6*day, [article(b"<o%d@test.invalid>" % i, (b"G0 b",)) for i in range(2)], env=env)
        self.assertEqual((res.stdout, self.numbers()), (b"OO", [3]))

    def test_converted_crosspost_with_two_times(self):
        # The article of a:2 and b:1 has the later time of the two. a:2 is due by its own.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        with closing(sqlite3.connect(self.snapshot)) as db:
            for i, m in (1, b"<ahead@test.invalid>"), (2, b"<both@test.invalid>"):
                db.execute("INSERT INTO article VALUES (?,?,?,?)", (i, hashlib.sha256(m).digest(), m, b"Message-ID: " + m + b"\r\n"))
            db.executemany("INSERT INTO membership VALUES (?,?,?,?,120,4)", [
                (1, 1, 1, t + 365*day), (1, 2, 2, t - 4*day), (2, 1, 2, t + 365*day)])
            db.execute("UPDATE newsgroup SET high=3-id")
            db.commit()
        self.path = self.path.with_name("two-times")
        subprocess.run([writer, "init", self.snapshot, self.path], check=True, timeout=8)
        for _ in range(3):
            self.expire(t, env=env)
        self.assertEqual((self.numbers(1), self.numbers(2)), ([], [1]))
        self.assertIn(b"<both@test.invalid>", read_header(self.path, 2, 1))

    def test_imported_article_is_known_for_two_days_of_the_snapshot(self):
        offer = self.imported("as-of", 1000)
        self.assertEqual(self.commit([offer], 1000 + 2*86400 - 1), [b"R"])
        self.assertEqual(self.commit([offer], 1000 + 2*86400), [b"O"])

    def imported(self, name, as_of):
        m = b"<import@test.invalid>"
        path = self.path.with_name(name)
        snapshot = self.path.with_name(name + "-snapshot")
        snapshot.write_bytes(self.snapshot.read_bytes())
        with closing(sqlite3.connect(snapshot)) as db:
            db.execute("INSERT INTO article VALUES (1,?,?,?)", (hashlib.sha256(m).digest(), m, b"Message-ID: " + m + b"\r\n"))
            db.execute("INSERT INTO membership VALUES (1,1,1,5000,120,4)")
            db.execute("UPDATE newsgroup SET high=1 WHERE id=1")
            db.execute("UPDATE snapshot SET as_of=?", (as_of,))
            db.commit()
        subprocess.run([writer, "init", snapshot, path], check=True, timeout=8)
        self.path = path
        return article(m, (b"G0 a",))

    def test_imported_article_that_expired_is_new(self):
        offer = self.imported("expired", 10000)
        self.assertEqual(self.commit([offer], 10000), [b"R"])
        self.expire(6000)
        self.assertEqual(self.commit([offer], 10000 + 86400), [b"O"])
        self.assertEqual(self.numbers(), [2])

    def test_largest_time_of_a_snapshot(self):
        offer = self.imported("largest", 2**63 - 1)
        self.assertEqual(self.commit([offer], 10000), [b"R"])

    def test_cancel_of_the_article_that_holds_others_back(self):
        # 1 came two days after 2 and holds it back. When 1 is cancelled 2 is due at once.
        env = self.days("*:x3\n")
        t, day = 2_000_000_000, 86400
        for n, at in (2, t), (1, t + 2*day):
            self.assertEqual(self.commit([article(b"<h%d@test.invalid>" % n, (b"G%d a" % n,))], at, env=env), [b"O"])
        with closing(sqlite3.connect(self.path)) as db:
            digest = db.execute("SELECT hex(digest) FROM article WHERE message_id=?", (b"<h1@test.invalid>",)).fetchone()[0].encode()
        res = self.invoke("in-turn", t + 3*day + 1, 60, [article(b"<other@test.invalid>", (b"G0 b",))], env=env)
        self.assertEqual((res.stdout, self.numbers()), (b"O", [1, 2]))
        res = self.invoke("in-turn", t + 3*day + 1, 60, [
            article(b"<other2@test.invalid>", (b"G0 b",)),
            article(b"<cancel@test.invalid>", (b"C1 a " + digest + b" <h1@test.invalid>",))], env=env)
        self.assertEqual((res.stdout, self.numbers()), (b"OO", []))

    def test_group_with_a_backlog_lets_a_later_one_go_first(self):
        # A commit of one offer removes two old articles, and four come due each second in group a. The one
        # article of group b goes when it is the latest: after about 20 of the 30 commits, not after all of a.
        # The same when each commit cancels an article of a, and when a begins with articles ahead of the clock.
        t, day = 2_000_000_000, 86400
        for name in ("plain", "cancels", "ahead"):
            with self.subTest(name):
                self.path = self.path.with_name(name)
                subprocess.run([writer, "init", self.snapshot, self.path], check=True, timeout=8)
                env = self.days("*:x3\n")
                old = [article(b"<a%d@test.invalid>" % n, (b"G%d a" % n,)) for n in range(1, 121)]
                if name == "ahead":
                    self.commit(old, t + 365*day, env=env)
                    self.commit([article(b"<last@test.invalid>", (b"G121 a",))], t + 12, env=env)
                else:
                    env["TIMES"] = " ".join(str(t + n//4) for n in range(120))
                    self.assertEqual(self.invoke("in-turn", 0, 0, old, env=env).stdout, b"O" * 120)
                    del env["TIMES"]
                self.commit([article(b"<b@test.invalid>", (b"G1 b",))], t + 10, env=env)
                offers = [article(b"<n%d@test.invalid>" % i, (b"G0 a",)) for i in range(30)]
                if name == "cancels":
                    offers = [self.cancel(b"<c%d@test.invalid>" % i, b"<a%d@test.invalid>" % (120-i), 120-i) for i in range(30)]
                start = t + 3*day + (13 if name == "ahead" else 0)
                res = self.invoke("in-turn", start, 1, offers, env=env)
                self.assertEqual((res.returncode, res.stdout), (0, b"O" * 30), res.stderr)
                self.assertEqual(self.numbers(2), [])
                self.assertEqual(self.numbers()[0], 60 if name == "ahead" else 58)

    def test_clock_far_behind_looks_at_one_group_in_a_commit(self):
        # Ten groups, all articles two years ahead of the clock. A new article brings the look at a whole
        # group for articles behind them, but not at all ten in one commit.
        self.path = self.path.with_name("ten")
        snapshot = self.path.with_name("ten-snapshot")
        with closing(sqlite3.connect(snapshot)) as db:
            db.executescript(store.SCHEMA)
            db.execute("INSERT INTO snapshot VALUES (1,0)")
            db.executemany("INSERT INTO newsgroup VALUES (?,?,1,0,1,0)", [(i, b"g%d" % i) for i in range(1, 11)])
            db.commit()
        subprocess.run([writer, "init", snapshot, self.path], check=True, timeout=8)
        env = self.days("*:x3\n")
        t = 2_000_000_000
        for g in range(1, 11):
            self.assertEqual(self.commit([article(b"<%d.%d@test.invalid>" % (g, i), (b"G0 g%d" % g,)) for i in range(500)],
                                         t + 730*86400, env=env), [b"O"] * 500)
        res = self.invoke("retire-steps", t, 0, [article(b"<now@test.invalid>", (b"G0 g1",))], env=env)
        self.assertEqual(res.returncode, 0, res.stderr)
        steps = [int(n) for n in res.stdout.split()]
        self.assertEqual(len(steps), 10)        # one group each, then there is nothing more to do
        self.assertLess(max(steps), 6000)
        self.assertEqual(self.numbers(2), list(range(1, 501)))

    def test_trim_keeps_the_largest_number(self):
        top = 2**63 - 1
        for n, at in (top - 1, 1000), (top, 2000):
            self.assertEqual(self.commit([article(b"<%d@test.invalid>" % n, (b"G%d a" % n,))], at), [b"O"])
        self.assertEqual(self.invoke("pack", 2000).stdout, b"2\n")
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM staging").fetchone(), (0,))
        self.expire(1500)
        self.assertEqual(self.numbers(), [top])
        for _ in range(2):      # and after a restart
            self.assertIn(b"<%d@test.invalid>" % top, read_header(self.path, 1, top) or b"")
            self.assertEqual(self.invoke("policy", 2000).returncode, 0)

    def test_failed_pack_is_logged(self):
        # No commit in the blocks file: the feed goes on, its headers stay in staging.
        offers = [article(b"<pl%d@test.invalid>" % i, (b"G0 a",)) for i in range(2048)]
        res = self.invoke("wide-pack-fail", 1000, 1024, offers)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn(b"packing headers failed, up to 2048 wait", res.stderr)
        # Late numbers are not packed, and the count can have them.
        self.path = self.path.with_name("mixed")
        subprocess.run([writer, "init", self.snapshot, self.path], check=True, timeout=8)
        self.assertEqual(self.commit([article(b"<top@test.invalid>", (b"G2000 a",))], 1000), [b"O"])
        self.assertEqual(self.invoke("pack", 1000).stdout, b"1\n")
        res = self.invoke("wide-pack-fail", 1000, 1024, [article(b"<mix%d@test.invalid>" % n, (b"G%d a" % n,))
                                                       for n in [*range(1, 1025), *range(2001, 3025)]])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn(b"packing headers failed, up to 2048 wait", res.stderr)
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM staging WHERE keep=0").fetchone(), (1024,))

    def test_damaged_block_is_named(self):
        for at, n in (1000, 40), (2000, 24):
            self.commit([article(b"<db%d-%d@test.invalid>" % (at, i), (b"G0 a",)) for i in range(n)], at)
        self.assertEqual(self.invoke("pack", 2000).stdout, b"64\n")
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            bdb.execute("UPDATE block SET data=x'0000100001020304'")
            bdb.commit()
        line = b"doverwriter: the packed block of a with the numbers 1 to 64 is damaged\n"
        self.assertEqual(self.invoke("expire", 1500).stderr, line)
        res = subprocess.run([writer, "serve", self.path, "--keep-all"], capture_output=True, timeout=6)
        self.assertEqual((res.returncode, res.stdout), (1, b""))
        self.assertEqual(res.stderr, line + b"doverwriter: serve failed for %s\n" % str(self.path).encode())

    def test_no_memory_is_no_damage(self):
        for at, n in (1000, 40), (2000, 24):
            self.commit([article(b"<nm%d-%d@test.invalid>" % (at, i), (b"G0 a",)) for i in range(n)], at)
        self.assertEqual(self.invoke("pack", 2000).stdout, b"64\n")
        res = self.invoke("exp-nomem", 1500)
        self.assertEqual((res.returncode, res.stderr), (1, b"doverwriter: not enough memory to rewrite a packed block\n"))
        # The same files are good when there is memory again.
        self.assertEqual(self.expire(1500), (0, False))
        for n in range(41, 65):
            self.assertIn(b"<nm2000-%d@test.invalid>" % (n - 41), read_header(self.path, 1, n))
        with closing(sqlite3.connect(str(self.path) + ".blocks")) as bdb:
            self.assertEqual(bdb.execute("SELECT first_num,last_num FROM block").fetchall(), [(41, 64)])

    def damaged_server(self):
        """A writer that runs, with 40 old articles in a damaged block. Its first idle expiry is over."""
        self.assertEqual(self.commit([article(b"<df%d@test.invalid>" % i, (b"G0 a",)) for i in range(64)]), [b"O"] * 64)
        self.assertEqual(self.invoke("pack", int(time.time())).stdout, b"64\n")
        proc = subprocess.Popen([writer, "serve", self.path, "--retention-days", "30"],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(proc.kill)
        self.assertEqual(proc.stdout.readline(), b"READY DOVS 4 WAL FULL\n")
        self.assertEqual(self.request(b""), b"O")
        time.sleep(0.5)         # the first idle expiry is over, the next one comes in 30 seconds
        with closing(sqlite3.connect(str(self.path) + ".blocks", timeout=8)) as bdb:
            bdb.execute("UPDATE block SET data=x'0000100001020304'")
            bdb.commit()
        with closing(sqlite3.connect(self.path, timeout=8)) as db:
            db.execute("UPDATE article SET received=received-40*86400 WHERE id<40")
            db.execute("UPDATE membership SET received=received-40*86400 WHERE article_id<40")
            db.commit()
        return proc

    def test_damaged_block_stops_before_another_commit(self):
        # 31 commits, then 17 clients with 64 articles each at the same time: 16 of them fill the commit
        # that meets the damaged block. The last one gets no answer, and nothing of it is stored.
        proc = self.damaged_server()
        st = self.path.stat()

        def offer(k):
            body = b"".join(struct.pack("!I", len(o)) + o for o in (
                article(b"<v%d.%d@test.invalid>" % (k, i), (b"G0 b",)) for i in range(64)))
            client = socket.socket(socket.AF_UNIX)
            self.addCleanup(client.close)
            client.settimeout(8)
            client.connect(str(self.path) + ".sock")
            client.sendall(frame.pack(b"DOW3", st.st_dev, st.st_ino, len(body)) + body)
            return client

        def answer(client):
            got = b""
            while len(got) < 64:
                try:
                    more = client.recv(64)
                except ConnectionResetError:
                    break
                if not more:
                    break
                got += more
            return got
        for k in range(31):
            self.assertEqual(answer(offer(k)), b"O" * 64)
        proc.send_signal(signal.SIGSTOP)
        clients = [offer(k) for k in range(31, 48)]
        proc.send_signal(signal.SIGCONT)
        self.assertEqual([answer(c) for c in clients], [b"O" * 64] * 16 + [b""])
        err = proc.communicate(timeout=8)[1]
        self.assertEqual(proc.returncode, 1, err)
        self.assertIn(b"the packed block of a with the numbers 1 to 64 is damaged", err)
        with closing(sqlite3.connect(self.path)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM membership WHERE group_id=2").fetchone(), (47 * 64,))
            self.assertEqual(db.execute("SELECT packed FROM newsgroup WHERE id=2").fetchone(), (0,))    # and no pack

    def test_damaged_block_during_a_feed(self):
        # The 32nd commit of a feed rewrites the block. Its answer comes, then the writer stops.
        proc = self.damaged_server()
        answers = 0
        for i in range(64):
            try:
                answer = self.request(article(b"<df-new%d@test.invalid>" % i, (b"G0 b",)))
            except OSError:
                break
            if not answer:
                break
            self.assertEqual(answer, b"O")
            answers += 1
        err = proc.communicate(timeout=8)[1]
        self.assertEqual(proc.returncode, 1, err)
        self.assertIn(b"the packed block of a with the numbers 1 to 64 is damaged", err)
        self.assertEqual(answers, 32)
        self.assertEqual(self.numbers(2), list(range(1, answers + 1)))

    def test_refusals_have_a_reason(self):
        def refused(why, *args, cwd=None):
            res = subprocess.run([writer, *args], capture_output=True, text=True, timeout=6, cwd=cwd)
            self.assertEqual(res.returncode, 1)
            self.assertIn(why, res.stderr)
            for word in "Success", "No error", "not an error", "Bad file":
                self.assertNotIn(word, res.stderr)
        away = self.path.with_name("other")
        refused("live is not a full path", "serve", "live", "--keep-all", cwd=self.path.parent)
        refused("other is not a full path", "init", self.snapshot, "other", cwd=self.path.parent)
        long = self.path.with_name("l" * 100)
        refused("is too long for the path of a socket", "init", self.snapshot, long)
        refused("is too long for the path of a socket", "serve", long, "--keep-all")
        text = self.path.with_name("text")
        text.write_text("no database\n" * 100)
        refused("text is no snapshot of doverstore.py: file is not a database", "init", text, away)
        refused("live is no snapshot of doverstore.py: another format", "init", self.path, away)
        refused("gone is no snapshot of doverstore.py: unable to open", "init", self.path.with_name("gone"), away)
        refused("other: No such file", "serve", away, "--keep-all")
        self.assertEqual([p.name for p in self.path.parent.iterdir() if p.name.startswith((".dov", "other", "lll"))], [])
        for name in "live", "live.blocks":
            link = self.path.with_name("link")
            os.link(self.path.with_name(name), link)
            refused(name + " has a second hard link", "serve", self.path, "--keep-all")
            link.unlink()
        self.path.with_name("live.sock").write_text("")
        refused("live.sock is in the way", "serve", self.path, "--keep-all")

    def test_expire_ctl_with_a_line_too_long_refused(self):
        ctl = self.path.parent / "dexpire.ctl"
        for line in "g" * 300 + ":x30", "quiet.*:x30" + ":x30" * 200:
            ctl.write_text("*:x1\n" + line + "\n")
            try:
                bad = subprocess.run([writer, "serve", self.path, "--retention-days", "30", "--expire-ctl", ctl],
                                     capture_output=True, text=True, timeout=3)
            except subprocess.TimeoutExpired:
                self.fail("writer started without the rule")
            self.assertEqual(bad.returncode, 1)
            self.assertIn("line 2", bad.stderr)
            self.assertIn("1 of its lines cannot be used", bad.stderr)

    def test_unreadable_expire_ctl_refused(self):
        # fopen() opens a directory, a read of it fails.
        ctl = self.path.parent / "dexpire.d"
        ctl.mkdir()
        try:
            bad = subprocess.run([writer, "serve", self.path, "--retention-days", "30", "--expire-ctl", ctl],
                                 capture_output=True, text=True, timeout=3)
        except subprocess.TimeoutExpired:
            self.fail("writer started without the rules")
        self.assertEqual(bad.returncode, 1)
        self.assertIn("dexpire.d", bad.stderr)
        self.assertNotIn("READY", bad.stdout)

    def test_busy_single_group_staging_stays_level(self):
        # (a) 100% in one group with 1,100-byte headers and commits of 64;
        # (b) 70% in one group with 1,100-byte headers and commits of 1,000. Staging stays level.
        pad = b"Subject: " + b"x" * 1060 + b"\r\n"
        # Case A: 100% in group a, 40,000 articles (625 commits of 64).
        offers_a = [article(b"<ba%d@test.invalid>" % i, (b"G0 a",), extra=pad) for i in range(40_000)]
        res = self.invoke("wide-pack", 1000, 64, offers_a, timeout=90)
        self.assertEqual(res.returncode, 0, res.stderr)
        with closing(sqlite3.connect(self.path)) as db:
            left_a = db.execute("SELECT count(*) FROM staging").fetchone()[0]
        self.assertLessEqual(left_a, 4096, f"100% busy group staging grew: {left_a}")
        # Case B: 70% in group a, 30% in group b, 50,000 articles (50 commits of 1,000).
        offers_b = [article(b"<bb%d@test.invalid>" % i, (b"G0 a" if (i % 10) < 7 else b"G0 b",), extra=pad)
                    for i in range(50_000)]
        res = self.invoke("wide-pack", 2000, 1000, offers_b, timeout=90)
        self.assertEqual(res.returncode, 0, res.stderr)
        with closing(sqlite3.connect(self.path)) as db:
            left_b = db.execute("SELECT count(*) FROM staging").fetchone()[0]
        self.assertLessEqual(left_b, 4096, f"70% busy group staging grew: {left_b}")

    def test_late_articles_not_rescanned_on_pack(self):
        # After cleanAid passes late (keep=1) rows in staging,
        # subsequent pack passes must not re-scan them.
        b1 = [article(b"<lt-hi%d@test.invalid>" % n, (b"G%d a" % n,)) for n in range(50001, 50011)]
        b2 = [article(b"<lt-lo%d@test.invalid>" % n, (b"G%d a" % n,)) for n in range(1, 1001)]
        b3 = [article(b"<lt-n1-%d@test.invalid>" % n, (b"G%d a" % n,)) for n in range(50011, 50021)]
        b4 = [article(b"<lt-n2-%d@test.invalid>" % n, (b"G%d a" % n,)) for n in range(50021, 50031)]
        def pack_frames(items):
            return b"".join(struct.pack("!I", len(o)) + o for o in items) + struct.pack("!I", 0)
        payload = pack_frames(b1) + pack_frames(b2) + pack_frames(b3) + pack_frames(b4)
        for cap in "0", "5":    # also not to count the headers when staging is above its cap
            with self.subTest(cap=cap):
                path = self.path.with_name("late" + cap)
                subprocess.run([writer, "init", self.snapshot, path], check=True, timeout=8)
                res = subprocess.run([driver, path, "late-steps", "1000", cap],
                                     input=payload, capture_output=True, timeout=20)
                self.assertEqual(res.returncode, 0, res.stderr)
                steps = int(res.stdout.strip())
                self.assertLess(steps, 2000, f"pack re-scanned late rows: {steps} VM steps")

    def test_expire_ctl_x0_refused(self):
        # X0 means never expire in dexpireover; refuse startup with pattern name.
        ctl = self.path.parent / "x0-dexpire.ctl"
        ctl.write_text("archive.*:x0\n*:x30\n")
        try:
            bad = subprocess.run([writer, "serve", self.path, "--retention-days", "30", "--expire-ctl", ctl],
                                 capture_output=True, text=True, timeout=3)
        except subprocess.TimeoutExpired:
            self.fail("writer accepted x0 instead of refusing startup")
        self.assertNotEqual(bad.returncode, 0)
        self.assertIn("archive.*", bad.stderr)
        self.assertIn("x=0", bad.stderr)


if __name__ == "__main__":
    unittest.main()
