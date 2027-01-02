# Operating the live overview writer (DOVS 4)

With this setup dreaderd keeps its overview in SQLite and still takes feeds. A second program, `doverwriter`, writes the database. dreaderd only reads it. The setup is optional: without it dreaderd uses the native overview files as before.

You need

- dreaderd and doverwriter from the same source, built with `./configure --with-sqlite`,
- a local disk (no network file system),
- Python 3.9 or later with its sqlite3 module, for the conversion only.

Try it on a test reader first. There is no way back that keeps the articles that came in after the conversion.

## Cutover

The paths below are examples. Run the conversion and `doverwriter` as the user that dreaderd runs as (news). Start dreaderd as you always do.

1. **Stop everything that changes the overview:** the feeds to this reader, the expiry jobs and group changes (`dgrpctl`, `dsyncgroups`). The feeders must keep their queues.

   If `readernocem` is on, empty the NoCeM queue now. dreaderd cannot do it later. "Serve a verified snapshot" in [doverstore.md](doverstore.md) has the command (`dnocem -Q ... -r`).

   Then stop dreaderd, with or without NoCeM.

   Make a backup of `dactive.kp`, `dexpire.ctl`, `diablo.config` and the group tree (`path_group`).

2. **Convert the overview** with `doverstore.py convert` and check it with `doverstore.py verify`, as in [doverstore.md](doverstore.md). When a missing index is reported, find out why before you go on.

3. **Make a directory** for the database that only this user can read (mode 0700). Use a short path: a socket is made beside the database, and `init` refuses a path that is too long for it (about 100 characters). The disk needs room for the converted file, for the live files made from it, and for growth. `init` also sorts in temporary files in this directory (or in `SQLITE_TMPDIR`, if that is set): they need less room than `live.db` and are gone when it ends. A SQLite library built with `SQLITE_TEMP_STORE=3` sorts in memory instead. On ZFS set `recordsize=64K` for the dataset containing the directory.

4. **Make the live database.** This leaves the converted file as it is.

   ```
   dbin/doverwriter init /snapshot/overview.sqlite /var/lib/news/private/live.db
   ```

   There are two files now, `live.db` and `live.db.blocks`. They belong together: always copy, move and restore both.

   If `init` was interrupted, remove the files in the directory that begin with `.dovs-` or `.dovb-`. If both `live.db` and `live.db.blocks` are there, they are complete: go on. If only one of them is there, remove it and run `init` again.

5. **Start the writer** from your service manager, in the foreground. Keep its output, and let it restart on failure after a pause.

   **Read "Retention" below before the first start.** The writer deletes articles that are older than the number of days at once, also converted ones, and this cannot be undone.

   ```
   dbin/doverwriter serve /var/lib/news/private/live.db --retention-days 30
   ```

   It is ready when it prints `READY DOVS 4 WAL FULL`. If it does not start, it says why. It also makes `live.db.lock` and `live.db.sock`: leave them alone.

6. **Set up dreaderd** in `diablo.config`. `dactive.kp` must be the one that was converted.

   ```
   readeroverstore sqlite-live
   readeroverdb /var/lib/news/private/live.db
   readerautoaddtoactive off
   readerxover on
   readerfeedforks 2
   readernocem off
   ```

   Keep `readerforks` at 1 or more. Test with `dreaderd -t`, then start dreaderd. Give `dreaderd -t` the options that you start dreaderd with, such as `-p`: without `-p`, and without a `path` or `readerpath` line in `diablo.config`, it prints the usage text and ends with 1. It does not start unless `dactive.kp` has the same groups and numbers as at the conversion.

7. **Start one feed and look.** Send a crosspost. GROUP and OVER must show it in each of its groups, and ARTICLE must return it: the bodies still come from the spool. Then start the other feeds.

For two days after the conversion (counted from its `--as-of` time) the writer refuses articles that were converted, with 439 or 437. They are there already. This ends earlier for an article that has expired: it would come in again with a new number.

## What to watch

