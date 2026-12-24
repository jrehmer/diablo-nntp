
/*
 * OpenCache()
 *
 *	return +1	if a valid cache file was found, set *pcfd, *psize
 *	return 0	if a valid cache file was not found or if an
 *			empty file is found (uncacheable article)
 *
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 *
 */

#include "defs.h"
#include <stdint.h>

Prototype int OpenCache(const char *msgid, int *pcfd, int *psize);
Prototype int CacheMsgIdMatches(const char *map, int size, const char *msgid);
Prototype void CreateCache(Connection *conn);
Prototype void AbortCache(int fd, const char *msgid, int closefd);
Prototype void CommitCache(Connection *conn, int closefd);
Prototype void DumpArticleFromCache(Connection *conn, const char *map, int size, int grpIter, artno_t endNo);

Prototype void OpenCacheHits(void);

struct CacheHitEntry* FindCacheHitEntry(struct CacheHash_t *ch);
struct CacheHitEntry* CreateCacheHitEntry(struct CacheHash_t *ch, artno_t endNo);
struct CacheHitEntry* UpdateCacheHits(char *groupName, int grpIter, artno_t endNo, int cachehit);

int XPageMask=0;
int CacheHitsFD=-1;
char *CacheHits=NULL;
uint32 CacheHitsEnd=0;

/*
 * The cache .tmp files this reader process is writing.  The fcntl lock
 * CreateCache takes on a .tmp file belongs to the process, so a second
 * fetch of the same article in this process would get it again and
 * write into (and truncate) the file under the first one; and a close()
 * of a second descriptor of the file would drop the first one's lock.
 * CreateCache therefore leaves alone an article this process is already
 * caching, before it opens the file.
 */
typedef struct CacheWriter {
    struct CacheWriter *cw_Next;
    hash_t	cw_Hv;
    int		cw_Fd;
} CacheWriter;

static CacheWriter *CacheWriters;

static int
cacheWriterBusy(hash_t hv)
{
    CacheWriter *cw;

    for (cw = CacheWriters; cw; cw = cw->cw_Next) {
	if (cw->cw_Hv.h1 == hv.h1 && cw->cw_Hv.h2 == hv.h2)
	    return(1);
    }
    return(0);
}

static int
cacheWriterAdd(hash_t hv, int fd)
{
    CacheWriter *cw = malloc(sizeof(CacheWriter));

    if (cw == NULL)
	return(-1);
    cw->cw_Hv = hv;
    cw->cw_Fd = fd;
    cw->cw_Next = CacheWriters;
    CacheWriters = cw;
    return(0);
}

static void
cacheWriterDel(int fd)
{
    CacheWriter **pcw;
    CacheWriter *cw;

    for (pcw = &CacheWriters; (cw = *pcw) != NULL; pcw = &cw->cw_Next) {
	if (cw->cw_Fd == fd) {
	    *pcw = cw->cw_Next;
	    free(cw);
	    return;
	}
    }
}

/* Write the complete scoreboard range, including after EINTR/short writes.
 * Explicit offsets avoid disturbing other users of CacheHitsFD's file offset.
 */
static int
CacheHitsWriteAt(int fd, const void *data, size_t len, off_t offset)
{
    const char *ptr = data;

    while (len != 0) {
        ssize_t n = pwrite(fd, ptr, len, offset);

        if (n < 0 && errno == EINTR)
            continue;
        if (n <= 0) {
            if (n == 0)
                errno = EIO;
            return -1;
        }
        ptr += n;
        offset += n;
        len -= n;
    }
    return 0;
}

static int
CacheHitsZeroRange(int fd, uint32 first, uint32 end)
{
    char zeros[512];

    bzero(zeros, sizeof(zeros));
    while (first < end) {
        size_t len = end - first;

        if (len > sizeof(zeros))
            len = sizeof(zeros);
        if (CacheHitsWriteAt(fd, zeros, len, first) < 0)
            return -1;
        first += len;
    }
    return 0;
}

unsigned int
cacheHashNum(char *st)
{
    hash_t h = hhash(st);
    return(abs(h.h1 + h.h2));
}

int
cacheFile(hash_t hv, char *path, int makedir)
{
    int blen = 0;
    char fstr[32];
    int i;

    const char *home = PatExpand(CacheHomePat);

    sprintf(fstr, "%08x%08x", (int)hv.h1, (int)hv.h2);

    /*
     * path is PATH_MAX bytes.  The hash directories (at most 10 levels of
     * "/" and 8 hex digits) and the file name add under 128 bytes; refuse
     * a cache home too long to leave room for them; the callers then do
     * without the cache for this article.
     */
    if (strlen(home) >= PATH_MAX - 128) {
	logit(LOG_ERR, "cache directory path too long: %.64s...", home);
	path[0] = 0;
	return(-1);
    }
    strcpy(path, home);
    for (i = 0; i < DOpts.ReaderCacheDirs.dt_dirlvl; i++) {
	int c = DOpts.ReaderCacheDirs.dt_dirinfo[i];
	int formsize = 0;
	char format[32];

	while (c > 0) {
	    formsize++;
	    c = (c - 1) / 16;
	}
	sprintf(format, "/%%0%dx", formsize);
	blen = strlen(path);
	sprintf(path + blen, format,
		cacheHashNum(&fstr[i]) % DOpts.ReaderCacheDirs.dt_dirinfo[i]);
	if (makedir) {
	    struct stat st;
	    if (stat(path, &st) < 0) {
		mkdir(path, 0755);
	    }
	}
    }
    blen = strlen(path);
    sprintf(path + blen, "/%08x.%08x", (int)hv.h1, (int)hv.h2);
    return(0);
}

