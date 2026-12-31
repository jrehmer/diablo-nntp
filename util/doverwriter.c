/*
 * DOVS 4. One local owner, one transaction per ready set. The only
 * positive feed reply is sent after the enclosing FULL commit.
 * Headers land in staging and pack per group into <db>.blocks (64 KiB pages).
 * Per-group expiry uses dexpire.ctl 'x' via lib/expire.c (--expire-ctl).
 */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "lib/defs.h"
#include <limits.h>
#include <poll.h>
#include <stdint.h>
#ifdef __sun
#include <ucred.h>
#endif
#include <openssl/rand.h>
#include <openssl/sha.h>
#include <sqlite3.h>
#include <zlib.h>

#define MAX_BODY (1024 * 1024)
#define MAX_HEADER (512 * 1024)
#define MAX_GROUPS 4096
#define CLIENTS 64
#define VECTOR 64
#define COMMIT 1024		/* articles in one transaction */
#define COMMIT_BYTES (16 * MAX_BODY)
#define PREFIX 24
#define CHECKPOINT 16384	/* pages in main WAL, 64 MiB */
#define BCHECKPOINT 1024	/* pages in blocks WAL, 64 MiB */
#define WAL_LIMIT (256 * MAX_BODY)
#define RETIRE 256		/* articles in one step without a feed */
#define BLOCK_ARTS 128		/* max headers per packed block */
#define BLOCK_RAW (128 * 1024)	/* target raw bytes per block */
#define BLOCK_COMP (60 * 1024)	/* compressed cap for multi-entry blocks (< 1 64 KiB page) */
#define PACK_MIN 32		/* minimum staged headers per group to pack when idle */
#define PACK_AGE (4 * 3600)	/* pack a quiet group once its oldest staged row is this old */
#define TRIM_PASS 16		/* max partially expired blocks rewritten in one purge pass */
#ifndef STAGING_CAP
#define STAGING_CAP 24576	/* keep staging (~24 MB) well inside live.db's 128 MB cache */
#endif
#ifndef RUN
#define RUN 12			/* 2^12 articles have their keys in a new run */
#endif
#define HASH 47			/* bits of a Message-ID's hash, six bytes in a row */

typedef sqlite3_int64 Number;
typedef unsigned char Byte;
typedef struct {
    const void *data;
    Number value;       /* blob length if data != NULL */
} Value;
typedef struct {
    Byte *body;
    size_t len;
    int feed;		/* offers with the same number stay in order, 0: alone */
    char result;
} Offer;

static sqlite3 *db, *bdb;
static int lockfd = -1;
static struct stat identity;
static volatile sig_atomic_t stopping;
static int broken;		/* stop, and exit with 1 */
static int told;		/* the log has a reason */
static Number packGen, expGen, bExpGen, staged, stagedSincePack, cleanAid;
static int packDirty;
static void (*stepHook)(const char *);
static Byte *compBuf, *rawBuf;
static size_t compCap, rawCap;
static int useExpireCtl;
static Number defaultRetention;

/* The reason why something is not done. */
static int
refuse(const char *fmt, ...)
{
    va_list ap;
    fputs("doverwriter: ", stderr);
    va_start(ap, fmt);
    vfprintf(stderr, fmt, ap);
    va_end(ap);
    fputc('\n', stderr);
    told = 1;
    return 0;
}

static const char *
sqlError(sqlite3 *c)
{
    int rc = c ? sqlite3_errcode(c) : SQLITE_OK;
    return rc == SQLITE_OK || rc == SQLITE_ROW || rc == SQLITE_DONE ? NULL : sqlite3_errmsg(c);
}

static Number
dueAt(Number rcvd, Number ret)
{
    return rcvd > INT64_MAX - ret ? INT64_MAX : rcvd + ret;
}

static Number
groupRetention(const char *name, Number defSecs)
{
    OverExpire oe;
    GetOverExpire(name, &oe);
    if (oe.oe_ExpireDays > 0.0) {
	Number secs = (Number)(oe.oe_ExpireDays * 86400.0);
	if (secs > 0)
	    return secs < defSecs ? secs : defSecs;
    }
    return defSecs;
}

static int
loadExpirePolicy(const char *path, Number days)
{
    FILE *fi = fopen(path, "r");
    OverExpire *longest = NULL;
    int hasA = 0;
    if (!fi) {
	fprintf(stderr, "doverwriter: cannot open %s: %s\n", path, strerror(errno));
	return 0;
    }
    LogSyslogOnly = 1;
    LogCopyFd = STDERR_FILENO;
    loadExpireCtl(fi);
    if (ferror(fi)) {	/* the rules that are missing could keep articles longer */
	fclose(fi);
	return refuse("cannot read %s", path);
    }
    fclose(fi);
    if (OvExIgnored)
	return refuse("%s: %d of its lines cannot be used, see above", path, OvExIgnored);
    defaultRetention = days * 86400;
    for (OverExpire *ov = OvExBase; ov; ov = ov->oe_Next) {
	if (ov->oe_InitArts != -2)
	    hasA = 1;
	if (ov->oe_ExpireDays != -2.0 && !(ov->oe_ExpireDays > 0.0)) {
	    fprintf(stderr, "doverwriter: dexpire.ctl x=%.6g for %s (never expire) is not supported with --retention-days\n",
		ov->oe_ExpireDays, ov->oe_Wild);
	    return 0;
	}
	if (ov->oe_ExpireDays > 0.0 && (!longest || ov->oe_ExpireDays > longest->oe_ExpireDays))
	    longest = ov;
    }
    if (longest && (!(longest->oe_ExpireDays <= (double)days) ||
	(Number)(longest->oe_ExpireDays * 86400.0) > defaultRetention)) {
	fprintf(stderr, "doverwriter: --retention-days %lld is shorter than dexpire.ctl x=%.6g for %s\n",
	    (long long)days, longest->oe_ExpireDays, longest->oe_Wild);
	return 0;
    }
    /* :a (oe_InitArts) article-count limit is reserved here; not applied yet. */
    if (hasA)
	fprintf(stderr, "doverwriter: dexpire.ctl 'a' article-count limit is not applied yet\n");
    useExpireCtl = 1;
    return 1;
}

/*
 * article has one row per Message-ID; empty digest means 0 memberships (cancel
 * or its target). Headers land in staging and pack per group into <db>.blocks.
 */
static const char schema[] =
    "PRAGMA application_id=1146050131; PRAGMA user_version=4;"
    "CREATE TABLE snapshot(id INTEGER PRIMARY KEY CHECK(id=1),as_of INTEGER NOT NULL,"
    "token BLOB NOT NULL,pack_gen INTEGER NOT NULL,exp_gen INTEGER NOT NULL);"
    "CREATE TABLE newsgroup(id INTEGER PRIMARY KEY,name BLOB NOT NULL UNIQUE,"
    "low INTEGER NOT NULL,high INTEGER NOT NULL,first INTEGER NOT NULL,"
    "iteration INTEGER NOT NULL,packed INTEGER NOT NULL);"
    "CREATE TABLE origin(name BLOB PRIMARY KEY,low INTEGER NOT NULL,"
    "high INTEGER NOT NULL) WITHOUT ROWID;"
    "CREATE TABLE article(id INTEGER PRIMARY KEY,message_id BLOB,received INTEGER NOT NULL,"
    "request BLOB NOT NULL,digest BLOB NOT NULL);"
    "CREATE TABLE staging(article_id INTEGER PRIMARY KEY REFERENCES article(id),"
    "keep INTEGER NOT NULL,header BLOB NOT NULL);"
    "CREATE TABLE membership(group_id INTEGER NOT NULL REFERENCES newsgroup(id),"
    "number INTEGER NOT NULL CHECK(number>=1),article_id INTEGER NOT NULL REFERENCES article(id),"
    "received INTEGER NOT NULL,article_size INTEGER NOT NULL,lines INTEGER NOT NULL,"
    "PRIMARY KEY(group_id,number)) WITHOUT ROWID;"
    "CREATE TABLE run(id INTEGER PRIMARY KEY,merged INTEGER);"
    "CREATE TABLE lookup(run INTEGER NOT NULL,hash INTEGER NOT NULL,article INTEGER NOT NULL,"
    "PRIMARY KEY(run,hash,article)) WITHOUT ROWID;";

static const char bschema[] =
    "PRAGMA page_size=65536; PRAGMA application_id=1146050131; PRAGMA user_version=4;"
    "CREATE TABLE meta(id INTEGER PRIMARY KEY CHECK(id=1),"
    "token BLOB NOT NULL,pack_gen INTEGER NOT NULL,exp_gen INTEGER NOT NULL);"
    "CREATE TABLE block(group_id INTEGER NOT NULL,first_num INTEGER NOT NULL,"
    "last_num INTEGER NOT NULL,first_rcvd INTEGER NOT NULL,data BLOB NOT NULL,"
    "PRIMARY KEY(group_id,first_num));";

static int
execOn(sqlite3 *c, const char *text)
{
    if (sqlite3_exec(c, text, NULL, NULL, NULL) == SQLITE_OK)
	return 1;
    return refuse("%s", sqlite3_errmsg(c));
}

static int
execSQL(const char *text)
{
    return execOn(db, text);
}

static int
scalar(sqlite3 *conn, const char *sql, const char *expected)
{
    sqlite3_stmt *s = NULL;
    int ok = sqlite3_prepare_v2(conn, sql, -1, &s, NULL) == SQLITE_OK;
    if (ok) {
	int rc = sqlite3_step(s);
	if (expected == NULL)
	    ok = rc == SQLITE_DONE;
	else
	    ok = rc == SQLITE_ROW && sqlite3_column_text(s, 0) &&
		!strcmp((const char *)sqlite3_column_text(s, 0), expected) &&
		sqlite3_step(s) == SQLITE_DONE;
    }
    sqlite3_finalize(s);
    return ok;
}

static int
formatOK(sqlite3 *conn, const char *version)
{
    return scalar(conn, "PRAGMA application_id", "1146050131" /* DOVS */) &&
	scalar(conn, "PRAGMA user_version", version) &&
	scalar(conn, "SELECT id FROM snapshot", "1");
}

static int
clearPath(const char *path, int source)
{
    const char *suffix[] = { "", "-journal", "-wal", "-shm" };
    char file[PATH_MAX];
    struct stat st;
    for (int i = source; i < 4; ++i) {
	if (snprintf(file, sizeof(file), "%s%s", path, suffix[i]) >= (int)sizeof(file))
	    return 0;
	if (lstat(file, &st) == 0)
	    return refuse("%s must not exist", file);
	if (errno != ENOENT)
	    return refuse("cannot use %s: %s", file, strerror(errno));
    }
    return 1;
}

static uint64_t
unpack(const Byte *p, int n)
{
    uint64_t v = 0;
    while (n--)
	v = (v << 8) | *p++;
    return v;
}

static void
packU(Byte *p, uint64_t v, int n)
{
    while (n--) { p[n] = (Byte)v; v >>= 8; }
}

static int
growBuf(Byte **buf, size_t *cap, size_t need)
{
    if (need <= *cap) return 1;
    size_t nc = *cap * 2 < need ? need : *cap * 2;
    Byte *nb = realloc(*buf, nc);
    if (!nb) return 0;
    *buf = nb; *cap = nc;
    return 1;
}

static int
compressBlock(const Byte *raw, size_t rawLen, Byte **out, size_t *outLen)
{
    uLongf dst = compressBound((uLong)rawLen);
    if (!growBuf(&compBuf, &compCap, (size_t)dst + 4)) return 0;
    packU(compBuf, (uint64_t)rawLen, 4);
    if (compress2(compBuf + 4, &dst, raw, (uLong)rawLen, Z_BEST_SPEED) != Z_OK) return 0;
    *out = compBuf; *outLen = (size_t)dst + 4;
    return 1;
}

