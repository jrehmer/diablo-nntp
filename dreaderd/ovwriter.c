/* One DOW2 or DOW3 stream per outstanding request, with one reply,
 * so a slow frame cannot hold up another stream. Never retry a write:
 * a lost answer can mean the commit succeeded. Only a cancel that the
 * writer has refused is run again, see complete(). */
#include "defs.h"
#include "overstore.h"

#ifdef SQLITE_READER_ENABLED
#include <sys/un.h>
#include <stdint.h>
#include <stdarg.h>
#include <limits.h>

#define FRAME 24
#define MAX_REQUEST (1024 * 1024)
#define NSLOTS 32
#define MAX_QUEUED (8 * 1024 * 1024)
#define TIMEOUT_MS 15000
#define DRAIN_MS 4000		/* reader.c allows four seconds at shutdown */
#define VECTOR 64

struct OvRequest {
    unsigned char *buf;
    size_t used, sent;
    int failed, early, again;
    char *id;
    Connection *owner;
    int fd, connecting, result;
    uint64_t sequence, generation;
    long long deadline;
    char *extra[VECTOR-1];
    unsigned char replies[VECTOR];
    int count, got;
    char deferred[1024];
};

struct OvSlot {
    struct OvRequest *request;
    uint64_t generation;
    /* Snapshot the ticket, never dispatch by a descriptor alone. */
    uint64_t selectedGeneration, selectedSequence;
};

static struct OvSlot slots[NSLOTS];
static uint64_t sequence;
static size_t queued;
static int occupied;
static int repeating;		/* the next article is run a second time */
static int away;		/* the log has that the writer cannot be used */

