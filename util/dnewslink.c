
/*
 * DNEWSLINK.C
 *
 * dnewslink -b batchfile -B srcipaddress -h host -t timeout -l log-after 
 * 	-c close-reopen-after -pipe ...other options
 *
 * This program will attempt to run one or more batch files containing
 * article references of the form:
 *
 * Relative-Path <message-id>
 * Relative-Path <message-id>
 *
 * For example:
 *
 * de/comm/chatsystems/911 <4mle9s$mef@nz12.rz.uni-karlsruhe.de>
 * alt/binaries/multimedia/d/3643 <4mme9r$plc@nntp1.best.com>
 *
 * This program also supports multi-article batch files.  Each article in the
 * multi-article batch file must be terminated with a \0 and batch file lines
 * must include and offset and byte count (non-inclusive of the \0):
 *
 * de/comm/chatsystems/911 <4mle9s$mef@nz12.rz.uni-karlsruhe.de> off,size
 * alt/binaries/multimedia/d/3643 <4mme9r$plc@nntp1.best.com> off,size
 *
 * The primary methodology of using this program is to have another
 * program, SPOOLOUT, generate and maintain numerically indexed spool files.
 * That program forks and runs this program to actually process the spool
 * files.
 *
 * This program's job is to process one or more spool files (performing locking
 * and skipping locked spool files), spool the articles in question to the
 * remote hosts, then delete the spool files as process is completed, or
 * rewrite the spool files if a failure occurs.
 *
 * (c)Copyright 1997-1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 *
 * Modified 12/4/1997 to include support for compressed data streams.
 * Modifications (c) 1997, Christopher M Sedore, All Rights Reserved.
 * Modifications may be distributed freely as long as this copyright
 * notice is included without modification.
 */

#include "defs.h"
#include <sys/uio.h>
#include <limits.h>

#define NDEBUG
#include <assert.h>

void dl_logit(const char *ctl, ...);

/*
 * Rewrite a batch queue, or append pipe-mode leftovers to the existing queue.
 * A normal batch is rewritten to a separate temporary file; pipe mode writes
 * directly to the queue and must neither truncate earlier leftovers nor race
 * a batch worker replacing that queue after taking its lock.
 */
static FILE *
rewriteBatchFile(const char *path, int pipeMode)
{
    int fd;
    int tries;
    FILE *fo;

    for (tries = 0; ; ++tries) {
	struct stat openst, pathst;

	fd = open(path, O_WRONLY|O_CREAT|(pipeMode ? O_APPEND : O_TRUNC), 0640);
	if (fd < 0)
	    return(NULL);
	if (!pipeMode)
	    break;
	/*
	 * A batch worker holds this lock until it has renamed its rewrite
	 * over the queue, a realtime worker for as long as it runs: say
	 * why we stop here.
	 */
	if (xflock(fd, XLOCK_EX|XLOCK_NB) < 0) {
	    if (tries == 0)
		dl_logit("%s is locked by another dnewslink, waiting", path);
	    if (xflock(fd, XLOCK_EX) < 0) {
		int error = errno;
		close(fd);
		errno = error;
		return(NULL);
	    }
	}
	if (fstat(fd, &openst) != 0) {
	    int error = errno;
	    close(fd);
	    errno = error;
	    return(NULL);
	}
	if (stat(path, &pathst) == 0) {
	    if (openst.st_nlink != 0 && openst.st_dev == pathst.st_dev &&
		openst.st_ino == pathst.st_ino)
		break;
	} else if (errno != ENOENT) {
	    int error = errno;
	    close(fd);
	    errno = error;
	    return(NULL);
	}
	close(fd);
	if (tries == 9) {
	    errno = EAGAIN;
	    return(NULL);
	}
    }
    fo = fdopen(fd, pipeMode ? "a" : "w");
    if (fo == NULL) {
	int error = errno;
	close(fd);
	errno = error;
    } else if (pipeMode) {
	/*
	 * diablo appends to its queue files without this lock.  Write
	 * each line with one write() so that O_APPEND keeps it whole
	 * instead of a full buffer ending in the middle of a line.
	 */
	setvbuf(fo, NULL, _IOLBF, 0);
    }
    return(fo);
}

#define T_ACCEPTED	1
#define T_REFUSED	2
#define T_REJECTED	3
#define T_FAILED	4
#define T_STREAMING	5
#define T_FAILEDEXIT	6
#define T_DEFERIT	7
#define T_UNOFFERED	8	/* article could not be read: nothing sent (SpoolFault) */
#define T_UNSENT	9	/* the same after the peer asked for it (238, 335) */
#define T_REQUEUE	10	/* fresh article kept while replay is active */

/*
 * Why an article could not be read from the spool (SpoolFault).
 */
#define SPOOL_OK	0
#define SPOOL_GONE	1	/* file not there (ENOENT, ENOTDIR): expired, drop */
#define SPOOL_BAD	2	/* entry is not a readable article: corrupt, drop */
#define SPOOL_ERR	3	/* other error (EACCES, EIO, EMFILE, memory): keep */

#define INF_HELP        100     /* Help text on way */
#define INF_AUTH        180     /* Authorization capabilities */
#define INF_DEBUG       199     /* Debug output */

#define MAXCLINE	8192

#define OUR_DELAY	1
#define THEIR_DELAY	2
#define DDTIME		30
#define CACHEFLUSHTIME	300
#define IDLECLOSE	2	/* seconds a connection was idle before its first
				 * offer: the peer may have closed it for that */

#define OK_CANPOST      200     /* Hello; you can post */
#define OK_NOPOST       201     /* Hello; you can't post */
#define OK_SLAVE        202     /* Slave status noted */
#define OK_STREAMOK	203	/* Can-do streaming	*/
#define OK_GOODBYE      205     /* Closing connection */
#define OK_COMPRESSOK	207	/* Can-do compression */
#define OK_GROUP        211     /* Group selected */
#define OK_GROUPS       215     /* Newsgroups follow */
#define OK_ARTICLE      220     /* Article (head & body) follows */
#define OK_HEAD         221     /* Head follows */
#define OK_BODY         222     /* Body follows */
#define OK_NOTEXT       223     /* No text sent -- stat, next, last */
#define OK_NEWNEWS      230     /* New articles by message-id follow */
#define OK_NEWGROUPS    231     /* New newsgroups follow */
#define OK_XFERED       235     /* Article transferred successfully */
#define OK_STRMCHECK	238	/* check response / want article	*/
#define OK_STRMTAKE	239	/* takeit response / article received	*/
#define OK_POSTED       240     /* Article posted successfully */
#define OK_MODECMDOK	250	/* general mode command response (diablo specific) */
#define OK_AUTHSYS      280     /* Authorization system ok */
#define OK_AUTH         281     /* Authorization (user/pass) ok */

#define CONT_XFER       335     /* Continue to send article */
#define CONT_POST       340     /* Continue to post article */
#define NEED_AUTHINFO   380     /* authorization is required */
#define NEED_AUTHDATA   381     /* <type> authorization data required */

#define ERR_GOODBYE     400     /* Have to hang up for some reason */
#define ERR_NOGROUP     411     /* No such newsgroup */
#define ERR_NCING       412     /* Not currently in newsgroup */
#define ERR_NOCRNT      420     /* No current article selected */
#define ERR_NONEXT      421     /* No next article in this group */
#define ERR_NOPREV      422     /* No previous article in this group */
#define ERR_NOARTIG     423     /* No such article in this group */
#define ERR_NOART       430     /* No such article at all */
#define ERR_RESEND	431	/* please resend the article	*/
#define ERR_GOTIT       435     /* Already got that article, don't send */
#define ERR_XFERFAIL    436     /* Transfer failed */
#define ERR_XFERRJCT    437     /* ihave, Article rejected, don't resend */
#define ERR_STRMCHECK	438	/* check response / do not want article */
#define ERR_STRMTAKE	439	/* takeit response / article failed	*/
#define ERR_NOPOST      440     /* Posting not allowed */
#define ERR_POSTFAIL    441     /* Posting failed */
#define ERR_NOAUTH      480     /* authorization required for command */
#define ERR_AUTHSYS     481     /* Authorization system invalid */
#define ERR_AUTHREJ     482     /* Authorization data rejected */

#define ERR_COMMAND     500     /* Command not recognized */
#define ERR_CMDSYN      501     /* Command syntax error */
#define ERR_ACCESS      502     /* Access to server denied */
#define ERR_FAULT       503     /* Program fault, command not performed */
#define ERR_AUTHBAD     580     /* Authorization Failed */

#define ERR_UNKNOWN	990

/*
 * Streaming parameters
 */

#define STREAM_OFF	0
#define STREAM_RELOAD	1
#define STREAM_ON	2

#define STATE_EMPTY	0	/* empty slot, must be 0		*/
#define STATE_CHECK	1	/* check transmitted			*/
#define STATE_POSTED	2	/* takethis + article transmitted	*/
#define STATE_RETRY	3	/* retry after connection failure	*/

#define STREAMDRAIN	5	/* when we hit NumStream, allow it to drop */
				/* by this amount before we push again     */
#define STREAMFRAC	10	/* number of check responses before 	*/
				/* MaxStream is incremented		*/
				/* a window of at least the default size  */
#define STREAMROOM	(MaxStream > DEFSTREAM ? MaxStream : DEFSTREAM)
				/* maximum pending bytes of Message-IDs: with
				 * 8 more for each, all answers without text
				 * fit into 64 bytes a slot */
#define MAXPENDBYTES	(STREAMROOM * (64 - 8))
				/* Don't defer more than this many entries: 80,
				 * and then each pending one can be deferred. */
#define MAXDEFER	(80 + MAXSTREAM)

#define MAXREASON       100     /* maximal length of a peer response logged */

#define CMDBUFFSIZE	32768	/* Output buffer for NNTP traffic */
#define HEADERREAD	4096	/* first read of an article for a header feed */

typedef struct Stream {
    int	st_State;		/* state	*/
    char *st_RelPath;		/* path		*/
    char *st_MsgId;		/* message id	*/
    char *st_QueueLine;		/* original queue line */
    off_t st_Off;		/* file offset	*/
    int32 st_Size;		/* file size	*/
    int32 st_CompSize;		/* compressed file size	*/
    int32 st_Lines;		/* body lines (L), -1: none */
    int st_Defers;		/* a deferred entry, sent again: no second defer */
    off_t st_LineOff;		/* QueueLineOff of the entry */
} Stream;

int connectTo(const char *hostName, const char *serviceName, int defPort);
int Transact(int cfd, const char *relPath, char *msgId, off_t off, int size, int cSize, int lines, int defers, int again, char *stage, char *reason, char *buf, int *sentSize);
/*
 * An article read from the spool, from MapArticle() until DumpArticle()
 * or UnmapArticle() releases it.
 */
typedef struct ArtMap {
    char	*am_Base;
    int		am_Size;
    int		am_MultiArtFile;
    int		am_Lines;	/* body lines from the queue line, -1: none */
} ArtMap;

const char *spoolArtPath(const char *relPath);
int spoolFaultNote(char *msgId, const char *relPath, const char *stage);
void keepQueueLine(FILE **pfo, const char *path, int *keepOld, const char *line);
static void putQueueLine(FILE *fo, const char *line);
int ArticleCheck(const char *relPath);
int MapArticle(const char *relPath, off_t off, int size, int cSize, int lines, ArtMap *am);
void UnmapArticle(ArtMap *am);
int DumpArticle(int cfd, ArtMap *am);
int writeLarge(int cfd, char *buffer, size_t size);
int StreamTransact(int cfd, const char *relPath, char *msgId, off_t off, int size, int cSize, int lines, int defers, int again, char *stage, char *reason, char *buf, int *sentSize);
void StreamReload(int cfd);
Stream *LocateStream(const char *msgId, int state);
int checkHolds(void);
int RefilePendingStreams(FILE *fo);
int StreamHolds(const char *msgId);
int commandResponse(int cfd, char **rptr, const char *ctl, ...);
int commandWrite(int cfd, const void *buf, int bytes, int artdata);
void clearResponseBuf(void);
void readreset(int fd);
void dl_logit(const char *ctl, ...);
int readretry(char *buf, int size, int *again);
int readline(int fd, char *buf, int size, time_t t);
static void markQueueLine(off_t lineOff, const char *relPath, const char *msgId);
void logStats(const char *description);
int ValidMsgId(char *msgid);
void AttemptRemoveRenamedFile(struct stat *st, const char *spoolFile);
void cdinit(void);
char *cdmap(const char *path, off_t off, int *psize, int cSize, int lines, int *multiArtFile);
int cdcheck(const char *path);
int extractFeedLine(const char *buf, char *relPath, char *msgId, off_t *poff, int *psize, int *pheadOnly, time_t *queuedTime, int *cSize, int *plines);
void streamFlags(const Stream *s, char *buf, int size);
void cdflush(void);
const char *dtstamp(void);
void clearCommandBuffer(void);
#ifdef NOTDEF
void copyCommandBuffer(FILE *fo);
#endif
int flushCommandBuffer(int cfd);
void flushCompressBuffer(int cfd);
void doArtLog(const char *class, char *msgid, char *message, const char *stage, const char *reason);

#ifdef CREDTIME
void credtime(int whos);
void credreset(void);
#else
#define credtime(whos)
#define credreset()
#endif

int LogAfter = 1000;
int CloseReopenAfter = 1000;
int Timeout = 600;
int DeleteDetectOpt = 0;
int WaitTime = 10;
int DelayTime = 0;
int Port = 119;
int TailOpt = 0;
int NoCheckOpt = 0;
int TxBufSize = 0;
int RxBufSize = 0;
int HeaderOnlyFeed = 0;
int KeepBytes = 0;
int GenLinesHeader = 0;
char ArtLog[100]; /* auto-initialised to "" */
FILE *Logfd = NULL;
struct stat CurSt;

Stream StreamAry[MAXSTREAM];
int MaxStream = DEFSTREAM;	/* Maximum number of streaming slots */
int NumStream = DEFSTREAM;	/* Current number of streaming slots */
int HiWaterMark =  0;
int StreamMode = 0;		/* set by stream negotiation	*/
int StreamPend = 0;		/* pending streaming requests	*/
int StreamRetry = 0;		/* retry after connection failure */
double AveragePend = 0.0;	/* sliding average of pending requests */
int TryStreaming = 1;
int BytesPend = 0;
int PipeOpt = 0;
int RealTimeOpt = 0;
char *NotifyOpt = NULL;
int SpoolFault = SPOOL_OK;	/* why the last article could not be read */
int SpoolErrno = 0;		/* and the errno, for SPOOL_ERR */
/*
 * Articles not read from the spool since the last stats line, and for
 * the whole batch file: gone (expired), bad (corrupt entry), and spool
 * errors (kept in the queue).
 */
int GoneCnt, BadCnt, SpoolErrCnt;
int GoneTotal, BadTotal, SpoolErrTotal;
unsigned int LogAfterCount; /* next OfferedTotal to log a mark at (-l), set per pass */
int CloseReopenCount = -1;
int KillFd = -1;
int WritesLosing = 0;
time_t TimeNow;			/* Very rough estimate of current time */
int TimeCounter = 100000;

/*
 * added to support compression, cmsedore@maxwell.syr.edu 12/4/97
 */


#define COMPRESS_OFF 0
#define COMPRESS_ON  1

int CompressMode = COMPRESS_OFF;
int CompressOn = 0;

int32 CompressedBytes = 0;
int32 RawBytes = 0;
int32 CompressedBytesTotal = 0;
int32 RawBytesTotal = 0;
z_stream Z_Strm;
int CompressBufInPos = 0;
char CompressBufIn[8192]; 
char CompressBufOut[8192]; 
int CompressNextFlush = 0;

char *HostName = NULL;
char *OutboundIpName = NULL;
char *BatchFileCtl = NULL;
char CurrentBatchFile[1024];
#define QLINESIZE	1024	/* a queue line, as read into the batch loop's buf */
char LastErrBuf[256];
int CBFIndex;
int BatchSeq = -1;
int NumBatches = 1;
int ConnLife = 0;
int RotatedBatch = 0;
int IdleRetire = 0;
int OrphanRetire = 0;	/* our label left dnewsfeeds (or isn't realtime) */
time_t ProcessStarted = 0;
time_t LastHandoff = 0;	/* last kept queue rotation (or session start) */
time_t ConnectedAt = 0;	/* connectTo(): when it made the connection */
int FirstOffer = -1;	/* its age in seconds at the first offer, -1: none yet */
int HeaderSize = 0;
int NotifyFd = -1;
int NotifyLockFd = -1;
int IPTOS=0;
time_t LastNotify = 0;
time_t LastFeedData = 0;

volatile sig_atomic_t TermFlag;
/*
 * connectAddr() waits for a greeting (GreetWait): SIGALRM, the -t alarm
 * where there is no poll(), then closes KillFd and sets GreetTimedOut,
 * which fails only that address, instead of setting TermFlag.
 */
static volatile sig_atomic_t GreetWait;
static volatile sig_atomic_t GreetTimedOut;
static int PeerWait(void);
static int modeRefused(int code, const char *line);

FeedStats	*Stats;
FeedStats	*HostStats;

int OurMs;
int TheirMs;
int MsCount;

int OurMsTotal;
int TheirMsTotal;
int MsCountTotal;
int WouldHaveRefiled;	/* realtime: entries not sent, which keep the queue file */
static int QueueReadError;	/* read() of this queue file failed: it stays as it is */
/*
 * Where the line of the entry in main()'s buf begins in the realtime queue
 * file, for markQueueLine(); -1: the input is not a realtime queue file.
 * An entry the peer deferred, or that a lost connection made a retry, keeps
 * the place of its line in the file.
 */
static off_t QueueLineOff = -1;
static int QueueMarkError;	/* a mark in this queue file failed and is logged */
static int PassDone;		/* readline() does not wait for more lines (-r) */
int HasStatusLine;

void sigTerm(int sigNo);
static time_t monotonicSeconds(void);
static int FeedLabelGone(void);
static void closeOutboundSession(int cfd);
static int removeSameFile(int dfd, const char *name, const struct stat *st);

/* Expand only the batch-template syntax used by dspoolout.  A literal percent
 * is written as %% and a sequence template has exactly one %d conversion,
 * optionally with a zero flag and width up to 20. Never pass it to printf.
 */
static int
ExpandBatchFile(char *dst, size_t dstSize, const char *batchTemplate, int sequence)
{
	const char *p = batchTemplate;
	size_t used = 0;
	int conversions = 0;

	if (dstSize == 0)
		return (-1);
	/* Without a sequence, -b names the queue literally (often a feed label). */
	if (sequence < 0) {
		size_t length = strlen(batchTemplate);

		if (length >= dstSize)
			return (-1);
		memcpy(dst, batchTemplate, length + 1);
		return (0);
	}

	while (*p) {
		if (*p != '%') {
			if (used + 1 >= dstSize)
				return (-1);
			dst[used++] = *p++;
			continue;
		}
		++p;
		if (*p == '%') {
			if (used + 1 >= dstSize)
				return (-1);
			dst[used++] = '%';
			++p;
			continue;
		}
		{
			int zeroPad = 0;
			int width = 0;
			int haveWidth = 0;
			char number[64];
			int n;

			if (*p == '0') {
				zeroPad = 1;
				++p;
			}
			while (*p >= '0' && *p <= '9') {
				int digit = *p - '0';

				if (width > (20 - digit) / 10)
					return (-1);
				width = width * 10 + digit;
				if (width > 20)
					return (-1);
				haveWidth = 1;
				++p;
			}
			if (*p != 'd' || sequence < 0 || ++conversions != 1)
				return (-1);
			if (!haveWidth && !zeroPad)
				n = snprintf(number, sizeof(number), "%d", sequence);
			else if (zeroPad)
				n = snprintf(number, sizeof(number), "%0*d", width, sequence);
			else
				n = snprintf(number, sizeof(number), "%*d", width, sequence);
			if (n < 0 || (size_t)n >= sizeof(number) ||
			    (size_t)n >= dstSize - used)
				return (-1);
			memcpy(dst + used, number, n);
			used += n;
			++p;
		}
	}
	if ((sequence >= 0) != (conversions == 1))
		return (-1);
	dst[used] = '\0';
	return (0);
}

void
Usage(char *progname)
{
    printf("Usage: %s -b batchfile -h hostname\n", progname);
    puts(
	    "-A[levels]      - turn on article logging, default all\n"
	    "                  levels is either all or comma-separated list\n"
	    "                  of accept,reject,defer,refuse,error,gone\n"
	    "-B ip           - set source ip address for outbound connections\n"
	    "-b batchfile    - specify batchfile\n"
	    "-b template%d   - template: %% is literal %; one %d sequence conversion\n"
	    "-c #            - close-reopen-after, default 1000\n"
	    "-D              - detect delete-out-from-under\n"
	    "-d[#]           - debug option\n"
	    "-H              - (header only) incl Bytes: hdr, pass body only for control msgs\n"
	    "-K #            - persistent realtime connection lifetime (seconds)\n"
	    "-h host         - specify remote host\n"
	    "-i              - disable streaming & streaming check\n"
	    "-L              - generate Lines: header\n"
	    "-l #            - log-after-count, default 1000\n"
	    "-M #            - set max concurrent stream transactions\n"
	    "-N #            - number of batchfiles to process, template mode\n"
	    "-o label        - enable feed notification from diablo\n"
	    "-P #            - specify remote port (default: 119)\n"
	    "-p              - input on stdin rather then file\n"
#ifdef IP_TOS
	    "-Q              - set TOS using IP_TOS\n"
#endif
	    "-n[op]          - NOP"
	    "-P #            - specify destination tcp port\n"
	    "-R #            - set receive buffer size\n"
	    "-r              - realtime feed\n"
	    "-S #            - starting sequence #, template mode (requires %d)\n"
	    "-s \"<24chars>\"  - /bin/ps argv space for status\n"
	    "-T #            - set transmit buffer size\n"
	    "-t #            - specify timeout, default 600s\n"
	    "-W #            - delay sending articles from the queue time\n"
	    "-w #            - reconnect-after-failure delay\n"
    );
    exit(1);
}