/* 0: the block is damaged, -1: no memory. */
static int
decompressBlock(const Byte *blob, size_t blen, Byte **out, size_t *outLen)
{
    uLongf rawLen = (blob && blen > 4) ? (uLongf)unpack(blob, 4) : 0;
    if (rawLen < 12 || rawLen > 4 * 1024 * 1024)
	return 0;
    if (!growBuf(&rawBuf, &rawCap, (size_t)rawLen))
	return -1;
    int rc = uncompress(rawBuf, &rawLen, blob + 4, (uLong)(blen - 4));
    if (rc != Z_OK)
	return rc == Z_MEM_ERROR ? -1 : 0;
    *out = rawBuf; *outLen = (size_t)rawLen;
    return 1;
}

static int
readMeta(sqlite3 *c, const char *sql, Byte tok[16], Number *pg, Number *eg)
{
    sqlite3_stmt *s = NULL;
    const void *b;
    int ok = sqlite3_prepare_v2(c, sql, -1, &s, NULL) == SQLITE_OK &&
	sqlite3_step(s) == SQLITE_ROW && (b = sqlite3_column_blob(s, 0)) &&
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

static const char unpFill[] =
    "INSERT INTO unp SELECT m.group_id,count(*),min(m.article_id),min(m.received) FROM staging s "
    "JOIN membership m INDEXED BY membership_by_article ON m.article_id=s.article_id "
    "JOIN newsgroup g ON g.id=m.group_id WHERE s.keep=0 AND m.number>g.packed GROUP BY m.group_id";
static int packPass(int mode, Number now), reconcilePack(void), purgeBlocks(void);
static void resetCache(void);

/* As in dreaderd/ovsqlite.c. A look-up compares the whole Message-ID too. */
static Number
hashOf(const void *id, size_t len)
{
    Byte sum[SHA256_DIGEST_LENGTH];
    SHA256(id, len, sum);
    return (Number)(unpack(sum, 8) >> (64-HASH));
}

static void
hashSQL(sqlite3_context *ctx, int n, sqlite3_value **v)
{
    (void)n;
    sqlite3_result_int64(ctx, hashOf(sqlite3_value_blob(v[0]), sqlite3_value_bytes(v[0])));
}

static int
initialize(const char *source, const char *path, const char *dir)
{
    sqlite3 *src = NULL;
    sqlite3_stmt *insS = NULL, *insM = NULL;
    char tmp[PATH_MAX], btmp[PATH_MAX], bpath[PATH_MAX], *attach = NULL;
    Byte tok[16];
    const char *err;
    int fd, bfd, ok = 0;
    if (snprintf(bpath, sizeof(bpath), "%s.blocks", path) >= (int)sizeof(bpath) ||
	!clearPath(source, 1) || !clearPath(path, 0) || !clearPath(bpath, 0) ||
	RAND_bytes(tok, sizeof(tok)) != 1 ||
	snprintf(tmp, sizeof(tmp), "%s/.dovs-XXXXXX", dir) >= (int)sizeof(tmp) ||
	snprintf(btmp, sizeof(btmp), "%s/.dovb-XXXXXX", dir) >= (int)sizeof(btmp))
	return 0;
    /* The sorts of all rows go to files, and /tmp can be memory too (D-746).
     * Before the first call of SQLite: it can read the variable only then.
     * SQLite passes over a directory that it cannot use without a word. */
    const char *sorts = getenv("SQLITE_TMPDIR");
    struct stat st;
    if (!sorts || !*sorts) {
	if (setenv("SQLITE_TMPDIR", sorts = dir, 1) != 0)
	    return refuse("cannot set SQLITE_TMPDIR: %s", strerror(errno));
    } else if (stat(sorts, &st) == 0 && !S_ISDIR(st.st_mode))
	return refuse("cannot use SQLITE_TMPDIR %s: no directory", sorts);
    else if (access(sorts, W_OK | X_OK) != 0)
	return refuse("cannot use SQLITE_TMPDIR %s: %s", sorts, strerror(errno));
    if (sqlite3_open_v2(source, &src, SQLITE_OPEN_READONLY, NULL) != SQLITE_OK ||
	!formatOK(src, "1") || !scalar(src, "PRAGMA journal_mode", "delete")) {
	err = sqlError(src);
	refuse("%s is no snapshot of doverstore.py: %s", source, err ? err : "another format");
	sqlite3_close(src);
	return 0;
    }
    if ((fd = mkstemp(tmp)) < 0 || (bfd = mkstemp(btmp)) < 0) {
	refuse("cannot make a file in %s: %s", dir, strerror(errno));
	if (fd >= 0) { close(fd); unlink(tmp); }
	sqlite3_close(src);
	return 0;
    }
    close(fd);
    close(bfd);
    if (sqlite3_open_v2(tmp, &db, SQLITE_OPEN_READWRITE, NULL) != SQLITE_OK ||
	sqlite3_open_v2(btmp, &bdb, SQLITE_OPEN_READWRITE, NULL) != SQLITE_OK ||
	sqlite3_create_function(db, "hash", 1, SQLITE_UTF8 | SQLITE_DETERMINISTIC,
	    NULL, hashSQL, NULL, NULL) != SQLITE_OK ||
	!(attach = sqlite3_mprintf("ATTACH %Q AS old", source)) || !execSQL(attach) ||
	!execSQL("PRAGMA page_size=4096; PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF; PRAGMA temp_store=FILE; PRAGMA cache_size=-131072; BEGIN") ||
	!execSQL(schema) || !execOn(bdb, "PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF; PRAGMA temp_store=MEMORY; PRAGMA cache_size=-131072; BEGIN") || !execOn(bdb, bschema) ||
	sqlite3_prepare_v2(db, "INSERT INTO snapshot SELECT id,as_of,?,0,0 FROM old.snapshot", -1, &insS, NULL) != SQLITE_OK ||
	sqlite3_bind_blob(insS, 1, tok, sizeof(tok), SQLITE_STATIC) != SQLITE_OK || sqlite3_step(insS) != SQLITE_DONE ||
	sqlite3_prepare_v2(bdb, "INSERT INTO meta VALUES (1,?,0,0)", -1, &insM, NULL) != SQLITE_OK ||
	sqlite3_bind_blob(insM, 1, tok, sizeof(tok), SQLITE_STATIC) != SQLITE_OK || sqlite3_step(insM) != SQLITE_DONE ||
	!execSQL("INSERT INTO newsgroup SELECT id,name,low,high,first,iteration,0 FROM old.newsgroup;"
	    "INSERT INTO origin SELECT name,low,high FROM newsgroup;"
	    "INSERT INTO article SELECT id-n-1,message_id,coalesce((SELECT max(received) "
	    "FROM old.membership WHERE article_id=a.id),0),x'',"
	    "CASE WHEN EXISTS (SELECT 1 FROM old.membership WHERE article_id=a.id) THEN digest ELSE x'' END "
	    "FROM (SELECT max(id) AS n FROM old.article) CROSS JOIN old.article a;"
	    "INSERT INTO staging SELECT id-n-1,0,header FROM (SELECT max(id) AS n FROM old.article) "
	    "CROSS JOIN old.article a WHERE EXISTS (SELECT 1 FROM old.membership WHERE article_id=a.id);"
	    "INSERT INTO membership SELECT group_id,number,article_id-n-1,received,article_size,lines "
	    "FROM (SELECT max(id) AS n FROM old.article) CROSS JOIN old.membership;"
	    "CREATE INDEX membership_by_article ON membership(article_id,group_id,number);"
	    "CREATE INDEX article_time ON article(received);"
	    "INSERT INTO lookup SELECT -1,hash(message_id),id FROM article "
	    "WHERE message_id IS NOT NULL ORDER BY 2;"
	    "INSERT INTO run SELECT -1,0 WHERE EXISTS (SELECT 1 FROM lookup);"
	    "COMMIT; DETACH old;"
	    "CREATE TEMP TABLE unp(id INTEGER PRIMARY KEY,n INTEGER NOT NULL,first_aid INTEGER NOT NULL,first_rcvd INTEGER NOT NULL);"
	    "CREATE INDEX temp.unp_n ON unp(n); CREATE INDEX temp.unp_old ON unp(first_aid); CREATE INDEX temp.unp_rcvd ON unp(first_rcvd);") || !execSQL(unpFill) ||
	!execOn(bdb, "COMMIT"))
	goto out;
    packGen = 0; cleanAid = INT64_MIN;
    int pr;
    while ((pr = packPass(1, 0)) > 0) {}
    if (pr < 0 || !execSQL("PRAGMA synchronous=FULL; PRAGMA journal_mode=DELETE; UPDATE snapshot SET pack_gen=0") ||
	!execOn(bdb, "PRAGMA synchronous=FULL; PRAGMA journal_mode=DELETE; UPDATE meta SET pack_gen=0") ||
	!scalar(db, "PRAGMA integrity_check", "ok") || !scalar(db, "PRAGMA foreign_key_check", NULL) ||
	!scalar(bdb, "PRAGMA integrity_check", "ok") ||
	!scalar(db, "PRAGMA journal_mode=WAL", "wal") || !scalar(bdb, "PRAGMA journal_mode=WAL", "wal"))
	goto out;
    ok = 1;
out:
    if (!ok && sqlite3_errcode(db) == SQLITE_FULL)
	refuse("no room left in %s or, for the sorts, in %s", dir, sorts);
    resetCache();
    sqlite3_finalize(insS); sqlite3_finalize(insM);
    sqlite3_free(attach); sqlite3_close(src);
    if (!ok && !told) {
	if (!(err = sqlError(db)) && !(err = sqlError(bdb)))
	    err = "a check of the new files failed";
	refuse("%s", err);
    }
    if (sqlite3_close(bdb) != SQLITE_OK) ok = 0;
    if (sqlite3_close(db) != SQLITE_OK) ok = 0;
    bdb = db = NULL;
    if (ok) {
	ok = clearPath(path, 0) && clearPath(bpath, 0);
	if (ok && link(btmp, bpath) != 0)
	    ok = refuse("cannot make %s: %s", bpath, strerror(errno));
	if (ok && link(tmp, path) != 0) {
	    ok = refuse("cannot make %s: %s", path, strerror(errno));
	    unlink(bpath);
	}
    }
    if ((unlink(tmp) | unlink(btmp)) < 0) ok = 0;
    if (ok) {
	fd = open(dir, O_RDONLY | O_DIRECTORY);
	ok = fd >= 0 && fsync(fd) == 0;
	if (!ok) refuse("cannot sync %s: %s", dir, strerror(errno));
	if (fd >= 0) close(fd);
    }
    return ok;
}

static int loadState(void);

/* A checkpoint sets the size of the database each time, mostly to what it
 * is. ZFS locks the whole file for that and waits until nobody reads it. */
static int
setSize(int fd, off_t size)
{
    struct stat st;
    return !fstat(fd, &st) && st.st_size == size ? 0 : ftruncate(fd, size);
}

static int
ownFile(const char *file, struct stat *st)
{
    if (lstat(file, st))
	return refuse("cannot use %s: %s", file, strerror(errno));
    if (!S_ISREG(st->st_mode) || st->st_uid != geteuid())
	return refuse("%s is not a regular file of the user that runs doverwriter", file);
    if (st->st_nlink != 1)
	return refuse("%s has a second hard link, remove the other name first", file);
    return 1;
}

static int
owner(const char *path)
{
    char lock[PATH_MAX], bpath[PATH_MAX];
    struct stat bst;
    Byte tok[16], btok[16];
    Number bpg = 0, beg = 0;
    sqlite3_vfs *vfs = sqlite3_vfs_find(NULL);
    if (vfs && vfs->iVersion >= 3)
	vfs->xSetSystemCall(vfs, "ftruncate", (sqlite3_syscall_ptr)setSize);
    if (!ownFile(path, &identity) ||
	snprintf(bpath, sizeof(bpath), "%s.blocks", path) >= (int)sizeof(bpath) || !ownFile(bpath, &bst) ||
	snprintf(lock, sizeof(lock), "%s.lock", path) >= (int)sizeof(lock))
	return 0;
    lockfd = open(lock, O_RDWR | O_CREAT | O_NOFOLLOW, 0600);
    if (lockfd < 0)
	return refuse("cannot open %s: %s", lock, strerror(errno));
    if (flock(lockfd, LOCK_EX | LOCK_NB))
	return refuse("cannot lock %s, is another writer running?", lock);
    if (sqlite3_open_v2(path, &db, SQLITE_OPEN_READWRITE, NULL) != SQLITE_OK ||
	sqlite3_open_v2(bpath, &bdb, SQLITE_OPEN_READWRITE, NULL) != SQLITE_OK ||
	sqlite3_busy_timeout(db, 1000) != SQLITE_OK || sqlite3_busy_timeout(bdb, 1000) != SQLITE_OK ||
	!formatOK(db, "4") || !scalar(db, "PRAGMA journal_mode", "wal") ||
	!scalar(bdb, "PRAGMA application_id", "1146050131") || !scalar(bdb, "PRAGMA user_version", "4") ||
	!scalar(bdb, "PRAGMA journal_mode", "wal") || !scalar(bdb, "PRAGMA page_size", "65536") ||
	!readMeta(db, "SELECT token,pack_gen,exp_gen FROM snapshot", tok, &packGen, &expGen) ||
	!readMeta(bdb, "SELECT token,pack_gen,exp_gen FROM meta", btok, &bpg, &beg)) {
	return refuse("no complete DOVS 4 store, convert the overview again with init");
    }
    if (memcmp(tok, btok, 16) != 0 || bpg < packGen || bpg > packGen + 1 || beg > expGen || beg + 1 < expGen) {
	return refuse("database and blocks file do not match or are from different times");
    }
    bExpGen = beg; packDirty = 0; stagedSincePack = 0; cleanAid = INT64_MIN;
    if (!execSQL("PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL; PRAGMA temp_store=MEMORY;"
	    "PRAGMA journal_size_limit=268435456; PRAGMA cache_size=-131072;"
	    "CREATE TEMP TABLE gone(id INTEGER PRIMARY KEY);"
	    "CREATE TEMP TABLE touched(id INTEGER PRIMARY KEY);"
	    "CREATE TEMP TABLE dirty_exp(id INTEGER PRIMARY KEY);"
	    "CREATE TEMP TABLE blk_min(id INTEGER PRIMARY KEY,last_num INTEGER NOT NULL);"
	    "CREATE TEMP TABLE gret(id INTEGER PRIMARY KEY,ret INTEGER NOT NULL,next_due INTEGER NOT NULL);"
	    "CREATE INDEX temp.gret_due ON gret(next_due);"
	    "CREATE TEMP TABLE unp(id INTEGER PRIMARY KEY,n INTEGER NOT NULL,first_aid INTEGER NOT NULL,first_rcvd INTEGER NOT NULL);"
	    "CREATE INDEX temp.unp_n ON unp(n); CREATE INDEX temp.unp_old ON unp(first_aid); CREATE INDEX temp.unp_rcvd ON unp(first_rcvd);"
	    "BEGIN IMMEDIATE; COMMIT") ||
	!execOn(bdb, "PRAGMA synchronous=FULL; PRAGMA temp_store=MEMORY; PRAGMA secure_delete=OFF;"
	    "PRAGMA journal_size_limit=268435456; PRAGMA cache_size=-131072; BEGIN IMMEDIATE; COMMIT") ||
	sqlite3_wal_autocheckpoint(db, CHECKPOINT) != SQLITE_OK ||
	sqlite3_wal_autocheckpoint(bdb, BCHECKPOINT) != SQLITE_OK ||
	!scalar(db, "PRAGMA foreign_keys", "1") || !scalar(db, "PRAGMA synchronous", "2") ||
	!scalar(bdb, "PRAGMA synchronous", "2") || !loadState())
	return 0;
    if (bpg == packGen + 1 && !reconcilePack())
	return 0;
    if (beg + 1 == expGen) {
	if (!execSQL("INSERT OR IGNORE INTO dirty_exp SELECT id FROM newsgroup") || !purgeBlocks())
	    return 0;
	bExpGen = expGen;
    }
    return 1;
}

/* Fixed SQL only. The next statement releases the preceding row. Any
 * SQLite error poisons this transaction, including automatic rollback. */
static struct {
    sqlite3 *conn;
    const char *sql;
    sqlite3_stmt *stmt;
} cache[128];
static sqlite3_stmt *row;
static int failed;

#define INT(v) ((Value){NULL, (v)})
#define BLOB(p,n) ((Value){(p), (n)})
#define TEXT(p) BLOB(p, strlen(p))
#define SQL(q,...) stepSQL(db, q, (Value[]){{NULL,0}, __VA_ARGS__}, \
    sizeof((Value[]){{NULL,0}, __VA_ARGS__}) / sizeof(Value) - 1)
