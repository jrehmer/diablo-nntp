/*
 * DREADERD/DNS.C - dns resolution and authentication task
 *
 *	DNS authenticator for new connections.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include <setjmp.h>

#if defined(RADIUS_ENABLED) && defined(RADIUS_RADCLI)
#include <radcli/radcli.h>
#endif
#if defined(DB_ENABLED) || defined(REJECT_DB)
/* configure records the header its dbopen() probe actually linked. Retain the
 * historical choice for builds that set vendor.h without configure.
 */
#  if !defined(HAVE_DB_185_H)
#    if defined(__linux__) || defined(__sun)
#      define HAVE_DB_185_H 1
#    else
#      define HAVE_DB_185_H 0
#    endif
#  endif
#  if HAVE_DB_185_H
#    include <db_185.h>
#  else
#    include <db.h>
#  endif
#endif
#ifdef PERL_ENABLED
#undef HAS_USLEEP	/* perl's config.h has its own */
#include <EXTERN.h>
#include <perl.h>
#endif

Prototype void DnsTask(int fd, const char *id);
Prototype const char *AuthTimeoutName(int how);
Prototype void InstallAccessCache(void);
Prototype int AccessStart;
Prototype int AccessCheck;
Prototype int AccessRetryMs(int maxMs);
Prototype int ReadAccessCache(void);
Prototype int ProxyFromOk(const ReaderDef *rd, const struct sockaddr_storage *peer);
Prototype void UpdateAuthDetails(ForkDesc *desc);
Prototype void SetAuthDetails(DnsRes *dres, char *which);
Prototype void PrintAuthDetails(DnsRes *dres);
Prototype void ClearOldAccessMap(void);

void DnsTest(DnsReq *dreq, DnsRes *dres, char *fqdn, char **ary, const char *ipname);
void getAuthUser(const struct sockaddr *lsin, const struct sockaddr *rsin, char *ubuf, int ulen, int timeout);
int readExactly(int fd, void *buf, int bytes);
void sigSegVDNS(int sigNo);
#ifndef INET6
int readtoeof(int fd, void *buf, int bytes, double deadline);
#endif
int readAccessLine(FILE *af, char *fname, AccessDef *adef);
void getRateLimitCmds(char *opt, ReaderDef *rd);
void sigHupDns(int SigNo);

/*
 * The various authentication methods
 *
 * The current interface to the authentication methods is the passing
 * of 3 strings as the parms: user, passwd, conf string from authdef
 * Returns a string:
 *	NULL = failed
 *	100 Success - use readerdef from access file
 *	110 readerdef = Use this readerdef
 */
char *fileAuthenticate(char *user, char *pass, char *conf);
#ifdef RADIUS_ENABLED
char *radiusAuthenticate(char *user, char *pass, const char *ipname, int is_proxied, char *conf);
#endif
#ifdef CDB_ENABLED
extern int cdb_seek(int, char*, unsigned int, unsigned int*);
char *cdbAuthenticate(char *user, char *pass, char *conf);
#endif
#ifdef DB_ENABLED
char *dbAuthenticate(char *user, char *pass, char *conf);
#endif
#ifdef NETREMOTE_ENABLED
void netRemoteAccounting(DnsReq *dreq);
char *netRemoteAuthenticate(char *user, char *pass, char *conf, char *localip, char *remoteip);
#endif
#ifdef PERL_ENABLED
char * PerlAuthenticate(char *user, char *pass, char *conf);
#endif
#ifdef PAM_ENABLED
#include <security/pam_appl.h>
char *PamAuthenticate(char *user, char *pass, char *conf, const char *rhost);
#endif

int DFd = -1;
MemPool	*DnsMemPool;

/*
 * 1 until dreaderd has read dreader.access for the first time.  -1: it has
 * errors, there are no rules to go on with, and main() ends dreaderd (D-529).
 */
int AccessStart = 1;

/*
 * dreaderd -t (D-535): InstallAccessCache() reads dreader.access as at a start
 * but installs nothing.  AccessStart is 0 after it when a start takes the file.
 */
int AccessCheck = 0;

time_t Access_LastUpdate = 0;
static long Access_LastNsec = 0;	/* the nanoseconds of that mtime */
static off_t Access_LastSize = -1;	/* with the mtime: which dreader.access */
static ino_t Access_LastIno = 0;	/* the cache was built from */

/*
 * The access lock file's stamp when this process last loaded the cache.
 * RenameAccessCache() writes the lock file after each install, so any change
 * of the stamp means a new cache, also an older time (clock stepped back, a VM
 * restored) and a second install within the same second (nanoseconds where
 * struct stat has them).
 */
typedef struct CacheStamp {
    time_t cs_Sec;
    long cs_Nsec;
    off_t cs_Size;
    ino_t cs_Ino;
    dev_t cs_Dev;
} CacheStamp;

static int Cache_Loaded = 0;
static CacheStamp Cache_Stamp;

/*
 * The stamp of a set this process did not load because one of its files was
 * written by another build (checkAccessCache()): the set is not looked at
 * again, nor the refusal logged again, until an install changes the stamp.
 */
static int Cache_Refused = 0;
static CacheStamp Cache_RefusedStamp;

/*
 * The stamp of the last set this process could not map (ReadAccessCache()):
 * it is tried again on every call, but the failure is logged once per set.
 */
static int Cache_MapFailed = 0;
static CacheStamp Cache_MapFailedStamp;

/* POSIX.1-2008 st_mtim; macOS spells it st_mtimespec */
#if defined(__APPLE__)
#define ST_MTIME_NSEC(st)	((long)(st)->st_mtimespec.tv_nsec)
#elif defined(DIABLO_NO_ST_MTIM)
#define ST_MTIME_NSEC(st)	0L
#else
#define ST_MTIME_NSEC(st)	((long)(st)->st_mtim.tv_nsec)
#endif

static void
cacheStampOf(const struct stat *st, CacheStamp *cs)
{
    cs->cs_Sec = st->st_mtime;
    cs->cs_Nsec = ST_MTIME_NSEC(st);
    cs->cs_Size = st->st_size;
    cs->cs_Ino = st->st_ino;
    cs->cs_Dev = st->st_dev;
}

static int
cacheStampSame(const CacheStamp *a, const CacheStamp *b)
{
    return(a->cs_Sec == b->cs_Sec && a->cs_Nsec == b->cs_Nsec &&
		a->cs_Size == b->cs_Size && a->cs_Ino == b->cs_Ino &&
		a->cs_Dev == b->cs_Dev);
}

/* is the time of stamp a later than that of b? */
static int
cacheStampLater(const CacheStamp *a, const CacheStamp *b)
{
    return(a->cs_Sec > b->cs_Sec ||
		(a->cs_Sec == b->cs_Sec && a->cs_Nsec > b->cs_Nsec));
}

AccessMap accessmap;
AccessMap oldaccessmap;

/*
 * Fallbacks for an empty access map - e.g. a fresh start where dreader.access
 * could not be read, so no cache was ever installed and ReadAccessCache() left every
 * list NULL.  SetAuthDetails() points the dr_*Def pointers at these instead of
 * NULL: no rd_* flag gives a right and the names are empty, so the reader gets
 * no service (deny, like an unknown client) rather than crashing the daemon.
 * EmptyReaderDef and EmptyGroupDef are also for a session whose readerdef is
 * not in the map any more.  What it had begun when its process loaded the new
 * map goes on: the list of EmptyGroupDef matches no group (NULL would be every
 * group), and with rd_CheckPostGroups a POST is held against that list.  The
 * two log options are as in a readerdef that does not set them, and
 * SetAuthDetails() sets the vserver and the limits.
 */
static ReaderDef EmptyReaderDef = {
    .rd_CheckPostGroups = 1, .rd_GroupLog = 1, .rd_LogCmd = -1
};
static Vserver   EmptyVserver;
static AuthDef   EmptyAuthDef;
static char      EmptyGroupName[1] = "";
static char      NoGroupPattern[3] = "!*";
static GroupList NoGroupList = { .group = NoGroupPattern };
static GroupDef  EmptyGroupDef = { EmptyGroupName, 1, &NoGroupList, NULL };

int DnsTerminate = 0;

void
sigHupDns(int SigNo)
{
    DnsTerminate++;
}

/*
 * dr_Host is a fixed-size field (DNSHOSTLEN) in the DNS worker's reply
 * structure: a name of up to 255 characters, more than any DNS name has.
 * Never store a partial DNS name: use the complete numeric address when a
 * verified hostname will not fit.  Callers must first validate that the
 * numeric address fits (which it does for ordinary IPv4 and IPv6 addresses).
 */
static void
StoreDnsHost(DnsRes *dres, const char *hostname, const char *ipname)
{
    const char *name = hostname;
    size_t len;

    if (name == NULL || (len = strlen(name)) >= sizeof(dres->dr_Host)) {
        name = ipname;
        if (name == NULL) {
            dres->dr_Host[0] = '\0';
            return;
        }
        len = strlen(name);
    }
    /* DnsTask rejects unrepresentable numeric addresses. */
    if (len < sizeof(dres->dr_Host))
        memcpy(dres->dr_Host, name, len + 1);
    else
        dres->dr_Host[0] = '\0';
}

/*
 * Normally ignored AUTHINFO usernames are recorded as "!user" for
 * accounting and diagnostics.  A username of the longest length (AUTHLEN - 1)
 * cannot fit that prefix in the fixed-size DNS worker result.  Preserve the
 * entire name and mark the exceptional representation separately to avoid
 * accounting aliases.
 */
static int
StoreIgnoredAuthUser(const DnsReq *dreq, DnsRes *dres)
{
    const char *end = memchr(dreq->dr_AuthUser, '\0',
                            sizeof(dreq->dr_AuthUser));
    size_t len;

    if (end == NULL)
        return 0;

    len = (size_t)(end - dreq->dr_AuthUser);
    dres->dr_Flags &= ~DF_IGNORED_AUTH_LONG;
    if (len + 2 <= sizeof(dres->dr_AuthUser)) {
        dres->dr_AuthUser[0] = '!';
        memcpy(dres->dr_AuthUser + 1, dreq->dr_AuthUser, len + 1);
    } else {
        /* Only the AUTHLEN - 1 case reaches here for valid DnsReq data. */
        if (len + 1 > sizeof(dres->dr_AuthUser))
            return 0;
        memcpy(dres->dr_AuthUser, dreq->dr_AuthUser, len + 1);
        dres->dr_Flags |= DF_IGNORED_AUTH_LONG;
    }
    return 1;
}

/*
 * Append the configured realm only if the entire authenticated identity
 * fits the fixed-size IPC field.  Rejecting an overlong identity is
 * preferable to validating a silently truncated username/realm.
 */
static int
AppendDefaultRealm(DnsRes *dres, const char *realm)
{
    size_t userLen = strlen(dres->dr_AuthUser);
    size_t realmLen = strlen(realm);
    size_t totalLen = userLen + 1 + realmLen + 1;

    if (totalLen > sizeof(dres->dr_AuthUser))
        return 0;

    dres->dr_AuthUser[userLen] = '@';
    memcpy(dres->dr_AuthUser + userLen + 1, realm, realmLen + 1);
    return 1;
}

static int isReaderDef(const char *name);

#if defined(CDB_ENABLED) || defined(REJECT_DB)
/*
 * emptyFile() - whether path is a file of no bytes: as a list of refused
 * users it names nobody, though not every database library opens it.
 */
static int
emptyFile(const char *path)
{
    struct stat st;

    return(stat(path, &st) == 0 && S_ISREG(st.st_mode) && st.st_size == 0);
}
#endif

/*
 * DnsDenies() - why the readerdef in dres refuses a client for its DNS
 *	entries (denynodns, denymismatcheddns), for the log, or NULL.
 *
 *	fqdn	reverse name of the client, NULL or empty if it has none
 */
static const char *
DnsDenies(const DnsRes *dres, const char *fqdn)
{
    if (dres->dr_ReaderDef->rd_DenyNoDns && (!fqdn || !*fqdn))
	return("Denying host with no DNS entry");
    if (dres->dr_ReaderDef->rd_DenyMismatchedDns && dres->dr_DnsMismatch)
	return("Denying host with mismatched Fwd/Rev DNS entry");
    return(NULL);
}

/* -------------------------------------------------------------------*/

/*
 * Send the complete fixed-size response on the blocking worker socket.
 * A short write must not allow a subsequent response to become misaligned.
 */
static int
WriteDnsResponse(int fd, const DnsRes *dres)
{
    const char *p = (const char *)dres;
    size_t left = sizeof(*dres);

    while (left > 0) {
	ssize_t n = write(fd, p, left);

	if (n > 0) {
	    p += n;
	    left -= (size_t)n;
	} else if (n < 0 && errno == EINTR) {
	    continue;
	} else {
	    if (n == 0)
		errno = EIO;
	    return(-1);
	}
    }
    return(0);
}

#if defined(NETREMOTE_ENABLED) || defined(PERL_ENABLED) || \
    defined(PAM_ENABLED)
#define AUTH_CALLS	/* backends that AuthCall() bounds */
#endif

#define AC_NETREMOTE	1
#define AC_PERL		2
#define AC_PAM		3

/*
 * AuthTimeoutName() - the backend of dr_AuthTimeout, for main's log line.
 */
const char *
AuthTimeoutName(int how)
{
    static const char *names[] = { "", "NetRemote", "Perl", "PAM" };

    how &= ~DR_AUTHTO_EXIT;
    if (how < 0 || how >= (int)(sizeof(names) / sizeof(names[0])))
	return("auth");
    return(names[how]);
}

#if defined(AUTH_CALLS) || !defined(INET6)
static int AuthTimedOut = 0;		/* set by a backend's own timeout */

/* milliseconds, for the deadlines */
static double
AuthNow(void)
{
    struct timeval tv;

    gettimeofday(&tv, NULL);
    return(tv.tv_sec * 1000.0 + tv.tv_usec / 1000.0);
}
#endif

#ifdef AUTH_CALLS
/*
 * Auth time limit (readerauthtimeout).  A DNS worker serves one request
 * at a time, so a backend that hangs holds the worker.
 *
 * NetRemote has a deadline (AuthEnd) for the whole exchange, and each
 * step gets the time left as its own timeout.  When that runs out, the
 * login is refused and the worker goes on.
 *
 * AuthCall() also arms alarm(): at the limit for Perl and PAM, AUTH_GRACE
 * later for NetRemote.  A call still running then may hold a libc
 * lock (syslog, the resolver) or be inside malloc, so the worker must not
 * go on.  The handler sends the refusal with write() and ends the worker
 * with _exit(); main logs the timeout and starts a new worker.
 */
#define AUTH_GRACE	2

static double AuthEnd = 0;		/* deadline (ms), 0 = none */
static DnsRes * volatile AuthRes = NULL;	/* the reply DnsTest() builds */
static volatile sig_atomic_t AuthHow = 0;

static void
sigAlrmAuth(int sig)
{
    if (AuthHow == 0 || AuthRes == NULL)
	return;
    /* async-signal-safe only from here: write() and _exit() */
    AuthRes->dr_Code = 0;
    AuthRes->dr_AuthTimeout = AuthHow | DR_AUTHTO_EXIT;
    (void)WriteDnsResponse(DFd, AuthRes);
    _exit(DNS_EXIT_AUTHTIMEOUT);
}

typedef struct AuthArgs {
    char	*user;
    char	*pass;
    char	*conf;
    char	*localip;
    const char	*ipname;
} AuthArgs;

static char *
AuthBackend(int how, AuthArgs *a)
{
    switch (how) {
#ifdef NETREMOTE_ENABLED
    case AC_NETREMOTE:
	return(netRemoteAuthenticate(a->user, a->pass, a->conf, a->localip,
					(char *)a->ipname));
#endif
#ifdef PERL_ENABLED
    case AC_PERL:
	return(PerlAuthenticate(a->user, a->pass, a->conf));
#endif
#ifdef PAM_ENABLED
    case AC_PAM:
	return(PamAuthenticate(a->user, a->pass, a->conf, a->ipname));
#endif
    default:
	break;
    }
    return(NULL);
}

/*
 * AuthCall() - one backend call within readerauthtimeout.  When the
 * backend's own timeout ran out, the result is NULL (refused) and
 * dres->dr_AuthTimeout is set.
 */
static char *
AuthCall(int how, AuthArgs *a, DnsRes *dres)
{
    struct sigaction sa;
    struct sigaction osa;
    int secs = DOpts.ReaderAuthTimeout;
    char *r;

    AuthTimedOut = 0;
    if (secs <= 0) {
	AuthEnd = 0;
	return(AuthBackend(how, a));
    }
    AuthEnd = AuthNow() + secs * 1000.0;

    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = sigAlrmAuth;
    sigemptyset(&sa.sa_mask);
    sigaction(SIGALRM, &sa, &osa);
    AuthRes = dres;
    AuthHow = how;
    alarm(how == AC_NETREMOTE ? secs + AUTH_GRACE : secs);
    r = AuthBackend(how, a);
    alarm(0);
    AuthHow = 0;
    AuthRes = NULL;
    sigaction(SIGALRM, &osa, NULL);
    AuthEnd = 0;

    if (AuthTimedOut) {
	r = NULL;
	dres->dr_AuthTimeout = how;
    }
    return(r);
}
#endif	/* AUTH_CALLS */

#if defined(NETREMOTE_ENABLED) || !defined(INET6)
/*
 * Wait for events on fd until deadline (ms, 0 = none); 0 when it passed
 * (AuthTimedOut).  For the backends that wait on a socket themselves.
 */
static int
AuthWait(int fd, int events, double deadline)
{
    for (;;) {
	struct pollfd pfd;
	int ms = -1;
	int r;

	if (deadline > 0) {
	    double left = deadline - AuthNow();

	    if (left <= 0) {
		AuthTimedOut = 1;
		return(0);
	    }
	    ms = (int)left + 1;
	}
	pfd.fd = fd;
	pfd.events = events;
	pfd.revents = 0;
	r = poll(&pfd, 1, ms);
	if (r > 0)
	    return(1);
	if (r < 0 && errno != EINTR)
	    return(-1);
    }
}
#endif

/*
 * This is the process that loops handling DNS and authentication requests
 *
 * It listens in a UNIX SOCKET for a dreq structure and responds with a
 * dres structure.
 *
 */

void
DnsTask(int fd, const char *id)
{
    /*
     * read remote address to resolve.  Note: fd is not set to non-blocking
     */
    DnsReq dreq;
    int n;

    DFd = fd;

    signal(SIGHUP, sigHupDns);

    if (CoreDebugOpt)
        signal(SIGSEGV, sigSegVDNS);

    /*
     * Make dummy call to lock buffer so we do not inefficiently free and
     * reallocate it for every DNS request.
     */
    (void)zalloc(&DnsMemPool, 8);

    
    /*
     * Loop on DNS requests, resolve them, and respond.
     */

    while ((n = readExactly(fd, &dreq, sizeof(dreq))) == sizeof(dreq)) {
	DnsRes dres;
	int cacheChanged;

	if (DnsTerminate > 0)
	    break;

	bzero(&dres, sizeof(dres));

	stprintf("reverse auth %s", NetAddrToSt(0, (struct sockaddr *)&dreq.dr_RSin, 1, 0, 1));

	cacheChanged = ReadAccessCache();
	if (cacheChanged == 1)
	    ClearOldAccessMap();
	if (dreq.dr_ResultFlags == DR_SESSEXIT_RPT) {
		/*
		 * This handles session termination reporting, from a
		 * dreaderd NNTP thread.  The idea is to allow one of the
		 * authentication methods to get information upon the
		 * termination of a session.  Currently, most auth methods
		 * do not support this - NetRemote does.  JG200106061320
		 *
		 * Note that this all requires some additional work anyways
		 */
		dres.dr_ResultFlags = DR_SESSEXIT_RPT;
#ifdef	NETREMOTE_ENABLED
		if (*dreq.dr_AuthUser && *dreq.dr_AuthPass) {
		    netRemoteAccounting(&dreq);
		}
#endif
	} else {
		/*
		 * This handles both initial connect and AUTHINFO stuff
		 * by means that should probably be explicitly clarified
		 * at some point.  JG200106061204
		 */

	    /*
	     * hname is the reverse name the access rules see: room for as long
	     * a name as glibc's NI_MAXHOST (1025) allows, with musl too, whose
	     * NI_MAXHOST is 255.  StoreDnsHost() decides what is kept of it
	     * (dr_Host, DNSHOSTLEN).
	     */
	    char hname[NI_MAXHOST > 1025 ? NI_MAXHOST : 1025];
	    char ipname[NI_MAXHOST];
	    const char *ip = NetAddrToSt(0, (struct sockaddr *)&dreq.dr_RSin, 1, 0, 0);

	    snprintf(ipname, sizeof(ipname), "%s", (ip != NULL) ? ip : "");
	    hname[0] = 0;

	    bcopy(&dreq.dr_RSin, &dres.dr_Addr, sizeof(dres.dr_Addr));
	    dres.dr_Flags = dreq.dr_Flags;

	    /*
	     * dr_Host is a fixed-size field (DNSHOSTLEN) in the DNS response.
	     * A complete numeric address must fit before we evaluate access
	     * rules; a truncated address is not a reliable client identity.
	     */
	    if (strlen(ipname) >= sizeof(dres.dr_Host)) {
		logit(LOG_ERR, "Client numeric address exceeds DNS result capacity");
		dres.dr_Code = 0;
	    } else {
		int dl = dreq.dr_Lookup & DL_MASK;
		int fl = 0;

		if (dl >= DL_HOST && dl <= DL_NOHOST &&
		    memchr(dreq.dr_RevHost, 0, sizeof(dreq.dr_RevHost)) != NULL &&
		    (dl == DL_NOHOST) == (dreq.dr_RevHost[0] == 0)) {
		    /* main knows the result: no lookups */
		    snprintf(hname, sizeof(hname), "%s", dreq.dr_RevHost);
		} else {
		    int r;

		    fl = DL_FRESH;
		    r = GetIPHost((struct sockaddr *)&dreq.dr_RSin, hname,
					sizeof(hname), ipname, sizeof(ipname));
		    if (r == -2)
			fl |= DL_TEMP;
		    if (hname[0] == 0) {
			dl = DL_NOHOST;
		    } else {
			/* Do forward DNS doublecheck */
			r = TestForwardLookup(hname, ipname,
					(struct sockaddr *)&dreq.dr_RSin);
			dl = (r < 0) ? DL_MISMATCH : DL_HOST;
			if (r == -2)
			    fl |= DL_TEMP;
		    }
		}
		/*
		 * Hand the result back, for the cache and AUTHINFO.  Not one
		 * that failed temporarily: AUTHINFO must look up again.
		 */
		dres.dr_CacheGen = dreq.dr_CacheGen;
		if ((fl & DL_TEMP) == 0 && strlen(hname) < sizeof(dres.dr_RevHost)) {
		    dres.dr_Lookup = dl | fl;
		    snprintf(dres.dr_RevHost, sizeof(dres.dr_RevHost), "%s", hname);
		    bcopy(&dreq.dr_RSin, &dres.dr_LookupAddr,
					sizeof(dres.dr_LookupAddr));
		}

		if (hname[0] == 0)
		    StoreDnsHost(&dres, ipname, ipname);
		else if (dl == DL_MISMATCH)
		    dres.dr_DnsMismatch = 1;
		else
		    StoreDnsHost(&dres, hname, ipname);

		/* Test the full hostname against access rules (not dr_Host). */
		if (DebugOpt)
		    printf("call test, DnsTest %s (%s)\n", ipname, hname);
		if (hname[0])
		    DnsTest(&dreq, &dres, hname, NULL, ipname);
		else
		    DnsTest(&dreq, &dres, NULL, NULL, ipname);
	    }
	}
	if (WriteDnsResponse(fd, &dres) < 0) {
	    logit(LOG_ERR, "DNS subprocess response write failed: %s",
		  strerror(errno));
	    break;
	}
	stprintf("dns idle");
    }
    logit(LOG_NOTICE, "DNS process exiting n=%d/%d", n, sizeof(dreq));
}

/*
 * AuthOK() - true if an auth backend answer is a success: the full code 100,
 *	      or "110 <readerdef>".  Anything else ("199 no", "1", "0",
 *	      "100x", "110" without a space) is a failure.
 */
static int
AuthOK(const char *r)
{
    int code = NntpCode(r);

    if (code == 100)
	return(1);
    return(code == 110 && r[3] == ' ');
}

/*
 * Search a file of username:password pairs for a matching username/passord
 *
 * Returns:	NULL	failure
 *		 "100 Sucess"	success
 *
 */
char *
fileAuthenticate(char *user, char *pass, char *conf)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL;
    FILE *fp;
    char buffer[1024];
    char *bptr;
    char *ptr;
    int negate = 0;

    if (*conf == '!') {
	negate = 1;
	conf++;
    }
    if (! ((fp = fopen(conf, "r")))) {
	logit(LOG_ERR, "unable to open auth file %s", conf);
	return(NULL);
    }
    while (fgets(buffer, sizeof(buffer), fp) != NULL) {
	if ((ptr = strrchr(buffer, '\n'))) {
	    *ptr = '\0';
	}
	bptr = buffer;
	ptr = strsep(&bptr, ":");
	if (ptr && ! strcmp(ptr, user)) {
	    if (negate) {
		fclose(fp);
		return(NULL);
	    }
	    ptr = strsep(&bptr, ":");
	    if (ptr && !strcmp(ptr, pass)) {
		ptr = strsep(&bptr, ":");
		if (ptr)
		    snprintf(result, sizeof(result), "110 %s", ptr);
		else
		    strcpy(result, "100 Success");
		r = result;
	    }
	    break;
	}
    }
    /* a list of refused users that was not read to its end names nobody */
    if (negate && ferror(fp)) {
	logit(LOG_ERR, "cannot read auth file %s: %s, login of %s refused",
					conf, strerror(errno), user);
	fclose(fp);
	return(NULL);
    }
    fclose(fp);
    if (r == NULL && negate) {
	strcpy(result, "100 Success");
	r = result;
    }
    return(r);
}

#ifndef REJECT_DB
/*
 * rejectDbUnchecked() - log that there is a reject database, at the place
 * where a build with REJECT_DB looks for it.  This one cannot read it.
 */
static void
rejectDbUnchecked(void)
{
    char path[PATH_MAX];	/* a copy: logit() can use PatExpand()'s buffer */
    struct stat st;

    snprintf(path, sizeof(path), "%s", PatExpand("%s/db/reject.db"));
    if (stat(path, &st) == 0)
	logit(LOG_WARNING, "%s is not checked, as this dreaderd is built without the reject database (./configure option db): the users in it can log in",
	    path);
}
#endif

#ifdef RADIUS_ENABLED
/*
 * RADIUS_PASSMAX - the longest password the RADIUS library sends whole in
 * User-Password: radcli cuts a longer one to AUTH_PASS_LEN (112 octets in
 * Debian 13's radcli, more in others), and RFC 2865 5.2 allows at most 128.
 * A longer AUTHINFO password is refused before it is sent: cut, the
 * password would be accepted whenever its first characters are right.
 */
#if defined(RADIUS_RADCLI) && defined(AUTH_PASS_LEN)
#define RADIUS_PASSMAX	AUTH_PASS_LEN
#else
#define RADIUS_PASSMAX	128
#endif

static int
radiusPassFits(const char *user, const char *pass)
{
    if (strlen(pass) <= RADIUS_PASSMAX)
	return(1);
    logit(LOG_ERR, "radius: the password of %s has more than %d octets, which RADIUS cannot send whole, login refused",
	user, RADIUS_PASSMAX);
    return(0);
}
#endif

#if defined(RADIUS_ENABLED) && defined(RADIUS_RADCLI)

#ifndef RADCLI_DICTIONARY
#define RADCLI_DICTIONARY "/etc/radcli/dictionary"
#endif

/*
 * radiusConfig: a radcli handle for the radius file conf of an authdef.
 * The file is either a BSD radius.conf (libradius, the format on FreeBSD and
 * SmartOS):
 *
 *	auth host[:port] secret [timeout [tries]]
 *	dictionary /path/to/dictionary		(radcli only; the default is
 *						 RADCLI_DICTIONARY)
 *
 * or a radcli radiusclient.conf (a line "authserver ..."), which is read as it is.
 * With several auth lines the servers are tried in order, the timeout and
 * tries are those of the first.  A secret may not contain ':' or ',' here.
 * Returns NULL, after logging why, if the file cannot be used.
 */
