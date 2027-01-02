
/*
 * SERVER.C	- /news/dserver.hosts management
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"

Prototype void CheckServerConfig(time_t t, int force);
Prototype void LogServerInfo(Connection *conn, int fd);
Prototype void NNArticleRetrieveByMessageId(Connection *conn, const char *msgid, const char *msgopts, int grouphint, int TimeRcvd, int grpIter, artno_t endNo);
Prototype void NNServerIdle(Connection *conn);
Prototype void NNServerTerminate(Connection *conn);
Prototype void NNFinishSReq(Connection *conn, const char *ctl, int requeue);
Prototype void forgetServerAddr(Connection *conn);
Prototype const char *notAvailableReply(ServReq *sreq);
Prototype void NNServerRequest(Connection *conn, const char *grp, const char *msgid, const int maxage, int req, int TimeRcvd, int grpIter, artno_t endNo);

Prototype int   ServersTerminated;
Prototype int	NReadServers;
Prototype int	NReadServAct;
Prototype int	NWriteServers;
Prototype int	NWriteServAct;
Prototype time_t ServerConnectDue;

/*
 * Longest line taken from a server (newline included), except in the text
 * of an article: ArtMaxLine().  A longer one makes MBReadLine() report EOF
 * and the connection is dropped, so a broken or hostile server cannot make
 * us buffer without end.
 */
#define SERVER_MAXLINE	(1024 * 1024)

void NNServerStart(Connection *conn);
void QueueServerRequests(void);
static void queueRequestList(ServReq **base, ServReq ***tail, int type, int maxq);
int queueServerRequest(ServReq *sreq, int type, int maxq);
void queueDesc(ServReq *sreq, ForkDesc *desc);
static int refuseServerRequest(ServReq *sreq, int type);
static void releaseRequests(Connection *conn, ServReq **psreq);
int requeueServerRequest(Connection *conn, ServReq *sreq, int type, int maxq);
int AddServer(char *bindinfo, int txbufsize, int rxbufsize, const char *host, int type, int port, int flags, int pri, char *groups, const char *localspool, char *hashfeed, int cache, int cachemin, int cachemax, int cacheabletime, int retention, char *groupdef, double rratio, double cratio, char *login, char *password, int timeout, int timewarn);
void NNServerPrime1(Connection *conn);
void NNServerPrime2(Connection *conn);
void NNServerPrime3(Connection *conn);
void NNServerPrime4(Connection *conn);
void NNServerPrimeAuth1(Connection *conn);
void NNServerPrimeAuth2(Connection *conn);
void NNServerConnect(Connection *conn);
void FreeSReq(ServReq *sreq);

ServReq	*SReadBase;
ServReq **PSRead = &SReadBase;
ServReq *SWriteBase;
ServReq **PSWrite = &SWriteBase;
int	NReadServers;
int	NReadServAct;
int	NWriteServers;
int	NWriteServAct;
int	ServersTerminated;
static int SpoolServersAway;	/* those of dserver.hosts without a connection */
static int PostServersAway;

/*
 * The addresses that the name of a server in dserver.hosts leads to (D-571).
 *
 * Each connection (AddServer()) looks the name up again and tries its
 * addresses one after the other, each once, in the resolver's order, until
 * one gives a good banner.  serverConnectFailed() takes the next one: at once
 * when an address refuses, closes or greets with something else, after
 * CONNECT_WAIT seconds when it does not answer the connect().  An address
 * that is the only one (bind= can leave out others), and one that is
 * connected but sends no banner, has the 60 seconds of checkSetupTime().
 * With no address left the server is away until the next pass of
 * CheckServerConfig().
 *
 * When a server came up only after an address had failed, the address that
 * worked is tried first the next time (sh_Good), while the name still leads
 * to it: a client would otherwise wait for the dead address again whenever
 * the connection is lost.  An address has worked when its connection is still
 * in order CONNECT_WAIT seconds after its set-up (NNServerIdle()): neither
 * the greeting nor an answer is enough, as a server can close after them.  A
 * request that fails on it makes it forgotten again (forgetServerAddr()),
 * but not an article with a line longer than we take (NNServerTerminate()).
 * Without such an address the next connection begins with the resolver's
 * order.
 *
 * There is one ServerHost for each name and type (a process has one
 * connection for these), kept for the life of the process.
 */
typedef struct ServerHost {
    struct ServerHost *sh_Next;
    char	*sh_Host;	/* its name in dserver.hosts	*/
    int		sh_Type;	/* THREAD_SPOOL or THREAD_POST	*/
    int		sh_Port;
    int		sh_TxBufSize;
    int		sh_RxBufSize;
    char	*sh_BindInfo;	/* bind=, NULL without		*/
    struct addrinfo *sh_Src;	/* the addresses of sh_BindInfo	*/
    struct addrinfo *sh_Dst;	/* the addresses of sh_Host	*/
    struct addrinfo *sh_First;	/* that of sh_Good in sh_Dst, or NULL */
    struct addrinfo *sh_Left;	/* the next one, NULL: none is left */
    struct addrinfo *sh_Cur;	/* the one tried now, or in use	*/
    int		sh_Count;	/* number of addresses in sh_Dst */
    int		sh_Failed;	/* of them, failed since the lookup */
    struct sockaddr_storage sh_Good;
    socklen_t	sh_GoodLen;	/* 0: none			*/
} ServerHost;

#define CONNECT_WAIT	10	/* seconds for a connect(), as dnewslink */

static ServerHost *ServerHostBase;
time_t	ServerConnectDue;	/* when the main loop has to call
				 * checkSetupTime() for a connect() that has
				 * only CONNECT_WAIT seconds; 0: none */
static void checkSetupTime(Connection *conn);

static ServerHost *
findServerHost(int type, const char *host)
{
    ServerHost *sh;

    for (sh = ServerHostBase; sh != NULL; sh = sh->sh_Next) {
	if (sh->sh_Type == type && strcmp(sh->sh_Host, host) == 0)
	    return(sh);
    }
    sh = zalloc(&SysMemPool, sizeof(ServerHost));
    sh->sh_Host = zallocStr(&SysMemPool, host);
    sh->sh_Type = type;
    sh->sh_Next = ServerHostBase;
    ServerHostBase = sh;
    return(sh);
}

/*
 * rememberServerAddr() - the address in use has shown that it works: begin
 *			  with it the next time, when others failed before it,
 *			  now or the last time.
 */
static void
rememberServerAddr(Connection *conn)
{
    ServerHost *sh = findServerHost(conn->co_Desc->d_Type, conn->co_Desc->d_Id);

    if (sh->sh_Failed > 0 || sh->sh_Cur == sh->sh_First) {
	memcpy(&sh->sh_Good, sh->sh_Cur->ai_addr, sh->sh_Cur->ai_addrlen);
	sh->sh_GoodLen = sh->sh_Cur->ai_addrlen;
    }
}

/*
 * forgetServerAddr() - a request has failed on this connection: do not begin
 *			with its address the next time, another one can be
 *			better.  When the connection stays in order for another
 *			CONNECT_WAIT seconds, NNServerIdle() remembers it again:
 *			a server can close a moment after its answer.
 */
void
forgetServerAddr(Connection *conn)
{
    findServerHost(conn->co_Desc->d_Type, conn->co_Desc->d_Id)->sh_GoodLen = 0;
    conn->co_SessionStartTime = time(NULL);
}

/*
 * serverAway() - a server of dserver.hosts has no connection:
 *		  CheckServerConfig() opens one at its next pass.
 */
static void
serverAway(int type)
{
    ++ServersTerminated;
    if (type == THREAD_POST)
	++PostServersAway;
    else
	++SpoolServersAway;
}

/*
 * CheckServerConfig() - determine if configuration file has changed and
 *			 resynchronize with servers list.
 *
 *			 NOTE: a server cannot be destroyed until its current
 *			 pending request completes, but no new requests will
 *			 be queued to it during that time.
 */

void
setServerMaybeCloseFlag(ForkDesc *desc)
{
    Connection *conn = desc->d_Data;
    conn->co_Flags |= COF_MAYCLOSESRV;
    if (conn->co_Func == NNServerIdle)		/* wakeup idle server */
	FD_SET(desc->d_Fd, &RFds);
}

/*
 * The number after a letter of the dserver.hosts flags (p119, s2, T180):
 * none gives 0, as before; one that overflows or is above max is logged and
 * gives 0 too (the caller's default), instead of an arbitrary clamped value.
 */
static int
flagNumber(const char *p, int base, long max, const char *host, char flag)
{
    char *end;
    long v;

    errno = 0;
    v = strtol(p, &end, base);
    if (end == p)
	return(0);
    if (errno != 0 || v < 0 || v > max) {
	logit(LOG_ERR, "dserver.hosts: bad number after '%c' in the flags of %s - ignoring it", flag, host);
	return(0);
    }
    return((int)v);
}

void
setServerClosedRemovals(ForkDesc *desc)
{
    Connection *conn;

    if ((conn = desc->d_Data) != NULL) {
	if (conn->co_Flags & COF_MAYCLOSESRV) {
	    ServReq *sreq = conn->co_SReq;

	    if (sreq != NULL && sreq->sr_CConn != NULL &&
		    (sreq->sr_SpoolOutput ||	/* a POST leaves co_ArtMode as it was */
		     (!sreq->sr_Post && sreq->sr_CConn->co_ArtMode == COM_BODYNOSTAT))) {
		/*
		 * A part of the article is out (COM_BODYNOSTAT: its status
		 * line and header, by number), closing now would cut it:
		 * NNServerIdle() closes after the reply.  Flag T, at most
		 * 60 seconds from now, ends one that does not come.
		 */
		int left = time(NULL) - sreq->sr_SentTime + 60;

		if (conn->co_Desc->d_Timeout == 0 || conn->co_Desc->d_Timeout > left)
		    conn->co_Desc->d_Timeout = left;
		conn->co_Flags |= COF_BROKEN;
		releaseRequests(conn, &sreq->sr_Next);
		conn->co_Desc->d_Count = THREAD_LIMSIZE;	/* no new request */
		QueueServerRequests();
	    } else {
		NNServerTerminate(conn);
	    }
	}
    }
}