int
main(int ac, char **av)
{
    int i;
    int eNoBat = 0;
    int retainedCfd = -1;
    int keptFd = -1;		/* a queue file to read again after an error */
    int renamed = 0;		/* dspoolout had renamed it by then */
    int retire = 0;
    const char *configOverride = NULL;
    time_t cdflushTime;		/* runs on from one queue file to the next */
    int connectCount = 0;	/* transactions on this connection, which -K
				 * keeps from one queue file to the next */

    TimeNow = time(NULL);
    cdflushTime = TimeNow;
    OpenLog("newslink", (DebugOpt > 0? LOG_PERROR: 0) | LOG_NDELAY | LOG_PID);
    LoadDiabloConfig(ac, av);

    /* the file of dspoolout -f, for FeedLabelGone() */
    if (getenv("DSPOOLOUT_DNEWSFEEDS") != NULL)
	DNewsfeedsPat = getenv("DSPOOLOUT_DNEWSFEEDS");

    for (i = 1; i < ac; ++i) {
	char *ptr = av[i];

	ptr += 2;
	switch(ptr[-1]) {
	case 'A':
            StrnCpyNull(ArtLog, ((*ptr) ? ptr: "all"), sizeof(ArtLog));
            break;
	case 'B':
	    if (*ptr == 0)
		ptr = av[++i];
	    OutboundIpName = strdup(SanitiseAddr(ptr));
	    break;
	case 'b':
	    BatchFileCtl = (*ptr) ? ptr : av[++i];
	    break;
	case 'C':
	    configOverride = (*ptr) ? ptr : av[++i];
	    break;
	case 'c':
	    CloseReopenAfter = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'D':
	    DeleteDetectOpt = 1;
	    break;
	case 'd':
	    DebugOpt = (*ptr) ? strtol(ptr, NULL, 0) : 1;
	    break;
	case 'f':
	    TailOpt = 1;	/* sit on tailable file XXX	*/
	    break;
	case 'H':
	    HeaderOnlyFeed = 1;
	    if (*ptr == 'B')
		KeepBytes = 1;
	    break;
	case 'h':
	    HostName = (*ptr) ? ptr : av[++i];
	    break;
	case 'i':
	    TryStreaming = 0;
	    break;
	case 'I':
	    NoCheckOpt = 1;
	    break;
	case 'K':
	    ConnLife = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'L':
	    GenLinesHeader = 1;
	    break;
	case 'l':
	    LogAfter = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'M':
	    MaxStream = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    if (MaxStream > MAXSTREAM)
		MaxStream = MAXSTREAM;
	    NumStream = MaxStream;
	    break;
	case 'N':
	    NumBatches = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'n':
	    /* NOP */
	    break;
	case 'o':
	    NotifyOpt = (*ptr) ? ptr : av[++i];
	    break;
	case 'P':
	    Port = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'p':
	    PipeOpt = 1;	/* input from pipe 	*/
	    break;
	case 'Q':
	    IPTOS = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'R':
	    RxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'r':
	    RealTimeOpt = (*ptr) ? strtol(ptr, NULL, 0) : -1;
	    break;
	case 'S':
	    BatchSeq = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 's':
	    ptr = (*ptr) ? ptr : av[++i];
	    SetStatusLine(ptr, strlen(ptr));
	    HasStatusLine = 1;
	    break;
	case 'T':
	    TxBufSize = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    if (TxBufSize != 0 && TxBufSize < 512)
	        TxBufSize = 512;
	    break;
	case 't':
	    Timeout = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'V':
	    PrintVersion();
	    break;
	case 'W':
	    DelayTime = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
	case 'w':
	    WaitTime = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
	    break;
        case 'Z':
            CompressMode = strtol(((*ptr) ? ptr : av[++i]), NULL, 0);
            break;
	default:
	    Usage(av[0]);
	    break;
	}
    }

    /*
     * note: must be large enough to hold check responses that
     * may become pending while we are transmitting an article.
     */
    if (RxBufSize != 0 && RxBufSize < STREAMROOM * (MAXMSGIDLEN + 64))
	RxBufSize = STREAMROOM * (MAXMSGIDLEN + 64);

    CloseReopenCount += CloseReopenAfter;

    if (ConnLife < 0 || (ConnLife > 0 && !RealTimeOpt)) {
	Usage(av[0]);
    }
    /* Persistence uses a time limit, not -c's article-count reconnect. */
    if (ConnLife > 0)
	CloseReopenCount = -1;

    if (BatchFileCtl == NULL || HostName == NULL || i > ac) {
	Usage(av[0]);
    }

    {
        char testFile[sizeof(CurrentBatchFile)];
        if (ExpandBatchFile(testFile, sizeof(testFile), BatchFileCtl, BatchSeq) < 0) {
            dl_logit("invalid or too long batchfile template: %s", BatchFileCtl);
            exit(1);
        }
    }

    rsignal(SIGPIPE, SIG_IGN);
    rsignal(SIGHUP, sigTerm);
    rsignal(SIGINT, sigTerm);
    rsignal(SIGTERM, sigTerm);
    rsignal(SIGALRM, sigTerm);

    cdinit();

    /* for shuffleAddrs(): dnewslinks started together need other seeds */
    {
	struct timeval tv;

	gettimeofday(&tv, NULL);
	srandom((unsigned int)tv.tv_sec ^ ((unsigned int)tv.tv_usec << 10) ^
					((unsigned int)getpid() * 100));
    }

    Stats = (FeedStats *)malloc(sizeof(FeedStats));
    if (Stats == NULL) {
	logit(LOG_CRIT, "Unable to malloc stats memory");
	exit(1);
    }
    snprintf(Stats->hostname, sizeof(Stats->hostname), "%s", HostName);
    switch (DOpts.FeederRTStats) {
	case RTSTATS_NONE:
	    HostStats = NULL;
	    break;
	case RTSTATS_LABEL:
	    {
		char buf[255];
		char *p;
		strncpy(buf, BatchFileCtl, sizeof(buf) - 1);
		buf[sizeof(buf) - 1] = '\0';
		if ((p = strstr(buf, ".S%05d")) != NULL)
		    *p = 0;
		HostStats = FeedStatsFindSlot(buf);
	    }
	    break;
	case RTSTATS_HOST:
	    HostStats = FeedStatsFindSlot(HostName);
	    break;
    }

    if (*BatchFileCtl == 0) {
	dl_logit("batchfile is null!");
	exit(0);
    }

    /* Legacy realtime feeds still honor the historical -N batch limit.
     * -K opts in to time-based process lifetime and socket reuse instead.
     */
    while (ConnLife > 0 || --NumBatches >= 0) {
	time_t ddTime;
	time_t ddCount = 0;
	int fd;
	int cfd = -1;
	/* a realtime feed without -K at the last of its -N queue files */
	int lastBatch = (RealTimeOpt && ConnLife == 0 && NumBatches == 0);

	HeaderSize = 0;
	RotatedBatch = 0;
	IdleRetire = 0;
	QueueReadError = 0;
	PassDone = 0;

	Stats->SentStats.ConnectTotal = 0;
	Stats->SentStats.OfferedTotal = 0;
	LogAfterCount = LogAfter;	/* marks count from this pass's totals */
	Stats->SentStats.AcceptedTotal = 0;
	Stats->SentStats.RefusedTotal = 0;
	Stats->SentStats.RejectedTotal = 0;
	Stats->SentStats.DeferredTotal = 0;
	Stats->SentStats.DeferredFailTotal = 0;
	Stats->SentStats.RejectedBytesTotal = 0.0;
	Stats->SentStats.AcceptedBytesTotal = 0.0;
	GoneTotal = BadTotal = SpoolErrTotal = 0;

	Stats->SentStats.ConnectCnt = 0;
	Stats->SentStats.OfferedCnt = 0;
	Stats->SentStats.AcceptedCnt = 0;
	Stats->SentStats.RefusedCnt = 0;
	Stats->SentStats.RejectedCnt = 0;
	Stats->SentStats.DeferredCnt = 0;
	Stats->SentStats.DeferredFailCnt = 0;
	Stats->SentStats.RejectedBytes = 0.0;
	Stats->SentStats.AcceptedBytes = 0.0;
	GoneCnt = BadCnt = SpoolErrCnt = 0;

	CompressedBytes = 0;
	RawBytes = 0;
	CompressedBytesTotal = 0;
	RawBytesTotal = 0;

	OurMs = 0;
	TheirMs = 0;
	MsCount = 0;

	OurMsTotal = 0;
	TheirMsTotal = 0;
	MsCountTotal = 0;

	/*
	 * path_dqueue is a path pattern, expanded like everywhere else
	 * (it used to be the format string of this snprintf, so a '%' in
	 * it other than the one %s misread the arguments).
	 */
	CBFIndex = snprintf(CurrentBatchFile, sizeof(CurrentBatchFile), "%s/",
						PatExpand(DQueueHomePat));
	if (CBFIndex < 0 || CBFIndex >= (int)sizeof(CurrentBatchFile) - 32) {
	    dl_logit("queue directory path too long: %.64s...", PatExpand(DQueueHomePat));
	    exit(1);
	}

	if (ExpandBatchFile(CurrentBatchFile + CBFIndex,
	    sizeof(CurrentBatchFile) - CBFIndex, BatchFileCtl, BatchSeq) < 0) {
	    dl_logit("expanded batchfile path is too long");
	    exit(1);
	}
	if (BatchSeq >= 0)
	    ++BatchSeq;

	/*
	 * Open next batchfile.  If the open fails, we go onto the next
	 * batchfile.  However, if we are doing a realtime feed, we must
	 * deal with a race condition with diablo where the next realtime
	 * queue file may not yet exist.
	 */

	if (PipeOpt) {
	    fd = 0;
	    fstat(fd, &CurSt);
	} else if (keptFd >= 0) {
	    fd = keptFd;	/* CurSt and the lock are those of this file */
	    keptFd = -1;
	} else {
	    renamed = 0;
	    QueueMarkError = 0;
	    fd = open(CurrentBatchFile, O_RDWR | (RealTimeOpt ? O_CREAT : 0), 0600);
	    if (fd < 0) {
		if (eNoBat == 0) {
		    eNoBat = 1;
		    dl_logit("no batchfile");
		}
		/* Without -N's bounded iterations, do not spin on an
		 * unavailable realtime queue.  dspoolout can restart us.
		 */
		if (ConnLife > 0)
		    break;
		continue;
	    }

	    /*
	     * Lock batchfile
	     */
	    {
		struct stat st;

		if (xflock(fd, XLOCK_EX|XLOCK_NB) != 0) {
		    if (eNoBat == 0) {
			eNoBat = 1;
			dl_logit("batchfile already locked");
		    }
		    close(fd);

		    /*
		     * If we cannot get the lock and RealTimeOpt is
		     * set, we abort - someone else has a lock on the
		     * realtime file.  Otherwise we retry (w/ the next
		     * sequence number)
		     */

		    if (RealTimeOpt) {
			dl_logit("realtime batchfile already locked");
			break;
		    }
		    continue;
		}
		if (fstat(fd, &st) != 0) {
		    dl_logit("fstat failed: %s", strerror(errno));
		    exit(1);
		}
		if (st.st_nlink == 0) {
		    close(fd);
		    if (ConnLife > 0)
			break;
		    continue;
		}
		CurSt = st;
		eNoBat = 0;
	    }
	    fprintf(stderr, "%s\n", CurrentBatchFile);
	} /* pipeopt */

	WouldHaveRefiled = 0;

	Stats->SentStats.TimeStart = Stats->SentStats.DeltaStart =
					ddTime = time(NULL);
	if (HostStats != NULL && HostStats->SentStats.TimeStart == 0) {
	    LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
	    HostStats->SentStats.TimeStart = Stats->SentStats.TimeStart;
	    LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
	}

	/*
	 * Connect to remote, send news
	 */

	if (retainedCfd >= 0) {
	    cfd = retainedCfd;
	    retainedCfd = -1;
	} else {
	    cfd = connectTo(HostName, NULL, Port);
	    connectCount = 0;
	    if (cfd >= 0 && ConnLife > 0 && ProcessStarted == 0)
		ProcessStarted = monotonicSeconds();
	}
	if (cfd >= 0) {
	    char buf[QLINESIZE];
	    char relPath[QLINESIZE];
	    char msgId[QLINESIZE];
	    /* A queue pathname plus the four-character ".tmp" suffix. */
	    char path[sizeof(CurrentBatchFile) + sizeof(".tmp")];
	    off_t fileOff = 0;
	    int fileSize = 0;
	    int sentFileSize = 0;
	    int headOnly = 0;
	    time_t queuedTime = 0;
	    FILE *fo = NULL;
	    int bufInval = 1;
	    int bufAgain = 0;	/* buf is a deferred entry, sent again */
	    int loggedMark = 0;
	    int more = 0;
	    int deferbegin = 0;
	    int deferend = 0;
	    int keepOld = 0;	/* queue rewrite could not be opened */
	    int cSize = 0;
	    int qLines = -1;
	    /* We kept a list of defer requests (431, 436 response) and procedd
	     * it from time to time.
	     */
    	    char *deferbuf[MAXDEFER];
	    off_t deferoff[MAXDEFER];	/* QueueLineOff of each */

	    credtime(0);

	    if (PipeOpt)
		sprintf(path, "%s", CurrentBatchFile);
	    else
		sprintf(path, "%s.tmp", CurrentBatchFile);

	    stprintf("%s %s wait/in %d", HostName, CurrentBatchFile + CBFIndex, connectCount);

	    /*
	     * Loop if need to reconnect, there are pending streaming commands,
	     * or we can get a valid buffer.  Note that this allows us to halt
	     * readline() calls when we reach our streaming limit as well as to
	     * do a final-drain when we reach the end of the buffer.
	     */

	    for (;;) {

		if (TimeCounter++ >= 100)
		    TimeNow = time(NULL);

		/*
		 * If there is no active buffer and we have not reached
		 * our streaming limit, get next article to transmit, either
		 * from the defer buffer or read in another article control line.
		 */
		if (bufInval && 
		    StreamPend < NumStream - HiWaterMark && 
		    BytesPend < MAXPENDBYTES && !checkHolds()
		) {
		    if (DebugOpt > 1)
			printf("clear watermark\n");
		    HiWaterMark = 0;	/* reset WaterMark */
		    if (readretry(buf, sizeof(buf), &bufAgain) == 0) {
			/*
			 * Entries kept for a retry after a reconnect come
			 * first: a new entry takes the slot behind the
			 * pending ones, and that is free only once the
			 * retries before it have been read back.  A defer
			 * offered ahead of them went over a retry slot.
			 */
			bufInval = 0;
		    } else if (deferbegin < deferend &&
			(deferbegin || (deferend >= (MAXDEFER - MAXSTREAM)))) {
			/* We are at this moment clearing the defer backlog,
			 * or the defer buffer is full and it has to be
			 * cleared.
			 * We need to flush the defer queue some time before it 
			 * reaches its maximum capacity becase we might receive
			 * several 431 answers from the peer before reaching
			 * this point again.
			 */
			strncpy(buf, deferbuf[deferbegin], sizeof(buf) - 1);
			buf[sizeof(buf) - 1] = '\0';
			QueueLineOff = deferoff[deferbegin];
			zfreeStr(&SysMemPool, &deferbuf[deferbegin++]);
			bufInval = 0;
			bufAgain = 1;
		    } else {
			/* There are no defers to be processed, so try to get
			 * something from the input file.
			 */
			if (deferbegin > 0)
			    /* We have to reset deferbegin in case we are switching
			     * back from "process from defer queue" mode to "process
			     * from file" mode.
			     */
			    deferbegin = deferend = 0;
			if ((bufInval = readretry(buf, sizeof(buf), &bufAgain)) != 0)
			    bufInval = readline(fd, buf, sizeof(buf), TimeNow);
		    }
		}

		if (TimeCounter++ >= 100)
		    TimeNow = time(NULL);


		if (bufInval && StreamPend == 0 && deferbegin == 0 && deferend > 0) {
		    /* Start to begin spooling deferred articles at the end of 
		     * input file. Subsequent articles are retrieved by the 
		     * code above, but this test has to come after trying to
		     * read from file.
		     */
		    if (deferend < 20) {
			/* Sleep in case the defer queue is emptied at the end
			 * of input file, since in that case the defer might
			 * have happened just before. Alo, we don't need to
			 * wait if the defer queue already has a certain size.
			 * Note that infinite defer cycles cannot happen since 
			 * an article is put into the defer queue only once.
			 */
			sleep(5);
		    }
		    strncpy(buf, deferbuf[deferbegin], sizeof(buf) - 1);
		    buf[sizeof(buf) - 1] = '\0';
		    QueueLineOff = deferoff[deferbegin];
		    zfreeStr(&SysMemPool, &deferbuf[deferbegin++]);
		    bufInval = 0;
		    bufAgain = 1;
		}

		/*
		 * If there is nothing left to do, break out of the loop
		 */

		if (bufInval && StreamPend == 0)
		    break;

		/*
		 * Go.
		 */

		if (DebugOpt > 1)
		    printf("%s bufInval %d StreamPend %d/%d (%s)\n", dtstamp(),
					bufInval, StreamPend, NumStream,
					(bufInval) ? "?" : buf);

		if (!PipeOpt && (TimeNow - ddTime) > DDTIME) {
		    /*
		     * Check if queue file removed out from under us.  Stop
		     * processing if it has been.
		     */
		    struct stat st;

		    if (fstat(fd, &st) == 0 && st.st_nlink == 0) {
			if (DeleteDetectOpt || ddCount++ > 5) {
			    NumBatches = 0;
			    break;
			}
		    } else
			ddCount = 0;
		    ddTime = TimeNow;
		}

		if ((TimeNow - cdflushTime) > (CACHEFLUSHTIME / 3)) {
		    /*
		     * Flush old file handles
		     */
		    cdflush();
		    cdflushTime = TimeNow;
		}

		if (bufInval || 
		    extractFeedLine(buf, relPath, msgId, &fileOff, &fileSize,
					&headOnly, &queuedTime, &cSize, &qLines) == 0
		) {
		    int t;
		    char stage[MAXREASON], reason[MAXREASON];

		    /*
		     * If header-only feed line and this is not a header-only
		     * feed, we do not have enough data to pass this on as a
		     * normal article so skip it.
		     */

		    if (bufInval == 0 && headOnly && HeaderOnlyFeed == 0) {
			bufInval = 1;
			continue;
		    }

		    /*
		     * If this is a delayed feed, then wait until we are
		     * allowed to send it.
		     */
		    if (DelayTime && queuedTime) {
			int sleepTime = (queuedTime + DelayTime) - TimeNow;
			if (DebugOpt)
			    printf("sleep %u (%u,%u,%u)\n",
					sleepTime,
					DelayTime, (int)queuedTime, (int)TimeNow);
			if (sleepTime > 0)
			    sleep(sleepTime);
		    }

		    /*
		     * State processing.
		     */

		    stprintf("%s %s process %d", HostName, CurrentBatchFile + CBFIndex, connectCount);

		    if (bufInval)
			t = Transact(cfd, NULL, msgId, 0, 0, 0, -1, (deferbegin > 0), 0,
				     stage, reason, buf, &sentFileSize);
		    else {
			if (fileSize == 0) {
			    if (DebugOpt > 1)
				printf("%s instant expired article\n", dtstamp());
			    bufInval = 1;

			    continue;
			} else if (ArticleCheck(relPath) != SPOOL_OK) {
			    /*
			     * The spool file cannot be opened: do not offer
			     * the article, the peer would get an empty one.
			     * Expired, it is gone for good: dropped, not
			     * refiled or deferred.  On another error the
			     * entry stays in the queue.
			     */
			    if (spoolFaultNote(msgId, relPath, "pre-offer"))
				keepQueueLine(&fo, path, &keepOld, buf);
			    bufInval = 1;

			    continue;
			}
			if (FirstOffer < 0)
			    FirstOffer = (int)(monotonicSeconds() - ConnectedAt);
			t = Transact(cfd, relPath, msgId, fileOff, fileSize,
				     cSize, qLines,
				     (deferbegin > 0), bufAgain, stage, reason, buf,
				     &sentFileSize);
		    }

		    if (DebugOpt > 1)
			printf("%s Transaction result: %d %s", dtstamp(), t, (bufInval) ? "<ibuf-empty>\n" : buf);

		    stprintf("%s %s wait/in %d", HostName, CurrentBatchFile + CBFIndex, connectCount);

		    switch(t) {
		    case T_STREAMING:
			/*
			 * operation in progress, will return the real status
			 * later.
			 */
			break;
		    case T_ACCEPTED:
			++connectCount;
			++Stats->SentStats.AcceptedCnt;
			++Stats->SentStats.AcceptedTotal;
			if (HeaderOnlyFeed) {
			    Stats->SentStats.AcceptedBytes += (double)HeaderSize;
			    Stats->SentStats.AcceptedBytesTotal += (double)HeaderSize;
			} else {
			    Stats->SentStats.AcceptedBytes += (double)sentFileSize;
			    Stats->SentStats.AcceptedBytesTotal += (double)sentFileSize;
			}

			if (HostStats != NULL) {
			    LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
			    ++HostStats->SentStats.AcceptedCnt;
			    ++HostStats->SentStats.AcceptedTotal;
			    if (HeaderOnlyFeed) {
				HostStats->SentStats.AcceptedBytes += (double)HeaderSize;
				HostStats->SentStats.AcceptedBytesTotal += (double)HeaderSize;
			    } else {
				HostStats->SentStats.AcceptedBytes += (double)sentFileSize;
				HostStats->SentStats.AcceptedBytesTotal += (double)sentFileSize;
			    }
			    LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			}

			if (DebugOpt > 1)
			    printf("fileSize = %d, HeaderSize = %d, HeaderOnlyFeed = %d\n",
				fileSize, HeaderSize, HeaderOnlyFeed);
			doArtLog("accept", msgId, "accepted", stage, reason);
			break;
		    case T_REFUSED:
			++connectCount;
			++Stats->SentStats.RefusedCnt;
			++Stats->SentStats.RefusedTotal;
			if (HostStats != NULL) {
			    LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
			    ++HostStats->SentStats.RefusedCnt;
			    ++HostStats->SentStats.RefusedTotal;
			    LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			}
			doArtLog("refuse", msgId, "refused", stage, reason);
			break;
		    case T_DEFERIT:
			/* We need to store the entry for later, also behind
			 * those that are being sent again (a 431 to an offer
			 * from before).
			 * Drop it if the buffer is full (treat like reject)
			 */
			if (deferend < MAXDEFER) {
			    /*
			     * The peer has answered.  An entry is deferred
			     * only once, so this cannot go on for ever.
			     */
			    ++connectCount;
			    doArtLog("defer", msgId, "deferred", stage, reason);
			    deferbuf[deferend] = zallocStr(&SysMemPool, buf);
			    deferoff[deferend] = QueueLineOff;
			    if (deferbuf[deferend] != NULL)
				deferend++;
			    ++Stats->SentStats.DeferredCnt;
			    ++Stats->SentStats.DeferredTotal;
			    if (HostStats != NULL) {
				LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
				++HostStats->SentStats.DeferredCnt;
				++HostStats->SentStats.DeferredTotal;
				LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			    }
			    break;
			} else {
			    doArtLog("error", msgId, "error-deferqueuefull", stage, reason);
			    ++Stats->SentStats.DeferredFailCnt;
			    ++Stats->SentStats.DeferredFailTotal;
			    if (HostStats != NULL) {
				LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
				++HostStats->SentStats.DeferredFailCnt;
				++HostStats->SentStats.DeferredFailTotal;
				LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			    }
			}
			/* fall through - a defer that cannot be kept counts as rejected */
		    case T_REJECTED:
			++connectCount;
			++Stats->SentStats.RejectedCnt;
			++Stats->SentStats.RejectedTotal;
			if (HeaderOnlyFeed) {
			    Stats->SentStats.RejectedBytes += (double)HeaderSize;
			    Stats->SentStats.RejectedBytesTotal += (double)HeaderSize;
			} else {
			    Stats->SentStats.RejectedBytes += (double)sentFileSize;
			    Stats->SentStats.RejectedBytesTotal += (double)sentFileSize;
			}
			if (HostStats != NULL) {
			    LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
			    ++HostStats->SentStats.RejectedCnt;
			    ++HostStats->SentStats.RejectedTotal;
			    if (HeaderOnlyFeed) {
				HostStats->SentStats.RejectedBytes += (double)HeaderSize;
				HostStats->SentStats.RejectedBytesTotal += (double)HeaderSize;
			    } else {
				HostStats->SentStats.RejectedBytes += (double)sentFileSize;
				HostStats->SentStats.RejectedBytesTotal += (double)sentFileSize;
			    }
			    LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			}
			doArtLog("reject", msgId, "rejected", stage, reason);
			break;
		    case T_UNSENT:
			/*
			 * The peer answered the offer (238, 335): this was
			 * a transaction.
			 */
			++connectCount;
			/* fall through */
		    case T_UNOFFERED:
			/*
			 * The article could not be read when it was to be
			 * sent (SpoolFault).  buf holds its queue line.
			 */
			if (spoolFaultNote(msgId, NULL, stage))
			    keepQueueLine(&fo, path, &keepOld, buf);
			break;
		    case T_REQUEUE:
			++connectCount;
			keepQueueLine(&fo, path, &keepOld, buf);
			doArtLog("defer", msgId,
			    (PipeOpt && fo == NULL) ? "not kept" : "kept", stage, reason);
			break;
		    case T_FAILED:
		    case T_FAILEDEXIT:
			/*
			 * If failed, attempt to reconnect to remote.
			 * if failed+exit, exit out
			 */
			break;
		    default:
			/* should not occur */
			break;
		    }

		    /*
		     * Many INND's are setup to close a connection after a
		     * certain period of time.  Thus, a failure could be a
		     * normal occurance.  If we have already had at least one
		     * successfull transaction, we attempt to reconnect when
		     * this case occurs.  Also without one, if the connection
		     * had been idle before its first offer, as on a quiet
		     * realtime feed.  A new connection gets its offer at once:
		     * if that fails too, we give up, so a peer that closes
		     * every connection is not tried again and again.
		     */

		    if (t == T_FAILED || t == T_FAILEDEXIT) {
			if ((connectCount > 0 || FirstOffer >= IDLECLOSE) &&
				t != T_FAILEDEXIT && TermFlag == 0) {
			    dl_logit("Remote EOF, attempting to reconnect");
			    logStats("mark");
			    loggedMark = 1;
			    close(cfd);
			    clearCommandBuffer();
			    KillFd = -1;
			    credtime(OUR_DELAY);
			    {
				/*
				 * The entry in buf may be one of the pending
				 * streams.  Those come back through
				 * readretry(): offering buf again as well put
				 * it into slot 0, over the entry kept there
				 * for the retry.
				 */
				int inStream = !bufInval && StreamHolds(msgId);

				(void)RefilePendingStreams(NULL); /* retry */
				if (inStream)
				    bufInval = 1;
			    }
			    if ((cfd = connectTo(HostName, NULL, Port)) >= 0) {
			if (ConnLife > 0 && ProcessStarted == 0)
			    ProcessStarted = monotonicSeconds();
				connectCount = 0;
				if (CloseReopenCount > 0)
				    CloseReopenCount = Stats->SentStats.OfferedTotal +
							CloseReopenAfter;

				credtime(0);
				continue;
			    }
			    credtime(0);
			}

			/*
			 * reopen failed: termination, cleanup.  No replacement
			 * (lastBatch): the next dspoolout run tries the peer
			 * again.
			 */

			NumBatches = 0;
			lastBatch = 0;
			/* the queue file is locked until the end: no long wait for the reply to QUIT */
			if (Timeout <= 0 || Timeout > 2)
			    Timeout = 2;

			if (RealTimeOpt == 0) {
			    if (fo == NULL)
				fo = rewriteBatchFile(path, PipeOpt);
			    if (fo != NULL) {
				/*
				 * The entry in buf may be one of the pending
				 * streams, which are written back with their
				 * own flags: don't write it twice.
				 */
				int inStream = !bufInval && StreamHolds(msgId);

				(void)RefilePendingStreams(fo);
				if (!bufInval && !inStream)
				    putQueueLine(fo, buf);
			    } else {
				keepOld = 1;
			    }
			} else {
			    /*
			     * The pending and retry entries are counted at
			     * the end of the pass, once each; buf only when
			     * it is none of them.
			     */
			    if (!bufInval && !StreamHolds(msgId))
				++WouldHaveRefiled;
			}
			break; /* break out of for(EVER) */
		    }

		    /*
		     * buffer successfully dealt with, buffer is now invalid
		     */

		    bufInval = 1;

		    /*
		     * Bump transaction count
		     */

		    if (t != T_STREAMING && t != T_UNOFFERED && deferbegin == 0) {
			++Stats->SentStats.OfferedCnt;
			++Stats->SentStats.OfferedTotal;
			if (HostStats != NULL) {
			    LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
			    ++HostStats->SentStats.OfferedCnt;
			    ++HostStats->SentStats.OfferedTotal;
			    LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
			}
		    }

		    /*
		     * Log stats after specified count
		     */

		    /* -l 0: no marks; -l N: one after every N offered articles */
		    if (LogAfter > 0 && Stats->SentStats.OfferedTotal >= LogAfterCount) {
			loggedMark = 1;
			logStats("mark");
			LogAfterCount += LogAfter;
		    }

		    /*
		     * Close remote to allow remote logging to occur after
		     * specified count (doesn't work with streaming yet)
		     */

		    if (
			StreamMode == STREAM_OFF &&
			CloseReopenCount > 0 && 
			Stats->SentStats.OfferedTotal >= CloseReopenCount
		    ) {
			char *ptr;

			(void)RefilePendingStreams(NULL); /* retry */
			flushCompressBuffer(cfd);
			flushCommandBuffer(cfd);
			commandResponse(cfd, &ptr, "quit\r\n");
			close(cfd);
			KillFd = -1;
			clearCommandBuffer();
			credtime(OUR_DELAY);
			if ((cfd = connectTo(HostName, NULL, Port)) < 0) {
			    credtime(0);
			    break;
			}
			credtime(0);
			connectCount = 0;
			CloseReopenCount += CloseReopenAfter;
		    }
		} else {
		    if (buf[0] != '#')
			dl_logit("Buffer syntax error: %s", buf);
		    bufInval = 1;
		}

		/*
		 * If a signal occured during the transaction, break out of
		 * our loop.
		 */

		if (TermFlag) {
		    dl_logit("Terminated with signal");
		    break;
		}
	    } /* for(EVER) */

	    /*
	     * Final delta stats, only if we had
	     * previously logged marks, otherwise the
	     * mark stats will be the same as the final
	     * stats and we do not bother logging the mark.
	     */

	    if (loggedMark != 0)
		logStats("mark");

	    /*
	     * Rewrite batchfile, but only if not a realtime dnewslink.
	     */

	    if (RealTimeOpt == 0) {
		/*
		 * Entries kept for a retry after a reconnect are not
		 * pending: a stop between two of them leaves StreamPend 0.
		 */
		if (StreamPend || StreamRetry) {
		    if (fo == NULL)
			fo = rewriteBatchFile(path, PipeOpt);
		    if (fo) {
			(void)RefilePendingStreams(fo);
		    } else {
			keepOld = 1;
		    }
		}

		/*
		 * Entries the peer deferred (431, 436) and that were not retried
		 * yet go back into the queue with the unsent ones.
		 */
		if (deferbegin < deferend && fo == NULL) {
		    fo = rewriteBatchFile(path, PipeOpt);
		    if (fo == NULL)
			keepOld = 1;
		}
		while (deferbegin < deferend) {
		    if (fo != NULL)
			putQueueLine(fo, deferbuf[deferbegin]);
		    zfreeStr(&SysMemPool, &deferbuf[deferbegin++]);
		}

		/*
		 * At the end of the file buf still holds the last line that
		 * was handled (and written above), so only copy lines that
		 * were read.
		 */
		more = (readline(fd, buf, sizeof(buf), TimeNow) == 0);
		if (keepOld || QueueReadError) {
		    /*
		     * The rewrite file could not be opened while there was
		     * something to put into it, or the queue could not be
		     * read to its end (readline() has logged that): leave
		     * the old queue alone.
		     */
		    if (keepOld)
			dl_logit("Cannot write %s: %s, keeping the old queue",
						path, strerror(errno));
		    if (fo != NULL) {
			fclose(fo);
			fo = NULL;
			if (PipeOpt == 0)
			    remove(path);
		    }
		} else if (more || fo != NULL) {
		    struct stat st;
		    int writeFailed = 0;
		    int werr = 0;	/* errno of the first failure */

		    if (fo == NULL)
			fo = rewriteBatchFile(path, PipeOpt);
		    if (fo == NULL) {
			writeFailed = 1;
			werr = errno;
		    } else {
			if (more) {
			    do {
				putQueueLine(fo, buf);
			    } while (readline(fd, buf, sizeof(buf), TimeNow) == 0);
			}
			if (fflush(fo) != 0 || ferror(fo)) {
			    writeFailed = 1;
			    werr = errno;
			}
			/*
			 * The rewrite replaces the queue by rename: have
			 * its data on disk first, or a crash can leave the
			 * new name with an empty file.
			 */
			if (PipeOpt == 0 && RealTimeOpt == 0 && !writeFailed &&
			    fsync(fileno(fo)) != 0) {
			    writeFailed = 1;
			    werr = errno;
			}
			if (fclose(fo) != 0 && !writeFailed) {
			    writeFailed = 1;
			    werr = errno;
			}
			fo = NULL;
		    }
		    if (writeFailed) {
			/*
			 * A truncated rewrite must not replace the queue.
			 */
			dl_logit("Cannot write %s: %s, keeping the old queue",
				path, werr ? strerror(werr) : "write error");
			/* in pipe mode path is the queue itself */
			if (PipeOpt == 0)
			    remove(path);
		    } else if (QueueReadError) {
			/*
			 * The rewrite lacks the entries that could not be
			 * read, it must not replace the queue either.
			 */
			remove(path);
		    } else if (DeleteDetectOpt && 
			!PipeOpt && 
			!RealTimeOpt &&
			(fstat(fd, &st) != 0 || st.st_nlink == 0)
		    ) {
			/*
			 * If a queue file gets deleted out from under
			 * us, we don't try to rename the rewrite file back.
			 */
			remove(path);
			NumBatches = 0;
		    } else if (PipeOpt == 0 && RealTimeOpt == 0) {
			if (rename(path, CurrentBatchFile) != 0) {
			    dl_logit("Cannot rename %s to %s: %s, keeping the old queue",
					path, CurrentBatchFile, strerror(errno));
			    remove(path);
			}
		    }
		} else {
		    if (PipeOpt == 0 && RealTimeOpt == 0)
			remove(CurrentBatchFile);
		}
	    } else {
		/*
		 * A realtime queue is not rewritten: what was not sent
		 * (pending streams, deferred entries not sent again, entries
		 * kept by keepQueueLine(), lines not read) stays in the
		 * queue file.  A rotated file is removed only when nothing
		 * of it is left; otherwise it is kept, and dspoolout runs it
		 * again as a batch.
		 */
		int unread;

		/*
		 * Entries kept for a retry after a reconnect count too: a
		 * stop between two retries leaves them with StreamPend 0.
		 */
		if (StreamPend || StreamRetry)
		    WouldHaveRefiled += RefilePendingStreams(NULL);
		while (deferbegin < deferend) {
		    ++WouldHaveRefiled;
		    zfreeStr(&SysMemPool, &deferbuf[deferbegin++]);
		}
		/*
		 * Only look whether a line is left.  After the peer failed,
		 * readline() would wait for the next article or rotation,
		 * and the lock would keep the next dnewslink from the file.
		 */
		PassDone = 1;
		/* after a read error there may be more: do not remove the file */
		unread = (readline(fd, buf, sizeof(buf), TimeNow) == 0 ||
			QueueReadError);
		if (RotatedBatch) {
		    if (WouldHaveRefiled == 0 && !unread)
			AttemptRemoveRenamedFile(&CurSt, BatchFileCtl);
		    else
			dl_logit("rotated queue file kept: %d entries not sent%s",
			    WouldHaveRefiled, unread ? ", more lines not read" : "");
		}
		if (unread)
		    ++WouldHaveRefiled;
	    }

	    /*
	     * Final overall stats
	     */

	    Stats->SentStats.DeltaStart = Stats->SentStats.TimeStart;
	    Stats->SentStats.OfferedCnt = Stats->SentStats.OfferedTotal;
	    Stats->SentStats.AcceptedCnt = Stats->SentStats.AcceptedTotal;
	    Stats->SentStats.RefusedCnt = Stats->SentStats.RefusedTotal;
	    Stats->SentStats.RejectedCnt = Stats->SentStats.RejectedTotal;
	    Stats->SentStats.DeferredCnt = Stats->SentStats.DeferredTotal;
	    Stats->SentStats.DeferredFailCnt = Stats->SentStats.DeferredFailTotal;
	    GoneCnt = GoneTotal;
	    BadCnt = BadTotal;
	    SpoolErrCnt = SpoolErrTotal;
	    Stats->SentStats.RejectedBytes = Stats->SentStats.AcceptedBytesTotal;
	    Stats->SentStats.AcceptedBytes = Stats->SentStats.AcceptedBytesTotal;

	    OurMs += OurMsTotal;
	    TheirMs += TheirMsTotal;
	    MsCount += MsCountTotal;

            RawBytes += RawBytesTotal;
            CompressedBytes += CompressedBytesTotal;

	    /*
	     * be nice
	     */

	    if (cfd >= 0) {
		/* Queue handoff is safe only after readline confirmed rotation,
		 * every streaming response was collected, and no queue entry
		 * needs to be refiled.  Keep protocol/compression state intact.
		 */
		if (ConnLife > 0 && RotatedBatch && !TermFlag &&
		    NumBatches != 0 && StreamPend == 0 && StreamRetry == 0 &&
		    WouldHaveRefiled == 0 && !WritesLosing) {
		    time_t now = monotonicSeconds();
		    time_t since = now - (LastHandoff ? LastHandoff : ProcessStarted);

		    /* Retirement is only possible at a rotation, and the next
		     * one is about "since" seconds away.  Retire at the
		     * rotation nearest connlife rather than the first one after
		     * it: otherwise a worker started just after a rotation is a
		     * second short of connlife at each multiple and serves a
		     * whole extra rotation interval (connlife 60 gave ~120 s).
		     */
		    if ((now - ProcessStarted) + since / 2 >= ConnLife) {
			retire = 1;
			dl_logit("connlife expired; retiring after queue rotation");
		    } else {
			retainedCfd = cfd;
			LastHandoff = now;
		    }
		}
		if (IdleRetire) {
		    retire = 1;
		    if (OrphanRetire)
			dl_logit("label %s no longer a realtime feed in dnewsfeeds; retiring", BatchFileCtl);
		    else
			dl_logit("connlife expired; retiring with empty queue");
		}
		/*
		 * -N has run out at a rotation.  A replacement goes on with
		 * the active file at once, as after connlife: until the next
		 * dspoolout run nothing would read it, and that run renames
		 * it, so with nobatch its articles would never be sent.
		 */
		if (lastBatch && RotatedBatch && !TermFlag) {
		    retire = 1;
		    dl_logit("last queue file of this run (-N) done; retiring after queue rotation");
		}
		if (retainedCfd < 0)
		    closeOutboundSession(cfd);
		/* Preserve the original nonnegative cfd for outer-loop flow. */
	    }

	    logStats("final");

	} /* cfd=connectTo */

	if (fd > 0) {
	    /*
	     * After a read error on the active file a realtime dnewslink
	     * reads the same file again.  Wait first (-w, a second at
	     * least), or it connects to the peer hundreds of times a second
	     * as long as the error lasts.  The lock is held meanwhile, so
	     * dspoolout does not start another one.
	     */
	    if (QueueReadError && RealTimeOpt && !RotatedBatch &&
		!TermFlag && NumBatches != 0) {
		struct stat st;

		sleep(WaitTime > 0 ? WaitTime : 1);

		/*
		 * Read it through this descriptor: dspoolout can rename the
		 * file at any time, and with nobatch nobody else reads it
		 * then.  After a rename do so only once, or a lasting error
		 * would keep us from the new active file, and do not count
		 * that pass for -N, so that one is left for the new file.
		 */
		if (!renamed && fstat(fd, &st) == 0 && st.st_nlink != 0 &&
		    lseek(fd, 0, SEEK_SET) == 0) {
		    keptFd = fd;
		    renamed = (stat(CurrentBatchFile, &st) != 0 ||
			st.st_dev != CurSt.st_dev || st.st_ino != CurSt.st_ino);
		    NumBatches += renamed;
		}
	    }
	    readreset(fd);
	    if (keptFd < 0)
		close(fd);
	}
	if (cfd < 0 || TermFlag || retire || NumBatches == 0)
	    break;
    } /* while, on NumBatches */

    /* A saved socket must not survive an aborted next-queue open/lock. */
    if (retainedCfd >= 0)
	closeOutboundSession(retainedCfd);

    if (Logfd != NULL) fclose(Logfd);
    if (NotifyOpt != NULL) {
	RegisterNotify(NotifyOpt, 0);
	CloseNotify(&NotifyFd, &NotifyLockFd, NotifyOpt);
    }

    /* A clean retirement (connlife, or the end of -N) should not leave a
     * realtime feed unattended until the next run of dspoolout.  The queue
     * lock and connection have already been released.  Ask dspoolout to
     * launch just this label's realtime worker, rereading dnewsfeeds and
     * using its normal nonblocking queue-lock check.  Its -J mode does
     * not rotate queues or launch batch workers; cron remains the fallback
     * if fork/exec fails.  Never respawn on signals or failed connections.
     */
    if (retire && RealTimeOpt && !TermFlag && !OrphanRetire &&
	BatchSeq < 0 && !PipeOpt) {
	pid_t pid = fork();
	if (pid == 0) {
	    char binPath[1024];
	    char label[1024];
	    long fdLimit = sysconf(_SC_OPEN_MAX);
	    long inheritedFd;
	    DIR *fdDir;
	    int listed = 0;
	    int n;

	    /* P2 re-execs dspoolout from this long-lived worker.  Without
	     * closing inherited files, each replacement carries forward all
	     * article-cache, queue, log and socket descriptors, causing fd
	     * numbers to grow on every connlife cycle.  Keep stdio, which
	     * dspoolout uses for its configured cron-style output log.
	     */
	    /*
	     * Where the system lists our descriptors, close those: the
	     * limit can be a million and more (systemd units, containers),
	     * and a close() for each number delays the replacement.
	     */
	    if ((fdDir = opendir("/proc/self/fd")) != NULL) {
		den_t *den;

		errno = 0;
		while ((den = readdir(fdDir)) != NULL) {
		    char *end;

		    inheritedFd = strtol(den->d_name, &end, 10);
		    if (end == den->d_name || *end != 0)
			continue;
		    if (inheritedFd >= 3 && inheritedFd != dirfd(fdDir))
			close((int)inheritedFd);
		    errno = 0;
		}
		/* readdir() returns NULL at the end and on an error */
		listed = (errno == 0);
		closedir(fdDir);
	    }
	    if (!listed) {
		if (fdLimit < 0)
		    fdLimit = 1024;
		for (inheritedFd = 3; inheritedFd < fdLimit; ++inheritedFd)
		    close((int)inheritedFd);
	    }

	    n = snprintf(binPath, sizeof(binPath),
		"%s/dbin/dspoolout", NewsHome);
	    /* in one argument: a label may start with "-" */
	    snprintf(label, sizeof(label), "-J%s", BatchFileCtl);
	    if (n > 0 && (size_t)n < sizeof(binPath)) {
		if (configOverride != NULL)
		    execl(binPath, "dspoolout", "-C", configOverride,
			label, (char *)NULL);
		else
		    execl(binPath, "dspoolout", label, (char *)NULL);
	    } else {
		errno = ENAMETOOLONG;
	    }
	    dl_logit("realtime replacement failed: %s", strerror(errno));
	    _exit(127);
	}
	if (pid < 0)
	    dl_logit("realtime replacement fork failed: %s", strerror(errno));
    }
    exit(0);
}

