
/*
 * DREADERD/READER.C - reader task
 *
 *	Reader task, main control loop(s).
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"

Prototype void ReaderTask(int fd, const char *id);
Prototype void NNCommand(Connection *conn);
Prototype void NNCommand2(Connection *conn);
static int CommandKnown(const char *cmd);
Prototype void NNBadCommandUse(Connection *conn);
Prototype void NNUnknownCommand(Connection *conn);
Prototype void NNReadDenied(Connection *conn);
Prototype void NNTerminate(Connection *conn);
Prototype void NNAuthDone(Connection *conn);
Prototype void NNWriteHello(Connection *conn);
Prototype void NNWaitThread(Connection *conn);
Prototype void NNTPHelp(Connection *conn, char **pptr);
Prototype void NNTPCapabilities(Connection *conn, char **pptr);
Prototype Connection *InitConnection(ForkDesc *desc, DnsRes *dres);
Prototype void DeleteConnection(Connection *conn);
Prototype void StatusUpdate(Connection *conn, const char *ctl, ...);
Prototype void LogCmd(Connection *conn, char dir, char *msg);
Prototype void GroupStats(Connection *conn);

Prototype KPDB *KDBActive;
Prototype int TerminatePending;

void HandleReaderMsg(ForkDesc *desc);
int makeReaderSlot(void);
void freeReaderSlot(int slot);
void sigHup(int SigNo);
void sigUsr1(int SigNo);
void sigSegVReader(int sigNo);
static char *MaskAuthInfo(char *line);
static void InitialTimeoutCheck(ForkDesc *desc);
static void TimeoutEnd(Connection *conn, int idle);
static void TimeoutReply(Connection *conn);
static int TimeoutDraining(int fd);

KPDB *KDBActive;
int   TFd = -1;		/* thread's return fd to the parent */
int   NumReaders;
int   *ReaderSlotAry;
int   TerminatePending = 0;
int   CanTerminate = 0;
time_t   TerminateTime = 0;
#ifdef SQLITE_READER_ENABLED
static double LiveRetryAt;	/* failed worker startup, no clients admitted */
#endif
static int InitialPending;	/* clients that may still get the
				 * readerinitialtimeout 400 (counted by
				 * the last check, plus those added since) */

void LogCmd(Connection *conn, char dir, char *msg)
{
    char *ptr, tmp = '\0';
    int doLog;

    doLog = DOpts.ReaderDetailLog;
    if (conn->co_Auth.dr_ReaderDef &&
	conn->co_Auth.dr_ReaderDef->rd_LogCmd >= 0)
	doLog = conn->co_Auth.dr_ReaderDef->rd_LogCmd;
    if (doLog == 0)
	return;

    if (conn->co_Desc->d_Slot < 0) {
	/*
	 * Oh, lame.  Diablo generally doesn't strip \r from inputted text
	 * lines, and seeing caret-M in syslog drives me nuts.  I'm not
	 * sure which is more lame, the problem or the hack/workaround
	 *
	 * JG200012210208
	 */
	if ((ptr = strpbrk(msg, "\r\n"))) {
	    tmp = *ptr;
	    *ptr = '\0';
	}
	logit(LOG_DEBUG, "%s [%d] %c %s", conn->co_Desc->d_Id, getpid(), dir, msg);
	if (ptr) {
	    *ptr = tmp;
	}
    } else {
	logit(LOG_DEBUG, "%s%s%s%s%s [%d/%d] %c %s", 
		*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
		*conn->co_Auth.dr_AuthUser ? "/" : "",
		*conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
		*conn->co_Auth.dr_IdentUser ? "@" : "",
		conn->co_Auth.dr_Host, getpid(), conn->co_Desc->d_Slot,
		dir, msg);
    }
}

/*
 * MaskAuthInfo() - return the command line as it may be logged: an
 *		    AUTHINFO command other than AUTHINFO USER (PASS, or
 *		    SASL/GENERIC which carry credentials too) is replaced
 *		    by a fixed text.  The words are recognised the way the
 *		    command parser splits them, case insensitive and
 *		    separated by any run of spaces and tabs.  Leading spaces
 *		    or tabs are skipped first, so " authinfo pass x" is masked
 *		    too: the parser rejects such a line, but it is logged
 *		    before parsing, so its password must not leak either.
 *		    AUTHINFO USER keeps logging "authinfo user <name>" (the
 *		    user name is not secret), but any further token after the
 *		    user name is masked: the parser uses only the first token
 *		    as the user name, so a secret placed after it is ignored
 *		    by auth yet still logged, and must not leak.
 */

static char *
MaskAuthInfo(char *line)
{
    char *p = line;

    while (*p == ' ' || *p == '\t')
	++p;
    if (strncasecmp(p, "authinfo", 8) != 0 || (p[8] != ' ' && p[8] != '\t'))
	return(line);
    p += 8;
    while (*p == ' ' || *p == '\t')
	++p;
    if (strncasecmp(p, "user", 4) == 0 &&
	(p[4] == 0 || p[4] == ' ' || p[4] == '\t')) {
	p += 4;
	while (*p == ' ' || *p == '\t')		/* skip to the user name */
	    ++p;
	while (*p && *p != ' ' && *p != '\t')	/* skip past the user name */
	    ++p;
	while (*p == ' ' || *p == '\t')		/* skip to any extra token */
	    ++p;
	if (*p != 0)				/* extra tokens present */
	    return("authinfo user **unlogged**");
	return(line);
    }
    if (strncasecmp(p, "pass", 4) == 0 &&
	(p[4] == 0 || p[4] == ' ' || p[4] == '\t'))
	return("authinfo pass **unlogged**");
    return("authinfo **unlogged**");
}

/*
 * peekGone() - the look, every 50 passes of the main loop, at a descriptor
 *		that waits only to be written: 1 if its connection is to be
 *		let go.  r is what recv() with MSG_PEEK returned, err its
 *		errno.
 *
 *	EOF (r == 0) says only that the other side sends nothing more.  A
 *	client may half-close (shut down its sending side) and go on
 *	reading: it waits for the rest of a reply that takes more than one
 *	pass (a long LIST or XOVER, an article) and for the replies to the
 *	commands it sent before its EOF (a QUIT, say).  Its EOF is read
 *	when those are done, and its connection ends then as usual.  A
 *	client that closed the whole connection looks the same until
 *	something is written to it: its system answers with a reset, the
 *	next write fails (mh_WError), and from then on the output is thrown
 *	away.  So a client is let go here on a socket error (as
 *	waitPostClientGone()), and on EOF only once a write to it failed or
 *	its reset came (SO_ERROR: after an EOF, recv() reports the EOF and
 *	not the reset on Linux).  A client that read all that was written
 *	and closed, while nothing more is written for a long time (OVER
 *	over a range without articles), is let go at the next write, at
 *	the latest after its final ".".  Spool and post server connections
 *	go on EOF, as before.
 */
static int
peekGone(ForkDesc *desc, int r, int err)
{
    Connection *conn = desc->d_Data;
    int soerr = 0;
    socklen_t len = sizeof(soerr);

    if (desc->d_Type != THREAD_NNTP || conn == NULL)
	return(r == 0);
    if (r < 0)
	return(err != EAGAIN && err != EWOULDBLOCK && err != EINTR);
    if (r > 0)
	return(0);
    if (conn->co_TMBuf.mh_WError)
	return(1);
    return(getsockopt(desc->d_Fd, SOL_SOCKET, SO_ERROR, &soerr, &len) == 0 &&
	soerr != 0);
}

void
ReaderTask(int fd, const char *id)
{
    time_t dtime = 0;
    time_t ltime = 0;
    time_t itime = 0;
    time_t ftime = 0;
    time_t atime = 0;
    int counter = 0;
    int forceallcheck = 0;
    int drainpass = 0;		/* feed-only: see TimeoutDraining() */
    int check_disconn_counter = 0;
    time_t initialcheck = 0;

    TFd = fd;

    /*
     * [re]open RTStatus
     */
    RTStatusOpen(RTStatus, ThisReaderFork * DOpts.ReaderThreads + 1, DOpts.ReaderThreads);

    /*
     * Since we setuid(), we won't core.  This is for debugging
     */
    if (CoreDebugOpt || (DOpts.ReaderCrashHandler != NULL &&
			strcasecmp(DOpts.ReaderCrashHandler, "none") != 0)) {
	signal(SIGSEGV, sigSegVReader);
	signal(SIGBUS, sigSegVReader);
	signal(SIGFPE, sigSegVReader);
	signal(SIGILL, sigSegVReader);
    }

    signal(SIGHUP, sigHup);
    signal(SIGUSR1, sigUsr1);

    /*
     * Setup thread for passed pipe
     */
    ResetThreads();
    AddThread("reader", fd, -1, THREAD_READER, -1, 0);

    FD_SET(fd, &RFds);

    /*
     * Open KPDB database for active file
     */

    if ((KDBActive = KPDBOpen(PatDbExpand(ReaderDActivePat), O_RDWR)) == NULL) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(ReaderDActivePat));
	sleep(60);
	exit(1);
    }

    LoadExpireCtl(1);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite && !OvSqliteOpen(0)) {
	if (!DOpts.ReaderOverLive) {
	    sleep(60);
	    exit(1);
	}
	LiveRetryAt = MonoMs() + 5000;
    }