/*
 * Read the next line of dserver.hosts that fits in buf.  A line that does
 * not is logged and skipped whole: its tail would be read as a line of
 * its own.  Returns 0 at EOF.
 */
static int
ReadHostsLine(FILE *fi, char *buf, int size, int *linecount)
{
    int skiptail = 0;

    while (fgets(buf, size, fi) != NULL) {
	int partial = 0;
	size_t blen = strlen(buf);

	if (blen > 0 && buf[blen - 1] != '\n') {
	    int ch = getc(fi);

	    if (ch != EOF) {
		ungetc(ch, fi);
		partial = 1;
	    }
	}
	if (skiptail) {
	    skiptail = partial;
	    continue;
	}
	skiptail = partial;
	(*linecount)++;
	if (partial) {
	    logit(LOG_ERR, "dserver.hosts: line %d is longer than %d bytes",
		*linecount, size - 2);
	    continue;
	}
	return(1);
    }
    return(0);
}

void 
CheckServerConfig(time_t t, int force)
{
    static struct stat St = { 0 };
    struct stat st;
    const char *path = PatLibExpand(DServerHostsPat);

    /*
     * Assuming we can stat the file, if we haven't checked the server config
     * before or the server config time is different from when we last checked
     * AND the server config time is not now (so we don't read the file while
     * someone is writing it), then read the configuration file (again).
     * I've also got some reverse-time-index protection in there.
     *
     * NOTE: path only valid until next Pat*Expand() call, so be careful
     * with it's use.
     */

    if (force || (stat(path, &st) == 0 && 
	(St.st_mode == 0 || st.st_mtime != St.st_mtime) && 
	((long)(t - st.st_mtime) > 2 || (long)(t - st.st_mtime) < 0))
    ) {
	FILE *fi;

	if (force)
	    stat(path, &st);
	memcpy(&St, &st, sizeof(St));

	if ((fi = fopen(path, "r")) != NULL) {
	    char buf[PATH_MAX];
	    int linecount = 0;

	    ServersTerminated = 0;
	    /* 1 until the pass is over: before, it does not know them all */
	    SpoolServersAway = 1;
	    PostServersAway = 1;

	    ScanThreads(THREAD_SPOOL, setServerMaybeCloseFlag);
	    ScanThreads(THREAD_POST, setServerMaybeCloseFlag);

	    while (ReadHostsLine(fi, buf, sizeof(buf), &linecount)) {
		char *host = strtok(buf, " \t\n");
		char *flags = "";
		char c;
		int addAsServer = 0;
		int addAsPoster = 0;
		int port = 119;
		int nflags = 0;
		int npri = 0;
		char *option;
		char *bindinfo = NULL;
		char *groups = NULL;
		char *localspool = NULL;
		char *hash = NULL;
		int txbufsize = 0;
		int rxbufsize = 0;
		char *login = NULL;
		char *password = NULL;
		int cache = CACHE_OFF;
		int cachemin = 0;
		int cachemax = 0;
		int cacheabletime = 0;
		int retention = 0;
		char *groupdef = NULL;
		double rratio = 4;
		double cratio = -1;
		int timeout = 0;
		int timewarn = 0;

		if (DOpts.ReaderCacheMode)
		    cache = CACHE_ON;
		if (host == NULL || host[0] == '#')
		    continue;
		if ((flags = strtok(NULL, " \t\n")) == NULL)
		    flags = "";
		while ((c = *flags) != 0) {
		    ForkDesc *desc = NULL;

		    switch(c) {
		    case 'A':
			nflags |= COF_MAXAGE;
			break;
		    case 'p':	/* port			*/
			port = flagNumber(flags + 1, 0, 65535, host, 'p');
			if (port == 0)
			    port = 119;
			break;
		    case 's':	/* spool		*/
			npri = flagNumber(flags + 1, 10, INT_MAX, host, 's');
			if ((desc = FindThreadId(THREAD_SPOOL, host)) != NULL) {
			    Connection *conn = desc->d_Data;
			    /* closed, but not deleted yet: next time */
			    if (conn->co_Flags & COF_CLOSESERVER)
				serverAway(THREAD_SPOOL);
			    conn->co_Flags &= ~COF_MAYCLOSESRV;
			    desc->d_Pri = npri;
			} else {
			    addAsServer = 1;
			}
			break;
		    case 'M':
			nflags |= COF_MODEREADER;
			break;
		    case 'R':
			nflags |= COF_READONLY;
			break;
		    case 'o':	/* outgoing (post)	*/
			npri = flagNumber(flags + 1, 10, INT_MAX, host, 'o');
			if ((desc = FindThreadId(THREAD_POST, host)) != NULL) {
			    Connection *conn = desc->d_Data;
			    if (conn->co_Flags & COF_CLOSESERVER)
				serverAway(THREAD_POST);
			    conn->co_Flags &= ~COF_MAYCLOSESRV;
			    desc->d_Pri = npri;
			} else {
			    addAsPoster = 1;
			}
			break;
		    case 't':   /* slow response timer  */
			timewarn = flagNumber(flags + 1, 10, INT_MAX, host, 't');
			if (timewarn == 0)
			    timewarn = 10;
			break;
		    case 'T':   /* timeout              */
			timeout = flagNumber(flags + 1, 10, INT_MAX, host, 'T');
			if (timeout == 0)
			    timeout = 180;
			break;
		    default:
			/*
			 * ignore unknown flag or number
			 */
			break;
		    }
		    ++flags;
		}
		while ((option = strtok(NULL, " \t\n")) != NULL) {
		    if (strncmp(option, "bind=", 5) == 0) {
			bindinfo = option + 5;
		    } else if (strncmp(option, "txbufsize=", 10) == 0) {
			txbufsize = strtol(option + 10, NULL, 0);
			ValidateTcpBufferSize(&txbufsize);
		    } else if (strncmp(option, "rxbufsize=", 10) == 0) {
			rxbufsize = strtol(option + 10, NULL, 0);
			ValidateTcpBufferSize(&rxbufsize);
		    } else if (strncmp(option, "groups=", 7) == 0) {
			groups = option + 7;
		    } else if (strncmp(option, "localspool=", 11) == 0) {
			localspool = option + 11;
		    } else if (strncmp(option, "hash=", 5) == 0) {
			hash = option + 5;
		    } else if (strncmp(option, "login=", 6) == 0) {
			login = option + 6;
			nflags |= COF_LOGIN;
		    } else if (strncmp(option, "password=", 9) == 0) {
			password = option + 9;
		    } else if (strncmp(option, "cache=", 6) == 0) {
			if (strncmp(option+6,"off", 3) == 0) {
			    cache = CACHE_OFF;
			} else if (strncmp(option+6,"on", 2) == 0) {
			    if (DOpts.ReaderCacheMode) {
				cache = CACHE_ON;
			    } else {
				logit(LOG_ERR, "Ignoring cache option as diablo.conf cache option is disabled");
			    }
			} else if (strncmp(option+6,"lazy", 4) == 0) {
			    if (DOpts.ReaderCacheMode) {
				cache = CACHE_LAZY;
			    } else {
				logit(LOG_ERR, "Ignoring cache option as diablo.conf cache option is disabled");
			    }
			} else if (strncmp(option+6,"scoring(", 8) == 0) {
			    char *p;
			    option += 14;
			    if (strchr(option, ')') == NULL) {
				logit(LOG_ERR, "Syntax error on scoring option");
			    } else {
				if (*option == ',') {
				    rratio = -1;
				    cratio = strtod(++option, NULL);
				} else if ((p = strchr(option, ',')) != NULL) {
				    rratio = strtod(option, NULL);
				    cratio = strtod(++p, NULL);
				} else {
				    rratio = strtod(option, NULL);
				    cratio = -1;
				}

				if (DOpts.ReaderCacheMode) {
				    cache = CACHE_SCOREBOARD;
				    OpenCacheHits();
				} else {
				    logit(LOG_ERR, "Ignoring cache option as diablo.conf cache option is disabled");
				}
			    }
			} else if (strncmp(option+6,"scoring", 7) == 0) {
			    if (DOpts.ReaderCacheMode) {
				cache = CACHE_SCOREBOARD;
				OpenCacheHits();
			    } else {
				logit(LOG_ERR, "Ignoring cache option as diablo.conf cache option is disabled");
			    }
			} else {
			    logit(LOG_ERR, "Unknown option '%s' - ignoring", option);
			}
		    } else if (strncmp(option, "cachemin=", 9) == 0) {
			if (ParseIntRange(option + 9, 0, 0, INT_MAX, &cachemin) < 0)
			    logit(LOG_ERR, "dserver.hosts: bad value in '%s' for %s - ignoring", option, host);
		    } else if (strncmp(option, "cachemax=", 9) == 0) {
			if (ParseIntRange(option + 9, 0, 0, INT_MAX, &cachemax) < 0)
			    logit(LOG_ERR, "dserver.hosts: bad value in '%s' for %s - ignoring", option, host);
		    } else if (strncmp(option, "cacheabletime=", 14) == 0) {
			if (ParseIntRange(option + 14, 0, 0, INT_MAX, &cacheabletime) < 0)
			    logit(LOG_ERR, "dserver.hosts: bad value in '%s' for %s - ignoring", option, host);
		    } else if (strncmp(option, "retention=", 10) == 0) {
			if (ParseIntRange(option + 10, 0, 0, INT_MAX, &retention) < 0)
			    logit(LOG_ERR, "dserver.hosts: bad value in '%s' for %s - ignoring", option, host);
		    } else if (strncmp(option, "groupdef=", 9) == 0) {
			groupdef = option+9;
		    } else {
			logit(LOG_ERR, "Unknown option '%s' - ignoring", option);
		    }
		}
		if (addAsServer) {
		    if (AddServer(bindinfo, txbufsize, rxbufsize, host,
				THREAD_SPOOL, port, nflags, npri,
				groups, localspool, hash, cache,
				cachemin, cachemax, cacheabletime,
				retention, groupdef,
				rratio, cratio, login, password,
				timeout, timewarn) == 0) {
			++NReadServers;
			++NReadServAct;
		    } else {
			serverAway(THREAD_SPOOL);
		    }
		}
		/*
		 * a feed-only fork has spool servers for readernocemfetch
		 * only, and never posts
		 */
		if (addAsPoster && FeedOnlyServer <= 0) {
		    if (AddServer(bindinfo, txbufsize, rxbufsize, host,
				THREAD_POST, port, nflags, npri,
				groups, localspool, hash, cache,
				cachemin, cachemax, cacheabletime,
				retention, groupdef,
				rratio, cratio, login, password,
				timeout, timewarn) == 0) {
			++NWriteServers;
			++NWriteServAct;
		    } else {
			serverAway(THREAD_POST);
		    }
		}
	    }
	    fclose(fi);
	    ScanThreads(THREAD_SPOOL, setServerClosedRemovals);
	    ScanThreads(THREAD_POST, setServerClosedRemovals);
	    --SpoolServersAway;
	    --PostServersAway;
	}
    }

    /*
     * Look at every waiting request, also when all servers are busy: it can
     * have become one that no server may take, as the servers are all there
     * again, one has gone from the file, or the article is too old by now.
     */
    queueRequestList(&SReadBase, &PSRead, THREAD_SPOOL, 0);
    queueRequestList(&SWriteBase, &PSWrite, THREAD_POST, 0);
}