int
OpenCache(const char *msgid, int *pcfd, int *psize)
{
    int fd;
    hash_t hv = msgidhash(msgid);
    char path[PATH_MAX];

    *pcfd = -1;
    *psize = 0;

    /*
     * open cache file
     */

    if (cacheFile(hv, path, 1) < 0)
	return(0);

    if ((fd = open(path, O_RDWR)) >= 0) {
	struct stat st;

	if (fstat(fd, &st) == 0) {
	    if (st.st_size == 0) {	/* uncachable */
		close(fd);
		return(0);
	    }
	    *pcfd = fd;			/* positively cached */
	    *psize = st.st_size;
#if MMAP_DOES_NOT_UPDATE_ATIME
	    {
		char t[1];
	    	read(fd, &t, 1);
	    }
#endif
	    return(1);
	}
	close(fd);			/* error	     */
	return(0);
    }
    return(0);
}

/*
 * CacheMsgIdMatches() - 1 if the cached article map[0..size) (a cache file
 *			 OpenCache() found) is the article msgid, else 0.
 *
 *	The cache file is named by the hash of the Message-ID alone, and
 *	two Message-IDs can have the same hash: with msgidhash hash (the
 *	default) and hash crc, two IDs of the same length that differ only
 *	in bit 0 of the 5th byte from the end share it about half the time
 *	(lib/hash.c msgidhash(); <1510900044@gn> and <1510900045@gn> are
 *	such a pair).  The file may then hold the other article.
 *
 *	The first Message-ID: header is read as MsgId() reads a Message-ID
 *	(lib/msgid.c), within its line and the folded lines after it:
 *	blanks and CRs before '<' are skipped, the value runs from '<' to
 *	'>' with no '<', blank or CR inside, and after the '>' comes the
 *	end of the line, a blank or a CR (a comment may follow; other
 *	bytes there make it no Message-ID).  That value is compared with
 *	msgid byte for byte.  No Message-ID: header in the header, or a
 *	value not of that form, does not match.  MsgId()'s trailing '.'
 *	and length rules are not checked here: msgid has passed MsgId(),
 *	and a match is equal to it.  Reads only within the map, with
 *	unsigned offsets that stay at or below size: it need not end in a
 *	NUL or a newline.
 */

#define CMI_SKIP(c)	((c) == ' ' || (c) == '\t' || (c) == '\r')

int
CacheMsgIdMatches(const char *map, int size, const char *msgid)
{
    size_t idlen = strlen(msgid);
    size_t n;
    size_t b = 0;

    if (size <= 0)
	return(0);
    n = (size_t)size;
    while (b < n) {
	size_t i;
	size_t e;

	for (i = b; i < n && map[i] != '\n'; ++i)
	    ;
	e = i;
	if (e > b && map[e - 1] == '\r')
	    --e;
	if (e == b)			/* the empty line ends the header */
	    return(0);
	if (e - b >= 11 && strncasecmp(map + b, "Message-ID:", 11) == 0) {
	    size_t p = b + 11;
	    size_t q;

	    for (;;) {
		while (p < e && CMI_SKIP(map[p]))
		    ++p;
		if (p < e)
		    break;
		/* nothing left on this line: a folded value goes on */
		if (i < n && i + 1 < n &&
		    (map[i + 1] == ' ' || map[i + 1] == '\t')) {
		    p = b = i + 1;
		    for (i = b; i < n && map[i] != '\n'; ++i)
			;
		    e = i;
		    if (e > b && map[e - 1] == '\r')
			--e;
		    continue;
		}
		return(0);
	    }
	    if (map[p] != '<')
		return(0);
	    for (q = p + 1; q < e && map[q] != '>'; ++q) {
		if (map[q] == '<' || CMI_SKIP(map[q]))
		    return(0);
	    }
	    if (q >= e)
		return(0);
	    ++q;			/* past '>' */
	    if (q < e && !CMI_SKIP(map[q]))
		return(0);
	    return(q - p == idlen && memcmp(map + p, msgid, idlen) == 0);
	}
	if (i >= n)			/* last line, no newline */
	    break;
	b = i + 1;
    }
    return(0);
}

