/*
 * Read-only DOVS v1 snapshots made by util/doverstore.py, and the live DOVS 4
 * store of util/doverwriter.c (main database plus paired 64 KiB blocks file).
 * Each reader process owns one connection per file. No statement is left active
 * while formatting output, or across a return to the event loop.
 */
#include "defs.h"
#include "overstore.h"

#ifdef SQLITE_READER_ENABLED
#include <openssl/sha.h>
#include <sqlite3.h>
#include <zlib.h>

#define PAGE_ROWS 64
#define PAGE_BYTES (256 * 1024)

/* Live: the article with Message-ID ?2, whose hash is ?5, in group ?1. Its
 * key is in one of the runs. Most look-ups are for a new one. */
#define BY_ID "FROM newsgroup g CROSS JOIN run " \
    "CROSS JOIN lookup l ON l.run=run.id AND l.hash=?5 " \
    "CROSS JOIN article a ON a.id=l.article AND a.message_id=?2 " \
    "CROSS JOIN membership m INDEXED BY membership_by_article " \
    "ON m.article_id=a.id AND m.group_id=g.id WHERE g.name=?1 "
#define NEWEST_FIRST "ORDER BY run.id DESC,l.article DESC,m.number DESC LIMIT 1"

static sqlite3 *db, *bdb;
static sqlite3_stmt *bounds, *lookup, *findId, *scanId, *adjacent[2], *blkStmt, *stagedHdr;
static char *pointHeader;
static sqlite3_stmt *numbers;
static dev_t device, bdevice;
static ino_t inode, binode;
static sqlite3_int64 blkGroup = -1, blkFirst, blkLast;
static unsigned char *blkRaw;
static size_t blkCap, blkLen, blkOff;
static int storeFailed;		/* see OvSqliteFailed() */
static char catalogWhy[PATH_MAX + 64];	/* set when catalogMatches() returns 0 */

static int
scalarOn(sqlite3 *conn, const char *sql, const char *want)
{
    sqlite3_stmt *s = NULL;
    const unsigned char *v;
    int ok = sqlite3_prepare_v2(conn, sql, -1, &s, NULL) == SQLITE_OK &&
	sqlite3_step(s) == SQLITE_ROW && (v = sqlite3_column_text(s, 0)) != NULL &&
	strcmp((const char *)v, want) == 0 && sqlite3_step(s) == SQLITE_DONE;

    sqlite3_finalize(s);
    return ok;
}

static int
scalar(const char *sql, const char *want)
{
    return scalarOn(db, sql, want);
}

static int
readMeta(sqlite3 *conn, const char *sql, unsigned char tok[16],
	 sqlite3_int64 *pg, sqlite3_int64 *eg)
{
    sqlite3_stmt *s = NULL;
    const void *b;
    int ok = sqlite3_prepare_v2(conn, sql, -1, &s, NULL) == SQLITE_OK &&
	sqlite3_step(s) == SQLITE_ROW && (b = sqlite3_column_blob(s, 0)) != NULL &&
	sqlite3_column_bytes(s, 0) == 16;

    if (ok) {
	memcpy(tok, b, 16);
	*pg = sqlite3_column_int64(s, 1);
	*eg = sqlite3_column_int64(s, 2);
	ok = sqlite3_step(s) == SQLITE_DONE;
    }
    sqlite3_finalize(s);
    return ok;
}

static uint64_t
readU(const unsigned char *p, int n)
{
    uint64_t v = 0;

    while (n--)
	v = (v << 8) | *p++;
    return v;
}

static int
prepare(sqlite3_stmt **s, const char *sql)
{
    return sqlite3_prepare_v2(db, sql, -1, s, NULL) == SQLITE_OK;
}

/* LIST and NEWNEWS still walk dactive.kp. Reject a missing group or
 * different watermarks before offering service, including empty groups.
 * A group with two records would hide a missing one from the count.
 * The converter's verify command checks the article data offline. */
