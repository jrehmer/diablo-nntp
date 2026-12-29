
/*
 * LOG.C
 *
 */

#include "defs.h"

Prototype void OpenLog(const char *ident, int option);
Prototype void CloseLog(LogInfo *LI, int killit);
Prototype int LogProgEnded(pid_t pid, const char *how);
Prototype void Log(LogInfo *LI, int priority, const char *ctl, ...);
Prototype void VLog(LogInfo *LI, int priority, const char *ctl, va_list va);
Prototype void logit(int priority, const char *ctl, ...);
Prototype void LogUserFailed(const char *ctl, ...);
Prototype void vlogit(int priority, const char *ctl, va_list va);
Prototype void LogPost(int priority, const char *ctl, ...);
Prototype void LogIncoming(const char *format, char *label, const char *msgid, char *err);
Prototype void CloseIncomingLog(int killit);
Prototype void WritePath(char *path);
Prototype void ClosePathLog(int killit);
Prototype void WriteArtLog(char *path, int size, char *arttype, char *nglist);
Prototype void CloseArtLog(int killit);
Prototype int LogSyslogOnly;
Prototype int LogCopyFd;

static LogInfo GeneralLog = { &GeneralLogPat, NULL, NULL, 0, 0, 0, 0, 0, {0} };
static LogInfo IncomingLog = { &IncomingLogPat, NULL, NULL, 0, 0, 0, 0, 0, {0} };
static LogInfo PathLog = { &FPathLogPat, NULL, NULL, 0, 0, 0, 0, 0, {0} };
static LogInfo ArtLog = { &FArtLogPat, NULL, NULL, 0, 0, 0, 0, 0, {0} };
static LogInfo PostLog = { &PostLogPat, NULL, NULL, 0, 0, 0, 0, 0, {0} };

/*
 * Set by a program whose logs must all go to syslog, whatever diablo.config
 * names: openLog() then opens no log file and starts no "|prog".  pgpverify
 * sets it: its standard output is dreaderd's answer pipe, which a log
 * program would inherit and could write into.
 */
int LogSyslogOnly = 0;

/*
 * While dreaderd starts: the descriptor that gets a copy of the error lines
 * (LOG_ERR and worse) of the general log, for the terminal.  Else -1.
 */
int LogCopyFd = -1;

#if USE_INTERNAL_VSYSLOG
void
vsyslog(int priority, const char *ctl, va_list va) 
{
    char buf[1024];

    vsnprintf(buf, sizeof(buf), ctl, va);
    syslog(priority, "%s", buf);
}
#endif

/*
 * openProg() - start the program of a "|prog" log and write to it through
 *		a pipe.
 *
 *	When that fails the log falls back to syslog until openLog() tries
 *	again: with LI->Fd left NULL and nothing else set, VLog() wrote to a
 *	NULL FILE, and for the general log the report of the failure came
 *	back here through logit() without end.  So the failure is reported
 *	with syslog() itself, as for a log file that cannot be opened.
 *	A program that cannot be started (dup2() or execl() fails in the
 *	child) counts as a failure too: the child reports it through a
 *	second pipe, and the parent reaps it and falls back.
 */
