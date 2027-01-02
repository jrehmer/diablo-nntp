
/*
 * DREADERD/GROUP.C
 *
 *	Group/Overview routines.  Group control and overview information is
 *	arranged in a two-level directory scheme by hash code under
 *	/news/spool/group.  The first level consists of 256 subdirectories.
 *	The group is stored as a KPDB database file (dactive.kp)
 *
 *	The header information is stored in 2 files:
 *		over.0.HASH		Overview index
 *		data.nnnn.HASH		Overview data
 *
 *	The overview data file is a list of NUL terminated article
 *	headers in no particular order.
 *
 *	The overview index file is binary file containing a header
 *	(struct OverInfo) and fixed length records (struct OverArt)
 *	with each article number placed in a slot based on the
 *	maximum number of possible articles in the group (ov_MaxArts).
 *
 *	Each header is temporarily stored in a memory reference list
 *	(struct OverData) linked from OverInfo->ov_HData.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"
#include <limits.h>
#include <sys/resource.h>	/* getrlimit() in OverCacheLimit(); defs.h has it only with USE_PRCTL */

#define OVHSIZE		1024
#define OVHMASK		(OVHSIZE-1)

#define OVER_READSIZE	(1024 * 64)	/* overview data read at once */
#define OVER_READSLOTS	512		/* index records looked at for that */

#define	GZ_MAGIC0	0x1F
#define	GZ_MAGIC1	0x8B
#define	GZ_EXTRA	0x04
#define	GZ_ORIGNAME	0x08
#define	GZ_COMMENT	0x10
#define	GZ_HEADCRC	0x02

/*
 * gzHeaderLen() - length of the gzip header at p (n bytes in the file), or 0
 * if it is not a deflate-compressed gzip header or runs past the end of the
 * file with no room left for data and the trailer.
 */
static size_t
gzHeaderLen(const unsigned char *p, size_t n)
{
    size_t o = 10;
    int flags;

    if (n < 18 || p[0] != GZ_MAGIC0 || p[1] != GZ_MAGIC1 || p[2] != Z_DEFLATED)
	return(0);
    flags = p[3];
    if (flags & GZ_EXTRA) {
	if (o + 2 > n)
	    return(0);
	o += 2 + (size_t)(p[o] | (p[o+1] << 8));
    }
    if (flags & GZ_ORIGNAME) {
	while (o < n && p[o])
	    ++o;
	++o;
    }
    if (flags & GZ_COMMENT) {
	while (o < n && p[o])
	    ++o;
	++o;
    }
    if (flags & GZ_HEADCRC)
	o += 2;
    if (o + 8 >= n)	/* data and the 8 byte trailer must follow */
	return(0);
    return(o);
}

Prototype void NNFeedOverview(Connection *conn);
Prototype void FlushOverCache(void);
Prototype int YieldOverCache(void);
Prototype int OverCacheLimit(void);
Prototype void OverCacheFdPressure(void);
Prototype OverInfo *GetOverInfo(const char *group);
Prototype void PutOverInfo(OverInfo *ov);
Prototype const char *GetOverRecord(OverInfo *ov, artno_t artno, int *plen, int *aleno, int *plines, TimeRestrict *tr, int *TimeRcvd);
Prototype artno_t CancelScanSize(const char *group, artno_t *pbeg, artno_t *pend);
Prototype OverInfo *FindCanceledMsg(const char *group, const char *msgid, artno_t *partNo, artno_t *pleft, artno_t beg, artno_t end);
Prototype OverInfo *FindCanceledMsgAt(const char *group, const char *msgid, artno_t artNo);
Prototype int CancelOverArt(OverInfo *ov, artno_t artNo);
Prototype int CancelOverErrors;

Prototype int NNTestOverview(Connection *conn);
Prototype const char *NNRetrieveHead(Connection *conn, int *povlen, const char **pmsgid, int *TimeRcvd, int *grpIter, artno_t *endNo);

Prototype const OverArt *GetOverArt(OverInfo *ov, artno_t artNo, off_t *ppos);
int AssignArticleNo(Connection *conn, ArtNumAss **pan, const char *group, const char *xref, int approved, const char *art, int artLen, const char *msgid);
static int ArtNumAssigned(const ArtNumAss *an, const char *group);
static void ReturnArticleNo(const ArtNumAss *an, const char *group);
static int OverviewDuplicate(OverInfo *ov, artno_t artNo, hash_t hv);
static void TakeBackOverview(Connection *conn, const ArtNumAss *an, const char *group, const char *msgid);
static int OverNameTooLong(const char *group, int gftype, artno_t artBase, int iter);
static void SkipLongGroup(Connection *conn, const char *group, char *logbuf);
static void NoOverIndex(Connection *conn, const char *group, const char *msgid, char *logbuf);
int WriteOverview(Connection *conn, ArtNumAss *an, const char *group, const char *xref, const char *art, int artLen, const char *msgid);
/*
 * WriteOverview() returns 0 (the record is written; or the group has no
 * number for the article; or no record is written on purpose: a duplicate
 * in xref-slave mode, readerxovermode 0), 1 (an error, logged; the caller
 * answers 400), or
 * OVER_SKIPPED_LONG
 * (D-334: no record, the group's over or data file name would be too long).
 * AssignArticleNo() returns 0, or OVER_SKIPPED_LONG when the group gets no
 * number because its over file name would be too long, or because
 * readerautoaddtoactive does not make it for its long name.
 */
#define OVER_SKIPPED_LONG	2
OverData *MakeOverHFile(OverInfo *ov, artno_t artNo, int create);
void FreeOverInfo(OverInfo *ov);
void FreeOverData(OverData *od);
static OverInfo *OpenOverInfo(const char *group, int create);
static OverInfo *CancelOverInfo(const char *group);
static void YieldOverPause(OverInfo *ov);
static int artGap(artno_t a, artno_t b, long long n);
static int artNext(artno_t *artNo, long long step, artno_t last);
static int OverDataCurrent(OverInfo *ov, OverData *od);
static int LockOverDataForWrite(OverInfo *ov, artno_t artNo);
static void DropOverData(OverInfo *ov, OverData **pod);

/* Overview records are fixed-size on disk.  Never publish a partial record. */
static int
OverWriteAt(int fd, const void *buf, size_t len, off_t pos)
{
    const char *ptr = buf;

    while (len) {
        ssize_t n = pwrite(fd, ptr, len, pos);

        if (n > 0) {
            ptr += n;
            pos += n;
            len -= (size_t)n;
        } else if (n < 0 && errno == EINTR) {
            continue;
        } else {
            if (n == 0)
                errno = EIO;
            return(-1);
        }
    }
    return(0);
}

/*
 * writev() is allowed to complete only part of an overview header.  Issue
 * the whole record as one writev() and, on a short write, resume from the
 * exact byte where it stopped.
 */
static int
OverWriteV(int fd, const struct iovec *iov, int count)
{
    struct iovec vec[8];
    struct iovec *v = vec;
    int i;

    if (count < 0 || count > (int)(sizeof(vec) / sizeof(vec[0]))) {
        errno = EINVAL;
        return(-1);
    }
    for (i = 0; i < count; ++i)
        vec[i] = iov[i];

    for (;;) {
        ssize_t n;

        while (count > 0 && v->iov_len == 0) {
            ++v;
            --count;
        }
        if (count == 0)
            break;

        n = writev(fd, v, count);
        if (n < 0 && errno == EINTR)
            continue;
        if (n <= 0) {
            if (n == 0)
                errno = EIO;
            return(-1);
        }
        while (count > 0 && (size_t)n >= v->iov_len) {
            n -= (ssize_t)v->iov_len;
            ++v;
            --count;
        }
        if (count > 0) {
            v->iov_base = (char *)v->iov_base + n;
            v->iov_len -= (size_t)n;
        }
    }
    return(0);
}

OverInfo *OvHash[OVHSIZE];
int	  NumOverInfo;

/*
 * The groups in OvHash, most recently used first.  When the cache is full,
 * OpenOverInfo() closes the least recently used group nobody holds.  Busy
 * feeds post across thousands of groups, so dropping half of the cache at
 * a time (as before) or a small cache reopens almost every group.
 */
static OverInfo *OvLruHead;
static OverInfo *OvLruTail;
static int	OvCacheMax;
static int	OvAsked;	/* the number of them with ov_Asked */

/*
 * The descriptors left for the clients: an overview file that gets a
 * descriptor at or above OvFdHigh sets OvFdPressure, and the next
 * OpenOverInfo() lowers the cache (see OvCacheShrink()).  open() returns the
 * lowest free descriptor, so a number that high means every one below it
 * is in use, by whatever: a group keeps up to readerthreads+1 data files.
 */
static long	OvFdHigh;
static int	OvFdPressure;

static int	OvNoFile;	/* OpenOverInfo() gave NULL for a group without an
				   index or not in the active file: no error */
int		CancelOverErrors;	/* D-787: what the cancel being run could not
				   look up or mark because of an error */

static void
OvLruUnlink(OverInfo *ov)
{
    if (ov->ov_LruPrev)
	ov->ov_LruPrev->ov_LruNext = ov->ov_LruNext;
    else
	OvLruHead = ov->ov_LruNext;
    if (ov->ov_LruNext)
	ov->ov_LruNext->ov_LruPrev = ov->ov_LruPrev;
    else
	OvLruTail = ov->ov_LruPrev;
    ov->ov_LruPrev = ov->ov_LruNext = NULL;
}

static void
OvLruPushHead(OverInfo *ov)
{
    ov->ov_LruPrev = NULL;
    ov->ov_LruNext = OvLruHead;
    if (OvLruHead)
	OvLruHead->ov_LruPrev = ov;
    else
	OvLruTail = ov;
    OvLruHead = ov;
}

/* remove a cached group from the hash and the LRU list, and close it */
static void
OvCacheDrop(OverInfo *ov)
{
    OverInfo **pov = &OvHash[shash(ov->ov_Group) & OVHMASK];

    while (*pov != ov)
	pov = &(*pov)->ov_Next;
    *pov = ov->ov_Next;
    OvLruUnlink(ov);
    OvAsked -= ov->ov_Asked;
    FreeOverInfo(ov);
    --NumOverInfo;
}

/* close the least recently used group nobody holds; 0 if there is none */
static int
OvCacheEvictOne(void)
{
    OverInfo *ov;

    for (ov = OvLruTail; ov; ov = ov->ov_LruPrev) {
	if (ov->ov_Refs == 0) {
	    OvCacheDrop(ov);
	    return(1);
	}
    }
    return(0);
}

/*
 * OvCacheHasFile() - path is the index of a cached group and names another
 * group than group (with crc and short md5 names two groups can have the
 * same file name).  It must not be opened to find that out: a close() of it
 * drops the fcntl() lock this process holds for the cached group.  -1 with
 * errno when stat() failed, so that it can be such an index.
 */
static int
OvCacheHasFile(const char *path, const char *group)
{
    struct stat st;
    OverInfo *ov;

    if (stat(path, &st) < 0)
	return(errno == ENOENT ? 0 : -1);
    for (ov = OvLruHead; ov; ov = ov->ov_LruNext) {
	if (ov->ov_Ino == st.st_ino && ov->ov_Dev == st.st_dev &&
	    ov->ov_Head->oh_Version > 1 &&
	    strcmp(ov->ov_Head->oh_Gname, group) != 0)
	    return(1);
    }
    return(0);
}

/*
 * An open() failed with err.  If the process is out of descriptors, close
 * a quarter of the cached groups (at least one) so the caller can retry.
 * Returns the number closed, with errno still err.
 */
static int
OvCacheReclaim(int err)
{
    int n = NumOverInfo / 4;
    int freed = 0;

    if (err != EMFILE && err != ENFILE)
	return(0);
    if (n < 1)
	n = 1;
    while (freed < n && OvCacheEvictOne())
	++freed;
    if (freed)
	logit(LOG_NOTICE, "out of descriptors: closed %d cached overview groups",
	    freed);
    errno = err;
    return(freed);
}

/* an overview file got descriptor fd */
static void
OvFdNote(int fd)
{
    if (OvCacheMax == 0)
	(void)OverCacheLimit();
    if (fd >= OvFdHigh)
	OvFdPressure = 1;
}

/*
 * OverCacheFdPressure() - this fork is short of descriptors (an overview
 * file got one near the limit, or a new client's descriptor was dropped).
 */
void
OverCacheFdPressure(void)
{
    OvFdPressure = 1;
}

/*
 * The cached groups use the descriptors the clients need: lower this
 * fork's cache to three quarters of the groups it has now (not below
 * OV_CACHE_MAX) and close the least recently used ones.  The lower limit
 * stays, so a cache that does not fit is not refilled and shrunk again.
 * Called from OpenOverInfo(), where closing groups was always allowed.
 */
static void
OvCacheShrink(void)
{
    int n = NumOverInfo - NumOverInfo / 4;
    int freed = 0;

    OvFdPressure = 0;
    if (n < OV_CACHE_MAX)
	n = OV_CACHE_MAX;
    if (n < OvCacheMax) {
	logit(LOG_NOTICE, "readerovcache lowered to %d: the overview files use the descriptors left for clients",
	    n);
	OvCacheMax = n;
    }
    while (NumOverInfo > n && OvCacheEvictOne())
	++freed;
    if (freed)
	logit(LOG_NOTICE, "low on descriptors: closed %d cached overview groups",
	    freed);
}

/*
 * OverCacheLimit() - the number of groups a fork keeps open: readerovcache,
 * lowered so the descriptors fit.  Each cached group holds its over.* file
 * and usually one data.* file, sometimes more (OvCacheShrink() lowers it
 * further when they do not fit).  The forks select() on their clients, so
 * all descriptors must stay below MAXFDS as well as below
 * RLIMIT_NOFILE; room is left for the clients, the spool servers and the
 * log files.  Computed once (dreaderd calls it at startup, before it forks).
 */
int
OverCacheLimit(void)
{
    if (OvCacheMax == 0) {
	struct rlimit rl;
	long lim = MAXFDS;
	long cap;

	if (getrlimit(RLIMIT_NOFILE, &rl) == 0 &&
	    rl.rlim_cur != RLIM_INFINITY && rl.rlim_cur < (rlim_t)lim)
	    lim = (long)rl.rlim_cur;
	OvFdHigh = lim - 2L * DOpts.ReaderThreads - 64;
	if (OvFdHigh < lim / 2)
	    OvFdHigh = lim / 2;
	cap = OvFdHigh / 3;
	if (cap < OV_CACHE_MAX)
	    cap = OV_CACHE_MAX;
	OvCacheMax = DOpts.ReaderOvCache;
	if (OvCacheMax < 1)
	    OvCacheMax = OV_CACHE_MAX;
	if (OvCacheMax > cap) {
	    logit(LOG_NOTICE, "readerovcache %d lowered to %ld (descriptor limit %ld)",
		OvCacheMax, cap, lim);
	    OvCacheMax = (int)cap;
	}
    }
    return(OvCacheMax);
}

/*
 * FeedControl() - carry out the control message msgid.  CancelOverErrors is
 *		   not 0 afterwards when a cancel could not look at a group.
 */
static void
FeedControl(Connection *conn, char *control, const char *newsgroups, char *msgid, const char *art, int artLen)
{
    if (DebugOpt)
	printf("Control message: %s %s\n", msgid, newsgroups);
    LogCmd(conn, 'c', control);
    if (DRIncomingLogPat != NULL)
	LogIncoming("%s c %s %s", conn->co_Auth.dr_Host, msgid, control);
    CancelOverErrors = 0;
    ExecuteControl(conn, control, art, artLen);
}