static int
catalogMatches(void)
{
    const char *active = PatDbExpand(ReaderDActivePat);
    FILE *f = fopen(active, "r+");	/* as each worker opens it, only read here */
    char *line = NULL;
    size_t cap = 0;
    ssize_t len;
    long long groups = 0;
    char expected[32];
    sqlite3_stmt *seen = NULL;
    int ok = 0;
    int tries = 0;

    snprintf(catalogWhy, sizeof(catalogWhy), "active groups or bounds differ from snapshot");
    if (!f) {
	snprintf(catalogWhy, sizeof(catalogWhy), "cannot open %s read-write: %s",
	    active, strerror(errno));
	return 0;
    }
    while (hflock(fileno(f), 0, XLOCK_SH) < 0) {	/* as KPDBReOpen() in each worker */
	if (errno != ENOLCK || ++tries >= 5) {
	    snprintf(catalogWhy, sizeof(catalogWhy), "cannot lock %s: %s", active, strerror(errno));
	    goto out;
	}
	usleep(100000);
    }
    if (getline(&line, &cap, f) < 0 || strncmp(line, "$V00.00 ", 8) ||
	sqlite3_exec(db, "PRAGMA temp_store=MEMORY;"
	    "CREATE TEMP TABLE seen(name BLOB PRIMARY KEY) WITHOUT ROWID",
	    NULL, NULL, NULL) != SQLITE_OK ||
	!prepare(&seen, "INSERT INTO seen VALUES(?)"))
	goto out;
    while ((len = getline(&line, &cap, f)) >= 0) {
	char group[MAXGNAME];
	const char *key;
	int size;
	artno_t low, high;

	if (line[0] != '+')
	    continue;
	if (len > INT_MAX || line[len - 1] != '\n')
	    goto out;
	key = KPDBGetField(line, len, NULL, &size, NULL);
	if (size <= 0 || (size_t)size >= sizeof(group) || memchr(key, 0, size))
	    goto out;
	memcpy(group, key, size);
	group[size] = 0;
	low = strtoll(KPDBGetField(line, len, "NB", NULL, "-1"), NULL, 10);
	high = strtoll(KPDBGetField(line, len, "NE", NULL, "-1"), NULL, 10);
	if (low < 0 || high < 0 || !OvSqliteBounds(group, &low, high))
	    goto out;
	if (sqlite3_bind_blob(seen, 1, group, size, SQLITE_TRANSIENT) != SQLITE_OK ||
	    sqlite3_step(seen) != SQLITE_DONE) {
	    snprintf(catalogWhy, sizeof(catalogWhy), "group %s has two records in the active file", group);
	    goto out;
	}
	sqlite3_reset(seen);
	++groups;
    }
    snprintf(expected, sizeof(expected), "%lld", groups);
    ok = feof(f) && !ferror(f) && scalar("SELECT count(*) FROM newsgroup", expected);
out:
    sqlite3_finalize(seen);
    free(line);
    fclose(f);
    return ok;
}