#define BSQL(q,...) stepSQL(bdb, q, (Value[]){{NULL,0}, __VA_ARGS__}, \
    sizeof((Value[]){{NULL,0}, __VA_ARGS__}) / sizeof(Value) - 1)

static void
resetRow(void)
{
    if (row) {
	sqlite3_reset(row);
	sqlite3_clear_bindings(row);
	row = NULL;
    }
}

static int
stepSQL(sqlite3 *c, const char *sql, const Value *args, int count)
{
    int rc = SQLITE_ERROR;
    resetRow();
    if (failed)
	return 0;
    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]); ++i) {
	if (!cache[i].sql) {
	    if (sqlite3_prepare_v2(c, sql, -1, &cache[i].stmt, NULL) != SQLITE_OK)
		break;
	    cache[i].conn = c;
	    cache[i].sql = sql;
	}
	if (cache[i].conn == c && cache[i].sql == sql) {
	    row = cache[i].stmt;
	    break;
	}
    }
    if (!row || sqlite3_bind_parameter_count(row) != count)
	goto error;
    for (int i = 1; i <= count; ++i) {
	Value v = args[i];
	rc = v.data ? sqlite3_bind_blob(row, i, v.data, (int)v.value, SQLITE_TRANSIENT)
		    : sqlite3_bind_int64(row, i, v.value);
	if (rc != SQLITE_OK)
	    goto error;
    }
    rc = sqlite3_step(row);
    if (rc == SQLITE_ROW)
	return 1;
    if (rc == SQLITE_DONE) {
	resetRow();
	return 0;
    }
error:
    fprintf(stderr, "overview transaction failed: %s\n", sqlite3_errmsg(c));
    failed = 1;
    resetRow();
    return 0;
}

static void
resetCache(void)
{
    resetRow();
    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]); ++i) {
	sqlite3_finalize(cache[i].stmt);
	cache[i].conn = NULL;
	cache[i].sql = NULL;
	cache[i].stmt = NULL;
    }
}

static void
shutdownDB(void)
{
    resetCache();
    sqlite3_close(bdb); sqlite3_close(db); bdb = db = NULL;
    free(compBuf); free(rawBuf); compBuf = rawBuf = NULL; compCap = rawCap = 0;
    if (lockfd >= 0) { close(lockfd); lockfd = -1; }
}

static Number
col(int index)
{
    return sqlite3_column_int64(row, index);
}

static int
equalColumn(const void *p, size_t n)
{
    const void *data = sqlite3_column_blob(row, 0);
    if (!data && sqlite3_errcode(db) == SQLITE_NOMEM)
	failed = 1;
    return data && sqlite3_column_bytes(row, 0) == (int)n && !memcmp(p, data, n);
}

/* The marks of the groups in touched. */
static void
refresh(void)
{
    SQL("UPDATE newsgroup SET low=coalesce((SELECT min(number) FROM membership "
	"WHERE group_id=newsgroup.id),high+(high<9223372036854775807)) "
	"WHERE id IN (SELECT id FROM touched)");
    SQL("UPDATE newsgroup SET first=max(first,low) WHERE id IN (SELECT id FROM touched)");
    SQL("INSERT OR IGNORE INTO dirty_exp SELECT t.id FROM touched t JOIN newsgroup g ON g.id=t.id "
	"WHERE NOT EXISTS (SELECT 1 FROM blk_min b WHERE b.id=t.id AND b.last_num>g.low)");
    SQL("DELETE FROM touched");
}

static Number newest;		/* the last article */
static Number openRun;		/* its row is there in this transaction */
static Number convertedUntil;

/* The Message-IDs of the newest 15 to 16 million articles, four bits for
 * each in the part of 2^20 it is in. A new article is not there but for a
 * few in a thousand, so it needs no look into the runs of that part. */
#define PARTS 16
#define PART(article) ((article) >> (RUN+8))
static Byte seen[PARTS][1 << 22];
static Number seenPart;		/* the newest */

static int
seenBits(Number part, Number hash, int set)
{
    Byte *bits = seen[part & (PARTS-1)];
    int found = 1;
    for (int i = 0; i < 4; ++i) {
	Number bit = (hash + i*(hash >> 25 | 1)) & 0x1ffffff;
	found &= bits[bit >> 3] >> (bit & 7);
	if (set)
	    bits[bit >> 3] |= 1 << (bit & 7);
    }
    return found;
}

/* The row of a Message-ID, if the article is one of the newest: an offer
 * comes again when its answer was lost, or from another feeder. For two
 * days that can also be one of the last articles before a conversion. */
static int
known(const char *id, Number now)
{
    Number hash = hashOf(id, strlen(id));
    for (Number part = seenPart; part >= 0 && part > seenPart-PARTS; --part)
	if (seenBits(part, hash, 0) &&
	    SQL("SELECT request,a.id FROM run CROSS JOIN lookup l ON l.run=run.id AND l.hash=?1 "
		"CROSS JOIN article a ON a.id=l.article WHERE run.id BETWEEN ?2 AND ?3 "
		"AND a.message_id=?4 ORDER BY run.id DESC LIMIT 1",
		INT(hash), INT(part*256*4), INT(((part|15)*256+255)*4+3), TEXT(id)))
	    return 1;
    return now < convertedUntil &&
	SQL("SELECT request,a.id FROM lookup l CROSS JOIN article a ON a.id=l.article "
	    "WHERE l.run=-1 AND l.hash=? AND a.message_id=?", INT(hash), TEXT(id));
}

static Number
addArticle(const char *id, Number now, Value offer, Value digest, Value header, int keep)
{
    Number hash = hashOf(id, strlen(id)), run;
    SQL("INSERT INTO article VALUES (?,?,?,?,?)", INT(++newest), TEXT(id), INT(now), offer, digest);
    if (header.value > 0)
	SQL("INSERT INTO staging VALUES (?,?,?)", INT(newest), INT(keep), header);
    run = (newest >> RUN)*4+3;
    if (run != openRun)
	SQL("INSERT OR IGNORE INTO run VALUES (?,0)", INT(run));
    openRun = run;
    SQL("INSERT OR IGNORE INTO lookup VALUES (?,?,?)", INT(run), INT(hash), INT(newest));
    if (PART(newest) > seenPart) {	/* never back after a rollback */
	seenPart = PART(newest);
	memset(seen[seenPart & (PARTS-1)], 0, sizeof(seen[0]));
    }
    seenBits(PART(newest), hash, 1);
    return newest;
}

/* Sixteen full runs of a level become one of the next. At each 512th article
 * twice as many keys go on as are new, so in time for the next sixteen. */
