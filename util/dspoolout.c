/*
 * DSPOOLOUT.C
 *
 * Flush the outbound queue files and start up dnewslinks as appropriate
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"
#include <sys/resource.h>	/* setpriority() */

#define SF_NOSTREAM	0x0001
#define SF_REALTIME	0x0002
#define SF_NOBATCH	0x0004
#define SF_HEADFEED	0x0008
#define SF_NOCHECK	0x0010
#define SF_GENLINES	0x0020
#define SF_PRESBYTES	0x0040
#define SF_NOTIFY	0x0100
#define SF_RTONLY	0x0200	/* realtime and nobatch: a realtime-only feed */

#define MAXLOGARTS      80   /* maximal length of the logarts string */

/*
 * MaxRun (-m), and TxBufSize (-T), RxBufSize (-R) and TOS (-Q) below, were
 * defaults for the lines of dnntpspool.ctl, which is no longer read
 * (D-435), so they are not used.  The options are still taken with their
 * value, so an existing command line keeps working; dnewsfeeds has
 * maxparallel, transmitbuf, receivebuf and settos (also in GLOBAL).
 */
int MaxRun = 2;
int MinFlushSecs = 0;	/* minimum time between flshs if queue not caught up */

typedef struct DNode {
    struct DNode *no_Next;
    char	*no_SpoolFile;
    int		no_Reported;	/* already reported an error for this label */
    int		no_HeldSeq;	/* numbered queue waiting for an active file, or -1 */
} DNode;

DNode *Base;

void processDnewsfeeds(const char *qFile);
int spool_file(char *spoolFile, int pass, NewslinkInfo *li, int flags);
DNode *FindNode(char *name);
DNode *AddNode(char *name);
static void FlushQueues(int doFlush);

/*
 * NewsHome plus a relative name ("dbin/dnewslink"); -1 if it does not fit,
 * so a cut name is never run.
 */
static int
NewsPath(char *buf, size_t size, const char *rel)
{
    int n = snprintf(buf, size, "%s/%s", NewsHome, rel);

    return((n < 0 || (size_t)n >= size) ? -1 : 0);
}

int VerboseOpt;
int ForReal = 1;
int Quiet;
int ForceRealTime = 0;
int RestartRealTime = 0; /* -J: internal real-time-only launch when connlife or -N ran out */
int RealTimeStarted = 0; /* a realtime dnewslink was started, or the log says why not */
int ExitStatus = 0;	/* 1: a label was skipped (SkipLabel()), or a fork() failed */
int  TxBufSize = 0;
int  RxBufSize = 0;
int  TOS = 0;
char *OutboundIpStr = "-nop";

