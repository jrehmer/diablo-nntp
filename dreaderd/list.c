
/*
 * LIST.C
 *
 *	NNTP LIST commands.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"

Prototype void NNTPList(Connection *conn, char **pptr);
Prototype void NNTPListActive(Connection *conn, char **pptr);
Prototype void NNTPListActiveTimes(Connection *conn, char **pptr);
Prototype void NNTPListHeaders(Connection *conn, char **pptr);
Prototype void NNTPListNewsgroups(Connection *conn, char **pptr);
Prototype void NNTPListExtensions(Connection *conn, char **pptr);
Prototype void NNTPListDistributions(Connection *conn, char **pptr);
Prototype void NNTPListDistribPats(Connection *conn, char **pptr);
Prototype void NNTPListOverviewFmt(Connection *conn, char **pptr);
Prototype void NNTPListSubscriptions(Connection *conn, char **pptr);
Prototype void NNTPListModerators(Connection *conn, char **pptr);
Prototype void NNTPListGroup(Connection *conn, char **pptr);
Prototype void NNTPNewgroups(Connection *conn, char **pptr);
Prototype void NNTPXGTitle(Connection *conn, char **pptr);

void NNStartListActiveScan(Connection *conn, const char *wc, TimeRestrict *tr, int mode);
void NNListActiveScan(Connection *conn);
void NNListGroup(Connection *conn);

/*
 * ListPatFree() - forget the wildmat of a LIST that is done
 */
static void
ListPatFree(Connection *conn)
{
    zfreeStr(&conn->co_MemPool, &conn->co_ListPat);
    if (conn->co_ListPats != NULL) {
	zfree(&conn->co_MemPool, conn->co_ListPats, conn->co_ListPatsSize);
	conn->co_ListPats = NULL;
    }
}

/*
 * ListPatSet() - keep the wildmat of a LIST in co_ListPat and its patterns in
 *		  co_ListPats.  NULL: no wildmat, every group matches.
 *
 * A wildmat is one or more patterns with commas between them (RFC 3977 4.1).
 * A '!' before a pattern excludes the groups it matches, and the last pattern
 * that matches a group decides (4.2): GroupFindWild() does that.
 *
 * An empty pattern ("a,,b", "a,") is left out and gets no entry in
 * co_ListPats, as in NEWNEWS (ListActiveGroups()).  With nothing but commas
 * co_ListPats stays NULL, and no group matches.  The patterns are one allocation: with readerlistmaxlen 0
 * there can be some 500000 of them.
 */
static void
ListPatSet(Connection *conn, const char *wc)
{
    GroupList *gl;
    GroupList *last = NULL;
    const char *p;
    char *buf;
    char *ng;
    int n = 0;

    ListPatFree(conn);
    if (wc == NULL)
	return;
    conn->co_ListPat = zallocStr(&conn->co_MemPool, wc);
    /* count the patterns that are not empty: the ones strtok() returns below */
    for (p = wc + strspn(wc, ","); *p; p += strspn(p, ",")) {
	++n;
	p += strcspn(p, ",");
    }
    if (n == 0)
	return;

    /* room for n patterns, then the copy of the wildmat that strtok() cuts */
    conn->co_ListPatsSize = n * sizeof(GroupList) + strlen(wc) + 1;
    gl = zalloc(&conn->co_MemPool, conn->co_ListPatsSize);
    conn->co_ListPats = gl;
    buf = (char *)(gl + n);
    strcpy(buf, wc);
    for (ng = strtok(buf, ","); ng != NULL; ng = strtok(NULL, ",")) {
	gl->group = ng;
	if (last != NULL)
	    last->next = gl;
	last = gl++;
    }
}

static int
ListActiveMatch(Connection *conn, const char *group, struct GroupList *groups)
{
    return (conn->co_ListPat == NULL || GroupFindWild(group, conn->co_ListPats)) &&
	(groups == NULL || GroupFindWild(group, groups));
}

/*
 * readerlistmaxlen: the wildmat of LIST ACTIVE, LIST ACTIVE.TIMES, LIST
 * NEWSGROUPS and XGTITLE is matched against every active group, so its
 * length bounds that work.  The default, 497 bytes, is the longest
 * argument RFC 3977 3.1 allows.  0 sets no limit.  Nonzero: refused, the
 * reply is sent.
 */
static int
ListPatTooLong(Connection *conn, const char *wc)
{
    if (wc == NULL || DOpts.ReaderListMaxLen <= 0 ||
		strlen(wc) <= (size_t)DOpts.ReaderListMaxLen)
	return(0);
    MBLogPrintf(conn, &conn->co_TMBuf, "501 Argument too long\r\n");
    NNCommand(conn);
    return(1);
}

/*
 * ListExtraArg() - a word is left on the line after the arguments that the
 * LIST keyword takes: 501 and no list (RFC 3977 3.2.1 and 7.6.1).  pptr is
 * NULL for LIST without a keyword.  Nonzero: refused, the reply is sent.
 */
static int
ListExtraArg(Connection *conn, char **pptr)
{
    if (pptr == NULL || parseword(pptr, " \t") == NULL)
	return(0);
    NNBadCommandUse(conn);
    return(1);
}

/*
 * A pass of NNListActiveScan() looks at no more than LIST_PASS_RECORDS
 * active records, fewer with a long pattern: one match of the pattern per
 * record, about LIST_PASS_PATBYTES bytes of pattern in all.  A match costs
 * more than the pattern's length: up to about that length times the length
 * of the group name (WildCmp() retries the part after a '*' at each place
 * of the name; the patterns of a wildmat with commas add up to no more
 * than that), so a pass is bounded by about LIST_PASS_PATBYTES times the
 * longest group name it looks at, and by LIST_PASS_RECORDS records.  A
 * longer wildmat (readerlistmaxlen 0, or set that high) still gets one
 * record in each pass.  A wildmat of 497 bytes made of many patterns comes
 * near that bound, one pattern of that length does not: each try ends where
 * the name ends.  It then returns to the reader loop, which serves the other clients of this
 * process before it calls the scan again.  Groups that do not match write
 * nothing, so the output buffer alone would not end a pass before the end
 * of the active file.
 *
 * The deleted rows a pass steps over are bounded too, by their bytes: no
 * more than about LIST_PASS_SKIPBYTES of them (KPDBScanNextMax(); the first
 * pass twice that, with the first step of the scan in
 * NNStartListActiveScan()), and the row that crosses the bound is the last.
 * A deleted row costs only the search for its newline, under a nanosecond
 * a byte (about 80 MB of them took 27-35 ms on a 4-CPU test VM), so a pass spends
 * about half a millisecond on them, and a long run takes few passes.  Each
 * pass costs a round of the reader loop: when a pass stopped after 1000
 * deleted rows, a LIST over 2.5 million of them took two to three times
 * as long as the walk itself.  KPDBScanNext() walks a run of deleted rows
 * in one call, however long; every replacement of a record by a longer or
 * shorter one leaves a deleted row behind until the file is trimmed (dkp
 * -t).  A pass that stops in such a run keeps the last deleted row it
 * looked at in co_ListRec, and the next pass goes on after it.
 */
