
/*
 * DIABLO.C	INTERNET NEWS TRANSIT AGENT, By Matthew Dillon
 *
 * Diablo implements the news transfer portion of the INN command
 * set.  Basically ihave, check, takethis, mode stream, head, and stat.
 * Not much more.  The purpose is to transfer news as quickly and
 * as efficiently as possible.
 *
 * Diablo is a forking server.  It supports both standard non-streaming
 * ihave feeds and streaming check/takethis feeds.  In fact, it supports
 * streaming on its entire command set if you wish to use it that way.
 * It forks on every connection and is able to do history file lookups
 * and article reception in parallel.  History file updates use minimal
 * locking and take advantage of the flexibility of INN's return codes.
 *
 * An active file is not required, and processing for things such as a 
 * newsgroups file and Control messages is left for the dreaderd reader
 * process to handle.  Diablo itself is strictly a backbone 
 * redistribution/transit agent.
 *
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 * Modified 12/4/1997 to include support for compressed data streams.
 * Modifications (c) 1997, Christopher M Sedore, All Rights Reserved.
 * Modifications may be distributed freely as long as this copyright
 * notice is included without modification.
 */

#include "defs.h"
#include <poll.h>	/* lib/defs.h includes it only when USE_POLL is set */
#include <sys/resource.h>	/* getrlimit() */

#if NEED_TERMIOS
#include <sys/termios.h>
#endif

typedef struct Feed {
    struct Feed *fe_Next;
    char	*fe_Label;
    int		fe_Fd;
    int		fe_NotifyFd;
    int		fe_Delayed;
    char	*fe_Buf;
    int		fe_BufIdx;
    int		fe_BufMax;
    int		fe_Failed;
    int		fe_Lost;	/* lines dropped while the queue file fails */
    int		fe_Partial;	/* bytes of the buffer's first line that the file ends in */
} Feed;

typedef struct Retain {
    struct Retain *re_Next;
    FILE	*re_Fi;
    FILE	*re_Fo;
    int		re_What;
} Retain;

typedef struct Track {
    pid_t	tr_Pid;
    char	addr[64];
} Track;

/*
 * What pathAdd() keeps from one call to the next while it copies the Path:
 * header into diablo's own copy (D-405).
 */
typedef struct PathScan {
    int		ps_n;		/* bytes in the copy */
    int		ps_ws;		/* spaces and TABs held back, not yet in the copy */
    int		ps_wsTab;	/* one of them is a TAB */
    int		ps_cr;		/* a bare CR since the last byte of the path */
    int		ps_fold;	/* reading the white space of a fold */
    int		ps_full;	/* the copy is full, or a NUL ended it */
} PathScan;

#define PATH_LINE	0	/* the value of the Path: line */
#define PATH_FOLD	1	/* a continuation line of the header */
#define PATH_PIECE	2	/* a further piece of either */

#define RET_CLOSE	1
#define RET_PAUSE	2
#define RET_LOCK	3

/*
 * Listen backlog of the NNTP port, as READER_LISTEN_BACKLOG in
 * dreaderd/main.c: the kernel cuts it to its own limit.  Past the backlog
 * a new connection can be dropped, and the peer tries again a second or
 * more later.
 */
#define FEEDER_LISTEN_BACKLOG	65535

#define REJMSGSIZE	1024

#define MINARTSIZE      80   /* Reject articles smaller than this. This is a conservative estimate */

void DiabloServer(int passedfd);
void DoAccept(int lfd);
static void CountReadOnly(int fd);
void DoPipe(int fd);
void DoSession(int fd, int count);
void LogSession(void);
void LogSession2(void);
void DoCommand(int ufd);
static void DumpHistEnded(int status);
void DoFeedNotify(FILE *fo, char *info);
void DoListNotify(FILE *fo, char *l);
void DoStats(FILE *fo, int dt, int raw);
int LoadArticle(Buffer *bi, const char *msgid, int noWrite, int headerOnly, char *refBuf, char *artType);
int SendArticle(const char *data, int fsize, FILE *fo, int doHead, int doBody);
static int SendWireArticle(const char *art, int size, uint32 artHdrLen, FILE *fo, int doHead, int doBody);
void ArticleFileInit(void);
int ArticleFile(History *h, off_t *pbpos);
int spoolFailPause(void);
void ArticleFileCloseAll(void);
void ArticleFileCacheFlush(time_t t);
void ArticleFileIdle(Buffer *bi);
void ArticleFileClose(int i);
void ArticleFileTrunc(int artFd, off_t bpos);
void ArticleFileSetSize(int artFd);
void ngAddControl(char *nglist, int ngSize, const char *ctl);
int ctlAdd(char *control, int ctlSize, const char *s, int n);
int ngAdd(char *nglist, int ngSize, const char *s, int n, int sep, int lineEnd);
int ngAddFolded(char *nglist, int ngSize, const char *s, int n, int lineEnd);
int xrefAdd(char *xref, int *xrefLen, int xrefSize, const char *s, int n, int sep);
int pathAdd(PathScan *ps, char *d, int dsize, const char *s, int n, int how);
void writePath(time_t t, char *path);

void writeFeedOut(const char *label, const char *file, const char *msgid, const char *offSize, int rt, int headOnly, const char *artType, int lines, const char *cSize);
void flushFeeds(int justClose);
void flushFeedOut(Feed *fe);

void FeedRSet(FILE *fo);
void FeedList(FILE *fo);
void FeedCommit(FILE *fo);
void FeedAddDel(FILE *fo, char *gwild, int add);

void FinishRetain(int what);
void CloseRetain(void);
int QueueRange(const char *label, int *pqnum, int *pqarts, int *pqrun);
int countFds(fd_set *rfds);
int ArticleOpen(History *h, const char *msgid, char **pfi, int32 *rsize, int *pmart, int *pheadOnly, int *compressed);
int ArticleWhere(History *h, long long *off, long long *len, const char **why);
static int SpoolKnown(History *h, const char *msgid);

void DoArtStats(int statgroup, int which, int bytes);
void DoSpoolStats(int which);

void Kill(pid_t pid, int sig);

typedef struct TotalStatsType {
    double	ArtsReceived;
    double	ArtsTested;
    double	ArtsBytes;
    double	ArtsFed;
} TotalStatsType;

typedef struct StoreStatsType {
    double	StoreBytes;
    double	StoreCompressedBytes;
} StoreStatsType;

FeedStats	Stats;
FeedStats	*HostStats;
TotalStatsType	TtlStats;
StoreStatsType	StoreStats;

char	*HName;
char	HAddr[64] = "-";	/* the peer's address, for the session's log lines */
char	HLabel[256];
int	MaxFds = 0;
char	PipeMore[MAXFDS];	/* DoPipe() left lines in this pipe's buffer */
char	PipeReadOnly[MAXFDS];	/* this pipe's session is in ReadOnlyCount */
int	NumForks = 0;
int	ReadOnlyCount = 0;	/* sessions that take no articles in RO mode */
int	PausedCount = 0;
fd_set	RFds;
Buffer	*PipeAry[MAXFDS];
Feed	*FeBase = NULL;
Retain	*ReBase = NULL;
Track	PidAry[MAXFDS];
volatile int Exiting = 0;
int	DidFork = 0;
int	NumForksExceeded = 0;
int	TxBufSize = 0;
int	RxBufSize = 0;
int	LogCount = 0;
time_t	SessionBeg = 0;
time_t	SessionMark = 0;
int	FeedTableReady = 0;
char	*DebugLabel = NULL;
char	PeerIpName[64];
hash_t	PeerIpHash;
int	HasStatusLine = 0;
MemPool	*ParProcMemPool;
int	ReadOnlyCxn = 0;		/* Read-only client connection */
int	ReadOnlyMode = 0;		/* Server switched to RO mode */
pid_t	HostCachePid = 0;
int	HostCacheFailed = 0;	/* exit status of the last rebuild */
static pid_t DumpHistPid = 0;	/* runs "dicmd dumphist" */
time_t	SpoolAllocTime = 0;

FILE	*PathFd = NULL;
time_t	PathFdT = 0;
time_t	PathFdFileT = 0;

#define DEBUGLOG(msgid,msg) { \
    if (DebugOpt) \
	ddprintf("%d ** %-50s\t%s", (int)getpid(), (msgid ? msgid : "??"), msg); \
}

#define SETREJECT(msg) { \
    if (rejBuf) \
       snprintf(rejBuf, REJMSGSIZE, "%d %s %s", size, artType, msg); \
}

void
Usage(void)
{
    fprintf(stderr, "Usage: diablo -p pathhost [-A admin] [ -B bindip[:port] [-b fd]\n");
    fprintf(stderr, "              [-c commonpath ] [-d[#] ] [-e pcomexpire] [-F spamfilter]\n");
    fprintf(stderr, "              [-h hostname] [-M maxperremote ] [ -P [bindip:]port ]\n");
    fprintf(stderr, "              [-R rxbufsize] [-S spamopts ] [ -s statusline ]\n");
    fprintf(stderr, "              [-T txbufsize] [-V ] [ -X xrefhost ] [ -x xrefsync] [ -Z ]\n");
    fprintf(stderr, "              server\n");
    fprintf(stderr, "\n");
    fprintf(stderr, "where:\n");
    fprintf(stderr, "  -A admin         Set the reported admin email address\n");
    fprintf(stderr, "  -B bindip[:port] Set the bind interface\n");
    fprintf(stderr, "  -b fd            Pass an open socket to listen on\n");
    fprintf(stderr, "  -c commonpath    Set a common pathhost entry\n");
    fprintf(stderr, "  -d [#]           Enable debugging\n");
    fprintf(stderr, "  -e pcomexpire    Set age of history cache\n");
    fprintf(stderr, "  -F spamfilter    Set path to external spamfilter\n");
    fprintf(stderr, "  -h hostname      Set reported hostname\n");
    fprintf(stderr, "  -M maxperremote  Set max incoming concurrent connections per remote host\n");
    fprintf(stderr, "  -P [bindip:]port Set listen port\n");
    fprintf(stderr, "  -R rxbufsize     Set TCP receive buffer size port\n");
    fprintf(stderr, "  -S spamopts      Enable internal spamfilter options\n");
    fprintf(stderr, "  -s statusline    Use this area of process space to write status data\n");
    fprintf(stderr, "  -T txbufsize     Set TCP transmit buffer size port\n");
    fprintf(stderr, "  -V               Display version and exit\n");
    fprintf(stderr, "  -X xrefhost      Set hostname used in generated Xref: lines\n");
    fprintf(stderr, "  -x xrefsync      Enable/disable updating of NX field in dactive from Xref:\n");
    fprintf(stderr, "  -Z               Reject articles containing a nul (\\0) character\n");
    exit(1);
}

