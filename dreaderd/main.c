
/*
 * DREADERD/MAIN.C - diablo newsreader
 *
 *	This is the startup for the dreaderd daemon.
 *
 *	The diablo newsreader requires one or remote diablo news boxes to 
 *	obtain articles from, but keeps track of article assignments to groups
 *	and overview information locally.
 *
 *	Operationally, dreaderd runs as a standalone multi-forking, 
 *	multi-threaded daemon.  It forks X resolvers and Y readers.  Each
 *	reader can support N connections (NxY total connections) and maintains
 *	its own links to one or more news servers (diablo, INN, whatever). 
 *	Overview information is utilized and articles are accessed by 
 *	message-id.
 *
 *	The diablo newsreader is also able to accept header-only feeds from
 *	one or more diablo servers via 'mode headfeed'.  Processing of these
 *	feeds is not multi-threaded, only processing of newsreader functions is
 *	multithreaded.  The diablo newsreader does not operate with a dhistory
 *	file.  If taking a feed from several sources you must also run the
 *	diablo server on the same box and use that to feed the dreaderd system,
 *	though the diablo server need not store any articles itself.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE	/* sched_getaffinity(), CPU_COUNT() */
#endif

#include "defs.h"
#include "overstore.h"
#include <sys/resource.h>
#include <poll.h>	/* lib/defs.h includes it only when USE_POLL is set */

#ifdef __linux__
#include <sched.h>
#endif
#ifdef __FreeBSD__
#include <sys/param.h>
#include <sys/cpuset.h>
#endif
#ifdef __sun
#include <rctl.h>
#include <sys/procset.h>
#include <sys/pset.h>
#endif

#if NEED_TERMIOS
#include <sys/termios.h>
#endif

Prototype void RTClearStatus(int index, int count);
Prototype void RTUpdateStatus(int slot, const char *ctl, ...);
Prototype pid_t ForkPipe(int *pfd, void (*task)(int fd, const char *id), const char *description, int sockType);
Prototype void ValidateTcpBufferSize(int *psize);
Prototype double MonoMs(void);

Prototype int NumReaderForks;
Prototype int ThisReaderFork;
Prototype int FeedOnlyServer;
Prototype int CoreDebugOpt;
Prototype int FastCopyOpt;
Prototype pid_t *ReaderPids;
Prototype char *RTStatus;
Prototype char *MyGroupHome;

void HandleDnsThread(ForkDesc *desc);
static void StartResult(int fd);
static void StartDnsWorkers(void);
void deleteDnsResHash(DnsRes *dres, ForkDesc *desc);
int getReaderForkSlot(void);
void delReaderForkSlot(pid_t pid);
static int AvailableCpus(void);
#ifdef __linux__
static int CgroupCpuLimit(void);
#endif
#ifdef __sun
static int PsetCpus(psetid_t *psetp);
static unsigned long long ZoneCpuCap(void);
#endif

#define READERFORKS_AUTO_CAP	64	/* most forks 'readerforks auto' starts */

/*
 * Listen backlog.  SOMAXCONN is the C library's constant, not the
 * kernel's limit: musl has 128 while Linux allows 4096 by default.  A
 * burst of new clients past the backlog loses SYNs, and each of those
 * clients waits for a TCP retransmit (1 s, then 3 s) before dreaderd can
 * even refuse it.  Ask for more and let the kernel cut it to its own
 * limit (net.core.somaxconn, kern.ipc.soacceptqueue); 65535 because old
 * Linux kernels keep the backlog in 16 bits.
 */
#define READER_LISTEN_BACKLOG	65535

#ifdef INET6
void SendDns(int fd, struct sockaddr_storage *rsin, DnsRes *dres);
#else
void SendDns(int fd, struct sockaddr_in *rsin, DnsRes *dres);
#endif
void DnsQueueRun(void);
void FinishRetain(int what);
void DoListen(ForkDesc *desc, time_t t);
void DoCommand(int fd);
void getVStats(FILE*fo);
void getStats(FILE*fo, int raw);
#ifdef	READER_BAN_LISTS
void SetBanList(char *ban);
int Banned(char *ip, time_t t);
void DumpBannedLists(FILE *fo);
void DumpBannedConfigs(FILE *fo);
#endif

char *RTStatus = NULL;
char *MyGroupHome;
char *PidFile;
char AdminVersion;
const char *SysLogDesc;
int CoreDebugOpt = 0;
int FastCopyOpt = 1;
int TxBufSize = 0;
int RxBufSize = 0;
int MaxSDnsForks = 0;		/* future				*/
int MaxConnects;
int ConnectCount;
int FailCount;
int ListenersEnabled = 1;
time_t TimeStart;
#ifdef	DREADER_CLIENT_TIMING
float ticksPerSecond;
#endif

int NumReaderFeedForks;
int NumReaderForks;
int NumDnsForks;
int NumSDnsForks;
int NumPending;			/* pending connections	*/
int NumActive;			/* active connections	*/

/*
 * Socket type of the DNS/auth IPC socketpair.  SOCK_SEQPACKET keeps the
 * fixed-size DnsReq and DnsRes messages apart; SOCK_STREAM is the fallback
 * for systems whose AF_UNIX does not implement SOCK_SEQPACKET (illumos and
 * Solaris document it as not implemented for any protocol family).
 */
static int DnsSockType = SOCK_STREAM;

/*
 * Requests that found every DNS worker busy wait here, in order, until one
 * is free.  AUTHINFO logins of greeted clients have their own queue, served
 * first.  New connections (and a proxied client's first lookup) are queued
 * only while the expected wait is within half of readerdnswait, up to
 * readerdnsqueue of them and below a fd cap; otherwise they get 400 at
 * once.  With 2 workers or more, one with a known name counts only others
 * like it, so up to twice readerdnsqueue can wait.  Nothing waits longer
 * than readerdnswait.  A request that needs lookups also waits while they
 * take all workers but one, see DnsLookupFree(); requests with a known name
 * go past it then.
 */
typedef struct DnsQ {
    struct DnsQ *dq_Next;
    int dq_Fd;
#ifdef INET6
    struct sockaddr_storage dq_RSin;
#else
    struct sockaddr_in dq_RSin;
#endif
    int dq_HasRes;
    DnsRes dq_Res;
    double dq_When;		/* MonoMs() when queued */
    int dq_Known;		/* lookup result known: no lookups */
    int dq_Sent;		/* SlotQ: the client has sent something */
} DnsQ;
typedef struct DnsQList {
    DnsQ *ql_Head;
    DnsQ **ql_Tail;
    int ql_Len;
    int ql_Known;		/* entries with dq_Known */
} DnsQList;
static DnsQList DnsQAuth = { NULL, &DnsQAuth.ql_Head, 0, 0 };
static DnsQList DnsQNew = { NULL, &DnsQNew.ql_Head, 0, 0 };

/*
 * Readers that wait for a reader slot, in the order in which they came
 * (D-587).  dreaderd knows only after the lookup whether a client is a feed,
 * which takes no reader slot.  So while the slots are taken and a feed-only
 * process has room, new clients are accepted and looked up, and the readers
 * among them wait here without a greeting, at most readerdnsqueue of them.
 */
static DnsQList SlotQ = { NULL, &SlotQ.ql_Head, 0, 0 };
static int SlotWaited;		/* readers that came here since SlotQTick() logged */
static int SlotRefused;		/* ... that got a 400, at once or while they waited */
static int DnsQFdCap;		/* queue new connections only below this fd */
static int DnsQAuthFdCap;	/* queue AUTHINFO logins only below this fd */
static double ListenPauseUntil;	/* MonoMs(): listeners off until then */
static int ListenNext;		/* the pass over the descriptors starts here */
#define DQR_FULL	1	/* readerdnsqueue reached		*/
#define DQR_WAIT	2	/* estimated wait too long		*/
#define DQR_FDS		3	/* no descriptor headroom		*/
#define DQR_NOWORKER	4	/* no DNS worker			*/
#define DQR_EXPIRED	5	/* waited readerdnswait			*/
#define DQR_MAXFDS	6	/* accepted fd beyond MAXFDS		*/
#define DQR_ACCEPT	7	/* accept() out of descriptors/memory	*/
#define DQR_NOFD	8	/* hand-back arrived without its fd	*/
#define DQR_INFLIGHT	9	/* fd pass to a reader: ETOOMANYREFS	*/
#define DQR_READER	10	/* waited readerdnswait for its reader	*/
#define DQR_SLOT	11	/* no reader slot, may not wait for one	*/
#define DQR_N		12	/* reasons are 1..11; 0 = admitted */
static void DnsRefuseLog(int r);
static void DnsQInitLimits(void);
static int IsAuthRefusal(const char *s);
static int AuthFieldSpace(int c);
static void AuthRefusalLine(char *buf, size_t len, const char *p, int authinfo);

/*
 * Clients on their way to a reader whose socketpair is full.  The main
 * process never waits for room in a reader's socket: a reader may itself
 * be waiting in SendMsg() for the main process to read its hand-backs, and
 * with both directions full neither would read again.  On the SOCK_STREAM
 * fallback (illumos, about 16 KiB per direction) a burst of AUTHINFO logins
 * fills both.  A queued client keeps its descriptor open in the main
 * process until its whole message is sent; ro_Off is how far it got.  A
 * client nothing of which has gone yet waits at most readerdnswait.
 */
typedef struct ReaderOut {
    struct ReaderOut *ro_Next;
    int ro_Fd;
    size_t ro_Off;
    double ro_When;		/* MonoMs() when queued */
    DnsRes ro_Res;
} ReaderOut;
static fd_set ReaderOutFds;	/* readers with a queue: select for write */
static int ReaderOutLen;	/* queued clients, all readers */
static int ReaderOutBackoff;	/* readers waiting out an ENOBUFS */
#define READEROUT_BACKOFF_MS	50
static int ReaderOutSend(ForkDesc *reader, int fd, DnsRes *dres);

/*
 * A spare descriptor (/dev/null), closed just before each recvmsg() of a
 * hand-back from a reader and opened again after it, so the descriptor in
 * the message always has a free slot (D-170).  At the limit the kernels
 * differ: Linux drops the descriptor and sets MSG_CTRUNC, FreeBSD fails
 * once with EMFILE and keeps the message, illumos fails with EMFILE and
 * throws the whole message away, so the connection it reports would stay
 * counted.  While the spare cannot be opened, the readers are not read.
 */
static int HandbackSpareFd = -1;
static int HandbackSpareOpen(void);
static void HandbackSpareMask(ForkDesc *desc);
static fd_set *HandbackMaskFds;
static void ReaderOutFlush(ForkDesc *reader);
static void ReaderOutDrop(ForkDesc *reader);
static void ReaderOutTick(ForkDesc *reader);
static void ReaderBroken(ForkDesc *reader);
static ForkDesc *PickReader(int type);
static int ReaderSlotsFree(void);
static int ReaderSlotsUsed(void);
static int FeedMayConnect(void);
static int SlotForNew(void);
static int DnsLookupFree(void);
static void DnsQRefresh(DnsQList *ql, DnsQ *dq);
static int DnsQDispatch(DnsQList *ql);
static void DnsQExpire(DnsQList *ql, double now);
static int FeedRoom(void);
static int SlotQWatch(fd_set *rfds);
static void SlotQGone(fd_set *rfds);
static void CloseQueuedFds(void);

double TotalClientGroups = 0.0;
double TotalClientArticles = 0.0;
double TotalClientArtBytes = 0.0;
double TotalClientPosts = 0.0;
double TotalClientPostFail = 0.0;
double TotalClientPostBytes = 0.0;
double TotalSpoolArticles = 0.0;
double TotalSpoolBytes = 0.0;
double TotalFeedArticles = 0.0;
double TotalFeedBytes = 0.0;
double TotalFeedArtFail = 0.0;

int ufd;			/* drcmd listen fd */

int ThisReaderFork;
int FeedOnlyServer = -1;
pid_t *ReaderPids;

MemPool *DnsResPool;
DnsRes  *DnsResHash[DRHSIZE];

BindList *BindBase = NULL;

typedef struct PendingClose {
    int		fd;
    time_t	when;
    int		quickclose;
    char	msgbuf[1024];
    struct PendingClose *next;
} PendingClose;

PendingClose	*NeedClosing = NULL;
MemPool 	*PendingMemPool;
int		DelayedClose = 0;

#ifdef	READER_BAN_LISTS

typedef struct BanInfo {
    IPList *BanList;
    int BanHashSize;
    int BanLinkSize;
    int BanCount;
    time_t BanTime;
} BanInfo;

BanInfo	HostBan;
BanInfo	UserBan;
BanInfo	GroupBan;
BanInfo	GlobalBan;
char *LastBan = NULL;

#endif

#define RET_CLOSE       1
#define RET_PAUSE       2
#define RET_LOCK        3

typedef struct Retain {   
    struct Retain *re_Next;
    FILE        *re_Fi;
    FILE        *re_Fo;
    int         re_What;
} Retain;


Retain	*ReBase;
int	PausedCount = 0;
int	Exiting = 0;
MemPool	*ReMemPool;

void
Usage(void)
{
    fprintf(stderr, "Usage: dreaderd -p pathhost [-A admin] [-B bindip[:port] [-b fd][-C file]\n");
    fprintf(stderr, "                [-c delaysecs] [-d [debugval] [-D dnsprocs ] [-F feedprocs]\n");
    fprintf(stderr, "                [-f val] [-h hostname ] [-M readerprocs ] [-N readthreads]\n");
    fprintf(stderr, "                [-P [bindip:]port ]\n");
    fprintf(stderr, "                [-r rtstatusfile ] [ -S[T|R]# ] [-s statusline ]\n");
    fprintf(stderr, "                [ -t ] [ -V ] [-X xrefhost ] [ -x xrefslavehost ] [ -Z ]\n");
    fprintf(stderr, "\n");
    fprintf(stderr, "where:\n");
    fprintf(stderr, "   -p pathhost      Set the default Path: entry for this host:\n");
    fprintf(stderr, "   -A admin         Set the default newsadmin email for this host:\n");
    fprintf(stderr, "   -B bindip[:port] Bind to a specific interface\n");
    fprintf(stderr, "   -b fd            Provide an open socket to listen on\n");
    fprintf(stderr, "	-C file		specify diablo.config to use\n");
    fprintf(stderr, "   -c delaysecs     Delay closing of failed connections\n");
    fprintf(stderr, "   -d [debugval]    Enable debugging\n");
    fprintf(stderr, "   -D dnsprocs      Specify the number of DNS processes to start\n");
    fprintf(stderr, "   -F feedprocs     Specify the number of dedicated feed processes to start\n");
    fprintf(stderr, "   -f [0|1]         Disable/enable fast copy of data from spool to client\n");
    fprintf(stderr, "   -h hostname      Set the default banner hostname for this server\n");
    fprintf(stderr, "   -M readprocs     Specify the number of reader processes to start\n");
    fprintf(stderr, "   -N readthreads   Specify the number of threads per reader process\n");
    fprintf(stderr, "   -P [bindip]:port Bind to a specific port\n");
    fprintf(stderr, "   -r rtstatusfile  Set the filename to store realtime status data\n");
    fprintf(stderr, "   -S[T:R]#         Set TCP rx/tx buffer sizes\n");
    fprintf(stderr, "   -s statusline    Use this area of process space to write status data\n");
    fprintf(stderr, "   -t               Check dreader.access and any SQLite overview, start nothing\n");
    fprintf(stderr, "   -V               Print version\n");
    fprintf(stderr, "   -X               Set the default Xref: hostname shown to clients\n");
    fprintf(stderr, "   -x               Set the Xref: hostname that must match incoming\n");
    fprintf(stderr, "                       feed Xref: lines\n");
    fprintf(stderr, "   -Z               Enable core file debugging\n");
    exit(1);
}

/* Once the pid and status are written, a failed start must undo both. */
static void
StartFailed(void)
{
    remove(PidFile);
    remove(RTStatus);
    exit(1);
}

