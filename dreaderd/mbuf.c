
/*
 * DREADERD/MBUF.C
 *
 *	Non-blocking Queued/Buffered I/O routines.   Direct tie-in with
 *	select() descriptor bitmaps.  Embedded memory-concious buffer
 *	management.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#define DEBUG_MBUF_OFF
#define DEBUG_ZALLOC_OFF
#include "defs.h"

Prototype void MBFlush(Connection *conn, MBufHead *mh);
Prototype void MBFree(MBufHead *mh);
Prototype void MBRelease(Connection *conn);
Prototype void MBPoll(MBufHead *mh);
Prototype void MBInit(MBufHead *mh, int fd, MemPool **mpool, MemPool **bpool);
Prototype void MBWrite(MBufHead *mh, const void *data, int len);
Prototype int MZInit(Connection *conn, MBufHead *mh, int level);
Prototype void MZWrite(Connection *conn, const void *data, int len);
Prototype void MZPrintf(Connection *conn, const char *ctl, ...);
Prototype void MZFinish(Connection *conn);
Prototype void MZFree(Connection *conn);
Prototype void MBWriteDecode(MBufHead *mh, const char *data, int len);
Prototype void MBCopy(MBufHead *m1, MBufHead *m2);
Prototype void MBPrintf(MBufHead *mh, const char *ctl, ...);
Prototype void MBLogPrintf(Connection *conn, MBufHead *mh, const char *ctl, ...);
Prototype int MBRead(MBufHead *mh, void *data, int len);
Prototype int MBReadLine(MBufHead *mh, char **pptr);
Prototype char *MBNormalize(MBufHead *mh, int *plen);

void DebugData(const char *h, const void *buf, int n);

/*
 * MBFlush() - attempt to write output to descriptor, set select bits
 *	       if anything is left after we are through.
 */