static int
openStatements(void)
{
    return prepare(&bounds, DOpts.ReaderOverLive ?
	    "SELECT low FROM origin WHERE name=? AND low=? AND high=?" :
	    "SELECT first FROM newsgroup WHERE name=? AND low=? AND high=?") &&
	(!DOpts.ReaderOverLive ||
	 (prepare(&stagedHdr, "SELECT header FROM staging WHERE article_id=?") &&
	  prepare(&numbers, "SELECT low,high,first,CASE "
	    "WHEN first=high AND high=9223372036854775807 THEN "
	    "NOT EXISTS (SELECT 1 FROM membership WHERE group_id=g.id AND number=g.high) "
	    "ELSE low>high OR first>high END FROM newsgroup g WHERE name=?"))) &&
	prepare(&lookup, DOpts.ReaderOverLive ?
	    "SELECT m.number,m.received,m.article_size,m.lines,"
	    "CASE WHEN m.received>=?4 AND m.number>g.packed THEN (SELECT header FROM staging WHERE article_id=m.article_id) END,"
	    "g.iteration,g.high,g.id,m.article_id FROM newsgroup g CROSS JOIN membership m "
	    "WHERE g.name=?1 AND m.group_id=g.id AND m.number BETWEEN ?2 AND ?3 "
	    "ORDER BY m.number LIMIT 64" :
	    "SELECT m.number,m.received,m.article_size,m.lines,"
	    "CASE WHEN m.received>=?4 THEN (SELECT header FROM article WHERE id=m.article_id) END,"
	    "g.iteration,g.high FROM newsgroup g CROSS JOIN membership m "
	    "WHERE g.name=?1 AND m.group_id=g.id AND m.number BETWEEN ?2 AND ?3 "
	    "ORDER BY m.number LIMIT 64") &&
	prepare(&adjacent[0], "SELECT number,received FROM membership WHERE group_id="
	    "(SELECT id FROM newsgroup WHERE name=?) AND number BETWEEN ? AND ? "
	    "ORDER BY number DESC LIMIT 256") &&
	prepare(&adjacent[1], "SELECT number,received FROM membership WHERE group_id="
	    "(SELECT id FROM newsgroup WHERE name=?) AND number BETWEEN ? AND ? "
	    "ORDER BY number LIMIT 256") &&
	prepare(&findId, DOpts.ReaderOverLive ? "SELECT m.number,1 " BY_ID
	    "AND m.number>=g.first AND g.high-m.number<?3 AND m.received>=?4 " NEWEST_FIRST :
	    /* a row for each header with this Message-ID, in the group or not */
	    "SELECT m.number,min(?3,g.high-g.first+1) "
	    "FROM newsgroup g CROSS JOIN article a INDEXED BY article_by_message_id "
	    "LEFT JOIN membership m INDEXED BY membership_by_article "
	    "ON m.article_id=a.id AND m.group_id=g.id "
	    "AND m.number>=g.first AND g.high-m.number<?3 AND m.received>=?4 "
	    "WHERE g.name=?1 AND a.message_id=?2") &&
	prepare(&scanId,
	    "SELECT m.number FROM newsgroup g CROSS JOIN membership m WHERE g.name=?1 "
	    "AND m.group_id=g.id AND m.number BETWEEN max(g.first,g.high-?3+1) AND g.high "
	    "AND m.received>=?4 AND (SELECT message_id FROM article WHERE id=m.article_id)=?2 "
	    "ORDER BY m.number DESC LIMIT 1");
}