/*
 * FeedLabelGone() - 1 if our label (the queue name) is no longer a realtime
 *		     feed in dnewsfeeds.  The file is reparsed only when its
 *		     mtime or inode changed; the first call just records them,
 *		     since dspoolout started us from the current file.  While
 *		     a file it includes is missing, it is tried once a minute.
 */
static int
FeedLabelGone(void)
{
    static time_t lastMtime = 0;
    static ino_t lastIno = 0;
    static int gone = 0;
    static time_t loaded = 0;
    struct stat st;

    if (BatchFileCtl == NULL ||
	stat(PatLibExpand(DNewsfeedsPat), &st) < 0)
	return(gone);
    if (lastMtime == 0) {
	lastMtime = st.st_mtime;
	lastIno = st.st_ino;
	return(0);
    }
    if (st.st_mtime != lastMtime || st.st_ino != lastIno ||
	(NewsFeedFailed && monotonicSeconds() - loaded >= 60)) {
	NewslinkInfo *li;

	lastMtime = st.st_mtime;
	lastIno = st.st_ino;
	loaded = monotonicSeconds();
	LoadNewsFeed(0, 1, NULL);
	/* without one of its files dnewsfeeds may just not show the label */
	if (!NewsFeedFailed) {
	    li = FeedLinkInfo(BatchFileCtl);
	    gone = (li == NULL || !li->li_RealTime);
	}
    }
    return(gone);
}

/*
 * monotonicMs() - milliseconds of CLOCK_MONOTONIC.  64-bit, because a 32-bit
 * long overflows after 24.8 days of uptime (and at once for time()).
 */
static long long
monotonicMs(void)
{
    struct timespec ts;

    if (clock_gettime(CLOCK_MONOTONIC, &ts) == 0)
	return((long long)ts.tv_sec * 1000LL + ts.tv_nsec / 1000000L);
    return((long long)time(NULL) * 1000LL);
}

/* Connection age is deliberately independent of queue rotation count. */
static time_t
monotonicSeconds(void)
{
    return((time_t)(monotonicMs() / 1000));
}

static void
closeOutboundSession(int cfd)
{
    char *ptr;

    commandResponse(cfd, &ptr, "quit\r\n");
    flushCompressBuffer(cfd);
    flushCommandBuffer(cfd);
    close(cfd);
    clearCommandBuffer();
    KillFd = -1;
    if (CompressOn > 0) {
	int r = deflateEnd(&Z_Strm);
	if (r != Z_OK)
	    logit(LOG_ERR, "deflateEnd error: %s", Z_Strm.msg);
	CompressOn = 0;
    }
}

void
setSocketOptions(int fd)
{
    if (fd >= 0) {
	int on = 1;

	/*
	 * Make sure keepalive is turned on to prevent infinite hangs
	 */
	setsockopt(fd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on));

	/*
	 * Set the transmit and receive buffer size
	 */
	if (TxBufSize) {
	    if (setsockopt(fd, SOL_SOCKET, SO_SNDBUF, (void *)&TxBufSize, sizeof(TxBufSize)) < 0) {
		logit(LOG_ERR, "setsockopt fd %d failed: %s", fd, strerror(errno));
	    }
	}
	if (RxBufSize) {
	    if (setsockopt(fd, SOL_SOCKET, SO_RCVBUF, (void *)&RxBufSize, sizeof(RxBufSize)) < 0) {
		logit(LOG_ERR, "setsockopt fd %d failed: %s", fd, strerror(errno));
	    }
	}

#ifdef IP_TOS
	/* Set TOS */
	if (IPTOS > 0)
	    setsockopt(fd, IPPROTO_IP, IP_TOS, (char *) &IPTOS, sizeof(IPTOS));
#endif
    }

}

/*
 * Connecting to the peer (D-341).
 *
 * Every connectTo() looks the peer's name up again and tries each of its
 * addresses once, in random order within each family (shuffleAddrs()), the
 * address of the last connection that worked first while it is still
 * listed; when the lookup
 * fails after such a connection, that address alone (and the bindaddress's
 * addresses of then).  One connect()
 * may take ConnectWait() seconds, so an address that does not answer at all
 * (a path that drops the SYN) costs that long instead of the kernel's SYN
 * timeout (FreeBSD net.inet.tcp.keepinit 75 s, Linux about 127 s) before
 * the next one is tried.  With a bindaddress (-B) each address is connected
 * from a local address of its own family; an address with no local address
 * of its family is skipped.  An address whose greeting is not 200 or 201
 * (400, 502 from a peer that knows only our other address, or none within
 * -t) fails like one that does not answer, and the next one is tried; a
 * failure after a good greeting (MODE STREAM, MODE COMPRESS, MODE HEADFEED)
 * ends the attempt as before.  A realtime feed (-r) goes over the list up
 * to CONNECT_PASSES times, WaitTime (-w) apart, but starts no further pass
 * once the greetings it waited for in vain add up to -t (a peer that
 * accepts and never greets would cost passes x addresses x -t); a batch
 * run makes one pass.
 *
 * A later improvement would be RFC 8305 (Happy Eyeballs): alternate the
 * families in the list, and start the next connect() before the previous
 * one has given up.
 */

#define CONNECT_WAIT	10	/* seconds for one connect(), -t caps it */
#define CONNECT_PASSES	5	/* realtime: passes over the addresses	*/

typedef struct PeerAddr {
    struct sockaddr_storage pa_Addr;
    socklen_t	pa_Len;
    int		pa_Family;
} PeerAddr;

/*
 * ConnectWait() - how long one connect() may take, in seconds: CONNECT_WAIT,
 * or the inactivity timeout (-t) if that is shorter.
 */
static int
ConnectWait(void)
{
    if (Timeout > 0 && Timeout < CONNECT_WAIT)
	return(Timeout);
    return(CONNECT_WAIT);
}