void
CreateCache(Connection *conn)
{
    int fd;
    hash_t hv;
    char path[PATH_MAX], tmp[PATH_MAX];

    /*
     * A request comes here with its cache file still open only if it
     * was fetched again without going through the requeue paths of
     * server.c (which drop the file): throw away what it holds and
     * start a new one.
     */
    if (conn->co_SReq->sr_Cache != NULL) {
	FILE *fo = conn->co_SReq->sr_Cache;

	fflush(fo);
	AbortCache(fileno(fo), conn->co_SReq->sr_MsgId, 0);
	fclose(fo);
	conn->co_SReq->sr_Cache = NULL;
    }

    /* do not create new cache files for old articles */
    if (conn->co_Desc->d_CacheableTime > 0 &&
	(conn->co_Desc->d_CacheableTime < (time(NULL) - conn->co_SReq->sr_TimeRcvd))) {
	return;
    }

    hv = msgidhash(conn->co_SReq->sr_MsgId);

    /*
     * Another fetch of this article in this process writes its cache
     * file already (see CacheWriters): this copy is not cached.
     */
    if (cacheWriterBusy(hv))
	return;

    /*
     * open cache file
     */

    if (cacheFile(hv, path, 1) < 0)
	return;
    {
	struct stat st;
	if (!stat(path, &st)) { /* uncacheable article */
	    return;
	}
    }

    strcpy(tmp, path);
    strcat(tmp, ".tmp");

    if (conn->co_Desc->d_Cache == CACHE_LAZY) {
	/* 
	 * Lazy cache, if tmp file does not exit, we just create it and
	 * return
	 */
	if ((fd = open(tmp, O_RDWR, 0644)) < 0) {
	    close(creat(tmp, 0644));
	    return;
	}
    } else if (conn->co_Desc->d_Cache == CACHE_SCOREBOARD) {
	struct CacheHitEntry *che;
	int new;
	int readArt;
	uint32 hits;
	double read;
	/* Check cache hits ratio */
	che = UpdateCacheHits(conn->co_SReq->sr_Group, conn->co_SReq->sr_GrpIter, conn->co_SReq->sr_endNo, 0);
	if (che==NULL) return;
	/*
	 * Other reader processes and dexpirescoring change these counters
	 * all the time: read each once.  The read just counted keeps
	 * che_ReadArt at 1 or more only if nothing else touched it (the
	 * "partly cached" correction below, a dexpirescoring decay), so
	 * never divide by less than 1.
	 */
	readArt = CH_LOAD(&che->che_ReadArt);
	hits = CH_LOAD(&che->che_Hits);
	if (readArt < 1)
	    readArt = 1;
	read = readArt+hits;
	/*
	 * che_LastHi keeps the low 32 bits of the group's high mark, so the
	 * articles since are counted in uint32, modulo 2^32.  NewArt + NE -
	 * LastHi in long long overflowed (undefined) for an NE within NewArt
	 * of 2^63-1, since sr_endNo carries the whole NE (D-344).
	 */
	new = (int)(CH_LOAD(&che->che_NewArt) +
		    (uint32)conn->co_SReq->sr_endNo - CH_LOAD(&che->che_LastHi));
	if (new < 1) new=1;
	if ( (read / new) > conn->co_Desc->d_ReadNewRatio) {
	    if (((double)hits / readArt) > conn->co_Desc->d_CacheReadRatio) {
		/* cache on */
		if ((fd = open(tmp, O_RDWR|O_CREAT, 0644)) < 0) {
		    return;	/* error	     */
		}
	    } else {
		/* partly cached */
		if ((fd = open(tmp, O_RDWR, 0644)) < 0) {
	    	    close(creat(tmp, 0644));
		    return;
		} else {
		    /* correcting stat */
		    CH_ADD(&che->che_ReadArt, -1);
		    CH_ADD(&che->che_Hits, 1);
		    /* lazy cache in scoring mode, no return */
		}
	    }
	} else {
	    return;
	}
    } else {
	if ((fd = open(tmp, O_RDWR|O_CREAT, 0644)) < 0) {
	    return;			/* error	     */
	}
    }
    if (hflock(fd, 0, XLOCK_EX|XLOCK_NB) < 0) {
	close(fd);			/* someone else owns it */
	return;
    }
    {
	struct stat st;
	struct stat st2;
	if (fstat(fd, &st) < 0 || st.st_nlink == 0) {
	    close(fd);			/* delete race		*/
	    return;
	}
	if (stat(tmp, &st2) < 0 || st.st_ino != st2.st_ino) {
	    close(fd);			/* rename race		*/
	    return;
	}
	if (st.st_size != 0 && ftruncate(fd, 0) < 0) {
	    logit(LOG_ERR, "CreateCache: cannot truncate %s (%s)",
		  tmp, strerror(errno));
	    close(fd);
	    return;
	}
    }

    if (cacheWriterAdd(hv, fd) < 0) {
	hflock(fd, 0, XLOCK_UN);
	close(fd);
	return;
    }
    conn->co_SReq->sr_Cache = fdopen(fd, "w");
    if (!conn->co_SReq->sr_Cache) {
	cacheWriterDel(fd);
	hflock(fd, 0, XLOCK_UN);
	close(fd);
    }
}