int
main(int ac, char **av)
{
    char *op = NULL;
    int passedfd = -1;

    /*
     * diablo waits for its child processes (sessions, the host cache, the
     * check of dspool.ctl), so it uses the default SIGCHLD handling
     */
    signal(SIGCHLD, SIG_DFL);

    /*
     * On many modern UNIX systems, buffers for stdio are not allocated
     * until the first read or write AND, generally, large buffers (like 64K)
     * are allocated.  Since we print to stdout and stderr but do not really
     * need the buffers, we make them smaller.
     */

    /*
     * The socket of -b must not be held by a log program, which the first
     * log line starts: LoadDiabloConfig() can log one already.  Options that
     * take a value are named here, as the value of another option can begin
     * with -b.
     */
    {
	int i;

	for (i = 1; i < ac; ++i) {
	    int opt = (av[i][0] == '-') ? av[i][1] : 0;
	    char *val;

	    if (opt == 0 || strchr("AbBCceFhMNPpRrSTXx", opt) == NULL)
		continue;
	    if (*(val = av[i] + 2) == 0 && (val = av[++i]) == NULL)
		break;
	    if (opt == 'b')
		(void)fcntl(strtol(val, NULL, 0), F_SETFD, FD_CLOEXEC);
	}
    }

    LoadDiabloConfig(ac, av);
    (void)hhash("x");		/* prime hash table prior to forks */

    rsignal(SIGPIPE, SIG_IGN);
    SessionBeg = SessionMark = time(NULL);

    srandom((int32)SessionBeg ^ (getpid() * 100));
    random();
    random();

    bzero(&Stats, sizeof(Stats));
    bzero(&TtlStats, sizeof(TtlStats));

    /*
     * Options
     */

    {
	int i;
	char *p;
	PathListType *pl = DOpts.PathList;

	for (i = 1; i < ac; ++i) {
	    char *ptr = av[i];

	    if (*ptr != '-') {
		if (op) {
		    fprintf(stderr, "service option specified twice (%s/%s)\n", ptr, op);
		    exit(1);
		}
		op = ptr;
		continue;
	    }
	    ptr += 2;
	    switch(ptr[-1]) {
	    case 'b':
		passedfd = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    case 'A':
	    case 'N':
		strdupfree(&DOpts.NewsAdmin, (*ptr) ? ptr : av[++i], "");
		break;
	    case 'B':
		if (*ptr == 0)
		    ptr = av[++i];
                if (*ptr == '[') {
                    char *p = strchr(ptr, ']');
                    strdupfree(&DOpts.FeederBindHost, SanitiseAddr(ptr), NULL);
                    if (p != NULL && (p = strrchr(p, ':')) != NULL)
			strdupfree(&DOpts.FeederPort, p + 1, NULL);
		} else if ((p = strrchr(ptr, ':')) != NULL) {
                    *p++ = 0;
                    strdupfree(&DOpts.FeederPort, p, NULL);
                    strdupfree(&DOpts.FeederBindHost, SanitiseAddr(ptr), NULL);
		} else {
                    strdupfree(&DOpts.FeederBindHost, SanitiseAddr(ptr), NULL);
		}
		break;
	    case 'C':
		if (*ptr == 0)
		    ++i;
		break;
	    case 'c':
		{
		    char *p = (*ptr) ? ptr : av[++i];
		    if (*p == 0) 		/* 0-length string no good */
			break;
		    if (pl == NULL) {
			pl = zalloc(&SysMemPool, sizeof(PathListType));
			DOpts.PathList = pl;
		    } else {
			pl->next = zalloc(&SysMemPool, sizeof(PathListType));
			pl = pl->next;
		    }
		    pl->pathent = strdup(p);
		    pl->pathtype = 2;
		    pl->next = NULL;
		}
		break;
	    case 'd':
		if (isdigit((int)(unsigned char)*ptr)) {
		    DebugOpt = strtol(ptr, NULL, 0);
		} else {
		    --ptr;
		    while (*ptr == 'd') {
			++DebugOpt;
			++ptr;
		    }
		}
		break;
	    case 'e':
		SetCommand(stderr, "precommittime", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'F':
		SetCommand(stderr, "feederfilter", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'h':
		SetCommand(stderr, "feederhostname", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'M':
		SetCommand(stderr, "maxconnect", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'P':
		if (*ptr == 0)
		    ptr = av[++i];
                if (*ptr == '[') {
                    char *p = strchr(ptr, ']');
                    strdupfree(&DOpts.FeederBindHost, SanitiseAddr(ptr), NULL);
                    if (p != NULL && (p = strrchr(p, ':')) != NULL)
			strdupfree(&DOpts.FeederPort, p + 1, NULL);
		} else if ((p = strrchr(ptr, ':')) != NULL) {
                    *p++ = 0;
                    strdupfree(&DOpts.FeederPort, p, NULL);
                    strdupfree(&DOpts.FeederBindHost, SanitiseAddr(ptr), NULL);
		} else {
                    strdupfree(&DOpts.FeederPort, ptr, NULL);
		}
		break;
	    case 'p':
		strdupfree(&DOpts.FeederPathHost, (*ptr) ? ptr : av[++i], "");
		if (pl == NULL) {
		    pl = zalloc(&SysMemPool, sizeof(PathListType));
		    DOpts.PathList = pl;
		} else {
		    pl->next = zalloc(&SysMemPool, sizeof(PathListType));
		    pl = pl->next;
		}
		pl->pathent = strdup(DOpts.FeederPathHost);
		pl->pathtype = 1;
		pl->next = NULL;
		break;
	    case 'R':
		RxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		if (RxBufSize != 0 && RxBufSize < 4096)
		    RxBufSize = 4096;
		break;
	    case 'r':   
		if (!*ptr)
                ptr = av[++i];
		DOpts.FeederMaxAcceptAge = TimeSpec(ptr, "d");
		if (DOpts.FeederMaxAcceptAge == -1)
		    Usage();
		break;
	    case 'S':
		SetCommand(stderr, "internalfilter", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 's':
		SetStatusLine(ptr - 2, strlen(ptr - 2));
		HasStatusLine = 1;
		break;
	    case 'T':
		TxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    case 'V':
		PrintVersion();
		break;
	    case 'X':
		SetCommand(stderr, "feederxrefhost", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'x':
		SetCommand(stderr, "feederxrefsync", (*ptr) ? ptr : av[++i], NULL);
		break;
	    case 'Z':
		SetCommand(stderr, "rejectartswithnul", "1", NULL);
		break;
	    default:
		fprintf(stderr, "unknown option: %s\n", ptr - 2);
		Usage();
	    }
	}
	if (i > ac) {
	    fprintf(stderr, "expected argument to last option\n");
	    Usage();
	}
    }
     
    if (DOpts.FeederHostName == NULL)
	SetMyHostName(&DOpts.FeederHostName);
    if (DOpts.NewsAdmin == NULL)
	SetNewsAdmin(&DOpts.NewsAdmin, DOpts.FeederHostName);
    if (*DOpts.NewsAdmin == 0) {
	free(DOpts.NewsAdmin);
	DOpts.NewsAdmin = NULL;
    }

    /*
     * For our Path: insertion
     */
    if (DOpts.FeederPathHost == NULL) {
	fprintf(stderr, "No '-p newspathname' specified\n");
	Usage();
    }

    if(DOpts.FeederXRefHost == NULL && DOpts.FeederPathHost != NULL) 
	DOpts.FeederXRefHost = DOpts.FeederPathHost;

    /*
     * The chdir is no longer required, but we do it anyway to
     * have a 'starting point' to look for cores and such.
     */
    if (chdir(PatExpand(SpoolHomePat)) < 0) {
	fprintf(stderr, "%s: chdir('%s'): %s\n", av[0],
				PatExpand(SpoolHomePat), strerror(errno));
	exit(1);
    }

    if (op == NULL) {
	fprintf(stderr, "Must specify service option: (server)\n");
	Usage();
    } else if (strcmp(op, "server") == 0) {
	DiabloServer(passedfd);
    } else {
	fprintf(stderr, "unknown service option: %s\n", op);
	Usage();
	exit(1);
    }
    return(0);
}

void
Kill(pid_t pid, int sig)
{
    if (kill(pid, sig) < 0) {
	logit(LOG_ERR, "kill pid %d (%d) failed: %s", pid, sig, strerror(errno));
    }
}

/*
 * LoadArticle()'s buffer, kept from one article to the next: a feeder
 * child has one connection.  NULL: none kept.
 */
#define ARTICLE_BUFFER_LIMIT (1024 * 1024)
static Buffer *ArticleBuffer;
static int NextArticleSize;

/*
 * A feeder child's session socket, for sigHup() (-1: none), the request to
 * end the session, and what sigAlrm() needs to tell the master about
 * read-only mode.  Set outside the handlers, so the handlers only use
 * async-signal-safe calls.
 */
static volatile sig_atomic_t SessionFd = -1;
static volatile sig_atomic_t SessionExitReq = 0;

/*
 * Articles this session could not write to the spool in a row: the spool
 * file could not be created (a full or read-only disk, no directory, an I/O
 * error, no descriptors), or writing to the open file failed (the disk
 * filled up since).  Each such
 * article is answered try-again; after SPOOL_FAIL_BACKOFF in a row the
 * session answers 400 and ends, so the peer backs off and reconnects later
 * instead of offering one article after another that cannot be stored.  The
 * session pauses for it at most once in SPOOL_FAIL_PAUSE seconds
 * (spoolFailPause()): the articles for other disks wait behind it.  A
 * stored article sets the count back to 0.  An article refused for what it
 * is, or one the history could not record, does not change it.
 */
#define SPOOL_FAIL_BACKOFF	10
#define SPOOL_FAIL_PAUSE	10
static int SpoolFailRun = 0;
static volatile sig_atomic_t ReadOnlyNotifyErr = 0;
static char MasterSockPath[sizeof(((struct sockaddr_un *)0)->sun_path)];
static char ReadOnlyMsg[64];	/* what sigAlrm() tells the master */

/*
 * In a feeder child, end the session.  The child must still flush its feed
 * pipe to the parent (otherwise feed redistribution might fail), close its
 * article files and log the session, but not here: the signal can arrive
 * while the child is inside stdio, malloc or syslog, and doing that work in
 * the handler (fflush, LogSession, exit) then waited forever on the lock
 * the interrupted code held.  So only shut the session socket down: the
 * command loop sees EOF or SessionExitReq, and the child leaves through
 * its normal exit path, as after QUIT.
 */

void
sigHup(int sigNo)
{
    if (DidFork) {
	int saved = errno;

	Exiting = 1;

	SessionExitReq = 1;
	if (SessionFd >= 0)
	    shutdown(SessionFd, SHUT_RDWR);
	errno = saved;
    } else if (Exiting == 0) {
	/*
	 * The master tells its children, as "dicmd exit" does.  Before,
	 * Exiting was set first, so this was never reached: a SIGTERM left
	 * the master waiting on a feed session that never ended.
	 */
	int i;

	Exiting = 1;
	for (i = 0; i < MAXFDS; ++i) {
	    if (PidAry[i].tr_Pid) {
		Kill(PidAry[i].tr_Pid, SIGHUP);
	    }
	}
    }
}

void
sigUsr1(int sigNo)
{
    ++DebugOpt;
}

void
sigUsr2(int sigNo)
{
    DebugOpt = 0;
}

void
sigAlrm(int sigNo)
{
    if (ReadOnlyCxn) {
	ReadOnlyMode = 1;
	if (DidFork) {
	    /* Tell the master, with async-signal-safe calls only. */
	    size_t len = strlen(ReadOnlyMsg);
	    struct sockaddr_un soun;
	    int saved = errno;
	    int ufd;

	    memset(&soun, 0, sizeof(soun));
	    soun.sun_family = AF_UNIX;
	    memcpy(soun.sun_path, MasterSockPath, sizeof(soun.sun_path));
	    if ((ufd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0 ||
		connect(ufd, (struct sockaddr *)&soun,
		    offsetof(struct sockaddr_un,
			     sun_path[strlen(soun.sun_path)+1])) < 0 ||
		write(ufd, ReadOnlyMsg, len) != (ssize_t)len) {
		/* Can't tell the master; end the session (logged later) */
		ReadOnlyNotifyErr = errno ? errno : EIO;
		if (ufd >= 0)
		    close(ufd);
		errno = saved;
		sigHup(SIGHUP);
		return;
	    }
	    close(ufd);
	    errno = saved;
	}
    } else {
	sigHup(SIGHUP);
    }
}

/*
 * DIABLOSERVER() - The master server process.  It accept()s connections
 *		    and forks off children.
 */

static char PidFile[PATH_MAX];
static int pidFileIsOurs(void);

/*
 * BecomeNews() - change the user and group of the master to news.  Only root
 * can do that: a master that another user has started keeps that user, but
 * news has to exist all the same.  Returns NULL, or what failed; the caller
 * must not go on then, as the master may still be root.
 * As root diablo has opened no log file (openLog()).  The next line that is
 * logged opens the log in diablo.config, as the user news.
 */
static const char *
BecomeNews(void)
{
    static char err[256];
    struct passwd *pw;
    struct group *gr;
    gid_t gid;

    /* a name that does not exist may leave errno as it is */
    errno = 0;
    if ((pw = getpwnam("news")) == NULL) {
	snprintf(err, sizeof(err), "getpwnam('news'): %s",
			errno ? strerror(errno) : "no such user");
	return(err);
    }
    errno = 0;
    if ((gr = getgrnam("news")) == NULL) {
	snprintf(err, sizeof(err), "getgrnam('news'): %s",
			errno ? strerror(errno) : "no such group");
	return(err);
    }
    if (geteuid() != 0)
	return(NULL);
    gid = gr->gr_gid;
    if (setgroups(1, &gid) < 0) {
	snprintf(err, sizeof(err), "Unable to set supplementary groups to news: %s",
			strerror(errno));
	return(err);
    }
    if (setgid(gid) < 0) {
	snprintf(err, sizeof(err), "Unable to set group ID to news: %s",
			strerror(errno));
	return(err);
    }
    if (setuid(pw->pw_uid) < 0) {
	snprintf(err, sizeof(err), "Unable to set user ID to news: %s",
			strerror(errno));
	return(err);
    }
    CloseLog(NULL, 1);
    OpenLog("diablo", (DebugOpt ? LOG_PERROR : 0)|LOG_PID|LOG_NDELAY);
    return(NULL);
}

/*
 * The master does not start: say why, once, and exit.  While it is still root
 * the change to the user news has failed (LogUserFailed()).
 */
static void
NotStarted(const char *why)
{
    if (geteuid() == 0) {
	if (!DebugOpt || LOG_PERROR == 0)
	    fprintf(stderr, "%s\n", why);	/* else syslog() writes it */
	LogUserFailed("not started: %s", why);
    } else {
	fprintf(stderr, "%s\n", why);
	logit(LOG_ERR, "not started: %s", why);
    }
    exit(1);
}

/*
 * The master cannot start: say why, and exit.  It has detached by then and
 * its stderr is /dev/null (unless -d), so the reason goes to the log too: as
 * news into the log that diablo.config names, or, when even that change of
 * user fails, as root into syslog.
 */
static void
StartFailed(const char *ctl, ...)
{
    char why[1024];
    va_list va;

    va_start(va, ctl);
    vsnprintf(why, sizeof(why), ctl, va);
    va_end(va);
    (void)BecomeNews();
    NotStarted(why);
}

/*
 * RaiseDescriptorLimit() - raise the soft RLIMIT_NOFILE up to the hard limit,
 * as dreaderd does (DnsQInitLimits()), but not past MAXFDS (at most
 * FD_SETSIZE): the master select()s on a pipe from each session (D-747).
 * RLIM_INFINITY is larger than any number.
 */
static void
RaiseDescriptorLimit(void)
{
    struct rlimit rl;
    rlim_t old;

    if (getrlimit(RLIMIT_NOFILE, &rl) != 0 ||
		rl.rlim_cur >= (rlim_t)MAXFDS || rl.rlim_cur >= rl.rlim_max)
	return;
    old = rl.rlim_cur;
    rl.rlim_cur = rl.rlim_max < (rlim_t)MAXFDS ? rl.rlim_max : (rlim_t)MAXFDS;
    if (setrlimit(RLIMIT_NOFILE, &rl) == 0)
	logit(LOG_NOTICE, "raised the descriptor limit from %lu to %lu",
	    (unsigned long)old, (unsigned long)rl.rlim_cur);
}

void
DiabloServer(int lfd)
{
    int ufd;
    int fdrotor = 0;

    /*
     * Detach
     */

    if (DebugOpt == 0) {
	pid_t pid = fork();

	if (pid < 0) {
	    perror("fork");
	    exit(1);
	}
	if (pid > 0) {
	    exit(0);
	}

	/*
	 * Child continues
	 */

	DDUseSyslog = 1;

	{
	    int bad = 0;

	    bad += (freopen("/dev/null", "w", stdout) == NULL);
	    bad += (freopen("/dev/null", "w", stderr) == NULL);
	    bad += (freopen("/dev/null", "r", stdin) == NULL);
	    if (bad)
		logit(LOG_ERR, "unable to redirect stdio to /dev/null");
	}
#if USE_TIOCNOTTY
	{
	    int fd = open("/dev/tty", O_RDWR);
	    if (fd >= 0) {
		ioctl(fd, TIOCNOTTY, 0);
		close(fd);
	    }
	}
#endif
	setpgid(0, 0);
    }

    /*
     * select()/signal() setup
     */

    FD_ZERO(&RFds);

    rsignal(SIGHUP, sigHup);
    rsignal(SIGINT, sigHup);
    rsignal(SIGTERM, sigHup);
    rsignal(SIGUSR1, sigUsr1);
    rsignal(SIGUSR2, sigUsr2);
    rsignal(SIGALRM, sigAlrm);

    /*
     * logs, socket setup
     */

    OpenLog("diablo", (DebugOpt ? LOG_PERROR : 0)|LOG_PID|LOG_NDELAY);

    if (lfd == -1) {
#ifdef	INET6
	int error;
	struct addrinfo hints;
	struct addrinfo *res;

	/*
	 * Open a wildcard listening socket
	 * that listens on both v6 and v4.
	 */
	memset(&hints, 0, sizeof(hints));
	hints.ai_flags = AI_PASSIVE;
	hints.ai_family = DOpts.FeederBindHost ? PF_UNSPEC : PF_INET6;
	hints.ai_socktype = SOCK_STREAM;
	error = getaddrinfo(DOpts.FeederBindHost, DOpts.FeederPort,
							&hints, &res);
	if (error != 0) {
	    StartFailed("getaddrinfo: %s:%s: %s",
			DOpts.FeederBindHost ? DOpts.FeederBindHost : "ALL",
			DOpts.FeederPort, gai_strerror(error));
	}
	if ((lfd = socket(res->ai_family, res->ai_socktype, res->ai_protocol)) < 0) {
	    StartFailed("socket: %s", strerror(errno));
	}
	/*
	 * Before the next log line, which can start a log program: that must
	 * not hold the port when diablo has ended.  main() does this for the
	 * socket of -b.
	 */
	(void)fcntl(lfd, F_SETFD, FD_CLOEXEC);
	if (!DOpts.FeederBindHost && res->ai_family == PF_INET6) {
	    int on = 0;
	    setsockopt(lfd, IPPROTO_IPV6, IPV6_V6ONLY,
		       (void *) &on, sizeof (on));
	}
#else
	struct sockaddr_in sin;

	memset(&sin, 0, sizeof(sin));

	/*
	 * listen socket for news
	 */
	memset(&sin, 0, sizeof(sin));
	if ((lfd = socket(AF_INET, SOCK_STREAM, 0)) < 0) {
	    StartFailed("socket: %s", strerror(errno));
	}
	(void)fcntl(lfd, F_SETFD, FD_CLOEXEC);	/* see above */

	sin.sin_family = AF_INET;

	/*
	 * Work out the interface to bind to
	 */
	if (DOpts.FeederBindHost == NULL) {
		sin.sin_addr.s_addr = INADDR_ANY;
	} else {
	    if (strtol(DOpts.FeederBindHost, NULL, 0) > 0) {
		sin.sin_addr.s_addr = inet_addr(DOpts.FeederBindHost);
	    } else {
		struct hostent *he;

		if ((he = gethostbyname(DOpts.FeederBindHost)) != NULL) {
		    sin.sin_addr = *(struct in_addr *)he->h_addr;
		} else {
		    StartFailed("Unknown bind host: %s", DOpts.FeederBindHost);
		}
	    }
	}
	/*
	 * Work out the port to bind to
	 */
	{
	    struct servent *sen;
	    int port;
	    if (DOpts.FeederPort == NULL) {
		DOpts.FeederPort = "nntp";
	    } else if ((port = strtol(DOpts.FeederPort, NULL, 0)) != 0) {
		sin.sin_port = htons(port);
	    } else {
		if ((sen = getservbyname(DOpts.FeederPort, "tcp")) != NULL) {
		    sin.sin_port = sen->s_port;
		} else {
		    StartFailed("Unknown service: %s", DOpts.FeederPort);
		}
	    }
	}

#endif	/* INET6 */

	{
	    int on = 1;
	    setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, (void *)&on, sizeof(on));
	    setsockopt(lfd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));
	    printf("Setsockopt\n");
	}
	if (TxBufSize) {
	    if (setsockopt(lfd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(int)) < 0) {
		logit(LOG_ERR, "setsockopt lfd %d failed: %s", lfd, strerror(errno));
	    }
	}
	if (RxBufSize) {
	    if (setsockopt(lfd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(int)) < 0) {
		logit(LOG_ERR, "setsockopt lfd %d failed: %s", lfd, strerror(errno));
	    }
	}

#ifdef INET6
	{
	    if (bind(lfd, res->ai_addr, res->ai_addrlen) < 0) {
		StartFailed("bind: %s:%s: %s",
			DOpts.FeederBindHost ? DOpts.FeederBindHost : "ALL",
			DOpts.FeederPort, strerror(errno));
	    }
	    freeaddrinfo(res);
	}
#else
	if (bind(lfd, (struct sockaddr *)&sin, sizeof(sin)) < 0) {
	    StartFailed("bind: %s:%s: %s",
			DOpts.FeederBindHost ? DOpts.FeederBindHost : "ALL",
			DOpts.FeederPort, strerror(errno));
	}
#endif
	/*
	 * I'm not clear on why this is duplicated from above.  JG20051012
	 */
	{
	    int on = 1;
	    setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, (void *)&on, sizeof(on));
	    setsockopt(lfd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));
	    printf("Setsockopt\n");
	}
	if (TxBufSize) {
	    if (setsockopt(lfd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(int)) < 0) {
		logit(LOG_ERR, "setsockopt lfd %d failed: %s", lfd, strerror(errno));
	    }
	}
	if (RxBufSize) {
	    if (setsockopt(lfd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(int)) < 0) {
		logit(LOG_ERR, "setsockopt lfd %d failed: %s", lfd, strerror(errno));
	    }
	}

#if NONBLK_ACCEPT_BROKEN
	/* HPUX is broken, see lib/config.h */
#else
	fcntl(lfd, F_SETFL, O_NONBLOCK);
#endif
    }

    if (listen(lfd, FEEDER_LISTEN_BACKLOG) < 0) {
	StartFailed("listen: %s", strerror(errno));
    }
    FD_SET(lfd, &RFds);
    if (MaxFds <= lfd)
	MaxFds = lfd + 1;

    /*
     * change my uid/gid
     */

    {
	const char *err = BecomeNews();

	if (err != NULL)
	    NotStarted(err);	/* no second try: it would hide this reason */
    }

    RaiseDescriptorLimit();

    if (DOpts.FeederBindHost != NULL &&
				strchr(DOpts.FeederBindHost, ':') != NULL)
	logit(LOG_INFO, "Listening on [%s]:%s",
			DOpts.FeederBindHost ? DOpts.FeederBindHost : "ALL",
			DOpts.FeederPort);
    else
	logit(LOG_INFO, "Listening on %s:%s",
			DOpts.FeederBindHost ? DOpts.FeederBindHost : "ALL",
			DOpts.FeederPort);

    /*
     * Upward compatibility hack - older versions of diablo create
     * the unix domain socket as root.  We have to make sure the
     * file path is cleared out so we can create the socket as user news.
     */
    remove(PatRunExpand(DiabloSocketPat));

    /*
     * Pid file <path_log>/diablo.pid, next to dreaderd.pid, so that tools
     * like diablo-ctl find this site's master even when other sites run as
     * the same user.  Removed again on a clean exit if it still names
     * this master.
     */

    {
	FILE *pf;

	if (snprintf(PidFile, sizeof(PidFile), "%s/diablo.pid",
	    PatExpand(LogHomePat)) >= (int)sizeof(PidFile)) {
	    logit(LOG_ERR, "pid file path too long");
	    PidFile[0] = 0;
	} else {
	    remove(PidFile);
	    if ((pf = PrivateFOpen(PidFile, "w", 0644)) != NULL) {
		fprintf(pf, "%d\n", (int)getpid());
		if (fclose(pf) != 0)
		    logit(LOG_ERR, "unable to write %s: %s", PidFile, strerror(errno));
	    } else {
		logit(LOG_ERR, "unable to create %s: %s", PidFile, strerror(errno));
		PidFile[0] = 0;
	    }
	}
    }

    /*
     * UNIX domain socket
     */

    {
	struct sockaddr_un soun;
	const char *sockpath;

	memset(&soun, 0, sizeof(soun));

	if ((ufd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0) {
	    StartFailed("udom-socket: %s", strerror(errno));
	}
	(void)fcntl(ufd, F_SETFD, FD_CLOEXEC);	/* not for a log program */
	soun.sun_family = AF_UNIX;

	sockpath = PatRunExpand(DiabloSocketPat);
	if (strlen(sockpath) >= sizeof(soun.sun_path)) {
	    StartFailed("socket path too long: %s", sockpath);
	}
	snprintf(soun.sun_path, sizeof(soun.sun_path), "%s", sockpath);
	remove(soun.sun_path);
	if (bind(ufd, (struct sockaddr *)&soun, offsetof(struct sockaddr_un, sun_path[strlen(soun.sun_path)+1])) < 0) {
	    StartFailed("udom-bind: %s", strerror(errno));
	}
	chmod(soun.sun_path, 0770);

#if NONBLK_ACCEPT_BROKEN
	/* HPUX is broken, see lib/config.h */
#else
	fcntl(ufd, F_SETFL, O_NONBLOCK);
#endif

	if (listen(ufd, 200) < 0) {
	    StartFailed("udom-listen: %s", strerror(errno));
	}

	FD_SET(ufd, &RFds);
	if (MaxFds <= ufd)
	    MaxFds = ufd + 1;
    }

    /*
     * Call InitPreCommit() and InitSpamFilter() to setup any shared memory
     * segments.  These need to be created and mapped prior to any forks that
     * we do.
     */

    InitPreCommit();
    SetSpamFilterOpt();
    if (DOpts.SpamFilterOpt != NULL)
	InitSpamFilter();

    /*
     * Initial load of dnewsfeeds file.  We recheck every select
     * (but it doesn't call stat() every time).  The master server
     * requires the entire file to be parsed, so we do not supply
     * a label.
     */

    LoadSpoolCtl(0, 1);		/* check spool partitions if specified */ 
    LoadNewsFeed(0, 1, NULL);
    if (NewsFeedFailed)
	StartFailed("dnewsfeeds, or a file it includes, cannot be read");

    /*
     * Nor with a diablo.hosts that is there and cannot be read: the old
     * host cache may let in a peer that was taken out of it.  Only a
     * diablo that runs already goes on with that cache.
     */
    {
	const char *path = PatLibExpand(DiabloHostsPat);
	struct stat st;

	/* not a FIFO: it is for the rebuild, and we would wait for a writer */
	if (stat(path, &st) < 0 || !S_ISFIFO(st.st_mode)) {
	    FILE *fi = fopen(path, "r");
	    char line[256];

	    /* to its end: an error behind the first block counts too */
	    while (fi != NULL && fgets(line, sizeof(line), fi) != NULL)
		;
	    if (fi == NULL ? errno != ENOENT : ferror(fi))
		StartFailed("diablo.hosts cannot be read: %s", strerror(errno));
	    if (fi != NULL)
		fclose(fi);
	}
    }

    {
	struct stat st;

	HostCachePid = LoadHostAccess(time(NULL), 1,
			DOpts.HostCacheRebuildTime, lfd, ufd, &RFds);
	if (stat(PatDbExpand(DHostsCachePat), &st) < 0) {
	    int status = -1;	/* no child, or its status is not known */

	    logit(LOG_INFO, "No host cache - waiting for build to complete");
	    while (HostCachePid > 0 &&
			waitpid(HostCachePid, &status, 0) < 0 && errno == EINTR)
		;
	    if (status != 0 && !(WIFEXITED(status) &&
				WEXITSTATUS(status) == HOSTCACHE_BUSY))
		StartFailed("no host cache, and it cannot be made");
	    HostCacheFailed = status;
	    HostCachePid = 0;	/* reaped here; let the main loop rebuild again */
	    /* if not, another process makes it now; the main loop looks again */
	    if (stat(PatDbExpand(DHostsCachePat), &st) == 0)
		logit(LOG_INFO, "Host cache rebuild complete");
	}
    }

    /* NoCeM notices left queued (after an error or a stop): to dnocem */
    if (DOpts.FeederNocem)
	(void)NocemQueueKick("feeder");

    logit(LOG_INFO, "Waiting for connections");
    /*
     * Main Loop
     */

    /* an exit waits for a dumphist too: a shutdown may count on its copy */
    while (NumForks || DumpHistPid || Exiting == 0) {
	fd_set rfds = RFds;
	int i;
	int n;
	struct timeval tv = { 5, 0 };
	time_t t;

	if (DumpHistPid && (Exiting || PausedCount))
	    tv.tv_sec = 1;	/* its end does not wake select() */

	/*
	 * A pipe DoPipe() left with lines in its buffer: select() cannot
	 * see those, so do not wait for it.  The mark is per pipe and stays
	 * until that pipe is served again: the rotor below takes ten pipes
	 * per pass and the others must not lose it.
	 */
	for (i = 0; i < MaxFds; ++i) {
	    if (PipeMore[i]) {
		tv.tv_sec = 0;
		break;
	    }
	}

	/*
	 * After a pause the history is free: a read-only session and a
	 * dumphist still read it.
	 */
	if ((ReadOnlyMode || PausedCount) &&
			NumForks == (PausedCount ? 0 : ReadOnlyCount) &&
				    !(PausedCount && DumpHistPid)) {
	    FinishRetain(RET_PAUSE);
	}

	t = time(NULL);

	LoadSpoolCtl(t, 0);	/* check spool partitions if specified */ 
	LoadNewsFeed(t, 0, NULL);
	/* a rebuild that failed is tried again after a minute (D-536) */
	if (HostCachePid < 0) {		/* fork() failed: no child */
	    HostCachePid = 0;
	    HostCacheFailed = 1;
	}
	if (HostCachePid == 0)
	    HostCachePid = LoadHostAccess(t, 0,
		(HostCacheFailed && DOpts.HostCacheRebuildTime > 60) ?
					60 : DOpts.HostCacheRebuildTime, lfd, ufd, &RFds);

	n = select(MaxFds, &rfds, NULL, NULL, &tv);

	/*
	 * DoPipe() stopped after its two lines with more in its buffer.
	 * Without this they waited until the same session wrote again or
	 * ended.
	 */
	for (i = 0; i < MaxFds; ++i) {
	    if (PipeMore[i] && i != lfd && i != ufd)
		FD_SET(i, &rfds);
	}

	if (lfd != -1 && FD_ISSET(lfd, &rfds))
	    DoAccept(lfd);
	if (ufd != -1 && FD_ISSET(ufd, &rfds))
	    DoCommand(ufd);

	/* exit this loop when either all fds have been examined, or
	 * when 10 ready pipes have been processed.
	 */
	n = 10;
	i = fdrotor;
	do {
	    if (i != lfd && i != ufd && FD_ISSET(i, &rfds)) {
		--n;
		DoPipe(i);
	    }
	    if (++i >= MaxFds)
		i = 0;
	} while (n && i != fdrotor);
	fdrotor = i;

	{
	    pid_t pid;
	    int status;

	    while ((pid = wait3(&status, WNOHANG, NULL)) > 0) {
		int i;

		DiabFilterReaped(pid);
		if (pid == HostCachePid) {
		    HostCachePid = 0;
		    HostCacheFailed = status;
		    continue;
		}
		if (pid == DumpHistPid) {
		    DumpHistEnded(status);
		    continue;
		}

		for (i = 0; i < MaxFds; ++i) {
		    if (PidAry[i].tr_Pid == pid) {
			bzero(&PidAry[i], sizeof(PidAry[0]));
		    }
		}

		/* the program of a "|prog" log that ended on its own (D-445) */
		{
		    char how[32];

		    if (WIFEXITED(status))
			snprintf(how, sizeof(how), "exit status %d", WEXITSTATUS(status));
		    else
			snprintf(how, sizeof(how), "signal %d", WTERMSIG(status));
		    (void)LogProgEnded(pid, how);
		}
	    }

	    if (pid < 0 && errno != ECHILD)
		logit(LOG_EMERG, "wait3 failed: %s", strerror(errno));
	}
	if (NumForks >= MAXFORKS || Exiting) {
	    if (NumForksExceeded == 0) {
		if (Exiting) {
		    logit(LOG_WARNING, "Exiting, waiting on children");
		} else {
		    logit(LOG_WARNING, "NumForks exceeded");
		}
		NumForksExceeded = 1;
	    }
	    if (lfd >= 0)
		FD_CLR(lfd, &RFds);
	    if (Exiting) {
		close(lfd);
		lfd = -1;
	    }
	} else {
	    if (NumForksExceeded) {
		if (NumForksExceeded == 1)
		    logit(LOG_WARNING, "NumForks ok, reaccepting");
		NumForksExceeded = 0;
	    }
	    FD_SET(lfd, &RFds);
	}
    }
    LogSession2();
    flushFeeds(0);
    ClosePathLog(1);
    CloseArtLog(1);
    DiabFilterClose(1);
    if (DOpts.SpamFilterOpt != NULL)
	TermSpamFilter();

    if (ShutdownCleanup && (strcmp(ShutdownCleanup, "NONE") != 0)) {
	/*
	 * The children are gone and the logs flushed.  The pause before
	 * the cleanup program is old behaviour it may count on; without a
	 * cleanup program there is nothing to wait for, so a stop (and a
	 * restart) no longer takes 2 s longer than it needs.
	 */
	sleep(2);
	if (system(ShutdownCleanup) != 0)
	    logit(LOG_ERR, "shutdown cleanup %s failed", ShutdownCleanup);
    }
    FinishRetain(RET_PAUSE);
    FinishRetain(RET_CLOSE);
    if (PidFile[0] && pidFileIsOurs())
	remove(PidFile);	/* last: diablo-ctl waits for this pid */
}

/*
 * pidFileIsOurs() - the pid file still names this process.  A master that
 *		     exits late must not remove the file of the master
 *		     started after it.
 */

static int
pidFileIsOurs(void)
{
    FILE *pf;
    int pid = -1;

    if ((pf = fopen(PidFile, "r")) == NULL)
	return(0);
    if (fscanf(pf, "%d", &pid) != 1)
	pid = -1;
    fclose(pf);
    return(pid == (int)getpid());
}

/*
 * DOXCLIENT()	- handle the XCLIENT command loop.
 *
 *	res has room for ressize bytes: a sockaddr_storage, or in a build
 *	without INET6 a sockaddr_in, which cannot hold an IPv6 address.  An
 *	address that does not fit is refused with a 501 like the other bad
 *	xclient lines, and the loop waits for the next line.
 */

void
DoXClient(FILE *fp, struct sockaddr *res, socklen_t ressize, char *ipst)
{
    char buf[256];
    struct addrinfo *ai, hints;
    char *addr, *p;

    xfprintf(fp, "200 %s XCLIENT session ready (DIABLO %s-%s)\r\n",
				DOpts.FeederHostName, VERS, SUBREV);
    while (1) {
	fflush(fp);
	if (fgets(buf, sizeof(buf), fp) == NULL) {
	    logit(LOG_WARNING, "unexpected EOF on XCLIENT session from %s",ipst);
	    exit(1);
	}
	if (strncasecmp(buf, "quit", 4) == 0 &&
            (buf[4] == '\r' || buf[4] == '\n')) {
		xfprintf(fp, "205 Bye.\r\n");
		fflush(fp);
		exit(0);
	}

	if (strncasecmp(buf, "xclient", 7) != 0) {
	    xfprintf(fp, "501 expected XCLIENT\r\n");
	    continue;
	}

	addr = buf + 7;
	while (*addr == ' ' || *addr == '\t')
	    addr++;
	p = addr;
	while (*p != 0 && *p != ' ' && *p != '\t' && *p != '\r' && *p != '\n')
	    p++;
	if (*p == 0 || addr == p) {
	    xfprintf(fp, "501 syntax error\r\n");
	    continue;
	}
	*p = 0;

	memset(&hints, 0, sizeof(hints));
	hints.ai_family = AF_UNSPEC;
	hints.ai_socktype = SOCK_STREAM;
	hints.ai_flags = AI_NUMERICHOST;
	if (getaddrinfo(addr, "119", &hints, &ai) != 0) {
	    xfprintf(fp, "501 syntax error\r\n");
	    continue;
	}
	/* PeerIpName and per-child address tracking are both 64 bytes. */
	if (strlen(addr) >= sizeof(PeerIpName)) {
	    freeaddrinfo(ai);
	    xfprintf(fp, "501 numeric address too long\r\n");
	    continue;
	}
	if (ai->ai_addrlen > ressize) {
	    freeaddrinfo(ai);
	    xfprintf(fp, "501 address family not supported\r\n");
	    continue;
	}
	memcpy(res, ai->ai_addr, ai->ai_addrlen);
	strncpy(ipst, addr, NI_MAXHOST);
	ipst[NI_MAXHOST-1] = 0;
	freeaddrinfo(ai);
	break;
    }
    memcpy(PeerIpName, ipst, strlen(ipst) + 1);
    bhash(&PeerIpHash, PeerIpName, strlen(PeerIpName));
    if (HasStatusLine)
	stprintf("%s", ipst);
}


/*
 * NOSESSIONREPLY() - the master could not start a session process for a
 *		new connection (fork failed).  Answer 400 like a session
 *		does during the startup delay, so the client comes back
 *		later instead of seeing the connection closed without a
 *		reply.  The master must not wait for a client: the socket
 *		is made non-blocking first, and when that fails nothing is
 *		written.  A new connection's send buffer is empty and takes
 *		the line at once; if it ever did not, the line is lost and
 *		the client only sees the close.
 */

static void
NoSessionReply(int fd)
{
    char buf[1024];
    int n = -1;

    if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
	n = snprintf(buf, sizeof(buf),
	    "400 %s: Service temporarily unavailable - Try again later - %s (DIABLO %s-%s)\r\n",
	    DOpts.FeederHostName, DOpts.NewsAdmin, VERS, SUBREV);
    if (n < 0 || n >= (int)sizeof(buf))
	n = snprintf(buf, sizeof(buf),
	    "400 %s: Service temporarily unavailable - Try again later\r\n",
	    DOpts.FeederHostName);
    if (n < 0 || n >= (int)sizeof(buf))
	return;
    if (fcntl(fd, F_SETFL, O_NONBLOCK) < 0)
	return;
    WriteBestEffort(fd, buf, n);
}

/*
 * DOACCEPT()	- accept and deal with a new connection
 */

void
DoAccept(int lfd)
{
    int fd;
    int delaylen;
    int curtime = (int)(time(NULL));
    int dt = (int)(SessionMark);
    char addrst[NI_MAXHOST];
#ifdef INET6
    struct sockaddr_storage res;
    socklen_t reslen = sizeof(res);
#else
    struct sockaddr_in asin;
    ACCEPT_ARG3_TYPE alen = sizeof(asin);
#endif

    if (Exiting)
	return;

#ifdef INET6
    if ((fd = accept(lfd, (struct sockaddr *)&res, &reslen)) >= 0) {
#else
    if ((fd = accept(lfd, (struct sockaddr *)&asin, &alen)) >= 0) {
#endif
	int fds[2] = { -1, -1 };
	int ok = 0;
	int count = 0;
	int noDelay = 1;

	/* not for a program the session starts, such as a log program (D-584) */
	(void)fcntl(fd, F_SETFD, FD_CLOEXEC);
	fcntl(fd, F_SETFL, 0);
	/* A streaming peer can wait for replies before sending more input.
	 * Do not hold a small reply for its delayed ACK of the previous one.
	 */
	if (setsockopt(fd, IPPROTO_TCP, TCP_NODELAY,
	    (void *)&noDelay, sizeof(noDelay)) < 0)
	    logit(LOG_WARNING, "Unable to set feeder TCP_NODELAY: %s",
		strerror(errno));

	/*
	 * Handle connection limit.  Note that we assume the TCP write buffer
	 * is large enough to hold our response message so the write() does
	 * not block.
	 */

	addrst[0] = 0;
	{
#ifdef INET6
	    char *st = NetAddrToSt(fd, NULL, 1, 0, 0);

	    if (st != NULL) {
		strcpy(addrst, st);
#else
	    struct sockaddr_in rsin;
	    ACCEPT_ARG3_TYPE alen = sizeof(rsin);

	    if (getpeername(fd, (struct sockaddr *)&rsin, &alen) == 0) {
		strncpy(addrst, inet_ntoa(rsin.sin_addr), sizeof(addrst) - 1);
		addrst[sizeof(addrst) - 1] = '\0';
#endif
		/* Numeric IPv4/IPv6 addresses fit both tracking buffers. */
		if (strlen(addrst) >= sizeof(PeerIpName)) {
		    logit(LOG_WARNING, "Rejecting oversized peer address: %s", addrst);
		    close(fd);
		    return;
		}
		if (DOpts.MaxPerRemote) {
		    int i;

		    for (i = 0; i < MaxFds; ++i) {
			if (strcmp(PidAry[i].addr, addrst) == 0)
			    ++count;
		    }
		    if (DOpts.MaxPerRemote > 0 && count >= DOpts.MaxPerRemote) {
			char buf[256];

			logit(
			    LOG_WARNING, 
			    "Connect Limit exceeded (from -M/diablo.config) for %s (%d)",
			    addrst,
			    count
			);
			snprintf(
			    buf, sizeof(buf),
			    "502 %s: parallel connection limit is %d\r\n",
			    DOpts.FeederHostName,
			    DOpts.MaxPerRemote
			);
			WriteBestEffort(fd, buf, strlen(buf));
			ok = -1;
		    }
		}
		memcpy(PeerIpName, addrst, strlen(addrst) + 1);
		bhash(&PeerIpHash, PeerIpName, strlen(PeerIpName));
	    } else if (DOpts.MaxPerRemote) {
		ok = -1;
	    }
	}

	SpoolAllocTime = time(NULL);
	AllocateSpools(SpoolAllocTime);

	if (ok == 0 && pipe(fds) == 0 && fds[0] < MAXFDS) {
	    pid_t pid;
	    sigset_t forkBlocked, forkSaved;
	    int forkMasked;

	    (void)fcntl(fds[0], F_SETFD, FD_CLOEXEC);
	    (void)fcntl(fds[1], F_SETFD, FD_CLOEXEC);

	    /*
	     * we MUST clear our FILE stdio so a call to
	     * exit() doesn't flush FILE structures to
	     * the wrong descriptors!
	     *
	     * WARNING WARNING!  There cannot be a single
	     * critical FILE handle open for which we may
	     * close it's underlying descriptor!
	     */

	    fflush(stdout);
	    fflush(stderr);

	    /*
	     * No SIGHUP/SIGINT/SIGTERM between the fork and the two
	     * assignments below: sigHup() in a child that does not know
	     * yet that it is one runs the master's branch, and with
	     * SessionFd unset it cannot end a blocked read.  A signal that
	     * comes in that window is delivered when the mask is restored.
	     *
	     * The master keeps them blocked until the child is in PidAry:
	     * its sigHup() signals the children it finds there, and one
	     * that is not entered yet would be missed.
	     */
	    sigemptyset(&forkBlocked);
	    sigaddset(&forkBlocked, SIGHUP);
	    sigaddset(&forkBlocked, SIGINT);
	    sigaddset(&forkBlocked, SIGTERM);
	    forkMasked = (sigprocmask(SIG_BLOCK, &forkBlocked, &forkSaved) == 0);

	    pid = fork();

	    if (pid == 0) {
		int i;
		time_t SessionCheck = SessionBeg = SessionMark = time(NULL);

		/*
		 * From here on this is a session process for the signal
		 * handlers.  Set late (after the DNS lookups and the
		 * XCLIENT dialogue), a SIGHUP in between ran the master's
		 * branch of sigHup() in the child: it signalled the pids
		 * of the copied PidAry and the child itself went on.  With
		 * SessionFd set, sigHup() shuts the socket down, which
		 * also ends a read that waits for the XCLIENT line.
		 */
		DidFork = 1;
		SessionFd = fd;
		if (forkMasked)
		    sigprocmask(SIG_SETMASK, &forkSaved, NULL);

		flushFeeds(1);	/* close feed descriptors without flushing */
		/* 0: a "|prog" log program belongs to the master (D-539) */
		CloseIncomingLog(0);
		ClosePathLog(0);
		CloseArtLog(0);
		DiabFilterClose(0);

		if (HasStatusLine)
		    stprintf("%s", addrst);

		CloseLog(NULL, 0);
		/*
		 * The loop below closes the descriptor of syslog() too: without
		 * closelog() a later syslog() writes to whatever has its number
		 * then, such as the peer's connection (D-540).
		 */
		closelog();
		CloseRetain();

		/*
		 * Not left to the loop below: MaxFds is raised for this pipe
		 * only after the fork.  A session that keeps the read end
		 * gets no error from FeedAdd() when the master is gone, and
		 * takes articles that reach no queue file.
		 */
		close(fds[0]);

		for (i = 0; i < MaxFds; ++i) {
		    if (i > 2 && i != fds[1] && i != fd && i != ZoneFd && i != BodyFilterFd && i != NphFilterFd) {
			if (PipeAry[i] != NULL) {
			    bclose(PipeAry[i], 0);
			    PipeAry[i] = NULL;
			}
			close(i);
		    }
		}

		OpenLog("diablo", (DebugOpt ? LOG_PERROR : 0)|LOG_PID|LOG_NDELAY);

		FeedFo = fdopen(fds[1], "w");
authenticate:
#ifdef INET6
		if ((HName = Authenticate(fd, (struct sockaddr *)&res, addrst, HLabel)) == NULL) {
#else
		if ((HName = Authenticate(fd, (struct sockaddr *)&asin,
						addrst, HLabel)) == NULL) {
#endif
		    FILE *fo = fdopen(fd, "w");

		    if (fo == NULL) {
			logit(LOG_CRIT, "fdopen() of socket failed");
			exit(1);
		    }
		    if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
			xfprintf(fo, "502 %s: Transfer permission denied to %s - %s (DIABLO %s-%s)\r\n",
						DOpts.FeederHostName,
						addrst,
						DOpts.NewsAdmin,
						VERS, SUBREV);
		    else
			xfprintf(fo, "502 %s: Transfer permission denied to %s\r\n",
						DOpts.FeederHostName,
						addrst);
		    logit(LOG_INFO, "Connection %d from %s (no permission)",
			fds[0],
			addrst
		    );
		    exit(0);
		}

		if (strcmp(HLabel, "%XCLIENT") == 0) {
		    FILE *fp = fdopen(fd, "r+");
		    if (fp == NULL) {
			logit(LOG_CRIT, "fdopen() of socket failed");
			exit(1);
		    }
#ifdef INET6
		    DoXClient(fp, (struct sockaddr *)&res, sizeof(res), addrst);
#else
		    DoXClient(fp, (struct sockaddr *)&asin, sizeof(asin), addrst);
#endif
		    goto authenticate;
		}

		/*
		 * The address the last Authenticate() used: since D-242 several
		 * servers of one peer can share HName (a dnewsfeeds name entry).
		 */
		snprintf(HAddr, sizeof(HAddr), "%s", addrst[0] ? addrst : "-");

		if (HLabel[0] == 0) {
		    FILE *fo = fdopen(fd, "w");

		    if (fo == NULL) {
			logit(LOG_CRIT, "fdopen() of socket failed");
			exit(1);
		    }
		    if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
			xfprintf(fo, "502 %s DIABLO Misconfiguration, label missing in dnewsfeeds, contact %s\r\n",
						DOpts.FeederHostName,
						DOpts.NewsAdmin);
		    else
			xfprintf(fo, "502 %s DIABLO Misconfiguration, label missing in dnewsfeeds\r\n",
						DOpts.FeederHostName);
		    logit(LOG_CRIT, "Diablo misconfiguration, label for %s not found in dnewsfeeds addr=%s", HName, HAddr);
		    exit(0);
		}

		if (strcmp(HLabel, "%STATS") == 0) {
		    FILE *fo = fdopen(fd, "w");
		    int dt = (int)(time(NULL) - SessionCheck);

		    if (fo == NULL) {
			logit(LOG_CRIT, "fdopen() of socket failed");
			exit(1);
		    }
		    DoStats(fo, dt, 0);
		    fflush(fo);
		    exit(0);
		}

		snprintf(MasterSockPath, sizeof(MasterSockPath), "%s",
		    PatRunExpand(DiabloSocketPat));
		snprintf(ReadOnlyMsg, sizeof(ReadOnlyMsg),
		    "child-is-readonly %d\nquit\n", (int)getpid());

		if (HasStatusLine)
		    stprintf("%s", HName);

		delaylen = FeedInDelay(HLabel);

		/* curtime < dt: the clock was set back since the start */
		if (curtime >= dt && (curtime - dt) < delaylen) {
			FILE *fo = fdopen(fd, "w");

			if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
				xfprintf(fo, "400 %s: System starting up - Try again in a few minutes - %s (DIABLO %s-%s)\r\n",
						DOpts.FeederHostName,
						DOpts.NewsAdmin,
						VERS, SUBREV);
			else
				xfprintf(fo, "400 %s: System starting up - Try again in a few minutes\r\n",
						DOpts.FeederHostName);
			logit(LOG_INFO, "System starting up: %s is delayed for %d seconds", DOpts.FeederHostName, delaylen);
			exit(0);
		}

		logit(LOG_INFO, "Connection %d from %s %s [%s]",
		    fds[0],
		    HName,
		    addrst,
		    HLabel
		);

		/*
		 * Free the parent process memory pool, which the child does not
		 * use (obviously!)
		 */

		freePool(&ParProcMemPool);

		/*
		 * Free memory used by DiabFilter as well, because it's only
		 * used in the parent.
		 */

		DiabFilter_freeMem();

		/*
		 * Simple session debugging support
		 */
		if (DebugLabel && HLabel[0] && strcmp(DebugLabel, HLabel) == 0) {
		    char path[256];
		    int tfd;

		    sprintf(path, "/tmp/diablo.debug.%d", (int)getpid());
		    DebugOpt = 1;
		    remove(path);
		    if ((tfd = open(path, O_EXCL|O_CREAT|O_TRUNC|O_RDWR, 0600)) >= 0) {
			close(tfd);
			if (freopen(path, "a", stderr) == NULL ||
			    freopen(path, "a", stdout) == NULL)
			    logit(LOG_ERR, "unable to redirect output to %s", path);
			printf("Debug label %s pid %d\n", HLabel, (int)getpid());
		    } else {
			printf("Unable to create %s\n", path);
		    }
		}

		DoSession(fd, count);
		LogSession();
		logit(LOG_INFO, "Disconnect %d from %s %s (%d elapsed)",
		    fds[0],
		    HName,
		    addrst,
		    (int)(time(NULL) - SessionBeg)
		);
		exit(0);
	    }
	    if (pid < 0) {
		logit(LOG_EMERG, "fork failed: %s", strerror(errno));
		NoSessionReply(fd);
		ok = -1;	/* the pipe was fine: no descriptor message */
	    } else {
		ok = 1;
		++NumForks;
		PidAry[fds[0]].tr_Pid = pid;
		/* The peer address length was checked before forking. */
		memcpy(PidAry[fds[0]].addr, addrst, strlen(addrst) + 1);
		/* it has the mode too: refused, or read-only by its label */
		if (ReadOnlyMode)
		    CountReadOnly(fds[0]);
		/*
		 * A shutdown that began before the child was entered here
		 * has not told it.
		 */
		if (Exiting)
		    Kill(pid, SIGHUP);
	    }
	    if (forkMasked)
		sigprocmask(SIG_SETMASK, &forkSaved, NULL);
	}
	close(fd);
	if (fds[1] >= 0)
	    close(fds[1]);

	if (ok > 0) {
	    fcntl(fds[0], F_SETFL, O_NONBLOCK);
	    FD_SET(fds[0], &RFds);
	    if (MaxFds <= fds[0])
		MaxFds = fds[0] + 1;
	} else {
	    if (fds[0] >= 0) {
		/* ok is still 0 only when the read end is at MAXFDS or above */
		if (ok == 0)
		    logit(LOG_WARNING, "Maximum file descriptors exceeded");
		close(fds[0]);
	    } else if (ok == 0 && fds[0] < 0) {
		logit(LOG_EMERG, "pipe() failed: %s", strerror(errno));
	    }
	}
    }
}

/*
 * The session on this pipe takes no articles in read-only mode.  DoPipe()
 * takes it out of the count when it ends, a new pause or readonly when it
 * begins to count anew.
 */
static void
CountReadOnly(int fd)
{
    if (!PipeReadOnly[fd]) {
	PipeReadOnly[fd] = 1;
	++ReadOnlyCount;
    }
}

/*
 * DOPIPE()	- handle data returned from our children over a pipe
 */

int 
fwCallBack(const char *hlabel, const char *msgid, const char *path, const char *offsize, int plfo, int headOnly, const char *artType, int lines, const char *cSize)
{
    writeFeedOut(hlabel, path, msgid, offsize, ((plfo > 0) ? 1 : 0), headOnly, artType, lines, cSize);
    TtlStats.ArtsFed += 1.0;
    return(0);
}

void
DoPipe(int fd)
{
    char *ptr;
    int maxCount = 2;
    int bytes;

    if (PipeAry[fd] == NULL)
	PipeAry[fd] = bopen(fd, 1);

    while ((ptr = egets(PipeAry[fd], &bytes)) != NULL && ptr != (char *)-1) {
	char *s1;

	ptr[bytes - 1] = 0;	/* replace newline with NUL */

	if (DebugOpt > 2)
	    ddprintf("%d << %*.*s", (int)getpid(), bytes, bytes, ptr);

	s1 = strtok(ptr, "\t\n");

	if (s1 == NULL)
	    continue;

	if (strncmp(s1, "SOUT", 4) == 0) {
	    char *path = strtok(NULL, "\t\n");
	    char *offsize = strtok(NULL, "\t\n");
	    const char *msgid = MsgId(strtok(NULL, "\t\n"), NULL);
	    char *nglist = strtok(NULL, "\t\n");
	    char *dist = strtok(NULL, "\t\n");
	    char *npath = strtok(NULL, "\t\n");
	    char *headOnly = strtok(NULL, "\t\n");
	    char *artType = strtok(NULL, "\t\n");
	    char *cSize = strtok(NULL, "\t\n");
	    int lines = -1;
	    long tbSize = -1;
	    int tbAlt = -1;
	    time_t tbGen = 0;

	    /* L<lines> (D-174), before cSize: see FeedAdd() */
	    if (cSize != NULL && cSize[0] == 'L') {
		lines = (int)strtol(cSize + 1, NULL, 10);
		cSize = strtok(NULL, "\t\n");
	    }
	    /*
	     * T<size>:<type>:<generation>, a binary in a text article, also
	     * before cSize: the process measured it with the dnewsfeeds of
	     * that mtime, which the master may not have loaded yet
	     */
	    if (cSize != NULL && cSize[0] == 'T') {
		char *e;

		tbSize = strtol(cSize + 1, &e, 10);
		if (*e == ':') {
		    char *g;

		    tbAlt = (int)strtol(e + 1, &g, 16);
		    if (*g == ':')
			tbGen = (time_t)strtoull(g + 1, NULL, 16);
		} else {
		    tbSize = -1;
		}
		cSize = strtok(NULL, "\t\n");
	    }

	    if (DebugOpt > 2) {
		ddprintf(
		    "%d SOUTLINE: %s %s %s %s %s HO=%s AT=%s %s\n",
		    (int)getpid(), 
		    path, 
		    offsize,
		    msgid,
		    nglist,
		    npath, 
		    headOnly != NULL ? headOnly : "",
		    artType != NULL ? artType : "",
		    cSize != NULL? cSize : ""
		);
	    }

	    if (path && offsize && msgid && nglist && npath && headOnly) {
		int spamArt = 0;

		/*
		 * Only now, with the line read to its end: loading dnewsfeeds
		 * uses strtok() too (cSize is the last field)
		 */
		if (tbGen > 0)
		    FeedConfigAtLeast(tbGen);
		bytes = 0;
		{
		    char *p;
		    if ((p = strchr(offsize, ',')) != NULL)
			bytes = strtol(p + 1, NULL, 0);
		}

		if (DOpts.FeederFilter != NULL && 
			FeedSpam(2, nglist, npath, dist, artType, bytes))
		{
		    static char loc[PATH_MAX];

		    snprintf(loc, sizeof(loc), "%s:%s", path, offsize);
		    spamArt = DiabFilter(DOpts.FeederFilter, loc, DOpts.WireFormat);
		}
		FeedWrite(1, fwCallBack, msgid, path, offsize, nglist,
				npath, dist, headOnly, artType, spamArt, lines,
				tbSize, tbAlt, cSize);
		{
		    TtlStats.ArtsBytes += (double)bytes;
		}
		TtlStats.ArtsReceived += 1.0;
		if (DOpts.FeederLogFrequency > 0 &&
		    ++LogCount >= DOpts.FeederLogFrequency) {
		    LogCount = 0;
		    LogSession2();
		}
		WritePath(npath);
		WriteArtLog(npath, bytes, artType, nglist);
	    }
	} else if (strcmp(s1, "TESTED") == 0) {
	    char *n = strtok(NULL, "\t\n");

	    if (n != NULL)
		TtlStats.ArtsTested += strtod(n, NULL);
	} else if (strncmp(s1, "FLUSH", 5) == 0) {
	    flushFeeds(0);
	}

	if (--maxCount == 0)
	    break;
    }

    /*
     * Stopped at the limit: the buffer may hold more complete lines, and
     * the main loop calls again without waiting for select().  Otherwise
     * egets() found no complete line (or EOF) and the pipe is left to
     * select() again, so an unfinished line does not make the loop spin.
     */
    PipeMore[fd] = (maxCount == 0 && ptr != NULL && ptr != (char *)-1);

    bextfree(PipeAry[fd]);	/* don't keep large buffers around */

    if (ptr == (void *)-1) {
	if (PipeAry[fd] != NULL) {
	    bclose(PipeAry[fd], 0);
	    PipeAry[fd] = NULL;
	}
	close(fd);
	FD_CLR(fd, &RFds);
	PipeMore[fd] = 0;
	/*
	 * The session is over and no longer counts for its peer's maxconnect
	 * (D-623).  The pid stays for the signals until wait3() has it.
	 */
	PidAry[fd].addr[0] = 0;
	--NumForks;
	if (PipeReadOnly[fd]) {
	    PipeReadOnly[fd] = 0;
	    --ReadOnlyCount;
	}
    }
}

/*
 * WRITEFEEDOUT()	- the master parent writes to the outgoing feed files
 * FLUSHFEEDOUT()
 */

void
writeFeedOut(const char *label, const char *file, const char *msgid, const char *offSize, int rt, int headOnly, const char *artType, int lines, const char *cSize)
{
    Feed *fe;
    char delayTime[16];
    char lineField[16];

    /*
     * locate feed
     */

    for (fe = FeBase; fe; fe = fe->fe_Next) {
	if (strcmp(label, fe->fe_Label) == 0)
	    break;
    }

    /*
     * allocate feed if not found
     */

    if (fe == NULL) {
	fe = zalloc(&ParProcMemPool, sizeof(Feed) + strlen(label) + 1);
	fe->fe_Label = (char *)(fe + 1);
	strcpy(fe->fe_Label, label);
	/*
	 * No notify socket yet, also when the open below fails: flushFeeds()
	 * closes any fe_NotifyFd >= 0, and zalloc() leaves 0, the master's
	 * stdin (D-462).
	 */
	fe->fe_NotifyFd = -1;
	/*
	 * label is a dnewsfeeds label, which has no '/' (LoadNewsFeed()
	 * rejects it, D-432): the queue file is right in the queue directory
	 */
	fe->fe_Fd = xopen(O_APPEND|O_RDWR|O_CREAT, 0644, "%s/%s",
					PatExpand(DQueueHomePat), label);
	if (fe->fe_Fd >= 0) {
	    int bsize;

	    fe->fe_Buf = pagealloc(&bsize, 1);
	    fe->fe_BufMax = bsize;
	    fe->fe_BufIdx = 0;
	    fe->fe_Failed = 0;
	    fe->fe_Lost = 0;
	    fe->fe_Partial = 0;
	    fe->fe_Delayed = IsDelayed(label);
#if 0
	    if (1) {
		int fds[2];
		char *argv[9] = { NULL };
		argv[0] = "/news/dbin/dnewslink";
		argv[1] = "dnewslink";
		argv[2] = "-bzz";
		argv[3] = "-p";
		argv[4] = "-h127.0.0.1";
		argv[5] = "-P8119";
		argv[6] = "-r-1";
		argv[7] = NULL;
		if (RunProgramPipe(fds, RPF_STDOUT, argv, NULL) > 0) {
		    fe->fe_PipeFd = fds[1];
		} else {
		    logit(LOG_ERR, "Unable to start feed pipe");
		}
	    }
#endif
	} else {
	    logit(LOG_ERR, "Unable to open/create dqueue entry for %s (%s), its articles are lost for this feed until the next flush",
							label, strerror(errno));
	}
	fe->fe_Next = FeBase;
	FeBase = fe;
    }

    /*
     * write to buffered feed, flushing buffers if there is not enough
     * room.  If the line is too long, something has gone wrong and we
     * throw it away.
     *
     * note that we cannot fill the buffer to 100%, because the trailing
     * nul (which we do not write) will overrun it.  I temporarily add 4 to
     * l instead of 3 to include the trailing nul in the calculations, but
     * subtract it off after the actual copy operation.
     */

    /*
     * fe_Fd < 0 with a buffer: the queue file failed and flushFeeds() kept
     * the lines that were not written; flushFeedOut() opens it again.
     */
    if (fe->fe_Fd >= 0 || fe->fe_Buf != NULL) {
	/* 32: " H" and " D<time>"; 12: " L<lines>" (D-174) */
	int l = strlen(file) + strlen(msgid) + strlen(offSize) + (3 + 32 + 12 + 1);

	/*
	 * cSize is the " C<size>" field.  Count it: it is not bounded by
	 * this function, and a desynchronised SOUT line can put a whole
	 * Path: value here (hundreds of bytes), which used to make the
	 * "does it fit?" test below undershoot and sprintf() run past
	 * fe_Buf.
	 */
	if (cSize != NULL && strlen(cSize) > 1)
	    l += strlen(cSize);

	/*
	 * line would be too long, even for an empty buffer?
	 */
	if (l >= fe->fe_BufMax) {
	    logit(LOG_ERR, "%s: queue line for %s is too long (%d bytes), dropped",
			fe->fe_Label,
			msgid,
			l);
	} else {
	    /*
	     * line fits in buffer with trailing nul ?
	     */
	    if (l >= fe->fe_BufMax - fe->fe_BufIdx)
		flushFeedOut(fe);

	    if (l >= fe->fe_BufMax - fe->fe_BufIdx) {
		/*
		 * The flush failed and the buffer keeps its lines for
		 * the next try, so there is no room for this one.
		 */
		++fe->fe_Lost;
		return;
	    }
	    if (fe->fe_Delayed)
		sprintf(delayTime, " D%d", (int)time(NULL));
	    else
		delayTime[0] = 0;
	    if (lines >= 0)
		snprintf(lineField, sizeof(lineField), " L%d", lines);
	    else
		lineField[0] = 0;
	    snprintf(fe->fe_Buf + fe->fe_BufIdx,
		fe->fe_BufMax - fe->fe_BufIdx,
		"%s %s %s%s%s%s%s%s\n",
		file, msgid, offSize, 
		(headOnly ? " H" : ""),
		delayTime,
		lineField,
		cSize != NULL ? " C" : "",
		cSize != NULL ? cSize : ""
	    );
	    fe->fe_BufIdx += strlen(fe->fe_Buf + fe->fe_BufIdx);
	    if (rt)
		flushFeedOut(fe);
	}
    }
}

void
flushFeeds(int justClose)
{
    Feed *fe;
    Feed **pfe = &FeBase;

    while ((fe = *pfe) != NULL) {
	if (justClose == 0)
	    flushFeedOut(fe);
	/*
	 * The file ends in the first part of a line and the rest is still
	 * in the buffer: keep the descriptor.  dspoolout renames the queue
	 * file before it asks for a flush; a file opened again by name
	 * would be a new one, and the rest of the line would land there.
	 */
	if (justClose == 0 && fe->fe_Partial && fe->fe_Fd >= 0 &&
	    fe->fe_Buf && fe->fe_BufIdx
	) {
	    if (fe->fe_NotifyFd >= 0)
		close(fe->fe_NotifyFd);
	    fe->fe_NotifyFd = -1;
	    pfe = &fe->fe_Next;
	    continue;
	}
	if (fe->fe_Fd >= 0)
	    close(fe->fe_Fd);
	fe->fe_Fd = -1;
	fe->fe_Partial = 0;
	if (fe->fe_NotifyFd >= 0)
	    close(fe->fe_NotifyFd);
	fe->fe_NotifyFd = -1;
	if (justClose == 0 && fe->fe_Buf && fe->fe_BufIdx) {
	    /*
	     * The write failed (full disk, quota, I/O error): keep the
	     * lines.  The next flush opens the queue file again and
	     * writes them.
	     */
	    pfe = &fe->fe_Next;
	    continue;
	}
	if (fe->fe_Buf)
	    pagefree(fe->fe_Buf, 1);
	fe->fe_Buf = NULL;
	*pfe = fe->fe_Next;
	zfree(&ParProcMemPool, fe, sizeof(Feed) + strlen(fe->fe_Label) + 1);
    }
}

void
flushFeedOut(Feed *fe)
{
    const char *removed = NULL;

    /*
     * The file has been removed since: dspoolout renamed it and dnewslink
     * was done with it before the flush came.  Nothing reads what is
     * written there now, so the lines go to the queue file of now.  If the
     * file ends in the first part of a line (fe_Partial bytes), that line is
     * written again as a whole.
     */
    if (fe->fe_BufIdx && fe->fe_Fd >= 0) {
	struct stat st;

	if (fstat(fe->fe_Fd, &st) == 0 && st.st_nlink == 0) {
	    removed = fe->fe_Partial ?
		"with a line cut, writing the line again" :
		"before a flush, going on in a new one";
	    close(fe->fe_Fd);
	    fe->fe_Fd = -1;
	    fe->fe_Partial = 0;
	}
    }
    /*
     * No queue file: it was removed (above), or flushFeeds() kept the lines
     * after a failed write.  A failure is logged once, here or below, until
     * the feed is written again.
     */
    if (fe->fe_BufIdx && fe->fe_Buf && fe->fe_Fd < 0) {
	fe->fe_Fd = xopen(O_APPEND|O_RDWR|O_CREAT, 0644, "%s/%s",
				PatExpand(DQueueHomePat), fe->fe_Label);
	if (fe->fe_Fd >= 0) {
	    if (removed != NULL)
		logit(LOG_NOTICE, "%s: queue file was removed %s",
						fe->fe_Label, removed);
	} else if (fe->fe_Failed == 0) {
	    fe->fe_Failed = 1;
	    logit(LOG_ERR, "Unable to open/create dqueue entry for %s (%s)",
						fe->fe_Label, strerror(errno));
	}
    }
    if (fe->fe_BufIdx && fe->fe_Buf && fe->fe_Fd >= 0) {
	/*
	 * flush buffer.  If the write fails, we undo it to ensure
	 * that we do not get garbaged feed files, and keep the buffer:
	 * the next flush tries again.
	 */
	int off = fe->fe_Partial;
	int len = fe->fe_BufIdx - off;
	int n = write(fe->fe_Fd, fe->fe_Buf + off, len);
	int werr = errno;
	int all = (n == len);
	if (fe->fe_NotifyFd != -1) {
	    if (write(fe->fe_NotifyFd, &n, 1) < 0 && errno != EAGAIN) {
		close(fe->fe_NotifyFd);
		fe->fe_NotifyFd = -1;
	    }
	}
	if (n >= 0 && n != len) {
	    if (ftruncate(fe->fe_Fd, lseek(fe->fe_Fd, 0L, 1) - n) < 0) {
		int done = off + n;	/* bytes of the buffer in the file */
		int ls = done;		/* start of the line done is in */

		logit(LOG_ERR, "%s: queue file truncate failed: %s",
					fe->fe_Label, strerror(errno));
		/*
		 * The n bytes stay in the file, so they must not be
		 * written again.  The whole lines among them leave the
		 * buffer.  A line they end inside stays as a whole, and
		 * fe_Partial says how much of it the file has: the retry
		 * goes on exactly there, in this same file (see
		 * flushFeeds()), or writes the line again if the file is
		 * gone by then.
		 */
		while (ls > 0 && fe->fe_Buf[ls - 1] != '\n')
		    --ls;
		memmove(fe->fe_Buf, fe->fe_Buf + ls, fe->fe_BufIdx - ls);
		fe->fe_BufIdx -= ls;
		fe->fe_Partial = done - ls;
	    }
	}
	if (!all) {
	    if (fe->fe_Failed == 0) {
		fe->fe_Failed = 1;
		logit(LOG_ERR, "failure writing to feed %s (%s), will retry",
		    fe->fe_Label,
		    (n < 0) ? strerror(werr) : "short write");
	    }
	    return;
	}
	if (fe->fe_Failed) {
	    logit(LOG_NOTICE, "feed %s is written again, %d queue lines lost",
						fe->fe_Label, fe->fe_Lost);
	    fe->fe_Failed = 0;
	    fe->fe_Lost = 0;
	}
	fe->fe_Partial = 0;
	fe->fe_BufIdx = 0;
    }
}

/*
 * DOSESSION()	- a child process to handle a diablo connection
 */

void
DoSession(int fd, int count)
{
    Buffer *bi;
    FILE *fo;
    char *buf;
    int headerOnly = 0;
    int syntax = 0;
    int unimp = 0;
    int nfd;
    int bytes;

    /*
     * reinitialize random generator
     */

    srandom((int32)random() ^ (getpid() * 100) ^ (int32)time(NULL));

    /*
     * Fixup pipe
     */

    {
	nfd = dup(fd);
	if (nfd < 0) {
	    logit(LOG_CRIT, "DoSession: dup()");
	    exit(1);
	}
	(void)fcntl(nfd, F_SETFD, FD_CLOEXEC);	/* dup() does not copy it */
	bi = bopen(nfd, DOpts.FeederBufferSize);
	fo = fdopen(fd, "w");

	if (bi == NULL || fo == NULL) {
	    logit(LOG_CRIT, "DoSession() bopen failure");
	    exit(1);
	}
	SessionFd = fd;		/* for sigHup() */
    }
    if (PausedCount) {
	if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
	    xfprintf(fo, "502 %s: System currently paused - %s (DIABLO %s-%s)\r\n",
						DOpts.FeederHostName,
						DOpts.NewsAdmin,
						VERS, SUBREV);
	else
	    xfprintf(fo, "502 %s: System currently paused\r\n",
						DOpts.FeederHostName);
	fflush(fo);
	exit(0);
    }

    LoadNewsFeed(0, 1, HLabel);	/* free old memory and load only our label */

    /*
     * incomingpriority of the label.  This was done right after the fork,
     * when the label is not known yet (Authenticate() fills it in later, in
     * this process), so it never had an effect.  Here the label is final,
     * XCLIENT included, and the feed table holds this label only.
     */
    {
	int prio = FeedPriority(HLabel);

	if (prio > 0)
	    NiceBestEffort(prio);
    }

    ConfigNewsFeedSockOpts(HLabel, nfd, fd);

    if (ReadOnlyMode && !FeedReadOnly(HLabel)) {
	xfprintf(fo, "502 %s DIABLO is currently in read-only mode\r\n",
		DOpts.FeederHostName);
	fflush(fo);
	exit(0);
    }

    HistoryOpen(NULL, 0);

    switch(FeedValid(HLabel, &count)) {
    case FEED_VALID:
	break;
    case FEED_MAXCONNECT:
	xfprintf(fo, "502 %s DIABLO parallel connection limit is %d\r\n",
	    DOpts.FeederHostName,
	    count
	);
	logit(
	    LOG_WARNING, 
	    "Connect Limit exceeded (from dnewsfeeds) for %s addr=%s", HName, HAddr
	);
	fflush(fo);
	exit(0);
	/* not reached */
    case FEED_MISSINGLABEL:
	if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
	    xfprintf(fo, "502 %s DIABLO misconfiguration, label missing in dnewsfeeds, contact %s\r\n",
						DOpts.FeederHostName,
						DOpts.NewsAdmin);
	else
	    xfprintf(fo, "502 %s DIABLO misconfiguration, label missing in dnewsfeeds\r\n",
						DOpts.FeederHostName);
	logit(LOG_CRIT, "Diablo misconfiguration, label %s not found in dnewsfeeds", HLabel);
	fflush(fo);
	exit(0);
	/* not reached */
    }

    ArticleFileInit();		/* initialize article file cache	   */
    ReadOnlyCxn = FeedReadOnly(HLabel);
				/* force read-only?			   */

    if ((DOpts.FeederActiveEnabled && (DOpts.FeederXRefSync || DOpts.FeederXRefSlave == 0)) || DOpts.FeederActiveDrop)
	InitDActive(ServerDActivePat); /* initialize dactive.kp if enabled   */

    bzero(&Stats, sizeof(Stats));
    switch (DOpts.FeederRTStats) {
	case RTSTATS_NONE:
		HostStats = NULL;
		break;
	case RTSTATS_LABEL:
		HostStats = FeedStatsFindSlot(HLabel);
		break;
	case RTSTATS_HOST:
		HostStats = FeedStatsFindSlot(HName);
		break;
    }
    if (HostStats != NULL) {
	LockFeedRegion(HostStats, XLOCK_EX, FSTATS_IN);
	++HostStats->RecStats.ConnectCnt;
	if (HostStats->RecStats.TimeStart == 0)
	    HostStats->RecStats.TimeStart = time(NULL);
	LockFeedRegion(HostStats, XLOCK_UN, FSTATS_IN);
	LockFeedRegion(HostStats, XLOCK_EX, FSTATS_SPOOL);
	++HostStats->SpoolStats.ConnectCnt;
	if (HostStats->SpoolStats.TimeStart == 0)
	    HostStats->SpoolStats.TimeStart = time(NULL);
	LockFeedRegion(HostStats, XLOCK_UN, FSTATS_SPOOL);
    }
    bzero(&StoreStats, sizeof(StoreStats));

    /*
     * print header, start processing commands
     */

    if (DOpts.DisplayAdminVersion && DOpts.NewsAdmin != NULL)
	xfprintf(fo, "%d %s NNTP Service Ready - %s (DIABLO %s-%s)\r\n",
					ReadOnlyCxn ? 201 : 200,
					DOpts.FeederHostName,
					DOpts.NewsAdmin,
					VERS, SUBREV);
    else
	xfprintf(fo, "%d %s NNTP Service Ready\r\n",
					ReadOnlyCxn ? 201 : 200,
					DOpts.FeederHostName);
    fflush(fo);

    while (!SessionExitReq) {
	char *cmd;

	if (SpoolFailRun >= SPOOL_FAIL_BACKOFF) {
	    logit(LOG_NOTICE, "%s: %d articles in a row could not be written to the spool, asking the peer to back off addr=%s",
		HName, SpoolFailRun, HAddr);
	    xfprintf(fo, "400 %s: cannot write to the spool, try again later\r\n",
		DOpts.FeederHostName);
	    fflush(fo);
	    break;
	}
	ArticleFileIdle(bi);
	/* with its length, so a NUL byte in the line can be seen */
	if ((buf = bgets(bi, &bytes)) == NULL || buf == (char *)-1)
	    break;
	if (bytes <= 0 || buf[bytes - 1] != '\n') {
	    /* the buffer is full without a newline */
	    logit(LOG_ERR, "Line buffer overflow fd %d", nfd);
	    /* what follows is the rest of the line: end here (RFC 3977 3.2.1) */
	    xfprintf(fo, "400 Line too long\r\n");
	    fflush(fo);
	    break;
	}
	buf[bytes - 1] = 0;


	if (DebugOpt > 2) {
	    ddprintf("%d << %s", (int)getpid(), buf);
	}

	/* a NUL byte in the command line: 501, not cut there (RFC 3977 3.2.1) */
	if (memchr(buf, 0, bytes - 1) != NULL) {
	    xfprintf(fo, "501 Syntax error: NUL byte in the command line\r\n");
	    fflush(fo);
	    /*
	     * A TAKETHIS is followed by its article without waiting for an
	     * answer (RFC 4644 2.5.2): read and drop it, as for the other
	     * refused TAKETHIS, or its lines would be taken for commands.
	     */
	    {
		/* the keyword as strtok() below finds it: after blanks, tabs, CR */
		const char *kw = buf + strspn(buf, " \t\r");

		if (strcspn(kw, " \t\r") == 8 && strncasecmp(kw, "takethis", 8) == 0)
		    LoadArticle(bi, "<>", 1, headerOnly, NULL, NULL);
	    }
	    continue;
	}

	/*
	 * A long-lived connection takes dnewsfeeds changes (GLOBAL and
	 * IFILTER entries, its own label) within a minute, before this
	 * command is answered, also when all its offers are refused.  It
	 * is loaded only here, so one version of it decides about the
	 * whole command and its article.  All labels (hlabel NULL): a
	 * label-only load would use up the minute's check, and an article
	 * would be measured with the largest textbinary limit of the
	 * master's older file.  LoadNewsFeed() uses strtok(): call it
	 * before the command line is split.
	 */
	LoadNewsFeed(time(NULL), 0, NULL);

	/*
	 * Without its label the connection has no filter and offerfilter
	 * lines left.  A new connection is refused then, so this one ends
	 * (D-478).
	 */
	{
	    int none = 0;	/* maxconnect was checked at the start */

	    if (FeedValid(HLabel, &none) == FEED_MISSINGLABEL) {
		logit(LOG_NOTICE, "%s: label %s is no longer in dnewsfeeds, closing the connection addr=%s",
		    HName, HLabel, HAddr);
		xfprintf(fo, "400 %s: feed configuration changed, closing the connection\r\n",
		    DOpts.FeederHostName);
		fflush(fo);
		break;
	    }
	}

	cmd = strtok(buf, " \t\r\n");

	if (cmd == NULL)
	    continue;

	if (ReadOnlyCxn && (strcasecmp(cmd, "ihave") == 0)) {
	    xfprintf(fo, "480 Read-only connection.\r\n");
	} else if (strcasecmp(cmd, "ihave") == 0) {
	    const char *msgidbuf = "";
	    const char *msgarg = strtok(NULL, "\r\n");
	    const char *msgid = MsgId(msgarg, &msgidbuf);
	    int pre = 0;

	    DoArtStats(STATS_OFFERED, STATS_IHAVE, 0);

	    /*
	     * The PreCommit cache also doubles as a recent history 'hit'
	     * cache, so check it first.
	     */

	    if (msgarg == NULL || msgarg[strspn(msgarg, " \t")] == 0) {
		xfprintf(fo, "501 Syntax error: message-id required\r\n");
	    } else if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "435 %s Bad Message-ID\r\n", ReplyEcho(msgidbuf));
	    } else if (ArtHashIsFiltered(msgid)) {
		LogIncoming("%s - %s %s", HLabel, msgid, "IFILTER");
		xfprintf(fo, "435 %s\r\n", msgid);
		DoArtStats(STATS_REFUSED, STATS_REF_IFILTHASH, 0);
	    } else
#if DO_PCOMMIT_POSTCACHE
	    if ((pre = PreCommit(msgid, PC_PRECOMM)) < 0) {
		if (pre < -1 && !FeedPrecommitReject(HLabel)) {
		    xfprintf(fo, "436 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_PRECOMMIT, 0);
		} else {
		    xfprintf(fo, "435 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_POSTCOMMIT, 0);
		}
	    } else if (HistoryLookup(msgid, NULL) == 0) {
#if USE_PCOMMIT_RW_MAP
		(void)PreCommit(msgid, PC_POSTCOMM);
#endif
		xfprintf(fo, "435 %s\r\n", msgid);
		DoArtStats(STATS_REFUSED, STATS_REF_HISTORY, 0);
#else /* !DO_PCOMMIT_POSTCACHE */
	    if (HistoryLookup(msgid, NULL) == 0
	    ) {
		xfprintf(fo, "435 %s\r\n", msgid);
		DoArtStats(STATS_REFUSED, STATS_REF_HISTORY, 0);
	    } else if ((pre = PreCommit(msgid, PC_PRECOMM)) < 0) {
		if (pre < -1 && !FeedPrecommitReject(HLabel)) {
		    xfprintf(fo, "436 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_PRECOMMIT, 0);
		} else {
		    xfprintf(fo, "435 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_POSTCOMMIT, 0);
		}
#endif  /* DO_PCOMMIT_POSTCACHE */
#if USE_OFFER_FILTER
	    } else if (OfferIsFiltered(HLabel, msgid)) {
		/* reserved just above: give it free for the other connections */
		(void)PreCommit(msgid, PC_DELCOMM);
		xfprintf(fo, "435 %s Unwanted\r\n", ReplyEcho(msgidbuf));
		DoArtStats(STATS_REFUSED, STATS_REF_BADMSGID, 0);
#endif  /* USE_OFFER_FILTER */
	    } else {	/* Not found in history or pre/post commit cache */
		int r;
		char rejMsg[REJMSGSIZE];
		char artType[10] = "";

		rejMsg[0] = 0;

		xfprintf(fo, "335 %s\r\n", msgid);
		fflush(fo);
		switch((r = LoadArticle(bi, msgid, 0, headerOnly, rejMsg, artType))) {
		case RCOK:
		    xfprintf(fo, "235\r\n");	/* article posted ok	*/
		    break;
		case RCALREADY:
		    /*
		     * see RELEASE_NOTES V1.16-test8.  435 changed to 437.
		     */
		    LogIncoming("%s - %s %s", HLabel, msgid, "Duplicate");
		    xfprintf(fo, "437 Duplicate\r\n");	/* already have it */
#ifdef NOTDEF
		    xfprintf(fo, "435\r\n");	/* already have it	*/
#endif
		    break;
		case RCTRYAGAIN:
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "436 I/O error, try again later\r\n");
		    break;
		case RCREJECT:
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "437 Rejected %s\r\n", rejMsg);
		    break;
		case RCERROR:
		    /*
		     * protocol error during transfer (e.g. no terminating .)
		     */
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "436 Protocol error, missing terminator\r\n");
		    break;
		default:
		    /*
		     * An I/O error of some sort (e.g. disk full).
		     */
		    LogIncoming("%s - %s %s", HLabel, msgid, strerror(-r));
                    logit(LOG_ERR, "%-20s %s code 400 File Error: %s addr=%s",
                        HName,
                        msgid,
                        strerror(-r),
                        HAddr
                    ); 
		    LogSession();
		    sleep(30);	/* reduce remote reconnection rate */
		    xfprintf(fo, "400 File Error: %s\r\n", strerror(-r));
		    fflush(fo);
		    ArticleFileCloseAll();
		    ClosePathLog(1);
		    CloseArtLog(1);
		    DiabFilterClose(0);
		    sleep(5);
		    exit(1);
		    break;	/* not reached */
		}
	    }
	} else if (ReadOnlyCxn && (strcasecmp(cmd, "check") == 0)) {
	    xfprintf(fo, "480 Read-only connection.\r\n");
	} else if (strcasecmp(cmd, "check") == 0) {
	    const char *msgidbuf = "";
	    const char *msgarg = strtok(NULL, "\r\n");
	    const char *msgid = MsgId(msgarg, &msgidbuf);
	    int pre = 0;

	    DoArtStats(STATS_OFFERED, STATS_CHECK, 0);

	    /*
	     * The PreCommit cache may also double as a recent history 'hit'
	     * cache, so check it first in that case. 
	     */

	    if (msgarg == NULL || msgarg[strspn(msgarg, " \t")] == 0) {
		xfprintf(fo, "501 Syntax error: message-id required\r\n");
	    } else if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "438 %s Bad Message-ID\r\n", ReplyEcho(msgidbuf));
		DoArtStats(STATS_REFUSED, STATS_REF_BADMSGID, 0);
	    } else if (ArtHashIsFiltered(msgid)) {
		LogIncoming("%s - %s %s", HLabel, msgid, "IFILTER");
		xfprintf(fo, "438 %s\r\n", msgid);
		DoArtStats(STATS_REFUSED, STATS_REF_IFILTHASH, 0);
	    } else
#if DO_PCOMMIT_POSTCACHE
	    if ((pre = PreCommit(msgid, PC_PRECOMM)) < 0) {
		if (pre < -1 && !FeedPrecommitReject(HLabel)) {
		    xfprintf(fo, "431 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_PRECOMMIT, 0);
		} else {
		    xfprintf(fo, "438 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_POSTCOMMIT, 0);
		}
	    } else if (HistoryLookup(msgid, NULL) == 0) {
#if USE_PCOMMIT_RW_MAP
		(void)PreCommit(msgid, PC_POSTCOMM);
#endif
		xfprintf(fo, "438 %s\r\n", msgid);
		DoArtStats(STATS_REFUSED, STATS_REF_HISTORY, 0);
#else  /* !DO_PCOMMIT_POSTCACHE */
	    if (HistoryLookup(msgid, NULL) == 0
	    ) {
		xfprintf(fo, "438 %s\r\n", msgid);
		(void)PreCommit(msgid, PC_POSTCOMM);
		DoArtStats(STATS_REFUSED, STATS_REF_HISTORY, 0);
	    } else if ((pre = PreCommit(msgid, PC_PRECOMM)) < 0) {
		if (pre < -1 && !FeedPrecommitReject(HLabel)) {
		    xfprintf(fo, "431 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_PRECOMMIT, 0);
		} else {
		    xfprintf(fo, "438 %s\r\n", msgid);
		    DoArtStats(STATS_REFUSED, STATS_REF_POSTCOMMIT, 0);
		}
#endif  /* DO_PCOMMIT_POSTCACHE */
#if USE_OFFER_FILTER
	    } else if (OfferIsFiltered(HLabel, msgid)) {
		/* reserved just above: give it free for the other connections */
		(void)PreCommit(msgid, PC_DELCOMM);
		xfprintf(fo, "438 %s Unwanted\r\n", ReplyEcho(msgidbuf));
		DoArtStats(STATS_REFUSED, STATS_REF_BADMSGID, 0);
#endif  /* USE_OFFER_FILTER */
	    } else {
		xfprintf(fo, "238 %s\r\n", msgid);
	    }
	} else if (ReadOnlyCxn && (strcasecmp(cmd, "takethis") == 0)) {
	    const char *msgid = MsgId(strtok(NULL, "\r\n"), NULL);

	    xfprintf(fo, "480 Read-only connection.\r\n");
	    fflush(fo);
	    /*
	     * The article follows the command; read and discard it, or
	     * its lines would be taken for commands.
	     */
	    LoadArticle(bi, msgid, 1, headerOnly, NULL, NULL);
	} else if (strcasecmp(cmd, "takethis") == 0) {
	    const char *msgidbuf = "";
	    const char *msgarg = strtok(NULL, "\r\n");
	    const char *msgid = MsgId(msgarg, &msgidbuf);
	    int r;
	    int alreadyResponded = 0;
	    char rejMsg[REJMSGSIZE];
	    char artType[10] = "";

	    rejMsg[0] = 0;

	    if (msgarg == NULL || msgarg[strspn(msgarg, " \t")] == 0 ||
						strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "501 Syntax error: message-id required\r\n");
		fflush(fo);
		LoadArticle(bi, msgid, 1, headerOnly, NULL, NULL);
		r = RCALREADY;
		alreadyResponded = 1;
	    }
	    if (!alreadyResponded) {
		DoArtStats(0, STATS_TAKETHIS, 0);
		if (ArtHashIsFiltered(msgid)) {
		    LogIncoming("%s - %s %s", HLabel, msgid, "IFILTER");
		    xfprintf(fo, "439 %s\r\n", msgid);
		    fflush(fo);
		    LoadArticle(bi, msgid, 1, headerOnly, NULL, NULL);
		    r = RCALREADY;
		    alreadyResponded = 1;
		} else if (HistoryLookup(msgid, NULL) == 0) {
		    LogIncoming("%s - %s %s", HLabel, msgid, "Duplicate");
		    xfprintf(fo, "439 %s\r\n", msgid);
		    fflush(fo);
		    LoadArticle(bi, msgid, 1, headerOnly, NULL, NULL);
		    r = RCALREADY;
		    alreadyResponded = 1;
		} else {
		    r = LoadArticle(bi, msgid, 0, headerOnly, rejMsg, artType);
		}
	    }

	    if (alreadyResponded == 0) {
		switch(r) {
		case RCOK:
		    xfprintf(fo, "239 %s\r\n", msgid);	/* thank you */
		    break;
		case RCALREADY:
		    /* already have it or do not requeue it */
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "439 %s %s\r\n", msgid, rejMsg);
		    break;
		case RCTRYAGAIN:
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "431 %s %s\r\n", msgid, rejMsg);
		    break;
		case RCREJECT:
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "439 %s %s\r\n", msgid, rejMsg);
		    break;
		case RCERROR:
		    /* article failed due to something, do not req */
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    xfprintf(fo, "431 %s %s\r\n", msgid, rejMsg);
		    break;
		default:
		    /*
		     * An I/O error of some sort (e.g. disk full).
		     */
		    strcat(rejMsg, ", ");
		    strcat(rejMsg, strerror(-r));
		    LogIncoming("%s - %s %s", HLabel, msgid, rejMsg);
		    logit(LOG_ERR, "%-20s %s code 400 File Error: %s addr=%s",
			HName,
			msgid,
			strerror(-r),
			HAddr
		    ); 
		    LogSession();
		    sleep(30);	/* reduce remote reconnection rate */
		    xfprintf(fo, "400 File Error: %s %s, %s\r\n", msgid, rejMsg, strerror(-r));
		    fflush(fo);
		    ArticleFileCloseAll();
		    ClosePathLog(1);
		    CloseArtLog(1);
		    DiabFilterClose(0);
		    sleep(5);
		    exit(1);
		    break;	/* not reached */
		}
	    }
	} else if (strcasecmp(cmd, "whereis") == 0 && FeedWhereIs(HLabel)) {
	    const char *msgid = MsgId(strtok(NULL, " \t\r\n"), NULL);
	    const char *how = strtok(NULL, " \t\r\n");
	    History h = { 0 };	/* HistoryLookup() fills it only on a hit */

	    if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "443 Bad Message-ID\r\n");
	    } else if (HistoryLookup(msgid, &h) == 0 && !H_EXPIRED(h.exp)) {
		char path[PATH_MAX];
		long long woff = 0;
		long long wlen = 0;
		const char *why = "its spool object is not in dspool.ctl";
		int known = SpoolKnown(&h, msgid);	/* before its path */

		if (how != NULL && strncmp(how, "REL", 3) == 0)
		    ArticleFileName(path, sizeof(path), &h, ARTFILE_FILE_REL);
		else
		    ArticleFileName(path, sizeof(path), &h, ARTFILE_FILE);
		if (known && ArticleWhere(&h, &woff, &wlen, &why) == 0)
		    xfprintf(fo, "223 0 whereis %s in %s offset %lld length %lld\r\n", msgid, path, woff, wlen);
		else
		    xfprintf(fo, "503 whereis %s: %s, use ARTICLE\r\n", msgid, why);
	    } else {
		if (H_EXPIRED(h.exp) && h.iter != (unsigned short)-1) {
		    xfprintf(fo, "430 Article expired\r\n");
		} else {
		    xfprintf(fo, "430 Article not found\r\n");
		}
	    }
	} else if (strcasecmp(cmd, "xrectime") == 0) {
	    const char *msgid = MsgId(strtok(NULL, "\r\n"), NULL);
	    History h = { 0 };	/* HistoryLookup() fills it only on a hit */

	    if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "443 Bad Message-ID\r\n");
	    } else if (HistoryLookup(msgid, &h) == 0 && !H_EXPIRED(h.exp)) {
		xfprintf(fo, "223 %lld\r\n", (long long)h.gmt * 60);
	    } else {
		if (H_EXPIRED(h.exp) && h.iter != (unsigned short)-1) {
		    xfprintf(fo, "430 Article expired\r\n");
		} else {
		    xfprintf(fo, "430 Article not found\r\n");
		}
	    }
	} else if (strcasecmp(cmd, "head") == 0 ||
		   strcasecmp(cmd, "body") == 0 ||
		   strcasecmp(cmd, "article") == 0
	) {
	    const char *msgid = MsgId(strtok(NULL, " \t\r\n"), NULL);
	    const char *fetchopt = strtok(NULL, " \t\r\n");
	    char *data = NULL;
	    int32 fsize = 0;
	    int pmart = 0;
	    int headOnly = 0;
	    int compressed = 0;
	    uint32 maxage = 0;
	    int error = 0;
	    History h;
	    enum ArtState { AS_ARTICLE, AS_BODY, AS_HEAD } as = AS_HEAD;

	    switch(cmd[0]) {
	    case 'b':
	    case 'B':
		as = AS_BODY;
		break;
	    case 'a':
	    case 'A':
		as = AS_ARTICLE;
		break;
	    default:	/* default, must be AS_HEAD */
		as = AS_HEAD;
		break;
	    }
	    h.exp = 0;

	    if (fetchopt && *fetchopt) {
		char *optptr = (char *)fetchopt;
		while (*optptr) {
		    switch(*optptr) {
		        case 'a':
			    maxage = strtoul(optptr + 1, &optptr, 10);
			    break;
			default:
			    optptr++;
			    error++;
			    break;
		    }
		}
	    }
	    if (error) {
		xfprintf(fo, "443 Bad Command Options\r\n");
	    } else if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "443 Bad Message-ID\r\n");
		switch(as) {
		case AS_BODY:
		    DoSpoolStats(STATS_S_BODYERR);
		    break;
		case AS_ARTICLE:
		    DoSpoolStats(STATS_S_ARTICLEERR);
		    break;
		default:
		    DoSpoolStats(STATS_S_HEADERR);
		    break;
		}
	    } else if (HistoryLookup(msgid, &h) == 0 && !H_EXPIRED(h.exp)) {
		if (!SpoolKnown(&h, msgid) ||
		    ArticleOpen(&h, msgid, &data, &fsize, &pmart, &headOnly, &compressed) != 0)
		    data = NULL;
		/* signed: with the clock set back an article can be from the future */
		if (maxage && (long long)time(NULL) - (long long)h.gmt * 60 > maxage) {
		    xfprintf(fo, "430 Article prohibited\r\n");
		    switch(as) {
		    case AS_BODY:
			DoSpoolStats(STATS_S_BODYPRO);
			break;
		    case AS_ARTICLE:
			DoSpoolStats(STATS_S_ARTICLEPRO);
			break;
		    default:
			DoSpoolStats(STATS_S_HEADPRO);
			break;
		    }
		    /* data, if any, is released below like on the other paths */
		} else if (data && headOnly && as != AS_HEAD) {
		    xfprintf(fo, "430 Article not found\r\n");
		    switch(as) {
		    case AS_BODY:
			DoSpoolStats(STATS_S_BODYMISS);
			break;
		    case AS_ARTICLE:
			DoSpoolStats(STATS_S_ARTICLEMISS);
			break;
		    default:
			DoSpoolStats(STATS_S_HEADMISS);
			break;
		    }
		    if (DebugOpt > 2)
			ddprintf(">> (NO DATA: BODY/ARTICLE REQUEST FOR HEADER-ONLY STORE)");
		} else if (data) {
		    int doHead = 0;
		    int doBody = 0;
		    int bytes;

#ifdef	STATS_ART_AGE
		    logit(LOG_INFO, "articleage %s %d", msgid, (int)(time(NULL)) - h.gmt * 60);
#endif	/*STATS_ART_AGE*/

		    switch(as) {
		    case AS_BODY:
			xfprintf(fo, "222 0 body %s\r\n", msgid);
			doBody = 1;
			DoSpoolStats(STATS_S_BODY);
			break;
		    case AS_ARTICLE:
			xfprintf(fo, "220 0 article %s\r\n", msgid);
			doHead = 1;
			doBody = 1;
			DoSpoolStats(STATS_S_ARTICLE);
			break;
		    default:
			doHead = 1;
			xfprintf(fo, "221 0 head %s\r\n", msgid);
			DoSpoolStats(STATS_S_HEAD);
			break;
		    }
		    if (DebugOpt > 2)
			ddprintf(">> (DATA)");

		    bytes = SendArticle(data, fsize, fo, doHead, doBody);

		    Stats.SpoolStats.ArtsBytesSent += (double)bytes;
		    if (HostStats != NULL) {
			LockFeedRegion(HostStats, XLOCK_EX, FSTATS_SPOOL);
			HostStats->SpoolStats.ArtsBytesSent += (double)bytes;
			LockFeedRegion(HostStats, XLOCK_UN, FSTATS_SPOOL);
		    }
		} else {
		    xfprintf(fo, "430 Article not found\r\n");
		    switch(as) {
		    case AS_BODY:
			DoSpoolStats(STATS_S_BODYEXP);
			break;
		    case AS_ARTICLE:
			DoSpoolStats(STATS_S_ARTICLEEXP);
			break;
		    default:
			DoSpoolStats(STATS_S_HEADEXP);
			break;
		    }
		    if (DebugOpt > 2)
			ddprintf(">> (NO DATA: UNABLE TO FIND ARTICLE)");
		}
	    } else {
		if (H_EXPIRED(h.exp) && h.iter != (unsigned short)-1) {
		    xfprintf(fo, "430 Article expired\r\n");
		    switch(as) {
		    case AS_BODY:
			DoSpoolStats(STATS_S_BODYEXP);
			break;
		    case AS_ARTICLE:
			DoSpoolStats(STATS_S_ARTICLEEXP);
			break;
		    default:
			DoSpoolStats(STATS_S_HEADEXP);
			break;
		    }
		} else {
		    xfprintf(fo, "430 Article not found\r\n");
		    switch(as) {
		    case AS_BODY:
			DoSpoolStats(STATS_S_BODYMISS);
			break;
		    case AS_ARTICLE:
			DoSpoolStats(STATS_S_ARTICLEMISS);
			break;
		    default:
			DoSpoolStats(STATS_S_HEADMISS);
			break;
		    }
		}
	    }
	    if (data) {
		free(data);
	    }
	} else if (strcasecmp(cmd, "stat") == 0) {
	    const char *msgid = MsgId(strtok(NULL, "\r\n"), NULL);
	    History h;

	    h.exp = 0;
	    if (strcmp(msgid, "<>") == 0) {
		xfprintf(fo, "443 Bad Message-ID\r\n");
		DoSpoolStats(STATS_S_STATERR);
	    } else if (HistoryLookup(msgid, &h) == 0 && !H_EXPIRED(h.exp)) {
		char path[PATH_MAX];
		struct stat st;
		int known = SpoolKnown(&h, msgid);	/* before its path */

		/*
		 * Make sure article file hasn't been removed
		 */
		ArticleFileName(path, sizeof(path), &h, ARTFILE_FILE);
		if (h.bsize == 0 || !known)  {
		    xfprintf(fo, "430 Article not found\r\n");
		    DoSpoolStats(STATS_S_STATEXP);
		} else if (stat(path, &st) == 0) {
		    xfprintf(fo, "223 0 %s\r\n", msgid);
		    DoSpoolStats(STATS_S_STAT);
		} else {
		    xfprintf(fo, "430 Article expired\r\n");
		    DoSpoolStats(STATS_S_STATEXP);
		}
	    } else {
		if (H_EXPIRED(h.exp) && h.iter != (unsigned short)-1) {
		    xfprintf(fo, "430 Article expired\r\n");
		    DoSpoolStats(STATS_S_STATEXP);
		} else {
		    xfprintf(fo, "430 Article not found\r\n");
		    DoSpoolStats(STATS_S_STATMISS);
		}
	    }
	} else if (strcasecmp(cmd, "feedrset") == 0) {
	    if (HLabel[0]) {
		FeedRSet(fo);
	    } else {
		xfprintf(fo, "490 Operation not allowed\r\n");
	    }
	} else if (strcasecmp(cmd, "feedlist") == 0) {
	    if (HLabel[0]) {
		FeedList(fo);
	    } else {
		xfprintf(fo, "490 Operation not allowed\r\n");
	    }
	} else if (strcasecmp(cmd, "feedcommit") == 0) {
	    if (HLabel[0]) {
		if (FeedTableReady)
		    FeedCommit(fo);
		else
		    xfprintf(fo, "491 No feedrset/add/del\r\n");
	    } else {
		xfprintf(fo, "490 Operation not allowed\r\n");
	    }
	} else if (strcasecmp(cmd, "feedadd") == 0) {
	    char *p = strtok(NULL, " \t\r\n");
	    if (p) {
		if (HLabel[0]) {
		    if (FeedTableReady)
			FeedAddDel(fo, p, 1);
		    else
			xfprintf(fo, "491 No feedrset\r\n");
		} else {
		    xfprintf(fo, "490 Operation not allowed\r\n");
		}
	    } else {
		xfprintf(fo, "491 Syntax Error\r\n");
	    }
	} else if (strcasecmp(cmd, "feeddel") == 0) {
	    char *p = strtok(NULL, " \t\r\n");
	    if (p) {
		if (HLabel[0]) {
		    if (FeedTableReady)
			FeedAddDel(fo, p, -1);
		    else
			xfprintf(fo, "491 No feedrset\r\n");
		} else {
		    xfprintf(fo, "490 Operation not allowed\r\n");
		}
	    } else {
		xfprintf(fo, "491 Syntax Error\r\n");
	    }
	} else if (strcasecmp(cmd, "feeddelany") == 0) {
	    char *p = strtok(NULL, " \t\r\n");
	    if (p) {
		if (HLabel[0]) {
		    if (FeedTableReady)
			FeedAddDel(fo, p, -2);
		    else
			xfprintf(fo, "491 No feedrset\r\n");
		} else {
		    xfprintf(fo, "490 Operation not allowed\r\n");
		}
	    } else {
		xfprintf(fo, "491 Syntax Error\r\n");
	    }
	} else if (strcasecmp(cmd, "mode") == 0) {
	    char *p = strtok(NULL, " \t\r\n");
	    if (p && strcasecmp(p, "stream") == 0) {
		xfprintf(fo, "203 StreamOK.\r\n");
	    } else if (p && strcasecmp(p, "headfeed") == 0) {
		headerOnly = 1;
		xfprintf(fo, "250 Mode Command OK.\r\n");
	    } else if (p && strcasecmp(p, "readonly") == 0) {
		ReadOnlyCxn = 1;
		xfprintf(fo, "250 Mode Command OK.\r\n");
	    } else if (p && strcasecmp(p, "artfeed") == 0) {
		headerOnly = 0;
		xfprintf(fo, "250 Mode Command OK.\r\n");
	    } else if (p && strcasecmp(p, "reader") == 0) {
		/* a transit-only server (RFC 3977 5.3) */
		xfprintf(fo, "502 Transit service only\r\n");
	    } else if (p && strcasecmp(p, "compress") == 0) {
		/* added for compression support */
		if (bi->bu_CBuf != NULL) {
		    /* a second state would leak the first one */
		    xfprintf(fo, "502 Compression already enabled\r\n");
		} else if ((bi->bu_CBuf = (CompressBuffer *)malloc(sizeof(CompressBuffer))) == NULL) {
		    xfprintf(fo, "403 Out of memory\r\n");
		} else {
		    bzero(bi->bu_CBuf,sizeof(CompressBuffer));
		    if (inflateInit(&bi->bu_CBuf->z_str) != Z_OK) {
			free(bi->bu_CBuf);
			bi->bu_CBuf = NULL;
			xfprintf(fo, "403 Compression not available\r\n");
		    } else {
			xfprintf(fo, "207 Compression enabled\r\n");
		    }
		}
	    } else {
		syntax = 1;
	    }
	} else if (strcasecmp(cmd, "outq") == 0) {
	    int qnum;
	    int qarts;
	    int qrun;

	    if (HLabel[0] && QueueRange(HLabel, &qnum, &qarts, &qrun) == 0) {
		xfprintf(fo, "290 qfile-backlog=%d arts=%d now-running=%d\r\n", 
		    qnum,
		    qarts,
		    qrun
		);
	    } else {
		xfprintf(fo, "491 No queue info available\r\n");
	    }
	} else if (strcasecmp(cmd, "authinfo") == 0) {
	    xfprintf(fo, "281 Authentication ok, no authentication required\r\n");
/*
	} else if (strcasecmp(cmd, "stats") == 0) {
	    int dt = (int)(time(NULL) - SessionBeg);
	    DoStats(fo, dt, 0);
	    fflush(fo);
	    break;
*/
	} else if (strcasecmp(cmd, "quit") == 0) {
	    xfprintf(fo, "205 %s closing channel.\r\n", DOpts.FeederHostName);
	    fflush(fo);
	    break;
	} else if (strcasecmp(cmd, "help") == 0) {
	    xfprintf(fo, "100 Legal commands\r\n");
	    xfprintf(fo, "\tauthinfo\r\n"
			"\thelp\r\n"
			"\tihave\r\n"
			"\tcheck\r\n"
			"\ttakethis\r\n"
			"\tmode\r\n"
			"\tquit\r\n"
			"\thead\r\n"
			"\tstat\r\n"
			"\toutq\r\n"
			"\tfeedrset\r\n"
			"\tfeedadd grpwildcard\r\n"
			"\tfeeddel grpwildcard\r\n"
			"\tfeeddelany grpwildcard\r\n"
			"\tfeedlist\r\n"
			"\tfeedcommit\r\n"
	    );
	    xfprintf(fo, ".\r\n");
	} else {
	    syntax = 1;
	    if (strcasecmp(cmd, "list") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "group") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "last") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "newgroups") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "newnews") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "next") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "post") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "slave") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "xhdr") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "xpath") == 0)
		unimp = 1;
	    if (strcasecmp(cmd, "xreplic") == 0)
		unimp = 1;
	    if (unimp)
		syntax = 0;
	}
	if (unimp) {
	    xfprintf(fo, "500 command not implemented\r\n");
	    unimp = 0;
	}
	if (syntax) {
	    xfprintf(fo, "500 Syntax error or bad command\r\n");
	    syntax = 0;
	}
	fflush(fo);
	if (HasStatusLine) {
	    stprintf("ihav=%-4u chk=%-4u rec=%-4u ent=%-4u %s",
		Stats.RecStats.Stats[STATS_IHAVE],
		Stats.RecStats.Stats[STATS_CHECK],
		Stats.RecStats.Stats[STATS_OFFERED],
		Stats.RecStats.Stats[STATS_ACCEPTED],
		HName
	    );
	}
    }

    if (bi->bu_CBuf) {
	logit(LOG_INFO, "%-20s compbytes=%.0f decompbytes=%.0f (%.2f%% compression) addr=%s",
			HName,
			bi->bu_CBuf->orig,
			bi->bu_CBuf->decomp,
			100 - ((bi->bu_CBuf->orig/bi->bu_CBuf->decomp)*100),
			HAddr
	);
    }

    if (SessionExitReq)
	logit(LOG_INFO, "%s: session ended by the master (exit or pause) addr=%s", HName, HAddr);
    if (ReadOnlyNotifyErr)
	logit(LOG_ERR, "%s: unable to tell the master about read-only mode: %s addr=%s",
	    HName, strerror(ReadOnlyNotifyErr), HAddr);
    SessionFd = -1;		/* before the descriptor is closed */
    bclose(ArticleBuffer, 0);
    ArticleBuffer = NULL;
    NextArticleSize = 0;
    bclose(bi, 1);
    fclose(fo);
    ArticleFileCloseAll();
}