#endif

    /*
     * Only startup connections to backend spools for reader threads, and
     * for a feed-only fork with readernocemfetch (the bodies of NoCeM
     * notices of a header-only feed; spool servers only, see
     * CheckServerConfig())
     */
    if (!FeedOnlyServer || (DOpts.ReaderNocem && DOpts.ReaderNocemFetch))
	CheckServerConfig(time(NULL), 1);

    /*
     * Selection core
     */

    while (!TerminatePending || NReadServAct || NumReaders) {
	/*
	 *  select core
	 */
	struct timeval tv;
	fd_set rfds = RFds;
	fd_set wfds = WFds;
	fd_set read_only_to_find_eof_fds;
	int i, sel_r;

	if (TerminatePending) {
	    if (TerminateTime == 0)
		TerminateTime = time(NULL) + (DOpts.ReaderOverLive ? 4 : 2);
	    if (TerminateTime < time(NULL) || !NumReaders)
		CanTerminate = 1;
	}

	/*
	 *  Get next scheduled timeout, no more then 2 seconds
	 *  (x 10 counter counts = 20 seconds max for {d,i,f}time 
	 *  check)
	 *
	 * If we are terminating, then speed up the select to clear
	 * out the connections.
	 *
	 */

	/*
	 * Status updates are written at most once a second per slot;
	 * write the ones held back, and come back within a second for
	 * those that still wait.
	 */
	RTStatusFlush();

	if (TerminatePending)
	    NextTimeout(&tv, 50);
	else if (YieldOverCache())
	    NextTimeout(&tv, 100);	/* dexpireover waits for groups */
	else if (RTStatusPending() || InitialPending)
	    NextTimeout(&tv, 1000);	/* readerinitialtimeout: see below */
	else
	    NextTimeout(&tv, 2 * 1000);

	stprintf("%s readers=%02d spoolsrv=%d/%d postsrv=%d/%d",
	    id,
	    NumReaders,
	    NReadServAct, NReadServers, 
	    NWriteServAct, NWriteServers
	);

	/* Check for disconnected clients every 50 times through the loop */
	FD_ZERO(&read_only_to_find_eof_fds);
	if (++check_disconn_counter == 50) {
	    for (i = 0; i < MaxFds; ++i) {
		if (FD_ISSET(i, &wfds) && (!(FD_ISSET(i, &rfds)))) {
		    FD_SET(i, &rfds);
		    FD_SET(i, &read_only_to_find_eof_fds);
		}
	    }
	    check_disconn_counter = 0;
	}

	int nfds = MaxFds;
#ifdef SQLITE_READER_ENABLED
	if (DOpts.ReaderOverLive)
	    nfds = OvWriterSelect(nfds, &rfds, &wfds, &tv);
#endif
	sel_r = select(nfds, &rfds, &wfds, NULL, &tv);

	gettimeofday(&CurTime, NULL);

	if(sel_r < 0 && errno != EINTR)
	    logit(LOG_CRIT, "select error: %s", strerror(errno));
#ifdef SQLITE_READER_ENABLED
	if (DOpts.ReaderOverLive) {
	    if (sel_r < 0) {
		FD_ZERO(&rfds);
		FD_ZERO(&wfds);
	    }
	    OvWriterDispatch(&rfds, &wfds);
	}
#endif

	/*
	 * select is critical, don't make unnecessary system calls.  Only
	 * test the time every 10 selects (20 seconds worst case), and
	 * only check for a new server configuration file every 60 seconds 
	 * after the initial load.  This may rearrange THREAD_SPOOL and
	 * THREAD_POST threads.
	 *
	 * We do not startup spool/post servers for feed-only forks
	 *
	 * However, flush overview cache even for feed-only forks.
	 */

	if (FeedOnlyServer <= 0) {
	    if (++counter == 10) {
		time_t t = CurTime.tv_sec;
		if (ltime) {
		    dtime += t - ltime;
		    itime += t - ltime;
		    ftime += t - ltime;
		    atime += t - ltime;
		}

		/*
		 * Check for server config change once a minute
		 */
		if (dtime < -5 || dtime >= 5) {
		    if (!TerminatePending)
			CheckServerConfig(t, ServersTerminated);
		    dtime = 0;
		}

		/*
		 * Flush overview every 30 seconds to allow dexpireover to work
		 */
		if (ftime < -5 || ftime >= 30) {
		    FlushOverCache();
		    LoadExpireCtl(0);
		    ftime = 0;
		}

		/*
		 * Poll all active descriptors once every 5 minutes.  This
		 * will work around a linux embrionic close bug that
		 * doesn't wakeup select(), and is used to idle-timeout
		 * connections. XXX
		 */
		if (itime < -5 || itime >= 300) {
		    rfds = RFds;
		    itime = 0;
		}

		/*
		 * Force a check all of FD's every 30 seconds to handle
		 * idle and session timeouts
		 */
		if (atime < -5 || atime >= 30) {
		    forceallcheck = 1;
		    atime = 0;
		}
		ltime = t;
		counter = 0;
	    }
	} else {
	    /*
	     * For a feed-only server, we only flush the overview FD
	     * cache every 5 minutes, and with a greater granularity.
	     * It should cycle much faster than that normally, and this
	     * is to prevent idle feed-only forks from keeping locks.
	     *
	     */

	    if (++counter == 10) {
		time_t t = CurTime.tv_sec;
		if (ltime) {
		    ftime += t - ltime;
		    dtime += t - ltime;
		    atime += t - ltime;
		}

		if (ftime < -5 || ftime >= 300) {
		    FlushOverCache();
		    ftime = 0;
		}

		/* the feed creates the index of a new group with its values */
		LoadExpireCtl(0);

		/*
		 * readernocemfetch: the spool servers of this fork are kept
		 * up as a reader fork's are, and the pass over all
		 * descriptors times out their requests and the feed's wait
		 * for a notice's body (NocemFetchWait())
		 */
		if (DOpts.ReaderNocem && DOpts.ReaderNocemFetch) {
		    if (dtime < -5 || dtime >= 5) {
			if (!TerminatePending)
			    CheckServerConfig(t, ServersTerminated);
			dtime = 0;
		    }
		    if (atime < -5 || atime >= 30) {
			forceallcheck = 1;
			atime = 0;
		    }
		} else if (atime < -5 || atime >= 30) {
		    drainpass = 1;
		    atime = 0;
		}
		ltime = t;
		counter = 0;
	    }
	}

	/*
	 * readerinitialtimeout, once a second: the clients that sent no
	 * command within the time (see co_InitialDeadline; a feed-only
	 * process has none).  Before the commands read in this pass: one
	 * that came after the time does not count.  While a client may still
	 * get the 400, select() waits at most a second (above), so the check
	 * runs within a second of the deadline.  The deadline is on the
	 * MonoMs() clock, which a change of the time of day does not move;
	 * the wall clock here only sets how often the check runs.  A first
	 * command that comes after the deadline but before the check is
	 * refused by NNCommand2().
	 */
	if (FeedOnlyServer <= 0 && DOpts.ReaderInitialTimeout > 0 &&
		CurTime.tv_sec != initialcheck) {
	    initialcheck = CurTime.tv_sec;
	    InitialPending = 0;
	    ScanThreads(THREAD_NNTP, InitialTimeoutCheck);
	}

	/*
	 * A connect() to a server with several addresses has had its
	 * time (checkSetupTime()).  select() returns within 2 seconds
	 * anyway, so nothing wakes this process more often for it.
	 */
	if (ServerConnectDue != 0 && CurTime.tv_sec >= ServerConnectDue) {
	    ServerConnectDue = 0;
	    forceallcheck = 1;
	}

	for (i = 0; i < MaxFds; ++i) {
	    if (FD_ISSET(i, &rfds) && FD_ISSET(i, &read_only_to_find_eof_fds)) {
		char junk_byte;
		int ret_val;
		int peek_errno;
		/*
		 * This FD is not marked for reading, but select() claims
		 * it has something to say. We don't actually want to read
		 * from it, but we do want to close it if the associated
		 * connection is dead.
		 */
		FD_CLR(i, &rfds);

		/* Use recv() with MSG_PEEK to see if it's closed.
		 * We shouldn't block because we're O_NONBLOCK.
		 */
		ret_val = recv(i, &junk_byte, 1, MSG_PEEK);
		peek_errno = errno;

		/* Blast it if it's gone (peekGone()).  Otherwise, ignore it.
		 */
		if(ret_val <= 0) {
		    ForkDesc *desc;
		    if((desc = FindThread(i, -1)) != NULL &&
			peekGone(desc, ret_val, peek_errno)) {
			Connection *conn = desc->d_Data;

			if(conn) {
			    NNTerminate(conn);
			    DeleteConnection(conn);
			}
			DelThread(desc);
		    }
		}
	    }
	}

	for (i = 0; i < MaxFds; ++i) {
	    if (forceallcheck || TerminatePending ||
		FD_ISSET(i, &rfds) || FD_ISSET(i, &wfds) ||
		(drainpass && TimeoutDraining(i))) {
		ForkDesc *desc;

		if ((desc = FindThread(i, -1)) != NULL) {
		    Connection *conn = desc->d_Data;

		    if (conn) {
			/*
			 * handle output I/O (optimization)
			 */

			MBFlush(conn, &conn->co_TMBuf);
			conn->co_FCounter = 0;
		    } 

		    /*
		     * Function dispatch
		     */

		    switch(desc->d_Type) {
		    case THREAD_READER:
			if (FD_ISSET(i, &rfds) || FD_ISSET(i, &wfds))
			    HandleReaderMsg(desc);
			break;
		    case THREAD_NNTP:		/* client	  */
			conn->co_Func(conn);
			if (conn->co_Auth.dr_ResultFlags & DR_REQUIRE_DNS) {
			    /* Go back to parent for DNS check */
			    conn->co_Auth.dr_Code = 0;
			    conn->co_TMBuf.mh_WEof = 1;
			}
			break;
		    case THREAD_SPOOL:		/* spool server	  */
		    case THREAD_POST:		/* posting server */
			conn->co_Func(conn);
			LogServerInfo(conn, TFd);
			break;
		    default:
			/* panic */
			break;
		    }

		    /*
		     * do not call MBFlush after the function because the
		     * function may be waiting for write data to drain and
		     * we don't want to cause write data to drain here and
		     * then not get a select wakeup later.
		     *
		     * check for connection termination
		     */

		    if (conn) {
			int idleTimeout = 0;	/* close the connection now */
			ReaderDef *rd = conn->co_Auth.dr_ReaderDef;

			if (rd && conn->co_Func != NNTerminate &&
				(conn->co_Flags & COF_TIMEOUTEND) == 0) {
			    /*
			     * idletimeout, sessiontimeout: a session past
			     * either gets one 400 and ends (TimeoutEnd()),
			     * after the reply going out if there is one;
			     * the connection is closed below once the output
			     * still queued, then the 400, has gone out.
			     */
			    int idle = rd->rd_IdleTimeout &&
				conn->co_LastActiveTime + rd->rd_IdleTimeout <=
				CurTime.tv_sec;

			    if (idle || (rd->rd_SessionTimeout &&
				    conn->co_SessionStartTime +
				    rd->rd_SessionTimeout <= CurTime.tv_sec))
				TimeoutEnd(conn, idle);
			} else if (rd) {
			    /*
			     * The session has ended and the connection waits
			     * for its output to go out, or a timeout waits for
			     * the end of the reply going out (TimeoutEnd());
			     * no more 400 from here.  Ended by a timeout
			     * (COF_INITIALEND, COF_TIMEOUTEND): the session
			     * timeout no longer applies, and the idle timeout
			     * stays, for a client that stops reading: the
			     * connection is closed now when none of the output
			     * has gone out for idletimeout seconds
			     * (sessiontimeout without an idletimeout), counted
			     * from co_LastActiveTime: the last write, or the
			     * time the timeout came and the session ended
			     * (TimeoutEnd(), TimeoutReply(),
			     * InitialTimeoutEnd()).  Ended otherwise (QUIT, a
			     * byte limit): by the idle or the session timeout.
			     */
			    time_t idle = rd->rd_IdleTimeout;
			    time_t session = rd->rd_SessionTimeout;

			    if (conn->co_Flags & (COF_INITIALEND|COF_TIMEOUTEND)) {
				if (idle == 0)
				    idle = session;
				session = 0;
			    }
			    if ((idle && conn->co_LastActiveTime + idle <=
				    CurTime.tv_sec) ||
				(session && conn->co_SessionStartTime +
				    session <= CurTime.tv_sec)) {
				logit(LOG_INFO, "timeout output %s (the session had ended, its output was not taken)",
				    conn->co_Auth.dr_Host);
				/*
				 * A reply was still going out: NNTerminate()
				 * takes the client off a request still out at
				 * a server and gives back the group list cache
				 * lock of a LIST.
				 */
				if (conn->co_Func != NNTerminate)
				    NNTerminate(conn);
				idleTimeout = 1;
			    }
			}
			if ((!conn->co_Auth.dr_Code &&
				desc->d_Type == THREAD_NNTP) ||
			    idleTimeout ||
			    (conn->co_RMBuf.mh_REof && 
			    conn->co_TMBuf.mh_WEof &&
			    conn->co_TMBuf.mh_MBuf == NULL) ||
			    (TerminatePending && !conn->co_OvRequest &&
					!(conn->co_Flags & COF_MAYNOTCLOSE))
			) {
			    /*
			     * A request of this client may still be out at
			     * a server: take the client off it, the answer
			     * must not be written into a freed connection.
			     */
			    if (desc->d_Type == THREAD_NNTP && conn->co_SReq)
				NNTerminate(conn);
			    DeleteConnection(conn);
			    DelThread(desc);
			}
		    }
		}
	    }
	}
	forceallcheck = 0;
	drainpass = 0;
	(void)ScanTimers(1, 0);
	if (CanTerminate)
	    break;
    }
    RTStatusClose();
    KPDBClose(KDBActive);
    exit(0);
}