void
MBFlush(Connection *conn, MBufHead *mh)
{
    MBuf *mbuf;
    ForkDesc *desc = conn->co_Desc;

#ifdef SQLITE_READER_ENABLED
    /* A local reply during overview collection is held in memory until
     * the preceding offers have committed, even if a command ends the session. */
    if (conn->co_OvBatch && mh->mh_Fd < 0)
	return;
#endif
    mh->mh_LineTail = NULL;
    mh->mh_WriteTail = NULL;

    /*
     * Try to flush mbuf's, but if a timer gets set we have a delayed-write
     * situation and must break out of the loop.
     */

    while ((mbuf = mh->mh_MBuf) != NULL && (desc == NULL || desc->d_Timer == NULL)) {
	int n = 0;

	if (mh->mh_WError == 0 && mh->mh_Fd >= 0) {
	    n = mbuf->mb_Size - mbuf->mb_Index;

	    /*
	     * figure out how much we can write based on rate limiting.
	     * For the moment just use tv_sec to calculate times.  If 
	     * rate limiting is turned on and there is an attempt to 
	     * write too much, we write what is allowed and setup a 
	     * timer to re-enable the select descriptor later when we
	     * can write more.
	     */
	    if (desc != NULL && conn->co_Auth.dr_ReaderDef != NULL &&
			conn->co_ByteCountType < DRBC_XXXX &&
			conn->co_Auth.dr_ReaderDef->rd_RateLimit[conn->co_ByteCountType]) {
		long long rl;	/* the limit times a percentage exceeds an int */
		int dt = CurTime.tv_sec - conn->co_RateTv.tv_sec;
		if (dt != 0) {
		    conn->co_RateCounter = 0;
		    conn->co_RateTv.tv_sec = CurTime.tv_sec;
		    if (conn->co_Auth.dr_ReaderDef->rd_RateLimitRangeLow) {
			conn->co_RateLimitRangeCurrentRandom = (int) random();
		    }
		}
		rl = conn->co_Auth.dr_ReaderDef->rd_RateLimit[conn->co_ByteCountType];
		if (conn->co_Auth.dr_ReaderDef->rd_RateLimitTax)
		    rl -= (long long)conn->co_Auth.dr_ReaderDef->rd_RateLimitTax *
			conn->co_Auth.dr_ConnCount;
		if (conn->co_Auth.dr_ReaderDef->rd_RateLimitRangeLow) {
		    rl *= (conn->co_Auth.dr_ReaderDef->rd_RateLimitRangeLow +
			  (conn->co_RateLimitRangeCurrentRandom %
			  (conn->co_Auth.dr_ReaderDef->rd_RateLimitRangeHigh -
			  conn->co_Auth.dr_ReaderDef->rd_RateLimitRangeLow)));
		    rl /= 100;
		}

		/*
		 * If you want to rate limit someone to less than 100cps,
		 * get a teletype.  The above logic allows an unchecked
		 * negative value for rl.  Stupid timewasting bug. JG20041228
		 */
		if (rl < 100)
		    rl = 100;

		if (n > rl - conn->co_RateCounter) {
		    /* the counter can be past a limit of another command */
		    n = (rl > conn->co_RateCounter) ? rl - conn->co_RateCounter : 0;
		    AddTimer(desc, (1000000 - CurTime.tv_usec) / 1000, TIF_WRITE);
		}
	    }

	    /*
	     * And do it
	     */

	    errno = 0;
	    n = write(mh->mh_Fd, mbuf->mb_Buf + mbuf->mb_Index, n);

	    if (n < 0) {
		if (errno == EINTR)
		    continue;	/* continue while */
		if (errno == EWOULDBLOCK || errno == EINPROGRESS)
		    break;	/* break while */
		if (errno == ENOTCONN)
		    break;	/* break while */
		mh->mh_WError = 1;
		if (desc->d_Timer)
		    DelTimer(desc->d_Timer);
	    } else {
		conn->co_RateCounter += n;
		conn->co_ClientTotalByteCount += n;
		conn->co_ClientGroupByteCount += n;
		switch(conn->co_ByteCountType) {
			case	DRBC_ARTICLE:	conn->co_Auth.dr_ByteCountArticle += n;
						break;
			case	DRBC_HEAD:	conn->co_Auth.dr_ByteCountHead += n;
						break;
			case	DRBC_BODY:	conn->co_Auth.dr_ByteCountBody += n;
						break;
			case	DRBC_LIST:	conn->co_Auth.dr_ByteCountList += n;
						break;
			case	DRBC_XOVER:	conn->co_Auth.dr_ByteCountXover += n;
						break;
			case	DRBC_XHDR:	conn->co_Auth.dr_ByteCountXhdr += n;
						break;
			case	DRBC_XZVER:	conn->co_Auth.dr_ByteCountXover += n;
						break;
			case	DRBC_NONE:	conn->co_Auth.dr_ByteCountOther += n;
						break;
	        }
		if (n > 0)
		    conn->co_LastActiveTime = CurTime.tv_sec;
	    }
	}

	if (mh->mh_WError)
	    n = mbuf->mb_Size - mbuf->mb_Index;

	if (DebugOpt > 1) {
	    DebugData(">>", mbuf->mb_Buf + mbuf->mb_Index, n);
	}

	mbuf->mb_Index += n;
	mh->mh_Bytes -= n;
	if (mbuf->mb_Index == mbuf->mb_Size) {
	    mh->mh_MBuf = mbuf->mb_Next;
	    if (mbuf->mb_Buf)
		zfree(mh->mh_BufPool, mbuf->mb_Buf, mbuf->mb_Max);
	    zfree(mh->mh_MemPool, mbuf, sizeof(MBuf));
	}
    }

    /*
     * readerinitialtimeout: the time for the first command starts when the
     * greeting has gone out (co_InitialDeadline -1, set before it was
     * queued; see HandleReaderMsg())
     */
    if (conn->co_InitialDeadline < 0 && mh == &conn->co_TMBuf &&
	    mh->mh_MBuf == NULL)
	conn->co_InitialDeadline = MonoMs() + DOpts.ReaderInitialTimeout * 1000.0;

    if (mh->mh_Fd >= 0) {
	if (mh->mh_WError || mh->mh_MBuf == NULL || (desc && desc->d_Timer))
	    FD_CLR(mh->mh_Fd, &WFds); 
	else
	    FD_SET(mh->mh_Fd, &WFds); 
    }
}

void
MBFree(MBufHead *mh)
{
    MBuf *mbuf;

    while ((mbuf = mh->mh_MBuf) != NULL) {
	mh->mh_MBuf = mbuf->mb_Next;
	if (mbuf->mb_Buf)
	    zfree(mh->mh_BufPool, mbuf->mb_Buf, mbuf->mb_Max);
	zfree(mh->mh_MemPool, mbuf, sizeof(MBuf));
    }
    mh->mh_LineTail = NULL;
    mh->mh_LineBytes = 0;
    mh->mh_WriteTail = NULL;
    mh->mh_Bytes = 0;
    mh->mh_TotalBytes = 0.0;
    mh->mh_Wait = 0;
    mh->mh_REof = 0;
    mh->mh_WEof = 0;
    mh->mh_RError = 0;
    mh->mh_WError = 0;
}

/*
 * MBRelease() - give the buffer memory of a connection back if nothing is
 *		 buffered.  The pool of its buffers never gets smaller, so
 *		 after a line or an article of many megabytes a connection
 *		 that stays open for days would keep that much.  Up to
 *		 MBUF_KEEP bytes stay: mapping them again for each article of a
 *		 usual size costs time.  The last line of MBReadLine() is not
 *		 valid any more.  The copies of large header lines go back also
 *		 while something is buffered: they have a pool of their own.
 */

#define MBUF_KEEP	(1024 * 1024)