/*
 * SendWireArticle() - send what ARTICLE (doHead and doBody), HEAD or BODY
 * asks for of an article stored in wire format, and the terminator.  art
 * is the article (size bytes, the peer's "." CRLF at its end); its header
 * is the first artHdrLen bytes, the empty line after it follows.  Returns
 * the number of bytes sent.
 *
 * The article goes out as it is stored, dot-stuffed already, except
 * as follows, so that a receiver that ends lines only at CRLF (RFC 3977
 * 3.1.1) and one that ends them at any LF read the same lines (see
 * WireBareLF()):
 *  - each header line goes out ended by CRLF: the feeder read a bare LF
 *    there as the end of a header line.  A "." that starts the line after
 *    a bare LF was data, and is stuffed.
 *  - the empty line after the header, CRLF or a bare LF (RFC 5322 2.1, as
 *    the feeder takes it), goes out as CRLF for ARTICLE; HEAD and BODY
 *    leave it out.
 *  - in the body, a bare LF that a "." follows goes out as CRLF and the
 *    "." is stuffed, and so is a "." that starts the body after an empty
 *    line that was a bare LF.  The stored terminator is not stuffed, and
 *    a bare LF just before it goes out as CRLF (WireTerminator()).
 *  - a line of "." and a bare LF, in the header or the body of an article
 *    stored before the feeder took the dot off it, goes out as ".." CRLF:
 *    it would end the article (WireLoneDot()).
 */