int
OvSqliteOpen(int checkOnly)
{
    const char *path = DOpts.ReaderOverDb;
    const char *suffix[] = { "-wal", "-shm", "-journal", NULL };
    int i, ok = 0;
    struct stat st;
    const char *why = "absolute path required";

    if (!path || *path != '/')
	goto out;
    if (stat(path, &st)) {
	why = strerror(errno);
	goto out;
    }
    if (!S_ISREG(st.st_mode)) {
	why = "expected a regular file";
	goto out;
    }
    /* A worker retry must still open the file validated by the parent. */
    if (DOpts.ReaderOverLive && !checkOnly &&
	(st.st_dev != device || st.st_ino != inode)) {
	why = "live database replaced since startup";
	goto out;
    }
    device = st.st_dev;
    inode = st.st_ino;
    for (i = 0; !DOpts.ReaderOverLive && suffix[i]; ++i) {
	char side[PATH_MAX];
	int n = snprintf(side, sizeof(side), "%s%s", path, suffix[i]);

	if (n < 0 || (size_t)n >= sizeof(side) ||
	    lstat(side, &st) == 0 || errno != ENOENT) {
	    why = "cannot establish absence of SQLite sidecars";
	    goto out;
	}
    }
    if (sqlite3_open_v2(path, &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_PRIVATECACHE,
		       NULL) != SQLITE_OK) {
	int error = db ? sqlite3_system_errno(db) : 0;

	why = error ? strerror(error) : sqlite3_errmsg(db);
	goto out;
    }
    /* Concurrent first opens after a writer exit can contend for WAL
     * recovery. Wait only at startup, never in the request loop. */
    if (DOpts.ReaderOverLive && sqlite3_busy_timeout(db, 1000) != SQLITE_OK) {
	why = sqlite3_errmsg(db);
	goto out;
    }
    if (!scalar("SELECT application_id=0x444f5653 FROM pragma_application_id", "1") ||
	!scalar("PRAGMA user_version", DOpts.ReaderOverLive ? "4" : "1") ||
	!scalar("PRAGMA journal_mode", DOpts.ReaderOverLive ? "wal" : "delete") ||
	!scalar("SELECT id=1 AND as_of>=0 FROM snapshot", "1") ||
	!openStatements()) {
	why = sqlite3_errcode(db) == SQLITE_OK ?
	    (DOpts.ReaderOverLive ? "expected a DOVS 4 live database" :
	     "expected a complete DOVS v1 SQLite snapshot") : sqlite3_errmsg(db);
	goto out;
    }
    if (DOpts.ReaderOverLive) {
	char bpath[PATH_MAX];
	struct stat bst;
	unsigned char t1[16], t2[16], bt[16];
	sqlite3_int64 lp1, le1, lp2, le2, bp, be;

	if (snprintf(bpath, sizeof(bpath), "%s.blocks", path) >= (int)sizeof(bpath) ||
	    stat(bpath, &bst) || !S_ISREG(bst.st_mode)) {
	    why = "missing or invalid blocks database";
	    goto out;
	}
	if (!checkOnly && (bst.st_dev != bdevice || bst.st_ino != binode)) {
	    why = "blocks database replaced since startup";
	    goto out;
	}
	bdevice = bst.st_dev;
	binode = bst.st_ino;
	if (sqlite3_open_v2(bpath, &bdb, SQLITE_OPEN_READONLY | SQLITE_OPEN_PRIVATECACHE, NULL) != SQLITE_OK ||
	    sqlite3_busy_timeout(bdb, 1000) != SQLITE_OK ||
	    !scalarOn(bdb, "SELECT application_id=0x444f5653 FROM pragma_application_id", "1") ||
	    !scalarOn(bdb, "PRAGMA user_version", "4") || !scalarOn(bdb, "PRAGMA journal_mode", "wal") ||
	    !scalarOn(bdb, "PRAGMA page_size", "65536") ||
	    sqlite3_prepare_v2(bdb, "SELECT first_num,last_num,data FROM block "
		"WHERE group_id=? AND first_num<=? ORDER BY first_num DESC LIMIT 1",
		-1, &blkStmt, NULL) != SQLITE_OK) {
	    why = bdb && sqlite3_errcode(bdb) ? sqlite3_errmsg(bdb) : "expected a DOVS 4 blocks database";
	    goto out;
	}
	if (!readMeta(db, "SELECT token,pack_gen,exp_gen FROM snapshot", t1, &lp1, &le1) ||
	    !readMeta(bdb, "SELECT token,pack_gen,exp_gen FROM meta", bt, &bp, &be) ||
	    !readMeta(db, "SELECT token,pack_gen,exp_gen FROM snapshot", t2, &lp2, &le2) ||
	    memcmp(t1, bt, 16) != 0 || bp < lp1 || bp > lp2 + 1 || be > le2 || be + 1 < le1 ||
	    stat(bpath, &bst) || bst.st_dev != bdevice || bst.st_ino != binode) {
	    why = "database and blocks file do not match";
	    goto out;
	}
    }
    if (DOpts.ReaderOverLive && (stat(path, &st) || st.st_dev != device || st.st_ino != inode)) {
	why = "live database changed during open";
	goto out;
    }
    if (checkOnly && !catalogMatches()) {
	why = catalogWhy;
	goto out;
    }
    if (DOpts.ReaderOverLive && (sqlite3_busy_timeout(db, 0) != SQLITE_OK ||
	sqlite3_busy_timeout(bdb, 0) != SQLITE_OK)) {
	why = sqlite3_errmsg(db);
	goto out;
    }
    ok = 1;
out:
    if (!ok) {
	logit(LOG_CRIT, "readeroverdb %s: %s", path ? path : "(unset)", why);
	if (checkOnly)
	    fprintf(stderr, "readeroverdb: %s\n", why);
    }
    if (!ok || checkOnly) {
	sqlite3_stmt **all[] = {
	    &adjacent[0], &adjacent[1], &numbers, &bounds, &lookup,
	    &findId, &scanId, &blkStmt, &stagedHdr, NULL
	};
	for (i = 0; all[i]; ++i) {
	    sqlite3_finalize(*all[i]);
	    *all[i] = NULL;
	}
	blkGroup = -1;
	sqlite3_close(bdb);
	bdb = NULL;
	sqlite3_close(db);
	db = NULL;
    }
    return ok;
}