static void
mergeRuns(Number before)
{
    for (int level = 0; level < 3; ++level) {
	int shift = 4*(level+1), tag = 3-level;
	Number keys = ((newest >> 9)-(before >> 9)) * 1024;
	while (keys && SQL("SELECT id>>2 FROM run WHERE id>=0 AND id&3=? ORDER BY id LIMIT 1", INT(tag))) {
	    Number first = col(0) >> shift << shift, last = first + (1 << shift) - 1;
	    Number to = last*4+tag-1, from = 0, until;
	    /* Not all full yet, or still something to come from the level before. */
	    if (last >= (newest+1) >> RUN ||
		SQL("SELECT 1 FROM run WHERE id BETWEEN ? AND ? AND id&3>?",
		    INT(first*4), INT(last*4+3), INT(tag)))
		break;
	    if (SQL("SELECT merged FROM run WHERE id=?", INT(to)))
		from = col(0);
	    else
		SQL("INSERT INTO run VALUES (?,0)", INT(to));
	    until = from + (keys << (HASH-RUN-shift));
	    SQL("INSERT INTO lookup SELECT ?1,hash,article FROM lookup WHERE run IN (SELECT id "
		"FROM run WHERE id BETWEEN ?2 AND ?3 AND id&3=?4) AND hash>=?5 AND hash<?6 ORDER BY hash",
		INT(to), INT(first*4), INT(last*4+3), INT(tag), INT(from), INT(until));
	    SQL("DELETE FROM lookup WHERE run IN (SELECT id FROM run WHERE id BETWEEN ? AND ? "
		"AND id&3=?) AND hash>=? AND hash<?",
		INT(first*4), INT(last*4+3), INT(tag), INT(from), INT(until));
	    keys = 0;
	    if (until >> HASH) {
		SQL("DELETE FROM run WHERE id BETWEEN ? AND ? AND id&3=?",
		    INT(first*4), INT(last*4+3), INT(tag));
		keys = (until-((Number)1 << HASH)) >> (HASH-RUN-shift);
		until = 0;
	    }
	    SQL("UPDATE run SET merged=? WHERE id=?", INT(until), INT(to));
	}
    }
}

static void
removeMembership(Number group, Number number, Number article, Number now)
{
    SQL("DELETE FROM membership WHERE group_id=? AND number=?", INT(group), INT(number));
    /* The article can have held others back: look again when the first one is
     * due. When that is ahead of the clock it could read the whole group for
     * each cancel: then within the day, as retireGroups() does. */
    if (useExpireCtl)
	SQL("UPDATE gret SET next_due=min(next_due,ifnull((SELECT CASE WHEN received>?2 THEN ?2 "
	    "ELSE received+gret.ret END FROM membership WHERE group_id=?1 ORDER BY number LIMIT 1),next_due)) "
	    "WHERE id=?1", INT(group), INT(now+86400));
    SQL("UPDATE article SET request=x'',digest=CASE WHEN EXISTS (SELECT 1 FROM membership "
	"WHERE article_id=?1) THEN digest ELSE x'' END WHERE id=?1", INT(article));
    SQL("DELETE FROM staging WHERE article_id=?1 AND NOT EXISTS (SELECT 1 FROM membership WHERE article_id=?1)", INT(article));
    SQL("INSERT OR IGNORE INTO touched VALUES (?)", INT(group));
    refresh();
}

static int
finishTransaction(void)
{
    resetRow();
    if (!failed && execSQL("COMMIT"))
	return 1;
    if (!sqlite3_get_autocommit(db) && sqlite3_exec(db, "ROLLBACK", NULL, NULL, NULL) != SQLITE_OK) {
	fprintf(stderr, "doverwriter: stops, a rollback failed: %s\n", sqlite3_errmsg(db));
	broken = 1;
    }
    return 0;
}

static int
reconcilePack(void)
{
    Number gids[64], pks[64];
    failed = !execOn(bdb, "BEGIN IMMEDIATE");
    sqlite3_stmt *s = NULL;
    failed = failed || sqlite3_prepare_v2(db, "SELECT id,packed FROM newsgroup", -1, &s, NULL) != SQLITE_OK;
    if (!failed) {
	int n = 0;
	int rc = SQLITE_ERROR;
	while (!failed && ((rc = sqlite3_step(s)) == SQLITE_ROW || rc == SQLITE_DONE)) {
	    if (rc == SQLITE_ROW) { gids[n] = sqlite3_column_int64(s, 0); pks[n++] = sqlite3_column_int64(s, 1); }
	    if (n == 64 || (rc == SQLITE_DONE && n)) {
		for (int i = 0; i < n && !failed; ++i)
		    BSQL("DELETE FROM block WHERE group_id=? AND first_num>?", INT(gids[i]), INT(pks[i]));
		n = 0;
	    }
	    if (rc == SQLITE_DONE) break;
	}
	failed |= rc != SQLITE_DONE;
    }
    sqlite3_finalize(s);
    BSQL("UPDATE meta SET pack_gen=?", INT(packGen));
    resetRow();
    if (!failed && execOn(bdb, "COMMIT")) return 1;
    if (!sqlite3_get_autocommit(bdb)) execOn(bdb, "ROLLBACK");
    return 0;
}

/* Each pass would end here, and no block of any group would go: stop. */
static void
damaged(Number group, Number first, Number last)
{
    broken = 1;
    if (SQL("SELECT name FROM newsgroup WHERE id=?", INT(group)))
	refuse("the packed block of %.*s with the numbers %lld to %lld is damaged",
	    sqlite3_column_bytes(row, 0), (const char *)sqlite3_column_blob(row, 0), (long long)first, (long long)last);
    resetRow();
}

static void
noMemory(void)
{
    broken = 1;
    refuse("not enough memory to rewrite a packed block");
}

static int
purgeBlocks(void)
{
    Number gids[64], lows[64], pks[64], after = -1;
    int n, trims = 0;
    failed = 0;
    if (!execOn(bdb, "BEGIN IMMEDIATE")) return 0;
    if (!execSQL("BEGIN")) { execOn(bdb, "ROLLBACK"); return 0; }
    do {
	n = 0;
	int more = SQL("SELECT d.id,n.low,n.packed FROM dirty_exp d JOIN newsgroup n ON n.id=d.id "
	    "WHERE d.id>? ORDER BY d.id LIMIT 64", INT(after));
	while (more && n < 64) { gids[n] = col(0); lows[n] = col(1); pks[n++] = col(2); more = sqlite3_step(row) == SQLITE_ROW; }
	resetRow();
	if (n) after = gids[n - 1];
	for (int i = 0; i < n && !failed; ++i) {
	    BSQL("DELETE FROM block WHERE group_id=?1 AND first_num<?2 AND last_num<?2", INT(gids[i]), INT(lows[i]));
	    int done = 1;
	    if (BSQL("SELECT first_num,last_num,first_rcvd,data FROM block WHERE group_id=? ORDER BY first_num LIMIT 1", INT(gids[i]))) {
		Number ef = col(0), eln = col(1), er = col(2);
		/* a last header at INT64_MAX stays when it expires, hidden: no low mark is above it */
		Number trimAt = eln > ef ? ef + (eln - ef) / 2 + 1 : (eln < INT64_MAX ? eln + 1 : INT64_MAX);
		if (lows[i] >= trimAt) {
		    if (trims < TRIM_PASS) {
			Byte *eraw; size_t erlen;
			int ok = decompressBlock(sqlite3_column_blob(row, 3), (size_t)sqlite3_column_bytes(row, 3), &eraw, &erlen);
			resetRow();
			if (ok > 0) {
			    int next = BSQL("SELECT first_num FROM block WHERE group_id=? AND first_num>? ORDER BY first_num LIMIT 1",
				INT(gids[i]), INT(ef));
			    Number nf = next ? col(0) : 0;
			    size_t off = 0, ko = 0, ke = 0; Number kf = 0, kl = 0; int kept = 0;
			    while (off + 12 <= erlen) {
				Number en = (Number)unpack(eraw + off, 8); uint32_t el = (uint32_t)unpack(eraw + off + 8, 4);
				if (!el || off + 12 + el > erlen) break;
				if (en >= lows[i] && en <= pks[i] && (!next || en < nf)) { if (!kept) { kf = en; ko = off; } kl = en; ke = off + 12 + el; ++kept; }
				off += 12 + el;
			    }
			    if (!kept) {
				BSQL("DELETE FROM block WHERE group_id=? AND first_num=?", INT(gids[i]), INT(ef));
				if (BSQL("SELECT first_num,last_num FROM block WHERE group_id=? ORDER BY first_num LIMIT 1", INT(gids[i]))) {
				    ef = col(0); eln = col(1);
				    trimAt = eln > ef ? ef + (eln - ef) / 2 + 1 : (eln < INT64_MAX ? eln + 1 : INT64_MAX);
				} else trimAt = -1;
			    } else {
				Byte *comp = NULL; size_t clen = 0;
				Number kr = SQL("SELECT received FROM membership WHERE group_id=? AND number=?", INT(gids[i]), INT(kf)) ? col(0) : er;
				if (compressBlock(eraw + ko, ke - ko, &comp, &clen)) {
				    BSQL("INSERT OR REPLACE INTO block VALUES (?,?,?,?,?)", INT(gids[i]), INT(kf), INT(kl), INT(kr), BLOB(comp, clen));
				    if (kf != ef) BSQL("DELETE FROM block WHERE group_id=? AND first_num=?", INT(gids[i]), INT(ef));
				    trimAt = kl > kf ? kf + (kl - kf) / 2 + 1 : (kl < INT64_MAX ? kl + 1 : INT64_MAX);
				    ++trims;
				} else {
				    noMemory();
				    failed = 1;
				}
			    }
			} else {
			    if (ok < 0)
				noMemory();
			    else
				damaged(gids[i], ef, eln);
			    failed = 1;
			}
		    } else done = 0;
		}
		if (done) {
		    if (trimAt >= 0) SQL("INSERT OR REPLACE INTO blk_min VALUES (?,?)", INT(gids[i]), INT(trimAt));
		    else SQL("DELETE FROM blk_min WHERE id=?", INT(gids[i]));
		}
	    } else SQL("DELETE FROM blk_min WHERE id=?", INT(gids[i]));
	    if (done) SQL("DELETE FROM dirty_exp WHERE id=?", INT(gids[i]));
	}
    } while (n == 64 && !failed);
    BSQL("UPDATE meta SET exp_gen=?", INT(expGen));
    resetRow();
    if (!failed && execOn(bdb, "COMMIT")) {
	if (!sqlite3_get_autocommit(db)) execSQL("COMMIT");
	return 1;
    }
    if (!sqlite3_get_autocommit(bdb)) execOn(bdb, "ROLLBACK");
    if (!sqlite3_get_autocommit(db)) execSQL("ROLLBACK");
    return 0;
}

typedef struct { Number gid, rem; int budget; } Todo;

static int
addTodo(Todo *todo, int *ntodo, int *est, int capG, int capA, Number gid, Number cnt)
{
    if (*ntodo >= capG || *est >= capA) return 0;
    for (int j = 0; j < *ntodo; ++j)
	if (todo[j].gid == gid) return 1;
    int take = cnt > capA - *est ? capA - *est : (int)cnt;
    if (take < BLOCK_ARTS && cnt >= BLOCK_ARTS) take = BLOCK_ARTS;
    todo[(*ntodo)++] = (Todo){ gid, cnt, take };
    *est += take;
    return 1;
}