void
NNFeedOverview(Connection *conn)
{
    int artLen;
    int l = 0;
    char *art = MBNormalize(&conn->co_ArtBuf, &artLen);
    char *line;
    int appr = 0;
    char ch;
    int err = 0;
    int ncmAccepted = 0;	/* readernocem: the article was taken */
    int ncmFetching;		/* readernocemfetch: its body is fetched */

    char *newsgroups = NULL;
    char *msgid = NULL;
    const char *subject = NULL;	/* in art: only that they are there counts */
    const char *date = NULL;
    char *xref = NULL;
    char *control = NULL;
    char *supers = NULL;	/* Supersedes */
    int msgidCount = 0;		/* Message-ID: headers seen (D-402) */
    int msgidCtl = 0;		/* a control byte inside its <...> */

    /*
     * Scan headers, look for Newsgroups: line, Subject:, Date:, From:, and
     * Message-Id:.  If any are missing, the article is bad.  If there is an
     * Xref: line, save that too and use it to calculate line numbers if 
     * Xref operation is enabled.
     *
     * We allow an LF-only line to terminate the headers as well as CR+LF,
     * because some news systems are totally broken.
     */

    for (line = art; line < art + artLen; line += l + 1) {
	for (l = line - art; l < artLen; ++l) {
	    if (art[l] == '\n') {
		/*
		 * A fed article has CR LF line ends: "\r\n" is the blank line
		 * too, and a body line after it that starts with a space or
		 * tab is not a continuation of a header.  ExecuteControl()
		 * (control.c) ends the headers at the same line: else the
		 * lines after it were read as headers here, and the last
		 * Control: among them was the one executed.
		 */
		if (l + 1 >= artLen || 		/* past end of article	*/
		    l == line - art || 		/* blank line		*/
		    (l == line - art + 1 && *line == '\r') || /* CRLF blank line */
		    (art[l+1] != ' ' && art[l+1] != '\t')  /* !header ext */
		) {
		    break;
		}
	    }
	}
	l -= line - art;

	ch = tolower((unsigned char)*line);

	if (l == 0 || (l == 1 && line[0] == '\r')) {
	    /* out of headers */
	    break;
	} else if (ch == 'n' && strncasecmp(line, "Newsgroups:", 11) == 0) {
	    zfreeStr(&conn->co_MemPool, &newsgroups);	/* a repeated header: the last one counts */
	    newsgroups = zallocStrTrim2(&conn->co_MemPool, ',', line + 11, l - 11);
	    /*
	     * White space between names separates them (D-206).  The plain
	     * list can be shorter, and zfreeStr() frees strlen() + 1, so it
	     * goes into a copy of its own size.
	     */
	    {
		int n = strlen(newsgroups) + 1;
		char *t;

		NormalizeNewsgroups(newsgroups);
		t = zallocStr(&conn->co_MemPool, newsgroups);
		zfree(&conn->co_MemPool, newsgroups, n);
		newsgroups = t;
	    }
	} else if (ch == 'm' && strncasecmp(line, "Message-ID:", 11) == 0) {
	    int k;

	    ++msgidCount;
	    /*
	     * zallocStrTrim2() drops each CR and LF of the value, so the
	     * copy of "<a" CR "b@x>" would match an offered "<ab@x>".  Look
	     * at the bytes between '<' and '>' as they came: a control byte
	     * or DEL there is refused below, as MsgId() refuses it in a
	     * command and the feeder compares these bytes as they are.
	     */
	    msgidCtl = 0;
	    for (k = 11; k < l && line[k] != '<'; ++k)
		;
	    for (++k; k < l && line[k] != '>'; ++k) {
		if ((unsigned char)line[k] < 0x20 || line[k] == 0x7f) {
		    msgidCtl = 1;
		    break;
		}
	    }
	    zfreeStr(&conn->co_MemPool, &msgid);
	    msgid = zallocStrTrim2(&conn->co_MemPool, 0, line + 11, l - 11);
	} else if (ch == 's' && strncasecmp(line, "Subject:", 8) == 0) {
	    subject = line;
	} else if (ch == 'd' && strncasecmp(line, "Date:", 5) == 0) {
	    date = line;
	} else if (ch == 'x' && strncasecmp(line, "Xref:", 5) == 0) {
	    zfreeStr(&conn->co_MemPool, &xref);
	    xref = zallocStrTrim2(&conn->co_MemPool, ',', line + 5, l - 5);
	} else if (ch == 'c' && strncasecmp(line, "Control:", 8) == 0) {
	    zfreeStr(&conn->co_MemPool, &control);
	    control = zallocStrTrim2(&conn->co_MemPool, 0, line + 8, l - 8);
	} else if (ch == 's' && strncasecmp(line, "Supersedes:", 11) == 0) {
	    zfreeStr(&conn->co_MemPool, &supers);
	    supers = zallocStrTrim2(&conn->co_MemPool, 0, line + 11, l - 11);
	} else if (ch == 'a' && strncasecmp(line, "Approved:", 9) == 0) {
	    appr = 1;
	}
    }

    /*
     * no Control: header in the headers we scanned: not a control message,
     * whatever the lines before said
     */

    if (control == NULL)
	conn->co_Flags &= ~COF_WASCONTROL;

    if (conn->co_Flags & COF_POSTTOOBIG) {
	conn->co_Auth.dr_PostFailCount++;
	if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Rejected, too big\r\n");
	} else {
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s too big\r\n",  conn->co_IHaveMsgId);
	}
	conn->co_Flags &= ~COF_POSTTOOBIG;
    } else if (DOpts.ReaderOverLive && control != NULL &&
	(strncasecmp(control, "cancel", 6) || (control[6] != ' ' && control[6] != '\t'))) {
	conn->co_Auth.dr_PostFailCount++;
	if (conn->co_Flags & COF_IHAVE)
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Fixed active catalog\r\n");
	else
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s Fixed active catalog\r\n", conn->co_IHaveMsgId);
    } else if (newsgroups == NULL || msgid == NULL || subject == NULL ||
	date == NULL || strcmp(msgid, "<>") == 0
    ) {
	/*
	 * failure
	 */
	conn->co_Auth.dr_PostFailCount++;
	if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Rejected, headers missing\r\n");
	} else {
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s\r\n",  conn->co_IHaveMsgId);
	}
    } else if (msgidCount != 1 || msgidCtl || conn->co_IHaveMsgId == NULL ||
	strcmp(msgid, conn->co_IHaveMsgId) != 0
    ) {
	/*
	 * D-402: the article must have one Message-ID: header (RFC 5536
	 * 3.1.3), and it must be the Message-ID of the IHAVE or TAKETHIS
	 * (RFC 3977 3.6).  Else the overview would list the article under
	 * another Message-ID than the one the peer offered, which is the
	 * one a feeder keeps it under in its history.  The feeder's
	 * LoadArticle() refuses such an article too (DuplicateHeader,
	 * MsgIdMismatch).  A control byte inside the header's <...> is
	 * refused too (msgidCtl): the copy in msgid has its CR and LF
	 * dropped, so the compare cannot see them.
	 */
	const char *why = (msgidCount != 1) ?
	    "more than one Message-ID header" : msgidCtl ?
	    "control byte in Message-ID" : "Message-ID mismatch";
	char logbuf[1024];

	conn->co_Auth.dr_PostFailCount++;
	/* the header copy can still hold an ESC or other control byte */
	snprintf(logbuf, sizeof(logbuf), "%s rejected: %s (header %.100s)",
	    conn->co_IHaveMsgId ? conn->co_IHaveMsgId : "<>", why, ReplyEcho(msgid));
	LogCmd(conn, '-', logbuf);
	if (DRIncomingLogPat != NULL)
	    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Rejected, %s\r\n", why);
	} else {
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s %s\r\n",
		conn->co_IHaveMsgId ? conn->co_IHaveMsgId : "<>", why);
	}
    } else if (conn->co_ByteCounter == 0.0 && conn->co_BytesHeader == 0) {
	conn->co_Auth.dr_PostFailCount++;
	if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Rejected, Bytes header missing for header-only feed\r\n");
	} else {
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s headerOnlyFeed requires Bytes header\r\n",  conn->co_IHaveMsgId);
	}
    } else if (FindCancelCache(msgid) == 0) {
	char logbuf[1024];
	conn->co_Auth.dr_PostFailCount++;
	snprintf(logbuf, sizeof(logbuf), "%s cancel cache", msgid);
	LogCmd(conn, '-', logbuf);
	if (DRIncomingLogPat != NULL)
	    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "437 Article Already Cancelled\r\n");
	} else {
	    MBLogPrintf(conn, &conn->co_TMBuf, "439 %s Article Already Cancelled\r\n",  conn->co_IHaveMsgId);
	}
    } else {
	/*
	 * write out overview information
	 */
	char *group;
	char *ngroup = NULL;
	ArtNumAss	*ANABase = NULL;
	ArtNumAss	*LongBase = NULL;	/* groups skipped in pass 1 */
	int r;
	int skipped = 0;	/* groups skipped for a long name (D-334) */
	int numbered = 0;	/* groups that gave the article a number,
				   or would but for a long name */
	int overviewLen = (conn->co_Flags & COF_WASCONTROL) ? (int)(line - art) : artLen;
	int large = 0;		/* the record would be too long to be read */
	int slave = (DOpts.ReaderXRefSlaveHost != NULL);
	int cancel = ((conn->co_Flags & COF_WASCONTROL) && control != NULL &&
	    strncasecmp(control, "cancel", 6) == 0 &&
	    (control[6] == ' ' || control[6] == '\t'));
	char endCh;		/* the byte of art behind the record's part */


	/*
	 * if it is a control message, we don't really care what the newsgroups
	 * line says.  instead, we cobble up "control.<type>" or just "control"
	 *
	 * <type> is the leading letters of the command, at most 63, in
	 * small letters, as the feeder takes them for the group it adds
	 * (ctlAdd() in util/diablo.c: keep the two the same).  This copy of
	 * the value has no CR or LF (zallocStrTrim2()), and the feeder skips
	 * them too, so a fold or a CR before the command, or a CR in it,
	 * gives both the same letters.  Only a value that starts with no
	 * letter differs: it is filed under "control" here, and the feeder
	 * adds no group for it.  Nothing else of the value goes in: the name
	 * is read as a list of groups below, where a comma would start
	 * another one.
	 */

	if (conn->co_Flags & COF_WASCONTROL) {
	    char cmsgtype[8 + 64] = "control.";	/* the letters and a NUL after it */
	    const char *cptr;
	    int i = 8;

	    cptr = control;
	    while (*cptr == ' ' || *cptr == '\t') {
		cptr++;
	    }
	    while (i < sizeof(cmsgtype) - 1 && isalpha((unsigned char)*cptr))
		cmsgtype[i++] = tolower((unsigned char)*cptr++);
	    if (i == 8)
		--i;			/* no letters: just "control" */
	    cmsgtype[i] = '\0';
	    zfreeStr(&conn->co_MemPool, &newsgroups);
	    newsgroups = zallocStr(&conn->co_MemPool, cmsgtype);
	}
	if (DebugOpt)
	    printf("Feed overview %s %s\n", msgid, newsgroups);

	/*
	 * pass 1 - assign article numbers
	 */

	for (group = newsgroups; *group; group = ngroup) {
	    char c;
	    char whspc = 0;
	    char *whspptr;

	    /* Strip leading spaces */
	    while (*group == ' ' || *group == '\t') {
		group++;
	    }
	    if (! *group) {
		break;
	    }

	    for (ngroup = group; *ngroup && *ngroup != ','; ++ngroup)
		;
	    c = *ngroup;
	    *ngroup = 0;

	    /*
	     * Skip groups with names that are too long
	     */
	    if (ngroup - group > MAXGNAME) {
		*ngroup = c;
		if (*ngroup == ',')
		    ++ngroup;
		continue;
	    }

	    /* Strip trailing space or tab from group name */
	    whspptr = strpbrk(group, " \t");
	    if (whspptr) {
		whspc = *whspptr;
		*whspptr = 0;
	    }

	    /*
	     * A group listed more than once gets one number and one
	     * overview record: the repeats are skipped here, and pass 2
	     * finds no number for them (it matches by pointer).  So does
	     * a repeat of a group skipped for its long name (LongBase).
	     */
	    if (!ArtNumAssigned(ANABase, group) && !ArtNumAssigned(LongBase, group) &&
		AssignArticleNo(conn, &ANABase, group, xref, appr, art, overviewLen, msgid) == OVER_SKIPPED_LONG) {
		ArtNumAss *an = zalloc(&conn->co_MemPool, sizeof(ArtNumAss));

		an->an_Next = LongBase;
		an->an_GroupName = group;
		an->an_GroupLen = strlen(group);
		an->an_ArtNo = 0;
		LongBase = an;
		++skipped;
		++numbered;
	    }

	    /* Repair string back to its former state */
	    if (whspptr) {
		*whspptr = whspc;
	    }

	    *ngroup = c;

	    if (*ngroup == ',')
		++ngroup;
	}

	/*
	 * The record is the same in each group that gave a number: the
	 * article, and the Xref: line of these groups if it has none.  When
	 * it is longer than GetOverRecord() takes, nothing is written and the
	 * article is refused: no reader would find it.  Of a control message
	 * only the headers count: its body does not go into the record.
	 * (The other modes of readerxover store no headers.)
	 */
	if (ANABase != NULL && DOpts.ReaderXOverMode == 1) {
	    ArtNumAss *an;
	    long long recLen = overviewLen;

	    if (xref == NULL) {
		recLen += strlen("Xref: \r\n") +
		    (DOpts.ReaderXRefHost ? strlen(DOpts.ReaderXRefHost) : 0);
		for (an = ANABase; an; an = an->an_Next)
		    recLen += snprintf(NULL, 0, " :%lld", an->an_ArtNo) + an->an_GroupLen;
	    }
	    large = (recLen > OVER_HMAPSIZE / 2);
	}

	/*
	 * pass 2 - write the records
	 *
	 * err is the result of the whole article.  Once it is set, and the
	 * numbers are our own, no further record is written and its number is
	 * given back, and the records written before are taken back (D-783):
	 * the article is answered 400 and offered again, and each offer would
	 * write it again.
	 */

	err = 0;

	/*
	 * D-781: before anything is written, open the index of each group
	 * that gave a number.  When one cannot be opened or read, no record
	 * is written at all: the article is answered 400 and offered again,
	 * and each offer would write it again to the groups whose index is
	 * good.  (An error that comes only with the write is not seen here.)
	 * Each index stays held until its record is written: with a cache
	 * smaller than the crosspost, opening the next group would close it,
	 * and it would be read again.  Only OV_HOLD_MAX are held; the groups
	 * beyond are checked and given back at once.
	 * Not in xref slave mode: the other server gave the numbers, so a new
	 * offer finds its record there and writes no second one, and the
	 * groups whose index is good get the article at once.
	 */
	if (!large && !DOpts.ReaderOverLive && DOpts.ReaderXOverMode != 0 && !slave) {
	    ArtNumAss *an;
	    int held = 0;

	    for (an = ANABase; an && !err; an = an->an_Next) {
		char name[MAXGNAME + 1];	/* an_GroupName is not terminated */
		OverInfo *ov;

		snprintf(name, sizeof(name), "%.*s", an->an_GroupLen, an->an_GroupName);
		if ((ov = OpenOverInfo(name, 1)) == NULL) {
		    logit(LOG_ERR, "Error in GetOverInfo(%s) msgid=%s", name, msgid);
		    err = 1;
		}
		if (held < OV_HOLD_MAX) {
		    an->an_Ov = ov;
		    ++held;
		} else {
		    PutOverInfo(ov);
		}
	    }
	}
#ifdef SQLITE_READER_ENABLED
	if (DOpts.ReaderOverLive && !large)
	    OvWriterBegin(conn, ANABase, xref, msgid);
#endif
	/*
	 * A cancel is carried out before its own record is written: when the
	 * index of a group it names cannot be used, it is answered 400 and
	 * comes again (D-787), and a record written first would be there once
	 * more with each offer.  It is carried out also when its own record
	 * cannot be written: a second run does no harm.
	 */
	if (cancel && !large) {
	    FeedControl(conn, control, newsgroups, msgid, art, artLen);
	    if (CancelOverErrors)
		err = 1;
	}
	for (group = newsgroups; *group && !large && !DOpts.ReaderOverLive; group = ngroup) {
	    char c;
	    char whspc = 0;
	    char *whspptr;

	    for (ngroup = group; *ngroup && *ngroup != ','; ++ngroup)
		;
	    c = *ngroup;
	    *ngroup = 0;

	    /*
	     * Skip groups with names that are too long
	     */
	    if (ngroup - group > MAXGNAME) {
		*ngroup = c;
		if (*ngroup == ',')
		    ++ngroup;
		continue;
	    }

	    /* Strip trailing space or tab from group name */
	    whspptr = strpbrk(group, " \t");
	    if (whspptr) {
		whspc = *whspptr;
		*whspptr = 0;
	    }

	    /*
	     * Of a control message only the headers go into the record, as
	     * of every other article.  WriteOverview() writes the NUL behind
	     * them too: it is there for the call only, as ExecuteControl()
	     * below needs the whole article.
	     */
	    if (err && !slave) {
		ArtNumAss *an;

		for (an = ANABase; an && an->an_GroupName != group; an = an->an_Next)
		    ;
		if (an != NULL) {	/* not written any more (D-783) */
		    char logbuf[1024];

		    snprintf(logbuf, sizeof(logbuf), "%s %s:%lld", msgid, group, an->an_ArtNo);
		    LogCmd(conn, '-', logbuf);
		    if (DRIncomingLogPat != NULL)
			LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
		}
		r = 1;
	    } else {
		endCh = art[overviewLen];
		art[overviewLen] = 0;
		r = WriteOverview(conn, ANABase, group, xref, art, overviewLen, msgid);
		art[overviewLen] = endCh;
	    }
	    /*
	     * This group is written: its index is given back, so that when
	     * descriptors run short it and the group's data file can be closed
	     * for the next ones (OvCacheReclaim()).
	     */
	    if (r == 0) {
		ArtNumAss *an;

		for (an = ANABase; an; an = an->an_Next) {
		    if (an->an_GroupName == group) {
			PutOverInfo(an->an_Ov);
			an->an_Ov = NULL;
		    }
		}
	    }
	    if (r != 0)
		ReturnArticleNo(ANABase, group);
	    if (r == 1 && !err && !slave)
		TakeBackOverview(conn, ANABase, group, msgid);
	    if (r == OVER_SKIPPED_LONG)
		++skipped;
	    else
		err += r;

	    /* Repair string back to its former state */
	    if (whspptr) {
		*whspptr = whspc;
	    }

	    *ngroup = c;
	    if (*ngroup == ',')
		++ngroup;
	}
	while (ANABase) {
	    ArtNumAss *an = ANABase;
	    ANABase = an->an_Next;
	    if (large)
		ReturnArticleNo(an, an->an_GroupName);
	    PutOverInfo(an->an_Ov);	/* not written or skipped; else NULL */
	    zfree(&conn->co_MemPool, an, sizeof(ArtNumAss));
	    ++numbered;
	}
	/* the held groups may have taken the cache past its limit */
	while (NumOverInfo > OverCacheLimit() && OvCacheEvictOne())
	    ;
	while (LongBase) {
	    ArtNumAss *an = LongBase;
	    LongBase = an->an_Next;
	    zfree(&conn->co_MemPool, an, sizeof(ArtNumAss));
	}

	/*
	 * Supersedes: we execute the cancel AND post the article.  A control
	 * message runs its Supersedes too when its control.<type> group got
	 * a number (carried, or made by readerautoaddtoactive).  It runs once
	 * the article is written, and only when a group numbered it and was
	 * not skipped, with no error (numbered > skipped, !err; a duplicate
	 * in xref-slave mode and readerxovermode 0, which write no record on
	 * purpose, count as written, as before): an article refused below
	 * (437/439, D-334: also for a data file name found too long in pass
	 * 2), answered 400, or stored in no group (all its groups not
	 * carried, unapproved for a moderated group) cancels nothing.  An
	 * article naming itself is not superseded: written first, it would
	 * cancel itself.
	 */

	if (supers && !err && !large && numbered > skipped) {
	    size_t ml = msgid ? strlen(msgid) : 0;

	    if (ml > 0 && strncmp(supers, msgid, ml) == 0 &&
		(supers[ml] == 0 || supers[ml] == ' ' || supers[ml] == '\t')) {
		char logbuf[1024];

		snprintf(logbuf, sizeof(logbuf), "%s supersedes itself, not run", msgid);
		LogCmd(conn, '-', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    } else {
		if (DebugOpt)
		    printf("has Supersedes: %s %s\n", msgid, newsgroups);
		ExecuteSupersedes(conn, supers, msgid, art, artLen);
	    }
	}
	/*
	 * The other control messages, too, only without an error (D-786): one
	 * that is answered 400 comes again, and would be carried out, logged
	 * and mailed again.
	 */
	if ((conn->co_Flags & COF_WASCONTROL) && !cancel && !large && !err)
	    FeedControl(conn, control, newsgroups, msgid, art, artLen);

#ifdef SQLITE_READER_ENABLED
	if (DOpts.ReaderOverLive && !large) {
	    int ordinary = !control && !supers;
	    int result = OvWriterFinish(conn, art,
		(conn->co_Flags & COF_WASCONTROL) ? (int)(line - art) : artLen,
		msgid, ordinary);

	    zfreeStr(&conn->co_MemPool, &newsgroups);
	    zfreeStr(&conn->co_MemPool, &xref);
	    zfreeStr(&conn->co_MemPool, &control);
	    zfreeStr(&conn->co_MemPool, &supers);
	    /* a cancel can need it again: complete() in ovwriter.c */
	    if (ordinary || result)
		MBFree(&conn->co_ArtBuf);
	    if (result)
		OvArticleDone(conn, msgid, result);
	    return;
	}
#endif
	if (large || (!err && skipped > 0 && skipped == numbered)) {
	    /*
	     * D-334: every group that numbered the article has a name too
	     * long for its overview files, so no record of it was written:
	     * not wanted, do not offer it again (RFC 3977 section 6.3.2, 437;
	     * RFC 4644 section 2.5, 439).  A crosspost with a group written
	     * is taken (235/239).  A group whose over file name is too long
	     * got no number in pass 1.  The numbers of groups whose data file
	     * name was too long in pass 2, and of an article that adding Xref
	     * made too long, went back where they could (ReturnArticleNo()).
	     */
	    const char *why = large ? "headers too large for overview" :
		"group name too long for overview";
	    char logbuf[1024];

	    conn->co_Auth.dr_PostFailCount++;
	    /* as the other 437/439 refusals: in the detail log (readerdetaillog) */
	    if (large)
		snprintf(logbuf, sizeof(logbuf), "%s rejected: its headers are too large "
		    "for the overview", msgid);
	    else
		snprintf(logbuf, sizeof(logbuf), "%s rejected: no overview record "
		    "written, every group's file name would be longer than %d "
		    "characters", msgid, HIER_FILE_NAME_MAX);
	    LogCmd(conn, '-', logbuf);
	    if (DRIncomingLogPat != NULL)
		LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    if (conn->co_Flags & COF_IHAVE) {
		MBLogPrintf(conn, &conn->co_TMBuf, "437 Rejected, %s\r\n", why);
	    } else {
		MBLogPrintf(conn, &conn->co_TMBuf, "439 %s %s\r\n",  conn->co_IHaveMsgId, why);
	    }
	} else if (!err) {
	    ncmAccepted = 1;
	    conn->co_Auth.dr_PostCount++;
	    if (conn->co_Flags & COF_IHAVE) {
		MBLogPrintf(conn, &conn->co_TMBuf, "235\r\n");
	    } else {
		MBLogPrintf(conn, &conn->co_TMBuf, "239 %s\r\n",  conn->co_IHaveMsgId);
	    }
	} else {
	    /* one reply, whatever the number of groups with an error */
	    MBLogPrintf(conn, &conn->co_TMBuf, "400 Error writing data\r\n");
	    NNTerminate(conn);
	}
    }

    zfreeStr(&conn->co_MemPool, &newsgroups);
    zfreeStr(&conn->co_MemPool, &xref);
    zfreeStr(&conn->co_MemPool, &control);
    zfreeStr(&conn->co_MemPool, &supers);
    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
    MBFree(&conn->co_ArtBuf);

    /*
     * a NoCeM notice (readernocem): to dnocem once the overview is written;
     * its Message-ID names it in the log when it is dropped.  While its
     * body is fetched from a spool server (readernocemfetch, a header-only
     * feed) the next command waits: NocemFetchDone() reads it.
     */
    ncmFetching = NocemFeedEnd(conn, ncmAccepted, msgid);
    zfreeStr(&conn->co_MemPool, &msgid);
    if (!ncmFetching && !(DOpts.ReaderOverLive && conn->co_Func == NNTerminate))
	NNCommand(conn);
}