/*
 * readerinitialtimeout: end a reader client that sent no command within the
 * time, with a 400 (RFC 3977 3.2.1), as INN's nnrpd does with its
 * initialtimeout.  InitialTimeoutCheck() is called once a second for each
 * client connection; InitialTimeoutEnd() writes the 400 and ends the session.
 *
 * NNTerminate() only ends the session: the main loop closes the connection
 * once the output still queued (such as the 500 replies to lines of only
 * spaces, then the 400) has gone out, as for any other end of a session.
 * COF_INITIALEND keeps the session timeout from adding a second 400.
 */
static void
InitialTimeoutEnd(Connection *conn)
{
    conn->co_Flags |= COF_INITIALEND;
    logit(LOG_INFO, "timeout initial %s (no command within %d seconds)",
	conn->co_Auth.dr_Host, DOpts.ReaderInitialTimeout);
    LogCmd(conn, '$', "initial timeout: no command");
    MBLogPrintf(conn, &conn->co_TMBuf, "400 %s: No command within %d seconds\r\n",
	conn->co_Auth.dr_VServerDef->vs_HostName, DOpts.ReaderInitialTimeout);
    /*
     * The time the client has for its output (the main loop's check after
     * the end of a session) starts now, not at its last write.
     */
    conn->co_LastActiveTime = CurTime.tv_sec;
    NNTerminate(conn);
    /*
     * Nothing more is read from this client: a line it sends now must not
     * wake select() pass after pass while a ratelimit timer holds the
     * output still to go.
     */
    FD_CLR(conn->co_Desc->d_Fd, &RFds);
}

/*
 * idletimeout and sessiontimeout (dreader.access): end a session past either
 * limit with one 400, the idle one when both have passed.  As for
 * readerinitialtimeout (InitialTimeoutEnd()), NNTerminate() only ends the
 * session: the main loop closes the connection once the output still queued
 * (a reply held back by a ratelimit or a full socket buffer), then the 400,
 * has gone out.
 *
 * Between commands (NNCommand2() waits for one) the session ends now
 * (TimeoutReply()).  So does a client that waits on a server with nothing
 * of the answer in its output yet (NNWaitThread()): a POST, whose answer is
 * one line, or a fetch the spool side has passed nothing of yet (no
 * sr_SpoolOutput, and not COM_BODYNOSTAT, the mode the status line and the
 * headers of an ARTICLE by number leave behind them); the 400 takes the
 * place of the answer, and NNTerminate() takes the client off the request.
 * So does a STAT the spool side has passed its status line for: that line
 * (sr_SpoolOutput) is the whole answer, the rest of the article is read
 * from the server only to keep that link in step and for the cache, and
 * the 400 follows the line.
 * So does a client in the middle of sending an article (NNAcceptArticle()
 * after the 340 of POST or the 335 of IHAVE, or with a TAKETHIS;
 * NNDiscardArticle() for a refused TAKETHIS): no reply is going out, and
 * nothing more of the article is read, so it is not taken.  And so does a
 * feed connection whose answer to an article has been queued while the
 * body of a NoCeM notice is fetched for it (NocemFetchWait(),
 * readernocemfetch): nothing of the fetch goes to the peer, and
 * NNTerminate() takes the connection off the request.
 * Else a reply is going out (an answer that takes more than one pass, such
 * as LIST, OVER or an article a spool server is sending), and a 400 now
 * would land inside it: the reply goes on, and NNCommand() ends the session
 * when it is done, before any other command is read.
 *
 * COF_TIMEOUTEND keeps the main loop from a second timeout.  The time the
 * client has for its output starts now (co_LastActiveTime), again at the end
 * of the session, and with each write that goes out: one that takes none of
 * it for idletimeout seconds (sessiontimeout without an idletimeout) is closed
 * without it, the rest of the reply and the 400 included.
 */
static void
TimeoutEnd(Connection *conn, int idle)
{
    conn->co_Flags |= COF_TIMEOUTEND;
    if (idle)
	conn->co_Flags |= COF_TIMEOUTIDLE;
    logit(LOG_INFO, "timeout %s %s", idle ? "idle" : "session",
	conn->co_Auth.dr_Host);
    conn->co_LastActiveTime = CurTime.tv_sec;
    if (conn->co_Func == NNCommand2 ||
	conn->co_Func == NNAcceptArticle || conn->co_Func == NNDiscardArticle ||
	conn->co_Func == NocemFetchWait ||
	(conn->co_Func == NNWaitThread && conn->co_SReq != NULL &&
	 conn->co_SReq->sr_CConn == conn &&
	 (conn->co_SReq->sr_Post || conn->co_ArtMode == COM_STAT ||
	  (!conn->co_SReq->sr_SpoolOutput && conn->co_ArtMode != COM_BODYNOSTAT))))
	TimeoutReply(conn);
}

/*
 * The 400 of a timeout (TimeoutEnd()) and the end of the session, with no
 * reply going out: from TimeoutEnd() between commands, in the middle of an
 * article the client sends, or while nothing of the answer to a request at
 * a server has been sent (a NoCeM fetch sends none) or all of it (a STAT),
 * from NNCommand() once the reply is done.
 */
static void
TimeoutReply(Connection *conn)
{
    MBLogPrintf(conn, &conn->co_TMBuf, "400 %s: %s timeout.\r\n",
	conn->co_Auth.dr_VServerDef->vs_HostName,
	(conn->co_Flags & COF_TIMEOUTIDLE) ? "Idle" : "Session");
    conn->co_LastActiveTime = CurTime.tv_sec;
    NNTerminate(conn);
    /*
     * Nothing more is read from this client: a line it sends now must not
     * wake select() pass after pass while a ratelimit timer holds the
     * output still to go.
     */
    FD_CLR(conn->co_Desc->d_Fd, &RFds);
}

/*
 * A feed-only process has no pass over all descriptors (unless
 * readernocemfetch), and a connection whose output does not move gives
 * select() nothing to wake it for.  So the main loop looks at the
 * connections a timeout has ended (TimeoutEnd()) every 30 seconds on their
 * own: its check closes one that has taken none of its output in time.
 */
static int
TimeoutDraining(int fd)
{
    ForkDesc *desc = FindThread(fd, -1);
    Connection *conn;

    if (desc == NULL || desc->d_Type != THREAD_NNTP ||
	    (conn = desc->d_Data) == NULL)
	return(0);
    return((conn->co_Flags & COF_TIMEOUTEND) != 0);
}

static void
InitialTimeoutCheck(ForkDesc *desc)
{
    Connection *conn = desc->d_Data;

    if (conn == NULL || conn->co_InitialDeadline == 0)
	return;
    /*
     * -1: the greeting is still going out, the time has not started
     * (MBFlush() sets the deadline).  Else the deadline is in MonoMs()
     * milliseconds, the time after the greeting went out.
     */
    if (conn->co_InitialDeadline < 0 || MonoMs() < conn->co_InitialDeadline) {
	++InitialPending;
	return;
    }
    InitialTimeoutEnd(conn);
}