void
openProg(LogInfo *LI, const char *prog)
{
    int fds[2];
    int st[2];		/* the child's report: errno of a failed start */
    int cerr = 0;
    ssize_t n;

    LI->Pid = -1;	/* forget the one before, also when pipe() fails */
    if (pipe(fds) < 0) {
	syslog(LOG_ERR, "log unable to pipe(): %s", strerror(errno));
	LI->UseSyslog = 1;
	return;
    }
    /*
     * The child writes the errno of a failed dup2() or execl() into st[1].
     * st[1] is closed at a successful exec, so the parent reads end of file
     * then.  Without this the parent took a child that could not start for
     * a running program and wrote the log into a pipe nobody reads.
     */
    if (pipe(st) < 0) {
	syslog(LOG_ERR, "log unable to pipe(): %s", strerror(errno));
	close(fds[0]);
	close(fds[1]);
	LI->UseSyslog = 1;
	return;
    }
    (void)fcntl(st[1], F_SETFD, FD_CLOEXEC);
    if ((LI->Pid = fork()) < 0) {
	syslog(LOG_ERR, "log unable to fork(): %s", strerror(errno));
	close(fds[0]);
	close(fds[1]);
	close(st[0]);
	close(st[1]);
	LI->UseSyslog = 1;
	return;
    }
    if (!LI->Pid) {
	/*
	 * The child must never return into the daemon's code.
	 */
	close(st[0]);
	if (dup2(fds[0], fileno(stdin)) < 0) {
	    cerr = errno;
	    syslog(LOG_ERR, "log unable to dup2(): %s", strerror(cerr));
	    if (write(st[1], &cerr, sizeof(cerr)) < 0)
		;	/* nothing more a child that cannot start can do */
	    _exit(1);
	}
	close(fds[0]);
	close(fds[1]);
	execl(prog, prog, NULL);
	cerr = errno;
	syslog(LOG_ERR, "log unable to execl(%s): %s", prog, strerror(cerr));
	if (write(st[1], &cerr, sizeof(cerr)) < 0)
	    ;	/* as above */
	close(fileno(stdin));
	_exit(1);
    }
    /*
     * Only parent should reach here
     */
    close(fds[0]);
    close(st[1]);
    do {
	n = read(st[0], &cerr, sizeof(cerr));
    } while (n < 0 && errno == EINTR);
    close(st[0]);
    if (n > 0) {
	/* the program did not start: the child is gone, reap it here */
	close(fds[1]);
	while (waitpid(LI->Pid, NULL, 0) < 0 && errno == EINTR)
	    ;
	LI->Pid = -1;
	LI->UseSyslog = 1;
	return;
    }
    if (fcntl(fds[1], F_SETFD, 1) < 0)
	syslog(LOG_ERR, "log unable to fcntl(): %s", strerror(errno));
    if ((LI->Fd = fdopen(fds[1], "a")) == NULL) {
	syslog(LOG_ERR, "log unable to fdopen(): %s", strerror(errno));
	/*
	 * The program runs but gets no lines: stop it and reap it, so that
	 * the next try does not leave it behind under a forgotten pid.
	 */
	close(fds[1]);
	kill(LI->Pid, SIGTERM);
	for (n = 0; n < 50; ++n) {
	    pid_t w = waitpid(LI->Pid, NULL, WNOHANG);

	    if (w != 0 && !(w < 0 && errno == EINTR))
		break;
	    usleep(10000);
	}
	if (n == 50) {
	    /* it does not stop on SIGTERM within half a second */
	    kill(LI->Pid, SIGKILL);
	    while (waitpid(LI->Pid, NULL, 0) < 0 && errno == EINTR)
		;
	}
	LI->Pid = -1;
	LI->UseSyslog = 1;
	return;
    }
    LI->UseSyslog = 0;
}

void
openLog(LogInfo *LI)
{
    struct stat st;
    const char *Fname;

    if ((!LI->Fd && !LI->UseSyslog && !LI->Disabled) ||
    		(time(NULL) > LI->NextCheck)) {
	LI->NextCheck = time(NULL) + 10;
	/*
	 * As root no log file is opened and no "|prog" is started, the lines
	 * go to syslog.  A log file must be owned by news: one that root
	 * creates could not be opened by the daemons and jobs that run as
	 * news.  A daemon that root starts closes the log when it has
	 * changed to the user news, and its next line opens the one
	 * diablo.config names.
	 */
	if (LogSyslogOnly || strcmp(*LI->Pat, "SYSLOG") == 0 ||
		(geteuid() == 0 && strcmp(*LI->Pat, "NONE") != 0)) {
	    /*
	     * I'm sure this seemed like a good idea at the time, but
	     * this is really and truly broken.  dreaderd ends up calling
	     * closelog() all the time because of the way this was hacked
	     * in to things.  Combined with some changes made to FreeBSD
	     * in the late rev. 4's, some weird stuff starts happening
	     * and so I've commented this out.  JG20031020
	     */
	    /*CloseLog(LI, 1);*/
	    LI->UseSyslog = 1;
	} else if (strcmp(*LI->Pat, "NONE") == 0) {
	    CloseLog(LI, 1);
	    LI->Disabled = 1;
	} else if (**LI->Pat == '|') {
	    Fname = PatLogExpand(*LI->Pat);
	    if (LI->Fd == NULL || strcmp(Fname, LI->Fname) != 0) {
		if (LI->Fd == NULL && LI->Pid > 0 &&
				waitpid(LI->Pid, NULL, WNOHANG) == 0) {
		    /* it reads no more (VLog()) but still runs */
		    LI->UseSyslog = 1;
		    return;
		}
		CloseLog(LI, 1);
		strncpy(LI->Fname, Fname, sizeof(LI->Fname) - 1);
		LI->Fname[sizeof(LI->Fname) - 1] = '\0';
		openProg(LI, Fname + 1);
	    }
	} else {
	    Fname = PatLogExpand(*LI->Pat);
	    if (stat(Fname, &st) != 0)
		LI->LastInode = 0;
	    if (!LI->Fd || !LI->LastInode || (LI->LastInode != st.st_ino)) {
		/* Need to reopen the log file */
		CloseLog(LI, 1);
		LI->Fd = PrivateFOpen(Fname, "a", 0640);
		if (LI->Fd == NULL) {
		    fprintf(stderr, "Unable to open log file: %s\n", Fname);
		    /* Do not log this failure through the log we cannot open. */
		    syslog(LOG_ERR, "Unable to open log file: %s: %s",
			Fname, strerror(errno));
	            LI->UseSyslog = 1;
		} else {
		    if (stat(Fname, &st) == 0)
			LI->LastInode = st.st_ino;
		    strncpy(LI->Fname, Fname, sizeof(LI->Fname) - 1);
		    LI->Fname[sizeof(LI->Fname) - 1] = '\0';
		}
	    }
	}
    }

}