/*
 * Log some spool server stats on an hourly basis
 */
void
LogServerInfo(Connection *conn, int fd)
{
    time_t now = time(NULL);

    if (!conn->co_LastServerLog)
	conn->co_LastServerLog = now;
    if (!conn->co_ServerByteCount ||
			conn->co_LastServerLog + 300 > now)
	return;
    logit(LOG_INFO, "info server %s articles=%ld bytes=%ld req=%ld notfound=%ld err=%ld",
		(conn->co_Desc->d_Id ? conn->co_Desc->d_Id : "UNKNOWN"),
		conn->co_ServerArticleCount,
		conn->co_ServerByteCount,
		conn->co_ServerArticleRequestedCount,
		conn->co_ServerArticleNotFoundErrorCount,
		conn->co_ServerArticleMiscErrorCount
    );
    {
	DnsRes dr;
	dr.dr_ResultFlags = DR_SERVER_STATS;
	dr.dr_ArtCount = conn->co_ServerArticleCount;
	dr.dr_ByteCount = conn->co_ServerByteCount;
	SendMsg(fd, -1, &dr);
    }
    conn->co_ServerByteCount = 0;
    conn->co_ServerArticleCount = 0;
    conn->co_ServerArticleRequestedCount = 0;
    conn->co_ServerArticleNotFoundErrorCount = 0;
    conn->co_ServerArticleMiscErrorCount = 0;
    conn->co_LastServerLog = now;
}

GroupList *
makeGroupList(Connection *conn, char *groups)
{
    GroupList *gr = NULL;
    GroupList *grStart = NULL;
    char *p;

    if (groups == NULL)
	return(NULL);
    /* strtok() cuts it, and a line with s and o gives its list to both */
    groups = zallocStr(&conn->co_MemPool, groups);
    for (p = strtok(groups, ","); p != NULL; p = strtok(NULL, ",")) {
	GroupList *g = zalloc(&conn->co_MemPool, sizeof(GroupList));
	g->group = zallocStr(&conn->co_MemPool, p);
	g->next = NULL;
	if (gr != NULL)
	    gr->next = g;
	gr = g;
	if (grStart == NULL)
	    grStart = gr;
    }
    return(grStart);
}

/*
 * serverAddrNote() - the address of the server that a log line is about:
 *		      " for <address>:<port>", or "" for a server with only
 *		      one address, whose name says it.
 */
static const char *
serverAddrNote(ServerHost *sh)
{
    static char note[NI_MAXHOST + 32];
    const char *st;

    if (sh->sh_Count < 2 || sh->sh_Cur == NULL)
	return("");
    st = NetAddrToSt(0, sh->sh_Cur->ai_addr, 1, 1, 1);
    snprintf(note, sizeof(note), " for %s", st ? st : "<unknown address>");
    return(note);
}

/*
 * serverAddrFits() - whether bind= has an address of the family of ai.
 *		      Without bind= every address fits.
 */
static int
serverAddrFits(ServerHost *sh, struct addrinfo *ai)
{
    struct addrinfo *src;

    for (src = sh->sh_Src; src != NULL; src = src->ai_next) {
	if (src->ai_family == ai->ai_family)
	    return(1);
    }
    return(sh->sh_BindInfo == NULL);
}

/*
 * nextServerAddr() - ai, or the first address after it that is still to be
 *		      tried: not sh_First, which was the first one, and one
 *		      with a bind= address of its family.  One without is
 *		      logged and left out, so it does not count as an address
 *		      that is left.
 */
static struct addrinfo *
nextServerAddr(ServerHost *sh, struct addrinfo *ai)
{
    const char *st;

    for (; ai != NULL; ai = ai->ai_next) {
	if (ai == sh->sh_First)
	    continue;
	if (serverAddrFits(sh, ai))
	    break;
	if (sh->sh_Count > 1) {
	    st = NetAddrToSt(0, ai->ai_addr, 1, 1, 1);
	    logit(LOG_INFO, "connect(%s) leaves out %s: bind=%s has no address of its family",
		sh->sh_Host, st ? st : "<unknown address>", sh->sh_BindInfo);
	}
    }
    return(ai);
}

/*
 * connectServerAddr() - begin a connect() to the next address of the server,
 *			 from a bind= address of the same family.  Nothing is
 *			 waited for (asynchronous connect()).  An address that
 *			 fails at once is logged and the one after it taken.
 *			 Returns the socket, or -1 with no address left.
 */
static int
connectServerAddr(ServerHost *sh)
{
    struct addrinfo *dst;
    struct addrinfo *src;
    int on = 1;
    int err;
    int fd;

    for (;;) {
	if (sh->sh_Cur == NULL && sh->sh_First != NULL) {
	    dst = sh->sh_First;
	} else {
	    if ((dst = sh->sh_Left) == NULL)
		return(-1);
	    sh->sh_Left = nextServerAddr(sh, dst->ai_next);
	}
	sh->sh_Cur = dst;

	if ((fd = socket(dst->ai_family, dst->ai_socktype, 0)) < 0) {
	    logit(LOG_ERR, "socket() call failed on host %s%s\n",
					sh->sh_Host, serverAddrNote(sh));
	    ++sh->sh_Failed;
	    continue;
	}
	(void)fcntl(fd, F_SETFD, FD_CLOEXEC);	/* not for a log program */

	if (sh->sh_BindInfo != NULL) {
	    err = EAFNOSUPPORT;
	    for (src = sh->sh_Src; src != NULL; src = src->ai_next) {
		if (src->ai_family != dst->ai_family)
		    continue;
		if (bind(fd, src->ai_addr, src->ai_addrlen) == 0)
		    break;
		err = errno;
	    }
	    if (src == NULL) {
		close(fd);
		logit(LOG_ERR, "failed to bind source address %s (%s)%s",
			sh->sh_BindInfo, strerror(err), serverAddrNote(sh));
		++sh->sh_Failed;
		continue;
	    }
	}

	if (setsockopt(fd, SOL_SOCKET, SO_KEEPALIVE, (void *)&on, sizeof(on)) < 0) {
	    syslog(LOG_ERR, "setsockopt SO_KEEPALIVE on srv fd %d: %m", fd);
	}
	if (sh->sh_TxBufSize > 0)
	    if (setsockopt(fd, SOL_SOCKET, SO_SNDBUF, (void *)&sh->sh_TxBufSize, sizeof(int)) < 0) {
		syslog(LOG_ERR, "setsockopt SO_SNDBUF to %d on srv fd %d: %m",
							sh->sh_TxBufSize, fd);
	    }
	if (sh->sh_RxBufSize > 0)
	    if (setsockopt(fd, SOL_SOCKET, SO_RCVBUF, (void *)&sh->sh_RxBufSize, sizeof(int)) < 0) {
		syslog(LOG_ERR, "setsockopt SO_RCVBUF to %d on srv fd %d: %m",
							sh->sh_RxBufSize, fd);
	    }

	fcntl(fd, F_SETFL, O_NONBLOCK);	/* asynchronous connect() */
	if (connect(fd, dst->ai_addr, dst->ai_addrlen) == 0 || errno == EINPROGRESS)
	    return(fd);
	err = errno;
	close(fd);
	logit(LOG_ERR, "connect() call failed on host %s:%d%s: %s\n",
		sh->sh_Host, sh->sh_Port, serverAddrNote(sh), strerror(err));
	++sh->sh_Failed;
    }
}

/*
 * serverConnectFailed() - the address being tried gave no good banner: log
 *			   it (what, and why when that is known) and go on to
 *			   the next one, or terminate the server connection
 *			   when none is left.
 *
 *	The new socket takes over the descriptor number of the old one, so
 *	the thread, its bits in SFds and RFds and the Connection stay: the
 *	server is still being connected for everything else here, and the
 *	requests that wait for it go on waiting.
 */