void
HandleReaderMsg(ForkDesc *desc)
{
    int r;
    int recv_fd;
    DnsRes  dres;

    while ((r = RecvMsg(desc->d_Fd, &recv_fd, &dres)) == sizeof(DnsRes)) {
	if (recv_fd >= MAXFDS) {
	    logit(LOG_WARNING, "fd too large %d/%d, increase MAXFDS for select. Closing fd", recv_fd, MAXFDS);
	    /*
	     * Tell the main server that we are done with the connection
	     */
	    SendMsg(TFd, recv_fd, &dres);
	    close(recv_fd);	/* the main server has its own copy */
	} else if (recv_fd == RECV_FD_LOST) {
	    /*
	     * The connection's descriptor was dropped on the way: hand the
	     * message back so the main server releases the connection.  If
	     * the cached overview groups hold the descriptors, the next
	     * GetOverInfo() closes some.
	     */
	    OverCacheFdPressure();
	    SendMsg(TFd, -1, &dres);
	} else if (recv_fd >= 0) {
	    ForkDesc *ndesc;
	    Connection *conn;
	    char vsbuf[sizeof(conn->co_Auth.dr_VServerDef->vs_Name)];
	    char hsbuf[sizeof(conn->co_Auth.dr_AuthUser) +
			sizeof(conn->co_Auth.dr_IdentUser) +
			sizeof(conn->co_Auth.dr_Host) + 2];

	    if (ReadAccessCache() == 1) {
		ScanThreads(THREAD_NNTP, UpdateAuthDetails);
		ScanThreads(THREAD_SPOOL, UpdateAuthDetails);
		ScanThreads(THREAD_READER, UpdateAuthDetails);
		ScanThreads(THREAD_SPOOL, UpdateAuthDetails);
		ScanThreads(THREAD_FEEDER, UpdateAuthDetails);
		ClearOldAccessMap();
	    }
	    SetAuthDetails(&dres, dres.dr_ReaderName);

	    ndesc = AddThread("client", recv_fd, -1, THREAD_NNTP, makeReaderSlot(), 0);
	    ++NumReaders;
	    if (DebugOpt)
		printf("add thread fd=%d\n", recv_fd);

	    FD_SET(ndesc->d_Fd, &WFds);	/* will cause immediate effect */
	    conn = InitConnection(ndesc, &dres);
	    if (conn->co_Auth.dr_Flags & DF_FEED)
		conn->co_Flags |= COF_SERVER;

	    snprintf(vsbuf, sizeof(vsbuf), "%s", conn->co_Auth.dr_VServerDef->vs_Name);

	    snprintf(hsbuf, sizeof(hsbuf), "%s%s%s%s%s",
		*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
		*conn->co_Auth.dr_AuthUser ? "/" : "",
		*conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
		*conn->co_Auth.dr_IdentUser ? "@" : "",
		conn->co_Auth.dr_Host);
	    vsbuf[10] = '\0';
	    hsbuf[30] = '\0';
	    RTStatusBase(conn->co_Desc->d_Slot, "ACTV %-10s %-30s", vsbuf, hsbuf);

	    StatusUpdate(conn, "(startup)");
#ifdef SQLITE_READER_ENABLED
	    /* An initial open failure is logged by OvSqliteOpen. While
	     * unavailable refuse connections explicitly, without running
	     * commands on an uninitialized overview handle. */
	    if (LiveRetryAt) {
		if (MonoMs() >= LiveRetryAt)
		    LiveRetryAt = OvSqliteOpen(0) ? 0 : MonoMs() + 5000;
		if (LiveRetryAt) {
		    conn->co_Auth.dr_ResultFlags &= ~DR_REQUIRE_DNS;
		    MBLogPrintf(conn, &conn->co_TMBuf, "400 Overview unavailable\r\n");
		    NNTerminate(conn);
		    continue;
		}
	    }
#endif
	    if (conn->co_Auth.dr_ResultFlags & DR_REQUIRE_DNS) {
		NNAuthDone(conn);
	    } else {
		/*
		 * readerinitialtimeout: a new reader client has that long
		 * for its first command (one coming back from AUTHINFO,
		 * above, has sent it).  Not for a feed (COF_SERVER), which
		 * every connection of a feed-only process is.  The time
		 * starts once the greeting has gone out (RFC 3977 3.5: the
		 * client waits for it), which a ratelimit can hold for
		 * seconds: -1 until then, see MBFlush().  Behind haproxy
		 * there is no greeting, and the time for the PROXY line
		 * starts at once.
		 */
		if (DOpts.ReaderInitialTimeout > 0 &&
			(conn->co_Flags & COF_SERVER) == 0) {
		    conn->co_InitialDeadline = -1;
		    ++InitialPending;
		}
		NNWriteHello(conn);
		/*
		 * The proxy's line was already there: the main loop hands
		 * the connection back in the next pass, and NNCommand2()
		 * runs no command until then.
		 */
		if (conn->co_Auth.dr_ResultFlags & DR_REQUIRE_DNS) {
	          FD_SET(ndesc->d_Fd, &WFds);
                }
	    }
	} else {
	    if (DebugOpt)
		printf("recvmsg(): EOF1\n");
	    DelThread(desc);
	    TerminatePending = 1;
	    return;
	}
    }

    /*
     * If recv error, check errno.  If temporary error,
     * leave r negative (select loop).  Set r = 0 to 
     * terminate.
     */

    if (r != sizeof(DnsRes) && r != -1) {
	if (DebugOpt)
	    printf("recvmsg(): Bad size read from RecvMsg\n");
    }
    if (r < 0) {
	if (errno != EINTR &&
	    errno != EWOULDBLOCK &&
	    errno != EAGAIN
	) {
	    r = 0;
	}
    }

    /*
     * EOF (or error)
     */

    if (r == 0) {
	if (DebugOpt)
	    printf("recvmsg(): EOF/error from parent %s\n", strerror(errno));
	DelThread(desc);
	TerminatePending = 1;
    }
}

Connection *
InitConnection(ForkDesc *desc, DnsRes *dres)
{
    MemPool    *pool = NULL;
    Connection *conn = zalloc(&pool, sizeof(Connection));

    desc->d_Data = conn;

    if (dres)
	conn->co_Auth = *dres;

    /*
     * Default support for large article numbers (>2147483647)
     * This doesn't conform to RFC3977 paragraph 6, which says
     * "Article numbers MUST lie between 1 and 2,147,483,647, inclusive."
     * but most clients support it anyway.
     */
    conn->co_Numbering = CON_RFC977;

    conn->co_Desc = desc;
    conn->co_MemPool = pool;
    gettimeofday(&conn->co_RateTv, NULL);
    conn->co_LastActiveTime = conn->co_SessionStartTime = conn->co_RateTv.tv_sec;
    MBInit(&conn->co_TMBuf, desc->d_Fd, &conn->co_MemPool, &conn->co_BufPool);
    MBInit(&conn->co_RMBuf, desc->d_Fd, &conn->co_MemPool, &conn->co_BufPool);
    MBInit(&conn->co_ArtBuf, -1, &conn->co_MemPool, &conn->co_BufPool);

    if (conn->co_Desc->d_Type == THREAD_NNTP) {
	conn->co_ClientTotalByteCount = 0.0;
	conn->co_ClientTotalArticleCount = 0;
	conn->co_ClientGroupByteCount = 0.0;
	conn->co_ClientGroupArticleCount = 0;
	conn->co_ClientGroupCount = conn->co_ClientPostCount = 0;
	conn->co_CommandCount = 0;
	conn->co_RMBuf.mh_MaxLine = CLIENT_MAXLINE;
    }

    return(conn);
}

/*
 * Did the last SendMsg() fail only because the descriptor could not be
 * passed (too many in flight)?  Then nothing was sent.
 */
static int
SendMsgFdRefused(void)
{
#ifdef ETOOMANYREFS
    return(errno == ETOOMANYREFS);
#else
    return(0);
#endif
}

void
DeleteConnection(Connection *conn)
{
    MemPool *mpool = conn->co_MemPool;

#ifdef SQLITE_READER_ENABLED
    if (conn->co_OvRequest)
	OvWriterDetach(conn);
#endif
    NocemFeedEnd(conn, 0, NULL);	/* a NoCeM copy of an article cut off */

    if (conn->co_Desc->d_Type == THREAD_SPOOL) {
	conn->co_LastServerLog = 1;
	LogServerInfo(conn, TFd);
    } else if (conn->co_Desc->d_Type == THREAD_NNTP) {
	char statbuf[1024];
	char vsbuf[sizeof(conn->co_Auth.dr_VServerDef->vs_Name)];
	char hsbuf[sizeof(conn->co_Auth.dr_AuthUser) +
		sizeof(conn->co_Auth.dr_IdentUser) +
		sizeof(conn->co_Auth.dr_Host) + 2];

	snprintf(vsbuf, sizeof(vsbuf), "%s", conn->co_Auth.dr_VServerDef->vs_Name);

	snprintf(hsbuf, sizeof(hsbuf), "%s%s%s%s%s",
		*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
		*conn->co_Auth.dr_AuthUser ? "/" : "",
		*conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
		*conn->co_Auth.dr_IdentUser ? "@" : "",
		conn->co_Auth.dr_Host);
	vsbuf[10] = '\0';
	hsbuf[30] = '\0';
	RTStatusBase(conn->co_Desc->d_Slot, "CLSD %-10s %-30s", vsbuf, hsbuf);

	GroupStats(conn);

	snprintf(statbuf, sizeof(statbuf), "exit articles %lu groups %lu posts %lu bytes %.0f", conn->co_ClientTotalArticleCount, conn->co_ClientGroupCount, conn->co_ClientPostCount, conn->co_ClientTotalByteCount);
	LogCmd(conn, '$', statbuf);
	/*
	 * no command line was read from the client (see co_CommandCount);
	 * the close may be the client's (EOF, reset) or ours (idle timeout)
	 */
	if (conn->co_CommandCount == 0)
	    LogCmd(conn, '$', "connection ended before first command");
	if (conn->co_RMBuf.mh_RErrno != 0) {
	    snprintf(statbuf, sizeof(statbuf), "read error: %s (taken as EOF)", strerror(conn->co_RMBuf.mh_RErrno));
	    LogCmd(conn, '$', statbuf);
	}

	StatusUpdate(conn, "(closed)");
	freeReaderSlot(conn->co_Desc->d_Slot);
	--NumReaders;
	/*
	 * Inform the main server that we are done with the descriptor
	 * by writing the DnsRes structure back to it, so the main server
	 * can track who from where is connecting to what and when that
	 * connection terminates.
	 */
	conn->co_Auth.dr_ByteCount = conn->co_TMBuf.mh_TotalBytes;
	if (SendMsg(TFd, conn->co_Desc->d_Fd, &conn->co_Auth) < 0 &&
	    SendMsgFdRefused()) {
	    /*
	     * The descriptor cannot go along (ETOOMANYREFS, too many in
	     * flight; nothing was sent): answer an AUTHINFO login here and
	     * still tell the main server that the connection is gone.
	     */
	    if (conn->co_Auth.dr_ResultFlags & DR_REQUIRE_DNS) {
		char errbuf[NNTP_MAXREPLY + 1];

		ReplyLine(errbuf, sizeof(errbuf), DOpts.NewsAdmin, "",
		    "400 %s: Server too busy - please try later",
		    DOpts.ReaderHostName);
		WriteBestEffort(conn->co_Desc->d_Fd, errbuf, strlen(errbuf));
	    }
	    SendMsg(TFd, -1, &conn->co_Auth);
	}
    }

    FreeControl(conn);
    MZFree(conn);
    freePool(&conn->co_BufPool);
    freePool(&mpool);		/* includes Connection structure itself */
}