/*
 * AbortCache() - cache not successfully written, destroy
 */

void
AbortCache(int fd, const char *msgid, int closefd)
{
    char path[PATH_MAX];
    hash_t hv = msgidhash(msgid);

    cacheWriterDel(fd);
    if (cacheFile(hv, path, 0) == 0) {
	strcat(path, ".tmp");
	remove(path);
    }
    if (ftruncate(fd, 0) < 0)
	logit(LOG_ERR, "AbortCache: cannot truncate %s (%s)",
	      path, strerror(errno));
    hflock(fd, 0, XLOCK_UN);
    if (closefd)
	close(fd);
}

/*
 * cacheEndsCut() - 1 if the last line of the cache file fd is the one that
 *		    NNFinishInterruptedSpool() (spool.c) puts under an article
 *		    whose spool server went away in the middle of it.
 *
 *	When the server we fetch from is a dreaderd, that line and the "." are
 *	all it can tell us of the failure: the article before them is not
 *	complete.  Older versions send the same text, so it must be known here
 *	even if a later one should send another.  (An older one can also start
 *	the article again in the same reply, D-231 and D-553; that does not
 *	show in the last line.)  An article can have the line as its own last
 *	line, and there is no way to tell: it is sent to the client like any
 *	other, it is only not kept in the cache.
 *
 *	Also 1 when the last line cannot be read, as the article may be cut.
 *	A file that is shorter than the line does not have it.
 */

static int
cacheEndsCut(int fd)
{
    static const char end[] =
	"\n(spool server died prior to completion of the article dump)\r\n";
    char buf[sizeof(end) - 1];
    struct stat st;

    if (fstat(fd, &st) < 0)
	return(1);
    if (st.st_size < (off_t)sizeof(buf))
	return(0);
    return(pread(fd, buf, sizeof(buf), st.st_size - (off_t)sizeof(buf)) != (ssize_t)sizeof(buf) ||
	memcmp(buf, end, sizeof(buf)) == 0);
}

/*
 * CommitCache() - cache successfully written, commit to disk
 *
 *	The caller has flushed the file.  A cut article (cacheEndsCut()) is
 *	thrown away, so that the next client's request goes to the server
 *	again.
 */

void
CommitCache(Connection *conn, int closefd)
{
    char path1[PATH_MAX];
    char path2[PATH_MAX];
    char *msgid = conn->co_SReq->sr_MsgId;
    hash_t hv = msgidhash(msgid);
    int fd = fileno(conn->co_SReq->sr_Cache);

    if (cacheEndsCut(fd)) {
	AbortCache(fd, msgid, closefd);
	return;
    }
    cacheWriterDel(fd);
    if (cacheFile(hv, path2, 0) < 0) {
	/* CreateCache refuses the same names, so this is not expected */
	hflock(fd, 0, XLOCK_UN);
	if (closefd)
	    close(fd);
	return;
    }
    strcpy(path1, path2);
    strcat(path1, ".tmp");
    {
	struct stat st;

	/*
	 * An article outside cachemin/cachemax is kept as an empty file
	 * ("uncacheable").  Empty it while it still has its .tmp name: under
	 * its final name another reader may have it mapped already.
	 */
	if (fstat(fd, &st) == 0 &&
	    ((conn->co_Desc->d_CacheMax > 0 &&
	      st.st_size > conn->co_Desc->d_CacheMax) ||
	     (conn->co_Desc->d_CacheMin > 0 &&
	      st.st_size < conn->co_Desc->d_CacheMin))) {
	    if (ftruncate(fd, 0) < 0) {
		logit(LOG_ERR, "CommitCache: cannot truncate %s (%s)",
		      path1, strerror(errno));
		/* Do not offer an out-of-policy file as a completed cache. */
		remove(path1);
		hflock(fd, 0, XLOCK_UN);
		if (closefd)
		    close(fd);
		return;
	    }
	}
    }
    if (rename(path1, path2) < 0) {
	logit(LOG_ERR, "CommitCache: cannot rename %s to %s (%s)",
	      path1, path2, strerror(errno));
	remove(path1);
    }
    hflock(fd, 0, XLOCK_UN);
    if (closefd)
	close(fd);
}

/*
 * DUMPARTICLEFROMCACHE() - article buffer is passed as an argument.   The
 *			    buffer is already '.' escaped (but has no 
 *			    terminating '.\r\n'), and \r\n terminated.
 *
 *			    if (conn->co_ArtMode == COM_BODYNOSTAT), just
 *			    do the body.  Otherwise do the whole thing.
 */