#ifdef SQLITE_READER_ENABLED
/* Until the writer confirms or fails, the paused connection keeps only
 * the two IDs, any NoCeM copy and the article of a cancel. Here that
 * article is gone too. */
void
OvArticleDone(Connection *conn, char *msgid, int result)
{
    char logbuf[1024];

    snprintf(logbuf, sizeof(logbuf), "%s sqlite-live %s", msgid,
	result == 'O' ? "committed" : result == 'R' ? "refused" : "commit unconfirmed");
    LogCmd(conn, result == 'O' ? '+' : '-', logbuf);
    if (DRIncomingLogPat)
	LogIncoming("%s %s %s", conn->co_Auth.dr_Host, result == 'O' ? "+" : "-", logbuf);
    if (result != 'O') {

	conn->co_Auth.dr_PostFailCount++;
	if (result == 'R') {
	    if (conn->co_Flags & COF_IHAVE)
		MBLogPrintf(conn, &conn->co_TMBuf, "437 Overview refused\r\n");
	    else
		MBLogPrintf(conn, &conn->co_TMBuf, "439 %s Overview refused\r\n", conn->co_IHaveMsgId);
	} else if (conn->co_Flags & COF_IHAVE) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "436 Overview unavailable\r\n");
	} else {
	    /* A 439 would permanently discard this TAKETHIS. */
	    MBLogPrintf(conn, &conn->co_TMBuf, "400 Overview unavailable\r\n");
	    NNTerminate(conn);
	}
    } else {
	conn->co_Auth.dr_PostCount++;
	if (conn->co_Flags & COF_IHAVE)
	    MBLogPrintf(conn, &conn->co_TMBuf, "235\r\n");
	else
	    MBLogPrintf(conn, &conn->co_TMBuf, "239 %s\r\n", conn->co_IHaveMsgId);
    }
    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
    int fetching = NocemFeedEnd(conn, result == 'O', msgid);
    zfreeStr(&conn->co_MemPool, &msgid);
    if (conn->co_OvBatch)
	return;
    if (TerminatePending)
	MBFlush(conn, &conn->co_TMBuf);
    else if (!fetching && conn->co_Func != NNTerminate)
	NNCommand(conn);
}
#endif

/* group already has a number in the list (an earlier name in Newsgroups) */
static int
ArtNumAssigned(const ArtNumAss *an, const char *group)
{
    int len = strlen(group);

    for (; an; an = an->an_Next) {
	if (an->an_GroupLen == len && memcmp(an->an_GroupName, group, len) == 0)
	    return(1);
    }
    return(0);
}

int
AssignArticleNo(Connection *conn, ArtNumAss **pan, const char *group, const char *xref, int approved, const char *art, int artLen, const char *msgid)
{
    const char *rec;
    int recLen;
    int groupLen = strlen(group);
    int activeOff;
    artno_t activeArtBeg;
    artno_t activeArtEnd;
    int aabegchanged = 0;
    int foundXRef = 0;
    int ts;
    char aabegbuf[20];
    char aaendbuf[20];
    artno_t artNo;
    char logbuf[1024];

    if (DOpts.ReaderAutoAddToActive) {
	/*
	 * locate group in active file and lock, create if it does not exist
	 * You will have to manually add a GD, M, and fix S as appropriate
	 * through some external process, if you use this.
	 */
	if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK, &recLen)) == NULL) {
	    const char *why;

	    if (ValidGroupName(group) < 0) {
		/* logit(LOG_ERR, "group %s illegal", group); */
	    } else if ((why = HierGroupNameTooLong(group,
				&DOpts.ReaderGroupHashMethod)) != NULL) {
		/*
		 * not made: the reader layout cannot name its files (D-334);
		 * counted as skipped, as a group with a long over file name,
		 * so an article to such groups alone gets 437/439
		 */
		HierLongGroupNote(group, "not added to the active file", why);
		snprintf(logbuf, sizeof(logbuf), "%s %s not added, name too long",
								msgid, group);
		LogCmd(conn, '-', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
		return(OVER_SKIPPED_LONG);
	    } else {
		char tsBuf[64];

		/*
		 * Create if absent (D-254): the group may have been made, and
		 * numbered, since the read above.  Then it is left as it is.
		 */
		if (KPDBCreate(KDBActive, group, "NB", "0000000001", KP_LOCK) == 0) {
		    KPDBWrite(KDBActive, group, "NE", "0000000000", KP_LOCK_CONTINUE);
		    sprintf(tsBuf, "%08x", (int)time(NULL));
		    KPDBWrite(KDBActive, group, "CTS", tsBuf, KP_LOCK_CONTINUE);
		    KPDBWrite(KDBActive, group, "LMTS", tsBuf, KP_LOCK_CONTINUE);
		    KPDBWrite(KDBActive, group, "S", "y", KP_UNLOCK);
		} else {
		    KPDBWrite(KDBActive, group, NULL, NULL, KP_UNLOCK);
		}
	}
            if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK, &recLen)) == NULL) {
		snprintf(logbuf, sizeof(logbuf), "%s %s not in dactive", msgid, group);
		LogCmd(conn, '-', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host,
							"", logbuf);
		return(0);
	    }
	}
    } else {
	/*
	 * locate group in active file and lock
	 */
	if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK, &recLen)) == NULL) {
	    snprintf(logbuf, sizeof(logbuf), "%s %s not in dactive", msgid, group);
	    LogCmd(conn, '-', logbuf);
	    if (DRIncomingLogPat != NULL)
		LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    return(0);
	}
    }

    /*
     * silently drop postings to moderated groups that do not have an
     * approved header.
     */

    if (approved == 0) {
	int flagsLen;
	const char *flags = KPDBGetField(rec, recLen, "S", &flagsLen, "y");

	/* "=other.group" is an INN alias (dsyncgroups copies it), not flags */
	if (flagsLen > 0 && flags[0] == '=')
	    flagsLen = 0;
	while (flagsLen > 0) {
	    if (*flags == 'm') {
		KPDBUnlock(KDBActive, rec);
		snprintf(logbuf, sizeof(logbuf), "%s %s unapproved", msgid, group);
		LogCmd(conn, '-', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host,
							"", logbuf);
		return(0);
	    }
	    --flagsLen;
	    ++flags;
	}
    }

    /*
     * assign article number.  Locate Xref: line if Xref's are enabled
     */

    activeOff = rec - KDBActive->kp_MapBase;	/* a write below can remap */
    activeArtEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL,10);
    activeArtBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL,10);
    ts = (int)strtoul(KPDBGetField(rec, recLen, "LMTS", NULL, "0"), NULL, 16);
    artNo = 0;

    if (xref) {
	const char *number = XrefLocator(xref, group, groupLen);

	/* A locator is one positive decimal article number, not a prefix. */
	if (number && *number >= '0' && *number <= '9') {
	    char *end;
	    artno_t parsed;

	    errno = 0;
	    parsed = strtoll(number, &end, 10);
	    if (errno != ERANGE && parsed > 0 &&
		    (*end == ' ' || *end == '\t' || *end == 0)) {
		artNo = parsed;
		foundXRef = 1;
	    }
	}
    }

    /*
     * In xref-slave mode, a missing or invalid locator must not assign a
     * number.  Without a locator, no number follows the largest artno_t.
     */

    if (foundXRef == 0 &&
	(DOpts.ReaderXRefSlaveHost != NULL || (!DOpts.ReaderOverLive && activeArtEnd == LLONG_MAX))) {
	const char *reason = (DOpts.ReaderXRefSlaveHost != NULL) ?
	    "missing or invalid Xref locator in slave mode" :
	    "local article numbering exhausted";

	KPDBUnlock(KDBActive, rec);
	snprintf(logbuf, sizeof(logbuf), "%s %s %s", msgid, group, reason);
	LogCmd(conn, '-', logbuf);
	if (DRIncomingLogPat != NULL)
	    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	return(0);
    }

    /* Zero asks the writer to allocate inside the same transaction as
     * the membership. Never publish SQLite watermarks in dactive.kp. */
    if (DOpts.ReaderOverLive) {
	KPDBUnlock(KDBActive, rec);
	goto assigned;
    }

    /*
     * D-334: a group whose over file name is too long for the reader
     * layout (made before the limit, or under another layout) gets no
     * number: pass 2 could write no record of it in that group.
     */
    if (OverNameTooLong(group, GRPFTYPE_OVER, 0, 0)) {
	KPDBUnlock(KDBActive, rec);
	snprintf(logbuf, sizeof(logbuf), "%s %s", msgid, group);
	SkipLongGroup(conn, group, logbuf);
	return(OVER_SKIPPED_LONG);
    }

    if (!foundXRef) {
	/*
	 * D-671: keep the group for the usual refusal, but do not use
	 * a local number if the record is too large even without Xref.
	 * NNFeedOverview checks the final size before writing the record.
	 */
	if (DOpts.ReaderXOverMode == 1 && artLen > OVER_HMAPSIZE / 2) {
	    KPDBUnlock(KDBActive, rec);
	    goto assigned;
	}
	artNo = activeArtEnd + 1;
    }
    if (artNo < 1)
	artNo = 1;

    if (activeArtEnd < artNo) {
	activeArtEnd = artNo;
	if (activeArtBeg > activeArtEnd) {
	    activeArtBeg = activeArtEnd;
	    aabegchanged = 1;
	}
    } else if (activeArtBeg > artNo) {
	activeArtBeg = artNo;
	aabegchanged = 1;
	if (activeArtEnd < activeArtBeg)
	    activeArtEnd = activeArtBeg;
    } else if (activeArtBeg > activeArtEnd) {
	activeArtBeg = activeArtEnd = artNo;
	aabegchanged = 1;
    }

    {
	int nts = (int)time(NULL);
	if (nts != ts) {
	    char tsBuf[64];
	    sprintf(tsBuf, "%08x", nts);
	    KPDBWrite(KDBActive, group, "LMTS", tsBuf, KP_LOCK_CONTINUE);
	}
    }

    sprintf(aabegbuf, "%010lld", activeArtBeg);
    sprintf(aaendbuf, "%010lld", activeArtEnd);

    if (aabegchanged)
	KPDBWrite(KDBActive, group, "NB", aabegbuf, KP_LOCK_CONTINUE);	/* continuing lock */
    KPDBWrite(KDBActive, group, "NE", aaendbuf, KP_UNLOCK);		/* and unlock 	   */