void
MBRelease(Connection *conn)
{
    MemPool *mp;
    int kept = 0;

    trimPool(&conn->co_MemPool);
    if (conn->co_RMBuf.mh_Bytes != 0 || conn->co_TMBuf.mh_MBuf != NULL ||
	conn->co_ArtBuf.mh_MBuf != NULL ||
	conn->co_RMBuf.mh_REof)		/* MBFree() clears it: the session ends */
	return;
    for (mp = conn->co_BufPool; mp != NULL && kept <= MBUF_KEEP; mp = mp->mp_Next)
	kept += mp->mp_Size;
    if (kept > MBUF_KEEP) {
	MBFree(&conn->co_RMBuf);
	freePool(&conn->co_BufPool);
    }
}

/*
 * MBInit() initialize an MBuf header.  MBuf's are allocated on the
 * fly as needed.
 */

void
MBInit(MBufHead *mh, int fd, MemPool **mpool, MemPool **bpool)
{
    bzero(mh, sizeof(MBufHead));
    mh->mh_MemPool = mpool;
    mh->mh_BufPool = bpool;
    mh->mh_Fd = fd;
}

void
MBWrite(MBufHead *mh, const void *data, int len)
{
    /*
     * Goes on from mbuf to mbuf, and the next call goes on from the last
     * one (mh_WriteTail): an article can take thousands of them, and
     * looking for the last one from the head for each line of it would
     * take a time that grows with the square of its length.
     */
    MBuf **pmbuf = mh->mh_WriteTail ? &mh->mh_WriteTail : &mh->mh_MBuf;

    /*
     * If nothing is queued, attempt to write the data buffer
     * directly to the descriptor
     */

    if (mh->mh_Fd >= 0)
	FD_CLR(mh->mh_Fd, &WFds);
    mh->mh_LineTail = NULL;

    /*
     * Queue the remainder and set WFds for the descriptor
     */

    while (len) {
	MBuf *mbuf;
	int n;

	while ((mbuf = *pmbuf) != NULL && 
	       (mbuf->mb_Size == mbuf->mb_Max || mbuf->mb_Next != NULL)
	) {
	    pmbuf = &mbuf->mb_Next;
	}
	if (mbuf == NULL) {
	    *pmbuf = mbuf = zalloc(mh->mh_MemPool, sizeof(MBuf));
	    mbuf->mb_Buf = nzalloc(mh->mh_BufPool, MBUF_SIZE);
	    mbuf->mb_Max = MBUF_SIZE;
	}
	n = mbuf->mb_Max - mbuf->mb_Size;
	if (n > len)
	    n = len;
	bcopy(data, mbuf->mb_Buf + mbuf->mb_Size, n);
	mh->mh_WriteTail = mbuf;
	mbuf->mb_Size += n;
	mh->mh_Bytes += n;
	mh->mh_TotalBytes += n;
	len -= n;
	data = (char *)data + n;
    }
    if (mh->mh_Fd >= 0)
	FD_SET(mh->mh_Fd, &WFds); 
}

int
MZInit(Connection *conn, MBufHead *mh, int level)
{
    z_streamp ZStream;
    int r;

    MZFree(conn);		/* a reply before that did not end */
    conn->co_TMZBufP = mh;
    if (! ((ZStream = zalloc(&SysMemPool, sizeof(z_stream))))) {
	logit(LOG_CRIT, "MZInit: unable to zalloc z_stream");
	return(-1);
    }
    bzero((void *)ZStream, sizeof(z_stream));

    conn->co_ZStream = ZStream;

    if (level == 0) {
	level = 1;
    }

    r = deflateInit(conn->co_ZStream, level);

    if (r != Z_OK) {
	logit(LOG_CRIT, "MZInit: unable to deflateInit %d", r);
	return(-1);
    }

    return(0);
}

int
MZWriteIt(Connection *conn, const void *data, int len, int flush)
{
    static char compoutbuf[65536];
    int r, got;

    conn->co_ZStream->avail_in = len;
    conn->co_ZStream->next_in = (Bytef *)data;

    /* a full buffer: deflate() can have more, also of the pieces before (D-600) */
    do {
	conn->co_ZStream->avail_out = sizeof(compoutbuf);
	conn->co_ZStream->next_out = (Bytef *)compoutbuf;

	r = deflate(conn->co_ZStream, flush);

	if (r == Z_STREAM_ERROR) {
	    logit(LOG_CRIT, "MZWrite: unable to deflate %d", r);
	    return(-1);
	}
	got = sizeof(compoutbuf) - conn->co_ZStream->avail_out;
	if (got)
	    MBWrite(conn->co_TMZBufP, compoutbuf, got);
    } while (conn->co_ZStream->avail_out == 0);
    return(r);
}

void
MZWrite(Connection *conn, const void *data, int len)
{
    MZWriteIt(conn, data, len, 0);
}

void
MZPrintf(Connection *conn, const char *ctl, ...)
{
    va_list va;
    char buf[1024];

    va_start(va, ctl);
    vsnprintf(buf, sizeof(buf), ctl, va);
    va_end(va);
    MZWrite(conn, buf, strlen(buf));
}