static const char *
familyName(int family)
{
    switch (family) {
    case AF_INET:
	return("inet");
#ifdef INET6
    case AF_INET6:
	return("inet6");
#endif
    }
    return("unknown");
}

/*
 * lookupAddrs() - all the addresses of name, with port (0 and passive for a
 * local bind address), in the resolver's order, in *list (malloc()ed, for
 * the caller to free()).  Returns their number, or -1 with the reason in
 * *why and *list NULL.
 */
static int
lookupAddrs(const char *name, int port, int passive, PeerAddr **list, const char **why)
{
    PeerAddr *pa = NULL;
    int n = 0;
    int max = 0;
#ifdef INET6
    struct addrinfo hints;
    struct addrinfo *res0 = NULL;
    struct addrinfo *res;
    char p[16];
    int error;

    memset(&hints, 0, sizeof(hints));
    hints.ai_family = PF_UNSPEC;
    hints.ai_socktype = SOCK_STREAM;
    if (passive)
	hints.ai_flags = AI_PASSIVE;
    snprintf(p, sizeof(p), "%d", port);
    *list = NULL;
    error = getaddrinfo(name, passive ? NULL : p, &hints, &res0);
    if (error != 0) {
	*why = gai_strerror(error);
	return(-1);
    }
    for (res = res0; res != NULL; res = res->ai_next)
	++max;
    if (max > 0 && (pa = calloc(max, sizeof(*pa))) == NULL) {
	freeaddrinfo(res0);
	*why = "out of memory for the address list";
	return(-1);
    }
    for (res = res0; res != NULL && n < max; res = res->ai_next) {
	if ((res->ai_family != AF_INET && res->ai_family != AF_INET6) ||
	    res->ai_addrlen > sizeof(pa[n].pa_Addr))
	    continue;
	memset(&pa[n], 0, sizeof(pa[n]));
	memcpy(&pa[n].pa_Addr, res->ai_addr, res->ai_addrlen);
	pa[n].pa_Len = res->ai_addrlen;
	pa[n].pa_Family = res->ai_family;
	++n;
    }
    freeaddrinfo(res0);
#else
    struct hostent *hent = gethostbyname(name);
    struct sockaddr_in sin;
    int i;

    *list = NULL;
    memset(&sin, 0, sizeof(sin));
    sin.sin_family = AF_INET;
    sin.sin_port = htons(port);
    if (hent != NULL && hent->h_addrtype == AF_INET) {
	while (hent->h_addr_list[max] != NULL)
	    ++max;
    } else if (IsIpAddr((char *)name)) {
	max = 1;
    }
    if (max > 0 && (pa = calloc(max, sizeof(*pa))) == NULL) {
	*why = "out of memory for the address list";
	return(-1);
    }
    if (hent != NULL && hent->h_addrtype == AF_INET) {
	for (i = 0; hent->h_addr_list[i] != NULL && n < max; ++i) {
	    memmove(&sin.sin_addr, hent->h_addr_list[i], sizeof(sin.sin_addr));
	    memset(&pa[n], 0, sizeof(pa[n]));
	    memcpy(&pa[n].pa_Addr, &sin, sizeof(sin));
	    pa[n].pa_Len = sizeof(sin);
	    pa[n].pa_Family = AF_INET;
	    ++n;
	}
    } else if (IsIpAddr((char *)name)) {
	sin.sin_addr.s_addr = inet_addr(name);
	memset(&pa[n], 0, sizeof(pa[n]));
	memcpy(&pa[n].pa_Addr, &sin, sizeof(sin));
	pa[n].pa_Len = sizeof(sin);
	pa[n].pa_Family = AF_INET;
	++n;
    } else {
	*why = "host not found";
	return(-1);
    }
#endif
    if (n == 0) {
	free(pa);
	*why = "no inet or inet6 address";
	return(-1);
    }
    *list = pa;
    return(n);
}

/*
 * shuffleAddrs() - put the n addresses of pa in random order within each
 * family, so that the dnewslinks of a peer with several addresses spread
 * over them: a resolver may return them in the same order every time.
 * An address only changes places with one of its own family, so IPv6 or
 * IPv4 comes first as the resolver says (RFC 6724).
 */
static void
shuffleAddrs(PeerAddr *pa, int n)
{
    int i;

    for (i = n - 1; i > 0; --i) {
	PeerAddr tmp;
	int same = 0;	/* addresses of pa[i]'s family in pa[0..i] */
	int pick;
	int j;

	for (j = 0; j <= i; ++j) {
	    if (pa[j].pa_Family == pa[i].pa_Family)
		++same;
	}
	/*
	 * Not the low bits of random(): on illumos they follow from the
	 * low bits of the seed alone, so with two addresses all the
	 * dnewslinks started in one second would make the same choice.
	 */
	pick = (random() >> 16) % same;
	for (j = 0; j < i; ++j) {
	    if (pa[j].pa_Family == pa[i].pa_Family && pick-- == 0)
		break;
	}
	tmp = pa[i];	/* j is i when the last of them was picked */
	pa[i] = pa[j];
	pa[j] = tmp;
    }
}

static int
sameAddr(const PeerAddr *a, const PeerAddr *b)
{
    return(a->pa_Len == b->pa_Len && a->pa_Family == b->pa_Family &&
	memcmp(&a->pa_Addr, &b->pa_Addr, a->pa_Len) == 0);
}

/*
 * waitConnect() - connect() fd to sa, waiting at most ConnectWait() seconds
 * (non-blocking connect(), then poll() for POLLOUT and SO_ERROR).  The socket
 * is in blocking mode again afterwards.  Returns 0, an errno value (also when
 * the socket's mode cannot be changed: the wait could not be bounded, or the
 * socket would stay non-blocking), or -1 when the wait ran out.
 */
static int
waitConnect(int fd, const struct sockaddr *sa, socklen_t len)
{
    int flags = fcntl(fd, F_GETFL);
    int err = 0;

    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0)
	return(errno > 0 ? errno : EINVAL);

    if (connect(fd, sa, len) == 0) {
	err = 0;
    } else if (errno == EINPROGRESS || errno == EALREADY || errno == EINTR) {
	long long deadline = monotonicMs() + ConnectWait() * 1000LL;

	for (;;) {
	    long long left = deadline - monotonicMs();
	    int pr;
#if USE_POLL
	    struct pollfd pfd;
#else
	    fd_set wfds;
	    struct timeval tv;
#endif

	    if (TermFlag) {
		err = EINTR;
		break;
	    }
	    if (left <= 0) {
		err = -1;
		break;
	    }
#if USE_POLL
	    pfd.fd = fd;
	    pfd.events = POLLOUT;
	    pfd.revents = 0;
	    pr = poll(&pfd, 1, (int)left);
#else
	    FD_ZERO(&wfds);
	    FD_SET(fd, &wfds);
	    tv.tv_sec = left / 1000;
	    tv.tv_usec = (left % 1000) * 1000;
	    pr = select(fd + 1, NULL, &wfds, NULL, &tv);
#endif
	    if (pr > 0) {
		socklen_t elen = sizeof(err);

		if (getsockopt(fd, SOL_SOCKET, SO_ERROR, (void *)&err, &elen) < 0)
		    err = errno;
		break;
	    }
	    if (pr == 0) {
		err = -1;
		break;
	    }
	    if (errno != EINTR) {
		err = errno;
		break;
	    }
	}
    } else {
	err = errno;
    }
    if (fcntl(fd, F_SETFL, flags) < 0 && err == 0)
	err = (errno > 0) ? errno : EINVAL;
    return(err);
}

/*
 * connectAddr() - a socket connected to the address pa of the peer, bound
 * to a local address of pa's family among the nba of ba (the bindaddress,
 * -B) when there are any, whose greeting (read with the -t timeout) is 200
 * or 201.  Returns it, or -1 after logging why this address failed and how
 * long it took: a refusing greeting (400, 502, ...) or none (the peer
 * closed, or -t ran out) fails the address like a failed connect(), so
 * that the next one is tried.  Returns -2 for an address skipped (no local
 * address of its family).  Every greeting wait is added to *greetMs
 * (connectTo() reads it only when every address of a pass failed).
 */
static int
connectAddr(const PeerAddr *pa, const PeerAddr *ba, int nba, long long *greetMs)
{
    char target[NI_MAXHOST + 16];
    const char *st = NetAddrToSt(0, (struct sockaddr *)&pa->pa_Addr, 1, 1, 1);
    long long t0 = monotonicMs();
    long long t1;
    long long ms;
    int fd;
    int err = 0;
    int code;
    int i;
    char *ptr = NULL;

    snprintf(target, sizeof(target), "%s", st ? st : "<unknown address>");
    LastErrBuf[0] = 0;	/* the greeting's reply goes there, as before */

    if (nba > 0) {
	for (i = 0; i < nba; ++i) {
	    if (ba[i].pa_Family == pa->pa_Family)
		break;
	}
	if (i == nba) {
	    dl_logit("%s %s connect: no local bind address of family %s (bindaddress %s), skipped",
			target, CurrentBatchFile + CBFIndex,
			familyName(pa->pa_Family), OutboundIpName);
	    return(-2);
	}
    }

    if ((fd = socket(pa->pa_Family, SOCK_STREAM, 0)) < 0) {
	dl_logit("%s %s connect: socket: %s", target,
			CurrentBatchFile + CBFIndex, strerror(errno));
	return(-1);
    }
    setSocketOptions(fd);

    if (nba > 0) {
	for (i = 0; i < nba; ++i) {
	    if (ba[i].pa_Family != pa->pa_Family)
		continue;
	    if (bind(fd, (struct sockaddr *)&ba[i].pa_Addr, ba[i].pa_Len) == 0)
		break;
	    err = errno;
	}
	if (i == nba) {
	    dl_logit("%s %s connect: local bind address %s failed: %s", target,
			CurrentBatchFile + CBFIndex, OutboundIpName, strerror(err));
	    close(fd);
	    return(-1);
	}
    }

    err = waitConnect(fd, (struct sockaddr *)&pa->pa_Addr, pa->pa_Len);
    if (err != 0) {
	ms = monotonicMs() - t0;
	if (err < 0) {
	    dl_logit("%s %s connect: no answer within %d s (%lld.%03lld s)", target,
			CurrentBatchFile + CBFIndex, ConnectWait(),
			ms / 1000, ms % 1000);
	} else {
	    dl_logit("%s %s connect: %s (%lld.%03lld s)", target,
			CurrentBatchFile + CBFIndex, strerror(err),
			ms / 1000, ms % 1000);
	}
	close(fd);
	return(-1);
    }

    /*
     * The greeting.  KillFd lets SIGALRM (the -t alarm where there is no
     * poll()) close the socket of a peer that never sends one; sigTerm()
     * has then closed fd and set GreetTimedOut (see GreetWait).
     */
    clearResponseBuf();
    clearCommandBuffer();
    KillFd = fd;
    GreetTimedOut = 0;
    GreetWait = 1;
    t1 = monotonicMs();
    code = commandResponse(fd, &ptr, NULL);
    GreetWait = 0;
    *greetMs += monotonicMs() - t1;
    if (GreetTimedOut) {
	fd = -1;	/* closed by sigTerm() */
	ptr = NULL;
	code = -1;
    }
    switch(code) {
    case OK_CANPOST:	/* innd	*/
    case OK_NOPOST:		/* nntpd may still allow news transfers */
	KillFd = -1;
	credreset();
	return(fd);
    default:
	break;
    }
    KillFd = -1;
    ms = monotonicMs() - t0;
    if (ptr != NULL) {
	dl_logit("%s %s connect: refused by the greeting: %.80s (%lld.%03lld s)",
			target, CurrentBatchFile + CBFIndex, ptr,
			ms / 1000, ms % 1000);
    } else if (TermFlag && !GreetTimedOut) {
	dl_logit("%s %s connect: greeting wait ended by a termination signal (%lld.%03lld s)",
			target, CurrentBatchFile + CBFIndex,
			ms / 1000, ms % 1000);
    } else if (TermFlag) {
	/* without poll() the read goes on after the signal until -t */
	dl_logit("%s %s connect: greeting wait ended by -t (%d s) after a termination signal (%lld.%03lld s)",
			target, CurrentBatchFile + CBFIndex, Timeout,
			ms / 1000, ms % 1000);
    } else if (Timeout <= 0) {
	dl_logit("%s %s connect: no greeting (closed) (%lld.%03lld s)",
			target, CurrentBatchFile + CBFIndex,
			ms / 1000, ms % 1000);
    } else {
	dl_logit("%s %s connect: no greeting (closed, or none within %d s) (%lld.%03lld s)",
			target, CurrentBatchFile + CBFIndex, Timeout,
			ms / 1000, ms % 1000);
    }
    stprintf("%s %s connect: err resp", HostName, CurrentBatchFile + CBFIndex);
    clearResponseBuf();
    clearCommandBuffer();
    if (fd >= 0)
	close(fd);
    return(-1);
}

int
connectTo(const char *hostName, const char *serviceName, int defPort)
{
    static PeerAddr Saved;	/* the address of the last connection that worked */
    static PeerAddr *SavedBa;	/* the bindaddress's addresses then */
    static int SavedNba = 0;
    static int HaveSaved = 0;
    PeerAddr *pa = NULL;	/* the peer's addresses, this pass */
    PeerAddr *ba = NULL;	/* the bindaddress's, this pass */
    int usedNba = 0;
    PeerAddr used;
    int fd = -1;
    int cfd = -1;
    static int ConnectCount;
    int pass;
    int passes = RealTimeOpt ? CONNECT_PASSES : 1;
    long long greetMs = 0;	/* waited for greetings that failed */

    (void)serviceName;	/* the port is defPort (-P) */

    WritesLosing = 0;

    clearResponseBuf();

    ++ConnectCount;

    stprintf("%s %s connect: %d", HostName, CurrentBatchFile + CBFIndex, ConnectCount);

    if (CompressOn > 0) {
	int r;
	if ((r = deflateEnd(&Z_Strm)) != Z_OK)
	    logit(LOG_ERR, "deflateEnd error: %s (at connect)", Z_Strm.msg);
    }
    CompressOn = 0;

    ++Stats->SentStats.ConnectCnt;
    ++Stats->SentStats.ConnectTotal;
    if (HostStats != NULL) {
	LockFeedRegion(HostStats, XLOCK_EX, FSTATS_OUT);
	++HostStats->SentStats.ConnectCnt;
	++HostStats->SentStats.ConnectTotal;
	LockFeedRegion(HostStats, XLOCK_UN, FSTATS_OUT);
    }

    stprintf("%s %s connect: %u", HostName, CurrentBatchFile + CBFIndex,
							Stats->SentStats.ConnectCnt);

    /*
     * One pass: look the peer (and the bindaddress) up again, then try
     * each address once.  See "Connecting to the peer" above.
     */
    memset(&used, 0, sizeof(used));
    for (pass = 1; !TermFlag && fd < 0 && pass <= passes; ++pass) {
	const char *why = "";
	int n;
	int nba = 0;
	int first = -1;
	int failed = 0;
	int skipped = 0;
	int i;
	int r;

	free(pa);
	free(ba);
	pa = ba = NULL;
	if (pass > 1) {
	    sleep(WaitTime);
	    if (TermFlag)
		break;
	}
	/*
	 * A lookup that fails (the resolver is down) after a connection that
	 * worked falls back to that connection's addresses, as when the
	 * name was looked up only once per process.
	 */
	n = lookupAddrs(hostName, defPort, 0, &pa, &why);
	if (n < 0 && HaveSaved && (pa = malloc(sizeof(*pa))) != NULL) {
	    dl_logit("hostname lookup failure: %s:%d: %s, trying the address of the last connection",
							hostName, defPort, why);
	    pa[0] = Saved;
	    n = 1;
	} else if (n < 0) {
	    dl_logit("hostname lookup failure: %s:%d: %s", hostName, defPort, why);
	    continue;
	}
	shuffleAddrs(pa, n);
	if (OutboundIpName != NULL) {
	    nba = lookupAddrs(OutboundIpName, 0, 1, &ba, &why);
	    if (nba < 0 && HaveSaved && SavedNba > 0 &&
		(ba = malloc(SavedNba * sizeof(*ba))) != NULL) {
		dl_logit("local bind address lookup failure: %s: %s, using its addresses of the last connection",
							OutboundIpName, why);
		memcpy(ba, SavedBa, SavedNba * sizeof(*ba));
		nba = SavedNba;
	    } else if (nba < 0) {
		dl_logit("local bind address lookup failure: %s: %s",
							OutboundIpName, why);
		continue;
	    }
	}
	if (HaveSaved) {
	    for (i = 0; i < n; ++i) {
		if (sameAddr(&pa[i], &Saved)) {
		    first = i;
		    break;
		}
	    }
	}
	if (first >= 0) {
	    if ((r = connectAddr(&pa[first], ba, nba, &greetMs)) >= 0) {
		fd = r;
		used = pa[first];
	    } else if (r == -2) {
		++skipped;
	    } else {
		++failed;
	    }
	}
	for (i = 0; fd < 0 && !TermFlag && i < n; ++i) {
	    if (i == first)
		continue;
	    if ((r = connectAddr(&pa[i], ba, nba, &greetMs)) >= 0) {
		fd = r;
		used = pa[i];
	    } else if (r == -2) {
		++skipped;	/* no local address of its family */
	    } else {
		++failed;
	    }
	}
	if (fd < 0 && !TermFlag) {
	    /*
	     * No further pass once the greetings waited for in vain add up
	     * to -t: a peer that accepts connections but does not greet
	     * would otherwise cost passes x addresses x -t.  100 ms short of
	     * -t counts too: a timer may end the wait a little early.
	     */
	    int more = (pass < passes &&
			!(Timeout > 0 && greetMs >= Timeout * 1000LL - 100));
	    char skip[32];

	    skip[0] = 0;
	    if (skipped > 0)
		snprintf(skip, sizeof(skip), " (%d skipped)", skipped);
	    stprintf("%s %s connect: fail", HostName, CurrentBatchFile + CBFIndex);
	    dl_logit("%s connect: all %d address%s of %s failed%s%s",
			CurrentBatchFile + CBFIndex, n, (n == 1) ? "" : "es",
			hostName, skip, more ? ", trying again" : "");
	    if (!more && pass < passes) {
		dl_logit("%s connect: no more passes: the greeting waits took %lld.%03lld s (-t %d)",
			CurrentBatchFile + CBFIndex, greetMs / 1000, greetMs % 1000,
			Timeout);
		break;
	    }
	} else if (fd >= 0 && failed > 0) {
	    const char *st = NetAddrToSt(0, (struct sockaddr *)&used.pa_Addr, 1, 1, 1);

	    dl_logit("%s %s connect: connected after %d failed address%s",
			st ? st : "<unknown address>", CurrentBatchFile + CBFIndex,
			failed, (failed == 1) ? "" : "es");
	}
	if (fd >= 0)
	    usedNba = nba;
    }
    free(pa);
    if (fd < 0) {
	free(ba);
	ba = NULL;
    }

    /*
     * Sometimes setting the transmit and receive buffer sizes prior to
     * the connect does not work, because the connect() overrides the 
     * parameters based on the destination route.  So, we do it here as well.
     */

    setSocketOptions(fd);

#ifdef TCP_NODELAY
    /*
     * Turn on TCP_NODELAY
     */
    if (fd >= 0) {
	int one = 1;
	setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, (void *)&one, sizeof(one));
    }
#endif

    HaveSaved = 0;

    if (fd >= 0) {
	/* connectAddr() has read the greeting (200 or 201) */
	cfd = fd;
	KillFd = cfd;
    }

    /*
     * Unless streaming is disabled, we attempt to turn on streaming.  If
     * it succeeds, we set the StreamMode to STREAM_RELOAD to resend any
     * queued streaming requests from a prior connection.
     */

    if (cfd >= 0) {
	char *ptr = NULL;
	char negotiated[255];

	negotiated[0] = 0;

	if (TryStreaming) {
	    int code;

	    ptr = NULL;
	    code = commandResponse(cfd, &ptr, "mode stream\r\n");
	    if (code == OK_STREAMOK) {
		StreamMode = STREAM_ON;
		strcat(negotiated,"streaming enabled");                
		dl_logit("connect: %s (streaming)", (ptr ? ptr : "<Unexpected EOF>"));
		stprintf("%s %s connect: stream", HostName, CurrentBatchFile + CBFIndex);
	    } else if (modeRefused(code, ptr)) {
		StreamMode = STREAM_OFF;
		strcat(negotiated,"streaming disabled");                
		dl_logit("connect: %s (nostreaming)", ptr);
		stprintf("%s %s connect: nostream", HostName, CurrentBatchFile + CBFIndex);
	    } else {
		/*
		 * Not a reply MODE STREAM has: lines left over from it
		 * would be read as the replies to IHAVE.  Close.
		 */
		StreamMode = STREAM_OFF;
		dl_logit("mode stream failed: %s", (ptr ? ptr : "<Unexpected EOF>"));
		stprintf("%s %s connect: mode stream failed", HostName,
					CurrentBatchFile + CBFIndex);
		clearCommandBuffer();
		KillFd = -1;
		close(cfd);
		cfd = -1;
		fd = -1;
		sprintf(LastErrBuf, "mode stream reply out of step");
	    }
	} else {
	    strcat(negotiated,"streaming disabled");                
	    dl_logit("connect (streaming disabled)");
	    stprintf("%s %s connect (streaming disabled)", HostName, CurrentBatchFile + CBFIndex);
	    StreamMode = STREAM_OFF;
	}

	/*
	 * added to support compression, cmsedore@maxwell.syr.edu 12/4/97
	 */
	if (cfd >= 0 && CompressMode > 0) {
	    int deflateOk;
	    int code;

	    /*
	     * Set the stream up before asking the peer: once it has agreed
	     * to compress we cannot go back to plain text, and a level zlib
	     * rejects (dnewsfeeds "compress 12") would make every write fail.
	     */
	    bzero(&Z_Strm, sizeof(Z_Strm));
	    deflateOk = (deflateInit(&Z_Strm, CompressMode) == Z_OK);
	    if (!deflateOk) {
		logit(LOG_ERR, "deflateInit error (level %d): %s, not using compression",
			CompressMode, Z_Strm.msg ? Z_Strm.msg : "failed");
		CompressMode = COMPRESS_OFF;
	    }
	    ptr = NULL;
	    code = deflateOk ? commandResponse(cfd, &ptr, "mode compress\r\n") : -1;
	    if (code == OK_COMPRESSOK) {
		CompressOn = 1;
		strcat(negotiated," compression enabled");
		dl_logit("connect: %s (%s)\n", (ptr ? ptr : "<Unexpected EOF>"),
								 negotiated);
	    } else if (!deflateOk || modeRefused(code, ptr) ||
		(code == 403 && ptr != NULL)) {
		/* 403: the Diablo feeder could not set up compression */
		if (deflateOk)
		    deflateEnd(&Z_Strm);
		CompressOn = 0;
		strcat(negotiated," compression disabled");
		CompressMode = COMPRESS_OFF;
		dl_logit("connect: (%s)\n", negotiated);
	    } else {
		/*
		 * Not a reply MODE COMPRESS has: close, as for MODE
		 * STREAM above.
		 */
		deflateEnd(&Z_Strm);
		CompressOn = 0;
		dl_logit("mode compress failed: %s", (ptr ? ptr : "<Unexpected EOF>"));
		stprintf("%s %s connect: mode compress failed", HostName,
					CurrentBatchFile + CBFIndex);
		clearCommandBuffer();
		KillFd = -1;
		close(cfd);
		cfd = -1;
		fd = -1;
		sprintf(LastErrBuf, "mode compress reply out of step");
	    }
	} else if (CompressMode <= 0) {
	    CompressMode = COMPRESS_OFF;
	    CompressOn = 0;
	}

	if (cfd >= 0)
	    stprintf("%s %s connect: %s", HostName, CurrentBatchFile + CBFIndex,
						negotiated);

	if (cfd >= 0 && HeaderOnlyFeed) {
	    switch(commandResponse(cfd, &ptr, "mode headfeed\r\n")) {
	    case OK_MODECMDOK:
		dl_logit("connect: %s (header feed only)", (ptr ? ptr : "<Unexpected EOF>"));
		stprintf("%s %s connect: headfeed", HostName,
					CurrentBatchFile + CBFIndex);
		break;
	    default:
		dl_logit("mode headfeed failed: %s",
					(ptr ? ptr : "<Unexpected EOF>"));
		stprintf("%s %s connect: mode headfeed failed", HostName,
					CurrentBatchFile + CBFIndex);
		clearCommandBuffer();
		KillFd = -1;
		close(cfd);
		cfd = -1;
		sprintf(LastErrBuf, "mode headfeed command failed");
		break;
	    }
	}
    }

    /*
     * clean up
     */

    if (cfd < 0) {
	if (LastErrBuf[0] == 0)
	    sprintf(LastErrBuf, "connect-timeout");
	/*
	 * A signal that asked us to terminate (it ended the connect wait)
	 * must not wait out the delay: with a large -w that takes minutes.
	 */
	if (!TermFlag)
	    sleep(WaitTime / 3);
    } else {
	int n;

	n = fcntl(cfd, F_GETFL);
	if (n < 0) {
	    dl_logit("getting socket flags: %s", strerror(errno));
	} else {
	    if (fcntl(cfd, F_SETFL, n | O_NONBLOCK) < 0) {
		dl_logit("setting O_NONBLOCK: %s", strerror(errno));
	    }
	}

	Saved = used;
	free(SavedBa);
	SavedBa = ba;		/* kept for a lookup that fails later */
	SavedNba = usedNba;
	ba = NULL;
	HaveSaved = 1;

	ConnectedAt = monotonicSeconds();
	FirstOffer = -1;
    }
    free(ba);

    KillFd = fd;
    return(cfd);
}