#define LIST_PASS_RECORDS	1000
#define LIST_PASS_PATBYTES	(128 * 1024)
#define LIST_PASS_SKIPBYTES	(1024 * 1024)

/*
 * Non-blocking calls which attempt to obtain a read or write lock on the
 * active file cache. Return 0 in case of success, -1 in case of failure
 * due to other locks not permitting the request.
 *
 * Unlock calls always succeed.
 */
Prototype int ActiveCacheReadLock(void);
Prototype void ActiveCacheReadUnlock(void);
Prototype int ActiveCacheWriteLock(void);
Prototype void ActiveCacheWriteUnlock(void);

/* Cache management functions */
Prototype void ActiveCacheFreeMain(void);

Prototype GroupList *ListActiveGroups(Connection *conn, char *pat);

int ActiveCacheValid(KPDB *kpdb);
void ActiveCacheMarkValid(KPDB *kpdb);
activeCacheEnt *ActiveCacheFind(activeCacheEnt *ac, long long cts);
activeCacheEnt *ActiveCacheGetNext(activeCacheEnt *ac);
void ActiveCacheInsertHelper(activeCacheEnt **acp, activeCacheEnt *parent,
			     char *newGroup, long long newCts);
void ActiveCacheInsert(activeCacheEnt **acp, char *newGroup,
		       long long newCts);

/*
 * Active file cache -- locks, last-updated, and actual cache
 *
 * The read lock is 0 iff no request is accessing the database at this
 * time. It is probably not necessary, but it's there as a safeguard
 * against bad code which doesn't copy cache contents into local space
 * before letting other processes run. When there are multiple requests
 * in progress accessing the cache, the read lock should be equal to
 * the number of such requests.
 *
 * The write lock is 0 iff it is safe to use the cache. The write lock
 * and the read lock should never be non-zero at the same time.
 *
 * activeCache_AppendSeq is the active file append sequence. The cache
 * is valid iff activeCache_AppendSeq is the same as the append sequence
 * in the active file KPDB and activeCache is not NULL.
 *
 * Note that CTS might change without an append happening. However,
 * this cache should ONLY be used for "list newgroups", and we ignore
 * groups which spuriously change their CTS field without really
 * being a new group.
 */
int activeCache_ReadLock = 0;
int activeCache_WriteLock = 0;
int activeCache_AppendSeq = 0;

struct activeCacheEnt *activeCache = NULL;
MemPool *activeCache_MemPool;

void 
NNTPList(Connection *conn, char **pptr)
{
    /*
     * list active [groupwild]
     * list active.times
     * list newsgroups [groupwild]
     * list extensions
     * list distributions
     * list distrib.pats
     * list overview.fmt
     * list subscriptions
     * list moderators
     */
    char *ltype = parseword(pptr, " \t");

    if (ltype) {
	int i;
	for (i = 0; ltype[i]; ++i)
	    ltype[i] = tolower((int)(unsigned char)ltype[i]);
    }
    /*
     * The group lists need read access, as GROUP and NEWGROUPS do
     * (CMDF_READ); the lists that describe the server (extensions,
     * headers, overview.fmt, distributions, distrib.pats, moderators)
     * do not.
     */
    if ((conn->co_Auth.dr_Flags & DF_READ) == 0 &&
	(ltype == NULL || strcmp(ltype, "active") == 0 ||
	strcmp(ltype, "active.times") == 0 ||
	strcmp(ltype, "newsgroups") == 0 ||
	strcmp(ltype, "subscriptions") == 0)
    ) {
	NNReadDenied(conn);
	return;
    }
    if (ltype == NULL) {
	NNTPListActive(conn, NULL);
    } else if (strcmp(ltype, "active") == 0) {
	NNTPListActive(conn, pptr);
    } else if (strcmp(ltype, "active.times") == 0) {
	NNTPListActiveTimes(conn, pptr);
    } else if (strcmp(ltype, "headers") == 0) {
	NNTPListHeaders(conn, pptr);
    } else if (strcmp(ltype, "newsgroups") == 0) {
	NNTPListNewsgroups(conn, pptr);
    } else if (strcmp(ltype, "extensions") == 0) {
	NNTPListExtensions(conn, pptr);
    } else if (strcmp(ltype, "distributions") == 0) {
	NNTPListDistributions(conn, pptr);
    } else if (strcmp(ltype, "distrib.pats") == 0) {
	NNTPListDistribPats(conn, pptr);
    } else if (strcmp(ltype, "overview.fmt") == 0) {
	NNTPListOverviewFmt(conn, pptr);
    } else if (strcmp(ltype, "subscriptions") == 0) {
	NNTPListSubscriptions(conn, pptr);
    } else if (strcmp(ltype, "moderators") == 0) {
	NNTPListModerators(conn, pptr);
    } else {
	NNBadCommandUse(conn);
    }
}

void
NNTPListExtensions(Connection *conn, char **pptr)
{
    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "202 Extensions supported:\r\n");
    MBLogPrintf(conn, &conn->co_TMBuf, "HDR\r\n");
    MBLogPrintf(conn, &conn->co_TMBuf, "OVER\r\n");
    MBLogPrintf(conn, &conn->co_TMBuf, ".\r\n");
}

void 
NNTPListActive(Connection *conn, char **pptr)
{
    const char *wc = NULL;

    if (pptr)
	wc = parseword(pptr, " \t");	/* may also be NULL */
    else
	wc = "*";
    if (ListExtraArg(conn, pptr) || ListPatTooLong(conn, wc))
	return;

    MBLogPrintf(conn, &conn->co_TMBuf, "215 Newsgroups in form \"group high low flags\".\r\n");

    NNStartListActiveScan(conn, wc, NULL, COM_ACTIVE);
}