void
MZFinish(Connection *conn)
{
    int r;

    MZWriteIt(conn, "", 0, Z_FINISH);
    if (((r = deflateEnd(conn->co_ZStream))) != Z_OK) {
	logit(LOG_CRIT, "MZFinish: unable to deflateEnd %d", r);
    } else {
        logit(LOG_NOTICE, "MZFinish: %lu bytes compressed to %lu", conn->co_ZStream->total_in, conn->co_ZStream->total_out);
    }
    zfree(&SysMemPool, conn->co_ZStream, sizeof(z_stream));
    conn->co_ZStream = NULL;
    conn->co_TMZBufP = NULL;
}

/*
 * MZFree() - free the deflate state of an XZVER reply that MZFinish() did not
 *	      end (the connection was closed in the middle of the list, D-253).
 */

void
MZFree(Connection *conn)
{
    if (conn->co_ZStream != NULL) {
	deflateEnd(conn->co_ZStream);
	zfree(&SysMemPool, conn->co_ZStream, sizeof(z_stream));
	conn->co_ZStream = NULL;
    }
}

/*
 * MBWriteDecode() - write buffer out but decode % escapes while
 *		     doing it.
 */

void
MBWriteDecode(MBufHead *mh, const char *data, int len)
{
    /*
     * If nothing is queued, attempt to write the data buffer
     * directly to the descriptor
     */

    if (mh->mh_Fd >= 0)
	FD_CLR(mh->mh_Fd, &WFds);
    mh->mh_LineTail = NULL;

    /*
     * Queue the remainder and set WFds for the descriptor
     */

    while (len) {
	MBuf **pmbuf = &mh->mh_MBuf;
	MBuf *mbuf;

	while ((mbuf = *pmbuf) != NULL && 
	       (mbuf->mb_Size == mbuf->mb_Max || mbuf->mb_Next != NULL)
	) {
	    pmbuf = &mbuf->mb_Next;
	}
	if (mbuf == NULL) {
	    *pmbuf = mbuf = zalloc(mh->mh_MemPool, sizeof(MBuf));
	    mbuf->mb_Buf = nzalloc(mh->mh_BufPool, MBUF_SIZE);
	    mbuf->mb_Max = MBUF_SIZE;
	}
	while (len && mbuf->mb_Size < mbuf->mb_Max) {
	    if (*data == '%' && len >= 3) {
		char s[3];
		s[0] = data[1];
		s[1] = data[2];
		s[2] = 0;
		mbuf->mb_Buf[mbuf->mb_Size] = strtol(s, NULL, 16);
		data += 3;
		len -= 3;
	    } else {
		mbuf->mb_Buf[mbuf->mb_Size] = *data;
		++data;
		--len;
	    }
	    ++mbuf->mb_Size;
	    ++mh->mh_Bytes;
	    ++mh->mh_TotalBytes;
	}
    }
    if (mh->mh_Fd >= 0)
	FD_SET(mh->mh_Fd, &WFds); 
}

void 
MBCopy(MBufHead *m1, MBufHead *m2)
{
    MBuf *mbuf;
    MBuf **pmbuf;

    if (m1->mh_MemPool != m2->mh_MemPool ||
	m1->mh_BufPool != m2->mh_BufPool
    ) {
	logit(LOG_CRIT, "MBCopy: illegal mbuf copy %08lx/%08lx %08lx/%08lx",
	    (long)m1->mh_MemPool,
	    (long)m2->mh_MemPool,
	    (long)m1->mh_BufPool,
	    (long)m2->mh_BufPool
	);
	exit(1);
    }
    m1->mh_LineTail = NULL;
    m2->mh_LineTail = NULL;
    m1->mh_WriteTail = NULL;

    for (pmbuf = &m2->mh_MBuf; (mbuf = *pmbuf) != NULL; pmbuf = &mbuf->mb_Next)
	;
    *pmbuf = m1->mh_MBuf;
    m1->mh_MBuf = NULL;
    m2->mh_Bytes += m1->mh_Bytes;
    m2->mh_TotalBytes += m1->mh_TotalBytes;
    m1->mh_Bytes = 0;
    m1->mh_TotalBytes = 0.0;
    if (m2->mh_Fd >= 0)
	FD_SET(m2->mh_Fd, &WFds); 
}

void
MBPrintf(MBufHead *mh, const char *ctl, ...)
{
    va_list va;
    char buf[1024];

    va_start(va, ctl);
    vsnprintf(buf, sizeof(buf), ctl, va);
    va_end(va);
    MBWrite(mh, buf, strlen(buf));
}