| Where | What |
|---|---|
| Standard output of the writer, once a minute | a line `DOVS {...}` with the offers, batches, accepted, refused and retried articles since the start |
| Standard error of the writer | `slow overview commit`: saving took a second or more |
| Standard error of the writer | `DOVS WAL paused` and `packing headers failed`: see "When something goes wrong" |
| General log of dreaderd | `cannot use doverwriter`, with the reason, at most once a minute for each feed process |
| Queue of `dnewslink` on the feeder | articles that wait. `dnewslink` can end with exit status 0 and still have some in its queue |
| Disk | free space where the database is |

## What is different

**Feeds.** The writer gives out the article numbers. For each article it saves the header, the numbers in all groups and the cancels in one step and waits until they are on disk. Only then the feeder gets 235 or 239. If the writer is away or does not reply within 15 seconds (four seconds at shutdown), the feeder gets 431 for CHECK or 436 for IHAVE, and a TAKETHIS connection ends with 400. The feeder then has to offer the article again. That is safe: the same article gets the same answer and no second number. Readers go on with what is saved.

**The same Message-ID.** The writer keeps one article for each Message-ID. The same ID with another header, for example another Path, is refused with 439 or 437. It knows the newest 15 million articles, about a day of a full 1 Gbit/s feed. An older one would be stored again with a new number, so the history of the feeder has to keep it away. If a crosspost was cancelled in one group, the writer refuses a repeat while it remembers the article. Converted articles can be there more than once, when the native overview had different headers for one Message-ID.

**Numbers.** The first and last article numbers that readers see come from the database. `NB` and `NE` in `dactive.kp` stay as they were at the conversion. A long OVER reply can include changes that are saved while it is being sent.

**What does not work.** Posting is off. All control messages except `cancel` are refused (Supersedes works). dreaderd does not start with `readernocem on`. `dexpireover`, `dgrpctl`, `doverctl`, `dsyncgroups`, `dreadover`, `dcancel -r` and `dnocem -r` refuse to run; do not get around that with another configuration file. `dcancel -a`, `-h` and `-s` work on the feeder as before. Groups cannot be added or removed. If you need any of this, stay with the native overview.

**Settings.** A change in `diablo.config` needs a restart of dreaderd. `drcmd status` and `drcmd shutdown` work.

Use one writer for a database, on the same host as dreaderd. There is no second copy and no failover. Update dreaderd and doverwriter together.

## Load and memory

- **Writer:** plan 330 MB of memory or more. At the start it reads the keys of the newest 15 million articles. With a database of 45 GB on an SSD that took 17 to 27 seconds, and over a minute with nothing in the cache.
- **dreaderd:** each feed process (`readerfeedforks`) can have 32 requests to the writer at a time, with 8 MiB of data together. It takes a new offer only while there is room for the largest possible one (1 MiB). Otherwise the feeder gets 431, 436 or 400 as above. Each request needs one more file descriptor.
- **Several feeds:** the writer has up to 64 connections. It saves the articles that wait on them in one step, up to 1,024 articles or 16 MiB. An article that is refused does not touch the others.
- **Fast feeds:** after `MODE HEADFEED` dreaderd sends up to 64 articles in one request when the feeder does not wait for each answer. To the first one it adds only articles of up to 8 KiB and 256 lines. `dnewslink -H` has at most 16 articles on their way.

To see how well this works, divide `offers` by `batches` in the `DOVS` line.

## Retention

The writer deletes old articles by itself, by the time they came in.

```
dbin/doverwriter serve /var/lib/news/private/live.db --retention-days 30
dbin/doverwriter serve /var/lib/news/private/live.db --retention-days 3650 --expire-ctl /news/dexpire.ctl
dbin/doverwriter serve /var/lib/news/private/live.db --keep-all
```

**Before the first start:** expiry begins at once, also for converted articles, and cannot be undone. Check the number of days and the clock. With a clock that is far ahead every article is too old and is deleted.

**`--retention-days` alone** is for all groups. A crosspost leaves all its groups at the same time.

**With `--expire-ctl`** each group has the days of its `x` value. The file must be the `dexpire.ctl` that dreaderd uses. `--retention-days` is for the groups without an `x` value, and must be at least as long as the longest `x`. The writer does not start with `x0` (never expire), with a line that is too long or with a file that it cannot read. It says which line or group it is. A value can be a part of a day: `x0.25` is 6 hours. It ignores the article limit `a` and says so. After a change of the file restart the writer.