void
NNStartListActiveScan(Connection *conn, const char *wc, TimeRestrict *tr, int mode)
{
    /*
     * Setup list pattern
     */

    ListPatSet(conn, wc);
    if (tr)
	conn->co_TimeRestrict = *tr;

    /*
     * Optimize NEWGROUPS requests via active file cache
     */

    if ((mode == COM_NEWGROUPS) && tr) {
	if (ActiveCacheValid(KDBActive) && (ActiveCacheReadLock() == 0)) {
	    conn->co_ListCacheMode = ACMODE_READ;
	    conn->co_ListCachePtr = ActiveCacheFind(activeCache, tr->tr_Time);
	    conn->co_ListCacheGroups = conn->co_ListCachePtr ?
		conn->co_ListCachePtr->nglist : NULL;
	} else {
	    if (ActiveCacheWriteLock() == 0) {
		ActiveCacheFreeMain();
		/*
		 * Remember the generation before scanning.  An append during
		 * the build must leave the finished cache out of date.
		 */
		ActiveCacheMarkValid(KDBActive);
		conn->co_ListCacheMode = ACMODE_WRITE;
	    }
	}
    }

    /*
     * Initiate active file scan, but optimize if specific group requested:
     * one pattern that is a plain name.
     */

    if (wc == NULL || *wc == '!' || strpbrk(wc, "*?,") != NULL) {
	int skip = LIST_PASS_SKIPBYTES;	/* deleted rows before the first record */

	conn->co_ListRec = (conn->co_ListCacheMode == ACMODE_READ) ? 0 :
		KPDBScanFirstMax(KDBActive, 0, &conn->co_ListRecLen, &skip);
	conn->co_Flags |= COF_PATISWILD;
    } else {
	conn->co_ListRec = (conn->co_ListCacheMode == ACMODE_READ) ? 0 :
		   KPDBReadRecordOff(KDBActive, wc, 0, &conn->co_ListRecLen);
	conn->co_Flags &= ~COF_PATISWILD;
    }
    conn->co_ArtMode = mode;
    NNListActiveScan(conn);
}