/* Bind text keys as bytes, exactly as stored by the converter. */
static int
key(sqlite3_stmt *s, int slot, const char *text)
{
    return sqlite3_bind_blob(s, slot, text, strlen(text), SQLITE_STATIC) == SQLITE_OK;
}

/* An error of the last step, or of a bind before it (bound is 0 then),
 * is no "not there": log it and keep it for the caller's reply. */
static void
finish(sqlite3_stmt *s, const char *group, int bound)
{
    if (sqlite3_reset(s) != SQLITE_OK || !bound) {
	logit(LOG_ERR, "readeroverdb: %s: %s", group, sqlite3_errmsg(db));
	storeFailed = 1;
    }
    sqlite3_clear_bindings(s);
}

/* As hashOf() in util/doverwriter.c: the first 47 bits. */
static int
bindHash(sqlite3_stmt *s, const char *msgid)
{
    unsigned char sum[SHA256_DIGEST_LENGTH];
    uint64_t v = 0;
    int i;

    SHA256((const unsigned char *)msgid, strlen(msgid), sum);
    for (i = 0; i < 8; ++i)
	v = v << 8 | sum[i];
    return sqlite3_bind_int64(s, 5, (sqlite3_int64)(v >> 17)) == SQLITE_OK;
}

static int
findBlockHeader(sqlite3_int64 gid, artno_t num, const unsigned char **out, int *outLen)
{
    size_t off;

    if (gid != blkGroup || num < blkFirst || num > blkLast) {
	int ok = 0;

	if (sqlite3_bind_int64(blkStmt, 1, gid) == SQLITE_OK &&
	    sqlite3_bind_int64(blkStmt, 2, num) == SQLITE_OK &&
	    sqlite3_step(blkStmt) == SQLITE_ROW) {
	    sqlite3_int64 first = sqlite3_column_int64(blkStmt, 0);
	    sqlite3_int64 last = sqlite3_column_int64(blkStmt, 1);
	    const unsigned char *blob = sqlite3_column_blob(blkStmt, 2);
	    int blen = sqlite3_column_bytes(blkStmt, 2);
	    uLongf rawLen = (blob && blen > 4) ? (uLongf)readU(blob, 4) : 0;

	    if (last >= num && rawLen >= 12 && rawLen <= 4 * 1024 * 1024) {
		if (rawLen > blkCap) {
		    unsigned char *nb = realloc(blkRaw, rawLen);
		    if (nb) { blkRaw = nb; blkCap = rawLen; }
		}
		if (blkRaw && rawLen <= blkCap &&
		    uncompress(blkRaw, &rawLen, blob + 4, (uLong)(blen - 4)) == Z_OK) {
		    blkGroup = gid; blkFirst = first; blkLast = last;
		    blkLen = (size_t)rawLen; blkOff = 0; ok = 1;
		}
	    }
	}
	if (sqlite3_reset(blkStmt) != SQLITE_OK)
	    logit(LOG_ERR, "readeroverdb blocks: %s", sqlite3_errmsg(bdb));
	sqlite3_clear_bindings(blkStmt);
	if (!ok) { blkGroup = -1; return 0; }
    }
    off = (blkOff + 12 <= blkLen && (artno_t)readU(blkRaw + blkOff, 8) <= num) ? blkOff : 0;
    while (off + 12 <= blkLen) {
	artno_t n = (artno_t)readU(blkRaw + off, 8);
	uint32_t l = (uint32_t)readU(blkRaw + off + 8, 4);

	if (!l || off + 12 + l > blkLen)
	    break;
	if (n == num) { blkOff = off + 12 + l; *out = blkRaw + off + 12; *outLen = (int)l; return 1; }
	if (n > num) { blkOff = off; return 0; }
	off += 12 + l;
    }
    return 0;
}

/* Fetch the exact target and its identity in a single snapshot. The writer
 * checks that identity again before applying the authorization decision. */