void
NNTerminate(Connection *conn)
{
#ifdef SQLITE_READER_ENABLED
    if (conn->co_OvRequest)
	OvWriterDetach(conn);
#endif
    conn->co_Func = NNTerminate;
    conn->co_State = "term";
    conn->co_RMBuf.mh_REof = 1;
    conn->co_TMBuf.mh_WEof = 1;
    /* a session that ends gets no readerinitialtimeout 400 any more */
    conn->co_InitialDeadline = 0;

    /*
     * conn->co_SReq is only non-NULL for a client
     * connection.  Server use of the field will have
     * already NULL'd it out in NNServerTerminate().
     *
     * The problem we have is that the server may be actively
     * using the client connection's MBuf's and be in some 
     * intermediate state.  Therefore, we must change the SReq
     * to point to a sink-NULL client XXX.
     */
    if (conn->co_SReq) {
	if (conn->co_SReq->sr_CConn != conn)
	    fatal("NNTerminate(): server conn had non_NULL co_SReq");
	/* 
	 * Disconnect the co_SReq from the client.  This will cause
	 * the server operation-in-progress to abort, if possible.
	 */
	conn->co_SReq->sr_CConn = NULL;
	conn->co_SReq = NULL;
    }

    /*
     * If this connection was performing a list operation and had the
     * active cache locked, unlock it. If it was building the cache,
     * blast the cache because it's half-built.
     */
    if (conn->co_ListCacheMode == ACMODE_READ)
	ActiveCacheReadUnlock();
    if (conn->co_ListCacheMode == ACMODE_WRITE) {
	ActiveCacheFreeMain();
	ActiveCacheWriteUnlock();
    }
    /*
     * NNTerminate() runs again for a session that has ended (it is its
     * co_Func, called on each pass until the connection is closed); the
     * lock must be given back only once.
     */
    conn->co_ListCacheMode = ACMODE_NONE;
    MBFlush(conn, &conn->co_TMBuf);
    /*
     * While a ratelimit timer holds the output, MBFlush() writes nothing
     * and the timer sets WFds when it fires; setting it here would wake
     * select() at once for the writable socket, again and again.
     */
    if (conn->co_Desc->d_Timer == NULL)
	FD_SET(conn->co_Desc->d_Fd, &WFds);
}

void
ClientSetTCPOpts(Connection *conn)
{
#ifdef	IP_TOS
    int ipTOS;
#endif

#ifdef	IP_TOS
    if (((ipTOS = conn->co_Auth.dr_ReaderDef->rd_SetTOS)) >= 0)
	if (setsockopt((&conn->co_TMBuf)->mh_Fd, IPPROTO_IP, IP_TOS, (char *)&ipTOS, sizeof(ipTOS)) < 0) {
	    syslog(LOG_ERR, "setsockopt IP_TOS to %d on client fd %d: %m", ipTOS, (&conn->co_TMBuf)->mh_Fd);
	}
#endif

    if (conn->co_Auth.dr_ReaderDef->rd_RxBufSize)
	if (setsockopt((&conn->co_TMBuf)->mh_Fd, SOL_SOCKET, SO_RCVBUF, (void *)&conn->co_Auth.dr_ReaderDef->rd_RxBufSize, sizeof(int)) < 0) {
	    syslog(LOG_ERR, "setsockopt SO_RCVBUF to %d on client fd %d: %m", conn->co_Auth.dr_ReaderDef->rd_RxBufSize, (&conn->co_TMBuf)->mh_Fd);
	}
    if (conn->co_Auth.dr_ReaderDef->rd_TxBufSize)
	if (setsockopt((&conn->co_TMBuf)->mh_Fd, SOL_SOCKET, SO_SNDBUF, (void *)&conn->co_Auth.dr_ReaderDef->rd_TxBufSize, sizeof(int)) < 0) {
	    syslog(LOG_ERR, "setsockopt SO_SNDBUF to %d on client fd %d: %m", conn->co_Auth.dr_ReaderDef->rd_TxBufSize, (&conn->co_TMBuf)->mh_Fd);
	}
}

void
NNAuthDone(Connection *conn)
{
    conn->co_Auth.dr_ResultFlags = 0;
    if (conn->co_Auth.dr_Code == 1 && (conn->co_Auth.dr_Flags & DF_AUTHREQUIRED) == 0) {
	conn->co_Auth.dr_Flags &= ~DF_AUTHREQUIRED;
	conn->co_Flags |= COF_AUTHINFO;
	ClientSetTCPOpts(conn);
	MBLogPrintf(conn, &conn->co_TMBuf, "281 Ok\r\n");
	logit(LOG_DEBUG,
		"Access granted to %s via %s", conn->co_Auth.dr_Host,
		conn->co_Auth.dr_ReaderName);
	NNCommand(conn);
    } else {
	MBLogPrintf(conn, &conn->co_TMBuf, "481 Authentication failed\r\n");
	NNTerminate(conn);
    }
}

char *
WelcomeString(char *base, Vserver *vs, const char *servertype)
{
    static char r[512];
    int l = 0;
    char *shorthost = vs->vs_HostName;
    char *e = strchr(shorthost, '.');
    int shlen = e ? e - shorthost : strlen(shorthost);

    /*
     * The text is cut at the end of r: snprintf() returns the length it
     * wanted, so l is held at the last byte, which stays for the '\0'.
     */
    r[0] = 0;
    while (l < (int)sizeof(r) - 1 && *base) {
	if (*base == '%') {
	    int n = 0;

	    if (*++base == 0)
		break;		/* a '%' at the end: nothing follows */
	    switch (*base) {
		case 'a':
		    n = snprintf(&r[l], sizeof(r) - l, "%s", vs->vs_NewsAdm);
		    break;
		case 'c':
		    n = snprintf(&r[l], sizeof(r) - l, "%s", vs->vs_ClusterName);
		    break;
		case 'h':
		    n = snprintf(&r[l], sizeof(r) - l, "%s", vs->vs_HostName);
		    break;
		case 'H':
		    n = snprintf(&r[l], sizeof(r) - l, "%.*s", shlen, vs->vs_HostName);
		    break;
		case 'o':
		    n = snprintf(&r[l], sizeof(r) - l, "%s", vs->vs_Org);
		    break;
		case 't':
		    n = snprintf(&r[l], sizeof(r) - l, "%s", servertype);
		    break;
		case 'v':
		    n = snprintf(&r[l], sizeof(r) - l, "Diablo %s-%s", VERS, SUBREV);
		    break;
	    }
	    if (n > 0)
		l += n;
	    if (l > (int)sizeof(r) - 1)
		l = sizeof(r) - 1;
	    base++;
	} else {
	    r[l++] = *base++;
	}
    }
    r[l] = '\0';
    return(r);
}

void
NNWriteHello(Connection *conn)
{
    const char *postingOk = "(no posting)";
    const char *noReading = "";
    const char *serverType = "NNRP";
    char line[NNTP_MAXREPLY + 1];
    char tail[32];			/* " (no posting)(no reading)." */

    if (conn->co_Auth.dr_Flags & DF_POST)
	postingOk = "(posting ok)";
    if (conn->co_Flags & COF_SERVER) {
	serverType = "NNTP-FEED";
    } else if ((conn->co_Auth.dr_Flags & DF_READ) == 0) {
	noReading = "(no reading)";
    }
    if ((conn->co_Auth.dr_Flags & (DF_FEED|DF_READ|DF_POST|DF_AUTHREQUIRED)) == 0) {
	ReplyLine(line, sizeof(line), conn->co_Auth.dr_VServerDef->vs_NewsAdm, ".",
	    "502 %s: Access denied to your node",
	    conn->co_Auth.dr_VServerDef->vs_HostName);
	MBLogPrintf(conn, &conn->co_TMBuf, "%s", line);
	NNTerminate(conn);
	return;
    }

    ClientSetTCPOpts(conn);

    if (conn->co_Auth.dr_Flags & DF_HAPROXY) {
      NNCommand(conn);
      return;
    }

    /*
     * At most NNTP_MAXREPLY octets (ReplyLine()): a host name and newsadmin
     * of up to 255 characters each do not fit together, the newsadmin is
     * left out then; a long welcome text is cut before "(posting ok)".
     */
    if (*conn->co_Auth.dr_VServerDef->vs_Welcome) {
	snprintf(tail, sizeof(tail), " %s%s", postingOk, noReading);
	ReplyLine(line, sizeof(line), NULL, tail,
		"%d %s",
		(conn->co_Auth.dr_Flags & DF_POST) ? 200 : 201,
		WelcomeString(conn->co_Auth.dr_VServerDef->vs_Welcome,
					conn->co_Auth.dr_VServerDef,
					serverType));
    } else {
	snprintf(tail, sizeof(tail), " %s%s.", postingOk, noReading);
	ReplyLine(line, sizeof(line), conn->co_Auth.dr_VServerDef->vs_NewsAdm, tail,
		"%d %s %s Service Ready",
		(conn->co_Auth.dr_Flags & DF_POST) ? 200 : 201,
		conn->co_Auth.dr_VServerDef->vs_HostName,
		serverType);
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "%s", line);
    NNCommand(conn);
}

/*
 * NNCommand() - general command entry.  Attempt to flush output data
 *		 and then go onto the appropriate command set.
 */

#define CMDF_AUTH	0x00000001
#define CMDF_SERVER	0x00000002
#define CMDF_READER	0x00000004
#define CMDF_NOTFEEDONLY 0x00000008
/*
 * CMDF_READ: the command returns articles, overview or header data, or
 * groups and their contents, so it needs read access ("read yes" in the
 * readerdef: DF_READ).  For LIST, NNTPList() checks its group keywords.
 */
#define CMDF_READ	0x00000010

typedef struct Command {
    const char *cmd_Name;
    int		cmd_Flags;
    void	(*cmd_Func)(Connection *conn, char **pptr);
    const char	*cmd_Help;
    int		cmd_DRBC_Type;
} Command;