static int
SendWireArticle(const char *art, int size, uint32 artHdrLen, FILE *fo,
						int doHead, int doBody)
{
    int hdrLen;
    int body;		/* the start of the body */
    int bareSep = 0;	/* the empty line after the header was a bare LF */
    int bytes = 0;
    int b;
    int i;
    int t;

    if (size < 0)
	size = 0;
    /* a header that does not fit the article */
    hdrLen = (artHdrLen > (uint32)size) ? size : (int)artHdrLen;
    body = hdrLen;
    if (body < size && art[body] == '\n') {
	++body;
	bareSep = 1;
    } else if (body + 1 < size && art[body] == '\r' && art[body + 1] == '\n') {
	body += 2;
    }

    if (doHead) {
	for (b = 0; (i = WireBareLF(art, b, hdrLen, 0)) >= 0; b = i + 1) {
	    bytes += fwrite(art + b, 1, i - b, fo);
	    if (WireLoneDot(art, i))
		bytes += fwrite(".", 1, 1, fo);
	    bytes += fwrite("\r\n", 1, 2, fo);
	    if (i + 1 < hdrLen && art[i + 1] == '.')
		bytes += fwrite(".", 1, 1, fo);
	}
	bytes += fwrite(art + b, 1, hdrLen - b, fo);
	if (!doBody) {
	    xfprintf(fo, ".\r\n");
	    return(bytes + 3);
	}
	if (body > hdrLen)
	    bytes += fwrite("\r\n", 1, 2, fo);
    } else if (body >= size) {
	/*
	 * Nothing left to send (a header length that takes the whole
	 * entry): the status line is out already, so end the reply
	 * instead of leaving the client waiting.
	 */
	xfprintf(fo, ".\r\n");
	return(3);
    }

    /*
     * the body, and the terminator stored with it (WireTerminator()); a
     * bare LF just before the terminator goes out as CRLF
     */
    b = body;
    t = WireTerminator(art, b, size);
    if (bareSep && b < t && art[b] == '.')
	bytes += fwrite(".", 1, 1, fo);
    for (; (i = WireBareLF(art, b, t, 1)) >= 0; b = i + 1) {
	bytes += fwrite(art + b, 1, i - b, fo);
	if (WireLoneDot(art, i))
	    bytes += fwrite(".", 1, 1, fo);
	bytes += fwrite("\r\n.", 1, (i + 1 < t && art[i + 1] == '.') ? 3 : 2, fo);
    }
    if (t < size && t > b && WireBareLF(art, t - 1, t, 0) >= 0) {
	bytes += fwrite(art + b, 1, t - 1 - b, fo);
	bytes += fwrite("\r\n", 1, 2, fo);
	b = t;
    }
    bytes += fwrite(art + b, 1, size - b, fo);
    return(bytes);
}

/*
 * Send an article in memory to a FILE, doing conversion if necessary
 */
int
SendArticle(const char *data, int fsize, FILE *fo, int doHead, int doBody)
{
    int b;
    int i;
    int inHeader = 1;
    int bytes = 0;
    SpoolArtHdr ah = { 0 };

    if (fsize >= (int)sizeof(ah))
	bcopy(data, &ah, sizeof(ah));

    if (fsize > 24 && (uint8)ah.Magic1 == STORE_MAGIC1 &&
				(uint8)ah.Magic2 == STORE_MAGIC2) {
	fsize -= ah.HeadLen;
	data += ah.HeadLen;
	if (ah.StoreType & STORETYPE_WIRE)
	    return(SendWireArticle(data, fsize, ah.ArtHdrLen, fo, doHead, doBody));
	if (doHead && doBody)
	    ;
	else if (doHead) {
	    fsize = ah.ArtHdrLen;
	} else if (doBody) {
	    data += ah.ArtHdrLen;
	    fsize -= ah.ArtHdrLen;
	}
	if (fsize < 0)		/* a header that does not fit the article */
	    fsize = 0;
    } else if (*data == 0) {
	data++;
    }

    for (i = b = 0; i < fsize; b = i) {
	int separator = 0;

	/*
	 * find the end of line
	 */
	while (i < fsize && data[i] != '\n')
	    ++i;

	/*
	 * if in the headers, check for a blank line
	 */

	if (inHeader && i - b == 0) {
	    inHeader = 0;
	    separator = 1;
	    if (doBody == 0)
		break;
	}

	/*
	 * if printing the headers and/or the body, do any
	 * appropriate escape, write the line non-inclusive
	 * of the \n, then write a CR+LF.
	 *
	 * the blank line separating the header and body
	 * is only printed for the 'article' command.
	 */

	if ((inHeader && doHead) || (!inHeader && doBody)) {
	    if (separator == 0 || (doHead && doBody)) {
		if (data[b] == '.')
		    fputc('.', fo);
		if ((i - b) > 0)
		    fwrite(data + b, 1, i - b, fo);
		bytes += (i - b);
		fwrite("\r\n", 1, 2, fo);
		bytes += 2;
	    }
	}

	++i;	/* skip the nl */

	/*
	 * if i > fsize, we hit the end of the file without
	 * a terminating LF.  We don't have to do anything
	 * since we've already terminated the last line.
	 */
    }
    xfprintf(fo, ".\r\n");
    return(bytes + 3);
}
/*
 * LOADARTICLE()	- get an article from the remote
 *
 * If noWrite==1, then we know we already have the article but have to
 * accept it because the peer is currently sending it. In this case we
 * just ignore it when it arrives
 *
 */

#define	LAERR_ACTIVEDROP	0x000001
#define	LAERR_PATHTAB		0x000002
#define	LAERR_ARTHASNUL		0x000008
#define	LAERR_MINSIZE		0x000010
#define	LAERR_HEADER		0x000020
#define	LAERR_TOOOLD		0x000040
#define	LAERR_SPOOL		0x000080
#define	LAERR_IO		0x000100
#define	LAERR_MSGID		0x000200
#define	LAERR_NOBYTES		0x000400
#define	LAERR_NOGROUPS		0x000800
#define	LAERR_GRPFILTER		0x001000
#define	LAERR_INCFILTER		0x002000
#define	LAERR_INTSPAM		0x004000
#define	LAERR_EXTSPAM		0x008000
#define	LAERR_POSTDUP		0x010000
#define	LAERR_ARTINCOMPL	0x020000
#define	LAERR_REJSPOOL		0x040000
#define	LAERR_TOOBIG		0x080000
#define	LAERR_HEADERTOOBIG	0x100000
#define	LAERR_NOHDREND		0x200000
#define	LAERR_ARTHASBARECR	0x400000
#define	LAERR_UNAPPROVED	0x800000	/* moderated group, no Approved: */
#define	LAERR_DISTTAB		0x1000000	/* TAB in Distribution: where RFC 5536 allows none */
#define	LAERR_BADDATE		0x2000000

/*
 * WireBodySpan() - after a line that ended with CRLF, return the length of
 * the whole CRLF lines at the start of p and add their number to *lines.
 * It stops at a line that starts with a single dot (the end of the article,
 * or a line the peer did not dot-stuff), a line ended by a bare LF or a line
 * that is not complete: those are left to the loop in LoadArticle().
 */
static int
WireBodySpan(const char *p, int bytes, int *lines)
{
    const char *start = p;
    const char *end = p + bytes;
    const char *nl;

    while ((nl = memchr(p, '\n', end - p)) != NULL) {
	if (nl == p || nl[-1] != '\r' || (*p == '.' && p[1] != '.'))
	    break;
	++*lines;
	p = nl + 1;
    }
    return(p - start);
}

/*
 * WireBody() - after a body line that ended with CRLF, move the whole lines
 * that follow in the input buffer to the article in one piece.  While bgets()
 * would have to read more, read into the free space of the article instead;
 * what follows the last whole line goes back to the input buffer.  Returns
 * -1 if the read fails or the peer has closed, as for bgets().
 */
static int
WireBody(Buffer *bi, Buffer *buffer, int *size, int *lines)
{
    int n = bi->bu_End - bi->bu_Beg;

    /* the line that passes the limit is for LoadArticle() */
    if (n > DOpts.FeederMaxArtSize - *size)
	n = DOpts.FeederMaxArtSize - *size;
    n = WireBodySpan(bi->bu_Data + bi->bu_Beg, n, lines);
    bwrite(buffer, bi->bu_Data + bi->bu_Beg, n);
    *size += n;
    bi->bu_Beg += n;
    bi->bu_NLScan = bi->bu_Beg;

    while (bi->bu_CBuf == NULL) {
	const char *tail = bi->bu_Data + bi->bu_Beg;
	int tailLen = bi->bu_End - bi->bu_Beg;
	char *dst = buffer->bu_Data + buffer->bu_End;
	/* one byte stays free: only bwrite() handles a full buffer */
	int room = buffer->bu_DataMax - buffer->bu_End - 1;

	if (room > DOpts.FeederMaxArtSize - *size)
	    room = DOpts.FeederMaxArtSize - *size;
	if (room > bi->bu_DataMax)
	    room = bi->bu_DataMax;	/* all of it may have to go back */
	if (room - tailLen < 64 * 1024 || tailLen > 1024 ||
				memchr(tail, '\n', tailLen) != NULL)
	    break;

	memcpy(dst, tail, tailLen);
	errno = 0;
	n = read(bi->bu_Fd, dst + tailLen, room - tailLen);
	if (n <= 0)
	    return(-1);
	tailLen += n;
	n = WireBodySpan(dst, tailLen, lines);
	buffer->bu_End += n;
	*size += n;
	bi->bu_Beg = bi->bu_NLScan = 0;
	bi->bu_End = tailLen - n;
	memcpy(bi->bu_Data, dst + n, bi->bu_End);
	if (n == 0)
	    break;	/* a long line, or one that comes in small parts */
    }
    return(0);
}