int
main(int ac, char **av)
{
    char *qFile = NULL;
    const char *cFile = NULL;
    int configOpt = 0;		/* -C on the command line */

    OpenLog("dspoolout", (DebugOpt > 0 ? LOG_PERROR: 0) | LOG_NDELAY | LOG_PID);
    LoadDiabloConfig(ac, av);

    cFile = DNewsfeedsPat;

    /*
     * The old dnntpspool.ctl in the path_lib directory is no longer read
     * (D-435): the feeds are configured in dnewsfeeds only.  A site that
     * still has the file is told so on every run, as its feeds no longer
     * go out.  The name is copied first: logit() may expand a path into
     * PatLibExpand()'s buffer.
     */
    {
	char spoolCtl[PATH_MAX];
	struct stat sb;

	snprintf(spoolCtl, sizeof(spoolCtl), "%s", PatLibExpand("%s/dnntpspool.ctl"));
	if (stat(spoolCtl, &sb) == 0) {
	    logit(LOG_ERR, "%s is no longer read and its feeds are not run: move them to dnewsfeeds and remove the file",
		spoolCtl);
	    fprintf(stderr, "dspoolout: %s is no longer read and its feeds are not run: move them to dnewsfeeds and remove the file\n",
		spoolCtl);
	}
    }

    /*
     * Shift into the out.going directory
     */

    if (chdir(PatExpand(DQueueHomePat)) != 0) {
	fprintf(stderr, "unable to chdir to %s\n", PatExpand(DQueueHomePat));
	exit(1);
    }

    {
	int i;

	for (i = 1; i < ac; ++i) {
	    char *ptr = av[i];
	    if (*ptr == '-') {
		ptr += 2;
		switch(ptr[-1]) {
		case 'B':
		    if (*ptr == 0)
			ptr = av[++i];
		    if (ptr == NULL) {
			fprintf(stderr, "dspoolout: -B requires an address\n");
			exit(1);
		    }
		    OutboundIpStr = malloc(strlen(ptr) + 8);
		    sprintf(OutboundIpStr, "-B%s", ptr);
		    break;
		case 'C':
		    configOpt = 1;
		    if (*ptr == 0)
			++i;
		    break;
		case 'J':
		    /* Internal request from a gracefully retiring dnewslink.
		     * Launch only a replacement realtime worker, without
		     * rotating queues or flushing all feeder descriptors.
		     * The label follows in the same argument, or in one of
		     * its own when it does not start with "-".
		     */
		    if (*ptr)
			qFile = ptr;
		    RestartRealTime = 1;
		    ForceRealTime = 1;
		    break;
		case 'd':
		    DebugOpt = 1;
		    if (*ptr)
			DebugOpt = strtol(ptr, NULL, 0);
		    break;
		case 'f':
		    cFile = (*ptr) ? ptr : av[++i];
		    break;
		case 'm':
		    MaxRun = strtol((*ptr ? ptr : av[++i]), NULL, 0);
		    break;
		case 'n':
		    ForReal = 0;
		    break;
		case 'p':
		    /* the old dnntpspool.ctl format is no longer read (D-435) */
		    logit(LOG_ERR, "-p (the old dnntpspool.ctl format) is no longer supported, ignored: reading dnewsfeeds");
		    fprintf(stderr, "dspoolout: -p (the old dnntpspool.ctl format) is no longer supported, ignored: reading dnewsfeeds\n");
		    break;
		case 'q':
		    Quiet = 1;
		    break;
		case 'R':
		    RxBufSize = strtol((*ptr ? ptr : av[++i]), NULL, 0);
		    break;
		case 'Q':
		    TOS = strtol((*ptr ? ptr : av[++i]), NULL, 0);
		    break;
		case 'r':
		    ForceRealTime = 1;
		    break;
		case 's':
		    MinFlushSecs = strtol((*ptr ? ptr : av[++i]), NULL, 0) * 60;
		    break;
		case 'T':
		    TxBufSize = strtol((*ptr ? ptr : av[++i]), NULL, 0);
		    break;
		case 'V':
		    PrintVersion();
		    break;
		case 'v':
		    VerboseOpt = 1;
		    break;
		default:
		    /*
		     * Stop before anything is flushed, renamed or started:
		     * "dspoolout -h" for a help text used to do a full run.
		     * Logged too, as cron output may go nowhere (D-463).
		     */
		    logit(LOG_ERR, "Illegal option: %s", ptr - 2);
		    fprintf(stderr, "dspoolout: Illegal option: %s\n", ptr - 2);
		    exit(1);
		}
	    } else {
		qFile = ptr;
	    }
	}
    }
    if (RestartRealTime && qFile == NULL) {
	fprintf(stderr, "dspoolout: -J requires a dnewsfeeds label\n");
	return(1);
    }
    if (DebugOpt && qFile != NULL)
	printf("Processing label: %s\n", qFile);

    /*
     * dicmd (the flush) and dnewslink, started below, read diablo.config
     * themselves: the default one, or the one DIABLO_CONFIG_PATH names.
     * When ours came from -C or DIABLO_CONFIG_PATH, they get the same file
     * through DIABLO_CONFIG_PATH, by the full name LoadDiabloConfig()
     * opened (a relative name would now be taken in the dqueue
     * directory).  Every program started from here on inherits it (a
     * dnewsfeeds include program or a general log program too).  Without
     * either, they read the default as before.  The name is relative, or
     * missing, only when LoadDiabloConfig() could not obtain the full
     * path name of the file it opened (getcwd() failed, or memory ran
     * out); a relative name would then name another file, and without a
     * name the children would read what DIABLO_CONFIG_PATH or the default
     * names, so stop.
     */
    if (configOpt || getenv("DIABLO_CONFIG_PATH") != NULL) {
	if (DiabloConfigFile == NULL || DiabloConfigFile[0] != '/') {
	    const char *name = DiabloConfigFile ? DiabloConfigFile : "diablo.config";

	    logit(LOG_ERR, "cannot pass %s on to dicmd and dnewslink: its full path name could not be obtained",
		name);
	    fprintf(stderr, "dspoolout: cannot pass %s on to dicmd and dnewslink: its full path name could not be obtained\n",
		name);
	    exit(1);
	}
	if (setenv("DIABLO_CONFIG_PATH", DiabloConfigFile, 1) < 0) {
	    int err = errno;

	    logit(LOG_ERR, "cannot pass %s on to dicmd and dnewslink: %s",
		DiabloConfigFile, strerror(err));
	    fprintf(stderr, "dspoolout: cannot pass %s on to dicmd and dnewslink: %s\n",
		DiabloConfigFile, strerror(err));
	    exit(1);
	}
    }

    /*
     * The dnewslinks started below keep our -B and -f in their environment,
     * for the dspoolout -J that starts the replacement of a realtime one.
     */
    if (RestartRealTime) {
	if (getenv("DSPOOLOUT_BIND") != NULL)
	    OutboundIpStr = getenv("DSPOOLOUT_BIND");
	if (getenv("DSPOOLOUT_DNEWSFEEDS") != NULL)
	    cFile = getenv("DSPOOLOUT_DNEWSFEEDS");
    } else if ((strcmp(OutboundIpStr, "-nop") != 0 &&	/* with its -B */
		setenv("DSPOOLOUT_BIND", OutboundIpStr, 1) < 0) ||
	(cFile != DNewsfeedsPat && setenv("DSPOOLOUT_DNEWSFEEDS", cFile, 1) < 0)
    ) {
	int err = errno;

	logit(LOG_ERR, "cannot pass -B and -f on to dnewslink: %s", strerror(err));
	fprintf(stderr, "dspoolout: cannot pass -B and -f on to dnewslink: %s\n",
	    strerror(err));
	exit(1);
    }

    DNewsfeedsPat = cFile;
    processDnewsfeeds(qFile);
    if (RestartRealTime && !RealTimeStarted)
	logit(LOG_NOTICE, "label %s: no new realtime dnewslink started: not a realtime feed in dnewsfeeds, outside its hours, all connections of maxparallel in use, or a queue file that cannot be opened or locked",
	    qFile);
    return(ExitStatus);
}

