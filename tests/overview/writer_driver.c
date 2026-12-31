/* Test-only entry points to the exact transaction and maintenance code.
 * The installed executable has no fault injection commands. */
#define WRITER_TEST
#ifndef _GNU_SOURCE
#define _GNU_SOURCE	/* before the first include, as in doverwriter.c */
#endif
static int runBits = 12;	/* RUN_BITS=0: a new run for each article */
#define RUN runBits
static int stagingCap = 24576;
#define STAGING_CAP stagingCap
#if !defined(__linux__) && !defined(__sun)
#define FD_SETSIZE 4096	/* before the first include, as in lib/defs.h */
#endif
#include <stdlib.h>
static int noAlloc;		/* realloc() fails, as without memory */
static void *
testRealloc(void *p, size_t n)
{
    return noAlloc ? NULL : realloc(p, n);
}
#define realloc testRealloc
#include "../../util/doverwriter.c"

static int releases, deny, denyRead, denyDates;
static const char *crashAt;

static void
onStep(const char *where)
{
    if (crashAt && !strcmp(crashAt, where))
	kill(getpid(), SIGKILL);
}

/* Count raw VFS xRead calls on an existing DB for reading 100 old headers of group "a". */
static int vfsReads;
static sqlite3_vfs *baseVfs;
static int (*origRead)(sqlite3_file *, void *, int, sqlite3_int64);
static int
spyRead(sqlite3_file *f, void *buf, int amt, sqlite3_int64 off)
{
    ++vfsReads;
    return origRead(f, buf, amt, off);
}
static int
spyOpen(sqlite3_vfs *v, const char *name, sqlite3_file *f, int flags, int *out)
{
    (void)v;
    int rc = baseVfs->xOpen(baseVfs, name, f, flags, out);
    if (rc == SQLITE_OK && (flags & SQLITE_OPEN_MAIN_DB) && f->pMethods) {
	static sqlite3_io_methods wrap;
	static const sqlite3_io_methods *origM;
	if (!origM) {
	    origM = f->pMethods;
	    wrap = *f->pMethods;
	    origRead = f->pMethods->xRead;
	    wrap.xRead = spyRead;
	}
	if (f->pMethods == origM)
	    f->pMethods = &wrap;
    }
    return rc;
}

static int
countRangeReads(const char *path, int want)
{
    char bpath[PATH_MAX];
    sqlite3 *rd = NULL, *rb = NULL;
    sqlite3_stmt *ms = NULL, *bs = NULL;
    sqlite3_vfs spy;
    baseVfs = sqlite3_vfs_find(NULL);
    spy = *baseVfs;
    spy.zName = "ovspy";
    spy.xOpen = spyOpen;
    sqlite3_vfs_register(&spy, 0);
    snprintf(bpath, sizeof(bpath), "%s.blocks", path);
    if (sqlite3_open_v2(path, &rd, SQLITE_OPEN_READONLY, "ovspy") != SQLITE_OK ||
	sqlite3_open_v2(bpath, &rb, SQLITE_OPEN_READONLY, "ovspy") != SQLITE_OK)
	return -1;
    sqlite3_exec(rd, "PRAGMA cache_size=16;", NULL, NULL, NULL);
    sqlite3_exec(rb, "PRAGMA cache_size=16;", NULL, NULL, NULL);
    sqlite3_prepare_v2(rd, "SELECT m.number,CASE WHEN m.number>g.packed THEN "
	"(SELECT header FROM staging WHERE article_id=m.article_id) END,g.id "
	"FROM newsgroup g CROSS JOIN membership m WHERE g.name=X'61' AND m.group_id=g.id "
	"AND m.number BETWEEN 1 AND ? ORDER BY m.number", -1, &ms, NULL);
    sqlite3_prepare_v2(rb, "SELECT first_num,last_num,data FROM block WHERE group_id=? AND first_num<=? "
	"ORDER BY first_num DESC LIMIT 1", -1, &bs, NULL);
    vfsReads = 0;
    sqlite3_bind_int64(ms, 1, want);
    Number cFirst = -1, cLast = -1;
    int got = 0;
    while (sqlite3_step(ms) == SQLITE_ROW) {
	Number num = sqlite3_column_int64(ms, 0), gid = sqlite3_column_int64(ms, 2);
	if (sqlite3_column_type(ms, 1) == SQLITE_NULL && (num < cFirst || num > cLast)) {
	    sqlite3_bind_int64(bs, 1, gid);
	    sqlite3_bind_int64(bs, 2, num);
	    if (sqlite3_step(bs) != SQLITE_ROW) { got = -1; break; }
	    cFirst = sqlite3_column_int64(bs, 0);
	    cLast = sqlite3_column_int64(bs, 1);
	    Byte *raw; size_t rlen;
	    if (decompressBlock(sqlite3_column_blob(bs, 2), (size_t)sqlite3_column_bytes(bs, 2), &raw, &rlen) <= 0) { got = -1; break; }
	    sqlite3_reset(bs);
	}
	++got;
    }
    sqlite3_finalize(ms);
    sqlite3_finalize(bs);
    sqlite3_close(rb);
    sqlite3_close(rd);
    return got == want ? vfsReads : -1;
}