assigned:
    {
	ArtNumAss *an = zalloc(&conn->co_MemPool, sizeof(ArtNumAss));
	an->an_Next = *pan;
	*pan = an;
	an->an_GroupName = group;
	an->an_GroupLen = strlen(group);
	an->an_ActiveOff = activeOff;
	an->an_ArtNo = artNo;
    }
    return(0);
}

/*
 * ReturnArticleNo() - D-671: group (its pointer in the list an) has no
 *		       record (any more) for the number that
 *		       AssignArticleNo() gave it.
 *		       Lower NE by one again: else each new offer of the
 *		       article takes another number, and the oldest articles
 *		       fall out of the range of the index.
 *
 *	The number stays used, without a record, when another process has
 *	given a higher one meanwhile, when dexpireover has raised NB above
 *	it (NE stays at NB - 1 or higher), and in xref-slave mode, where the
 *	master has given it.  Also when the group's record is no longer
 *	where it was: the group was removed and made again, and NE can be
 *	the number of an article of the new one.  (A write that changes the
 *	length of the record moves it too.  That costs one number.)  LMTS
 *	keeps the time of the attempt: a later time only makes
 *	dexpireover -O keep the group longer.
 */
static void
ReturnArticleNo(const ArtNumAss *an, const char *group)
{
    const char *rec;
    int recLen;
    artno_t artBeg;
    artno_t artEnd;
    char name[MAXGNAME + 1];		/* an_GroupName is not terminated */
    char buf[20];

    while (an != NULL && an->an_GroupName != group)
	an = an->an_Next;
    if (an == NULL || an->an_ArtNo < 1 || DOpts.ReaderXRefSlaveHost != NULL)
	return;
    snprintf(name, sizeof(name), "%.*s", an->an_GroupLen, an->an_GroupName);
    if ((rec = KPDBReadRecord(KDBActive, name, KP_LOCK, &recLen)) == NULL)
	return;
    artBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
    artEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    if (rec - KDBActive->kp_MapBase != an->an_ActiveOff ||
	artEnd != an->an_ArtNo || artBeg > artEnd) {
	KPDBUnlock(KDBActive, rec);
	return;
    }
    snprintf(buf, sizeof(buf), "%010lld", artEnd - 1);
    KPDBWrite(KDBActive, name, "NE", buf, KP_UNLOCK);
}

/*
 * TakeBackOverview() - D-783: the article msgid could not be written in
 *			group (its pointer in the list an).  Cancel its records
 *			in the groups written before, and give their numbers
 *			back: the article comes again, and would be there
 *			twice, and the Xref of these records names numbers
 *			that other articles get now.  AssignArticleNo() puts
 *			each group in front of the list, so they are the ones
 *			behind group in it.  A record that cannot be marked
 *			stays, with the reason in the log.
 */
static void
TakeBackOverview(Connection *conn, const ArtNumAss *an, const char *group, const char *msgid)
{
    hash_t hv = msgidhash(msgid);

    while (an != NULL && an->an_GroupName != group)
	an = an->an_Next;
    while (an != NULL && (an = an->an_Next) != NULL) {
	char name[MAXGNAME + 1];	/* an_GroupName is not terminated */
	char logbuf[1024];
	OverInfo *ov;

	snprintf(name, sizeof(name), "%.*s", an->an_GroupLen, an->an_GroupName);
	if ((ov = OpenOverInfo(name, 0)) == NULL)
	    continue;
	/* not the article of a group removed and made again meanwhile */
	if (OverviewDuplicate(ov, an->an_ArtNo, hv) && CancelOverArt(ov, an->an_ArtNo)) {
	    ReturnArticleNo(an, an->an_GroupName);
	    snprintf(logbuf, sizeof(logbuf), "%s %s:%lld taken back", msgid, name, an->an_ArtNo);
	    LogCmd(conn, '-', logbuf);
	    if (DRIncomingLogPat != NULL)
		LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	}
	PutOverInfo(ov);
    }
}

/*
 * OverNameTooLong() - D-334: the file name GFName() gives group (gftype,
 *		       artBase, iter; no directory) is longer than a file
 *		       name can be (HIER_FILE_NAME_MAX).  Only a hierarchy
 *		       name holds the group name; crc and md5 names are short
 *		       (0, without making the name).
 */
static int
OverNameTooLong(const char *group, int gftype, artno_t artBase, int iter)
{
    if (DOpts.ReaderGroupHashMethod.gh_type != HASHGRP_HIER)
	return(0);
    return(strlen(GFName(group, gftype, artBase, 0, iter,
		&DOpts.ReaderGroupHashMethod)) > HIER_FILE_NAME_MAX);
}

/*
 * SkipLongGroup() - the feed writes no overview record of group for this
 *		     article (logbuf: "<msgid> <group>:<artno>", in pass 1
 *		     "<msgid> <group>"), and goes on.
 */
static void
SkipLongGroup(Connection *conn, const char *group, char *logbuf)
{
    char why[128];

    snprintf(why, sizeof(why), "a file name would be longer than %d characters",
							HIER_FILE_NAME_MAX);
    HierLongGroupNote(group, "no overview", why);
    LogCmd(conn, '-', logbuf);
    if (DRIncomingLogPat != NULL)
	LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
}

static int
OverviewDuplicate(OverInfo *ov, artno_t artNo, hash_t hv)
{
    const OverArt *oa = GetOverArt(ov, artNo, NULL);

    return(oa != NULL && oa->oa_MsgHash.h1 == hv.h1 &&
	   oa->oa_MsgHash.h2 == hv.h2 && OA_ARTNOEQ(artNo, oa->oa_ArtNo));
}

static void
LogOverviewDuplicate(Connection *conn, char *logbuf)
{
    LogCmd(conn, 'd', logbuf);
    if (DRIncomingLogPat != NULL)
	LogIncoming("%s d %s%s", conn->co_Auth.dr_Host, "", logbuf);
}

static void
LogOverviewLate(Connection *conn, char *logbuf)
{
    char msg[1088];

    snprintf(msg, sizeof(msg), "%s Xref number too old for overview", logbuf);
    LogCmd(conn, 's', msg);
    if (DRIncomingLogPat != NULL)
	LogIncoming("%s s %s%s", conn->co_Auth.dr_Host, "", msg);
}

/*
 * The active record has the full article number. Take its lock before
 * the slot lock, as dgrpctl masscancel does. Sample NE after acquiring
 * both locks so it can be compared with a slot that cannot change.
 */
static int
LockOverviewSlot(OverInfo *ov, int lock, artno_t *endNo)
{
    const char *rec;
    int recLen, r, error;

    if (!DOpts.ReaderXRefSlaveHost)
	return(hflock(ov->ov_OFd, 0, lock));
    rec = KPDBReadRecord(KDBActive, ov->ov_Group, KP_LOCK_RO, &recLen);
    if (rec == NULL) {
	errno = EIO;
	return(-1);
    }
    r = hflock(ov->ov_OFd, 0, lock);
    error = errno;
    if (r == 0)
	*endNo = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    errno = error;
    return(r);
}

/* Called with the overview slot locked. It keeps only the low 31 bits. */
static int
OverviewSlotNewer(OverInfo *ov, artno_t artNo, artno_t endNo)
{
    const OverArt *old;
    artno_t stored;

    /* An article below the reader's current ring cannot be served, even
     * when its low 31 bits are identical to the newest slot's number. */
    if (endNo > artNo &&
	(unsigned long long)endNo - (unsigned long long)artNo >
	(unsigned long long)ov->ov_MaxArts)
	return(1);

    old = GetOverArt(ov, artNo, NULL);
    if (!OA_ARTVALID(old))
	return(0);
    /* Interpret the stored low bits in the latest turn not above NE.
     * Modular half-range ordering mistakes large forward jumps for old
     * articles.  The current full range supplies the missing turn. */
    stored = (endNo & ~(artno_t)OA_ARTNOMASK) |
	((artno_t)old->oa_ArtNo & OA_ARTNOMASK);
    if (stored > endNo)
	stored -= (artno_t)OA_ARTNOMASK + 1;
    /* A turn does not preserve slot numbers for every capacity (for
     * example 5000).  An incongruent candidate is an obsolete epoch,
     * not a newer record in this slot. */
    return(stored > artNo &&
	stored % ov->ov_MaxArts == artNo % ov->ov_MaxArts);
}

/*
 * NoOverIndex() - the index of group cannot be had for the article msgid
 *		   (logbuf: "<msgid> <group>:<artno>"): log it.
 */
static void
NoOverIndex(Connection *conn, const char *group, const char *msgid, char *logbuf)
{
    logit(LOG_ERR, "Error in GetOverInfo(%s) msgid=%s", group, msgid);
    LogCmd(conn, '-', logbuf);
    if (DRIncomingLogPat != NULL)
	LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
}