static rc_handle *
radiusConfig(const char *conf)
{
    FILE *fi;
    char line[512];
    char servers[512];
    char dict[256];
    char timeout[16];
    char tries[16];
    int native = 0;
    int n = 0;
    rc_handle *rh = NULL;

    if ((fi = fopen(conf, "r")) == NULL) {
	logit(LOG_ERR, "radius: cannot open %s: %s", conf, strerror(errno));
	return(NULL);
    }
    servers[0] = 0;
    snprintf(dict, sizeof(dict), "%s", RADCLI_DICTIONARY);
    timeout[0] = tries[0] = 0;
    while (fgets(line, sizeof(line), fi) != NULL) {
	char *w[6];
	int nw = 0;
	char *p, *save = NULL;

	if ((p = strchr(line, '#')) != NULL)
	    *p = 0;
	for (p = strtok_r(line, " \t\r\n", &save); p && nw < 6;
					p = strtok_r(NULL, " \t\r\n", &save))
	    w[nw++] = p;
	if (nw == 0)
	    continue;
	if (strcmp(w[0], "authserver") == 0) {
	    native = 1;
	    break;
	}
	if (strcmp(w[0], "dictionary") == 0 && nw >= 2) {
	    snprintf(dict, sizeof(dict), "%s", w[1]);
	} else if (strcmp(w[0], "auth") == 0 && nw >= 3) {
	    char *colon = strchr(w[1], ':');
	    int len;

	    if (strpbrk(w[2], ":,") != NULL) {
		logit(LOG_ERR, "radius: %s: a secret with ':' or ',' is not supported with radcli", conf);
		fclose(fi);
		return(NULL);
	    }
	    len = strlen(servers);
	    if (snprintf(servers + len, sizeof(servers) - len, "%s%s%s:%s",
				len ? "," : "", w[1], colon ? "" : ":1812", w[2])
				>= (int)(sizeof(servers) - len)) {
		logit(LOG_ERR, "radius: %s: too many servers", conf);
		fclose(fi);
		return(NULL);
	    }
	    if (n++ == 0) {
		if (nw >= 4)
		    snprintf(timeout, sizeof(timeout), "%s", w[3]);
		if (nw >= 5)
		    snprintf(tries, sizeof(tries), "%s", w[4]);
	    }
	}
    }
    fclose(fi);

    if (native) {
	if ((rh = rc_read_config(conf)) == NULL)
	    logit(LOG_ERR, "radius: rc_read_config(%s) failed", conf);
	else if (rc_read_dictionary(rh, rc_conf_str(rh, "dictionary")) != 0) {
	    logit(LOG_ERR, "radius: cannot read the dictionary %s", rc_conf_str(rh, "dictionary"));
	    rc_destroy(rh);
	    rh = NULL;
	}
	return(rh);
    }
    if (n == 0) {
	logit(LOG_ERR, "radius: %s has no \"auth\" line", conf);
	return(NULL);
    }
    if ((rh = rc_new()) == NULL || rc_config_init(rh) == NULL) {
	logit(LOG_ERR, "radius: cannot create a radcli handle");
	return(NULL);
    }
    if (rc_add_config(rh, "authserver", servers, "diablo", 0) != 0 ||
	(timeout[0] && rc_add_config(rh, "radius_timeout", timeout, "diablo", 0) != 0) ||
	(tries[0] && rc_add_config(rh, "radius_retries", tries, "diablo", 0) != 0) ||
	rc_add_config(rh, "dictionary", dict, "diablo", 0) != 0 ||
	rc_apply_config(rh) != 0) {
	logit(LOG_ERR, "radius: %s: bad configuration", conf);
	rc_destroy(rh);
	return(NULL);
    }
    if (rc_read_dictionary(rh, dict) != 0) {
	logit(LOG_ERR, "radius: cannot read the dictionary %s", dict);
	rc_destroy(rh);
	return(NULL);
    }
    return(rh);
}

/*
 * Send an authenticate request to a radius server (radcli)
 *
 * Returns:	NULL	failure
 *		 "100 Sucess"	success
 *		 "110 readerdef" success, with the Filter-Id as the readerdef
 */
char *
radiusAuthenticate(char *user, char *pass, const char *ipname, int is_proxied, char *conf)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL;
    rc_handle *rh;
    VALUE_PAIR *send = NULL, *received = NULL, *vp;
    char msg[PW_MAX_MSG_SIZE];
    int rval;

    if (!radiusPassFits(user, pass))
	return(NULL);
#ifndef RADIUS_MSGAUTH
    /*
     * ./configure sets it for a radcli that puts a Message-Authenticator in
     * the request and wants one in the reply by itself (1.5.0 or later).
     * This one does neither: no login through it, as INSTALL says.
     */
    logit(LOG_ERR, "radius: this radcli cannot add a Message-Authenticator (1.5.0 or later is needed), RADIUS login refused");
    return(NULL);
#endif
    if ((rh = radiusConfig(conf)) == NULL)
	return(NULL);
    if (rc_avpair_add(rh, &send, PW_USER_NAME, user, -1, 0) == NULL ||
	rc_avpair_add(rh, &send, PW_USER_PASSWORD, pass, -1, 0) == NULL ||
	(ipname[0] && rc_avpair_add(rh, &send, PW_CALLING_STATION_ID, ipname, -1, 0) == NULL) ||
	(is_proxied && rc_avpair_add(rh, &send, PW_CONNECT_INFO, "via_proxy=1", -1, 0) == NULL)) {
	logit(LOG_ERR, "radius: cannot build the request");
	rc_avpair_free(send);
	rc_destroy(rh);
	return(NULL);
    }
    msg[0] = 0;
    rval = rc_auth(rh, 0, send, &received, msg);
    if (rval == OK_RC) {
	char name[64], val[DEFNAMELEN + 1];

	if ((vp = rc_avpair_get(received, PW_FILTER_ID, 0)) != NULL &&
	    rc_avpair_tostr(rh, vp, name, sizeof(name), val, sizeof(val)) != 0) {
	    /* a readerdef was named but cannot be used: refuse, do not fall back to the default */
	    logit(LOG_ERR, "radius: unusable Filter-Id in the reply, login refused");
	} else {
	    if (vp != NULL && val[0])
		snprintf(result, sizeof(result), "110 %s", val);
	    else
		strcpy(result, "100 Success");
	    r = result;
	}
    } else if (rval != REJECT_RC) {
	logit(LOG_ERR, "radius: rc_auth failed (%d): %s%s%s", rval,
				rval == BADRESP_RC ? "bad response" :
				rval == TIMEOUT_RC ? "timeout" : "error",
				msg[0] ? ": " : "", msg);
    }
    rc_avpair_free(send);
    rc_avpair_free(received);
    rc_destroy(rh);
    return(r);
}
#elif defined(RADIUS_ENABLED)

/*
 * Send an authenticate request to a radius server
 *
 * Returns:	NULL	failure
 *		 "100 Sucess"	success
 */