void
NNListActiveScan(Connection *conn)
{
    struct GroupList *groups = conn->co_Auth.dr_ListGroupDef->gr_Groups;
    int maxrecs = LIST_PASS_RECORDS;
    int recs = 0;
    int skip = LIST_PASS_SKIPBYTES;	/* bytes of deleted rows to step over */

    conn->co_Func = NNListActiveScan;
    conn->co_State = "listac";

    if (conn->co_ListPat != NULL) {
	size_t plen = strlen(conn->co_ListPat) + 1;

	if (plen > LIST_PASS_PATBYTES / LIST_PASS_RECORDS)
	    maxrecs = (int)(LIST_PASS_PATBYTES / plen);
	if (maxrecs < 1)
	    maxrecs = 1;
    }

    while ((conn->co_TMBuf.mh_Bytes < MBUF_HIWAT) &&
	   (((conn->co_ListCacheMode != ACMODE_READ) &&
	     conn->co_ListRec) || 
	    ((conn->co_ListCacheMode == ACMODE_READ) &&
	     conn->co_ListCacheGroups))) {
	int glen;
	int match;
	int lockrec;
	long long cts_time = 0;
	const char *cts = NULL;
	const char *group;
	char grpbuf[MAXGNAME];
	const char *rec;

	/*
	 * This pass is done (LIST_PASS_RECORDS, or LIST_PASS_SKIPBYTES of
	 * deleted rows).  co_ListRec or co_ListCacheGroups is the record not
	 * yet looked at, or the deleted row the scan stopped at: the next
	 * pass starts there.  Set WFds so that the reader loop calls us again
	 * even when nothing waits to be written.
	 */
	if (++recs > maxrecs || skip <= 0) {
	    FD_SET(conn->co_Desc->d_Fd, &WFds);
	    return;
	}

	if (conn->co_ListCacheMode == ACMODE_READ) {
	    char *grpname = conn->co_ListCacheGroups->group;

	    /* A miss in KPDB can wait for a sort.  Do not look up rejected names. */
	    if (!ListActiveMatch(conn, grpname, groups))
		goto next;
	    rec = KPDBReadRecord(KDBActive, grpname, 0, &conn->co_ListRecLen);
	} else {
	    rec = KPDBReadRecordAt(KDBActive, conn->co_ListRec, 0, NULL);
	    /*
	     * a deleted row: where the last step of the scan stopped
	     * (KPDBScanNextMax()), or a record replaced since; the scan of
	     * the file reaches the new copy later
	     */
	    if (rec && rec[0] != '+' && (conn->co_Flags & COF_PATISWILD))
		goto next;
	}

	group = rec ?
		KPDBGetField(rec, conn->co_ListRecLen, NULL, &glen, NULL) :
		"";

	if (*group && (glen < MAXGNAME)) {
	    bcopy(group, grpbuf, glen);
	    grpbuf[glen] = 0;

	    match = conn->co_ListCacheMode == ACMODE_READ ||
		ListActiveMatch(conn, grpbuf, groups);
	    lockrec = match;
	    if (match) {
		/*
		 * note: because we are locking a previously retrieved but unlocked
		 * record, the record may be marked as deleted.  We cannot do
		 * KPDBWrite()'s with KP_LOCK_CONTINUE in this case because it
		 * may not properly locate the record to continue the lock at.
		 */
		KPDBLock(KDBActive, rec);
	    } else if (conn->co_ListCacheMode == ACMODE_WRITE) {
		/* A cache-only read need not wait for an excluded record. */
		if (hflock(KDBActive->kp_Fd, rec - KDBActive->kp_MapBase,
			   XLOCK_SH | XLOCK_NB) != 0) {
		    ActiveCacheFreeMain();
		    ActiveCacheWriteUnlock();
		    conn->co_ListCacheMode = ACMODE_NONE;
		    goto next;
		}
		lockrec = 1;
	    }

	    /*
	     * The record may have been replaced between the unlocked read
	     * and the lock: KPDBWrite() publishes the new record before it
	     * marks the old one deleted.  A wildcard scan of the file reaches
	     * the new copy later, so it skips the deleted one.  A cached name
	     * or a single name is not scanned again: look it up once more,
	     * a few times at most.
	     */
	    if (lockrec && rec[0] != '+') {
		int tries;

		KPDBUnlock(KDBActive, rec);
		if (conn->co_ListCacheMode != ACMODE_READ &&
		    (conn->co_Flags & COF_PATISWILD))
		    goto next;
		for (tries = 0; tries < 4; ++tries) {
		    rec = KPDBReadRecord(KDBActive, grpbuf, 0, &conn->co_ListRecLen);
		    if (rec == NULL)
			goto next;
		    KPDBLock(KDBActive, rec);
		    if (rec[0] == '+')
			break;
		    KPDBUnlock(KDBActive, rec);
		}
		if (tries >= 4)
		    goto next;
	    }

	    /*
	     * Cache CTS even for groups outside this reply's filter.
	     * A cache build needs those records too; other scans can
	     * skip their record locks.
	     */
	    if (conn->co_ArtMode == COM_NEWGROUPS && lockrec) {
		cts = KPDBGetField(rec, conn->co_ListRecLen, "CTS", NULL, NULL);
		if (cts) {
		    /*
		     * CTS is up to 8 hex digits, good to 2106.  long long
		     * holds that where time_t has 32 bits too (D-382).
		     */
		    cts_time = (long long)strtoull(cts, NULL, 16);
		    if (conn->co_ListCacheMode == ACMODE_WRITE)
			ActiveCacheInsert(&activeCache, grpbuf, cts_time);
		}
	    }

	    if (match) {
		if (conn->co_ArtMode == COM_GROUPDESC) {
		    int glen;
		    const char *desc = KPDBGetField(rec, conn->co_ListRecLen, "GD", &glen, "?");

		    MBPrintf(&conn->co_TMBuf, "%s\t", grpbuf);
		    MBWriteDecode(&conn->co_TMBuf, desc, glen);
		    MBWrite(&conn->co_TMBuf, "\r\n", 2);
		} else if (conn->co_ArtMode == COM_ACTIVE) {
		    int flen;

		    const char *flags = KPDBGetField(rec, conn->co_ListRecLen, "S", &flen, "n");
		    artno_t ne = strtoll(KPDBGetField(rec, conn->co_ListRecLen, "NE", NULL, "0"), NULL, 10);
		    artno_t nb = strtoll(KPDBGetField(rec, conn->co_ListRecLen, "NB", NULL, "0"), NULL, 10);

#ifdef SQLITE_READER_ENABLED
		    if (DOpts.ReaderOverLive && !OvSqliteNumbers(grpbuf, &nb, &ne, NULL)) {
			if (lockrec)
			    KPDBUnlock(KDBActive, rec);
			if (OverStoreFailed()) {
			    NNTerminate(conn);
			    return;
			}
			goto next;
		    }
#endif
		    /*
		     * NOTE: we cannot use *.*s because it's broken on most
		     * platforms... it will strlen() the string, and the string
		     * in this case is the entire size of the active file!
		     */

		    MBPrintf(&conn->co_TMBuf, "%s %010lld %010lld ",
			grpbuf,
			artno_ne(nb, ne, conn->co_Numbering),
			artno_nb(nb, ne, conn->co_Numbering)
		    );
		    MBWrite(&conn->co_TMBuf, flags, flen);
		    MBWrite(&conn->co_TMBuf, "\r\n", 2);
		} else if (conn->co_ArtMode == COM_ACTIVETIMES) {
		    const char *cts = KPDBGetField(rec, conn->co_ListRecLen, "CTS", NULL, NULL);

		    if (cts) {
			MBPrintf(&conn->co_TMBuf, "%s %lu unknown\r\n", grpbuf,
			    (unsigned long)strtoul(cts, NULL, 16));
		    }
		} else if (conn->co_ArtMode == COM_NEWGROUPS) {
		    if (cts) {
			/* compared, not subtracted: nothing to overflow */
			if (cts_time > conn->co_TimeRestrict.tr_Time) {
			    int flen;
			    const char *flags = KPDBGetField(rec, conn->co_ListRecLen, "S", &flen, "n");
			    artno_t ne = strtoll(KPDBGetField(rec, conn->co_ListRecLen, "NE", NULL, "0"), NULL, 10);
			    artno_t nb = strtoll(KPDBGetField(rec, conn->co_ListRecLen, "NB", NULL, "0"), NULL, 10);
#ifdef SQLITE_READER_ENABLED
			    if (DOpts.ReaderOverLive && !OvSqliteNumbers(grpbuf, &nb, &ne, NULL)) {
				if (lockrec)
				    KPDBUnlock(KDBActive, rec);
				if (OverStoreFailed()) {
				    NNTerminate(conn);
				    return;
				}
				goto next;
			    }
#endif
			    MBPrintf(&conn->co_TMBuf, "%s %lld %lld ",
				grpbuf,
				artno_ne(nb, ne, conn->co_Numbering),
				artno_nb(nb, ne, conn->co_Numbering)
			    );
			    MBWrite(&conn->co_TMBuf, flags, flen);
			    MBWrite(&conn->co_TMBuf, "\r\n", 2);
			}
		    }
		}
	    }
	    if (lockrec)
		KPDBUnlock(KDBActive, rec);
	}

next:
	/*
	 * If we are looking for a wildcard, continue the scan.  Otherwise
	 * we are done.
	 */

	if (conn->co_Flags & COF_PATISWILD) {
	    if (conn->co_ListCacheMode == ACMODE_READ) {
		conn->co_ListCacheGroups = conn->co_ListCacheGroups->next;
		if (conn->co_ListCacheGroups == NULL) {
		    conn->co_ListCachePtr =
			ActiveCacheGetNext(conn->co_ListCachePtr);
		    conn->co_ListCacheGroups = conn->co_ListCachePtr ?
			conn->co_ListCachePtr->nglist : NULL;
		}
	    } else {
		conn->co_ListRec = KPDBScanNextMax(
		    KDBActive, 
		    conn->co_ListRec, 
		    0, 
		    &conn->co_ListRecLen,
		    &skip
		);
	    }
	} else {
	    conn->co_ListRec = 0;
	    conn->co_ListCachePtr = NULL;
	}
    }

    /*
     * The reply is done.  The pattern is freed before NNCommand(), which
     * may start the next command the client sent: a LIST with a pattern
     * of its own, whose scan goes on in later passes, or an XPAT, which
     * would go on with no pattern and crash in wildmat().
     */
    if ((conn->co_ListCacheMode == ACMODE_NONE) && (conn->co_ListRec == 0)) {
	MBPrintf(&conn->co_TMBuf, ".\r\n");
	ListPatFree(conn);
	NNCommand(conn);
	if (DebugOpt)
	    printf("done\n");
    }
    if ((conn->co_ListCacheMode == ACMODE_READ) &&
	(conn->co_ListCacheGroups == NULL)) {
	ActiveCacheReadUnlock();
	conn->co_ListCacheMode = ACMODE_NONE;
	MBPrintf(&conn->co_TMBuf, ".\r\n");
	ListPatFree(conn);
	NNCommand(conn);
	if (DebugOpt)
	    printf("done\n");
    }
    if ((conn->co_ListCacheMode == ACMODE_WRITE) && (conn->co_ListRec == 0)) {
	ActiveCacheWriteUnlock();
	conn->co_ListCacheMode = ACMODE_NONE;
	MBPrintf(&conn->co_TMBuf, ".\r\n");
	ListPatFree(conn);
	NNCommand(conn);
	if (DebugOpt)
	    printf("done\n");
    }
}

/*
 * list active.times [wildmat] (RFC 3977 7.6.4): "group time creator" for
 * every group with a creation time (CTS).  Diablo doesn't record who
 * created a group, so the creator is "unknown".
 */
void 
NNTPListActiveTimes(Connection *conn, char **pptr)
{
    const char *wc = NULL;

    if (pptr)
	wc = parseword(pptr, " \t");	/* may also be NULL */
    if (ListExtraArg(conn, pptr) || ListPatTooLong(conn, wc))
	return;

    MBLogPrintf(conn, &conn->co_TMBuf, "215 Newsgroup creation times follow\r\n");
    NNStartListActiveScan(conn, wc, NULL, COM_ACTIVETIMES);
}