void
OpenLog(const char *ident, int option)
{
    GeneralLog.Ident = ident;
    openlog(ident, option, LOG_NEWS);
}

void
Log(LogInfo *LI, int priority, const char *ctl, ...)
{
    va_list va;

    va_start(va, ctl);
    VLog(LI, priority, ctl, va);
    va_end(va);
}

void
VLog(LogInfo *LI, int priority, const char *ctl, va_list va)
{
    /* check & (re)open the log if neccessary */
    openLog(LI);

    /* print message itself */
    if (LI->UseSyslog) {
	vsyslog(priority, ctl, va);
    } else if (LI->Disabled || (priority == LOG_DEBUG && !DebugOpt)) {
	/* Do nothing. */
    } else {
	static char logLine[8192];
	char *p = logLine;

	/*
	 * Add date and time. Syslog has its own time stamps.  The syslog
	 * forms of logformat add the host and "name[pid]:", as syslog
	 * writes them.  The incoming log has no name of its own: it takes
	 * the program's, which syslog would use for it.  A program that
	 * never set a name (OpenLog()) writes only "[pid]:".
	 */
	if (LogFormat == LOGFORMAT_SYSLOG || LogFormat == LOGFORMAT_RFC3339) {
	    const char *ident = LI->Ident ? LI->Ident : GeneralLog.Ident;
	    int n = snprintf(logLine, sizeof(logLine) / 2, "%s %s[%d]: ",
				LogStamp(), ident ? ident : "", (int)getpid());

	    if (n < 0)
		n = 0;
	    else if (n >= (int)sizeof(logLine) / 2)
		n = sizeof(logLine) / 2 - 1;	/* cut short; never so long */
	    logLine[n] = 0;
	    p += n;
	} else {
	    p += sprintf(logLine, "%s %s%s ", LogTime(),
				LI->Ident ? LI->Ident : "",
				LI->Ident ? ":" : "");
	}
	vsnprintf(p, sizeof(logLine) - (p - logLine) - 1, ctl, va);
	/*
	 * One line per message: a message that ends in a newline of its
	 * own (some formats have one, and so may a Perl auth result) would
	 * otherwise leave a blank line in the log, and a CR or LF inside
	 * one (a logged value such as script output) would split it.
	 */
	{
	    size_t n = strlen(logLine);
	    char *q;

	    while (n > 0 && (logLine[n - 1] == '\n' || logLine[n - 1] == '\r'))
		logLine[--n] = 0;
	    for (q = p; *q; ++q) {
		if (*q == '\n' || *q == '\r')
		    *q = ' ';
	    }
	}
	if ((fprintf(LI->Fd, "%s\n", logLine) < 0 || fflush(LI->Fd) != 0) &&
						errno == EPIPE && LI->Pid > 0) {
	    pid_t pid = LI->Pid;

	    /*
	     * The program has ended, or it reads no more.  Only the main
	     * processes wait for their children all the time; that of a
	     * connection learns it here.  One that still runs is not waited
	     * for: openLog() looks at it again.
	     */
	    (void)LogProgEnded(pid, waitpid(pid, NULL, WNOHANG) == 0 ?
						NULL : strerror(EPIPE));
	    syslog(priority, "%s", p);
	}
    }
}