/*
 * modeRefused() - the reply to a MODE command is a one-line refusal
 * (unknown, not allowed), so the connection can go on without that
 * mode.  Any other reply, a line without a code, or no reply at all
 * (EOF, a failed write) is not: the caller closes the connection.
 */
static int
modeRefused(int code, const char *line)
{
    if (line == NULL)
	return(0);
    switch(code) {
    case ERR_NOAUTH:
    case ERR_COMMAND:
    case ERR_CMDSYN:
    case ERR_ACCESS:
    case ERR_FAULT:
	return(1);
    }
    return(0);
}

/*
 * spoolFaultNote() - count and log an article that could not be read
 * from the spool (SpoolFault).  Returns 1 if its queue entry is to be
 * kept: a spool error other than expiry may pass.
 */
int
spoolFaultNote(char *msgId, const char *relPath, const char *stage)
{
    const char *what;
    int keep = 0;

    switch (SpoolFault) {
    case SPOOL_GONE:
	what = "gone";
	++GoneCnt;
	++GoneTotal;
	break;
    case SPOOL_BAD:
	what = "bad";
	++BadCnt;
	++BadTotal;
	break;
    default:
	what = "spoolerr";
	keep = 1;
	if (SpoolErrTotal++ == 0)
	    dl_logit("cannot read %s%s%s from the spool: %s; kept in the queue",
		msgId, relPath ? " " : "", relPath ? relPath : "",
		strerror(SpoolErrno));
	++SpoolErrCnt;
	break;
    }
    if (DebugOpt)
	printf("%s %s not read from the spool (%s%s%s), not sent%s\n",
	    dtstamp(), msgId, what,
	    SpoolErrno ? ": " : "", SpoolErrno ? strerror(SpoolErrno) : "",
	    keep ? ", kept" : "");
    doArtLog(keep ? "error" : "gone", msgId, (char *)what, stage,
	SpoolErrno ? strerror(SpoolErrno) : "article not read from the spool");
    return(keep);
}

/*
 * putQueueLine() - write a queue line read by readline().  readline()
 * copies at most size - 1 bytes of a line and drops its newline when the
 * line is that long: add it, or the next line written is glued on and
 * lost at the next run.
 */
static void
putQueueLine(FILE *fo, const char *line)
{
    size_t len = strlen(line);

    fputs(line, fo);
    if (len > 0 && line[len - 1] != '\n')
	fputc('\n', fo);
}

/*
 * keepQueueLine() - put a queue line back into the queue: into the
 * rewrite of the batch file, which is opened if it is not open yet.  A
 * realtime feed cannot rewrite its queue: it counts the entry, and the
 * queue file is then kept at its rotation, for dspoolout to run again as
 * a batch (see main()).  The line gets its newline if readline() cut it.
 */
void
keepQueueLine(FILE **pfo, const char *path, int *keepOld, const char *line)
{
    if (RealTimeOpt) {
	++WouldHaveRefiled;
	return;
    }
    if (*pfo == NULL && *keepOld == 0)
	*pfo = rewriteBatchFile(path, PipeOpt);
    if (*pfo != NULL)
	putQueueLine(*pfo, line);
    else
	*keepOld = 1;
}

/*
 * Transact() - begin a streaming or non-streaming transaction, or
 *		complete a streaming transaction.
 */

int
Transact(int cfd, const char *relPath, char *msgId, off_t off, int size, int cSize, int lines, int defers, int again, char *stage, char *reason, char *buf, int *sentSize)
{
    int r = 0;
    static char *ptr = NULL;
    ArtMap am;

    if (sentSize)
	*sentSize = 0;

    StrnCpyNull(stage, "-", MAXREASON);
    StrnCpyNull(reason, "-", MAXREASON);
    /*
     * Handle streaming.  If r returns zero, we revert to the
     * old operation (this is only occurs if streaming is disabled).
     */

#ifdef NOTDEF
    if (StreamMode == STREAM_RELOAD) {
	StreamReload(cfd);
	StreamMode = STREAM_ON;
    }
#endif
    if (StreamMode == STREAM_ON) {
	r = StreamTransact(cfd, relPath, msgId, off, size, cSize, lines, defers, again, stage, reason, buf, sentSize);
	if (r)
	    return(r);
    }

    if (relPath == NULL)
	return(T_STREAMING);

    /*
     * This is necessary to guarentee sufficient receive buffer
     * space.
     */
    if (strlen(msgId) > MAXMSGIDLEN) {
	StrnCpyNull(stage, "pre-ihave", MAXREASON);
	StrnCpyNull(reason, "Message-ID too long", MAXREASON);
	return(T_REJECTED);
    }

    switch(commandResponse(cfd, &ptr, "ihave %s\r\n", msgId)) {
    case CONT_XFER:
	break;
    case ERR_XFERRJCT:
	/*
	 * 437 belongs to the article (RFC 3977 6.3.2), but some servers
	 * answer the offer with it: a one-line reject.
	 */
	r = T_REJECTED;
	break;
    case ERR_GOTIT:
	r = T_REFUSED;
	break;
    case ERR_XFERFAIL:
	/*
	 * 436 asks to try this article again later (RFC 3977 6.3.2), the
	 * connection goes on.  Handled as a 431 when streaming: defer the
	 * article once; one that was deferred already, or is answered while
	 * the deferred ones are sent again, is kept in the queue for a later
	 * run (keepQueueLine()).
	 */
	r = (defers || again) ? T_REQUEUE : T_DEFERIT;
	break;
    case ERR_ACCESS:
    case ERR_FAULT:
    case ERR_AUTHBAD:
    case ERR_GOODBYE:
	r = T_FAILEDEXIT;
	break;
    case ERR_NOAUTH:
    default:
	r = T_FAILED;
	break;
    }
    StrnCpyNull(stage, "ihave", MAXREASON);
    StrnCpyNull(reason, (ptr ? ptr : "<Unexpected EOF>"), MAXREASON);
    if (r == 0) {
	int unsent = 0;

	/*
	 * The article is read only now, so that an offer the peer
	 * refuses costs no read.  Its file was opened before the offer
	 * (ArticleCheck) and is still open in the cache, so expiry cannot
	 * take it away here.  If it still cannot be read (a corrupt entry,
	 * out of memory), the peer waits for an article after its 335 and
	 * IHAVE has no way to take the offer back: send an empty article,
	 * which the peer rejects, as innfeed does, and ignore the reply.
	 * Closing the connection instead would cost a reconnect, and the
	 * entry would come back and do it again.
	 */
	if (MapArticle(relPath, off, size, cSize, lines, &am) != SPOOL_OK) {
	    unsent = 1;
	    commandResponse(cfd, NULL, ".\r\n");
	} else {
	    r = DumpArticle(cfd, &am);
	    if (sentSize)
		*sentSize = size;
	}
	switch(commandResponse(cfd, &ptr, NULL)) {
	case OK_XFERED:
	    if (r == 0)
		r = T_ACCEPTED;
	    break;
	case ERR_GOTIT:
	    if (r == 0)
		r = T_REFUSED;
	    break;
	case ERR_XFERRJCT:
	    if (r == 0)
		r = T_REJECTED;
	    break;
	case ERR_XFERFAIL:
	    /* try again later, as for a 436 to the offer */
	    if (r == 0)
		r = (defers || again) ? T_REQUEUE : T_DEFERIT;
	    break;
	default:
	    if (r == 0)
		r = T_FAILED;
	    break;
	}

	StrnCpyNull(stage, "ihave-dump", MAXREASON);
	StrnCpyNull(reason, (ptr ? ptr : "<Unexpected EOF>"), MAXREASON);

	/*
	 * The peer's reply to an empty article says nothing about the
	 * article.
	 */
	if (unsent) {
	    StrnCpyNull(reason, "article not read from the spool, empty article sent", MAXREASON);
	    r = T_UNSENT;
	}
    }
    /* here these three come only from a final answer: 235, 435, 437 */
    if (r == T_ACCEPTED || r == T_REFUSED || r == T_REJECTED)
	markQueueLine(QueueLineOff, relPath, msgId);
    return(r);
}

/*
 * spoolArtPath() - the path of a queue entry's spool file, NULL if too long.
 */
const char *
spoolArtPath(const char *relPath)
{
    static char pathBase[PATH_MAX];
    int n;

    if (*relPath == '/')
	return(relPath);
    n = snprintf(pathBase, sizeof(pathBase), "%s/%s",
	PatExpand(SpoolHomePat), relPath);
    if (n < 0 || n >= (int)sizeof(pathBase)) {
	logit(LOG_ERR, "spool path too long: %s", relPath);
	return(NULL);
    }
    return(pathBase);
}

/*
 * ArticleCheck() - can the spool file of a queue entry be opened?
 * SPOOL_OK, or why not (SpoolFault).  Looked up in the open-file cache
 * that the article is read from later, so an article whose file is
 * still open (or opens now) can be sent.
 */
int
ArticleCheck(const char *relPath)
{
    const char *path = spoolArtPath(relPath);

    SpoolFault = SPOOL_OK;
    SpoolErrno = 0;
    if (path == NULL) {
	SpoolFault = SPOOL_BAD;
	return(SpoolFault);
    }
    return(cdcheck(path));
}

/*
 * MapArticle() - read a queue entry's article from the spool.  Returns
 * SPOOL_OK, or why it cannot be read (SpoolFault); then there is nothing
 * to release.
 */
int
MapArticle(const char *relPath, off_t off, int size, int cSize, int lines, ArtMap *am)
{
    const char *path = spoolArtPath(relPath);

    bzero(am, sizeof(*am));
    SpoolFault = SPOOL_OK;
    SpoolErrno = 0;
    if (path == NULL) {
	SpoolFault = SPOOL_BAD;
	return(SpoolFault);
    }
    am->am_Size = size;
    am->am_Lines = lines;
    if (DebugOpt > 1)
	printf("%s >> map %s %lld,%d\n", dtstamp(), relPath, (long long)off, size);
    am->am_Base = cdmap(path, off, &am->am_Size, cSize, lines, &am->am_MultiArtFile);
    if (am->am_Base == NULL) {
	if (SpoolFault == SPOOL_OK)
	    SpoolFault = SPOOL_ERR;
	if (DebugOpt > 1)
	    printf("%s >> (file not found or other error)\n", dtstamp());
	return(SpoolFault);
    }
    return(SPOOL_OK);
}

void
UnmapArticle(ArtMap *am)
{
    if (am->am_Base != NULL)
	free(am->am_Base);
    am->am_Base = NULL;
}

/*
 * wireWrite() - send art[b..e) of a wire format article as stored, the
 *		 rest of the article and its terminator, except that each
 *		 bare LF a "." follows goes out as CRLF and the "." is
 *		 stuffed (see WireBareLF()), so does a line of "." and a
 *		 bare LF (WireLoneDot()), and a bare LF before the
 *		 terminator goes out as CRLF.  stuffFirst: art[b] starts a
 *		 line after a bare LF that went out as CRLF, so a "." there
 *		 is stuffed too.  Returns 0 or -1.
 */
static int
wireWrite(int cfd, const char *art, int b, int e, int stuffFirst)
{
    int t = WireTerminator(art, b, e);
    int i;

    if (stuffFirst && b < t && art[b] == '.' &&
	    commandWrite(cfd, ".", 1, 1) < 0)
	return(-1);
    while ((i = WireBareLF(art, b, t, 1)) >= 0) {
	if (commandWrite(cfd, art + b, i - b, 1) < 0 ||
		(WireLoneDot(art, i) && commandWrite(cfd, ".", 1, 1) < 0) ||
		commandWrite(cfd, "\r\n.", (i + 1 < t && art[i + 1] == '.') ? 3 : 2, 1) < 0)
	    return(-1);
	b = i + 1;		/* a "." after the LF goes out next */
    }
    if (t < e && t > b && WireBareLF(art, t - 1, t, 0) >= 0) {
	if (commandWrite(cfd, art + b, t - 1 - b, 1) < 0 ||
		commandWrite(cfd, "\r\n", 2, 1) < 0)
	    return(-1);
	b = t;
    }
    return(commandWrite(cfd, art + b, e - b, 1));
}

/*
 * DumpArticle() - send an article read by MapArticle() and its
 * terminator, and release it.  Returns 0 or T_FAILED.
 */
int
DumpArticle(int cfd, ArtMap *am)
{
    char *ptr = am->am_Base;
    char *base = am->am_Base;
    int size = am->am_Size;
    int r = 0;
    int wasControl = 0;
    int haveLines = 0;
    int doBytes = 1;
    int wireFormat = 0;
    int artSize = 0;
    SpoolArtHdr ah;

    HeaderSize = 0;

    {
	int i;
	int b;
	int inHeaders = 1;
	int bareLF = 0;		/* the line before ended in a bare LF */

	if (DebugOpt > 1) {
	    printf("%s >> (article, %d bytes)\n", dtstamp(), size);
	}

	/*
	 * In terms of credtime, we assume that our reading
	 * of the file is instantanious.  I don't want to
	 * call gettimeofday() for each line!
	 */

	credtime(OUR_DELAY);

	artSize = size;

	/* a short entry (damaged spool or queue line) has no header to read */
	if (artSize >= (int)sizeof(ah))
	    bcopy(base, &ah, sizeof(ah));
	else
	    bzero(&ah, sizeof(ah));

	if (artSize > 24 && (uint8)ah.Magic1 == (uint8)STORE_MAGIC1 &&
				(uint8)ah.Magic2 == (uint8)STORE_MAGIC2) {
	    artSize -= ah.HeadLen;
	    ptr += ah.HeadLen;
	    wireFormat = 0;
	    if (ah.StoreType & STORETYPE_WIRE)
		wireFormat = 1; 
	} else {
	    wireFormat = 0;
	}

	/*
	 * A big wire format article goes out as stored in one write,
	 * unless it has a bare LF: then it goes out as a small one does,
	 * below (see WireBareLF()).
	 */
	if (wireFormat && !HeaderOnlyFeed && !GenLinesHeader &&
			!CompressOn &&
			artSize > CMDBUFFSIZE &&
			WireBareLF(ptr, 0, artSize, 0) < 0) {
	    if (writeLarge(cfd, ptr, artSize) < 0)
		r = T_FAILED;
	    UnmapArticle(am);
	    return(r);
	}

	for (i = b = 0; i < artSize; b = i) {
	    int e;	/* the end of the line's text, before its CRLF or LF */

	    /*
	     * in wire format the body goes out as stored, in a single
	     * write unless a bare LF needs a CR (wireWrite()).  bareLF:
	     * the empty line before it was a bare LF, which went out as
	     * CRLF, so a "." that starts the body was data: it is stuffed.
	     */

	    if (wireFormat && !inHeaders) {
		if (wireWrite(cfd, ptr, i, artSize, bareLF) < 0)
		    goto failed;
		i = artSize;
		continue;
	    }

	    /*
	     * if first character is a '.', escape it.  A wire format
	     * article is stuffed already, except in two places: after a
	     * bare LF, where a "." is data (RFC 3977 3.1.1), and a line of
	     * "." and a bare LF, in an article stored before the feeder
	     * took the dot off it.  The bare LF goes out as CRLF, so that
	     * "." would end the article; it goes out as ".." (not dropped:
	     * the feeder counted the line as a header line).
	     */

	    if (ptr[i] == '.' && (!wireFormat || bareLF ||
				(i + 1 < artSize && ptr[i + 1] == '\n')))
		if (commandWrite(cfd, ".", 1, 1) < 0)
		    goto failed;

	    /*
	     * dump the line without its LF (in wire format, without its
	     * CRLF or bare LF); CRLF follows below.
	     */

	    while (i < artSize && ptr[i] != '\n')
		++i;
	    e = i;
	    if (wireFormat && e > b && ptr[e - 1] == '\r')
		--e;
	    if (commandWrite(cfd, ptr + b, e - b, 1) < 0)
		goto failed;
	    bareLF = (wireFormat && i < artSize && e == i);

	    if (inHeaders) {
		HeaderSize += e - b;

		/* "Control:" alone: the command is on the next line */
		if (e - b >= 8 && strncasecmp(ptr + b, "Control:", 8) == 0)
		    wasControl = 1;
		if (e - b > 6 && strncasecmp(ptr + b, "Lines:", 6) == 0)
		    haveLines = 1;
		if (KeepBytes && e - b > 6 && strncasecmp(ptr + b, "Bytes:", 6) == 0)
		    doBytes = 0;
	    }

	    /*
	     * skip the LF. if i == artSize, we hit the end of the file
	     * without a terminating LF.  We don't have to do anything
	     * since we've already terminated the last line.
	     */
	    if (i < artSize)
		++i;

	    /*
	     * end of headers ?  The first empty line ends them (RFC 5322
	     * 2.1); in wire format it may end in CRLF or, as the feeder
	     * takes it, in a bare LF.  We include the blank line of the
	     * headers terminate in the output, but don't push the rest of
	     * the article.
	     *
	     * If the article is a control message, we push the whole thing
	     */
	    if (inHeaders && e == b) {
		/*
		 * the body lines: from the queue line (diablo counts them
		 * when the article comes in, D-174), so a header feed does
		 * not count them again; -1 for an older queue line.
		 */
		int lineCount = am->am_Lines;

		/*
		 * add Lines: header, if requested. note that we can only
		 * do so if we are going to otherwise discard the rest of
		 * the article (HeaderOnlyFeed and not control).
		 */
		if(HeaderOnlyFeed && GenLinesHeader &&
		   haveLines == 0 && wasControl == 0) {
		    char tmp[32];

		    if (lineCount < 0) {
			int j;

			/*
			 * an older queue line: count them here; a wire
			 * format article on the spool ends with the "."
			 * line, which is not one of them
			 */
			lineCount = 0;
			for (j = i; j < artSize; ++j) {
			    if (ptr[j] == '\n')
				++lineCount;
			}
			if (wireFormat && lineCount > 0 && artSize - i >= 3 &&
			    memcmp(ptr + artSize - 3, ".\r\n", 3) == 0 &&
			    (artSize - i == 3 || ptr[artSize - 4] == '\n'))
			    --lineCount;
		    }

		    snprintf(tmp, sizeof(tmp), "Lines: %d\r\n", lineCount);
		    if (commandWrite(cfd, tmp, strlen(tmp), 1) < 0)
			goto failed;
		    HeaderSize += strlen(tmp);
		}

		/*
		 * add Bytes: header, dreaderd needs it!  header feeds 
		 * *require* it, but non-header-only feeds can calculate it 
		 * themselves.  The body line count from the queue line
		 * follows the size, for the reader's overview :lines
		 * (D-174); an older dreaderd reads the size alone.
		 */
		if (HeaderOnlyFeed && doBytes) {
		    char tmp[48];
		    if (am->am_Lines >= 0)
			snprintf(tmp, sizeof(tmp), "Bytes: %d %d\r\n", artSize, am->am_Lines);
		    else
			snprintf(tmp, sizeof(tmp), "Bytes: %d\r\n", artSize);
		    if (commandWrite(cfd, tmp, strlen(tmp), 1) < 0)
			goto failed;
		    HeaderSize += strlen(tmp);
		}
		if (commandWrite(cfd, "\r\n", 2, 1) < 0)
		    goto failed;
		inHeaders = 0;
		if (HeaderOnlyFeed && wasControl == 0)
		    break;
	    } else {
		if (commandWrite(cfd, "\r\n", 2, 1) < 0)
		    goto failed;
	    }
	}
	if (CompressOn > 0)
	    flushCompressBuffer(cfd);
	credtime(THEIR_DELAY);
    }
    UnmapArticle(am);

    if (!wireFormat || (HeaderOnlyFeed && !wasControl))
	commandResponse(cfd, NULL, ".\r\n");

    return(r);
failed:
    UnmapArticle(am);
    return(T_FAILED);
}
	
#ifdef NOTDEF

/*
 * Handle streaming protocol
 *
 * StreamReload() - retransmit pending stream after disconnect/reconnect
 * StreamTransact() - normal stream state machine
 */

void
StreamReload(int cfd)
{
    int i;

    for (i = 0; i < MaxStream; ++i) {
	Stream *s = &StreamAry[i];

	if (s->st_State != STATE_EMPTY) {
	    commandResponse(cfd, NULL, "check %s\r\n", s->st_MsgId);
	    s->st_State = STATE_CHECK;
	}
    }
}

#endif

/*
 * The feedlog stage is still the "-" Transact() starts with (or empty):
 * the streaming code has not named the step yet.  The test used to be for
 * an empty string only, which the field never was, so a streaming feed
 * logged "-" for every article.
 */
#define STAGE_UNSET(st)	((st) != NULL && ((st)[0] == 0 || strcmp((st), "-") == 0))