/*
 * list headers [msgid|range] (RFC 3977 8.6): the fields HDR can return.
 * HDR works for any header (":"), and with a range for :bytes and :lines.  By
 * message-id these two work only for an article of the selected group.
 */
void
NNTPListHeaders(Connection *conn, char **pptr)
{
    const char *form = pptr ? parseword(pptr, " \t") : NULL;

    if (form != NULL && strcasecmp(form, "msgid") != 0 && strcasecmp(form, "range") != 0) {
	MBLogPrintf(conn, &conn->co_TMBuf, "501 list headers [msgid|range]\r\n");
	NNCommand(conn);
	return;
    }
    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Field list follows\r\n");
    MBPrintf(&conn->co_TMBuf, ":\r\n");
    if (form != NULL && strcasecmp(form, "range") == 0)
	MBPrintf(&conn->co_TMBuf, ":bytes\r\n:lines\r\n");
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

/*
 * list newsgroups grouppat
 */

void 
NNTPListNewsgroups(Connection *conn, char **pptr)
{
    const char *wc = NULL;

    if (pptr)
	wc = parseword(pptr, " \t");	/* may also be NULL */
    if (ListExtraArg(conn, pptr) || ListPatTooLong(conn, wc))
	return;

    MBLogPrintf(conn, &conn->co_TMBuf, "215 descriptions in form \"group description\"\r\n");

    NNStartListActiveScan(conn, wc, NULL, COM_GROUPDESC);
}

void
NNTPXGTitle(Connection *conn, char **pptr)
{
    const char *wc = NULL;

    if (pptr)
	wc = parseword(pptr, " \t");	/* may also be NULL */
    if (ListPatTooLong(conn, wc))
	return;

    MBLogPrintf(conn, &conn->co_TMBuf, "282 list follows\r\n");

    NNStartListActiveScan(conn, wc, NULL, COM_GROUPDESC);
}

/*
 * ListFileLines() - send a local file as the body of a LIST reply.  A line
 * longer than the buffer comes in pieces and goes out as one line: the
 * dot-stuffing and the CRLF only at the real line boundaries (D-94).  With
 * comments, lines starting with '#' and empty lines are left out.
 */
static void
ListFileLines(Connection *conn, FILE *fi, int comments)
{
    char buf[256];
    int bol = 1;
    int skip = 0;
    int cr = 0;		/* the last chunk ended in "\r", held back */

    while (fgets(buf, sizeof(buf), fi) != NULL) {
	int l = strlen(buf);
	int eol = (l > 0 && buf[l-1] == '\n');
	int crlf;

	if (eol)
	    buf[--l] = 0;
	/* a "\r\n" the buffer split: the "\r" was held back below */
	crlf = (eol && l == 0 && cr);
	if (eol && !crlf && l > 0 && buf[l-1] == '\r')
	    buf[--l] = 0;
	if (bol)
	    skip = comments && ((l == 0 && eol) || buf[0] == '#');
	if (!skip) {
	    if (cr && !crlf)	/* it was part of the line */
		MBWrite(&conn->co_TMBuf, "\r", 1);
	    cr = 0;
	    if (!eol && l > 0 && buf[l-1] == '\r') {
		buf[--l] = 0;
		cr = 1;
	    }
	    if (bol && buf[0] == '.')
		MBWrite(&conn->co_TMBuf, ".", 1);
	    MBWrite(&conn->co_TMBuf, buf, l);
	    if (eol)
		MBWrite(&conn->co_TMBuf, "\r\n", 2);
	}
	bol = eol;
    }
    if (!bol && !skip)	/* last line without a newline */
	MBWrite(&conn->co_TMBuf, "\r\n", 2);
}

void 
NNTPListDistributions(Connection *conn, char **pptr)
{
    FILE *fi;

    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Distributions in form \"area description\".\r\n");

    if ((fi = fopen(PatLibExpand(DistributionsPat), "r")) != NULL) {
	ListFileLines(conn, fi, 0);
	fclose(fi);
    }
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

void 
NNTPListDistribPats(Connection *conn, char **pptr)
{
    FILE *fi;

    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Default distributions in form \"weight:pattern:value\".\r\n");

    if ((fi = fopen(PatLibExpand(DistribDotPatsPat), "r")) != NULL) {
	ListFileLines(conn, fi, 0);
	fclose(fi);
    }
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

void 
NNTPListOverviewFmt(Connection *conn, char **pptr)
{
    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Order of fields in overview database.\r\n");
    MBPrintf(&conn->co_TMBuf, "%s.\r\n", OverViewFmt);
    NNCommand(conn);
}

void 
NNTPListSubscriptions(Connection *conn, char **pptr)
{
    /* one wildmat may be given (RFC 6048 2.6); the list is always empty */
    if (pptr)
	parseword(pptr, " \t");
    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Subscriptions in form \"group\"\r\n");
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

void
NNTPListModerators(Connection *conn, char **pptr)
{
    FILE *fi;

    if (ListExtraArg(conn, pptr))
	return;
    MBLogPrintf(conn, &conn->co_TMBuf, "215 Newsgroup moderators in form \"group-pattern:mail-address-pattern\".\r\n");
    if ((fi = fopen(PatLibExpand(ModeratorsPat), "r")) != NULL) {
	ListFileLines(conn, fi, 1);
	fclose(fi);
    }
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

/*
 * A LISTGROUP range that is no n, n- or n-m of numbers, or has a number above
 * the RFC 3977 limit in that numbering, or above 9223372036854775807 at all
 * (no number, RFC 3977 section 3.2.1, D-344; leading zeroes are fine):
 * checked before the group is selected, so a refused command leaves the
 * client's group alone.
 */
static int
badListgroupRange(const Connection *conn, const char *range)
{
    const char *p = range;
    int part;

    for (part = 0; part < 2; part++) {
	artno_t v = 0;
	int digits = 0;

	for (; *p >= '0' && *p <= '9'; p++) {
	    if (v > (LL_MAX - (*p - '0')) / 10)
		return(1);
	    v = v * 10 + (*p - '0');
	    digits++;
	}
	if (part == 0 && digits == 0)
	    return(1);
	if (conn->co_Numbering == CON_RFC3977 && v > 0x7FFFFFFFLL)
	    return(1);
	if (*p == 0)
	    return(0);
	if (part == 1 || *p != '-')
	    return(1);
	p++;
	if (*p == 0)
	    return(0);		/* n- */
    }
    return(0);
}

/*
 * LISTGROUP [group [range]] (RFC 3977 6.1.2): select the group as GROUP
 * does (or the current one), answer "211 count low high group" and list
 * the article numbers in range (default: the whole group).
 */
void 
NNTPListGroup(Connection *conn, char **pptr)
{
    char *group = parseword(pptr, " \t");
    char *range = (group != NULL) ? parseword(pptr, " \t") : NULL;
    artno_t artBeg;
    artno_t artEnd;
    artno_t beg;
    artno_t end;
    int empty;

    if (group != NULL) {
	if (strlen(group) >= MAXGNAME || parseword(pptr, " \t") != NULL) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 listgroup [newsgroup [range]]\r\n");
	    NNCommand(conn);
	    return;
	}
	if (range != NULL && badListgroupRange(conn, range)) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Bad range %s\r\n", ReplyEcho(range));
	    NNCommand(conn);
	    return;
	}
    } else if ((group = conn->co_GroupName) == NULL) {
	MBLogPrintf(conn, &conn->co_TMBuf, "412 No newsgroup selected\r\n");
	NNCommand(conn);
	return;
    }
    if ((empty = GroupBounds(conn, group, &artBeg, &artEnd)) < 0) {
	if (StoreErrorReply(conn))
	    return;
	MBLogPrintf(conn, &conn->co_TMBuf, "411 No such group %s\r\n", ReplyEcho(group));
	NNCommand(conn);
	return;
    }

    /* the range, in the client's numbering: n, n- or n-m */
    beg = artno_low(artBeg, artEnd, conn->co_Numbering);
    end = artEnd;
    if (conn->co_Numbering == CON_RFC3977) {
	/* As in OVER, the largest client number selects just one article.
	 * For a group entirely above the limit it selects the low mark. */
	artno_t top = artno_input(artBeg, artEnd, 0x7FFFFFFFLL, CON_RFC3977);

	if (end > top)
	    end = top;
    }
    if (range != NULL) {
	char *p;
	artno_t lo = strtoll(range, &p, 10);
	artno_t hi = lo;
	int openEnd = 0;

	if (p == range || lo < 0) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Bad range %s\r\n", ReplyEcho(range));
	    NNCommand(conn);
	    return;
	}
	if (*p == '-') {
	    char *q = p + 1;

	    if (*q == 0) {
		openEnd = 1;		/* n-: to the end */
		p = q;
	    } else {
		hi = strtoll(q, &p, 10);
		if (p == q || hi < 0)
		    p = q - 1;		/* reject below */
	    }
	}
	if (*p != 0) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Bad range %s\r\n", ReplyEcho(range));
	    NNCommand(conn);
	    return;
	}
	lo = artno_input(artBeg, artEnd, lo, conn->co_Numbering);
	if (!openEnd)
	    hi = artno_input(artBeg, artEnd, hi, conn->co_Numbering);
	if (lo < 0 || (!openEnd && hi < 0)) {
	    /* a number above the RFC 3977 limit, or too large for the window, is no bound */
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Bad range %s\r\n", ReplyEcho(range));
	    NNCommand(conn);
	    return;
	}
	if (lo > beg)
	    beg = lo;
	if (!openEnd && hi < end)
	    end = hi;
    }

    /* only now: a refused range leaves the client's group alone (D-615) */
    SetGroup(conn, group, artBeg, artEnd, empty);
    {
	artno_t nb = artno_nb(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering);
	artno_t ne = artno_ne(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering);

	MBLogPrintf(conn, &conn->co_TMBuf, "211 %lld %lld %lld %s list follows\r\n",
	    empty ? 0LL : ne - nb + 1, nb, ne, conn->co_GroupName);
    }
    /*
     * The end is inclusive: "end + 1" wrapped negative for an end of
     * LL_MAX and the list came out empty (D-344).
     */
    conn->co_ListBegNo = beg;
    conn->co_ListEndNo = end;
    NNListGroup(conn);
}