static int
packPass(int mode, Number now)
{
    Todo todo[256]; int ntodo = 0, est = 0;
    if (packDirty) {
	if (!reconcilePack()) return -1;
	packDirty = 0;
    }
    failed = 0;
    int capG = mode == 1 ? 256 : 16;
    int minN = mode == 1 ? 1 : (mode == 2 ? PACK_MIN : BLOCK_ARTS);
    int more = SQL("SELECT id,n FROM unp WHERE n>=? ORDER BY n DESC LIMIT ?", INT(minN), INT(capG));
    while (more && addTodo(todo, &ntodo, &est, capG, 2048, col(0), col(1)))
	more = sqlite3_step(row) == SQLITE_ROW;
    resetRow();
    /* staged has not heard of headers that a cancel or expiry took away, and
     * it counts late numbers (keep=1). Up to cleanAid only those are left. */
    if (mode != 1 && staged > STAGING_CAP) {
	if (SQL("SELECT count(*) FROM staging WHERE keep=0 AND article_id>?", INT(cleanAid)))
	    staged = col(0);
	resetRow();
    }
    if (mode != 1 && staged > STAGING_CAP) {
	/* Advance min(first_aid) so prefix deletion frees whole staging pages. */
	more = SQL("SELECT id,n FROM unp ORDER BY first_aid ASC LIMIT 64");
	while (more && addTodo(todo, &ntodo, &est, 80, 2560, col(0), col(1)))
	    more = sqlite3_step(row) == SQLITE_ROW;
	resetRow();
    }
    if (mode != 1 && now > PACK_AGE && ntodo < 16 && est < 1024) {
	more = SQL("SELECT id,n FROM unp WHERE first_rcvd<=? ORDER BY first_rcvd ASC LIMIT ?",
	    INT(now - PACK_AGE), INT(mode == 2 ? 16 : 4));
	while (more && addTodo(todo, &ntodo, &est, 16, 1024, col(0), col(1)))
	    more = sqlite3_step(row) == SQLITE_ROW;
	resetRow();
    }
    if (!ntodo) return 0;

    struct { Number gid, newPk; int cnt; } done[256];
    int ndone = 0, naids = 0;
    Byte *raw = NULL; size_t rcap = 0;
    failed = !execOn(bdb, "BEGIN IMMEDIATE");
    for (int t = 0; !failed && t < ntodo && naids < 2560; ++t) {
	Number gid = todo[t].gid, rem = todo[t].rem, low = 1, pk = 0;
	int gcnt = 0;
	if (SQL("SELECT low,packed FROM newsgroup WHERE id=?", INT(gid))) { low = col(0); pk = col(1); }
	do {
	    Number nums[BLOCK_ARTS], rcvds[BLOCK_ARTS];
	    Byte *hdrs[BLOCK_ARTS]; size_t lens[BLOCK_ARTS]; int n = 0;
	    more = SQL("SELECT m.number,m.received,s.header FROM membership m "
		"JOIN staging s ON s.article_id=m.article_id WHERE m.group_id=? AND m.number>? AND s.keep=0 "
		"ORDER BY m.number LIMIT 128", INT(gid), INT(pk));
	    while (more && n < BLOCK_ARTS) {
		int l = sqlite3_column_bytes(row, 2); const void *h = sqlite3_column_blob(row, 2);
		if (l <= 0 || !h || !(hdrs[n] = malloc((size_t)l))) { failed = 1; break; }
		memcpy(hdrs[n], h, (size_t)l);
		nums[n] = col(0); rcvds[n] = col(1); lens[n++] = (size_t)l;
		more = sqlite3_step(row) == SQLITE_ROW;
	    }
	    resetRow();
	    if (failed || !n || (gcnt > 0 && n < minN)) {
		for (int k = 0; k < n; ++k) free(hdrs[k]);
		if (!failed && !gcnt && !n) SQL("DELETE FROM unp WHERE id=?", INT(gid));
		break;
	    }

	    size_t pre = 0; int kept = 0; Number bf = nums[0], br = rcvds[0], oldf = -1;
	    if (!gcnt && n < BLOCK_ARTS && BSQL("SELECT first_num,last_num,first_rcvd,data FROM block WHERE group_id=? ORDER BY first_num DESC LIMIT 1", INT(gid))) {
		Number ef = col(0), eln = col(1), er = col(2); Byte *eraw; size_t erlen;
		int ok = ef <= pk && (eln - ef + 1 < BLOCK_ARTS || sqlite3_column_bytes(row, 3) < 16384) &&
		    decompressBlock(sqlite3_column_blob(row, 3), (size_t)sqlite3_column_bytes(row, 3), &eraw, &erlen) > 0;
		resetRow();
		if (ok) {
		    size_t off = 0, ko = 0, ke = 0; Number kf = 0;
		    while (off + 12 <= erlen) {
			Number en = (Number)unpack(eraw + off, 8); uint32_t el = (uint32_t)unpack(eraw + off + 8, 4);
			if (!el || off + 12 + el > erlen) break;
			if (en >= low && en <= pk) { if (!kept) { kf = en; ko = off; } ke = off + 12 + el; ++kept; }
			off += 12 + el;
		    }
		    if (kept > 0 && kept < BLOCK_ARTS && (ke - ko) + 12 + lens[0] <= BLOCK_RAW &&
			growBuf(&raw, &rcap, (ke - ko) + BLOCK_RAW + MAX_HEADER)) {
			pre = ke - ko; memcpy(raw, eraw + ko, pre); bf = kf; br = er; oldf = ef;
		    } else kept = 0;
		}
	    }
	    int take = 0; size_t used = pre;
	    while (!failed && take < n && kept + take < BLOCK_ARTS) {
		if (kept + take > 0 && used + 12 + lens[take] > BLOCK_RAW) break;
		if (!growBuf(&raw, &rcap, used + 12 + lens[take])) { failed = 1; break; }
		packU(raw + used, (uint64_t)nums[take], 8); packU(raw + used + 8, (uint64_t)lens[take], 4);
		memcpy(raw + used + 12, hdrs[take], lens[take]);
		used += 12 + lens[take]; ++take;
	    }
	    Byte *comp = NULL; size_t clen = 0;
	    while (!failed) {
		if (!compressBlock(raw, used, &comp, &clen)) { failed = 1; break; }
		if (clen <= BLOCK_COMP || take <= 1) break;
		take /= 2; used = pre;
		for (int k = 0; k < take; ++k) used += 12 + lens[k];
	    }
	    if (!failed && clen > BLOCK_COMP && kept > 0) {
		kept = 0; oldf = -1; bf = nums[0]; br = rcvds[0]; take = 1; used = 12 + lens[0];
		packU(raw, (uint64_t)nums[0], 8); packU(raw + 8, (uint64_t)lens[0], 4);
		memcpy(raw + 12, hdrs[0], lens[0]);
		failed = !compressBlock(raw, used, &comp, &clen);
	    }
	    if (!failed) {
		BSQL("INSERT OR REPLACE INTO block VALUES (?,?,?,?,?)", INT(gid), INT(bf), INT(nums[take-1]), INT(br), BLOB(comp, clen));
		if (oldf >= 0 && oldf != bf) BSQL("DELETE FROM block WHERE group_id=? AND first_num=?", INT(gid), INT(oldf));
		pk = nums[take-1]; gcnt += take; naids += take; rem -= take;
	    }
	    for (int k = 0; k < n; ++k) free(hdrs[k]);
	} while (!failed && gcnt < todo[t].budget && naids < 2560 && rem >= minN);
	if (!failed && gcnt) { done[ndone].gid = gid; done[ndone].newPk = pk; done[ndone].cnt = gcnt; ++ndone; }
    }
    free(raw);
    if (!failed && ndone) BSQL("UPDATE meta SET pack_gen=?", INT(packGen + 1));
    resetRow();
    if (failed || !ndone || !execOn(bdb, "COMMIT")) {
	if (!sqlite3_get_autocommit(bdb)) execOn(bdb, "ROLLBACK");
	return failed || ndone ? -1 : 0;
    }
    if (stepHook) stepHook("pack-mid");
    failed = !execSQL("BEGIN IMMEDIATE");
    for (int i = 0; i < ndone && !failed; ++i) {
	SQL("UPDATE newsgroup SET packed=? WHERE id=?", INT(done[i].newPk), INT(done[i].gid));
	if (SQL("SELECT article_id,received FROM membership WHERE group_id=? AND number>? ORDER BY number LIMIT 1",
		INT(done[i].gid), INT(done[i].newPk))) {
	    Number nextAid = col(0), nextRcvd = col(1);
	    SQL("UPDATE unp SET n=max(1,n-?),first_aid=?,first_rcvd=? WHERE id=?",
		INT(done[i].cnt), INT(nextAid), INT(nextRcvd), INT(done[i].gid));
	} else
	    SQL("DELETE FROM unp WHERE id=?", INT(done[i].gid));
    }
    Number floor = INT64_MAX;
    if (SQL("SELECT min(first_aid) FROM unp") && sqlite3_column_type(row, 0) != SQLITE_NULL)
	floor = col(0);
    resetRow();
    int del = 0;
    Number nextClean = cleanAid;
    if (floor > cleanAid && (cleanAid == INT64_MIN || floor - 1 > cleanAid)) {
	SQL("DELETE FROM staging WHERE keep=0 AND article_id>?1 AND article_id<?2 "
	    "AND NOT EXISTS (SELECT 1 FROM membership m INDEXED BY membership_by_article "
	    "JOIN newsgroup g ON g.id=m.group_id WHERE m.article_id=staging.article_id AND m.number>g.packed)",
	    INT(cleanAid), INT(floor));
	del = failed ? 0 : sqlite3_changes(db);
	nextClean = floor == INT64_MAX ? newest : floor - 1;
	if (SQL("SELECT min(article_id) FROM staging WHERE article_id>?1 AND article_id<?2 AND keep=0",
		INT(cleanAid), INT(floor)) && sqlite3_column_type(row, 0) != SQLITE_NULL)
	    nextClean = col(0) - 1;
	resetRow();
    }
    SQL("UPDATE snapshot SET pack_gen=?", INT(packGen + 1));
    if (finishTransaction()) {
	++packGen;
	if (nextClean > cleanAid) cleanAid = nextClean;
	staged = floor == INT64_MAX ? 0 : (staged > del ? staged - del : 0);
	return naids;
    }
    packDirty = 1;
    return -1;
}

static void
packFailed(void)
{
    fprintf(stderr, "doverwriter: packing headers failed, up to %lld wait, will try again\n", (long long)staged);
}

static int
retireGroups(Number now, int limit, int *more)
{
    Number gids[64], rets[64], fcut = now > INT64_MAX - 86400 ? INT64_MAX : now + 86400;
    int ng = 0, mdel = 0, moreOrph = 0, looked = 0, i;
    int got = SQL("SELECT id,ret FROM gret WHERE next_due<? ORDER BY next_due LIMIT 64", INT(now));
    while (got && ng < 64) {
	gids[ng] = col(0); rets[ng++] = col(1);
	got = sqlite3_step(row) == SQLITE_ROW;
    }
    resetRow();
    for (i = 0; i < ng && mdel < limit && !failed && !looked; ++i) {
	Number gcut = now - rets[i], nextDue = INT64_MAX;
	int doneGrp = 0;
	while (mdel < limit && !doneGrp && !failed) {
	    Number aids[256], firstNum = -1, lastNum = -1, aheadUntil = -1;
	    int cnt = 0, want = limit - mdel;
	    if (want > 256) want = 256;
	    nextDue = INT64_MAX;
	    int r = SQL("SELECT number,received,article_id FROM membership WHERE group_id=? "
		"ORDER BY number LIMIT ?", INT(gids[i]), INT(want + 1));
	    int rc = r ? SQLITE_ROW : (failed ? SQLITE_ERROR : SQLITE_DONE);
	    if (rc == SQLITE_ROW && col(1) > fcut) {
		Number anum = -1, arcvd = -1;
		/* This can read the whole group. With a clock that is far
		 * behind it is so for all of them: one in a transaction. */
		looked = 1;
		if (SQL("SELECT number,received FROM membership WHERE group_id=? AND received<=? ORDER BY number LIMIT 1",
			INT(gids[i]), INT(fcut))) {
		    anum = col(0); arcvd = col(1);
		}
		resetRow();
		if (failed) break;
		if (anum >= 0 && arcvd < gcut) {
		    aheadUntil = anum;
		    nextDue = dueAt(arcvd, rets[i]);
		    r = SQL("SELECT number,received,article_id FROM membership WHERE group_id=? "
			"ORDER BY number LIMIT ?", INT(gids[i]), INT(want + 1));
		    rc = r ? SQLITE_ROW : (failed ? SQLITE_ERROR : SQLITE_DONE);
		} else {
		    /* others can come within the day by then */
		    nextDue = fcut;
		    if (anum >= 0 && dueAt(arcvd, rets[i]) < fcut)
			nextDue = dueAt(arcvd, rets[i]);
		    doneGrp = 1;
		    break;
		}
	    }
	    while (rc == SQLITE_ROW) {
		Number num = col(0), rcvd = col(1), aid = col(2);
		if ((rcvd < gcut || num <= aheadUntil) && cnt < want) {
		    if (firstNum < 0) firstNum = num;
		    lastNum = num;
		    aids[cnt++] = aid;
		} else {
		    if (rcvd <= fcut && num > aheadUntil) {
			nextDue = dueAt(rcvd, rets[i]);
			doneGrp = rcvd >= gcut;
		    }
		    break;
		}
		rc = sqlite3_step(row);
	    }
	    if (rc == SQLITE_DONE) {
		nextDue = INT64_MAX;
		doneGrp = 1;
	    } else if (rc != SQLITE_ROW)
		failed = 1;
	    resetRow();
	    if (cnt && !failed) {
		SQL("DELETE FROM membership WHERE group_id=? AND number BETWEEN ? AND ?",
		    INT(gids[i]), INT(firstNum), INT(lastNum));
		for (int k = 0; k < cnt && !failed; ++k)
		    SQL("INSERT OR IGNORE INTO gone VALUES (?)", INT(aids[k]));
		SQL("INSERT OR IGNORE INTO touched VALUES (?)", INT(gids[i]));
		mdel += cnt;
	    }
	}
	/* also when the limit ends within the group: the latest one is next */
	if (doneGrp || nextDue != INT64_MAX)
	    SQL("UPDATE gret SET next_due=? WHERE id=?", INT(nextDue), INT(gids[i]));
    }
    if (ng < 64 && mdel < limit && !failed) {
	SQL("INSERT OR IGNORE INTO gone SELECT id FROM article INDEXED BY article_time "
	    "WHERE received<? AND digest=x'' ORDER BY received LIMIT ?",
	    INT(now - defaultRetention), INT(limit - mdel));
	moreOrph = !failed && sqlite3_changes(db) == limit - mdel;
    }
    SQL("DELETE FROM gone WHERE EXISTS (SELECT 1 FROM membership m INDEXED BY membership_by_article "
	"WHERE m.article_id=gone.id)");
    SQL("DELETE FROM staging WHERE article_id IN (SELECT id FROM gone)");
    SQL("DELETE FROM article WHERE id IN (SELECT id FROM gone)");
    int n = failed ? 0 : sqlite3_changes(db);
    SQL("DELETE FROM gone");
    if (mdel)
	refresh();
    *more = mdel == limit || ng == 64 || moreOrph || i < ng;
    return n;
}