int
StreamTransact(int cfd, const char *relPath, char *msgId, off_t off, int size, int cSize, int lines, int defers, int again, char *stage, char *reason, char *buf, int *sentSize)
{
    Stream *s;
    int r = T_STREAMING;

    /*
     * Another article to stream?
     */

    if (relPath) {
	if ((s = LocateStream(msgId, 0)) != NULL) {
	    StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
	    StrnCpyNull(reason, "No in stream", MAXREASON);
	    /*
	     * Not an answer of the peer: this line gets no mark.  The first
	     * one may still fail, and this one can name another copy.
	     */
	    return(T_REFUSED);
	}
	s = &StreamAry[StreamPend];
	s->st_MsgId  = zallocStr(&SysMemPool, msgId);
	s->st_RelPath   = zallocStr(&SysMemPool, relPath);
	s->st_QueueLine = zallocStr(&SysMemPool, buf);
	s->st_Off = off;
	s->st_Size = size;
	s->st_CompSize = cSize;
	s->st_Lines = lines;
	/*
	 * The reply comes later, when deferbegin may be reset already:
	 * the entry keeps whether it is a defer sent again.  It stays
	 * one when a lost connection made it a retry.  Not from defers: a
	 * retry sent during the replay may never have been deferred.
	 */
	s->st_Defers = again;
	s->st_LineOff = QueueLineOff;
	/*
	 * An older Diablo refuses an id of MAXMSGIDLEN octets (D-385): its
	 * 438 to CHECK names the id, its 501 to TAKETHIS does not and would
	 * fail the connection on every run.  See checkHolds().
	 */
	if (NoCheckOpt && strlen(msgId) < MAXMSGIDLEN) {
	    ArtMap am;

	    if (MapArticle(s->st_RelPath, s->st_Off, s->st_Size,
					s->st_CompSize, s->st_Lines, &am) != SPOOL_OK) {
		/* not offered: the slot is not taken */
		zfreeStr(&SysMemPool, &s->st_RelPath);
		zfreeStr(&SysMemPool, &s->st_MsgId);
		zfreeStr(&SysMemPool, &s->st_QueueLine);
		memset(s, 0, sizeof(Stream));
		StrnCpyNull(stage, "takethis-nocheck", MAXREASON);
		StrnCpyNull(reason, "article not read from the spool", MAXREASON);
		return(T_UNOFFERED);
	    }
	    commandResponse(cfd, NULL, "takethis %s\r\n", s->st_MsgId);
	    (void)DumpArticle(cfd, &am);
	    s->st_State = STATE_POSTED;
	    if (msgId && s->st_MsgId)
		StrnCpyNull(msgId, s->st_MsgId, 1024);
	    StrnCpyNull(stage, "takethis-nocheck", MAXREASON);
	} else {
	    commandResponse(cfd, NULL, "check %s\r\n", s->st_MsgId);
	    s->st_State = STATE_CHECK;
	}
	BytesPend += strlen(s->st_MsgId);
	++StreamPend;
	AveragePend = StreamPend * (1 - 0.98) + AveragePend * 0.98;
	if (StreamPend == NumStream) {
	    /*
	     * Drain by STREAMDRAIN, but never the whole window: with fewer
	     * slots the mark would stay above NumStream and nothing more
	     * would be read.
	     */
	    HiWaterMark = (NumStream > STREAMDRAIN) ? STREAMDRAIN : NumStream - 1;
	    if (DebugOpt > 1)
		printf("set watermark\n");
	}
    }

    /*
     * Should we wait for a response ?
     *
     * note: code has been written to allow for non-blocking reads in the 
     * future.  For now, we simply enforce the pipeline by ensuring the
     * receive buffer is large enough.
     *
     * check command response:	  OK_STRMCHECK, ERR_STRMCHECK, ERR_RESEND
     * takethis command response: OK_STRMTAKE,  ERR_STRMTAKE
     *				  (also ERR_RESEND, ERR_XFERRJCT: see below)
     * misc:			  ERR_GOODBYE
     */

    if ((relPath == NULL && StreamPend > 0) || 
	StreamPend >= NumStream - HiWaterMark
    ){
	char *ptr = NULL;
	Stream *s = NULL;
	int delMe = 0;

	switch(commandResponse(cfd, &ptr, NULL)) {
	case ERR_RESEND:
	    /*
	     * 431 to TAKETHIS is not in RFC 4644, but Diablo's feeder sends
	     * it (history busy or failed).  A one-line reply: defer the
	     * article once, as for CHECK below.  An article answered
	     * during replay, or one that was deferred already, is kept in
	     * the queue (the peer can take it on a later run, as innfeed
	     * requeues a deferral; 431 asks to try again later, RFC 4644
	     * 2.4).  A realtime feed keeps it by keeping its queue file
	     * (keepQueueLine()).
	     */
	    if ((s = LocateStream(ptr, STATE_POSTED)) != NULL) {
		delMe = 1;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, (s->st_Defers? "resend-stream": "stream"), MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
		if (sentSize)
		    *sentSize = s->st_Size;
		{
		    char cst[32];

		    r = (defers || s->st_Defers) ? T_REQUEUE : T_DEFERIT;
		    if (r == T_REQUEUE) {
			StrnCpyNull(buf, s->st_QueueLine, QLINESIZE);
		    } else {
			streamFlags(s, cst, sizeof(cst));
			/* buf is the caller's queue line buffer (QLINESIZE) */
			snprintf(buf, QLINESIZE, "%s %s %lld,%d %c%s\n", s->st_RelPath, s->st_MsgId,
			    (long long)s->st_Off, s->st_Size,
			    HeaderOnlyFeed ? 'H' : ' ', cst);
		    }
		}
		break;
	    }
	    if ((s = LocateStream(ptr, STATE_CHECK)) != NULL && !s->st_Defers) {
		char cst[32];
		delMe = 1;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, "stream", MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
		r = T_DEFERIT;
		streamFlags(s, cst, sizeof(cst));
		/* buf is the caller's queue line buffer (QLINESIZE) */
		snprintf(buf, QLINESIZE, "%s %s %lld,%d %c%s\n", s->st_RelPath, s->st_MsgId,
			(long long)s->st_Off, s->st_Size,
			HeaderOnlyFeed ? 'H' : ' ', cst);
		break;
	    }
	    /*
	     * A resend-later response to a check (RFC 4644 2.4.2) defers the
	     * article once.  Our rule for a second one: consider it to be the
	     * same as OK_STRMCHECK and let the 'takethis' statemachine deal
	     * with it.
	     */
	    /* fall through */
	case OK_STRMCHECK:
	    if ((s = LocateStream(ptr, STATE_CHECK)) != NULL) {
		ArtMap am;

		/*
		 * The article cannot be read after the CHECK (it went
		 * missing, or the entry is corrupt): send no TAKETHIS
		 * rather than an empty article.  CHECK replies are advisory
		 * (RFC 4644 2.4.2: the server must not rely on a TAKETHIS
		 * following a 238); innfeed drops a missing article here
		 * the same way.  buf gets the queue line, in case the entry
		 * is to be kept (SPOOL_ERR).
		 */
		if (MapArticle(s->st_RelPath, s->st_Off, s->st_Size,
					s->st_CompSize, s->st_Lines, &am) != SPOOL_OK) {
		    char cst[32];

		    delMe = 1;
		    r = T_UNSENT;
		    StrnCpyNull(msgId, s->st_MsgId, 1024);
		    if (STAGE_UNSET(stage))
			StrnCpyNull(stage, (defers? "resend-takethis": "takethis"), MAXREASON);
		    StrnCpyNull(reason, "article not read from the spool, TAKETHIS not sent", MAXREASON);
		    streamFlags(s, cst, sizeof(cst));
		    snprintf(buf, QLINESIZE, "%s %s %lld,%d %c%s\n", s->st_RelPath, s->st_MsgId,
			(long long)s->st_Off, s->st_Size,
			HeaderOnlyFeed ? 'H' : ' ', cst);
		    break;
		}
		commandResponse(cfd, NULL, "takethis %s\r\n", s->st_MsgId);
		(void)DumpArticle(cfd, &am);
		/*
		 * Note that we are not waiting for a response here. The
		 * response is handled in the next call of StreamTransact.
		 * A failed write shows as a failed connection.
		 */
		s->st_State = STATE_POSTED;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, (defers? "resend-takethis": "takethis"), MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
	    }
#ifdef NOTDEF
	    if (NumStream < MaxStream && ++NumStreamFrac == STREAMFRAC) {
		++NumStream;
		NumStreamFrac = 0;
	    }
#endif
	    break;
	case ERR_STRMCHECK:
	    if ((s = LocateStream(ptr, STATE_CHECK)) != NULL) {
		delMe = 1;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
		r = T_REFUSED;
	    }
#ifdef NOTDEF
	    if (NumStream < MaxStream && ++NumStreamFrac == STREAMFRAC) {
		++NumStream;
		NumStreamFrac = 0;
	    }
#endif
	    break;
	case OK_STRMTAKE:
	    if ((s = LocateStream(ptr, STATE_POSTED)) != NULL) {
		delMe = 1;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
		r = T_ACCEPTED;
		if (sentSize)
		    *sentSize = s->st_Size;
	    }
#ifdef NOTDEF
	    if (NumStream < MaxStream && ++NumStreamFrac == STREAMFRAC) {
		++NumStream;
		NumStreamFrac = 0;
	    }
#endif
	    break;
	case ERR_STRMTAKE:
	case ERR_XFERRJCT:
	    /*
	     * 437 is not a TAKETHIS reply (RFC 4644), but some servers send
	     * it for a rejected article: take it as a 439.
	     */
	    if ((s = LocateStream(ptr, STATE_POSTED)) != NULL) {
		delMe = 1;
		/*r = T_REFUSED; actually, this is a reject */
	        r = T_REJECTED;
		if (sentSize)
		    *sentSize = s->st_Size;
		StrnCpyNull(msgId, s->st_MsgId, 1024);
		if (STAGE_UNSET(stage))
		    StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
		StrnCpyNull(reason, ptr, MAXREASON);
	    }
	    break;
	case ERR_GOODBYE:
	case ERR_ACCESS:
	case ERR_FAULT:
	case ERR_AUTHBAD:
	    if (STAGE_UNSET(stage))
		StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
	    StrnCpyNull(reason, (ptr ? ptr : "<Unexpected EOF>"), MAXREASON);
	    r = T_FAILEDEXIT;
	    break;
	default:
	    if (STAGE_UNSET(stage))
		StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
	    StrnCpyNull(reason, (ptr ? ptr : "<Unexpected EOF>"), MAXREASON);
	    r = T_FAILED;
	    break;
	}
	if (r == T_STREAMING && s == NULL) {
	    /*
	     * A stream reply that matches no pending article in the state
	     * it answers (RFC 4644 2.4.2, 2.5.2: 238 and 438 answer a CHECK,
	     * 239 and 439 a TAKETHIS, each with the article's Message-ID):
	     * the peer is out of step.  The reply the oldest pending entry
	     * waits for may never come, so do not wait for it until the
	     * read timeout: fail the connection as for an unknown reply
	     * code; the pending entries are refiled and offered again.
	     */
	    dl_logit("stream reply matches no pending article, closing: %.100s", ptr ? ptr : "");
	    if (STAGE_UNSET(stage))
		StrnCpyNull(stage, (defers? "resend-stream": "stream"), MAXREASON);
	    StrnCpyNull(reason, (ptr ? ptr : "<Unexpected EOF>"), MAXREASON);
	    r = T_FAILED;
	}
	if (delMe) {
	    /*
	     * The entry is done or goes back to main().  With delMe these
	     * three come only from a final answer to it: 239, 438, 439 (437).
	     */
	    if (r == T_ACCEPTED || r == T_REFUSED || r == T_REJECTED)
		markQueueLine(s->st_LineOff, s->st_RelPath, s->st_MsgId);
	    QueueLineOff = s->st_LineOff;
	    --StreamPend;
	    BytesPend -= strlen(s->st_MsgId);
	    zfreeStr(&SysMemPool, &s->st_RelPath);
	    zfreeStr(&SysMemPool, &s->st_MsgId);
	    zfreeStr(&SysMemPool, &s->st_QueueLine);
	    if (s != &StreamAry[StreamPend]) {
		*s = StreamAry[StreamPend];
		memset(&StreamAry[StreamPend], 0, sizeof(Stream));
	    } else {
		memset(s, 0, sizeof(Stream));
	    }
	}
    }
    if (DebugOpt > 1)
	printf("%s StreamTransact: return %d\n", dtstamp(), r);
    return(r);
}

/*
 * checkHolds() - with -I, does an article wait for the reply to its CHECK
 *		  (an id of MAXMSGIDLEN octets)?  Nothing is sent behind it
 *		  then: a TAKETHIS would overtake it, and a cancel must not
 *		  come before its article.
 */

int
checkHolds(void)
{
    int i;

    for (i = 0; NoCheckOpt && i < MaxStream; ++i) {
	if (StreamAry[i].st_State == STATE_CHECK)
	    return(1);
    }
    return(0);
}

/*
 * Locate id.  Applies only to active id's.  STATE_RETRY id's are
 * not (yet) active.
 */

Stream *
LocateStream(const char *msgId, int state)
{
    int i;
    int idLen;

    if (msgId == NULL)
	return(NULL);
    while (*msgId && *msgId != '<')
	++msgId;
    for (idLen = 0; msgId[idLen] && msgId[idLen] != '>'; ++idLen)
	;
    if (msgId[idLen] == '>')
	++idLen;

    if (DebugOpt > 1)
	printf("%s MsgId(%*.*s,%d):", dtstamp(), idLen, idLen, msgId, state);

    for (i = 0; i < MaxStream; ++i) {
	Stream *s = &StreamAry[i];

	if (s->st_State == STATE_RETRY)
	    continue;

	if ((state == 0 || s->st_State == state) && 
	    s->st_State &&
	    strlen(s->st_MsgId) == idLen &&
	    strncmp(msgId, s->st_MsgId, idLen) == 0
	) {
	    if (DebugOpt > 1)
		printf(" found slot %d\n", i);
	    return(s);
	}
    }
    if (DebugOpt > 1)
	printf(" not found\n");
    return(NULL);
}

/*
 * Refile pending streams.  If we have an output file, the
 * pending streams are refiled to the file.  If we do not,
 * we leave them in the stream array and mark them for RETRY.
 * This will cause them to be regenerated as file input
 * later.
 *
 * It is possible for a previous Refile to mark as retry what
 * we now wish to write to a file.
 */

/*
 * StreamHolds() - is a stream slot in use for this message-id?
 */

int
StreamHolds(const char *msgId)
{
    int i;

    for (i = 0; i < MaxStream; ++i) {
	Stream *s = &StreamAry[i];

	if (s->st_State != STATE_EMPTY && s->st_MsgId != NULL &&
						strcmp(s->st_MsgId, msgId) == 0)
	    return(1);
    }
    return(0);
}

int
RefilePendingStreams(FILE *fo)
{
    int i;
    int n = 0;

    for (i = 0; i < MaxStream; ++i) {
	Stream *s = &StreamAry[i];

	if (s->st_State != STATE_EMPTY) {
	    /*
	     * If an output file is available, drain pending/retry entries
	     * to it and clear the stream entirely.  Otherwise change all
	     * entries to STREAM_RETRY.
	     */

	    if (fo) {
		/* the ' H', ' L<lines>' and ' C<size>' flags are those of the queue line */
		char cst[32];

		streamFlags(s, cst, sizeof(cst));
		if (s->st_Off || s->st_Size) {
		    fprintf(fo, "%s\t%s\t%lld,%d%s%s\n", 
			s->st_RelPath, 
			s->st_MsgId,
			(long long)s->st_Off, 
			(int)s->st_Size,
			HeaderOnlyFeed ? " H" : "",
			cst
		    );
		} else {
		    fprintf(fo, "%s\t%s\n", s->st_RelPath, s->st_MsgId);
		}
		zfreeStr(&SysMemPool, &s->st_MsgId);
		zfreeStr(&SysMemPool, &s->st_RelPath);
		zfreeStr(&SysMemPool, &s->st_QueueLine);
		if (s->st_State != STATE_RETRY) {
		    --StreamPend;
		} else {
		    --StreamRetry;
		}
		memset(s, 0, sizeof(Stream));
	    } else {
		if (s->st_State != STATE_RETRY) {
		    s->st_State = STATE_RETRY;
		    ++StreamRetry;
		    --StreamPend;
		}
	    }
	    ++n;
	}
    }
    if (StreamPend != 0) {
	dl_logit("stream array corrupt");
	StreamPend = 0;
    }
    BytesPend = 0;
    return(n);
}

/*
 * Misc subroutines
 */

void 
dl_logit(const char *ctl, ...)
{
    va_list va;
    char buf[1024];
    int prefix_len;
    size_t used;

    prefix_len = snprintf(buf, sizeof(buf), "%s:%s ",
        HostName ? HostName : "<unknown>",
        CurrentBatchFile[0] ? CurrentBatchFile : "<unknown>");
    if (prefix_len < 0)
        return;
    used = (size_t)prefix_len;
    if (used >= sizeof(buf))
        used = sizeof(buf) - 1;

    va_start(va, ctl);
    vsnprintf(buf + used, sizeof(buf) - used, ctl, va);
    va_end(va);
    logit(LOG_NOTICE, "%s", buf);
    if (DebugOpt > 0)
	fprintf(stderr, "%s newslink[%ld] %s\n", LogTime(), (long)getpid(), buf);
    if (DebugOpt > 1)
	printf("%s %s", dtstamp(), buf);
}


void 
logStats(const char *description)
{
    time_t t = time(NULL);
    int secs = t - Stats->SentStats.DeltaStart;

    /*
     * If we got something through, cut off LastErrBuf
     */

    if (Stats->SentStats.OfferedCnt)
	LastErrBuf[9] = 0;

    credtime(OUR_DELAY);

    /*
     * Log!
     */

    dl_logit("%s secs=%-4d acc=%-4u dup=%-4u rej=%-4u tot=%-4u bytes=%-4.0f (%d/min"
#ifdef CREDTIME
    " %d/%d mS" 
#endif
    ") avpend=%-4.1f %s",
	description,
	secs,
	Stats->SentStats.AcceptedCnt,
	Stats->SentStats.RefusedCnt,
	Stats->SentStats.RejectedCnt,
	Stats->SentStats.OfferedCnt,
	Stats->SentStats.AcceptedBytes,
	((secs) ? (int)((long long)Stats->SentStats.OfferedCnt * 60 / secs) : 0),
#ifdef CREDTIME
	((MsCount) ? OurMs / MsCount : -1),
	((MsCount) ?  TheirMs / MsCount : -1),
#endif
	AveragePend,
	LastErrBuf
    );
    if (Stats->SentStats.DeferredCnt > 0 || Stats->SentStats.DeferredFailCnt > 0)
	dl_logit("%s secs=%-4d defer=%-4u deferfail=%-4u",
	    description,
	    secs,
	    Stats->SentStats.DeferredCnt,
	    Stats->SentStats.DeferredFailCnt
	);
    if (GoneCnt > 0 || BadCnt > 0 || SpoolErrCnt > 0)
	dl_logit("%s secs=%-4d gone=%-4d bad=%-4d spoolerr=%-4d",
	    description,
	    secs,
	    GoneCnt,
	    BadCnt,
	    SpoolErrCnt
	);
    if (CompressOn > 0)
	dl_logit("%s compbytes=%lld decompbytes=%lld (%.2f%% compression)\n",
	    description,
	    (long long)CompressedBytes,
	    (long long)RawBytes,
	    RawBytes ? 100 - (((double)CompressedBytes / (double)RawBytes) * 100) : 0.0
	);

    Stats->SentStats.DeltaStart = t;
    Stats->SentStats.OfferedCnt = 0;
    Stats->SentStats.AcceptedCnt = 0;
    Stats->SentStats.RefusedCnt = 0;
    Stats->SentStats.RejectedCnt = 0;
    Stats->SentStats.DeferredCnt = 0;
    Stats->SentStats.DeferredFailCnt = 0;
    Stats->SentStats.RejectedBytes = 0.0;
    Stats->SentStats.AcceptedBytes = 0.0;
    GoneCnt = BadCnt = SpoolErrCnt = 0;

    RawBytesTotal+=RawBytes;
    CompressedBytesTotal+=CompressedBytes;
    RawBytes=0;
    CompressedBytes=0;

    MsCountTotal += MsCount;
    OurMsTotal += OurMs;
    TheirMsTotal += TheirMs;

    MsCount = 0;
    OurMs = 0;
    TheirMs = 0;
}

/*
 * commandResponse() optionally send command, optionally read a response
 */

/*
 * Room for an answer of 512 octets (RFC 3977 3.1) to each open offer, and as
 * much again: what is used up stays until the next commandResponse(), as the
 * last answer is still in use while an article is sent.
 */
static char Buf[2 * MAXSTREAM * 512 + 1];
static int Bufb;
static int Bufe;
static char Cmd[CMDBUFFSIZE];
static int Cmde;

void
clearResponseBuf(void)
{
    Bufb = Bufe = 0;
}

void
clearCommandBuffer(void)
{
    Cmde = 0;
}

#ifdef NOTDEF

void
copyCommandBuffer(FILE *fo)
{
    if (Cmde) {
	fwrite(Cmd, 1, Cmde, fo);
	Cmde = 0;
    }
}

#endif

void
flushCompressBuffer(int cfd)
{
    if (CompressBufInPos > 0) {
	Z_Strm.next_in = (Bytef *)CompressBufIn;
	Z_Strm.avail_in = CompressBufInPos;
	RawBytes += CompressBufInPos;
	while (Z_Strm.avail_in) {
	    Z_Strm.next_out = (Bytef *)CompressBufOut;
	    Z_Strm.avail_out = sizeof(CompressBufOut);
	    if (deflate(&Z_Strm, Z_SYNC_FLUSH) != Z_OK)
		logit(LOG_ERR, "deflate error: %s", Z_Strm.msg);
	    commandWrite(cfd, CompressBufOut,
				(sizeof(CompressBufOut) - Z_Strm.avail_out), 2);
	    CompressedBytes += (sizeof(CompressBufOut) - Z_Strm.avail_out);
	}
	CompressBufInPos = 0;
    }   
}

#if USE_POLL
/*
 * waitWrite() - poll() until the peer takes more.  The answers that come in
 * the meantime are read into Buf: a peer that waits until we take them would
 * not read on, and both sides would wait for each other.  They do not make
 * the wait longer.  Returns 0 when it is over.  After a signal to terminate
 * the caller looks once more and gives up.
 */
static int
waitWrite(int cfd)
{
    struct pollfd pfd = { 0 };
    long long end = monotonicMs() + PeerWait();
    int r;

    pfd.fd = cfd;
    pfd.events = POLLOUT | POLLIN;
    do {
	int n, left = PeerWait();
	long long rest = end - monotonicMs();

	if (Timeout > 0 && rest < left)
	    left = (rest > 0) ? (int)rest : 0;
	if (Bufe == sizeof(Buf) - 1)
	    pfd.events = POLLOUT;
	r = poll(&pfd, 1, left);
	if (r <= 0 || (pfd.revents & POLLIN) == 0)
	    break;
	n = read(cfd, Buf + Bufe, sizeof(Buf) - Bufe - 1);
	if (n > 0)
	    Bufe += n;
	else if (n == 0 || (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR))
	    pfd.events = POLLOUT;	/* closed: the write shows it */
	if (left == 0 && (pfd.revents & POLLOUT) == 0)
	    return(0);
    } while ((pfd.revents & POLLOUT) == 0 && !TermFlag);
    return(r);
}
#endif

int
flushCommandBuffer(int cfd)
{
    int b = 0;

    if (WritesLosing) {
	Cmde = 0;
	return(-1);
    }

    while (b != Cmde) {
	int r = 0;

	credtime(OUR_DELAY);

	errno = 0;
	r = write(cfd, Cmd + b, Cmde - b);
	if (r < 0) {
	    if (errno != EAGAIN && errno != EINTR &&
		errno != EWOULDBLOCK && errno != EINPROGRESS) {
		    Cmde = 0;
		    return(-1);
	    }
	    r = 0;
	} else if (r == 0) {
	    /* no progress and no error: poll() would not end it, give up */
	    Cmde = 0;
	    return(-1);
	}
	b += r;

#if USE_POLL
	if (b != Cmde) {
	    struct pollfd pfd = { 0 };
	    struct linger l;

	    pfd.fd = cfd;
	    pfd.events = POLLOUT;
	    if (TermFlag && b != Cmde && poll(&pfd, 1, 0) == 0) {
		/*
		 * terminating: don't wait for a stalled peer.  Nothing may
		 * follow the part that is out: with another article behind
		 * it the peer could store the two as one.
		 */
		WritesLosing = 1;
		Cmde = 0;
		return(-1);
	    }
	    if (waitWrite(cfd) == 0) {
		dl_logit("write timeout");
		WritesLosing = 1;
		l.l_onoff = 1;
		l.l_linger = 0;
		setsockopt(cfd, SOL_SOCKET, SO_LINGER, (void*)&l, sizeof(l));
		TimeCounter = 100000;
		return(-1);	/* not sent: the caller must not count it (D-116) */
	    }
	}
#endif

	credtime(THEIR_DELAY);
    }

    Cmde = 0;
    return(0);
}

