# Operating the live overview writer (DOVS 4)

This is an opt-in staging configuration. It requires local storage with SQLite locking, Unix sockets and WAL support, Python 3.9 or later with sqlite3 for offline conversion, and the reader and writer built with `./configure --with-sqlite`. Standard builds continue to use the native overview.

## Cutover

1. Stop the feeds, reader, group administration and native expiry on this site. Freeze and back up the matching active file, expire policy and group tree. Retain the upstream feed queue for replay. For two days after the time of the snapshot (`--as-of`, normally the start of the conversion) the writer refuses any offer of an imported Message-ID with 439 (TAKETHIS) or 437 (IHAVE), an identical one too. The imported article remains in place. That holds as long as the article is there: once it has expired, the same Message-ID is a new article with a new number. Follow doverstore.md to convert and verify a closed snapshot. Do not ignore missing indexes.
2. As the account running the reader, create a private 0700 directory on local storage. Budget for the converted database, the live copy (`live.db` and its paired `live.db.blocks`), the additional indexes, both WALs and free space for recovery. Use an absolute short path with room for `.sock` in a Unix socket address. No shared writable path, aliases, hard links or live replacements.
3. Run `dbin/doverwriter init /snapshot/overview.sqlite /var/lib/news/private/live.db` once. The original snapshot stays unchanged. `init` creates both `live.db` (4 KiB pages, metadata, runs and staging) and `live.db.blocks` (64 KiB pages, zlib-compressed per-group header blocks) using `user_version` 4 and a shared pairing token. A snapshot reader rejects these files. A live reader rejects snapshots, stores of another layout, or a missing/mismatched `.blocks` file. If `init` was killed, first remove the `.dovs-` and `.dovb-` files it left in the directory. If both `live.db` and `live.db.blocks` are there, they are complete and belong together: keep them and go on with step 4. If only one of them is there, remove it and run `init` again.
4. Configure the service manager to run the writer in the foreground as news, with a restrictive umask, standard output and error captured, and restart on failure with backoff. Wait for `READY DOVS 4 WAL FULL` before starting dreaderd. The service owns both database files (`live.db` and `live.db.blocks`), its adjacent `.lock` file and the `.sock` endpoint. A second writer must fail to acquire the lock. Never unlink the lock. Always back up, move and restore `live.db` and `live.db.blocks` (and their WAL sidecars) together; starting with one file missing or from a different point in time is refused.
5. Give dreaderd a private working copy of the exact corresponding dactive.kp and dexpire.ctl. The active file supplies the frozen group names, moderation and access policy. Startup compares original bounds with the migration catalog. Use the same news account and set

```
readeroverstore sqlite-live
readeroverdb /var/lib/news/private/live.db
readerautoaddtoactive off
readerxover on
readerfeedforks 2
readernocem off
```

Keep at least one separate reader fork. Run the normal configuration check before admitting feeds. Spool access remains necessary to read bodies. Confirm a known crosspost with GROUP and OVER in both groups after its successful feed reply, then compare LIST ACTIVE and NEWNEWS. Monitor actual accepted, refused and retry counts, queue depth, commit latency, disk space and WAL growth.

## Authority and failure handling

The writer allocates local numbers and commits headers, crosspost membership, authorized cancellations and each group's bounds together with synchronous FULL. Each connection waits up to four seconds for a reply. The worker continues to serve other connections while a commit is pending. CHECK sends a fresh probe whenever there is room. It defers with 431 on failure or saturation. After a lost commit reply, IHAVE returns 436. TAKETHIS ends the session with 400 so that the peer can retry. A successful response requires confirmation of the commit. Reoffer the identical article after reconnect. A conflicting retry is refused. Readers continue using committed data if the writer stops. During startup only, a live worker allows SQLite up to one second of busy waiting for WAL recovery. A failed open logs the reason and the worker answers 400 instead of leaving clients waiting for a greeting. A new connection after five seconds can retry the same database. Replace a database only with all processes stopped. Existing readers reload the range on GROUP. Each read page sees a committed state, so a long scan can span commits.