#ifdef SQLITE_READER_ENABLED
typedef struct {
    Connection *conn;
    int steps;
} NumberPass;

static int
ListNumberReady(void *arg)
{
    NumberPass *pass = arg;
    Connection *conn = pass->conn;

    if (++pass->steps > 10000) {
	FD_SET(conn->co_Desc->d_Fd, &WFds);
	return 0;
    }
    return conn->co_TMBuf.mh_Bytes < MBUF_HIWAT;
}

static void
ListNumber(void *arg, artno_t number, const char *header, int len, int size, int lines)
{
    Connection *conn = ((NumberPass *)arg)->conn;

    MBPrintf(&conn->co_TMBuf, "%lld\r\n",
	artno_art(conn->co_ArtBeg, conn->co_ArtEnd, number, conn->co_Numbering));
}
#endif

void
NNListGroup(Connection *conn)
{
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite) {
	NumberPass pass = { conn, 0 };
	OverStoreRange range = {
	    .group = conn->co_GroupName, .next = conn->co_ListBegNo,
	    .last = conn->co_ListEndNo, .context = &pass,
	    .canContinue = ListNumberReady, .emit = ListNumber
	};

	conn->co_Func = NNListGroup;
	conn->co_State = "listgr";
	OverStoreReadRange(&range);
	if (OverStoreFailed()) {
	    NNTerminate(conn);
	} else if (range.done) {
	    MBPrintf(&conn->co_TMBuf, ".\r\n");
	    NNCommand(conn);
	} else {
	    conn->co_ListBegNo = range.next;
	}
	return;
    }
#endif
    OverInfo *ov = (conn->co_GroupName) ? GetOverInfo(conn->co_GroupName) : NULL;
    /* no overview yet: nothing to list */
    int done = (ov == NULL || conn->co_ListBegNo > conn->co_ListEndNo);

    conn->co_Func = NNListGroup;
    conn->co_State = "listgr";

    while (!done && conn->co_TMBuf.mh_Bytes < MBUF_HIWAT) {
	int resLen;
        int artSize;

        if (GetOverRecord(ov, conn->co_ListBegNo, &resLen, &artSize, NULL, NULL, NULL) != NULL) {
	    MBPrintf(&conn->co_TMBuf, "%lld\r\n",
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ListBegNo, conn->co_Numbering));
	}
	/* no number past the end is computed: it can be LL_MAX */
	if (conn->co_ListBegNo >= conn->co_ListEndNo)
	    done = 1;
	else
	    ++conn->co_ListBegNo;
    }
    if (ov != NULL)
	PutOverInfo(ov);
    if (done) {
	MBPrintf(&conn->co_TMBuf, ".\r\n");
	NNCommand(conn);
    }
}