int
LoadArticle(Buffer *bi, const char *msgid, int noWrite, int headerOnly, char *rejBuf, char *artType)
{
    /*
     * create article file
     */
    int retcode = RCERROR;
    int size = 0;
    off_t bpos = -1;
    time_t t = time(NULL);
    History h = { 0 };
    int CompressLvl = -1;
    SpoolArtHdr artHdr;

    h.hv = msgidhash(msgid);

    if (rejBuf)
	strncpy(rejBuf, "0 000000 UnknownReject", REJMSGSIZE);

    /*
     * Obtain the file used to handle this article.  The file may already
     * be cached... generally, we wind up with one new file every 10 minutes.
     * to the file at the same time, we will be ok.
     */

    errno = 0;	/* in case noWrite is true */

    h.boffset = 1;	/* force new queue file format in ArticleFileName */
    h.bsize = 1;

    /*
     * Flush the article file cache to allow dexpire to delete old
     * files if necessary. This closes files older then 10 min.
     */
    ArticleFileCacheFlush(t);

    {
	Buffer *buffer = NULL;
	int nextSize = 0;
	char *p;
	int inHeader = 1;
	int lastNl = 0;
	int thisNl = 1;
	int lastCrlf = 0;	/* the previous line ended with CRLF */
	int thisCrlf = 1;
	int skipHeader = 0;
	int haveMsgId = 0;
	int haveBytes = 0;
	int artError = 0;
	char unapprGroup[MAXGNAME] = "";
	int artFd = -1;
	int hdrDate = 0; /* number of Date: headers */
	int hdrSubject = 0;
	int hdrPath = 0;
	int hdrXref = 0;
	int hdrNewsgroups = 0;
	int hdrMessageId = 0;
	int hdrDouble = 0;	/* none of them is missing, but one is there twice */
	int haveApproved = 0;
	int ngFolded = 0;	/* the header line before was Newsgroups: or its continuation (D-208) */
	int xrefFolded = 0;	/* xrefdata takes the rest of Xref: (a piece of its line or a continuation line) */
	int distFolded = 0;	/* the header line before was Distribution: or its continuation (D-392) */
	DistScan distScan;	/* what DistributionAdd() keeps from line to line */
	int pathFolded = 0;	/* the header line before was Path: or its continuation (D-405) */
	int dateFolded = 0;	/* dateBuf takes more of the Date: header: see DateUnfold() */
	PathScan pathScan;	/* what pathAdd() keeps from line to line */
	int hdrFailed = 0;	/* the spool header of the article could not be written */
	int ctlFolded = 0;	/* control takes more of the Control: header (a piece of its line or a continuation line) */
	int xrefLen = 0;	/* strlen(xrefdata) */
	int bytes;
	int compressedSize = -1;
	int zstore = 0;		/* the article went to the spool gzipped */
#ifdef LOG_FEED_SUPERCEDES
	int lncount = -1;
#endif
	int responded = 0;
	int headerEndLine;
	int emptyLine;		/* this line ends the headers, see below */
	int artLines = 0;	/* body lines, for the queue's L<lines> and the spam filter */
	int addRejectToHistory = 0;
	int hdrReferences = 0;	/* a References: header (no NoCeM notice) */
	char ncmTmp[PATH_MAX];	/* a NoCeM notice saved for dnocem (F-04) */
	int arttype = ARTTYPE_DEFAULT;
	long tbSize = -1;	/* a binary in a text article: its encoded bytes, see ArticleTypeTextBinarySize() */
	int tbAlt = -1;		/* and the type it has without its binary types */
	/*
	 * The Newsgroups: list, at most MAXLINE - 1 bytes: MAXLINE, not
	 * sizeof(nglist), is the size that ngAdd() and ngAddFolded() get.
	 * The 80 bytes more are for the group control.<name> of a control
	 * message, so that the filters and feeds match it whatever the length
	 * of the list.  ngAddControl(), which gets sizeof(nglist), adds
	 * ",control." (9 bytes), the name (at most 63 letters, control[]) and
	 * the NUL.  Its test, name + list < size - 11, can not fail:
	 * 63 + 16383 < 16464 - 11.
	 */
	char nglist[MAXLINE + 80];
	int ngPiece = 0;	/* the next piece of this line goes on in nglist (D-209) */
	char npath[MAXLINE];
	char xrefdata[MAXLINE];
	char dateBuf[1024];	/* and date[] for CtlDateBad(), dreaderd/control.c */
	char subject[80];
	/*
	 * the posting host for the spam filter: a host name of up to 255
	 * characters, whole (a cut one shared its filter slot with every
	 * host of the same first characters)
	 */
	char nntpPostingHost[DNSHOSTLEN];
#ifdef USE_X_ORIGINAL_NPH
	char nntpXPostingHost[DNSHOSTLEN];
#endif
	char control[64];	/* nglist has room for a name of this size */
	char dist[80];
	int bps;
	int aflen = 0;
	int headerLen = 0;

	struct timespec delay;
	int delay_counter = 0;
	int delay_counter_max = 0;
	int delay_nsec = 0;

	delay.tv_sec = 0;

	/* tv_nsec is a long: not through an int pointer */
	FeedGetThrottle(HLabel, &delay_nsec, &delay_counter_max);
	if (delay_nsec < 0)
	    delay_nsec = 0;
	if (delay_nsec > 999999999)
	    delay_nsec = 999999999;
	delay.tv_nsec = delay_nsec;

	FeedGetMaxInboundRate(HLabel, &bps);

	nglist[0] = 0;
	npath[0] = 0;
	dateBuf[0] = 0;
	nntpPostingHost[0] = 0;
#ifdef USE_X_ORIGINAL_NPH
	nntpXPostingHost[0] = 0;
#endif
	subject[0] = 0;
	control[0] = 0;
	dist[0] = 0;
	xrefdata[0] = 0;

	if (BodyFilterFd != -1)
	    bhash_init();

	if (noWrite == 0) {
	    buffer = ArticleBuffer;
	    ArticleBuffer = NULL;
	    if (buffer == NULL) {
		buffer = bopen(-1, NextArticleSize ? NextArticleSize :
						DOpts.FeederBufferSize);
		NextArticleSize = 0;
	    }
	    if (buffer == NULL) {
		logit(LOG_CRIT, "Unable to allocate memory buffer for incoming article");
		LogSession();
		ArticleFileCloseAll();
		ClosePathLog(1);
		CloseArtLog(1);
		DiabFilterClose(0);
		exit(1);
	    }
	}

	if (DOpts.FeederArtTypes && artType != NULL) {
	    arttype = ARTTYPE_DEFAULT;
	    ArticleTypeTextBinary(FeedTextBinaryMax());
	    InitArticleType();
	}
	while ((p = bgets(bi, &bytes)) != NULL && p != (char *)-1) {

	    if (delay_counter_max) {
		delay_counter++;
		if (delay_counter == delay_counter_max) {
		    delay_counter = 0;
		    if (delay.tv_nsec)
			nanosleep(&delay, NULL);
		}
	    }

	    size += bytes;

	    if (DOpts.FeederMaxArtSize > 0 && size > DOpts.FeederMaxArtSize)
		artError |= LAERR_TOOBIG;

	    lastNl = thisNl;
	    thisNl = (p[bytes-1] == '\n');
	    lastCrlf = thisCrlf;
	    thisCrlf = (bytes > 1 && p[bytes-1] == '\n' && p[bytes-2] == '\r');
	    headerEndLine = 0;

	    if (artError == 0 && (DOpts.RejectArtsWithNul ||
						DOpts.RejectArtsWithBareCR)) {
		int i;
		for (i = 0; i < bytes; ++i) {
		    if (DOpts.RejectArtsWithNul && p[i] == 0) {
			artError |= LAERR_ARTHASNUL;
			break;
		    }
		    if (DOpts.RejectArtsWithBareCR && i > 0 && \
					p[i-1] == '\r' && p[i] != '\n') {
			artError |= LAERR_ARTHASBARECR;
			break;
		    }
		}
	    }

	    /*
	     * defer lone CR's (only occurs if the buffer overflows)
	     * replace CRLF's with LF's
	     */

	    if (!DOpts.WireFormat) {
		if (p[bytes-1] == '\r') {
		    bunget(bi, 1);
		    --bytes;
		} else if (bytes > 1 && p[bytes-1] == '\n' && p[bytes-2] == '\r') {
		    p[bytes-2] = '\n';
		    --bytes;
		}
		aflen = 1;
	    } else if (bytes > 1 && p[bytes-1] == '\r') {
		/*
		 * A full buffer that ends in CR: read the CR again with the
		 * LF after it, as above, so that a line whose CRLF falls on
		 * the piece boundary still counts as CRLF-ended (the "."
		 * after it ends the article).  The bytes stored are the same.
		 * This piece has no end of line to cut.
		 */
		bunget(bi, 1);
		--bytes;
		--size;
		aflen = 0;
	    } else {
		/* a line the peer ended with a bare LF has one byte to cut */
		aflen = (bytes > 1 && p[bytes-2] == '\r') ? 2 : 1;
	    }

	    /*
	     * Look for end of article
	     */
	    /*
	     * Only CRLF "." CRLF ends the article (RFC 3977 3.1.1).  A "." line
	     * the peer ended with a bare LF is data, and so is a "." after a
	     * bare LF.  INN does the same.
	     */
	    if (lastCrlf && thisCrlf &&
			((DOpts.WireFormat && bytes == 3 &&
						strncmp(p, ".\r\n", 3) == 0) ||
			(!DOpts.WireFormat && bytes == 2 &&
						strncmp(p, ".\n", 2) == 0))) {
		if (inHeader)
		    artError |= LAERR_NOHDREND;
		/* the last decoded line of a base64 text part */
		if (DOpts.FeederArtTypes && artType != NULL)
		    arttype = ArticleTypeEnd();
		if (DOpts.WireFormat && buffer != NULL &&
						!skipHeader && !artError)
		    bwrite(buffer, p, bytes);
		if (retcode == RCERROR)
		    retcode = RCOK;
		break;
	    }

	    /*
	     * Look for dot escape.  bytes may be 0 after this.  NOTE! 
	     * THERE IS NO TERMINATOR
	     *
	     * The first dot of a line is taken off, whatever follows it, as
	     * every receiver of the article does (RFC 3977 3.1.1), with
	     * wireformat on as well: ".Subject: x" is the Subject header
	     * for the code below, and "." with a bare LF an empty line.
	     * Where the line is stored it gets a dot again if it needs one.
	     */
	    if (lastCrlf && *p == '.') {
		++p;
		--bytes;
	    }

	    emptyLine = (inHeader && lastNl && thisNl && bytes <= 2 &&
			(p[0] == '\n' || (DOpts.WireFormat &&
					p[0] == '\r' && p[1] == '\n')));

	    if (artError != 0) {
		/* a header that is too big still has its end (D-624) */
		if (emptyLine)
		    inHeader = 0;
		continue;
	    }

	    /*
	     * See if we can categorise the article type
	     */
	    if (DOpts.FeederArtTypes && artType != NULL) {
		/*
		 * The line without its end of line.  A piece of a long line
		 * (the buffer was full, no newline yet) is passed whole: a
		 * base64 text part is decoded across the pieces and must not
		 * lose a character.  Without wireformat the CRLF is already
		 * an LF here, so a CR before it is part of the line: a header
		 * line of a lone CR (CR CR LF from the peer) is passed as
		 * that CR, as with wireformat on, and does not look like the
		 * empty line that ends the header block.
		 */
		int alen = bytes;

		if (thisNl) {
		    --alen;
		    if (DOpts.WireFormat && alen > 0 && p[alen - 1] == '\r')
			--alen;
		}
		if (thisNl)
		    arttype = ArticleType(p, alen, inHeader);
		else
		    arttype = ArticleTypePiece(p, alen, inHeader);
	    }

	    /*
	     * Extract certain header information
	     */
	    if (inHeader && buffer != NULL) {
		char hch;
		/*
		 * if skipping a header-in-progress
		 */
		if (skipHeader) {
		    /*
		     * We didn't get the whole line from the previous header,
		     * so this line is part of the previous header.
		     */
		    if (lastNl == 0) 
			continue;

		    /*
		     * Header begins with a space or tab, it is a continuation
		     * from a previous header.
		     */
		    if (bytes && (p[0] == ' ' || p[0] == '\t'))
			continue;

		    /*
		     * header complete, skip terminated
		     */

		    skipHeader = 0;
		}

		/*
		 * If not skipping header and this is a continuation of a
		 * prior header due to a buffer overflow, write it out and 
		 * continue.  (this way we can support long paths independant
		 * of the buffer size).
		 */
		if (lastNl == 0) {
		    if (xrefFolded &&
			    xrefAdd(xrefdata, &xrefLen, sizeof(xrefdata),
							p, bytes, 0) < 0)
			xrefFolded = 0;
		    /* the rest of a Distribution: line or its continuation */
		    if (distFolded && DistributionAdd(&distScan, dist,
				sizeof(dist), p, bytes, DIST_PIECE))
			artError |= LAERR_DISTTAB;
		    /* the rest of a Path: line or its continuation (D-405) */
		    if (pathFolded && pathAdd(&pathScan, npath, sizeof(npath),
						p, bytes, PATH_PIECE))
			artError |= LAERR_PATHTAB;
		    /* the rest of a Control: line or its continuation */
		    if (ctlFolded)
			ctlFolded = ctlAdd(control, sizeof(control), p, bytes);
		    bwrite(buffer, p, bytes);
		    /* the rest of a Newsgroups: line, or of its continuation */
		    if (ngPiece)
			ngPiece = ngAdd(nglist, MAXLINE, p, bytes, 0,
									thisNl);
		    if (ngPiece < 0)	/* the list is too long (D-368) */
			artError |= LAERR_NOGROUPS;
		    continue;
		}
		ngPiece = 0;

		/*
		 * The header is too big to be sane
		 */
		if (DOpts.FeederMaxHeaderSize > 0 &&
				bsize(buffer) > DOpts.FeederMaxHeaderSize) {
		    artError |= LAERR_HEADERTOOBIG;
		    if (emptyLine)
			inHeader = 0;
		    continue;
		}

		/*
		 * A line that begins with white space continues the header
		 * before it.  When that is Newsgroups:, its names are part
		 * of the list (D-208), when that is Distribution:, they are
		 * part of its list (RFC 5536 3.2.4 allows FWS, a fold, around
		 * the commas; D-392), when that is Path:, its path elements
		 * are part of the path (RFC 5536 3.1.5 allows FWS between
		 * them; D-405), when that is Xref:, its entries are part
		 * of the value that syncs NX, and when that is Control:, the
		 * command may start there.  The line itself is written
		 * thru: it matches none of the headers below.
		 */
		if (bytes && (p[0] == ' ' || p[0] == '\t')) {
		    if (ngFolded && !thisNl)
			ngPiece = ngAdd(nglist, MAXLINE, p, bytes, 1, 0);
		    else if (ngFolded)
			ngPiece = ngAddFolded(nglist, MAXLINE, p, bytes,
									thisNl);
		    if (ngPiece < 0)	/* the list is too long (D-368) */
			artError |= LAERR_NOGROUPS;
		    if (xrefFolded &&
			    xrefAdd(xrefdata, &xrefLen, sizeof(xrefdata),
							p, bytes, 1) < 0)
			xrefFolded = 0;
		    if (distFolded && DistributionAdd(&distScan, dist,
				sizeof(dist), p, bytes, DIST_FOLD))
			artError |= LAERR_DISTTAB;
		    if (pathFolded && pathAdd(&pathScan, npath, sizeof(npath),
						p, bytes, PATH_FOLD))
			artError |= LAERR_PATHTAB;
		    if (ctlFolded)
			ctlFolded = ctlAdd(control, sizeof(control), p, bytes);
		    if (dateFolded)
			dateFolded = DateUnfold(dateBuf, sizeof(dateBuf),
							p, bytes, dateFolded);
		} else {
		    ngFolded = 0;
		    xrefFolded = 0;
		    distFolded = 0;
		    pathFolded = 0;
		    ctlFolded = 0;
		    dateFolded = 0;
		}

		hch = tolower((unsigned char)*p);
		/*
		 * The empty line ends the headers.  Without wireformat the
		 * CRLF is already an LF here, so "\r\n" is a header line
		 * that held a lone CR (CR CR LF from the peer), not the
		 * empty line: it is stored as a header line, as with
		 * wireformat on, and the headers end at the real empty
		 * line, where SendArticle() and dnewslink find their end.
		 */
		if (emptyLine) {
		    /*
		     * We have reached the end of the headers
		     * Do a bunch of checks on what we have so that we
		     * don't have to save the article if we don't want it
		     */

		    /* ngAdd() has done this at the end of each line of it */
		    NormalizeNewsgroups(nglist);
		    if (control[0])
			ngAddControl(nglist, sizeof(nglist), control);

		    /*
		     * handle Xref: header.  If 'activedrop yes' is set 
		     * and none of the groups can be found in the active 
		     * file, the article is dropped.
		     */
		    if (DOpts.FeederActiveEnabled) {
			if (!DOpts.FeederXRefSlave && DOpts.FeederXRefHost) {
			    /*
			     * Handle Approved: header, if 'activedrop
			     * yes'. Drop if the article does not contain
			     * an Approved: header and is posted to at
			     * least one moderated group.
			     */
			    if (DOpts.FeederActiveDrop &&
				    (haveApproved == 0) &&
				    (FirstModeratedGroup(nglist, unapprGroup,
					sizeof(unapprGroup)) == 1))
			    {
				artError |= LAERR_UNAPPROVED;
			    } else if (GenerateXRef(buffer, nglist,
					DOpts.FeederXRefHost, control) == 0 &&
					DOpts.FeederActiveDrop &&
					strncmp(control, "newgroup", 8) != 0) {
				artError |= LAERR_ACTIVEDROP;
			    }

			} else if (DOpts.FeederXRefSync) {
			    if (DebugOpt > 2 && xrefdata[0])
				ddprintf("FOUND XREF INFO: %s\n", xrefdata);
			    if (UpdateActiveNX(xrefdata) == 0 &&
							DOpts.FeederActiveDrop)
				artError |= LAERR_ACTIVEDROP;
			}
		    } else if (DOpts.FeederActiveDrop) {
			if (InActive(nglist) == 0 &&
				strncmp(control, "newgroup", 8) != 0) {
			    artError |= LAERR_ACTIVEDROP;
			}
		    }

		    headerLen = bsize(buffer);
		    inHeader = 0;
		    headerEndLine = 1;

		    /* End of headers */

#ifdef	LOG_FEED_SUPERCEDES
		/*
		   This is a test to catch Supersedes: headers and test
		   them a bit.  For now, we simply log them
		 */
		} else if (hch =='s' && bytes >= 11 &&
			   strncasecmp(p, "Supersedes:", 11) == 0) {
    			char lbuf[100];
			diablo_strlcpynl(lbuf, p, bytes, sizeof(lbuf));
			logit(LOG_DEBUG, "%s Supercede Detect %s %d %s %d",
			       lbuf, msgid, h.exp, nglist, lncount);
#endif	/* LOG_FEED_SUPERCEDES */
		} else if (hch =='b' && bytes >= 6 &&
			   strncasecmp(p, "Bytes:", 6) == 0) {
		    haveBytes = 1;
		    /* write thru */
		} else if (hch =='l' && bytes >= 6 &&
			   strncasecmp(p, "Lines:", 6) == 0) {
#ifdef LOG_FEED_SUPERCEDES
		    char lbuf[32];
		    diablo_strlcpynl(lbuf, p + 6, bytes - 6, sizeof(lbuf));
		    lncount = strtol(lbuf, NULL, 10);
#endif
		    /* write thru */
		} else if (hch == 'p' && bytes >= 5 &&
			   strncasecmp(p, "Path:", 5) == 0) {
		    char ipfail[128];
		    int idx = 0;
		    static int ReportedNoMatch = 0;
		    PathListType *pl;

		    hdrPath++;
		    /*
		     * Path: line, prepend our path element and store in npath.
		     */
		    p += 5;
		    bytes -= 5;

		    while (bytes && (*p == ' ' || *p == '\t')) {
			++p;
			--bytes;
		    }
		    /*
		     * check first path element against aliases
		     * in dnewsfeeds file.
		     */
		    if (PathElmMatches(HLabel, p, bytes, &idx) < 0) {
			sprintf(ipfail, "%s.MISMATCH!", PeerIpName);
			if (ReportedNoMatch == 0) {
			    ReportedNoMatch = 1;
			    logit(LOG_NOTICE, "%-20s Path element fails to match aliases: %*.*s in %s addr=%s",
				    HName, idx, idx, p, msgid, HAddr);
			}
		    } else {
			strcpy(ipfail, "");
		    }
		    /*
		     * write out new Path: line.  FeederPathHost can be
		     * an empty string (make news node act as a bridge).
		     *
		     * write out all Path: options in the order they
		     * were specified on the command-line. This allows
		     * multiple entries to be specified
		     */
		    bwrite(buffer, "Path: ", 6);
		    for (pl = DOpts.PathList; pl != NULL; pl = pl->next) {
			if (pl->pathtype == 1 && pl->pathent[0]) {
			    bwrite(buffer, pl->pathent, strlen(pl->pathent));
			    bwrite(buffer, "!", 1);
			}
			if (pl->pathtype == 2 && 
				(CommonElmMatches(pl->pathent, p, bytes - aflen) < 0)) {
			    bwrite(buffer, pl->pathent, strlen(pl->pathent));
			    bwrite(buffer, "!", 1);
			}
		    }
		    bwrite(buffer, ipfail, strlen(ipfail));
		    /*
		     * Our copy of the value, for the feed checks, the path
		     * log and the SOUT line.  The path may go on over
		     * continuation lines: they are added to it as they come
		     * (above, D-405), and so are the further pieces of a
		     * line longer than the input buffer.  The check of the
		     * first element against the peer's aliases and whether a
		     * commonpath name is there already are decided by this
		     * line alone, before it is written; the article keeps
		     * the line and its continuation lines as they came.
		     *
		     * FeedAdd() separates the fields of the SOUT line with
		     * TABs, so a TAB must not go into the copy.  pathAdd()
		     * applies one rule to this line and its continuation
		     * lines: white space next to a "!" (FWS, RFC 5536 3.1.5)
		     * and at the end of a line is left out and allowed; a TAB
		     * inside a path element, or next to a bare CR, refuses
		     * the article (PathTab).
		     */
		    pathFolded = 1;
		    if (pathAdd(&pathScan, npath, sizeof(npath), p, bytes,
								PATH_LINE))
			artError |= LAERR_PATHTAB;
		    /*
		     * An empty Path: value is an empty field of the SOUT
		     * line, which the master's strtok() skips: every field
		     * after it would shift by one.
		     */
		    if (npath[0] == 0)
			artError |= LAERR_HEADER;
		} else if (hch == 'x' && bytes >= 5 &&
			   strncasecmp(p, "Xref:", 5) == 0) {
		    hdrXref++;
		    if (DOpts.FeederXRefSlave == 0) {
			skipHeader = 1;
		    } else if (DOpts.FeederXRefSync) {
			/*
			 * Keep Xref: for storing NX record.  A folded
			 * Xref: goes on over continuation lines, and a
			 * line longer than the input buffer comes in
			 * pieces: both are added above, so every entry
			 * is synced, not only those of the first piece.
			 */
			xrefdata[0] = 0;
			xrefLen = 0;
			xrefFolded = (xrefAdd(xrefdata, &xrefLen,
				sizeof(xrefdata), p + 5, bytes - 5, 0) == 0);
		    }
		    /* write thru */
		} else if (hch == 'd' && bytes >= 13 &&
			   strncasecmp(p, "Distribution:", 13) == 0) {
		    /*
		     * The SOUT line uses tabs as field separators and
		     * FeedAdd() requires every string object to be free of
		     * them.  RFC 5536 3.2.4 allows white space, a TAB too,
		     * at either end of the list and around its commas
		     * ("world,<TAB>local"), and it MUST be accepted: that
		     * white space is left out of our copy, which feed
		     * matching and the SOUT line use, while the article
		     * keeps its bytes (RFC 5537 3.6).  The copy is made
		     * from the whole value, so that white space takes no
		     * room in dist.  A TAB anywhere else ("wor<TAB>ld", or
		     * next to a CR inside the line, which the copy drops)
		     * still drops the article, as a TAB in Path: does.
		     * That white space may be FWS, a
		     * fold: the names on the continuation lines are added
		     * above, and their TABs checked the same way (D-392),
		     * as are those of the further pieces of a line longer
		     * than the input buffer.
		     */
		    distFolded = 1;
		    if (DistributionAdd(&distScan, dist, sizeof(dist),
					p + 13, bytes - 13, DIST_LINE))
			artError |= LAERR_DISTTAB;
		    /* write thru */
		} else if (hch == 'n' && bytes >= 11 &&
			   strncasecmp(p, "Newsgroups:", 11) == 0) {
		    hdrNewsgroups++;
		    ngFolded = 1;
		    /*
		     * white space between names separates them (D-206).  A
		     * line longer than the input buffer comes in pieces: the
		     * further ones are added above (D-209).
		     *
		     * A list that does not fit in nglist refuses the article,
		     * here and above: the filters, the active file checks and
		     * feed matching would see only a part of its groups, while
		     * the stored article names them all (D-368).
		     */
		    nglist[0] = 0;
		    ngPiece = ngAdd(nglist, MAXLINE, p + 11, bytes - 11,
								0, thisNl);
		    if (ngPiece < 0)
			artError |= LAERR_NOGROUPS;

		    /*
		     * FeedAdd breaks if nglist contains a tab.  It has
		     * none: NormalizeNewsgroups() (in ngAdd()) takes a TAB
		     * as it takes a space.  RFC 5536 3.1.4 allows both
		     * around the commas.
		     */
		} else if (hch == 's' && bytes >= 8 &&
			   strncasecmp(p, "Subject:", 8) == 0) {
		    hdrSubject++;
		    /*
		     * copy & remove newline
		     */
		    diablo_strlcpynl(subject, p + 8, bytes - 8 - aflen, sizeof(subject));
		    /* 
		     * if the body is the same but the subject is different
		     * (aka: control messages), include them in the body
		     * hash so the SpamFilter does not filter them.
		     */
		    if (BodyFilterFd != -1)
			bhash_update(p, bytes);
		} else if (hch == 'd' && bytes >= 5 &&
			   strncasecmp(p, "Date:", 5) == 0) {
		    hdrDate++;
		    if (DOpts.FeederMaxAcceptAge > 0) {
			dateFolded = DateFirst(dateBuf, sizeof(dateBuf),
						p + 5, bytes - 5 - aflen);
		    }
		} else if (hch == 'n' &&
			   bytes >= 18 && 
			   strncasecmp(p, "NNTP-Posting-Host:", 18) == 0) {
		    /*
		     * Also without the posting host filter: addspam and
		     * delspam go by it (D-561)
		     */
		    diablo_strlcpynl(nntpPostingHost, p + 18, bytes - 18 - aflen,
						sizeof(nntpPostingHost));
#ifdef	USE_X_ORIGINAL_NPH
		} else if (hch == 'x' && bytes >= 29 &&
			   (strncasecmp(p, "X-Original-NNTP-Posting-Host:", 29) == 0 )) {
			diablo_strlcpynl(nntpXPostingHost, p + 29, bytes - 29,
					 sizeof(nntpXPostingHost));
#endif
		} else if (hch =='m' && bytes >= 11 &&
				strncasecmp(p, "Message-ID:", 11) == 0) {
		    char *ps;
		    char *pe;

		    hdrMessageId++;
		    for (ps = p + 11; ps - p < bytes && *ps != '<'; ++ps)
			;
		    for (pe = ps; pe - p < bytes && *pe != '>'; ++pe)
			;

		    if (pe - p < bytes) {
			int l = pe - ps + 1;
			if (strlen(msgid) == l && strncmp(msgid, ps, l) == 0)
			    haveMsgId = 1;
		    }
		    if (haveMsgId == 0) {
			int l = bytes - (ps - p);

			logit(LOG_NOTICE, "%-20s message-id mismatch, command: %s, article: %*.*s addr=%s",
			    HName,
			    msgid,
			    l, l, ps,
			    HAddr
			);
		    }
		} else if (hch == 'c' && bytes > 8 &&
			   strncasecmp(p, "Control:", 8) == 0) {
		    /* a repeated header: the last one counts */
		    control[0] = 0;
		    ctlFolded = ctlAdd(control, sizeof(control),
							p + 8, bytes - 8);
		} else if (hch == 'a' && bytes >= 9 &&
			   strncasecmp(p, "Approved:", 9) == 0) {
		    haveApproved = 1;
		    /* write thru */
		} else if (hch == 'r' && bytes >= 11 &&
			   strncasecmp(p, "References:", 11) == 0) {
		    hdrReferences = 1;
		    /* write thru */
		}
	    } /* inHeader */

	    /*
	     * If not in header hash the article body for the spam filter.
	     * This is relatively easy to defeat (the NNTP-Posting-Host:
	     * is less so), but will still catch a shitload of spam since
	     * the article body is usually 100% duplicated.
	     */

	    /*
	     * D-174: count the body lines (a line longer than the input
	     * buffer comes in pieces: count the piece that ends it).  The
	     * final "." line ended the loop above and is not counted.
	     */
	    if (!inHeader && !headerEndLine && thisNl)
		++artLines;

	    if (buffer != NULL && !skipHeader && !artError) {
		/*
		 * With wireformat the article is stored dot-stuffed: a
		 * line that starts with a dot has one more in front after
		 * a CRLF, and none after a bare LF (RFC 3977 3.1.1).
		 * What counts is the end of the line stored before it, not
		 * of the line that came before it, which may have been left
		 * out (an Xref: header).  So look at what is stored; a
		 * further piece of a long line does not follow a line end.
		 */
		if (DOpts.WireFormat && bytes > 0 && *p == '.' &&
			(bsize(buffer) == 0 || (bsize(buffer) > 1 &&
			 memcmp(bstart(buffer) + bsize(buffer) - 2, "\r\n", 2) == 0)))
		    bwrite(buffer, ".", 1);
		if (BodyFilterFd != -1 && !inHeader && !headerEndLine)
		    bhash_update(p, bytes);
		bwrite(buffer, p, bytes);
		/*
		 * No option needs to see each line of a wire format body:
		 * take the lines after this one together.
		 */
		if (!inHeader && thisCrlf && DOpts.WireFormat && !headerOnly &&
			!DOpts.FeederArtTypes && BodyFilterFd == -1 &&
			!delay_counter_max && !DOpts.RejectArtsWithNul &&
			!DOpts.RejectArtsWithBareCR &&
			DOpts.FeederMaxArtSize > 0 &&
			WireBody(bi, buffer, &size, &artLines) < 0)
		    break;
	    }
	} /* while bgets */

	if (artType)
	    sprintf(artType, "%06x", arttype);
	if (DOpts.FeederArtTypes && artType != NULL) {
	    tbSize = ArticleTypeTextBinarySize();
	    tbAlt = (tbSize > 0) ? ArticleTypeTextBinaryType() : -1;
	}

	/*
	 * noWrite==1 means we received an article that we knew was going
	 * to be rejected when LoadArticle was called.
	 * i.e: A history lookup returned positive on a TAKETHIS
	 */
	if (noWrite)
	    artError |= LAERR_POSTDUP;

	/*
	 * If retcode == RCERROR then we didn't get a complete article, so
	 * reject it. Hopefully we get it from somewhere else.
	 *
	 * XXX Is it worth asking remote to try again? Could cause loops.
	 */
	if (retcode == RCERROR)
	    artError |= LAERR_ARTINCOMPL;

	/*
	 * Check that the article has a minimum size. An article of size
	 * 3 is quite usual if you have a peer which offers you an article,
	 * but doesn't actually deliver it (e.g: it no longer exists).
	 */
	if (retcode == RCOK && size < MINARTSIZE)
	    artError |= LAERR_MINSIZE;

	/*
	 * NOTE: The following header checks could be done just after
	 * receiving the article header, but then we won't catch them
	 * if there is no article body.
	 */

	/*
	 * Check that exactly one of each of the important
	 *headers exists
	 */
	if (!artError && (hdrDate != 1 || hdrSubject != 1 ||
				hdrMessageId != 1 || hdrPath != 1 ||
				hdrXref > 1 || hdrNewsgroups != 1)) {
	    logit(LOG_INFO, "%-20s header error in article %s: #Date=%d, #Subject=%d, #MessageId=%d, #Path=%d, #Xref=%d, #Newsgroups=%d addr=%s",
					HName, msgid,
					hdrDate, hdrSubject, hdrMessageId,
					hdrPath, hdrXref, hdrNewsgroups, HAddr
	    );
	    artError |= LAERR_HEADER;
	    hdrDouble = (hdrDate && hdrSubject && hdrMessageId && hdrPath &&
							hdrNewsgroups);
	}

	/*
	 * Check that the article Message-ID: matches the
	 * msgid offered
	 */
	if (!artError && haveMsgId == 0)
	    artError |= LAERR_MSGID;

	/*
	 * A header-only feed must supply a Bytes: header (dnewslink sends
	 * it as the last one, which is not read when they are too big)
	 */
	if (headerOnly && haveBytes == 0 && !(artError & LAERR_HEADERTOOBIG))
	    artError |= LAERR_NOBYTES;

	/*
	 * An article with no newsgroups is a bit pointless
	 */
	if (!artError && nglist[0] == 0)
	    artError |= LAERR_NOGROUPS;

	/*
	 * Reject an article outside the age window.  In strict date mode,
	 * reject an unreadable date too; in lax mode, treat it as arrival time.
	 */
	if (!artError && hdrDate && DOpts.FeederMaxAcceptAge > 0) {
	    time_t tart = dateBuf[0] ? parsedate(dateBuf) : (time_t)-1;

	    if (tart == (time_t)-1) {
		if (DOpts.FeederStrictDate)
		    artError |= LAERR_BADDATE;
		else
		    tart = t;
	    }
	    if (!artError && tart != (time_t)-1) {
		long long dt = (long long)t - (long long)tart;
		if (dt > DOpts.FeederMaxAcceptAge || dt < -(long long)DOpts.FeederMaxAcceptAge)
		    artError |= LAERR_TOOOLD;
	    }
	}

	/*
	 * If the article from this incoming feed is filtered
	 * out due to group firewall.  The default, if no
	 * filter directives match, is to not filter
	 * (hence > 0 rather then >= 0)
	 */

	if (!artError && IsFiltered(HLabel, nglist) > 0)
		artError |= LAERR_GRPFILTER;

	/*
	 * Check that the article passes the incoming filter(s)
	 */
	if (retcode == RCOK && !artError &&
		FeedFilter(HLabel, nglist, npath, dist, artType, size)) {
	    int tt = -1;

	    /*
	     * A binary in a text article within the IFILTER label's
	     * 'textbinary' limit: the label is checked again with the
	     * article's type without its binary bits, so it still
	     * filters the article for its other types
	     */
	    if (tbSize > 0 && tbSize <= FeedFilterTextBinary())
		tt = tbAlt;
	    if (tt < 0) {
		artError |= LAERR_INCFILTER;
	    } else {
		char tbuf[16];

		snprintf(tbuf, sizeof(tbuf), "%06x", tt);
		if (FeedFilter(HLabel, nglist, npath, dist, tbuf, size))
		    artError |= LAERR_INCFILTER;
	    }
	}

	/*
	 * XXX put other inbound filters here.  Be careful in regards to
	 *     what gets added to the history file and what does not, the
	 *     message may be valid when received via some other path.
	 */

	/*
	 * If everything is ok, check the spam filter
	 */

	if (retcode == RCOK && !artError && DOpts.SpamFilterOpt != NULL &&
			FeedSpam(1, nglist, npath, dist, artType, size)){
	    int rv = 0;
	    int how = 0;

#ifdef	USE_X_ORIGINAL_NPH
	    if (nntpXPostingHost[0])
		strcpy(nntpPostingHost, nntpXPostingHost);
#endif

	    if (nntpPostingHost[0])
		rv = FeedQuerySpam(HLabel, nntpPostingHost);

	    /*
	     * A header-only article has no body and no body lines to
	     * compare, so the filter does not count it (D-555).
	     */
	    if (rv == 0 && !headerOnly) {
		SpamInfo spamInfo;

		bzero(&spamInfo, sizeof(spamInfo));
		bhash_final(&spamInfo.BodyHash);
		if (nntpPostingHost[0]) {
		    spamInfo.PostingHost = nntpPostingHost;
		    memcpy(&spamInfo.PostingHostHash, md5hash(nntpPostingHost),
					sizeof(spamInfo.PostingHostHash));
		}
		spamInfo.Lines = artLines;
		spamInfo.MsgIdHash = msgidhash(msgid);
		/*
		 * The time now, not t (when the article began to come in):
		 * a slot time more than 10 s after t resets the slot, so a
		 * slow transfer would clear a tripped slot (D-281).
		 */
		rv = SpamFilter(time(NULL), &spamInfo, &how);
	    }

	    if (rv < 0) {
		/*
		 * Reject the article as being spam
		 */ 

		if ((-rv & 31) == 1) {
		    logit(LOG_INFO, "SpamFilter/%s copy #%d: %s %d %s (%s)", 
			((how == 0) ? "dnewsfeeds" : ((how == 1) ?
					"by-post-rate" : "by-dup-body")),
			((how == 0) ? -1 : -rv),
			msgid, artLines, nntpPostingHost, subject
		    );
		}
		if (DebugOpt > 1)
		    printf("SpamFilter: %s\t%s\n", msgid, nntpPostingHost);
		artError |= LAERR_INTSPAM;
	    }
	}

	/*
	 * feedernocem (F-04): a NoCeM notice for dnocem.  Only an article
	 * of a nocemgroups group whose Subject starts with "@@" and a word
	 * character, without References, and with "@@BEGIN NCM HEADERS" in
	 * its body is saved, before it goes to the spool (buffer still holds
	 * all of it: LF line ends and no dot-stuffing, or wire format); it is
	 * queued, and dnocem started, only once it is stored (below).
	 */
	ncmTmp[0] = 0;
	if (DOpts.FeederNocem && retcode == RCOK && !artError &&
	    buffer != NULL && !headerOnly && !hdrReferences &&
	    NocemSubjectOK(subject) && NocemGroupsMatch(nglist) &&
	    headerLen <= bsize(buffer) &&
	    NocemBodyHasMarker(bstart(buffer) + headerLen, bsize(buffer) - headerLen))
	    (void)NocemQueueSave("feeder", bstart(buffer), bsize(buffer),
				DOpts.WireFormat, ncmTmp, sizeof(ncmTmp));

	/*
	 * Find which spool the article should reside on and open up
	 * a buffer fd - only if we want the article (noWrite == 0)
	 *
	 * Note that if the message is to be rejected, the article
	 * is set to a zero size on the spool, effectively deleting it
	 */

	if (retcode == RCOK && !artError && buffer != NULL) {
	    int interval = 0;
	    char z = 0;
	    uint16 spool = 0;
	    uint32 dirTime = 0;

	    h.exp = 0;
	    /*
	     * SpoolAllocTime 0: SpoolKnown() has loaded dspool.ctl again, and
	     * its metaspools have no spool object allocated yet.  GetSpool()
	     * needs one, so allocate first.
	     */
	    if (SpoolAllocTime != 0)
		spool = GetSpool(msgid, nglist, size, arttype, HLabel, &interval, &CompressLvl, &dirTime);
	    if (SpoolAllocTime == 0 || (interval && t - SpoolAllocTime >= interval)) {
		if (DebugOpt)
		    printf("Allocating new spools\n");
		ArticleFileCloseAll();
		SpoolAllocTime = t;
		AllocateSpools(SpoolAllocTime);
		spool = GetSpool(msgid, nglist, size, arttype,
						HLabel, NULL, &CompressLvl, &dirTime);
	    }
	    if (spool <= 100 && dirTime == 0) {
		/*
		 * The metaspool's directory time is 0 (see AllocateSpools()):
		 * there is no directory to store under.  Tell the peer to
		 * try again, as for a spool that cannot be written, instead
		 * of a 235 without a history record.
		 */
		logit(LOG_ERR, "%s: spool %02x has directory time 0, not stored",
							msgid, (unsigned)spool);
		artError |= LAERR_IO;
	    } else if (spool <= 100) {
		h.gmt = dirTime;
		h.exp = spool + 100;
		h.bsize = bsize(buffer) + sizeof(artHdr);
		artFd = ArticleFile(&h, &bpos);
		if (artFd >= 0) {
		    zstore = (CompressLvl >= 1 && CompressLvl <= 9);
		    h.bsize = bsize(buffer) + sizeof(artHdr);
		    /* all of it goes to disk, the padding too */
		    memset(&artHdr, 0, sizeof(artHdr));
		    artHdr.Magic1 = STORE_MAGIC1;
		    artHdr.Magic2 = STORE_MAGIC2;
		    artHdr.Version = STOREAPI_REVISION;
		    artHdr.StoreType = (DOpts.WireFormat ?
					STORETYPE_WIRE : STORETYPE_TEXT);
		    if (zstore)
			artHdr.StoreType |= STORETYPE_GZIP;
		    artHdr.HeadLen = sizeof(SpoolArtHdr);
		    artHdr.ArtHdrLen = headerLen;
		    artHdr.ArtLen = bsize(buffer);
		    artHdr.StoreLen = h.bsize + 1;
		    /*
		     * An article whose header is not on disk cannot be read
		     * back (D-458).  Set as the buffer's error, a failure
		     * here is a write error like any other: nothing more of
		     * the article is written, and the berror() check below
		     * tells the peer to try again.
		     */
		    if (WriteAll(artFd, &artHdr, sizeof(artHdr)) < 0) {
			buffer->bu_Error = errno;
			hdrFailed = 1;
		    }
		    bsetfd(buffer, artFd);
		    /*
		     * An uncompressed body stays buffered here and goes out
		     * with the terminator below in one flush.  A compressed
		     * one is written as one gzip member now, before the
		     * terminator is written uncompressed.  It is compressed
		     * in memory and written through artFd: no other
		     * descriptor for the spool file may be closed while we
		     * hold the lock on it (see ArticleOpen()).
		     */
		    if (zstore)
			bflushgz(buffer, CompressLvl);
		} else {
		    artError |= LAERR_IO;
		}
	    } else {
		/*
		 * This means we don't have metaspool object for this
		 * article.  Reject/Accept it and add it to history.
		 */
		artFd = -1;
		if ((int16)spool > -3)
		    artError |= LAERR_SPOOL;
		if ((int16)spool == -2)
		    artError |= LAERR_REJSPOOL;
	    }

	    /*
	     * Write out the article
	     */
	    h.boffset = (uint32)bpos;
	    /*
	     * The header of a compressed article is written again, now that
	     * its stored length is known.  Not after a failed write: the
	     * article is not kept, and a header written now could stay in the
	     * file after the end that ArticleFileSetSize() notes below.
	     */
	    if (zstore && berror(buffer) == 0) {
		off_t filePos;

		compressedSize = btell(buffer) - bpos;
		h.bsize = bzwrote(buffer) + sizeof(artHdr);
		filePos = lseek(artFd, 0, SEEK_CUR);
		lseek(artFd, bpos, SEEK_SET);
		artHdr.StoreLen = compressedSize;
		if (WriteAll(artFd, &artHdr, sizeof(artHdr)) < 0) {
		    buffer->bu_Error = errno;	/* as above */
		    hdrFailed = 1;
		}
		lseek(artFd, filePos, SEEK_SET);
	    }
	    /*
	     * Look before the terminator can flush the extension. Allow
	     * room for the buffer bookkeeping. If even the larger buffer
	     * would need extending, use the configured size again.
	     */
	    if (buffer->bu_Data != buffer->bu_Buf && !headerOnly &&
		    DOpts.WireFormat && !DOpts.FeederArtTypes &&
		    DOpts.FeederBufferSize >= 128 * 1024 &&
		    DOpts.FeederBufferSize < ARTICLE_BUFFER_LIMIT) {
		/* Same capacity as bopen(): bu_Buf itself holds article data. */
		int capacity = ARTICLE_BUFFER_LIMIT -
		    (int)(offsetof(Buffer, bu_Buf[0]) + sizeof(int));

		nextSize = bsize(buffer) < capacity
		    ? ARTICLE_BUFFER_LIMIT : DOpts.FeederBufferSize;
	    }
	    bwrite(buffer, &z, 1);		/* terminator (sanity check) */
	    bflush(buffer);
	    if (DebugOpt > 1)
		ddprintf("%s: b=%08lx artFd=%d boff=%d bsize=%d",
			msgid, (long)buffer, artFd,
			(int)h.boffset, (int)h.bsize
		);
	}

	/*
	 * Now report on any accumulated errors
	 *
	 * NOTE: The ordering is important as it determines which errors
	 * are given priority
	 */

	if (!responded && artError > 0) {
	    int tryAgain = 0;

	    if (artError & LAERR_POSTDUP) {
		DoArtStats(STATS_REJECTED, STATS_REJ_POSDUP, size);
		DEBUGLOG(msgid, "PostDuplicate2");
		SETREJECT("PostDuplicate2");
	    } else if (artError & LAERR_ARTINCOMPL) {
		/* our CHECK or IHAVE reservation, not another connection's */
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_ARTINCOMPL, size);
		DEBUGLOG(msgid, "ArtIncomplete");
		SETREJECT("ArtIncomplete");
	    } else if (artError & LAERR_MINSIZE){
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_TOOSMALL, size);
		DEBUGLOG(msgid, "TooSmall");
		SETREJECT("TooSmall");
	    } else if (artError & LAERR_TOOBIG){
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_TOOBIG, size);
		DEBUGLOG(msgid, "TooBig");
		SETREJECT("TooBig");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_HEADER){
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_HDRERROR, size);
		DEBUGLOG(msgid, hdrDouble ? "DuplicateHeader" : "MissingHeader");
		SETREJECT(hdrDouble ? "DuplicateHeader" : "MissingHeader");
	    } else if (artError & LAERR_NOGROUPS) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_MISSHDRS, size);
		DEBUGLOG(msgid, "NoNewsgroups");
		SETREJECT("NoNewsgroups");
	    } else if (artError & LAERR_UNAPPROVED) {
		/* As INN's "Unapproved for <group>", in the reject token style */
		char why[MAXGNAME + 16];

		snprintf(why, sizeof(why), "Unapproved/%s", unapprGroup);
		DoArtStats(STATS_REJECTED, STATS_REJ_NOTINACTV, size);
		DEBUGLOG(msgid, why);
		SETREJECT(why);
		addRejectToHistory = 1;
	    } else if (artError & LAERR_ACTIVEDROP) {
		DoArtStats(STATS_REJECTED, STATS_REJ_NOTINACTV, size);
		DEBUGLOG(msgid, "NotInActive");
		SETREJECT("NotInActive");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_MSGID) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_MSGIDMIS, size);
		DEBUGLOG(msgid, "MsgIdMismatch");
		SETREJECT("MsgIdMismatch");
	    } else if (artError & LAERR_BADDATE) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_TOOOLD, size);
		DEBUGLOG(msgid, "BadDate");
		SETREJECT("BadDate");
	    } else if (artError & LAERR_TOOOLD) {
		DoArtStats(STATS_REJECTED, STATS_REJ_TOOOLD, size);
		DEBUGLOG(msgid, "TooOld");
		SETREJECT("TooOld");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_PATHTAB) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_PATHTAB, size);
		DEBUGLOG(msgid, "PathTab");
		SETREJECT("PathTab");
	    } else if (artError & LAERR_DISTTAB) {
		(void)PreCommit(msgid, PC_DELCOMM);
		/* has the counter that a TAB in Newsgroups: had */
		DoArtStats(STATS_REJECTED, STATS_REJ_NGTAB, size);
		DEBUGLOG(msgid, "DistributionTab");
		SETREJECT("DistributionTab");
	    } else if (artError & LAERR_ARTHASNUL) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_ARTNUL, size);
		DEBUGLOG(msgid, "ArtHasNul");
		SETREJECT("artHasNul");
	    } else if (artError & LAERR_ARTHASBARECR) {
		DoArtStats(STATS_REJECTED, STATS_REJ_BARECR, size);
		DEBUGLOG(msgid, "ArtHasBareCR");
		SETREJECT("artHasBareCR");
		(void)PreCommit(msgid, PC_DELCOMM);
	    } else if (artError & LAERR_NOBYTES) {
		/* header-only feed without Bytes:; an earlier branch for it
		 * made this one unreachable, so it was logged UnknownReject */
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_NOBYTES, size);
		DEBUGLOG(msgid, "HdrOnlyNoBytes");
		SETREJECT("HdrOnlyNoBytes");
	    } else if (artError & LAERR_GRPFILTER) {
		DoArtStats(STATS_REJECTED, STATS_REJ_GRPFILTER, size);
		DEBUGLOG(msgid, "GroupFilter");
		SETREJECT("GroupFilter");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_INCFILTER) {
		DoArtStats(STATS_REJECTED, STATS_REJ_INCFILTER, size);
		DEBUGLOG(msgid, "IncomingFilter");
		SETREJECT("IncomingFilter");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_INTSPAM) {
		DoArtStats(STATS_REJECTED, STATS_REJ_INTSPAMFILTER, size);
		DEBUGLOG(msgid, "InternalSpamFilter");
		SETREJECT("InternalSpamFilter");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_EXTSPAM) {
		DoArtStats(STATS_REJECTED, STATS_REJ_EXTSPAMFILTER, size);
		DEBUGLOG(msgid, "ExternalSpamFilter");
		SETREJECT("ExternalSpamFilter");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_REJSPOOL) {
		DoArtStats(STATS_REJECTED, STATS_REJ_NOSPOOL, size);
		DEBUGLOG(msgid, "RejSpool");
		SETREJECT("Unwanted");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_SPOOL) {
		DoArtStats(STATS_REJECTED, STATS_REJ_NOSPOOL, size);
		DEBUGLOG(msgid, "NoSpool");
		SETREJECT("NoSpool");
		addRejectToHistory = 1;
	    } else if (artError & LAERR_IO) {
		/*
		 * No spool file could be opened: a full disk, an I/O
		 * error or no descriptors left.  Not in history, and the
		 * peer is told to try again later instead of dropping it.
		 */
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_IOERROR, size);
		DEBUGLOG(msgid, "IOError/Missing-dir");
		SETREJECT("IOError/Missing-dir");
		tryAgain = 1;
		++SpoolFailRun;
	    } else if (artError & LAERR_NOHDREND) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_NOHDREND, size);
		DEBUGLOG(msgid, "No end of header");
		SETREJECT("NoHdrEnd");
	    } else if (artError & LAERR_HEADERTOOBIG) {
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_BIGHEADER, size);
		DEBUGLOG(msgid, "Header too big");
		SETREJECT("HeaderTooBig");
	    }
	    /*
	     * TooBig, Unapproved and NotInActive come before the check of
	     * the Message-ID: header above.  The offered Message-ID goes
	     * into the history only when that header was read, once, and
	     * has it.  It was not read when the size limit was passed, or
	     * another error found, before it came.
	     */
	    if (addRejectToHistory && (hdrMessageId != 1 || haveMsgId == 0)) {
		(void)PreCommit(msgid, PC_DELCOMM);
		addRejectToHistory = 0;
	    }
	    responded = 1;
	    retcode = tryAgain ? RCTRYAGAIN : RCREJECT;
	}

	if (DebugOpt > 1)
	    ddprintf("nglist: %s", nglist);

	/*
	 * check output file for error, only if retcode == RCOK.
	 * If there was a problem, change the return code
	 * to RCTRYAGAIN.
	 */

	if (retcode == RCOK && buffer != NULL) {
	    int rcode;
	    if ((rcode = berror(buffer)) != 0) {
		if (spoolFailPause()) {	/* failsafe */
		    if (hdrFailed)
			logit(LOG_CRIT, "spool article header write failed: %s",
							strerror(rcode));
		    logit(LOG_CRIT, "%s Error writing article file (%s) addr=%s",
						HName, strerror(rcode), HAddr);
		}
		DoArtStats(STATS_REJECTED, STATS_REJ_FAILSAFE, size);
		DEBUGLOG(msgid, "FileWriteError");
		SETREJECT("FileWriteError");
		/* Don't add to history */
		(void)PreCommit(msgid, PC_DELCOMM);
		responded = 1;
		retcode = RCTRYAGAIN;
		++SpoolFailRun;
	    }
	}

	if (buffer != NULL) {
	    /*
	     * close our buffered I/O without closing the underlying
	     * descriptor (bclose() does not flush!).
	     */
	    bflush(buffer);
	    if (retcode == RCOK && !zstore && !berror(buffer) &&
				buffer->bu_BufSize <= ARTICLE_BUFFER_LIMIT) {
		/* keep it, without the extension a larger article needed */
		bclear(buffer);
		bsetfd(buffer, -1);
		ArticleBuffer = buffer;
	    } else {
		bclose(buffer, 0);
	    }
	    buffer = NULL;
	}

	/*
	 * If the article does not have a distribution, add one.
	 */

	if (dist[0] == 0)
	    strcpy(dist, "world");

	/*
	 * If everything is ok, commit the message
	 */

	if (retcode == RCOK) {
	    int rhist;

#if USE_POSIX_SIGMASK
	    sigset_t blocked, savedMask;
	    int maskSaved;

	    sigemptyset(&blocked);
	    sigaddset(&blocked, SIGHUP);
	    sigaddset(&blocked, SIGALRM);
	    maskSaved = (sigprocmask(SIG_BLOCK, &blocked, &savedMask) == 0);
	    if (!maskSaved)
		logit(LOG_ERR, "Unable to block article commit signals: %s", strerror(errno));
#elif USE_SYSV_SIGNALS
	    sighold(SIGHUP);
	    sighold(SIGALRM);
#else
	    int smask = sigblock((1 << SIGHUP) | (1 << SIGALRM));
#endif
	    if (headerOnly)
		h.exp |= EXPF_HEADONLY;

	    /*
	     * If we didn't store the article, reflect that in history
	     * and don't offer to feeds
	     */
	    if (artFd == -1) {
		h.boffset = 0;
		h.bsize = 0;
		h.gmt = t / 60;
		h.iter = 0;
		h.exp |= EXPF_EXPIRED;
	    }

	    rhist = HistoryAdd(msgid, &h);
	    /* postcommit only what the history has: it is refused for that */
	    if (rhist == RCOK || rhist == RCALREADY)
		(void)PreCommit(msgid, PC_POSTCOMM);

	    if (artFd == -1 && rhist == RCOK) {
		SETREJECT("DontStore");
		LogIncoming("%s + %s %s", HLabel, msgid, rejBuf);
	    } else if (rhist == RCOK) {
		char cSize[20];

		/*
		 * Change size only after storage and history succeeded.
		 * Allocate on the next write, leaving socket input alone.
		 */
		if (nextSize && ArticleBuffer && ArticleBuffer->bu_BufSize != nextSize) {
		    bclose(ArticleBuffer, 0);
		    ArticleBuffer = NULL;
		    NextArticleSize = nextSize;
		}

		/*
		 * Stored and in the history: a NoCeM notice is queued now.
		 * Nothing after this makes the article not taken, and a lost
		 * master pipe (FeedAdd() below) ends this process: queued
		 * later, it would be lost (#538).
		 */
		if (ncmTmp[0]) {
		    (void)NocemQueueCommit("feeder", ncmTmp);
		    ncmTmp[0] = 0;
		}
		SpoolFailRun = 0;	/* the spool takes articles again */
		if (compressedSize != -1)
		    sprintf(cSize, "%d", compressedSize);
		else
		    cSize[0] = 0;
		StoreStats.StoreBytes += h.bsize;
		if (compressedSize != -1)
		    StoreStats.StoreCompressedBytes += compressedSize;
		/* a header-only article has no body here to count */
		if (FeedAdd(msgid, t, &h, nglist, npath, dist,
					headerOnly, artType,
					headerOnly ? -1 : artLines,
					tbSize, tbAlt, cSize) < 0) {
		    /*
		     * If we lose our pipe, exit immediately.  The article is
		     * in the history: note the size, else the close can cut
		     * it off.
		     */
		    ArticleFileSetSize(artFd);
		    ArticleFileCloseAll();
		    LogSession();
		    ClosePathLog(1);
		    CloseArtLog(1);
		    DiabFilterClose(0);
		    exit(1);
		}
	    } else if (rhist == RCALREADY) {
		DoArtStats(STATS_REJECTED, STATS_REJ_POSDUP, size);
		DEBUGLOG(msgid, "PostDuplicate");
		SETREJECT("PostDuplicate");
		responded = 1;
		retcode = RCALREADY;
	    } else if (rhist == RCTRYAGAIN) {
		/*
		 * The history could not take the record (full disk, chain
		 * lock or index write failed): temporary, the peer offers
		 * the article again instead of dropping it.
		 */
		(void)PreCommit(msgid, PC_DELCOMM);
		DoArtStats(STATS_REJECTED, STATS_REJ_IOERROR, size);
		DEBUGLOG(msgid, "HistoryTryAgain");
		SETREJECT("HistoryTryAgain");
		responded = 1;
		retcode = RCTRYAGAIN;
	    } else {
		/*
		 * XXX: This should not happen
		 */
		DoArtStats(STATS_REJECTED, STATS_REJ_IOERROR, size);
		DEBUGLOG(msgid, "IOErrorX");
		SETREJECT("IOErrorX");
		(void)PreCommit(msgid, PC_DELCOMM);
		responded = 1;
		retcode = RCREJECT;
	    }
#if USE_POSIX_SIGMASK
	    if (maskSaved && sigprocmask(SIG_SETMASK, &savedMask, NULL) < 0)
		logit(LOG_ERR, "Unable to restore article commit signals: %s", strerror(errno));
#elif USE_SYSV_SIGNALS
	    sigrelse(SIGHUP);
	    sigrelse(SIGALRM);
#else
	    sigsetmask(smask);
#endif
	} else if (addRejectToHistory) {

#if USE_POSIX_SIGMASK
	    sigset_t blocked, savedMask;
	    int maskSaved;

	    sigemptyset(&blocked);
	    sigaddset(&blocked, SIGHUP);
	    sigaddset(&blocked, SIGALRM);
	    maskSaved = (sigprocmask(SIG_BLOCK, &blocked, &savedMask) == 0);
	    if (!maskSaved)
		logit(LOG_ERR, "Unable to block article commit signals: %s", strerror(errno));
#elif USE_SYSV_SIGNALS
	    sighold(SIGHUP);
	    sighold(SIGALRM);
#else
	    int smask = sigblock((1 << SIGHUP) | (1 << SIGALRM));
#endif

	    h.boffset = 0;
	    h.bsize = 0;
	    h.gmt = t / 60;
	    h.iter = (unsigned short)-1;
	    h.exp |= EXPF_EXPIRED;
	    (void)HistoryAdd(msgid, &h);
	    (void)PreCommit(msgid, PC_POSTCOMM);

#if USE_POSIX_SIGMASK
	    if (maskSaved && sigprocmask(SIG_SETMASK, &savedMask, NULL) < 0)
		logit(LOG_ERR, "Unable to restore article commit signals: %s", strerror(errno));
#elif USE_SYSV_SIGNALS
	    sigrelse(SIGHUP);
	    sigrelse(SIGALRM);
#else
	    sigsetmask(smask);
#endif
	}

	DoArtStats(STATS_RECEIVED, 0, size);

	if (retcode == RCOK) {
	    if (control[0]) {
		DoArtStats(STATS_ACCEPTED, STATS_CONTROL, size);
		DEBUGLOG(msgid, "AcceptedControl");
	    } else {
		DoArtStats(STATS_ACCEPTED, 0, size);
		DEBUGLOG(msgid, "Accepted");
	    }
	} else {
	    if (!responded) {
		logit(LOG_ERR, "Internal error: retcode=%d, but responded=0. Please report.\n",
		       retcode);
	    }
	}

	/* the counters restart after each status line (LogSession) */
	if (DOpts.FeederLogFrequency > 0 &&
	    Stats.RecStats.Stats[STATS_RECEIVED] >=
				(unsigned int)DOpts.FeederLogFrequency)
	    LogSession();

	/*
	 * Record the current append position, possibly
	 * updating the filesize in the article file cache.
	 *
	 * If we created a file but the return code is
	 * not RCOK, truncate the file.
	 */
	if (artFd >= 0)
	    ArticleFileSetSize(artFd);

	if (retcode != RCOK && artFd >= 0) {
	    ArticleFileTrunc(artFd, bpos);
	}

	/* a NoCeM notice not queued above: the article was not stored */
	if (ncmTmp[0])
	    NocemQueueAbort(ncmTmp);
    }
    return(retcode);
}