int
WriteOverview(Connection *conn, ArtNumAss *an, const char *group, const char *xref, const char *art, int artLen, const char *msgid)
{
    artno_t artNo = 0;
    const char *body;
    char *xtmp = NULL;
    const char *xrefhost = DOpts.ReaderXRefHost ? DOpts.ReaderXRefHost : "";
    int xtmpLen = strlen("Xref: ") + strlen(xrefhost) + strlen("\r\n") + 1;
    char logbuf[1024];
    int err = 0;

    /*
     * Locate article number assignment
     */
    {
	ArtNumAss *scan;

	for (scan = an; scan; scan = scan->an_Next) {
	    if (scan->an_GroupName == group) {
		artNo = scan->an_ArtNo;
	    }
	    /* ' ' + group + ':' + the most a %lld can print */
	    xtmpLen += 1 + scan->an_GroupLen + 1 + 20;
	}
    }

    if (artNo == 0)
	return(0);

    /*
     * XXX We should find some way to aggregate these into one log entry.
     */

    snprintf(logbuf, sizeof(logbuf), "%s %s:%lld", msgid, group, artNo);

    /*
     * Locate start of body (we may have to append our own Xref: line)
     */

    {
	int l;
	int lnl = 1;

	for (l = 0; l < artLen; ++l) {
	    /*
	     * blank line terminates headers
	     */
	    if (art[l] == '\r' && (l + 1 >= artLen || art[l+1] == '\n')) {
		if (lnl)
		    break;
	    }
	    lnl = 0;
	    if (art[l] == '\n')
		lnl = 1;
	}
	body = art + l;
    }

    /*
     * Write overview record.
     */

    {
	off_t pos;
	OverInfo *ov;
	int hfd;
	hash_t hv = msgidhash(msgid);
	int actLen = 0;
	int iovLen = 0;
	int prealloc_ov, prealloc_oh;
	struct iovec iov[3];

	/*
	 * D-334: a group whose over file or data file name for this article
	 * is longer than a file name can be (hierarchy layouts, a group made
	 * before the limit or under another layout) gets no overview record,
	 * and the article is taken as for the other groups of the crosspost:
	 * a 400 made the peer offer it again, and every offer wrote it again
	 * to the groups before this one.  (The over file name check cannot
	 * fire while pass 1, AssignArticleNo(), gives such a group no
	 * number; it is kept as a guard.)
	 */
	if (OverNameTooLong(group, GRPFTYPE_OVER, 0, 0)) {
	    SkipLongGroup(conn, group, logbuf);
	    return(OVER_SKIPPED_LONG);
	}
	if ((ov = OpenOverInfo(group, 1)) == NULL) {
	    NoOverIndex(conn, group, msgid, logbuf);
	    return(1);
	}
	prealloc_ov = (ov->ov_MaxArts * sizeof(OverArt)) / 8;
	prealloc_oh = (1024 * ov->ov_Head->oh_DataEntries) / 8;

	if (OverNameTooLong(group, GRPFTYPE_DATA, artNo & ~ov->ov_DataEntryMask,
							ov->ov_Iter)) {
	    SkipLongGroup(conn, group, logbuf);
	    PutOverInfo(ov);
	    return(OVER_SKIPPED_LONG);
	}
	/*
	 * A duplicate or late older record needs no data file. Check before opening
	 * a file, then release it so the write path keeps its lock order.
	 */
	if (DOpts.ReaderXRefSlaveHost) {
	    int duplicate;
	    int newer;
	    artno_t endNo;

	    if (LockOverviewSlot(ov, XLOCK_SH, &endNo) < 0) {
		logit(LOG_ERR, "error locking overview index for %s: %s",
		      group, strerror(errno));
		goto data_error;
	    }
	    duplicate = OverviewDuplicate(ov, artNo, hv);
	    newer = OverviewSlotNewer(ov, artNo, endNo);
	    hflock(ov->ov_OFd, 0, XLOCK_UN);
	    if (duplicate || newer) {
		if (newer)
		    LogOverviewLate(conn, logbuf);
		else
		    LogOverviewDuplicate(conn, logbuf);
		PutOverInfo(ov);
		return(0);
	    }
	}
	hfd = LockOverDataForWrite(ov, artNo);
	if (hfd < 0) {
	    logit(LOG_ERR, "error locking overview data for %s: %s",
		  group, strerror(errno));
	    goto data_error;
	}
	pos = lseek(hfd, 0L, SEEK_END);

	errno = 0;

	if (xref) {
	    iov[0].iov_base = (void *)art;
	    iov[0].iov_len = artLen + 1;
	    iovLen = 1;
	} else {
	    ArtNumAss *scan;
	    int soff;
	    
	    xtmp = zalloc(&conn->co_MemPool, xtmpLen);
	    sprintf(xtmp, "Xref: %s", xrefhost);
	    soff = strlen(xtmp);
		
	    for (scan = an; scan; scan = scan->an_Next) {
		xtmp[soff++] = ' ';
		memcpy(xtmp + soff, scan->an_GroupName, scan->an_GroupLen);
		soff += scan->an_GroupLen;
		sprintf(xtmp + soff, ":%lld", scan->an_ArtNo);
		soff += strlen(xtmp + soff);
	    }
	    sprintf(xtmp + soff, "\r\n");
	    soff += 2;
	    iov[0].iov_base = (void *)art;
	    iov[0].iov_len = body - art;
	    iov[1].iov_base = xtmp;
	    iov[1].iov_len = soff;
	    iov[2].iov_base = (void *)body;
	    iov[2].iov_len = (art + artLen + 1) - body;
	    iovLen = 3;
	}

	if (art[0] == 0)
	    logit(LOG_ERR, "Warning: art[0] is NIL! %s", xtmp);
		
	{
	    int i;
	    for (i = 0; i < iovLen; ++i)
		actLen += iov[i].iov_len;
	}

	/* Another writer could have installed the record while we waited. */
	if (DOpts.ReaderXRefSlaveHost && OverviewDuplicate(ov, artNo, hv)) {
	    LogOverviewDuplicate(conn, logbuf);
	} else if (DOpts.ReaderXOverMode == 0) {
	    /*
	     * Do not write xover info at all.  This mode is not really
	     * supported by the reader but may eventually be supported
	     * in 100% nntp-cache mode if/when we develop it.
	     */
	    logit(LOG_INFO, "ReaderXOverMode0 (%lld:%s)", artNo, msgid);
	    LogCmd(conn, 'm', logbuf);
	    if (DRIncomingLogPat != NULL)
		LogIncoming("%s m %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    ; /* EMPTY */
	} else if (
	    DOpts.ReaderXOverMode == 2 ||
	    (pos >= 0 &&
	     FilePreAllocSpace(hfd, pos,
	     prealloc_oh, actLen) == 0 &&
	     OverWriteV(hfd, iov, iovLen) == 0)
	) {
	    /*
	     * Our write of the overview data succeeded or we were asked not
	     * to write out the overview data.  Write out the overview 
	     * article record.
	     */
	    OverArt ovart = { 0 };
	    OverArt oldart = { 0 };
	    off_t ovpos = 0;
	    artno_t endNo = 0;
	    int locked = (LockOverviewSlot(ov, XLOCK_EX, &endNo) == 0);
	    int lockerr = errno;

	if (locked) {
		int newer;
		oldart = *GetOverArt(ov, artNo, &ovpos);
		newer = DOpts.ReaderXRefSlaveHost ?
		    OverviewSlotNewer(ov, artNo, endNo) : 0;

		if (newer > 0) {
		    if (DOpts.ReaderXOverMode != 2 && ftruncate(hfd, pos) < 0)
			logit(LOG_ERR, "error rolling back overview data for %s: %s",
			    group, strerror(errno));
		    hflock(ov->ov_OFd, 0, XLOCK_UN);
		    LogOverviewLate(conn, logbuf);
		    hflock(hfd, 0, XLOCK_UN);
		    PutOverInfo(ov);
		    if (xtmp)
			zfree(&conn->co_MemPool, xtmp, xtmpLen);
		    return(0);
		}
	} else
		ovpos = -1;	/* take the error path below */

	    ovart.oa_ArtNo = OA_ARTNOSET(artNo);
	    if (DOpts.ReaderXOverMode == 2)
		ovart.oa_SeekPos = -1;
	    else
		ovart.oa_SeekPos = pos;
	    ovart.oa_Bytes = actLen - 1;	/* do not include \0 */
	    ovart.oa_MsgHash = hv;
	    ovart.oa_TimeRcvd = (int)time(NULL);
	    ovart.oa_ArtSize = (conn->co_ByteCounter > 0.0 ? conn->co_ByteCounter : conn->co_BytesHeader);
	    /*
	     * D-174: the body line count, counted here on a full feed, or
	     * from dnewslink's "Bytes: <size> <lines>" on a header feed
	     * (MODE HEADFEED).  A Bytes: header on a full feed is the
	     * poster's and says nothing.
	     */
	    if ((conn->co_Flags & COF_HEADFEED) == 0)
		ovart.oa_Lines = conn->co_BodyLines + 1;
	    else if (conn->co_LinesHeader >= 0)
		ovart.oa_Lines = conn->co_LinesHeader + 1;

	    /*
	     * A trackonly row has no Xref to tell dexpireover which turn
	     * of the 31-bit number arrived. Above the first turn use zero
	     * header length (older writers counted the nonempty article),
	     * and keep the full number in the two unused overview counts.
	     * A cancel overwrites oa_ArtNo, so keep the low bits too.
	     */
	    if (DOpts.ReaderXOverMode == 2 && artNo > OA_ARTNOMASK + 1) {
		ovart.oa_Bytes = 0;
		ovart.oa_Lines = OA_ARTNOSET(artNo);
		ovart.oa_ArtSize = (artNo >> 31) + INT_MIN;
	    }

	    if (ovpos < 0 ||
		FilePreAllocSpace(ov->ov_OFd, ovpos, prealloc_ov,
		    sizeof(ovart)) != 0 ||
		OverWriteAt(ov->ov_OFd, &ovart, sizeof(ovart), ovpos) < 0) {
		int error = locked ? errno : lockerr;

		/*
		 * The data append is not visible without a valid index entry:
		 * put back the old one, a part of the new one may be written.
		 */
		if (ovpos >= 0)
		    (void)OverWriteAt(ov->ov_OFd, &oldart, sizeof(oldart), ovpos);
		if (DOpts.ReaderXOverMode != 2 && ftruncate(hfd, pos) < 0)
		    logit(LOG_ERR, "error rolling back overview data for %s: %s",
			group, strerror(errno));
		if (locked)
		    hflock(ov->ov_OFd, 0, XLOCK_UN);
		logit(LOG_ERR, "error %s overview index for %s: %s",
		    locked ? "writing" : "locking", group, strerror(error));
		LogCmd(conn, '-', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
		err = 1;
	    } else {
		hflock(ov->ov_OFd, 0, XLOCK_UN);
		LogCmd(conn, '+', logbuf);
		if (DRIncomingLogPat != NULL)
		    LogIncoming("%s + %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    }
	} else {
	    if (pos >= 0 && ftruncate(hfd, pos) < 0)
		logit(LOG_ERR, "error rolling back overview data for %s: %s",
		    group, strerror(errno));
	    logit(LOG_ERR, "error writing overview data file for %s", group);
	    LogCmd(conn, '-', logbuf);
	    if (DRIncomingLogPat != NULL)
		LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	    err = 1;
	}
	hflock(hfd, 0, XLOCK_UN);
	PutOverInfo(ov);
	if (xtmp)
	    zfree(&conn->co_MemPool, xtmp, xtmpLen);
	return(err);

    data_error:
	LogCmd(conn, '-', logbuf);
	if (DRIncomingLogPat != NULL)
	    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	PutOverInfo(ov);
	return(1);
    }
}

void FlushOverCache(void)
{
    OverInfo *ov;
    OverInfo *next;

    for (ov = OvLruHead; ov; ov = next) {
	next = ov->ov_LruNext;
	if (ov->ov_Refs == 0)
	    OvCacheDrop(ov);
    }
}

/*
 * YieldOverCache() - close the groups dexpireover waits for.  Called in each
 * pass of the process, when no group is held.  The next article or reader can
 * open such a group again (OpenOverInfo() marks it), until dexpireover meets
 * a moment without a lock.  One look a second at the open groups costs a
 * system call for each; it is ten a second for 5 seconds after dexpireover
 * asked, as it goes on to the next group.  Returns 1 in that time: the
 * process must not sleep long.
 */
int
YieldOverCache(void)
{
    static double nextLook;
    static double alertEnd;
    double now = MonoMs();
    int look = (now >= nextLook);
    OverInfo *ov;
    OverInfo *next;

    for (ov = (look || OvAsked) ? OvLruHead : NULL; ov; ov = next) {
	next = ov->ov_LruNext;
	if (look && !ov->ov_Asked && hflockheld(ov->ov_OFd, OVLOCK_ASK)) {
	    ov->ov_Asked = 1;
	    ++OvAsked;
	}
	if (ov->ov_Asked) {
	    alertEnd = now + 5000;
	    if (ov->ov_Refs == 0)
		OvCacheDrop(ov);
	}
    }
    if (look)
	nextLook = now + (now < alertEnd ? 100 : 1000);
    return(now < alertEnd);
}

/*
 * YieldOverPause() - no process opens a group dexpireover waits for in the
 * first 50 ms of a second.  Else, with many busy processes, there may be no
 * moment in which all have closed it.
 */
static void
YieldOverPause(OverInfo *ov)
{
    struct timeval tv;

    if (hflockheld(ov->ov_OFd, OVLOCK_ASK)) {
	gettimeofday(&tv, NULL);
	if (tv.tv_usec < 50000)
	    usleep(50000 - tv.tv_usec);
    }
}

/*
 * GetOverInfo() - the overview index of group for the read and cancel
 *		   paths (GROUP, LISTGROUP, overview, article and cancel
 *		   lookups), or NULL when the group has no index file, or
 *		   it cannot be opened or read: a file that cannot be read
 *		   is left as it is (D-781).  The callers take NULL as a
 *		   group without articles, but for the lookups of a cancel
 *		   (CancelOverInfo()).  The feed
 *		   (WriteOverview(), the caller of OpenOverInfo() with
 *		   create) creates a missing index file, so
 *		   selecting a group that never had an article leaves no
 *		   over.* file behind.  An index file that exists but is empty
 *		   or damaged is still initialised here, under the exclusive
 *		   lock, as before (a feed may be creating it right now).
 *		   An index with a newer header version is refused.
 */
OverInfo *
GetOverInfo(const char *group)
{
    return(OpenOverInfo(group, 0));
}

/*
 * OpenOverInfo() - GetOverInfo(); with create the index (and its
 *		    directory) is made when it does not exist yet.
 */
static OverInfo *
OpenOverInfo(const char *group, int create)
{
    int oflags = O_RDWR | (create ? O_CREAT : 0);
    OverInfo **pov = &OvHash[shash(group) & OVHMASK];
    OverInfo *ov;

    OvNoFile = 0;
    if (OvFdPressure)
	OvCacheShrink();
    while ((ov = *pov) != NULL) {
	if (strcmp(group, ov->ov_Group) == 0)
	    break;
	pov = &ov->ov_Next;
    }
    if (ov != NULL && ov != OvLruHead) {
	OvLruUnlink(ov);
	OvLruPushHead(ov);
    }
    if (ov == NULL) {
	OverExpire save;
	struct stat st;
	char *path;
	size_t pathSize;
	int iter = 0;
	artno_t endNo = 0;
	int dirTries = 0;

	bzero(&st, sizeof(st));

	/*
	 * If the cache is full, close the least recently used groups.
	 * Groups still held stay open, so it may grow past the limit for a
	 * while.
	 */

	while (NumOverInfo >= OverCacheLimit() && OvCacheEvictOne())
	    ;
	ov = zalloc(&SysMemPool, sizeof(OverInfo));
	ov->ov_Group = zallocStr(&SysMemPool, group);
	/*
	 * zalloc() zeroed ov, so ov_OFd is 0 (stdin) until it is opened
	 * below.  Mark it closed now so an early FreeOverInfo() on an error
	 * path does not close(0).
	 */
	ov->ov_OFd = -1;
	GetOverExpire(group, &save);
	ov->ov_LimitSecs = save.oe_LimitDays * 24.0 * 60.0 * 60.0;

	{
	    const char *rec;
	    int recLen;
	    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL) {
		FreeOverInfo(ov);
		OvNoFile = 1;
		return(NULL);
	    }
	    iter = strtol(KPDBGetField(rec, recLen, "ITER", NULL, "0"), NULL, 10);
	    endNo = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
	    KPDBUnlock(KDBActive, rec);
	}

	/* GFName() may return up to PATH_MAX bytes ('readergrouphash hier' about twice the group name) */
	pathSize = strlen(MyGroupHome) + PATH_MAX + 2;
	path = zalloc(&SysMemPool, pathSize);
again:
	{
	    const char *gfname = GFName(group, GRPFTYPE_OVER, 0, 1, iter,
						&DOpts.ReaderGroupHashMethod);
	    int cached;

	    snprintf(path, pathSize, "%s/%s", MyGroupHome, gfname);
	    ov->ov_OFd = -1;
	    if ((cached = OvCacheHasFile(path, group)) > 0) {
		iter++;
		goto again;
	    }
	    if (cached < 0) {
		;	/* left closed, and reported below as a failed open */
	    } else if (create && MakeGroupDirectory(path) == -1) {
		int e = errno;

		/* a directory above was removed meanwhile: see below */
		if (e == ENOENT && ++dirTries <= 3)
		    goto again;
		logit(LOG_ERR, "Error on overview dir open/create: %s (%s)",
						path, strerror(e));
		errno = e;
	    } else if ((ov->ov_OFd = xopen(oflags, 0644, "%s", path)) < 0 &&
		     OvCacheReclaim(errno))
		ov->ov_OFd = xopen(oflags, 0644, "%s", path);
	    if (ov->ov_OFd >= 0)
		OvFdNote(ov->ov_OFd);
	}
	/*
	 * doverctl clean removes a group directory it finds empty: the one
	 * MakeGroupDirectory() just made or found may be gone again before
	 * the xopen() that creates the over file in it, or (two levels and
	 * more) the one above before the mkdir() below it.  Make it again,
	 * three times at most, before an error is logged.
	 */
	if (ov->ov_OFd < 0 && create && errno == ENOENT && ++dirTries <= 3)
	    goto again;
	if (ov->ov_OFd < 0 && !create && errno == ENOENT) {
	    /* no index yet: a group without articles, not an error */
	    OvNoFile = 1;
	    FreeOverInfo(ov);
	    ov = NULL;
	} else if (ov->ov_OFd < 0) {
	    logit(LOG_ERR, "Error on overview open/create for group %s: %s (%s)",
						group, path, strerror(errno));
	    FreeOverInfo(ov);
	    ov = NULL;
	} else {
	    OverHead oh;
	    int r;
	    ssize_t n;

	    /*
	     * Leave a shared lock on the over.* file so expireover knows when
	     * it is OK to resize the file.  If the file was renamed-over,
	     * we have to re-open it.
	     */

	    YieldOverPause(ov);
	    if (hflock(ov->ov_OFd, 4, XLOCK_SH) < 0) {
		logit(LOG_ERR, "error locking overview index for %s: %s (%s)",
		    group, path, strerror(errno));
		FreeOverInfo(ov);
		zfree(&SysMemPool, path, pathSize);
		return(NULL);
	    }

	    if (fstat(ov->ov_OFd, &st) < 0) {
		logit(LOG_ERR, "error reading overview index for %s: %s (%s)",
		    group, path, strerror(errno));
		FreeOverInfo(ov);
		zfree(&SysMemPool, path, pathSize);
		return(NULL);
	    }
	    if (st.st_nlink == 0) {
		hflock(ov->ov_OFd, 4, XLOCK_UN);
		close(ov->ov_OFd);
		ov->ov_OFd = -1;
		goto again;
	    }

	    /*
	     * check if new overview file or illegal overview file and size 
	     * accordingly
	     */
	    r = (read(ov->ov_OFd, &oh, sizeof(oh)) != sizeof(oh));
	    if (r == 0 && st.st_size == 0) {
		r = -1;
	    }
	    if (r == 0 && oh.oh_ByteOrder != OH_BYTEORDER) {
		logit(LOG_CRIT, "Incorrect overview byte order for %s (%s)",
								group, path);
		r = -1;
	    }
	    if (r == 0 && oh.oh_Version > OH_VERSION) {
		logit(LOG_CRIT, "Incorrect overview version for %s (%s)",
								group, path);
		FreeOverInfo(ov);
		zfree(&SysMemPool, path, pathSize);
		return(NULL);
	    }
	    if (r == 0 &&
		(off_t)st.st_size - (off_t)oh.oh_HeadSize < (off_t)sizeof(OverArt)) {
		/* header present but no room for even one OverArt: treat as a
		 * new/empty file so it is re-initialised, instead of computing
		 * ov_MaxArts 0 and taking a modulo by zero in GetOverArt(). */
		r = -1;
	    }
	    if (r != 0) {
		if (hflock(ov->ov_OFd, 0, XLOCK_EX) < 0) {
		    logit(LOG_ERR, "error locking overview index for %s: %s (%s)",
			group, path, strerror(errno));
		    FreeOverInfo(ov);
		    zfree(&SysMemPool, path, pathSize);
		    return(NULL);
		}
		/*
		 * we have to test again after we got the lock in case
		 * another process had a lock and adjusted the file.  Use the
		 * size as it is now, not the stale fstat from before the lock.
		 *
		 * A file that cannot be read is not a new or a bad one:
		 * making it again would lose the overview (D-781).
		 */
		if ((n = ReadStart(ov->ov_OFd, &oh, sizeof(oh), &st)) < 0) {
		    logit(LOG_ERR, "error reading overview index for %s: %s (%s)",
			group, path, strerror(errno));
		    FreeOverInfo(ov);
		    zfree(&SysMemPool, path, pathSize);
		    return(NULL);
		}
		r = (n != sizeof(oh));
		/* Another writer may have installed a newer header while we waited. */
		if (r == 0 && oh.oh_ByteOrder == OH_BYTEORDER &&
		    oh.oh_Version > OH_VERSION) {
		    logit(LOG_CRIT, "Incorrect overview version for %s (%s)",
								    group, path);
		    hflock(ov->ov_OFd, 0, XLOCK_UN);
		    FreeOverInfo(ov);
		    zfree(&SysMemPool, path, pathSize);
		    return(NULL);
		}
		if (r != 0 ||
		    oh.oh_ByteOrder != OH_BYTEORDER ||
		    (off_t)st.st_size - (off_t)oh.oh_HeadSize < (off_t)sizeof(OverArt)
		) {

		    /*
		     * If 'aInitArts' option not given in expireCtl
		     */

		    if (save.oe_InitArts <= 0)
			save.oe_InitArts = DEFARTSINGROUP;

		    if (ftruncate(ov->ov_OFd, 0) < 0) {
			logit(LOG_ERR, "error truncating overview index for %s: %s",
			    group, strerror(errno));
			hflock(ov->ov_OFd, 0, XLOCK_UN);
			FreeOverInfo(ov);
			zfree(&SysMemPool, path, pathSize);
			return(NULL);
		    }
		    st.st_size = sizeof(oh) + sizeof(OverArt) * save.oe_InitArts;
		    FileAllocSpace(ov->ov_OFd, 0, st.st_size);
		    fsync(ov->ov_OFd);
		    bzero(&oh, sizeof(oh));
		    oh.oh_Version = OH_VERSION;
		    oh.oh_ByteOrder = OH_BYTEORDER;
		    oh.oh_HeadSize = sizeof(oh);
		    oh.oh_MaxArts = save.oe_InitArts;
		    strncpy(oh.oh_Gname, group, sizeof(oh.oh_Gname) - 1);
		    oh.oh_DataEntries = save.oe_DataSize;
		    if (OverWriteAt(ov->ov_OFd, &oh, sizeof(oh), 0) < 0 ||
			fsync(ov->ov_OFd) < 0) {
			logit(LOG_ERR, "error initializing overview index for %s: %s",
			    group, strerror(errno));
			hflock(ov->ov_OFd, 0, XLOCK_UN);
			FreeOverInfo(ov);
			zfree(&SysMemPool, path, pathSize);
			return(NULL);
		    }
		}
		hflock(ov->ov_OFd, 0, XLOCK_UN);
	    }
	    if (oh.oh_Version < 3)
		oh.oh_DataEntries = OD_HARTS;
	    if ((oh.oh_DataEntries<=0) || ((oh.oh_DataEntries ^ (oh.oh_DataEntries - 1)) != (oh.oh_DataEntries << 1) - 1))
		oh.oh_DataEntries = OD_HARTS;
	    if (oh.oh_Version > 1 && strcmp(oh.oh_Gname, group) != 0) {
		hflock(ov->ov_OFd, 4, XLOCK_UN);
		close(ov->ov_OFd);
		ov->ov_OFd = -1;
		iter++;
		goto again;
	    }
	    if (iter > 0) {
		char tsBuf[64];
		sprintf(tsBuf,"%06d", iter);
		KPDBWrite(KDBActive, group, "ITER", tsBuf, 0);   
	    }
	    ov->ov_Dev = st.st_dev;
	    ov->ov_Ino = st.st_ino;
	    ov->ov_Iter = iter;
	    ov->ov_endNo = endNo;
	    ov->ov_Size = st.st_size;
	    ov->ov_MaxArts = (st.st_size - oh.oh_HeadSize) / sizeof(OverArt);
	    ov->ov_DataEntryMask = oh.oh_DataEntries - 1;
	    ov->ov_Head = xmap(NULL, ov->ov_Size, PROT_READ, MAP_SHARED, ov->ov_OFd, 0);
	    if (ov->ov_Head == NULL) {
		logit(LOG_ERR, "Error on overview mmap for group %s (%s)",
						group, strerror(errno));
		FreeOverInfo(ov);
		ov = NULL;
	    } else {
		xadvise(ov->ov_Head, ov->ov_Size, XADV_SEQUENTIAL);
		++NumOverInfo;
		ov->ov_Asked = hflockheld(ov->ov_OFd, OVLOCK_ASK);
		OvAsked += ov->ov_Asked;
		pov = &OvHash[shash(group) & OVHMASK];
		ov->ov_Next = *pov;
		*pov = ov;
		OvLruPushHead(ov);
	    }
	}
	zfree(&SysMemPool, path, pathSize);
    }
    if (ov)
	++ov->ov_Refs;
    return(ov);
}

const OverArt *
GetOverArt(OverInfo *ov, artno_t artno, off_t *ppos)
{
    const OverArt *oa;
    off_t ovpos = ov->ov_Head->oh_HeadSize + 
	    ((artno & 0x7FFFFFFFFFFFFFFFLL) % ov->ov_MaxArts) * sizeof(OverArt);

    /*
     * memory map the overview data.  Check overview record to
     * see if we actually have the requested information.
     */

    oa = (const OverArt *)((const char *)ov->ov_Head + ovpos);

    if (ppos)
	*ppos = ovpos;

    if (DebugOpt > 2)
	printf("OA %08lx %d,%lld %s\n", (long)oa, oa->oa_ArtNo, artno, OA_ARTNOEQ(artno, oa->oa_ArtNo) ? "(match)" : "(MISMATCH)");
    return(oa);
}

/*
 * The overview data GetOverRecord() read last: OverBufBytes at OverBufPos of
 * the data file OverBufData.  One buffer for the process, not one for each
 * open data file.  OverBufRows are the index records of the OverBufCount
 * articles from OverBufArt on, as they were before the data was read; zero
 * for one that is not in the buffer.
 */
static OverData *OverBufData;
static char *OverBuf;
static int OverBufPos;
static int OverBufBytes;
static OverArt OverBufRows[OVER_READSLOTS];
static artno_t OverBufArt;
static int OverBufCount;

/* the record asked for last */
static OverInfo *OverLastInfo;
static artno_t OverLastArt;

/*
 * OverDataRead() - the xsize bytes at xpos in the data file od, where the
 *		    record of artno is, or NULL (errno).  rec is its index
 *		    record.  They stay until the next call.
 *
 *	Read, not mapped: on ZFS on Linux a page fault on the end of the file
 *	while the feed appends can leave zeros in the page cache over the new
 *	record (openzfs/zfs #14548).
 *
 *	When the articles are asked for in rising order, the records of the
 *	next ones are read with it, up to OVER_READSIZE, also when the range
 *	goes on into the next data file.  The feed can take a
 *	record back when its index record cannot be written whole, and write
 *	another article there (WriteOverview()).  So what is in the buffer is
 *	used only for an index record that is still the same, byte for byte.
 */
static const char *
OverDataRead(OverInfo *ov, OverData *od, const OverArt *rec, artno_t artno, int xpos, int xsize)
{
    int ahead = OverLastInfo == ov && artno > OverLastArt &&
				artno - OverLastArt < OVER_READSLOTS;

    OverLastInfo = ov;
    OverLastArt = artno;

    if (OverBufData != od || artno < OverBufArt ||
		artno - OverBufArt >= OverBufCount ||
		memcmp(rec, &OverBufRows[artno - OverBufArt], sizeof(*rec)) != 0 ||
		xpos < OverBufPos || xpos - OverBufPos > OverBufBytes - xsize) {
	artno_t last = artno | ov->ov_DataEntryMask;
	int bytes = xsize;
	int i;

	OverBufRows[0] = *rec;
	for (i = 1; ahead && i < OVER_READSLOTS && last - artno >= i; ++i) {
	    OverArt *next = &OverBufRows[i];

	    *next = *GetOverArt(ov, artno + i, NULL);
	    if (!OA_ARTNOEQ(artno + i, next->oa_ArtNo) || !OA_ARTVALID(next) ||
			next->oa_SeekPos < xpos || next->oa_Bytes < 0) {
		bzero(next, sizeof(*next));
		continue;
	    }
	    if (next->oa_SeekPos - xpos >= OVER_READSIZE ||
			next->oa_Bytes >= OVER_READSIZE - (next->oa_SeekPos - xpos))
		break;
	    if (next->oa_SeekPos - xpos + next->oa_Bytes + 1 > bytes)
		bytes = next->oa_SeekPos - xpos + next->oa_Bytes + 1;
	}
	free(OverBuf);
	OverBufData = NULL;
	OverBuf = SpoolRead(od->od_HFd, xpos, bytes);
	if (OverBuf == NULL && bytes > xsize) {
	    /* a bad index record of another article */
	    bytes = xsize;
	    i = 1;
	    OverBuf = SpoolRead(od->od_HFd, xpos, bytes);
	}
	if (OverBuf == NULL)
	    return(NULL);
	OverBufData = od;
	OverBufPos = xpos;
	OverBufBytes = bytes;
	OverBufArt = artno;
	OverBufCount = i;
    }
    return(OverBuf + (xpos - OverBufPos));
}

const char *
GetOverRecord(OverInfo *ov, artno_t artno, int *plen, int *alen, int *plines, TimeRestrict *tr, int *TimeRcvd)
{
    int hvpos;
    int xpos;
    int xsize;
    int hlen;
    OverArt rec;
    const OverArt *oa = &rec;
    const char *r;
    OverData *od;

    /* a copy: the feed can use the slot for another article meanwhile */
    rec = *GetOverArt(ov, artno, NULL);

    /*
     * A slot never written is all zero, and its oa_ArtNo 0 matches the
     * numbers k * 2^31 (OA_ARTNOEQ): a record has a time received (D-344).
     */
    if (! OA_ARTNOEQ(artno, oa->oa_ArtNo) || !OA_ARTVALID(oa) ||
	(oa->oa_SeekPos == -1 && oa->oa_Bytes == 0) ||
	oa->oa_Bytes < 0 || oa->oa_Bytes > OVER_HMAPSIZE / 2) {
	if (plen)
	    *plen = 0;
	return(NULL);
    }

    if (ov->ov_LimitSecs > 0) {

	int dt = (int)(CurTime.tv_sec - oa->oa_TimeRcvd);
	if (dt > ov->ov_LimitSecs) {
	    if (plen)
		*plen = 0;
	    return(NULL);
	}
    }

    if (tr && tr->tr_Time > oa->oa_TimeRcvd)
	return(NULL);

    if (TimeRcvd)
	*TimeRcvd = oa->oa_TimeRcvd;

    if (alen)
	*alen = oa->oa_ArtSize;
    if (plines)
	*plines = OA_LINES(oa);

    /*
     * Whether there is a record: above 2^31-1 the header is read for
     * OverHeaderIsArticle() (D-344).
     */
    if (plen == NULL) {
	if (artno <= OA_ARTNOMASK)
	    return((const char *)1);
	plen = &hlen;
    }

    if (oa->oa_SeekPos < 0)
	return(NULL);

    if ((od = MakeOverHFile(ov, artno, 0)) == NULL)
	return(NULL);

    /*
     * hvpos / oa->oa_Bytes.  Include the guard character(s) in our 
     * calculations.
     */

    hvpos = oa->oa_SeekPos;

    xsize = oa->oa_Bytes + 1;
    if ((xpos = hvpos) != 0) {
	--xpos;
	++xsize;
    }

    if ((r = OverDataRead(ov, od, &rec, artno, xpos, xsize)) == NULL) {
	/* EINVAL: the file ends before, which is possible */
	if (errno != EINVAL)
	    logit(LOG_ERR, "cannot read overview data of %s:%lld: %s",
				ov->ov_Group, artno, strerror(errno));
	return(NULL);
    }
    r += hvpos - xpos;

    /*
     * Return base of record, length in *plen.  But check for corruption...
     * if the overview starts with a nul we have a problem.
     */

    *plen = oa->oa_Bytes;
    {
	/* a bad record is read again when it is asked for again */
	if (*r == 0) {
	    OverBufData = NULL;
	    return(NULL);
	}
	if ((xpos < hvpos && r[-1] != 0) || r[oa->oa_Bytes] != 0) {
	    OverBufData = NULL;
	    logit(LOG_ERR, "corrupt overview entry for %s:%lld", ov->ov_Group, artno);
	    return(NULL);
	}
	/*
	 * Above 2^31-1 the record may be one of a number k * 2^31 below,
	 * its header read from this number's data file (D-344).
	 */
	if (artno > OA_ARTNOMASK &&
	    !OverHeaderIsArticle(r, oa->oa_Bytes, ov->ov_Group, artno, oa->oa_MsgHash)) {
	    OverBufData = NULL;
	    return(NULL);
	}
	return(r);
    }
}

/*
 * artGap() - b is at least n above a (b >= a + n, for n > 0), without the
 * sum: a + n overflows artno_t for numbers at the top of its range.  b - a
 * of b > a always fits an unsigned long long (as in dexpireover, D-343).
 */
static int
artGap(artno_t a, artno_t b, long long n)
{
    return(b > a && (unsigned long long)b - (unsigned long long)a >=
						(unsigned long long)n);
}

/*
 * artNext() - the step of a loop over articles up to last: *artNo += step
 * and 1 while that is not past last, else 0 with *artNo as it was.  No
 * number past last is computed: last can be LL_MAX (D-344).
 */
static int
artNext(artno_t *artNo, long long step, artno_t last)
{
    if (!artGap(*artNo, last, step))
	return(0);
    *artNo += step;
    return(1);
}

#ifdef USE_OVER_MADVISE

/*
 * rangeSkip() - range->next goes past end (at most range->last): to end + 1,
 * or, when end is range->last, the range is done (range->next is left as it
 * is: end + 1 may be above LL_MAX).  "range->next = end + 1" wrapped
 * negative for the last article number LL_MAX and the range never ended
 * (D-344).
 */
static void
rangeSkip(OverStoreRange *range, artno_t end)
{
    if (end >= range->last)
	range->done = 1;
    else
	range->next = end + 1;
}

/*
 * rangeStep() - "++range->next" up to end: 1 while range->next <= end, else
 * 0 with range->next past end as rangeSkip() puts it.
 */
static int
rangeStep(OverStoreRange *range, artno_t end)
{
    if (artNext(&range->next, 1, end))
	return(1);
    rangeSkip(range, end);
    return(0);
}

static int
ProcessOverMmapNeed(OverInfo *ov, OverStoreRange *range, artno_t artend,
		    int *beg, int *end)
{
    artno_t i;
    int more;
    int nart=0;
    const OverArt *oa;
    TimeRestrict *tr = range->timeRestrict;

    for (i = range->next, more = (i <= artend); more;
					more = artNext(&i, 1, artend)) {
	oa = GetOverArt(ov, i, NULL);
	if ( (oa == NULL)
		|| (! OA_ARTNOEQ(i, oa->oa_ArtNo)) 
		|| (! OA_ARTVALID(oa))		/* never written (D-344) */
		|| (tr && tr->tr_Time > oa->oa_TimeRcvd)
		|| (oa->oa_SeekPos < 0)
	) {
	    /* move artno to first available article */
	    if (i == range->next)
		(void)rangeStep(range, artend);
	    continue;
	}
	if (nart) {
	    if (*beg > oa->oa_SeekPos) {
		if (*end-oa->oa_SeekPos+2>OVER_HMAPSIZE) break;
		*beg = oa->oa_SeekPos;
	    } else if (*end < oa->oa_SeekPos+oa->oa_Bytes) {
		if (oa->oa_SeekPos+oa->oa_Bytes-*beg+2>OVER_HMAPSIZE) break;
		*end = oa->oa_SeekPos+oa->oa_Bytes;
	    }
	} else {
	    *beg = oa->oa_SeekPos;
	    *end = oa->oa_SeekPos+oa->oa_Bytes;
	}
	nart++;
    }
    return nart;
}

static void
ScanMappedOverviewRange(OverInfo *ov, OverStoreRange *range)
{
    int hvpos;
    int xpos=0;
    int xsize=0;
    int nart=0;
    const OverArt *oa;
    OverData *od;
    artno_t artBase = range->next & ~ov->ov_DataEntryMask;
    artno_t artend = range->last;
    TimeRestrict *tr = range->timeRestrict;
    int more;

    /* one datafile at a time */
    if (artend>artBase+ov->ov_DataEntryMask) {
	artend = artBase+ov->ov_DataEntryMask;
    }
    /* process mmap needs */
    if ((range->next>artBase) || (artend<artBase+ov->ov_DataEntryMask)) {
	nart = ProcessOverMmapNeed(ov, range, artend, &xpos, &xsize);
	if (nart==0) return;
	if (xpos) xpos--;
	xsize -= xpos-1;
    }

    /* mmaping datafile */
    if ((od = MakeOverHFile(ov, artBase, 0)) == NULL) {
	rangeSkip(range, artend);
	return;
    }

    if (
	od->od_HMapBase == NULL || 
	nart == 0 ||
	xpos < od->od_HMapPos || 
	xpos + xsize > od->od_HMapPos + od->od_HMapBytes
    ) {
	struct stat st;
	int advise=XADV_WILLNEED;

	if (od->od_HMapBase) {
	    xunmap((void *)od->od_HMapBase, od->od_HMapBytes);
	    od->od_HMapBase = NULL;
	    od->od_HMapBytes = 0;
	    od->od_HMapPos = 0;
	}

	st.st_size = 0;
	fstat(od->od_HFd, &st);

	/*
	 * Make sure the file is big enough to map requested header.  It
	 * is possible for it to not be.
	 */

	if (!st.st_size) {
	    if (xsize) {
		logit(LOG_CRIT, "Group %s data file is empty (%i/%i)", range->group, st.st_size, xsize);
	    }
	    rangeSkip(range, artend);
	    return;
	}
	if (xpos > st.st_size) {
	    logit(LOG_CRIT, "Group %s data file is too small to be mmapped (%i/%i)", range->group, st.st_size, xpos);
	    rangeSkip(range, artend);
	    return;
	} 

	if (nart==0) {
	    if (st.st_size>OVER_HMAPSIZE) {
		nart = ProcessOverMmapNeed(ov, range, artend, &xpos, &xsize);
		if (nart==0) return;
		if (xpos) xpos--;
		xsize -= xpos-1;
	    } else {
		xpos = 0;
		xsize = st.st_size;
	    }
	}
	
	od->od_HMapPos = xpos;
	if (xpos + xsize > st.st_size) {
	    /* check if first article is inside the file */
	    oa = GetOverArt(ov, range->next, NULL);
	    if (oa->oa_SeekPos + oa->oa_Bytes > st.st_size) {
		logit(LOG_CRIT, "Group %s data file is too small to contain header #%lld (%i+%i>%i)", range->group, range->next, oa->oa_SeekPos, oa->oa_Bytes, st.st_size);
		(void)rangeStep(range, artend);
		return;
	    }
	    logit(LOG_CRIT, "Group %s data file is too small to be fully mmapped (%i+%i>%i)", range->group, xpos, xsize, st.st_size);
	    od->od_HMapBytes = st.st_size - xpos;
	} else {
	    od->od_HMapBytes= xsize;
	}
	
	od->od_HMapBase = xmap(NULL, od->od_HMapBytes, PROT_READ, MAP_SHARED, od->od_HFd, od->od_HMapPos);
	if (od->od_HMapBase == NULL) {
	    logit(LOG_CRIT, "mmap() failed C (%s) group %s (%lld:%lld@%i:%i)", strerror(errno), range->group, range->next, artend, od->od_HMapPos, od->od_HMapBytes);
	    exit(1);
	}
	xadvise(od->od_HMapBase, od->od_HMapBytes, advise);
    }

    for (more = !range->done && range->next <= artend; more;
					more = rangeStep(range, artend)) {

	oa = GetOverArt(ov, range->next, NULL);

	if (oa==NULL || ! OA_ARTNOEQ(range->next, oa->oa_ArtNo) || ! OA_ARTVALID(oa)) continue;
	if (tr && tr->tr_Time > oa->oa_TimeRcvd) continue;
    	if (oa->oa_SeekPos == -1) continue;

	/* check mmap */
	if ( (oa->oa_SeekPos<od->od_HMapPos) 
		|| (oa->oa_SeekPos+oa->oa_Bytes-od->od_HMapPos > od->od_HMapBytes)
	) return;

	/*
	 * hvpos / oa->oa_Bytes.  Include the guard character(s) in our 
	 * calculations.
	 */

	hvpos = oa->oa_SeekPos;

	xsize = oa->oa_Bytes + 1;
	if ((xpos = hvpos) != 0) {
	    --xpos;
	    ++xsize;
	}


	/*
	 * Return base of record, length in *plen.  But check for corruption...
	 * if the overview starts with a nul we have a problem.
	 */

	{
	    const char *r = od->od_HMapBase + hvpos - od->od_HMapPos;

	    if (*r == 0)
		continue;
	    if (xpos < hvpos && r[-1] != 0) {
		logit(LOG_ERR, "corrupt overview entry for %s:%lld", ov->ov_Group, range->next);
		continue;
	    }
	    if (r[oa->oa_Bytes] != 0) {
		logit(LOG_ERR, "corrupt overview entry for %s:%lld", ov->ov_Group, range->next);
		continue;
	    }
	    /* the record of a number 2^31 below (GetOverRecord()) */
	    if (range->next > OA_ARTNOMASK &&
		!OverHeaderIsArticle(r, oa->oa_Bytes, ov->ov_Group,
				     range->next, oa->oa_MsgHash))
		continue;
	    range->emit(range->context, range->next, r, oa->oa_Bytes,
			oa->oa_ArtSize, OA_LINES(oa));
	}
    }
}
#endif /* USE_OVER_MADVISE */

int
OverStoreReadRange(OverStoreRange *range)
{
    OverInfo *ov;

#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite)
	return OvSqliteRange(range);
#endif
    if ((ov = GetOverInfo(range->group)) == NULL)
	return(0);

    if (range->next > range->last)
	range->done = 1;
    while (!range->done && range->canContinue(range->context)) {
#ifdef USE_OVER_MADVISE
	ScanMappedOverviewRange(ov, range);
#else
	int resLen;
	int artSize;
	int lines;
	const char *res;

	res = GetOverRecord(ov, range->next, &resLen, &artSize, &lines,
			    range->timeRestrict, NULL);
	if (res != NULL)
	    range->emit(range->context, range->next, res, resLen, artSize, lines);
	if (!artNext(&range->next, 1, range->last))
	    range->done = 1;
#endif
    }
    PutOverInfo(ov);
    return(1);
}

int
OverStoreReadPoint(const char *group, artno_t number, OverStorePoint *point)
{
    OverInfo *ov;

#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite)
	return group && OvSqlitePoint(group, number, point);
#endif
    if (group == NULL || (ov = GetOverInfo(group)) == NULL)
	return(0);

    point->groupIteration = ov->ov_Iter;
    point->groupEnd = ov->ov_endNo;
    point->header = GetOverRecord(ov, number, &point->headerLen,
				  &point->articleSize, &point->lines, NULL,
				  &point->timeRcvd);
    PutOverInfo(ov);
    return(point->header != NULL);
}

/*
 * OverMsgIdCheck() - whether the article artNo of ov is the article msgid,
 *		      for an overview entry whose hash matches msgid's (D-211).
 *
 *	The overview index stores only the hash of the Message-ID, and two
 *	Message-IDs can have the same hash (D-210).  The overview data holds
 *	the article's header, so its last Message-ID: header (the one the
 *	index hash is made from) is compared with msgid byte for byte
 *	(CacheMsgIdMatches(), dreaderd/cache.c).
 *
 *	Returns 1 if the header is read and has msgid, 0 if the header is
 *	read and has another Message-ID (a collision: not this article), and
 *	-1 if the header cannot be read: no header kept (oa_SeekPos -1, which
 *	readerxover trackonly writes for every record), the article older
 *	than the group's age limit, the entry gone, or a corrupt record.
 *	The callers keep the hash match for -1: dreaderd starts with
 *	readerxover trackonly only under readercanlock all or none, a cancel
 *	is not checked under all, and under the checking modes
 *	canLockDecide() refuses a target whose header it cannot read
 *	(CtlCancel() asks it for the candidate of each group, so such a
 *	candidate is not cancelled, whatever the other groups decided).
 */

#define OMC_MATCH	1
#define OMC_OTHER	0
#define OMC_UNKNOWN	-1

static int
OverMsgIdCheck(OverInfo *ov, artno_t artNo, const char *msgid)
{
    const char *data;
    int hlen = 0;
    int off;
    int nl;
    int last = -1;

    if ((data = GetOverRecord(ov, artNo, &hlen, NULL, NULL, NULL, NULL)) == NULL ||
	hlen <= 0)
	return(OMC_UNKNOWN);
    /*
     * An article fed with two Message-ID: headers is indexed by the hash
     * of the last one (NNFeedOverview()), so only the last Message-ID:
     * header, one that starts a line before the blank line, is compared:
     * the compare then matches the index, and a first header that equals
     * the Message-ID of another article does not make this one match.
     * CacheMsgIdMatches() reads the first header it is given, so it gets
     * the last one.  POST refuses such an article (post.c), and so does
     * a feed since D-402, but overview data written before can hold one.
     */
    for (off = 0; off < hlen; off = nl + 1) {
	for (nl = off; nl < hlen && data[nl] != '\n'; ++nl)
	    ;
	if (nl == off || (nl == off + 1 && data[off] == '\r'))
	    break;
	if (nl - off >= 11 && strncasecmp(data + off, "Message-ID:", 11) == 0)
	    last = off;
    }
    if (last >= 0 && CacheMsgIdMatches(data + last, hlen - last, msgid))
	return(OMC_MATCH);
    return(OMC_OTHER);
}

/*
 * cancelRange() - NB and NE of group (ov its index), read under the record
 *		   lock, NB raised so that the range holds no more numbers
 *		   than the index has slots, plus one, as the cancel's scan
 *		   has always looked at (not raised without an index, ov
 *		   NULL).  0 if the record cannot be read.
 */
static int
cancelRange(OverInfo *ov, const char *group, artno_t *pbeg, artno_t *pend)
{
    const char *rec;
    int recLen;

    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL)
	return(0);
    *pbeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
    *pend = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    if (ov != NULL && *pend - *pbeg > ov->ov_MaxArts)
	*pbeg = *pend - ov->ov_MaxArts;
    return(1);
}

/*
 * cancelMatch() - whether the index record of artNo in ov is the article
 *		   msgid (hv its hash): the record holds artNo, its hash is
 *		   hv, and its header has msgid or cannot be read
 *		   (OverMsgIdCheck()).  The slot can be reused while the
 *		   header is read, so it is checked again after that.
 */
static int
cancelMatch(OverInfo *ov, artno_t artNo, const char *msgid, const hash_t *hv)
{
    off_t ovpos = 0;
    const OverArt *oa = GetOverArt(ov, artNo, &ovpos);

    if (!OA_ARTNOEQ(artNo, oa->oa_ArtNo) ||
	bcmp(&oa->oa_MsgHash, hv, sizeof(*hv)) != 0 ||
	OverMsgIdCheck(ov, artNo, msgid) == OMC_OTHER)
	return(0);
    oa = GetOverArt(ov, artNo, &ovpos);
    return(OA_ARTNOEQ(artNo, oa->oa_ArtNo) &&
	   bcmp(&oa->oa_MsgHash, hv, sizeof(*hv)) == 0);
}

/*
 * CancelOverInfo() - GetOverInfo() for the lookups of a cancel: an index that
 *		      is there and cannot be used counts in CancelOverErrors
 *		      (D-787).  Not one whose file name is too long: such a
 *		      group has no articles (D-334).
 */
static OverInfo *
CancelOverInfo(const char *group)
{
    OverInfo *ov = GetOverInfo(group);

    if (ov == NULL && !OvNoFile && !OverNameTooLong(group, GRPFTYPE_OVER, 0, 0))
	++CancelOverErrors;
    return(ov);
}

/*
 * CancelScanSize() - for a cancel naming group: -1 if group is not in the
 *		      active file, else the number of index records
 *		      FindCanceledMsg() would look at to search all of it
 *		      (0 when it has no index), and in *pbeg and *pend the
 *		      range of numbers that is (*pend < *pbeg when none).
 *		      With an index that cannot be used it is 0 too, with the
 *		      range from the active file.
 *		      CtlCancel() shares its lookup limit out by these
 *		      numbers and hands the range to FindCanceledMsg().
 */
artno_t
CancelScanSize(const char *group, artno_t *pbeg, artno_t *pend)
{
    int recLen;
    OverInfo *ov;
    artno_t artBeg;
    artno_t artEnd;
    artno_t n = 0;
    int errors = CancelOverErrors;

    *pbeg = 1;
    *pend = 0;
    if (KPDBReadRecord(KDBActive, group, 0, &recLen) == NULL)
	return(-1);
    if ((ov = CancelOverInfo(group)) != NULL) {
	if (cancelRange(ov, group, &artBeg, &artEnd) && artEnd >= artBeg) {
	    n = artEnd - artBeg + 1;
	    *pbeg = artBeg;
	    *pend = artEnd;
	}
	PutOverInfo(ov);
    } else if (CancelOverErrors != errors && cancelRange(NULL, group, &artBeg, &artEnd)) {
	*pbeg = artBeg;
	*pend = artEnd;
    }
    return(n);
}

/*
 * FindCanceledMsg() - Locate cancel by message-id in group, return OverInfo
 *			and article number if found.
 *
 *			Only a group in the active file is looked up
 *			(CtlCancel() counts the valid groups with
 *			CancelScanSize()).
 *
 *			An entry with the hash of msgid is the article if its
 *			header has msgid (OverMsgIdCheck()); one whose header
 *			has another Message-ID is skipped and the scan goes
 *			on (D-211).  An entry whose header cannot be read
 *			still matches by its hash: see OverMsgIdCheck().
 *			NB and NE are read under the record lock; the scan
 *			(which reads headers) runs after the unlock.
 *
 *			*pleft is the number of index records the scan may
 *			look at, from the group's highest article number
 *			down (CtlCancel() gives each group its share of the
 *			cancel's lookup limit); each record looked at counts
 *			and is taken off *pleft.  When the group has more
 *			records to look at than that, the scan stops there,
 *			*pleft is set to -1 and the message-id counts as not
 *			found in the group.
 *
 *			beg and end are the range CancelScanSize() gave
 *			when the share was set: the scan keeps within it and
 *			within the range read now, so articles that came in
 *			since (other feed processes, readerfeedforks) do not
 *			use up the share and leave the oldest records of the
 *			range unsearched.  A copy of the target stored after
 *			that is not seen by this scan, as a copy stored in a
 *			group already searched is not.
 */

OverInfo * 
FindCanceledMsg(const char *group, const char *msgid, artno_t *partNo, artno_t *pleft, artno_t beg, artno_t end)
{
    int recLen;
    OverInfo *ov;
    artno_t artBeg;
    artno_t artEnd;
    hash_t hv;

    /*
     * Don't lock the record here, meaning that we have to re-read it after
     * calling GetOverInfo (otherwise someone else can update the numeric
     * fields in the record while we are trying to process them).
     */

    *partNo = -1;

    if (KPDBReadRecord(KDBActive, group, 0, &recLen) == NULL)
	return(NULL);
    if ((ov = CancelOverInfo(group)) == NULL)
	return(NULL);
    hv = msgidhash(msgid);
    if (cancelRange(ov, group, &artBeg, &artEnd)) {
	if (artBeg < beg)
	    artBeg = beg;
	if (artEnd > end)
	    artEnd = end;
	while (artEnd >= artBeg) {
	    if (*pleft <= 0) {
		*pleft = -1;	/* its share of the lookup limit */
		break;
	    }
	    --*pleft;
	    if (cancelMatch(ov, artEnd, msgid, &hv)) {
		*partNo = artEnd;
		break;
	    }
	    --artEnd;
	}
    }
    if (*partNo == -1) {
	PutOverInfo(ov);
	ov = NULL;
    }
    return(ov);
}

/*
 * FindCanceledMsgAt() - the article artNo of group, if it is msgid, with
 *			its OverInfo; else NULL.  For a number the Xref: header
 *			of a copy already found gives (CtlCancel()): the group
 *			must be in the active file, artNo within its NB..NE
 *			(as FindCanceledMsg() would look at it), and the index
 *			record must pass the same check as in the scan
 *			(cancelMatch()).  It looks at that one record only.
 */

OverInfo *
FindCanceledMsgAt(const char *group, const char *msgid, artno_t artNo)
{
    int recLen;
    OverInfo *ov;
    artno_t artBeg;
    artno_t artEnd;
    hash_t hv;

    if (artNo < 1 || KPDBReadRecord(KDBActive, group, 0, &recLen) == NULL)
	return(NULL);
    if ((ov = CancelOverInfo(group)) == NULL)
	return(NULL);
    hv = msgidhash(msgid);
    if (cancelRange(ov, group, &artBeg, &artEnd) &&
	artNo >= artBeg && artNo <= artEnd &&
	cancelMatch(ov, artNo, msgid, &hv))
	return(ov);
    PutOverInfo(ov);
    return(NULL);
}

/*
 * OverStoreFindMessageId() - the article number of msgid in group, for a
 *		      reader command by message-id (D-193), or -1.
 *		      Like FindCanceledMsg() it reads NB
 *		      and NE under the record lock and walks the overview index
 *		      after unlocking (an article added meanwhile is simply not
 *		      found).  An entry with the hash of msgid counts only if
 *		      its header has msgid (OverMsgIdCheck()); a collision
 *		      is skipped and the scan goes on, and an entry whose
 *		      header cannot be read counts as not found (D-211).  It
 *		      looks at no more than maxScan article numbers, from
 *		      the group's highest article number down, so a reader
 *		      cannot make a reader process walk
 *		      a whole big group, or hold the record the feed side needs,
 *		      with an unknown message-id.
 */
artno_t
OverStoreFindMessageId(const char *group, const char *msgid, artno_t maxScan)
{
    const char *rec;
    int recLen;
    OverInfo *ov;
    artno_t artBeg;
    artno_t artEnd;
    artno_t found = -1;
    hash_t hv;

    if (KPDBReadRecord(KDBActive, group, 0, &recLen) == NULL)
	return(-1);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite)
	return OvSqliteFind(group, msgid, maxScan);
#endif
    if ((ov = GetOverInfo(group)) == NULL)
	return(-1);
    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL) {
	PutOverInfo(ov);
	return(-1);
    }
    artBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL, 10);
    artEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL, 10);
    KPDBUnlock(KDBActive, rec);

    if (artEnd - artBeg > ov->ov_MaxArts)
	artBeg = artEnd - ov->ov_MaxArts;
    if (maxScan > 0 && artEnd - artBeg >= maxScan)
	artBeg = artEnd - maxScan + 1;
    hv = msgidhash(msgid);
    for (; artEnd >= artBeg; --artEnd) {
	off_t ovpos = 0;
	const OverArt *oa = GetOverArt(ov, artEnd, &ovpos);

	if (OA_ARTNOEQ(artEnd, oa->oa_ArtNo) &&
	    bcmp(&oa->oa_MsgHash, &hv, sizeof(hv)) == 0 &&
	    OverMsgIdCheck(ov, artEnd, msgid) == OMC_MATCH) {
	    found = artEnd;
	    break;
	}
    }
    PutOverInfo(ov);
    return(found);
}