int
OvSqliteCancelTarget(const char *group, const char *target, artno_t *number,
		     char *digest, OverStorePoint *p)
{
    int tries = 0, result;
    artno_t low, high;

    if (!OvSqliteNumbers(group, &low, &high, NULL))
	return OvSqliteFailed() ? -1 : 0;
again:
    result = -1;
    sqlite3_stmt *s = NULL;
    const unsigned char *data = NULL;
    const char *hex;
    int miss = 0;

    if (prepare(&s, "SELECT m.number,hex(a.digest),"
	    "(SELECT header FROM staging WHERE article_id=a.id),g.id " BY_ID NEWEST_FIRST) &&
	key(s, 1, group) && key(s, 2, target) && bindHash(s, target)) {
	switch (sqlite3_step(s)) {
	case SQLITE_DONE:
	    result = 1;
	    break;
	case SQLITE_ROW:
	    *number = sqlite3_column_int64(s, 0);
	    hex = (const char *)sqlite3_column_text(s, 1);
	    if (sqlite3_column_type(s, 2) != SQLITE_NULL) {
		data = sqlite3_column_blob(s, 2);
		p->headerLen = sqlite3_column_bytes(s, 2);
	    } else if (!findBlockHeader(sqlite3_column_int64(s, 3), *number, &data, &p->headerLen))
		miss = 1;
	    if (!miss && hex && strlen(hex) == 64 && data && p->headerLen > 0 &&
		p->headerLen <= OVER_HMAPSIZE / 2) {
		free(pointHeader);
		pointHeader = malloc(p->headerLen + 1);
		if (pointHeader) {
		    memcpy(digest, hex, 65);
		    memcpy(pointHeader, data, p->headerLen);
		    pointHeader[p->headerLen] = 0;
		    p->header = pointHeader;
		    result = 2;
		}
	    }
	    break;
	}
    }
    if (result < 0 && (!miss || tries))
	logit(LOG_ERR, "readeroverdb: %s: cannot read the target of a cancel, %s: %s",
	    group, target, miss ? "no header" : sqlite3_errmsg(db));
    sqlite3_finalize(s);
    if (miss && ++tries < 2) {
	blkGroup = -1;
	goto again;
    }
    return result;
}

/* Whether a call failed since the last time this was asked. */
int
OvSqliteFailed(void)
{
    int failed = storeFailed;

    storeFailed = 0;
    return failed;
}

int
OvSqliteBounds(const char *group, artno_t *low, artno_t high)
{
    int bound = key(bounds, 1, group) &&
	sqlite3_bind_int64(bounds, 2, *low) == SQLITE_OK &&
	sqlite3_bind_int64(bounds, 3, high) == SQLITE_OK;
    int found = bound && sqlite3_step(bounds) == SQLITE_ROW;

    if (found)
	*low = sqlite3_column_int64(bounds, 0);
    finish(bounds, group, bound);
    return found;
}

/* In live mode dactive.kp owns policy only. Read both watermarks from
 * one committed SQLite row, including on an established NNTP connection.
 * A group selection also needs the first visible number and empty state.
 * At LLONG_MAX there is no high + 1 to distinguish an empty group from
 * one last article. Resolve that tie in the same statement. */
int
OvSqliteNumbers(const char *group, artno_t *low, artno_t *high, int *empty)
{
    int bound = key(numbers, 1, group);
    int found = bound && sqlite3_step(numbers) == SQLITE_ROW;

    if (found) {
	*low = sqlite3_column_int64(numbers, empty ? 2 : 0);
	if (empty)
	    *empty = sqlite3_column_int(numbers, 3);
	*high = sqlite3_column_int64(numbers, 1);
    }
    finish(numbers, group, bound);
    return found;
}

void
OvSqliteIdentity(uint64_t *dev, uint64_t *ino)
{
    *dev = device;
    *ino = inode;
}

/* Rows already hidden at conversion stay absent. Apply the reader's
 * current age limit to the surviving rows as the snapshot ages. */