A group is expired from its lowest number on. An article waits while a newer one has a lower number. Articles with a time more than a day ahead of the clock are not deleted, unless a later number in the group is due. A group that begins with such an article is looked at once a day.

The spool servers must keep articles longer than the overview keeps their headers. This also applies when a spool reaches its size limit and removes its oldest articles. Otherwise a reader sees an article in the list but cannot get it.

**`--keep-all`** lets nothing expire. The database grows without end, and it also keeps for ever the notes of cancels that came before their article.

The values `l` and `lx` in `dexpire.ctl` still hide articles from readers, as with the native overview.

**Disk space.** Readers stop seeing a cancelled or expired article at once. Its place in the files is used again later, but the files do not get smaller. New headers wait in `live.db` and are packed into `live.db.blocks`, up to 128 of one group in a block. A quiet group is packed after about four hours. An old header can stay in its block until half of the block is old. The header of a cancelled article can also stay on the disk for a long time, and freed space is not wiped. When dreaderd takes its numbers from a master (xref slave mode), an article that comes late, with a number at or below the last packed one of a group, is not packed. Its header stays in `live.db`, for a crosspost in all its groups, until it expires or is cancelled.

## When something goes wrong

**The writer stopped.** Start it again with the same files. Nothing that was answered with 235 or 239 is lost. Do not remove files that end with `-wal` or `-shm`: they belong to the database. Then check that the queue of the feeder gets empty.

**`DOVS WAL paused`.** SQLite writes changes into a `-wal` file first. At 256 MiB the writer stops taking articles until it can empty that file. A reader process that hangs or a full disk can hold it up. `DOVS WAL resumed` says that it goes on. If it does not come, look at the disk and restart dreaderd.

**`packing headers failed`.** Mostly the disk is full. The writer goes on, and readers see all articles, but `live.db` grows. The line has the highest number of headers that can be waiting. The writer tries again after 30 seconds without a feed, or after 1,024 to 2,048 more articles. To see how many wait:

```
sqlite3 live.db 'SELECT count(*) FROM staging WHERE keep=0'
```

Up to about 24,576 is normal. If it is far above that and grows, make room on the disk.

**`not enough memory to rewrite a packed block`.** The writer stops. The files are good. Start it again with more memory.

**`the packed block of GROUP with the numbers ... is damaged`.** The writer finds this when it removes old or cancelled articles. It stops, and stops again at each start.

1. Stop the feeds, dreaderd and the service of the writer, so that it does not start again by itself.
2. Move `live.db`, `live.db.blocks` and their `-wal` and `-shm` files away. Keep them.
3. Put back your last backup of both files. Without a backup convert the native overview again: `doverstore.py convert`, `verify`, then `doverwriter init`.
4. Start the writer, then dreaderd, then the feeds. What came in since the backup or the conversion is missing, see below.

**Other errors.** The writer stops with exit status 1 when expiry fails while no feed is active, or when it cannot undo a change that failed. The line before says why. When saving an article fails, the feeder is told to try again. When a dreaderd process cannot open the database, it logs the reason and answers 400. It tries again for a new connection after five seconds.

## Backup and restore

**Backup.** Stop the feeds, then dreaderd, then the writer. Copy `live.db` and `live.db.blocks` together, with their `-wal` and `-shm` files if there are any. Keep `dactive.kp`, `dexpire.ctl` and `diablo.config` with them. Always restore both files from the same backup. The writer notices only some files that do not match.

**Restore.** Put both files back while the writer and dreaderd are stopped. If you doubt the files, run `PRAGMA integrity_check` on both with `sqlite3` first.

All articles and cancels since the backup are missing then, and articles that were cancelled or expired since then are back. The queue of the feeder does not have them any more, as they were answered. To get them back you need another record of them and the articles in the spool, and have to feed them again in the same order. Keep the normal feeds off until that is done: new articles would take the numbers. They get a new time, so they expire later, and can get other numbers. Test this on a reader without users, and compare groups, numbers and crossposts before you open it.

**Back to the native overview.** Stop everything, put back the native backup from step 1, `diablo.config` too, and check that it has `readeroverstore legacy` or no such line. What came in since the conversion is missing and would have to be fed again in the same way. Articles that were cancelled since then are back. Offer each article only once: native mode gives an article that comes twice two numbers.