Command Cmds[] = {
    { 
	"article",
	CMDF_AUTH|CMDF_SERVER|CMDF_READER|CMDF_NOTFEEDONLY|CMDF_READ,
	NNTPArticle,
	"[MessageID|Number]",
	DRBC_ARTICLE
    },
    { 
	"body",
	CMDF_AUTH|CMDF_SERVER|CMDF_READER|CMDF_NOTFEEDONLY|CMDF_READ,
	NNTPBody,
	"[MessageID|Number]",
	DRBC_BODY
    },
    { 
	"capabilities",
	0	 |CMDF_SERVER|CMDF_READER,
	NNTPCapabilities,
	"",
	DRBC_NONE
    },
    { 
	"date",		
	0	 |CMDF_SERVER|CMDF_READER,
	NNTPDate,
	"",
	DRBC_NONE
    },
    { 
	"head",	
	CMDF_AUTH|CMDF_SERVER|CMDF_READER|CMDF_NOTFEEDONLY|CMDF_READ,
	NNTPHead,
	"[MessageID|Number]",
	DRBC_HEAD
    },
    { 
	"help",		
	0	 |CMDF_SERVER|CMDF_READER,
	NNTPHelp,
	"",
	DRBC_NONE
    },
    { 
	"ihave",
	CMDF_AUTH|CMDF_SERVER|CMDF_READER,
	NNTPIHave,
	"",
	DRBC_NONE
    },
    { 
	"takethis",	
	CMDF_AUTH|CMDF_SERVER|0		 ,
	NNTPTakeThis,
	"MessageID",
	DRBC_NONE
    },
    { 
	"check",
	CMDF_AUTH|CMDF_SERVER|0		 ,
	NNTPCheck,
	"MessageID",
	DRBC_NONE
    },
    { 
	"mode",
	CMDF_AUTH|CMDF_READER,
	NNTPMode,
	"reader|stream",
	DRBC_NONE
    },
    { 
	"mode",
	CMDF_AUTH|CMDF_SERVER,
	NNTPMode ,
	"reader|stream|headfeed",
	DRBC_NONE
    },
    { 
	"slave",
	CMDF_AUTH|CMDF_SERVER|CMDF_READER,
	NNTPSlave,
	"",
	DRBC_NONE
    },
    { 
	"quit",
	0	 |CMDF_SERVER|CMDF_READER,
	NNTPQuit,
	"",
	DRBC_NONE
    },
    { 
	"group",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPGroup ,
	"newsgroup",
	DRBC_NONE
    },
    { 
	"last",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPLast,
	"",
	DRBC_NONE
    },
    { 
	"next",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPNext,
	"",
	DRBC_NONE
    },
    { 
	"list",
	CMDF_AUTH|0	     |CMDF_READER,
	NNTPList,
	"[active|active.times|newsgroups|extensions|distributions|distrib.pats|moderators|overview.fmt|subscriptions]",
	DRBC_LIST
    },
    { 
	"listgroup",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPListGroup,
	"newsgroup",
	DRBC_LIST
    },
    { 
	"newgroups",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPNewgroups,
	"yymmdd hhmmss [\"GMT\"] [<distributions>]",
	DRBC_LIST
    },
    { 
	"newnews",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPNewNews,
	"newsgroups yymmdd hhmmss [\"GMT\"] [<distribution>]",
	DRBC_LIST
    },
    { 
	"post",	
	CMDF_AUTH|0	     |CMDF_READER,
	NNTPPost,
	"",
	DRBC_NONE
    },
    { 
	"stat",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPStat,
	"[MessageID|Number]",
	DRBC_NONE
    },
    { 
	"xgtitle",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPXGTitle,
	"[group_pattern]",
	DRBC_LIST
    },
    { 
	"xhdr",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPXHdr,
	"header [range|MessageID]",
	DRBC_XHDR
    },
    { 
	"hdr",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPHdr,
	"header [range|MessageID]",
	DRBC_XHDR
    },
    { 
	"over",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPOver,
	"[range]",
	DRBC_XOVER
    },
    { 
	"xover",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPXOver,
	"[range]",
	DRBC_XOVER
    },
    { 
	"xzver",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPXZver,
	"[range]",
	DRBC_XZVER
    },
    { 
	"xpat",
	CMDF_AUTH|0	     |CMDF_READER|CMDF_READ,
	NNTPXPat,
	"header range|MessageID pat",
	DRBC_XHDR
    },
    { 
	"xpath",
	CMDF_AUTH|0	     |CMDF_READER,
	NNTPXPath,
	"MessageID",
	DRBC_XHDR
    },
    { 
	"xnumbering",
	CMDF_AUTH|CMDF_READER,
	NNTPXNumbering,
	"rfc3977|rfc977|window",
	DRBC_NONE
    },
    { 
	"authinfo",
	0	 |CMDF_SERVER|CMDF_READER,
	NNTPAuthInfo,
	"user Name|pass Password",
	DRBC_NONE
    }
};

void 
NNCommand(Connection *conn)
{
#ifdef SQLITE_READER_ENABLED
    /* A locally rejected member ends collection. Keep its reply behind
     * the unconfirmed articles, and leave the next command untouched. */
    if (conn->co_OvBatch && conn->co_FCounter)
	return;
#endif

    /*
     * Check for changes to the access cache before every command
     */

    if (ReadAccessCache() == 1) {
	ScanThreads(THREAD_NNTP, UpdateAuthDetails);
	ScanThreads(THREAD_SPOOL, UpdateAuthDetails);
	ScanThreads(THREAD_READER, UpdateAuthDetails);
	ScanThreads(THREAD_SPOOL, UpdateAuthDetails);
	ScanThreads(THREAD_FEEDER, UpdateAuthDetails);
	ClearOldAccessMap();
    }

    MBFlush(conn, &conn->co_TMBuf);

    /*
     * idletimeout or sessiontimeout came during the reply that is done now
     * (TimeoutEnd()): its 400, and no further command.
     */
    if ((conn->co_Flags & COF_TIMEOUTEND) && conn->co_Func != NNTerminate) {
	TimeoutReply(conn);
	return;
    }

    if (conn->co_Auth.dr_ReaderDef->rd_ByteLimit &&
	    conn->co_Auth.dr_ReaderDef->rd_ByteLimit <
	    conn->co_ClientTotalByteCount) {
	logit(LOG_INFO, "bytelimit session %s byte=%.0f/%d",
		conn->co_Auth.dr_Host,
		conn->co_ClientTotalByteCount,
		conn->co_Auth.dr_ReaderDef->rd_ByteLimit);
	MBLogPrintf(conn,
	    &conn->co_TMBuf,
	    "400 %s: Session byte limit reached.\r\n",
	    conn->co_Auth.dr_VServerDef->vs_HostName
	);
	/*
	 * End here: NNCommand2() would take the connection back and run
	 * the commands already read after the 400.  The direct update of
	 * co_LastActiveTime after NNCommand2() is skipped; MBFlush() still
	 * updates it after each write that goes out, so a client that stops
	 * reading can be ended by an idle timeout if one is set.
	 */
	NNTerminate(conn);
	return;
    }
    NNCommand2(conn);
    conn->co_LastActiveTime = CurTime.tv_sec;
}