/* Up to limit articles whose time is over go, one statement for each table,
 * and the keys of a run that has no article any more. */
static int
retire(Number cutoff, int limit, int *more)
{
    int n;
    if (useExpireCtl) {
	n = retireGroups(cutoff, limit, more);
	goto runs;
    }
    SQL("INSERT INTO gone SELECT id FROM article INDEXED BY article_time "
	"WHERE received<? ORDER BY received LIMIT ?", INT(cutoff), INT(limit));
    n = failed ? 0 : sqlite3_changes(db);
    if (n) {
	SQL("INSERT OR IGNORE INTO touched SELECT group_id FROM membership "
	    "WHERE article_id IN (SELECT id FROM gone)");
	SQL("DELETE FROM membership WHERE article_id IN (SELECT id FROM gone)");
	SQL("DELETE FROM staging WHERE article_id IN (SELECT id FROM gone)");
	SQL("DELETE FROM article WHERE id IN (SELECT id FROM gone)");
	SQL("DELETE FROM gone");
	refresh();
    }
    *more = n == limit;
runs:
    /* Each run by its own numbers: one article from a clock that was ahead
     * stays long. A run has 16^level times 2^RUN, the converted one all < 0. */
    if (SQL("SELECT id FROM run WHERE NOT EXISTS (SELECT 1 FROM article a WHERE "
	    "a.id<((run.id>>2)+1)<<?1 AND a.id>=CASE run.id WHEN -1 THEN -9223372036854775807 "
	    "ELSE ((run.id>>2)+1-(1<<(4*(3-(run.id&3)))))<<?1 END) LIMIT 1", INT(RUN))) {
	Number run = col(0);
	*more = 1;
	if (SQL("SELECT hash,article FROM lookup WHERE run=? ORDER BY hash,article LIMIT 1 OFFSET ?",
		INT(run), INT(4*limit-1))) {
	    Number hash = col(0), art = col(1);
	    SQL("DELETE FROM lookup WHERE run=?1 AND (hash,article)<=(?2,?3)",
		INT(run), INT(hash), INT(art));
	} else {
	    SQL("DELETE FROM lookup WHERE run=?", INT(run));
	    if (!failed && !sqlite3_changes(db))
		SQL("DELETE FROM run WHERE id=?", INT(run));
	}
    }
    return n;
}

static int
expireBatch(Number cutoff, int limit, int *more)
{
    failed = !execSQL("BEGIN IMMEDIATE");
    int n = retire(cutoff, limit, more);
    int dirty = !failed && (bExpGen < expGen || SQL("SELECT 1 FROM dirty_exp LIMIT 1"));
    int bump = dirty && bExpGen == expGen;
    if (bump) SQL("UPDATE snapshot SET exp_gen=?", INT(expGen + 1));
    if (!finishTransaction()) return -1;
    if (dirty) {
	if (bump) ++expGen;
	if (stepHook) stepHook("exp-mid");
	if (!purgeBlocks()) return -1;
	bExpGen = expGen;
    }
    return n;
}

static int
loadState(void)
{
    failed = 0;
    if (SQL("SELECT max(n,coalesce((SELECT max((((id>>2)+1)<<?1)-1) FROM run "
	    "WHERE id&3<3 OR id>>2>n>>?1),-1)) FROM "
	    "(SELECT coalesce(max(id),-1) AS n FROM article)", INT(RUN)))
	newest = col(0);
    if (SQL("SELECT as_of FROM snapshot WHERE EXISTS (SELECT 1 FROM run WHERE id=-1)"))
	convertedUntil = dueAt(col(0), 2*86400);
    seenPart = PART(newest+1);
    Number first = seenPart < PARTS ? 0 : seenPart-PARTS+1;
    int more = SQL("SELECT l.hash,l.article FROM run CROSS JOIN lookup l ON l.run=run.id "
	"WHERE run.id>=? AND l.article>=?", INT(first*256*4), INT(first << (RUN+8)));
    while (more) {
	seenBits(PART(col(1)), col(0), 1);
	int rc = sqlite3_step(row);
	more = rc == SQLITE_ROW;
	failed |= !more && rc != SQLITE_DONE;
    }
    resetRow();
    SQL(unpFill);
    staged = SQL("SELECT count(*) FROM staging WHERE keep=0") ? col(0) : 0;
    resetRow();
    if (useExpireCtl && !failed) {
	sqlite3_stmt *s = NULL;
	failed = !execSQL("BEGIN");
	if (!failed && sqlite3_prepare_v2(db,
		"SELECT g.id,g.name,(SELECT received FROM membership m WHERE m.group_id=g.id ORDER BY m.number LIMIT 1),"
		"(SELECT received FROM membership m WHERE m.group_id=g.id ORDER BY m.number DESC LIMIT 1) FROM newsgroup g",
		-1, &s, NULL) == SQLITE_OK) {
	    int rc;
	    while (!failed && (rc = sqlite3_step(s)) == SQLITE_ROW) {
		const char *gname = (const char *)sqlite3_column_text(s, 1);
		Number gid = sqlite3_column_int64(s, 0);
		Number ret = groupRetention(gname ? gname : "", defaultRetention);
		Number fr = sqlite3_column_type(s, 2) == SQLITE_NULL ? -1 : sqlite3_column_int64(s, 2);
		Number lr = sqlite3_column_type(s, 3) == SQLITE_NULL ? -1 : sqlite3_column_int64(s, 3);
		Number due = fr < 0 ? INT64_MAX : (fr > lr || fr > (Number)time(NULL) + 86400 ? 0 : dueAt(fr, ret));
		SQL("INSERT INTO gret VALUES (?,?,?)", INT(gid), INT(ret), INT(due));
	    }
	    failed |= rc != SQLITE_DONE;
	} else
	    failed = 1;
	sqlite3_finalize(s);
	failed |= !finishTransaction();
    }
    return !failed;
}

typedef struct {
    char *name;
    Number number, group;
} Position;

typedef struct {
    char *name, *target, *digest;
    Number number;
} Cancel;

typedef struct {
    char *id, *host;
    Byte *header;
    size_t length;
    Number size, lines;
    int groups, cancels;
    Byte fingerprint[SHA256_DIGEST_LENGTH];
    Position positions[MAX_GROUPS];
    Cancel controls[MAX_GROUPS];
} Request;

/* Reused by the single writer. A request never outlives its frame. */
static Request request;

static int
decimal(const char *s, Number min, Number max, Number *result)
{
    char *end;
    if (*s == '-' && min == -1 && !strcmp(s, "-1")) {
	*result = -1;
	return 1;
    }
    if (*s < '0' || *s > '9' || strlen(s) > 20)
	return 0;
    errno = 0;
    *result = strtoll(s, &end, 10);
    return !errno && !*end && *result >= min && *result <= max;
}

/* As in doverstore.py the last Message-ID supplies the index key. */
static int
matches(const Byte *header, size_t len, const char *id)
{
    const Byte *last = NULL, *end = header + len, *p;
    size_t n = strlen(id);
    if (n < 2 || id[0] != '<' || strcspn(id+1, "<> \t\r\n") != n-2 || id[n-1] != '>')
	return 0;
    for (p = header; p < end; ) {
	const Byte *nl = memchr(p, '\n', end-p);
	if (*p == '\n' || (*p == '\r' && (p+1 == end || p[1] == '\n')))
	    break;
	if (end-p >= 11 && !strncasecmp((const char *)p, "Message-ID:", 11))
	    last = p+11;
	if (!nl)
	    break;
	p = nl+1;
    }
    if (!last)
	return 0;
    while (last < end && strchr(" \t\r\n", *last)) {
	if (*last == '\n' && (last+1 == end || (last[1] != ' ' && last[1] != '\t')))
	    return 0;
	++last;
    }
    return (size_t)(end-last) >= n && !memcmp(last, id, n) &&
	(last+n == end || strchr(" \t\r\n", last[n]));
}

static char *
split(char *part)
{
    char *next = strchr(part, ' ');
    if (!next || next == part || !next[1])
	return NULL;
    *next = 0;
    return next+1;
}

static int
groupOrder(const void *a, const void *b)
{
    return strcmp(*(char *const *)a, *(char *const *)b);
}