void
ngAddControl(char *nglist, int ngSize, const char *ctl)
{
    /*
     * If a control message, append 'control.CTLNAME' to grouplist
     */
    int l = strlen(nglist);

    if (l && nglist[l-1] == '\n')
	--l;
    if (l && nglist[l-1] == '\r')
	--l;

    if (strlen(ctl) + l < ngSize - 11)
	sprintf(nglist + l, ",control.%s", ctl);
}

/*
 * ctlAdd() - read the command of a control message from n bytes at s: the
 * value of the Control: line, a further piece of it when the line is longer
 * than the input buffer, or a continuation line.  The command is the
 * leading letters of the value, at most ctlSize - 1, and is added to
 * control in small letters: dreaderd runs "Newgroup" too, and a pattern
 * for groups is case-sensitive.  Spaces and TABs before the first letter
 * are skipped, CR and LF anywhere, as dreaderd reads it
 * (NNFeedOverview() in dreaderd/group.c: keep the two the same).  Returns 1 when the command may go on in what
 * follows, 0 when its end was found.
 */
int
ctlAdd(char *control, int ctlSize, const char *s, int n)
{
    int l = strlen(control);
    int i;

    for (i = 0; i < n; ++i) {
	if (s[i] == '\r' || s[i] == '\n' ||
			(l == 0 && (s[i] == ' ' || s[i] == '\t')))
	    continue;
	if (l + 1 >= ctlSize || !isalpha((unsigned char)s[i]))
	    return(0);
	control[l++] = tolower((unsigned char)s[i]);
	control[l] = 0;
    }
    return(1);
}

/*
 * ngAdd() - add n bytes at s to the Newsgroups: list in nglist (ngSize
 * bytes): the value of the Newsgroups: line, (sep 1) a continuation line
 * of a folded Newsgroups: header with a comma before it (D-208), or a
 * further piece of either when the line is longer than the input buffer
 * (D-209).  CR and LF are left out; the article itself is written thru
 * unchanged.  lineEnd is 0 when s is a piece and the line goes on in the
 * next one: the name at the end of s is then completed by that piece.
 * When the line has ended, the list is normalized.  A NUL byte ends the
 * line, as diablo_strlcpynl() did.
 *
 * When the list is full, commas and white space are skipped: no name is
 * lost with them.  Any other byte means that a name does not fit: the name
 * the limit cuts is left out (its bytes become commas, so a cut name is
 * never taken for another group) and -1 is returned.  LoadArticle() then
 * refuses the article (D-368).  Otherwise returns 1 when the next piece of
 * the line is to be added, 0 when the line has ended.
 */
int
ngAdd(char *nglist, int ngSize, const char *s, int n, int sep, int lineEnd)
{
    int l = strlen(nglist);
    int i;
    int k;

    /* no room for the comma: then there is none for a name after it either */
    if (sep && l + 1 < ngSize)
	nglist[l++] = ',';
    for (i = 0; i < n; ++i) {
	if (s[i] == '\r' || s[i] == '\n')
	    continue;
	if (s[i] == 0) {
	    lineEnd = 1;
	    break;
	}
	if (l + 1 >= ngSize) {
	    if (s[i] == ',' || s[i] == ' ' || s[i] == '\t')
		continue;
	    for (k = l; k > 0 && nglist[k-1] != ',' &&
		    nglist[k-1] != ' ' && nglist[k-1] != '\t'; --k)
		nglist[k-1] = ',';
	    nglist[l] = 0;
	    return(-1);
	}
	nglist[l++] = s[i];
    }
    nglist[l] = 0;
    if (lineEnd)
	NormalizeNewsgroups(nglist);
    return(!lineEnd);
}

/*
 * ngAddFolded() - add a continuation line of a folded Newsgroups: header
 * (n bytes at s, with its line end) to nglist and normalize the list
 * again.  RFC 5536 3.1.4 allows folding white space around the commas,
 * so the line holds more names of the list (D-208).  A comma goes before
 * it, as the fold may stand for one: NormalizeNewsgroups() also takes
 * white space between two names as a separator (D-206).  This is ngAdd()
 * with sep 1, and returns what it does: -1 when a name does not fit.
 * LoadArticle() calls ngAdd() itself for a continuation line longer than
 * the input buffer, to go on with its pieces (D-209).
 */