int
main(int ac, char **av)
{
    int i;
    int passedfd = -1;
    int startfd = -1;	/* to the parent, until drcmd can connect */
    int autoCpus = 0;	/* readerforks auto: the CPUs found */

    /*
     * dreaderd waits for its child processes (reader forks, pgpverify, the
     * mail program), so it uses the default SIGCHLD handling
     */
    signal(SIGCHLD, SIG_DFL);

    /*
     * The socket of -b must not be held by a log program, which the first
     * log line starts: LoadDiabloConfig() can log one already.  Options that
     * take a value are named here, as the value of another option can begin
     * with -b.
     */
    for (i = 1; i < ac; ++i) {
	int opt = (av[i][0] == '-') ? av[i][1] : 0;
	char *val;

	if (opt == 0 || strchr("AbBCcDFhMNPprSsXx", opt) == NULL)
	    continue;
	val = av[i] + 2;
	if (opt == 'S' && (*val == 'T' || *val == 'R'))
	    ++val;		/* -ST#, -SR# */
	if (*val == 0 && (val = av[++i]) == NULL)
	    break;
	if (opt == 'b')
	    (void)fcntl(strtol(val, NULL, 0), F_SETFD, FD_CLOEXEC);
    }

    LoadDiabloConfig(ac, av);

#ifdef DEBUG_ZALLOC
    dbg_install_sighandler();
#else
    /*
     * SIGUSR2 asked a debug build for an allocation dump.  Without the
     * tracker there is no dump; the signal must not end the reader.
     */
    signal(SIGUSR2, SIG_IGN);
#endif

    if (strcmp(DRIncomingLogPat, "NONE") == 0)
	DRIncomingLogPat = NULL;
    else
	IncomingLogPat = DRIncomingLogPat;

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];
	int v;

	if (*ptr != '-') {
	    fprintf(stderr, "Unexpected option: %s\n", ptr);
	    exit(1);
	}
	ptr += 2;

	v = (*ptr) ? strtol(ptr, NULL, 0) : 1;

	switch(ptr[-1]) {
	case 'A':
	    strdupfree(&DOpts.NewsAdmin, (*ptr) ? ptr : av[++i], "");
	    break;
	case 'B':
	    {
		BindList *bl = calloc(1, sizeof(BindList));

		bl->bl_Port = NULL;
		bl->bl_Host = NULL;

		if (*ptr == 0)
		    ptr = av[++i];
		if (*ptr == '[') {
		    char *p = strchr(ptr, ']');
		    bl->bl_Host = strdup(SanitiseAddr(ptr));
		    if (p != NULL && (p = strrchr(p, ':')) != NULL)
			bl->bl_Port = strdup(p + 1);
		} else if (strrchr(ptr, ':')) {
		    char *p = strrchr(ptr, ':');

		    bl->bl_Port = strdup(p + 1);
		    *p = 0;	/* host:port - the host ends at the colon */
		    bl->bl_Host = strdup(SanitiseAddr(ptr));
		} else {
		    bl->bl_Host = strdup(SanitiseAddr(ptr));
		}
		bl->bl_Next = BindBase;
		BindBase = bl;
	    }
	    break;
	case 'b':
	    passedfd = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'C':
	    if (*ptr == 0)
		++i;
	    break;
	case 'c':
	    DelayedClose = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'd':
	    DebugOpt = v;
	    break;
	case 'D':
	    if (*ptr == 0)
		ptr = av[++i];
	    if (ptr == NULL || !confRange(ptr, 1, READERDNS_MAX, &DOpts.ReaderDns)) {
		fprintf(stderr, "-D: readerdns must be 1..%d\n", READERDNS_MAX);
		exit(1);
	    }
	    break;
	case 'F':
	    if (*ptr == 0)
		ptr = av[++i];
	    if (ptr == NULL || !confRange(ptr, 0, READERFORKS_MAX, &DOpts.ReaderFeedForks)) {
		fprintf(stderr, "-F: readerfeedforks must be 0..%d\n", READERFORKS_MAX);
		exit(1);
	    }
	    break;
	case 'f':
	    FastCopyOpt = v;
	    break;
	case 'h':
	    strdupfree(&DOpts.ReaderHostName, (*ptr) ? ptr : av[++i], NULL);
	    break;
	case 'M':
	    if (*ptr == 0)
		ptr = av[++i];
	    if (ptr == NULL || SetReaderForks(ptr, &DOpts.ReaderForks) != 0) {
		fprintf(stderr, "-M: readerforks must be auto or 0..%d\n",
							READERFORKS_MAX);
		exit(1);
	    }
	    break;
	case 'N':
	    DOpts.ReaderThreads = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'P':
	    {
		BindList *bl = calloc(1, sizeof(BindList));

		bl->bl_Port = NULL;
		bl->bl_Host = NULL;

		if (*ptr == 0)
		    ptr = av[++i];
		if (*ptr == '[') {
		    char *p = strchr(ptr, ']');
		    bl->bl_Host = strdup(SanitiseAddr(ptr));
		    if (p != NULL && (p = strrchr(p, ':')) != NULL)
			bl->bl_Port = strdup(p + 1);
		} else if (strrchr(ptr, ':')) {
		    char *p = strrchr(ptr, ':');

		    bl->bl_Port = strdup(p + 1);
		    *p = 0;	/* host:port - the host ends at the colon */
		    bl->bl_Host = strdup(SanitiseAddr(ptr));
		} else {
		    bl->bl_Port = strdup(ptr);
		}
		bl->bl_Next = BindBase;
		BindBase = bl;
	    }
	    break;
	case 'p':
	    strdupfree(&DOpts.ReaderPathHost, (*ptr) ? ptr : av[++i], "");
	    break;
	case 'r':
	    strdupfree(&RTStatus, (*ptr) ? ptr : av[++i], NULL);
	    break;
	case 'S':
	    switch(*ptr) {
	    case 'T':
		++ptr;
		TxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    case 0:
	    case '0':
	    case '1':
	    case '2':
	    case '3':
	    case '4':
	    case '5':
	    case '6':
	    case '7':
	    case '8':
	    case '9':
		/* -S# sets both buffers */
		TxBufSize = RxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    case 'R':
		++ptr;
		RxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
		break;
	    default:
		fatal("bad option: -S (must be R#, T#, or #)");
		break;
	    }
	    break;
	case 's':
	    ptr = (*ptr) ? ptr : av[++i];
	    SetStatusLine(ptr, strlen(ptr));
	    break;
	case 't':
	    AccessCheck = 1;
	    /*
	     * A check is not logged, stderr has its errors.  A log that a
	     * line of diablo.config has opened by now ends here.
	     */
	    GeneralLogPat = "NONE";
	    CloseLog(NULL, 1);
	    break;
	case 'V':
	    PrintVersion();
	    break;
	case 'X':
	    strdupfree(&DOpts.ReaderXRefHost, (*ptr) ? ptr : av[++i], NULL);
	    break;
	case 'x':
	    strdupfree(&DOpts.ReaderXRefSlaveHost, (*ptr) ? ptr : av[++i], NULL);
	    break;
	case 'Z':
	    CoreDebugOpt = 1;
	    break;
	default:
	    fprintf(stderr, "unknown option: %s\n", ptr - 2);
	    Usage();
	}
    }
    ValidateTcpBufferSize(&RxBufSize);
    ValidateTcpBufferSize(&TxBufSize);

    if (BindBase == NULL) {
	BindList *bl = calloc(1, sizeof(BindList));

	bl->bl_Next = BindBase;
	BindBase = bl;
    }

    /*
     * -B host and -P port take the missing half from diablo.config
     * (readerbindhost, readerbindport)
     */
    {
	BindList *bl;

	for (bl = BindBase; bl; bl = bl->bl_Next) {
	    if (bl->bl_Host == NULL)
		bl->bl_Host = DOpts.ReaderBindHost;
	    if (bl->bl_Port == NULL)
		bl->bl_Port = DOpts.ReaderPort;
	}
    }

    MyGroupHome = strdup(PatExpand(GroupHomePat));

    /*
     * To stdout, not an error, no arguments == user requesting 
     * options list.  We can do this because the -p option is mandatory.
     */

    if (DOpts.ReaderPathHost == NULL)
	Usage();

    /*
     * Cancel-Lock checks need the target's headers from the overview data,
     * which 'readerxover trackonly' doesn't store.  Mode 'none' refuses every
     * cancel before it needs a header, and 'all' checks nothing.
     */
    {
	int sm = (DOpts.ReaderSupersedeLock == CANLOCK_INHERIT) ?
		DOpts.ReaderCanLock : DOpts.ReaderSupersedeLock;

	if (DOpts.ReaderXOverMode == 2 && DOpts.ReaderCanLock != CANLOCK_ALL &&
				DOpts.ReaderCanLock != CANLOCK_NONE) {
	    fprintf(stderr, "dreaderd: readercanlock %s needs article headers, "
		"but readerxover is trackonly; set readercanlock all or none\n",
		CanLockModeName(DOpts.ReaderCanLock));
	    exit(1);
	}
	if (DOpts.ReaderXOverMode == 2 && sm != CANLOCK_ALL &&
				sm != CANLOCK_NONE) {
	    fprintf(stderr, "dreaderd: readersupersedelock %s needs article "
		"headers, but readerxover is trackonly; set readersupersedelock "
		"all or none\n", CanLockModeName(sm));
	    exit(1);
	}
    }

    /*
     * Can't do the final OpenLog() yet, but we do want to be able to log
     * errors, so initialize syslog now.  OpenLog() also sets the identity
     * of the general log: without it the lines logged from here on until
     * the final OpenLog() ("Listening on ...", warnings) had no "dreaderd:"
     * in front of them.  As root the log is syslog (openLog()), so the
     * lines of a normal start wait until dreaderd has become news.
     */
    OpenLog("dreaderd", (DebugOpt ? LOG_PERROR : 0) | LOG_NDELAY | LOG_PID);

    if (DOpts.ReaderForks == READERFORKS_AUTO) {
	autoCpus = AvailableCpus();
	DOpts.ReaderForks = autoCpus;
	if (DOpts.ReaderForks > READERFORKS_AUTO_CAP)
	    DOpts.ReaderForks = READERFORKS_AUTO_CAP;
    }
    if (DOpts.ReaderOverSqlite) {
	if (DOpts.ReaderForks == 0) {
	    fprintf(stderr, "readeroverstore sqlite requires at least one reader fork\n");
	    exit(1);
	}
	if (!DOpts.ReaderOverLive)
	    DOpts.ReaderFeedForks = 0;
	else if (DOpts.ReaderNocem) {
	    fprintf(stderr, "sqlite-live does not support readernocem\n");
	    exit(1);
	} else if (!DOpts.ReaderFeedForks || DOpts.ReaderAutoAddToActive || DOpts.ReaderXOverMode != 1) {
	    fprintf(stderr, "sqlite-live requires separate feed forks, a fixed active catalog and full overview\n");
	    exit(1);
	}
    }
    MaxConnects = DOpts.ReaderThreads * DOpts.ReaderForks;

    /*
     * bind to our socket prior to changing uid/gid
     */

    if (AccessCheck) {
	/* -t opens no port */
    } else if (passedfd < 0)
    {
	BindList *bl;

	for (bl = BindBase; bl; bl = bl->bl_Next) {
	    int lfd;

#ifdef INET6
	    int error;
	    struct addrinfo hints;
	    struct addrinfo *res;
	    struct addrinfo *ai;

	    /*
	     * Open a wildcard listening socket
	     */
	    bzero(&hints, sizeof(hints));
	    hints.ai_flags = AI_PASSIVE | AddrConfigFlag(bl->bl_Host);
	    hints.ai_family = PF_UNSPEC;
	    hints.ai_socktype = SOCK_STREAM;
	    error = getaddrinfo(bl->bl_Host, bl->bl_Port, &hints, &res);
	    if (error != 0) {
		fprintf(stderr, "getaddrinfo: %s:%s: %s\n",
					bl->bl_Host ? bl->bl_Host : "ALL",
					bl->bl_Port, gai_strerror(error));
		exit(1);
	    }

	    for (ai = res; ai; ai = ai->ai_next) {

	    lfd = socket(ai->ai_family, ai->ai_socktype, ai->ai_protocol);
	    if (ai->ai_family == AF_INET6 && (bl->bl_Host || res->ai_next)) {
		/*
		 * set INET6 socket to V6ONLY if we bind to a specific
		 * host or getaddrinfo tells us to use seperate wildcard
		 * listening sockets for v4 and v6.
		 */
		int on = 1;
		setsockopt(lfd, IPPROTO_IPV6, IPV6_V6ONLY, 
			   (void *) &on, sizeof (on));
	    }
#else
	    struct sockaddr_in lsin;

	    lfd = socket(AF_INET, SOCK_STREAM, 0);
	    bzero(&lsin, sizeof(lsin));
	    if (bl->bl_Port == NULL)
		bl->bl_Port = DOpts.ReaderPort;
	    lsin.sin_port = strtol(bl->bl_Port, NULL, 0);
	    if (lsin.sin_port == 0) {
		struct servent *se;
		se = getservbyname(bl->bl_Port, NULL);
		if (se == NULL) {
		    fprintf(stderr, "Unknown service name: %s\n", bl->bl_Port);
		    exit(1);
		}
		lsin.sin_port = se->s_port;
	    } else {
		lsin.sin_port = htons(lsin.sin_port);
	    }

	    lsin.sin_family = AF_INET;

	    lsin.sin_addr.s_addr = INADDR_ANY;
	    if (bl->bl_Host != NULL) {
		struct hostent *he;

		if ((he = gethostbyname(bl->bl_Host)) != NULL) {
		    lsin.sin_addr = *(struct in_addr *)he->h_addr;
		} else {
		    lsin.sin_addr.s_addr = inet_addr(bl->bl_Host);
		    if (lsin.sin_addr.s_addr == INADDR_NONE) {
			perror("gethostbyname(BindHost)");
			exit(1);
		    }
		}
	    }
#endif
	    {
		int on = 1;

		setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, (void *)&on, sizeof(on));
		setsockopt(lfd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));
	    }

	    if (TxBufSize > 0)
	        if (setsockopt(lfd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(int)) < 0) {
		    syslog(LOG_ERR, "setsockopt SO_SNDBUF to %d on listen fd %d: %m", 
							TxBufSize, lfd);
	        }
	    if (RxBufSize > 0)
	        if (setsockopt(lfd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(int)) < 0) {
		    syslog(LOG_ERR, "setsockopt SO_RCVBUF to %d on listen fd %d: %m", 
							RxBufSize, lfd);
	        }

#ifdef INET6
	    if (bind(lfd, ai->ai_addr, ai->ai_addrlen) < 0) {
		perror("bind");
		exit(1);
	    }
#else
	    if (bind(lfd, (struct sockaddr *)&lsin, sizeof(lsin)) < 0) {
		perror("bind");
		exit(1);
	    }
#endif
	    listen(lfd, READER_LISTEN_BACKLOG);
	    /* a log program does not hold the port when dreaderd has ended */
	    (void)fcntl(lfd, F_SETFD, FD_CLOEXEC);
	    ++bl->bl_Sockets;	/* logged when dreaderd has become news */
	    AddThread("acceptor", lfd, -1, THREAD_LISTEN, -1, 0);
	}
#ifdef INET6
        freeaddrinfo(res);
        }
#endif
    } else {
	    {
		int on = 1;

		setsockopt(passedfd, SOL_SOCKET, SO_REUSEADDR, (void *)&on, sizeof(on));
		setsockopt(passedfd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));
	    }
	    if (TxBufSize > 0)
	        if (setsockopt(passedfd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(int)) < 0) {
		    syslog(LOG_ERR, "setsockopt SO_SNDBUF to %d on pass fd %d: %m", 
							TxBufSize, passedfd);
	        }
	    if (RxBufSize > 0)
	        if (setsockopt(passedfd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(int)) < 0) {
		    syslog(LOG_ERR, "setsockopt SO_RCVBUF to %d on pass fd %d: %m", 
							RxBufSize, passedfd);
	        }

	    listen(passedfd, READER_LISTEN_BACKLOG);
	    AddThread("acceptor", passedfd, -1, THREAD_LISTEN, -1, 0);
    }

    /*
     * Fork if not in debug mode and detach from terminal
     */

    if (DebugOpt == 0 && !AccessCheck) {
	pid_t pid;
	int fd;
	int fds[2];

	fflush(stdout);
	fflush(stderr);

	/* above 2: the child points 0 to 2 to /dev/null */
	if (pipe(fds) < 0 || (startfd = fcntl(fds[1], F_DUPFD, 3)) < 0) {
	    perror("pipe");
	    exit(1);
	}
	close(fds[1]);

	if ((pid = fork()) != 0) {
	    if (pid < 0) {
		perror("fork");
		exit(1);
	    }
	    close(startfd);
	    StartResult(fds[0]);
	}
	close(fds[0]);
	(void)fcntl(startfd, F_SETFD, FD_CLOEXEC);	/* not for a log program */
	LogCopyFd = startfd;
	/*
	 * A log program that runs already is a child of the process that
	 * ends now, so nobody here would notice its end.  Leave it to that
	 * process: the next line starts one that is our own child.
	 */
	CloseLog(NULL, 0);
	OpenLog("dreaderd", LOG_NDELAY | LOG_PID);
	/*
	 * child continues, close stdin, stdout, stderr, detach tty,
	 * detach process group.
	 */
	{
	    int fd = open("/dev/null", O_RDWR);
	    if (fd != 0)
		dup2(fd, 0);
	    if (fd != 1)
		dup2(fd, 1);
	    if (fd != 2)
		dup2(fd, 2);
	    if (fd > 2)
		close(fd);
	}
#if USE_TIOCNOTTY
	if ((fd = open("/dev/tty", O_RDWR)) >= 0) {
	    ioctl(fd, TIOCNOTTY, 0);
	    close(fd);
	}
#endif
	setpgid(0, 0);
    } else if (LOG_PERROR == 0 || strcmp(GeneralLogPat, "SYSLOG") != 0) {
	LogCopyFd = 2;	/* syslog() does it itself with LOG_PERROR */
    }

    /*
     * Ignore SIGPIPE, in case a write() fails we do not
     * want to segfault.
     */
    rsignal(SIGPIPE, SIG_IGN);

    /*
     * change my uid/gid
     */

    {
        struct passwd *pw = getpwnam("news");
        struct group *gr = getgrnam("news");
        gid_t gid;

        if (pw == NULL) {
            LogUserFailed("there is no user news");
            exit(1);
        }
        if (gr == NULL) {
            LogUserFailed("there is no group news");
            exit(1);
        }
        gid = gr->gr_gid;
        /*
         * Only root can change identity.  A non-root start keeps running
         * as the invoking user, as it always has; a failure while root
         * must not leave the daemon running with root privileges.
         */
        if (geteuid() == 0) {
            if (setgroups(1, &gid) < 0) {
                LogUserFailed("Unable to set supplementary groups to news: %s",
                       strerror(errno));
                exit(1);
            }
            if (setgid(gr->gr_gid) < 0) {
                LogUserFailed("Unable to set group ID to news: %s",
                       strerror(errno));
                exit(1);
            }
            if (setuid(pw->pw_uid) < 0) {
                LogUserFailed("Unable to set user ID to news: %s",
                       strerror(errno));
                exit(1);
            }
            /* no longer root: the next line opens the log diablo.config names */
            CloseLog(NULL, 1);
            OpenLog("dreaderd", (DebugOpt ? LOG_PERROR : 0) | LOG_NDELAY | LOG_PID);
        }
    }

    /*
     * Check the overview as the reader user, before signalling readiness.
     * Each worker opens its own handle after fork.
     */
    if (DOpts.ReaderOverSqlite) {
#ifdef SQLITE_READER_ENABLED
	if (!OvSqliteOpen(1))
	    exit(1);
#else
	fprintf(stderr, "readeroverstore sqlite requires ./configure --with-sqlite\n");
	logit(LOG_CRIT, "readeroverstore sqlite requires ./configure --with-sqlite");
	exit(1);
#endif
    }

    /*
     * What the start has to say, now that the general log can be opened
     */
    if (autoCpus > 0)
	logit(LOG_NOTICE, "readerforks auto: %d (%d CPUs available)",
						DOpts.ReaderForks, autoCpus);

#ifndef	CANLOCK_ENABLED
    /*
     * Without libcanlock no Cancel-Key can be verified: say what the mode
     * then does, so that a build without the library is not a surprise.
     */
    {
	int sm = (DOpts.ReaderSupersedeLock == CANLOCK_INHERIT) ?
		DOpts.ReaderCanLock : DOpts.ReaderSupersedeLock;
	int i;
	char effect[128];

	for (i = 0; i < 2; ++i) {
	    int mode = (i == 0) ? DOpts.ReaderCanLock : sm;
	    const char *opt = (i == 0) ? "readercanlock" :
		(DOpts.ReaderSupersedeLock == CANLOCK_INHERIT) ? NULL :
		"readersupersedelock";

	    /* what the option decides: cancels, supersedes or both */
	    const char *what = (i == 1) ? "supersede" :
		(DOpts.ReaderSupersedeLock == CANLOCK_INHERIT) ?
		"cancel or supersede" : "cancel";

	    if (opt == NULL ||
		(mode != CANLOCK_REQUIRE_AUTH && mode != CANLOCK_AUTH))
		continue;
	    if (mode == CANLOCK_AUTH)
		snprintf(effect, sizeof(effect), "only articles without a "
		    "Cancel-Lock can be withdrawn by a %s", what);
	    else
		snprintf(effect, sizeof(effect), "no %s is executed", what);
	    logit(LOG_WARNING, "%s %s: this build has no libcanlock "
		"(CANLOCK_ENABLED), so no Cancel-Key can be verified and %s",
		opt, CanLockModeName(mode), effect);
	}
    }
#endif

    {
	BindList *bl;

	for (bl = BindBase; bl; bl = bl->bl_Next) {
	    for (i = 0; i < bl->bl_Sockets; ++i) {
		if (bl->bl_Host != NULL && strchr(bl->bl_Host, ':') != NULL)
		    logit(LOG_INFO, "Listening on [%s]:%s",
					bl->bl_Host, bl->bl_Port);
		else
		    logit(LOG_INFO, "Listening on %s:%s",
					bl->bl_Host ? bl->bl_Host : "ALL",
					bl->bl_Port);
	    }
	}
    }

#ifdef	USE_PRCTL
    if (!AccessCheck) {		/* the core files of a daemon */
	struct rlimit rlp = { RLIM_INFINITY, RLIM_INFINITY };

	if (setrlimit(RLIMIT_CORE, &rlp) < 0) {
	    perror("setrlimit(RLIMIT_CORE)");
	}
	getrlimit(RLIMIT_CORE, &rlp);
	if (prctl(PR_SET_DUMPABLE, 1, 0, 0, 0) < 0) {
	    perror("prctl(PR_SET_DUMPABLE)");
	}
    }
#endif

    if (DOpts.ReaderHostName == NULL)
	SetMyHostName(&DOpts.ReaderHostName);
    if (*DOpts.ReaderHostName == 0) {
	free(DOpts.ReaderHostName);
	DOpts.ReaderHostName = NULL;
    }
    if (DOpts.NewsAdmin == NULL) {
	SetNewsAdmin(&DOpts.NewsAdmin, DOpts.ReaderHostName);
	/*
	 * news@ a long host name may not fit the newsadmin field of a
	 * vserverdef: none then, as for a vserverdef that names its own
	 * host (a cut address is another one).  A newsadmin that is set
	 * and too long is refused when the access cache is built.
	 */
	if (strlen(DOpts.NewsAdmin) >= sizeof(((Vserver *)0)->vs_NewsAdm)) {
	    logit(LOG_WARNING, "%s is too long for the default newsadmin (at most %d characters), none set",
		DOpts.NewsAdmin, (int)sizeof(((Vserver *)0)->vs_NewsAdm) - 1);
	    DOpts.NewsAdmin[0] = 0;
	}
    }
    if (*DOpts.NewsAdmin == 0) {
	free(DOpts.NewsAdmin);
	DOpts.NewsAdmin = NULL;
    }
    if (DOpts.ReaderXRefHost == NULL)
	strdupfree(&DOpts.ReaderXRefHost, DOpts.ReaderXRefSlaveHost, NULL);
    if (DOpts.ReaderXRefHost == NULL)
	strdupfree(&DOpts.ReaderXRefHost, DOpts.ReaderPathHost, NULL);
    if (DOpts.ReaderXRefHost == NULL)
	strdupfree(&DOpts.ReaderXRefHost, DOpts.ReaderHostName, NULL);

    /*
     * -t: read dreader.access as a start does, with the user and the names a
     * start has here, before anything is written: a dreaderd may run (D-535)
     */
    if (AccessCheck) {
	InstallAccessCache();
	if (AccessStart == 0)
	    printf("dreaderd: a start would accept %s\n", PatLibExpand(DReaderAccessPat));
	exit(AccessStart ? 1 : 0);
    }

    /*
     * Setup realtime status file name and remove file in case
     * dreaderd's are left over from a previous run.
     */

    if (RTStatus == NULL) {
	RTStatus = malloc(strlen(PatExpand(LogHomePat)) + 32);
	sprintf(RTStatus, "%s/dreaderd.status", PatExpand(LogHomePat));
    }
    remove(RTStatus);

    /*
     * RTStatus file initial open
     */

    RTStatusOpen(RTStatus, 0, 1);

    /*
     * open syslog
     */

    closelog();
    OpenLog("dreaderd", (DebugOpt ? LOG_PERROR : 0) | LOG_NDELAY | LOG_PID);
    SysLogDesc = "dreaderd";
    DnsQInitLimits();
    (void)OverCacheLimit();	/* after the descriptor limit; the forks inherit it */

    /*
     * Save PID
     */

    {
	int fd;
	char buf[32];

	sprintf(buf, "%d\n", (int)getpid());

	PidFile = malloc(strlen(PatExpand(LogHomePat)) + 32);
	sprintf(PidFile, "%s/dreaderd.pid", PatExpand(LogHomePat));
	remove(PidFile);
	if ((fd = open(PidFile, O_RDWR|O_CREAT|O_TRUNC, 0644)) < 0) {
	    logit(LOG_ERR, "unable to create %s\n", PidFile);
	    exit(1);
	}
	if (WriteAll(fd, buf, strlen(buf)) < 0)
	    logit(LOG_ERR, "unable to write %s: %s", PidFile, strerror(errno));
	close(fd);
    }

#ifdef	DREADER_CLIENT_TIMING
    ticksPerSecond=sysconf(_SC_CLK_TCK);
#endif

    /*
     * Cancel cache (inherited by children)
     */

    InitCancelCache();

    InstallAccessCache();
    if (AccessStart < 0)
	StartFailed();
    AccessStart = 0;

#ifdef	READER_BAN_LISTS
    bzero(&UserBan, sizeof(UserBan));
    bzero(&HostBan, sizeof(HostBan));
    bzero(&GroupBan, sizeof(GroupBan));
    bzero(&GlobalBan, sizeof(GlobalBan));