void
DumpArticleFromCache(Connection *conn, const char *map, int size, int grpIter, artno_t endNo)
{
    int b = 0;
    int inHeader = 1;
    int nonl = 0;
    char line[8192];
    char *vserver;
    char *buf;
    char *eol;
    char ch;

    if (conn->co_Auth.dr_VServerDef)
	vserver = conn->co_Auth.dr_VServerDef->vs_ClusterName;
    else
	vserver = "";

    while (b < size) {
	int i;
	int yes = 0;
	int blank;

	for (i = b; i < size && map[i] != '\n'; ++i)
	    ;
	if (i < size) 
	    ++i;
	else
	    nonl = 1;

	/*
	 * The empty line that ends the header is CRLF, or a bare LF in an
	 * article that was stored with LF line ends.
	 */
	blank = (i == b + 2 && map[b] == '\r' && map[b+1] == '\n') ||
		(i == b + 1 && map[b] == '\n');
	switch(conn->co_ArtMode) {
	case COM_STAT:
	    break;
	case COM_HEAD:
	    if (inHeader == 1) {
		yes = 1;
		if (blank)
		    yes = 0;
	    }
	    break;
	case COM_ARTICLEWVF:
	    {
		const char *ovdata;
		int ovlen;

		if ((ovdata = NNRetrieveHead(conn, &ovlen, NULL, NULL, NULL, NULL)) != NULL) {
		    DumpOVHeaders(conn, ovdata, ovlen);
		    MBPrintf(&conn->co_TMBuf, "\r\n");
		    conn->co_ArtMode = COM_BODYNOSTAT;
		} else {
		    yes = 1;
		}
	    }
	    break;
	case COM_ARTICLE:
	    yes = 1;
	    break;
	case COM_BODY:
	case COM_BODYWVF:
	case COM_BODYNOSTAT:
	    if (inHeader == 0)
		yes = 1;
	    break;
	}
	/*
	 * Do some header rewriting for virtual servers
	 */

	*line = '\0';
	buf = (char *)&map[b];
	ch = tolower((unsigned char)*buf);

	/*
	 * eol: end of this header line without its CR/LF.  Every scan
	 * below stops there, so a header with nothing after the host
	 * (Xref:) or nothing at all (Path:) is passed on unchanged.
	 */
	eol = buf + (i - b);
	while (eol > buf && (eol[-1] == '\r' || eol[-1] == '\n'))
	    eol--;

	if (inHeader && *vserver && eol - buf >= 5 &&
		!conn->co_Auth.dr_VServerDef->vs_NoXrefHostUpdate &&
		ch == 'x' && strncasecmp(buf, "Xref:", 5) == 0) {
	    char *ptr;

	    ptr = (char *)buf + 5;
	    while (ptr < eol && isspace((unsigned char)*ptr))
		ptr++;
	    while (ptr < eol && !isspace((unsigned char)*ptr))
		ptr++;
	    while (ptr < eol && isspace((unsigned char)*ptr))
		ptr++;
	    /* ptr should point to first group name */
	    if (ptr < eol) {
		int len;
		int e;

		/* the value is cut to what fits after the cluster name, with CRLF and NUL */
		e = snprintf(line, sizeof(line), "Xref: %s ", vserver);
		len = eol - ptr;
		if (len > (int)sizeof(line) - e - 3)
		    len = (int)sizeof(line) - e - 3;
		memcpy(&line[e], ptr, len);
		line[e + len] = '\0';
		strcat(line, "\r\n");
            }

	}
	if (inHeader && *vserver && ch == 'p' && eol - buf >= 5 &&
		!conn->co_Auth.dr_VServerDef->vs_NoReadPath &&
				strncasecmp(buf, "Path:", 5) == 0) {
	    char *ptr;
	    int vsl = strlen(vserver);

	    ptr = (char *)buf + 5;
	    while (ptr < eol && isspace((unsigned char)*ptr))
		ptr++;
	    if (ptr < eol && (eol - ptr <= vsl ||
				strncmp(vserver, ptr, vsl) ||
				ptr[vsl] != '!')) {
		int len;
		int e;

		/* the value is cut to what fits after the cluster name, with CRLF and NUL */
		e = snprintf(line, sizeof(line), "Path: %s!", vserver);
		len = eol - ptr;
		if (len > (int)sizeof(line) - e - 3)
		    len = (int)sizeof(line) - e - 3;
		memcpy(&line[e], ptr, len);
		line[e + len] = '\0';
		strcat(line, "\r\n");
            }
	}

	if (yes) {
	    if (*line)
		MBWrite(&conn->co_TMBuf, line, strlen(line));
	    else
		MBWrite(&conn->co_TMBuf, map + b, i - b);
	}

	if (inHeader && blank)
	    inHeader = 0;

	b = i;
    }
    if (nonl && conn->co_ArtMode != COM_STAT)
	MBPrintf(&conn->co_TMBuf, "\r\n", 2);

    /* update the cache hits */
    if (CacheHits) {
	UpdateCacheHits(conn->co_GroupName, grpIter, endNo, 1); 
    }
}