char *
radiusAuthenticate(char *user, char *pass, const char *ipname, int is_proxied, char *conf)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL, *readerdef = NULL;
    struct rad_handle *h;
    int rval, attrtype;
    const void *attrval;
    size_t attrlen;

    if (!radiusPassFits(user, pass))
	return(NULL);
    if (! ((h = rad_open()))) {
	logit(LOG_ERR, "unable to rad_auth_open");
	return(NULL);
    }
    if (rad_config(h, conf) < 0) {
	logit(LOG_ERR, "rad_config(%s) failed: %s", conf, rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (rad_create_request(h, RAD_ACCESS_REQUEST) < 0) {
	logit(LOG_ERR, "rad_create_request failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
#ifdef RADIUS_MSGAUTH
    /*
     * Message-Authenticator in every request, and required in the reply
     * (Blast-RADIUS, CVE-2024-3596).  libradius checks one that is there
     * but accepts a reply without it.  A libradius built without OpenSSL
     * cannot add it: then no login goes through RADIUS.
     */
    if (rad_put_message_authentic(h) < 0) {
	logit(LOG_ERR, "radius: cannot add a Message-Authenticator (libradius without OpenSSL?): %s",
	    rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
#else
    /*
     * This libradius (the old pkgsrc one of SmartOS) cannot add one, so
     * its replies could be forged: no login through it.
     */
    logit(LOG_ERR, "radius: this libradius cannot add a Message-Authenticator, RADIUS login refused");
    rad_close(h);
    return(NULL);
#endif
    if (rad_put_string(h, RAD_USER_NAME, user) < 0) {
	logit(LOG_ERR, "rad_put_string(RAD_USER_NAME) failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (rad_put_string(h, RAD_USER_PASSWORD, pass) < 0) {
	logit(LOG_ERR, "rad_put_string(RAD_USER_PASSWORD) failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (ipname[0] && rad_put_string(h, RAD_CALLING_STATION_ID, ipname) < 0) {
	logit(LOG_ERR, "rad_put_string(RAD_CALLING_STATION_ID) failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (is_proxied && rad_put_string(h, RAD_CONNECT_INFO, "via_proxy=1") < 0) {
	logit(LOG_ERR, "rad_put_string(RAD_CONNECT_INFO) failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (((rval = rad_send_request(h))) < 0) {
	logit(LOG_ERR, "rad_send_request failed: %s", rad_strerror(h));
	rad_close(h);
	return(NULL);
    }
    if (rval == RAD_ACCESS_ACCEPT) {
	int msgauth = 0;

        while ((attrtype = rad_get_attr(h, &attrval, &attrlen)) > 0) {
           if (attrtype == RAD_FILTER_ID) {
               free(readerdef);
               readerdef = rad_cvt_string(attrval, attrlen);
#ifdef RADIUS_MSGAUTH
           } else if (attrtype == RAD_MESSAGE_AUTHENTIC) {
               msgauth = 1;
#endif
           }
        }
        if (! msgauth) {
           /* libradius verified it if it was there; it must be there */
           logit(LOG_ERR, "radius: Access-Accept without Message-Authenticator, login refused");
           r = NULL;
        } else {
           if (readerdef)
               snprintf(result, sizeof(result), "110 %s", readerdef);
           else
               strcpy(result, "100 Success");
           r = result;
        }
        free(readerdef);
    } else
       r = NULL;

    rad_close(h);
    return(r);
}
#endif

#ifdef CDB_ENABLED

/*
 * Search a CDB database for a matching username/passord
 *
 * Returns:	NULL	failure
 *		 "100 Sucess"	success
 *
 */
char *
cdbAuthenticate(char *user, char *pass, char *conf)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL;
    unsigned int pwlen = 0;
    int fd;
    int negate = 0;
    int found;

    if (*conf == '!') {
	negate = 1;
	conf++;
    }
    fd = open(conf, O_RDONLY);
    if (fd < 0) {
	logit(LOG_ERR, "unable to open auth cdb %s", conf);
	return(NULL);
    }
    found = cdb_seek(fd, user, strlen(user), &pwlen);
    /* -1 is a read error, not "not in the list of refused users" */
    if (found < 0 && negate && !emptyFile(conf)) {
	logit(LOG_ERR, "cannot read auth cdb %s: %s, login of %s refused",
					conf, strerror(errno), user);
	close(fd);
	return(NULL);
    }
    if (found > 0) {
	if (negate) {
	    close(fd);
	    return(NULL);
	}
	/*
	 * A stored password longer than any AUTHINFO password (AUTHLEN - 1)
	 * matches none: it was cut to the buffer before, and its first
	 * characters were then taken as the password.
	 */
	if (pwlen > 0 && pwlen < AUTHLEN) {
	    char pw[AUTHLEN];
	    if (read(fd, pw, pwlen) == pwlen) {
		pw[pwlen] = 0;
		if (!strcmp(pw, pass)) {
		    strcpy(result, "100 Success");
		    r = result;
		}
	    }
	}
    }
    close(fd);
    if (r == NULL && negate) {
	strcpy(result, "100 Success");
	r = result;
    }
    return(r);
}

#endif /* CDB_ENABLED */

#ifdef DB_ENABLED

/*
 * Search a DB database for a matching username/passord
 *
 * Returns:	NULL	failure
 *		"100 Sucess"	success
 *
 */
char *
dbAuthenticate(char *user, char *pass, char *conf)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL;
    DB *db = NULL;
    DBT key;
    DBT data;
    int negate = 0;
    int dbtype = DB_BTREE;
    int found;

    if (*conf == '!') {
	negate = 1;
	conf++;
    }
    if (strncmp(conf, "hash_", 5) == 0) {
	dbtype = DB_HASH;
	conf += 5;
    } else if (strncmp(conf, "btree_", 6) == 0) {
	dbtype = DB_BTREE;
	conf += 6;
    } else if (strncmp(conf, "recno_", 6) == 0) {
	dbtype = DB_RECNO;
	conf += 6;
    }
    db = dbopen(conf, O_RDONLY, 0, dbtype, NULL);
    if (db == NULL) {
	logit(LOG_ERR, "unable to open auth db %s (%s)", conf, strerror(errno));
	return(NULL);
    }
    key.data = user;
    key.size = strlen(user);
    found = db->get(db, &key, &data, 0);
    /* -1 is a read error, not "not in the list of refused users" (1) */
    if (found < 0 && negate) {
	logit(LOG_ERR, "cannot read auth db %s: %s, login of %s refused",
					conf, strerror(errno), user);
	db->close(db);
	return(NULL);
    }
    if (found == 0) {
	char *p = data.data;
	int i = 0;

	if (negate) {
	    db->close(db);
	    return(NULL);
	}
	if (*pass) {
	    size_t pl = strlen(pass);

	    /* the value is not necessarily NUL-terminated: stay inside data.size */
	    if (pl > data.size || memcmp(pass, p, pl) != 0 ||
		(pl < data.size && p[pl] != 0)) {
		db->close(db);
		return(NULL);
	    }
	    while (i < data.size && *p) {
		p++;
		i++;
	    }
	    if (i < data.size && !*p)
		p++;
	    i++;
	    i = data.size - i;
	} else {
	    i = data.size;
	}
	if (i > 0 && *p) {
	    if (i > sizeof(result) - 5)
		i = sizeof(result) - 5;
	    /* the text may not end in a NUL either: at most the i bytes that are left */
	    snprintf(result, i + 5, "110 %.*s", i, p);
	} else {
	    strcpy(result, "100 Success");
	}
	r = result;
    } else if (negate) {
	strcpy(result, "100 Success");
	r = result;
    }
    db->close(db);
    return(r);
}

#endif /* DB_ENABLED */

#ifdef		NETREMOTE_ENABLED

/*
 * Send an authenticate request to a NetRemote server
 *
 * This is Yet Another Famous Joe Greco Simple Stupid Protocol
 *
 * My intended use was, due to a large number of reader machines that
 * maintained strong firewalls, to be able to centralize authentication
 * operations on a core set of servers so that maintenance would be
 * easier.
 *
 * Protocol is simple.  Server starts by sending the time as a 12-digit
 * integer.  Client responds with a packet length as a 12-digit integer,
 * and a DES-encrypted packet containing a random number, the server-sent 
 * time, the encryption password, username being auth'd, and password 
 * being auth'd.  The server then returns a line for status: "1" or
 * "100 Success" (accepted), "110 readerdef" (accepted, with a readerdef);
 * anything else, "0" included, is a refusal.
 *
 * Returns:	NULL	failure
 *		 "100 Sucess"	success
 */

/* really needs to be a multiple of 8 for DES encrypt */
#define NETREMOTE_DATASIZE	1432

/* read exactly siz bytes; less on EOF, an error or the deadline */
static int
nrRead(int fd, char *buf, int siz, double deadline)
{
    int chrs = 0;

    while (siz > 0) {
	int n;

	if (AuthWait(fd, POLLIN, deadline) <= 0)
	    break;
	n = read(fd, buf, siz);
	if (n < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK))
	    continue;
	if (n <= 0)
	    break;
	chrs += n;
	siz -= n;
	buf += n;
    }
    return(chrs);
}

static int
nrWrite(int fd, const char *buf, int siz, double deadline)
{
    while (siz > 0) {
	int n;

	if (AuthWait(fd, POLLOUT, deadline) <= 0)
	    return(-1);
	n = write(fd, buf, siz);
	if (n < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK))
	    continue;
	if (n <= 0)
	    return(-1);
	siz -= n;
	buf += n;
    }
    return(0);
}

/*
 * netRemoteConnect() - a non-blocking connect to confhn (an IPv4 address
 * or a name; each of its IPv4 addresses is tried) within the deadline.
 * The name lookup has no timeout of its own; for a login AuthCall()'s
 * alarm bounds it.
 */
static int
netRemoteConnect(const char *confhn, int port, double deadline)
{
    struct addrinfo hints;
    struct addrinfo *res = NULL;
    struct addrinfo *ai;
    int fd = -1;
    int e;

    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET;
    hints.ai_socktype = SOCK_STREAM;
    if ((e = getaddrinfo(confhn, NULL, &hints, &res)) != 0) {
	logit(LOG_ERR, "NetRemote lookup: %s: %s", confhn, gai_strerror(e));
	return(-1);
    }
    for (ai = res; ai != NULL; ai = ai->ai_next) {
	struct sockaddr_in sin;
	int err;

	memcpy(&sin, ai->ai_addr, sizeof(sin));
	sin.sin_port = htons(port);
	if ((fd = socket(AF_INET, SOCK_STREAM, 0)) < 0) {
	    logit(LOG_ERR, "NetRemote socket create: %m");
	    break;
	}
	fcntl(fd, F_SETFL, O_NONBLOCK);
	if (connect(fd, (struct sockaddr *)&sin, sizeof(sin)) == 0)
	    break;
	err = errno;
	if (err == EINPROGRESS) {
	    socklen_t len = sizeof(err);
	    int w = AuthWait(fd, POLLOUT, deadline);

	    if (w > 0 && getsockopt(fd, SOL_SOCKET, SO_ERROR, &err, &len) == 0 &&
			err == 0)
		break;
	    if (w == 0)
		err = ETIMEDOUT;
	}
	close(fd);
	fd = -1;
	logit(LOG_ERR, "NetRemote socket connect: %s(%s:%d): %s", confhn,
		inet_ntoa(sin.sin_addr), port, strerror(err));
	if (AuthTimedOut)
	    break;
    }
    freeaddrinfo(res);
    return(fd);
}

/*
 * This needs a rework.
 *
 * Since we do not record what authenticator gave us access, or
 * the parameters to it, this really stinks.
 *
 * Ideally the whole dns module should be retrofitted a bit to
 * allow future callbacks...
 */

void
netRemoteAccounting(DnsReq *dreq)
{
    const char *conf;
    DnsRes adres;
    int fd = -1, port = 8998;
    char buffer[NETREMOTE_DATASIZE], output[NETREMOTE_DATASIZE], *ptr, *optr;
    char confpw[1024], confhn[1024], *colon;
    long theirtime;
    des_cblock key;
    des_key_schedule sched;
    double deadline;

    /*
     * The session goes to the netremote server of the authdef the user
     * logged in through (via its readerdef), as the login did; without
     * one nothing is sent.  Before, every session of a password login
     * went to a placeholder, "Password@accounting.server:8998" (D-173).
     */
    bzero(&adres, sizeof(adres));
    dreq->dr_ReaderName[sizeof(dreq->dr_ReaderName) - 1] = 0;
    SetAuthDetails(&adres, dreq->dr_ReaderName);
    /*
     * SetAuthDetails() takes another readerdef for a name it does not
     * find: the first one for an empty name, an empty one for a readerdef
     * that a reload renamed or removed during the session.  That one's
     * netremote is not this session's.
     */
    if (dreq->dr_ReaderName[0] == 0 || adres.dr_ReaderDef == NULL ||
	    strcmp(adres.dr_ReaderDef->rd_Name, dreq->dr_ReaderName) != 0)
	return;
    if (adres.dr_AuthDef == NULL || adres.dr_AuthDef->au_NetRemote[0] == 0)
	return;
    conf = adres.dr_AuthDef->au_NetRemote;

    snprintf(confpw, sizeof(confpw), "%s", conf);
    if ((ptr = strchr(confpw, '@'))) {
	*ptr = '\0';
	snprintf(confhn, sizeof(confhn), "%s", ptr + 1);
    } else {
	snprintf(confpw, sizeof(confpw), "%s", "none");
	snprintf(confhn, sizeof(confhn), "%s", conf);
    }
    if ((colon = strrchr(confhn, ':'))) {
	int bad = 0;

	*colon = '\0';
	ptr = colon + 1;
	if (! *ptr) {
	    bad++;
	}
	while (*ptr) {
	    if (! isdigit((unsigned char)*ptr)) {
		bad++;
	    }
	    ptr++;
	}
	if (! bad) {
	    port = atoi(colon + 1);
	} else {
	    logit(LOG_ERR, "Invalid NetRemote port %s", colon + 1);
	}
    }

    /* attach to remote server(s), within readerauthtimeout too */
    deadline = (DOpts.ReaderAuthTimeout > 0) ?
		AuthNow() + DOpts.ReaderAuthTimeout * 1000.0 : 0;
    if ((fd = netRemoteConnect(confhn, port, deadline)) < 0)
	return;

    /* Read the server's idea of time.  12 byte int plus \n */
    if (nrRead(fd, buffer, 13, deadline) != 13) {
        close(fd);
	return;
    }

    theirtime = atol(buffer);

    des_string_to_key(confpw, &key);
    des_set_key(&key, sched);

    bzero(buffer, sizeof(buffer));
    snprintf(buffer, sizeof(buffer), "%ld\n%ld\n%s\n%c\n%s\n%.0f\n%d\n%d\n%.0f\n%d\n%d\n%.0f\n%.0f\n%.0f\n%.0f\n%.0f\n%.0f\n%.0f\n%d\n%s\n%s\n", random(), theirtime, confpw, '2',
	dreq->dr_AuthUser,
	dreq->dr_ByteCount,
	dreq->dr_GrpCount,
	dreq->dr_ArtCount,
	dreq->dr_PostBytes,
	dreq->dr_PostCount,
	dreq->dr_PostFailCount,
	dreq->dr_ByteCountArticle,
	dreq->dr_ByteCountHead,
	dreq->dr_ByteCountBody,
	dreq->dr_ByteCountList,
	dreq->dr_ByteCountXover,
	dreq->dr_ByteCountXhdr,
	dreq->dr_ByteCountOther,
	(int)dreq->dr_SessionLength,
	NetAddrToSt(0, (struct sockaddr *)&dreq->dr_LSin, 1, 0, 1),
	NetAddrToSt(0, (struct sockaddr *)&dreq->dr_RSin, 1, 0, 1));
    ptr = buffer;
    optr = output;
    while (ptr < buffer + sizeof(buffer)) {
	des_ecb_encrypt((des_cblock *)ptr,(des_cblock *)optr, sched, 1);
	bzero(ptr, 8);
	ptr += 8;
	optr += 8;
    }

    /* Send the encrypted request, prefixed by size of packet */
    snprintf(buffer, sizeof(buffer), "%012d\n", (int)sizeof(output));
    if (nrWrite(fd, buffer, strlen(buffer), deadline) == 0)
	nrWrite(fd, output, sizeof(output), deadline);

    /* No response to read */
    close(fd);

    return;
}

char *
netRemoteAuthenticate(char *user, char *pass, char *conf, char *localip, char *remoteip)
{
    static char result[DEFNAMELEN + 16];
    char *r = NULL;
    int fd = -1, port = 8998;
    int n;
    char buffer[NETREMOTE_DATASIZE], output[NETREMOTE_DATASIZE], *ptr, *optr;
    char confpw[1024], confhn[1024], *colon;
    long theirtime;
    des_cblock key;
    des_key_schedule sched;
    double deadline;

    snprintf(confpw, sizeof(confpw), "%s", conf);
    if ((ptr = strchr(confpw, '@'))) {
	*ptr = '\0';
	snprintf(confhn, sizeof(confhn), "%s", ptr + 1);
    } else {
	snprintf(confpw, sizeof(confpw), "%s", "none");
	snprintf(confhn, sizeof(confhn), "%s", conf);
    }
    if ((colon = strrchr(confhn, ':'))) {
	int bad = 0;

	*colon = '\0';
	ptr = colon + 1;
	if (! *ptr) {
	    bad++;
	}
	while (*ptr) {
	    if (! isdigit((unsigned char)*ptr)) {
		bad++;
	    }
	    ptr++;
	}
	if (! bad) {
	    port = atoi(colon + 1);
	} else {
	    logit(LOG_ERR, "Invalid NetRemote port %s", colon + 1);
	}
    }

    /* attach to remote server(s), within AuthCall()'s deadline */
    deadline = AuthEnd;
    if ((fd = netRemoteConnect(confhn, port, deadline)) < 0)
	return(NULL);

    /* Read the server's idea of time.  12 byte int plus \n */
    if (nrRead(fd, buffer, 13, deadline) != 13) {
        close(fd);
	return(NULL);
    }

    theirtime = atol(buffer);

    des_string_to_key(confpw, &key);
    des_set_key(&key, sched);

    bzero(buffer, sizeof(buffer));
    snprintf(buffer, sizeof(buffer), "%ld\n%ld\n%s\n%c\n%s\n%s\n%s\n%s\n", random(), theirtime, confpw, '1', user, pass, localip, remoteip);
    ptr = buffer;
    optr = output;
    while (ptr < buffer + sizeof(buffer)) {
	des_ecb_encrypt((des_cblock *)ptr,(des_cblock *)optr, sched, 1);
	bzero(ptr, 8);
	ptr += 8;
	optr += 8;
    }

    /* Send the encrypted request, prefixed by size of packet */
    snprintf(buffer, sizeof(buffer), "%012d\n", (int)sizeof(output));
    if (nrWrite(fd, buffer, strlen(buffer), deadline) < 0 ||
		nrWrite(fd, output, sizeof(output), deadline) < 0) {
	close(fd);
	return(NULL);
    }

    /*
     * Read the server's response, one line ("1", "100 Success" or
     * "110 readerdef" and a newline), up to its newline or the end of the
     * connection: a read can return part of it.
     */
    n = 0;
    while (n < (int)sizeof(buffer) - 1 && memchr(buffer, '\n', n) == NULL &&
				AuthWait(fd, POLLIN, deadline) > 0) {
	int k = read(fd, buffer + n, sizeof(buffer) - 1 - n);

	if (k > 0)
	    n += k;
	else if (k == 0)
	    break;		/* the end of the connection */
	else if (errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK)
	    break;
    }
    close(fd);
    if (n < 1)
	return(NULL);
    buffer[n] = 0;

    /*
     * The line ends at its LF (or at the end of the data); one CR right
     * before it belongs to the line end.  A CR anywhere else is part of
     * the answer, so "100<CR>junk" is not "100".
     */
    if ((ptr = strchr(buffer, '\n')) != NULL)
	*ptr = 0;
    n = strlen(buffer);
    if (n > 0 && buffer[n - 1] == '\r')
	buffer[--n] = 0;

    if (strcmp(buffer, "1") == 0) {
	/* the one-digit answer: 1 is a success */
	strcpy(result, "100 Success");
	r = result;
    } else {
	/* else it must be "100 Success" or "110 readerdef" */
	snprintf(result, sizeof(result), "%s", buffer);
	r = AuthOK(result) ? result : NULL;
    }
    return(r);
}
#endif

#ifdef PERL_ENABLED

/*
 * A perl built with threads or multiplicity (the usual case today) wants
 * the interpreter in a variable of this name.
 */
static PerlInterpreter *my_perl = NULL;

EXTERN_C void xs_init (pTHX);
EXTERN_C void boot_DynaLoader (pTHX_ CV* cv);

EXTERN_C void xs_init(pTHX)
{
    char *file = __FILE__;
    dXSUB_SYS;

    /* DynaLoader is a special case */
    newXS("DynaLoader::boot_DynaLoader", boot_DynaLoader, file);
}
char *call_checkuser(char *auth_args[], const char *conf)
{
    static char buff[DEFNAMELEN + 16];

    dSP;
    SV *sv;
    char *str;
    STRLEN len;
    char *result = NULL;

    ENTER;
    SAVETMPS;

    /*
     * G_EVAL traps a runtime die in checkuser: without it the die longjmps
     * with no JMPENV to catch it and perl exit()s the whole worker.  With
     * G_SCALAR|G_EVAL the call leaves exactly one value on the stack (the
     * result, or undef on a die) and sets ERRSV ($@).
     */
    call_argv("checkuser", G_SCALAR | G_EVAL, auth_args);

    SPAGAIN;

    if (SvTRUE(ERRSV)) {
	char *emsg = SvPV_nolen(ERRSV);

	/* checkuser died: refuse this login but keep serving the next one */
	logit(LOG_ERR, "PERL: checkuser died in \"%s\": %s", conf,
	      emsg ? emsg : "(unknown error)");
	(void)POPs;			/* drop the undef G_SCALAR left on the stack */
	result = NULL;
    } else {
	sv = POPs;
	if (SvTRUE(sv) && (str = SvPV(sv, len)) && len < DEFNAMELEN + 16)
	    result = strcpy(buff, str);
    }

    PUTBACK;				/* resync the stack after the POP */
    FREETMPS;
    LEAVE;
    return result;
}

/*
 * One embedded interpreter for every distinct "perl <script> [arguments]" of an authdef,
 * made on its first use in this worker and kept: the script is read once, and the
 * arguments (for example -f /news/htpasswd) become its @ARGV.  A perl without
 * MULTIPLICITY can have one interpreter only.
 */
#define PERL_MAXINTERP	16
static struct PerlInterp {
    char		conf[256];
    PerlInterpreter	*interp;
    int			failed;
} PerlTab[PERL_MAXINTERP];
static int PerlTabN = 0;

/*
 * perlWords: split conf at white space into argv, "double quotes" keep spaces in a word.
 * The words are copies that stay: perl keeps pointers to its arguments.
 */
static int
perlWords(const char *conf, char **argv, int max)
{
    int n = 0;
    const char *p = conf;

    while (n < max - 1) {
	char buf[256];
	int len = 0, quoted = 0;

	while (*p == ' ' || *p == '\t')
	    ++p;
	if (*p == 0)
	    break;
	while (*p && len < (int)sizeof(buf) - 1 && (quoted || (*p != ' ' && *p != '\t'))) {
	    if (*p == '"')
		quoted = !quoted;
	    else
		buf[len++] = *p;
	    ++p;
	}
	buf[len] = 0;
	if ((argv[n] = strdup(buf)) == NULL)
	    break;
	++n;
    }
    argv[n] = NULL;
    return n;
}

/*
 * PERL_SYS_INIT3() once per process, before the first perl_alloc(), as
 * perlembed requires.  Linux and FreeBSD perl worked without it; the
 * threaded pkgsrc perl on NetBSD fails perl_parse() for every script
 * (D-179).  It may keep the pointers, so they stay valid.
 */
static void
perlSysInit(void)
{
    static int done = 0;
    static int ac = 1;
    static char *avbuf[] = { "dreaderd", NULL };
    static char **av = avbuf;
    static char **env;
    extern char **environ;

    if (done)
	return;
    done = 1;
    env = environ;
    PERL_SYS_INIT3(&ac, &av, &env);
}

char *PerlAuthenticate(char *user, char *pass, char *conf)
{
    char *auth_args[] = { user, pass, NULL };
    char *result;
    char *reslog;
    struct PerlInterp *pi = NULL;
    int i;

    for (i = 0; i < PerlTabN; ++i) {
	if (strcmp(PerlTab[i].conf, conf) == 0) {
	    pi = &PerlTab[i];
	    break;
	}
    }
    if (pi == NULL) {
	char *argv[PERL_MAXINTERP + 2];
	int argc;
	int exitstatus;

	if (PerlTabN >= PERL_MAXINTERP) {
	    logit(LOG_ERR, "PERL: more than %d different perl authdefs", PERL_MAXINTERP);
	    return(NULL);
	}
#ifndef MULTIPLICITY
	if (PerlTabN > 0) {
	    logit(LOG_ERR, "PERL: this perl can run one script only, not \"%s\" as well", conf);
	    return(NULL);
	}
#endif
	pi = &PerlTab[PerlTabN++];
	snprintf(pi->conf, sizeof(pi->conf), "%s", conf);
	pi->failed = 1;
	argv[0] = "";
	argc = 1 + perlWords(conf, argv + 1, PERL_MAXINTERP);
	if (argc < 2) {
	    logit(LOG_ERR, "PERL: no script in \"%s\"", conf);
	    return(NULL);
	}
	perlSysInit();
	if ((my_perl = perl_alloc()) == NULL) {
	    logit(LOG_ERR, "PERL: perl_alloc: no memory");
	    return(NULL);
	}
	PERL_SET_CONTEXT(my_perl);
	PL_perl_destruct_level = 0;
	perl_construct(my_perl);
	exitstatus = perl_parse(my_perl, xs_init, argc, argv, NULL);
	if (!exitstatus)
	    exitstatus = perl_run(my_perl);
	if (exitstatus) {
	    logit(LOG_ERR, "PERL: cannot load \"%s\" (perl_parse or perl_run failed)", conf);
	    perl_destruct(my_perl);
	    perl_free(my_perl);
	    my_perl = NULL;
	    return(NULL);
	}
	pi->interp = my_perl;
	pi->failed = 0;
    }
    if (pi->failed)
	return(NULL);
    my_perl = pi->interp;
    PERL_SET_CONTEXT(my_perl);
    reslog = result = call_checkuser(auth_args, conf);
    if (reslog == NULL) 
	reslog = "FAILED";
    logit(LOG_INFO, "PERL auth request for %s: %s\n", user, reslog);
    return result;
}

#endif	/* PERL_ENABLED */

#ifdef PAM_ENABLED
static char *PAM_user;
static char *PAM_password;
static int PAM_error = 0;

/*
 * The messages of a conversation: Linux-PAM and OpenPAM pass a vector of
 * num_msg pointers, Solaris/illumos PAM a pointer to one array of num_msg
 * messages.  The two agree for a single message only.
 */
#ifdef __sun
#define PAM_MSG(msg, i)	(&(*(msg))[(i)])
#else
#define PAM_MSG(msg, i)	((msg)[(i)])
#endif

static int PAM_conv(int num_msg, const struct pam_message **msg, struct pam_response **resp, void *appdata)
{
    int count;
    int bad = 0;
    struct pam_response *reply;

    /*
     * One answer for each message, at the index of its message: PAM reads
     * (and frees) num_msg of them, also for a message that needs no answer.
     */
    if (num_msg <= 0)
	return PAM_CONV_ERR;
    reply = (struct pam_response *)calloc(num_msg, sizeof(struct pam_response));
    if (reply == NULL)
	return PAM_BUF_ERR;

    for (count = 0; count < num_msg && !bad; count++) {
	const char *answer = NULL;

	switch (PAM_MSG(msg, count)->msg_style) {
	    case PAM_PROMPT_ECHO_ON:
		answer = PAM_user;
		break;
	    case PAM_PROMPT_ECHO_OFF:
		answer = PAM_password;
		break;
	    case PAM_TEXT_INFO:
		break;
	    case PAM_ERROR_MSG:
		default:
		PAM_error = 1;
		bad = 1;
		break;
	}
	reply[count].resp_retcode = PAM_SUCCESS;
	if (answer != NULL && (reply[count].resp = strdup(answer)) == NULL)
	    bad = 1;
    }
    if (bad) {
	for (count = 0; count < num_msg; count++)
	    free(reply[count].resp);
	free(reply);
	return PAM_CONV_ERR;
    }
    *resp = reply;
    return PAM_SUCCESS;
}

static struct pam_conv conv = {
    PAM_conv, NULL
};

/*
 * PamAuthenticate() - user/pass through the PAM service conf (the authdef's
 * pam option), for the client at rhost (its address).  A login needs both
 * the auth phase (pam_authenticate) and the account phase (pam_acct_mgmt):
 * a right password is not enough for an account that PAM refuses (expired,
 * disabled, denied by pam_access or pam_time).  PAM_NEW_AUTHTOK_REQD (the
 * password has expired) refuses the login too: an NNTP client cannot
 * change its password.
 */
char *PamAuthenticate(char *user, char *pass, char *conf, const char *rhost)
{
    static char result[DEFNAMELEN + 16];
    pam_handle_t *pamh = NULL;
    int retval;
    char *r = NULL;
    
    PAM_user = user;
    PAM_password = pass;

    retval = pam_start(conf, PAM_user, &conv, &pamh);

    /* the client's address, for pam_access and the PAM modules' logs */
    if (retval == PAM_SUCCESS && rhost != NULL && *rhost) {
	retval = pam_set_item(pamh, PAM_RHOST, rhost);
	if (retval != PAM_SUCCESS)
	    logit(LOG_ERR, "PAM: cannot set PAM_RHOST for %s from %s: %s, login refused",
		    user, rhost, pam_strerror(pamh, retval));
    }

    if (retval == PAM_SUCCESS)
	retval = pam_authenticate(pamh, 0);

    if (retval == PAM_SUCCESS) {
	retval = pam_acct_mgmt(pamh, 0);
	if (retval != PAM_SUCCESS)
	    logit(LOG_NOTICE, "PAM account check for %s from %s: %s, login refused",
		    user, rhost ? rhost : "?", pam_strerror(pamh, retval));
    }

    if (retval == PAM_SUCCESS) {
	strcpy(result, "100 Success");
	r = result;
    }

    if (pam_end(pamh, retval) != PAM_SUCCESS) {
	pamh = NULL;
	logit(LOG_CRIT, "Unable to release PAM authentication\n");
    }

    return(r);
}
#endif /* PAM_ENABLE */

/* set when an accessfile is opened: readAccessLine() begins with a new line */
static int AccessFileOpened = 0;

/*
 * DnsTest() - test access file entry against host.
 *
 *	fqdn	reverse lookup of name, if known, or NULL
 *	ary	aliases, if known, or NULL
 *	ipname	name of host as dotted quad
 */

void DnsTest(DnsReq *dreq, DnsRes *dres, char *fqdn, char **ary, const char *ipname)
{
    int AuthNeeded;
    int MatchedAuthNeeded = 0;
    int Authenticated = 0;
    int MatchedAuthenticated = 0;
    int MatchType;
    const char *Denied;			/* DnsDenies() of the line looked at */
    const char *MatchedDenied = NULL;	/* the same of matchedalp */
    char *AuthReader;			/* a backend's answer for the line */
    char MatchedReader[DEFNAMELEN] = "";	/* readerdef of matchedalp */
    /* 1: a backend named MatchedReader; -1: with a name too long for it */
    int MatchedByBackend = 0;
    int MatchedIgnoreAuth = 0;		/* ignoreauthinfo of matchedalp */
    char MatchedUser[sizeof(dres->dr_AuthUser)] = "";	/* user for matchedalp */
    Vserver *vsp = NULL;
    AccessDef *alp;
    AccessDef *matchedalp = NULL;
    AccessDef accessdef;
    AccessDef matchedaccessdef;
    int acount;
    int DoneIdent = 0;
    int accessok;
    int accessfile;
    int firstmatch;
    FILE *af = NULL;
    char afname[PATH_MAX];	/* accessfile, once it is set below */
    char *realm = NULL;

    /* This got trashed, so reset it */
    if (*dreq->dr_AuthUser) {
	dres->dr_ResultFlags = DR_REQUIRE_DNS;
	strcpy(dres->dr_AuthUser, dreq->dr_AuthUser);
	strcpy(dres->dr_AuthPass, dreq->dr_AuthPass);
#ifndef REJECT_DB
	if (*dreq->dr_AuthPass)
	    rejectDbUnchecked();	/* once for each login */
#endif
    }

    char *lsin = NetAddrToSt(0, (struct sockaddr *)&dreq->dr_LSin, 1, 0, 0);

    for (vsp = accessmap.VServerList, acount = 0;
		acount < accessmap.VServerCount; acount++, vsp++) {
	int ac, match = 0;
	for (ac = 0; ac < MAXVSINTERFACE && vsp->vs_Interface[ac][0]; ac++) {
	    if (CidrMatch(vsp->vs_Interface[ac], lsin)) {
		match = 1;
		break;
	    }
	}
	if (match) {
	    strcpy(dres->dr_VServer, vsp->vs_Name);
	    dres->dr_VServerDef = vsp;
            break;
	}
    }

    accessok = 1;
    accessfile = 0;

    /*
     * Not sure if this is still needed as we only ever call DnsTest()
     * from DnsTask(), which hopefully sets this up correctly.
     */
    if (!ipname)
	if (fqdn && IsIpAddr(fqdn))
	    ipname = fqdn;

    /*
     * For logging purposes, put something here
     */
    StoreDnsHost(dres, ipname, ipname);

    /*
     * If we have specified a separate access file for a vserver,
     * then load it into memory for scanning.
     */
    if (*dres->dr_VServer && *dres->dr_VServerDef->vs_AccessFile) {
	accessfile = 1;
	strcpy(accessdef.ad_Reader, "DEFAULT");
	/*
	 * A copy for the messages: logit() can use the buffer of
	 * PatLibExpand() itself, for the name of the log file.
	 */
	snprintf(afname, sizeof(afname), "%s",
		PatLibExpand(dres->dr_VServerDef->vs_AccessFile));
	if (DebugOpt)
	    printf("Using accessfile: %s\n", afname);
	if ((af = fopen(afname, "r")) == NULL) {
	    logit(LOG_CRIT, "Unable to open %s", afname);
	    accessok = 0;
	}
	AccessFileOpened = 1;
    }

    /*
     * Go through interations of the access list or read a vserver
     * access file and look for matches. Last match wins.
     *
     * We use the following logic for a match:
     *  - if no match -> fail
     *  - if last match with no auth required -> pass
     *  - if last match with auth required (and no auth details) and no
     *		previous match -> pass (requires auth to do things)
     *  - if last match with auth required (and no auth details) and prev
     *		match -> pass with prev match
     *  - if last match with auth required (with matching auth details) -> pass
     *  - if last match is a readerdef that refuses the client for its DNS
     *		entries (denynodns, denymismatcheddns) -> fail
     *  - if no auth required and no read,post,feed or status -> fail
     */

    alp = accessmap.AccessList;
    matchedalp = NULL;
    acount = 0;
    firstmatch = 1;

    while (accessok) {

	stprintf("dns auth search %s", ipname);

	if (accessfile == 1) {
	    int r = readAccessLine(af, afname, &accessdef);

	    /*
	     * Another line than access or a read error (logged) is not the
	     * end of the file: the last match wins, so the lines read so far
	     * must not decide without the rest, which may restrict this
	     * client.
	     */
	    if (r < 0) {
		logit(LOG_ERR, "%s: not read to its end, client %s refused",
			afname, ipname);
		fclose(af);
		dres->dr_Code = 0;
		return;
	    }
	    if (r == 0)
		break;
	    alp = &accessdef;
	} else if (accessfile == 2) {
	    if (acount++ > 1)
		break;
	} else {
	    if (!firstmatch)
		alp++;
	    firstmatch = 0;
	    if (acount++ >= accessmap.AccessCount || alp == NULL)
		break;
	}

	/*
	 * First we test the hostname or IP.
	 */

	MatchType = 0;
	/* db:/path is no address, also when the path has only the characters of one */
	if (strncmp(alp->ad_Pattern, "db:/", 4) != 0 && IsIpAddr(alp->ad_Pattern)) {
	    if (!ipname || !*ipname)
		continue;
	    if (strchr(alp->ad_Pattern, '*') ||
				strchr(alp->ad_Pattern, '?')) {
		/* Wildmatch */
		if (WildCaseCmp(alp->ad_Pattern, ipname) != 0)
		    continue;
	    } else if (strchr(alp->ad_Pattern, '/')) {
		/* CIDR notation */
		if (!CidrMatch(alp->ad_Pattern, ipname))
		    continue;
	    } else {
		    /* Default - exact match */
		if (strcasecmp(ipname, alp->ad_Pattern) != 0)
		    continue;
	    }
	    StoreDnsHost(dres, ipname, ipname);
	    MatchType = 1;
	} else if (strncmp(alp->ad_Pattern, "db:", 3) == 0) {
	/*
	 * If we have specified a DB for IP address lookup, then do
	 * the lookup.
	 */
#ifdef DB_ENABLED
	    char *conf = alp->ad_Pattern + 3;
	    char *res;
	    if (DebugOpt)
		printf("Using accessdb: %s\n", conf);
	    res = dbAuthenticate((char *)ipname, "", conf);
	    if (DebugOpt)
		printf("accessdb result: %s\n", res ? res : "(NULL)");
	    if (res == NULL || strcmp(res, "110 0") == 0)
		continue;
	    MatchType = 1;
	    StoreDnsHost(dres, ipname, ipname);
#else
	    logit(LOG_ERR, "db: option in dreader.access not enabled - ignoring");
	    continue;
#endif
	} else {
	    if (!fqdn || !*fqdn)
		continue;
	    if (strchr(alp->ad_Pattern, '*') ||
				strchr(alp->ad_Pattern, '?')) {
		/* Wildmatch */
		if (WildCaseCmp(alp->ad_Pattern, fqdn) != 0)
		    continue;
	    } else {
		/* Default - exact match */
		if (strcasecmp(fqdn, alp->ad_Pattern) != 0)
		    continue;
	    }
	    MatchType = 2;
	    /* an unconfirmed name is not logged; the line does not apply, see below */
	    if (!dres->dr_DnsMismatch)
		StoreDnsHost(dres, fqdn, ipname);
	}
	if (*alp->ad_IdentUser) {
	    if (!DoneIdent && !*dres->dr_IdentUser) {
		/*
		 * this isn't an option where the user can actually
		 * enter something to pass the test; it is gained from
		 * identd info.  therefore it is an all-pass or all-fail
		 * type thing.
		 */
		getAuthUser((struct sockaddr *)&dreq->dr_LSin,
			(struct sockaddr *)&dreq->dr_RSin, dres->dr_IdentUser,
			sizeof(dres->dr_IdentUser), DOpts.ReaderIdentTimeout);
		stprintf("dns auth ident %s", ipname);
		stprintf("dns auth search %s", ipname);
		DoneIdent = 1;
	    }
	    /* We don't need to go further if we fail the ident check */
	    if (strcmp(alp->ad_IdentUser, dres->dr_IdentUser) != 0)
		continue;
	}

	/*
	 *  Now me are matching an access line, check some of the
	 *  user details
	 */

	if (DebugOpt)
	    printf("Matched access line: %s%s%s (%s)\n",
			*alp->ad_IdentUser ? alp->ad_IdentUser : "",
			*alp->ad_IdentUser ? "@" : "",
			alp->ad_Pattern,
			alp->ad_Reader);

	SetAuthDetails(dres, alp->ad_Reader);

	/*
	 *  We can optionally deny an entry that doesn't have a DNS entry,
	 *  or one whose Fwd/Rev mismatch.  Such a line is not skipped: it
	 *  counts where it would count without the option (its auth has to
	 *  fit too), and refuses the client if it is the line that decides.
	 */
	Denied = DnsDenies(dres, fqdn);

	/*
	 * If we mismatch Fwd/Rev and we matched against a domain
	 * then the line does not apply, for security reasons, with or
	 * without denymismatcheddns.  The other lines still count.
	 */
	if (dres->dr_DnsMismatch && MatchType != 1) {
	    if (DebugOpt)
		printf("Not allowing DNS Fwd/Rev Mismatch for: %s matching %s%s%s\n",
			ipname,
			*alp->ad_IdentUser ? alp->ad_IdentUser : "",
			*alp->ad_IdentUser ? "@" : "",
			alp->ad_Pattern);
	    continue;
	}

	/*
	 * We can optionally use the FQDN for logging even when
	 * matched with an IP
	 */
	if (dres->dr_ReaderDef->rd_UseVerifiedDns && !dres->dr_DnsMismatch &&
						fqdn && *fqdn)
	    StoreDnsHost(dres, fqdn, ipname);
		

	/*
	 * Ok.  Now at this point, we either don't have a match on this
	 * line, in which case we've already skipped to the next line,
	 * or we have a match...  but we may still need to authenticate.
	 */

	Authenticated = 0;
	AuthNeeded = 0;
	AuthReader = NULL;
	/* the name the client sent, without the addrealm of a line before */
	strcpy(dres->dr_AuthUser, dreq->dr_AuthUser);

	if (*dres->dr_AuthDef->au_Radius ||
		*dres->dr_AuthDef->au_Perl ||
		*dres->dr_AuthDef->au_PAM ||
		*dres->dr_AuthDef->au_NetRemote ||
		*dres->dr_AuthDef->au_File ||
		*dres->dr_AuthDef->au_Cdb ||
		*dres->dr_AuthDef->au_Db ||
		*dres->dr_AuthDef->au_External ||
		*dres->dr_AuthDef->au_User ||
		*dres->dr_AuthDef->au_LDAP)	/* only from an older cache, see below */
	    AuthNeeded = 1;

	if (dres->dr_AuthDef->au_Ident > 0 && !DoneIdent &&
					!*dres->dr_IdentUser) {
	    /*
	     * this isn't an option where the user can actually
	     * enter something to pass the test; it is gained from
	     * identd info.  therefore it is an all-pass or all-fail
	     * type thing.
	     */
	    getAuthUser((struct sockaddr *)&dreq->dr_LSin,
			(struct sockaddr *)&dreq->dr_RSin, dres->dr_IdentUser,
			sizeof(dres->dr_IdentUser), dres->dr_AuthDef->au_Ident);
	    stprintf("dns auth search %s", ipname);
	    DoneIdent = 1;
	}

	/*
	 * The user has used the AUTHINFO comamnd - check the details
	 * against various authentication mechanisms.
	 *
	 * All methods specified in the auth block are used and any of
	 * them can match
	 */

	if (AuthNeeded) {

	    char user[sizeof(dreq->dr_AuthUser)];	/* the whole AUTHINFO user */
	    int authok;
#ifdef AUTH_CALLS
	    AuthArgs aa;
#endif

	    /*
	     * Add a default realm, if one not already specified
	     */

	    if (*dres->dr_AuthDef->au_AddRealm) {
		realm = strchr(dres->dr_AuthUser, '@');
		if (*dres->dr_AuthUser && ! realm) {
		    if (!AppendDefaultRealm(dres,
				    dres->dr_AuthDef->au_AddRealm)) {
			logit(LOG_ERR, "AUTHINFO username plus default realm is too long");
			if (af != NULL)
			    fclose(af);
			dres->dr_Code = 0;
			return;
		    }
		}
	    }

	    strncpy(user, dres->dr_AuthUser, sizeof(user) - 1 );
	    user[sizeof(user) - 1] = '\0';
	    authok = 1;

	    /*
	     * The realm is anything after the '@' in a username
	     * Make sure this matches, otherwise the others won't
	     * match.  Note: this strips the realm
	     */

	    if (*dres->dr_AuthDef->au_Realm) {
		authok = 0;
		realm = strchr(user, '@');
		if (realm != NULL) {
		    *realm++ = '\0';
		    if (strcmp(dres->dr_AuthDef->au_Realm,"*") == 0 ||
				strcmp(dres->dr_AuthDef->au_Realm, realm) == 0)
			authok = 1;
		}
	    }

	    /*
	     * If the user was set in auth and we have Ident, we just compare
	     */

	    if (authok && DoneIdent && *dres->dr_IdentUser &&
			*dres->dr_AuthDef->au_User &&
			!strcmp(dres->dr_IdentUser, dres->dr_AuthDef->au_User))  {
		Authenticated = 2;
		if (DebugOpt)
		    printf("Authenticated via ident+user\n");
	    }


#ifdef REJECT_DB

	    {
		DBT key;
		DBT data;
		DB *db = NULL;
		/*
		 * ./configure's REJECT_DB, "%s/db/reject.db", is under
		 * path_home.  A full path set by hand in lib/vendor.h (one
		 * that starts with /) is used as it is, % and all.
		 */
		const char *rejectdb = (REJECT_DB[0] == '/') ?
					REJECT_DB : PatExpand(REJECT_DB);

		/* rejectdb can be PatExpand()'s static buffer: logit() uses it */
		char rejectpath[PATH_MAX];
		int unread = 0;		/* errno: the database cannot be read */

		snprintf(rejectpath, sizeof(rejectpath), "%s", rejectdb);
		/* a dbopen() or get() can fail and leave errno alone */
		errno = 0;
		if((db = dbopen(rejectpath, O_RDONLY , 0, DB_BTREE, NULL)) != NULL) {
		    int found;

		    key.data = user;
		    key.size = strlen(user);

		    found = db->get(db, &key, &data, 0);	/* 1: not in it */
		    if (found == 0) {
			logit(LOG_NOTICE, "User %s found in reject db, denying access",user);
			if(DebugOpt) 
				printf("User %s found in reject db, denying access\n",user);
			Authenticated = -1;
			authok = 0;
		    } else if (found < 0) {
			unread = errno ? errno : EINVAL;
		    }
		    db->close(db);
		} else if (errno != ENOENT) {
		    /* without the file nobody is rejected */
		    unread = errno ? errno : EINVAL;
		    if (emptyFile(rejectpath))
			unread = 0;	/* an empty one lists nobody */
		}
		/* a database that cannot be read may list the user: refuse */
		if (unread && *user) {
		    logit(LOG_ERR, "cannot read the reject database %s: %s, denying access to user %s",
				rejectpath, strerror(unread), user);
		    Authenticated = -1;
		    authok = 0;
		}
	    }
#endif	/* REJECT_DB */

#ifdef AUTH_CALLS
	    memset(&aa, 0, sizeof(aa));
	    aa.user = user;
	    aa.pass = dreq->dr_AuthPass;
	    aa.ipname = ipname;
#endif

	    /*
	     * Check for the user+pass in a file
	     */

	    if (authok && *dres->dr_AuthDef->au_File && *user &&
			*dreq->dr_AuthPass) {
		stprintf("dns auth file %s@%s", user, ipname);
		AuthReader = fileAuthenticate(user, dreq->dr_AuthPass,
						dres->dr_AuthDef->au_File);
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    if (*dres->dr_AuthDef->au_File != '!')
			Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via file (%s)\n", AuthReader);
		} else if (*dres->dr_AuthDef->au_File == '!') {
		    Authenticated = -1;
		    authok = 0;
		    if (DebugOpt)
			printf("Authentication via file REJECTED\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via file FAILED\n");
		}
	    }

#ifdef	RADIUS_ENABLED

	    /*
	     * Check user+pass with radius server
	     */

	    if (authok && *dres->dr_AuthDef->au_Radius && *user &&
				*dreq->dr_AuthPass) {
		stprintf("dns auth radius %s@%s", user, ipname);
		AuthReader = radiusAuthenticate(user, dreq->dr_AuthPass,
			ipname, (dres->dr_Flags & DF_ISPROXIED) > 0,
			dres->dr_AuthDef->au_Radius);
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via radius\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via radius FAILED\n");
		}
	    }
#else
	    if (authok && *dres->dr_AuthDef->au_Radius && *user &&
			*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via radius FAILED\n");
		logit(LOG_ERR, "Radius authentication requested, but not enabled");
	    }
#endif

#ifdef CDB_ENABLED

	    /*
	     * Check for the user+pass in a CDB
	     */

	    if (authok && *dres->dr_AuthDef->au_Cdb && *user &&
			*dreq->dr_AuthPass) {
		stprintf("dns auth cdb %s@%s", user, ipname);
		AuthReader = cdbAuthenticate(user, dreq->dr_AuthPass,
					dres->dr_AuthDef->au_Cdb);
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    if (*dres->dr_AuthDef->au_Cdb != '!')
			Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via cdb\n");
		} else if (*dres->dr_AuthDef->au_Cdb == '!') {
		    authok = 0;
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via cdb REJECTED\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via cdb FAILED\n");
		}
	    }

#else
	    if (authok && *dres->dr_AuthDef->au_Cdb && *user &&
			*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via cdb FAILED\n");
		logit(LOG_ERR, "CDB authentication requested, but not enabled");
	    }
#endif /* CDB_ENABLED */

#ifdef DB_ENABLED

	    /*
	     * Check for the user+pass in a DB
	     */

	    if (authok && *dres->dr_AuthDef->au_Db && *user &&
			*dreq->dr_AuthPass) {
		stprintf("dns auth db %s@%s", user, ipname);
		AuthReader = dbAuthenticate(user, dreq->dr_AuthPass,
					dres->dr_AuthDef->au_Db);
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    if (*dres->dr_AuthDef->au_Db != '!')
			Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via db\n");
		} else if (*dres->dr_AuthDef->au_Db == '!') {
		    authok = 0;
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via db REJECTED\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via db FAILED\n");
		}
	    }

#else
	    if (authok && *dres->dr_AuthDef->au_Db && *user &&
			*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via db FAILED\n");
		logit(LOG_ERR, "DB authentication requested, but not enabled");
	    }
#endif /* DB_ENABLED */

#ifdef	NETREMOTE_ENABLED

	    /*
	     * Check user+pass with NetRemote server
	     */

	    if (authok && *dres->dr_AuthDef->au_NetRemote && *user &&
				*dreq->dr_AuthPass) {
		stprintf("dns auth netremote %s@%s", user, ipname);
		aa.conf = dres->dr_AuthDef->au_NetRemote;
		aa.localip = NetAddrToSt(0, (struct sockaddr *)&dreq->dr_LSin, 1, 0, 1);
		AuthReader = AuthCall(AC_NETREMOTE, &aa, dres);
		if (dres->dr_AuthTimeout)
		    goto authtimeout;
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via NetRemote: %s\n", AuthReader);
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via NetRemote FAILED\n");
		}
	    }
#else
	    if (authok && *dres->dr_AuthDef->au_NetRemote && *user &&
			*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via NetRemote FAILED\n");
		logit(LOG_ERR, "NetRemote authentication requested, but not enabled");
	    }
#endif

	    /*
	     * LDAP is gone.  A cache.authdef that an older dreaderd wrote
	     * (with an "ldap" authdef) is no longer loaded: it has no header
	     * (checkAccessCache()).  Should au_LDAP be set all the same, the
	     * login is required (AuthNeeded above) and refused, as a build
	     * without LDAP did, never let through without authentication.
	     */
	    if (authok && *dres->dr_AuthDef->au_LDAP && *user &&
			*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via LDAP FAILED\n");
		logit(LOG_ERR, "LDAP authentication requested, but no longer supported, login refused");
	    }

#ifdef	PERL_ENABLED
	    if (authok && *dres->dr_AuthDef->au_Perl && *user &&
				*dreq->dr_AuthPass) {
		stprintf("dns auth perl %s@%s", user, ipname);
		aa.conf = dres->dr_AuthDef->au_Perl;
		AuthReader = AuthCall(AC_PERL, &aa, dres);
		if (dres->dr_AuthTimeout)
		    goto authtimeout;
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via Perl\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via Perl FAILED\n");
		}
	    }
#else
	    if (authok && *dres->dr_AuthDef->au_Perl && *user &&
							*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via Perl FAILED\n");
		logit(LOG_ERR, "Perl authentication requested, but not enabled");
	    }
#endif

#ifdef PAM_ENABLED

	    /*
	     * Check user+pass with radius server
	     */

	    if (authok && *dres->dr_AuthDef->au_PAM && *user &&
						*dreq->dr_AuthPass) {
		stprintf("dns auth PAM %s@%s", user, ipname);
		aa.conf = dres->dr_AuthDef->au_PAM;
		AuthReader = AuthCall(AC_PAM, &aa, dres);
		if (dres->dr_AuthTimeout)
		    goto authtimeout;
		stprintf("dns auth search %s", ipname);
		if (AuthOK(AuthReader)) {
		    Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via PAM\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via PAM FAILED\n");
		}
	    }
#else
	    if (authok && *dres->dr_AuthDef->au_PAM && *user &&
							*dreq->dr_AuthPass) {
		Authenticated = -1;
		if (DebugOpt)
		    printf("Authentication via PAM FAILED\n");
		logit(LOG_ERR, "PAM authentication requested, but not enabled");
	    }
#endif
	    /*
	     * Check a user+pass specified in the auth config
	     */

	    if (authok && *dres->dr_AuthDef->au_User && *user &&
			*dres->dr_AuthDef->au_Pass && *dreq->dr_AuthPass) {
		if (!strcmp(user, dres->dr_AuthDef->au_User) &&
			!strcmp(dreq->dr_AuthPass, dres->dr_AuthDef->au_Pass)) {
		    Authenticated = 1;
		    if (DebugOpt)
			printf("Authenticated via user+pass\n");
		} else {
		    Authenticated = -1;
		    if (DebugOpt)
			printf("Authentication via user+pass FAILED\n");
		}
	    }

	}
	if (!AuthNeeded ||
		/* AUTHINFO and matched */
		(Authenticated > 0 && *dreq->dr_AuthPass) ||
		/* Ident + user only */
		(Authenticated == 2) ||
		/* AUTHINFO and not failed auth, but no other match */
		(Authenticated == 0 && (matchedalp == NULL))
	) {
	    if (accessfile == 1) {
		memcpy(&matchedaccessdef, &accessdef, sizeof(accessdef));
		matchedalp = &matchedaccessdef;
		MatchedAuthenticated = Authenticated;
		MatchedAuthNeeded = AuthNeeded;
	    } else {
		matchedalp = alp;
		MatchedAuthenticated = Authenticated;
		MatchedAuthNeeded = AuthNeeded;
	    }
	    MatchedDenied = Denied;
	    MatchedIgnoreAuth = dres->dr_ReaderDef->rd_IgnoreAuthInfo;
	    strcpy(MatchedUser, dres->dr_AuthUser);
	    /*
	     * The readerdef that a backend of this line named, or else the
	     * one of the line, also when the name is empty ("110 ", as for
	     * "user:password:" in a password file).  Copied now: the backend
	     * of a later line that does not match may answer in the same
	     * static buffer.
	     */
	    MatchedByBackend = (AuthReader != NULL &&
				strncmp(AuthReader, "110 ", 4) == 0 && AuthReader[4]);
	    if (MatchedByBackend && strlen(AuthReader + 4) >= sizeof(MatchedReader))
		MatchedByBackend = -1;
	    snprintf(MatchedReader, sizeof(MatchedReader), "%s",
		    MatchedByBackend ? AuthReader + 4 : matchedalp->ad_Reader);
	    /*
	     * "|readerdef" ends the search when the line matches and its auth,
	     * if it has one, does too.  An auth that says nothing about this
	     * login (Authenticated 0: the user is of another realm) does not
	     * match: a later line may be the one for this user.
	     */
	    if (matchedalp->ad_MatchExit &&
			!(AuthNeeded && Authenticated == 0 && *dreq->dr_AuthPass))
		break;
	}
#ifdef AUTH_CALLS
	continue;

authtimeout:
	/* a backend ran out of time: refuse, try no more lines */
	if (accessfile == 1)
	    fclose(af);
	dres->dr_Code = 0;
	return;
#endif
    }
    if (af != NULL)	/* NULL: no accessfile, or it could not be opened */
	fclose(af);
    if (matchedalp == NULL) {
	if (DebugOpt)
	    printf("No access match\n");
	dres->dr_Code = 0;
	return;
    }
    /* dr_ReaderDef can be that of a later line, which did not match */
    if (!MatchedIgnoreAuth && *dreq->dr_AuthPass && MatchedAuthenticated <= 0) {
	if (DebugOpt)
	    printf("Authentication failed\n");
	dres->dr_Code = 0;
	return;
    }

    /* what is logged and counted: the user as the line that matched has it */
    strcpy(dreq->dr_AuthUser, MatchedUser);
    strcpy(dres->dr_AuthUser, MatchedUser);

    /*
     * SetAuthDetails() gives no rights for a name that is not a
     * readerdef: a backend that names such a readerdef gets the
     * login refused.  A name that starts with three digits can be a
     * refusal of the backend ("NNN text"), which the main process
     * handles.  A name that was cut to fit can be a defined one, so it
     * is refused unless it is such a refusal, with white space behind
     * the digits.
     */
    if (MatchedByBackend) {
	int digits = isdigit((unsigned char)MatchedReader[0]) &&
		isdigit((unsigned char)MatchedReader[1]) &&
		isdigit((unsigned char)MatchedReader[2]);

	if (MatchedByBackend < 0 &&
		!(digits && isspace((unsigned char)MatchedReader[3]))) {
	    logit(LOG_ERR, "login of %s refused: the authentication backend names a readerdef that is longer than %d characters",
		    dreq->dr_AuthUser, (int)sizeof(MatchedReader) - 1);
	    dres->dr_Code = 0;
	    return;
	}
	if (MatchedByBackend > 0 && !digits && !isReaderDef(MatchedReader)) {
	    logit(LOG_ERR, "login of %s refused: the authentication backend names the readerdef \"%s\", which dreader.access does not define",
		    dreq->dr_AuthUser, MatchedReader);
	    dres->dr_Code = 0;
	    return;
	}
    }

    snprintf(dres->dr_ReaderName, sizeof(dres->dr_ReaderName), "%s", MatchedReader);

    SetAuthDetails(dres, dres->dr_ReaderName);

    /*
     * Now we have checked against all the access lines and matchedalp
     * points to the last match
     */

    if (DebugOpt > 1)
	PrintAuthDetails(dres);

    /*
     * The line refuses the client for its DNS entries, or the readerdef
     * that an auth backend named ("110 <readerdef>") does.
     */
    if (MatchedDenied == NULL)
	MatchedDenied = DnsDenies(dres, fqdn);
    if (MatchedDenied != NULL) {
	logit(LOG_ERR, "%s: %s", MatchedDenied, ipname);
	dres->dr_Code = 0;
	return;
    }

    /*
     * okay, if this was an authentication request, and we didn't auth,
     * then return a failure
     */
    dres->dr_Flags &= ~DF_AUTHREQUIRED;
    if (MatchedAuthNeeded && !MatchedAuthenticated) {
	dres->dr_Flags |= DF_AUTHREQUIRED;
    }

    /*
     * If we authenticated with AUTHUSER, mark that we have done so as
     * we would like to log the correct info in log lines
     */
    if (MatchedAuthenticated <= 0) {
	if (dres->dr_ReaderDef->rd_IgnoreAuthInfo && *dreq->dr_AuthUser && *dreq->dr_AuthPass) {
	    if (!StoreIgnoredAuthUser(dreq, dres)) {
		logit(LOG_ERR, "Unterminated ignored AUTHINFO username");
		dres->dr_Code = 0;
		return;
	    }
	} else {
	    dres->dr_AuthUser[0] = 0;
	}
	dres->dr_Flags &= ~DF_AUTH;
    } else {
	dres->dr_Flags |= DF_AUTH;
    }

    dres->dr_Code = 1;
    if ((dres->dr_Flags & (DF_FEED|DF_READ|DF_POST|DF_STATUS|DF_AUTHREQUIRED)) == 0)
	dres->dr_Code = 0;
}