int
writeLarge(int cfd, char *buffer, size_t size)
{
    struct iovec tmpvec[3]; /* structures to store writev info */

    int status;	
    size_t offset, bytes=0;
    int iovleft=0,	/* iov's to handle */
	i;		/* first iov in buffer that has data left */

    if (WritesLosing) {
	Cmde = 0;
	return(-1);
    }

    if (Cmde > 0) { /* if there is something to write out in Cmd buffer */ 
        tmpvec[iovleft].iov_base=Cmd;
        tmpvec[iovleft].iov_len=Cmde;
        iovleft++;
        bytes += Cmde;
	Cmde=0;
    }
    tmpvec[iovleft].iov_base=buffer;
    tmpvec[iovleft].iov_len=size;
    iovleft++;

    bytes += size;

    i = 0;
    do {
        /* Write out what's left and return success if it's all written. */
	credtime(OUR_DELAY);
	errno = 0;
	status = writev(cfd, tmpvec + i, iovleft);
	if (status < 0) {
	    if (errno != EAGAIN && errno != EINTR &&
		errno != EWOULDBLOCK && errno != EINPROGRESS) {
		    return(-1);
	    }
	    status = 0; offset=0;
	} else {
            offset = status;
            bytes -= offset;
        }
#if USE_POLL
	if (bytes > 0) {
	    struct pollfd pfd = { 0 };
	    struct linger l;

	    pfd.fd = cfd;
	    pfd.events = POLLOUT;
	    if (TermFlag && poll(&pfd, 1, 0) == 0) {
		/* terminating, as in flushCommandBuffer() */
		WritesLosing = 1;
		return(-1);
	    }
	    if (waitWrite(cfd) == 0) {
		dl_logit("write timeout");
		WritesLosing = 1;
		l.l_onoff = 1;
		l.l_linger = 0;
		setsockopt(cfd, SOL_SOCKET, SO_LINGER, (void*)&l, sizeof(l));
		TimeCounter = 100000;
		break;
	    }
	}
#endif
	credtime(THEIR_DELAY);

        /* Skip full iovecs */
        for (; offset >= (size_t) tmpvec[i].iov_len && iovleft > 0; i++) {
            offset -= tmpvec[i].iov_len;
            iovleft--;
        }
	if (offset > 0) {
	    tmpvec[i].iov_base = (char *) tmpvec[i].iov_base + offset;
	    tmpvec[i].iov_len -= offset;
	}

    } while (iovleft > 0 && (status >= 0 || errno == EINTR));

    /* NDEBUG is defined above, so the assert never ran: check it */
    if (bytes > 0)
	return(-1);

    return status;
}

int
commandWrite(int cfd, const void *buf, int bytes, int artdata)
{
    if (CompressOn > 0 && artdata != 2) {
	while (bytes > 0) {
	    CompressBufIn[CompressBufInPos++] = *(char *)buf++;
	    bytes--;
	    if (CompressBufInPos > 8000)
		flushCompressBuffer(cfd);
	}   
	if (!artdata)
	    flushCompressBuffer(cfd);
    } else {
	while (bytes > 0) {
	    int n = sizeof(Cmd) - Cmde;
	    if (n == 0) {
		if (flushCommandBuffer(cfd) < 0)
		    return(-1);
		n = sizeof(Cmd);
	    }
	    if (n > bytes)
		n = bytes;
	    bcopy(buf, Cmd + Cmde, n);
	    Cmde += n;
	    bytes -= n;
	    buf = (const char *)buf + n;
	}
    }
    return(0);
}

int
commandResponse(int cfd, char **rptr, const char *ctl, ...)
{
    va_list va;
    int r = ERR_UNKNOWN;
    int n;
#if USE_POLL
    long long end = 0;		/* of the wait after a signal to terminate */
#endif

    if (ctl) {
	char tmp[4096];

	va_start(va, ctl);
	vsnprintf(tmp, sizeof(tmp), ctl, va);
	va_end(va);

	/*
	 * copy to outgoing Cmd buffer
	 */

	if (commandWrite(cfd, tmp, strlen(tmp), 0) < 0)
	    return(ERR_FAULT);

	if (DebugOpt > 1) {
	    int i;

	    printf("%s >> ", dtstamp());
	    for (i = 0; tmp[i]; ++i) {
		if (isprint((unsigned char)tmp[i]))
		    printf("%c", tmp[i]);
		else
		    printf("[%02x]", tmp[i]);
	    }
	    puts("");
	}
    }
    if (rptr) {
#if USE_POLL == 0
	int alarmSet = 0;
#endif

	/*
	 * the last answer is not needed any more: make room, so that
	 * waitWrite() can take nearly all answers from here on
	 */
	if (Bufb > (int)sizeof(Buf) / 2) {
	    memmove(Buf, Buf + Bufb, Bufe - Bufb);
	    Bufe -= Bufb;
	    Bufb = 0;
	}

	/*
	 * flush output that has built up.  It's important to try to
	 * do this in one write() because TCP_NODELAY has been set.
	 */

	flushCompressBuffer(cfd);
	flushCommandBuffer(cfd);

	*rptr = NULL;

	/*
	 * Find next complete line in buffer, read more data if
	 * necessary.
	 */

	n = 0;

	credtime(OUR_DELAY);

	do {
	    int i;

	    credtime(THEIR_DELAY);
	    Bufe += n;
	    for (i = Bufb; i < Bufe; ++i) {
		if (Buf[i] == '\n') {
		    Buf[i] = 0;
		    if (i != Bufb && Buf[i-1] == '\r')
			Buf[i-1] = 0;
		    *rptr = Buf + Bufb;
		    Bufb = i + 1;
		    /*
		     * the whole three-digit code; a line without one is
		     * a broken peer, failed like EOF (ERR_UNKNOWN)
		     */
		    if ((r = NntpCode(*rptr)) < 0)
			r = ERR_UNKNOWN;
		    break;
		}
	    }
	    if (i != Bufe)
		break;
	    /*
	     * We may have run out of space in the
	     * buffer, try to left-justify the data
	     * to make more room.  If we can't, the line
	     * is just too long.
	     */
	    if (Bufe == sizeof(Buf) - 1) {
		if (Bufb == 0)
		    break;
		memmove(Buf, Buf + Bufb, Bufe - Bufb);
		Bufe -= Bufb;
		Bufb = 0;
	    }
	    credtime(OUR_DELAY);

	    n = 0;

	    if (WritesLosing)
		break;

	    do {
		if (Timeout > 0) {
#if USE_POLL
		    struct pollfd pfd = { 0 };

		    int pr, left = PeerWait();

		    /* once for the whole answer, not again for each byte */
		    if (TermFlag) {
			long long now = monotonicMs();

			if (end == 0)
			    end = now + PeerWait();
			left = (end > now) ? (int)(end - now) : 0;
		    }
		    pfd.fd = cfd;
		    pfd.events = POLLIN;
		    pr = poll(&pfd, 1, left);
		    if (pr == 0) {
			TimeCounter = 100000;
			break;
		    }
		    if (pr < 0 && errno == EINTR && TermFlag) {
			/* a signal asked us to terminate: stop waiting */
			n = 0;
			break;
		    }
#else
		    /*
		     * set an alarm.  alarm() is really inefficient
		     * syscallwise, so we only do it when we really need
		     * to read().
		     */
		    alarm(Timeout);
		    alarmSet = 1;
#endif
		}
		n = read(cfd, Buf + Bufe, sizeof(Buf) - Bufe - 1);
	    } while (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK));
	} while (n > 0);

	credtime(THEIR_DELAY);
	++MsCount;

	/*
	 * turn off alarm, only if we previously
	 * turned it on.
	 */
#if USE_POLL == 0
	if (alarmSet)
	    alarm(0);
#endif

	if (DebugOpt > 1)
	    printf("%s << %s\n", dtstamp(), (*rptr) ? *rptr : "<interrupt/error>");

	if (*rptr) {
	    strncpy(LastErrBuf, *rptr, 32);
	    LastErrBuf[32] = 0;
	} else {
	    strcpy(LastErrBuf, "<interrupt/error>");
	}
    } else {
	r = 0;
    }
    return(r);
}

/*
 * PeerWait() - the poll() timeout in ms for waiting on the peer: -T, but at
 * most 2 seconds once a signal asked us to terminate, so that a stalled peer
 * can't hold a terminating dnewslink for the full timeout.
 */
static int
PeerWait(void)
{
    if (TermFlag)
	return(2000);
    return(Timeout * 1000);
}

void
sigTerm(int sigNo)
{
    if (sigNo == SIGALRM && GreetWait) {
	/* -t ran out on a greeting: only that address fails */
	GreetWait = 0;
	GreetTimedOut = 1;
	if (KillFd >= 0)
	    close(KillFd);
	KillFd = -1;
	return;
    }
    TermFlag = 1;
    if (sigNo == SIGALRM) {
	if (KillFd >= 0)
	    close(KillFd);
    }
}

#ifdef CREDTIME

void
credtime(int whos)
{
    struct timeval tv;
    static struct timeval Tv;

    gettimeofday(&tv, NULL);

    if (whos) {
	int ms = (tv.tv_usec + 1000000 - Tv.tv_usec) / 1000 +
	     (tv.tv_sec - Tv.tv_sec - 1) * 1000;

	switch(whos) {
	case OUR_DELAY:
	    OurMs += ms;
	    break;
	case THEIR_DELAY:
	    TheirMs += ms;
	    break;
	}
    }
    Tv = tv;
}

void
credreset(void)
{
    OurMs = TheirMs = 0;
}

#endif

typedef struct {
    char rb_Buf[MAXCLINE-sizeof(int)*4];
    int  rb_Base;
    int  rb_Index;
    int	 rb_Len;
    int	 rb_Skip;	/* dropping the rest of an overlong line */
    off_t rb_End;	/* place in the queue file behind the data read */
} RBlock;

/* Only one queue file is read at a time.  The old array indexed by
 * descriptor number rejected valid queue fds >= 32 once the article
 * cache and logging had consumed the lower descriptor numbers.
 */
static RBlock *QueueReadBlock;
static int QueueReadFd = -1;
MemPool	*BMemPool;

void
readreset(int fd)
{
    if (fd < 0) {
	dl_logit("readreset: bad fd: %d", fd);
	return;
    }
    if (QueueReadFd == fd) {
	if (QueueReadBlock != NULL)
	    zfree(&BMemPool, QueueReadBlock, sizeof(RBlock));
	QueueReadBlock = NULL;
	QueueReadFd = -1;
    }
}

/*
 * readretry() - read 
 *
 */

int
readretry(char *buf, int size, int *again)
{
    int inval = 1;

    *again = 0;

    if (StreamRetry) {
	int i;

	for (i = 0; i < MaxStream; ++i) {
	    Stream *s = &StreamAry[i];

	    if (s->st_State == STATE_RETRY) {
		/* the ' H', ' L<lines>' and ' C<size>' flags are those of the queue line */
		char cst[32];

		streamFlags(s, cst, sizeof(cst));
		if (s->st_Off || s->st_Size) {
		    snprintf(buf, size,
			"%s\t%s\t%lld,%d%s%s\n",
			s->st_RelPath, 
			s->st_MsgId, 
			(long long)s->st_Off,
			s->st_Size,
			HeaderOnlyFeed ? " H" : "",
			cst
		    );
		} else {
		    snprintf(buf, size, "%s\t%s\n", s->st_RelPath, s->st_MsgId);
		}
		*again = s->st_Defers;	/* the mark of a deferred entry sent again */
		QueueLineOff = s->st_LineOff;
		zfreeStr(&SysMemPool, &s->st_RelPath);
		zfreeStr(&SysMemPool, &s->st_MsgId);
		zfreeStr(&SysMemPool, &s->st_QueueLine);
		memset(s, 0, sizeof(Stream));
		inval = 0;
		--StreamRetry;
		if (DebugOpt > 1)
		    printf("%s (retry from stream): %s\n", dtstamp(), buf);
		break;
	    }
	}
    }
    return(inval);
}

/*
 * markQueueLine() - the peer has given its final answer for an entry of a
 *		     realtime queue file: put a # over the first byte of its
 *		     line.  readline() skips such a line, so a dnewslink that
 *		     reads the file again from its beginning, after a restart
 *		     or as a batch, does not send the article twice.  The line
 *		     keeps its length: diablo goes on appending.
 *
 * diablo and drequeue take lines back (ftruncate) after a short write on a
 * full disk, and others can follow in their place.  So look at the line
 * first, and leave it if it is not the one of the entry: an article sent
 * twice is better than one not sent.
 *
 * Only through the descriptor we read from: closing another one of the same
 * file would drop our fcntl() lock on it.
 */
static void
markQueueLine(off_t lineOff, const char *relPath, const char *msgId)
{
    char buf[QLINESIZE + 1];
    int pathLen = strlen(relPath);
    int idLen = strlen(msgId);
    int len = pathLen + idLen + 2;	/* and the blank behind each */
    int n;

    if (lineOff < 0 || len > (int)sizeof(buf))
	return;
    n = pread(QueueReadFd, buf, len, lineOff);
    if (n >= 0) {
	if (n != len ||
	    memcmp(buf, relPath, pathLen) != 0 ||
	    !isspace((unsigned char)buf[pathLen]) ||
	    memcmp(buf + pathLen + 1, msgId, idLen) != 0 ||
	    !isspace((unsigned char)buf[len - 1]))
	    return;
	n = pwrite(QueueReadFd, "#", 1, lineOff);
    }
    if (n != 1 && QueueMarkError == 0) {
	QueueMarkError = 1;
	dl_logit("Cannot mark sent articles in the queue file (inode %llu): %s, going on",
	    (unsigned long long)CurSt.st_ino,
	    (n < 0) ? strerror(errno) : "short write");
    }
}

/*
 * readline() - read next line from input.  This routine may block if we 
 *		are in realtime mode (-r), but only if StreamPend == 0
 *
 *		Returns 0 with a line, -1 without one: at the end of the
 *		queue file, or after a read error, which sets QueueReadError.
 *		Nothing more is read from the file then, and main() leaves
 *		it as it is: the next dspoolout run tries it again.
 */

int
readline(int fd, char *buf, int size, time_t t)
{
    RBlock *rbs;
    int loopCounter = 0;
    static int usleeptime = 100000;

    /* A scheduled empty-queue retirement must not consume a new entry
     * that races with shutdown; the next worker must read it instead.
     */
    if (IdleRetire || QueueReadError)
	return(-1);

    if (fd < 0) {
	dl_logit("readline: bad fd: %d", fd);
	return(-1);
    }
    if (QueueReadFd != fd) {
	/* A new input queue must never reuse buffered bytes from a prior
	 * queue, regardless of its operating-system descriptor number.
	 */
	if (QueueReadBlock != NULL)
	    zfree(&BMemPool, QueueReadBlock, sizeof(RBlock));
	QueueReadBlock = NULL;
	QueueReadFd = fd;
    }
    if (QueueReadBlock == NULL)
	QueueReadBlock = zalloc(&BMemPool, sizeof(RBlock));
    if ((rbs = QueueReadBlock) == NULL) {
	dl_logit("readline: unable to allocate queue buffer");
	return(-1);
    }
    
    for (;;) {
	int n;

	/*
	 * Drop the rest of an overlong line up to its newline
	 */

	if (rbs->rb_Skip) {
	    for (n = rbs->rb_Index; n < rbs->rb_Len; ++n) {
		if (rbs->rb_Buf[n] == '\n')
		    break;
	    }
	    if (n < rbs->rb_Len) {
		rbs->rb_Skip = 0;
		++n;
	    }
	    if (n >= rbs->rb_Len) {
		rbs->rb_Base = rbs->rb_Index = rbs->rb_Len = 0;
	    } else {
		rbs->rb_Base = rbs->rb_Index = n;
	    }
	}

	/*
	 * Look for newline
	 */

	for (n = rbs->rb_Index; n < rbs->rb_Len; ++n) {
	    if (rbs->rb_Buf[n] == '\n') {
		int s = (++n) - rbs->rb_Base;

		QueueLineOff = (RealTimeOpt && !PipeOpt) ?
			rbs->rb_End - rbs->rb_Len + rbs->rb_Base : -1;
		if (s >= size)
		    s = size - 1;
		memmove(buf, rbs->rb_Buf + rbs->rb_Base, s);
		buf[s] = 0;

		if (n == rbs->rb_Len) {
		    rbs->rb_Base = 0;
		    rbs->rb_Index = 0;
		    rbs->rb_Len = 0;
		} else {
		    rbs->rb_Base = n;
		    rbs->rb_Index = n;
		}
		if (*buf != '#')
		    return(0);
		n = rbs->rb_Index - 1;	/* the next line begins after it */
	    }
	}
	rbs->rb_Index = n;

	/*
	 * None found, read and loop.  Ensure there is enough room for a
	 * full line, also behind the # lines skipped above.
	 */

	if (rbs->rb_Base > 0 && rbs->rb_Len > MAXCLINE / 2) {
	    memmove(rbs->rb_Buf, rbs->rb_Buf + rbs->rb_Base, rbs->rb_Len - rbs->rb_Base);
	    rbs->rb_Len -= rbs->rb_Base;
	    rbs->rb_Index -= rbs->rb_Base;
	    rbs->rb_Base = 0;
	}
	if (rbs->rb_Len == sizeof(rbs->rb_Buf)) {
	    /* Skip the line and keep reading, the entries behind it are valid */
	    dl_logit("Line too long in batchfile, skipping it");
	    rbs->rb_Skip = 1;
	    rbs->rb_Base = rbs->rb_Index = rbs->rb_Len = 0;
	}
	n = read(fd, rbs->rb_Buf + rbs->rb_Len, sizeof(rbs->rb_Buf) - rbs->rb_Len);
	if (n < 0 && !PipeOpt) {
	    /*
	     * One line for a file is enough: a realtime dnewslink reads the
	     * same file again.  The input of -p is not a queue file of ours.
	     */
	    static ino_t logged;
	    int error = errno;
	    struct stat st;

	    /*
	     * dl_logit() puts CurrentBatchFile before the text.  After a
	     * rotation, now or later, that is the new active file, not
	     * the one we read: the inode number tells which one it is.
	     */
	    if (CurSt.st_ino == logged)
		;
	    else if (stat(CurrentBatchFile, &st) == 0 &&
		st.st_dev == CurSt.st_dev && st.st_ino == CurSt.st_ino)
		dl_logit("Cannot read the queue file (inode %llu): %s, keeping it",
		    (unsigned long long)CurSt.st_ino, strerror(error));
	    else
		dl_logit("Cannot read a queue file whose name has changed or cannot be checked (inode %llu): %s, keeping it",
		    (unsigned long long)CurSt.st_ino, strerror(error));
	    logged = CurSt.st_ino;
	    QueueReadError = 1;
	}
	if (n <= 0) {
	    struct stat st;

	    /*
	     * If a read error occurs or we are not in realtime mode or the
	     * termination flag has been set, break out.  If we ARE in realtime
	     * mode and StreamPend is not 0, breakout.  But if StreamPend
	     * is 0 and we are in realtime mode, we block.
	     */

	    if (n < 0 || RealTimeOpt == 0 || StreamPend != 0 || TermFlag)
		break;

	    /*
	     * If we don't have any articles in realtime mode, flush the
	     * article file cache occasionally to make sure that deleted
	     * files are removed.
	     */
	    if (loopCounter++ > 60)
		cdflush();

	    /*
	     * sleep and retry the read.  Effectively a tail -f.  When the file
	     * is renamed AND a new realtime batchfile exists, we switch to the
	     * new realtime batch.  The renamed one, which we still have a
	     * lock on, is removed at the end of the pass, and only when
	     * nothing of it is left to send (see main()): the entries the
	     * peer deferred are sent again only after this point.  This only
	     * works if the batch file is named after the label / sequence
	     * file.
	     *
	     * If the file is renamed, we stay with the file until a new 
	     * realtime batch is available.  
	     */
	    {
		/* Check every EOF pass: the sleep can reach one second, so
		 * checking only every 50 passes delays rotation by up to 50s.
		 */
		if (stat(CurrentBatchFile,&st) == 0 &&
				st.st_ino != CurSt.st_ino) {
		    RotatedBatch = 1;
		    break;
		}
	    }
	    if (PassDone)
		break;

	    /* A genuinely empty active queue can be handed to a replacement
	     * safely without rotation: this worker has delivered no records
	     * from it.  This also bounds idle process lifetime.
	     */
	    if (ConnLife > 0 && ProcessStarted > 0 &&
		monotonicSeconds() - ProcessStarted >= ConnLife &&
		fstat(fd, &st) == 0 && st.st_size == 0) {
		IdleRetire = 1;
		break;
	    }

	    /* If our label was removed from dnewsfeeds (or is no longer
	     * realtime), dspoolout stops rotating this queue, so neither
	     * retirement above can ever happen and the session would stay
	     * open forever.  Nothing is pending here (StreamPend == 0), so
	     * retire the same way as with an empty queue.
	     */
	    if (ConnLife > 0 && FeedLabelGone()) {
		IdleRetire = 1;
		OrphanRetire = 1;
		break;
	    }

	    /*
	     * RealTimeOpt:  -1 for 'fast sleep' or 'poll' (if supported).
	     *	note: there is a race condition in poll when used on files
	     *  in FreeBSD, so we set the timeout to 1 second.
	     *
	     * RealTimeOpt: > 0 for sleep period in seconds.
	     */
	    if (NotifyOpt != NULL && ListenNotify(&NotifyFd, &NotifyLockFd, NotifyOpt)) {
		fd_set rfds;
		struct timeval tv = { 0, 0 };
		char buf;
		int res;
		int i = 0;

		if (LastNotify + 60 < LastFeedData) {
		    RegisterNotify(NotifyOpt, 1);
		    LastNotify = t;
		}
		FD_ZERO(&rfds);
		FD_SET(NotifyFd, &rfds);
		tv.tv_usec = 300000;
		if ((res = select(NotifyFd + 1, &rfds, NULL, NULL, &tv)) == 0)
		    TimeCounter += 40;
		else
		    TimeCounter += 10;
		while (res > 0 && (res = read(NotifyFd, &buf, 1)) == 1 &&
								i++ < 100) {
		    if (res > 0) {
			LastNotify = t;
		    } else if (res == -1 && errno != EAGAIN) {
			RegisterNotify(NotifyOpt, 0);
			CloseNotify(&NotifyFd, &NotifyLockFd, NotifyOpt);
			LastNotify = 0;
		    }
		}
	    } else if (RealTimeOpt < 0) {
#if USE_POLL && defined(POLLEXTEND) && USE_POLLEXTEND
	        struct pollfd pfd = { 0 };
		int r;

		pfd.fd = fd;
		pfd.events = POLLEXTEND;

		errno = 0;
		if ((r = poll(&pfd, 1, 100)) < 0)
		    dl_logit("poll() failed: %s", strerror(errno));
		TimeCounter += 10;
#else
#if HAS_USLEEP
		usleep(usleeptime);
		TimeCounter += usleeptime / 10000 + 10;
#else
		sleep(1);		/* 1s  */
		TimeCounter += 100;
#endif
#endif
	    } else {
		sleep(RealTimeOpt);
		TimeCounter += 100;
	    }
	    usleeptime = usleeptime + usleeptime / 2;
	    if (usleeptime > 1000000)
		usleeptime = 1000000;
	} else {
	    LastFeedData = t;
	    rbs->rb_Len += n;
	    rbs->rb_End += n;
	    usleeptime = usleeptime - usleeptime / 2;
	    if (usleeptime < 100)
		usleeptime = 100;
	}
    }
    return(-1);
}

int
ValidMsgId(char *msgid)
{
    int i;
    int l = strlen(msgid);

    if (l > MAXMSGIDLEN)
	return(0);
    if (msgid[0] == '<') {
	for (i = 1; i < l; ++i) {
	    if (msgid[i] == ' ' || msgid[i] == '\t' ||
		msgid[i] == '\r' || msgid[i] == '\n')
		break;
	    if (msgid[i] == '>') {
		if (msgid[i+1] == 0)
		    return(1);
		break;
	    }
	}
    }
    return(0);
}

/*
 * removeSameFile() - remove name, relative to the open directory dfd (or
 * a path, with AT_FDCWD), if it is the file st describes: the same device
 * and inode.  A symbolic link is not followed.  Returns 1 if it was that
 * file, 0 if not.
 */
static int
removeSameFile(int dfd, const char *name, const struct stat *st)
{
    struct stat nst;

    if (fstatat(dfd, name, &nst, AT_SYMLINK_NOFOLLOW) != 0 ||
	nst.st_dev != st->st_dev || nst.st_ino != st->st_ino)
	return(0);
    unlinkat(dfd, name, 0);
    return(1);
}