/*
 * FindCacheHitEntry() - look a group up without the file lock (see the
 * CH_* macros in lib/defs.h).  A link past the end of this process's
 * mapping (another process grew the file) ends the walk; the caller then
 * goes on to CreateCacheHitEntry(), which remaps and looks again under
 * the lock.
 */
struct CacheHitEntry*
FindCacheHitEntry(struct CacheHash_t *ch) {
    uint32 *i=NULL;
    uint32 off;
    /* the last entry may end exactly at the end of the mapping */
    uint32 max=(CacheHitsEnd >= sizeof(struct CacheHitEntry)) ?
	CacheHitsEnd-sizeof(struct CacheHitEntry) : 0;
    struct CacheHitEntry *che=NULL;
    struct CacheHitHead *chh=(struct CacheHitHead *)CacheHits;

    i = (uint32*) (CacheHits+sizeof(struct CacheHitHead)+((ch->h1^ch->h2)%chh->chh_hashSize)*sizeof(uint32));

    while ((off = CH_LOAD_ACQ(i)) != 0 && off <= max) {
	che = (struct CacheHitEntry*) (CacheHits + off);
	if (CacheHashEqual(ch, CHE_HASH(che))) {
	    return che;
	}
	i = &(che->che_Next);
    }
    return NULL;
}

/*** Any call to CreateCacheHitEntry may change CacheHits value ***
 *
 * There is no hurry to re-mmap CacheHitsFD, we may only check just before
 * creating a new entry
 */
struct CacheHitEntry*
CreateCacheHitEntry(struct CacheHash_t *ch, artno_t endNo) {
    uint32 *i = NULL;
    uint32 ne, next, oldEnd, newEnd;
    uint64_t next64, end64;
    size_t linkOffset;
    struct CacheHitEntry *che = NULL;
    struct CacheHitHead *chh;
    char *newMap;

    if (CacheHits == NULL || CacheHitsFD < 0)
	return NULL;
    if (hflock(CacheHitsFD, 0, XLOCK_EX) < 0) {
	logit(LOG_ERR, "CreateCacheHitEntry: cannot lock cache.hits (%s)",
	      strerror(errno));
	return NULL;
    }

    chh = (struct CacheHitHead *)CacheHits;
    /* Another process may have enlarged the scoreboard.  Keep the old
     * mapping alive until the replacement has been mapped successfully.
     */
    if (chh->chh_end != CacheHitsEnd) {
	struct stat st;
	uint32 end = chh->chh_end;

	if (end < sizeof(struct CacheHitHead) ||
	    fstat(CacheHitsFD, &st) < 0 || st.st_size < end) {
	    logit(LOG_ERR, "CreateCacheHitEntry: invalid cache.hits growth");
	    goto failed;
	}
	newMap = mmap(NULL, end, PROT_READ|PROT_WRITE, MAP_SHARED,
		      CacheHitsFD, 0);
	if (newMap == MAP_FAILED) {
	    logit(LOG_ERR, "CreateCacheHitEntry: cache.hits remap failed (%s)",
		  strerror(errno));
	    goto failed;
	}
	munmap(CacheHits, CacheHitsEnd);
	CacheHits = newMap;
	CacheHitsEnd = end;
	chh = (struct CacheHitHead *)CacheHits;
    }

    i = (uint32 *)(CacheHits + sizeof(struct CacheHitHead) +
	((ch->h1 ^ ch->h2) % chh->chh_hashSize) * sizeof(uint32));
    /* Look again under the lock: another process may have added the
     * entry since FindCacheHitEntry() missed it.
     */
    while (*i != 0) {
	if (*i > CacheHitsEnd - sizeof(struct CacheHitEntry)) {
	    logit(LOG_ERR, "CreateCacheHitEntry: cache.hits link out of range");
	    goto failed;
	}
	che = (struct CacheHitEntry *)(CacheHits + *i);
	if (CacheHashEqual(ch, CHE_HASH(che))) {
	    hflock(CacheHitsFD, 0, XLOCK_UN);
	    return che;
	}
	i = &che->che_Next;
    }

    /* Do not publish the hash-chain link or the new-entry pointer until
     * the backing storage exists and can be mapped.  In particular, a
     * short/failed zero write must leave the old scoreboard usable.
     */
    ne = chh->chh_newEntry;
    oldEnd = chh->chh_end;
    next64 = (uint64_t)ne + sizeof(struct CacheHitEntry);
    if (next64 > UINT32_MAX || ne > oldEnd ||
	ne < sizeof(struct CacheHitHead) +
	     (uint64_t)chh->chh_hashSize * sizeof(uint32)) {
	logit(LOG_ERR, "CreateCacheHitEntry: cache.hits offset overflow");
	goto failed;
    }
    next = (uint32)next64;
    newEnd = oldEnd;
    if (next > oldEnd) {
	end64 = (next64 + XPageMask) & ~(uint64_t)XPageMask;
	if (end64 > UINT32_MAX) {
	    logit(LOG_ERR, "CreateCacheHitEntry: cache.hits size overflow");
	    goto failed;
	}
	newEnd = (uint32)end64;
	if (CacheHitsZeroRange(CacheHitsFD, oldEnd, newEnd) < 0 ||
	    fsync(CacheHitsFD) < 0) {
	    logit(LOG_ERR, "CreateCacheHitEntry: cache.hits extension failed (%s)",
		  strerror(errno));
	    if (ftruncate(CacheHitsFD, oldEnd) < 0)
		logit(LOG_ERR, "CreateCacheHitEntry: rollback truncate failed (%s)",
		      strerror(errno));
	    goto failed;
	}
	newMap = mmap(NULL, newEnd, PROT_READ|PROT_WRITE, MAP_SHARED,
		      CacheHitsFD, 0);
	if (newMap == MAP_FAILED) {
	    logit(LOG_ERR, "CreateCacheHitEntry: cache.hits extension remap failed (%s)",
		  strerror(errno));
	    if (ftruncate(CacheHitsFD, oldEnd) < 0)
		logit(LOG_ERR, "CreateCacheHitEntry: rollback truncate failed (%s)",
		      strerror(errno));
	    goto failed;
	}
	linkOffset = (char *)i - CacheHits;
	munmap(CacheHits, CacheHitsEnd);
	CacheHits = newMap;
	CacheHitsEnd = newEnd;
	chh = (struct CacheHitHead *)CacheHits;
	i = (uint32 *)(CacheHits + linkOffset);
    }

    che = (struct CacheHitEntry *)(CacheHits + ne);
    memset(che, 0, sizeof(*che));
    memcpy(&che->che_hash, ch, sizeof(struct CacheHash_t));
    che->che_LastHi = endNo;
    chh->chh_newEntry = next;
    chh->chh_end = newEnd;
    /* Publish the link last: readers walk the chains without the lock. */
    CH_STORE_REL(i, ne);

    hflock(CacheHitsFD, 0, XLOCK_UN);
    return che;

failed:
    hflock(CacheHitsFD, 0, XLOCK_UN);
    return NULL;
}