void
NNCommand2(Connection *conn)
{
    char *ptr;
    char *cmd;
    char *buf;
    Command *scan;
    int len;
    int nul;

    conn->co_Func = NNCommand2;
    conn->co_State = "waitcmd";

    /*
     * DR_REQUIRE_DNS: the connection goes back to the main server for the
     * check of the client's own address (after a PROXY or "proxied" line,
     * below) or of an AUTHINFO login; the main loop hands it back when
     * this call returns.  Until then no further line is read or run.  A
     * proxy line taken when the connection came in (HandleReaderMsg())
     * leaves the hand-back to the next pass, which calls this first: a
     * command sent with that line would otherwise be run with the access
     * of the proxy's readerdef, before the check.
     */
    if (conn->co_Auth.dr_ResultFlags & DR_REQUIRE_DNS)
	return;

    /*
     * we have to be careful in regards to recursive operation, nor do
     * we want one descriptor to hog the process.  We can't set RFds
     * because the next command may already be entirely loaded into an
     * MBuf so setting RFds may not unblock us.  Instead, we set WFds
     * which basically forces a wakeup at some point in the future.
     */

    if (conn->co_FCounter) {
	FD_SET(conn->co_Desc->d_Fd, &WFds);
	/*
	 * if the other side closed the connection, select() is
	 * not going to wake up for write(!) so set RFds too.
	 */
	if (conn->co_TMBuf.mh_WError)
	    FD_SET(conn->co_Desc->d_Fd, &RFds);
	return;
    }
    ++conn->co_FCounter;

    /*
     * if there is still more than 256K of output pending,
     * do not process the next command.
     */
    if (conn->co_TMBuf.mh_Bytes > (256*1024) && !conn->co_TMBuf.mh_WError)
	return;

    /*
     * An article or a list still to be written goes out before the next
     * command is read, if the readerdef does not have one ratelimit for all
     * commands: MBFlush() limits all that waits by the type of the command
     * that runs, so the next one would change the limit of these bytes.
     * Replies of the class "other" (DRBC_NONE) hold nothing up: status
     * lines, but also the text of HELP and CAPABILITIES.
     */
    if (conn->co_ByteCountType != DRBC_NONE && conn->co_TMBuf.mh_MBuf != NULL &&
	    !conn->co_TMBuf.mh_WError) {
	int i;

	for (i = 1; i < DRBC_XXXX; ++i) {
	    if (conn->co_Auth.dr_ReaderDef->rd_RateLimit[i] !=
				conn->co_Auth.dr_ReaderDef->rd_RateLimit[0]) {
		/*
		 * Set when this readerdef had one limit, before a new
		 * dreader.access: select() would return for each command
		 * that waits.  MBReadLine() sets it again.
		 */
		FD_CLR(conn->co_Desc->d_Fd, &RFds);
		return;
	    }
	}
    }

    /*
     * get command.  The connection can stay open for days: it does not keep
     * the memory of the articles it has sent or got.
     */

    MBRelease(conn);
    if ((len = MBReadLine(&conn->co_RMBuf, &buf)) == 0) {
	StatusUpdate(conn, "(idle)");
	return;
    }

    conn->co_ByteCountType = DRBC_NONE;

    /*
     * check EOF
     */

    if (len < 0 || conn->co_TMBuf.mh_WError) {
	if (conn->co_RMBuf.mh_RError)
	    MBLogPrintf(conn, &conn->co_TMBuf, "500 Line too long\r\n");
	NNTerminate(conn);
	return;
    }

    /*
     * a NUL byte in the line, seen before the line is used as a C string;
     * MBReadLine() put a NUL in the place of the newline (a last line at
     * EOF has none: its NUL is behind the len bytes, which are all data)
     */
    {
	int clen = len;

	if (!conn->co_RMBuf.mh_NoNL && clen > 0 && buf[clen - 1] == '\0')
	    --clen;
	if (clen > 0 && buf[clen - 1] == '\r')
	    --clen;
	nul = (memchr(buf, 0, clen) != NULL);
    }

    /*
     * strip CR LF
     */

    ptr = buf;

    if (len > 1 && ptr[len-2] == '\r')
	ptr[len-2] = 0;

    if (DebugOpt)
	printf("command: %s\n", MaskAuthInfo(ptr));

    ++conn->co_CommandCount;
    /*
     * useproxied and haproxy apply to this line only, if it is the first
     * (below): once DF_LINEREAD is set, SetAuthDetails() no longer sets
     * them.  The flag goes along with the hand-backs to the main server.
     */
    conn->co_Auth.dr_Flags |= DF_LINEREAD;
    LogCmd(conn, '<', MaskAuthInfo(ptr));

    /*
     * readerinitialtimeout: a line read after the deadline, before the
     * once-a-second check (InitialTimeoutCheck()) has ended the session, is
     * not taken, also not a proxy's PROXY or "proxied" line (below): the
     * client gets the 400.
     */
    if (conn->co_InitialDeadline > 0 && MonoMs() >= conn->co_InitialDeadline) {
	InitialTimeoutEnd(conn);
	return;
    }

    if ((conn->co_Auth.dr_Flags & (DF_HAPROXY|DF_USEPROXIED)) &&
	!ProxyFromOk(conn->co_Auth.dr_ReaderDef, &conn->co_Auth.dr_Addr)) {
      /* the peer is not one of the readerdef's proxyfrom addresses */
      MBLogPrintf(conn,
          &conn->co_TMBuf,
          "400 %s: Proxy authentication failure.\r\n",
          conn->co_Auth.dr_VServerDef->vs_HostName
      );
      NNTerminate(conn);
      return;
    }

#ifdef INET6
    /*
     *  HAProxy PROXY protocol.
     *  Syntax: PROXY TCP[46] srcaddr dstaddr srcport dstport
     */
    if (conn->co_Auth.dr_Flags & DF_HAPROXY) {
      struct addrinfo hints, *ai;
      char *cmd;
      char *srcaddr = NULL, *srcport = NULL;
      char *dstaddr = NULL, *dstport = NULL;
      char *proto = NULL;

      cmd = parseword(&ptr, " ");
      proto = parseword(&ptr, " ");
      srcaddr = parseword(&ptr, " ");
      dstaddr = parseword(&ptr, " ");
      srcport = parseword(&ptr, " ");
      dstport = parseword(&ptr, " ");
      if (!proto || (strcmp(proto, "TCP4") != 0 &&
                     strcmp(proto, "TCP6") != 0)) {
        proto = NULL;
      }

      /* an empty first line has no word: cmd is NULL; no NUL in it */
      if (!nul && cmd != NULL && strcmp(cmd, "PROXY") == 0 && proto &&
          srcaddr && srcport && dstaddr && dstport) {
        memset(&hints, 0, sizeof(hints));
	hints.ai_family = AF_UNSPEC;
	hints.ai_socktype = SOCK_STREAM;
	hints.ai_flags = AI_NUMERICHOST|AI_NUMERICSERV;
	if (getaddrinfo(srcaddr, srcport, &hints, &ai) == 0) {
          memcpy(&conn->co_Auth.dr_Addr, ai->ai_addr, ai->ai_addrlen);
          conn->co_Auth.dr_Lookup = DL_NONE;	/* new client address */
          conn->co_Auth.dr_Flags &= ~DF_HAPROXY;
          conn->co_Auth.dr_Flags |= DF_ISPROXIED;
          conn->co_Auth.dr_ResultFlags = DR_REQUIRE_DNS;
	  freeaddrinfo(ai);
	  return;
	}
      }

      MBLogPrintf(conn,
          &conn->co_TMBuf,
          "400 %s: failed to read haproxy PROXY v1 header.\r\n",
          conn->co_Auth.dr_VServerDef->vs_HostName
      );
      NNTerminate(conn);

      return;
    }
#endif

    if (conn->co_Auth.dr_Flags & DF_USEPROXIED) {
      struct sockaddr_in sin;
      char *pt = NULL;

      if (nul || strncasecmp(ptr, "proxied ", 8) || ! ((pt = strrchr(ptr, ':')))) {
          MBLogPrintf(conn,
              &conn->co_TMBuf,
              "400 %s: Proxy authentication failure.\r\n",
              conn->co_Auth.dr_VServerDef->vs_HostName
          );
          NNTerminate(conn);
          return;
      }

      *pt++ = '\0';
      ptr += 8;

      bzero((void *)&sin, sizeof(sin));
#if HAS_SA_LEN
      sin.sin_len = sizeof(sin);
#endif
      sin.sin_family = AF_INET;
      sin.sin_port = htons(atoi(pt));
      sin.sin_addr.s_addr = inet_addr(ptr);
      /* sockaddr_storage is larger than sockaddr_in.  Copy only the
       * initialized IPv4 address, leaving the remainder cleared. */
      memset(&conn->co_Auth.dr_Addr, 0, sizeof(conn->co_Auth.dr_Addr));
      memcpy(&conn->co_Auth.dr_Addr, &sin, sizeof(sin));
      conn->co_Auth.dr_Lookup = DL_NONE;	/* new client address */

      conn->co_Auth.dr_Flags &= ~DF_USEPROXIED;
      conn->co_Auth.dr_Flags |= DF_ISPROXIED;
      conn->co_Auth.dr_ResultFlags = DR_REQUIRE_DNS;
      return;
    }

    /*
     * A command line cannot hold a NUL byte (RFC 3977 9.2 and 9.8: keywords
     * and tokens have none) and must not be cut and then interpreted (3.2.1):
     * 501.  Without this check the line was cut at the NUL: "ARTICLE <id>"
     * NUL junk was served, and a line starting with NUL got no answer.
     */
    if (nul) {
	static const char *nulReply = "501 Syntax error: NUL byte in the command line";

	/*
	 * A TAKETHIS is followed by its article without waiting for an
	 * answer (RFC 4644 2.5.2): read it up to its dot and drop it, then
	 * answer, or its lines would be taken for commands.  Only a server
	 * (transit) connection takes TAKETHIS at all.
	 */
	if ((conn->co_Flags & COF_SERVER) &&
	    strcspn(ptr, " \t\r") == 8 && strncasecmp(ptr, "takethis", 8) == 0) {
	    NNDiscardArticleStart(conn, nulReply);
	    return;
	}
	MBLogPrintf(conn, &conn->co_TMBuf, "%s\r\n", nulReply);
	NNCommand(conn);
	return;
    }

    /*
     * extract command (note: StatusUpdate() will limit the line length)
     */

    StatusUpdate(conn, "%s", MaskAuthInfo(ptr));

    if ((cmd = parseword(&ptr, " \t")) == NULL) {
	NNCommand(conn);
	return;
    }

    /*
     * The first command stops readerinitialtimeout, login or not.  A blank
     * line (no word, above) or one that starts with a space or tab, such as
     * a line of only spaces and tabs (an empty word, answered 500 below), is
     * no command and does not.  A line after the deadline got the 400
     * above, before the proxy lines.
     */
    if (*cmd != '\0')
	conn->co_InitialDeadline = 0;
    {
	int i;

	for (i = 0; cmd[i]; ++i)
	    cmd[i] = tolower((int)(unsigned char)cmd[i]);
    }

    /*
     * Locate and execute command
     */

    for (scan = &Cmds[0]; scan < &Cmds[arysize(Cmds)]; ++scan) {
	if (strcmp(cmd, scan->cmd_Name) == 0) {
	    if (conn->co_Flags & COF_SERVER) {
		if (scan->cmd_Flags & CMDF_SERVER) {
		    if ((conn->co_Auth.dr_Flags & DF_FEEDONLY) == 0)
			break;
		    if ((scan->cmd_Flags & CMDF_NOTFEEDONLY) == 0)
			break;
		}
	    } else {
		if (scan->cmd_Flags & CMDF_READER)
		    break;
	    }
	}
    }
    if (scan < &Cmds[arysize(Cmds)]) {
	if ((scan->cmd_Flags & CMDF_AUTH) &&
	    (conn->co_Auth.dr_Flags & DF_AUTHREQUIRED)
	) {
	    static const char *authReply = "480 Authentication required for command";

	    /* a TAKETHIS article follows unasked: read and drop it first */
	    if (scan->cmd_Func == NNTPTakeThis)
		NNDiscardArticleStart(conn, authReply);
	    else {
		MBLogPrintf(conn, &conn->co_TMBuf, "%s\r\n", authReply);
		NNCommand(conn);
	    }
	} else if ((scan->cmd_Flags & CMDF_READ) &&
	    (conn->co_Auth.dr_Flags & DF_READ) == 0
	) {
	    /* in transit mode too: a feed that may post but not read */
	    NNReadDenied(conn);
	} else {
	    conn->co_ByteCountType = scan->cmd_DRBC_Type;
	    scan->cmd_Func(conn, &ptr);
	}
    } else if (CommandKnown(cmd) && ((conn->co_Flags & COF_SERVER) == 0 ||
		(conn->co_Auth.dr_Flags & DF_FEEDONLY))) {
	/*
	 * RFC 3977 3.2.1: a command this server has but this connection
	 * may not use answers 502 (a new connection with other access is
	 * needed): a transit command on a reader connection, or a reader
	 * command on a feed-only one.  On a feed connection that may still
	 * switch with MODE READER, 502 must not be used for that, so it
	 * stays 500.
	 */
	MBLogPrintf(conn, &conn->co_TMBuf, "502 Command not available on this connection\r\n");
	NNCommand(conn);
    } else {
	NNUnknownCommand(conn);
    }
}

void
NNBadCommandUse(Connection *conn)
{
    MBLogPrintf(conn, &conn->co_TMBuf, "501 Bad command use\r\n");
    NNCommand(conn);
}

/*
 * CommandKnown() - is cmd (lower case) one of this server's commands, for
 *		    any kind of connection?
 */
static int
CommandKnown(const char *cmd)
{
    const Command *scan;

    for (scan = &Cmds[0]; scan < &Cmds[arysize(Cmds)]; ++scan) {
	if (strcmp(cmd, scan->cmd_Name) == 0)
	    return(1);
    }
    return(0);
}

void
NNUnknownCommand(Connection *conn)
{
    MBLogPrintf(conn, &conn->co_TMBuf, "500 What?\r\n");
    NNCommand(conn);
}