void
processDnewsfeeds(const char *qFile)
{
    int sfCount = 200;
    int *sfAry = malloc(sfCount * sizeof(int));
    int pass;
    int hour;

    {
	struct tm *tp;
	time_t t;

	t=time(0);
	tp=localtime(&t);
	hour=tp->tm_hour;
    }

    if (DebugOpt > 1)
	printf("Using dnewsfeeds for feed config\n");

    LoadNewsFeed(0, 1, NULL);

    /*
     * Get list of spoolfile names and NNTP hosts, one pair per line,
     * blank lines and lines beginning with '#' excepted.
     */

    for (pass = (RestartRealTime ? 2 : 1); pass <= 2; ++pass) {
	LabelList *ll;
        NewslinkInfo *li;
	int count = 0;

	for (ll = FeedLinkLabelList(); ll != NULL && ll->label != NULL;
							ll = ll->next) {
	    int flags = 0;

	    li = FeedLinkInfo(ll->label);
	    if (li == NULL)
		continue;
	    if (qFile != NULL && strcmp(ll->label, qFile) != 0)
		continue;

	    if (li->li_Hours != NULL) {
		int found = 0;
		int hourbegin;
		int hourend;
		char *hourinterval;
		char *minus;
		/*
		 * strtok() cuts the string it is given, and li_Hours is
		 * read again in pass 2 (and by every label that shares it):
		 * split a copy.
		 */
		char *hours = strdup(li->li_Hours);

		if (hours != NULL && (hourinterval=strtok(hours,",")) != NULL) {
		    while (hourinterval != NULL) {
			hourbegin=strtol(hourinterval,NULL,0);
			if ((minus=strstr(hourinterval,"-")) != NULL)
			    hourend=strtol(minus+1,NULL,0);
			else
			    hourend=hourbegin;
			if (hourbegin <= hourend) {
			    if (hour >= hourbegin && hour <= hourend)
				found=1;
			} else {
			    if (hour >= hourbegin || hour <= hourend)
				found=1;
			}
			hourinterval=strtok(NULL,",");
		    }
		}
		free(hours);
		if (found == 0)
		    continue;
	    }
	    flags = flags | (li->li_NoStream ? SF_NOSTREAM : 0);
	    flags = flags | (li->li_RealTime ? SF_REALTIME : 0);
	    flags = flags | (li->li_Notify ? SF_NOTIFY : 0);
	    flags = flags | (li->li_HeadFeed ? SF_HEADFEED : 0);
	    flags = flags | (li->li_Check ? 0 : SF_NOCHECK);
	    flags = flags | (li->li_GenLines ? SF_GENLINES : 0);
	    flags = flags | (li->li_PreserveBytes ? SF_PRESBYTES : 0);
	    flags = flags | (li->li_NoBatch ? SF_NOBATCH : 0);
	    /*
	     * As configured, not -J's nobatch, and only when both are on.
	     */
	    if (li->li_RealTime > 0 && li->li_NoBatch > 0)
		flags |= SF_RTONLY;
	    if (RestartRealTime)
		flags |= SF_NOBATCH; /* normal cron handles batch backlog */

	    if (flags & SF_NOTIFY && !(flags & SF_REALTIME))
		flags &= ~SF_NOTIFY;

	    /*
	     * run spool file, with flags modifier from pass 1.  Pass1
	     * may clear the SF_REALTIME flag.
	     */
	    if (count >= sfCount) {
		sfCount += 200;
		sfAry = realloc(sfAry, sfCount * sizeof(int));
		memset(sfAry+count, 0, (sfCount - count) * sizeof(int));
	    }
	    if (pass == 2 && !RestartRealTime) {
		flags = (flags & ~SF_REALTIME) | 
			(sfAry[count] & SF_REALTIME);
	    }

	    flags = spool_file(ll->label, pass, li, flags);

	    if (pass == 1)
		sfAry[count] = flags;
	    ++count;
	}
	if (pass == 1)
	    FlushQueues(ForReal);
    }
}

enum {
    QUEUE_LOCK_UNKNOWN = -1,
    QUEUE_UNLOCKED,
    QUEUE_LOCKED
};

/*
 * Test the lock on spoolFile.S<seq>.  A missing file is unlocked.  If the
 * lock cannot be tested, hold rotation and startup as for a busy worker,
 * but leave the decision to create a replacement for a confirmed lock.
 */
static int
QueueFileLocked(const char *spoolFile, int seq)
{
    char path[PATH_MAX];
    int fd;
    int locked;

    if (snprintf(path, sizeof(path), "%s.S%05d", spoolFile, seq) >= (int)sizeof(path))
	return(QUEUE_LOCK_UNKNOWN);
    if ((fd = open(path, O_RDWR)) < 0) {
	if (errno == ENOENT)
	    return(QUEUE_UNLOCKED);
	logit(LOG_ERR, "label %s: cannot open queue file %s to test its lock: %s; the active file is not rotated in this run",
	    spoolFile, path, strerror(errno));
	return(QUEUE_LOCK_UNKNOWN);
    }
    if (xflock(fd, XLOCK_EX|XLOCK_NB) == 0)
	locked = QUEUE_UNLOCKED;
    else if (errno == EACCES || errno == EAGAIN)
	locked = QUEUE_LOCKED;
    else {
	logit(LOG_ERR, "label %s: cannot test queue file %s lock: %s; the active file is not rotated in this run",
	    spoolFile, path, strerror(errno));
	locked = QUEUE_LOCK_UNKNOWN;
    }
    close(fd);
    return(locked);
}

/*
 * The worker can switch queues as soon as the active name appears.  Wait
 * until this run's dicmd flush succeeds before publishing that name.
 * A rotation after the flush needs its own flush, so check the saved
 * sequence again while holding the sequence file lock.
 */
static void
ReplaceActiveFile(const DNode *node)
{
    const char *spoolFile = node->no_SpoolFile;
    char seqFile[PATH_MAX];
    char buf[64] = { 0 };
    int begSeq;
    int endSeq;
    int fd;

    snprintf(seqFile, sizeof(seqFile), ".%s.seq", spoolFile);
    if ((fd = open(seqFile, O_RDWR)) < 0)
	return;
    if (xflock(fd, XLOCK_EX) < 0) {
	fprintf(stderr, "dspoolout: unable to lock %s: %s\n", seqFile, strerror(errno));
    } else if (read(fd, buf, sizeof(buf) - 1) > 0 &&
	sscanf(buf, "%d %d", &begSeq, &endSeq) == 2 &&
	endSeq > begSeq && endSeq - 1 == node->no_HeldSeq &&
	QueueFileLocked(spoolFile, node->no_HeldSeq) == QUEUE_LOCKED
    ) {
	int activeFd = open(spoolFile, O_RDWR|O_CREAT|O_EXCL, 0644);

	if (activeFd >= 0)
	    close(activeFd);
	else if (errno != EEXIST)
	    logit(LOG_ERR, "label %s: cannot create active queue file: %s",
		spoolFile, strerror(errno));
    }
    close(fd);
}