void
MBLogPrintf(Connection *conn, MBufHead *mh, const char *ctl, ...)
{
    va_list va;
    char buf[1024];
    char *ptr;

    va_start(va, ctl);
    vsnprintf(buf, sizeof(buf), ctl, va);
    va_end(va);
    MBWrite(mh, buf, strlen(buf));

    if ((ptr = strrchr(buf, '\n'))) {
	*ptr = '\0';
    }
    if ((ptr = strrchr(buf, '\r'))) {
	*ptr = '\0';
    }
    LogCmd(conn, '>', buf);
}

/*
 * MBRead() - read up to N bytes.  Return -1 on EOF, 0 if no
 *	      data is available at all.  If less then requested
 *	      amount of data is returned, RFds for the descriptor
 *	      will be set, else it will be cleared.
 */

int
MBRead(MBufHead *mh, void *data, int len)
{
    int r = 0;

    if (mh->mh_Fd >= 0)
	FD_CLR(mh->mh_Fd, &RFds);
    mh->mh_LineTail = NULL;
    mh->mh_WriteTail = NULL;

    while (len) {
	MBuf *mbuf;

	if ((mbuf = mh->mh_MBuf) != NULL) {
	    int n = mbuf->mb_Size - mbuf->mb_Index;
	    if (n > len)
		n = len;
	    bcopy(mbuf->mb_Buf + mbuf->mb_Index, data, n);
	    data = (char *)data + n;
	    len -= n;
	    mh->mh_Bytes -= n;
	    mbuf->mb_Index += n;
	    if (mbuf->mb_NLScan < mbuf->mb_Index)
		mbuf->mb_NLScan = mbuf->mb_Index;
	    r += n;
	    if (mbuf->mb_Index == mbuf->mb_Size) {
		mh->mh_MBuf = mbuf->mb_Next;
		if (mbuf->mb_Buf)
		    zfree(mh->mh_BufPool, mbuf->mb_Buf, mbuf->mb_Max);
		zfree(mh->mh_MemPool, mbuf, sizeof(MBuf));
	    }
	} else {
	    int n = 0;

	    errno = 0;
	    if (mh->mh_Fd < 0)
		mh->mh_REof = 1;
	    if (mh->mh_REof == 0)
		n = read(mh->mh_Fd, data, len);
	    if (n < 0) {
		if (errno == EINTR)
		    continue;
		if (errno == EWOULDBLOCK || 
		    errno == EINPROGRESS || 
		    errno == EAGAIN
		) {
		    FD_SET(mh->mh_Fd, &RFds);
		    break;	/* break while */
		}
		if (errno == ENOTCONN) {
		    FD_SET(mh->mh_Fd, &RFds);
		    break;	/* break while */
		}
	    }
	    if (n == 0) {
		mh->mh_REof = 1;
		break;
	    }
	    if (DebugOpt > 1) {
		DebugData("<<", data, n);
	    }
	    data = (char *)data + n;
	    len -= n;
	    r += n;
	}
    }
    if (r == 0 && mh->mh_REof)
	r = -1;
    return(r);
}

/*
 * mbScanNL() - look for a newline in the part of mbuf not scanned yet.
 *		Set mb_NLScan just past the first one and return 1, or
 *		set it to mb_Size and return 0.
 */

static int
mbScanNL(MBuf *mbuf)
{
    int i = mbuf->mb_NLScan;
    char *nl;

    if (i < mbuf->mb_Index)
	i = mbuf->mb_Index;
    if (i < mbuf->mb_Size &&
	(nl = memchr(mbuf->mb_Buf + i, '\n', mbuf->mb_Size - i)) != NULL
    ) {
	mbuf->mb_NLScan = nl + 1 - mbuf->mb_Buf;
	return(1);
    }
    mbuf->mb_NLScan = mbuf->mb_Size;
    return(0);
}

/*
 * MBReadLine() - read one line and return the length of the
 *		  line.  Return -1 on EOF, 0 if no line is yet
 *		  available.  If a line cannot be returned,
 *		  RFds for the descriptor will be set, else
 *		  it will be cleared.
 *
 *		  The length of the line returned includes the
 *		  newline, but the newline is replaced with a \0.
 *		  (the caller can set it back to \n).  However,
 *		  if we hit EOF and the last character is not a 
 *		  newline, we add a \0 terminator but do NOT
 *		  include it in the length.  If the caller is adding
 *		  newlines back in, it must check for this condition.
 *
 *		  A line longer than mh_MaxLine is never returned.  If
 *		  mh_SkipLong is 0 we report EOF with mh_RError set.  If
 *		  it is 1 we drop the line, set mh_LongLine and return an
 *		  empty line (length 1); the rest of the line, if not yet
 *		  received, is dropped as it arrives (mh_Skip).  Once the
 *		  line is dropped up to its newline, which can be after
 *		  the return, mh_LongCR tells whether it ended with CR LF.
 *
 *		  An unfinished line is kept in as few mbufs as it needs:
 *		  each read() goes into the free space of the last mbuf,
 *		  and a new mbuf is added only when that one is full.  So
 *		  a line that arrives a few bytes per read() takes about
 *		  its own length in buffers, not an mbuf per read().  When
 *		  a call returns without a line, mh_LineTail and
 *		  mh_LineBytes keep where the scan for the newline stopped,
 *		  and the next call scans only the bytes that are new.
 */