static void
serverConnectFailed(Connection *conn, const char *what, const char *why)
{
    ServerHost *sh = findServerHost(conn->co_Desc->d_Type, conn->co_Desc->d_Id);
    int fd;

    if (why == NULL && sh->sh_Count > 1 && conn->co_RMBuf.mh_RErrno != 0)
	why = strerror(conn->co_RMBuf.mh_RErrno);
    logit(LOG_ERR, "connect(%s) %s%s%s%s", conn->co_Desc->d_Id, what,
		serverAddrNote(sh), why ? ": " : "", why ? why : "");
    ++sh->sh_Failed;

    if (!TerminatePending && (fd = connectServerAddr(sh)) >= 0) {
	int r = dup2(fd, conn->co_Desc->d_Fd);

	if (r < 0)
	    logit(LOG_ERR, "connect(%s) dup2: %s", conn->co_Desc->d_Id, strerror(errno));
	close(fd);
	if (r >= 0) {
	    /* dup2() does not keep this: not for a log program */
	    (void)fcntl(conn->co_Desc->d_Fd, F_SETFD, FD_CLOEXEC);
	    MBFree(&conn->co_RMBuf);
	    MBInit(&conn->co_RMBuf, conn->co_Desc->d_Fd, &conn->co_MemPool, &conn->co_BufPool);
	    conn->co_RMBuf.mh_MaxLine = SERVER_MAXLINE;
	    conn->co_SessionStartTime = time(NULL);	/* for checkSetupTime() */
	    FD_SET(conn->co_Desc->d_Fd, &RFds);
	    checkSetupTime(conn);	/* sets ServerConnectDue */
	    return;
	}
    }
    NNServerTerminate(conn);
}

int
AddServer(char *bindinfo, int txbufsize, int rxbufsize, const char *host, int type, int port, int flags, int pri, char *groups, const char *localspool, char *hashfeed, int cache, int cachemin, int cachemax, int cacheabletime, int retention, char* groupdef, double rratio, double cratio, char *login, char *password, int timeout, int timewarn)
{
    ForkDesc *desc;
    int fd;
    ServerHost *sh = findServerHost(type, host);
    struct addrinfo *ai;
    struct addrinfo hints;
    char portbuf [32];
    Connection *conn;

    /*
     * Look up the addresses of the host and of bind=, in place of those of
     * the last connection, and begin with the connect()
     */

    if (sh->sh_Dst != NULL)
	freeaddrinfo(sh->sh_Dst);
    if (sh->sh_Src != NULL)
	freeaddrinfo(sh->sh_Src);
    sh->sh_Dst = sh->sh_Src = NULL;
    sh->sh_First = sh->sh_Left = sh->sh_Cur = NULL;
    zfreeStr(&SysMemPool, &sh->sh_BindInfo);
    if (bindinfo != NULL)
	sh->sh_BindInfo = zallocStr(&SysMemPool, bindinfo);
    sh->sh_Port = port;
    sh->sh_TxBufSize = txbufsize;
    sh->sh_RxBufSize = rxbufsize;
    sh->sh_Count = sh->sh_Failed = 0;

    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC;
    hints.ai_socktype = SOCK_STREAM;
    hints.ai_flags = AddrConfigFlag(host);
    snprintf(portbuf, sizeof(portbuf), "%d", port);

    if (getaddrinfo(host, portbuf, &hints, &ai) != 0) {
	logit(LOG_ERR, "hostname lookup failure: %s\n", host);
	return(-1);
    }
    sh->sh_Dst = ai;
    for (; ai != NULL; ai = ai->ai_next) {
	++sh->sh_Count;
	if (sh->sh_First == NULL && ai->ai_addrlen == sh->sh_GoodLen &&
		memcmp(ai->ai_addr, &sh->sh_Good, sh->sh_GoodLen) == 0)
	    sh->sh_First = ai;
    }
    sh->sh_GoodLen = 0;		/* rememberServerAddr() sets it again */

    if (bindinfo != NULL) {
	hints.ai_flags = AddrConfigFlag(bindinfo);
	if (getaddrinfo(bindinfo, NULL, &hints, &ai) != 0) {
	    logit(LOG_ERR, "Unknown host for bindhost option: %s\n",
								bindinfo);
	    return(-1);
	}
	sh->sh_Src = ai;
    }

    /* bind= can be another one than at the last connection */
    if (sh->sh_First != NULL && !serverAddrFits(sh, sh->sh_First))
	sh->sh_First = NULL;

    sh->sh_Left = nextServerAddr(sh, sh->sh_Dst);
    if (sh->sh_Left == NULL && sh->sh_First == NULL) {
	/* bind= fits none of them */
	logit(LOG_ERR, "failed to bind source address %s (%s)",
					bindinfo, strerror(EAFNOSUPPORT));
	return(-1);
    }

    if ((fd = connectServerAddr(sh)) < 0)
	return(-1);

    /*
     * add thread.  Preset d_Count to LIMSIZE to prevent the server
     * from being allocated for client requests until we know
     * we have a good connection.
     */

    desc = AddThread(host, fd, -1, type, -1, pri);
    FD_SET(desc->d_Fd, &RFds);
    conn = InitConnection(desc, NULL);
    conn->co_RMBuf.mh_MaxLine = SERVER_MAXLINE;
    if (flags & COF_LOGIN) {
	if (password == NULL) {
	    logit(LOG_ERR, "no password specified with login: %s\n", login);
	    flags &= ~COF_LOGIN;
	} else if (strlen(login) >= sizeof(conn->co_Auth.dr_AuthUser) ||
		    strlen(password) >= sizeof(conn->co_Auth.dr_AuthPass)) {
	    /* they were cut to the field (63 characters, then 254) and sent cut */
	    logit(LOG_ERR, "dserver.hosts: login or password for %s has more than %d octets, not used",
		    host, (int)sizeof(conn->co_Auth.dr_AuthPass) - 1);
	    flags &= ~COF_LOGIN;
	} else {
	    snprintf(conn->co_Auth.dr_AuthUser, sizeof(conn->co_Auth.dr_AuthUser), "%s", login);
	    snprintf(conn->co_Auth.dr_AuthPass, sizeof(conn->co_Auth.dr_AuthPass), "%s", password);
	}
    }
    conn->co_Flags |= flags;
    conn->co_Flags |= COF_INPROGRESS | COF_ININIT;
    desc->d_Count = THREAD_LIMSIZE;
    conn->co_Auth.dr_ReaderDef = NULL;
    conn->co_ListCacheGroups = makeGroupList(conn, groups);
    conn->co_Retention = retention;
    conn->co_GroupDef = makeGroupList(conn, groupdef);
    conn->co_RequestHash = DiabHashFeedParse(&conn->co_MemPool, hashfeed);
    if (hashfeed && (conn->co_RequestHash == NULL || DiabHashFeedBad(conn->co_RequestHash)))
      logit(LOG_CRIT, "error parsing hash=%s: no article is asked from this server\n", hashfeed);
    if (localspool != NULL)
	desc->d_LocalSpool = zallocStr(&conn->co_MemPool, localspool);
    desc->d_Cache = cache;
    desc->d_CacheMin = cachemin;
    desc->d_CacheMax = cachemax;
    desc->d_CacheableTime = cacheabletime;
    desc->d_ReadNewRatio = rratio;
    desc->d_CacheReadRatio = cratio;
    desc->d_Timeout = timeout;
    desc->d_Timewarn = timewarn;

    NNServerConnect(conn);
    if (DebugOpt)
	printf("Added Server (type=%d fd=%d pid=%d)\n", type, fd, (int)getpid());
    return(0);
}

/*
 * QUEUESERVERREADREQUEST() - move requests to the appropriate server.
 *
 *	New article fetch and post requests are placed on the SRead/SWrite
 *	lists.  This function moves as many of those requests as possible to
 *	actual spool & post server queues.
 *
 *	Even though a server can only handle one request at a time, we 
 *	allow up to N requests (THREAD_QSIZE/PSIZE) to be queued to an
 *	actual server in order to judge load.  If the load exceeds the
 *	queue limit, FindLeastUsedThread will start queueing to higher priority
 *	servers.
 *
 *	A request that finds no server goes to the end of its list and does
 *	not hold up the ones behind it: another server may take those (hash=,
 *	groups=, groupdef=, retention=).  Each request is tried once per call,
 *	and no further one when no server has room at all.
 *
 *	With maxq 0 no request goes to a server: the call only answers those
 *	that no server may take, wherever they are in the list.
 */

static void
queueRequestList(ServReq **base, ServReq ***tail, int type, int maxq)
{
    ServReq	*sreq;
    int		n = 0;
    int		logged = 0;

    for (sreq = *base; sreq != NULL; sreq = sreq->sr_Next)
	++n;
    while (n-- > 0 && (sreq = *base) != NULL) {
	if ((*base = sreq->sr_Next) == NULL)
	    *tail = base;
	sreq->sr_Next = NULL;
	/*
	 * The client went away while its request waited here
	 * (NNTerminate cleared sr_CConn): nobody wants the answer.
	 */
	if (sreq->sr_CConn == NULL) {
	    FreeSReq(sreq);
	    continue;
	}
	if (queueServerRequest(sreq, type, maxq) < 0) {
	    if (refuseServerRequest(sreq, type))
		continue;
	    if (maxq > 0 && logged++ == 0)
		logit(LOG_ERR, "Unable to find any spools (or spool threads too busy) for request %s ", sreq->sr_MsgId);
	    **tail = sreq;
	    *tail = &sreq->sr_Next;
	    if (maxq > 0 && FindLeastUsedThread(type, maxq, 0, NULL, -1, NULL, NULL) == NULL)
		break;		/* no server has room */
	}
    }
}