void
AttemptRemoveRenamedFile(struct stat *st, const char *spoolFile)
{
    char buf[PATH_MAX];
    DIR *dir;
    int fd;
    int begSeq = -1;
    int endSeq = -1;

    /*
     * Find the renamed file among the queue files there are: read the
     * queue directory once and compare the inode of each queue file of
     * this label with the file we hold.  dspoolout renamed it to the
     * end of the sequence when it rotated it, but later rotations move
     * the end on while a slow dnewslink (delayfeed, a slow peer) still
     * sends it, so its number can be anywhere between the start and the
     * end, and older files nothing sends (maxqueue 0 on a nobatch feed)
     * keep the start far below it.  Only names dspoolout makes count:
     * the label, ".S" and the sequence number, five digits (more past
     * 99999), nothing after them.  We still have our lock on the file,
     * so we can safely remove it.  Feed labels have no '/' (dnewsfeeds
     * rejects one), so their queue files are in this
     * directory; should a label with one get here, the sequence-file
     * search below goes by the path.
     */
    if (strchr(spoolFile, '/') == NULL &&
	(dir = opendir(PatExpand(DQueueHomePat))) != NULL) {
	size_t len = strlen(spoolFile);
	int found = 0;
	int readErr = 0;
	den_t *den;

	for (;;) {
	    const char *p;
	    size_t digits = 0;

	    /* readdir() returns NULL at the end and on an error */
	    errno = 0;
	    if ((den = readdir(dir)) == NULL) {
		readErr = errno;
		break;
	    }
	    p = den->d_name;
	    if (strncmp(p, spoolFile, len) != 0 || p[len] != '.' ||
		p[len + 1] != 'S')
		continue;
	    for (p += len + 2; *p >= '0' && *p <= '9'; ++p)
		++digits;
	    if (*p != 0 || digits < 5)
		continue;
	    if (removeSameFile(dirfd(dir), den->d_name, st)) {
		found = 1;
		break;
	    }
	}
	closedir(dir);
	if (found || readErr == 0)
	    return;
    }

    /*
     * The queue directory cannot be read, reading it failed before the
     * file was found, or the label has a '/': look at the likely numbers
     * from the sequence file instead.
     */
    if (snprintf(buf, sizeof(buf), "%s/.%s.seq", PatExpand(DQueueHomePat),
	spoolFile) >= (int)sizeof(buf))
	return;
    if ((fd = open(buf, O_RDONLY)) >= 0) {
	int n;
	if ((n = read(fd, buf, sizeof(buf) - 1)) > 0) {
	    buf[n] = 0;
	    sscanf(buf, "%d %d", &begSeq, &endSeq);
	}
	close(fd);
    }

    /*
     * Attempt to locate the renamed file.  It is no big deal if we can't
     * find it.  We still have our lock on the file, so we can safely remove
     * it.
     *
     * dspoolout renamed it to the end of the sequence (endSeq - 1, or
     * endSeq when the sequence file was read just before dspoolout
     * updated it), unless later rotations moved the end on.  Look at
     * endSeq down to endSeq - 3 (not below the start), then at the first
     * four from the start as before, each number once; without an end,
     * only at the first four.
     */

    if (begSeq >= 0) {
	int cand[8];
	int nc = 0;
	int seq;
	int i;

	if (endSeq >= begSeq) {
	    for (seq = endSeq; seq >= begSeq && seq >= endSeq - 3; --seq)
		cand[nc++] = seq;
	}
	for (seq = begSeq; seq <= begSeq + 3; ++seq) {
	    for (i = 0; i < nc && cand[i] != seq; ++i)
		;
	    if (i == nc)
		cand[nc++] = seq;
	}
	for (i = 0; i < nc; ++i) {
	    if (snprintf(buf, sizeof(buf), "%s/%s.S%05d", PatExpand(DQueueHomePat),
		spoolFile, cand[i]) >= (int)sizeof(buf))
		break;
	    if (removeSameFile(AT_FDCWD, buf, st))
		break;
	}
    }
}

/*
 * cdmap() - read part of a file.  If off & *psize are 0, we read the whole
 *	     file.
 */

/*
 * Open spool files kept.  Each queue entry's file is opened before the
 * offer, so a queue that interleaves the files of many incoming feeds
 * would reopen them all the time with fewer slots.
 */
#define MAXMCACHE	128

typedef struct XCache {
    char	*mc_Path;
    int		mc_Fd;
    int		mc_Size;	/* only if off/psize are not known */
    time_t	mc_OpenTime;
} XCache;

XCache	XCacheAry[MAXMCACHE];
static char *cdGonePath;	/* the last spool file found not there */

void
cdinit(void)
{
    int i;
    bzero(&XCacheAry, sizeof(XCacheAry));
    for (i = 0; i < MAXMCACHE; ++i) {
	XCacheAry[i].mc_Path  = NULL;
	XCacheAry[i].mc_Fd  = -1;
    }
}

/*
 * cdfault() - note why an article could not be read (SPOOL_*).
 */
static void
cdfault(int fault, int error)
{
    SpoolFault = fault;
    SpoolErrno = error;
}

/*
 * cdevict() - close cache slot i.
 */
static void
cdevict(int i)
{
    XCache *mc = &XCacheAry[i];

    close(mc->mc_Fd);
    zfreeStr(&SysMemPool, &mc->mc_Path);
    mc->mc_Fd = -1;
    mc->mc_Size = 0;
    mc->mc_OpenTime = 0;
}

/*
 * cdlookup() - the cache slot of path, opened if it was not open yet;
 * NULL if it cannot be opened (SpoolFault says why).  A file that cannot
 * be opened does not push an open one out of a full cache, unless we are
 * out of descriptors.
 */
static XCache *
cdlookup(const char *path)
{
    int i;
    int fd;
    int freeSlot = -1;
    XCache *mc;
    struct stat st;

    /* cdflush() leaves holes: look at every slot */
    for (i = 0; i < MAXMCACHE; ++i) {
	mc = &XCacheAry[i];
	if (mc->mc_Path == NULL) {
	    if (freeSlot < 0)
		freeSlot = i;
	    continue;
	}
	if (strcmp(path, mc->mc_Path) == 0)
	    return(mc);
    }

    /* a run of entries in an expired file: do not try it again each time */
    if (cdGonePath != NULL && strcmp(path, cdGonePath) == 0) {
	cdfault(SPOOL_GONE, ENOENT);
	return(NULL);
    }
    /*
     * Not cdopen(): that changes into the article's directory to save path
     * lookups, but diablo-ctl knows this site's dnewslinks by their working
     * directory, the queue directory that dspoolout starts them in.
     */
    fd = open(path, O_RDONLY);
    if (fd < 0 && (errno == EMFILE || errno == ENFILE) && freeSlot < 0) {
	freeSlot = random() % MAXMCACHE;
	cdevict(freeSlot);
	fd = open(path, O_RDONLY);
    }
    if (fd < 0) {
	if (errno == ENOENT || errno == ENOTDIR) {
	    cdfault(SPOOL_GONE, errno);
	    zfreeStr(&SysMemPool, &cdGonePath);
	    cdGonePath = zallocStr(&SysMemPool, path);
	} else {
	    cdfault(SPOOL_ERR, errno);
	}
	return(NULL);
    }
    if (freeSlot < 0) {
	freeSlot = random() % MAXMCACHE;
	cdevict(freeSlot);
    }
    mc = &XCacheAry[freeSlot];

    st.st_size = 0;
    fstat(fd, &st);
    mc->mc_Fd = fd;
    mc->mc_Size = st.st_size;
    mc->mc_Path = zallocStr(&SysMemPool, path);
    mc->mc_OpenTime = time(NULL);
    return(mc);
}

/*
 * cdcheck() - can the spool file be opened?  SPOOL_OK, or why not.  It
 * stays open in the cache for cdmap().
 */
int
cdcheck(const char *path)
{
    if (cdlookup(path) == NULL)
	return(SpoolFault);
    return(SPOOL_OK);
}

/*
 * headersSuffice() - does DumpArticle() need no more than the headers for a
 * header-only feed?  buf[0..n) is the start of the article, wire: it is in
 * wire format.  No (0) for a control message, which goes out whole, when
 * the body lines have to be counted for a Lines: header, and when the empty
 * line after the headers is not in buf.
 */
static int
headersSuffice(const char *buf, int n, int wire, int lines)
{
    int haveLines = 0;
    int b = 0;

    while (b < n) {
	const char *lf = memchr(buf + b, '\n', n - b);
	int e;

	if (lf == NULL)
	    break;
	e = lf - buf;
	if (wire && e > b && buf[e - 1] == '\r')
	    --e;
	if (e == b)
	    return(!GenLinesHeader || haveLines || lines >= 0);
	if (e - b >= 8 && strncasecmp(buf + b, "Control:", 8) == 0)
	    return(0);
	if (e - b > 6 && strncasecmp(buf + b, "Lines:", 6) == 0)
	    haveLines = 1;
	b = lf - buf + 1;
    }
    return(0);
}

/*
 * headerFeedRead() - SpoolRead() for a header-only feed: the buffer has room
 * for the article of size bytes and, with multi, its \0 terminator, but the
 * body is read only when it is needed (headersSuffice()); otherwise what was
 * not read of it is zeros in the buffer, and *headOnly is set when that is
 * the end of the article.  The terminator is always read.
 */
static char *
headerFeedRead(int fd, off_t off, int size, int multi, int lines, int *headOnly)
{
    SpoolArtHdr ah;
    size_t len = (size_t)size + multi;
    size_t have = (len < HEADERREAD) ? len : HEADERREAD;
    char *buf;
    int error;

    if (size <= (int)sizeof(ah))
	return(SpoolRead(fd, off, len));
    if ((buf = (char *)calloc(1, len)) == NULL)
	return(NULL);
    if (SpoolReadBuf(fd, off, buf, have) < 0)
	goto failed;
    if (have == len)
	return(buf);
    bcopy(buf, &ah, sizeof(ah));
    if ((uint8)ah.Magic1 == (uint8)STORE_MAGIC1 &&
				(uint8)ah.Magic2 == (uint8)STORE_MAGIC2) {
	/* and an empty line, should the length not include it */
	size_t want = (size_t)ah.HeadLen + ah.ArtHdrLen + 2;

	if (want > have && want < len) {
	    if (SpoolReadBuf(fd, off + have, buf + have, want - have) < 0)
		goto failed;
	    have = want;
	}
	if (ah.HeadLen < have &&
		headersSuffice(buf + ah.HeadLen, have - ah.HeadLen,
			(ah.StoreType & STORETYPE_WIRE) != 0, lines)) {
	    if (multi && SpoolReadBuf(fd, off + size, buf + size, 1) < 0)
		goto failed;
	    *headOnly = (have < (size_t)size);
	    return(buf);
	}
    }
    if (SpoolReadBuf(fd, off + have, buf + have, len - have) < 0)
	goto failed;
    return(buf);
failed:
    error = errno;
    free(buf);
    errno = error;
    return(NULL);
}

/*
 * isSpoolHeader() - do the 4 octets at p start a spool header as the feeder
 * writes it?
 */
static int
isSpoolHeader(const uint8 *p)
{
    return(p[0] == STORE_MAGIC1 && p[1] == STORE_MAGIC2 &&
		p[2] == STOREAPI_REVISION && p[3] == sizeof(SpoolArtHdr));
}

/*
 * isArticleText() - do the size octets at buf start with a header line and
 * have an empty line after the headers?
 */
static int
isArticleText(const char *buf, int size)
{
    int i = 0;

    while (i < size && buf[i] > ' ' && buf[i] < 0x7f && buf[i] != ':')
	++i;
    if (i == 0 || i >= size || buf[i] != ':')
	return(0);
    for (; i < size - 1; ++i) {
	if (buf[i] == '\n' && (buf[i + 1] == '\n' ||
		(buf[i + 1] == '\r' && i < size - 2 && buf[i + 2] == '\n')))
	    return(1);
    }
    return(0);
}

/*
 * cdmap() - read an article into a malloc()ed buffer; NULL if it cannot be
 * read (SpoolFault says why).  For a header-only feed the body may be left
 * out (headerFeedRead()).  lines: the body lines from the queue line, or -1.
 */
char *
cdmap(const char *path, off_t off, int *psize, int cSize, int lines, int *multiArtFile)
{
    XCache *mc;
    char *ptr = NULL;
    int oldText = 0;
    int headOnly = 0;	/* the end was not read */

    *multiArtFile = 0;
    if (*psize || off) {
	*multiArtFile = 1;
    }

    if ((mc = cdlookup(path)) == NULL)
	return(NULL);

    /*
     * From a multi-article file the \0 terminator is read too.
     * There is no \0 terminator for regular files.
     */

    if (!*multiArtFile)
	*psize = mc->mc_Size;

    if (cSize > 0) {
	uint8 buf[sizeof(SpoolArtHdr) + 4] = { 0 };
	int before = (off < (off_t)sizeof(SpoolArtHdr)) ? (int)off : (int)sizeof(SpoolArtHdr);
	uint8 *mg = buf + before;
	struct stat st;

	/*
	 * The place is from the queue line.  The feeder starts every article
	 * with a spool header; without one, and without gzip data, it can
	 * only be the text of an old article: read as an uncompressed one,
	 * with the checks for the size and the \0 behind it.  Either starts
	 * after the \0 of the article before, and not behind a spool header
	 * (a whole one: its first octets can also be text).
	 */
	if (fstat(mc->mc_Fd, &st) < 0 || (off <= st.st_size - 4 &&
		SpoolReadBuf(mc->mc_Fd, off - before, (char *)buf, before + 4) < 0)) {
	    cdfault(SPOOL_ERR, errno);
	    return(NULL);
	}
	if (!isSpoolHeader(mg)) {
	    int type = buf[offsetof(SpoolArtHdr, StoreType)] & ~STORETYPE_GZIP;

	    if (mg[0] > ' ' && mg[0] < 0x7f)
		oldText = 1;
	    if ((!oldText && (mg[0] != 0x1f || mg[1] != 0x8b)) ||
		(before > 0 && mg[-1] != 0) ||
		(before == (int)sizeof(SpoolArtHdr) && isSpoolHeader(buf) &&
		 (type == STORETYPE_TEXT || type == STORETYPE_WIRE) &&
		 buf[offsetof(SpoolArtHdr, HdrEnd)] == 0)) {
		logit(LOG_CRIT, "no article at %s @ %lld", path, (long long)off);
		cdfault(SPOOL_BAD, 0);
		return(NULL);
	    }
	}
    }
    if (cSize > 0 && !oldText) {
	char *p;
	int n;
	const char *zmsg;
	off_t data = off + sizeof(SpoolArtHdr);
	SpoolArtHdr tah = { 0 };

	n = (lseek(mc->mc_Fd, off, 0) < 0) ? -1 :
				read(mc->mc_Fd, &tah, sizeof(tah));
	if (n != sizeof(tah)) {
	    if (n < 0)
		cdfault(SPOOL_ERR, errno);
	    else
		cdfault(SPOOL_BAD, 0);
	    return(NULL);
	}
	if ((uint8)tah.Magic1 != (uint8)STORE_MAGIC1 &&
			    (uint8)tah.Magic2 != (uint8)STORE_MAGIC2) {
	    data = off;			/* gzip data (checked above) */
	    tah.Magic1 = STORE_MAGIC1;
	    tah.Magic2 = STORE_MAGIC2;
	    tah.HeadLen = sizeof(tah);
	    tah.ArtLen = *psize;
	    tah.ArtHdrLen = *psize;
	    tah.StoreLen = *psize;
	    tah.StoreType = STORETYPE_TEXT | STORETYPE_GZIP;
	    *multiArtFile = 1;
	}
	if (tah.HeadLen > sizeof(tah) || tah.ArtLen == 0 || tah.ArtLen > (1U << 30)) {
	    logit(LOG_CRIT, "Bad article header length (%d/%d)\n",
			    (int)tah.HeadLen, (int)tah.ArtLen);
	    cdfault(SPOOL_BAD, 0);
	    return(NULL);
	}
	{
	    size_t need = (size_t)tah.ArtLen + (size_t)tah.HeadLen + 2;

	    ptr = (char *)malloc(need);
	    if (ptr == NULL) {
		logit(LOG_CRIT, "Unable to malloc %lu bytes for article (%s)\n",
			    (unsigned long)need, strerror(errno));
		cdfault(SPOOL_ERR, ENOMEM);
		return(NULL);
	    }
	}
	p = ptr;
	bcopy(&tah, p, tah.HeadLen);
	p += tah.HeadLen;
	if ((n = SpoolGunzip(mc->mc_Fd, data, &tah, p, &zmsg)) < 0) {
	    if (n == -1) {
		/* a read error, or no memory: it may read next time */
		cdfault(SPOOL_ERR, errno);
	    } else {
		dl_logit("cannot uncompress article: %s @ %lld: %s",
		    path, (long long)off, zmsg);
		cdfault(SPOOL_BAD, 0);
	    }
	    free(ptr);
	    return(NULL);
	}
	p[tah.ArtLen] = 0;
	*psize = tah.ArtLen + tah.HeadLen;
    } else {
	/*
	 * An entry past the end of the file (truncated, or a bad queue
	 * line) cannot be read, nor one with a negative size.  The
	 * size of the file is from the open:
	 * the current spool file may have grown since.  If it gets shorter
	 * after this check, the read below fails and the entry is kept.
	 */
	if (*multiArtFile && *psize < 0) {
	    logit(LOG_CRIT, "bad article size: %s @ %lld,%d", path, (long long)off, *psize);
	    cdfault(SPOOL_BAD, 0);
	    return(NULL);
	}
	if (*multiArtFile && off > (off_t)mc->mc_Size - *psize - 1) {
	    struct stat st;

	    if (fstat(mc->mc_Fd, &st) == 0)
		mc->mc_Size = st.st_size;
	    if (off > (off_t)mc->mc_Size - *psize - 1) {
		logit(LOG_CRIT, "article batch truncated: %s @ %lld,%d", path, (long long)off, *psize);
		cdfault(SPOOL_BAD, 0);
		return(NULL);
	    }
	}
	if (HeaderOnlyFeed)
	    ptr = headerFeedRead(mc->mc_Fd, off, *psize, *multiArtFile, lines, &headOnly);
	else
	    ptr = SpoolRead(mc->mc_Fd, off, (size_t)*psize + *multiArtFile);
	if (ptr == NULL) {
	    cdfault(SPOOL_ERR, errno);
	    return(ptr);
	}
	if (*multiArtFile && ptr[*psize] != 0) {
	    logit(LOG_CRIT, "article batch corrupted: %s @ %lld,%d", path, (long long)off, *psize);
	    free(ptr);
	    cdfault(SPOOL_BAD, 0);
	    ptr = NULL;
	}
	if (ptr != NULL && oldText && !isArticleText(ptr, *psize)) {
	    logit(LOG_CRIT, "no article at %s @ %lld", path, (long long)off);
	    free(ptr);
	    cdfault(SPOOL_BAD, 0);
	    ptr = NULL;
	}
    }
    if (ptr != NULL && !SpoolFormatOk(ptr, *psize, headOnly)) {
	logit(LOG_CRIT, "damaged article: %s @ %lld,%d", path, (long long)off, *psize);
	free(ptr);
	cdfault(SPOOL_BAD, 0);
	ptr = NULL;
    }
    return(ptr);
}

/*
 * Flush the open article cache every 10 minutes to ensure that we
 * don't keep spool files open too long
 */
void
cdflush(void)
{
    int i;
    time_t t = time(NULL);
    for (i = 0; i < MAXMCACHE; ++i) {
	if (XCacheAry[i].mc_Fd >= 0 &&
			(t - XCacheAry[i].mc_OpenTime) > CACHEFLUSHTIME) {
	close(XCacheAry[i].mc_Fd);
	zfreeStr(&SysMemPool, &XCacheAry[i].mc_Path);
	XCacheAry[i].mc_Fd = -1;
	XCacheAry[i].mc_Size = 0;
	XCacheAry[i].mc_OpenTime = 0;
	}
    }
}

void
doArtLog(const char *class, char *msgid, char *message, const char *stage, const char *reason)
{
    if (strstr(ArtLog, "all") || strstr(ArtLog, class)) {
	/* The strstr is only an approximation, but the classes are
	 * sufficiently distinct for this to work.
	 */
	if (Logfd == NULL) {
	    char logfname[PATH_MAX];
	    snprintf(logfname, sizeof(logfname), "%s/feedlog.%s", PatExpand(LogHomePat), HostName);
	    Logfd = PrivateFOpen(logfname, "a", 0640);
	    if (Logfd == NULL)
	        return;
        }
    	fprintf(Logfd, "%s [%ld]: %s %s %s %s\n",
		LogTime(), (long)getpid(),
		msgid, message, stage? stage: "-", reason? reason: "-");
    	fflush(Logfd);
    }
}

#define ISWHITE(c)	((c)=='\n' || (c) == '\r' || (c) == ' ' || (c) == '\t')

/*
 * Extract a line from the dqueue file
 * Return 0 for success and -1 for failure
 */

/*
 * streamFlags() - the " L<lines>" and " C<size>" flags of a stream's queue
 *		   line, for writing it back.
 */
void
streamFlags(const Stream *s, char *buf, int size)
{
    int n = 0;

    buf[0] = 0;
    if (s->st_Lines >= 0)
	n = snprintf(buf, size, " L%d", (int)s->st_Lines);
    if (s->st_CompSize > 0 && n >= 0 && n < size)
	snprintf(buf + n, size - n, " C%d", (int)s->st_CompSize);
}

int
extractFeedLine(const char *buf, char *relPath, char *msgId, off_t *poff, int *psize, int *pheadOnly, time_t *queuedTime, int *cSize, int *plines)
{
    const char *s = buf;
    const char *b;
    int l1 = 0;
    int l2 = 0;

    if (*buf == '#')
	return(-1);

    /*
     * The caller passes the same variables for every line: a field the
     * line does not carry must not keep the value of the previous line.
     */
    *pheadOnly = 0;
    *poff = 0;
    *psize = 0;
    *queuedTime = 0;
    *cSize = 0;
    *plines = -1;

    /*
     * RELPATH
     */
    for (b = s; *s && !ISWHITE(*s); ++s)
	;
    l1 = s - b;
    bcopy(b, relPath, l1);
    relPath[l1] = 0;

    while (ISWHITE(*s))
	++s;

    /*
     * MSGID
     */

    if (*s == '<') {
	for (b = s; *s && *s != '>'; ++s)
	    ;
	if (*s == '>') {
	    ++s;
	    l2 = s - b;
	    bcopy(b, msgId, l2);
	    msgId[l2] = 0;
	}
	while (ISWHITE(*s))
	    ++s;
    }

    /*
     * offset/size [flags]
     */

    b = s;
    if (isdigit((unsigned char)*s)) {
	long long offtmp;
	sscanf(s, "%lld,%d", &offtmp, psize);
	*poff = offtmp;
    }
    while ((s = strchr(s, ' ')) != NULL) {
	while (ISWHITE(*s))
	    ++s;
	if (*s == 0)	/* blanks at the end: no flag, stay inside the line */
	    break;
	switch (*s++) {
	    case 'D' :
		*queuedTime = atol(s);
		break;
	    case 'C' :
		*cSize = atol(s);
		break;
	    case 'L' :		/* body lines, from diablo (D-174) */
		*plines = atol(s);
		break;
	    case 'H' :
		*pheadOnly = 1;
		break;
	}
    }

    if (l1 && l2 && ValidMsgId(msgId))
	return(0);
    return(-1);
}

const char *
dtstamp(void)
{
    struct timeval tv;
    static struct timeval stv;
    static char buf[64];
    int dt = 0;

    gettimeofday(&tv, NULL);
    if (stv.tv_sec) {
	dt = (tv.tv_sec - stv.tv_sec - 1) * 1000 + (tv.tv_usec + 1000000 - stv.tv_usec) / 1000;
    }
    stv = tv;
    sprintf(buf, "%4d.%03d ", dt / 1000, dt % 1000);
    return(buf);
}