static int
gate(void *arg, int op, const char *name, const char *detail,
     const char *database, const char *trigger)
{
    (void)database;
    (void)trigger;
    if (denyRead && op == SQLITE_READ && !strcmp(name, "newsgroup"))
	return SQLITE_DENY;
    if (denyDates && op == SQLITE_UPDATE && !strcmp(name, "gret"))
	return SQLITE_DENY;
    if (op == SQLITE_SAVEPOINT && !strcmp(name, "RELEASE") && !strcmp(detail, "offer"))
	++releases;
    if (op == SQLITE_TRANSACTION && !strcmp(name, "COMMIT")) {
	if (!strcmp(arg, "crash"))
	    kill(getpid(), SIGKILL);
	if (deny)
	    return SQLITE_DENY;
    }
    return SQLITE_OK;
}

/* From the first offer on no transaction can end. */
static int
stuck(void *arg, int op, const char *name, const char *detail,
      const char *database, const char *trigger)
{
    static int offered;
    (void)arg;
    (void)database;
    (void)trigger;
    if (op == SQLITE_SAVEPOINT && !strcmp(detail, "offer"))
	offered = 1;
    return offered && op == SQLITE_TRANSACTION && strcmp(name, "BEGIN") ? SQLITE_DENY : SQLITE_OK;
}

static int
onOpen(sqlite3 *conn, char **error, const void *api)
{
    (void)error;
    (void)api;
    return sqlite3_set_authorizer(conn, stuck, NULL);
}

/* parse() writes into the body, so each try has a copy. */
static void
try(Offer *offers, int count, Number now, Number cutoff)
{
    static Offer copy[COMMIT], *batch[COMMIT];
    for (int i = 0; i < count; ++i) {
	copy[i] = offers[i];
	copy[i].body = memcpy(malloc(copy[i].len), offers[i].body, copy[i].len);
	batch[i] = &copy[i];
    }
    commitBatch(batch, count, now, cutoff);
    for (int i = 0; i < count; ++i) {
	offers[i].result = copy[i].result;
	free(copy[i].body);
    }
}