void
QueueServerRequests(void)
{
    queueRequestList(&SReadBase, &PSRead, THREAD_SPOOL, THREAD_QSIZE);
    queueRequestList(&SWriteBase, &PSWrite, THREAD_POST, THREAD_PSIZE);
}

/* not a server that is out of dserver.hosts and only finishes its article */
static int
cbServerStays(void *cbData, void *data)
{
    Connection *conn = data;

    return(!((conn->co_Flags & COF_MAYCLOSESRV) && (conn->co_Flags & COF_BROKEN)));
}

int
cbQueueReqFindThread(void *cbData, void *data)
{
    int result;
    ServReq *sreq = cbData;
    Connection *conn = data;

    if (!cbServerStays(NULL, conn))
	return(0);

    if (conn->co_RequestHash &&
	    !HM_CheckForMatch(conn->co_RequestHash, (mid_t)sreq->sr_MsgId))
	return(0);

    /* int: an article from the future has a negative age, also with a 32-bit time_t */
    if (conn->co_Retention > 0 && sreq->sr_TimeRcvd &&
	    conn->co_Retention < (int)(time(NULL) - sreq->sr_TimeRcvd))
	return(0);

    /*
     * sr_CConn is NULL when the client went away (NNTerminate): such a
     * request goes to no server (QueueServerRequests and NNFinishSReq
     * free it; this is the last guard).
     */
    if (sreq->sr_CConn == NULL)
	return(0);

    /* only servers of a better priority: see requeueServerRequest() */
    if (sreq->sr_MaxPri > 0 && conn->co_Desc->d_Pri >= sreq->sr_MaxPri)
	return(0);

    if (conn->co_GroupDef && sreq->sr_CConn->co_Auth.dr_GroupDef->gr_Name &&
	    !GroupFindWild(sreq->sr_CConn->co_Auth.dr_GroupDef->gr_Name, conn->co_GroupDef))
	return(0);

    if (sreq->sr_Group == NULL || conn->co_ListCacheGroups == NULL)
	result = 1;
    else
	result = GroupFindWild(sreq->sr_Group, conn->co_ListCacheGroups);
    return(result);
}

/*
 * queueServerRequest() - find best server to queue request to, return 0
 *			  on success, -1 if the request could not be queued.
 *
 *			  On success, the request will have been properly
 *			  queued.
 */

int
queueServerRequest(ServReq *sreq, int type, int maxq)
{
    ForkDesc *desc;
    static int Randex1 = -1;

    desc = FindLeastUsedThread(type, maxq, 0, &Randex1, -1,
						cbQueueReqFindThread, sreq);

    if (desc != NULL) {
	sreq->sr_NoPass = desc->d_Fd;
	sreq->sr_Pri = desc->d_Pri;
	queueDesc(sreq, desc);
	return(0);
    } 
    return(-1);
}

/*
 * notAvailableReply() - what a client gets for an article (or a post) that
 *			 no server takes care of, by what it has asked and
 *			 what of the answer is out already.
 */
const char *
notAvailableReply(ServReq *sreq)
{
    if (sreq->sr_Post)
	return("441 No post server may take this article\r\n");
    if (sreq->sr_CConn->co_ArtMode == COM_BODYNOSTAT)
	return("(article not available)\r\n.\r\n");
    if (sreq->sr_CConn->co_RequestFlags == ARTFETCH_ARTNO)
	return("423 No such article number in this group\r\n");
    return("430 No such article\r\n");
}

/*
 * refuseServerRequest() - sreq, in no list now, has found no server.  When
 *			   one that may take it is only busy or connecting,
 *			   or any server has no connection, it has to
 *			   wait: return 0.  When all servers are connected
 *			   or connecting and none may be asked (hash=,
 *			   groups=, groupdef=, retention=) no wait helps:
 *			   the client gets its answer, the request is freed,
 *			   return 1.
 */
static int
refuseServerRequest(ServReq *sreq, int type)
{
    Connection *cconn = sreq->sr_CConn;
    const char *reply = notAvailableReply(sreq);
    int servers = (type == THREAD_POST) ? NWriteServers : NReadServers;
    int away = (type == THREAD_POST) ? PostServersAway : SpoolServersAway;

    if (FindLeastUsedThread(type, INT_MAX, 0, NULL, -1, cbQueueReqFindThread, sreq) != NULL)
	return(0);
    /*
     * When the process ends, the main loop deletes the connections one after
     * the other: that a server is gone says nothing then.
     */
    if (TerminatePending || away || servers == 0 ||
	    FindLeastUsedThread(type, INT_MAX, 0, NULL, -1, cbServerStays, NULL) == NULL)
	return(0);
    logit(LOG_INFO, "No server of dserver.hosts may take request %s", sreq->sr_MsgId);
    if (type == THREAD_POST) {
	PostLogRefused(cconn, sreq->sr_MsgId, reply);
	cconn->co_Auth.dr_PostFailCount++;
    }
    MBFree(&cconn->co_ArtBuf);
    if (cconn->co_ArtMode == COM_NOCEMFETCH)
	NocemFetchDone(cconn, sreq->sr_MsgId, "dserver.hosts", reply);
    else
	MBLogPrintf(cconn, &cconn->co_TMBuf, "%s", reply);
    /* as NNFinishSReq(): the client's next command waits for its own turn */
    cconn->co_FCounter = 1;
    cconn->co_SReq = NULL;
    NNCommand(cconn);
    FreeSReq(sreq);
    return(1);
}

void
queueDesc(ServReq *sreq, ForkDesc *desc)
{
    Connection *conn = desc->d_Data;
    ServReq **psreq = &conn->co_SReq;

    while (*psreq)
	psreq = &(*psreq)->sr_Next;
    *psreq = sreq;

    sreq->sr_SConn = conn;

    ++desc->d_Count;
    if (desc->d_Type == THREAD_SPOOL)
	++NReadServAct;
    else
	++NWriteServAct;

    sreq->sr_Rolodex = desc->d_Fd;

    if (DebugOpt)
	printf("Request %s queued to fd %d\n", sreq->sr_MsgId, desc->d_Fd);

    /*
     * If server was idle, kick it.
     */
    if (conn->co_Func == NNServerIdle)
	NNServerIdle(conn);
}

/*
 * requeueDropCache() - a request that goes to another server starts its
 *			cache file over: what the failed server sent (part of
 *			the article) is thrown away, and the next server's
 *			answer gets a new file if that server caches
 *			(CreateCache), none otherwise.
 */

static void
requeueDropCache(ServReq *sreq)
{
    if (sreq->sr_Cache != NULL) {
	fflush(sreq->sr_Cache);
	AbortCache(fileno(sreq->sr_Cache), sreq->sr_MsgId, 0);
	fclose(sreq->sr_Cache);
	sreq->sr_Cache = NULL;
    }
}

/*
 * requeueServerRequest() - if request failed with previous server,
 *			    requeue for next server.
 *
 *	This function requeues a request to another server given the previous
 *	server.  It will attempt to send the request to all servers at the
 *	current priority and then will go to the next priority level, and
 *	so on, return -1 if the request could not be queued.
 *
 *	When requeueing a request, queue limits are relaxed in order to
 *	ensure that the request does not skip to higher priority queues
 *	due to high load.  maxq is THREAD_ANYSIZE: a server that is only busy
 *	is never the reason to tell a client that there is no such article.
 *
 *	The first server asked can be one of a higher priority number, when
 *	those before it were full or not connected.  They have not refused
 *	the request: when no other server is left it goes to the ones that
 *	are connected now (sr_MaxPri).  Every such round is limited to better
 *	priorities than the one before, so there is a last one.
 */

int
requeueServerRequest(Connection *conn, ServReq *sreq, int type, int maxq)
{
    static int Randex2;
    ForkDesc *desc;

    requeueDropCache(sreq);

    /*
     * Find the next server
     */

    desc = FindLeastUsedThread(
	type,
	maxq,
	conn->co_Desc->d_Pri,
	&sreq->sr_Rolodex, 
	sreq->sr_NoPass,
	cbQueueReqFindThread,
	sreq
    );

    if (desc == NULL) {
	desc = FindLeastUsedThread(
	    type, 
	    maxq, 
	    conn->co_Desc->d_Pri + 1, 
	    &Randex2, 
	    -1,
	    cbQueueReqFindThread,
	    sreq
	);
	if (desc) {
	    sreq->sr_NoPass = desc->d_Fd;
	    if (DebugOpt)
		printf("Requeue %s to nextpri %d\n", sreq->sr_MsgId, desc->d_Pri);
	} else {
	    if (DebugOpt)
		printf("Requeue %s failed\n", sreq->sr_MsgId);
	}
    } else {
	if (DebugOpt)
	    printf("Requeue %s to priority %d\n", sreq->sr_MsgId, desc->d_Pri);
    }
    if (desc == NULL && sreq->sr_Pri > 0) {
	sreq->sr_MaxPri = sreq->sr_Pri;
	desc = FindLeastUsedThread(type, maxq, 0, &Randex2, -1, cbQueueReqFindThread, sreq);
	if (desc) {
	    sreq->sr_NoPass = desc->d_Fd;
	    sreq->sr_Pri = desc->d_Pri;
	}
    }
    if (desc) {
	queueDesc(sreq, desc);
	return(0);
    } 
    return(-1);
}

/*
 * FreeSReq()
 */

void
FreeSReq(ServReq *sreq)
{

    /*
     * If cache file write in progress, abort it.  allow the
     * fclose() to release the lock after the truncation.
     *
     * We NULL the FILE * out even though we free the structure
     * so potential memory corruption doesn't mess with random 
     * (future) files.
     */
    if (sreq->sr_Cache != NULL) {
	fflush(sreq->sr_Cache);
	AbortCache(fileno(sreq->sr_Cache), sreq->sr_MsgId, 0);
	fclose(sreq->sr_Cache);
	sreq->sr_Cache = NULL;
    }

    zfreeStr(&SysMemPool, &sreq->sr_Group);
    zfreeStr(&SysMemPool, &sreq->sr_MsgId);
    free(sreq->sr_AccHdr);
    sreq->sr_AccHdr = NULL;

    zfree(&SysMemPool, sreq, sizeof(ServReq));
}