/*
 * CancelOverMsgId() - cancel overview by message-id given article number.
 */

int 
CancelOverArt(OverInfo *ov, artno_t artNo)
{
    int r = 0;

    if (ov != NULL) { 
	off_t ovpos = 0;
	const OverArt *oa;

	if (hflock(ov->ov_OFd, 0, XLOCK_EX) < 0) {
	    logit(LOG_ERR, "error locking overview index for %s: %s",
		ov->ov_Group, strerror(errno));
	    ++CancelOverErrors;
	    return(0);
	}
	oa = GetOverArt(ov, artNo, &ovpos);
	if (OA_ARTNOEQ(artNo, oa->oa_ArtNo)) {
	    OverArt copy = *oa;

	    copy.oa_ArtNo = -1;		/* CANCELED! */
	    if (OverWriteAt(ov->ov_OFd, &copy, sizeof(copy), ovpos) == 0)
		r = 1;
	    else {
		logit(LOG_ERR, "error canceling overview record for %s: %s",
		    ov->ov_Group, strerror(errno));
		++CancelOverErrors;
	    }
	}
	hflock(ov->ov_OFd, 0, XLOCK_UN);
    }
    return(r);
}

static void
DropOverData(OverInfo *ov, OverData **pod)
{
    OverData *od = *pod;

    *pod = od->od_Next;
    if (ov->ov_HCache == od)
	ov->ov_HCache = NULL;
    FreeOverData(od);
}