void
NNTPNewgroups(Connection *conn, char **pptr)
{
    const char *yymmdd = NULL;
    const char *hhmmss = NULL;
    const char *gmt = NULL;
    const char *distributions = NULL;
    const char *extra = NULL;
    const char *opt = NULL;
    TimeRestrict tr;

    if (pptr) {
	yymmdd = parseword(pptr, " \t");
	hhmmss = parseword(pptr, " \t");
	opt = parseword(pptr, " \t");
	if (opt && strcasecmp(opt, "GMT") == 0) {
	    gmt = opt;
	    distributions = parseword(pptr, " \t");
	} else {
	    distributions = opt;
	}
	extra = parseword(pptr, " \t");
    }
    /* RFC 977 distributions are accepted for compatibility, not filtered. */
    if (extra != NULL ||
	(distributions && (strlen(distributions) < 3 || distributions[0] != '<' ||
	 distributions[strlen(distributions) - 1] != '>')) ||
	SetTimeRestrict(&tr, yymmdd, hhmmss, gmt) < 0) {
	MBLogPrintf(conn, &conn->co_TMBuf, "501 yymmdd hhmmss [GMT] [<distributions> (ignored)]\r\n");
	NNCommand(conn);
    } else {
	MBLogPrintf(conn, &conn->co_TMBuf, "231 New newsgroups follow.\r\n");

	NNStartListActiveScan(conn, "*", &tr, COM_NEWGROUPS);
    }
}   

int
ActiveCacheValid(KPDB *kpdb)
{
    int cur_aval;

    cur_aval = KPDBAppendCount(kpdb);
    return ((cur_aval == activeCache_AppendSeq) &&
            (activeCache != NULL));
}

void
ActiveCacheMarkValid(KPDB *kpdb)
{
    activeCache_AppendSeq = KPDBAppendCount(kpdb);
}

int
ActiveCacheReadLock(void)
{
    if (activeCache_WriteLock != 0)
	return -1;

    activeCache_ReadLock++;
    return 0;
}

void
ActiveCacheReadUnlock(void)
{
    activeCache_ReadLock--;
}

int
ActiveCacheWriteLock(void)
{
    if (activeCache_ReadLock != 0)
	return -1;
    if (activeCache_WriteLock != 0)
	return -1;

    activeCache_WriteLock = 1;
    return 0;
}

void
ActiveCacheWriteUnlock(void)
{
    activeCache_WriteLock = 0;
}

void
ActiveCacheFreeMain(void)
{
    freePool(&activeCache_MemPool);
    activeCache_MemPool = NULL;
    activeCache = NULL;
}

activeCacheEnt *
ActiveCacheFind(activeCacheEnt *ac, long long cts)
{
    activeCacheEnt *tryLeft;

    if (ac == NULL)
	return NULL;
    if (cts > ac->cts)
	return ActiveCacheFind(ac->right, cts);

    tryLeft = ActiveCacheFind(ac->left, cts);
    if (tryLeft)
	return tryLeft;
    else
	return ac;
}

activeCacheEnt *
ActiveCacheGetNext(activeCacheEnt *ac)
{
    return ac->next;
}

void
ActiveCacheInsertHelper(activeCacheEnt **acp, activeCacheEnt *parent,
			char *newGroup, long long newCts)
{
    if (*acp == NULL) {
	struct activeCacheEnt *newEnt =
	    (struct activeCacheEnt *)zalloc(&activeCache_MemPool,
		sizeof(struct activeCacheEnt));
	*acp = newEnt;
	newEnt->nglist =
	    (struct GroupList *)zalloc(&activeCache_MemPool,
		sizeof(struct GroupList));
	newEnt->nglist->group = zallocStr(&activeCache_MemPool, newGroup);
	newEnt->nglist->next = NULL;
	newEnt->cts = newCts;
	newEnt->left = NULL;
	newEnt->right = NULL;
	newEnt->parent = parent;
	if (newEnt->parent->left == newEnt) {
	    activeCacheEnt *temp;

	    temp = newEnt->parent->prev;
	    newEnt->parent->prev = newEnt;
	    newEnt->next = newEnt->parent;
	    newEnt->prev = temp;
	    if (newEnt->prev)
		newEnt->prev->next = newEnt;
	} else {
	    /* Assume newEnt->parent->right == newEnt */
	    activeCacheEnt *temp;

	    temp = newEnt->parent->next;
	    newEnt->parent->next = newEnt;
	    newEnt->prev = newEnt->parent;
	    newEnt->next = temp;
	    if (newEnt->next)
		newEnt->next->prev = newEnt;
	}
    } else {
	if (newCts == (*acp)->cts) {
	    struct GroupList *newList =
		(struct GroupList *)zalloc(&activeCache_MemPool,
		    sizeof(struct GroupList));
	    newList->next = (*acp)->nglist;
	    newList->group = zallocStr(&activeCache_MemPool, newGroup);
	    (*acp)->nglist = newList;
	} else {
	    if (newCts > (*acp)->cts)
		ActiveCacheInsertHelper(&((*acp)->right), *acp,
					newGroup, newCts);
	    else
		ActiveCacheInsertHelper(&((*acp)->left), *acp,
					newGroup, newCts);
	}
    }
}

void
ActiveCacheInsert(activeCacheEnt **acp, char *newGroup, long long newCts)
{
    if (*acp == NULL) {
	*acp = (struct activeCacheEnt *)zalloc(&activeCache_MemPool,
	    sizeof(activeCacheEnt));
	(*acp)->nglist = (struct GroupList *)zalloc(&activeCache_MemPool,
	    sizeof(struct GroupList));
	(*acp)->nglist->group = zallocStr(&activeCache_MemPool, newGroup);
	(*acp)->nglist->next = NULL;
	(*acp)->cts = newCts;
	(*acp)->left = NULL;
	(*acp)->right = NULL;
	(*acp)->next = NULL;
	(*acp)->prev = NULL;
	(*acp)->parent = NULL;
    } else {
	ActiveCacheInsertHelper(acp, NULL, newGroup, newCts);
    }
}

/*
 * Return a list of all newsgroups matching a wildmat (RFC 3977 4.2): the
 * comma-separated patterns are tried in order, the last one that matches a
 * group decides, and a pattern with a leading '!' excludes the groups it
 * matches.  Each group is listed once.  A list of plain group names (no '*',
 * '?' or '!') is taken as it is, without a scan of the active file.  In a
 * list with wild pieces too, the plain names are not tried against every
 * group one by one: each group is looked up among the sorted plain names
 * and only the wild pieces after the last plain name that equals it are
 * matched.
 *
 * NOTE that the returned list is not in the same order as the
 * comma-separated pattern
 */
static void
listCacheAdd(Connection *conn, const char *group)
{
    GroupList *tgl;

    tgl = zalloc(&conn->co_MemPool, sizeof(GroupList));
    tgl->group = zallocStr(&conn->co_MemPool, group);
    tgl->next = conn->co_ListCacheGroups;
    conn->co_ListCacheGroups = tgl;
}