/*
 * NNServerRequest()
 *
 *	NOTE: don't get confused by co_SReq, it serves two functions.  It
 *	placeholds a single request from a client in client Connection 
 *	structures, which this call handles, and placeholds MULTIPLE client
 *	requests in server Connection structures.
 */

void
NNServerRequest(Connection *conn, const char *grp, const char *msgid, const int maxage, int req, int TimeRcvd, int grpIter, artno_t endNo)
{
    ServReq *sreq = zalloc(&SysMemPool, sizeof(ServReq));

    sreq->sr_CConn = conn;
    sreq->sr_SConn = NULL;	/* for clarity: not assigned to server yet */
    sreq->sr_Time = time(NULL);
    sreq->sr_Group = grp ? zallocStr(&SysMemPool, grp) : NULL;
    sreq->sr_MsgId = msgid ? zallocStr(&SysMemPool, msgid) : NULL;
    sreq->sr_MaxAge = maxage;
    sreq->sr_HeadOnly = (req == SREQ_HDR);
    sreq->sr_Post = (req == SREQ_POST);
    sreq->sr_Cache = NULL;
    sreq->sr_TimeRcvd = TimeRcvd;
    sreq->sr_GrpIter = grpIter;
    sreq->sr_endNo = endNo;

    conn->co_SReq = sreq;	/* client has active sreq		*/

    FD_CLR(conn->co_Desc->d_Fd, &RFds);

    /*
     * One that no server may take is answered now: QueueServerRequests()
     * may not get to it while all servers are busy.
     */
    if (refuseServerRequest(sreq, (req == SREQ_POST) ? THREAD_POST : THREAD_SPOOL))
	return;
    if (req == SREQ_RETRIEVE || req == SREQ_HDR) {
	*PSRead = sreq;
	PSRead = &sreq->sr_Next;
    } else if (req == SREQ_POST) {
	*PSWrite = sreq;
	PSWrite = &sreq->sr_Next;
    }
    QueueServerRequests();
}

/*
 * NNFinishSReq() - finish up an SReq, but requeue to a new server if requested
 *		    (i.e. article not found on old server).
 */

void
NNFinishSReq(Connection *conn, const char *ctl, int requeue)
{
    ServReq *sreq;
    time_t now = time(NULL), took;

    if ((sreq = conn->co_SReq)) {
	/*
	 * took a long time?  note it
	 */

	took = now - sreq->sr_Time;
	if (conn->co_Desc->d_Timewarn && (took > conn->co_Desc->d_Timewarn)) {
	    logit(LOG_ERR, "server %s took %d second%s to answer request %s", conn->co_Desc->d_Id, took, took == 1 ? "" : "s", sreq->sr_MsgId);
	}

	/*
	 * dequeue request from server side
	 */
	conn->co_SReq = sreq->sr_Next;
	sreq->sr_Next = NULL;

	if (conn->co_Desc) {
	    --conn->co_Desc->d_Count;
	    if (conn->co_Desc->d_Type == THREAD_POST)
		--NWriteServAct;
	    else
		--NReadServAct;
	}

	conn->co_Flags &= ~COF_INPROGRESS;

	/*
	 * if requeue requested, attempt to requeue.  requeueServerRequest
	 * returns 0 on success, -1 on failure, so we have to reverse the 
	 * sense of the return value.
	 */

	/*
	 * The client has gone: don't requeue (as NNServerTerminate does).
	 */
	if (sreq->sr_CConn == NULL)
	    requeue = 0;

	if (requeue) {
	    if (conn->co_Desc->d_Type == THREAD_POST)
		requeue= requeueServerRequest(conn, sreq, THREAD_POST, THREAD_ANYSIZE);
	    else
		requeue= requeueServerRequest(conn, sreq, THREAD_SPOOL, THREAD_ANYSIZE);
	    requeue = !requeue;
	}

	/*
	 * If no requeue, closeout the request.
	 */

	if (requeue == 0) {
	    /*
	     * can be NULL if client was terminated
	     */
	    if (sreq->sr_CConn) {
		/*
		 * A post keeps the client's article until it is answered: a
		 * post server that goes away first is followed by the next
		 * one with the whole article (NNPostArticle1()).
		 */
		if (sreq->sr_HeadOnly ||
		    (conn->co_Desc && conn->co_Desc->d_Type == THREAD_POST))
		    MBFree(&sreq->sr_CConn->co_ArtBuf);
		if (sreq->sr_CConn->co_ArtMode == COM_NOCEMFETCH) {
		    /*
		     * readernocemfetch: the body of a NoCeM notice for a
		     * feed connection; nothing goes to the feeding peer
		     */
		    NocemFetchDone(sreq->sr_CConn, sreq->sr_MsgId,
			(conn->co_Desc && conn->co_Desc->d_Id) ? conn->co_Desc->d_Id : "?", ctl);
		} else if (ctl) {
		    if (ctl[0] == '4' || (ctl[0] != 0 && ctl[1] == '4')) {
			/*
			 * x4x codes are POST results of some sort -
			 * this result only appears here via NNPostResponseX.
			 * we probably want to log this response to the
			 * client as it may be an informative error message
			 * unlike the average spool server transaction
			 * which we probably don't care about.
			 *
			 * 4xx codes may be spool failures - these should
			 * also be of interest
			 */
		        MBLogPrintf(sreq->sr_CConn, &sreq->sr_CConn->co_TMBuf, "%s", ctl);
		    } else {
		        MBWrite(&sreq->sr_CConn->co_TMBuf, ctl, strlen(ctl));
		    }
		}
		/*
		 * set FCounter to 1 to prevent further recursion, which might
		 * feed back and screw up the state machine for this
		 * connection.
		 */
		sreq->sr_CConn->co_FCounter = 1;
		sreq->sr_CConn->co_SReq = NULL;
		NNCommand(sreq->sr_CConn);
	    }
	    FreeSReq(sreq);
	}
    }

    /*
     * XXX what if NNCommand does something which hits a server which
     * kills the server ?  boom, conn will bad illegal. XXX
     */

    NNServerIdle(conn);
}

/*
 * checkSetupTime() - close a server that has not sent its banner 60 seconds
 *		      after the connect was started, or is not ready 60
 *		      seconds after its banner (NNServerConnect() sets the
 *		      time anew): NNServerPrime1() and the functions after it
 *		      wait for its replies.  Without a banner the next address
 *		      of the server is tried first, with a time of its own.
 *		      When the server has several, an address that is not
 *		      connected has only CONNECT_WAIT seconds, the last one
 *		      too: after an outage a dead address can be the last,
 *		      and the next round would wait for it.  The main loop
 *		      calls this again at ServerConnectDue, and not only at
 *		      its look at all connections every 30 seconds.
 */
static void
checkSetupTime(Connection *conn)
{
    ServerHost *sh = findServerHost(conn->co_Desc->d_Type, conn->co_Desc->d_Id);
    struct sockaddr_storage peer;
    socklen_t len = sizeof(peer);
    int wait = 60;

    if (conn->co_Func == NNServerConnect &&
	    (sh->sh_Left != NULL || sh->sh_Failed > 0) &&
	    getpeername(conn->co_Desc->d_Fd, (struct sockaddr *)&peer, &len) < 0)
	wait = CONNECT_WAIT;
    if ( (conn->co_SessionStartTime + wait ) < CurTime.tv_sec) {
	if (conn->co_Func == NNServerConnect) {
	    serverConnectFailed(conn, "timed out", NULL);
	    return;
	}
	logit(LOG_ERR, "connect(%s) timed out",  conn->co_Desc->d_Id);
	NNServerTerminate(conn);
    } else if (wait == CONNECT_WAIT) {
	time_t due = conn->co_SessionStartTime + CONNECT_WAIT + 1;

	/* the earliest of all servers; the others set it again then */
	if (ServerConnectDue == 0 || due < ServerConnectDue)
	    ServerConnectDue = due;
    }
}

/*
 * we have to send a garbage command to prevent INN's nnrpd from timing
 * out in 60 seconds upon initial connect.
 */

void
NNServerPrime1(Connection *conn)
{
    if (conn->co_Flags & COF_LOGIN) {
	MBPrintf(&conn->co_TMBuf, "authinfo user %s\r\n", conn->co_Auth.dr_AuthUser);
	NNServerPrimeAuth1(conn);
    } else if (conn->co_Flags & COF_MODEREADER) {
	MBPrintf(&conn->co_TMBuf, "mode reader\r\n");
	NNServerPrime2(conn);
    } else if (conn->co_Flags & COF_READONLY) {
	MBPrintf(&conn->co_TMBuf, "mode readonly\r\n");
	NNServerPrime4(conn);
    } else {
	MBPrintf(&conn->co_TMBuf, "mode thisbetterfail\r\n");
	NNServerPrime3(conn);
    }
}

void
NNServerPrime2(Connection *conn)
{
    int len;
    char *ptr;

    conn->co_Func = NNServerPrime2;
    conn->co_State = "prime2";

    if ((len = MBReadLine(&conn->co_RMBuf, &ptr)) != 0) {
	int code = NntpCode(ptr);
	/* 200 or 201 only */
	if (code == 200 || code == 201) {
	    logit(LOG_INFO, "mode-reader(%s) %s", conn->co_Desc->d_Id, ptr);
	    NNServerStart(conn);
	} else {
	    logit(LOG_ERR, "mode-reader(%s) failed: %s", conn->co_Desc->d_Id, ptr);
	    NNServerTerminate(conn);
	}
    } else {
	checkSetupTime(conn);
    }
}