/*
 * reapProg() - wait for a log program that CloseLog() has just stopped
 *		(SIGINT, end of its input), so that it does not stay behind
 *		as a child the caller does not know.  waitpid() is only
 *		polled (WNOHANG), for at most half a second: a program still
 *		running then is left alone, and that is logged.
 */
static void
reapProg(pid_t pid)
{
    int n;

    for (n = 0; n < 50; ++n) {
	pid_t w = waitpid(pid, NULL, WNOHANG);

	if (w == pid || (w < 0 && errno != EINTR))
	    return;		/* reaped, or not a child of this process */
	if (w == 0)
	    usleep(10000);
    }
    syslog(LOG_NOTICE, "log program %d still running half a second after it was stopped, not waited for",
	(int)pid);
}

void
CloseLog(LogInfo *LI, int killit)
{
    if (LI == NULL)
	LI = &GeneralLog;
    LI->UseSyslog = 0;	/* the next line looks at LI->Pat again: openLog() */
    if (LI->Fd != NULL) {
	pid_t pid = -1;

	if (LI->Pid > 0 && killit) {
	    pid = LI->Pid;
	    kill(pid, SIGINT);
	    LI->Pid = -1;
	}
	fclose(LI->Fd);
	LI->Fd = NULL;
	LI->LastInode = 0;
	if (pid > 0)
	    reapProg(pid);
    }
}

/*
 * LogProgEnded() - pid is a child the caller has reaped, which ended as
 *		    how ("exit status 1", "signal 15").  When it is the
 *		    running program of a "|prog" log, which ended on its
 *		    own, that log's pipe is closed and its pid forgotten:
 *		    otherwise the lines that follow went into a pipe nobody
 *		    reads, and a later CloseLog() signalled a pid that may
 *		    by then be another process's.  The end is reported with
 *		    syslog(), and the log goes to syslog until openLog()
 *		    starts the program again at its next check, ten seconds
 *		    on, as when the program cannot be started (the path and
 *		    the article log never go to syslog: their lines are
 *		    dropped until then).  Returns 1 for such a pid, else 0.
 *		    With how NULL the program still runs but reads no more:
 *		    its pid is kept, and openLog() starts the next one when
 *		    it has ended.
 */
int
LogProgEnded(pid_t pid, const char *how)
{
    LogInfo *logs[] = { &GeneralLog, &IncomingLog, &PathLog, &ArtLog, &PostLog };
    int i;

    for (i = 0; pid > 0 && i < (int)arysize(logs); ++i) {
	LogInfo *LI = logs[i];

	if (LI->Pid != pid)
	    continue;		/* not the program of this log */
	if (how != NULL)
	    LI->Pid = -1;
	if (LI->Fd == NULL)
	    return(1);		/* it read no more, which is reported */
	if (how != NULL)
	    syslog(LOG_ERR, "log program %s (pid %d) ended (%s), %s until it is started again",
		LI->Fname + 1, (int)pid, how,
		(LI == &PathLog || LI == &ArtLog) ? "its lines are dropped" : "logging to syslog");
	else
	    syslog(LOG_ERR, "log program %s (pid %d) still runs but reads no more lines, logging to syslog until it has ended and is started again",
		LI->Fname + 1, (int)pid);
	fclose(LI->Fd);
	LI->Fd = NULL;
	LI->LastInode = 0;
	LI->UseSyslog = 1;
	LI->NextCheck = time(NULL) + 10;
	return(1);
    }
    return(0);
}

void
logit(int priority, const char *ctl, ...)
{
    va_list va;

    va_start(va, ctl);
    vlogit(priority, ctl, va);
    va_end(va);
}

/*
 * LogUserFailed() - a daemon could not change to the user news and does not
 *		     start.  While it is still root this goes to syslog(), also
 *		     with path_generallog NONE, and once to the terminal: with
 *		     LOG_PERROR (-d) syslog() writes it there itself.  In a
 *		     process that is not root it is a log line like any other.
 */