/*
 * IDENT
 *
 * getAuthUser() - authenticate the remote username by connecting to port
 *		   113 and requesting the user id of the remote port.  This
 *		   is used by X-Trace: and some authentication.
 */

void
getAuthUser(const struct sockaddr *plsin, const struct sockaddr *prsin, char *ubuf, int ulen, int timeout)
{
#ifdef INET6
    /*
     * XXX This needs to be updated to do INET6 ident requests
     */
#else
    int cfd;
    int lport;
    int rport;
    int n;
    char buf[256];
    struct sockaddr_in lsin;
    struct sockaddr_in rsin;
    double deadline;

    memcpy(&lsin, plsin, sizeof(lsin));
    memcpy(&rsin, prsin, sizeof(rsin));

    rport = ntohs(rsin.sin_port);
    lport = ntohs(lsin.sin_port);

    lsin.sin_port = 0;
    lsin.sin_family = AF_INET;

    if ((cfd = socket(AF_INET, SOCK_STREAM, 0)) < 0) {
        return;
    }
    if (bind(cfd, (struct sockaddr *)&lsin, sizeof(lsin)) < 0) {
	perror("bind");
        close(cfd);
        return;
    }
    rsin.sin_port = htons(113);
    rsin.sin_family = AF_INET;

    /*
     * Do asynchronous connection with 10 second timeout.  The timeout is
     * necessary to deal with broken clients or firewalls.
     */

    /*
     * One deadline for the whole exchange, at most readerauthtimeout too.
     * A timeout of 0 waits for nothing, as the select() with 0 did.
     */
    if (DOpts.ReaderAuthTimeout > 0 && timeout > DOpts.ReaderAuthTimeout)
	timeout = DOpts.ReaderAuthTimeout;
    deadline = AuthNow() + (timeout > 0 ? timeout : 0) * 1000.0;

    fcntl(cfd, F_SETFL, O_NONBLOCK);
    errno = 0;
    if (connect(cfd, (struct sockaddr *)&rsin, sizeof(rsin)) < 0) {
	if (errno != EINPROGRESS) {
	    close(cfd);
	    return;
	}
	if (AuthWait(cfd, POLLOUT, deadline) <= 0) {
	    close(cfd);
	    cfd = -1;
	}
    }

    /*
     * Send query, interpret response
     *
     * write() may fail if connect() failed to establish a connection.
     */

    if (cfd >= 0) {
	fcntl(cfd, F_SETFL, 0);
	sprintf(buf, "%d, %d\r\n", rport, lport);
	if (DebugOpt)
	    printf("IDENTD COMMAND %s\n", buf);
	if (write(cfd, buf, strlen(buf)) != strlen(buf)) {
	    n = -1;
	} else {
	    fcntl(cfd, F_SETFL, O_NONBLOCK);
	    n = readtoeof(cfd, buf, sizeof(buf) - 1, deadline);
	}
    } else {
	n = -1;
    }
    if (n > 0) {
	char *uid;

        buf[n] = 0;

	if (DebugOpt)
	    printf("IDENTD RESPONSE %s\n", buf);

        if ((uid = strstr(buf, "USERID")) != NULL) {
            uid = strchr(uid + 1, ':');
            if (uid) {
                uid = strchr(uid + 1, ':');
                if (uid) {
                    uid = strtok(uid + 1, "\r\n: \t");
                    if (uid && strlen(uid) < ulen) {
                        strncpy(ubuf, uid, ulen - 1);
			ubuf[ulen - 1] = '\0';
			SanitizeString(ubuf);
                    }
                }
            }
        }
    }
    if (cfd >= 0)
	close(cfd);
#endif
}

int
readExactly(int fd, void *buf, int bytes)
{
    int r = 0;

    while (bytes > 0) {
	int n = read(fd, buf, bytes);

	if (n <= 0) {
	    if (n < 0 && r == 0)
		r = -1;
	    break;
	}
	buf = (char *)buf + n;
	bytes -= n;
	r += n;
    }
    return(r);
}

#ifndef INET6
/* read to EOF, until the deadline at most */
int
readtoeof(int fd, void *buf, int bytes, double deadline)
{
    int r = 0;

    while (bytes > 0 && AuthWait(fd, POLLIN, deadline) > 0) {
	int n;

	errno = 0;
	n = read(fd, buf, bytes);
	if (n == 0)
	    break;
	if (n < 0) {
	    if (errno == EWOULDBLOCK ||
		errno == EINTR ||
		errno == EAGAIN
	    ) {
		continue;
	    }
	    break;
	}
	r += n;
	buf = (char *)buf + n;
	bytes -= n;
    }
    return(r);
}
#endif

void
sigSegVDNS(int sigNo)
{
    if (DFd >= 0)
        close(DFd);
    NiceBestEffort(20);
    for (;;)
        ;
}   

/*
 * isReaderDef() - does the access map in use have a readerdef of this name?
 */
static int
isReaderDef(const char *name)
{
    int i;

    for (i = 0; i < accessmap.ReaderCount; ++i)
	if (strcmp(name, accessmap.ReaderList[i].rd_Name) == 0)
	    return(1);
    return(0);
}

/*
 * readAccessLine() - read the next access line of a vserver accessfile
 *
 * Returns 1 with the line in *adef, 0 at the end of the file, or -1 (logged)
 * for a line that is no access line or when the file cannot be read.  An
 * access line that cannot be used is logged and left out; in dreader.access
 * such a line is an error (InstallAccessCache()).
 *
 * A line with a list of patterns is returned once for each of them (D-276).
 * The readerdef and the "|" stay in *adef for the next pattern, so the caller
 * must not change it between two calls.  The caller can stop at any pattern:
 * a file that is opened again begins with a new line.
 */
int
readAccessLine(FILE *af, char *fname, AccessDef *adef)
{
    static int needread = 1;	/* 0: opt has more patterns of the line */
    static int linecount = 0;
    static char buf[8192] = "";
    static char *opt;
    static char *val;
    char *p;

    /*
     * The file is opened for each client: count its lines from the start, and
     * forget the patterns that the last client did not get to.
     */
    if (AccessFileOpened) {
	AccessFileOpened = 0;
	linecount = 0;
	needread = 1;
    }

nextline:
    while (needread) {
    	if (fgets(buf, sizeof(buf), af) == NULL) {
	    if (ferror(af)) {
		logit(LOG_CRIT, "Unable to read %s (%s)",
				fname, strerror(errno));
		return(-1);
	    }
	    return(0);
	}
	linecount++;
	opt = buf;
	while (isspace((unsigned char)*opt))
	    opt++;
	if (*opt == '#') {
	    /* the rest of a comment longer than buf is not a line of its own */
	    while (strchr(buf, '\n') == NULL && fgets(buf, sizeof(buf), af) != NULL)
		;
	    continue;
	}
	if (*opt == '\n' || *opt == '\0')
	    continue;
	/*
	 * The whole word: "accesses" or "access192.0.2.1" is not "access".
	 * It can also be all that is left of the file, without a newline.
	 */
	if (strncmp(opt, "access", 6) == 0 &&
		(opt[6] == '\0' || isspace((unsigned char)opt[6]))) {
	   opt += 6;
	   while (isspace((unsigned char)*opt))
		opt++;
	   bzero(adef, sizeof(AccessDef));
	   break;
	} else {
	    opt[strcspn(opt, " \t\r\n")] = '\0';	/* log the word only */
	    logit(LOG_ERR, "%s: Invalid command %s in line %d",
				fname, opt, linecount);
	    return(-1);
	}
    }
    /*
     * At this point we should be pointing to the wildmat pattern
     */
    if (opt == NULL) {
	logit(LOG_ERR, "%s: Missing wildmat in line %d",
				fname, linecount);
	needread = 1;
	goto nextline;
    }
    if (needread) {
	val = strtok(opt, " \t");
	val = strtok(NULL, " \t");
	if (val == NULL) {
	    logit(LOG_ERR, "%s: Invalid readerdef in line %d",
					fname, linecount);
	    needread = 1;
	    goto nextline;
	}
	/* "|readerdef": no later line counts, as in dreader.access */
	if (*val == '|') {
	    val++;
	    adef->ad_MatchExit = 1;
	}
	while (isspace((unsigned char)*val))
	    val++;
	if (*val == '#' || *val == '\n' || *val == '\0') {
	    logit(LOG_ERR, "%s: Invalid readerdef in line %d",
					fname, linecount);
	    needread = 1;
	    goto nextline;
	}
	val[strcspn(val, "\r\n")] = '\0';
	/* not cut: a cut name is another readerdef, or none */
	if (strlen(val) >= sizeof(adef->ad_Reader)) {
	    logit(LOG_ERR, "%s: readerdef name too long in line %d",
					fname, linecount);
	    needread = 1;
	    goto nextline;
	}
	strcpy(adef->ad_Reader, val);
	/* an unknown name got the rights of the readerdef DEFAULT (D-529) */
	if (!isReaderDef(adef->ad_Reader)) {
	    logit(LOG_ERR, "%s: access in line %d: readerdef \"%s\" is not defined",
					fname, linecount, adef->ad_Reader);
	    needread = 1;
	    goto nextline;
	}
    }
    /* take one pattern off the list; empty ones ("a,,b", ",a") do not count */
    opt += strspn(opt, ",");
    p = strchr(opt, ',');
    if (p != NULL) {
	*p++ = '\0';
	p += strspn(p, ",");
    }
    needread = (p == NULL || *p == '\0');
    /* the ident user belongs to one pattern of the list (D-516) */
    adef->ad_IdentUser[0] = '\0';
    {
	/*
	 *  Check for identuser@
	 */
	char *q;
	if (*opt && (q = strchr(opt, '@')) != NULL) {
	    *q++ = '\0';
	    /*
	     * not cut: a cut ident user name would match another user.  An
	     * empty one ("@host") stands for any user.
	     */
	    if (strlen(opt) >= sizeof(adef->ad_IdentUser)) {
		logit(LOG_ERR, "%s: Bad length for ident user %s in line %d",
					fname, opt, linecount);
		opt = p;
		goto nextline;
	    }
	    snprintf(adef->ad_IdentUser, sizeof(adef->ad_IdentUser), "%s", opt);
	    opt = q;
	}
    }
    if (*opt && strlen(opt) < sizeof(adef->ad_Pattern)) {
	strncpy(adef->ad_Pattern, opt, sizeof(adef->ad_Pattern) - 1);
	adef->ad_Pattern[sizeof(adef->ad_Pattern) - 1] = '\0';
	opt = p;
	return(1);
    }
    logit(LOG_ERR, "%s: Bad length for access %s in line %d",
					fname, opt, linecount);
    opt = p;
    goto nextline;
}

/*
 * addCanLockSecret() - store the value of a canlockadmin or canlockuser line
 * in the next free slot of a vserverdef (the first is the one that makes new
 * locks, the others only make keys, for secrets that were rotated out).
 * Trailing white space is not part of the secret.  A secret that doesn't
 * fit is refused, never truncated: it would make locks nobody can answer.
 * The secret is never logged.  Returns -1 for an error in the file.
 */
static int
addCanLockSecret(char secrets[][CANLOCK_SECRETLEN], const char *opt, const char *val, int linecount)
{
    int len = strlen(val);
    int i;

#ifndef	CANLOCK_ENABLED
    logit(LOG_ERR, "dreader.access: %s in line %d ignored: this build has no libcanlock (CANLOCK_ENABLED)",
				opt, linecount);
    return(0);
#endif
    while (len > 0 && isspace((unsigned char)val[len - 1]))
	--len;
    if (len == 0)
	return(0);
    if (len >= CANLOCK_SECRETLEN) {
	logit(LOG_ERR, "dreader.access: %s in line %d is longer than %d characters",
				opt, linecount, CANLOCK_SECRETLEN - 1);
	return(-1);
    }
    for (i = 0; i < CANLOCK_MAXSECRETS; ++i) {
	if (secrets[i][0] == 0) {
	    memcpy(secrets[i], val, len);
	    secrets[i][len] = 0;
	    return(0);
	}
    }
    logit(LOG_ERR, "dreader.access: more than %d %s lines in line %d",
				CANLOCK_MAXSECRETS, opt, linecount);
    return(-1);
}

/*
 * A readerdef number: all of val, 0 or more, within int.  A bad value is
 * logged and leaves *dst alone; the caller then keeps the old cache
 * (the same as for an invalid definition) instead of using 0 for it.
 */
static int
readerdefNumber(const char *opt, const char *val, int linecount, int *dst)
{
    char num[40];
    const char *end;
    size_t len;

    /* "maxconn 50 # note": a # after white space starts a comment */
    for (end = val; *end; end++)
	if (*end == '#' && end > val && isspace((unsigned char)end[-1]))
	    break;
    len = end - val;
    /* too long to be a number is a bad value, not a number cut short */
    if (len < sizeof(num)) {
	memcpy(num, val, len);
	num[len] = 0;
	if (ParseIntRange(num, 10, 0, INT_MAX, dst) == 0)
	    return(0);
    }
    logit(LOG_ERR, "dreader.access: bad value '%s' for '%s' in line %d (a number from 0 to %d); the file is not installed",
					val, opt, linecount, INT_MAX);
    return(-1);
}

/*
 * Install a new copy of the access cache
 * This is done by creating the new cache files first, locking and then
 * renaming the files.
 */

/*
 * accessCacheHeader() - the header this build writes at the start of the
 * access cache file of the given kind (ACCESS_CACHE_*, see defs.h).
 */

/* does not compile when the header is not ACCESS_CACHE_HDRSIZE bytes */
typedef char AccessCacheHeaderFits[(sizeof(AccessCacheHeader) == ACCESS_CACHE_HDRSIZE) ? 1 : -1];

static void
accessCacheHeader(AccessCacheHeader *h, int kind)
{
    bzero(h, sizeof(*h));
    memcpy(h->ah_Magic, ACCESS_CACHE_MAGIC, sizeof(h->ah_Magic));
    h->ah_Version = ACCESS_CACHE_VERSION;
    h->ah_HeaderSize = sizeof(*h);
    h->ah_Kind = kind;
    switch (kind) {
    case ACCESS_CACHE_VSERVER:
	h->ah_RecordSize = sizeof(Vserver);
	break;
    case ACCESS_CACHE_AUTH:
	h->ah_RecordSize = sizeof(AuthDef);
	break;
    case ACCESS_CACHE_READER:
	h->ah_RecordSize = sizeof(ReaderDef);
	h->ah_PartSize = sizeof(ProxyFrom);
	break;
    case ACCESS_CACHE_ACCESS:
	h->ah_RecordSize = sizeof(AccessDef);
	break;
    }
}

/*
 * CreateAccessCache() - create a new cache file readable only by us:
 *	cache.authdef holds the passwords from dreader.access, and the
 *	others hold access rules, so none of them may follow the umask.
 *	The .new file is renamed over the old cache, which so gets the
 *	mode too.  It starts with the header of its kind (a failed write
 *	shows in ferror() at the end of the install, as for the records).
 */

static FILE *
CreateAccessCache(const char *path, int kind)
{
    AccessCacheHeader h;
    FILE *f;
    int fd;

    if (AccessCheck)	/* not the .new files: a running dreaderd may write them */
	return(fopen("/dev/null", "w"));
    if ((fd = open(path, O_RDWR|O_CREAT|O_TRUNC, 0600)) < 0)
	return(NULL);
    if (fchmod(fd, 0600) < 0 || (f = fdopen(fd, "w+")) == NULL) {
	close(fd);
	return(NULL);
    }
    accessCacheHeader(&h, kind);
    fwrite(&h, sizeof(h), 1, f);
    return(f);
}

/*
 * ProxyFromOk() - may this peer send a proxied address (useproxied/haproxy)?
 * Only a peer inside one of the readerdef's proxyfrom entries may.
 * To accept any peer, list "proxyfrom 0.0.0.0/0" (every IPv4 peer; an
 * IPv4-mapped IPv6 peer is compared as IPv4) and "proxyfrom ::/0" (every
 * other IPv6 peer).  InstallAccessCache() installs no readerdef with one of
 * the two options and no entries, or with an entry that it cannot use.  But a
 * cache.readerdef that an older dreaderd wrote can hold a count of 0, which
 * meant any peer there: it accepts no peer here.  Nor does an entry of family
 * AF_UNSPEC (all zero), whatever its prefix length: the family is compared
 * first.  A negative count is written by no parser; it is refused too.
 */
int
ProxyFromOk(const ReaderDef *rd, const struct sockaddr_storage *peer)
{
    unsigned char a[16];
    int family;
    int i;

    if (rd == NULL || rd->rd_NProxyFrom <= 0)
	return(0);
    memset(a, 0, sizeof(a));
    if (peer->ss_family == AF_INET) {
	memcpy(a, &((const struct sockaddr_in *)peer)->sin_addr, 4);
	family = AF_INET;
    } else if (peer->ss_family == AF_INET6) {
	const unsigned char *p6 = (const unsigned char *)&((const struct sockaddr_in6 *)peer)->sin6_addr;
	static const unsigned char v4m[12] = { 0,0,0,0,0,0,0,0,0,0,0xff,0xff };

	if (memcmp(p6, v4m, 12) == 0) {	/* IPv4-mapped */
	    memcpy(a, p6 + 12, 4);
	    family = AF_INET;
	} else {
	    memcpy(a, p6, 16);
	    family = AF_INET6;
	}
    } else {
	return(0);
    }
    for (i = 0; i < rd->rd_NProxyFrom && i < MAXPROXYFROM; ++i) {
	const ProxyFrom *pf = &rd->rd_ProxyFrom[i];
	int bits = pf->pf_Bits;
	int full;

	/* family is AF_INET or AF_INET6: an AF_UNSPEC entry never matches */
	if (pf->pf_Family != family)
	    continue;
	full = bits / 8;
	if (memcmp(a, pf->pf_Addr, full) != 0)
	    continue;
	if (bits % 8) {
	    unsigned char mask = (unsigned char)(0xff << (8 - bits % 8));
	    if ((a[full] & mask) != (pf->pf_Addr[full] & mask))
		continue;
	}
	return(1);
    }
    return(0);
}