void
NNServerPrime3(Connection *conn)
{
    int len;
    char *buf;

    conn->co_Func = NNServerPrime3;
    conn->co_State = "prime2";

    /*
     * any return code or EOF.  0 means we haven't gotten the
     * return code yet.
     */

    if ((len = MBReadLine(&conn->co_RMBuf, &buf)) != 0) {
	NNServerStart(conn);
    } else {
	checkSetupTime(conn);
    }
}

void
NNServerPrime4(Connection *conn)
{
    int len;
    char *ptr;

    conn->co_Func = NNServerPrime4;
    conn->co_State = "prime4";

    if ((len = MBReadLine(&conn->co_RMBuf, &ptr)) != 0) {
	int code = NntpCode(ptr);
	/*
	 * The Diablo feeder answers 250.  A server that doesn't know the
	 * command refuses it in one line, and is used as before.  Any other
	 * reply may have lines after it: close the connection.
	 */
	if (code == 250) {
	    logit(LOG_INFO, "mode-readonly(%s) %s", conn->co_Desc->d_Id, ptr);
	    NNServerStart(conn);
	} else if (code == 480 || code == 500 || code == 501 || code == 502 ||
								code == 503) {
	    logit(LOG_ERR, "mode-readonly(%s) failed: %s", conn->co_Desc->d_Id, ptr);
	    NNServerStart(conn);
	} else {
	    logit(LOG_ERR, "mode-readonly(%s) unexpected reply: %s", conn->co_Desc->d_Id, ptr);
	    NNServerTerminate(conn);
	}
    } else {
	checkSetupTime(conn);
    }
}

void
NNServerPrimeAuth1(Connection *conn)
{
    int len;
    char *ptr;

    conn->co_Func = NNServerPrimeAuth1;
    conn->co_State = "primeauth1";

    if ((len = MBReadLine(&conn->co_RMBuf, &ptr)) != 0) {
	int code = NntpCode(ptr);
	if (code == 381) {
	    MBPrintf(&conn->co_TMBuf, "authinfo pass %s\r\n", conn->co_Auth.dr_AuthPass);

	    NNServerPrimeAuth2(conn);
	} else if (code == 281) {
	    /* accepted without a password */
	    logit(LOG_INFO, "authinfo-user(%s) %s", conn->co_Desc->d_Id, ptr);
	    NNServerStart(conn);
	} else {
	    logit(LOG_ERR, "authinfo-user(%s) failed: %s", conn->co_Desc->d_Id, ptr);
	    NNServerTerminate(conn);
	}
    } else {
	checkSetupTime(conn);
    }
}

void
NNServerPrimeAuth2(Connection *conn)
{
    int len;
    char *ptr;

    conn->co_Func = NNServerPrimeAuth2;
    conn->co_State = "primeauth2";

    if ((len = MBReadLine(&conn->co_RMBuf, &ptr)) != 0) {
	int code = NntpCode(ptr);
	if (code == 281) {
	    logit(LOG_INFO, "authinfo-pass(%s) %s", conn->co_Desc->d_Id, ptr);
	    NNServerStart(conn);
	} else {
	    logit(LOG_ERR, "authinfo-pass(%s) failed: %s", conn->co_Desc->d_Id, ptr);
	    NNServerTerminate(conn);
	}
    } else {
	checkSetupTime(conn);
    }
}

/*
 * NNSERVERSTART() - start normal server operations.  Clean up from connect
 *		     code, make server available to clients.
 */

void
NNServerStart(Connection *conn)
{
    conn->co_Desc->d_Count = 0;
    conn->co_Flags &= ~(COF_INPROGRESS|COF_ININIT);
    /*
     * checkSetupTime() is done with it.  From now on it is for NNServerIdle():
     * a request that waits goes out first, however long the set-up took.
     */
    conn->co_SessionStartTime = time(NULL);

    if (conn->co_Desc->d_Type ==  THREAD_SPOOL)
	--NReadServAct;
    else
	--NWriteServAct;

    NNServerIdle(conn);
}

/*
 * NNSERVERIDLE() - server idle, wait for EOF or start next queued request.
 *		    If no more queued requests, try to requeue from unqueued
 *		    requests.
 */

void
NNServerIdle(Connection *conn)
{
    int len;
    char *buf;

    /*
     * Ooops, not really idle.  This can happen due to the recursive
     * nature of much of the code.
     */

    if ((conn->co_Flags & (COF_INPROGRESS|COF_CLOSESERVER)) > 0)
	return;

    conn->co_Func  = NNServerIdle;
    conn->co_State = "sidle";

    MBRelease(conn);
    conn->co_RMBuf.mh_MaxLine = SERVER_MAXLINE;	/* no article comes now */

    /*
     * A reply that was out of step (COF_BROKEN) may have left lines unread:
     * the next request would take them for its reply.  Close instead.
     */
    if (conn->co_Flags & COF_BROKEN) {
	forgetServerAddr(conn);
	NNServerTerminate(conn);
	return;
    }

    /*
     * Check for an unexpected condition on server, i.e. data or
     * EOF on the input where we didn't expect any.
     */

    if ((len = MBReadLine(&conn->co_RMBuf, &buf)) != 0) {
        if (len > 1) {
	    buf[len - 2] = 0;
	    logit(LOG_ERR, "Server closed connection: %s: %s",
					conn->co_Desc->d_Id, buf);
        } else {
	    logit(LOG_ERR, "Server closed connection: %s",
					conn->co_Desc->d_Id);
        }
	conn->co_Desc->d_Count = THREAD_LIMSIZE;
        NNServerTerminate(conn);
        return;
    }
    if (conn->co_SessionStartTime + CONNECT_WAIT < CurTime.tv_sec)
	rememberServerAddr(conn);
    if (conn->co_SReq) {
	conn->co_Flags |= COF_INPROGRESS;
	conn->co_SReq->sr_SentTime = time(NULL);

	if (conn->co_Desc->d_Type == THREAD_POST)
	    NNPostCommand1(conn);
	else
	    NNSpoolCommand1(conn);
    } else {
	QueueServerRequests();
    }
}

/*
 * releaseRequests() - put the requests of a server from *psreq on back on the
 *		       waiting list: QueueServerRequests() finds others.
 */
static void
releaseRequests(Connection *conn, ServReq **psreq)
{
    ServReq *sreq;

    while ((sreq = *psreq) != NULL) {
	*psreq = sreq->sr_Next;
	--conn->co_Desc->d_Count;
	if (sreq->sr_CConn == NULL) {
	    /* client has gone, don't requeue */
	    FreeSReq(sreq);
	} else {
	    requeueDropCache(sreq);
	    sreq->sr_Next = NULL;
	    sreq->sr_SConn = NULL;
	    sreq->sr_MaxPri = 0;	/* starts over */
	    sreq->sr_Time = time(NULL);
	    if (conn->co_Desc->d_Type == THREAD_POST) {
	        *PSWrite = sreq;
	        PSWrite = &sreq->sr_Next;
	    } else {
	        *PSRead = sreq;
	        PSRead = &sreq->sr_Next;
	    }
	}
	if (conn->co_Desc->d_Type == THREAD_POST)
	    --NWriteServAct;
	else
	    --NReadServAct;
    }
}

/*
 * NNServerTerminate() - terminate a server connection.  Usually occurs
 *			 if the server goes down or the related process
 *			 on the server is killed.   Any client request
 *			 queued to the server is requeued to another
 *			 server.
 */

void
NNServerTerminate(Connection *conn)
{
    ServReq *sreq;
    int longLine;		/* in the article itself, not before it */

    if ((conn->co_Flags & COF_CLOSESERVER) == COF_CLOSESERVER)
	return;

    conn->co_Flags |= COF_CLOSESERVER;
    if (conn->co_RMBuf.mh_RError && conn->co_SReq != NULL &&
	    (conn->co_Flags & COF_INPROGRESS) &&
	    conn->co_Desc->d_Type == THREAD_SPOOL)
	logit(LOG_ERR, "spool server %s: the reply for %s has a line longer than %d bytes, closing it (%s)",
	    conn->co_Desc->d_Id, conn->co_SReq->sr_MsgId, conn->co_RMBuf.mh_MaxLine,
	    (conn->co_Func == NNSpoolResponse1 || conn->co_Func == NNGetLocal1) ? "limit for a line before the article" :
	    ArtMaxLineName(0));
    /*
     * The request ends here, with a part of the article or without its client.
     * One without any reply is asked again and needs no such care: the next
     * connection gets it at once, before its address can be remembered.  For a
     * cut reply see spoolReplyEnded().  An article with a line longer than we
     * take is the same at every address: the address has worked and is kept.
     */
    longLine = conn->co_RMBuf.mh_RError && (conn->co_Flags & COF_INPROGRESS) &&
	conn->co_Desc->d_Type == THREAD_SPOOL &&
	conn->co_Func != NNSpoolResponse1 && conn->co_Func != NNGetLocal1;
    if ((sreq = conn->co_SReq) != NULL && !longLine &&
	    (sreq->sr_CConn == NULL || sreq->sr_SpoolOutput || conn->co_RMBuf.mh_RError))
	forgetServerAddr(conn);
    if ((sreq = conn->co_SReq) && sreq->sr_CConn && sreq->sr_SpoolOutput) {
	/* Keep the closing spool unavailable while NNFinishSReq resumes
	 * the client. Its NNServerIdle callback sees COF_CLOSESERVER. */
	conn->co_Desc->d_Count = THREAD_LIMSIZE;
	requeueDropCache(sreq);
	NNFinishInterruptedSpool(conn);
    } else if (sreq && sreq->sr_CConn && conn->co_RMBuf.mh_RError &&
	    (conn->co_Flags & COF_INPROGRESS) &&
	    conn->co_Desc->d_Type == THREAD_SPOOL) {
	/*
	 * The reply has a line longer than we take.  Asked again
	 * the server would send the same line: the client gets its answer
	 * now, and nothing of what waits in co_ArtBuf.
	 */
	conn->co_Desc->d_Count = THREAD_LIMSIZE;
	requeueDropCache(sreq);
	MBFree(&sreq->sr_CConn->co_ArtBuf);
	NNFinishSReq(conn, notAvailableReply(sreq), 0);
    }
    releaseRequests(conn, &conn->co_SReq);

    /*
     * If we bumped the active count for the duration of the startup and
     * terminated prior to the startup completing, we have to fix it here.
     */

    if (conn->co_Flags & COF_ININIT) {
	conn->co_Flags &= ~COF_ININIT;
	if (conn->co_Desc->d_Type == THREAD_POST)
	    --NWriteServAct;
	else
	    --NReadServAct;
    }

    /*
     * closeup the server.  If d_Count is non-zero we have
     * to cleanup our reference counts, but then we set d_Count
     * to ensure nothing else gets queued to the server
     * between calling NNTerminate() and the actual termination.
     */

    if (conn->co_Desc->d_Type == THREAD_POST)
	--NWriteServers;
    else
	--NReadServers;

    serverAway(conn->co_Desc->d_Type);	/* flag for rescan/reopen  */

    conn->co_Desc->d_Count = THREAD_LIMSIZE;
    conn->co_Flags |= COF_INPROGRESS;

    QueueServerRequests();	/* try to requeue requests */
    /*
     * What is still in our own buffer stays unsent: a post server that has
     * stopped reading would keep the connection open for it, while the post
     * goes to another connection now.  What the system has taken already may
     * still be delivered, and that can be the whole post.
     */
    MBFree(&conn->co_TMBuf);
    NNTerminate(conn);
}