int
main(int argc, char **argv)
{
    static Offer offers[COMMIT];
    int count = 0, more;
    Byte prefix[4];
    (void)initialize;
    if (getenv("RUN_BITS"))
	runBits = atoi(getenv("RUN_BITS"));
    if (getenv("EXPIRE_CTL")) {
	Number defDays = getenv("DEFAULT_DAYS") ? strtoll(getenv("DEFAULT_DAYS"), NULL, 10) : 3650;
	if (!loadExpirePolicy(getenv("EXPIRE_CTL"), defDays))
	    return 1;
    }
    if (argc != 5)
	return 1;
    const char *mode = argv[2];
    Number now = strtoll(argv[3], NULL, 10);
    if (!strcmp(mode, "group-secs")) {
	printf("%lld\n", (long long)groupRetention(argv[4], defaultRetention));
	return 0;
    }
    if (!strcmp(mode, "read-count")) {
	int r = countRangeReads(argv[1], atoi(argv[4]));
	if (r < 0) return 1;
	printf("%d\n", r);
	return 0;
    }
    if (!strcmp(mode, "serve-stuck")) {	/* serve() opens the files itself */
	if (sqlite3_auto_extension((void (*)(void))onOpen) != SQLITE_OK) return 2;
	int ok = serve(argv[1], 0);
	shutdownDB();
	return ok ? 0 : 1;
    }
    stepHook = onStep;
    if (!owner(argv[1]))
	return 1;
    if (!strcmp(mode, "staged-cap")) {
	/* All articles but the last one expire. With one header left, staging
	 * is far below the cap of argv[4]: a pack of a busy feed takes none. */
	stagingCap = atoi(argv[4]);
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    if (!n || n > MAX_BODY || count >= COMMIT) return 1;
	    offers[count].len = n;
	    if (!(offers[count].body = malloc(n)) || fread(offers[count].body, 1, n, stdin) != n) return 1;
	    ++count;
	}
	if (count < 2) return 1;
	try(offers, count-1, now, 0);
	if (expireBatch(now+1, RETIRE, &more) != count-1) return 1;
	try(offers+count-1, 1, now+2, 0);
	int packed = packPass(0, now+2);
	if (row) return 1;	/* an open statement holds the WAL */
	printf("%d %lld\n", packed, (long long)staged);
    } else if (!strcmp(mode, "policy")) {
	if (!scalar(db, "PRAGMA synchronous", "2") ||
	    !scalar(db, "PRAGMA journal_mode", "wal") ||
	    !scalar(db, "PRAGMA page_size", "4096") ||
	    !scalar(db, "PRAGMA wal_autocheckpoint", "16384") ||
	    !scalar(bdb, "PRAGMA page_size", "65536") ||
	    !scalar(bdb, "PRAGMA journal_mode", "wal"))
	    return 1;
    } else if (!strcmp(mode, "pack") || !strcmp(mode, "pack-live") || !strcmp(mode, "pack-crash") || !strcmp(mode, "full-blocks")) {
	if (!strcmp(mode, "pack-crash"))
	    crashAt = "pack-mid";
	if (!strcmp(mode, "full-blocks")) {
	    if (!BSQL("PRAGMA page_count")) return 1;
	    Number cap = col(0);
	    resetRow();
	    char q[64], exp[32];
	    snprintf(q, sizeof(q), "PRAGMA max_page_count=%lld", (long long)cap);
	    snprintf(exp, sizeof(exp), "%lld", (long long)cap);
	    if (!scalar(bdb, q, exp)) return 1;
	}
	int n = packPass(!strcmp(mode, "pack-live") ? 2 : 1, now);
	printf("%d\n", n);
    } else if (!strcmp(mode, "expire") || !strcmp(mode, "exp-crash") || !strcmp(mode, "exp-nomem")) {
	if (!strcmp(mode, "exp-crash"))
	    crashAt = "exp-mid";
	noAlloc = !strcmp(mode, "exp-nomem");
	int n = expireBatch(now, atoi(argv[4]), &more);
	if (n < 0)
	    return 1;
	printf("%d %d\n", n, more);
    } else if (!strcmp(mode, "retire-steps")) {
	/* An offer, then expiry until it is through: the VM steps of each expiry. */
	Offer o = {0};
	if (fread(prefix, 1, 4, stdin) != 4 || !(o.len = unpack(prefix, 4)) || o.len > MAX_BODY ||
	    !(o.body = malloc(o.len)) || fread(o.body, 1, o.len, stdin) != o.len) return 1;
	try(&o, 1, now, 0);
	free(o.body);
	for (more = 1; more; ) {
	    int steps = 0;
	    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
		sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 1);
	    if (o.result != 'O' || expireBatch(now, RETIRE, &more) < 0) return 1;
	    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
		steps += sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 0);
	    printf("%d\n", steps);
	}
    } else if (!strcmp(mode, "in-turn")) {
	/* One process: each offer in a commit of its own, argv[4] seconds apart,
	 * or at the times in TIMES. The clock check of offer FAIL_CHECK fails. */
	char *times = getenv("TIMES");
	int failCheck = getenv("FAIL_CHECK") ? atoi(getenv("FAIL_CHECK")) : -1;
	if (failCheck >= 0 && sqlite3_set_authorizer(db, gate, argv[2]) != SQLITE_OK) return 1;
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    Offer o = { .len = n, .body = n ? malloc(n) : NULL };
	    if (!n || !o.body || fread(o.body, 1, n, stdin) != n) return 1;
	    int steps = 0;
	    if (times)
		now = strtoll(times, &times, 10);
	    denyDates = failCheck-- == 0;
	    clockCheck(now);
	    denyDates = 0;
	    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
		sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 1);
	    try(&o, 1, now, now);
	    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
		steps += sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 0);
	    fprintf(stderr, "%d\n", steps);
	    putchar(o.result);
	    free(o.body);
	    now += atoll(argv[4]);
	}
    } else if (!strcmp(mode, "purge-fail")) {
	/* Deny bdb COMMIT across 64 commits with expiry so purgeBlocks() fails twice. */
	if (sqlite3_set_authorizer(bdb, gate, "deny") != SQLITE_OK) return 1;
	deny = 1;
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    Offer o = { .len = n, .body = n ? malloc(n) : NULL };
	    if (!n || !o.body || fread(o.body, 1, n, stdin) != n) return 1;
	    try(&o, 1, now, atoll(argv[4]));
	    putchar(o.result);
	    free(o.body);
	}
    } else if (!strcmp(mode, "pack-fail2")) {
	/* Batch 1 -> packPass fails on db COMMIT -> Batch 2 (late numbers) -> packPass succeeds.
	 * With argv[4] 1 the next pass cannot read the groups before that. */
	int phase = 0;
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    if (!n) {
		try(offers, count, now, 0);
		for (int i = 0; i < count; ++i) free(offers[i].body);
		count = 0;
		if (phase++ == 0) {
		    if (sqlite3_set_authorizer(db, gate, "deny") != SQLITE_OK) return 1;
		    deny = 1;
		    if (packPass(1, now) != -1) return 1;
		    deny = 0;
		    denyRead = atoi(argv[4]);
		    if (denyRead && packPass(1, now) != -1) return 1;
		    denyRead = 0;
		}
		continue;
	    }
	    if (n > MAX_BODY || count >= COMMIT) return 1;
	    offers[count].len = n;
	    if (!(offers[count].body = malloc(n)) || fread(offers[count].body, 1, n, stdin) != n) return 1;
	    ++count;
	}
	if (count) {
	    try(offers, count, now, 0);
	    for (int i = 0; i < count; ++i) free(offers[i].body);
	}
	if (packPass(1, now) < 0) return 1;
    } else if (!strcmp(mode, "wide-pack") || !strcmp(mode, "wide-pack-fail")) {
	/* Commit batches of argv[4] articles without idle packPass(). */
	if (!strcmp(mode, "wide-pack-fail")) {
	    if (sqlite3_set_authorizer(bdb, gate, "deny") != SQLITE_OK) return 1;
	    deny = 1;
	}
	int bsz = atoi(argv[4]);
	if (bsz < 1 || bsz > COMMIT) return 1;
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    if (!n || n > MAX_BODY) return 1;
	    offers[count].len = n;
	    if (!(offers[count].body = malloc(n)) || fread(offers[count].body, 1, n, stdin) != n) return 1;
	    if (++count == bsz) {
		try(offers, count, now, 0);
		for (int i = 0; i < count; ++i) {
		    if (offers[i].result != 'O') return 1;
		    free(offers[i].body);
		}
		count = 0;
	    }
	}
	if (count) {
	    try(offers, count, now, 0);
	    for (int i = 0; i < count; ++i) {
		if (offers[i].result != 'O') return 1;
		free(offers[i].body);
	    }
	}
    } else if (!strcmp(mode, "late-steps")) {
	/* Commit batch 1 (normal) + pack -> batch 2 (late keep=1) -> batch 3 (normal) + pack
	 * -> batch 4 (normal) + pack, printing SQLite VM steps of the final packPass().
	 * With argv[4] above 0 as the cap of staging the last pass is one of a feed above it. */
	int phase = 0, cap = atoi(argv[4]);
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    if (!n) {
		if (count) {
		    try(offers, count, now, 0);
		    for (int i = 0; i < count; ++i) {
			if (offers[i].result != 'O') return 1;
			free(offers[i].body);
		    }
		    count = 0;
		}
		if (phase == 0 || phase == 2) {
		    if (packPass(1, now) < 0) return 1;
		} else if (phase == 3) {
		    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
			sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 1);
		    if (cap) stagingCap = cap;
		    if (packPass(cap ? 0 : 1, now) <= 0) return 1;
		    int steps = 0;
		    for (size_t i = 0; i < sizeof(cache)/sizeof(cache[0]) && cache[i].stmt; ++i)
			steps += sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 0);
		    printf("%d\n", steps);
		}
		++phase;
		continue;
	    }
	    if (n > MAX_BODY || count >= COMMIT) return 1;
	    offers[count].len = n;
	    if (!(offers[count].body = malloc(n)) || fread(offers[count].body, 1, n, stdin) != n) return 1;
	    ++count;
	}
    } else if (!strcmp(mode, "blocked")) {
	printf("%d\n", walBlocked(now, NULL));
    } else if (!strcmp(mode, "cancel-steps")) {
	/* Measure the actual N lookup, without depending on wall clock time:
	 * the article is here, but not in this group. */
	Cancel missing = { .name = "b", .target = "<0@test.invalid>" };
	int steps = 0;
	for (int i = 0; i < 64 && cache[i].stmt; ++i)
	    sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 1);
	if (cancel(&missing, now) != 'O')
	    return 1;
	for (int i = 0; i < 64 && cache[i].stmt; ++i)
	    steps += sqlite3_stmt_status(cache[i].stmt, SQLITE_STMTSTATUS_VM_STEP, 0);
	printf("%d\n", steps);
    } else {
	if (!strcmp(mode, "full")) {
	    if (!SQL("PRAGMA page_count"))
		return 1;
	    long long cap = col(0)+4;
	    resetRow();
	    char query[80], expected[40];
	    snprintf(query, sizeof(query), "PRAGMA max_page_count=%lld", cap);
	    snprintf(expected, sizeof(expected), "%lld", cap);
	    if (!scalar(db, query, expected))
		return 1;
	}
	if (!strcmp(mode, "crash") && !execSQL("PRAGMA cache_size=8"))
	    return 1;
	while (fread(prefix, 1, 4, stdin) == 4) {
	    size_t n = unpack(prefix, 4);
	    if (n > MAX_BODY || !n || count >= COMMIT)
		return 1;
	    Offer *o = &offers[count++];
	    o->len = n;
	    if (!(o->body = malloc(n)) || fread(o->body, 1, n, stdin) != n)
		return 1;
	}
	if (!count || sqlite3_set_authorizer(db, gate, argv[2]) != SQLITE_OK)
	    return 1;
	if (!strcmp(mode, "again")) {	/* the second half fails once, then all come again */
	    try(offers, count/2, now, 0);
	    deny = 1;
	    try(offers+count/2, count-count/2, now, 0);
	    deny = 0;
	    try(offers+count/2, count-count/2, now, 0);
	}
	deny = !strcmp(mode, "deny");
	/* with a cutoff the old articles go in the same transaction */
	try(offers, count, now, atoll(argv[4]));
	if (!sqlite3_get_autocommit(db) || (!strcmp(mode, "full") && releases != 1))
	    return 1;
	for (int i = 0; i < count; ++i) {
	    putchar(offers[i].result);
	    free(offers[i].body);
	}
    }
    shutdownDB();
    return 0;
}