/*
 * parseProxyFrom() - one proxyfrom value: an IPv4 or IPv6 address, or
 * address/bits with bits all digits from 0 to 32 (IPv4) or 128 (IPv6).
 * White space and a "# comment" after it are allowed.  Returns NULL and
 * fills *pf, or why the value is rejected.  A prefix length out of range
 * is rejected, not clamped: the entry would be another one than written.
 */
static const char *
parseProxyFrom(const char *val, ProxyFrom *pf)
{
    char abuf[64];
    const char *end;
    char *sl;
    size_t len;
    int max;
    int bits;

    bzero(pf, sizeof(*pf));
    /* "192.0.2.10  # the proxy": a # after white space starts a comment */
    for (end = val; *end; end++)
	if (*end == '#' && end > val && isspace((unsigned char)end[-1]))
	    break;
    while (end > val && isspace((unsigned char)end[-1]))
	end--;
    len = end - val;
    if (len == 0)
	return("no address");
    if (len >= sizeof(abuf))
	return("too long");
    memcpy(abuf, val, len);
    abuf[len] = 0;

    if ((sl = strchr(abuf, '/')) != NULL)
	*sl++ = 0;
    if (inet_pton(AF_INET, abuf, pf->pf_Addr) == 1) {
	pf->pf_Family = AF_INET;
	max = 32;
    } else if (inet_pton(AF_INET6, abuf, pf->pf_Addr) == 1) {
	pf->pf_Family = AF_INET6;
	max = 128;
    } else {
	return("not an IPv4 or IPv6 address");
    }
    if (sl == NULL) {
	pf->pf_Bits = max;
	return(NULL);
    }
    /* digits only: atoi() read "/x" and "/" as /0 */
    bits = 0;
    if (*sl == 0 || strlen(sl) > 3)
	bits = -1;
    for (; bits >= 0 && *sl; ++sl) {
	if (!isdigit((unsigned char)*sl))
	    bits = -1;
	else
	    bits = bits * 10 + (*sl - '0');
    }
    if (bits < 0 || bits > max)
	return((max == 32) ? "the prefix length is not a number from 0 to 32" :
			"the prefix length is not a number from 0 to 128");
    pf->pf_Bits = bits;
    return(NULL);
}

/*
 * accessValue() - copy a dreader.access value into its fixed-size field.
 *
 * These were strncpy()s that cut a long value without a word.  A cut
 * name, path, address, password or host name is a different one (an auth
 * file that is not there, a cluster name in Path: that is not ours), so a
 * value that does not fit is refused (-1; the caller rejects the file and
 * keeps the last good access tables, as for other errors).  Free text
 * (mayCut: welcome, organization, comments, trailer) is still cut, with a
 * warning.
 */
static int
accessValue(char *dst, size_t size, const char *val, const char *opt, int linecount, int mayCut)
{
    size_t l = strlen(val);

    if (l >= size) {
	if (!mayCut) {
	    logit(LOG_ERR, "dreader.access: value of %s in line %d is too long (at most %d characters)",
				opt, linecount, (int)size - 1);
	    return(-1);
	}
	logit(LOG_WARNING, "dreader.access: value of %s in line %d cut to %d characters",
				opt, linecount, (int)size - 1);
	l = size - 1;
    }
    memcpy(dst, val, l);
    dst[l] = 0;
    return(0);
}

/*
 * defaultValue() - copy readerhostname, readerpath or newsadmin (diablo.config,
 * or dreaderd -h, -p, -A) into its field of the built-in DEFAULT vserverdef.
 *
 * These were strncpy()s too, that cut a long value to the field without a
 * word.  A value that does not fit is refused as accessValue() refuses one
 * from dreader.access (-1: the access cache is not installed).
 */
static int
defaultValue(char *dst, size_t size, const char *val, const char *opt)
{
    if (val == NULL)
	return(0);
    if (strlen(val) >= size) {
	logit(LOG_ERR, "diablo.config: value of %s is too long (at most %d characters)",
				opt, (int)size - 1);
	return(-1);
    }
    snprintf(dst, size, "%s", val);
    return(0);
}

/*
 * RenameAccessCache() - install the .new cache files.  The lock file means
 * no other processes should make updates from the cache; its time is also
 * checked to cater for possible race conditions.
 *
 * The renames are done under an exclusive lock: ReadAccessCache() opens
 * the five files under a shared one, so it gets all old or all new files.
 * While a reader holds it, the caller tries again on its next pass rather
 * than wait.  Before the renames each file in use is kept as <name>.old,
 * a hard link, or a copy (CopyAccessCacheOld()) where link() says the file
 * cannot be linked there (linkRefused()), so that a failed rename can be
 * put back.  Returns 1 when done, 0 when the lock is busy, -1 on error.
 */
static int AccessRenamePending = 0;
static time_t AccessRenameSince = 0;	/* when the renames were first put off */
static time_t AccessRenameLogged = 0;

/* log a wait of more than 10 s, then once a minute */
static void
AccessRenameWaits(void)
{
    time_t now = time(NULL);

    if (now - AccessRenameSince < 10 ||
		(AccessRenameLogged && now - AccessRenameLogged < 60))
	return;
    logit(LOG_WARNING, "access cache install waits %d s: a process holds a lock on %s",
		(int)(now - AccessRenameSince), PatDbExpand(DRAccessLockPat));
    AccessRenameLogged = now;
}

/*
 * A failed install (dreader.access that could not be opened, statted or
 * read to its end, a cache file that could not be created or written, a
 * rename, the stamp) and a bad dreader.access that is not settled yet (a
 * fix may come within the same second) are tried again, but not before
 * ACCESS_RETRY_MS have passed:
 * InstallAccessCache() runs on every pass of the main loop, which comes
 * with every client, and a whole install on every pass while the cause
 * lasts (a full disk) took the main process from the clients.  The main
 * loop sleeps no longer than the wait (AccessRetryMs()).  A busy lock is
 * not a failure: its renames are still tried on every pass.
 */
#define ACCESS_RETRY_MS	5000
static double AccessRetryAt = 0;	/* MonoMs(): no new try before; 0: none due */

static void
AccessInstallFailed(void)
{
    Access_LastUpdate = 0;
    AccessRetryAt = MonoMs() + ACCESS_RETRY_MS;
}

/*
 * AccessRetryMs() - the milliseconds the main loop may sleep, at most
 * maxMs, so that the next try of a failed install is not late.
 */
int
AccessRetryMs(int maxMs)
{
    double left;

    if (AccessRetryAt == 0)
	return(maxMs);
    left = AccessRetryAt - MonoMs();
    if (left < 1 || left > ACCESS_RETRY_MS)
	return(1);	/* due (InstallAccessCache() clears it) */
    return((left < maxMs) ? (int)left + 1 : maxMs);
}

/*
 * linkRefused() - did link() fail because this file cannot get a hard link
 * here, rather than for a passing reason: a file system without hard links
 * (EPERM, EOPNOTSUPP or ENOTSUP, which may be the same), a file the process
 * may not link (Linux fs.protected_hardlinks for a file of another user, an
 * immutable file: EPERM), the two names on different mounts (EXDEV, as
 * for a cache file that is a bind mount), too many links (EMLINK).
 * RenameAccessCache() then copies the file instead.
 */
static int
linkRefused(int e)
{
#ifdef EPERM
    if (e == EPERM)
	return(1);
#endif
#ifdef EOPNOTSUPP
    if (e == EOPNOTSUPP)
	return(1);
#endif
#ifdef ENOTSUP
    if (e == ENOTSUP)
	return(1);
#endif
#ifdef EXDEV
    if (e == EXDEV)
	return(1);
#endif
#ifdef EMLINK
    if (e == EMLINK)
	return(1);
#endif
    return(0);
}

/*
 * CopyAccessCacheOld() - keep the cache file path as old by copying it,
 * where it cannot be hard linked: the copy is written to old.tmp in the
 * same directory (mode 0600, as the cache files, see CreateAccessCache())
 * and renamed to old when it is whole.  Returns 0 when done; -1 with errno
 * set on any failure (also when path is not a regular file), and then
 * old.tmp is removed and old is not there.
 * The caller holds the exclusive access lock and has removed old.
 */
static int
CopyAccessCacheOld(const char *path, const char *old)
{
    char tmp[PATH_MAX];
    char buf[8192];
    struct stat st;
    int in;
    int out = -1;
    int made = 0;
    int e;

    if (snprintf(tmp, sizeof(tmp), "%s.tmp", old) >= (int)sizeof(tmp)) {
	errno = ENAMETOOLONG;
	return(-1);
    }
    if ((in = open(path, O_RDONLY)) < 0)
	return(-1);
    if (fstat(in, &st) < 0)
	goto failed;
    if (!S_ISREG(st.st_mode)) {
	errno = S_ISDIR(st.st_mode) ? EISDIR : EINVAL;	/* not a cache file */
	goto failed;
    }
    /* a temporary left by a crash would stop O_EXCL */
    if (unlink(tmp) < 0 && errno != ENOENT)
	goto failed;
    if ((out = open(tmp, O_WRONLY|O_CREAT|O_EXCL, 0600)) < 0)
	goto failed;
    made = 1;
    if (fchmod(out, 0600) < 0)
	goto failed;
    for (;;) {
	ssize_t n = read(in, buf, sizeof(buf));

	if (n < 0) {
	    if (errno == EINTR)
		continue;
	    goto failed;
	}
	if (n == 0)
	    break;
	if (WriteAll(out, buf, n) < 0)
	    goto failed;
    }
    e = close(out);
    out = -1;
    if (e < 0)
	goto failed;
    close(in);
    in = -1;
    if (rename(tmp, old) < 0)
	goto failed;
    return(0);
failed:
    e = errno;
    if (out >= 0)
	close(out);
    if (in >= 0)
	close(in);
    if (made)
	unlink(tmp);
    errno = e;
    return(-1);
}

/*
 * The lock file's time after the last stamp this process wrote
 * (AccessStampAdvance()); AccessStampKept: there is one.  AccessStampUnread:
 * the time of the last stamp written could not be read back; the next
 * install reads it before it replaces any file (AccessStampBeforeWrite()),
 * and installs nothing until it could.
 */
static int AccessStampKept = 0;
static CacheStamp AccessStampLast;
static int AccessStampUnread = 0;

/* count the time sec.nsec as the last stamp, if it is later */
static void
accessStampRaise(time_t sec, long nsec)
{
    CacheStamp cs;

    cs.cs_Sec = sec;
    cs.cs_Nsec = nsec;
    if (!AccessStampKept || cacheStampLater(&cs, &AccessStampLast)) {
	AccessStampLast.cs_Sec = sec;
	AccessStampLast.cs_Nsec = nsec;
	AccessStampKept = 1;
    }
}

/*
 * AccessStampAdvance() - after the stamp write of RenameAccessCache(): make
 * the time of the lock file tfp later than that of every stamp this process
 * wrote before.  The running processes load a new set only when the lock
 * file's stamp (time, size, inode) changed (ReadAccessCache()), and the
 * write changes only its time.  The kernel takes that time from a clock
 * that moves in ticks of a few milliseconds (later under load), so a second
 * install within the same tick left the stamp as it was, and the running
 * processes kept the set before it until a later install.
 *
 * A time that is not later than the last one (the same tick, or a clock
 * that has not caught up with a time set here) is set to the last one plus
 * 1 ms with futimens(), or plus 1 s or 2 s where the file system keeps
 * coarser times; each try is checked with fstat().  Later, not only
 * different: a process that missed installs may still hold any earlier
 * stamp.  After the clock stepped back, the times stay ahead of it until it
 * catches up, which the readers do not mind (any change is a new set).
 *
 * Returns 0, or -1 when the time could not be read back or made later
 * (logged): the caller tries the install again (AccessInstallFailed(), 5 s
 * later, so in a later tick), so that the processes that kept the set
 * before still get this one.  Whatever time stays on disk is counted as
 * the last stamp all the same, as a process may have loaded it: the time
 * set here (the file system may only cut it), or, when the time could not
 * be read back after the write, this host's clock now.  Where the file
 * system sets a written file's time at the write (Linux, a local file
 * system), that time came from the clock and is not later.  BSD FFS/UFS
 * set it only at the next stat or inode update, by any process, from the
 * clock of that moment, so it can be later: the next install reads it
 * before its write (AccessStampBeforeWrite()).  Without futimens()
 * (POSIX.1-2008, with UTIME_OMIT) the time is left as the write made it.
 */
static int
AccessStampAdvance(int tfp)
{
#ifdef UTIME_OMIT
    static const long step[3] = { 1000000L, 1000000000L, 2000000000L };	/* ns */
    char path[PATH_MAX];
    struct stat st;
    CacheStamp cs;
    int i;

    /* a copy: logit() may expand the log file's name into the same buffer */
    snprintf(path, sizeof(path), "%s", PatDbExpand(DRAccessLockPat));
    if (fstat(tfp, &st) < 0) {
	struct timespec now;

	logit(LOG_ERR, "Unable to stat %s after writing its stamp (%s), access cache install tried again",
	    path, strerror(errno));
	if (clock_gettime(CLOCK_REALTIME, &now) == 0)
	    accessStampRaise(now.tv_sec, now.tv_nsec);
	AccessStampUnread = 1;
	return(-1);
    }
    cacheStampOf(&st, &cs);
    for (i = 0; AccessStampKept && !cacheStampLater(&cs, &AccessStampLast); ++i) {
	struct timespec ts[2];
	long long ns;

	if (i == 3) {
	    logit(LOG_ERR, "Unable to move the time of %s past its last stamp, access cache install tried again",
		path);
	    return(-1);
	}
	ns = (long long)AccessStampLast.cs_Nsec + step[i];
	ts[0].tv_sec = 0;
	ts[0].tv_nsec = UTIME_OMIT;
	ts[1].tv_sec = AccessStampLast.cs_Sec + (time_t)(ns / 1000000000LL);
	ts[1].tv_nsec = (long)(ns % 1000000000LL);
	if (futimens(tfp, ts) < 0) {
	    /* the time stays as read: not later than the last stamp */
	    logit(LOG_ERR, "Unable to set the time of %s (%s), access cache install tried again",
		path, strerror(errno));
	    return(-1);
	}
	if (fstat(tfp, &st) < 0) {
	    logit(LOG_ERR, "Unable to stat %s after setting its time (%s), access cache install tried again",
		path, strerror(errno));
	    accessStampRaise(ts[1].tv_sec, ts[1].tv_nsec);
	    return(-1);
	}
	cacheStampOf(&st, &cs);
    }
    AccessStampLast = cs;
    AccessStampKept = 1;
#else
    (void)tfp;
#endif
    return(0);
}

/*
 * AccessStampBeforeWrite() - in RenameAccessCache(), once it holds the
 * exclusive lock and before it replaces any file, when the time of the
 * last stamp could not be read back after its write (AccessStampUnread,
 * AccessStampAdvance()): count the time the lock file tfp has now as a
 * stamp before the one to be written, if it is later than the last one,
 * as the running processes can have loaded it.  Only this process writes
 * the lock file, under that lock, so the time stays until its write.
 * Where the file system sets a written file's time only at its next stat
 * or inode update (BSD FFS/UFS), that time is known only now and can be
 * later than the clock read then.  (A time the file got after that stamp,
 * such as from a truncation, is not earlier than it.)
 * Otherwise the last stamp is the time read back after the write, which
 * a time set on the file by other means does not change.
 *
 * Returns 0, or -1 when that time cannot be read (logged): the caller
 * replaces no file and writes no stamp, as it could not be made sure to
 * be later than the one not known, and the install is tried again
 * (AccessInstallFailed()).
 */
static int
AccessStampBeforeWrite(int tfp)
{
#ifdef UTIME_OMIT
    struct stat st;

    if (!AccessStampUnread)
	return(0);
    if (fstat(tfp, &st) < 0) {
	char path[PATH_MAX];
	int e = errno;

	/* a copy: logit() may expand the log file's name into the same buffer */
	snprintf(path, sizeof(path), "%s", PatDbExpand(DRAccessLockPat));
	logit(LOG_ERR, "Unable to stat %s before writing its stamp (%s), access cache install tried again",
	    path, strerror(e));
	return(-1);
    }
    accessStampRaise(st.st_mtime, ST_MTIME_NSEC(&st));
    AccessStampUnread = 0;
#else
    (void)tfp;
#endif
    return(0);
}

static int
RenameAccessCache(void)
{
    const char *pats[5];
    char newbuf[PATH_MAX];
    char oldbuf[5][PATH_MAX];
    int saved[5];
    int copied = 0;			/* <name>.old copies made, not links */
    int copiedIdx = 0;			/* the first of them (pats[]) */
    int copiedErr = 0;			/* its link() error */
    int tfp;
    int i;
    int r = 1;

    for (i = 0; i < 5; ++i)
	oldbuf[i][0] = 0;

    pats[0] = DRVserverCachePat;
    pats[1] = DRGroupCachePat;
    pats[2] = DRAuthCachePat;
    pats[3] = DRReaderCachePat;
    pats[4] = DRAccessCachePat;

    if ((tfp = open(PatDbExpand(DRAccessLockPat), O_RDWR|O_CREAT, 0600)) < 0) {
	logit(LOG_CRIT, "Cannot create access lock %s",
		PatDbExpand(DRAccessLockPat));
	return(-1);
    }
    if (xflock(tfp, XLOCK_EX|XLOCK_NB) < 0) {
	int busy = (errno == EAGAIN || errno == EACCES || errno == EWOULDBLOCK);

	if (DebugOpt)
	    printf("Unable to obtain access lock (%s)\n", strerror(errno));
	close(tfp);
	return(busy ? 0 : -1);
    }
    /*
     * After a stamp whose time could not be read back, that time is read
     * first (AccessStampBeforeWrite()).  When it cannot be read, no file is
     * replaced and no stamp written: the set in place stays with its stamp,
     * for the running processes and a process that loads for the first
     * time alike, and the install is tried again.
     */
    if (AccessStampBeforeWrite(tfp) < 0)
	r = -1;
    /*
     * The five files are one set: a reader must never load new files next
     * to old ones (a readerdef naming a group list the old cache.groupdef
     * does not have gets the first list).  Keep each file in use as
     * <name>.old, a hard link or, where link() says the file cannot be
     * linked there (linkRefused()), a copy; when a rename fails, put back
     * the files already renamed, write no stamp, and the readers keep the
     * set they have.  The put-back renames <name>.old over the name either
     * way; a copy has another inode, which nothing compares (a process
     * that has the file open or mapped keeps the old inode).  Only a file
     * that is not there needs no <name>.old: when one cannot be made,
     * nothing is renamed.  (A crash in the middle of the renames is not
     * covered: that would need a journal.)
     */
    for (i = 0; i < 5 && r > 0; ++i) {
	snprintf(oldbuf[i], sizeof(oldbuf[i]), "%s.old", PatDbExpand(pats[i]));
	saved[i] = 0;
	if (unlink(oldbuf[i]) < 0 && errno != ENOENT) {
	    logit(LOG_CRIT, "Unable to remove %s (%s), access cache not installed",
		oldbuf[i], strerror(errno));
	    r = -1;
	} else if (link(PatDbExpand(pats[i]), oldbuf[i]) == 0) {
	    saved[i] = 1;
	} else if (errno != ENOENT) {
	    int e = errno;
	    int nolinks = 0;

	    if (linkRefused(e)) {
		int ce;

		if (CopyAccessCacheOld(PatDbExpand(pats[i]), oldbuf[i]) == 0) {
		    saved[i] = 1;
		    if (copied++ == 0) {
			copiedIdx = i;
			copiedErr = e;
		    }
		    continue;
		}
		ce = errno;	/* before the arguments are evaluated */
		logit(LOG_CRIT, "Unable to copy %s to %s (%s)",
		    PatDbExpand(pats[i]), oldbuf[i], strerror(ce));
	    }
#ifdef EPERM
	    nolinks = nolinks || e == EPERM;
#endif
#ifdef EOPNOTSUPP
	    nolinks = nolinks || e == EOPNOTSUPP;
#endif
#ifdef ENOTSUP
	    nolinks = nolinks || e == ENOTSUP;
#endif
	    /*
	     * no link, and no copy (tried only after linkRefused() errors:
	     * any other, such as EIO, may be passing).  EPERM and EOPNOTSUPP
	     * have more than one cause: a file system without hard links
	     * (FAT, some SMB/FUSE mounts), a cache file the process may not
	     * link (Linux fs.protected_hardlinks for a file of another user,
	     * an immutable file), a directory in the place of a cache file;
	     * the hint names what to check, not one cause.
	     */
	    logit(LOG_CRIT, "Unable to link %s to %s (%s), access cache not installed%s",
		PatDbExpand(pats[i]), oldbuf[i], strerror(e),
		nolinks ? ": every install after the first needs a hard link to each cache file in the db directory"
		    " (check that the file system supports hard links and that the ownership, permissions and attributes of the cache files allow them)" : "");
	    r = -1;
	}
    }
    if (copied > 0) {
	/* once per install: on a file system without hard links, every one */
	logit(LOG_NOTICE, "Copied %s to %s, it cannot be hard linked (%s)%s",
	    PatDbExpand(pats[copiedIdx]), oldbuf[copiedIdx], strerror(copiedErr),
	    (copied > 1) ? ", and other access cache files the same way" : "");
    }
    for (i = 0; i < 5 && r > 0; ++i) {
	snprintf(newbuf, sizeof(newbuf), "%s.new", PatDbExpand(pats[i]));
	if (rename(newbuf, PatDbExpand(pats[i])) < 0) {
	    /* the caller builds and installs the files again */
	    logit(LOG_CRIT, "Unable to rename %s to %s (%s)",
		newbuf, PatDbExpand(pats[i]), strerror(errno));
	    r = -1;
	    break;
	}
    }
    if (r < 0 && i < 5) {
	int bad = 0;
	int j;

	/* i: the rename that failed (or 0 when a link failed: nothing to do) */
	for (j = 0; j < i; ++j) {
	    /* without a <name>.old there was no file in use: remove the new one */
	    if (saved[j] ? rename(oldbuf[j], PatDbExpand(pats[j])) < 0 :
			(unlink(PatDbExpand(pats[j])) < 0 && errno != ENOENT)) {
		logit(LOG_CRIT, "Unable to put back %s (%s)",
		    PatDbExpand(pats[j]), strerror(errno));
		bad = 1;
	    }
	}
	if (bad) {
	    /*
	     * No set at all rather than a mixed one.  The lock file goes
	     * first: a reader loads nothing without it, and one that waited
	     * for our lock sees it removed.  The running processes keep
	     * their maps, a new one refuses clients until an install works.
	     */
	    if (unlink(PatDbExpand(DRAccessLockPat)) < 0 && errno != ENOENT) {
		/* an empty lock file is not loaded either (ReadAccessCache()) */
		logit(LOG_CRIT, "Unable to remove %s (%s), emptying it",
		    PatDbExpand(DRAccessLockPat), strerror(errno));
		if (ftruncate(tfp, 0) < 0)
		    logit(LOG_CRIT, "Unable to empty %s (%s): a new process may load a mixed access cache",
			PatDbExpand(DRAccessLockPat), strerror(errno));
	    }
	    for (j = 0; j < 5; ++j) {
		if (unlink(PatDbExpand(pats[j])) < 0 && errno != ENOENT)
		    logit(LOG_CRIT, "Unable to remove %s (%s)",
			PatDbExpand(pats[j]), strerror(errno));
	    }
	    logit(LOG_CRIT, "access cache files removed: they were not one set");
	}
    }
    for (i = 0; i < 5; ++i) {
	if (oldbuf[i][0])
	    unlink(oldbuf[i]);
    }

    /*
     * The stamp announces the new set to the running processes.  When it
     * cannot be written, the install is tried again (AccessInstallFailed()).
     * Meanwhile: after an empty first stamp nothing is loaded; after a
     * failed later stamp the running processes keep the old set (the
     * stamp did not change), but a process that loads for the first time
     * can load the new files, which are a whole set.  A written stamp is
     * made later than the one before (AccessStampAdvance()), under the lock;
     * when that cannot be made sure, the install is tried again as well.
     * After a stamp whose time could not be read back, the time the lock
     * file had when the lock was taken counts as one before
     * (AccessStampBeforeWrite(), above).
     */
    if (r > 0 && WriteAll(tfp, &tfp, 1) < 0) {
	logit(LOG_CRIT, "Unable to write %s (%s), access cache not announced",
	    PatDbExpand(DRAccessLockPat), strerror(errno));
	r = -1;
    }
    if (r > 0 && AccessStampAdvance(tfp) < 0)
	r = -1;
    xflock(tfp, XLOCK_UN);
    if (close(tfp) < 0 && r > 0) {
	/*
	 * The stamp was written: the set is announced.  A failed close()
	 * may still mean the write did not reach the disk (NFS, I/O error),
	 * so the install is tried again all the same.
	 */
	logit(LOG_CRIT, "Unable to close %s after writing its stamp (%s), access cache install tried again",
	    PatDbExpand(DRAccessLockPat), strerror(errno));
	r = -1;
    }
    return(r);
}

/*
 * The group list, authdef and vserverdef names of a readerdef, checked against
 * the definitions once all of dreader.access is read: a definition may come
 * after the readerdef using it.
 */
typedef struct GroupListRef {
    char gl_Reader[DEFNAMELEN];
    char gl_Names[3][DEFNAMELEN];	/* groups, listgroups, postgroups */
    char gl_Auth[DEFNAMELEN];		/* auth */
    char gl_Vserver[DEFNAMELEN];	/* vserver */
    int gl_Line;			/* of the readerdef line */
} GroupListRef;

/* the readerdef name of an access line, checked in the same way */
typedef struct AccessRef {
    char ar_Reader[DEFNAMELEN];
    int ar_Line;
} AccessRef;

/*
 * A readerdef that names a group list no groupdef defines is an error (D-164):
 * looked up at login, the first list (usually everything) was used for it.
 * "DEFAULT", the readerdef default, is always there: the groupdef of that name
 * or the built-in list of every group.
 * Returns the number of unknown names, each logged.
 */
static int
checkGroupListRefs(GroupListRef *refs, int nrefs, char **names, int nnames)
{
    static const char *opts[3] = { "groups", "listgroups", "postgroups" };
    int bad = 0;
    int i;
    int k;
    int j;

    for (i = 0; i < nrefs; ++i) {
	for (k = 0; k < 3; ++k) {
	    const char *name = refs[i].gl_Names[k];

	    if (strcmp(name, "DEFAULT") == 0)
		continue;
	    for (j = 0; j < nnames; ++j)
		if (strcmp(name, names[j]) == 0)
		    break;
	    if (j < nnames)
		continue;
	    /* the copy groups makes of itself is reported with groups only */
	    if (k > 0 && strcmp(name, refs[i].gl_Names[0]) == 0)
		continue;
	    logit(LOG_ERR, "dreader.access: readerdef %s (line %d): %s %s is not a groupdef",
		    refs[i].gl_Reader, refs[i].gl_Line, opts[k], name);
	    ++bad;
	}
    }
    return(bad);
}

/* is name one of the definitions?  DEFAULT is always there, as above */
static int
isDefName(const char *name, char **names, int nnames)
{
    int j;

    if (strcmp(name, "DEFAULT") == 0)
	return(1);
    for (j = 0; j < nnames; ++j)
	if (strcmp(name, names[j]) == 0)
	    return(1);
    return(0);
}

/*
 * The same for the names of the authdef (D-512) and the vserverdef (D-529):
 * SetAuthDetails() took the first authdef for one that is not there, normally
 * the built-in DEFAULT, which asks for no login.
 */