#endif

    if (DOpts.ReaderForks < 0 || DOpts.ReaderForks > 1024 ||
	DOpts.ReaderFeedForks < 0 || DOpts.ReaderFeedForks > 1024
    ) {
	logit(LOG_ERR, "readerforks/readerfeedforks outside 0..1024");
	StartFailed();
    }
    ReaderPids = malloc((DOpts.ReaderForks + DOpts.ReaderFeedForks) * sizeof(pid_t));
    if (ReaderPids == NULL) {
	logit(LOG_ERR, "malloc ReaderPids: %s", strerror(errno));
	StartFailed();
    }
    bzero(ReaderPids, (DOpts.ReaderForks + DOpts.ReaderFeedForks) * sizeof(pid_t));

    /*
     *  Add the UNIX domain socket listener for drcmd
     */
    {
        struct sockaddr_un soun;
        char sockpath[PATH_MAX];	/* logit() uses the buffer of PatRunExpand() too */

        bzero(&soun, sizeof(soun));

        if ((ufd = socket(AF_UNIX, SOCK_STREAM, 0)) < 0) {
            logit(LOG_ERR, "udom-socket: %s", strerror(errno));
            StartFailed();
        }
        (void)fcntl(ufd, F_SETFD, FD_CLOEXEC);	/* not for a log program */
        soun.sun_family = AF_UNIX;

        snprintf(sockpath, sizeof(sockpath), "%s", PatRunExpand(DReaderSocketPat));
        if (strlen(sockpath) >= sizeof(soun.sun_path)) {
            logit(LOG_ERR, "socket path too long: %s", sockpath);
            StartFailed();
        }
        snprintf(soun.sun_path, sizeof(soun.sun_path), "%s", sockpath);
        remove(soun.sun_path);
        if (bind(ufd, (struct sockaddr *)&soun,
			offsetof(struct sockaddr_un,
				sun_path[strlen(soun.sun_path)+1])) < 0) {
            logit(LOG_ERR, "udom-bind %s: %s", soun.sun_path, strerror(errno));
            StartFailed();
        }
        chmod(soun.sun_path, 0770);

#if NONBLK_ACCEPT_BROKEN
        /* HPUX is broken, see lib/config.h */
#else
        fcntl(ufd, F_SETFL, O_NONBLOCK);
#endif

        if (listen(ufd, 10) < 0) {
            logit(LOG_ERR, "udom-listen %s: %s", soun.sun_path, strerror(errno));
            remove(soun.sun_path);
            StartFailed();
        }

	AddThread("drcmd", ufd, -1, THREAD_DRCMD, -1, 0);
    }

    LogCopyFd = -1;
    if (startfd >= 0) {
	(void)WriteAll(startfd, "", 1);	/* for StartResult(): dreaderd goes on */
	close(startfd);
    }

    /*
     * accept()/pipe-processing loop, fork child processes as required
     * to maintain requested parameters (initial fork is done as part of
     * the nominal re-fork code when a child dies).
     */

    /*
     * NoCeM notices left queued (after an error or a stop): to dnocem,
     * which NocemQueueKick() double-forks, so it is no child of ours.
     * Not beside a snapshot: dnocem would hide the articles only in the
     * native overview, and the notices would be gone.
     */
    if (DOpts.ReaderNocem && !DOpts.ReaderOverSqlite)
	(void)NocemQueueKick("reader");

    logit(LOG_NOTICE, "Waiting for connections");
    TimeStart = time(NULL);
    for (;;) {
	int retryReaders = 0;

	/*
	 * handle required forks and child process cleanup
	 *
	 * (A) reader NNTP processes
	 */

	while (!Exiting && NumReaderForks < DOpts.ReaderForks) {
	    pid_t pid;
	    int fd;

	    ThisReaderFork = getReaderForkSlot();
	    FeedOnlyServer = 0;
	    pid = ForkPipe(&fd, ReaderTask, "reader", SOCK_SEQPACKET);
	    FeedOnlyServer = -1;
	    if (pid < 0)
		break;
	    ReaderPids[ThisReaderFork] = pid;
	    AddThread("reader", fd, pid, THREAD_READER, -1, 0);
	    ++NumReaderForks;
	}

	/*
	 * (B) reader feeder-only processes ('mode reader' not available)
	 */

	while (!Exiting && NumReaderFeedForks < DOpts.ReaderFeedForks) {
	    pid_t pid;
	    int fd;

	    ThisReaderFork = getReaderForkSlot();
	    FeedOnlyServer = 1;
	    pid = ForkPipe(&fd, ReaderTask, "feed", SOCK_SEQPACKET);
	    FeedOnlyServer = -1;
	    if (pid < 0)
		break;
	    ReaderPids[ThisReaderFork] = pid;
	    AddThread("feed", fd, pid, THREAD_FEEDER, -1, 0);
	    ++NumReaderFeedForks;
	}

	/*
	 * (C) standard DNS processes
	 */

	StartDnsWorkers();

#ifdef NOTDEF
	/*
	 * (D) server hostname resolver	(future)
	 */

	while (!Exiting && NumSDnsForks < MaxSDnsForks) {
	    pid_t pid;
	    int fd;

	    if ((pid = ForkPipe(&fd, DnsTask, "reader-sdns", SOCK_SEQPACKET)) < 0)
		break;
	    AddThread("sdns", fd, pid, THREAD_SDNS, -1, 0);
	    ++NumSDnsForks;
	}
#endif

	/*
	 * (E) dead processes
	 */

	{
	    pid_t pid;
	    int status = 0;

	    while ((pid = wait3(&status, WNOHANG, NULL)) > 0) {
		ForkDesc *desc;

		if ((desc = FindThread(-1, pid)) != NULL) {
		    if (desc->d_Type == THREAD_DNS) {
			/*
			 * A worker whose alarm cut an auth backend off sent
			 * its refusal and exited: handle a reply still in the
			 * socket before the pending descriptor is closed.
			 */
			if (!desc->d_Dead && desc->d_Count > 0) {
			    desc->d_Pid = 0;	/* reaped: not to be signalled */
			    HandleDnsThread(desc);
			}
			if (!Exiting) {
			    if (WIFEXITED(status) &&
				    WEXITSTATUS(status) == DNS_EXIT_AUTHTIMEOUT)
				logit(LOG_NOTICE, "dns resolver %d replaced after an auth timeout", (int)pid);
			    else
				logit(LOG_CRIT, "Lost dns resolver %d", (int)pid);
			}
			--NumDnsForks;
			if (desc->d_FdPend >= 0) {
			    logit(LOG_NOTICE, "pending descriptor from %s on dead DNS pid closed",
				NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 1, 1)
			    );
			    close(desc->d_FdPend);
			    desc->d_FdPend = -1;
			}
			/* also for an in-flight accounting request (no pending descriptor) */
			NumPending -= desc->d_Count; /* note: d_Count may already be 0 */
			if (!desc->d_NoSlot)
			    NumActive -= desc->d_Count;
			desc->d_Count = 0;
		    } else if (desc->d_Type == THREAD_READER) {
			if (!Exiting)
			    logit(LOG_CRIT, "Lost reader process %d", (int)pid);
			--NumReaderForks;
			retryReaders = 1;
			delReaderForkSlot(pid);
			ReaderOutDrop(desc);
			NumActive -= desc->d_Count;
			deleteDnsResHash(NULL, desc);
		    } else if (desc->d_Type == THREAD_FEEDER) {
			if (!Exiting)
			    logit(LOG_CRIT, "Lost feeder process %d", (int)pid);
			--NumReaderFeedForks;
			retryReaders = 1;
			delReaderForkSlot(pid);
			ReaderOutDrop(desc);
			NumActive -= desc->d_Count;
			deleteDnsResHash(NULL, desc);
		    } else if (desc->d_Type == THREAD_SDNS) {
			if (!Exiting)
			    logit(LOG_CRIT, "Lost sdns process %d", (int)pid);
			--NumSDnsForks;
		    } else {
			fatal("main loop, unknown thread type %d pid %d\n", desc->d_Type, (int)pid);
		    }
		    DelThread(desc);
		} else {
		    /*
		     * Another child of the master.  The log program
		     * (path_generallog |prog), which ended on its own,
		     * is retired and reported by LogProgEnded(); any
		     * other is reaped here, logged and skipped.
		     */
		    char how[32];

		    if (WIFEXITED(status))
			snprintf(how, sizeof(how), "exit status %d", WEXITSTATUS(status));
		    else if (WIFSIGNALED(status))
			snprintf(how, sizeof(how), "signal %d", WTERMSIG(status));
		    else
			snprintf(how, sizeof(how), "status 0x%x", (unsigned)status);
		    if (!LogProgEnded(pid, how))
			logit(LOG_NOTICE, "main loop: process %d, not a reader, feed or DNS process, ended (%s)",
			    (int)pid, how);
		}
	    }
	    /* a worker replaced after an auth timeout: no pass without one */
	    StartDnsWorkers();
	}

#ifdef	READER_BAN_LISTS
	/*
	 * Check for changes in the Ban list
	 */
	if (DOpts.ReaderBan != NULL && LastBan != DOpts.ReaderBan) {
	    logit(LOG_INFO, "Setting ban list");
	    SetBanList(DOpts.ReaderBan);
	    LastBan = DOpts.ReaderBan;
	}
#endif
	/*
	 * (F) select core
	 *
	 * select on descriptors (listen socket and pipe sockets only),
	 * process results
	 */
	{
	    struct timeval tv;
	    fd_set rfds, wfds = ReaderOutFds;
	    int enabled, first, i, n, nfds;

	    /* Check capacity after forks and reaps, before copying SFds.
	     * Busy DNS workers leave the listeners on: SendDns() queues
	     * or refuses the connection. */
	    if (ListenPauseUntil > 0 && MonoMs() >= ListenPauseUntil)
		ListenPauseUntil = 0;
	    enabled = !Exiting && ListenPauseUntil == 0 &&
			(ReaderSlotsFree() || FeedMayConnect());
	    if (enabled != ListenersEnabled) {
		ListenersEnabled = enabled;
		for (i = 0; i < MaxFds; ++i) {
		    ForkDesc *d = FindThread(i, -1);

		    if (d == NULL || d->d_Type != THREAD_LISTEN || d->d_Fd < 0)
			continue;
		    if (enabled)
			FD_SET(d->d_Fd, &SFds);
		    else
			FD_CLR(d->d_Fd, &SFds);
		}
	    }
	    rfds = SFds;

	    if (Exiting)
		NextTimeout(&tv, 50);
	    else
	    {
		/* wait3() follows the fork loops. Return soon to replace a lost worker. */
		int ms = (retryReaders || DnsQAuth.ql_Head ||
			  DnsQNew.ql_Head || SlotWaited || SlotRefused ||
			  ReaderOutLen) ?
			250 : 10 * 1000;

		if (ReaderOutBackoff && ms > READEROUT_BACKOFF_MS)
		    ms = READEROUT_BACKOFF_MS;
		/* a failed access cache install is tried again on time */
		ms = AccessRetryMs(ms);

		if (ListenPauseUntil > 0) {
		    double left = ListenPauseUntil - MonoMs();

		    if (left < ms)
			ms = (left < 1) ? 1 : (int)left + 1;
		}
		NextTimeout(&tv, ms);
	    }

	    stprintf("Connect=%d Failed=%d Dns=%d/%d Act=%d/%d", 
		ConnectCount, FailCount,
		NumPending, DOpts.ReaderDns, 
		ReaderSlotsUsed(), MaxConnects
	    );
	    RTStatusUpdate(0, "Connect=%d Failed=%d Dns=%d/%d Act=%d/%d", 
		ConnectCount, FailCount,
		NumPending, DOpts.ReaderDns, 
		ReaderSlotsUsed(), MaxConnects
	    );
	    /*
	     * The status file takes one update per second.  One that was
	     * held back is written by the update of a later pass: come back
	     * for it within a second instead of sleeping the full timeout
	     * with old counters in the file.
	     */
	    if (RTStatusPending() && tv.tv_sec >= 1) {
		tv.tv_sec = 1;
		tv.tv_usec = 0;
	    }

	    if (!HandbackSpareOpen()) {
		static time_t lastLog;
		time_t now = time(NULL);

		if (now - lastLog >= 60) {
		    lastLog = now;
		    logit(LOG_ERR, "no spare descriptor (%s): reader hand-backs wait for a free descriptor",
			strerror(errno));
		}
		HandbackMaskFds = &rfds;
		ScanThreads(THREAD_READER, HandbackSpareMask);
		ScanThreads(THREAD_FEEDER, HandbackSpareMask);
		HandbackMaskFds = NULL;
		if (tv.tv_sec > 1) {
		    tv.tv_sec = 1;	/* try again soon */
		    tv.tv_usec = 0;
		}
	    }

	    nfds = SlotQWatch(&rfds);
	    select(nfds, &rfds, &wfds, NULL, &tv);
	    gettimeofday(&CurTime, NULL);
	    SlotQGone(&rfds);

	    /* first the listener behind the one that accepted last */
	    first = ListenNext;
	    for (n = 0; n < MaxFds; ++n) {
		i = (first + n) % MaxFds;
		if (FD_ISSET(i, &wfds)) {
		    ForkDesc *desc;

		    if ((desc = FindThread(i, -1)) != NULL)
			ReaderOutFlush(desc);
		    else
			FD_CLR(i, &ReaderOutFds);
		}
		if (FD_ISSET(i, &rfds)) {
		    ForkDesc *desc;

		    if ((desc = FindThread(i, -1)) != NULL) {
#ifdef	DREADER_CLIENT_TIMING
			struct tms start,end;

		    	times(&start);
#endif
			switch(desc->d_Type) {
			case THREAD_LISTEN:
			    /*
			     * A slot and a worker that became free in this
			     * pass are for a reader that waits, not for a
			     * new client.  Not for a login that has waited
			     * too long.
			     */
			    DnsQExpire(&DnsQAuth, MonoMs());
			    if (!PausedCount && DnsQDispatch(&DnsQAuth))
				DnsQDispatch(&SlotQ);
			    /*
			     * Another listener may have accepted a client in
			     * this pass: is there still a slot or a worker?
			     */
			    if (ReaderSlotsFree() || FeedMayConnect()) {
				DoListen(desc, CurTime.tv_sec);
				ListenNext = i + 1;
			    }
			    break;
			case THREAD_DNS:
			    /*
			     * read query result from DNS handler, then
			     * issue appropriate action to descriptor.
			     */
			    HandleDnsThread(desc);
			    break;
			case THREAD_READER:
			case THREAD_FEEDER:
			    /*
			     * reader process returns a dres struc for each
			     * closed connection.  Update our ref counts.
			     */
			    {
				DnsRes dres;
				int n;
				int recv_fd;

				for (;;) {
				    /* free a slot for the descriptor (D-170) */
				    if (!HandbackSpareOpen())
					break;
				    close(HandbackSpareFd);
				    HandbackSpareFd = -1;
				    n = RecvMsg(desc->d_Fd, &recv_fd, &dres);
				    if (n != sizeof(dres))
					break;
				    if (dres.dr_ResultFlags == DR_SERVER_STATS) {
					if (recv_fd >= 0)
					    close(recv_fd);
					TotalSpoolArticles += dres.dr_ArtCount;
					TotalSpoolBytes += dres.dr_ByteCount;
				    } else {
#ifdef	INET6
					struct sockaddr_storage rsin;
					bzero((void *)&rsin, sizeof(rsin));

					memcpy(&rsin, &dres.dr_Addr,
						sizeof(struct sockaddr_storage));
#else
					struct sockaddr_in rsin;

					bzero(&rsin, sizeof(rsin));
					memcpy(&rsin, &dres.dr_Addr, sizeof(rsin));
#endif
					if (recv_fd < 0) {
					    /* the descriptor was lost (limit); still account */
					    DnsRefuseLog(DQR_NOFD);
					} else if (dres.dr_ResultFlags == DR_REQUIRE_DNS) {
					    SendDns(recv_fd, &rsin, &dres);
					} else {
#ifdef	NETREMOTE_ENABLED
					    /* session-exit accounting: only netremote uses it */
					    if (dres.dr_AuthUser[0] && dres.dr_AuthPass[0]) {
						dres.dr_ResultFlags = DR_SESSEXIT_RPT;
						SendDns(recv_fd, &rsin, &dres);
					    }
#endif
					    close(recv_fd);
					}
					--NumActive;
					--desc->d_Count;
					deleteDnsResHash(&dres, desc);
				    }
				}
			    }
			    break;
			case THREAD_DRCMD:
			    DoCommand(desc->d_Fd);
			    break;
			default:
			    fatal("Unknown descriptor type %d", desc->d_Type);
			    break;
			}
#ifdef	DREADER_CLIENT_TIMING
			if ((desc = FindThread(i, -1)) != NULL) {
			    times(&end);
			    desc->d_utime+=end.tms_utime-start.tms_utime;
			    desc->d_stime+=end.tms_stime-start.tms_stime;
			}
#endif
		    } else if (FD_ISSET(i, &SFds)) {
			fatal("select returned unknown descriptor %d", i);
		    }
		    /*
		     * else it was closed earlier in this walk (DelThread()
		     * takes it out of SFds): "drcmd exit" closes the
		     * listeners, whose numbers can be higher than its own
		     * (dreaderd -b <fd>)
		     */
		}
	    }
	    (void)ScanTimers(1, 0);
	}
	DnsQueueRun();
	if (ReaderOutLen || ReaderOutBackoff) {
	    ScanThreads(THREAD_READER, ReaderOutTick);
	    ScanThreads(THREAD_FEEDER, ReaderOutTick);
	}
	InstallAccessCache();
	/* Clean out the delayed closes */
	if (NeedClosing != NULL) {
	    PendingClose *pc;
	    PendingClose *npc;
	    PendingClose *ppc = NULL;
	    time_t timenow = time(NULL);

	    for (pc = NeedClosing; pc != NULL; pc = npc) {
		npc = pc->next;
		if (pc->when > timenow) {
		    ppc = pc;	/* the last entry that stays */
		    continue;
		}
		WriteBestEffort(pc->fd, pc->msgbuf, strlen(pc->msgbuf));
		close(pc->fd);
		pc->fd = -1;
		++FailCount;
		if (!pc->quickclose) {
		    --NumActive;
		}
		if (pc == NeedClosing)
		    NeedClosing = npc;
		if (ppc != NULL)
		    ppc->next = npc;
		zfree(&PendingMemPool, pc, sizeof(PendingClose));
	    }
	}
	if (Exiting && !NumReaderFeedForks &&
		!NumReaderForks && !NumDnsForks && !NumSDnsForks)
	    break;
    }
    FinishRetain(RET_CLOSE);
    RTStatusClose();
    logit(LOG_NOTICE, "Exiting");
    return(0);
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
            zfree(&ReMemPool, ret, sizeof(Retain));
        } else {
            pret = &ret->re_Next;
        }
    }
} 

void
DoListen(ForkDesc *desc, time_t t)
{

    /*
     * accept new descriptor, depend on socket
     * buffer for write to not block if descriptor
     * beyond what we can handle.
     */
    {
        char errbuf[1024];
#ifdef INET6
	struct sockaddr_storage rsin;
#else
	struct sockaddr_in rsin;
#endif
	socklen_t rslen = sizeof(rsin);
	int fd;

	bzero(&rsin, sizeof(rsin));
	fd = accept(desc->d_Fd, (struct sockaddr *)&rsin, &rslen);
	if (fd >= 0)
	    (void)fcntl(fd, F_SETFD, FD_CLOEXEC);	/* not for a log program */

	if (fd < 0 && (errno == EMFILE || errno == ENFILE ||
			errno == ENOBUFS || errno == ENOMEM)) {
	    /* the client stays in the backlog; retry in a second */
	    DnsRefuseLog(DQR_ACCEPT);
	    ListenPauseUntil = MonoMs() + 1000;
	    return;
	}

	if (PausedCount) {
	    ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
					"400 %s: Server is temporarily unavailable, please try later",
					DOpts.ReaderHostName);
	    WriteBestEffort(fd, errbuf, strlen(errbuf));
	    close(fd);
	    fd = -1;
	    ++ConnectCount;
	    ++FailCount;
	    return;
	}

	if (fd >= MAXFDS) {
	    DnsRefuseLog(DQR_MAXFDS);
	    ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
					"400 %s: Too many open descriptors, please try later",
					DOpts.ReaderHostName);
	    WriteBestEffort(fd, errbuf, strlen(errbuf));
	    close(fd);
	    fd = -1;
	    ++ConnectCount;
	    ++FailCount;
	    return;
	}

	if (fd >= 0) {
#ifdef	READER_BAN_LISTS
	    if (Banned(inet_ntoa(rsin.sin_addr), t)) {
		PendingClose *pc;
		logit(LOG_INFO, "rejected auto-banned IP %s", inet_ntoa(rsin.sin_addr));
		ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
					"502 %s: Access denied to your node",
					DOpts.ReaderHostName);
		if (DelayedClose) {
		    for (pc = NeedClosing; pc != NULL && pc->next != NULL;
								pc = pc->next);
		    if (pc == NULL) {
			pc = zalloc(&PendingMemPool, sizeof(PendingClose));
			NeedClosing = pc;
		    } else {
			pc->next = zalloc(&PendingMemPool, sizeof(PendingClose));
			pc = pc->next;
		    }
		    pc->fd = fd;
		    strncpy(pc->msgbuf, errbuf, sizeof(pc->msgbuf) - 1);
		    pc->msgbuf[sizeof(pc->msgbuf) - 1] = '\0';
		    pc->when = time(NULL) + DelayedClose;
		    pc->quickclose = 1;
		    pc->next = NULL;
		} else {
		    write(fd, errbuf, strlen(errbuf));
		    close(fd);
		    fd = -1;
		}
		++ConnectCount;
		++FailCount;
		return;
	    }
#endif
	    /*
	     * queue descriptor information to DNS
	     * resolver and put descriptor on hold.
	     */
	    SendDns(fd, &rsin, NULL);
	}
    }
}

/*
 * DOCOMMAND() - handles a control connection
 */

#define DRCMD_READ_TIMEOUT	2	/* seconds to wait for the command line */

/*
 * The command line of a drcmd client, read within DRCMD_READ_TIMEOUT
 * seconds in all: counted from the start, not per read, so a client that
 * sends its line a byte at a time cannot hold the main loop longer either.
 * Returns its length, 0 for nothing to run: EOF before any byte, the time
 * ran out, a read error, or a line whose text (without the newline) does
 * not fit in buf (logged).  A last line without a newline at EOF is run,
 * as fgets() did; when buf is full, one more byte tells EOF or a newline
 * (the line fits) from more text (it does not).
 */
static int
DrcmdReadLine(int fd, char *buf, int size)
{
    double end = MonoMs() + DRCMD_READ_TIMEOUT * 1000.0;
    int n = 0;

    for (;;) {
	struct pollfd pfd;
	double left = end - MonoMs();
	char extra;
	char *nl;
	int r;

	if (left <= 0)
	    return(0);
	pfd.fd = fd;
	pfd.events = POLLIN;
	pfd.revents = 0;
	r = poll(&pfd, 1, (int)left + 1);
	if (r < 0 && errno == EINTR)
	    continue;
	if (r <= 0)
	    return(0);
	if (n < size - 1)
	    r = read(fd, buf + n, size - 1 - n);
	else
	    r = read(fd, &extra, 1);
	if (r < 0 && errno == EINTR)
	    continue;
	if (r < 0)
	    return(0);
	if (r == 0)
	    break;		/* EOF: a last line without a newline is run */
	if (n >= size - 1) {
	    if (extra == '\n')
		break;		/* the text fills buf exactly */
	    logit(LOG_ERR, "drcmd: command line longer than %d bytes, not run", size - 1);
	    return(0);
	}
	if ((nl = memchr(buf + n, '\n', r)) != NULL) {
	    n = nl + 1 - buf;
	    break;
	}
	n += r;
    }
    buf[n] = 0;
    return(n);
}