int
ngAddFolded(char *nglist, int ngSize, const char *s, int n, int lineEnd)
{
    return(ngAdd(nglist, ngSize, s, n, 1, lineEnd));
}

/*
 * xrefAdd() - add n bytes at s to the Xref: value in xref (xrefSize
 * bytes, *xrefLen of them used): the rest of the Xref: line, a further
 * piece of a line longer than the input buffer, or (sep 1) a continuation
 * line of a folded Xref:, with a space before it.  The line end at the
 * end of s (LF, CR LF, or a CR the next piece completes) is left out;
 * the article itself is written thru unchanged.  Returns 0 when it all
 * fit.  When the value is full it returns -1 and the caller adds no more:
 * the entry cut by the limit is left out, so a cut group name or number
 * is never synced to NX.
 */
int
xrefAdd(char *xref, int *xrefLen, int xrefSize, const char *s, int n, int sep)
{
    int l = *xrefLen;
    int i;

    if (n > 0 && s[n-1] == '\n')
	--n;
    if (n > 0 && s[n-1] == '\r')
	--n;
    if (sep) {
	if (l + 1 >= xrefSize)
	    return(-1);
	xref[l++] = ' ';
    }
    for (i = 0; i < n; ++i) {
	if (l + 1 >= xrefSize) {
	    if (s[i] != ' ' && s[i] != '\t') {
		while (l > 0 && xref[l-1] != ' ' && xref[l-1] != '\t')
		    --l;
	    }
	    xref[l] = 0;
	    *xrefLen = l;
	    return(-1);
	}
	xref[l++] = s[i];
    }
    xref[l] = 0;
    *xrefLen = l;
    return(0);
}

/*
 * pathPut() - write c to the copy of the Path: value for pathAdd().
 * Returns -1 when it does not fit: the copy is full.
 */
static int
pathPut(PathScan *ps, char *d, int dsize, int c)
{
    if (ps->ps_n + 1 > dsize - 1) {
	ps->ps_full = 1;
	return(-1);
    }
    d[ps->ps_n++] = c;
    return(0);
}

/*
 * pathAdd() - read n bytes at s of a Path: header into diablo's own copy of
 * its value, d (dsize bytes with its NUL), which the feed checks (a label's
 * aliases, maxpath, minpath, spamalias), the path log and the SOUT line use.
 * how is PATH_LINE for the value of the Path: line (after the colon and the
 * white space after it), PATH_FOLD for a continuation line of the header,
 * and PATH_PIECE for a further piece of either when the line is longer than
 * the input buffer; ps keeps what is needed from one call to the next.  RFC
 * 5536 3.1.5:
 *
 *	path      = "Path:" SP *WSP path-list tail-entry *WSP CRLF
 *	path-list = *( path-identity [FWS] [path-diagnostic] "!" )
 *
 * FWS includes a fold (CRLF and white space), so the path may go on over
 * continuation lines (D-405).  CR and LF are dropped, and so is the white
 * space at the start of a continuation line, the fold: "a!b" CRLF " !c"
 * becomes "a!b!c".  A fold right after a "!" ("a!b!" CRLF " c"), which the
 * syntax does not allow but other software writes, is read the same way, and
 * one with no "!" on either side ("a!b" CRLF " c") stands for one, so that
 * both names are path elements ("a!b!c"), as a fold separates two names in
 * Newsgroups: (D-208).  Spaces and TABs at the end of a line are dropped, as
 * diablo_strlcpynl() dropped them, and so are those right before or after a
 * "!", on the Path: line as on its continuation lines ("a<TAB>!" CRLF
 * " b ! c" is "a!b!c", and is accepted): that is the FWS the syntax allows
 * between a path-identity and the "!" after it, and the copy keeps none of
 * it.  A run of them between two other bytes ("a b") is copied as spaces.
 * A run is held back until the next byte of the path on the same line,
 * wherever a piece ends.  The copy stops when d is full (the name the limit
 * cuts keeps its first bytes, as before) or at a NUL byte.  The article keeps
 * its own bytes.
 *
 * Returns 1 for a TAB that the syntax does not allow inside the line: in a
 * run between two bytes of the path neither of which is a "!" (inside a
 * path-identity, or between two with no "!"), or in a run with a bare CR
 * (a CR not before the LF: not FWS, and the copy drops it, so the TAB would
 * get other neighbours).  The SOUT line separates its fields with TABs, so
 * the caller refuses the article (PathTab): "a<TAB>b!c", and "a<TAB><CR>!b"
 * on any line.  The white space of a fold, at the end of a line and next to
 * a "!" is allowed.
 */
int
pathAdd(PathScan *ps, char *d, int dsize, const char *s, int n, int how)
{
    int bad = 0;
    int i;

    if (how == PATH_LINE) {
	ps->ps_n = 0;
	ps->ps_full = 0;
    }
    if (how != PATH_PIECE) {
	/* a new line: the white space held at the end of the last is dropped */
	ps->ps_ws = 0;
	ps->ps_wsTab = 0;
	ps->ps_cr = 0;
	ps->ps_fold = (how == PATH_FOLD);
    }
    for (i = 0; i < n && !ps->ps_full; ++i) {
	int c = (unsigned char)s[i];

	if (c == '\r') {
	    /*
	     * a bare CR is not FWS; the CR before the LF only ends the line
	     * (the next one starts afresh)
	     */
	    ps->ps_cr = 1;
	    continue;
	}
	if (c == '\n')
	    continue;
	if (c == ' ' || c == '\t') {
	    if (ps->ps_fold)
		continue;
	    /* at most dsize: a run over many pieces must not wrap the count */
	    if (ps->ps_ws < dsize)
		++ps->ps_ws;
	    if (c == '\t')
		ps->ps_wsTab = 1;
	    continue;
	}
	if (c == 0) {
	    ps->ps_full = 1;
	    break;
	}
	/* the first byte after a fold: the fold separates two path elements */
	if (ps->ps_fold) {
	    ps->ps_fold = 0;
	    if (c != '!' && ps->ps_n > 0 && d[ps->ps_n - 1] != '!' &&
				pathPut(ps, d, dsize, '!') < 0)
		break;
	}
	/*
	 * white space inside the line, before this byte: next to a "!" (or
	 * at the start of the copy) it is the FWS around the delimiter and
	 * is dropped, unless a bare CR is in the run
	 */
	if (ps->ps_ws > 0 && (ps->ps_cr || (c != '!' && ps->ps_n > 0 &&
					d[ps->ps_n - 1] != '!'))) {
	    if (ps->ps_wsTab)
		bad = 1;
	    for (; ps->ps_ws > 0; --ps->ps_ws) {
		if (pathPut(ps, d, dsize, ' ') < 0)
		    break;
	    }
	}
	ps->ps_ws = 0;
	ps->ps_wsTab = 0;
	ps->ps_cr = 0;
	(void)pathPut(ps, d, dsize, c);
    }
    if (dsize > 0)
	d[ps->ps_n] = 0;
    return(bad);
}

/*
 * LOGSESSION()	- Log statistics for a session
 */

void
LogSession(void)
{
    time_t t = time(NULL);
    int32 dt = t - SessionMark;
    long long nuse;
    long long tested = (long long)Stats.RecStats.Stats[STATS_IHAVE] +
		    Stats.RecStats.Stats[STATS_CHECK] +
		    Stats.RecStats.Stats[STATS_TAKETHIS];

    /* the total is kept and printed by the master, not by this child */
    if (FeedFo != NULL && tested > 0) {
	fprintf(FeedFo, "TESTED\t%lld\n", tested);
	fflush(FeedFo);
    }

    nuse = (long long)Stats.RecStats.Stats[STATS_CHECK] +
					Stats.RecStats.Stats[STATS_IHAVE];
    if (nuse < Stats.RecStats.Stats[STATS_RECEIVED])
	nuse = Stats.RecStats.Stats[STATS_RECEIVED];

    if (StoreStats.StoreCompressedBytes > 0.0) {
	logit(LOG_INFO, "store secs=%d artbytes=%.0f compbytes=%.0f",
	 	dt,
		StoreStats.StoreBytes,
		StoreStats.StoreCompressedBytes
	);
	bzero(&StoreStats, sizeof(StoreStats));
    }

    logit(LOG_NOTICE, "%-20s secs=%d ihave=%u chk=%u takethis=%u rec=%u acc=%u ref=%u precom=%u postcom=%u his=%u badmsgid=%u ifilthash=%u rej=%u ctl=%u spam=%u err=%u recbytes=%.0f accbytes=%.0f rejbytes=%.0f (%lld/sec) addr=%s",
	HName,
	dt,
	Stats.RecStats.Stats[STATS_IHAVE],
	Stats.RecStats.Stats[STATS_CHECK],
	Stats.RecStats.Stats[STATS_TAKETHIS],
	Stats.RecStats.Stats[STATS_RECEIVED],
	Stats.RecStats.Stats[STATS_ACCEPTED],
	Stats.RecStats.Stats[STATS_REFUSED],
	Stats.RecStats.Stats[STATS_REF_PRECOMMIT],
	Stats.RecStats.Stats[STATS_REF_POSTCOMMIT],
	Stats.RecStats.Stats[STATS_REF_HISTORY],
	Stats.RecStats.Stats[STATS_REF_BADMSGID],
	Stats.RecStats.Stats[STATS_REF_IFILTHASH],
	Stats.RecStats.Stats[STATS_REJECTED],
	Stats.RecStats.Stats[STATS_CONTROL],
	Stats.RecStats.Stats[STATS_REJ_INTSPAMFILTER] +
				Stats.RecStats.Stats[STATS_REJ_EXTSPAMFILTER],
	Stats.RecStats.Stats[STATS_REJ_ERR],
	Stats.RecStats.ReceivedBytes,
	Stats.RecStats.AcceptedBytes,
	Stats.RecStats.RejectedBytes,
	nuse / ((dt == 0) ? 1 : dt),
	HAddr
    );
    if (Stats.SpoolStats.Arts[STATS_S_ARTICLE] ||
			Stats.SpoolStats.Arts[STATS_S_HEAD] ||
			Stats.SpoolStats.Arts[STATS_S_BODY] ||
			Stats.SpoolStats.Arts[STATS_S_STAT])
	logit(LOG_INFO, "%-20s spoolstats secs=%d stat=%u head=%u body=%u article=%u bytes=%.0f addr=%s",
		HName,
		dt,
		Stats.SpoolStats.Arts[STATS_S_STAT],
		Stats.SpoolStats.Arts[STATS_S_HEAD],
		Stats.SpoolStats.Arts[STATS_S_BODY],
		Stats.SpoolStats.Arts[STATS_S_ARTICLE],
		Stats.SpoolStats.ArtsBytesSent,
		HAddr
    );
    if (Stats.RecStats.Stats[STATS_REJECTED] > 0)
	logit(LOG_INFO, "%-20s rejstats rej=%u failsafe=%u misshdrs=%u tooold=%u grpfilt=%u intspamfilt=%u extspamfilt=%u incfilter=%u nospool=%u ioerr=%u notinactv=%u pathtab=%u ngtab=%u posdup=%u hdrerr=%u toosmall=%u incompl=%u nul=%u nobytes=%u proto=%u msgidmis=%u nohdrend=%u bighdr=%u barecr=%u err=%u toobig=%u addr=%s",
	HName,
	Stats.RecStats.Stats[STATS_REJECTED],
	Stats.RecStats.Stats[STATS_REJ_FAILSAFE],
	Stats.RecStats.Stats[STATS_REJ_MISSHDRS],
	Stats.RecStats.Stats[STATS_REJ_TOOOLD],
	Stats.RecStats.Stats[STATS_REJ_GRPFILTER],
	Stats.RecStats.Stats[STATS_REJ_INTSPAMFILTER],
	Stats.RecStats.Stats[STATS_REJ_EXTSPAMFILTER],
	Stats.RecStats.Stats[STATS_REJ_INCFILTER],
	Stats.RecStats.Stats[STATS_REJ_NOSPOOL],
	Stats.RecStats.Stats[STATS_REJ_IOERROR],
	Stats.RecStats.Stats[STATS_REJ_NOTINACTV],
	Stats.RecStats.Stats[STATS_REJ_PATHTAB],
	Stats.RecStats.Stats[STATS_REJ_NGTAB],
	Stats.RecStats.Stats[STATS_REJ_POSDUP],
	Stats.RecStats.Stats[STATS_REJ_HDRERROR],
	Stats.RecStats.Stats[STATS_REJ_TOOSMALL],
	Stats.RecStats.Stats[STATS_REJ_ARTINCOMPL],
	Stats.RecStats.Stats[STATS_REJ_ARTNUL],
	Stats.RecStats.Stats[STATS_REJ_NOBYTES],
	Stats.RecStats.Stats[STATS_REJ_PROTOERR],
	Stats.RecStats.Stats[STATS_REJ_MSGIDMIS],
	Stats.RecStats.Stats[STATS_REJ_NOHDREND],
	Stats.RecStats.Stats[STATS_REJ_BIGHEADER],
	Stats.RecStats.Stats[STATS_REJ_BARECR],
	Stats.RecStats.Stats[STATS_REJ_ERR],
	Stats.RecStats.Stats[STATS_REJ_TOOBIG],
	HAddr
    );
    bzero(&Stats, sizeof(Stats));
    SessionMark = t;
}

void
LogSession2(void)
{
    int dt = (int)(time(NULL) - SessionMark);

    logit(LOG_INFO, 
	"DIABLO uptime=%d:%02d arts=%s tested=%s bytes=%s fed=%s",
	dt / 3600,
	dt / 60 % 60,
	ftos(TtlStats.ArtsReceived),
	ftos(TtlStats.ArtsTested),
	ftos(TtlStats.ArtsBytes),
	ftos(TtlStats.ArtsFed)
    );
}

void
DoStats(FILE *fo, int dt, int raw)
{
    if (raw)
	xfprintf(fo, "211 DIABLO timenow=%lld uptime=%d:%02d arts=%.0f tested=%.0f bytes=%.0f fed=%.0f\r\n",
		(long long)time(NULL),
		dt / 3600, dt / 60 % 60,
		TtlStats.ArtsReceived,
		TtlStats.ArtsTested,
		TtlStats.ArtsBytes,
		TtlStats.ArtsFed
    );
    else
	xfprintf(fo, "211 DIABLO timenow=%lld uptime=%d:%02d arts=%s tested=%s bytes=%s fed=%s\r\n",
		(long long)time(NULL),
		dt / 3600, dt / 60 % 60,
		ftos(TtlStats.ArtsReceived),
		ftos(TtlStats.ArtsTested),
		ftos(TtlStats.ArtsBytes),
		ftos(TtlStats.ArtsFed)
    );
}

/*
 * DOCOMMAND() - handles a control connection
 */

#define DICMD_TIMEOUT	5	/* seconds to wait for a command */

static void
DumpHistEnded(int status)
{
    DumpHistPid = 0;
    if (status != 0)
	logit(LOG_ERR, "dumphist %s failed", PatDbExpand(DumpHistPat));
}

/*
 * The child of "dicmd dumphist": the copy can take minutes, and the master
 * must go on with its work meanwhile.  It keeps only the dicmd connection
 * and ends the reply when the program is done, so dicmd returns then, as
 * before.  Listen sockets and session pipes must not stay open here.  With
 * DidFork set the master's signal handlers do nothing here, so the child
 * waits for the program also when all processes named diablo get a SIGTERM.
 */
static void
RunDumpHist(const char *prog, int cfd)
{
    int fd;
    int r;

    for (fd = 3; fd < MAXFDS; ++fd) {
	if (fd != cfd)
	    close(fd);
    }
    r = system(prog);
    send(cfd, ".\n", 2, 0);
    _exit(r != 0);
}

void
DoCommand(int ufd)
{
    int fd;
    struct sockaddr_in asin;
    ACCEPT_ARG3_TYPE alen = sizeof(asin);
    int count = 20;

    /*
     * This can be a while() or an if(), but apparently some OS's fail to
     * properly handle O_NONBLOCK for accept() on unix domain sockets so...
     */

    while (--count > 0) {
	FILE *fi;
	FILE *fo;
	int retain = 0;		/* of this connection only */

	/* -1 is the error; 0 is a connection like any other (D-461) */
	if ((fd = accept(ufd, (struct sockaddr *)&asin, &alen)) < 0)
	    break;
	fcntl(fd, F_SETFL, 0);
	/*
	 * A program diablo runs (shutdown_cleanup, an external filter)
	 * must not inherit the connection: a pause or exit keeps it
	 * open until done, and a copy would keep the client waiting.
	 */
	fcntl(fd, F_SETFD, FD_CLOEXEC);
	/*
	 * This is the main loop: a client that sends no command must not
	 * stop the feeder (D-538).  The read fails then, and the
	 * connection is closed.
	 */
	{
	    struct timeval tv = { DICMD_TIMEOUT, 0 };

	    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, (void *)&tv, sizeof(tv));
	}
	fo = fdopen(dup(fd), "w");
	fi = fdopen(fd, "r");
	if (fo)
	    fcntl(fileno(fo), F_SETFD, FD_CLOEXEC);

	if (fi && fo) {
	    char buf[MAXLINE];

	    while (fgets(buf, sizeof(buf), fi) != NULL) {
		char *s1;
		char *s2;

		if (DebugOpt)
		    printf("%d << %s\n", (int)getpid(), buf);

		if ((s1 = strtok(buf, " \t\r\n")) == NULL)
		    continue;
		s2 = strtok(NULL, "\n");
		if (strcmp(s1, "status") == 0) {
		    fprintf(fo, "211 Paused=%d Exiting=%d Forks=%d NFds=%d MaxFds=%d\r\n",
			PausedCount, Exiting, NumForks, countFds(&RFds), MaxFds
		    );
		} else if (strcmp(s1, "version") == 0) {
		    fprintf(fo, "211 DIABLO Version %s - %s\r\n", VERS, SUBREV);
		} else if (strcmp(s1, "flush") == 0) {
		    fprintf(fo, "211 Flushing feeds\n");
		    fflush(fo);
		    flushFeeds(0);
		    CloseIncomingLog(1);
		    ClosePathLog(1);
		    CloseArtLog(1);
		} else if (strcmp(s1, "pause") == 0) {
		    retain = RET_PAUSE;
		    ++PausedCount;
		    ReadOnlyMode = 0;
		    ReadOnlyCount = 0;
		    bzero(PipeReadOnly, sizeof(PipeReadOnly));
		    fprintf(fo, "200 Pause, count %d.\n", PausedCount);
		    if (PausedCount == 1) {
			int i;

			for (i = 0; i < MAXFDS; ++i) {
			    if (PidAry[i].tr_Pid) {
				Kill(PidAry[i].tr_Pid, SIGHUP);
			    }
			}
		    }
		} else if (strcmp(s1, "readonly") == 0) {
		    retain = RET_PAUSE;
		    ReadOnlyMode = 1;
		    ReadOnlyCount = 0;
		    bzero(PipeReadOnly, sizeof(PipeReadOnly));
		    fprintf(fo, "200 Read-only mode %d.\n", ReadOnlyMode);
		    {
			int i;

			for (i = 0; i < MAXFDS; ++i) {
			    if (PidAry[i].tr_Pid) {
				Kill(PidAry[i].tr_Pid, SIGALRM);
			    }
			}
		    }
		} else if (strcmp(s1, "child-is-readonly") == 0) {
		    pid_t pid = (s2 != NULL) ? (pid_t)atoi(s2) : 0;
		    int i;

		    /* not one whose pipe has ended: DoPipe() is done with it */
		    for (i = 0; pid > 0 && i < MaxFds; ++i) {
			if (PidAry[i].tr_Pid == pid && FD_ISSET(i, &RFds))
			    CountReadOnly(i);
		    }
		} else if (strcmp(s1, "go") == 0) {
		    int i;

		    if ((PausedCount == 1) && ReadOnlyMode) {
			for (i = 0; i < MAXFDS; ++i) {
			    if (PidAry[i].tr_Pid) {
				Kill(PidAry[i].tr_Pid, SIGHUP);
			    }
			}
			ReadOnlyMode = 0;
		    }

		    /*
		     * A pause or readonly that still waits for sessions or
		     * a dumphist is over too.  Without the "." line dicmd
		     * exits with 1, so a script does not take it for a pause
		     * that is in place (D-754).  dicmd reads to the end of
		     * the connection then: shutdown() ends it also when a
		     * rebuild of the host cache has a copy of it.  The
		     * counter is 0 already for a readonly without a pause.
		     */
		    if (PausedCount == 0 || --PausedCount == 0) {
			Retain *ret;

			for (ret = ReBase; ret != NULL; ret = ret->re_Next) {
			    if (ret->re_What == RET_PAUSE && ret->re_Fo) {
				fprintf(ret->re_Fo,
				    "400 Ended by go before it was complete\n");
				fflush(ret->re_Fo);
				shutdown(fileno(ret->re_Fo), SHUT_WR);
				fclose(ret->re_Fo);
				ret->re_Fo = NULL;
			    }
			}
			FinishRetain(RET_PAUSE);	/* close and free them */
		    }

		    if (ReadOnlyMode && !PausedCount)
			ReadOnlyMode = 0;

		    fprintf(fo, "200 Resume, count %d\n", PausedCount);
		} else if (strcmp(s1, "quit") == 0) {
		    fprintf(fo, "200 Goodbye\n");
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "stats") == 0) {
		    int dt = (int)(time(NULL) - SessionBeg);
		    DoStats(fo, dt, 0);
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "rawstats") == 0) {
		    int dt = (int)(time(NULL) - SessionBeg);
		    DoStats(fo, dt, 1);
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "spaminfo") == 0) {
		    if (DOpts.SpamFilterOpt != NULL)
			DumpSpamFilterCache(fo, 0);
		    else
			fprintf(fo, "Internal spamfilter disabled\n");
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "feednotify") == 0) {
		    DoFeedNotify(fo, s2);
		    break;
		} else if (strcmp(s1, "listnotify") == 0) {
		    DoListNotify(fo, s2);
		    break;
		} else if (strcmp(s1, "dumpfeed") == 0) {
		    if (s2 != NULL)
			DumpFeedInfo(fo, s2);
		    else
			DumpAllFeedInfo(fo);
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "info") == 0) {
		    fprintf(fo, "Max filedescriptors in use: %d\n", MaxFds);
		    fprintf(fo, "Internal Spamfilter: %s\n",
				DOpts.SpamFilterOpt != NULL ? "enabled" : "disabled");
		    fprintf(fo, "External Spamfilter: %s\n",
				DOpts.FeederFilter ? "enabled" : "disabled");
		    fprintf(fo, "Readonly mode: %s\n",
				ReadOnlyMode ? "on" : "off");
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "exit") == 0 || strcmp(s1, "aexit")==0) {
		    int i;

		    if (s1[0] == 'e')
			retain = RET_CLOSE;

		    fprintf(fo, "211 Exiting\n");
		    fflush(fo);

		    if (Exiting == 0) {
			Exiting = 1;
			for (i = 0; i < MAXFDS; ++i) {
			    if (PidAry[i].tr_Pid) {
				Kill(PidAry[i].tr_Pid, SIGHUP);
			    }
			}
		    } else {
			fprintf(fo, "200 Exit is already in progress\n");
		    }
		    flushFeeds(0);
		} else if (strcmp(s1, "debug") == 0) {
		    zfreeStr(&SysMemPool, &DebugLabel);

		    if (s2 != NULL)		/* the label, without blanks */
			s2 = strtok(s2, " \t\r");
		    if (s2) {
			DebugLabel = zallocStr(&SysMemPool, s2);
			fprintf(fo, "200 Debugging '%s'\n", DebugLabel);
		    } else {
			DebugLabel = NULL;
			fprintf(fo, "200 Debugging turned off\n");
		    }
		} else if (strcmp(s1, "dumphist") == 0) {
		    const char *f1;
		    int status;

		    /* one that has ended may not be reaped yet */
		    if (DumpHistPid > 0 &&
			waitpid(DumpHistPid, &status, WNOHANG) == DumpHistPid)
			DumpHistEnded(status);
		    f1 = PatDbExpand(DumpHistPat);

		    if (f1 == NULL || strcmp(f1, "NONE") == 0) {
			fprintf(fo, "400 No dumphist program configured\n");
		    } else if (DumpHistPid > 0) {
			fprintf(fo, "400 dumphist is already running\n");
		    } else {
			sigset_t blocked, saved;
			int masked;

			fflush(fo);
			/* no sigHup() in a child without DidFork */
			sigemptyset(&blocked);
			sigaddset(&blocked, SIGHUP);
			sigaddset(&blocked, SIGINT);
			sigaddset(&blocked, SIGTERM);
			masked = (sigprocmask(SIG_BLOCK, &blocked, &saved) == 0);
			DumpHistPid = fork();
			if (DumpHistPid == 0)
			    DidFork = 1;
			if (masked)
			    sigprocmask(SIG_SETMASK, &saved, NULL);
			if (DumpHistPid == 0)
			    RunDumpHist(f1, fileno(fo));
			if (DumpHistPid > 0)
			    break;	/* the child sends the "." */
			DumpHistPid = 0;
			logit(LOG_ERR, "dumphist %s: fork failed: %s", f1,
							strerror(errno));
			fprintf(fo, "400 dumphist: fork failed\n");
		    }
		} else if (strcmp(s1, "config") == 0) {
		    if (s2 != NULL) {
			char *opt;
			char *cmd;
			if ((cmd = strtok(s2, " \t")) != NULL &&
			    (opt = strtok(NULL, " \t")) != NULL) {
			    int cmdErr = 0;
			    if (SetCommand(fo, cmd, opt, &cmdErr) == 0 && cmdErr == 0) {
				CheckConfigOptions(1);
				fprintf(fo, "Set '%s' to '%s'\n", cmd, opt);
				InitSpamFilter();
			    } else if (cmdErr == 1) {
				fprintf(fo, "Invalid config command: %s %s\n",
								cmd, opt);
				fprintf(fo, "Usage: config command option\n");
			    } else {
				fprintf(fo, "Invalid option for config command: %s %s\n",
								 cmd, opt);
				fprintf(fo, "Usage: config command option\n");
			    }
			} else {
			    DumpConfigOptions(fo, s2, CONF_FEEDER);
			}
		    } else {
			DumpConfigOptions(fo, NULL, CONF_FEEDER);
		    }
		} else if (strcmp(s1, "help") == 0) {
		    fprintf(fo,"Supported commands:\n");
		    fprintf(fo,"   help     you are looking at it\n");
		    fprintf(fo,"   status   short status line\n");
		    fprintf(fo,"   info     show some running configuration options\n");
		    fprintf(fo,"   version  return diablo version\n");
		    fprintf(fo,"   pause    close all incoming connections and stop accepting new ones\n");
		    fprintf(fo,"   go       continue after a pause\n");
		    fprintf(fo,"   readonly don't allow incoming articles\n");
		    fprintf(fo,"   config   view/set run-time config\n");
		    fprintf(fo,"   stats    general server statistics\n");
		    fprintf(fo,"   rawstats general server statistics (without pretty printing)\n");
		    fprintf(fo,"   spaminfo dump internal spamfilter cache\n");
		    fprintf(fo,"   dumpfeed dump in-memory copy of outgoing feed details\n");  
		    fprintf(fo,"   exit     close all connections and exit\n");
		} else {
		    fprintf(fo, "500 Unrecognized command: %s\n", s1);
		}
		if (retain == 0)
		    fprintf(fo, ".\n");
		fflush(fo);
		if (retain)
		    break;
	    }
	}
	if (retain) {
	    Retain *ret = zalloc(&ParProcMemPool, sizeof(Retain));

	    ret->re_Next = ReBase;
	    ret->re_Fi = fi;
	    ret->re_Fo = fo;
	    ret->re_What = retain;
	    ReBase = ret;
	} else {
	    if (fi)
		fclose(fi);
	    if (fo)
		fclose(fo);
	}
	{
	    fd_set rfds = RFds;
	    struct timeval tv = { 0, 0 };

	    select(ufd + 1, &rfds, NULL, NULL, &tv);
	    if (!FD_ISSET(ufd, &rfds))
		count = 1;
	}
    }
}

/*
 * Handle feed registration and notification
 *
 * We get a dicmd command of 'feednotify switch: on|off:label
 *
 * We then send 1 byte packets to the Unix domain DGRAM socket when
 * an article has been flushed to the dqueue file for that label.
 */
void
DoFeedNotify(FILE *fo, char *info)
{
    Feed *fe;
    int which = 1;

    if (info == NULL)
	return;
    if (strncmp(info, "off", 3) == 0)
	which = 0;
    info = strchr(info, ':');
    if (info == NULL)
	    return;
    info++;
    for (fe = FeBase; fe != NULL; fe = fe->fe_Next) {
	    if (strcmp(info, fe->fe_Label) == 0)
		break;
    }
    if (fe == NULL)
	return;
    if (which == 0) {
	if (fe->fe_NotifyFd != -1) {
	    close(fe->fe_NotifyFd);
	    fe->fe_NotifyFd = -1;
	}
	return;
    }
    if (fe->fe_NotifyFd != -1) {
	close(fe->fe_NotifyFd);
	fe->fe_NotifyFd = -1;
    }
    fe->fe_NotifyFd = OpenFeedNotify(fe->fe_Label);
}

void
DoListNotify(FILE *fo, char *l)
{
    Feed *fe;

    for (fe = FeBase; fe != NULL; fe = fe->fe_Next) {
	if (l == NULL || strcmp(l, fe->fe_Label) == 0)
	    fprintf(fo, "%3s %s\n", 
				(fe->fe_NotifyFd == -1) ? "off" : "on",
				fe->fe_Label);
    }
}

/*
 * REMOTE FEED CODE
 */

FILE *Ft;
int  FtNumCommit;

void
FeedRSet(FILE *fo)
{
    /*
     * A second feedrset without a feedcommit: close the file of the
     * first one, and no feedadd/feeddel/feedcommit on a NULL Ft when
     * the open below fails.
     */
    if (Ft != NULL)
	fclose(Ft);
    FeedTableReady = 0;
    Ft = xfopen("w", "%s/%s.new", PatExpand(FeedsHomePat), HLabel);
    if (Ft != NULL) {
	FeedTableReady = 1;
	FtNumCommit = 0;
	xfprintf(fo, "290 Label Reset\r\n");
    } else {
	xfprintf(fo, "490 file create failed\r\n");
    }
}

void
FeedList(FILE *fo)
{
    FILE *f;
    char buf[MAXGNAME + 20];
    f = xfopen("r", "%s/%s", PatExpand(FeedsHomePat), HLabel);
    if (f != NULL) {
	char *cmd;
	char *pat;
	char *p;
	xfprintf(fo, "291 Feed list follows\r\n");
	while (!feof(f) && fgets(buf, sizeof(buf), f) != NULL) {
	    buf[strlen(buf) - 1] = '\0';
	    cmd = buf;
	    for (p = cmd; *p && !isspace((unsigned char)*p); p++);
	    *p = '\0';
	    if (strcmp(cmd, "addgroup") == 0)
		cmd = "feedadd";
	    else if (strcmp(cmd, "delgroup") == 0)
		cmd = "feeddel";
	    else if (strcmp(cmd, "delgroupany") == 0)
		cmd = "feeddelany";
	    for (pat = ++p; *pat && isspace((unsigned char)*pat); pat++);
	    xfprintf(fo, "%s %s\r\n", cmd, pat);
	}
	fclose(f);
	xfprintf(fo, ".\r\n");
    } else {
	xfprintf(fo, "490 No feed information available\r\n");
    }
}

void
FeedCommit(FILE *fo)
{
    char path1[PATH_MAX];
    char path2[PATH_MAX];
    int n1, n2;

    n1 = snprintf(path1, sizeof(path1), "%s/%s.new", PatExpand(FeedsHomePat), HLabel);
    n2 = snprintf(path2, sizeof(path2), "%s/%s", PatExpand(FeedsHomePat), HLabel);
    fflush(Ft);
    if (n1 < 0 || n1 >= (int)sizeof(path1) || n2 < 0 || n2 >= (int)sizeof(path2)) {
	/* a truncated name would rename or remove a different file */
	xfprintf(fo, "490 feed file path too long\r\n");
    } else if (ferror(Ft)) {
	remove(path1);
	xfprintf(fo, "490 file write failed\r\n");
    } else {
	if (FtNumCommit == 0) {
	    xfprintf(fo, "290 empty feed list, reverting to initial\r\n");
	    remove(path1);
	    remove(path2);
	} else {
	    if (rename(path1, path2) == 0)
		xfprintf(fo, "290 feed commit complete\r\n");
	    else
		xfprintf(fo, "490 file rename failed\r\n");
	}
        TouchNewsFeed();
    }
    fclose(Ft);
    Ft = NULL;
    FeedTableReady = 0;
}