static long long
millis(void)
{
    struct timespec now;
    if (clock_gettime(CLOCK_MONOTONIC, &now) < 0)
	return -1;
    return (long long)now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

/* The peer only gets "try again". One line a minute says why. */
static void
writerAway(const char *why)
{
    static long long next;
    long long now = millis();

    if (now >= next) {
	logit(LOG_ERR, "readeroverdb: cannot use doverwriter at %s.sock: %s", DOpts.ReaderOverDb, why);
	next = now + 60000;
	away = 1;
    }
}

int
OvWriterAvailable(void)
{
    /* An article can grow to MAX_REQUEST. Recheck at submission since
     * another client can fill a slot while this one sends its article. */
    return !TerminatePending && occupied < NSLOTS &&
	queued <= MAX_QUEUED - MAX_REQUEST - FRAME;
}

static void
freeIds(Connection *conn, struct OvRequest *r)
{
    for (int i = 1; i < r->count; ++i)
	zfreeStr(&conn->co_MemPool, &r->extra[i-1]);
}

static void
release(struct OvRequest *r)
{
    if (r->owner) {
	for (int i = 0; i < NSLOTS; ++i) {
	    if (slots[i].request == r) {
		slots[i].request = NULL;
		--occupied;
		queued -= r->used;
		break;
	    }
	}
	close(r->fd);
	r->owner->co_OvRequest = NULL;
    }
    free(r->buf);
    free(r);
}

void
OvWriterDetach(Connection *conn)
{
    struct OvRequest *r = conn->co_OvRequest;
    if (r && r->owner) {
	freeIds(conn, r);
	zfreeStr(&conn->co_MemPool, &r->id);
	release(r);
    }
}

/* Called by the normal NNTP dispatch pass. Drop the ticket first because
 * NNCommand may consume a pipelined command immediately. */
static void
complete(Connection *conn)
{
    struct OvRequest *r = conn->co_OvRequest;
    char *id = r->id;
    int check = r->used == FRAME;
    int result = r->result;

    if (r->count > 1 || r->deferred[0]) {
	/* NNTerminate must not detach the ticket a second time. */
	conn->co_OvRequest = NULL;
	conn->co_OvBatch = r;
	for (int i = 0; i < r->count; ++i) {
	    if (i) {
		id = r->extra[i-1];
		r->extra[i-1] = NULL;
		conn->co_IHaveMsgId = zallocStr(&conn->co_MemPool, id);
	    }
	    OvArticleDone(conn, id, result == 'T' ? 'T' : r->replies[i]);
	    if (conn->co_Func == NNTerminate)
		break;
	}
	conn->co_OvBatch = NULL;
	if (r->deferred[0] && conn->co_Func != NNTerminate)
	    MBWrite(&conn->co_TMBuf, r->deferred, strlen(r->deferred));
	freeIds(conn, r);
	release(r);
	if (TerminatePending)
	    MBFlush(conn, &conn->co_TMBuf);
	else if (conn->co_Func != NNTerminate)
	    NNCommand(conn);
	return;
    }
    if (r->replies[0] == 'T' && r->early && !r->again && !TerminatePending) {
	/* The writer refuses a cancel that found no target when the target
	 * has come in since. It is saved now: run the cancel once more. A
	 * failed commit or a paused WAL gives a T too: then the second run
	 * is for nothing, and its T is final. */
	release(r);
	zfreeStr(&conn->co_MemPool, &id);
	repeating = 1;
	NNFeedOverview(conn);
	repeating = 0;		/* it can end before OvWriterBegin() */
	return;
    }
    release(r);
    if (!check) {
	MBFree(&conn->co_ArtBuf);
	OvArticleDone(conn, id, result);
	return;
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "%d %s\r\n", result == 'O' ? 238 : 431, id);
    zfreeStr(&conn->co_MemPool, &id);
    if (TerminatePending)
	MBFlush(conn, &conn->co_TMBuf);
    else
	NNCommand(conn);
}

/* Zero means queued, with ownership of r and id transferred. */
static int
submit(Connection *conn, struct OvRequest *r, char *id)
{
    struct sockaddr_un addr;
    struct stat st;
    uint64_t dev, ino;
    long long now = millis();
    unsigned char *buf;
    int i, fd;

    if (now < 0 || !r || !r->buf || (r->deadline && now >= r->deadline) ||
	TerminatePending || occupied >= NSLOTS ||
	r->used + FRAME > MAX_QUEUED - queued ||
	strlen(DOpts.ReaderOverDb) + sizeof(".sock") > sizeof(addr.sun_path))
	return 'T';
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    snprintf(addr.sun_path, sizeof(addr.sun_path), "%s.sock", DOpts.ReaderOverDb);
    if (lstat(addr.sun_path, &st)) {
	writerAway(strerror(errno));
	return 'T';
    }
    if (!S_ISSOCK(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077)) {
	writerAway("not a private socket of this user");
	return 'T';
    }
    buf = realloc(r->buf, FRAME + r->used);
    if (!buf)
	return 'T';
    r->buf = buf;
    if ((fd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0)
	return 'T';
    if (fd >= MAXFDS || fd >= FD_SETSIZE ||
	fcntl(fd, F_SETFD, FD_CLOEXEC) < 0 || fcntl(fd, F_SETFL, O_NONBLOCK) < 0)
	goto fail;
    if (connect(fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
	if (errno != EINPROGRESS) {
	    writerAway(strerror(errno));
	    goto fail;
	}
	r->connecting = 1;
    }
    OvSqliteIdentity(&dev, &ino);
    memcpy(buf, r->count > 1 ? "DOW3" : "DOW2", 4);
    for (i = 0; i < 8; ++i) {
	buf[11-i] = (unsigned char)(dev >> (8*i));
	buf[19-i] = (unsigned char)(ino >> (8*i));
    }
    for (i = 0; i < 4; ++i)
	buf[23-i] = (unsigned char)(r->used >> (8*i));
    for (i = 0; i < NSLOTS; ++i) {
	if (!slots[i].request) {
	    r->generation = ++slots[i].generation;
	    r->sequence = ++sequence;
	    r->owner = conn;
	    r->fd = fd;
	    r->id = id;
	    if (!r->deadline)
		r->deadline = now + TIMEOUT_MS;
	    r->used += FRAME;
	    queued += r->used;
	    ++occupied;
	    slots[i].request = conn->co_OvRequest = r;
	    NNWaitThread(conn);
	    return 0;
	}
    }
fail:
    close(fd);
    return 'T';
}

int
OvWriterCheck(Connection *conn, const char *msgid)
{
    struct OvRequest *r = calloc(1, sizeof(*r));
    if (r) {
	char *id = zallocStr(&conn->co_MemPool, msgid);
	r->buf = malloc(FRAME);
	if (!submit(conn, r, id))
	    return 1;
	zfreeStr(&conn->co_MemPool, &id);
	release(r);
    }
    return 0;
}

int
OvWriterSelect(int nfds, fd_set *rd, fd_set *wr, struct timeval *tv)
{
    if (occupied) {
	long long now = millis();
	long long delay = tv->tv_sec * 1000000LL + tv->tv_usec;
	for (int i = 0; i < NSLOTS; ++i) {
	    struct OvSlot *s = &slots[i];
	    struct OvRequest *r = s->request;
	    if (r) {
		long long left = now < 0 || r->deadline <= now ? 0 : (r->deadline-now)*1000;
		if (delay > left)
		    delay = left;
		s->selectedSequence = r->sequence;
		s->selectedGeneration = r->generation;
		FD_SET(r->fd, (r->sent < r->used ? wr : rd));
		if (nfds <= r->fd)
		    nfds = r->fd + 1;
	    }
	}
	tv->tv_sec = delay / 1000000;
	tv->tv_usec = delay % 1000000;
    }
    return nfds;
}

static int
advance(struct OvRequest *r)
{
    ssize_t n;

    if (r->connecting) {
	int error = 0;
	socklen_t len = sizeof(error);
	if (getsockopt(r->fd, SOL_SOCKET, SO_ERROR, &error, &len) || error) {
	    writerAway(strerror(error ? error : errno));
	    return 'T';
	}
	r->connecting = 0;
    }
    if (r->sent < r->used) {
	n = write(r->fd, r->buf + r->sent, r->used - r->sent);
	if (n > 0) {
	    r->sent += n;
	    return 0;
	}
    } else {
	int want = r->count ? r->count : 1;
	n = read(r->fd, r->replies + r->got, want - r->got);
	if (n > 0) {
	    r->got += n;
	    if (r->got < want)
		return 0;
	    for (int i = 0; i < want; ++i)
		if (r->replies[i] != 'O' && r->replies[i] != 'R' && r->replies[i] != 'T')
		    return 'T';
	    if (away) {
		logit(LOG_NOTICE, "readeroverdb: doverwriter answers again");
		away = 0;
	    }
	    return want == 1 ? r->replies[0] : 'O';
	}
    }
    if (n < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK))
	return 0;
    return 'T';
}

void
OvWriterDispatch(fd_set *rd, fd_set *wr)
{
    if (!occupied)
	return;
    long long now = millis();
    for (int i = 0; i < NSLOTS; ++i) {
	struct OvSlot *s = &slots[i];
	struct OvRequest *r = s->request;
	if (r) {
	    int ready = FD_ISSET(r->fd, rd) || FD_ISSET(r->fd, wr);
	    FD_CLR(r->fd, rd);
	    FD_CLR(r->fd, wr);
	    if (r->generation != s->selectedGeneration ||
		r->sequence != s->selectedSequence || r->owner->co_OvRequest != r)
		continue;
	    if (now < 0 || now >= r->deadline ||
		(TerminatePending && now >= r->deadline - TIMEOUT_MS + DRAIN_MS))
		r->result = 'T';
	    else if (ready)
		r->result = advance(r);
	    if (r->result) {
		r->owner->co_Func = complete;
		/* Wake just this pass, without changing global write interest. */
		FD_SET(r->owner->co_Desc->d_Fd, wr);
	    }
	}
    }
}

static void
field(struct OvRequest *r, const char *fmt, ...)
{
    va_list ap;
    int n;

    if (r->failed)
	return;
    va_start(ap, fmt);
    n = vsnprintf((char *)r->buf + FRAME + r->used, MAX_REQUEST - r->used, fmt, ap);
    va_end(ap);
    if (n < 0 || (size_t)n >= MAX_REQUEST - r->used)
	r->failed = 'R';
    else
	r->used += n + 1;
}

void
OvWriterBegin(Connection *conn, ArtNumAss *an, const char *xref, const char *id)
{
    double size = conn->co_ByteCounter > 0 ? conn->co_ByteCounter : conn->co_BytesHeader;
    struct OvRequest *r = calloc(1, sizeof(*r));

    conn->co_OvRequest = r;
    if (r)
	r->again = repeating;
    repeating = 0;
    if (r == NULL || (r->buf = malloc(MAX_REQUEST + FRAME)) == NULL)
	return;
    if (size <= 0 || size >= INT_MAX || !id) {
	r->failed = 'R';
	return;
    }
    field(r, "F");
    field(r, "%d", (int)size);
    field(r, "%d", (conn->co_Flags & COF_HEADFEED) ? conn->co_LinesHeader : conn->co_BodyLines);
    field(r, "%s", id);
    if (xref)
	field(r, "=");
    else
	field(r, "+%s", DOpts.ReaderXRefHost ? DOpts.ReaderXRefHost : "");
    for (; an; an = an->an_Next)
	field(r, "G%lld %.*s", an->an_ArtNo, an->an_GroupLen, an->an_GroupName);
}

void
OvWriterCancel(Connection *conn, artno_t number, const char *group,
	       const char *digest, const char *target)
{
    struct OvRequest *r = conn->co_OvRequest;
    if (!r || !r->buf)
	return;
    if (number < 0)
	r->failed = 'T';
    else if (!number && group) {
	field(r, "N%s %s", group, target);
	r->early = 1;
    } else if (!number)
	field(r, "P%s", target);
    else
	field(r, "C%lld %s %s %s", number, group, digest, target);
}

static void
putLength(unsigned char *p, size_t n)
{
    for (int i = 3; i >= 0; --i, n >>= 8)
	p[i] = (unsigned char)n;
}

/* Admit only a short, complete, ordinary TAKETHIS. The real parser below
 * still handles every octet, including validation and local refusals. */
static size_t
readyArticle(const char *p, size_t len)
{
    const char *start = p, *end = p + (len < 8192 ? len : 8192);
    if (len < 10 || strncasecmp(p, "TAKETHIS ", 9))
	return 0;
    for (int lines = 0; lines < 256 && p < end; ++lines) {
	const char *nl = memchr(p, '\n', end-p);
	if (!nl || nl == p || nl[-1] != '\r' || memchr(p, 0, nl-p) ||
	    memchr(p, '\r', nl-p-1))
	    return 0;
	if (*p == '.')
	    return nl-p == 2 ? nl+1-start : 0;
	if ((nl-p >= 8 && !strncasecmp(p, "Control:", 8)) ||
	    (nl-p >= 11 && !strncasecmp(p, "Supersedes:", 11)))
	    return 0;
	p = nl+1;
    }
    return 0;
}

static void
collect(Connection *conn, struct OvRequest *r)
{
    /* One bounded nonblocking read. Never wait for another frame.
     * An incomplete suffix belongs to the normal input path. */
    static char input[65536];
    MBufHead *in = &conn->co_RMBuf;
    size_t have = 0, off = 0;
    long long now = millis();
    if (now < 0 || DOpts.ReaderNocem || conn->co_Auth.dr_ReaderDef->rd_ByteLimit ||
	(conn->co_Flags & (COF_HEADFEED|COF_IHAVE|COF_TIMEOUTEND)) != COF_HEADFEED ||
	conn->co_TMBuf.mh_Bytes || conn->co_TMBuf.mh_WError || in->mh_REof ||
	in->mh_Fd < 0 || (size_t)in->mh_Bytes > sizeof(input))
	return;
    for (MBuf *m = in->mh_MBuf; m; m = m->mb_Next) {
	size_t n = m->mb_Size - m->mb_Index;
	if (n > sizeof(input)-have)
	    return;
	memcpy(input+have, m->mb_Buf+m->mb_Index, n);
	have += n;
    }
#ifdef MSG_DONTWAIT
    if (have < sizeof(input)) {
	int fd = in->mh_Fd;
	ssize_t n = recv(fd, input+have, sizeof(input)-have, MSG_DONTWAIT);
	if (n > 0) {
	    in->mh_Fd = -1;
	    MBWrite(in, input+have, n);
	    in->mh_Fd = fd;
	    have += n;
	}
    }
#endif
    r->deadline = now + TIMEOUT_MS;
    r->count = 1;
    char *first = conn->co_IHaveMsgId;
    MBufHead output = conn->co_TMBuf;
    conn->co_IHaveMsgId = NULL;
    MBInit(&conn->co_TMBuf, -1, &conn->co_MemPool, &conn->co_BufPool);
    conn->co_OvBatch = r;
    while (r->count < VECTOR && r->used < MAX_REQUEST/2 && !TerminatePending) {
	size_t n = readyArticle(input+off, have-off);
	if (!n)
	    break;
	int before = r->count;
	conn->co_FCounter = 0;
	NNCommand(conn);
	if (r->count == before) {
	    int len = conn->co_TMBuf.mh_Bytes;
	    if (len > 0 && (size_t)len < sizeof(r->deferred) &&
		conn->co_Func != NNTerminate)
		MBRead(&conn->co_TMBuf, r->deferred, len);
	    else
		r->failed = 'T';
	    break;
	}
	off += n;
    }
    conn->co_OvBatch = NULL;
    MBFree(&conn->co_TMBuf);
    conn->co_TMBuf = output;
    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
    conn->co_IHaveMsgId = first;
}

int
OvWriterFinish(Connection *conn, const char *header, int len, char *id, int ordinary)
{
    struct OvRequest *r = conn->co_OvRequest;
    int rc = 'T';
    conn->co_OvRequest = NULL;
    if (r) {
	if (r->failed)
	    rc = r->failed;
	else if (len <= 0 || (size_t)len + 1 > MAX_REQUEST - r->used)
	    rc = 'R';
	else if (r->buf) {
	    r->buf[FRAME + r->used++] = 0;
	    memcpy(r->buf + FRAME + r->used, header, len);
	    r->used += len;
	    struct OvRequest *v = conn->co_OvBatch;
	    if (v) {
		if (!ordinary || v->used + 8 + r->used > MAX_REQUEST) {
		    release(r);
		    return 'T';
		}
		unsigned char *body = v->buf + FRAME;
		if (v->count == 1) {
		    memmove(body+4, body, v->used);
		    putLength(body, v->used);
		    v->used += 4;
		}
		putLength(body+v->used, r->used);
		memcpy(body+v->used+4, r->buf+FRAME, r->used);
		v->used += 4 + r->used;
		v->extra[v->count++-1] = id;
		zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
		release(r);
		return 0;
	    }
	    if (ordinary)
		collect(conn, r);
	    if (!r->failed && conn->co_Func != NNTerminate)
		rc = submit(conn, r, id);
	    if (rc)
		freeIds(conn, r);
	}
	if (rc)
	    release(r);
    }
    return rc;
}
#endif