Check the queue files after delivery. A zero exit status from `dnewslink` can leave deferred offers queued.

Local numbering deliberately differs from the native group files. Independent
feeders can each get 239 and a new number for the same article in native
mode. SQLite keeps a single copy per Message-ID. A byte-identical retry gets
239 or 235 again without a new number. A different Path changes the offer and
gets 439 or 437. The writer compares an offer with the newest 15 million
articles, a day of a full 1 Gbit/s feed. It stores an older article again,
under a new number. The feeder's history has to keep these away.

GROUP, LIST ACTIVE, NEWGROUPS, NEWNEWS, navigation and overview access use SQL watermarks. Native dactive.kp NB and NE remain at conversion. With this configuration dexpireover, dgrpctl, doverctl, `dcancel -r`, dsyncgroups and dreadover refuse to run. The feeder can still use `dcancel -a`, `-h` and `-s` for history and spool operations. Do not use another configuration to modify the files. drcmd status and shutdown remain available, runtime configuration changes require a restart. Posting is disabled. The feed refuses all Control messages except `cancel`. A self-cancel is ignored while the article itself can still be stored. Live mode rejects `readernocem on` at startup and refuses `dnocem -r` before it opens the queue. The feeder's history actions do not require `-r`. The reader evaluates feed policy and Cancel-Lock, the writer applies authorized cancels and Supersedes after checking the exact target. Operators needing changing catalogs or native administration should retain legacy mode.

## Sizing feed workers

Each feed worker can have up to 32 writer requests in flight, one per
connection, with at most 8 MiB of queued frame data. Budget separately
for incoming NNTP buffers. Admission requires room
for a whole maximum frame. With no room the worker returns 431 for CHECK,
436 for IHAVE or 400 and closes the TAKETHIS connection. It checks again
after reading an article because other peers can use the remaining slots
in the meantime. Clients should back off before reconnecting.

Allow one extra descriptor per pending request. The worker tracks the
request sequence and slot generation, retires the stream on completion
or timeout and never replays it automatically. The writer serves up to
64 streams at once. It puts the ready offers of all workers into one
transaction, up to 1,024 articles or 16 MiB. While several connections
send, a commit waits up to two milliseconds for the others.

On a pipelined MODE HEADFEED connection, dreaderd can submit up to 64
consecutive TAKETHIS headers together. It only looks at data
already available, up to 64 KiB, and never waits to fill a batch. It
stops before an incomplete article, a control or Supersedes, or another
command such as CHECK. The first article can be as large as a single
offer. Each further one is taken only up to 8 KiB and 256 lines, with the
command and the line with the dot. NoCeM and sessions with byte limits
use single offers. The same 1 MiB request limit and four-second deadline apply to
the whole batch. Upgrade the worker and writer together. `dnewslink -H`
has at most 16 articles on their way, so its batches are not larger.

The writer requests memory for temporary work such as savepoint journals, two 128 MB database caches (`live.db` and `live.db.blocks`), and the 64 MB in-memory Message-ID filter.
Allow about 330 MB or more for it. The databases and WALs remain on disk with
synchronous FULL. The automatic checkpoint comes after 16,384 pages
(64 MiB). On ZFS set recordsize=64K for the directory before `init`. In
a test on an SSD this read long lists of old articles a little faster than
16K and took about as many
articles a second. The default of 128K wrote more and was slower. A
start reads
the keys of the newest 15 million articles. That took 17 to 27 seconds
with 45 GB on an SSD, and over a minute when nothing was in the cache.

The writer applies each offer in order under its own savepoint and
commits them all once. A permanent refusal rolls back that offer. A
temporary failure leaves the remaining offers on that feed unprocessed.
The worker waits for the full result before sending replies in order.
On a lost or incomplete reply, reconnect and reoffer unconfirmed IDs.
Divide offers by batches in the writer counters to measure average fill
in a clean run. Monitor memory, reader latency and queue growth too.