/*
 * Compression holds the data file's lock through publication and unlink.
 * Compare the name with the locked descriptor before appending.
 */
static int
LockOverDataForWrite(OverInfo *ov, artno_t artNo)
{
    artno_t artBase = artNo & ~ov->ov_DataEntryMask;
    char path[PATH_MAX];
    const char *gfname = GFName(ov->ov_Group, GRPFTYPE_DATA, artBase, 1,
			      ov->ov_Iter, &DOpts.ReaderGroupHashMethod);
    int n = snprintf(path, sizeof(path), "%s/%s", MyGroupHome, gfname);
    int attempt;

    if (n < 0 || (size_t)n >= sizeof(path)) {
	errno = ENAMETOOLONG;
	return(-1);
    }
    for (attempt = 0; attempt < 3; ++attempt) {
	OverData *od = MakeOverHFile(ov, artNo, 1);
	struct stat opened, named;
	OverData **pod;
	int fd;
	int error;

	if (od == NULL)
	    return(-1);
	fd = od->od_HFd;
	if (hflock(fd, 0, XLOCK_EX) < 0)
	    return(-1);
	if (fstat(fd, &opened) == 0 && stat(path, &named) == 0) {
	    if (opened.st_nlink != 0 && opened.st_dev == named.st_dev &&
		    opened.st_ino == named.st_ino)
		return(fd);
	    errno = ENOENT;
	}

	error = errno;
	hflock(fd, 0, XLOCK_UN);
	if (error != ENOENT) {
	    errno = error;
	    return(-1);
	}
	for (pod = &ov->ov_HData; *pod != od; pod = &(*pod)->od_Next)
	    ;
	DropOverData(ov, pod);
    }
    errno = EAGAIN;
    return(-1);
}