void
LogUserFailed(const char *ctl, ...)
{
    char buf[1024];
    va_list va;

    va_start(va, ctl);
    vsnprintf(buf, sizeof(buf), ctl, va);
    va_end(va);
    if (geteuid() != 0) {
	logit(LOG_ERR, "%s", buf);
	return;
    }
    syslog(LOG_CRIT, "%s", buf);
    if (LogCopyFd >= 0 && (!DebugOpt || LOG_PERROR == 0)) {
	(void)WriteAll(LogCopyFd, buf, strlen(buf));
	(void)WriteAll(LogCopyFd, "\n", 1);
    }
}

void
vlogit(int priority, const char *ctl, va_list va)
{
    if (LogCopyFd >= 0 && priority <= LOG_ERR) {
	char buf[1024];
	va_list cp;
	size_t n;
	char *q;

	n = snprintf(buf, sizeof(buf), "%s: ", GeneralLog.Ident);
	va_copy(cp, va);
	vsnprintf(buf + n, sizeof(buf) - n - 1, ctl, cp);
	va_end(cp);
	/* one line for each message, as in the log file (VLog()) */
	n = strlen(buf);
	while (n > 0 && (buf[n - 1] == '\n' || buf[n - 1] == '\r'))
	    buf[--n] = 0;
	for (q = buf; *q; ++q) {
	    if (*q == '\n' || *q == '\r')
		*q = ' ';
	}
	strcpy(buf + n, "\n");
	(void)WriteAll(LogCopyFd, buf, n + 1);
    }
    VLog(&GeneralLog, priority, ctl, va);
}

/*
 * LogPost() - a line about a post (dreaderd: accepted or refused) into the
 *	       post log, path_postlog in diablo.config.  Without one the line
 *	       goes into the general log, as it always did; "NONE" drops it,
 *	       "SYSLOG" sends it to syslog.
 */
void
LogPost(int priority, const char *ctl, ...)
{
    va_list va;

    va_start(va, ctl);
    if (PostLogPat == NULL || *PostLogPat == 0) {
	VLog(&GeneralLog, priority, ctl, va);
    } else {
	PostLog.Ident = GeneralLog.Ident;
	VLog(&PostLog, priority, ctl, va);
    }
    va_end(va);
}

void
LogIncoming(const char *format, char *label, const char *msgid, char *err)
{
    Log(&IncomingLog, LOG_INFO, format, label, msgid, err);
}

void
CloseIncomingLog(int killit)
{
    CloseLog(&IncomingLog, killit);
}

/*
 * rawLogFailed() - the path or the article log could not write a line.  A
 *		    program that has closed its input is reported once
 *		    (UseSyslog).  The pipe is kept: "dicmd flush" still stops
 *		    the program, and the next line starts it again.
 */
static void
rawLogFailed(LogInfo *LI)
{
    if (errno == EPIPE && LI->Pid > 0 && !LI->UseSyslog) {
	syslog(LOG_ERR, "log program %s (pid %d) reads no more lines, they are dropped until it is started again",
		LI->Fname + 1, (int)LI->Pid);
	LI->UseSyslog = 1;
    }
}

void
WritePath(char *path)
{
    openLog(&PathLog);

    /* print message itself */
    if (PathLog.Fd != NULL) {
	if (fprintf(PathLog.Fd, "Path: %s\n", path) < 0 || fflush(PathLog.Fd) != 0)
	    rawLogFailed(&PathLog);
    }
}

void
ClosePathLog(int killit)
{
    CloseLog(&PathLog, killit);
}

void
WriteArtLog(char *path, int size, char *arttype, char *nglist)
{
    char host[DNSHOSTLEN];	/* the first Path element, a host name */
    char *p;

    openLog(&ArtLog);

    if ((p = strchr(path, '!')) != NULL && p - path < sizeof(host)) {
	int n = p - path;
	if (n >= sizeof(host))
	    n = sizeof(host) - 1;
	strncpy(host, path, n);
	host[n] = '\0';
    } else {
	strncpy(host, path, sizeof(host) - 1);
	host[sizeof(host) - 1] = '\0';
    }
    /* print message itself */
    if (ArtLog.Fd != NULL) {
	if (fprintf(ArtLog.Fd, "%s %d %s %s\n", host, size, arttype, nglist) < 0 ||
						fflush(ArtLog.Fd) != 0)
	    rawLogFailed(&ArtLog);
    }
}

void
CloseArtLog(int killit)
{
    CloseLog(&ArtLog, killit);
}