static void
FlushQueues(int doFlush)
{
    char sysline[PATH_MAX];
    DNode *node;

    if (NewsPath(sysline, sizeof(sysline), "dbin/dicmd flush") < 0) {
	printf("dicmd flush skipped: path_home too long\n");
	return;
    }
    if (!doFlush)
	return;
    if (system(sysline) != 0) {
	printf("%s failed\n", sysline);
	logit(LOG_ERR, "%s failed", sysline);
	return;
    }

    for (node = Base; node; node = node->no_Next) {
	if (node->no_HeldSeq >= 0)
	    ReplaceActiveFile(node);
    }
}

/* a dnewslink of a label cannot be started, errno says why */
static void
LinkFailed(const char *spoolFile, const char *kind, const char *what)
{
    int err = errno;

    logit(LOG_ERR, "label %s: %sdnewslink not started: %s: %s",
	spoolFile, kind, what, strerror(err));
    fprintf(stderr, "dspoolout: label %s: %sdnewslink not started: %s: %s\n",
	spoolFile, kind, what, strerror(err));
}

/*
 * QueueFiles() - count the queue files of the label with the numbers from
 *		  seq up to, but not including, endSeq, until there are max.
 *		  *next, if wanted, is the number after the last one looked
 *		  at.
 *
 *		  A queue file can stay while those after it are sent and
 *		  removed: the peer defers its articles, or an article or
 *		  the file itself cannot be read.  The numbers in use then
 *		  say nothing about how many files are waiting.
 */
static int
QueueFiles(const char *spoolFile, int seq, int endSeq, int max, int *next)
{
    char path[PATH_MAX];
    struct stat st;
    int count = 0;

    for (; seq < endSeq && count < max; ++seq) {
	snprintf(path, sizeof(path), "%s.S%05d", spoolFile, seq);
	if (stat(path, &st) == 0 || errno != ENOENT)
	    ++count;		/* after another error it may be there */
    }
    if (next != NULL)
	*next = seq;
    return(count);
}

/*
 * LockedBy() - the process that has the queue file locked, 0 if nobody
 *		has, -1 if that cannot be told.  It takes no lock itself
 *		(F_GETLK): a dnewslink that came to the file just then would
 *		skip it.
 */
static int
LockedBy(const char *path)
{
    struct flock fl = { 0 };
    int pid = 0;
    int fd;

    if ((fd = open(path, O_RDWR)) < 0)
	return(0);
    fl.l_type = F_WRLCK;
    fl.l_whence = SEEK_SET;
    if (fcntl(fd, F_GETLK, &fl) < 0)
	pid = -1;
    else if (fl.l_type != F_UNLCK)
	pid = (fl.l_pid > 0) ? (int)fl.l_pid : -1;
    close(fd);
    return(pid);
}

/*
 * SkipLabel() - do not start a sender, and report the first error once.
 *		 An idle label can already be on the list without an error.
 */
static void
SkipLabel(char *spoolFile, const char *what, const char *path)
{
    int err = errno;
    DNode *node = FindNode(spoolFile);

    if (node == NULL)
	node = AddNode(spoolFile);
    if (!node->no_Reported) {
	node->no_Reported = 1;
	logit(LOG_ERR, "label %s: cannot %s %s: %s", spoolFile, what, path,
	    strerror(err));
	fprintf(stderr, "dspoolout: unable to %s %s: %s\n",
	    what, path, strerror(err));
    }
    ExitStatus = 1;
}

/*
 * SPOOL_FILE() - pass 1 - rename spool files
 *
 *		  pass 2 - start dnewslink processes
 */