static int
checkReaderRefs(GroupListRef *refs, int nrefs, char **auNames, int nau, char **vsNames, int nvs)
{
    int bad = 0;
    int i;

    for (i = 0; i < nrefs; ++i) {
	if (!isDefName(refs[i].gl_Auth, auNames, nau)) {
	    logit(LOG_ERR, "dreader.access: readerdef %s (line %d): auth %s is not an authdef",
		    refs[i].gl_Reader, refs[i].gl_Line, refs[i].gl_Auth);
	    ++bad;
	}
	if (!isDefName(refs[i].gl_Vserver, vsNames, nvs)) {
	    logit(LOG_ERR, "dreader.access: readerdef %s (line %d): vserver %s is not a vserverdef",
		    refs[i].gl_Reader, refs[i].gl_Line, refs[i].gl_Vserver);
	    ++bad;
	}
    }
    return(bad);
}

/*
 * And for the readerdef of an access line (D-529): the clients of the line got
 * the rights of the readerdef DEFAULT.
 */
static int
checkAccessRefs(AccessRef *refs, int nrefs, char **rdNames, int nrd)
{
    int bad = 0;
    int i;

    for (i = 0; i < nrefs; ++i) {
	if (isDefName(refs[i].ar_Reader, rdNames, nrd))
	    continue;
	logit(LOG_ERR, "dreader.access: access in line %d: readerdef \"%s\" is not defined",
		refs[i].ar_Line, refs[i].ar_Reader);
	++bad;
    }
    return(bad);
}

/*
 * addDefName() - add the name of a definition to the list for the checks
 * above.  Returns -1 without memory for it.
 */
static int
addDefName(char ***names, int *count, const char *name)
{
    char **n = realloc(*names, (*count + 1) * sizeof(*n));

    if (n != NULL)
	*names = n;
    if (n == NULL || (n[*count] = strdup(name)) == NULL)
	return(-1);
    ++*count;
    return(0);
}

static void
freeDefNames(char **names, int count)
{
    while (count > 0)
	free(names[--count]);
    free(names);
}

/*
 * freeGroupDef() - free the name and the patterns of a groupdef that is
 * written to its cache file, or that has no "end".
 */
static void
freeGroupDef(GroupDef *gd)
{
    struct GroupList *gp;

    while ((gp = gd->gr_Groups) != NULL) {
	gd->gr_Groups = gp->next;
	zfreeStr(&DnsMemPool, &gp->group);
	zfree(&DnsMemPool, gp, sizeof(GroupList));
    }
    zfreeStr(&DnsMemPool, &gd->gr_Name);
    bzero(gd, sizeof(*gd));
}

/*
 * trimNameValue() - take the white space after a name, a group pattern or the
 * address of an interface off its value.  It was kept, and "group !alt.binaries* " matched no group, so
 * the groups it leaves out were allowed (D-515).  A "# note" after a group
 * pattern goes too: no group name has white space in it.  Other values stay as
 * they are: a password may end in a blank, and a "#" may be part of a name.
 */
static void
trimNameValue(const char *opt, char *val)
{
    static const char *names[] = { "group", "vserverdef", "groupdef", "authdef",
		"readerdef", "groups", "listgroups", "postgroups", "auth",
		"vserver", "access", "interface", NULL };
    size_t len = strlen(val);
    int i;

    for (i = 0; names[i] != NULL; ++i)
	if (strcmp(opt, names[i]) == 0)
	    break;
    if (names[i] == NULL)
	return;
    if (strcmp(opt, "group") == 0) {
	size_t n;

	for (n = 1; n < len; ++n)
	    if (val[n] == '#' && isspace((unsigned char)val[n - 1]))
		len = n;
    }
    while (len > 0 && isspace((unsigned char)val[len - 1]))
	--len;
    if (val[len] != 0)
	val[len] = 0;
}

/*
 * optWord() - the word of a line, for a message that says it is not known or
 * has no value: only its first letters and digits, as the rest can be a value
 * ("pass=secret").  The word is cut in place.
 */
static char *
optWord(char *opt)
{
    char *p = opt;

    while (isalnum((unsigned char)*p))
	++p;
    *p = 0;
    return(opt);
}