static sqlite3_int64
cutoff(const char *group, const TimeRestrict *tr)
{
    OverExpire oe;
    int seconds;
    sqlite3_int64 since = tr ? tr->tr_Time : LLONG_MIN;

    GetOverExpire(group, &oe);
    seconds = oe.oe_LimitDays * 24.0 * 60.0 * 60.0;	/* rounded as ov_LimitSecs */
    if (seconds > 0 && since < CurTime.tv_sec - seconds)
	since = CurTime.tv_sec - seconds;
    return since;
}

/* Find a candidate by number in either direction. Count hidden rows
 * against the pass budget. A negative result asks the caller to yield. */
int
OvSqliteSeek(const char *group, artno_t *cursor, artno_t limit, int forward)
{
    sqlite3_stmt *s = adjacent[forward];
    sqlite3_int64 since = cutoff(group, NULL);
    int result = 0;
    int count = 0;
    int bound = key(s, 1, group) &&
	sqlite3_bind_int64(s, 2, forward ? *cursor : limit) == SQLITE_OK &&
	sqlite3_bind_int64(s, 3, forward ? limit : *cursor) == SQLITE_OK;

    if (bound) {
	while (sqlite3_step(s) == SQLITE_ROW) {
	    *cursor = sqlite3_column_int64(s, 0);
	    if (sqlite3_column_int64(s, 1) >= since) {
		result = 1;
		break;
	    }
	    if (*cursor == limit)
		break;
	    *cursor += forward ? 1 : -1;
	    if (++count == 256) {
		result = -1;
		break;
	    }
	}
    }
    finish(s, group, bound);
    return result;
}

artno_t
OvSqliteFind(const char *group, const char *msgid, artno_t maxScan)
{
    sqlite3_stmt *s = findId;
    artno_t number = -1;
    artno_t seen = 0;
    int rc, bound;

    if (maxScan <= 0)
	maxScan = LLONG_MAX;
again:
    /* The converter indexed the last Message-ID as a complete BLOB.
     * maxScan counts numbers (holes included), not matching rows. */
    bound = key(s, 1, group) && key(s, 2, msgid) &&
	sqlite3_bind_int64(s, 3, maxScan) == SQLITE_OK &&
	sqlite3_bind_int64(s, 4, cutoff(group, NULL)) == SQLITE_OK &&
	(!DOpts.ReaderOverLive || bindHash(s, msgid));
    if (bound) {
	while ((rc = sqlite3_step(s)) == SQLITE_ROW) {
	    if (sqlite3_column_type(s, 0) != SQLITE_NULL &&
		sqlite3_column_int64(s, 0) > number)
		number = sqlite3_column_int64(s, 0);
	    /* more headers with this Message-ID than numbers to look at: go by number */
	    if (s == findId && ++seen > sqlite3_column_int64(s, 1)) {
		finish(s, group, 1);
		s = scanId;
		number = -1;
		goto again;
	    }
	}
	if (rc != SQLITE_DONE)
	    number = -1;
    }
    finish(s, group, bound);
    return number;
}

typedef struct {
    artno_t number;
    OverStorePoint point;
} Row;

/* Copy a bounded page, always allowing one whole header. The caller
 * resumes after the last row it actually emitted, never by OFFSET. */