/*
 * RunTimeOption() - can "drcmd config" change this directive?  Only those
 * that the main process alone uses: the reader, feed and DNS processes that
 * run keep the values they were forked with (D-412).  The answer in
 * DoCommand() and drcmd(8) name the same directives.
 */
static int
RunTimeOption(const char *cmd)
{
    return(strcasecmp(cmd, "readerdnscachettl") == 0 ||
	    strcasecmp(cmd, "readerdnscachenegttl") == 0 ||
	    strcasecmp(cmd, "readerdnsqueue") == 0 ||
	    strcasecmp(cmd, "readerdnswait") == 0);
}

void
DoCommand(int ufd)
{
    int fd;
    int retain = 0;
#ifdef INET6
    struct sockaddr_storage asin;
#else
    struct sockaddr_in asin;
#endif
    ACCEPT_ARG3_TYPE alen = sizeof(asin);

    /*
     * This can be a while() or an if(), but apparently some OS's fail to
     * properly handle O_NONBLOCK for accept() on unix domain sockets so...
     */

    if ((fd = accept(ufd, (struct sockaddr *)&asin, &alen)) > 0) {
	FILE *fi;
	FILE *fo;

	fcntl(fd, F_SETFL, 0);
	(void)fcntl(fd, F_SETFD, FD_CLOEXEC);	/* not for a log program */
	fo = fdopen(dup(fd), "w");
	fi = fdopen(fd, "r");
	if (fo)
	    (void)fcntl(fileno(fo), F_SETFD, FD_CLOEXEC);

	if (fi && fo) {
	    char buf[MAXLINE];

	    /*
	     * drcmd sends its one command line at once.  This is the main
	     * loop: do not wait without end for a client that sends nothing
	     * or half a line; the connection is then closed.
	     */
	    while (DrcmdReadLine(fd, buf, sizeof(buf)) > 0) {
		char *s1;
		char *s2;

		if (DebugOpt)
		    printf("%d << %s", (int)getpid(), buf);

		if ((s1 = strtok(buf, " \t\r\n")) == NULL)
		    break;
		s2 = strtok(NULL, "\n");
		if (strcmp(s1, "status") == 0) {
		    fprintf(fo, "Connect=%d Failed=%d Dns=%d/%d Act=%d/%d\n",
			ConnectCount, FailCount,
			NumPending, DOpts.ReaderDns, 
			ReaderSlotsUsed(), MaxConnects
		    );
		} else if (strcmp(s1, "version") == 0) {
		    fprintf(fo, "200 DREADERD Version %s - %s\n", VERS, SUBREV);
		} else if (strcmp(s1, "dnscache") == 0) {
		    char *a2 = (s2 != NULL) ? strtok(s2, " \t\r") : NULL;

		    if (a2 != NULL && strcmp(a2, "flush") == 0) {
			DnsCacheFlush();
			fprintf(fo, "200 DNS cache flushed\n");
		    } else {
			DnsCacheStats(fo);
		    }
		} else if (strcmp(s1, "vstats") == 0) {
		    getVStats(fo);
		} else if (strcmp(s1, "stats") == 0) {
		    getStats(fo, 0);
		} else if (strcmp(s1, "rawstats") == 0) {
		    getStats(fo, 1);
#ifdef	READER_BAN_LISTS
		} else if (strcmp(s1, "banlist") == 0) {
		    DumpBannedLists(fo);
		} else if (strcmp(s1, "banconfig") == 0) {
		    DumpBannedConfigs(fo);
#endif
		} else if (strcmp(s1, "pause") == 0) {
		    /* retain = RET_PAUSE; */
		    ++PausedCount;
		    fprintf(fo, "200 Pause, count %d.\n", PausedCount);
		} else if (strcmp(s1, "go") == 0) {
		    if (PausedCount)
			--PausedCount;
		    fprintf(fo, "200 Resume, count %d\n", PausedCount);
		} else if (strcmp(s1, "quit") == 0) {
		    fprintf(fo, "200 Goodbye\n");
		    fprintf(fo, ".\n");
		    break;
		} else if (strcmp(s1, "exit") == 0 || strcmp(s1, "aexit")==0) {
		    int i;

		    if (s1[0] == 'e')
			retain = RET_CLOSE;

		    fprintf(fo, "211 Exiting\n");
		    fflush(fo);

		    if (Exiting == 0) {
			ForkDesc *desc;
			Exiting = 1;

			logit(LOG_INFO, "Shutting down sub-processes");
			for (i = 0; i < MaxFds; ++i)
			if ((desc = FindThread(i, -1)) != NULL) {
			    switch(desc->d_Type) {
			    case THREAD_DNS:
				if (desc->d_Pid)
				    kill(desc->d_Pid, SIGKILL);
				break;
			    case THREAD_READER:
			    case THREAD_FEEDER:
				if (desc->d_Pid)
				    kill(desc->d_Pid, SIGHUP);
				break;
			    case THREAD_LISTEN:
				/* closes it, and takes it out of SFds */
				DelThread(desc);
				break;
			    case THREAD_DRCMD:
				break;
			    }
			}
		    } else {
			fprintf(fo, "200 Exit is already in progress\n");
		    }
		} else if (strcmp(s1, "config") == 0) {
		    if (s2 != NULL) {
			char *opt;
			char *cmd;
			if ((cmd = strtok(s2, " \t\n")) != NULL &&
			    (opt = strtok(NULL, " \t\n")) != NULL) {
			    if (DOpts.ReaderOverLive) {
				fprintf(fo, "sqlite-live: restart to change configuration\n");
			    } else if (!RunTimeOption(cmd)) {
				fprintf(fo, "Not changed: '%s'.\n", cmd);
				fprintf(fo, "While dreaderd is running, drcmd config can change only readerdnscachettl, readerdnscachenegttl, readerdnsqueue and readerdnswait.\n");
				fprintf(fo, "To change another reader directive, edit diablo.config and restart dreaderd.\n");
			    } else if (SetCommand(fo, cmd, opt, NULL) == 0) {
				CheckConfigOptions(1);
				fprintf(fo, "Set '%s' to '%s'\n", cmd, opt);
			    } else {
				fprintf(fo, "Invalid option for config command: %s %s\n",
								 cmd, opt);
				fprintf(fo, "Usage: config command option\n");
			    }
			} else {
			    DumpConfigOptions(fo, s2, CONF_READER);
			}
		    } else {
			DumpConfigOptions(fo, NULL, CONF_READER);
		    }
		} else if (strcmp(s1, "help") == 0) {
		    fprintf(fo,"Supported commands:\n");
		    fprintf(fo,"   help      you are looking at it\n");
		    fprintf(fo,"   status    short status line\n");
		    fprintf(fo,"   version   return dreaderd version\n");
		    fprintf(fo,"   dnscache  DNS cache counters; 'dnscache flush' empties it\n");
		    fprintf(fo,"   config    view/set run-time config\n");
		    fprintf(fo,"   stats     general server statistics\n");
		    fprintf(fo,"   rawstats  general server statistics (without pretty printing)\n");
		    fprintf(fo,"   vstats    virtual host statistics\n");
#ifdef	READER_BAN_LISTS
		    fprintf(fo,"   banconfig show current ban configs\n");
		    fprintf(fo,"   banlist   show the current ban lists\n");
#endif
		    fprintf(fo,"   go        resume accepting new connections\n");
		    fprintf(fo,"   exit      close all connections and exit\n");
		} else {
		    fprintf(fo, "500 Unrecognized command: %s\n", s1);
		}
		if (retain == 0)
		    fprintf(fo, ".\n");
		fflush(fo);
		/* if (retain) */
		    break;
	    }
	}
	if (retain) {
	    Retain *ret = zalloc(&ReMemPool, sizeof(Retain));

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
    }
}

static void
DnsTooBusy(int fd)
{
    char errbuf[1024];

    ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
	    "400 %s: Server too busy - please try later",
	    DOpts.ReaderHostName);
    WriteBestEffort(fd, errbuf, strlen(errbuf));
    close(fd);
    ++FailCount;
}

/* can the lookup result of its connection be used for this request? */
static int
DnsConnKnown(const DnsRes *res, const void *sa)
{
    return(res != NULL && (res->dr_Lookup & DL_MASK) != DL_NONE &&
	    (res->dr_Lookup & DL_TEMP) == 0 &&
	    memchr(res->dr_RevHost, 0, sizeof(res->dr_RevHost)) &&
	    DnsCacheSameAddr((const struct sockaddr *)&res->dr_LookupAddr, sa));
}

/*
 * Give the request to a free DNS worker.  Returns 0 if there is none, or if
 * the request needs a lookup and must leave the last one free; the caller
 * keeps the descriptor then.
 */
#ifdef INET6
static int
TrySendDns(int fd, struct sockaddr_storage *rsin, DnsRes *dres)
#else
static int
TrySendDns(int fd, struct sockaddr_in *rsin, DnsRes *dres)
#endif
{
    ForkDesc *best;
#ifdef INET6
    struct sockaddr_storage lsin;
#else
    struct sockaddr_in lsin;
#endif
    socklen_t lslen = sizeof(lsin);

    /*
     * Check for auth changes
     */
    InstallAccessCache();

    bzero(&lsin, sizeof(lsin));

    if (getsockname(fd, (struct sockaddr *)&lsin, &lslen) < 0) {
	logit(LOG_ERR, "getsockname(%d) call failed: %s", fd, strerror(errno));
	close(fd);
	return(1);
    }

    best = FindLeastUsedThread(THREAD_DNS, 1, 0, NULL, -1, NULL, NULL);

    if (best != NULL) {
	DnsReq dreq;

	bzero(&dreq, sizeof(dreq));
	bcopy(rsin, &dreq.dr_RSin, sizeof(dreq.dr_RSin));
	bcopy(&lsin, &dreq.dr_LSin, sizeof(dreq.dr_LSin));
	if (dres != NULL) {
	    dreq.dr_ResultFlags = dres->dr_ResultFlags;
	    dreq.dr_Flags = dres->dr_Flags & DF_RESREQRES;
	    diablo_strlcpy(dreq.dr_AuthUser, dres->dr_AuthUser, sizeof(dres->dr_AuthUser), sizeof(dreq.dr_AuthUser));
	    diablo_strlcpy(dreq.dr_AuthPass, dres->dr_AuthPass, sizeof(dres->dr_AuthPass), sizeof(dreq.dr_AuthPass));
	    diablo_strlcpy(dreq.dr_ReaderName, dres->dr_ReaderName, sizeof(dres->dr_ReaderName), sizeof(dreq.dr_ReaderName));
	    dreq.dr_ByteCount = dres->dr_ByteCount;
	    dreq.dr_GrpCount = dres->dr_GrpCount;
	    dreq.dr_ArtCount = dres->dr_ArtCount;
	    dreq.dr_PostBytes = dres->dr_PostBytes;
	    dreq.dr_PostCount = dres->dr_PostCount;
	    dreq.dr_PostFailCount = dres->dr_PostFailCount;
	    dreq.dr_ByteCountArticle = dres->dr_ByteCountArticle;
	    dreq.dr_ByteCountHead = dres->dr_ByteCountHead;
	    dreq.dr_ByteCountBody = dres->dr_ByteCountBody;
	    dreq.dr_ByteCountList = dres->dr_ByteCountList;
	    dreq.dr_ByteCountXover = dres->dr_ByteCountXover;
	    dreq.dr_ByteCountXhdr = dres->dr_ByteCountXhdr;
	    dreq.dr_ByteCountOther = dres->dr_ByteCountOther;
	    dreq.dr_SessionLength = time(NULL) - dres->dr_TimeStart;
	}

	/*
	 * Pass a known name lookup result so the worker skips the lookups:
	 * the connect-time result of this connection (AUTHINFO), else the
	 * DNS cache.
	 */
	if (dres == NULL || dres->dr_ResultFlags != DR_SESSEXIT_RPT) {
	    dreq.dr_CacheGen = DnsCacheGen();
	    if (DnsConnKnown(dres, rsin)) {
		dreq.dr_Lookup = dres->dr_Lookup & DL_MASK;
		memcpy(dreq.dr_RevHost, dres->dr_RevHost, sizeof(dreq.dr_RevHost));
	    } else if (!DnsCacheGet((struct sockaddr *)rsin, &dreq.dr_Lookup,
				dreq.dr_RevHost, sizeof(dreq.dr_RevHost)) &&
			!DnsLookupFree()) {
		return(0);	/* the entry has run out since the caller looked */
	    }
	}

	/*
	 * A new client while no reader slot is free, or while others wait
	 * for one: it may be a feed.  It holds no slot during its lookup;
	 * HandleDnsThread() counts it.
	 */
	best->d_NoSlot = (dres == NULL &&
			    (SlotQ.ql_Head != NULL || !SlotForNew()));
	best->d_FeedLogin = (dres != NULL && (dres->dr_Flags & DF_FEEDONLY) &&
			    dres->dr_ResultFlags != DR_SESSEXIT_RPT);
	if (!best->d_NoSlot)
	    ++NumActive;
	++NumPending;
	++best->d_Count;

	/*
	 * An accounting hand-back (DR_SESSEXIT_RPT) is closed by the caller
	 * right after this; don't keep its number as a pending descriptor
	 * that a dying worker's cleanup would close later.
	 */
	if (dres != NULL && dres->dr_ResultFlags == DR_SESSEXIT_RPT)
	    best->d_FdPend = -1;
	else
	    best->d_FdPend = fd;
	bcopy(rsin, &best->d_SaveRSin, sizeof(best->d_SaveRSin));
	/*
	 * The worker never received a whole request, so no reply is coming:
	 * undo the accounting and let the caller queue the request again.
	 * With SOCK_SEQPACKET a failed write sent nothing at all.  On the
	 * SOCK_STREAM fallback a short write may already have left half a
	 * request in the pipe, so retire the worker instead of feeding it
	 * the next request at a wrong offset.
	 */
	best->d_SendMs = MonoMs();
	best->d_SendKnown = (dres != NULL && dres->dr_ResultFlags == DR_SESSEXIT_RPT) ||
			    (dreq.dr_Lookup & DL_MASK) != DL_NONE;
	if (WriteAll(best->d_Fd, &dreq, sizeof(dreq)) < 0) {
	    int err = errno;

	    logit(LOG_ERR, "DNS request to worker failed: %s", strerror(err));
	    best->d_FdPend = -1;
	    --best->d_Count;
	    --NumPending;
	    if (!best->d_NoSlot)
		--NumActive;
	    if (DnsSockType != SOCK_SEQPACKET) {
		best->d_Dead = 1;
		if (best->d_Pid > 0)
		    kill(best->d_Pid, SIGKILL);
	    }
	    return(0);
	}
	return(1);
    }
    return(0);
}

/*
 * Refusals are logged per reason, at most once per 10 seconds each, with
 * the count of the ones not logged; DnsRefuseFlush() logs what is left.
 */

static struct {
    time_t last;
    int skipped;
} DnsRefuseLogs[DQR_N];

static void
DnsRefuseText(int r, char *buf, size_t len)
{
    switch (r) {
    case DQR_FULL:
	snprintf(buf, len, "Unable to find spare DNS thread, queue full - rejecting connection");
	break;
    case DQR_WAIT:
	snprintf(buf, len, "Unable to find spare DNS thread, estimated wait over %d seconds - rejecting connection",
	    DOpts.ReaderDnsWait);
	break;
    case DQR_FDS:
	snprintf(buf, len, "Unable to find spare DNS thread, no descriptors left to queue - rejecting connection");
	break;
    case DQR_NOWORKER:
	snprintf(buf, len, "No DNS thread running - rejecting connection");
	break;
    case DQR_EXPIRED:
	snprintf(buf, len, "Unable to find spare DNS thread in %d seconds - rejecting connection",
	    DOpts.ReaderDnsWait);
	break;
    case DQR_MAXFDS:
	snprintf(buf, len, "fd beyond MAXFDS (%d), closing", MAXFDS);
	break;
    case DQR_ACCEPT:
	snprintf(buf, len, "accept: out of descriptors or memory - listener paused");
	break;
    case DQR_INFLIGHT:
	snprintf(buf, len, "connect: too many descriptors in flight to the readers - rejecting connection");
	break;
    case DQR_READER:
	snprintf(buf, len, "connect: reader did not take the connection in %d seconds - rejecting connection",
	    DOpts.ReaderDnsWait);
	break;
    case DQR_SLOT:
	snprintf(buf, len, "All reader slots are taken and no more readers may wait for one - rejecting connection");
	break;
    default:
	snprintf(buf, len, "reader handed back a connection without its descriptor (descriptor limit?)");
	break;
    }
}

/*
 * IsAuthRefusal() - is dr_ReaderName a refusal from an authentication backend
 *
 * A backend answers "110 readerdef" to name the client's readerdef, or
 * "110 NNN text" to refuse the client; the worker passes what follows
 * "110 " on in dr_ReaderName.  Three digits followed by the end of the
 * string or white space are a refusal ("502", "502 Go away", "502", TAB,
 * "Go away", and "502" with the CR or LF of a backend that ends its
 * answer with a line end), also when a readerdef has that name: a
 * readerdef name of just three digits is not usable.  Three digits
 * followed by anything else ("100mbit") may be a readerdef name: they are
 * when that readerdef exists, and a refusal when it does not (see
 * HandleDnsThread()).  Returns 1 for a refusal in the first form.
 */
static int
IsAuthRefusal(const char *s)
{
    return (isdigit((unsigned char)s[0]) && isdigit((unsigned char)s[1]) &&
	    isdigit((unsigned char)s[2]) &&
	    (s[3] == 0 || isspace((unsigned char)s[3])));
}

/*
 * AuthFieldSpace() - white space between the fields of a backend refusal
 *
 * Any white space but CR and LF, which end the refusal.
 */
static int
AuthFieldSpace(int c)
{
    return (c != '\r' && c != '\n' && isspace((unsigned char)c));
}

/*
 * AuthRefusalLine() - the status line for a backend refusal
 *
 * p is the refusal ("NNN", "NNN text", the code and the text separated by
 * white space, see AuthFieldSpace()).  buf gets "NNN text\r\n" with a
 * single space after the code; the text ends at a CR or LF, so one line
 * goes out.  Without a text it is "NNN Access denied"; when p is no
 * refusal at all (a "600" ban without the code that is to follow it) it
 * is "502 Access denied".  The text starts at buf + 4 in every case.
 *
 * The code goes out only when it is one a refusal can have, compared as
 * the whole number: 400 or 502 (RFC 3977 5.1.1), and 481 when the client
 * sent AUTHINFO (authinfo, RFC 4643 2.3.1).  Any other code ("281 x", a
 * success code, or "500 x") becomes 502, with the backend's text kept.
 */
static void
AuthRefusalLine(char *buf, size_t len, const char *p, int authinfo)
{
    const char *code = "502";
    const char *text = "";
    int n;

    if (IsAuthRefusal(p)) {
	if (strncmp(p, "400", 3) == 0 || strncmp(p, "502", 3) == 0 ||
		(authinfo && strncmp(p, "481", 3) == 0))
	    code = p;
	for (text = p + 3; AuthFieldSpace(*text); text++) {
	}
    }
    n = (int)strcspn(text, "\r\n");
    if (n == 0) {
	text = "Access denied";
	n = (int)strlen(text);
    }
    snprintf(buf, len, "%.3s %.*s\r\n", code, n, text);
}

static void
DnsRefuseLog(int r)
{
    char buf[256];
    time_t now = time(NULL);

    if (DnsRefuseLogs[r].last != 0 && now - DnsRefuseLogs[r].last < 10) {
	++DnsRefuseLogs[r].skipped;
	return;
    }
    DnsRefuseText(r, buf, sizeof(buf));
    if (DnsRefuseLogs[r].skipped)
	logit(LOG_CRIT, "%s (%d more since the last message)", buf,
	    DnsRefuseLogs[r].skipped);
    else
	logit(LOG_CRIT, "%s", buf);
    DnsRefuseLogs[r].last = now;
    DnsRefuseLogs[r].skipped = 0;
}

static void
DnsRefuseFlush(void)
{
    char buf[256];
    time_t now = time(NULL);
    int r;

    for (r = 1; r < DQR_N; ++r) {
	if (DnsRefuseLogs[r].skipped == 0 || now - DnsRefuseLogs[r].last < 10)
	    continue;
	DnsRefuseText(r, buf, sizeof(buf));
	logit(LOG_CRIT, "%s (%d more since the last message)", buf,
	    DnsRefuseLogs[r].skipped);
	DnsRefuseLogs[r].last = now;
	DnsRefuseLogs[r].skipped = 0;
    }
}

/*
 * StartResult() - the process that the admin started, once it has forked the
 * daemon: print the error lines that come through the pipe fd (LogCopyFd of the
 * daemon) and exit.  The status is 0 when a 0 byte comes: the daemon has read
 * dreader.access and is listening for drcmd.  EOF without that byte means it
 * has ended: 1.
 */
static void
StartResult(int fd)
{
    char buf[1024];
    int printed = 0;
    int n;

    while ((n = read(fd, buf, sizeof(buf))) != 0) {
	if (n < 0) {
	    if (errno == EINTR)
		continue;
	    break;
	}
	if (buf[n - 1] == 0) {
	    fwrite(buf, 1, n - 1, stderr);
	    exit(0);
	}
	fwrite(buf, 1, n, stderr);
	printed = 1;
    }
    if (!printed)
	fprintf(stderr, "dreaderd: not started, see the log\n");
    exit(1);
}

/*
 * Milliseconds on a clock that does not jump with the time of day.
 */
double
MonoMs(void)
{
#ifdef CLOCK_MONOTONIC
    struct timespec ts;

    if (clock_gettime(CLOCK_MONOTONIC, &ts) == 0)
	return(ts.tv_sec * 1000.0 + ts.tv_nsec / 1000000.0);
#endif
    return(time(NULL) * 1000.0);
}

static int
HandbackSpareOpen(void)
{
    if (HandbackSpareFd < 0) {
	HandbackSpareFd = open("/dev/null", O_RDONLY);
	if (HandbackSpareFd >= 0)
	    fcntl(HandbackSpareFd, F_SETFD, FD_CLOEXEC);
    }
    return(HandbackSpareFd >= 0);
}

static void
HandbackSpareMask(ForkDesc *desc)
{
    FD_CLR(desc->d_Fd, HandbackMaskFds);
}