void
InstallAccessCache(void) {
    struct stat st;
    char buf[1024];
    int linecount = 0;
    FILE *fp;
    FILE *vsf;
    FILE *grf;
    FILE *auf;
    FILE *rdf;
    FILE *raf;
    char *opt;
    char *val;
    Vserver vserver;
    GroupDef groupdef;
    AuthDef authdef;
    ReaderDef readerdef;
    GroupList *groupptr = NULL;
    AccessDef accessdef;
    int copt = OPT_NONE;
    int parseError = 0;	/* bad file content, as opposed to a transient failure */
    int writeError = 0;	/* a cache file could not be written */
    int readError = 0;	/* dreader.access could not be read to its end */
    int readErrno = 0;
    int postTrailerWarned = 0;	/* one obsolete-option warning per file read */
    int spoolHeadersWarned = 0;	/* the same for spoolheaders */
    int skiptail = 0;	/* the rest of a line longer than buf */
    GroupListRef *glRefs = NULL;	/* the names in the readerdefs */
    int glRefCount = 0;
    AccessRef *acRefs = NULL;	/* the readerdef names in the access lines */
    int acRefCount = 0;
    char **grNames = NULL;	/* the groupdef names */
    int grNameCount = 0;
    char **auNames = NULL;	/* the authdef names */
    int auNameCount = 0;
    char **rdNames = NULL;	/* the readerdef names */
    int rdNameCount = 0;
    char **vsNames = NULL;	/* the vserverdef names */
    int vsNameCount = 0;
    int vsAccessFile = 0;	/* an interface has access lines in an accessfile */
    int rdLine = 0;		/* line of the current definition */
    time_t seen;
    char vsnewbuf[PATH_MAX];
    char grnewbuf[PATH_MAX];
    char aunewbuf[PATH_MAX];
    char rdnewbuf[PATH_MAX];
    char ranewbuf[PATH_MAX];

    /* the last build is waiting for its renames */
    if (AccessRenamePending) {
	switch (RenameAccessCache()) {
	case 0:
	    AccessRenameWaits();
	    return;
	case -1:
	    AccessRenamePending = 0;
	    AccessInstallFailed();
	    return;
	}
	AccessRenamePending = 0;
    }

    if (AccessRetryAt != 0) {
	double left = AccessRetryAt - MonoMs();

	/* more than the whole wait left: the clock went back (no monotonic one) */
	if (left > 0 && left <= ACCESS_RETRY_MS)
	    return;
	AccessRetryAt = 0;
    }

    /*
     * Rebuild when dreader.access changed in any way, not only when it got
     * newer: restoring an older copy (cp -p, a backup) must take effect.
     * The mtime is compared with its nanoseconds where struct stat has
     * them: in whole seconds, an edit in place that kept the size, within
     * the second of the last read, was not rebuilt.  (Within one tick of
     * the kernel's file time clock, or where the file system keeps whole
     * seconds, such an edit still looks unchanged.)
     */
    if ((stat(PatLibExpand(DReaderAccessPat), &st) == 0) &&
		Access_LastUpdate != 0 &&
		st.st_mtime == Access_LastUpdate &&
		ST_MTIME_NSEC(&st) == Access_LastNsec &&
		st.st_size == Access_LastSize &&
		st.st_ino == Access_LastIno)
	return;

    logit(LOG_INFO, "Installing access cache");
#ifndef REJECT_DB
    if (AccessStart)
	rejectDbUnchecked();
#endif

    seen = time(NULL);	/* when we read the file, for the settled check at the parse-error bail */
    if ((fp = fopen(PatLibExpand(DReaderAccessPat), "r")) == NULL) {
	logit(LOG_CRIT, "Unable to open %s (%s)",
			PatLibExpand(DReaderAccessPat), strerror(errno));
	AccessInstallFailed();
	return;
    }
    if (fstat(fileno(fp), &st) != 0) {
	logit(LOG_CRIT, "Unable to stat %s (%s)",
			PatLibExpand(DReaderAccessPat), strerror(errno));
	fclose(fp);
	AccessInstallFailed();
	return;
    }
    Access_LastUpdate = st.st_mtime;
    Access_LastNsec = ST_MTIME_NSEC(&st);
    Access_LastSize = st.st_size;
    Access_LastIno = st.st_ino;

    /*
     * The cache files hold what dreader.access holds, among it the AUTHINFO
     * passwords, cryptpw and the Cancel-Lock secrets: only the news user may
     * read them, even with a lax umask.
     */
    snprintf(vsnewbuf, sizeof(vsnewbuf), "%s.new",
				PatDbExpand(DRVserverCachePat));
    snprintf(grnewbuf, sizeof(grnewbuf), "%s.new",
				PatDbExpand(DRGroupCachePat));
    snprintf(aunewbuf, sizeof(aunewbuf), "%s.new",
				PatDbExpand(DRAuthCachePat));
    snprintf(rdnewbuf, sizeof(rdnewbuf), "%s.new",
				PatDbExpand(DRReaderCachePat));
    snprintf(ranewbuf, sizeof(ranewbuf), "%s.new",
				PatDbExpand(DRAccessCachePat));

    if ((vsf = CreateAccessCache(vsnewbuf, ACCESS_CACHE_VSERVER)) == NULL) {	logit(LOG_CRIT, "Unable to create %s (%s)", vsnewbuf, strerror(errno));
	fclose(fp);
	AccessInstallFailed();
	return;
    }
    if ((grf = CreateAccessCache(grnewbuf, ACCESS_CACHE_GROUPS)) == NULL) {	logit(LOG_CRIT, "Unable to create %s (%s)", grnewbuf, strerror(errno));
	fclose(fp);
	fclose(vsf);
	AccessInstallFailed();
	return;
    }
    if ((auf = CreateAccessCache(aunewbuf, ACCESS_CACHE_AUTH)) == NULL) {	logit(LOG_CRIT, "Unable to create %s (%s)", aunewbuf, strerror(errno));
	fclose(fp);
	fclose(vsf);
	fclose(grf);
	AccessInstallFailed();
	return;
    }
    if ((rdf = CreateAccessCache(rdnewbuf, ACCESS_CACHE_READER)) == NULL) {	logit(LOG_CRIT, "Unable to create %s (%s)", rdnewbuf, strerror(errno));
	fclose(fp);
	fclose(vsf);
	fclose(grf);
	fclose(auf);
	AccessInstallFailed();
	return;
    }

    if ((raf = CreateAccessCache(ranewbuf, ACCESS_CACHE_ACCESS)) == NULL) {	logit(LOG_CRIT, "Unable to create %s (%s)", ranewbuf, strerror(errno));
	fclose(fp);
	fclose(vsf);
	fclose(grf);
	fclose(auf);
	fclose(rdf);
	AccessInstallFailed();
	return;
    }

    /* The first entry is the default */

    bzero(&vserver, sizeof(vserver));
    vserver.vs_Rfc5537 = 1;
    strcpy(vserver.vs_Name, "DEFAULT");
    if (defaultValue(vserver.vs_HostName, sizeof(vserver.vs_HostName),
		DOpts.ReaderHostName, "readerhostname (or hostname, dreaderd -h)") < 0)
	parseError = 1;
    snprintf(vserver.vs_ClusterName, sizeof(vserver.vs_ClusterName), "%s", vserver.vs_HostName);
    if (defaultValue(vserver.vs_PostPath, sizeof(vserver.vs_PostPath),
		DOpts.ReaderPathHost, "readerpath (or path, dreaderd -p)") < 0)
	parseError = 1;
    if (defaultValue(vserver.vs_NewsAdm, sizeof(vserver.vs_NewsAdm),
		DOpts.NewsAdmin, "newsadmin (or dreaderd -A)") < 0)
	parseError = 1;
    fwrite(&vserver, sizeof(vserver), 1, vsf);

    fwrite("DEFAULT\0", 8, 1, grf);
    groupdef.gr_Count = 1;
    fwrite("1\0", 2, 1, grf);
    fwrite("*\0", 2, 1, grf);

    bzero(&authdef, sizeof(authdef));
    strcpy(authdef.au_Name, "DEFAULT");
    fwrite(&authdef, sizeof(authdef), 1, auf);

    bzero(&readerdef, sizeof(readerdef));
    readerdef.rd_MaxConnPerHost = -1;	/* not set: READER_MAXCONNPERHOST */
    strcpy(readerdef.rd_Name, "DEFAULT");
    strcpy(readerdef.rd_Auth, "DEFAULT");
    strcpy(readerdef.rd_Groups, "DEFAULT");
    strcpy(readerdef.rd_ListGroups, "DEFAULT");
    strcpy(readerdef.rd_PostGroups, "DEFAULT");
    strcpy(readerdef.rd_Vserver, "DEFAULT");
    fwrite(&readerdef, sizeof(readerdef), 1, rdf);

    while (fgets(buf, sizeof(buf), fp) != NULL) {
	/*
	 * A line that did not fit in buf is not parsed in pieces: the
	 * tail would be read as a line of its own.
	 */
	int partial = 0;
	size_t blen = strlen(buf);

	if (blen > 0 && buf[blen - 1] != '\n') {
	    int c = getc(fp);

	    if (c != EOF) {
		ungetc(c, fp);
		partial = 1;
	    }
	}
	if (skiptail) {
	    skiptail = partial;
	    continue;
	}
	skiptail = partial;
	linecount++;
	if (partial) {
	    const char *q = buf;

	    while (isspace((unsigned char)*q))
		q++;
	    if (*q != '#') {
		logit(LOG_ERR, "dreader.access: line %d is longer than %d bytes",
			linecount, (int)sizeof(buf) - 2);
		parseError = 1;
	    }
	    continue;
	}
	opt = buf;
	while (isspace((unsigned char)*opt))
	    opt++;
	opt = strtok(opt, " \t\n");
	if (opt == NULL || *opt == '#' || *opt == '\n' || *opt == '\0')
	    continue;
	val = strtok(NULL, "\n");
	if (val == NULL || *val == '#')
	    val = "";
	else
	    while (isspace((unsigned char)*val))
		val++;
	trimNameValue(opt, val);

	if (copt != OPT_NONE && (strcmp(opt, "vserverdef") == 0 ||
		strcmp(opt, "groupdef") == 0 || strcmp(opt, "authdef") == 0 ||
		strcmp(opt, "readerdef") == 0 || strcmp(opt, "access") == 0)) {
	    logit(LOG_ERR, "dreader.access: the definition in line %d has no 'end'", rdLine);
	    parseError = 1;
	    if (copt == OPT_GROUPS)
		freeGroupDef(&groupdef);
	    copt = OPT_NONE;
	}
	if (strcmp(opt, "end") == 0) {
	    switch (copt) {
		case OPT_NONE:
		    logit(LOG_ERR, "dreader.access: Found 'end' without define in line %d", linecount);
		    parseError = 1;
		    break;
		case OPT_VSERVER:
		    /*
		     * A vserverdef without hostname (or with "hostname
		     * DEFAULT") serves as the host dreaderd runs as (-h,
		     * else the system's host name), as the built-in DEFAULT
		     * does: "vserverdef" starts from an empty definition,
		     * which gave an empty name in the banner, Path and Xref.
		     * Without a newsadmin line the newsadmin is news@hostname:
		     * dreaderd's own (-A, else news@ the -h host) for a block
		     * that took the -h host, news@<its hostname> for a block
		     * that names its own host.  "newsadmin none" leaves it
		     * empty: no address in the banner and refusals.
		     */
		    {
			int defHost = 0;

			if ((!*vserver.vs_HostName ||
			    strcmp(vserver.vs_HostName, "DEFAULT") == 0) &&
			    DOpts.ReaderHostName != NULL) {
			    diablo_strlcpy(vserver.vs_HostName, DOpts.ReaderHostName,
					sizeof(vserver.vs_HostName), sizeof(vserver.vs_HostName));
			    defHost = 1;
			}
			if (strcasecmp(vserver.vs_NewsAdm, "none") == 0) {
			    vserver.vs_NewsAdm[0] = 0;
			} else if (*vserver.vs_NewsAdm) {
			    ;
			} else if (defHost) {
			    if (DOpts.NewsAdmin != NULL)
				diablo_strlcpy(vserver.vs_NewsAdm, DOpts.NewsAdmin,
					sizeof(vserver.vs_NewsAdm), sizeof(vserver.vs_NewsAdm));
			} else if (*vserver.vs_HostName &&
			    strcmp(vserver.vs_HostName, "DEFAULT") != 0) {
			    /* a cut address is another one: none then */
			    if (snprintf(vserver.vs_NewsAdm, sizeof(vserver.vs_NewsAdm),
				    "news@%s", vserver.vs_HostName) >=
				    (int)sizeof(vserver.vs_NewsAdm)) {
				vserver.vs_NewsAdm[0] = 0;
				logit(LOG_WARNING, "dreader.access: vserverdef %s: news@%s is too long for the default newsadmin, none set",
					vserver.vs_Name, vserver.vs_HostName);
			    }
			}
		    }
		    if (!*vserver.vs_ClusterName)
			diablo_strlcpy(vserver.vs_ClusterName, vserver.vs_HostName,
					sizeof(vserver.vs_ClusterName), sizeof(vserver.vs_ClusterName));
		    {
			int i, j;

			for (i = 0; i < CANLOCK_MAXSECRETS; ++i)
			    for (j = 0; j < CANLOCK_MAXSECRETS; ++j)
				if (vserver.vs_CanLockUser[i][0] &&
				    strcmp(vserver.vs_CanLockUser[i], vserver.vs_CanLockAdmin[j]) == 0) {
				    logit(LOG_ERR, "dreader.access: vserverdef %s: a canlockuser secret is also a canlockadmin secret, they must differ",
						vserver.vs_Name);
				    parseError = 1;
				}
		    }
		    if (*vserver.vs_AccessFile && *vserver.vs_Interface[0])
			vsAccessFile = 1;
		    if (addDefName(&vsNames, &vsNameCount, vserver.vs_Name) < 0) {
			readError = 1;	/* no memory: no fault of the file */
			readErrno = ENOMEM;
		    }
		    if (strcmp(vserver.vs_Name, "DEFAULT") == 0) {
			long fpos;
			fpos = ftell(vsf);
			fseek(vsf, (long)ACCESS_CACHE_HDRSIZE, SEEK_SET);	/* the DEFAULT record, after the header */
			fwrite(&vserver, sizeof(vserver), 1, vsf);
			fseek(vsf, fpos, SEEK_SET);
		    } else {
			fwrite(&vserver, sizeof(vserver), 1, vsf);
		    }
		    bzero(&vserver, sizeof(vserver));
		    break;
		case OPT_GROUPS:
		    if (strcmp(groupdef.gr_Name, "DEFAULT") == 0) {
			long fpos;

			/*
			 * It takes the place of the built-in list.  A list has
			 * no fixed size, so the built-in one is not written
			 * over: it gets a name that no groupdef can have, and
			 * a lookup finds the one of the file.
			 */
			fpos = ftell(grf);
			fseek(grf, (long)ACCESS_CACHE_HDRSIZE, SEEK_SET);	/* the DEFAULT list, after the header */
			fwrite(" unused\0", 8, 1, grf);
			fseek(grf, fpos, SEEK_SET);
		    }
		    fwrite(groupdef.gr_Name, strlen(groupdef.gr_Name) + 1, 1, grf);
		    if (addDefName(&grNames, &grNameCount, groupdef.gr_Name) < 0) {
			readError = 1;
			readErrno = ENOMEM;
		    }
		    {
			char buf[10];
			struct GroupList *gp;

			sprintf(buf, "%d", groupdef.gr_Count);
			fwrite(&buf, strlen(buf) + 1, 1, grf);
			for (gp = groupdef.gr_Groups; gp != NULL; gp = gp->next)
			    fwrite(gp->group, strlen(gp->group) + 1, 1, grf);
		    }
		    freeGroupDef(&groupdef);
		    break;
		case OPT_AUTH:
		    if (addDefName(&auNames, &auNameCount, authdef.au_Name) < 0) {
			readError = 1;
			readErrno = ENOMEM;
		    }
		    if (strcmp(authdef.au_Name, "DEFAULT") == 0) {
			long fpos;
			fpos = ftell(auf);
			fseek(auf, (long)ACCESS_CACHE_HDRSIZE, SEEK_SET);	/* the DEFAULT record, after the header */
			fwrite(&authdef, sizeof(authdef), 1, auf);
			fseek(auf, fpos, SEEK_SET);
		    } else {
			fwrite(&authdef, sizeof(authdef), 1, auf);
		    }
		    bzero(&authdef, sizeof(authdef));
		    break;
		case OPT_READERGRP:
		    if ((readerdef.rd_UseProxied || readerdef.rd_HaProxy) &&
			readerdef.rd_NProxyFrom == 0) {
			logit(LOG_ERR, "dreader.access: readerdef %s (line %d): %s without proxyfrom; write proxyfrom lines with the addresses of the proxies, or proxyfrom 0.0.0.0/0 and proxyfrom ::/0 for any peer",
				readerdef.rd_Name, rdLine,
				readerdef.rd_UseProxied ? "useproxied" : "haproxy");
			parseError = 1;
		    }
		    {
			GroupListRef *r = realloc(glRefs, (glRefCount + 1) * sizeof(*glRefs));

			if (r == NULL) {
			    readError = 1;
			    readErrno = ENOMEM;
			} else {
			    glRefs = r;
			    r += glRefCount++;
			    memcpy(r->gl_Reader, readerdef.rd_Name, DEFNAMELEN);
			    memcpy(r->gl_Names[0], readerdef.rd_Groups, DEFNAMELEN);
			    memcpy(r->gl_Names[1], readerdef.rd_ListGroups, DEFNAMELEN);
			    memcpy(r->gl_Names[2], readerdef.rd_PostGroups, DEFNAMELEN);
			    memcpy(r->gl_Auth, readerdef.rd_Auth, DEFNAMELEN);
			    memcpy(r->gl_Vserver, readerdef.rd_Vserver, DEFNAMELEN);
			    r->gl_Line = rdLine;
			}
		    }
		    if (addDefName(&rdNames, &rdNameCount, readerdef.rd_Name) < 0) {
			readError = 1;
			readErrno = ENOMEM;
		    }
		    if (strcmp(readerdef.rd_Name, "DEFAULT") == 0) {
			long fpos;
			fpos = ftell(rdf);
			fseek(rdf, (long)ACCESS_CACHE_HDRSIZE, SEEK_SET);	/* the DEFAULT record, after the header */
			fwrite(&readerdef, sizeof(readerdef), 1, rdf);
			fseek(rdf, fpos, SEEK_SET);
		    } else {
			fwrite(&readerdef, sizeof(readerdef), 1, rdf);
		    }
		    bzero(&readerdef, sizeof(readerdef));
		    break;
	    }
	    copt = OPT_NONE;
	    continue;
	}
	if (!*val && !(copt == OPT_VSERVER && strcmp(opt, "posttrailer") == 0)) {
	    logit(LOG_ERR, "dreader.access: Missing value/label for %s in line %d", optWord(opt), linecount);
	    parseError = 1;
	    continue;
	}
	/* Handle the definition options */
	switch (copt) {
	    case OPT_NONE: break;
	    case OPT_VSERVER:
		if (*val && strcmp(opt, "clustername") == 0) {
		    if (accessValue(vserver.vs_ClusterName, sizeof(vserver.vs_ClusterName), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "hostname") == 0) {
		    if (accessValue(vserver.vs_HostName, sizeof(vserver.vs_HostName), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "postpath") == 0) {
		    if (accessValue(vserver.vs_PostPath, sizeof(vserver.vs_PostPath), val, opt, linecount, 0) < 0)
			parseError = 1;
		    if (strcmp(val, "0") == 0)
			vserver.vs_PostPath[0] = 0;
		    continue;
		}
		if (*val && strcmp(opt, "newsadmin") == 0) {
		    if (accessValue(vserver.vs_NewsAdm, sizeof(vserver.vs_NewsAdm), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && ((strcmp(opt, "organisation") == 0) ||
			(strcmp(opt, "organization") == 0))) {
		    if (accessValue(vserver.vs_Org, sizeof(vserver.vs_Org), val, opt, linecount, 1) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "abuseto") == 0) {
		    if (accessValue(vserver.vs_AbuseTo, sizeof(vserver.vs_AbuseTo), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "cryptpw") == 0) {
		    if (accessValue(vserver.vs_CryptPw, sizeof(vserver.vs_CryptPw), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "accessfile") == 0) {
		    if (accessValue(vserver.vs_AccessFile, sizeof(vserver.vs_AccessFile), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "welcome") == 0) {
		    if (accessValue(vserver.vs_Welcome, sizeof(vserver.vs_Welcome), val, opt, linecount, 1) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "interface") == 0) {
		    int ac;
		    for (ac = 0; ac < MAXVSINTERFACE; ac++) {
			if (vserver.vs_Interface[ac][0] == 0)
			    break;
		    }
		    if (ac == MAXVSINTERFACE) {
			logit(LOG_ERR, "dreader.access: interface %s in line %d: too many interfaces",
					val, linecount);
			parseError = 1;
			continue;
		    }
		    /* IsIpAddr() looks only at the characters: "2001:db8:::1" */
		    if (!IsIpAddr(val) || !CidrValid(val)) {
			logit(LOG_ERR, "dreader.access: interface %s in line %d: invalid address or mask",
					val, linecount);
			parseError = 1;
			continue;
		    }
		    if (accessValue(vserver.vs_Interface[ac], sizeof(vserver.vs_Interface[0]), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "noxrefhostupdate") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			vserver.vs_NoXrefHostUpdate = 1;
		    else
			vserver.vs_NoXrefHostUpdate = 0;
		    continue;
		}
		if (*val && strcmp(opt, "noreadpath") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			vserver.vs_NoReadPath = 1;
		    else
			vserver.vs_NoReadPath = 0;
		    continue;
		}
		if (*val && strcmp(opt, "canlockadmin") == 0) {
		    if (addCanLockSecret(vserver.vs_CanLockAdmin, opt, val, linecount) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "canlockuser") == 0) {
		    if (addCanLockSecret(vserver.vs_CanLockUser, opt, val, linecount) < 0)
			parseError = 1;
		    continue;
		}
		/*
		 * F-07: "rfc5537 yes" makes dreaderd post as RFC 5536/5537
		 * want (Injection-Info and Injection-Date in place of the old
		 * trace headers, ".POSTED" in the Path, the Date window, the
		 * strict Message-ID syntax).  The default is yes; no posts
		 * as dreaderd always did.
		 */
		if (*val && strcmp(opt, "rfc5537") == 0) {
		    vserver.vs_Rfc5537 = (*val == 'y' || *val == 'Y' ||
			*val == '1' || strcasecmp(val, "on") == 0);
		    continue;
		}
		/*
		 * showposter yes: Injection-Info's posting-account names
		 * the user a post was made as (off by default, as the name
		 * is then public; encrypted with a cryptpw).
		 */
		if (*val && strcmp(opt, "showposter") == 0) {
		    vserver.vs_ShowPoster = (*val == 'y' || *val == 'Y' ||
			*val == '1' || strcasecmp(val, "on") == 0);
		    continue;
		}
		/*
		 * showposthost no: Injection-Info has no posting-host
		 * (RFC 5536 3.2.8: all parameters are optional).  On by
		 * default; encrypted with a cryptpw.
		 */
		if (*val && strcmp(opt, "showposthost") == 0) {
		    vserver.vs_HidePostHost = !(*val == 'y' || *val == 'Y' ||
			*val == '1' || strcasecmp(val, "on") == 0);
		    continue;
		}
		if (*val && strcmp(opt, "canlocksha1") == 0) {
		    if (*val == 'n' || *val == 'N' || *val == '0')
			vserver.vs_NoCanLockSha1 = 1;
		    else
			vserver.vs_NoCanLockSha1 = 0;
		    continue;
		}
		if (*val && strcmp(opt, "postcomments") == 0) {
		    if (accessValue(vserver.vs_Comments, sizeof(vserver.vs_Comments), val, opt, linecount, 1) < 0)
			parseError = 1;
		    continue;
		}
		if (strcmp(opt, "posttrailer") == 0) {
		    /* RFC 5537 3.5 step 6: a POST body must not be altered. */
		    if (!postTrailerWarned) {
			logit(LOG_WARNING, "dreader.access: posttrailer is no longer supported; ignored (line %d)", linecount);
			postTrailerWarned = 1;
		    }
		    continue;
		}
		logit(LOG_ERR, "dreader.access: Invalid vserverdef option : %s in line %d; the file is not installed\n", optWord(opt), linecount);
		parseError = 1;	/* as for a readerdef (D-166) */
		continue;
	    case OPT_GROUPS:
		if (*val && strcmp(opt, "group") == 0) {
		    if (groupdef.gr_Groups == NULL) {
			groupptr = zalloc(&DnsMemPool, sizeof(GroupList));
			groupptr->group = zallocStr(&DnsMemPool, val);
			groupptr->next = NULL;
			groupdef.gr_Groups = groupptr;
			groupdef.gr_Count++;
		    } else {
			groupptr->next = zalloc(&DnsMemPool, sizeof(GroupList));
			groupptr = groupptr->next;
			groupptr->group = zallocStr(&DnsMemPool, val);
			groupptr->next = NULL;
			groupdef.gr_Count++;
		    }
		    continue;
		}
		logit(LOG_ERR, "dreader.access: Invalid groupdef option : %s in line %d; the file is not installed\n", optWord(opt), linecount);
		parseError = 1;	/* as for a readerdef (D-166) */
		continue;
	    case OPT_AUTH:
		if (*val && strcmp(opt, "file") == 0) {
		    if (accessValue(authdef.au_File, sizeof(authdef.au_File), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "cdb") == 0) {
		    if (accessValue(authdef.au_Cdb, sizeof(authdef.au_Cdb), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "db") == 0) {
		    if (accessValue(authdef.au_Db, sizeof(authdef.au_Db), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "external") == 0) {
		    if (accessValue(authdef.au_External, sizeof(authdef.au_External), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "radius") == 0) {
		    if (accessValue(authdef.au_Radius, sizeof(authdef.au_Radius), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "netremote") == 0) {
		    if (accessValue(authdef.au_NetRemote, sizeof(authdef.au_NetRemote), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "perl") == 0) {
		    if (accessValue(authdef.au_Perl, sizeof(authdef.au_Perl), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "pam") == 0) {
		    if (accessValue(authdef.au_PAM, sizeof(authdef.au_PAM), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "user") == 0) {
		    if (accessValue(authdef.au_User, sizeof(authdef.au_User), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "pass") == 0) {
		    if (accessValue(authdef.au_Pass, sizeof(authdef.au_Pass), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "addrealm") == 0) {
		    if (accessValue(authdef.au_AddRealm, sizeof(authdef.au_AddRealm), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "realm") == 0) {
		    if (accessValue(authdef.au_Realm, sizeof(authdef.au_Realm), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "ident") == 0) {
		    if (*val == 'y' || *val == 'Y')
			authdef.au_Ident = DOpts.ReaderIdentTimeout;
		    else if (*val >= '0' && *val <= '9')
			authdef.au_Ident = btimetol(val);
		    else
			authdef.au_Ident = 0;
		    continue;
		}
		logit(LOG_ERR, "dreader.access: Invalid authdef option : %s in line %d; the file is not installed\n", optWord(opt), linecount);
		parseError = 1;	/* as for a readerdef (D-166) */
		continue;
	    case OPT_READERGRP:
		if (*val && strcmp(opt, "auth") == 0) {
		    if (accessValue(readerdef.rd_Auth, sizeof(readerdef.rd_Auth), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "groups") == 0) {
		    if (accessValue(readerdef.rd_Groups, sizeof(readerdef.rd_Groups), val, opt, linecount, 0) < 0)
			parseError = 1;
		    if (strcmp(readerdef.rd_ListGroups, "DEFAULT") == 0)
			if (accessValue(readerdef.rd_ListGroups, sizeof(readerdef.rd_Groups), val, opt, linecount, 0) < 0)
			    parseError = 1;
		    if (strcmp(readerdef.rd_PostGroups, "DEFAULT") == 0)
			if (accessValue(readerdef.rd_PostGroups, sizeof(readerdef.rd_Groups), val, opt, linecount, 0) < 0)
			    parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "listgroups") == 0) {
		    if (accessValue(readerdef.rd_ListGroups, sizeof(readerdef.rd_Groups), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "postgroups") == 0) {
		    if (accessValue(readerdef.rd_PostGroups, sizeof(readerdef.rd_Groups), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "vserver") == 0) {
		    if (accessValue(readerdef.rd_Vserver, sizeof(readerdef.rd_Vserver), val, opt, linecount, 0) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "read") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_Read = 1;
		    else
			readerdef.rd_Read = 0;
		    continue;
		}
		if (*val && strcmp(opt, "post") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_Post = 1;
		    else
			readerdef.rd_Post = 0;
		    continue;
		}
		if (*val && strcmp(opt, "feed") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_Feed = 1;
		    else
			readerdef.rd_Feed = 0;
		    continue;
		}
		if (*val && strcmp(opt, "status") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_Status = 1;
		    else
			readerdef.rd_Status = 0;
		    continue;
		}
		if (*val && strcmp(opt, "useproxied") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
		        readerdef.rd_UseProxied = 1;
		    else
		        readerdef.rd_UseProxied = 0;
		    continue;
		}
		if (*val && strcmp(opt, "proxyfrom") == 0) {
		    /*
		     * trusted proxy: address or address/bits; repeat for several.
		     * An entry that cannot be taken as written (a bad address or
		     * prefix length) is an error, and so is each one after
		     * MAXPROXYFROM entries.
		     */
		    ProxyFrom pf;
		    const char *why = parseProxyFrom(val, &pf);
		    char many[32];

		    if (why == NULL && readerdef.rd_NProxyFrom >= MAXPROXYFROM) {
			snprintf(many, sizeof(many), "more than %d entries", MAXPROXYFROM);
			why = many;
		    }
		    if (why != NULL) {
			logit(LOG_ERR, "dreader.access: readerdef %s: proxyfrom '%s' in line %d: %s; write the address of a proxy, or address/bits for a network of them",
						readerdef.rd_Name, val, linecount, why);
			parseError = 1;
			/* it counts, empty: 'end' does not say there is none */
			bzero(&pf, sizeof(pf));
		    }
		    if (readerdef.rd_NProxyFrom < MAXPROXYFROM)
			readerdef.rd_ProxyFrom[readerdef.rd_NProxyFrom++] = pf;
		    continue;
		}
		if (*val && strcmp(opt, "haproxy") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
		        readerdef.rd_HaProxy = 1;
		    else
		        readerdef.rd_HaProxy = 0;
		    continue;
		}
		if (*val && strcmp(opt, "quiet") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_Quiet = 1;
		    else
			readerdef.rd_Quiet = 0;
		    continue;
		}
		if (*val && strcmp(opt, "controlpost") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_ControlPost = 1;
		    else
			readerdef.rd_ControlPost = 0;
		    continue;
		}
		if (*val && strcmp(opt, "maxconn") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_MaxConnTotal) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "maxconnperhost") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_MaxConnPerHost) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "maxconnperuser") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_MaxConnPerUser) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "maxconnpergroup") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_MaxConnPerGroup) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "maxconnpervs") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_MaxConnPerVs) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "ratelimit") == 0) {
		    getRateLimitCmds(val, &readerdef);
		    continue;
		}
		if (*val && strcmp(opt, "ratelimittax") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_RateLimitTax) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "ratelimitrange") == 0) {
		    char *p;
		    long low = strtol(val, &p, 10);
		    long high = 0;

		    /* nothing but the two numbers and a note: "8O-120" was 8 to 120 */
		    while (isspace((unsigned char)*p))
			p++;
		    if (*p == '-')
			high = strtol(p + 1, &p, 10);
		    while (isspace((unsigned char)*p))
			p++;
		    if ((*p != 0 && *p != '#') || low < 1 || high > 200 ||
			/* MBFlush() takes random % (high - low) */
			high <= low) {
			    logit(LOG_ERR, "dreader.access: bad 'ratelimitrange' in line %d: %s (two numbers from 1 to 200, the lower one first, as in 80-120)", linecount, val);
			    parseError = 1;
			    continue;
		    }
		    readerdef.rd_RateLimitRangeLow = low;
		    readerdef.rd_RateLimitRangeHigh = high;
		    continue;
		}
		if (*val && strcmp(opt, "bytelimit") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_ByteLimit) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "pathcomponents") == 0) {
		    if (readerdefNumber(opt, val, linecount, &readerdef.rd_PathComponents) < 0)
			parseError = 1;
		    continue;
		}
		if (*val && strcmp(opt, "idletimeout") == 0) {
		    int num;

		    if (readerdefNumber(opt, val, linecount, &num) < 0)
			parseError = 1;
		    else
			readerdef.rd_IdleTimeout = num;
		    continue;
		}
		if (*val && strcmp(opt, "sessiontimeout") == 0) {
		    int num;

		    if (readerdefNumber(opt, val, linecount, &num) < 0)
			parseError = 1;
		    else
			readerdef.rd_SessionTimeout = num;
		    continue;
		}
		if (*val && strcmp(opt, "allowdnsmismatch") == 0) {
		    /* Historical option - ignore it */
		    logit(LOG_NOTICE, "dreader.access: Ignoring historical option 'allowdnsmismatch' in line %d", linecount);
		    continue;
		}
		if (*val && strcmp(opt, "useverifieddns") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_UseVerifiedDns = 1;
		    else
			readerdef.rd_UseVerifiedDns = 0;
		    continue;
		}
		if (*val && strcmp(opt, "denymismatcheddns") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_DenyMismatchedDns = 1;
		    else
			readerdef.rd_DenyMismatchedDns = 0;
		    continue;
		}
		if (*val && strcmp(opt, "denynodns") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_DenyNoDns = 1;
		    else
			readerdef.rd_DenyNoDns = 0;
		    continue;
		}
		if (*val && strcmp(opt, "allownewnews") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_AllowNewnews = 1;
		    else
			readerdef.rd_AllowNewnews = 0;
		    continue;
		}
		if (*val && strcmp(opt, "grouplog") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_GroupLog = 1;
		    else
			readerdef.rd_GroupLog = 0;
		    continue;
		}
		if (*val && strcmp(opt, "spoolheaders") == 0) {
		    /* never used; still accepted so that old files load */
		    if (!spoolHeadersWarned) {
			logit(LOG_WARNING, "dreader.access: spoolheaders is no longer supported; ignored (line %d)", linecount);
			spoolHeadersWarned = 1;
		    }
		    continue;
		}
		if (*val && strcmp(opt, "ignoreauthinfo") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_IgnoreAuthInfo = 1;
		    else
			readerdef.rd_IgnoreAuthInfo = 0;
		    continue;
		}
		if (*val && strcmp(opt, "checkpostgroups") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_CheckPostGroups = 1;
		    else
			readerdef.rd_CheckPostGroups = 0;
		    continue;
		}
		if (*val && strcmp(opt, "approve") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_AllowApprove = 1;
		    else
			readerdef.rd_AllowApprove = 0;
		    continue;
		}
		if (*val && strcmp(opt, "logcmd") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_LogCmd = 1;
		    else
			readerdef.rd_LogCmd = 0;
		    continue;
		}
		if (*val && strcmp(opt, "requiregroupcmd") == 0) {
		    if (*val == 'y' || *val == 'Y' || *val == '1')
			readerdef.rd_RequireGroupCmd = 1;
		    else
			readerdef.rd_RequireGroupCmd = 0;
		    continue;
		}
		if (*val && strcmp(opt, "settos") == 0) {
#ifdef	IP_TOS
		    readerdef.rd_SetTOS = atoi(val);
#else
		    logit(LOG_ERR, "dreader.access: %s in line %d ignored: no IP_TOS on this system",
				opt, linecount);
#endif
		    continue;
		}
		if (*val && strcmp(opt, "rxbufsize") == 0) {
		    readerdef.rd_RxBufSize = atoi(val);
		    ValidateTcpBufferSize(&readerdef.rd_RxBufSize);
		    continue;
		}
		if (*val && strcmp(opt, "txbufsize") == 0) {
		    readerdef.rd_TxBufSize = atoi(val);
		    ValidateTcpBufferSize(&readerdef.rd_TxBufSize);
		    continue;
		}
		if (*val && strcmp(opt, "maxagepolicy") == 0) {
		    readerdef.rd_MaxAgePolicy = atoi(val);
		    continue;
		}
		if (*val && strcmp(opt, "addcanlockuser") == 0) {
		    if (strcasecmp(val, "username") == 0)
			readerdef.rd_AddCanLockUser = CANLOCK_USER_NAME;
		    else if (strcasecmp(val, "ip") == 0)
			readerdef.rd_AddCanLockUser = CANLOCK_USER_IP;
		    else if (strcasecmp(val, "none") == 0)
			readerdef.rd_AddCanLockUser = CANLOCK_USER_NONE;
		    else {
			logit(LOG_ERR, "dreader.access: addcanlockuser must be username, ip or none, line %d\n", linecount);
			parseError = 1;
		    }
		    continue;
		}
		if (*val && strcmp(opt, "turnoffnnph") == 0) {
		    readerdef.rd_TurnOffNNPH = atoi(val);
		    continue;
		}
		if (*val && strcmp(opt, "xzver") == 0) {
		    if (*val == 'n') {
			readerdef.rd_XzverLevel = -1;
		    } else {
			readerdef.rd_XzverLevel = atoi(val);
		    }
		    continue;
		}
		/*
		 * A misspelled option would leave the readerdef without the
		 * setting the admin meant (D-166): refuse the file, as for a
		 * bad number.
		 */
		logit(LOG_ERR, "dreader.access: Invalid readerdef option : %s in line %d; the file is not installed\n", optWord(opt), linecount);
		parseError = 1;
		continue;
	}
	/* Start of a new definition */
	if (strcmp(opt, "vserverdef") == 0) {
	    copt = OPT_VSERVER;
	    rdLine = linecount;
	    bzero(&vserver, sizeof(vserver));
	    vserver.vs_Rfc5537 = 1;
	    if (accessValue(vserver.vs_Name, sizeof(vserver.vs_Name), val, opt, linecount, 0) < 0)
		parseError = 1;
	    continue;
	}
	if (strcmp(opt, "groupdef") == 0) {
	    copt = OPT_GROUPS;
	    rdLine = linecount;
	    bzero(&groupdef, sizeof(groupdef));
	    groupdef.gr_Name = zallocStr(&DnsMemPool, val);
	    groupdef.gr_Count = 0;
	    groupdef.gr_Groups = NULL;
	    continue;
	}
	if (strcmp(opt, "authdef") == 0) {
	    copt = OPT_AUTH;
	    rdLine = linecount;
	    bzero(&authdef, sizeof(authdef));
	    if (accessValue(authdef.au_Name, sizeof(authdef.au_Name), val, opt, linecount, 0) < 0)
		parseError = 1;
	    continue;
	}
	if (strcmp(opt, "readerdef") == 0) {
	    copt = OPT_READERGRP;
	    rdLine = linecount;
	    bzero(&readerdef, sizeof(readerdef));
	    if (accessValue(readerdef.rd_Name, sizeof(readerdef.rd_Name), val, opt, linecount, 0) < 0)
		parseError = 1;
	    readerdef.rd_ControlPost = 1;
	    readerdef.rd_GroupLog = 1;
	    readerdef.rd_CheckPostGroups = 1;
	    readerdef.rd_LogCmd = -1;
	    readerdef.rd_MaxConnPerHost = -1;	/* not set: READER_MAXCONNPERHOST */
#ifdef	IP_TOS
	    readerdef.rd_SetTOS = -1;
#endif
	    strcpy(readerdef.rd_Auth, "DEFAULT");
	    strcpy(readerdef.rd_Groups, "DEFAULT");
	    strcpy(readerdef.rd_ListGroups, "DEFAULT");
	    strcpy(readerdef.rd_PostGroups, "DEFAULT");
	    strcpy(readerdef.rd_Vserver, "DEFAULT");
	    continue;
	}
	if (strcmp(opt, "access") == 0) {
	    char *p;
	    char *q;

	    bzero(&accessdef, sizeof(accessdef));
	    copt = OPT_NONE;
	    p = strtok(val, " \t");
	    p = strtok(NULL, " \t");
	    if (p == NULL) {
		logit(LOG_ERR, "dreader.access: Invalid readerdef for access %s in line %d", val, linecount);
		parseError = 1;
		continue;
	    }
	    while (*p == ' ' || *p == '\t')
		p++;
	    if (*p == '|') {	/* not part of the name, nor of its length */
		p++;
		accessdef.ad_MatchExit = 1;
	    }
	    if (!*p || strlen(p) >= sizeof(accessdef.ad_Reader)) {
		logit(LOG_ERR, "dreader.access: Invalid readerdef for access %s in line %d", val, linecount);
		parseError = 1;
		continue;
	    }
	    strncpy(accessdef.ad_Reader, p, sizeof(accessdef.ad_Reader) - 1);
	    {
		AccessRef *r = realloc(acRefs, (acRefCount + 1) * sizeof(*acRefs));

		if (r == NULL) {
		    readError = 1;
		    readErrno = ENOMEM;
		} else {
		    acRefs = r;
		    r += acRefCount++;
		    memcpy(r->ar_Reader, accessdef.ad_Reader, DEFNAMELEN);
		    r->ar_Line = linecount;
		}
	    }
	    /* empty patterns ("a,,b", ",a") do not count: strtok() skips them */
	    if ((q = strtok(val, ",")) == NULL) {
		logit(LOG_ERR, "dreader.access: Bad length for access %s in line %d", val, linecount);
		parseError = 1;
	    }
	    for (p = strtok(NULL, ","); q != NULL; q = p, p = strtok(NULL, ",")) {
		char *pp = q;

		/* the ident user belongs to one pattern of the list (D-516) */
		bzero(accessdef.ad_IdentUser, sizeof(accessdef.ad_IdentUser));
		if ((q = strchr(pp, '@')) != NULL) {
		    *q++ = '\0';
		    /* ad_IdentUser is 16 bytes: a cut user name would match another user */
		    if (!*pp || strlen(pp) >= sizeof(accessdef.ad_IdentUser)) {
			logit(LOG_ERR, "dreader.access: Bad length for ident user %s in line %d", pp, linecount);
			parseError = 1;
			continue;
		    }
		    strncpy(accessdef.ad_IdentUser, pp,
					sizeof(accessdef.ad_IdentUser) - 1);
		} else {
		    q = pp;
		}
		if (!*q || strlen(q) >= sizeof(accessdef.ad_Pattern)) {
		    logit(LOG_ERR, "dreader.access: Bad length for access %s in line %d", q, linecount);
		    parseError = 1;
		    continue;
		}
		strncpy(accessdef.ad_Pattern, q, sizeof(accessdef.ad_Pattern) - 1);
		fwrite(&accessdef, sizeof(accessdef), 1, raf);
	    }
	    continue;
	}
	logit(LOG_ERR, "dreader.access: Invalid access definition : %s in line %d\n", optWord(opt), linecount);
	parseError = 1;
    }
    /*
     * A read error ends the loop like the end of the file, and the lookahead
     * of a long line can hit it as well: what was read is not all of the file
     * and must not be installed, nor judged (a cut file is not a bad one).
     */
    if (ferror(fp)) {
	readError = 1;
	readErrno = errno;
    }
    if (copt != OPT_NONE && !readError) {
	logit(LOG_ERR, "dreader.access: the definition in line %d has no 'end'", rdLine);
	parseError = 1;
    }
    if (copt == OPT_GROUPS)
	freeGroupDef(&groupdef);
    if (fclose(fp) != 0 && !readError) {
	readError = 1;
	readErrno = errno;
    }
    /* a short .new file (disk full) must not replace the cache in use */
    writeError = ferror(vsf) | ferror(grf) | ferror(auf) | ferror(rdf) | ferror(raf);
    if (fclose(vsf) != 0)
	writeError = 1;
    if (fclose(grf) != 0)
	writeError = 1;
    if (fclose(auf) != 0)
	writeError = 1;
    if (fclose(rdf) != 0)
	writeError = 1;
    if (fclose(raf) != 0)
	writeError = 1;
    if (!readError && checkGroupListRefs(glRefs, glRefCount, grNames, grNameCount) > 0)
	parseError = 1;
    if (!readError && checkReaderRefs(glRefs, glRefCount, auNames, auNameCount, vsNames, vsNameCount) > 0)
	parseError = 1;
    if (!readError && checkAccessRefs(acRefs, acRefCount, rdNames, rdNameCount) > 0)
	parseError = 1;
    /*
     * Rules that let nobody in: an editor that saves the file in place
     * leaves it empty for a moment.  Not said after another error, which can
     * be that of an access line.
     */
    if (!readError && !parseError && acRefCount == 0 && !vsAccessFile) {
	logit(LOG_ERR, "dreader.access: no access line, and no vserverdef with an interface and an accessfile: no client could connect");
	parseError = 1;
    }
    free(glRefs);
    free(acRefs);
    freeDefNames(grNames, grNameCount);
    freeDefNames(auNames, auNameCount);
    freeDefNames(rdNames, rdNameCount);
    freeDefNames(vsNames, vsNameCount);
    /* source read failure, then bad content, then output failure, then the install */
    if (readError) {
	logit(LOG_CRIT, "Unable to read %s (%s) - not updating",
		PatLibExpand(DReaderAccessPat), strerror(readErrno));
	AccessInstallFailed();
	return;
    }
    if (parseError) {
	/*
	 * Bad content.  Keep the refused file's mtime/size/ino (set above) so
	 * the unchanged check skips it silently until it is edited; a changed
	 * file is parsed again.  Transient failures below still retry.
	 */
	if (AccessStart) {
	    logit(LOG_ERR, "Errors in dreader.access file - %s",
		AccessCheck ? "dreaderd would not start" : "not starting");
	    AccessStart = -1;
	    return;
	}
	logit(LOG_ERR, "Errors in dreader.access file - not updating");
	/*
	 * The file is settled only if it was already older than the moment we
	 * read it (seen); a same-second in-place fix can reuse its
	 * mtime/size/inode (within one tick of the file time clock, or where
	 * the file system keeps whole seconds), so a not-yet-settled file must
	 * be read again, but not on every pass:
	 * after the wait of AccessInstallFailed(), which also forgets the file.
	 */
	if (st.st_mtime >= seen - 1)
	    AccessInstallFailed();
	return;
    }
    if (writeError) {
	logit(LOG_CRIT, "Unable to write the new access cache files (%s etc.) - not updating",
		vsnewbuf);
	AccessInstallFailed();
	return;
    }
    if (AccessCheck) {
	AccessStart = 0;
	return;
    }
    switch (RenameAccessCache()) {
    case 0:
	AccessRenamePending = 1;
	AccessRenameSince = time(NULL);
	AccessRenameLogged = 0;
	break;
    case -1:
	AccessInstallFailed();
	break;
    }
}

/*
 * checkAccessCache() - may the open access cache file fd of the given kind
 * (ACCESS_CACHE_*) be read with the records of this build?  It must start
 * with the header this build writes (accessCacheHeader()), and the rest must
 * be whole records.  The files of an older dreaderd have no header, and their
 * records may have another size or layout: read with ours, they give wrong
 * flags, groups and names.  Returns 1 when the file may be used (its size in
 * *size), 0 when not (the reason in why), -1 when it could not be read (errno).
 */
static int
checkAccessCache(int fd, int kind, off_t *size, char *why, size_t whyLen)
{
    AccessCacheHeader want;
    AccessCacheHeader h;
    struct stat st;
    ssize_t n;

    accessCacheHeader(&want, kind);
    if (fstat(fd, &st) != 0)
	return(-1);
    do {
	n = pread(fd, &h, sizeof(h), 0);
    } while (n < 0 && errno == EINTR);
    if (n < 0)
	return(-1);
    if (n < (ssize_t)sizeof(h) ||
		memcmp(h.ah_Magic, want.ah_Magic, sizeof(h.ah_Magic)) != 0) {
	snprintf(why, whyLen, "no header");
	return(0);
    }
    if (h.ah_Version != want.ah_Version) {
	snprintf(why, whyLen, "format %u, this build %u",
	    (unsigned)h.ah_Version, (unsigned)want.ah_Version);
	return(0);
    }
    if (memcmp(&h, &want, sizeof(h)) != 0) {
	snprintf(why, whyLen, "kind %u, %u-byte header, %u-byte records, %u-byte parts; this build %u, %u, %u, %u",
	    (unsigned)h.ah_Kind, (unsigned)h.ah_HeaderSize,
	    (unsigned)h.ah_RecordSize, (unsigned)h.ah_PartSize,
	    (unsigned)want.ah_Kind, (unsigned)want.ah_HeaderSize,
	    (unsigned)want.ah_RecordSize, (unsigned)want.ah_PartSize);
	return(0);
    }
    if (want.ah_RecordSize > 0 &&
		(st.st_size - ACCESS_CACHE_HDRSIZE) % want.ah_RecordSize != 0) {
	snprintf(why, whyLen, "%lld bytes, not the header and whole %u-byte records",
	    (long long)st.st_size, (unsigned)want.ah_RecordSize);
	return(0);
    }
    *size = st.st_size;
    return(1);
}

/*
 * mapAccessRecords() - map the records of the access cache file fd of size
 * bytes (checked by checkAccessCache()), which follow the header, and count
 * them in *count.  Returns the first record, NULL when there are none (not
 * mapped, not a failure) or when the map failed (*count > 0, errno set).
 */
static void *
mapAccessRecords(int fd, off_t size, size_t recSize, int *count)
{
    *count = (int)((size - ACCESS_CACHE_HDRSIZE) / recSize);
    if (*count == 0)
	return(NULL);
    return(xmap(NULL, size - ACCESS_CACHE_HDRSIZE, PROT_READ, MAP_SHARED, fd, ACCESS_CACHE_HDRSIZE));
}

/*
 * freeAccessMap() - unmap the files of an access map, free its group list
 * and empty it: the old map once the callers use the new one
 * (ClearOldAccessMap()), or a new one that was not mapped whole.
 *
 * The lists start ACCESS_CACHE_HDRSIZE bytes into their maps (after the
 * header): xunmap() goes back to the page start, so the header and the
 * records are unmapped together.
 */
static void
freeAccessMap(AccessMap *m)
{
    if (m->VServerList != NULL)
	xunmap(m->VServerList, m->VServerCount * sizeof(Vserver));
    if (m->GroupMap != NULL) {
	GroupDef *gp;

	/*
	 * Every node and group name of the old lists, not only the first
	 * node: each reload leaked the rest (D-103).  gr_Name points into
	 * the map itself.
	 */
	while ((gp = m->GroupsList) != NULL) {
	    GroupList *gl;

	    m->GroupsList = gp->gr_Next;
	    while ((gl = gp->gr_Groups) != NULL) {
		gp->gr_Groups = gl->next;
		zfreeStr(&DnsMemPool, &gl->group);
		zfree(&DnsMemPool, gl, sizeof(GroupList));
	    }
	    zfree(&DnsMemPool, gp, sizeof(GroupDef));
	}
	xunmap(m->GroupMap, m->GroupMapSize);
    }
    if (m->AuthList != NULL)
	xunmap(m->AuthList, m->AuthCount * sizeof(AuthDef));
    if (m->ReaderList != NULL)
	xunmap(m->ReaderList, m->ReaderCount * sizeof(ReaderDef));
    if (m->AccessList != NULL)
	xunmap(m->AccessList, m->AccessCount * sizeof(AccessDef));
    bzero(m, sizeof(*m));
}

/*
 * ReadAccessCache(): mmap the various access cache files into memory
 *   and set the pointers in the accessmap structure. This will be
 *   used to set the pointers for each thread.
 *
 * This has amazing performance benefits and saves memory because
 * we use the static mmap area for all threads
 */
int
ReadAccessCache(void) {
    int vsf;
    int grf;
    int auf;
    int rdf;
    int raf;
    int tfp;
    struct stat st;
    int i;
    CacheStamp stamp;
    int fail;
    off_t sizes[5] = { 0 };	/* of the five files, by ACCESS_CACHE_* - 1 */

    if (DebugOpt > 1)
	printf("Checking access cache\n");

    /*
     * Load when the lock file's stamp differs from the one of the last load,
     * not only when it is later: after a clock step back every new install
     * has an older time.
     */
    if (stat(PatDbExpand(DRAccessLockPat), &st) != 0) {
	if (DebugOpt)
	    printf("No lock or not changed\n");
	return(0);
    }
    cacheStampOf(&st, &stamp);
    if (Cache_Loaded && cacheStampSame(&stamp, &Cache_Stamp)) {
	if (DebugOpt)
	    printf("No lock or not changed\n");
	return(0);
    }
    if (Cache_Refused && cacheStampSame(&stamp, &Cache_RefusedStamp))
	return(0);	/* written by another build, logged when refused */
    /*
     * Only a completed install writes the lock file (one byte, its stamp);
     * an empty one was created by an install that has not finished, or
     * emptied by one that left no consistent set: load nothing.
     */
    if (st.st_size == 0)
	return(0);

    /* Obtain a lock so that we know it won't disappear from under us */

    if ((tfp = open(PatDbExpand(DRAccessLockPat), O_RDONLY)) < 0) {
	logit(LOG_ERR, "Cannot open access lock %s",
		PatDbExpand(DRAccessLockPat));
	return(0);
    }
    if (hflock(tfp, 0, XLOCK_SH) < 0) {
	if (DebugOpt)
	    printf("No lock or not changed\n");
	close(tfp);
	return(0);
    }
    /*
     * The stamp of the files opened below: an install may have come in
     * between.  A lock file that is gone (no link left) or empty now, or
     * that cannot be looked at, means no consistent set: load nothing.
     */
    if (fstat(tfp, &st) != 0 || st.st_nlink == 0 || st.st_size == 0) {
	close(tfp);
	return(0);
    }
    cacheStampOf(&st, &stamp);

    if (DebugOpt)
	printf("Loading access cache\n");

    fail = 0;
    /* We must be able to load all the files at	the same time */
    vsf = grf = auf = raf = rdf = -1;
    if ((vsf = open(PatDbExpand(DRVserverCachePat), O_RDONLY)) < 0) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(DRVserverCachePat));
	fail = 1;
    }
    if ((grf = open(PatDbExpand(DRGroupCachePat), O_RDONLY)) < 0) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(DRGroupCachePat));
	fail = 1;
    }
    if ((auf = open(PatDbExpand(DRAuthCachePat), O_RDONLY)) < 0) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(DRAuthCachePat));
	fail = 1;
    }
    if ((raf = open(PatDbExpand(DRAccessCachePat), O_RDONLY)) < 0) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(DRAccessCachePat));
	fail = 1;
    }
    if ((rdf = open(PatDbExpand(DRReaderCachePat), O_RDONLY)) < 0) {
	logit(LOG_CRIT, "Unable to open %s", PatDbExpand(DRReaderCachePat));
	fail = 1;
    }

    /* Now that the files are open, we can clear the lock */
    hflock(tfp, 0, XLOCK_UN);
    close(tfp);

    if (fail) {
	/* whatever did open (descriptor 0 too) is closed again */
	if (vsf >= 0)
	    close(vsf);
	if (grf >= 0)
	    close(grf);
	if (auf >= 0)
	    close(auf);
	if (raf >= 0)
	    close(raf);
	if (rdf >= 0)
	    close(rdf);
	if (accessmap.AccessList == NULL)
	    return(-2);
	return(-1);
    }

    /*
     * Check the header of each file before anything of the map in use is
     * let go.  A set with a file that another build wrote (an older one
     * without a header: its records were read with our sizes) is not used.
     * This matters when the rebuild after an upgrade failed (dreader.access
     * cannot be read) and the files of the old dreaderd are still there:
     * they must not give access.  The process keeps the map it has (-1);
     * without one it has none (-2), and every client is refused, as on a
     * first start without a dreader.access.  The main process builds
     * the cache from dreader.access again on its next pass, also when the
     * file did not change (Access_LastUpdate); if that fails as well, it
     * stays so until dreader.access can be read.  Logged once per process and
     * set (Cache_RefusedStamp).
     */
    {
	const char *pats[5];
	int fds[5];
	char why[256];
	int r = 1;

	pats[0] = DRVserverCachePat;	fds[0] = vsf;
	pats[1] = DRGroupCachePat;	fds[1] = grf;
	pats[2] = DRAuthCachePat;	fds[2] = auf;
	pats[3] = DRReaderCachePat;	fds[3] = rdf;
	pats[4] = DRAccessCachePat;	fds[4] = raf;
	for (i = 0; i < 5; ++i) {
	    if ((r = checkAccessCache(fds[i], i + 1, &sizes[i], why, sizeof(why))) != 1)
		break;
	}
	if (r != 1) {
	    char path[PATH_MAX];
	    int e = errno;

	    /*
	     * A copy: logit() may expand the log file's name into the buffer
	     * PatDbExpand() returns (PatLogExpand() shares it).
	     */
	    snprintf(path, sizeof(path), "%s", PatDbExpand(pats[i]));
	    if (r < 0) {
		/* not refused: tried again on the next call */
		logit(LOG_CRIT, "Unable to read %s (%s)", path, strerror(e));
	    } else {
		logit(LOG_ERR, "access cache %s was written by another build of dreaderd (%s), not used: %s",
		    path, why,
		    (accessmap.AccessList != NULL) ? "keeping the one loaded" :
			"clients are refused until it is built from dreader.access again");
		Cache_Refused = 1;
		Cache_RefusedStamp = stamp;
		Access_LastUpdate = 0;
	    }
	    for (i = 0; i < 5; ++i)
		close(fds[i]);
	    if (accessmap.AccessList == NULL)
		return(-2);
	    return(-1);
	}
    }

    /*
     * Map the files into a new map, and put it in the place of the one in
     * use only when every file is mapped: a map that failed (ENOMEM, too
     * many maps) left a list NULL next to its count, which was read as
     * records, and without cache.groupdef every client had no groups; with
     * the stamp taken, that stayed until the next install.  On a failure
     * the process keeps the map it has (without one, every client is
     * refused), the stamp is not taken, and the next call tries again.  A
     * file without records (no access lines) maps nothing.  Logged once
     * per process and set (Cache_MapFailedStamp).
     */
    {
	AccessMap nm;
	const char *bad = NULL;
	int e = 0;

	bzero(&nm, sizeof(nm));
	if ((nm.VServerList = mapAccessRecords(vsf, sizes[0], sizeof(Vserver), &nm.VServerCount)) == NULL &&
		nm.VServerCount > 0)
	    bad = DRVserverCachePat;
	else if (sizes[1] > ACCESS_CACHE_HDRSIZE &&
		(nm.GroupMap = xmap(NULL, sizes[1], PROT_READ, MAP_SHARED, grf, 0)) == NULL)
	    bad = DRGroupCachePat;	/* mapped whole: its strings follow the header */
	else if ((nm.AuthList = mapAccessRecords(auf, sizes[2], sizeof(AuthDef), &nm.AuthCount)) == NULL &&
		nm.AuthCount > 0)
	    bad = DRAuthCachePat;
	else if ((nm.ReaderList = mapAccessRecords(rdf, sizes[3], sizeof(ReaderDef), &nm.ReaderCount)) == NULL &&
		nm.ReaderCount > 0)
	    bad = DRReaderCachePat;
	else if ((nm.AccessList = mapAccessRecords(raf, sizes[4], sizeof(AccessDef), &nm.AccessCount)) == NULL &&
		nm.AccessCount > 0)
	    bad = DRAccessCachePat;
	e = errno;
	if (nm.GroupMap != NULL)
	    nm.GroupMapSize = sizes[1];
	close(vsf);
	close(grf);
	close(auf);
	close(rdf);
	close(raf);

	if (bad != NULL) {
	    if (!Cache_MapFailed || !cacheStampSame(&stamp, &Cache_MapFailedStamp)) {
		char path[PATH_MAX];

		/* a copy: logit() may expand the log file's name into the same buffer */
		snprintf(path, sizeof(path), "%s", PatDbExpand(bad));
		logit(LOG_ERR, "Unable to map access cache %s (%s), %s; tried again on the next check",
		    path, strerror(e),
		    (accessmap.AccessList != NULL) ? "keeping the one loaded" : "clients are refused");
		Cache_MapFailed = 1;
		Cache_MapFailedStamp = stamp;
	    }
	    freeAccessMap(&nm);
	    if (accessmap.AccessList == NULL)
		return(-2);
	    return(-1);
	}

	if (nm.GroupMap != NULL) {
	    char *mapptr;
	    GroupDef *gp;
	    GroupDef *pgp = NULL;
	    GroupList *gl;
	    GroupList *pgl = NULL;

	    mapptr = (char *)nm.GroupMap + ACCESS_CACHE_HDRSIZE;
	    /* the file has no terminator: its size ends the list */
	    while (mapptr < (char *)nm.GroupMap + nm.GroupMapSize && *mapptr) {
		gp = zalloc(&DnsMemPool, sizeof(GroupDef));
		gp->gr_Groups = NULL;
		gp->gr_Next = NULL;
		if (nm.GroupsList == NULL)
		    nm.GroupsList = gp;
		if (pgp)
		    pgp->gr_Next = gp;
		gp->gr_Name = mapptr;
		mapptr += strlen(gp->gr_Name) + 1;
		gp->gr_Count = atoi(mapptr);
		mapptr += strlen(mapptr) + 1;
		pgl = NULL;
		for (i=0; i < gp->gr_Count; i++) {
		    gl = zalloc(&DnsMemPool, sizeof(GroupList));
		    if (gp->gr_Groups == NULL)
			gp->gr_Groups = gl;
		    if (pgl)
			pgl->next = gl;
		    gl->group = zallocStr(&DnsMemPool, mapptr);
		    mapptr += strlen(gl->group) + 1;
		    gl->next = NULL;
		    pgl = gl;
		}
		pgp = gp;
		nm.GroupCount++;
	    }
	}

	/*
	 * The map in use becomes the old one, unmapped by ClearOldAccessMap()
	 * once the callers have moved their pointers to the new one.
	 */
	memcpy(&oldaccessmap, &accessmap, sizeof(accessmap));
	memcpy(&accessmap, &nm, sizeof(accessmap));
    }

    Cache_Stamp = stamp;
    Cache_Loaded = 1;
    return(1);
}