static int
parse(Request *r, Offer *offer, Byte *scratch)
{
    char *p = (char *)offer->body, *end = p + offer->len;
    char *names[MAX_GROUPS];
    Byte *digest = scratch;
    int i = 0;
    r->groups = r->cancels = 0;
    while (p < end && *p) {
	char *nul = memchr(p, 0, end-p);
	if (!nul)
	    return 0;
	/* Hash exactly the original fixed fields, group fields and header.
	 * Cancel authorization can change after an ambiguous commit. */
	if (i < 5 || *p == 'G') {
	    memcpy(digest, p, nul-p+1);
	    digest += nul-p+1;
	}
	switch (i++) {
	case 0:
	    if (strcmp(p, "F"))
		return 0;
	    break;
	case 1:
	    if (!decimal(p, 1, INT_MAX-1, &r->size))
		return 0;
	    break;
	case 2:
	    if (!decimal(p, -1, INT_MAX, &r->lines))
		return 0;
	    break;
	case 3:
	    r->id = p;
	    break;
	case 4:
	    if (*p != '+' && strcmp(p, "="))
		return 0;
	    r->host = p;
	    break;
	default:
	    if (*p == 'G') {
		if (r->groups == MAX_GROUPS)
		    return 0;
		Position *pos = &r->positions[r->groups];
		pos->name = split(p+1);
		if (!pos->name || !decimal(p+1, 0, INT64_MAX, &pos->number))
		    return 0;
		names[r->groups++] = pos->name;
	    } else {
		if (r->cancels == MAX_GROUPS)
		    return 0;
		Cancel *c = &r->controls[r->cancels++];
		*c = (Cancel){0};
		if (*p == 'C') {
		    if (!(c->name = split(p+1)) || !(c->digest = split(c->name)) ||
			!(c->target = split(c->digest)) || strlen(c->digest) != 64 ||
			!decimal(p+1, 1, INT64_MAX, &c->number))
			return 0;
		} else if (*p == 'N') {
		    c->name = p+1;
		    if (!(c->target = split(c->name)))
			return 0;
		} else if (*p == 'P' && p[1]) {
		    c->target = p+1;
		} else {
		    return 0;
		}
	    }
	}
	p = nul+1;
    }
    if (i < 5 || p == end || ++p == end || end-p > MAX_HEADER || memchr(p, 0, end-p))
	return 0;
    r->header = (Byte *)p;
    r->length = end-p;
    if (!matches(r->header, r->length, r->id))
	return 0;
    qsort(names, r->groups, sizeof(*names), groupOrder);
    for (i = 1; i < r->groups; ++i)
	if (!strcmp(names[i-1], names[i]))
	    return 0;
    memcpy(digest, p, r->length);
    if (!SHA256(scratch, digest-scratch+r->length, r->fingerprint))
	failed = 1;
    return !failed;
}

static char
cancel(const Cancel *c, Number now)
{
    if (!c->name) {
	if (!known(c->target, now))
	    addArticle(c->target, now, BLOB("", 0), BLOB("", 0), BLOB("", 0), 0);
    } else if (!c->number) {
	/* The reader found nothing: has it come in since? */
	if (known(c->target, now) &&
	    SQL("SELECT 1 FROM newsgroup g CROSS JOIN membership m INDEXED BY membership_by_article "
		"WHERE g.name=? AND m.article_id=? AND m.group_id=g.id", TEXT(c->name), INT(col(1))))
	    return 'T';
    } else if (SQL("SELECT hex(a.digest),m.group_id,a.id FROM membership m "
	    "JOIN newsgroup g ON m.group_id=g.id JOIN article a ON a.id=m.article_id "
	    "WHERE g.name=? AND m.number=? AND a.message_id=?",
	    TEXT(c->name), INT(c->number), TEXT(c->target))) {
	Number group = col(1), article = col(2);
	if (!equalColumn(c->digest, 64))
	    return 'T';
	removeMembership(group, c->number, article, now);
    }
    return failed ? 'T' : 'O';
}

static char
apply(Offer *offer, Number now)
{
    Request *r = &request;
    static Byte scratch[MAX_BODY];
    Byte digest[SHA256_DIGEST_LENGTH];
    if (!parse(r, offer, scratch))
	return 'R';
    if (known(r->id, now))
	return equalColumn(r->fingerprint, sizeof(r->fingerprint)) ? 'O' : 'R';

    size_t used = r->length;
    memcpy(scratch, r->header, used);
    if (r->groups && *r->host != '=') {
	size_t n = strlen(r->host+1);
	if (used + 6 + n + 2 > MAX_HEADER)
	    return 'R';
	memcpy(scratch+used, "Xref: ", 6);
	memcpy(scratch+used+6, r->host+1, n);
	used += 6+n;
    }
    int keep = 0;
    for (int i = 0; i < r->groups; ++i) {
	Position *p = &r->positions[i];
	if (!SQL("SELECT id,low,high,first,packed FROM newsgroup WHERE name=?", TEXT(p->name)))
	    return 'T';
	p->group = col(0);
	Number low = col(1), high = col(2), first = col(3), pk = col(4);
	if (!p->number) {
	    if (high == INT64_MAX)
		return 'R';
	    p->number = high+1;
	} else if (SQL("SELECT 1 FROM membership WHERE group_id=? AND number=?",
		INT(p->group), INT(p->number)))
	    return 'R';
	if (p->number <= pk)
	    keep = 1;
	if (!high || low > high)
	    low = first = p->number;
	if (*r->host != '=') {
	    int n = snprintf((char *)scratch+used, MAX_HEADER-used, " %s:%lld",
		p->name, (long long)p->number);
	    if (n < 0 || (size_t)n+2 > MAX_HEADER-used)
		return 'R';
	    used += n;
	}
	SQL("UPDATE newsgroup SET low=min(?1,?2),high=max(high,?2),first=min(?3,?2) "
	    "WHERE id=?4", INT(low), INT(p->number), INT(first), INT(p->group));
    }
    if (r->groups) {
	if (*r->host != '=') {
	    memcpy(scratch+used, "\r\n", 2);
	    used += 2;
	}
	if (!SHA256(scratch, used, digest))
	    return 'T';
    }
    if (r->groups || r->cancels) {
	int stored = r->groups > 0;
	Number article = addArticle(r->id, now, BLOB(r->fingerprint, sizeof(r->fingerprint)),
	    BLOB(digest, stored ? sizeof(digest) : 0), BLOB(scratch, stored ? used : 0), keep);
	for (int i = 0; i < r->groups; ++i) {
	    Position *p = &r->positions[i];
	    SQL("INSERT INTO membership VALUES (?,?,?,?,?,?)",
		INT(p->group), INT(p->number), INT(article), INT(now), INT(r->size), INT(r->lines));
	    if (useExpireCtl)
		SQL("UPDATE gret SET next_due=CASE WHEN ?1>9223372036854775807-ret THEN 9223372036854775807 ELSE ?1+ret END "
		    "WHERE id=?2 AND next_due>CASE WHEN ?1>9223372036854775807-ret THEN 9223372036854775807 ELSE ?1+ret END",
		    INT(now), INT(p->group));
	    if (!keep)
		SQL("INSERT INTO unp VALUES (?1,1,?2,?3) ON CONFLICT(id) DO UPDATE SET n=n+1,"
		    "first_aid=min(first_aid,excluded.first_aid),first_rcvd=min(first_rcvd,excluded.first_rcvd)",
		    INT(p->group), INT(article), INT(now));
	}
    }
    for (int i = 0; i < r->cancels; ++i)
	if (cancel(&r->controls[i], now) != 'O')
	    return 'T';
    return failed ? 'T' : 'O';
}

/* One transaction for all offers that are ready. Up to twice as many old
 * articles go with them, so a backlog gets smaller while a feed runs.
 * Returns the number of these, or -1. */
static int
commitBatch(Offer **offers, int count, Number now, Number cutoff)
{
    static int batchSeq;
    int stopped = 0, gone = 0, more, added = 0;
    Number before = newest;
    failed = !execSQL("BEGIN IMMEDIATE");
    openRun = -1;
    for (int i = 0; i < count && !failed; ++i) {
	Number last = newest;
	if (stopped && offers[i]->feed == stopped)
	    continue;
	SQL("SAVEPOINT offer");
	offers[i]->result = failed ? 'T' : apply(offers[i], now);
	if (offers[i]->result != 'O') {
	    SQL("ROLLBACK TO offer");
	    newest = last;
	    openRun = -1;
	} else if (newest != last && request.groups > 0)
	    ++added;
	SQL("RELEASE offer");
	if (offers[i]->result == 'T')
	    stopped = offers[i]->feed;
    }
    mergeRuns(before);
    if (cutoff)
	gone = retire(cutoff, 2*count, &more);
    int doPurge = (++batchSeq & 31) == 0 && !failed && (bExpGen < expGen || SQL("SELECT 1 FROM dirty_exp LIMIT 1"));
    int bump = doPurge && bExpGen == expGen;
    if (bump) SQL("UPDATE snapshot SET exp_gen=?", INT(expGen + 1));
    if (finishTransaction()) {
	staged += added;
	stagedSincePack += added;
	if (doPurge) {
	    if (bump) ++expGen;
	    if (stepHook) stepHook("exp-mid");
	    if (purgeBlocks()) bExpGen = expGen;
	}
	if (!broken && stagedSincePack >= (staged > STAGING_CAP ? 1024 : 2048)) {
	    Number want = staged > STAGING_CAP ? stagedSincePack * 2 : stagedSincePack;
	    int packed = 0, r = 0;
	    for (int p = 0; p < 8 && packed < want && (r = packPass(0, now)) > 0; ++p)
		packed += r;
	    if (r < 0)
		packFailed();
	    stagedSincePack = 0;
	}
	return gone;
    }
    newest = before;
    for (int i = 0; i < count; ++i)
	offers[i]->result = 'T';
    return -1;
}

static int
walCheckOne(sqlite3 *c, Number limit, int *stalled)
{
    int rc;
    char wal[PATH_MAX];
    struct stat st;
    snprintf(wal, sizeof(wal), "%s-wal", sqlite3_db_filename(c, "main"));
    if (stat(wal, &st) || st.st_size < limit/2)
	return 0;
    sqlite3_busy_timeout(c, st.st_size >= limit ? 500 : 100);
    rc = sqlite3_wal_checkpoint_v2(c, "main", SQLITE_CHECKPOINT_TRUNCATE, NULL, NULL);
    sqlite3_busy_timeout(c, 1000);
    if (rc != SQLITE_OK && stalled)
	*stalled = 1;
    return rc != SQLITE_OK && st.st_size >= limit;
}

static int
walBlocked(Number limit, int *stalled)
{
    if (stalled) *stalled = 0;
    return walCheckOne(db, limit, stalled) || walCheckOne(bdb, limit, stalled);
}

static Number
millis(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts))
	exit(1);
    return (Number)ts.tv_sec * 1000 + ts.tv_nsec/1000000;
}

typedef struct {
    Byte prefix[PREFIX];
    size_t have;
    Number deadline;
    Offer offer;
    int vector, count;
    Offer items[VECTOR];
} Client;

static Client clients[CLIENTS];
static struct pollfd pollset[CLIENTS+1];

static void
respond(int i, const char *results, int n)
{
    int fd = pollset[i].fd;
    /* A short or lost reply is unconfirmed. Never block another peer. */
    if (n)
	(void)send(fd, results, n, 0);
    close(fd);
    pollset[i].fd = -1;
    free(clients[i].offer.body);
    clients[i] = (Client){0};
}

static void
reply(int i, char result)
{
    respond(i, &result, result != 0);
}

/* DOW3 has the DOW2 identity and byte limit. Inside are consecutive
 * length-prefixed DOW2 bodies. Validate the entire envelope before SQL. */
static int
splitVector(Client *c)
{
    Byte *p = c->offer.body;
    size_t left = c->offer.len;
    while (left) {
	if (c->count == VECTOR || left < 4)
	    return 0;
	size_t len = unpack(p, 4);
	if (!len || len > left-4)
	    return 0;
	c->items[c->count++] = (Offer){ .body = p+4, .len = len };
	p += len+4;
	left -= len+4;
    }
    return c->count >= 2;
}

static int
receive(int i, int blocked)
{
    Client *c = &clients[i];
    Offer *o = &c->offer;
    Byte *p = o->body ? o->body : c->prefix;
    size_t need = (o->body ? o->len : PREFIX)-c->have;
    ssize_t n = recv(pollset[i].fd, p+c->have, need, 0);
    if (n <= 0) {
	if (!n || (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR))
	    reply(i, 0);
	return 0;
    }
    c->have += n;
    if ((size_t)n < need)
	return 0;
    if (o->body) {
	if (c->vector && !splitVector(c)) {
	    reply(i, 'T');
	    return 0;
	}
	if (!c->vector) {
	    c->items[0] = *o;
	    c->count = 1;
	}
	return 1;
    }
    o->len = unpack(p+20, 4);
    c->vector = memcmp(p, "DOW3", 4) == 0;
    if ((c->vector ? !o->len : memcmp(p, "DOW2", 4)) ||
	unpack(p+4, 8) != (uint64_t)identity.st_dev ||
	unpack(p+12, 8) != (uint64_t)identity.st_ino || o->len > MAX_BODY || blocked) {
	reply(i, 'T');
	return 0;
    }
    if (!o->len) {
	reply(i, 'O');
	return 0;
    }
    if (!(o->body = malloc(o->len))) {
	reply(i, 'T');
	return 0;
    }
    c->have = 0;
    return receive(i, blocked);
}