struct CacheHitEntry*
UpdateCacheHits(char *groupName, int grpIter, artno_t endNo, int cachehit) {
    struct CacheHash_t ch;
    struct CacheHitEntry *che=NULL;

    if ((groupName==NULL) || (grpIter<0)) {
	return NULL;
    }
    if (CacheHits == NULL || CacheHitsFD < 0)
	return NULL;
    SetCacheHash(&ch, groupName, grpIter, &DOpts.ReaderGroupHashMethod);

    che = FindCacheHitEntry(&ch);
    if (che==NULL) {
	che = CreateCacheHitEntry(&ch, endNo);
	if (che==NULL) {
	    return NULL;
	}
    }

    /*
     * One update per article read, from every reader process: an atomic
     * add on the shared map rather than the file lock (two fcntl calls on
     * one lock for all readers).  dexpirescoring decays the counters with
     * compare-and-swap, so neither loses the other's update.
     */
    if (cachehit) {
	CH_ADD(&che->che_Hits, 1);
    } else {
	CH_ADD(&che->che_ReadArt, 1);
    }
    return che;
}

static int OpenCacheHitsOnce(void);

/*
 * OpenCacheHits() - open and map the scoreboard.  A damaged one (a good
 * magic but a header that doesn't fit the file, as an interrupted growth
 * used to leave) is replaced by a new one instead of disabling the
 * scoreboard until someone deletes the file.
 */
void
OpenCacheHits(void) {
    if (OpenCacheHitsOnce() > 0)
	(void)OpenCacheHitsOnce();
}

/*
 * OpenCacheHitsOnce() - 0 when mapped (or failed for good), 1 when a damaged
 * cache.hits was removed and the caller should open a new one.
 */