/*
 * Descriptor limits, at startup: raise the soft RLIMIT_NOFILE up to the
 * hard limit, but not past FD_SETSIZE (the readers select() on their
 * clients).  The limit used is the smaller of MAXFDS and RLIMIT_NOFILE.
 * New connections are queued only below three quarters of it; AUTHINFO
 * logins up to 32 below it (never less than new connections).  A
 * descriptor a reader hands back always has a slot: see HandbackSpareFd.
 */
static void
DnsQInitLimits(void)
{
    struct rlimit rl;
    rlim_t lim = MAXFDS;

    if (getrlimit(RLIMIT_NOFILE, &rl) == 0) {
	if (rl.rlim_cur != RLIM_INFINITY && rl.rlim_cur < (rlim_t)FD_SETSIZE &&
		(rl.rlim_max == RLIM_INFINITY || rl.rlim_cur < rl.rlim_max)) {
	    rlim_t old = rl.rlim_cur;

	    rl.rlim_cur = (rl.rlim_max == RLIM_INFINITY ||
			    rl.rlim_max > (rlim_t)FD_SETSIZE) ?
			    (rlim_t)FD_SETSIZE : rl.rlim_max;
	    if (setrlimit(RLIMIT_NOFILE, &rl) == 0)
		logit(LOG_NOTICE, "raised the descriptor limit from %lu to %lu",
		    (unsigned long)old, (unsigned long)rl.rlim_cur);
	    else
		rl.rlim_cur = old;
	}
	if (rl.rlim_cur != RLIM_INFINITY && rl.rlim_cur < lim)
	    lim = rl.rlim_cur;
    }
    DnsQFdCap = (int)(lim * 3 / 4);
    DnsQAuthFdCap = (int)lim - 32;
    if (DnsQAuthFdCap < DnsQFdCap)
	DnsQAuthFdCap = DnsQFdCap;
}

/*
 * Worker time of requests that need lookups and of requests that do not
 * (a DNS cache hit, AUTHINFO with its connection's result): the larger of
 * a moving average and the median of the last three samples, so a step
 * up shows after two samples while a single slow one does not.  The
 * estimate never goes below DNSQ_FLOOR_LOOKUP / DNSQ_FLOOR_KNOWN ms, so a
 * burst right after startup or after only cache hits is not taken whole.
 */
#define DNSQ_FLOOR_LOOKUP	50.0
#define DNSQ_FLOOR_KNOWN	5.0

typedef struct DnsTime {
    double dt_Avg;
    double dt_Last[3];
    int dt_N;
} DnsTime;

static DnsTime DnsTimeLookup;
static DnsTime DnsTimeKnown;
static int DnsEstChanged;	/* a new sample: recheck the queue */

static void
DnsSample(int known, double ms)
{
    DnsTime *dt = known ? &DnsTimeKnown : &DnsTimeLookup;

    if (ms < 0)
	ms = 0;
    dt->dt_Avg = (dt->dt_N == 0) ? ms : dt->dt_Avg + (ms - dt->dt_Avg) / 8;
    dt->dt_Last[dt->dt_N % 3] = ms;
    ++dt->dt_N;
    if (dt->dt_N >= 1000000)
	dt->dt_N = 3 + dt->dt_N % 3;	/* keep the slot order */
    DnsEstChanged = 1;
}

static double
DnsTimeEst(const DnsTime *dt, double floor)
{
    const double *l = dt->dt_Last;
    double m = dt->dt_Avg;
    double med;

    if (dt->dt_N >= 3) {
	med = (l[0] > l[1]) ?
	    ((l[1] > l[2]) ? l[1] : (l[0] > l[2]) ? l[2] : l[0]) :
	    ((l[0] > l[2]) ? l[0] : (l[1] > l[2]) ? l[2] : l[1]);
    } else {
	med = (dt->dt_N == 2 && l[1] > l[0]) ? l[1] : l[0];
    }
    if (med > m)
	m = med;
    return((m > floor) ? m : floor);
}

/*
 * The youngest request a worker is busy with: when even that one is older
 * than the average, the workers have slowed down and the average lags.  When
 * lookups have all their workers, only the youngest lookup counts.
 */
static double DnsYoungest[2];	/* send time in ms, 0 = none; [1]: known */

static void
DnsYoungestScan(ForkDesc *desc)
{
    double *y = &DnsYoungest[desc->d_SendKnown != 0];

    if (desc->d_Count > 0 && !desc->d_Dead && desc->d_SendMs > *y)
	*y = desc->d_SendMs;
}

/*
 * Lookups get all workers but one: they can be slow, and logins and clients
 * with a known name need a worker too.
 */
static int
DnsLookupMax(void)
{
    return((NumDnsForks > 1) ? NumDnsForks - 1 : 1);
}

static int DnsLookups;		/* workers busy with a lookup */

static void
DnsLookupScan(ForkDesc *desc)
{
    DnsLookups += (desc->d_Count > 0 && !desc->d_SendKnown);
}

static int
DnsLookupFree(void)
{
    DnsLookups = 0;
    ScanThreads(THREAD_DNS, DnsLookupScan);
    return(DnsLookups < DnsLookupMax());
}

/* no lookup needed: the result of its connection, or the DNS cache */
static int
DnsKnown(const DnsRes *res, const void *sa)
{
    return(DnsConnKnown(res, sa) || DnsCacheHas(sa));
}

/* the time per request, over the workers that take such requests now */
static void
DnsReqMs(double now, double *lookup, double *known)
{
    double y;

    *lookup = DnsTimeEst(&DnsTimeLookup, DNSQ_FLOOR_LOOKUP);
    *known = DnsTimeEst(&DnsTimeKnown, DNSQ_FLOOR_KNOWN);
    DnsYoungest[0] = DnsYoungest[1] = 0;
    ScanThreads(THREAD_DNS, DnsYoungestScan);
    y = DnsYoungest[0];
    if (DnsLookupFree() && DnsYoungest[1] > y)
	y = DnsYoungest[1];
    if (y > 0 && now - y > *lookup)
	*lookup = now - y;
    *lookup /= DnsLookupMax();
    if (DnsLookups < NumDnsForks)
	*known /= NumDnsForks - DnsLookups;
}

/* time for the requests in a queue, see DnsReqMs() */
static double
DnsQWork(const DnsQList *ql, double lookup, double known)
{
    return(ql->ql_Known * known + (ql->ql_Len - ql->ql_Known) * lookup);
}

/*
 * May a new connection (or the first lookup of a proxied client) wait
 * for a worker?  Not when the queue is at readerdnsqueue, its descriptor
 * is above the cap, or the expected wait is beyond half of readerdnswait:
 * the work queued ahead of it and its own over the workers, or the age of
 * the oldest one waiting.  With 2 workers or more, one with a known name
 * passes the lookups in the queue: they count neither for its limit nor for
 * its wait.  Never more than twice readerdnsqueue wait.  Returns 0 or the
 * DQR_ reason.
 */
static int
DnsQAdmit(int fd, int known)
{
    double now = MonoMs();
    double lookup;
    double kms;
    double est;
    int pass = (known && NumDnsForks > 1);
    DnsQ *dq;

    if (NumDnsForks <= 0)
	return(DQR_NOWORKER);
    if (fd >= DnsQFdCap)
	return(DQR_FDS);
    /* A change of kind cannot make room at the total limit. */
    if (DnsQNew.ql_Len >= 2 * DOpts.ReaderDnsQueue)
	return(DQR_FULL);
    /*
     * Dispatch may have stopped before reaching an expired entry.
     * Refresh for both the count and the age of the first known client.
     * A younger head means nobody can be too old.
     */
    if (pass && (DnsQNew.ql_Known >= DOpts.ReaderDnsQueue ||
	    (DnsQNew.ql_Head != NULL && now - DnsQNew.ql_Head->dq_When >
		DOpts.ReaderDnsWait * 500.0))) {
	for (dq = DnsQNew.ql_Head; dq != NULL; dq = dq->dq_Next)
	    DnsQRefresh(&DnsQNew, dq);
    }
    if ((pass ? DnsQNew.ql_Known : DnsQNew.ql_Len) >= DOpts.ReaderDnsQueue)
	return(DQR_FULL);
    DnsReqMs(now, &lookup, &kms);
    if (pass)
	lookup = 0;
    est = DnsQWork(&DnsQAuth, lookup, kms) + DnsQWork(&DnsQNew, lookup, kms) +
	    (known ? kms : lookup);
    for (dq = DnsQNew.ql_Head; pass && dq != NULL && !dq->dq_Known; dq = dq->dq_Next)
	;
    if (dq != NULL && now - dq->dq_When > est)
	est = now - dq->dq_When;
    /* half the limit: the estimate lags when the workers slow down */
    if (est > DOpts.ReaderDnsWait * 500.0)
	return(DQR_WAIT);
    return(0);
}

#ifdef INET6
static int
DnsQAdd(DnsQList *ql, int fd, struct sockaddr_storage *rsin, DnsRes *dres, int known)
#else
static int
DnsQAdd(DnsQList *ql, int fd, struct sockaddr_in *rsin, DnsRes *dres, int known)
#endif
{
    DnsQ *dq;

    if ((dq = malloc(sizeof(*dq))) == NULL)
	return(0);
    dq->dq_Next = NULL;
    dq->dq_Fd = fd;
    bcopy(rsin, &dq->dq_RSin, sizeof(dq->dq_RSin));
    dq->dq_HasRes = (dres != NULL);
    if (dres != NULL)
	dq->dq_Res = *dres;
    dq->dq_When = MonoMs();
    dq->dq_Known = known;
    dq->dq_Sent = 0;
    *ql->ql_Tail = dq;
    ql->ql_Tail = &dq->dq_Next;
    ++ql->ql_Len;
    ql->ql_Known += known;
    return(1);
}

/*
 * Refusals of new connections per 100 ms: past DNSQ_REFUSE_BUDGET the
 * listener pauses until the tick ends, so a reconnect storm costs little
 * CPU and its clients wait at most 100 ms in the backlog for their 400.
 */
#define DNSQ_REFUSE_BUDGET	200
static void
DnsRefuseNew(int fd, int r)
{
    static double tick;
    static int count;
    double now = MonoMs();

    DnsRefuseLog(r);
    DnsTooBusy(fd);
    if (now - tick >= 100) {
	tick = now;
	count = 0;
    }
    if (++count >= DNSQ_REFUSE_BUDGET && ListenPauseUntil < tick + 100)
	ListenPauseUntil = tick + 100;
}

/*
 * Send a new connection or an AUTHINFO login to a DNS worker; when all are
 * busy, queue it (D-51) or refuse it.
 */
#ifdef INET6
void
SendDns(int fd, struct sockaddr_storage *rsin, DnsRes *dres)
#else
void
SendDns(int fd, struct sockaddr_in *rsin, DnsRes *dres)
#endif
{
    int known;
    int lookups;
    int r;

    ++ConnectCount;

    if (DnsQFdCap == 0)
	DnsQInitLimits();

    /*
     * Session-exit accounting is never queued (see below), so it doesn't wait
     * behind the queue either.
     */
    if (dres != NULL && dres->dr_ResultFlags == DR_SESSEXIT_RPT) {
	if (TrySendDns(fd, rsin, dres))
	    return;
	/*
	 * Only the end-of-session accounting of a finished session: the
	 * client already got its 205.  Never write to it; the caller
	 * closes the descriptor.
	 */
	logit(LOG_INFO, "No spare DNS thread - session accounting for %s skipped",
	    NetAddrToSt(0, (struct sockaddr *)rsin, 1, 1, 1));
	++FailCount;
	return;
    }

    known = DnsKnown(dres, rsin);
    lookups = DnsLookupFree();

    /*
     * An AUTHINFO login of a greeted client waits only behind other
     * AUTHINFO logins, never behind new connections.  There is at most
     * one per connection, so the queue needs no length limit, only
     * descriptor headroom.
     */
    if (dres != NULL && dres->dr_AuthUser[0] &&
	    !((dres->dr_Flags & DF_ISPROXIED) &&
	      (dres->dr_Lookup & DL_MASK) == DL_NONE)) {
	if ((lookups ? DnsQAuth.ql_Head == NULL :
			known && DnsQAuth.ql_Known == 0) &&
		TrySendDns(fd, rsin, dres))
	    return;
	if (known)
	    known = DnsKnown(dres, rsin);
	if (fd >= DnsQAuthFdCap) {
	    DnsRefuseLog(DQR_FDS);
	    DnsTooBusy(fd);
	} else if (!DnsQAdd(&DnsQAuth, fd, rsin, dres, known)) {
	    DnsRefuseLog(DQR_FULL);
	    DnsTooBusy(fd);
	}
	return;
    }

    /*
     * A new connection, or the first lookup of a proxied client's real
     * address (PROXY or "proxied", no AUTHINFO yet): admission and the
     * new-connection queue.
     */
    if ((lookups ? DnsQAuth.ql_Head == NULL && DnsQNew.ql_Head == NULL :
		    known && DnsQAuth.ql_Known + DnsQNew.ql_Known == 0) &&
	    TrySendDns(fd, rsin, dres))
	return;
    /* TrySendDns() can have found that the cached name expired. */
    if (known)
	known = DnsKnown(dres, rsin);
    if ((r = DnsQAdmit(fd, known)) != 0)
	DnsRefuseNew(fd, r);
    else if (!DnsQAdd(&DnsQNew, fd, rsin, dres, known))
	DnsRefuseNew(fd, DQR_FULL);
}

/*
 * Called every pass of the main loop: drop queued clients that went away or
 * waited too long, refuse the ones that can no longer make it in time, and
 * hand the oldest ones to free workers, AUTHINFO logins first.
 */
static void
DnsQRemove(DnsQList *ql, DnsQ **pdq)
{
    DnsQ *dq = *pdq;

    if ((*pdq = dq->dq_Next) == NULL)
	ql->ql_Tail = pdq;
    --ql->ql_Len;
    ql->ql_Known -= dq->dq_Known;
    free(dq);
}

/*
 * The name of a client that waits can come into the DNS cache or leave it.
 */
static void
DnsQRefresh(DnsQList *ql, DnsQ *dq)
{
    int known = DnsKnown(dq->dq_HasRes ? &dq->dq_Res : NULL, &dq->dq_RSin);

    ql->ql_Known += known - dq->dq_Known;
    dq->dq_Known = known;
}

static void
DnsQExpire(DnsQList *ql, double now)
{
    DnsQ *dq;

    while ((dq = ql->ql_Head) != NULL &&
	    (Exiting || now - dq->dq_When >= DOpts.ReaderDnsWait * 1000.0)) {
	DnsRefuseLog(DQR_EXPIRED);
	DnsTooBusy(dq->dq_Fd);
	DnsQRemove(ql, &ql->ql_Head);
    }
}

/*
 * After a new worker time sample: a queued new connection that would get
 * its worker only after readerdnswait gets its 400 now.
 */
static void
DnsQTrim(double now)
{
    double lookup;
    double kms;
    double work;
    double kwork;	/* of those with a known name: they wait for no other */
    DnsQ **pdq;
    DnsQ *dq;

    if (NumDnsForks <= 0)
	return;
    DnsReqMs(now, &lookup, &kms);
    for (dq = DnsQAuth.ql_Head; dq != NULL; dq = dq->dq_Next)
	DnsQRefresh(&DnsQAuth, dq);
    work = DnsQWork(&DnsQAuth, lookup, kms);
    kwork = DnsQWork(&DnsQAuth, 0, kms);
    for (pdq = &DnsQNew.ql_Head; (dq = *pdq) != NULL; ) {
	double ms;

	DnsQRefresh(&DnsQNew, dq);
	ms = dq->dq_Known ? kms : lookup;
	if (now - dq->dq_When +
		((dq->dq_Known && NumDnsForks > 1) ? kwork : work) + ms >
		DOpts.ReaderDnsWait * 1000.0) {
	    DnsRefuseLog(DQR_WAIT);
	    DnsTooBusy(dq->dq_Fd);
	    DnsQRemove(&DnsQNew, pdq);
	} else {
	    work += ms;
	    if (dq->dq_Known)
		kwork += ms;
	    pdq = &dq->dq_Next;
	}
    }
}

/*
 * Hand queued requests to free workers.  Returns 0 when TrySendDns() did not
 * take one: mostly there is no free worker.
 * Requests that must leave the last worker free (DnsLookupFree()) keep their
 * place and do not hold up the others.
 */
static int
DnsQDispatch(DnsQList *ql)
{
    DnsQ **pdq = &ql->ql_Head;
    DnsQ *dq;
    int lookups = 1;

    while ((dq = *pdq) != NULL) {
	int hold;
	char c;

	if (ql == &SlotQ && !SlotForNew())
	    return(1);		/* there may be a worker, but no slot */
	DnsQRefresh(ql, dq);
	if (!dq->dq_Known && lookups)
	    lookups = DnsLookupFree();
	hold = (!dq->dq_Known && !lookups);
	if (hold && pdq != &ql->ql_Head) {
	    pdq = &dq->dq_Next;
	    continue;
	}
	if (recv(dq->dq_Fd, &c, 1, MSG_PEEK | MSG_DONTWAIT) == 0) {
	    /* the client closed while waiting */
	    close(dq->dq_Fd);
	    DnsQRemove(ql, pdq);
	} else if (hold) {
	    pdq = &dq->dq_Next;
	} else if (TrySendDns(dq->dq_Fd, (void *)&dq->dq_RSin,
				dq->dq_HasRes ? &dq->dq_Res : NULL)) {
	    DnsQRemove(ql, pdq);
	} else {
	    return(0);		/* keep the order */
	}
    }
    return(1);
}

/*
 * Does the client that waits in dq count for the same maxconnperhost as the
 * one that desc and dres are about?  As for the sessions: the same address
 * at the same virtual server.
 */
static int
SlotQSameHost(const DnsQ *dq, const ForkDesc *desc, const DnsRes *dres)
{
    return(DnsCacheSameAddr((const struct sockaddr *)&dq->dq_RSin,
			    (const struct sockaddr *)&desc->d_SaveRSin) &&
	    strcmp(dq->dq_Res.dr_VServer, dres->dr_VServerDef->vs_Name) == 0);
}

/*
 * Make room in SlotQ for one more reader (one of the same host as desc and
 * dres are about, if dres is not NULL): give up the oldest client that has
 * sent something and then closed its connection.  As long as there is room it
 * keeps its place, because it may only have shut down its sending side and
 * still wait for the answers.
 *
 * What it sent is unread, so only poll() with POLLRDHUP tells the close, on
 * Linux and FreeBSD.  illumos has the flag, but reports it only once
 * everything is read, and other systems do not have it: there only a reset is
 * seen, and a client that has sent something counts as closed after
 * SLOTQ_SENT_MS.
 */
#if defined(POLLRDHUP) && !defined(__sun)
#define SLOTQ_CLOSED	POLLRDHUP
#define SLOTQ_SENT_MS	0	/* no need to guess */
#else
#define SLOTQ_CLOSED	0	/* POLLHUP and POLLERR need no request */
#define SLOTQ_SENT_MS	(60 * 1000)
#endif

static int
SlotQMakeRoom(const ForkDesc *desc, const DnsRes *dres)
{
    DnsQ **pdq;
    DnsQ *dq;

    for (pdq = &SlotQ.ql_Head; (dq = *pdq) != NULL; pdq = &dq->dq_Next) {
	struct pollfd pfd;

	if (!dq->dq_Sent || (dres != NULL && !SlotQSameHost(dq, desc, dres)))
	    continue;
	pfd.fd = dq->dq_Fd;
	pfd.events = SLOTQ_CLOSED;
	pfd.revents = 0;
	if (poll(&pfd, 1, 0) > 0 || (SLOTQ_SENT_MS != 0 &&
		MonoMs() - dq->dq_When >= SLOTQ_SENT_MS)) {
	    DnsTooBusy(dq->dq_Fd);
	    ++SlotRefused;
	    DnsQRemove(&SlotQ, pdq);
	    return(1);
	}
    }
    return(0);
}

/*
 * Let a reader for whom there is no slot wait for one.  When there is one,
 * DnsQueueRun() gives the client to a DNS worker again, as dreader.access may
 * have changed by then; the names found now are kept.
 *
 * Returns 0 if it may not wait: descriptors run short, readerdnsqueue readers
 * wait already, or as many of its host as its maxconnperhost allows sessions
 * (a proxy's address stands for many clients and has no such limit).  At one
 * of the last two limits it may take the place of another client, see
 * SlotQMakeRoom().  Over a limit (it was lowered) that would not be enough.
 */
static int
SlotQAdd(ForkDesc *desc, const DnsRes *dres)
{
    DnsQ **last;
    DnsQ **pdq;
    DnsQ *dq;
    DnsRes res;
    int hlimit = dres->dr_ReaderDef->rd_MaxConnPerHost;
    int n = 0;

    if (dres->dr_Flags & (DF_USEPROXIED|DF_HAPROXY))
	hlimit = 0;
    else if (hlimit < 0)
	hlimit = READER_MAXCONNPERHOST;
    for (dq = SlotQ.ql_Head; dq != NULL; dq = dq->dq_Next)
	n += SlotQSameHost(dq, desc, dres);
    if (desc->d_FdPend >= DnsQFdCap || DOpts.ReaderDnsQueue == 0 ||
	    SlotQ.ql_Len > DOpts.ReaderDnsQueue || (hlimit && n > hlimit))
	return(0);
    if (hlimit && n == hlimit) {
	if (!SlotQMakeRoom(desc, dres))
	    return(0);
    } else if (SlotQ.ql_Len == DOpts.ReaderDnsQueue) {
	if (!SlotQMakeRoom(NULL, NULL))
	    return(0);
    }
    bzero(&res, sizeof(res));
    res.dr_Lookup = dres->dr_Lookup;
    memcpy(res.dr_RevHost, dres->dr_RevHost, sizeof(res.dr_RevHost));
    res.dr_LookupAddr = dres->dr_LookupAddr;
    snprintf(res.dr_VServer, sizeof(res.dr_VServer), "%s",
	dres->dr_VServerDef->vs_Name);
    last = SlotQ.ql_Tail;
    if (!DnsQAdd(&SlotQ, desc->d_FdPend, (void *)&desc->d_SaveRSin, &res,
			(res.dr_Lookup & DL_MASK) != DL_NONE))
	return(0);

    /*
     * Its place is that of the time at which it was sent to a DNS worker, also
     * when its lookup took longer than those of clients sent later.
     */
    dq = *last;
    dq->dq_When = desc->d_SendMs;
    pdq = &SlotQ.ql_Head;
    while (*pdq != dq && (*pdq)->dq_When <= dq->dq_When)
	pdq = &(*pdq)->dq_Next;
    if (*pdq != dq) {
	*last = NULL;
	SlotQ.ql_Tail = last;
	dq->dq_Next = *pdq;
	*pdq = dq;
    }
    return(1);
}