static int
nonblock(int fd)
{
    return fcntl(fd, F_SETFD, FD_CLOEXEC) == 0 &&
	fcntl(fd, F_SETFL, O_NONBLOCK) == 0;
}

static int
sameUser(int fd)
{
#if defined(__linux__)
    struct ucred cred;
    socklen_t len = sizeof(cred);
    return getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &cred, &len) == 0 &&
	len == sizeof(cred) && cred.uid == geteuid();
#elif defined(__sun)
    ucred_t *cred = NULL;
    if (getpeerucred(fd, &cred) != 0)
	return 0;
    int ok = ucred_geteuid(cred) == geteuid();
    ucred_free(cred);
    return ok;
#elif defined(__FreeBSD__) || defined(__NetBSD__) || defined(__OpenBSD__) || defined(__DragonFly__) || defined(__APPLE__)
    uid_t uid;
    gid_t gid;
    return getpeereid(fd, &uid, &gid) == 0 && uid == geteuid();
#else
    /* No verified peer credentials on this platform. */
    return 0;
#endif
}

static int
admit(int listener)
{
    for (int i = 0; i < CLIENTS; ++i) {
	if (pollset[i].fd >= 0)
	    continue;
	int fd = accept(listener, NULL, NULL);
	if (fd < 0)
	    return errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR ||
		errno == ECONNABORTED || refuse("cannot accept a connection: %s", strerror(errno));
	if (!nonblock(fd) || !sameUser(fd)) {
	    close(fd);
	    continue;
	}
	pollset[i] = (struct pollfd){fd, POLLIN, 0};
	clients[i].deadline = millis()+4000;
    }
    return 1;
}

static struct {
    long long offers, batches, accepted, refused, retries, expired;
} stats;

static void
report(void)
{
    printf("DOVS {'offers': %lld, 'batches': %lld, 'accepted': %lld, "
	"'refused': %lld, 'retries': %lld, 'expired': %lld}\n",
	stats.offers, stats.batches, stats.accepted, stats.refused, stats.retries, stats.expired);
    fflush(stdout);
}

static void
flush(const int *slots, int n, int blocked, Number retention)
{
    static Offer *batch[COMMIT];
    int total = 0, gone = 0;
    Number start = millis(), now = time(NULL);
    for (int i = 0; i < n; ++i) {
	Client *c = &clients[slots[i]];
	for (int j = 0; j < c->count; ++j) {
	    c->items[j].feed = c->vector ? i+1 : 0;
	    c->items[j].result = 'T';
	    batch[total++] = &c->items[j];
	}
    }
    if (!blocked)
	gone = commitBatch(batch, total, now, retention ? (useExpireCtl ? now : now-retention) : 0);
    if (gone > 0)
	stats.expired += gone;
    ++stats.batches;
    stats.offers += total;
    for (int i = 0; i < n; ++i) {
	Client *c = &clients[slots[i]];
	char results[VECTOR];
	for (int j = 0; j < c->count; ++j) {
	    char result = results[j] = c->items[j].result;
	    stats.accepted += result == 'O';
	    stats.refused += result == 'R';
	    stats.retries += result == 'T';
	}
	respond(slots[i], results, c->count);
    }
    if (millis()-start >= 1000)
	fprintf(stderr, "slow overview commit %d offers, %lld ms\n", total, (long long)(millis()-start));
}

/* The clock was set back: a date for expiry from before can be far away. */
static void
clockCheck(Number now)
{
    static Number last;
    if (useExpireCtl && now < last) {
	failed = 0;
	SQL("UPDATE gret SET next_due=min(next_due,?)", INT(now+86400));
	resetRow();
	if (failed)	/* again at the next check */
	    return;
    }
    last = now;
}

static int
run(int listener, Number retention)
{
    int blocked = 0, several = 0, slots[CLIENTS];
    Number workStart = millis();
    Number nextWal = 0, walWait = 1000, nextExpiry = 0, nextPack = 0, nextReport = millis()+60000, go = 0;
    for (int i = 0; i < CLIENTS; ++i)
	pollset[i].fd = -1;
    puts("READY DOVS 4 WAL FULL");
    fflush(stdout);
    while (!stopping && !broken) {
	clockCheck((Number)time(NULL));
	Number now = millis();
	if (now >= nextWal) {
	    int stalled, pressure = walBlocked(WAL_LIMIT, &stalled);
	    if (pressure != blocked)
		fprintf(stderr, "DOVS WAL %s\n", pressure ? "paused" : "resumed");
	    blocked = pressure;
	    walWait = stalled && !blocked ? (walWait < 8000 ? walWait*2 : 10000) : 1000;
	    now = millis();
	    nextWal = now+walWait;
	}
	int timeout = 250, full = 1;
	if (retention && !blocked && nextExpiry-now < timeout)
	    timeout = nextExpiry > now ? (int)(nextExpiry-now) : 0;
	for (int i = 0; i < CLIENTS; ++i) {
	    /* Don't charge a client for time spent committing other
	     * offers, expiring, packing or checkpointing between reads. */
	    if (pollset[i].fd >= 0) {
		clients[i].deadline += now-workStart;
		if (clients[i].deadline <= now)
		    reply(i, 'T');
	    }
	    if (clients[i].count && go-now < timeout)
		timeout = go > now ? (int)(go-now) : 0;
	    if (pollset[i].fd < 0)
		full = 0;
	    else if (clients[i].deadline-now < timeout)
		timeout = (int)(clients[i].deadline-now);
	}
	pollset[CLIENTS] = (struct pollfd){full ? -1 : listener, POLLIN, 0};
	if (poll(pollset, CLIENTS+1, timeout) < 0) {
	    if (errno == EINTR) {
		workStart = millis();
		continue;
	    }
	    return refuse("poll: %s", strerror(errno));
	}
	if (pollset[CLIENTS].revents && !admit(listener))
	    return 0;
	int old = 0, ready = 0, count = 0, total = 0;
	size_t bytes = 0;
	for (int i = 0; i < CLIENTS; ++i) {
	    old += clients[i].count > 0;
	    if (pollset[i].revents && !clients[i].count && receive(i, blocked))
		pollset[i].events = 0;
	    ready += clients[i].count > 0;
	}
	/* With several feeds a commit waits a moment for the others: one for
	 * all is cheaper than two that take turns. */
	workStart = now = millis();
	if (!old)
	    go = now + (several ? 2 : 0);
	if (ready && now < go)
	    continue;
	for (int i = 0; ready && i < CLIENTS; ++i) {
	    if (!clients[i].count)
		continue;
	    size_t len = clients[i].offer.len;
	    if (count && (total+clients[i].count > COMMIT || bytes+len > COMMIT_BYTES)) {
		flush(slots, count, blocked, retention);
		if (broken)	/* no commit after it: the others get no answer */
		    return 0;
		count = total = 0;
		bytes = 0;
	    }
	    slots[count++] = i;
	    total += clients[i].count;
	    bytes += len;
	}
	if (count) {
	    flush(slots, count, blocked, retention);
	    several = ready > 1 || poll(pollset, CLIENTS+1, 0) > 0;
	    nextPack = millis()+5000;
	}
	now = millis();
	if (!count && retention && !blocked && now >= nextExpiry) {
	    int more;
	    Number nowSec = (Number)time(NULL);
	    int n = expireBatch(useExpireCtl ? nowSec : nowSec-retention, RETIRE, &more);
	    if (n < 0)
		return 0;
	    stats.expired += n;
	    /* A backlog takes a quarter of the time, the rest is the feed's. */
	    nextExpiry = more ? millis()+3*(millis()-now) : now+30000;
	} else if (!count && !blocked && staged > 0 && now >= nextPack) {
	    int p = packPass(2, (Number)time(NULL));
	    if (p < 0)
		packFailed();
	    nextPack = p > 0 ? millis()+200 : now+30000;
	}
	if (now >= nextReport) {
	    report();
	    nextReport = now+60000;
	}
    }
    return !broken;
}

static void
stop(int sig)
{
    (void)sig;
    stopping = 1;
}

static int
serve(const char *path, Number days)
{
    struct sockaddr_un addr = {0};
    struct stat st;
    int fd, ok = 0;
    addr.sun_family = AF_UNIX;
    if (snprintf(addr.sun_path, sizeof(addr.sun_path), "%s.sock", path) >= (int)sizeof(addr.sun_path)
	|| !owner(path))
	return 0;
    if (lstat(addr.sun_path, &st) == 0 && (!S_ISSOCK(st.st_mode) || unlink(addr.sun_path)))
	return refuse("%s is in the way of the socket, remove it", addr.sun_path);
    signal(SIGPIPE, SIG_IGN);
    signal(SIGINT, stop);
    signal(SIGTERM, stop);
    if ((fd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0)
	return refuse("socket: %s", strerror(errno));
    if (!nonblock(fd) || bind(fd, (struct sockaddr *)&addr, sizeof(addr)))
	refuse("cannot make the socket %s: %s", addr.sun_path, strerror(errno));
    else {
	if (chmod(addr.sun_path, 0600) || listen(fd, CLIENTS))
	    refuse("cannot use the socket %s: %s", addr.sun_path, strerror(errno));
	else {
	    ok = run(fd, days*86400);
	    for (int i = 0; i < CLIENTS; ++i)
		if (pollset[i].fd >= 0)
		    reply(i, 0);
	    report();
	}
	unlink(addr.sun_path);
    }
    close(fd);
    return ok;
}

#ifndef WRITER_TEST
int
main(int argc, char **argv)
{
    char dir[PATH_MAX];
    struct stat st;
    const char *path, *expireCtl = NULL;
    Number days = 0;
    int init = argc == 4 && !strcmp(argv[1], "init");
    int okArgs = init;
    umask(077);
    if (!init && argc >= 4 && !strcmp(argv[1], "serve")) {
	if (argc == 4 && !strcmp(argv[3], "--keep-all"))
	    okArgs = 1;
	else if ((argc == 5 || (argc == 7 && !strcmp(argv[5], "--expire-ctl") && argv[6][0])) &&
	    !strcmp(argv[3], "--retention-days") && decimal(argv[4], 1, 36500, &days)) {
	    expireCtl = argc == 7 ? argv[6] : NULL;
	    okArgs = 1;
	}
    }
    if (!okArgs) {
	fprintf(stderr, "usage: doverwriter init SNAPSHOT ABS_DB\n"
	    "       doverwriter serve ABS_DB (--retention-days DAYS [--expire-ctl FILE] | --keep-all)\n");
	return 1;
    }
    path = argv[init ? 3 : 2];
    if (*path != '/')
	return !refuse("%s is not a full path, it must begin with /", path);
    if (strlen(path)+sizeof(".sock") > sizeof(((struct sockaddr_un *)0)->sun_path))
	return !refuse("%s is too long for the path of a socket, use at most %d characters", path,
	    (int)(sizeof(((struct sockaddr_un *)0)->sun_path)-sizeof(".sock")));
    memcpy(dir, path, strlen(path)+1);
    *strrchr(dir, '/') = 0;
    if (stat(dir, &st) || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077)) {
	return !refuse("use a private directory owned by the writer, %s is not", *dir ? dir : "/");
    }
    if (expireCtl && !loadExpirePolicy(expireCtl, days))
	return 1;
    int ok = init ? initialize(argv[2], path, dir) : serve(path, days);
    if (!ok) {
	const char *err = told ? NULL : sqlError(db) ? sqlError(db) : sqlError(bdb);
	refuse("%s failed for %s%s%s", argv[1], path, err ? ": " : "", err ? err : "");
    }
    shutdownDB();
    return ok ? 0 : 1;
}
#endif