static int
OpenCacheHitsOnce(void) {
    struct CacheHitHead chh;
    struct stat st;
    int r;
    int locked = 0;

    if (CacheHitsFD >= 0)
	return(0);
    if (XPageMask == 0)
	XPageMask = getpagesize() - 1;
    CacheHitsFD = open(PatDbExpand(CacheHitsPat), O_RDWR|O_CREAT, 0644);
    if (CacheHitsFD < 0) {
	logit(LOG_ERR, "Cannot open cache hits file (%s)",
	      PatDbExpand(CacheHitsPat));
	return(0);
    }

    do {
	r = pread(CacheHitsFD, &chh, sizeof(chh), 0);
    } while (r < 0 && errno == EINTR);
    if (r < 0) {
	logit(LOG_ERR, "OpenCacheHits: cannot read cache.hits (%s)",
	      strerror(errno));
	goto failed;
    }
    if (r != sizeof(chh) || chh.chh_magic != CHMAGIC ||
	chh.chh_version != CHVERSION) {
	/* A second reader may already be repairing the scoreboard. */
	if (hflock(CacheHitsFD, 0, XLOCK_EX) < 0) {
	    logit(LOG_ERR, "OpenCacheHits: cannot lock cache.hits (%s)",
		  strerror(errno));
	    goto failed;
	}
	locked = 1;
	do {
	    r = pread(CacheHitsFD, &chh, sizeof(chh), 0);
	} while (r < 0 && errno == EINTR);
	if (r < 0) {
	    logit(LOG_ERR, "OpenCacheHits: cannot reread cache.hits (%s)",
		  strerror(errno));
	    goto failed;
	}
	if (r != sizeof(chh) || chh.chh_magic != CHMAGIC ||
	    chh.chh_version != CHVERSION) {
	    uint64_t needed, aligned;

	    needed = sizeof(chh) +
		(uint64_t)DOpts.ReaderCacheHashSize * sizeof(uint32);
	    aligned = (needed + XPageMask) & ~(uint64_t)XPageMask;
	    if (DOpts.ReaderCacheHashSize == 0 || aligned > UINT32_MAX) {
		logit(LOG_ERR, "OpenCacheHits: invalid cache hash size");
		goto failed;
	    }
	    if (ftruncate(CacheHitsFD, 0) < 0) {
		logit(LOG_ERR, "OpenCacheHits: cannot truncate cache.hits (%s)",
		      strerror(errno));
		goto failed;
	    }
	    bzero(&chh, sizeof(chh));
	    chh.chh_magic = CHMAGIC;
	    chh.chh_version = CHVERSION;
	    chh.chh_hashSize = DOpts.ReaderCacheHashSize;
	    chh.chh_newEntry = (uint32)needed;
	    chh.chh_end = (uint32)aligned;
	    time(&chh.chh_lastExpired);

	    /* Initialize the body before publishing the magic/version header. */
	    if (CacheHitsZeroRange(CacheHitsFD, 0, chh.chh_end) < 0 ||
		CacheHitsWriteAt(CacheHitsFD, &chh, sizeof(chh), 0) < 0 ||
		fsync(CacheHitsFD) < 0) {
		logit(LOG_ERR, "OpenCacheHits: initializing cache.hits failed (%s)",
		      strerror(errno));
		/* Ensure an interrupted initialization is not mistaken for
		 * a valid cache on the next open. */
		if (ftruncate(CacheHitsFD, 0) < 0)
		    logit(LOG_ERR, "OpenCacheHits: cleanup truncate failed (%s)",
			  strerror(errno));
		goto failed;
	    }
	}
    }
    if (!CacheHitsUsable(CacheHitsFD, &chh, sizeof(chh))) {
	struct stat pst;

	/*
	 * Damaged.  Recheck under the lock (another reader may have
	 * replaced it already), then unlink it rather than truncate it:
	 * readers that still map the old file keep a valid mapping of the
	 * unlinked inode instead of faulting on pages past a new end.
	 */
	if (!locked) {
	    if (hflock(CacheHitsFD, 0, XLOCK_EX) < 0) {
		logit(LOG_ERR, "OpenCacheHits: cannot lock cache.hits (%s)",
		      strerror(errno));
		goto failed;
	    }
	    locked = 1;
	    do {
		r = pread(CacheHitsFD, &chh, sizeof(chh), 0);
	    } while (r < 0 && errno == EINTR);
	}
	if (!CacheHitsUsable(CacheHitsFD, &chh, r)) {
	    if (fstat(CacheHitsFD, &st) == 0 &&
		stat(PatDbExpand(CacheHitsPat), &pst) == 0 &&
		st.st_dev == pst.st_dev && st.st_ino == pst.st_ino) {
		logit(LOG_WARNING, "OpenCacheHits: cache.hits damaged "
		      "(end %lu, file %lu bytes), replacing it",
		      (unsigned long)chh.chh_end, (unsigned long)st.st_size);
		if (unlink(PatDbExpand(CacheHitsPat)) < 0) {
		    logit(LOG_ERR, "OpenCacheHits: cannot remove cache.hits (%s)",
			  strerror(errno));
		    goto failed;
		}
	    }
	    /* removed now, or already replaced by another reader */
	    hflock(CacheHitsFD, 0, XLOCK_UN);
	    close(CacheHitsFD);
	    CacheHitsFD = -1;
	    return(1);
	}
    }
    CacheHits = mmap(NULL, chh.chh_end, PROT_READ|PROT_WRITE,
		     MAP_SHARED, CacheHitsFD, 0);
    if (CacheHits == MAP_FAILED) {
	logit(LOG_ERR, "OpenCacheHits: cache.hits mmap failed (%s)",
	      strerror(errno));
	CacheHits = NULL;
	goto failed;
    }
    CacheHitsEnd = chh.chh_end;
    if (locked)
	hflock(CacheHitsFD, 0, XLOCK_UN);
    return(0);

failed:
    if (locked)
	hflock(CacheHitsFD, 0, XLOCK_UN);
    close(CacheHitsFD);
    CacheHitsFD = -1;
    CacheHitsEnd = 0;
    CacheHits = NULL;
    return(0);
}