/*
 * select() watches the clients in SlotQ too, so that one that goes away
 * leaves the queue at once.  One that has sent something is not watched any
 * more: what it sent stays unread, so select() would return for it every
 * time.  See SlotQMakeRoom().  Returns the first argument for select().
 */
static int
SlotQWatch(fd_set *rfds)
{
    const DnsQ *dq;
    int n = MaxFds;

    for (dq = SlotQ.ql_Head; dq != NULL; dq = dq->dq_Next) {
	if (dq->dq_Sent)
	    continue;
	FD_SET(dq->dq_Fd, rfds);
	if (n <= dq->dq_Fd)
	    n = dq->dq_Fd + 1;
    }
    return(n);
}

static void
SlotQGone(fd_set *rfds)
{
    DnsQ **pdq = &SlotQ.ql_Head;
    DnsQ *dq;

    while ((dq = *pdq) != NULL) {
	if (!dq->dq_Sent && FD_ISSET(dq->dq_Fd, rfds)) {
	    char c;
	    int n = recv(dq->dq_Fd, &c, 1, MSG_PEEK | MSG_DONTWAIT);

	    FD_CLR(dq->dq_Fd, rfds);
	    if (n == 0 || (n < 0 && errno != EINTR && errno != EAGAIN &&
			    errno != EWOULDBLOCK)) {
		close(dq->dq_Fd);
		DnsQRemove(&SlotQ, pdq);
		continue;
	    }
	    dq->dq_Sent = (n > 0);
	}
	pdq = &dq->dq_Next;
    }
}

/*
 * When dreaderd exits or is paused (drcmd pause), all clients in SlotQ get a
 * 400, as a new one does.
 *
 * Log once that there are free slots again: when none was missing for 10
 * seconds, so a server that is just about full does not fill its log.
 */
static void
SlotQTick(double now)
{
    static double missing;	/* MonoMs(): no slot was free then */
    DnsQ *dq;

    while ((Exiting || PausedCount) && (dq = SlotQ.ql_Head) != NULL) {
	char errbuf[1024];

	ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
		"400 %s: Server is temporarily unavailable, please try later",
		DOpts.ReaderHostName);
	WriteBestEffort(dq->dq_Fd, errbuf, strlen(errbuf));
	close(dq->dq_Fd);
	++FailCount;
	++SlotRefused;
	DnsQRemove(&SlotQ, &SlotQ.ql_Head);
    }
    if (SlotWaited == 0 && SlotRefused == 0)
	return;
    if (SlotQ.ql_Head != NULL || !ReaderSlotsFree()) {
	missing = now;
    } else if (now - missing >= 10 * 1000) {
	logit(LOG_NOTICE, "reader slots are free again: %d readers had to wait for one, %d got a 400",
	    SlotWaited, SlotRefused);
	SlotWaited = 0;
	SlotRefused = 0;
    }
}

void
DnsQueueRun(void)
{
    double now;

    DnsRefuseFlush();
    if (DnsQAuth.ql_Head == NULL && DnsQNew.ql_Head == NULL &&
	    SlotWaited == 0 && SlotRefused == 0)
	return;
    now = MonoMs();
    DnsQExpire(&DnsQAuth, now);
    DnsQExpire(&DnsQNew, now);
    SlotQTick(now);
    if (DnsQDispatch(&DnsQAuth) && DnsQDispatch(&SlotQ))
	DnsQDispatch(&DnsQNew);
    if (DnsEstChanged && DnsQNew.ql_Head != NULL)
	DnsQTrim(now);
    DnsEstChanged = 0;
}

pid_t
ForkPipe(int *pfd, void (*task)(int fd, const char *id), const char *description, int sockType)
{
    int fds[2] = { 0, 0 };
    pid_t pid;

    *pfd = -1;

    /*
     * NOTE: must use socketpair in order to be able to pass descriptors.
     *
     * The DNS workers exchange fixed-size DnsReq and DnsRes structs.  A
     * SOCK_SEQPACKET pair preserves their message boundaries, so a short
     * write cannot leave a fragment that the worker reads together with
     * the next request.  Fall back to a stream where SEQPACKET is not
     * implemented; the protocol still works there, it just relies on the
     * writer completing every message.
     */

    if (socketpair(PF_UNIX, sockType, IPPROTO_IP, fds) < 0) {
	if (sockType == SOCK_STREAM) {
	    logit(LOG_ERR, "socketpair() call failed");
	    return((pid_t)-1);
	}
	logit(LOG_NOTICE, "socketpair(SOCK_SEQPACKET) failed (%s), using SOCK_STREAM",
		strerror(errno));
	sockType = SOCK_STREAM;
	if (socketpair(PF_UNIX, SOCK_STREAM, IPPROTO_IP, fds) < 0) {
	    logit(LOG_ERR, "socketpair() call failed");
	    return((pid_t)-1);
	}
    }
    /* not for a log program, which the next log line can start */
    (void)fcntl(fds[0], F_SETFD, FD_CLOEXEC);
    (void)fcntl(fds[1], F_SETFD, FD_CLOEXEC);
    if (task == DnsTask && DnsSockType != sockType) {
	DnsSockType = sockType;
	logit(LOG_INFO, "DNS worker IPC uses %s",
		sockType == SOCK_SEQPACKET ? "SOCK_SEQPACKET" : "SOCK_STREAM");
    }
    if (fds[0] >= MAXFDS || fds[1] >= MAXFDS) {
	logit(LOG_ERR, "pipe desc >= MAXFDS: %d/%d/%d", fds[0], fds[1], MAXFDS);
	close(fds[0]);
	close(fds[1]);
	return((pid_t)-1);
    }

    /*
     * Raise the IPC socketpair buffers above FreeBSD's AF_UNIX default (8 KiB
     * up to 14.5, 64 KiB since 15.0) so a readerthreads-sized burst of DnsRes
     * messages does not stall.
     */
    {
	int i;
	int opt;

	for (i = 0; i < 2; ++i) {
	    for (opt = 0; opt < 2; ++opt) {
		int name = (opt == 0) ? SO_SNDBUF : SO_RCVBUF;
		int sz = 256 * 1024;

		if (setsockopt(fds[i], SOL_SOCKET, name, &sz, sizeof(sz)) < 0) {
		    sz = 64 * 1024;
		    (void)setsockopt(fds[i], SOL_SOCKET, name, &sz, sizeof(sz));
		}
	    }
	}
    }

    *pfd = fds[0];

    fflush(stdout);
    fflush(stderr);

    /*
     * Some systems can't deal with syslog through a
     * fork.  A log file or "|prog" stays open here; the child closes its
     * copy and leaves the program alone (0), which belongs to this process:
     * a program stopped at each fork lost the lines it had not read yet.
     */

    closelog();
    pid = fork();
    if (pid == 0) {
	CloseLog(NULL, 0);
	OpenLog(description, (DebugOpt ? LOG_PERROR : 0) | LOG_NDELAY | LOG_PID);
	SysLogDesc = description;
    } else {
	OpenLog(SysLogDesc, (DebugOpt ? LOG_PERROR : 0) | LOG_NDELAY | LOG_PID);
    }

    if (pid == 0) {
	freePool(&DnsResPool);
	stprintf("%s startup", description);
	/* note: DnsResHash not longer valid in children */
	/* note: fds[1] is a normal descriptor, not a non-blocking desc */
	CloseQueuedFds();
	ResetThreads();
	if (HandbackSpareFd >= 0) {
	    close(HandbackSpareFd);
	    HandbackSpareFd = -1;
	}
	close(*pfd);
	task(fds[1], description);
	_exit(1);
    } else if (pid < 0) {
	logit(LOG_ERR, "fork() failed: %s", strerror(errno));
	close(*pfd);
	close(fds[1]);
	*pfd = -1;
    } else if (pid > 0) {
	close(fds[1]);
	if (DebugOpt)
	    printf("forked %s child process %d\n", description, (int)pid);
    }
    return(pid);
}


/*
 * DNS replies arrive over a nonblocking SOCK_STREAM socket.  Preserve
 * partial fixed-size replies between select() wakeups.  Return 0 if more
 * bytes are needed, 1 when a complete response is ready, or -1 on error.
 */
static int
ReadDnsResponse(ForkDesc *desc, DnsRes *dres)
{
    DnsRes *partial = desc->d_DnsRes;

    while (desc->d_DnsRead < sizeof(*partial)) {
	size_t remaining = sizeof(*partial) - desc->d_DnsRead;
	ssize_t n = read(desc->d_Fd, (char *)partial + desc->d_DnsRead,
			 remaining);

	if (n > 0) {
	    desc->d_DnsRead += (size_t)n;
	    continue;
	}
	if (n < 0 && errno == EINTR)
	    continue;
	if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK))
	    return(0);
	if (n == 0)
	    errno = EPIPE;	/* worker closed before completing its reply */
	return(-1);
    }

    memcpy(dres, partial, sizeof(*dres));
    desc->d_DnsRead = 0;
    return(1);
}

/*
 * StartDnsWorkers() - fork DNS workers up to readerdns.
 */
static void
StartDnsWorkers(void)
{
    while (!Exiting && NumDnsForks < DOpts.ReaderDns) {
	pid_t pid;
	int fd;

	if ((pid = ForkPipe(&fd, DnsTask, "reader-dns", SOCK_SEQPACKET)) < 0)
	    break;
	AddThread("dns", fd, pid, THREAD_DNS, -1, 0);
	++NumDnsForks;
    }
}

/*
 * A reader whose stream may hold part of a message, or that cannot be
 * written to: never pick it again (the next message would start in the
 * middle of the last one), hand its queued clients a 400 and kill it.
 * The wait3() handler does the rest.
 */
static void
ReaderBroken(ForkDesc *reader)
{
    ReaderOutDrop(reader);
    reader->d_Dead = 1;
    if (reader->d_Pid > 0)
	kill(reader->d_Pid, SIGQUIT);
}

/*
 * Is a reader slot (readerforks x readerthreads) free for a new client?
 * NumActive counts the connections of the feed-only processes (the header
 * feed) too, but they take no reader's slot: subtract them, counted only
 * when NumActive alone fills the slots.
 *
 * A login or a proxied client that waits for a DNS worker is not in NumActive
 * for that time, but needs its slot again: that one is not free.  Without
 * feed-only processes there is no SlotQ, so accept no more clients than there
 * are slots: then all that wait for a worker count.
 *
 * With readerforks 0 there is no reader slot, only feed-only processes:
 * then it is their slots that count.
 */
static int
ReaderSlotsFree(void)
{
    int slots = NumReaderForks * DOpts.ReaderThreads;
    int queued = DnsQAuth.ql_Len;
    const DnsQ *dq;

    if (DOpts.ReaderForks == 0)
	return(FeedRoom() > 0);
    for (dq = DnsQNew.ql_Head; dq != NULL; dq = dq->dq_Next)
	queued += (dq->dq_HasRes || DOpts.ReaderFeedForks == 0);
    if (NumActive + queued < slots)
	return(1);
    return(ReaderSlotsUsed() + queued < slots);
}

/*
 * The connections that take a reader slot: NumActive less those of the
 * feed-only processes.  The status lines show this number against
 * MaxConnects (the slots), so both count the same connections.
 */
static int
ReaderSlotsUsed(void)
{
    int used = NumActive;
    int i;

    for (i = 0; i < MaxFds; ++i) {
	ForkDesc *d = FindThread(i, -1);

	if (d != NULL && d->d_Type == THREAD_FEEDER)
	    used -= d->d_Count;
    }
    return(used);
}

/*
 * How many more feeds the feed-only processes can take.  A feed that logs in
 * has handed its connection back and is not in d_Count until a DNS worker has
 * answered, but it keeps its place.
 */
static int
FeedRoom(void)
{
    const DnsQ *dq;
    int room = 0;
    int i;

    for (i = 0; i < MaxFds; ++i) {
	ForkDesc *d = FindThread(i, -1);

	if (d != NULL && d->d_Type == THREAD_FEEDER && !d->d_Dead &&
		d->d_Count < DOpts.ReaderThreads)
	    room += DOpts.ReaderThreads - d->d_Count;
	else if (d != NULL && d->d_Type == THREAD_DNS && d->d_Count > 0)
	    room -= d->d_FeedLogin;
    }
    for (dq = DnsQAuth.ql_Head; dq != NULL; dq = dq->dq_Next)
	room -= (dq->dq_Res.dr_Flags & DF_FEEDONLY) != 0;
    for (dq = DnsQNew.ql_Head; dq != NULL; dq = dq->dq_Next)
	room -= dq->dq_HasRes && (dq->dq_Res.dr_Flags & DF_FEEDONLY) != 0;
    return(room);
}

/*
 * No reader slot is free: accept clients all the same, because a feed may be
 * among them and a feed-only process has room for it?  Only while no client
 * waits for a DNS worker, and only until half of the workers (rounded up) are
 * busy: the others stay in the listen backlog, and logins find a worker.  With
 * readerdns 1 that is the only worker, and a login waits for the lookup.
 */
static int
FeedMayConnect(void)
{
    return(NumPending * 2 < NumDnsForks && DnsQAuth.ql_Head == NULL &&
	    DnsQNew.ql_Head == NULL && FeedRoom() > 0);
}

/*
 * Is there a reader slot for a client that has none?  Without feed-only
 * processes nobody is accepted while the slots are taken, and without reader
 * processes a reader gets a 400: no client waits in SlotQ then.
 */
static int
SlotForNew(void)
{
    return(DOpts.ReaderFeedForks == 0 || DOpts.ReaderForks == 0 ||
	    ReaderSlotsFree());
}

/*
 * The picked reader has a queue (its socket is full): prefer the least
 * used reader without one, else keep to the least used of all.
 */
static ForkDesc *
PickReader(int type)
{
    ForkDesc *best = NULL;
    ForkDesc *any = NULL;
    int i;

    for (i = 0; i < MaxFds; ++i) {
	ForkDesc *d = FindThread(i, -1);

	if (d == NULL || d->d_Type != type || d->d_Dead ||
		d->d_Count >= DOpts.ReaderThreads)
	    continue;
	if (any == NULL || d->d_Count < any->d_Count)
	    any = d;
	if (d->d_OutQ == NULL && (best == NULL || d->d_Count < best->d_Count))
	    best = d;
    }
    return((best != NULL) ? best : any);
}

/*
 * The reader's socket gave ENOBUFS: that is not "full", select() may well
 * say it is writable, so retry from the main loop's tick after a pause.
 */
static void
ReaderOutPause(ForkDesc *reader)
{
    if (reader->d_OutRetryMs == 0)
	++ReaderOutBackoff;
    reader->d_OutRetryMs = MonoMs() + READEROUT_BACKOFF_MS;
    FD_CLR(reader->d_Fd, &ReaderOutFds);
}

/*
 * Pass a client to a reader without waiting for room.  Returns 1 when it
 * went at once (the caller closes fd), 0 when it is queued (fd is the
 * queue's now), or -1 when it could not be passed (errno set, the caller
 * keeps fd; ENOMEM and ETOOMANYREFS: nothing was sent).
 */
static int
ReaderOutSend(ForkDesc *reader, int fd, DnsRes *dres)
{
    ReaderOut *ro;
    size_t off = 0;
    int nobufs = 0;

    if (reader->d_OutQ == NULL) {
	int r = SendMsgPart(reader->d_Fd, fd, dres, &off);

	if (r != 0)
	    return(r);
	nobufs = (errno == ENOBUFS);
    }
    if ((ro = malloc(sizeof(*ro))) == NULL) {
	if (off != 0) {
	    /* the reader has part of a message: it cannot be used any more */
	    logit(LOG_CRIT, "out of memory queueing for reader pid %d, killing it",
		(int)reader->d_Pid);
	    ReaderBroken(reader);
	    errno = EIO;
	} else {
	    errno = ENOMEM;
	}
	return(-1);
    }
    ro->ro_Next = NULL;
    ro->ro_Fd = fd;
    ro->ro_Off = off;
    ro->ro_When = MonoMs();
    ro->ro_Res = *dres;
    if (reader->d_OutQ == NULL)
	reader->d_OutTail = &reader->d_OutQ;
    *reader->d_OutTail = ro;
    reader->d_OutTail = &ro->ro_Next;
    ++ReaderOutLen;
    if (nobufs)
	ReaderOutPause(reader);
    else if (reader->d_OutRetryMs == 0)
	FD_SET(reader->d_Fd, &ReaderOutFds);
    return(0);
}

static void
ReaderOutPop(ForkDesc *reader, ReaderOut **pro)
{
    ReaderOut *ro = *pro;

    if ((*pro = ro->ro_Next) == NULL)
	reader->d_OutTail = pro;
    --ReaderOutLen;
    free(ro);
}

/*
 * The reader's socketpair has room again: send what is queued, in order.
 */
static void
ReaderOutFlush(ForkDesc *reader)
{
    ReaderOut *ro;

    while ((ro = reader->d_OutQ) != NULL) {
	int r = SendMsgPart(reader->d_Fd, ro->ro_Fd, &ro->ro_Res, &ro->ro_Off);

	if (r == 0) {
	    if (errno == ENOBUFS)
		ReaderOutPause(reader);
	    return;
	}
	if (r < 0) {
#ifdef ETOOMANYREFS
	    if (errno == ETOOMANYREFS && ro->ro_Off == 0) {
		/* too many descriptors in flight: nothing was sent */
		DnsRefuseLog(DQR_INFLIGHT);
		DnsTooBusy(ro->ro_Fd);
		--NumActive;
		--reader->d_Count;
		deleteDnsResHash(&ro->ro_Res, reader);
		ReaderOutPop(reader, &reader->d_OutQ);
		continue;
	    }
#endif
	    logit(LOG_ERR,
		"connect: error passing file descriptor: %s, killing reader pid %d",
		strerror(errno), (int)reader->d_Pid);
	    ReaderBroken(reader);
	    return;
	}
	close(ro->ro_Fd);
	ReaderOutPop(reader, &reader->d_OutQ);
    }
    FD_CLR(reader->d_Fd, &ReaderOutFds);
}

/*
 * Every pass of the main loop while clients are queued: end an ENOBUFS
 * pause, and refuse the clients that waited readerdnswait for a reader
 * that does not read.  The head may be sent in part; it stays.
 */
static void
ReaderOutTick(ForkDesc *reader)
{
    double now;
    ReaderOut **pro;
    ReaderOut *ro;

    if (reader->d_OutQ == NULL && reader->d_OutRetryMs == 0)
	return;
    now = MonoMs();
    if (reader->d_OutRetryMs != 0 && now >= reader->d_OutRetryMs) {
	reader->d_OutRetryMs = 0;
	--ReaderOutBackoff;
	if (reader->d_OutQ != NULL && reader->d_Fd >= 0)
	    FD_SET(reader->d_Fd, &ReaderOutFds);
    }
    for (pro = &reader->d_OutQ; (ro = *pro) != NULL; ) {
	if (ro->ro_Off == 0 &&
		now - ro->ro_When >= DOpts.ReaderDnsWait * 1000.0) {
	    DnsRefuseLog(DQR_READER);
	    DnsTooBusy(ro->ro_Fd);
	    --NumActive;
	    --reader->d_Count;
	    deleteDnsResHash(&ro->ro_Res, reader);
	    ReaderOutPop(reader, pro);
	} else {
	    pro = &ro->ro_Next;
	}
    }
    if (reader->d_OutQ == NULL && reader->d_Fd >= 0)
	FD_CLR(reader->d_Fd, &ReaderOutFds);
}

/*
 * The reader is gone (or broken): tell the queued clients and close them.
 * Their count stays in d_Count; the wait3() handler subtracts it.
 */
static void
ReaderOutDrop(ForkDesc *reader)
{
    while (reader->d_OutQ != NULL) {
	char errbuf[1024];

	ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
	    "400 %s: Server error, fd pass failed",
	    DOpts.ReaderHostName);
	WriteBestEffort(reader->d_OutQ->ro_Fd, errbuf, strlen(errbuf));
	close(reader->d_OutQ->ro_Fd);
	++FailCount;
	ReaderOutPop(reader, &reader->d_OutQ);
    }
    if (reader->d_OutRetryMs != 0) {
	reader->d_OutRetryMs = 0;
	--ReaderOutBackoff;
    }
    if (reader->d_Fd >= 0)
	FD_CLR(reader->d_Fd, &ReaderOutFds);
}

/*
 * In a new child of the main process: close the client descriptors the
 * main process holds for later (queued for a reader, a DNS worker or a
 * reader slot, or waiting for a delayed close).  A copy left open in the
 * child would keep the connection open after the reader and the main process
 * closed theirs.
 */
static void
CloseQueuedFds(void)
{
    PendingClose *pc;
    DnsQ *dq;
    int i;

    for (i = 0; i < MaxFds; ++i) {
	ForkDesc *d = FindThread(i, -1);
	ReaderOut *ro;

	if (d != NULL)
	    for (ro = d->d_OutQ; ro != NULL; ro = ro->ro_Next)
		close(ro->ro_Fd);
    }
    for (dq = DnsQAuth.ql_Head; dq != NULL; dq = dq->dq_Next)
	close(dq->dq_Fd);
    for (dq = DnsQNew.ql_Head; dq != NULL; dq = dq->dq_Next)
	close(dq->dq_Fd);
    for (dq = SlotQ.ql_Head; dq != NULL; dq = dq->dq_Next)
	close(dq->dq_Fd);
    for (pc = NeedClosing; pc != NULL; pc = pc->next)
	if (pc->fd >= 0)
	    close(pc->fd);
}