int
MBReadLine(MBufHead *mh, char **pptr)
{
    int r = 0;		/* bytes of the line up to mb_NLScan of mbuf */
    int pend = 0;	/* of those, the bytes in the mbufs before mbuf */
    int haveit = 0;
    int nonl = 0;
    MBuf *mbuf = NULL;

    if (mh->mh_Fd >= 0)
	FD_CLR(mh->mh_Fd, &RFds);
    mh->mh_WriteTail = NULL;

    /*
     * Look for the newline in what is buffered.  If the last call
     * returned without a line, mh_LineTail is the last mbuf, and the
     * mbufs before it hold mh_LineBytes bytes of this line and no
     * newline: only mh_LineTail needs a look.  Else walk the list from
     * its head, and free the mbufs that the lines returned before left
     * empty.  Either way mbuf is then the mbuf with the newline or, if
     * there is none, the last mbuf (NULL if the list is empty).
     */

    if ((mbuf = mh->mh_LineTail) != NULL) {
	pend = mh->mh_LineBytes;
	haveit = mbScanNL(mbuf);
    } else {
	MBuf **pmbuf = &mh->mh_MBuf;
	MBuf *scan;

	while ((scan = *pmbuf) != NULL) {
	    haveit = mbScanNL(scan);
	    if (scan->mb_Index == scan->mb_Size) {
		*pmbuf = scan->mb_Next;
		if (scan->mb_Buf)
		    zfree(mh->mh_BufPool, scan->mb_Buf, scan->mb_Max);
		zfree(mh->mh_MemPool, scan, sizeof(MBuf));
		continue;
	    }
	    if (mbuf != NULL)
		pend += mbuf->mb_NLScan - mbuf->mb_Index;
	    mbuf = scan;
	    if (haveit)
		break;
	    pmbuf = &scan->mb_Next;
	}
    }
    mh->mh_LineTail = NULL;

    for (;;) {
	int n;

	r = pend;
	if (mbuf != NULL)
	    r += mbuf->mb_NLScan - mbuf->mb_Index;

	/*
	 * stop reading as soon as the line is too long, see below
	 */
	if (haveit || (mh->mh_MaxLine > 0 && r > mh->mh_MaxLine))
	    break;

	/*
	 * No newline yet: read more, into the free space of the last
	 * mbuf, or into a new mbuf when that one is full.  We have to
	 * add the new mbuf even if we are at REof or we will not be able
	 * to append the \0 if the last line is unterminated.
	 */
	if (mbuf == NULL || mbuf->mb_Size == mbuf->mb_Max) {
	    MBuf *nmbuf = zalloc(mh->mh_MemPool, sizeof(MBuf));

	    nmbuf->mb_Buf = nzalloc(mh->mh_BufPool, MBUF_SIZE);
	    nmbuf->mb_Max = MBUF_SIZE;
	    if (mbuf != NULL) {
		pend = r;
		mbuf->mb_Next = nmbuf;
	    } else {
		mh->mh_MBuf = nmbuf;
	    }
	    mbuf = nmbuf;
	}

	/*
	 * attempt to read.
	 */

	if (mh->mh_Fd < 0)
	    mh->mh_REof = 1;
	if (mh->mh_REof) {
	    if (mh->mh_Bytes) {
		nonl = 1;
		haveit = 1;
	    }
	    break;
	}
	errno = 0;
	n = read(
	    mh->mh_Fd,
	    mbuf->mb_Buf + mbuf->mb_Size,
	    mbuf->mb_Max - mbuf->mb_Size
	);
	if (n < 0) {
	    if (errno == EINTR)
		continue;
	    if (errno == EWOULDBLOCK ||
		errno == EINPROGRESS ||
		errno == EAGAIN
	    ) {
		FD_SET(mh->mh_Fd, &RFds);
		break;	/* break for */
	    }
	    if (errno == ENOTCONN) {
		FD_SET(mh->mh_Fd, &RFds);
		break;	/* break for */
	    }
	    /*
	     * Any other error (ECONNRESET, ...) is treated as EOF; keep
	     * which one, so the owner can tell a reset from a plain
	     * close (the reader logs it with the client's address).
	     */
	    mh->mh_RErrno = errno;
	    n = 0;
	}
	if (n == 0) {
	    mh->mh_REof = 1;
	    /*
	     * leave mb_NLScan == mb_Size.  if mh->mh_Bytes != 0,
	     * the last line at EOF was not newline-terminated.
	     * we set haveit (and later on do not try to replace
	     * the last valid character in the line with \0 because
	     * it will not be a newline).
	     */
	    if (mh->mh_Bytes) {
		haveit = 1;
		nonl = 1;
	    }
	    break;
	}
	if (mh->mh_Skip) {
	    /*
	     * end of a long line not yet reached, drop the data
	     * unless it holds the newline.  The rest is kept.
	     * mh_LongCR follows the last byte dropped, so a CR and
	     * its LF in two reads still count as CR LF.
	     */
	    char *p = mbuf->mb_Buf + mbuf->mb_Size;
	    char *nl = memchr(p, '\n', n);

	    mh->mh_TotalBytes += n;
	    if (nl == NULL) {
		mh->mh_LongCR = (p[n - 1] == '\r');
		continue;
	    }
	    if (nl > p)
		mh->mh_LongCR = (nl[-1] == '\r');
	    mh->mh_Skip = 0;
	    n -= nl + 1 - p;
	    mbuf->mb_Size = mbuf->mb_Index = mbuf->mb_NLScan =
				nl + 1 - mbuf->mb_Buf;
	} else {
	    if (DebugOpt > 1) {
		DebugData("<<", mbuf->mb_Buf + mbuf->mb_Size, n);
	    }
	    mh->mh_TotalBytes += n;
	}
	mh->mh_Bytes += n;
	mbuf->mb_Size += n;
	haveit = mbScanNL(mbuf);
    }

    /*
     * A line longer than mh_MaxLine (newline included) is not returned.
     * The data is dropped and the descriptor reported as at EOF, so the
     * caller closes the connection instead of buffering without end.
     */

    if (mh->mh_MaxLine > 0 && r > mh->mh_MaxLine) {
	MBuf *scan;

	logit(LOG_INFO, "MBReadLine line longer than %d bytes", mh->mh_MaxLine);
	*pptr = "";
	if (mh->mh_SkipLong == 0) {
	    MBFree(mh);
	    mh->mh_REof = 1;
	    mh->mh_RError = 1;
	    return(-1);
	}

	/*
	 * Drop the line but keep the connection.  If the newline is in
	 * mbuf, keep what follows it, else skip up to the next newline.
	 * mh_LongCR: the last byte of the line before its newline is a
	 * CR, or so far, when the newline is still to come (mh_Skip).
	 */

	{
	    char last = 0;

	    for (scan = mh->mh_MBuf; scan != NULL; scan = scan->mb_Next) {
		int end = (haveit && scan == mbuf) ?
			    scan->mb_NLScan - 1 : scan->mb_Size;

		if (end > scan->mb_Index)
		    last = scan->mb_Buf[end - 1];
		if (haveit && scan == mbuf)
		    break;
	    }
	    mh->mh_LongCR = (last == '\r');
	}

	while ((scan = mh->mh_MBuf) != NULL && (!haveit || scan != mbuf)) {
	    mh->mh_MBuf = scan->mb_Next;
	    if (scan->mb_Buf)
		zfree(mh->mh_BufPool, scan->mb_Buf, scan->mb_Max);
	    zfree(mh->mh_MemPool, scan, sizeof(MBuf));
	}
	if (haveit)
	    mbuf->mb_Index = mbuf->mb_NLScan;
	else
	    mh->mh_Skip = 1;
	mh->mh_Bytes -= r;
	mh->mh_LongLine = 1;
	return(1);
    }

    /*
     * If we have a full line, we need to (re)construct it and replace the
     * newline with a \0.  Reconstruction is required if the line runs across
     * multiple MBuf's.
     *
     * The reconstructed buffer is marked as already having been read, but
     * remains valid until the next MBRead() or MBReadLine() call.
     */

    if (DebugOpt > 2)
	logit(LOG_CRIT, "haveit %d %08lx %08lx (%d,%d)", haveit, (long)mbuf,(long)mh->mh_MBuf, r, nonl);

    if (haveit) {
	/*
	 * buffer crosses boundry, replace with new combined buffer
	 */
	if (mbuf != mh->mh_MBuf) {
	    MBuf *nmbuf = zalloc(mh->mh_MemPool, sizeof(MBuf));
	    MBuf *scan;
	    int n = 0;
	    int max = r + nonl;		/* 'fake' \0 terminator if no newline */

	    /*
	     * A large buffer has a pool of its own, kept for the next line.
	     * Sizes that are a power of two let a line that is a little
	     * longer than those before it use one of them again, too.
	     */
	    if (max > 64 * 1024 && max <= 1 << 30) {
		int size;

		for (size = 64 * 1024; size < max; size <<= 1)
		    ;
		max = size;
	    }
	    nmbuf->mb_Buf = nzalloc(mh->mh_BufPool, max);
	    nmbuf->mb_Max = max;
	    nmbuf->mb_Size = r;		/* actual size	*/
	    nmbuf->mb_NLScan = r;	/* mark as scanned */

	    while ((scan = mh->mh_MBuf) != NULL) {
		mh->mh_MBuf = scan->mb_Next;
		scan->mb_Next = (void*)-1;	/* catch fault */

		bcopy(
		    scan->mb_Buf + scan->mb_Index, 
		    nmbuf->mb_Buf + n,
		    scan->mb_NLScan - scan->mb_Index
		);
		n += scan->mb_NLScan - scan->mb_Index;
		scan->mb_Index = scan->mb_NLScan;
		if (scan == mbuf) {
		    scan->mb_Next = mh->mh_MBuf;
		    mh->mh_MBuf = scan;
		    break;
		}
		if (scan->mb_Buf)
		    zfree(mh->mh_BufPool, scan->mb_Buf, scan->mb_Max);
		zfree(mh->mh_MemPool, scan, sizeof(MBuf));
	    }
	    if (n != r) {
		if (DebugOpt)
		    logit(LOG_CRIT, "MBReadLine corrupt MBuf list: %d/%d nonl=%d", n, r, nonl);
		exit(1);
	    }
	    nmbuf->mb_Next = mh->mh_MBuf;
	    mh->mh_MBuf = nmbuf;
	    mbuf = nmbuf;
	}

	/*
	 * nonl: mbuf has room for the \0, since a full last mbuf gets a
	 * new one after it before the EOF test above.
	 */
	if (nonl)
	    mbuf->mb_Buf[mbuf->mb_NLScan] = 0;	/* do not replace last char */
	else
	    mbuf->mb_Buf[mbuf->mb_NLScan-1] = 0;/* replace nl	*/
	mh->mh_NoNL = nonl;	/* the caller may need to know which */
	*pptr = mbuf->mb_Buf + mbuf->mb_Index;
	mh->mh_Bytes -= r;
	mbuf->mb_Index = mbuf->mb_NLScan;
	if (DebugOpt > 2)
	    logit(LOG_CRIT, "haveit ok r = %d bytes %d", r, mh->mh_Bytes);
    } else {
	r = 0;
	*pptr = "";

	/*
	 * No line yet: mbuf is the last mbuf, all of it scanned, and
	 * the mbufs before it hold pend bytes of the line.  The next
	 * call starts there.
	 */
	if (mbuf != NULL) {
	    mh->mh_LineTail = mbuf;
	    mh->mh_LineBytes = pend;
	}
    }

    if (r == 0 && mh->mh_REof)
	r = -1;

    return(r);
}