/*
 * Use the index lock to serialize creation and restoration when there is
 * no plain inode to lock. Do not acquire an existing data file's lock here:
 * normal appends take that lock before they update the index.
 */
static int
OpenOverDataForWrite(OverInfo *ov, const char *gfname)
{
    char path[PATH_MAX];
    int n = snprintf(path, sizeof(path), "%s/%s", MyGroupHome, gfname);
    int fd;
    int attempt;
    int error;

    if (n < 0 || (size_t)n >= sizeof(path)) {
	errno = ENAMETOOLONG;
	return(-1);
    }
    /* The group path is opened with xopen(), as OpenOverInfo() does. */
    fd = xopen(O_RDWR, 0, "%s", path);
    if (fd >= 0 || errno != ENOENT)
	return(fd);
    if (hflock(ov->ov_OFd, 0, XLOCK_EX) < 0)
	return(-1);

    for (attempt = 0; ; ++attempt) {
	int restored;

	fd = xopen(O_RDWR, 0, "%s", path);
	if (fd >= 0 || errno != ENOENT)
	    break;
	if (attempt == 3) {	/* opened once more after the third try */
	    errno = EAGAIN;
	    break;
	}
	restored = RestoreOverviewData(path);
	if (restored == 0)
	    continue;	/* resolve the newly published plain name */
	if (restored < 0) {
	    if (errno == EAGAIN)
		continue;	/* another process replaced the gzip */
	    break;
	}
	fd = xopen(O_RDWR|O_CREAT|O_EXCL, 0644, "%s", path);
	if (fd >= 0 || errno != EEXIST)
	    break;
    }
    error = errno;
    hflock(ov->ov_OFd, 0, XLOCK_UN);
    errno = error;
    return(fd);
}

OverData *
MakeOverHFile(OverInfo *ov, artno_t artNo, int create)
{
    artno_t artBase = artNo & ~ov->ov_DataEntryMask;
    OverData **pod;
    OverData *od;
    int count = 0;
    int hfd;
    int tmpfd, zfd;
    unsigned char *zmap, *tmpbuf, *zpos;
    size_t hl;
    char tmpfile[256];
    struct stat st;
    unsigned long zlen;
    z_stream z;
    int code;
    int gzTemp = 0;

    if (create)
	create = O_CREAT;

    if (ov->ov_HCache && artBase == ov->ov_HCache->od_ArtBase &&
	!ov->ov_HCache->od_GzTemp &&
	(create || OverDataCurrent(ov, ov->ov_HCache)))
	return(ov->ov_HCache);
    for (pod = &ov->ov_HData; (od = *pod) != NULL; pod = &od->od_Next) {
	if (artBase == od->od_ArtBase)
	    break;
	++count;
    }
    /*
     * The feed (create) writes to the data file, never to the temporary
     * copy of a .gz one that a read in this process left here: what it
     * appended there went with the process, while the index record
     * written for it stayed.  Since od_ArtBase is an artno_t this cache
     * holds the blocks above 2^31-1 too (D-344). A feed drops this copy
     * and restores the compressed block under its plain name before
     * appending. A reader drops the copy once that plain file appears,
     * drops it if the archive is replaced, and drops a plain file that
     * compression has unlinked.
     */
    if (od != NULL && (od->od_GzTemp ?
	    (create || !OverDataCurrent(ov, od)) :
	    (!create && !OverDataCurrent(ov, od)))) {
	DropOverData(ov, pod);
	while ((od = *pod) != NULL) {
	    pod = &od->od_Next;
	    ++count;
	}
    }
    if (od == NULL) {
	const char *gfname = GFName(ov->ov_Group, GRPFTYPE_DATA, artBase, 1,
				ov->ov_Iter, &DOpts.ReaderGroupHashMethod);

	*pod = od = zalloc(&SysMemPool, sizeof(OverData));
	od->od_GzFd = -1;
        errno = 0;
	hfd = create ? OpenOverDataForWrite(ov, gfname) :
	    xopen(O_RDWR, 0, "%s/%s", MyGroupHome, gfname);
	/*
	 * Only the feed (create) closes other groups here: a reader may still
	 * use a record of a group it released (see PutOverInfo()), and
	 * OpenOverInfo() is where that was always allowed to go.
	 */
	if (hfd < 0 && create && OvCacheReclaim(errno))
	    hfd = OpenOverDataForWrite(ov, gfname);
	/* a data file dexpireover -z compressed */
	if (hfd < 0 && ! create) {
	    zfd = xopen(O_RDONLY, 0644, "%s/%s.gz", MyGroupHome, gfname);
	    if (zfd < 0 && errno == ENOENT)
		hfd = xopen(O_RDWR, 0, "%s/%s", MyGroupHome, gfname);
	    if (zfd >= 0) {

		snprintf(tmpfile, sizeof(tmpfile), "/tmp/dr-gzover.XXXXXXXX");
		tmpfd = mkstemp(tmpfile);

		if (! (tmpfd < 0)) {
		    st.st_size = 0;
	    	    fstat(zfd, &st);

		    zmap = xmap(NULL, st.st_size, PROT_READ, MAP_SHARED, zfd, 0);
	    	    if (! zmap) {
		        logit(LOG_ERR, "Unable to xmap for gzcat %s/%s: %s",
			    MyGroupHome,
		            gfname,
		            strerror(errno)
		        );
			/* as on the other failures: the temporary file is not kept */
			hfd = -1;
			close(tmpfd);
			tmpfd = -1;
		    } else {
		        zpos = zmap + (st.st_size >= 18 ? st.st_size - 4 : 0);
		        zlen = st.st_size < 18 ? 0 :
			       (((unsigned)zpos[0] & 0xff) |
			       ((unsigned)zpos[1] & 0xff) << 8 |
			       ((unsigned)zpos[2] & 0xff) << 16 |
			       ((unsigned)zpos[3] & 0xff) << 24);

		        if (zlen == 0 || zlen > (64 * 1048576)) {
			    logit(LOG_ERR, "Bad zlen %d for gzcat %s/%s",
			        zlen,
			        MyGroupHome,
			        gfname
			    );
			    xunmap((void *)zmap, st.st_size);
			    hfd = -1;
			    close(tmpfd);
			    tmpfd = -1;
		        } else {
		            /* Inflate in memory: filling a sparse mapped file on a full
		             * temporary filesystem can kill this process with SIGBUS. */
		            tmpbuf = malloc(zlen);
		                if (!tmpbuf) {
		                logit(LOG_ERR, "Unable to allocate gztmp for %s/%s: %s",
		                    MyGroupHome, gfname, strerror(errno));
		                xunmap((void *)zmap, st.st_size);
		                hfd = -1;
		                close(tmpfd);
		                tmpfd = -1;
		            } else {
		                hl = gzHeaderLen(zmap, st.st_size);
		                bzero(&z, sizeof(z));
		                if (hl == 0) {
		                    z.msg = "bad gzip header";
		                    code = Z_DATA_ERROR;
		                } else {
		                    z.next_in = zmap + hl;
		                    z.avail_in = st.st_size - hl;
		                    z.next_out = tmpbuf;
		                    z.avail_out = zlen;
		                    inflateInit2(&z, -MAX_WBITS);
		                    code = inflate(&z, Z_FINISH);
		                    inflateEnd(&z);
		                }
		                if (code == Z_STREAM_END && z.total_out != zlen)
		                    code = Z_DATA_ERROR;
		                if (code == Z_STREAM_END &&
		                    OverWriteAt(tmpfd, tmpbuf, zlen, 0) < 0) {
		                    logit(LOG_ERR, "Unable to write gztmp for %s/%s: %s",
		                        MyGroupHome, gfname, strerror(errno));
		                    code = Z_ERRNO;
		                }
		                if (code != Z_STREAM_END) {
		                    if (code != Z_ERRNO)
		                        logit(LOG_ERR, "inflate error (%i) for gzcat %s/%s: %s",
		                            code, MyGroupHome, gfname,
		                            z.msg ? z.msg : "bad length");
		                    hfd = -1;
		                    close(tmpfd);
		                    tmpfd = -1;
		                } else {
		                    hfd = tmpfd;
		                    gzTemp = 1;
		                }
		                free(tmpbuf);
		                xunmap((void *)zmap, st.st_size);
		            }
			}
		    }

		    if (gzTemp) {
		        od->od_GzFd = zfd;
		        OvFdNote(zfd);
		    } else {
		        close(zfd);
		    }
		    if (unlink(tmpfile) < 0) {
		        logit(LOG_ERR, "Unable to remove gztmp %s: %s",
		            tmpfile,
		            strerror(errno)
		        );
		    }
		} else {
		    logit(LOG_ERR, "Unable to open/create gztmp %s: %s",
		        tmpfile,
		        strerror(errno)
		    );
		    close(zfd);
		}
	    }
	}

	if (hfd >= 0 && !gzTemp && fstat(hfd, &st) < 0) {
	    int error = errno;

	    close(hfd);
	    hfd = -1;
	    errno = error;
	}
	od->od_HFd = hfd;

	if (od->od_HFd < 0) {
	    if (create) {
		logit(LOG_ERR, "Unable to open/create %s/%s: %s",
		    MyGroupHome,
		    gfname,
		    strerror(errno)
		);
	    }
	    FreeOverData(od);
	    *pod = od = NULL;
	} else {
	    OvFdNote(od->od_HFd);
	    od->od_ArtBase = artBase;
	    od->od_GzTemp = gzTemp;
	    od->od_Dev = st.st_dev;
	    od->od_Ino = st.st_ino;
	    if (count > DOpts.ReaderThreads) {
		OverData *t = ov->ov_HData;
		ov->ov_HData = t->od_Next;
		FreeOverData(t);
	    }
	}
    }
    ov->ov_HCache = od;

    return(od);
}

/*
 * Keep the cached data only while its source still has the current name.
 * For an inflated copy, check both the plain name and the archive in case
 * a restore was followed by compression between two reads in this worker.
 */
static int
OverDataCurrent(OverInfo *ov, OverData *od)
{
    const char *gfname = GFName(ov->ov_Group, GRPFTYPE_DATA, od->od_ArtBase, 1,
			      ov->ov_Iter, &DOpts.ReaderGroupHashMethod);
    char path[PATH_MAX];
    struct stat st;
    int n = snprintf(path, sizeof(path), "%s/%s", MyGroupHome, gfname);

    if (n < 0 || (size_t)n >= sizeof(path))
	return(0);
    if (stat(path, &st) == 0)
	return(!od->od_GzTemp && st.st_dev == od->od_Dev && st.st_ino == od->od_Ino);
    if (!od->od_GzTemp)
	return(0);
    n = snprintf(path, sizeof(path), "%s/%s.gz", MyGroupHome, gfname);
    return(n >= 0 && (size_t)n < sizeof(path) && stat(path, &st) == 0 &&
	   st.st_dev == od->od_Dev && st.st_ino == od->od_Ino);
}

/*
 * PutOverInfo() - release the ref count, but do not immediately unmap or 
 *		   free the data (other routines depend on this).
 */

void
PutOverInfo(OverInfo *ov)
{
    if (ov != NULL)
	--ov->ov_Refs;
}

void
FreeOverInfo(OverInfo *ov)
{
    OverData *od;

    while ((od = ov->ov_HData) != NULL) {
	ov->ov_HData = od->od_Next;
	FreeOverData(od);
    }
    if (OverLastInfo == ov)
	OverLastInfo = NULL;
    if (ov->ov_Head)
	xunmap((void *)ov->ov_Head, ov->ov_Size);
    if (ov->ov_OFd >= 0) {
	/*
	 * remove shared lock and close
	 */
	hflock(ov->ov_OFd, 4, XLOCK_UN);
	close(ov->ov_OFd);
    }
    zfreeStr(&SysMemPool, &ov->ov_Group);

    bzero(ov, sizeof(OverInfo));
    zfree(&SysMemPool, ov, sizeof(OverInfo));
}

void
FreeOverData(OverData *od)
{
    if (OverBufData == od)
	OverBufData = NULL;
    if (od->od_HMapBase) {
	xunmap((void *)od->od_HMapBase, od->od_HMapBytes);
	od->od_HMapBase = NULL;
    }
    if (od->od_HFd >= 0) {
	close(od->od_HFd);
	od->od_HFd = -1;
    }
    if (od->od_GzFd >= 0)
	close(od->od_GzFd);
    zfree(&SysMemPool, od, sizeof(OverData));
}

int
NNTestOverview(Connection *conn)
{
    OverInfo *ov;
    int r = -1;

    if ((ov = GetOverInfo(conn->co_GroupName)) != NULL) {
	if (GetOverRecord(ov, conn->co_ArtNo, NULL, NULL, NULL, NULL, NULL) != NULL)
	    r = 0;
	PutOverInfo(ov);
    }
    return(r);
}

const char *
NNRetrieveHead(Connection *conn, int *povlen, const char **pmsgid, int *TimeRcvd, int *grpIter, artno_t *endNo)
{
    OverStorePoint point;
    const char *scan;
    int scanLen;

    *povlen = 0;
    if (pmsgid != NULL)
	*pmsgid = "<>";

    if (!OverStoreReadPoint(conn->co_GroupName, conn->co_ArtNo, &point))
	return(NULL);

    *povlen = point.headerLen;
    if (TimeRcvd != NULL)
	*TimeRcvd = point.timeRcvd;
    if (grpIter != NULL)
	*grpIter = point.groupIteration;
    if (endNo != NULL)
	*endNo = point.groupEnd;

    /*
     * Locate and extract the Message-ID.
     */

    scan = point.header;
    scanLen = point.headerLen;
    while (scanLen > 0) {
	int i;
	char ch = tolower((unsigned char)scan[0]);
	for (i = 0; i < scanLen && scan[i] != '\n'; ++i)
	    ;
	if (pmsgid != NULL && ch == 'm' &&
			strncasecmp(scan, "Message-ID:", 11) == 0) {
	    int b = 11;
	    int e;
	    char buf[MAXMSGIDLEN + 1];

	    while (b < scanLen && (scan[b] == ' ' || scan[b] == '\t'))
		++b;
	    e = b;
	    while (e < scanLen && (scan[e] != '>'))
		++e;
	    if (e < scanLen)
		++e;
	    if (e - b <= MAXMSGIDLEN) {
		bcopy(scan + b, buf, e - b);
		buf[e-b] = 0;
		*pmsgid = MsgId(buf, NULL);
	    }
	    /*
	     * Stop scanning through headers
	     */
	    break;
	}

	if (i == 1 && scan[0] == '\r') {
	    *povlen -= scanLen;
	    break;
	}
	if (i < scanLen)
	    ++i;
	scanLen -= i;
	scan += i;
    }
    if (pmsgid != NULL && strcmp(*pmsgid, "<>") == 0)
	return(NULL);
    return(point.header);
}