static int
readPage(const char *group, artno_t first, artno_t last, const TimeRestrict *tr,
	 Row *rows, int limit)
{
    sqlite3_int64 since = group ? cutoff(group, tr) : 0;
    int tries = 0;
again:;
    int count = 0, bytes = 0, rc = SQLITE_DONE;

    if (!group)
	return 0;
    if (!key(lookup, 1, group) ||
	sqlite3_bind_int64(lookup, 2, first) != SQLITE_OK ||
	sqlite3_bind_int64(lookup, 3, last) != SQLITE_OK ||
	sqlite3_bind_int64(lookup, 4, since) != SQLITE_OK) {
	finish(lookup, group, 0);
	return -1;
    }
    while (count < limit && bytes < PAGE_BYTES &&
	   (rc = sqlite3_step(lookup)) == SQLITE_ROW) {
	OverStorePoint *p = &rows[count].point;
	sqlite3_int64 rcvd = sqlite3_column_int64(lookup, 1);
	const unsigned char *data = NULL;
	int len = 0;
	char *copy;

	rows[count].number = sqlite3_column_int64(lookup, 0);
	if (rcvd < since || (!DOpts.ReaderOverLive && sqlite3_column_type(lookup, 4) == SQLITE_NULL)) {
	    p->header = NULL;
	    ++count;
	    continue;
	}
	int fromStaged = 0;
	if (sqlite3_column_type(lookup, 4) != SQLITE_NULL) {
	    data = sqlite3_column_blob(lookup, 4);
	    len = sqlite3_column_bytes(lookup, 4);
	} else if (!findBlockHeader(sqlite3_column_int64(lookup, 7), rows[count].number, &data, &len)) {
	    if (sqlite3_bind_int64(stagedHdr, 1, sqlite3_column_int64(lookup, 8)) == SQLITE_OK &&
		sqlite3_step(stagedHdr) == SQLITE_ROW) {
		data = sqlite3_column_blob(stagedHdr, 0);
		len = sqlite3_column_bytes(stagedHdr, 0);
		fromStaged = 1;
	    } else {
		finish(stagedHdr, group, 1);
		if (!storeFailed && ++tries < 3) {	/* packed since the look-up */
		    finish(lookup, group, 1);
		    while (count) free((void *)rows[--count].point.header);
		    blkGroup = -1;
		    goto again;
		}
		if (!storeFailed)
		    logit(LOG_ERR, "readeroverdb: %s: no header for article %lld",
			group, rows[count].number);
		storeFailed = 1;
		rc = SQLITE_ERROR; break;
	    }
	}
	if (!data || len <= 0 || len > OVER_HMAPSIZE / 2 ||
	    !(copy = malloc((size_t)len + 1))) {
	    if (fromStaged) finish(stagedHdr, group, 1);
	    logit(LOG_ERR, "readeroverdb: cannot copy header in %s", group);
	    storeFailed = 1;
	    rc = SQLITE_ERROR;
	    break;
	}
	memcpy(copy, data, len);
	if (fromStaged) finish(stagedHdr, group, 1);
	copy[len] = 0;
	p->header = copy;
	p->headerLen = len;
	p->timeRcvd = (int)rcvd;
	p->articleSize = sqlite3_column_int(lookup, 2);
	p->lines = sqlite3_column_int(lookup, 3);
	p->groupIteration = sqlite3_column_int(lookup, 5);
	p->groupEnd = sqlite3_column_int64(lookup, 6);
	bytes += len;
	++count;
    }
    finish(lookup, group, 1);
    if (rc != SQLITE_ROW && rc != SQLITE_DONE) {
	while (count)
	    free((void *)rows[--count].point.header);
	return -1;
    }
    return count;
}

int
OvSqlitePoint(const char *group, artno_t number, OverStorePoint *point)
{
    Row row;

    if (readPage(group, number, number, NULL, &row, 1) != 1 || !row.point.header)
	return 0;
    free(pointHeader);
    *point = row.point;
    pointHeader = (char *)point->header;
    return 1;
}

int
OvSqliteRange(OverStoreRange *range)
{
    Row rows[PAGE_ROWS];

    while (!range->done && range->next <= range->last) {
	int i, count;
	int paused = 0;

	count = readPage(range->group, range->next, range->last,
			 range->timeRestrict, rows, PAGE_ROWS);
	if (count < 0)
	    return 0;
	if (!count) {
	    range->next = range->last;
	    break;
	}
	for (i = 0; i < count; ++i) {
	    OverStorePoint *p = &rows[i].point;

	    if (!paused)
		range->next = rows[i].number;	/* skip any preceding hole */
	    if (!paused && !range->canContinue(range->context))
		paused = 1;
	    if (!paused) {
		if (p->header)
		    range->emit(range->context, rows[i].number, p->header,
				p->headerLen, p->articleSize, p->lines);
		if (rows[i].number == range->last)
		    range->done = 1;
		else
		    range->next = rows[i].number + 1;
	    }
	    free((void *)p->header);
	}
	if (paused || range->done)
	    return 1;
    }
    range->done = 1;
    return 1;
}
#endif