## Feeder recovery check

A batch run of `dnewslink -H` can exit successfully with deferred entries still in its queue. Monitor the queue depth and the age of the oldest pending offer. Preserve the queue and the corresponding spool articles. After the writer is available again, resume normal batch delivery and check that the pending IDs drain. If a link drops after commit but before the sender receives 239, the sender can still have a committed ID queued. The writer recognizes an identical replay without allocating another number. For a test crosspost, verify that OVER lists its Message-ID once in each group and that BODY returns the expected article from the spool. Check permanent refusals separately, even when the queue is empty.

## Recovery

Stop feeds first. Let active requests finish, stop dreaderd, then stop the writer. Back up both `live.db` and `live.db.blocks` together via the SQLite backup interface or take a consistent offline copy with any sidecars (`-wal`, `-shm`). Keep the matching active catalog, configuration and expiry policy. Never remove WAL files for recovery.

**Process restart with the current database.** Restart under the same account with the same files. Check integrity and foreign keys before reopening a suspect database. Preserve queued offers until readback.

**Restore from an older backup.** An outgoing queue normally drops acknowledged entries. Even a clean integrity check and an empty queue cannot show that the backup includes every acknowledged update. To recover beyond the backup, retain an independent record of subsequent offers and controls, including acknowledged ones, and the corresponding spool data. This service does not maintain such a log. Without it, plan for loss of changes since the backup, including cancellations.

Restore to a separate private directory and keep ordinary feeds and public readers off the restored site while reconciling it. Use the same catalog and policy. Replay through the normal feed path in the original commit order where known. Local article numbers can change if the order changes. Replayed inserts receive new timestamps, which shifts their expiry. Replay cannot guarantee an exact point-in-time restore. Check group watermarks, Message-IDs, numbers, crosspost memberships and the effects of cancellations against independent records before reopening the site. Keep the original files until the checks pass.

**Return to native overview.** Restore the matching native backup in isolation. Use an independent record of state changes in commit order to replay each change once, including partial cancels and Supersedes. Exclude refusals and identical retries. Counting 239 or 235 replies can duplicate articles in native mode, since one live insertion can produce several successful replies. A missing cancel can leave the watermarks unchanged and a different order can change crosspost numbers. Verify the surviving Message-IDs, group and number pairs in Xref, and BODY by number in each group before reopening. Without that record, plan for loss of post-conversion changes. There is no reverse migration.

## Retention and service command

Example service command for a site retaining thirty days globally, or up to ten years with per-group `x` rules from `dexpire.ctl`

```
dbin/doverwriter serve /var/lib/news/private/live.db --retention-days 30
dbin/doverwriter serve /var/lib/news/private/live.db --retention-days 3650 --expire-ctl /etc/news/dexpire.ctl
```

Choose the number deliberately. Expiry applies immediately, including to imported records, and cannot be undone. Make sure that the clock is right before the start: with a clock that is far ahead every article is too old, and is deleted. Restart the writer after a clock that was far ahead was set back: a group without new articles keeps its date for the next expiry until then. The service uses receipt time in UTC seconds and a strict older-than test. Old articles go in the transactions of the feed, up to two for each new one (with `--expire-ctl`, up to two group entries for each new article), and in steps of 256 while nothing is offered. Without `--expire-ctl`, a crosspost leaves all its groups at the same time (an imported one when the newest of its entries is over). With `--expire-ctl FILE`, `doverwriter` parses `dexpire.ctl` with the same `lib/expire.c` and `lib/wildcmp.c` matcher as `dreaderd`: each group expires physically in article-number order by its matched `x` duration (a younger lower-numbered article holds later ones behind it until it is due; articles stamped more than one day in the future do not expire on their own, so a clock booted behind cannot wipe the store, and expire once a later non-future article behind them is due), `--retention-days` supplies both the default for groups without an `x` rule and the upper limit, and a crosspost expires in each group at that group's own time while the `article` row is removed with the last remaining group. Startup is refused with an error naming the group pattern if `--retention-days` is shorter than the longest `x` in `dexpire.ctl`, or if a rule uses `x0` (never expire). It is refused with the line number if a line or a pattern of the file is too long, and with the name of the file if it cannot be read. An article-count limit (`a`) in `dexpire.ctl` is not applied yet and is logged plainly at startup. `dexpire.ctl` is read once at startup; restart `doverwriter` to apply policy changes. Low bounds advance past removed records without lowering high bounds. After a partial cancel a retry of that article is refused and cannot restore the removed group. Once an article has expired from all groups, offering it again can create a new article number.