/*
 * A plain group name of the list with its place in the list: the names are
 * sorted with qsort() to find the duplicates, and the place keeps the
 * first one of equal names first, since qsort() is not stable.
 */
typedef struct PlainName {
    GroupList	*pn_Gl;
    int		pn_Idx;
} PlainName;

static int
plainNameCmp(const void *a, const void *b)
{
    const PlainName *pa = a;
    const PlainName *pb = b;
    int r = strcmp(pa->pn_Gl->group, pb->pn_Gl->group);

    if (r == 0)
	r = (pa->pn_Idx > pb->pn_Idx) - (pa->pn_Idx < pb->pn_Idx);
    return(r);
}

/*
 * Is a piece of the list wild: a '!' first, or a '*' or '?' in it.  Any other
 * piece is a plain group name, which is compared as it is.
 */
static int
wildPiece(const char *ng)
{
    return (*ng == '!' || strchr(ng, '*') || strchr(ng, '?'));
}

/*
 * The place in the list of the last of the sorted plain names pn[0..n-1]
 * that is g, or -1 when no plain name is g.  Equal names are sorted by
 * place, so the last of them has the highest one.
 */
static int
plainLastPlace(const PlainName *pn, int n, const char *g)
{
    int lo = 0;
    int hi = n;		/* pn[hi..] are the names greater than g */

    while (lo < hi) {
	int mid = lo + (hi - lo) / 2;

	if (strcmp(pn[mid].pn_Gl->group, g) <= 0)
	    lo = mid + 1;
	else
	    hi = mid;
    }
    if (lo > 0 && strcmp(pn[lo - 1].pn_Gl->group, g) == 0)
	return(pn[lo - 1].pn_Idx);
    return(-1);
}

GroupList *
ListActiveGroups(Connection *conn, char *pat)
{
    int recLen;
    int recOff;
    GroupList *patlist = NULL;
    GroupList **patend = &patlist;
    GroupList *gl = NULL;
    GroupList *allowedgroups = conn->co_Auth.dr_GroupDef->gr_Groups;
    char *ng;
    int nwild = 0;
    int n = 0;
 
    /*
     * Create a list of the patterns, in their order: GroupFindWild() lets
     * the last matching one decide
     */
    for (ng = strtok(pat, ","); ng; ng = strtok(NULL, ",")) {
	GroupList *tgl;

	if (wildPiece(ng))
	    ++nwild;
	tgl = zalloc(&conn->co_MemPool, sizeof(GroupList));
	tgl->group = zallocStr(&conn->co_MemPool, ng);
	tgl->next = NULL;
	*patend = tgl;
	patend = &tgl->next;
	++n;
    }
    if (nwild == 0) {
	/*
	 * plain names: each one that is allowed, once.  A line may hold
	 * some 110000 names, so the duplicates are found by sorting
	 * (n log n), not by comparing each name with all earlier ones: a
	 * reader process serves all its clients from one loop.  The group
	 * of each later duplicate is dropped; the first of equal names
	 * keeps its place in the list.
	 */
	if (n > 1) {
	    PlainName *pn = zalloc(&conn->co_MemPool, n * sizeof(PlainName));
	    int i;

	    for (i = 0, gl = patlist; gl; gl = gl->next, ++i) {
		pn[i].pn_Gl = gl;
		pn[i].pn_Idx = i;
	    }
	    qsort(pn, n, sizeof(PlainName), plainNameCmp);
	    for (i = n - 1; i > 0; --i) {
		if (strcmp(pn[i - 1].pn_Gl->group, pn[i].pn_Gl->group) == 0)
		    zfreeStr(&conn->co_MemPool, &pn[i].pn_Gl->group);
	    }
	    zfree(&conn->co_MemPool, pn, n * sizeof(PlainName));
	}
	for (gl = patlist; gl; gl = gl->next) {
	    if (gl->group == NULL)
		continue;
	    if (allowedgroups != NULL &&
				GroupFindWild(gl->group, allowedgroups) == 0)
		continue;
	    listCacheAdd(conn, gl->group);
	}
    } else {
	/*
	 * Wild pieces: each active group is matched as GroupFindWild() would
	 * for the whole list, the last piece that matches decides.  The
	 * plain pieces (npn of them, put first in pn, sorted) are found by
	 * a lookup of the group, the wild ones (the nwild after them, in
	 * list order) by a match, tried from the last one back as far as
	 * the place of the last plain piece that is the group: a plain
	 * piece matches positively, so only a wild piece after it can
	 * change that.  A line may hold some 110000 plain names with one
	 * '*' among them, and a reader process serves all its clients from
	 * one loop: matching each name against each group is groups times
	 * 110000 calls of WildCmp().
	 */
	int npn = n - nwild;
	PlainName *pn = zalloc(&conn->co_MemPool, n * sizeof(PlainName));
	PlainName *wp = pn + npn;
	int i;
	int j = 0;
	int k = 0;

	for (i = 0, gl = patlist; gl; gl = gl->next, ++i) {
	    PlainName *e = wildPiece(gl->group) ? &wp[k++] : &pn[j++];

	    e->pn_Gl = gl;
	    e->pn_Idx = i;
	}
	qsort(pn, npn, sizeof(PlainName), plainNameCmp);

	for (recOff = KPDBScanFirst(KDBActive, 0, &recLen);
	    recOff;
	    recOff = KPDBScanNext(KDBActive, recOff, 0, &recLen)
	) {
	    int groupLen; 
	    char grpbuf[MAXGNAME];
	    const char *rec = KPDBReadRecordAt(KDBActive, recOff, 0, NULL);
	    const char *group = KPDBGetField(rec, recLen, NULL, &groupLen, NULL);

	    if (group && groupLen < MAXGNAME) {
		int lastplain;
		int match;

		bcopy(group, grpbuf, groupLen);
		grpbuf[groupLen] = 0;
		lastplain = plainLastPlace(pn, npn, grpbuf);
		match = (lastplain >= 0);
		for (i = nwild - 1; i >= 0 && wp[i].pn_Idx > lastplain; --i) {
		    const char *wpat = wp[i].pn_Gl->group;
		    int neg = (*wpat == '!');

		    if (WildCmp(neg ? wpat + 1 : wpat, grpbuf) == 0) {
			match = !neg;
			break;
		    }
		}
		if (match && (allowedgroups == NULL ||
			      GroupFindWild(grpbuf, allowedgroups)))
		    listCacheAdd(conn, grpbuf);
	    }
	}
	zfree(&conn->co_MemPool, pn, n * sizeof(PlainName));
    }
    while (patlist) {
	gl = patlist;
	patlist = patlist->next;
	zfreeStr(&conn->co_MemPool, &gl->group);
	zfree(&conn->co_MemPool, gl, sizeof(GroupList));
    }
    return(conn->co_ListCacheGroups);
}