int
spool_file(char *spoolFile, int pass, NewslinkInfo *li, int flags)
{
    char seqFile[PATH_MAX];
    char newFile[PATH_MAX];
    char obIpBuf[256];
    char *outboundIpStr = OutboundIpStr;
    int begSeq = 0;
    int endSeq = 0;
    long newTime = 0;
    int rtPid = 0;		/* the realtime dnewslink last seen, and */
    int rtSeq = 0;		/* the number of its queue file */
    char portBuf[32];
    char logartsStr[MAXLOGARTS+2];
    int fd;
    struct stat st;
    char txBufSizeStr[32];
    char rxBufSizeStr[32];
    char TOSStr[32];
    char maxStreamStr[32];
    char compressStr[32];
    char delayStr[32];
    char connlifeStr[32];
    char logafterStr[32];
    char greetStr[32];
    char reconnectStr[32];

    if (VerboseOpt)
	printf("spool_file(%s, %d, %s, %d)\n",
			spoolFile, pass, li->li_HostName, flags);

    /*
     * The queue file names below are the label plus ".S" and a sequence
     * number, and "." plus the label plus ".seq".  A label too long for
     * them is skipped (it could not name a file anyway), rather than
     * overrunning the buffers or working on a cut name.
     */
    if (strlen(spoolFile) + 16 >= sizeof(newFile)) {
	fprintf(stderr, "dspoolout: label too long for a queue file name: %.64s...\n",
			spoolFile);
	return(flags);
    }
    /*
     * Initialize rx/txBufSizeStr
     */

    sprintf(txBufSizeStr, "-nop");
    sprintf(rxBufSizeStr, "-nop");
    sprintf(TOSStr, "-nop");
    sprintf(maxStreamStr, "-nop");
    sprintf(compressStr, "-nop");
    sprintf(delayStr, "-nop");
    sprintf(connlifeStr, "-nop");
    sprintf(logafterStr, "-nop");
    sprintf(greetStr, "-nop");
    sprintf(reconnectStr, "-nop");

    if (li->li_TransmitBuf > 0 && li->li_TransmitBuf < 16 * 1024 * 1024)
	sprintf(txBufSizeStr, "-T%d", li->li_TransmitBuf);
    if (li->li_ReceiveBuf > 0 && li->li_ReceiveBuf < 16 * 1024 * 1024)
	sprintf(rxBufSizeStr, "-R%d", li->li_ReceiveBuf);
    if (li->li_TOS > 0 && li->li_TOS <= 0xff )
	sprintf(TOSStr, "-Q%d", li->li_TOS);
    if (li->li_MaxStream > 0)
	sprintf(maxStreamStr, "-M%d", li->li_MaxStream);
    if (li->li_Compress > 0)
	sprintf(compressStr, "-Z%d", li->li_Compress);
    if (li->li_DelayFeed > 0)
	sprintf(delayStr, "-W%d", li->li_DelayFeed);
    if (li->li_ConnLife > 0 && li->li_RealTime)
	sprintf(connlifeStr, "-K%d", li->li_ConnLife);
    if (li->li_LogAfter >= 0)
	sprintf(logafterStr, "-l%d", li->li_LogAfter);
    if (li->li_GreetTimeout > 0)
	sprintf(greetStr, "-t%d", li->li_GreetTimeout);
    if (li->li_ReconnectDelay >= 0)
	sprintf(reconnectStr, "-w%d", li->li_ReconnectDelay);

    /*
     * Outbound article logging.
     */
    sprintf(logartsStr, "-nop");
    if (li->li_LogArts && *li->li_LogArts) {
	strcpy(logartsStr, "-A");
	StrnCpyNull(logartsStr+2, li->li_LogArts, MAXLOGARTS);
    }

    /*
     * Override outbound IP
     */

    if (li->li_BindAddress != NULL &&
			strlen(li->li_BindAddress) < sizeof(obIpBuf) - 8) {
	sprintf(obIpBuf, "-B%s", li->li_BindAddress);
	outboundIpStr = obIpBuf;
    }

    if (li->li_Port <= 0)
	li->li_Port = 119;
    sprintf(portBuf, "%d", li->li_Port);

    snprintf(seqFile, sizeof(seqFile), ".%s.seq", spoolFile);

    /*
     * Get beginning and ending sequence numbers
     */

    fd = open(seqFile, O_RDWR|O_CREAT, 0600);

    if (fd >= 0) {
	char buf[64];

	if (xflock(fd, XLOCK_EX) < 0) {	/* lock and leave locked */
	    /* the sequence numbers are a read-modify-write: skip the label */
	    fprintf(stderr, "dspoolout: unable to lock %s: %s\n",
		seqFile, strerror(errno));
	    close(fd);
	    return(flags);
	}
	memset(buf, 0, sizeof(buf));
	if (read(fd, buf, sizeof(buf) - 1) < 0) {
	    SkipLabel(spoolFile, "read", seqFile);
	    close(fd);
	    return(flags);
	}
	sscanf(buf, "%d %d %lx %d %d", &begSeq, &endSeq, &newTime, &rtPid, &rtSeq);
    } else {
	/*
	 * Skip the label: without the sequence numbers the active file would
	 * be renamed to the first free number from 0 up, which the next good
	 * run does not look at, so its articles would never be sent.
	 */
	SkipLabel(spoolFile, "open", seqFile);
	return(flags);
    }

    /*
     * Discard beginning sequence numbers that are now deleted, or
     * delete queue files that are too old.  After another error than
     * "no such file" the file may be there: stay with its number, no
     * later run looks below the first one, but only as long as maxqueue
     * allows that number.
     */

    while (begSeq < endSeq) {
	snprintf(newFile, sizeof(newFile), "%s.S%05d", spoolFile, begSeq);
	if (li->li_MaxQueueFile > 0 && begSeq < endSeq - li->li_MaxQueueFile)
	    remove(newFile);
	if (stat(newFile, &st) == 0 || (errno != ENOENT &&
			(li->li_MaxQueueFile <= 0 ||
			begSeq >= endSeq - li->li_MaxQueueFile)))
	    break;
	++begSeq;
    }

    /*
     * If primary spool file exists, shift to primary
     * queue
     */

    if (pass == 1) {
	int pid;

	{
	    int32 dt;
	    struct stat st;

	    /*
	     * With a lost or old sequence file any number of queue files can
	     * be in the way.  Go on to a free one, rename() below would
	     * replace the file: there are no more steps than files.
	     */
	    for (;;) {
		snprintf(newFile, sizeof(newFile), "%s.S%05d", spoolFile, endSeq);
		if (stat(newFile, &st) < 0)
		    break;
		++endSeq;
	    }
	    if (errno != ENOENT) {	/* the file may be there */
		SkipLabel(spoolFile, "stat", newFile);
		close(fd);
		return(flags);
	    }

	    /*
	     * Only create a new spool file if:
	     *
	     * (1) endSeq == begSeq + 1, or
	     * (2) current time larger then newTime + MinFlushSecs
	     * (3) there is time weirdness
	     */

	    dt = time(NULL) - ((int32)newTime + MinFlushSecs);

	    if (VerboseOpt)
		printf("PASS %d: dt=%d begSeq=%d endSeq=%d\n",
			pass, dt, begSeq, endSeq);

	    if ((flags & SF_RTONLY) && endSeq > begSeq &&
				QueueFileLocked(spoolFile, endSeq - 1) != QUEUE_UNLOCKED) {
		DNode *node;

		/*
		 * A realtime-only feed whose realtime dnewslink still has the
		 * queue file rotated last locked: it is still sending it
		 * (delayfeed, a slow peer) and goes on with the active file
		 * once it is done.  Renamed now, the active file would be a
		 * queue file that nothing sends (no batch dnewslink), and a
		 * new realtime dnewslink on the next one would make the busy
		 * one exit.  Skip rotation and startup this run.  If the
		 * active file is missing, queue its creation after the flush
		 * so the worker can detect rotation even on a quiet feed.
		 */
		node = AddNode(spoolFile);
		if (fd >= 0 && (flags & SF_REALTIME) &&
		    lstat(spoolFile, &st) < 0 && errno == ENOENT)
		    node->no_HeldSeq = endSeq - 1;
		flags &= ~SF_REALTIME;
		if (VerboseOpt && !Quiet)
		    printf("dspoolout: wait %s (%s.S%05d locked)\n",
			spoolFile, spoolFile, endSeq - 1);
	    } else if (endSeq <= begSeq + 4 || dt > 0 || dt < -MinFlushSecs) {
		/*
		 * If a dnewslink has a lock on the unsequenced spool file,
		 * clear the SF_REALTIME flag... a realtime dnewslink is
		 * already running so there is no sense trying to start 
		 * another one.
		 */
		if (flags & SF_REALTIME) {
		    int tfd;

		    if ((tfd = open(spoolFile, O_RDWR)) >= 0) {
			if (xflock(tfd, XLOCK_EX|XLOCK_NB) < 0) {
			    if (VerboseOpt)
				printf("%s: realtime already\n", spoolFile);
			    flags &= ~SF_REALTIME;
			    rtPid = LockedBy(spoolFile);
			    rtSeq = endSeq;	/* once it is renamed */
			}
			close(tfd);
		    }
		}

		if (stat(spoolFile, &st) == 0 && st.st_size > 0 &&
					rename(spoolFile, newFile) == 0) {
		    ++endSeq;
		    if (!Quiet)
			printf("dspoolout: add %s\n", newFile);
		} else {
		    if (VerboseOpt && !Quiet)
			printf("dspoolout: nofile %s\n", newFile);
		    /* pass 2 has to start a realtime dnewslink, though */
		    if (endSeq == begSeq && !(flags & SF_REALTIME))
			AddNode(spoolFile);
		}
		if (flags & SF_REALTIME) {
		    int fd = xopen(O_RDWR|O_CREAT, 0644, "%s", spoolFile);
		    if (fd != -1) {
			close(fd);
		    }
		}
		newTime = time(NULL);
	    } else {
		AddNode(spoolFile);
		if (VerboseOpt && !Quiet)
		    printf("dspoolout: wait %s\n", spoolFile);
	    }
	}

	/*
	 * Once it has left that file, a batch one can have its pid: forget
	 * it then, but not when that cannot be told (-1).  While it has the
	 * file, it is the realtime dnewslink of this run, in pass 2 too.
	 * When the question above got no answer, this one tells the pid.
	 */
	snprintf(newFile, sizeof(newFile), "%s.S%05d", spoolFile, rtSeq);
	if (rtSeq < endSeq && (pid = LockedBy(newFile)) != -1) {
	    if (rtPid == -1)
		rtPid = pid;
	    if (pid != rtPid)
		rtPid = 0;
	    else if (pid > 0 && !li->li_NoBatch)
		flags &= ~SF_REALTIME;
	}

	/*
	 * Update sequence number file
	 */

	if (fd >= 0) {
	    char buf[64];

	    snprintf(buf, sizeof(buf), "%5d %5d %08lx %d %d\n", begSeq, endSeq, newTime, rtPid, rtSeq);
	    lseek(fd, 0L, 0);
	    if (WriteAll(fd, buf, strlen(buf)) < 0 ||
		ftruncate(fd, lseek(fd, 0L, 1)) < 0)
		printf("%s: sequence file update failed: %s\n",
						spoolFile, strerror(errno));
	}
    }

    if (fd >= 0) {
	xflock(fd, XLOCK_UN);
	close(fd);
    }

    /*
     * Run up to N newslink's/innxmit's, usually set at 2.
     *
     * Note that we spool out the queue as a FIFO.  This is important as
     * it reduces article jumble.
     */

    if (pass == 2 && FindNode(spoolFile) == NULL) {
	int tries = li->li_MaxParallel;
	int max = li->li_NoBatch ? 0 : tries;	/* connections, with -J too */
	int look;
	int files = 0;		/* queue files found by the loop below */
	int busy = 0;		/* dnewslinks with a queue file of this label */
	int rt = 0;		/* the realtime one runs or is started */
	/*
	 * The realtime dnewslink is started only while the feed keeps up
	 * (two or fewer queue files), or with -r.  A realtime-only feed
	 * has no batch dnewslink to catch up with: start it whatever the
	 * number of queue files, or the feed stops for good (D-425).
	 */
	int rtRun = ForceRealTime || (flags & SF_RTONLY) ||
			QueueFiles(spoolFile, begSeq, endSeq, 3, NULL) <= 2;

	/*
	 * Start up to MaxParallel dnewslinks.  If the nobatch
	 * flag is set, do not start any.
	 */

	if (flags & SF_NOBATCH)
	    tries = 0;

	/*
	 * maxparallel is the number of connections to the host.  Each
	 * queue file that a dnewslink has locked is one of them, wherever
	 * it is (D-595).  So is the realtime dnewslink: one running now or
	 * one started below, unless the batch dnewslinks have all the
	 * connections.  At least one batch dnewslink is kept for the
	 * backlog, so with maxparallel 1 a realtime label still has two
	 * connections.  A realtime dnewslink that still sends a file which
	 * pass 1 has rotated, now or in an earlier run, goes on with the
	 * active file after it.  A second one beside it would take the
	 * connection of the backlog for good: the two take turns then.
	 * One that pass 1 has found (no SF_REALTIME now) counts when it has
	 * ended since, too: its -J or a later run starts the next one.
	 */
	for (look = begSeq; max > 0 && look < endSeq; ++look) {
	    int pid;

	    snprintf(newFile, sizeof(newFile), "%s.S%05d", spoolFile, look);
	    if ((pid = LockedBy(newFile)) != 0)
		++busy;
	    if (pid > 0 && pid == rtPid && look == rtSeq)
		rt = 1;
	}
	if (max > 0 && li->li_RealTime) {
	    busy -= rt;			/* counted below */
	    if (rt || (busy >= max && busy >= 2))
		rtRun = 0;
	    rt |= !(flags & SF_REALTIME) || rtRun;
	    if (!rt) {
		int tfd;

		if ((tfd = open(spoolFile, O_RDWR)) >= 0) {
		    if (xflock(tfd, XLOCK_EX|XLOCK_NB) < 0)
			rt = 1;
		    else
			xflock(tfd, XLOCK_UN);
		    close(tfd);
		}
	    }
	    if (rt && tries > 1)
		--tries;
	}
	if (busy > 0)
	    tries = (busy < tries) ? tries - busy : 0;

	/*
	 * Look at up to 32 queue files, and give each dnewslink up to 32,
	 * however many sequence numbers that takes: see QueueFiles().
	 */
	for (look = 0; files < 32 && tries &&
			begSeq + look < endSeq - li->li_QueueSkip; ++look) {
	    int use = begSeq + look;
	    int fd;
	    char numBuf[32];

	    snprintf(newFile, sizeof(newFile), "%s.S%05d", spoolFile, use);
	    /* after another error open() and the lock below decide */
	    if (stat(newFile, &st) < 0 && errno == ENOENT)
		continue;
	    ++files;

	    {
		int left = endSeq - use - li->li_QueueSkip;
		if (left > 32) {
		    QueueFiles(spoolFile, use, use + left, 32, &left);
		    left -= use;
		}
		if (left < 3 && li->li_QueueSkip == 0)
		    left = 3;
		else if (left < 1)
		    left = 1;
		sprintf(numBuf, "%d", left);
	    if (VerboseOpt)
		printf("PASS %d: look=%d tries=%d begSeq=%d endSeq=%d use=%d left=%d\n",
			pass, look, tries, begSeq, endSeq, use, left);
	    }

	    if ((fd = open(newFile, O_RDWR)) >= 0) {
		if (xflock(fd, XLOCK_EX|XLOCK_NB) == 0) {
		    char seqName[64];
		    char templateFile[2 * PATH_MAX];	/* "-b", then every % doubled */
		    pid_t pid;

		    xflock(fd, XLOCK_UN);

		    if (!Quiet)
			printf("dspoolout: run %s.S%05d\n", spoolFile, use);

		    {
			/*
			 * dnewslink expands the template: escape a % in the
			 * label.  In one argument with -b: a label that starts
			 * with "-C" would be taken for the diablo.config to
			 * read (LoadDiabloConfig()).
			 */
			const char *s;
			size_t n = 2;

			memcpy(templateFile, "-b", 2);
			for (s = spoolFile; *s && n + 2 < sizeof(templateFile) - 8; ++s) {
			    if (*s == '%')
				templateFile[n++] = '%';
			    templateFile[n++] = *s;
			}
			snprintf(templateFile + n, sizeof(templateFile) - n, ".S%%05d");
		    }
		    sprintf(seqName, "%d", use);
		    if (VerboseOpt)
			    printf("%s %s%s %s %s%s %s%s %s%s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s\n",
				"dnewslink",
				"-h", li->li_HostName,
				templateFile,
				"-S", seqName,
				"-N", numBuf,
				"-P", portBuf,
				"-D",
				((flags & SF_NOSTREAM) ? "-i" : "-nop"),
				((flags & SF_HEADFEED) ?
				    ((flags & SF_PRESBYTES) ? "-HB" : "-H") :
				    "-nop"),
				((flags & SF_NOCHECK) ? "-I" : "-nop"),
				((flags & SF_GENLINES) ? "-L" : "-nop"),
				compressStr,
				logartsStr,
				outboundIpStr,
				txBufSizeStr,
				rxBufSizeStr,
				TOSStr,
				delayStr,
				maxStreamStr,
				logafterStr,
				greetStr,
				reconnectStr
			    );
		    if (ForReal && (pid = fork()) < 0) {
			LinkFailed(spoolFile, "", "fork");
			ExitStatus = 1;
		    } else if (ForReal && pid == 0) {
			char binPath[PATH_MAX];

			if (li->li_StartDelay > 0) {
			    if (xflock(fd, XLOCK_EX|XLOCK_NB) == 0) {
				sleep(li->li_StartDelay);
				xflock(fd, XLOCK_UN);
			    } else {
				if (DebugOpt)
				    printf(" qfile already locked for delay\n");
				exit(0);
			    }
			}

			if (li->li_Priority > 0)
			    NiceBestEffort(li->li_Priority);

			/* The parent uses this descriptor only to test the lock.
			 * Do not pass a second open queue handle to dnewslink.
			 */
			close(fd);
			if (NewsPath(binPath, sizeof(binPath), "dbin/dnewslink") < 0) {
			    fprintf(stderr, "dspoolout: path_home too long to run dnewslink\n");
			    exit(1);
			}

			    execl(binPath, "dnewslink",
				"-h", li->li_HostName,
				templateFile,
				"-S", seqName,
				"-N", numBuf,
				"-P", portBuf,
				"-D",
				((flags & SF_NOSTREAM) ? "-i" : "-nop"),
				((flags & SF_HEADFEED) ?
				    ((flags & SF_PRESBYTES) ? "-HB" : "-H") :
				    "-nop"),
				((flags & SF_NOCHECK) ? "-I" : "-nop"),
				((flags & SF_GENLINES) ? "-L" : "-nop"),
				compressStr,
				logartsStr,
				outboundIpStr,
				txBufSizeStr,
				rxBufSizeStr,
				TOSStr,
				delayStr,
				maxStreamStr,
				logafterStr,
				greetStr,
				reconnectStr,
				NULL
			    );
			LinkFailed(spoolFile, "", binPath);
			exit(1);
		    }
		    --tries;
		}
		close(fd);
	    }
	}

	/*
	 * Deal with the realtime dnewslink, but only if:
	 *	The realtime flag is set
	 *	We have not gotten behind (rtRun above)
	 *	We did not detect another realtime process
	 */

	if (VerboseOpt)
	    printf("%s: flags %02x nseq %d\n", spoolFile, flags & SF_REALTIME, endSeq-begSeq);

	if ((flags & SF_REALTIME) && rtRun) {
	    int fd;
	    pid_t pid;
	    char batchOpt[PATH_MAX + 2];	/* one argument each, as above */
	    char notifyOpt[PATH_MAX + 2];

	    snprintf(batchOpt, sizeof(batchOpt), "-b%s", spoolFile);
	    snprintf(notifyOpt, sizeof(notifyOpt), "-o%s", spoolFile);

	    if ((fd = open(spoolFile, O_RDWR|O_CREAT, 0600)) >= 0) {
		if (xflock(fd, XLOCK_EX|XLOCK_NB) == 0) {
		    xflock(fd, XLOCK_UN);

		    RealTimeStarted = 1;
		    if (!Quiet)
			printf("dspoolout: run realtime %s\n", spoolFile);

		    if (VerboseOpt)
			printf("%s %s%s %s %s%s %s%s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s %s\n",
				"dnewslink",
				"-h", li->li_HostName,
				batchOpt,
				"-P", portBuf,
				"-N", "100",	/* 1000 spool cycles	*/
				((li->li_StartDelay < 0) ? "-r-1" : "-r"),
				((flags & SF_NOTIFY) ? notifyOpt : "-nop"),
				((flags & SF_NOSTREAM) ? "-i" : "-nop"),
				((flags & SF_HEADFEED) ?
				    ((flags & SF_PRESBYTES) ? "-HB" : "-H") :
				    "-nop"),
				(((flags & SF_NOCHECK)||(li->li_Check==2)) ? "-I" : "-nop"),
				((flags & SF_GENLINES) ? "-L" : "-nop"),
				compressStr,
				logartsStr,
				outboundIpStr,
				txBufSizeStr,
				rxBufSizeStr,
				TOSStr,
				delayStr,
				connlifeStr,
				maxStreamStr,
				logafterStr,
				greetStr,
				reconnectStr
			    );
		    if (ForReal && (pid = fork()) < 0) {
			LinkFailed(spoolFile, "realtime ", "fork");
			ExitStatus = 1;
		    } else if (ForReal && pid == 0) {
			char binPath[PATH_MAX];

			/*
			 * Not with -J: the feed is running, and a rotation
			 * during the wait would find nobody on the active
			 * file.
			 */
			if (li->li_StartDelay > 0 && !RestartRealTime)
			    sleep(li->li_StartDelay);

			/*
			 * With -J we have the nice value of the dnewslink
			 * before this one: do not add the priority to it.
			 */
			if (li->li_Priority > 0 && RestartRealTime)
			    setpriority(PRIO_PROCESS, 0, li->li_Priority);
			else if (li->li_Priority > 0)
			    NiceBestEffort(li->li_Priority);

			/* The parent uses this descriptor only to test the lock.
			 * Do not pass a second open queue handle to dnewslink.
			 */
			close(fd);
			if (NewsPath(binPath, sizeof(binPath), "dbin/dnewslink") < 0) {
			    fprintf(stderr, "dspoolout: path_home too long to run dnewslink\n");
			    exit(1);
			}

			    /*
			     * realtime option is '-r'.  If a delay of -1
			     * is specified, we pass -r-1 to dnewslink which
			     * reduces the tail latency from 1 second to 1ms.
			     */
			    execl(binPath, "dnewslink", 
				"-h", li->li_HostName,
				batchOpt,
				"-P", portBuf,
				"-N", "100",	/* 1000 spool cycles	*/
				((li->li_StartDelay < 0) ? "-r-1" : "-r"),
				((flags & SF_NOTIFY) ? notifyOpt : "-nop"),
				((flags & SF_NOSTREAM) ? "-i" : "-nop"),
				((flags & SF_HEADFEED) ?
				    ((flags & SF_PRESBYTES) ? "-HB" : "-H") :
				    "-nop"),
				(((flags & SF_NOCHECK)||(li->li_Check==2)) ? "-I" : "-nop"),
				((flags & SF_GENLINES) ? "-L" : "-nop"),
				compressStr,
				logartsStr,
				outboundIpStr,
				txBufSizeStr,
				rxBufSizeStr,
				TOSStr,
				delayStr,
				connlifeStr,
				maxStreamStr,
				logafterStr,
				greetStr,
				reconnectStr,
				NULL
			    );
			LinkFailed(spoolFile, "realtime ", binPath);
			exit(1);
		    }
		}
		close(fd);
	    }
	}
    }
    return(flags);
}

DNode *
FindNode(char *name)
{
    DNode *node;

    for (node = Base; node; node = node->no_Next) {
	if (strcmp(name, node->no_SpoolFile) == 0)
	    break;
    }
    return(node);
}

DNode *
AddNode(char *name)
{
    DNode *node = malloc(sizeof(*node) + strlen(name) + 1);

    if (!node) {
      fprintf(stderr, "unable to malloc in AddNode\n");
      exit(1);
    }
    node->no_Next = Base;
    node->no_SpoolFile = (char *)(node + 1);
    node->no_Reported = 0;
    node->no_HeldSeq = -1;
    Base = node;
    strcpy(node->no_SpoolFile, name);
    return(node);
}