void
HandleDnsThread(ForkDesc *desc)
{
    DnsRes dres;
    ForkDesc *reader = NULL;
    static int RandCounter = 0;
    const char *error1 = NULL;
    const char *error2 = NULL;
    const char *vsname = "-";	/* only known once SetAuthDetails() ran */
    char errbuf[1024], *p;
    int noslot = 0;		/* a new client, and there is no reader slot */
    int logged = 0;		/* its refusal is logged already */
    int r;
#ifdef READER_BAN_LISTS
    int bantime;
#endif
    char tmpaddr[NI_MAXHOST];

    r = ReadDnsResponse(desc, &dres);
    if (r == 0)
	return;
    if (r < 0) {
	int err = errno;

	/* A worker that closes between replies (e.g. killed at shutdown)
	 * is routine; an unexpected death is reported by wait3() as "Lost
	 * dns resolver".  Keep LOG_CRIT for partial replies and errors.
	 */
	logit((desc->d_DnsRead == 0 && err == EPIPE) ? LOG_INFO : LOG_CRIT,
		"DNS subprocess %d response failed after %lu/%lu bytes: %s",
		(int)desc->d_Pid, (unsigned long)desc->d_DnsRead,
		(unsigned long)sizeof(dres), strerror(err));
	FD_CLR(desc->d_Fd, &SFds);	/* avoid select() spinning on EOF */
	if (desc->d_Pid > 0)
	    kill(desc->d_Pid, SIGKILL);
	/* Never hand this worker another client.  Leave d_Count, the
	 * counters and the pending descriptor to the wait3() handler,
	 * which closes d_FdPend and subtracts d_Count when it reaps it.
	 */
	desc->d_Dead = 1;
	return;
    }
    --desc->d_Count;
    --NumPending;
    if (desc->d_NoSlot) {
	/* one may be free by now, but the readers that wait go first */
	noslot = (SlotQ.ql_Head != NULL || !SlotForNew());
	++NumActive;
    }

    /* worker time, for DnsQAdmit() */
    DnsSample(desc->d_SendKnown, MonoMs() - desc->d_SendMs);

    if (dres.dr_AuthTimeout) {
	logit(LOG_ERR, "%s authentication from %s timed out after %d seconds, login refused",
		AuthTimeoutName(dres.dr_AuthTimeout),
		NetAddrToSt(0, (struct sockaddr *)&dres.dr_Addr, 1, 0, 0),
		DOpts.ReaderAuthTimeout);
	if (dres.dr_AuthTimeout & DR_AUTHTO_EXIT) {
	    /* the worker exits now: never pick it again, wait3() reaps it */
	    FD_CLR(desc->d_Fd, &SFds);
	    desc->d_Dead = 1;
	}
    }

    if (dres.dr_ResultFlags & DR_SESSEXIT_RPT) {
	/* we don't need the rest of this */
	--NumActive;
	return;
    }

    /* the worker did the lookups: remember the result */
    if ((dres.dr_Lookup & (DL_FRESH | DL_TEMP)) == DL_FRESH)
	DnsCacheStore((struct sockaddr *)&dres.dr_LookupAddr,
			dres.dr_Lookup & DL_MASK, dres.dr_RevHost,
			dres.dr_CacheGen);

    /*
     * A refusal from an authentication backend ("NNN", "NNN text"; see
     * IsAuthRefusal()), never a readerdef name.
     */
    if (IsAuthRefusal(dres.dr_ReaderName)) {
	p = dres.dr_ReaderName;
	if (p[0] == '6' && p[1] == '0' && p[2] == '0') {
	    /* 
	     * Deep six a user via authentication 
	     * Return: 110 600 <time-in-mins> 502 Your connection is rejected
	     * Perpetuating the ugly return code chaining
	     * Requires reader ban lists to actually work,
	     * and actually only tweaks the host banned count.
	     * The fields are separated by white space (AuthFieldSpace()),
	     * a CR or LF ends the answer.  A bare "600" bans nobody; the
	     * client gets the generic refusal line.  The code after the
	     * minutes goes out only if a refusal may have it (an old "500"
	     * becomes 502, see AuthRefusalLine()).
	     */

	    for (p += 3; AuthFieldSpace(*p); p++) {
	    }
	    if (*p && *p != '\r' && *p != '\n') {
#ifdef READER_BAN_LISTS
		bantime = strtol(p, NULL, 10) * 60;
#endif
		for (; *p && !isspace((unsigned char)*p); p++) {
		}
		for (; AuthFieldSpace(*p); p++) {
		}

#ifdef	READER_BAN_LISTS
		if (HostBan.BanCount > 0)
		    IPListAdd(&HostBan.BanList,
			NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 0, 1),
				HostBan.BanCount,
				time(NULL) + bantime,
				HostBan.BanHashSize,
				HostBan.BanLinkSize);
#endif
	    }
	}
	AuthRefusalLine(errbuf, sizeof(errbuf), p,
		    dres.dr_AuthUser[0] && dres.dr_AuthPass[0]);
	error1 = errbuf;
	/* Point error2 at errbuf + 4 to catch the specific error */
	/* error2 = "CustomError"; */
	error2 = errbuf + 4;
    }

    if (error1 == NULL) {
        /*
         * A cache file that cannot be opened is logged by ReadAccessCache()
         * and tried again on the next connection.  Keep the map we have
         * (-1); without one (-2) SetAuthDetails() denies this client.
         * Never exit the main process over it (D-165).
         */
        if ((r = ReadAccessCache()) < 0)
	    logit(LOG_CRIT, "Unable to load access cache, %s",
		    (r == -2) ? "no access map: client refused" : "keeping the old one");
        SetAuthDetails(&dres, dres.dr_ReaderName);
        vsname = dres.dr_VServerDef->vs_Name;
        dres.dr_TimeStart = time(NULL);
	if (r == 1) {
	    int i;

	    /* Keep the interface selection in dr_VServer. A readerdef can
	     * move a live session when the access map changes. Refresh the
	     * pointers before unmapping, keeping the flags from admission.
	     */
	    for (i = 0; i < DRHSIZE; ++i) {
		DnsRes *active;

		for (active = DnsResHash[i]; active; active = active->dr_HNext) {
		    int flags = active->dr_Flags;

		    SetAuthDetails(active, active->dr_ReaderName);
		    active->dr_Flags = flags;
		}
	    }
	    ClearOldAccessMap();
	}

	/*
	 * A name that starts with three digits is a readerdef ("100mbit")
	 * only when this readerdef exists.  Anything else is a backend
	 * answer that is no refusal in the form IsAuthRefusal() knows
	 * ("502-Go away", "502:x", "123abc"): SetAuthDetails() found no
	 * readerdef for it, so refuse the client.
	 */
	if (isdigit((unsigned char)dres.dr_ReaderName[0]) &&
		isdigit((unsigned char)dres.dr_ReaderName[1]) &&
		isdigit((unsigned char)dres.dr_ReaderName[2]) &&
		strcmp(dres.dr_ReaderDef->rd_Name, dres.dr_ReaderName) != 0) {
	    logit(LOG_ERR, "authentication from %s: the answer of the backend starts with three digits and is no readerdef, login refused",
		    NetAddrToSt(0, (struct sockaddr *)&dres.dr_Addr, 1, 0, 0));
	    AuthRefusalLine(errbuf, sizeof(errbuf), "", 0);
	    error1 = errbuf;
	    error2 = errbuf + 4;
        } else if (dres.dr_Code == 0 && dres.dr_AuthUser[0] && dres.dr_AuthPass[0]) {
	    /* AUTHINFO USER/PASS that no access entry accepts (RFC 4643) */
	    snprintf(errbuf, sizeof(errbuf), "481 Authentication failed\r\n");
	    error1 = errbuf;
	    error2 = "AuthFailed";
        } else if (dres.dr_Code == 0) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
		    "502 %s: Access denied to your node",
		    dres.dr_VServerDef->vs_HostName);
	    error1 = errbuf;
	    error2 = "Unauthorized";
        }

        /*
         * The status line only for a client that is let in: a refused one
         * whose readerdef (DEFAULT, for an empty name) asks for the
         * status gets its refusal
         */
        if (error1 == NULL && (dres.dr_Flags & DF_STATUS)) {
            snprintf(errbuf, sizeof(errbuf), "180 %s status: connect=%d failed=%d dns=%d/%d act=%d/%d\r\n", dres.dr_VServerDef->vs_HostName,
		    ConnectCount, FailCount, 
		    NumPending, DOpts.ReaderDns,
		    ReaderSlotsUsed() - noslot, MaxConnects
		    );
	    WriteBestEffort(desc->d_FdPend, errbuf, strlen(errbuf));
	    close(desc->d_FdPend);
	    desc->d_FdPend = -1;
	    --NumActive;
	    deleteDnsResHash(&dres, desc);
	    return;
        }
    }

    /*
     * Pass the descriptor to the correct thread.  A DF_FEED only connection
     * can be passed to a feed-specific thread.
     */

    if (error1 == NULL) {
	if ((dres.dr_Flags & (DF_FEED|DF_READ|DF_POST)) == DF_FEED) {
	    reader = FindLeastUsedThread(THREAD_FEEDER, DOpts.ReaderThreads, 0, &RandCounter, -1, NULL, NULL);
	    if (reader != NULL && reader->d_OutQ != NULL)
		reader = PickReader(THREAD_FEEDER);
	    if (!desc->d_FeedLogin && FeedRoom() <= 0)
		reader = NULL;		/* a feed that logs in keeps it */
	    dres.dr_Flags |= DF_FEEDONLY;
	} else if (noslot) {
	    if (SlotWaited == 0 && SlotRefused == 0)
		logit(LOG_NOTICE, "all %d reader slots are taken",
		    NumReaderForks * DOpts.ReaderThreads);
	    if (SlotQAdd(desc, &dres)) {
		++SlotWaited;
		desc->d_FdPend = -1;
		--NumActive;
		return;
	    }
	    ++SlotRefused;
	    DnsRefuseLog(DQR_SLOT);	/* not one line for each */
	    logged = 1;
	} else {
	    reader = FindLeastUsedThread(THREAD_READER, DOpts.ReaderThreads, 0, &RandCounter, -1, NULL, NULL);
	    if (reader != NULL && reader->d_OutQ != NULL)
		reader = PickReader(THREAD_READER);
	}
	if (reader == NULL) {
	    ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
	        "400 %s: Global connection limit reached, please try later",
	        DOpts.ReaderHostName);
	    error1 = errbuf;
	    error2 = "ServerMaxedOut";
	}
    }

    /*
     * Add DnsRes to hash table
     */
    tmpaddr[0] = '\0';
    if (error1 == NULL) {
	const char *addr = NetAddrToSt(0, (struct sockaddr *)&dres.dr_Addr, 1, 0, 0);
	if (addr != NULL) {
	    snprintf(tmpaddr, sizeof(tmpaddr), "%s", addr);
	} else {
	    snprintf(errbuf, sizeof(errbuf),
		"400 %s: Unable to identify client address\r\n",
		dres.dr_VServerDef->vs_HostName);
	    error1 = errbuf;
	    error2 = "InvalidClientAddress";
	}
    }
    if (error1 == NULL) {
	int hi = shash(tmpaddr) & DRHMASK;
	int hmi;
	DnsRes *dr;
	int gcount = 0;
	int hcount = 0;
	int taxhcount = 0;	/* ratelimittax: all from this address */
	int ucount = 0;
	int icount = 0;
	int vcount = 0;
	int hlimit = dres.dr_ReaderDef->rd_MaxConnPerHost;

	/*
	 * maxconnperhost not set in the readerdef: READER_MAXCONNPERHOST
	 * for a reader connection, no limit for one of the feed-only
	 * processes (a header feed is not a client)
	 */
	if (hlimit < 0)
	    hlimit = (dres.dr_Flags & DF_FEEDONLY) ? 0 : READER_MAXCONNPERHOST;

	/*
	 * Until later, the counters only reflect the values of
	 * sessions prior to the current one. This makes it easier to
	 * calculate the rate limit.
	 */
	for (dr = DnsResHash[hi]; dr; dr = dr->dr_HNext) {
	    char *ipname = NetAddrToSt(0, (struct sockaddr *)&dr->dr_Addr, 1, 0, 0);
	    /* we count per-vserver, not global! */
	    if (ipname != NULL && strcmp(tmpaddr, ipname) == 0 &&
			strcmp(vsname, dr->dr_VServerDef->vs_Name) == 0) {
		/*
		 * the connections of the feed-only processes and those
		 * of the readers are counted apart for maxconnperhost: a
		 * header feed from this address takes nothing of its
		 * clients' share.  ratelimittax counts them all.
		 */
		if (((dres.dr_Flags ^ dr->dr_Flags) & DF_FEEDONLY) == 0)
		    ++hcount;
		++taxhcount;
		if (*dres.dr_IdentUser && *dr->dr_IdentUser &&
			strcmp(dres.dr_IdentUser, dr->dr_IdentUser) == 0)
		    ++icount;
	    }
	}
	if (dres.dr_ReaderDef->rd_MaxConnPerGroup ||
			dres.dr_ReaderDef->rd_MaxConnPerUser ||
			dres.dr_ReaderDef->rd_MaxConnPerVs) {
	    for (hmi=0; hmi < DRHSIZE; hmi++) 
		for (dr = DnsResHash[hmi]; dr; dr = dr->dr_HNext) {
		    /* we count per-vserver, not global! */
		    if (strcmp(vsname, dr->dr_VServerDef->vs_Name) == 0) {
			++vcount;
			if (*dres.dr_AuthUser && *dr->dr_AuthUser &&
			    ((dres.dr_Flags ^ dr->dr_Flags) &
				DF_IGNORED_AUTH_LONG) == 0 &&
			    strcmp(dres.dr_AuthUser, dr->dr_AuthUser) == 0)
			    ++ucount;
			if (strcmp(dres.dr_ReaderName, dr->dr_ReaderName) == 0)
			    ++gcount;
		    }
		}
	}

	/*
	 * Tax the rate limit based on number of connections
	 */
	{
	    int count = 0;
	    if (ucount)
		count = ucount;
	    else if (icount)
		count = icount;
	    else if (taxhcount)
		count = taxhcount;
	    dres.dr_ConnCount = count;
	}

	/*
	 * Now we add the current connection before we print the totals
	 * and work out the limit restrictions
	 */
	gcount++;
	hcount++;
	ucount++;
	icount++;
	vcount++;

	if ((dres.dr_Flags & DF_QUIET) == 0)
	    logit(LOG_INFO, "counters %s%s%s%s%s%s %s %s tcount=%d/%d vcount=%d/%d gcount=%d/%d hcount=%d/%d ucount=%d/%d icount=%d byte=%d",
			(dres.dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
			(dres.dr_AuthUser[0] ? dres.dr_AuthUser : ""),
			(dres.dr_AuthUser[0] ? "/" : ""),
			(dres.dr_IdentUser[0] ? dres.dr_IdentUser : ""),
			(dres.dr_IdentUser[0] ? "@" : ""),
			dres.dr_Host, dres.dr_ReaderDef->rd_Name,
			dres.dr_VServerDef->vs_Name,
			NumActive, dres.dr_ReaderDef->rd_MaxConnTotal,
			vcount, dres.dr_ReaderDef->rd_MaxConnPerVs,
			gcount, dres.dr_ReaderDef->rd_MaxConnPerGroup,
			hcount, hlimit,
			ucount, dres.dr_ReaderDef->rd_MaxConnPerUser,
			icount, dres.dr_ReaderDef->rd_ByteLimit);

	if (dres.dr_ReaderDef->rd_MaxConnTotal &&
		NumActive > dres.dr_ReaderDef->rd_MaxConnTotal) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
				"400 %s: Server overload - too many connections (max %d)",
				dres.dr_VServerDef->vs_HostName,
				dres.dr_ReaderDef->rd_MaxConnTotal);
	    error1 = errbuf;
	    error2 = "TooManyFromTotal";
#ifdef	READER_BAN_LISTS
	    if (GlobalBan.BanCount > 0)
		IPListAdd(&GlobalBan.BanList,
		NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 0, 1),
				GlobalBan.BanCount,
				time(NULL) + GlobalBan.BanTime,
				GlobalBan.BanHashSize,
				GlobalBan.BanLinkSize);
#endif
	}

	if (dres.dr_ReaderDef->rd_MaxConnPerVs &&
		vcount > dres.dr_ReaderDef->rd_MaxConnPerVs) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
				"400 %s: Vserver overload - too many connections (max %d)",
				dres.dr_VServerDef->vs_HostName,
				dres.dr_ReaderDef->rd_MaxConnPerVs);
	    error1 = errbuf;
	    error2 = "TooManyFromVServer";
	}

	if (dres.dr_ReaderDef->rd_MaxConnPerGroup &&
		gcount > dres.dr_ReaderDef->rd_MaxConnPerGroup) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
				"400 %s: Too many connections in your group (max %d)",
				dres.dr_VServerDef->vs_HostName,
				dres.dr_ReaderDef->rd_MaxConnPerGroup);
	    error1 = errbuf;
	    error2 = "TooManyFromGroup";
#ifdef	READER_BAN_LISTS
	    if (GroupBan.BanCount > 0)
		IPListAdd(&GroupBan.BanList,
		NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 0, 1),
				GroupBan.BanCount,
				time(NULL) + GroupBan.BanTime,
				GroupBan.BanHashSize,
				GroupBan.BanLinkSize);
#endif
	}

	if (hlimit && hcount > hlimit) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
				"400 %s: Too many connections from your host (max %d)",
				dres.dr_VServerDef->vs_HostName,
				hlimit);
	    error1 = errbuf;
	    error2 = "TooManyFromHost";
#ifdef	READER_BAN_LISTS
	    if (HostBan.BanCount > 0)
		IPListAdd(&HostBan.BanList,
		NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 0, 1),
				HostBan.BanCount,
				time(NULL) + HostBan.BanTime,
				HostBan.BanHashSize,
				HostBan.BanLinkSize);
#endif
	}
	if (dres.dr_ReaderDef->rd_MaxConnPerUser &&
		(ucount > dres.dr_ReaderDef->rd_MaxConnPerUser ||
		 icount > dres.dr_ReaderDef->rd_MaxConnPerUser)) {
	    ReplyLine(errbuf, sizeof(errbuf), dres.dr_VServerDef->vs_NewsAdm, "",
				"400 %s: Too many connections from your username (max %d)",
				dres.dr_VServerDef->vs_HostName,
				dres.dr_ReaderDef->rd_MaxConnPerUser);
	    error1 = errbuf;
	    error2 = "TooManyFromUser";
#ifdef	READER_BAN_LISTS
	    if (UserBan.BanCount > 0)
		IPListAdd(&UserBan.BanList,
		NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 0, 1),
				UserBan.BanCount,
				time(NULL) + UserBan.BanTime,
				UserBan.BanHashSize,
				UserBan.BanLinkSize);
#endif
	}
	if (error1 == NULL && !(dres.dr_Flags & (DF_USEPROXIED|DF_HAPROXY))) {
	    dr = zalloc(&DnsResPool, sizeof(DnsRes));
	    *dr = dres;
	    dr->dr_HNext = DnsResHash[hi];
	    dr->dr_ReaderPid = reader->d_Pid;
	    DnsResHash[hi] = dr;
	}
    }

    /*
     * error return
     */

    if (error1 != NULL) {
	PendingClose *pc;
	if ((dres.dr_Flags & DF_QUIET) == 0 && !logged) {
	    logit(
		LOG_NOTICE, 
		"connection to %s from %s%s%s (%s) rejected: %s", 
		vsname,
		(dres.dr_IdentUser[0] ? dres.dr_IdentUser : ""),
		(dres.dr_IdentUser[0] ? "@" : ""),
		dres.dr_Host,
		NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 1, 1),
		error2
	    );
	}
	/*
	 * Clients without a slot are not limited in number by the slots:
	 * they are held back only on the lower half of the descriptors for
	 * new connections.  The rest is for the readers that wait for a slot.
	 */
	if (!DelayedClose || (noslot && desc->d_FdPend >= DnsQFdCap / 2)) {
	    WriteBestEffort(desc->d_FdPend, error1, strlen(error1));
	    close(desc->d_FdPend);
	    desc->d_FdPend = -1;
	    ++FailCount;
	    --NumActive;
	    return;
	}

	/*
	 * Add the fd to the "pending close" list
	 * They will be closed after the DelayedClose timeout
	 */
	for (pc = NeedClosing; pc != NULL && pc->next != NULL; pc = pc->next);
	if (pc == NULL) {
	    pc = zalloc(&PendingMemPool, sizeof(PendingClose));
	    NeedClosing = pc;
	} else {
	    pc->next = zalloc(&PendingMemPool, sizeof(PendingClose));
	    pc = pc->next;
	}
	pc->fd = desc->d_FdPend;
	strncpy(pc->msgbuf, error1, sizeof(pc->msgbuf) - 1);
	pc->msgbuf[sizeof(pc->msgbuf) - 1] = '\0';
	pc->when = time(NULL) + DelayedClose;
	pc->quickclose = noslot;	/* 1: not in NumActive */
	if (noslot)
	    --NumActive;
	pc->next = NULL;
	desc->d_FdPend = -1;
	deleteDnsResHash(&dres, desc);

	return;
    }

    /*
     * Leave NumActive bumped, transfer descriptor to subprocess
     *
     * pass the descriptor to an appropriate subprocess
     */

    if ((r = ReaderOutSend(reader, desc->d_FdPend, &dres)) < 0) {
	char errbuf[1024];

	if (errno == ENOMEM) {
	    /* nothing was sent and nothing queued: the reader is fine */
	    logit(LOG_ERR, "connect: out of memory queueing a client for reader pid %d",
		(int)reader->d_Pid);
	    DnsTooBusy(desc->d_FdPend);
	    desc->d_FdPend = -1;
	    --NumActive;
	    deleteDnsResHash(&dres, reader);	/* stored under the reader */
	    return;
	}
#ifdef ETOOMANYREFS
	if (errno == ETOOMANYREFS) {
	    /* too many descriptors in flight: nothing was sent, the reader is fine */
	    DnsRefuseLog(DQR_INFLIGHT);
	    DnsTooBusy(desc->d_FdPend);
	    desc->d_FdPend = -1;
	    --NumActive;
	    deleteDnsResHash(&dres, reader);	/* stored under the reader */
	    return;
	}
#endif
	logit(LOG_ERR, 
	    "connect: error passing file descriptor: %s, killing reader pid %d", 
	    strerror(errno),
	    reader->d_Pid
	);
	if (DebugOpt)
	    printf("sendmsg() failed: %s\n", strerror(errno));
	ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
	    "400 %s: Server error, fd pass failed",
	    DOpts.ReaderHostName);
	WriteBestEffort(desc->d_FdPend, errbuf, strlen(errbuf));
	close(desc->d_FdPend);
	desc->d_FdPend = -1;
	++FailCount;
	--NumActive;
	deleteDnsResHash(&dres, reader);
	ReaderBroken(reader);
	return;
    }
    if (r > 0)
	close(desc->d_FdPend);	/* sent; a queued one is closed once it is */
    desc->d_FdPend = -1;
    ++reader->d_Count;

    if ((dres.dr_Flags & DF_QUIET) == 0) {
	logit(LOG_INFO,
	    "connect to %s from %s%s%s%s%s%s (%s)%s",
	    dres.dr_VServerDef->vs_Name,
	    (dres.dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
	    (dres.dr_AuthUser[0] ? dres.dr_AuthUser : ""),
	    (dres.dr_AuthUser[0] ? "/" : ""),
	    (dres.dr_IdentUser[0] ? dres.dr_IdentUser : ""),
	    (dres.dr_IdentUser[0] ? "@" : ""),
	    dres.dr_Host,
	    NetAddrToSt(0, (struct sockaddr *)&desc->d_SaveRSin, 1, 1, 1),
	    (dres.dr_Flags & DF_ISPROXIED) > 0 ? " proxied=1" : ""
	);
    }
}