/*
 * NNReadDenied() - the answer to a command that needs read access (a
 *		    CMDF_READ command, a group keyword of LIST) from a
 *		    connection without it (no DF_READ): as ArtDeniedReply(),
 *		    480 while the client may still log in (a login can
 *		    select a readerdef that reads), 502 after a login
 *		    (RFC 3977 3.2.1).
 */
void
NNReadDenied(Connection *conn)
{
    MBLogPrintf(conn, &conn->co_TMBuf, "%d Read access denied\r\n",
	(conn->co_Flags & COF_AUTHINFO) ? 502 : 480);
    NNCommand(conn);
}

/*
 * waitPostClientGone() - a client waiting for the answer to its POST is
 *			   not read (NNWaitThread), so its close would only be
 *			   seen once the post server answers, however long
 *			   that takes.  Look at its socket without reading
 *			   (MSG_PEEK: pipelined lines stay for after the
 *			   answer): 1 if it failed (a reset, for one).
 *
 *	A clean close or half-close (EOF) does not count: the client sent
 *	its whole article and its "." before it waits here, and its post
 *	still goes to the post server and is stored; the client is closed
 *	when the answer comes (a half-closed one still gets it).  Letting it
 *	go would drop the post with it (its article lives in the client's
 *	buffer).  A socket error ends the client as an idle timeout does.
 *
 *	Only for a post (sr_Post), in the queue for a post server (SWrite)
 *	or already given to one.  A request of a gone client in SWrite is
 *	freed there, and none is requeued (QueueServerRequests(),
 *	NNServerTerminate(), NNFinishSReq()); one queued on a post server is
 *	dropped before its IHAVE (NNPostCommand1()).  sr_SConn is not read:
 *	on reader shutdown (TerminatePending) the main loop frees server
 *	connections without NNServerTerminate(), so it can point at a freed
 *	one; the look is skipped then too.
 */
static int
waitPostClientGone(Connection *conn)
{
    ServReq *sreq = conn->co_SReq;
    char c;
    int r;

    if (TerminatePending || sreq == NULL || sreq->sr_CConn != conn ||
	!sreq->sr_Post)
	return(0);
    r = recv(conn->co_Desc->d_Fd, &c, 1, MSG_PEEK);
    if (r < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR)
	return(1);
    return(0);
}

/*
 * NNWaitThread() - wait for some other thread to finish
 *		    our request.  Howeve, we allow writes
 *		    to occur on our descriptor while we
 *		    are waiting in case the other thread
 *		    is shoving stuff out our connection.
 */

void
NNWaitThread(Connection *conn)
{
    /*
     * Called again while waiting (the pass over all descriptors every
     * 30 seconds, or output to write): a posting client whose socket
     * failed is let go now, as an idle timeout would, which takes it off
     * its request (NNTerminate()); the main loop then closes it.
     */
    if (conn->co_Func == NNWaitThread && waitPostClientGone(conn)) {
	NNTerminate(conn);
	return;
    }
    conn->co_Func = NNWaitThread;
    conn->co_State = "waitrt";
    FD_CLR(conn->co_Desc->d_Fd, &RFds);
    /*FD_CLR(conn->co_Desc->d_Fd, &WFds);*/
}

void
NNTPHelp(Connection *conn, char **pptr)
{
    Command *scan;

    MBLogPrintf(conn, &conn->co_TMBuf, "100 Legal commands\r\n");
    for (scan = &Cmds[0]; scan < &Cmds[arysize(Cmds)]; ++scan) {
	int ok = 0;

	if (conn->co_Flags & COF_SERVER) {
	    if (scan->cmd_Flags & CMDF_SERVER) {
		ok = 1;
		if ((scan->cmd_Flags & CMDF_NOTFEEDONLY) &&
		    (conn->co_Auth.dr_Flags & DF_FEEDONLY)
		) {
		    ok = 0;
		}
	    }
	} else {
	    if (scan->cmd_Flags & CMDF_READER)
		ok = 1;
	    if (!conn->co_Auth.dr_ReaderDef->rd_AllowNewnews &&
				(strcmp(scan->cmd_Name, "newnews") == 0))
		ok = 0;
	}
	if ((scan->cmd_Flags & CMDF_READ) &&
	    (conn->co_Auth.dr_Flags & DF_READ) == 0)
	    ok = 0;
	if (ok)
	    MBPrintf(&conn->co_TMBuf, "  %s %s\r\n", scan->cmd_Name, scan->cmd_Help);
    }
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

/*
 * NNTPCapabilities() - RFC 3977 section 5.2.  List only what this
 * connection can use now: the list changes with MODE READER and with
 * authentication.
 *
 * A feed connection starts in transit mode (COF_SERVER): IHAVE, and MODE
 * STREAM with CHECK and TAKETHIS; MODE READER switches to reader mode
 * unless the connection is feed-only.  HDR and LIST HEADERS are listed as
 * INN lists them; the message-id form of HDR looks in the current group
 * (D-193).  OVER is listed without MSGID, as INN does.  AUTHINFO USER is
 * listed while this connection needs authentication.
 */
void
NNTPCapabilities(Connection *conn, char **pptr)
{
    int flags = conn->co_Auth.dr_Flags;
    char *kw = parseword(pptr, " \t");

    /*
     * RFC 3977 5.2.2: an argument the server does not know is ignored if
     * it is a keyword (ALPHA 2*(ALPHA / DIGIT / "." / "-")); anything else
     * is a syntax error.
     */
    if (kw != NULL) {
	int ok = isalpha((unsigned char)kw[0]) && strlen(kw) >= 3 &&
		    parseword(pptr, " \t") == NULL;
	const char *p;

	for (p = kw + 1; ok && *p; ++p) {
	    if (!isalnum((unsigned char)*p) && *p != '.' && *p != '-')
		ok = 0;
	}
	if (!ok) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Syntax error\r\n");
	    NNCommand(conn);
	    return;
	}
    }

    MBLogPrintf(conn, &conn->co_TMBuf, "101 Capability list:\r\n");
    MBPrintf(&conn->co_TMBuf, "VERSION 2\r\n");
    if (conn->co_Flags & COF_SERVER) {
	MBPrintf(&conn->co_TMBuf, "IHAVE\r\n");
	MBPrintf(&conn->co_TMBuf, "STREAMING\r\n");
	if ((flags & DF_FEEDONLY) == 0)
	    MBPrintf(&conn->co_TMBuf, "MODE-READER\r\n");
    } else {
	if (flags & DF_READ) {
	    MBPrintf(&conn->co_TMBuf, "READER\r\n");
	    MBPrintf(&conn->co_TMBuf, "HDR\r\n");
	    MBPrintf(&conn->co_TMBuf, "OVER\r\n");
	    MBPrintf(&conn->co_TMBuf, "LIST ACTIVE ACTIVE.TIMES NEWSGROUPS OVERVIEW.FMT DISTRIB.PATS HEADERS\r\n");
	    if (conn->co_Auth.dr_ReaderDef->rd_AllowNewnews)
		MBPrintf(&conn->co_TMBuf, "NEWNEWS\r\n");
	}
	if (flags & DF_POST)
	    MBPrintf(&conn->co_TMBuf, "POST\r\n");
    }
    if (flags & DF_AUTHREQUIRED)
	MBPrintf(&conn->co_TMBuf, "AUTHINFO USER\r\n");
    MBPrintf(&conn->co_TMBuf, "IMPLEMENTATION Diablo %s-%s\r\n", VERS, SUBREV);
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNCommand(conn);
}

void
StatusUpdate(Connection *conn, const char *ctl, ...)
{
    char buf[256];
    va_list va;

    snprintf(buf, sizeof(buf), "%c%c%c %-30s",
	((conn->co_Auth.dr_Flags & DF_FEED) ? 'f' : '-'),
	((conn->co_Auth.dr_Flags & DF_READ) ? 'r' : '-'),
	((conn->co_Auth.dr_Flags & DF_POST) ? 'p' : '-'),
	(conn->co_Auth.dr_Flags & DF_GROUPLOG) ?
	    (conn->co_GroupName ? conn->co_GroupName : "(none)") :
	    "(none)"
    );
    buf[34] = ' ';
    buf[35] = '\0';
    va_start(va, ctl);
    vsnprintf(buf + strlen(buf), sizeof(buf) - strlen(buf), ctl, va);
    va_end(va);
    RTStatusUpdate(conn->co_Desc->d_Slot, "%s", buf);
}

int
makeReaderSlot(void)
{
    static int SlotNo;
    int i;

    if (ReaderSlotAry == NULL) {
	ReaderSlotAry = zalloc(&SysMemPool, sizeof(*ReaderSlotAry) * DOpts.ReaderThreads);
    }
    for (i = 0; i < DOpts.ReaderThreads; ++i) {
	SlotNo = (SlotNo + 1) % DOpts.ReaderThreads;
	if (ReaderSlotAry[SlotNo] == 0) {
	    ReaderSlotAry[SlotNo] = 1;
	    return(SlotNo);
	}
    }
    return(-1);
}

void
freeReaderSlot(int slot)
{
    if (slot >= 0) {
	ReaderSlotAry[slot] = 0;
    }
}

void
sigHup(int SigNo)
{
    TerminatePending++;
}

void
sigUsr1(int SigNo)
{
    DumpThreads();
    signal(SIGUSR1, sigUsr1);
}

void
sigSegVReader(int sigNo)
{
    int i;

    if (TFd >= 0)
	close(TFd);
    for (i = 0; i < MaxFds; ++i)
	if (FD_ISSET(i, &RFds) || FD_ISSET(i, &WFds))
	    close(i);

    NiceBestEffort(20);
    if (DOpts.ReaderCrashHandler == NULL ||
			strcasecmp(DOpts.ReaderCrashHandler, "none") == 0) {
	/* Chew spare CPU cycles and try to be noticed? :-) */
	for (;;)
	    ;
    } else {
	char cmdbuf[256];

	if (fork()) {
	    /*
	     * The child keeps the image for the handler.  This process
	     * must not go back into the fault: returning with the handler
	     * still installed ran the faulting instruction again and came
	     * back here to fork, without end.  Die of the signal instead.
	     */
	    signal(sigNo, SIG_DFL);
	    raise(sigNo);
	    return;
	}
	snprintf(cmdbuf, sizeof(cmdbuf), "%s %d", DOpts.ReaderCrashHandler, getpid());
	if (system(cmdbuf) != 0)
	    logit(LOG_ERR, "crash handler %s failed", cmdbuf);

	for (;;)
	    sleep(60);
    }
}