void
FeedAddDel(FILE *fo, char *gwild, int add)
{
    int i;

    if (strlen(gwild) > MAXGNAME - 8) {
	xfprintf(fo, "490 wildcard too long\r\n");
	return;
    }
    if (FtNumCommit == MAXFEEDTABLE) {
	xfprintf(fo, "490 too many entries, max is %d\r\n", MAXFEEDTABLE);
	return;
    }
    for (i = 0; gwild[i]; ++i) {
	if (isalnum((unsigned char)gwild[i]))
	    continue;
	if (gwild[i] == '*')
	    continue;
	if (gwild[i] == '?')
	    continue;
	if (gwild[i] == '.')
	    continue;
	if (gwild[i] == '-')
	    continue;
	if (gwild[i] == '+')
	    continue;
	{
	    /* the byte as ReplyEcho() shows it: a control byte is '?' */
	    char bad[2];

	    bad[0] = gwild[i];
	    bad[1] = 0;
	    xfprintf(fo, "490 illegal character: %s\r\n", ReplyEcho(bad));
	}
	break;
    }
    if (gwild[i] == 0) {
	xfprintf(fo, "290 ok\r\n");
	fprintf(Ft, "%s\t%s\n",
		((add == 1) ? "addgroup" :
		 (add == -1) ? "delgroup" :
		 /* add == -2 */ "delgroupany"), gwild);
	++FtNumCommit;
    }
}

/*
 * In a feed child: close the child's copies of the control connections
 * the master keeps for a pause, readonly or exit.  They need not be below
 * MaxFds, so the close loop after the fork may miss them; only the master
 * answers them.  The master flushed each one after its reply, so fclose()
 * writes nothing.
 */
void
CloseRetain(void)
{
    Retain *ret;

    while ((ret = ReBase) != NULL) {
	ReBase = ret->re_Next;
	if (ret->re_Fi)
	    fclose(ret->re_Fi);
	if (ret->re_Fo)
	    fclose(ret->re_Fo);
	zfree(&ParProcMemPool, ret, sizeof(Retain));
    }
}

void
FinishRetain(int what)
{
    Retain *ret;
    Retain **pret;

    for (pret = &ReBase; (ret = *pret) != NULL; ) {
	if (ret->re_What == what) {
	    if (ret->re_Fo)
		fprintf(ret->re_Fo, "200 Operation Complete\n.\n");
	    *pret = ret->re_Next;
	    if (ret->re_Fi)
		fclose(ret->re_Fi);
	    if (ret->re_Fo)
		fclose(ret->re_Fo);
	    zfree(&ParProcMemPool, ret, sizeof(Retain));
	} else {
	    pret = &ret->re_Next;
	}
    }
}

int
QueueRange(const char *label, int *pqnum, int *pqarts, int *pqrun)
{
    FILE *fi = xfopen("r", "%s/.%s.seq", PatExpand(DQueueHomePat), label);
    int r = -1;

    if (fi) {
	int qbeg;
	int qend;
	if (fscanf(fi, "%d %d", &qbeg, &qend) == 2) {
	    r = 0;
	    *pqrun = 0;
	    *pqarts = -1;
	    *pqnum = qend - qbeg;

	    if (*pqnum < 500000) {
		int i;

		*pqarts = 0;
		for (i = qbeg; i < qend; ++i) {
		    FILE *fj = xfopen("r", "%s/%s.S%05d", PatExpand(DQueueHomePat), label, i);
		    if (fj) {
			char buf[256];
			int begin = 1;	/* buf has the beginning of a line */

			struct flock fl = { 0 };

			/* a # line is a comment or was sent (dnewslink) */
			while (fgets(buf, sizeof(buf), fj) != NULL) {
			    if (begin && buf[0] != '#')
				++*pqarts;
			    begin = (strchr(buf, '\n') != NULL);
			}
			/*
			 * A dnewslink working on the file holds a write lock
			 * on all of it (xflock XLOCK_EX).  Ask with F_GETLK:
			 * taking the lock ourselves needs a descriptor open
			 * for writing (on this read-only one F_SETLK fails
			 * with EBADF, so every file counted as running), and
			 * would make a dnewslink starting on the file in that
			 * moment skip it.
			 */
			fl.l_type = F_WRLCK;
			fl.l_whence = SEEK_SET;
			if (fcntl(fileno(fj), F_GETLK, &fl) == 0 &&
			    fl.l_type != F_UNLCK)
			    ++*pqrun;
			fclose(fj);
		    }
		}
	    }
	}
	fclose(fi);
    }
    return(r);
}

int
countFds(fd_set *rfds)
{
    int i;
    int count = 0;

    for (i = 0; i < MAXFDS; ++i) {
	if (FD_ISSET(i, rfds))
	    ++count;
    }
    return(count);
}

/*
 * ArticleFile() - calculate article filename, open, and cache descriptors.
 *		   assigns h->iter, uses h->exp and h->gmt.  Assign *pbpos
 *		   and lseek's the descriptor to the start position for the
 *		   next article write.  The file is exclusively locked.
 *
 *		   The lock is all that keeps another feeder process from
 *		   appending to the same file (each keeps its own append
 *		   offset).  POSIX releases a process's fcntl locks on a
 *		   file when it closes ANY descriptor for that file, so
 *		   while the file is in the cache, this process must not
 *		   open and close it again, nor close a dup() of af_Fd:
 *		   ArticleOpen() reads such a file through af_Fd.
 *
 *		   NOTE!  We never create 'older' directories.  This could
 *		   lead to an offset,size being stored for a message, the
 *		   spool file getting deleted, then the spool file getting
 *		   recreated and a new message written.  Then an attempt to 
 *		   feed the old message would result in corrupt data.
 *
 *		   There are a number of post-write reject cases, including
 *		   spam cache hits, file too large, in-transit history 
 *		   collisions, and so forth.  Rather then ftruncate() the
 *		   spool file, the feeder now simply lseek's back and 
 *		   overwrites the dead article.  Diablo will do a final
 *		   ftruncate() on the file when the descriptor is finally
 *		   closed.
 */

typedef struct AFCache {
    int		af_Fd;
    off_t	af_AppendOff;	/* cached append offset		*/
    off_t	af_FileSize;	/* calculated current file size	*/
    uint32	af_Slot;	/* 10 minute bounded    	*/
    uint16	af_Iter;
    uint16	af_Spool;
    time_t	af_OpenTime;
} AFCache;

AFCache AFAry[MAXDIABLOFDCACHE];
int AFNum;
time_t AFFlushTime = 0;

void
ArticleFileInit(void)
{
    int i;

    bzero(&AFAry, sizeof(AFAry));
    for (i = 0; i < MAXDIABLOFDCACHE; ++i)
	AFAry[i].af_Fd = -1;
    AFFlushTime = time(NULL);
}

/*
 * ArticleFileCached() - the cached append descriptor of the file at path,
 * matched by inode, or -1.  stat() opens no descriptor, so it cannot
 * release a lock.
 */
static int
ArticleFileCached(const char *path)
{
    struct stat ps;
    int i;

    if (stat(path, &ps) != 0)
	return(-1);
    for (i = 0; i < AFNum; ++i) {
	struct stat st;

	if (AFAry[i].af_Fd >= 0 && fstat(AFAry[i].af_Fd, &st) == 0 &&
	    st.st_dev == ps.st_dev && st.st_ino == ps.st_ino)
	    return(AFAry[i].af_Fd);
    }
    return(-1);
}

/*
 * spoolFailPause() - an article could not be written to the spool: wait a
 *		      second and return 1, or return 0 at once when the
 *		      last pause is less than SPOOL_FAIL_PAUSE seconds ago.
 *		      The callers log the article only with a pause.
 */
int
spoolFailPause(void)
{
    static time_t last = 0;
    time_t now = time(NULL);

    if (now >= last && now - last < SPOOL_FAIL_PAUSE)
	return(0);
    sleep(1);
    last = time(NULL);
    return(1);
}

int
ArticleFile(History *h, off_t *pbpos)
{
    AFCache	*af = NULL;
    int		rfd = -1;
    int		openErr;

    /*
     * Look for entry in cache.
     */

    {
	int i;

	for (i = 0; i < AFNum; ++i) {
	    AFCache *raf = &AFAry[i];

	    if (raf->af_Slot == h->gmt && raf->af_Spool == H_SPOOL(h->exp) &&
			raf->af_FileSize + h->bsize < SPOOL_MAX_FILE_SIZE) {
		struct stat st;

		/*
		 * The file, or its directory, may have been removed while
		 * we had it open (dexpire expiring down to the newest
		 * directory): writing on would lose the article.  Open a
		 * new file instead; the directory is created again below.
		 */
		if (fstat(raf->af_Fd, &st) == 0 && st.st_nlink == 0) {
		    logit(LOG_NOTICE, "spool file for slot %08x was removed while open, opening a new one",
			(unsigned int)raf->af_Slot);
		    ArticleFileClose(i);
		    cdreset();
		    break;
		}
		af = raf;
		break;
	    }
	}
    }

    /*
     * Add new entry to cache.  If we hit the wall, close the last entry
     * in the cache.  If we are in feeder mode, the cache is degenerate with
     * only one entry.  If in reader mode, the cache is reasonably-sized.
     */

    if (af == NULL) {
	int cnt;
	int maxdfd = MAXDIABLOFDCACHE;

	/*
	 * blow away LRU if cache is full
	 */

	if (AFNum == maxdfd) {
	    ArticleFileClose(maxdfd - 1);
	    --AFNum;
	}

	/*
	 * our new entry
	 */

	af = &AFAry[AFNum];

	bzero(af, sizeof(AFCache));

	af->af_Iter = (uint16)(PeerIpHash.h1 ^ (PeerIpHash.h1 >> 16));
	af->af_Fd = -1;
	af->af_Slot = h->gmt;
	af->af_Spool = H_SPOOL(h->exp);

	for (cnt = 0; cnt < 10000; ++cnt) {
	    char path[PATH_MAX];
	    int goesOn;
	    int noDir = 0;

	    errno = 0;
	    af->af_Iter &= 0x7FFF;

	    h->iter = af->af_Iter;
	    ArticleFileName(path, sizeof(path), h, ARTFILE_FILE);

	    /*
	     * Skip a file we already have open in the cache (a full one,
	     * or the same B.<iter> under another slot).  Opening it again
	     * would succeed, as fcntl locks never conflict within one
	     * process, and closing the new descriptor would drop the lock
	     * the cached entry still relies on.
	     */
	    if (ArticleFileCached(path) >= 0) {
		++af->af_Iter;
		continue;
	    }

	    if ((af->af_Fd = open(cdcache(path), O_RDWR|O_CREAT, 0644)) >= 0) {
		struct stat st;

		/* not for a log program we start (see HistoryOpen()) */
		(void)fcntl(af->af_Fd, F_SETFD, FD_CLOEXEC);
		if (xflock(af->af_Fd, XLOCK_EX|XLOCK_NB) < 0 || 
		    (fstat(af->af_Fd, &st), st.st_nlink) == 0 ||
		     st.st_size + h->bsize >= SPOOL_MAX_FILE_SIZE
		) {
		    close(af->af_Fd);
		    errno = 0;
		    af->af_Fd = -1;
		    ++af->af_Iter;	/* bump iteration */
		    continue;		/* try again 	  */
		}
		++AFNum;
		af->af_OpenTime = time(NULL);
		break;
	    }

	    /*
	     * Does the directory need creating?  It may also have been
	     * removed (dexpire) while we were changed into it: forget the
	     * cached directory, so the next open changes into the real one
	     * instead of retrying inside the removed directory.
	     */
	    if (errno == ENOENT) {
		char tpath[PATH_MAX];

		cdreset();
		ArticleFileName(tpath, sizeof(tpath), h, ARTFILE_DIR);
		if (mkdir(tpath, 0755) == 0) {
		    logit(LOG_NOTICE, "spool directory %s was missing, created it", tpath);
		    continue;
		}
		if (errno == EEXIST)
		    continue;	/* exists (again): retry the same file */
		noDir = 1;	/* a full or read-only disk: temporary */
	    }
		

	    if (errno == EEXIST) {
		++af->af_Iter;		/* bump iteration */
		continue;		/* try again 	  */
	    }

	    openErr = errno;	/* logit() and sleep() may change errno */
	    goesOn = (noDir || openErr == ENOSPC || openErr == EDQUOT ||
			openErr == EIO || openErr == EROFS ||
			openErr == EMFILE || openErr == ENFILE);
	    if (goesOn) {
		if (spoolFailPause())
		    logit(LOG_CRIT, "unable to open/create article file %s (%s)",
					path, strerror(openErr));
		break;
	    }
	    logit(LOG_CRIT, "unable to open/create article file %s (%s) - aborting",
			path, strerror(openErr));
	    sleep(1);

	    /*
	     * Any other error should not happen, so if it does, abort
	     * horribly.
	     */
	    ArticleFileCloseAll();
	    LogSession();
	    ClosePathLog(1);
	    CloseArtLog(1);
	    DiabFilterClose(0);
	    exit(1);

	} /* for */

	if (af->af_Fd >=0 ) {
	    af->af_FileSize = lseek(af->af_Fd, 0L, 2);
	    af->af_AppendOff = af->af_FileSize;
	}
    }

    /*
     * If we have a good descriptor, set the append position and
     * make sure the entry is at the beginning of the cache.
     */

    if ((rfd = af->af_Fd) >= 0) {
	*pbpos = af->af_AppendOff;
	lseek(rfd, af->af_AppendOff, 0);
	h->iter = af->af_Iter;
	if (af != &AFAry[0]) {
	    AFCache tmp = *af;
	    memmove(
		&AFAry[1],	/* dest 	*/
		&AFAry[0],	/* source 	*/
		(char *)af - (char *)&AFAry[0]
	    );
	    AFAry[0] = tmp;
	}
    }
    return(rfd);
}

void
ArticleFileCloseAll(void)
{
    int i;

    for (i = 0; i < MAXDIABLOFDCACHE; ++i) {
	if (AFAry[i].af_Fd >= 0)
	    ArticleFileClose(i);
    }
}

void
ArticleFileCacheFlush(time_t t)
{
    int i;

    if (t - AFFlushTime < 600)
	return;
    for (i = 0; i < MAXDIABLOFDCACHE; ++i) {
	struct stat st;

	if (AFAry[i].af_Fd < 0)
	    continue;
	/* old, or removed by dexpire: its space is only freed when closed */
	if ((t - AFAry[i].af_OpenTime) >= 600 ||
	    (fstat(AFAry[i].af_Fd, &st) == 0 && st.st_nlink == 0))
	    ArticleFileClose(i);
    }
    AFFlushTime = t;
}

/*
 * ArticleFileIdle() - called before the session reads its next command.
 * The cached spool files are only flushed when an article arrives, so a
 * connection that goes quiet (a peer backing off from a full disk, or
 * sending only CHECKs) kept them open, and the space of the ones dexpire
 * removed could not be freed.  When no input is buffered and none arrives
 * within FEED_IDLE_CLOSE seconds, close them all; a busy feed never waits
 * that long.
 *
 * The history is the same: a session notices that dhisexpire replaced it only
 * in a lookup or an update.  A quiet connection does neither, nor does one
 * whose offers are all refused from the precommit cache, so it kept the
 * removed history open.  Look before every command, and every FEED_IDLE_CLOSE
 * seconds while waiting for one.  Not covered are the waits elsewhere, which
 * have no limit: in bgets() for the rest of a command or an article, or in a
 * compressed session when the input at hand gives no byte of one (the end of
 * a flush), and in a write while the peer does not read our replies.
 */
#define FEED_IDLE_CLOSE	10	/* seconds */

void
ArticleFileIdle(Buffer *bi)
{
    struct pollfd pfd;
    int r;

    ArticleFileCacheFlush(time(NULL));
    HistoryCloseReplaced();
    if (bi->bu_Beg < bi->bu_End)
	return;
    /*
     * Compressed input not yet inflated, or inflated output still pending
     * (bgets() sets avail_out to -1 when the last inflate filled its buffer):
     * a line may be there without any new socket input.
     */
    if (bi->bu_CBuf && (bi->bu_CBuf->z_str.avail_in > 0 ||
	bi->bu_CBuf->z_str.avail_out == (uInt)-1))
	return;
    pfd.fd = bi->bu_Fd;
    pfd.events = POLLIN;
    while (!SessionExitReq) {
	pfd.revents = 0;
	r = poll(&pfd, 1, FEED_IDLE_CLOSE * 1000);
	if (r > 0 || (r < 0 && errno != EINTR))
	    return;	/* input, a closed connection or an error: bgets() */
	if (r == 0) {
	    ArticleFileCloseAll();
	    AFNum = 0;	/* every entry is closed: start the cache afresh */
	    HistoryCloseReplaced();
	}
    }
}

void
ArticleFileClose(int i)
{
    AFCache *aftmp = &AFAry[i];

    if (aftmp->af_AppendOff < aftmp->af_FileSize &&
	ftruncate(aftmp->af_Fd, aftmp->af_AppendOff) < 0)
	logit(LOG_ERR, "spool file truncate failed: %s", strerror(errno));
    close(aftmp->af_Fd);
    bzero(aftmp, sizeof(AFCache));
    aftmp->af_Fd = -1;
}

void
ArticleFileTrunc(int artFd, off_t bpos)
{
    AFCache *af =  &AFAry[0];

    if (af->af_Fd != artFd) {
	logit(LOG_ERR, "internal artFd mismatch %d/%d", artFd, af->af_Fd);
	return;
    }
    if (bpos >= 0)
	af->af_AppendOff = bpos;
}

void
ArticleFileSetSize(int artFd)
{
    AFCache *af =  &AFAry[0];
    off_t bpos = lseek(artFd, 0L, 1);

    if (af->af_Fd != artFd) {
	logit(LOG_ERR, "internal artFd mismatch %d/%d", artFd, af->af_Fd);
	return;
    }
    if (bpos > af->af_FileSize)
	af->af_FileSize = bpos;
    af->af_AppendOff = bpos;
}


int
MapArticle(int fd, char *fname, char **base, History *h, int *extra, int *artSize, int *compressedFormat)
{
    SpoolArtHdr tah = { 0 };
    const char *text = (const char *)&tah;
    int i = 0;

    /* 
     * Fetch the spool header for the article, this tells us how it was
     * stored 
     */

    if (pread(fd, &tah, sizeof(SpoolArtHdr), h->boffset) != sizeof(SpoolArtHdr)) {
        logit(LOG_ERR, "Unable to read article header (%s)\n",
							strerror(errno));
        return(-1);
    }

    /*
     * An article stored without a spool header (before November 2001)
     * begins with the name of its first header line, and a letter of it
     * can look like the flag, as in "Path:".  It has no NUL.  A spool
     * header always has some, also a damaged one that begins with "P:".
     */
    while (i < (int)sizeof(tah) && text[i] > ' ' && text[i] < 0x7f && text[i] != ':')
	++i;
    *compressedFormat = (tah.StoreType & STORETYPE_GZIP) != 0 &&
			(memchr(text, 0, sizeof(tah)) != NULL ||
			 (i < (int)sizeof(tah) && (i == 0 || text[i] != ':')));

    if (*compressedFormat) {
	char *p;
	off_t zoff = h->boffset + sizeof(SpoolArtHdr);

	/*
	 * The spool header is data from disk: check it before it sizes
	 * the buffer the article is inflated into.  A stored article's
	 * history size is its uncompressed length plus this header.
	 */
	if (tah.Magic1 != STORE_MAGIC1 || tah.Magic2 != STORE_MAGIC2 ||
	    tah.HeadLen != sizeof(SpoolArtHdr) ||
	    tah.ArtLen == 0 || tah.ArtLen >= SPOOL_MAX_FILE_SIZE ||
	    tah.ArtHdrLen > tah.ArtLen ||	/* SendArticle() uses it */
	    (size_t)tah.ArtLen + sizeof(SpoolArtHdr) !=
						(size_t)(uint32)h->bsize
	) {
	    logit(LOG_ERR, "corrupt spool header in %s@%d: headlen %d arthdrlen %u artlen %u, history size %d\n",
		fname, (int)h->boffset, (int)tah.HeadLen,
		(unsigned int)tah.ArtHdrLen, (unsigned int)tah.ArtLen,
		(int)h->bsize);
	    return(-1);
	}
    	*base = (char *)malloc((size_t)tah.ArtLen + sizeof(SpoolArtHdr) + 2);
	if (*base == NULL) {
	    logit(LOG_CRIT, "Unable to malloc %lu bytes for article (%s)\n",
		(unsigned long)((size_t)tah.ArtLen + sizeof(SpoolArtHdr) + 2),
		strerror(errno));
	    return(-1);
	}
	p = *base;
	bcopy(&tah, p, tah.HeadLen);
	p += tah.HeadLen;
	if (SpoolGunzip(fd, zoff, &tah, p, NULL) < 0) {
	    logit(LOG_ERR, "Error uncompressing article in %s@%d (artlen %u)\n",
		fname, (int)h->boffset, (unsigned int)tah.ArtLen);
	    free(*base);
	    *base = NULL;
	    return(-1);
	}
	
	p[tah.ArtLen] = 0;
	*artSize = tah.ArtLen + tah.HeadLen;
	*compressedFormat = 1;
    } else {
	    /*
	     * The spool header is data from disk: SendArticle() steps
	     * over HeadLen and ArtHdrLen bytes of the article.  (An
	     * article stored without a header has no magic.)
	     */
	    if ((uint8)tah.Magic1 == STORE_MAGIC1 &&
		(uint8)tah.Magic2 == STORE_MAGIC2 &&
		(h->bsize < (int32)sizeof(SpoolArtHdr) ||
		 tah.HeadLen < 8 || tah.HeadLen > sizeof(SpoolArtHdr) ||
		 tah.ArtHdrLen > (uint32)h->bsize - tah.HeadLen)
	    ) {
		logit(LOG_ERR, "corrupt spool header in %s@%d: headlen %d arthdrlen %u, history size %d\n",
		    fname, (int)h->boffset, (int)tah.HeadLen,
		    (unsigned int)tah.ArtHdrLen, (int)h->bsize);
		return(-1);
	    }
	    *base = SpoolRead(fd, h->boffset, (size_t)h->bsize + 1);
	    *artSize = h->bsize;
    }

    if (*base == NULL) {
	logit(LOG_ERR, "Unable to read file %s: %s (%d,%d,%d)\n",
					fname,
					strerror(errno),
					(int)(h->boffset - *extra),
					 (int)(h->bsize + *extra + 1),
					*extra
	);
	*artSize = 0;
	return(-1);
    }
    return(0);
}

int
ArticleOpen(History *h, const char *msgid, char **pfi, int32 *rsize, int *pmart, int *pheadOnly, int *compressed)
{
    int r = -1;
    int z = 0;

    if (pheadOnly)
	*pheadOnly = (int)(h->exp & EXPF_HEADONLY);

    if (compressed != NULL) {
	if (SpoolCompressed(H_SPOOL(h->exp)))
	    *compressed = 1;
	else
	    *compressed = 0;
    } else {
	compressed = &z;
    }
	
    if (pfi) {
	char path[PATH_MAX];
	int fd;
	int keepfd = 0;

	ArticleFileName(path, sizeof(path), h, ARTFILE_FILE);

	/*
	 * multi-article file ?  If so, articles are zero-terminated
	 */

	*pfi = NULL;
	*rsize = 0;
	*pmart = 1;

	/*
	 * get the file.  If it is a spool file this process has open for
	 * appending, read it through that descriptor and do not close it:
	 * closing any descriptor for the file would release our lock on
	 * it, and another feeder process could then append to it too.
	 * Locks are per process and file, so only that file matters.  It
	 * is matched by inode: the same B.<iter> can be in the cache
	 * under another slot (slots shorter than the 10 minutes of a
	 * spool directory).
	 */
	fd = ArticleFileCached(path);
	if (fd >= 0)
	    keepfd = 1;
	if (fd >= 0 || (fd = cdopen(path, O_RDONLY, 0)) >= 0) {
	    r = MapArticle(fd, path, pfi, h, pmart, rsize, compressed);

	    /*
	     * Sanity check.  Look for 0x00 guard character, make sure
	     * first char isn't 0x00, and make sure last char isn't 0x00
	     * (the last character actually must be an LF or the NNTP
	     * protocol wouldn't have worked).
	     */
	    if (*pfi == NULL ||
			h->bsize == 0 ||
			(*pfi)[0] == 0 ||
			(*pfi)[*rsize-1] == 0 ||
			(*pfi)[*rsize] != 0 ||
			!SpoolFormatOk(*pfi, *rsize, 0)
	    ) {
		logit(LOG_ERR, "corrupt spool entry for %s@%d,%d %s",
		    path,
		    (int)h->boffset,
		    (int)h->bsize,
		    msgid
		);
		if (*pfi) {
		    free(*pfi);
		    *pfi = NULL;
		}
	    } 
		
	}
	if (fd != -1 && !keepfd)
	    close(fd);
    }
   if (pfi && *pfi)
	r = 0;
    return(r);
}

/*
 * SPOOLKNOWN() - whether the spool object of an article is in the dspool.ctl
 *		  this session has loaded.  Call it before ArticleFileName(),
 *		  which gives /dev/null for one that is not.
 *
 *		  Only the master looks every minute whether dspool.ctl has
 *		  changed.  A session starts with what the master had loaded
 *		  then, and dreaderd keeps its connections open, so articles
 *		  can be in a spool object that was added later (D-578).  For
 *		  such an article the session loads the file again, at most
 *		  once a minute and only if it has changed.  A file with an
 *		  error that stops diablo at its start is logged, and the old
 *		  configuration kept, as in the master (LoadSpoolCtl()).
 *
 *		  Nothing outside lib/spool.c points into the tables that are
 *		  replaced; the open spool files are kept by spool number.
 *		  It uses strtok(): call it when the command line is split,
 *		  and never while an article is received.
 *
 *		  Returns 1 or 0; 0 is logged once an hour for each spool
 *		  object.
 */
static int
SpoolKnown(History *h, const char *msgid)
{
    static time_t logNext[MAX_SPOOL_OBJECTS];
    uint16 spool = H_SPOOL(h->exp);
    time_t loaded = SpoolMTime;
    time_t t;
    int i;

    if (GetSpoolPath(spool, h->gmt, ARTFILE_FILE) != NULL)
	return(1);

    /*
     * cdcache() may have changed into a spool directory: go back to where
     * main() started, for a relative path_dspoolctl.
     */
    if (chdir(PatExpand(SpoolHomePat)) == 0)
	cdreset();

    t = time(NULL);
    LoadSpoolCtl(t, 0);
    if (SpoolMTime != loaded) {
	SpoolAllocTime = 0;	/* LoadArticle() has to allocate again */
	if (GetSpoolPath(spool, h->gmt, ARTFILE_FILE) != NULL)
	    return(1);
    }

    /* spool 00 is always there: its place serves for impossible numbers */
    i = (spool < MAX_SPOOL_OBJECTS) ? spool : 0;
    if (t >= logNext[i]) {
	logNext[i] = t + 3600;
	logit(LOG_ERR, "%s: its spool object %02u is not in the dspool.ctl this connection has loaded, no article there can be read",
	    msgid, (unsigned)spool);
    }
    return(0);
}

/*
 * ARTICLEWHERE() - where a reader that opens the spool file itself (dreaderd's
 *		    localspool=, the "whereis" command) finds the text of an
 *		    article: its offset in the spool file and its length.
 *
 *		    The reader sends what it finds there to its client as the
 *		    article, so the range must be the article text as stored
 *		    for a plain text spool: the SpoolArtHdr in front of it is
 *		    not part of it, and a gzip record (compresslvl) or a wire
 *		    format one (dot-stuffed, CRLF, with its own terminator) is
 *		    not article text at all.  Those and any record that cannot
 *		    be read are refused with *why set; the reader then fetches
 *		    the article with ARTICLE.  A record that has no SpoolArtHdr
 *		    (an article of an old spool) is plain text from its first
 *		    byte.
 *
 *		    Returns 0 with *off and *len set, or -1.
 */
int
ArticleWhere(History *h, long long *off, long long *len, const char **why)
{
    char path[PATH_MAX];
    SpoolArtHdr tah;
    char buf[sizeof(tah) + 2];	/* and how the article begins */
    char end[2] = { 0 };	/* its last octet, and the NUL behind it */
    ssize_t n;
    int fd;
    int keepfd = 0;

    if (h->exp & EXPF_HEADONLY) {
	*why = "only the header is stored";
	return(-1);
    }
    ArticleFileName(path, sizeof(path), h, ARTFILE_FILE);

    /*
     * As in ArticleOpen(): a spool file this process has open for appending
     * is read through that descriptor and left open, since closing any
     * descriptor for the file would release our lock on it.
     */
    fd = ArticleFileCached(path);
    if (fd >= 0)
	keepfd = 1;
    else if ((fd = cdopen(path, O_RDONLY, 0)) < 0) {
	*why = "the spool file cannot be opened";
	return(-1);
    }
    n = pread(fd, buf, sizeof(buf), h->boffset);
    if (h->bsize > 0 &&
		pread(fd, end, sizeof(end), (off_t)h->boffset + h->bsize - 1) != (ssize_t)sizeof(end))
	end[0] = 0;
    if (!keepfd)
	close(fd);
    if (n != (ssize_t)sizeof(buf) || h->bsize <= 0) {
	*why = "the record cannot be read";
	return(-1);
    }
    bcopy(buf, &tah, sizeof(tah));

    /* headOnly: this looks at no more than buf */
    if (!SpoolFormatOk(buf, h->bsize, 1)) {
	*why = "the record header is corrupt";
	return(-1);
    }
    if ((uint8)tah.Magic1 == STORE_MAGIC1 && (uint8)tah.Magic2 == STORE_MAGIC2) {
	if (tah.StoreType & STORETYPE_GZIP) {
	    *why = "the record is compressed";
	    return(-1);
	}
	if (tah.StoreType & STORETYPE_WIRE) {
	    *why = "the record is in wire format";
	    return(-1);
	}
	if (tah.HeadLen < 8 || tah.HeadLen > sizeof(SpoolArtHdr) ||
		h->bsize <= (int32)tah.HeadLen ||
		tah.ArtHdrLen > (uint32)h->bsize - tah.HeadLen) {
	    *why = "the record header is corrupt";
	    return(-1);
	}
	*off = (long long)h->boffset + tah.HeadLen;
	*len = (long long)h->bsize - tah.HeadLen;
    } else {
	if (SpoolCompressed(H_SPOOL(h->exp))) {
	    *why = "the record is compressed";
	    return(-1);
	}
	*off = (long long)h->boffset;
	*len = (long long)h->bsize;
    }
    if (end[0] == 0 || end[1] != 0) {
	*why = "the end of the record is damaged";
	return(-1);
    }
    return(0);
}

/*
 * DoArtStats() - count in two slots; STATS_OTHER (0) stands for no slot
 */
void
DoArtStats(int statgroup, int which, int bytes)	{
    if (statgroup != STATS_OTHER)
	++Stats.RecStats.Stats[statgroup];
    if (which != STATS_OTHER)
	++Stats.RecStats.Stats[which];
    switch (statgroup) {
	case STATS_ACCEPTED:
	    Stats.RecStats.AcceptedBytes += (double)bytes;
	    break;
	case STATS_RECEIVED:
	    Stats.RecStats.ReceivedBytes += (double)bytes;
	    break;
	default:
	    Stats.RecStats.RejectedBytes += (double)bytes;
	    break;
    }
    if (HostStats != NULL) {
	LockFeedRegion(HostStats, XLOCK_EX, FSTATS_IN);
	if (statgroup != STATS_OTHER)
	    ++HostStats->RecStats.Stats[statgroup];
	if (which != STATS_OTHER)
	    ++HostStats->RecStats.Stats[which];
	switch (statgroup) {
	    case STATS_ACCEPTED:
		HostStats->RecStats.AcceptedBytes += (double)bytes;
		break;
	    case STATS_RECEIVED:
		HostStats->RecStats.ReceivedBytes += (double)bytes;
		break;
	    default:
		HostStats->RecStats.RejectedBytes += (double)bytes;
		break;
	}
	LockFeedRegion(HostStats, XLOCK_UN, FSTATS_IN);
    }
}

void
DoSpoolStats(int which) {
    ++Stats.SpoolStats.Arts[which];
    if (HostStats != NULL) {
	LockFeedRegion(HostStats, XLOCK_EX, FSTATS_SPOOL);
	++HostStats->SpoolStats.Arts[which];
	LockFeedRegion(HostStats, XLOCK_UN, FSTATS_SPOOL);
    }
}