The reader's group read-age policy (`l` / `lx` in `dexpire.ctl`) may hide additional rows. A cancel or expiry hides the article from readers immediately via `membership`. Each packed block in `live.db.blocks` holds up to 128 headers (or 128 KiB raw / 60 KiB compressed) of one group regardless of the time they span; new headers stay in `staging` until a group has enough headers (`32` when idle, `128` during a busy feed), its oldest staged header is at least 4 hours old, or `staging` exceeds its cap (`24,576` headers). In xref slave mode an article that comes late, with a number at or below the last packed one of its group, is not packed: its header stays in `live.db` until the article expires or is cancelled. For a crosspost one such number is enough, and the header stays there for all its groups. Freed pages in `live.db.blocks` are not overwritten with zeros (`PRAGMA secure_delete=OFF`), so freed space is reused without extra zero-fill writes. When a group's `low` mark passes the last entry of a block, the block is deleted whole; when `low` passes at least half of the oldest block's number span, that block is rewritten without the expired prefix (bounded to 16 block rewrites per purge pass). An expired header can therefore remain on disk inside a partially expired block until half of the remaining entries in that block have also expired (up to 64 newer articles in that group, or until the last entry expires on a quiet group; a canceled header stays until its block is rewritten or deleted, and freed pages in `live.db.blocks` are overwritten on reuse rather than zeroed immediately). A backlog can take several passes to drain. Space freed inside SQLite can be reused without reducing file size. Use `--keep-all` instead only with an explicit capacity plan, since that keeps early cancels indefinitely as well as articles. Use a single local writer only. This service does not provide replication or failover.

Watch for `DOVS WAL paused`. The writer checks the WAL every second while healthy, backing off up to 10 seconds when readers prevent a reset (so a WAL can temporarily grow past 256 MiB before feeds pause). From 128 MiB on it tries to reset it and waits up to 0.1 seconds at a time for the readers, from 256 MiB on up to half a second. If a reader still prevents that at 256 MiB, it defers feeds and pauses expiry until the WAL can be reset. This is a soft threshold and does not cap total disk use. The log shows `DOVS WAL resumed` on recovery. Investigate long read transactions and disk capacity if the pause persists. When expiry fails while no feed is active, or a rollback fails, the writer stops with exit status 1 for the supervisor to report. A failed feed transaction rolls back and requests retry. The writer also stops when it has to rewrite a packed block that is damaged, during a feed after the answers for the last commit. That happens when old articles go; with `--keep-all` there is no expiry, and only cancels can lead to it. The log names the group and the numbers. A restart stops at the same block. Then move `live.db` and `live.db.blocks` with their WAL files away and keep them, and put back the last backup of the two (see Recovery). When the log says `not enough memory to rewrite a packed block` instead, the files are good: start the writer again with more memory. For a damaged block without a backup the way out is a new conversion with `init` from the native overview. In both cases what came in since then has to be fed again. When packing fails, the writer goes on: it logs `packing headers failed` with the highest number of headers that can wait, and tries again after 30 seconds without a feed, or with the next 1,024 to 2,048 articles of a feed. The articles stay readable from `staging`, but `live.db` grows. `sqlite3 live.db 'SELECT count(*) FROM staging WHERE keep=0'` shows the backlog: far above 24,576 and growing means that packing does not get on, mostly because the disk is full. Do not retry permanent refusals blindly.