/*
 * Remove the old mmap entries now that all the threads have been updated
 */
void
ClearOldAccessMap(void) {
    if (DebugOpt)
	printf("Clearing old accessmap\n");
    freeAccessMap(&oldaccessmap);
}

/*
 * Update all the mmap'ed authentication pointers because something chanaged
 */
void
SetAuthDetails(DnsRes *dres, char *which)
{
    int i;
    ReaderDef *rdp;
    Vserver *vsp;
    GroupDef *gdp;
    AuthDef *adp;

    if (DebugOpt)
	printf("Setting Auth Details for %s\n", which);
    for (rdp = accessmap.ReaderList, i = 0; i < accessmap.ReaderCount;
								i++, rdp++)
	if (strcmp(which, rdp->rd_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in accessmap\n", which);
	    break;
	}
    /*
     * A name that is not in the map: an access reload removed or renamed the
     * readerdef of an open session.  It has no rights, also when
     * dreader.access has a readerdef DEFAULT with some.  It only has the
     * vserver and the limits that apply to an open session (ratelimit,
     * bytelimit, the timeouts) of the first readerdef, DEFAULT, as before.
     * All such sessions of a process share EmptyReaderDef, and each reload
     * comes here for each of them, so it has the values of the map in use.
     * An empty name takes the first readerdef, DEFAULT, as before.
     */
    if (i >= accessmap.ReaderCount) {
        if (DebugOpt)
	    printf("Unable to locate %s in accessmap\n", which);
	rdp = accessmap.ReaderList;
	if (*which && rdp != NULL) {
	    memcpy(EmptyReaderDef.rd_Vserver, rdp->rd_Vserver, sizeof(rdp->rd_Vserver));
	    memcpy(EmptyReaderDef.rd_RateLimit, rdp->rd_RateLimit, sizeof(rdp->rd_RateLimit));
	    EmptyReaderDef.rd_RateLimitTax = rdp->rd_RateLimitTax;
	    EmptyReaderDef.rd_RateLimitRangeLow = rdp->rd_RateLimitRangeLow;
	    EmptyReaderDef.rd_RateLimitRangeHigh = rdp->rd_RateLimitRangeHigh;
	    EmptyReaderDef.rd_ByteLimit = rdp->rd_ByteLimit;
	    EmptyReaderDef.rd_IdleTimeout = rdp->rd_IdleTimeout;
	    EmptyReaderDef.rd_SessionTimeout = rdp->rd_SessionTimeout;
	    rdp = &EmptyReaderDef;
	}
    }
    if (rdp == NULL)	/* empty access map: deny, do not crash */
	rdp = &EmptyReaderDef;
    dres->dr_ReaderDef = rdp;
    
    for (vsp = accessmap.VServerList, i = 0; i < accessmap.VServerCount;
								i++, vsp++)
	/*
	 * If we are on a virtual interface, only check for the specified
	 * vserver.
	 */
	if (*dres->dr_VServer) {
	    if (strcmp(dres->dr_VServer, vsp->vs_Name) == 0) {
		if (DebugOpt)
		    printf("Found %s in dres virtuals\n", vsp->vs_Name);
		break;
	    }
	} else if (strcmp(rdp->rd_Vserver, vsp->vs_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in rd virtuals\n", vsp->vs_Name);
	    break;
	}
    /* The first VServer is always the default one */
    if (i >= accessmap.VServerCount) {
        if (DebugOpt)
	    printf("Unable to locate %s in virtuals\n",
		    *dres->dr_VServer ? dres->dr_VServer : rdp->rd_Vserver);
	vsp = accessmap.VServerList;
    }
    if (vsp == NULL)
	vsp = &EmptyVserver;
    dres->dr_VServerDef = vsp;
    
    for (gdp = accessmap.GroupsList, i = 0; i < accessmap.GroupCount;
						i++, gdp = gdp->gr_Next) {
	if (strcmp(rdp->rd_Groups, gdp->gr_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in accessmap groupslist\n", gdp->gr_Name);
	    break;
	}
    }
    /* The first group list is always everything */
    if (i >= accessmap.GroupCount) {
	if (DebugOpt)
	    printf("Unable to locate %s in accessmap groupslist\n", rdp->rd_Groups);
	gdp = accessmap.GroupsList;
    }
    if (gdp == NULL)
	gdp = &EmptyGroupDef;
    dres->dr_GroupDef = gdp;
    
    for (gdp = accessmap.GroupsList, i = 0; i < accessmap.GroupCount;
						i++, gdp = gdp->gr_Next) {
	if (strcmp(rdp->rd_ListGroups, gdp->gr_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in accessmap listgroupslist\n", gdp->gr_Name);
	    break;
	}
    }
    /* The first group list is always everything */
    if (i >= accessmap.GroupCount) {
	if (DebugOpt)
	    printf("Unable to locate %s in accessmap listgroupslist\n", rdp->rd_ListGroups);
	gdp = accessmap.GroupsList;
    }
    if (gdp == NULL)
	gdp = &EmptyGroupDef;
    dres->dr_ListGroupDef = gdp;
  
    
    for (gdp = accessmap.GroupsList, i = 0; i < accessmap.GroupCount;
						i++, gdp = gdp->gr_Next) {
	if (strcmp(rdp->rd_PostGroups, gdp->gr_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in accessmap postgroupslist\n", gdp->gr_Name);
	    break;
	}
    }
    /* The first group list is always everything */
    if (i >= accessmap.GroupCount) {
	if (DebugOpt)
	    printf("Unable to locate %s in accessmap postgroupslist\n", rdp->rd_PostGroups);
	gdp = accessmap.GroupsList;
    }
    if (gdp == NULL)
	gdp = &EmptyGroupDef;
    dres->dr_PostGroupDef = gdp;

    /* no readerdef: no groups, not the first list (see EmptyReaderDef) */
    if (rdp == &EmptyReaderDef)
	dres->dr_GroupDef = dres->dr_ListGroupDef = dres->dr_PostGroupDef = &EmptyGroupDef;

    for (adp = accessmap.AuthList, i = 0; i < accessmap.AuthCount; i++, adp++)
	if (strcmp(rdp->rd_Auth, adp->au_Name) == 0) {
	    if (DebugOpt)
		printf("Found %s in accessmap authlist\n", adp->au_Name);
	    break;
	}
    /*
     * No authdef of that name: no access.  A dreader.access with such a name
     * is not installed (checkReaderRefs()), so this is an access cache that an
     * earlier build made.  The first authdef stands for no login, so it is
     * the readerdef that must give no rights.
     */
    if (i >= accessmap.AuthCount) {
	if (DebugOpt)
	    printf("Unable to locate %s in accessmap authlist - USING NO ACCESS\n", rdp->rd_Auth);
	adp = accessmap.AuthList;
	dres->dr_ReaderDef = &EmptyReaderDef;
    }
    if (adp == NULL)
	adp = &EmptyAuthDef;
    dres->dr_AuthDef = adp;

    if (dres->dr_ReaderDef->rd_Read)
	dres->dr_Flags |= DF_READ;
    else
	dres->dr_Flags &= ~DF_READ;
    /* SQLite overview accepts feeds only in live mode. No local posting. */
    if (dres->dr_ReaderDef->rd_Post && !DOpts.ReaderOverSqlite)
	dres->dr_Flags |= DF_POST;
    else
	dres->dr_Flags &= ~DF_POST;
    if (dres->dr_ReaderDef->rd_Feed && (!DOpts.ReaderOverSqlite || DOpts.ReaderOverLive))
	dres->dr_Flags |= DF_FEED;
    else
	dres->dr_Flags &= ~DF_FEED;
    if (dres->dr_ReaderDef->rd_Status)
	dres->dr_Flags |= DF_STATUS;
    else
	dres->dr_Flags &= ~DF_STATUS;
    /*
     * useproxied and haproxy: the first line of a connection names the
     * client (NNCommand2()).  They are set only while no line has been
     * read from the client (DF_LINEREAD; the hand-backs for the client's
     * own check and for a login keep it, an access reload leaves it).
     * After the first line, the proxy's or a direct client's command, the
     * next line would otherwise be read as a proxy line whenever the
     * readerdef has them: when the proxied client's own access line gives
     * such a readerdef, or a login or a reload gives one to a direct
     * client.  The client would be refused, or get the address it names.
     */
    if (dres->dr_ReaderDef->rd_UseProxied &&
	    (dres->dr_Flags & DF_LINEREAD) == 0)
      dres->dr_Flags |= DF_USEPROXIED;
    else
      dres->dr_Flags &= ~DF_USEPROXIED;
    if (dres->dr_ReaderDef->rd_HaProxy &&
	    (dres->dr_Flags & DF_LINEREAD) == 0)
      dres->dr_Flags |= DF_HAPROXY;
    else
      dres->dr_Flags &= ~DF_HAPROXY;
    if (dres->dr_ReaderDef->rd_Quiet)
	dres->dr_Flags |= DF_QUIET;
    else
	dres->dr_Flags &= ~DF_QUIET;
    if (dres->dr_ReaderDef->rd_GroupLog)
	dres->dr_Flags |= DF_GROUPLOG;
    else
	dres->dr_Flags &= ~DF_GROUPLOG;
    if (dres->dr_ReaderDef->rd_ControlPost)
	dres->dr_Flags |= DF_CONTROLPOST;
    else
	dres->dr_Flags &= ~DF_CONTROLPOST;
}

/*
 * This gets called for each thread to update the pointers if the
 * mmapped info had been updated
 */
void
UpdateAuthDetails(ForkDesc *desc)
{
    Connection *conn = desc->d_Data;

    if (DebugOpt)
	printf("Updating auth details\n");
    /*
     * A link to a spool or post server is not a client: AddServer() leaves
     * its dr_ReaderDef NULL so that no client limit (idletimeout,
     * sessiontimeout, ratelimit) applies to it.
     */
    if (desc->d_Type == THREAD_SPOOL || desc->d_Type == THREAD_POST)
	return;
    if (conn && !conn->co_Auth.dr_StaticAuth)
	SetAuthDetails(&conn->co_Auth, conn->co_Auth.dr_ReaderName);
}

void
getRateLimitCmds(char *opt, ReaderDef *rd)
{
   int i;
   int rl;
   char *p;

   rl = atoi(opt);
   while (*opt && !isspace((unsigned char)*opt))
	opt++;
   while (*opt && isspace((unsigned char)*opt))
	opt++;
   if (!*opt)
	for (i = 0; i < DRBC_XXXX; i++)
	    rd->rd_RateLimit[i] = rl;
   else for (p = strtok(opt, " ,"); p != NULL; p = strtok(NULL, " ,")) {
	if (strcmp(p, "other") == 0)
	    rd->rd_RateLimit[DRBC_NONE] = rl;
	else if (strcmp(p, "article") == 0)
	    rd->rd_RateLimit[DRBC_ARTICLE] = rl;
	else if (strcmp(p, "head") == 0)
	    rd->rd_RateLimit[DRBC_HEAD] = rl;
	else if (strcmp(p, "body") == 0)
	    rd->rd_RateLimit[DRBC_BODY] = rl;
	else if (strcmp(p, "list") == 0)
	    rd->rd_RateLimit[DRBC_LIST] = rl;
	else if (strcmp(p, "xover") == 0)
	    rd->rd_RateLimit[DRBC_XOVER] = rl;
	else if (strcmp(p, "xhdr") == 0)
	    rd->rd_RateLimit[DRBC_XHDR] = rl;
	else if (strcmp(p, "xzver") == 0)
	    rd->rd_RateLimit[DRBC_XZVER] = rl;
   }
}

/*
 * PrintAuthDetails(): Used for debugging - print all auth info for a thread
 */
void
PrintAuthDetails(DnsRes *dres)
{
    int i;
    printf("dr_ReaderName: %s\n", dres->dr_ReaderName);
    printf("dr_Flags: %x\n", dres->dr_Flags);
    printf("rd_Name: %s\n", dres->dr_ReaderDef->rd_Name);
    printf(" rd_Read: %d\n", dres->dr_ReaderDef->rd_Read);
    printf(" rd_Post: %d\n", dres->dr_ReaderDef->rd_Post);
    printf(" rd_Auth: %s\n", dres->dr_ReaderDef->rd_Auth);
    printf(" rd_Groups: %s\n", dres->dr_ReaderDef->rd_Groups);
    printf(" rd_ListGroups: %s\n", dres->dr_ReaderDef->rd_ListGroups);
    printf(" rd_PostGroups: %s\n", dres->dr_ReaderDef->rd_PostGroups);
    printf(" rd_Vserver: %s\n", dres->dr_ReaderDef->rd_Vserver);
    printf(" rd_MaxConnTotal: %d\n", dres->dr_ReaderDef->rd_MaxConnTotal);
    printf(" rd_MaxConnPerHost: %d\n", dres->dr_ReaderDef->rd_MaxConnPerHost);
    printf(" rd_MaxConnPerUser: %d\n", dres->dr_ReaderDef->rd_MaxConnPerUser);
    printf(" rd_MaxConnPerGroup: %d\n", dres->dr_ReaderDef->rd_MaxConnPerGroup);
    printf(" rd_MaxConnPerVs: %d\n", dres->dr_ReaderDef->rd_MaxConnPerVs);
    printf(" rd_RateLimitTax: %d\n", dres->dr_ReaderDef->rd_RateLimitTax);
    printf(" rd_RateLimitRange: %d-%d\n", dres->dr_ReaderDef->rd_RateLimitRangeLow, dres->dr_ReaderDef->rd_RateLimitRangeHigh);
    printf(" rd_RateLimit: ");
    for (i = 0; i < DRBC_XXXX; i++)
	printf("%d ", dres->dr_ReaderDef->rd_RateLimit[i]);
    printf("\n");
    printf(" rd_ByteLimit: %d\n", dres->dr_ReaderDef->rd_ByteLimit);
    printf(" rd_IdleTimeout: %d\n", (int)dres->dr_ReaderDef->rd_IdleTimeout);
    printf(" rd_SessionTimeout: %d\n", (int)dres->dr_ReaderDef->rd_SessionTimeout);
    printf(" rd_GroupLog: %d\n", dres->dr_ReaderDef->rd_GroupLog);
    printf(" rd_UseVerifiedDns: %d\n", dres->dr_ReaderDef->rd_UseVerifiedDns);
    printf(" rd_DenyMismatchedDns: %d\n", dres->dr_ReaderDef->rd_DenyMismatchedDns);
    printf(" rd_DenyNoDns: %d\n", dres->dr_ReaderDef->rd_DenyNoDns);
    printf(" rd_CheckPostGroups: %d\n", dres->dr_ReaderDef->rd_CheckPostGroups);
    printf(" rd_AllowApprove: %d\n", dres->dr_ReaderDef->rd_AllowApprove);
    printf(" rd_LogCmd: %d\n", dres->dr_ReaderDef->rd_LogCmd);
#ifdef	IP_TOS
    printf(" rd_SetTOS: %d\n", dres->dr_ReaderDef->rd_SetTOS);
#endif
    printf(" rd_RxBufSize: %d\n", dres->dr_ReaderDef->rd_RxBufSize);
    printf(" rd_TxBufSize: %d\n", dres->dr_ReaderDef->rd_TxBufSize);
   printf("vs_Name: %s\n", dres->dr_VServerDef->vs_Name);
    printf(" vs_HostName: %s\n", dres->dr_VServerDef->vs_HostName);
    printf(" vs_ClusterName: %s\n", dres->dr_VServerDef->vs_ClusterName);
    printf(" vs_PostPath: %s\n", dres->dr_VServerDef->vs_PostPath);
    printf(" vs_NoXrefHostUpdate: %d\n", dres->dr_VServerDef->vs_NoXrefHostUpdate);
    printf(" vs_NoReadPath: %d\n", dres->dr_VServerDef->vs_NoReadPath);
    printf(" vs_NewsAdm: %s\n", dres->dr_VServerDef->vs_NewsAdm);
    printf(" vs_Org: %s\n", dres->dr_VServerDef->vs_Org);
    printf(" vs_AbuseTo: %s\n", dres->dr_VServerDef->vs_AbuseTo);
    printf(" vs_CryptPw: %s\n", dres->dr_VServerDef->vs_CryptPw);
    printf(" vs_CanLockAdmin: %s\n", dres->dr_VServerDef->vs_CanLockAdmin[0][0] ? "set" : "none");
    printf(" vs_CanLockUser: %s\n", dres->dr_VServerDef->vs_CanLockUser[0][0] ? "set" : "none");
    printf(" vs_NoCanLockSha1: %d\n", dres->dr_VServerDef->vs_NoCanLockSha1);
    printf(" vs_Rfc5537: %d\n", dres->dr_VServerDef->vs_Rfc5537);
    printf(" vs_ShowPoster: %d\n", dres->dr_VServerDef->vs_ShowPoster);
    printf(" vs_HidePostHost: %d\n", dres->dr_VServerDef->vs_HidePostHost);
    printf(" vs_Interface: %s\n", "XXX"); /* dres->dr_VServerDef->vs_Interface); */
    printf(" vs_AccessFile: %s\n", dres->dr_VServerDef->vs_AccessFile);
   printf("au_Name: %s\n", dres->dr_AuthDef->au_Name);
   printf(" au_File: %s\n", dres->dr_AuthDef->au_File);
   printf(" au_Cdb: %s\n", dres->dr_AuthDef->au_Cdb);
   printf(" au_Db: %s\n", dres->dr_AuthDef->au_Db);
   printf(" au_External: %s\n", dres->dr_AuthDef->au_External);
   printf(" au_Radius: %s\n", dres->dr_AuthDef->au_Radius);
   printf(" au_NetRemote: %s\n", dres->dr_AuthDef->au_NetRemote);
   printf(" au_Perl: %s\n", dres->dr_AuthDef->au_Perl);
   printf(" au_PAM: %s\n", dres->dr_AuthDef->au_PAM);
   printf(" au_User: %s\n", dres->dr_AuthDef->au_User);
   printf(" au_Pass: %s\n", dres->dr_AuthDef->au_Pass);
   printf(" au_AddRealm: %s\n", dres->dr_AuthDef->au_AddRealm);
   printf(" au_Realm: %s\n", dres->dr_AuthDef->au_Realm);
   printf(" au_Ident: %d\n", dres->dr_AuthDef->au_Ident);
   printf("gr_Name: %s (%d)\n", dres->dr_GroupDef->gr_Name, dres->dr_GroupDef->gr_Count);
   {
	GroupList *gp;
	int i;
	for (gp = dres->dr_GroupDef->gr_Groups, i = 0;
		 i < dres->dr_GroupDef->gr_Count; i++, gp = gp->next)
	    printf(" group: %s\n", gp->group);
   }
}