/*
 * NNSERVERCONNECT() - initial connection, get startup message (co_UCounter
 *			starts out 1, we do not clear it and make the server
 *			available until we get the startup message)
 */

void
NNServerConnect(Connection *conn)
{
    ServerHost *sh;
    char *buf;
    char *ptr;
    int len;
    int code;

    conn->co_Func  = NNServerConnect;
    conn->co_State = "sconn";

    if ((len = MBReadLine(&conn->co_RMBuf, &buf)) <= 0) {
	if (len < 0)
	    serverConnectFailed(conn, "failed", NULL);
	checkSetupTime(conn);
	return;
    }

    ptr = buf;
    code = NntpCode(ptr);
    if ((code == 200 || code == 201) && conn->co_RMBuf.mh_NoNL) {
	/* the server closed inside of the line: no greeting */
	serverConnectFailed(conn, "incomplete banner", buf);
	return;
    }
    if (code == 200) {
	logit(LOG_INFO, "connect(%s) %s", conn->co_Desc->d_Id, buf);
    } else if (code == 201) {
	if (conn->co_Desc->d_Type == THREAD_POST)
	    logit(LOG_INFO, "connect(%s) %s", conn->co_Desc->d_Id, buf);
	else
	    logit(LOG_INFO, "connect(%s) %s", conn->co_Desc->d_Id, buf);
    } else {
	serverConnectFailed(conn, "unrecognized banner", buf);
	return;
    }
    sh = findServerHost(conn->co_Desc->d_Type, conn->co_Desc->d_Id);
    if (sh->sh_Failed > 0) {
	const char *st = NetAddrToSt(0, sh->sh_Cur->ai_addr, 1, 1, 1);

	logit(LOG_INFO, "connect(%s) connected to %s after %d failed address%s",
		conn->co_Desc->d_Id, st ? st : "<unknown address>",
		sh->sh_Failed, (sh->sh_Failed == 1) ? "" : "es");
    }
    conn->co_SessionStartTime = time(NULL);	/* for checkSetupTime() */
    NNServerPrime1(conn);
}

/*
 *  NNARTICLERETRIEVEBYMESSAGEID() - retrieve article by message-id
 *
 *	Retrieve an article by its message id and write the article
 *	to the specified connection.
 *
 *	(a) attempt to fetch the article from cache (positive or negative hit)
 *
 *	(b) initiate the state machine to attempt to fetch the article from a
 *	    remote server.
 *
 *	(c) on remote server fetch completion, cache the article locally
 *
 *	(d) place article in transmission buffer for connection, transmitting
 *	    it, then return to the command state.
 *
 *	COM_ARTICLEWVF	retrieve article from remote by message-id but retrieve
 *			headers by co_ArtNo.
 *
 *	COM_ARTICLE	retrieve entire article from remote by message-id
 *
 *	COM_...
 */

void
NNArticleRetrieveByMessageId(Connection *conn, const char *msgid, const char *msgopts, int grouphint, int TimeRcvd, int grpIter, artno_t endNo)
{   
    int maxage = conn->co_Auth.dr_ReaderDef->rd_MaxAgePolicy;

    /*
     * A reader's own "a<N>" (seconds) may only narrow the readerdef's
     * maxagepolicy (0 = no limit): a positive N <= INT_MAX (the numeric
     * prefix strtol converts: a1x counts as 1) below it, or with no policy,
     * is used; a0, a larger N, a negative N or no numeric prefix keep it.
     */
    if (msgopts && *msgopts == 'a') {
	char *end;
	long want;

	errno = 0;
	want = strtol(msgopts + 1, &end, 10);
	if (end != msgopts + 1 && errno == 0 && want > 0 && want <= INT_MAX &&
		(maxage <= 0 || want < maxage))
	    maxage = (int)want;
    }

    /*
     * (a) retrieve from cache if caching is enabled.  An age limit
     * (maxage > 0) is judged by the spool server from the arrival time in
     * its history, which the cache file does not keep: with a limit in
     * force the request goes to the spool server as on a cache miss, so
     * the reader gets the same answer whether the article is cached or
     * not.  The spool server's 220 then does not rewrite a cache file that
     * exists already (CreateCache leaves it alone).
     */

    if (DOpts.ReaderCacheMode && maxage <= 0) {
	int valid;
	int size;
	int cfd;
	const char *map = NULL;

	valid = OpenCache(msgid, &cfd, &size);

	/*
	 * The cache file is found by the hash of the Message-ID only: a
	 * file that holds another article (another Message-ID with the
	 * same hash) is a miss, and the request goes to the spool server.
	 * The file is left as it is (CreateCache does not replace it).
	 * If the file cannot be mapped, the check is skipped and the
	 * answer is "no such article" below, as before this check.
	 */
	if (valid > 0 &&
	    (map = xmap(NULL, size, PROT_READ, MAP_SHARED, cfd, 0)) != NULL &&
	    !CacheMsgIdMatches(map, size, msgid)) {
	    if (DebugOpt)
		printf("cache holds another article\n");
	    xunmap((void *)map, size);
	    close(cfd);
	    valid = 0;
	}

	if (valid > 0) {
	    /*
	     * good cache
	     */
	    if (DebugOpt)
		printf("good cache\n");
	    if (map != NULL) {
		const char *denied;

		xadvise(map, size, XADV_WILLNEED);
		if ((denied = ArtAccessDenied(conn, map, size, 1)) != NULL) {
		    /* D-195: not in a group this reader may read */
		    MBLogPrintf(conn, &conn->co_TMBuf, "%s", denied);
		    xunmap((void *)map, size);
		    close(cfd);
		    NNCommand(conn);
		    return;
		}
		if (conn->co_ArtMode != COM_BODYNOSTAT) {
		    MBLogPrintf(conn, &conn->co_TMBuf, "%03d %lld %s %s\r\n", 
			GoodRC(conn),
			((conn->co_ArtMode==COM_ARTICLEWVF || conn->co_ArtMode==COM_BODYWVF)?artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering):0),
			msgid,
			GoodResId(conn)
		    );
		}
		if (conn->co_ArtMode != COM_STAT) {
		    DumpArticleFromCache(conn, map, size, grpIter, endNo);
		    MBPrintf(&conn->co_TMBuf, ".\r\n");
		}
		xunmap((void *)map, size);
	    } else {
		if (conn->co_ArtMode == COM_BODYNOSTAT)
		    MBLogPrintf(conn, &conn->co_TMBuf, "(article not available)\r\n.\r\n");
		else if (conn->co_RequestFlags == ARTFETCH_ARTNO)
		    MBLogPrintf(conn, &conn->co_TMBuf, "423 No such article number in this group\r\n");
		else
		    MBLogPrintf(conn, &conn->co_TMBuf, "430 No such article\r\n");
	    }
	    close(cfd);
	    NNCommand(conn);
	    return;
	} else if (valid < 0) {
	    /*
	     * negatively cached
	     */
	    if (DebugOpt)
		printf("neg cache\n");

	    if (conn->co_ArtMode == COM_BODYNOSTAT)
		MBLogPrintf(conn, &conn->co_TMBuf, "(article not available)\r\n.\r\n");
	    else if (conn->co_RequestFlags == ARTFETCH_ARTNO)
		MBLogPrintf(conn, &conn->co_TMBuf, "423 No such article number in this group\r\n");
	    else
		MBLogPrintf(conn, &conn->co_TMBuf, "430 No such article\r\n");
	    NNCommand(conn);
	    return;
	}
    }

    /*
     * (b)(c)(d)
     */
    if (DebugOpt)
	printf("bad cache\n");

    NNServerRequest(conn, grouphint ? conn->co_GroupName : NULL, msgid, maxage, SREQ_RETRIEVE, TimeRcvd, grpIter, endNo);
    /* NULL: answered already (refuseServerRequest()) */
    if (conn->co_SReq != NULL)
	NNWaitThread(conn);
}