void
ValidateTcpBufferSize(int *psize)
{
    if (*psize != 0 && *psize < 512) {
	logit(LOG_INFO, "TCP buffer size of %d too small, setting to 512", *psize);
	*psize = 512;
    }
    if (*psize > 8*256*1024) {
	logit(LOG_INFO, "TCP buffer size of %d too big, setting to 2048K", *psize);
	*psize = 8*256*1024;
    }
}

void
deleteDnsResHash(DnsRes *dres, ForkDesc *desc)
{
    if (dres == NULL) {
	int i;

	for (i = 0; i < DRHSIZE; ++i) {
	    DnsRes **pdr = &DnsResHash[i];
	    DnsRes *dr;

	    while ((dr = *pdr) != NULL) {
		if (dr->dr_ReaderPid == desc->d_Pid) {
		    logit(
			LOG_NOTICE,
			"killed from %s%s%s%s%s%s (%s)",
			(dr->dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
			(dr->dr_AuthUser[0] ? dr->dr_AuthUser : ""),
			(dr->dr_AuthUser[0] ? "/" : ""),
			(dr->dr_IdentUser[0] ? dr->dr_IdentUser : ""),
			(dr->dr_IdentUser[0] ? "@" : ""),
			dr->dr_Host,
			NetAddrToSt(0, (struct sockaddr *)&dr->dr_Addr, 1, 1, 1)
		    );
		    *pdr = dr->dr_HNext;
		    zfree(&DnsResPool, dr, sizeof(DnsRes));
		} else {
		    pdr = &dr->dr_HNext;
		}
	    }
	}
    } else {
	int hi = shash(NetAddrToSt(0, (struct sockaddr *)&dres->dr_Addr, 1, 0, 0)) & DRHMASK;
	DnsRes **pdr = &DnsResHash[hi];
	DnsRes *dr;

	while ((dr = *pdr) != NULL) {
	    if (dr->dr_ReaderPid == desc->d_Pid &&
		strcmp(dr->dr_VServer, dres->dr_VServer) == 0 &&
		memcmp(&dr->dr_Addr, &dres->dr_Addr, sizeof(dr->dr_Addr)) == 0
	    ) {
		if ((dr->dr_Flags & DF_QUIET) == 0) {
		    logit(
			LOG_INFO,
#ifdef	DREADER_CLIENT_TIMING
			"closed from %s%s%s%s%s%s (%s) groups=%u arts=%u bytes=%.0f posts=%d postbytes=%.0f postfail=%d vserv=%s secs=%d utime=%.3f stime=%.3f%s",
#else
			"closed from %s%s%s%s%s%s (%s) groups=%u arts=%u bytes=%.0f posts=%d postbytes=%.0f postfail=%d vserv=%s secs=%d%s",
#endif
			(dr->dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
			(dr->dr_AuthUser[0] ? dr->dr_AuthUser : ""),
			(dr->dr_AuthUser[0] ? "/" : ""),
			(dr->dr_IdentUser[0] ? dr->dr_IdentUser : ""),
			(dr->dr_IdentUser[0] ? "@" : ""),
			dr->dr_Host,
			NetAddrToSt(0, (struct sockaddr *)&dr->dr_Addr, 1, 1, 1),
			dres->dr_GrpCount,
			dres->dr_ArtCount,
			dres->dr_ByteCount,
			dres->dr_PostCount,
			dres->dr_PostBytes,
			dres->dr_PostFailCount,
			dr->dr_VServerDef->vs_Name,
#ifdef	DREADER_CLIENT_TIMING
			time(NULL) - dres->dr_TimeStart,
			desc->d_stime/ticksPerSecond,
			desc->d_utime/ticksPerSecond,
#else
			time(NULL) - dres->dr_TimeStart,
#endif
			(dres->dr_Flags & DF_ISPROXIED) > 0 ? " proxied=1" : ""
		    );
		}
		if (dr->dr_Flags & DF_FEEDONLY) {
		    TotalFeedArticles += dres->dr_PostCount;
		    TotalFeedBytes += dres->dr_PostBytes;
		    TotalFeedArtFail += dres->dr_PostFailCount;
		} else {
		    TotalClientGroups += dres->dr_GrpCount;
		    TotalClientArticles += dres->dr_ArtCount;
		    TotalClientArtBytes += dres->dr_ByteCount;
		    TotalClientPosts += dres->dr_PostCount;
		    TotalClientPostBytes += dres->dr_PostBytes;
		    TotalClientPostFail += dres->dr_PostFailCount;
		}
		*pdr = dr->dr_HNext;
		zfree(&DnsResPool, dr, sizeof(DnsRes));
		break;
	    } else {
		pdr = &dr->dr_HNext;
	    }
	}
    }
}

int
getReaderForkSlot(void)
{
    int i;

    for (i = 0; i < DOpts.ReaderForks + DOpts.ReaderFeedForks; ++i) {
	if (ReaderPids[i] == 0)
	    return(i);
    }
    return(0); /* XXX panic */
}

void
delReaderForkSlot(pid_t pid)
{
    int i;

    for (i = 0; i < DOpts.ReaderForks + DOpts.ReaderFeedForks; ++i) {
	if (ReaderPids[i] == pid)
	    ReaderPids[i] = 0;
    }
}

/*
 * AvailableCpus - CPUs this process may use, for 'readerforks auto'.
 *
 * Linux: the affinity mask (taskset, cpusets), lowered to a cgroup v2
 * CPU quota.  FreeBSD: the cpuset of the process.  illumos and Solaris:
 * the CPUs online (in a zone with its own pool, the pool's CPUs), lowered
 * to the processor set the process is bound to and to the zone's CPU cap.
 * Elsewhere, or when that fails: the CPUs online.  At least 1.
 */
static int
AvailableCpus(void)
{
    int n = 0;

#if defined(__linux__) && defined(CPU_COUNT)
    {
	cpu_set_t set;

	CPU_ZERO(&set);
	if (sched_getaffinity(0, sizeof(set), &set) == 0)
	    n = CPU_COUNT(&set);
    }
#elif defined(__FreeBSD__) && defined(CPU_COUNT)
    {
	cpuset_t set;

	CPU_ZERO(&set);
	if (cpuset_getaffinity(CPU_LEVEL_WHICH, CPU_WHICH_PID, -1,
						sizeof(set), &set) == 0)
	    n = CPU_COUNT(&set);
    }
#endif
#ifdef _SC_NPROCESSORS_ONLN
    if (n <= 0) {
	long c = sysconf(_SC_NPROCESSORS_ONLN);

	if (c > 0 && c <= READERFORKS_MAX)
	    n = (int)c;
	else if (c > READERFORKS_MAX)
	    n = READERFORKS_MAX;
    }
#endif
#ifdef __linux__
    {
	int q = CgroupCpuLimit();

	if (q > 0 && (n <= 0 || q < n))
	    n = q;
    }
#endif
#ifdef __sun
    {
	/*
	 * Go's runtime.NumCPU on illumos is the CPUs online lowered to
	 * zone.cpu-cap; the processor set binding is ours on top.
	 */
	int online = n;
	psetid_t pset = PS_NONE;
	int pcpus = PsetCpus(&pset);
	unsigned long long cap = ZoneCpuCap();
	char ps[64];
	char cs[64];

	if (pcpus > 0 && (n <= 0 || pcpus < n))
	    n = pcpus;
	if (cap > 0) {
	    /* percent of one CPU, rounded up: 336 is 4 CPUs */
	    unsigned long long c = (cap + 99) / 100;

	    if (c > READERFORKS_MAX)
		c = READERFORKS_MAX;
	    if (n <= 0 || (int)c < n)
		n = (int)c;
	}
	if (pcpus > 0)
	    snprintf(ps, sizeof(ps), "processor set %d has %d", (int)pset, pcpus);
	else
	    snprintf(ps, sizeof(ps), "no processor set");
	if (cap > 0)
	    snprintf(cs, sizeof(cs), "zone.cpu-cap %llu", cap);
	else
	    snprintf(cs, sizeof(cs), "no zone.cpu-cap");
	logit(LOG_NOTICE, "readerforks auto: %d CPUs online, %s, %s",
							online, ps, cs);
    }
#endif
    return((n > 0) ? n : 1);
}

#ifdef __sun
/*
 * PsetCpus - the CPUs in the processor set this process is bound to
 * (psrset -b, poolbind), and that set in *psetp; 0 when it is bound to
 * none or the query fails.
 */
static int
PsetCpus(psetid_t *psetp)
{
    psetid_t pset = PS_NONE;
    uint_t ncpus = 0;
    int type;

    if (pset_bind(PS_QUERY, P_PID, P_MYID, &pset) != 0 || pset == PS_NONE)
	return(0);
    if (pset_info(pset, &type, &ncpus, NULL) != 0)
	return(0);
    *psetp = pset;
    if (ncpus > READERFORKS_MAX)
	ncpus = READERFORKS_MAX;
    return((int)ncpus);
}

/*
 * ZoneCpuCap - the zone's CPU cap (zone.cpu-cap, in percent of one CPU:
 * 800 is 8 CPUs), or 0 when there is none.  As Go's runtime does, this
 * is the smallest value with a deny action that is not the maximal one;
 * an unset cap is only the system value, which is maximal.  A system
 * without the control fails getrctl() and has no cap.
 */
static unsigned long long
ZoneCpuCap(void)
{
    size_t size = rctlblk_size();
    rctlblk_t *cur;
    rctlblk_t *prev;
    unsigned long long cap = 0;
    uint_t flag = RCTL_FIRST;

    if ((cur = calloc(1, size)) == NULL)
	return(0);
    if ((prev = calloc(1, size)) == NULL) {
	free(cur);
	return(0);
    }
    /* RCTL_NEXT reads the value after the one in prev */
    while (getrctl("zone.cpu-cap", prev, cur, flag) == 0) {
	rctlblk_t *t;
	int sig = 0;

	if ((rctlblk_get_local_flags(cur) & RCTL_LOCAL_MAXIMAL) == 0 &&
		(rctlblk_get_local_action(cur, &sig) & RCTL_LOCAL_DENY)) {
	    rctl_qty_t v = rctlblk_get_value(cur);

	    if (v > 0 && (cap == 0 || v < cap))
		cap = v;
	}
	t = prev;
	prev = cur;
	cur = t;
	flag = RCTL_NEXT;
    }
    free(cur);
    free(prev);
    return(cap);
}
#endif

#ifdef __linux__
/*
 * CgroupCpuLimit - the smallest cgroup v2 cpu.max quota on the path from
 * our cgroup to the root, rounded up to whole CPUs; 0 when none is set.
 */
static int
CgroupCpuLimit(void)
{
    static const char root[] = "/sys/fs/cgroup";
    char path[PATH_MAX];
    char line[PATH_MAX];
    FILE *fi;
    int best = 0;

    if ((fi = fopen("/proc/self/cgroup", "r")) == NULL)
	return(0);
    path[0] = 0;
    while (fgets(line, sizeof(line), fi) != NULL) {
	if (strncmp(line, "0::/", 4) == 0) {
	    line[strcspn(line, "\n")] = 0;
	    if (snprintf(path, sizeof(path), "%s%s", root, line + 3) >=
							(int)sizeof(path))
		path[0] = 0;
	    break;
	}
    }
    fclose(fi);

    while (path[0]) {
	char file[PATH_MAX + 16];
	long long quota;
	long long period;
	char *p;

	snprintf(file, sizeof(file), "%s/cpu.max", path);
	if ((fi = fopen(file, "r")) != NULL) {
	    /* "max 100000" (no limit) or "<quota> <period>" */
	    if (fscanf(fi, "%lld %lld", &quota, &period) == 2 &&
						quota > 0 && period > 0) {
		long long c = (quota + period - 1) / period;

		if (c > READERFORKS_MAX)
		    c = READERFORKS_MAX;
		if (best == 0 || c < best)
		    best = (int)c;
	    }
	    fclose(fi);
	}
	if ((p = strrchr(path, '/')) == NULL || p < path + sizeof(root) - 1)
	    break;
	*p = 0;
    }
    return(best);
}
#endif

typedef struct vscount {
	Vserver *vserver;
	int count;
	struct vscount *next;
} vscount;

typedef struct rdcount {
	ReaderDef *reader;
	int count;
	struct vscount *vslist;
	struct rdcount *next;
} rdcount;


MemPool *StatsPool;

void
addVSlist(vscount **vslistp, DnsRes *dr)
{
    vscount *vslist = *vslistp;
    vscount *vs;
    vscount *pvs = NULL;

    if (vslist == NULL) {
	vslist = zalloc(&StatsPool, sizeof(vscount));
	vslist->vserver = dr->dr_VServerDef;
	vslist->count = 1;
	vslist->next = NULL;
	*vslistp = vslist;
    } else {
	for (vs = vslist; vs != NULL; pvs = vs, vs = vs->next) {
	    if (vs->vserver == dr->dr_VServerDef) {
		vs->count++;
		break;
	    }
	}
	if (vs == NULL) {
	    vs = zalloc(&StatsPool, sizeof(vscount));
	    vs->vserver = dr->dr_VServerDef;
	    vs->count = 1;
	    vs->next = NULL;
	    pvs->next = vs;
	}
    }
}

void
getVStats(FILE *fo)
{
    int hmi;
    DnsRes *dr;
    int vcount = 0;
    int rcount = 0;
    rdcount *rdlist = NULL;
    vscount *vslist = NULL;
    vscount *vs;
    rdcount *rd;
    rdcount *prd = NULL;

    for (hmi=0; hmi < DRHSIZE; hmi++) 
	for (dr = DnsResHash[hmi]; dr; dr = dr->dr_HNext) {
	    SetAuthDetails(dr, dr->dr_ReaderName);
	    if (rdlist == NULL) {
		rdlist = zalloc(&StatsPool, sizeof(rdcount));
		rdlist->reader = dr->dr_ReaderDef;
		rdlist->count = 1;
		rdlist->next = NULL;
		rdlist->vslist = NULL;
		addVSlist(&rdlist->vslist, dr);
	    } else {
		for (rd = rdlist; rd != NULL; prd = rd, rd = rd->next) {
		    if (rd->reader == dr->dr_ReaderDef) {
			addVSlist(&rd->vslist, dr);
			rd->count++;
			break;
		    }
		}
		if (rd == NULL) {
		    rd = zalloc(&StatsPool, sizeof(rdcount));
		    rd->reader = dr->dr_ReaderDef;
		    rd->count = 1;
		    rd->next = NULL;
		    rd->vslist = NULL;
		    addVSlist(&rd->vslist, dr);
		    prd->next = rd;
		}
	    }
	    addVSlist(&vslist, dr);
	}
    rcount = 0;
    for (rd = rdlist; rd != NULL; prd = rd, rd = rd->next) {
	for (vs = rd->vslist; vs != NULL; vs = vs->next)
	    fprintf(fo, "reader %s=%d vs %s=%d\n",
			/* no name: a reload removed the readerdef */
			*rd->reader->rd_Name ? rd->reader->rd_Name : "(none)",
			rd->count,
			vs->vserver->vs_Name, vs->count);
	rcount++;
    }
    fprintf(fo, "readergroups in use = %d\n", rcount);
    vcount = 0;
    for (vs = vslist; vs != NULL; vs = vs->next) {
	fprintf(fo, "vserver %s=%d\n", vs->vserver->vs_Name, vs->count);
	vcount++;
    }
    fprintf(fo, "vservers in use = %d\n", vcount);
    freePool(&StatsPool);
}

void
getStats(FILE *fo, int raw)
{
    fprintf(fo, "UPTIME %d\n", (int)(time(NULL) - TimeStart));
    fprintf(fo, "SERVER Connect=%d Failed=%d Dns=%d/%d Act=%d/%d\n", 
		ConnectCount, FailCount,
		NumPending, DOpts.ReaderDns, 
		ReaderSlotsUsed(), MaxConnects
    );
    if (raw) {
	fprintf(fo, "CLIENT Groups=%.0f Articles=%.0f Bytes=%.0f\n", 
		TotalClientGroups, TotalClientArticles, TotalClientArtBytes
	);
	fprintf(fo, "POST Posts=%.0f PostBytes=%.0f PostsFailed=%.0f\n", 
		TotalClientPosts, TotalClientPostBytes, TotalClientPostFail
	);
	fprintf(fo, "SPOOL Articles=%.0f Bytes=%.0f\n", 
		TotalSpoolArticles, TotalSpoolBytes
	);
	fprintf(fo, "FEED Articles=%.0f Bytes=%.0f ArtFail=%.0f\n", 
		TotalFeedArticles, TotalFeedBytes,
		TotalFeedArtFail
	);
    } else {
	fprintf(fo, "CLIENT Groups=%.0f Articles=%.0f Bytes=%s\n", 
		TotalClientGroups, TotalClientArticles,
		ftos(TotalClientArtBytes)
	);
	fprintf(fo, "POST Posts=%.0f PostBytes=%s PostsFailed=%.0f\n", 
		TotalClientPosts, ftos(TotalClientPostBytes),
		TotalClientPostFail
	);
	fprintf(fo, "SPOOL Articles=%.0f Bytes=%s\n", 
		TotalSpoolArticles, ftos(TotalSpoolBytes)
	);
	fprintf(fo, "FEED Articles=%.0f Bytes=%s ArtFail=%.0f\n", 
		TotalFeedArticles, ftos(TotalFeedBytes),
		TotalFeedArtFail
	);
    }
}

#ifdef	READER_BAN_LISTS

void
SetBanList(char *ban)
{
    BanInfo *bi = NULL;

    if (ban == NULL)
	return;
    while (*ban) {
	switch (*ban) {
	    case ' ':
	    case '\t':
		ban++;
		break;
	    case 'U':
		bi = &UserBan;
		ban++;
		break;
	    case 'H':
		bi = &HostBan;
		ban++;
		break;
	    case 'G':
		bi = &GroupBan;
		ban++;
		break;
	    case 'L':
		bi = &GlobalBan;
		ban++;
		break;
	    case 's':
		bi->BanHashSize = atoi(++ban);
		while (isdigit((unsigned char)*ban))
		    ban++;
		break;
	    case 'l':
		bi->BanLinkSize = atoi(++ban);
		while (isdigit((unsigned char)*ban))
		    ban++;
		break;
	    case 'c':
		bi->BanCount = atoi(++ban);
		while (isdigit((unsigned char)*ban))
		    ban++;
		break;
	    case 't':
		bi->BanTime = atoi(++ban);
		while (isdigit((unsigned char)*ban))
		    ban++;
		break;
	    default:
		logit(LOG_ERR, "Unknown readerban option '%s'", ban);
		return;
	}
    }
}

int
Banned(char *ip, time_t t)
{
    if (UserBan.BanCount > 0 &&
		IPListCheck(UserBan.BanList, ip, 1, t + UserBan.BanTime, t, UserBan.BanHashSize) == 0)
	return(1);
    if (HostBan.BanCount > 0 &&
		IPListCheck(HostBan.BanList, ip, 1, t + HostBan.BanTime, t, HostBan.BanHashSize) == 0)
	return(1);
    if (GroupBan.BanCount > 0 &&
		IPListCheck(GroupBan.BanList, ip, 1, t + GroupBan.BanTime, t, GroupBan.BanHashSize) == 0)
	return(1);
    if (GlobalBan.BanCount > 0 &&
		IPListCheck(GlobalBan.BanList, ip, 1, t + GlobalBan.BanTime, t, GlobalBan.BanHashSize) == 0)
	return(1);
    return(0);
}

void
DumpBannedLists(FILE *fo)
{
    if (UserBan.BanCount > 0) {
	fprintf(fo, "User bans:\n");
	IPListDump(fo, UserBan.BanList, UserBan.BanHashSize);
    }
    if (HostBan.BanCount > 0) {
	fprintf(fo, "Host bans:\n");
	IPListDump(fo, HostBan.BanList, HostBan.BanHashSize);
    }
    if (GroupBan.BanCount > 0) {
	fprintf(fo, "Group bans:\n");
	IPListDump(fo, GroupBan.BanList, GroupBan.BanHashSize);
    }
    if (GlobalBan.BanCount > 0) {
	fprintf(fo, "Global bans:\n");
	IPListDump(fo, GlobalBan.BanList, GlobalBan.BanHashSize);
    }
}

void
DumpBannedConfigs(FILE *fo)
{
    if (UserBan.BanCount > 0)
	fprintf(fo, "user  : count=%10d  time=%ld\n", UserBan.BanCount,
							UserBan.BanTime);
    if (HostBan.BanCount > 0)
	fprintf(fo, "host  : count=%10d  time=%ld\n", HostBan.BanCount,
							HostBan.BanTime);
    if (GroupBan.BanCount > 0)
	fprintf(fo, "group : count=%10d  time=%ld\n", GroupBan.BanCount,
							GroupBan.BanTime);
    if (GlobalBan.BanCount > 0)
	fprintf(fo, "global: count=%10d  time=%ld\n", GlobalBan.BanCount,
							GlobalBan.BanTime);
}

#endif	/* READER_BAN_LISTS */