/*
 * MBNormalize() - Put all data into a single mbuf and zero-terminate.  The
 *		   zero termination is not included in the length of the mbuf.
 *		   The size of the mbuf is returned.
 *
 *		   "" is returned if the mbuf is empty
 */

char *
MBNormalize(MBufHead *mh, int *plen)
{
    MBuf *mbuf;
    MBuf *scan;
    int bytes = 0;

    mh->mh_LineTail = NULL;
    mh->mh_WriteTail = NULL;
    for (scan = mh->mh_MBuf; scan; scan = scan->mb_Next) {
	bytes += scan->mb_Size - scan->mb_Index;
    }
    *plen = bytes;

    /*
     * degenerate case: one mbuf, and zero terminator fits
     */
    if ((scan = mh->mh_MBuf) == NULL ||
	(scan->mb_Next == NULL && scan->mb_Size < scan->mb_Max)
    ) {
	if (scan) {
	    scan->mb_Buf[scan->mb_Size] = 0;
	    return(scan->mb_Buf + scan->mb_Index);
	} else {
	    return("");
	}
    }

    /*
     *
     */

    mbuf = zalloc(mh->mh_MemPool, sizeof(MBuf));
    mbuf->mb_Buf = nzalloc(mh->mh_BufPool, bytes + 1);
    mbuf->mb_Max = bytes + 1;
    mbuf->mb_Size = bytes;
    mbuf->mb_Buf[bytes] = 0;

    bytes = 0;

    while ((scan = mh->mh_MBuf) != NULL) {
	mh->mh_MBuf = scan->mb_Next;
	bcopy(
	    scan->mb_Buf + scan->mb_Index, 
	    mbuf->mb_Buf + bytes,
	    scan->mb_Size - scan->mb_Index
	);
	bytes += scan->mb_Size - scan->mb_Index;
	if (scan->mb_Buf)
	    zfree(mh->mh_BufPool, scan->mb_Buf, scan->mb_Max);
	zfree(mh->mh_MemPool, scan, sizeof(MBuf));
    }
    mh->mh_MBuf = mbuf;
    return(mbuf->mb_Buf);
}

void
DebugData(const char *h, const void *buf, int n)
{
    int i;
    int nl = 0;

    printf("%s ", h);
    for (i = 0; i < n; ++i) {
	int c = ((unsigned char *)buf)[i];
	if (nl) {
	   printf("\n%s ", h);
	   nl = 0;
	}
	if (isprint(c))
	    printf("%c", c);
	else
	    printf("<%02x>", c);
	if (c == '\n')
	   nl = 1;
    }
    printf("\n");
    fflush(stdout);
}


