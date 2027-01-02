/* TODO: backoff algorithm */
/* TODO: moderator mail error check */
/* TODO: check if authenticated users are properly put in X-Trace */

/*
 * POST.C
 *
 *	Post an article.  The article is posted to one or several of the
 *	upstream servers depending on prioritization and the existence of
 *	the 'P'ost flag.  
 *
 *	The article is loaded into memory prior to posting.  If no servers
 *	are available, the article is written to a local posting queue and
 *	the post is retried later.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"

#ifdef	POST_FORCEMSGID
#ifndef	POST_CKPATHLOOP
#error	"Please go back and read the message in vendor.h about POST_FORCEMSGID"
#endif
#endif

#ifdef	POST_CFILTERHOOK
char *PostCFilter(char *base, int artLen, Connection *conn);
#endif
#ifdef        POST_XFILTERHOOK
char *PostXFilter(char *base, int artLen, Connection *conn);
#endif

#ifdef	POST_CRYPTXTRACE
char *aes_encrypt(char *pass, unsigned char *data, size_t data_sz);
unsigned char *sha256hash(char *);
#endif

Prototype void NNPostBuffer(Connection *conn);
Prototype void NNPostCommand1(Connection *conn);
Prototype void PostLogRefused(Connection *conn, const char *msgid, const char *reply);

void NNPostResponse1(Connection *conn);
static void postNoAnswer(Connection *conn, int silent);
Prototype void NNPostArticle1(Connection *conn);
void NNPostResponse2(Connection *conn);
int MailIfModerated(char *groups, Connection *conn, const char **perr);
int ModeratorAddress(const char *group, char *addr, size_t addrLen);
int MailToModerator(Connection *conn, const char *mailDest);
int CheckGroupModeration(const char *group);
void GenerateDistribution(MBufHead *mbuf, char *newsGrps);
int BreakIfBadGroup(char *groups, Connection *conn);
int CheckValidRestrictedGroup(const char *group);
const char *PostRefusedGroup(char *groups, char *pstatus);
int HeaderCmp(const char *big, const char *little, char **errMsg);
void PostInjectionHeaders(MBufHead *mb, Connection *conn, time_t t, const char *cryptpw, const char *cryptgen, int addDate);
const char *PostDate(char *buf, int size, time_t t);
const char *PostDateCheck(const char *h, int l, int nameLen, const char *name);

/*
 * PostLogRefused() - the post log line for a post dreaderd refused, or that
 *		      the moderator mail or the server it went to refused:
 *		      who (as on the "post ok" line), the Message-ID ("-"
 *		      when there is none yet) and the reply the client got.
 */
void
PostLogRefused(Connection *conn, const char *msgid, const char *reply)
{
    char r[256];
    int n;

    if (conn == NULL)
	return;
    snprintf(r, sizeof(r), "%s", reply ? reply : "");
    n = strlen(r);
    while (n > 0 && (r[n - 1] == '\n' || r[n - 1] == '\r'))
	r[--n] = 0;
    LogPost(
	LOG_NOTICE,
	"%s%s%s%s%s (%s) post refused %s %s",
	*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
	*conn->co_Auth.dr_AuthUser ? "/" : "",
	(conn->co_Auth.dr_IdentUser[0] ? conn->co_Auth.dr_IdentUser : ""),
	(conn->co_Auth.dr_IdentUser[0] ? "@" : ""),
	conn->co_Auth.dr_Host,
	NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 1, 1),
	(msgid && *msgid) ? msgid : "-",
	r
    );
}

/* JG19990908 don't publicize NNPH's, but still present a NNPH field that
   can be used to identify posts from the same node (i.e. for things like
   UPS and DSRS).  Hash changes every 1hour. */

char *NNPHMangle(char *vserv, char *node, char *cryptpw)
{
	/* node and vserv are host names (DNSHOSTLEN): all of each goes into the hash */
	char buffer[2 * DNSHOSTLEN + 128], md5buf[34];
	static char res[DNSHOSTLEN + 16];

	/* This string is arbitrary, as long as it is the same for
	   any given node, you're ok */
	snprintf(buffer, sizeof(buffer), "%s/%d/%s/%s", node, (int)time(NULL) / 3600, vserv, cryptpw);
	/* Safety: in the event we cant md5, then leave some useful
	   data in md5buf */
	snprintf(md5buf, sizeof(md5buf), "%s", node);
#ifdef	POST_CRYPTXTRACE
	md5hashstr((md5hash_t *)sha256hash(buffer), md5buf);
#else
	md5hashstr(md5hash(buffer), md5buf);
#endif
	/* Clip the string.  8 digits is enough */
	md5buf[8] = '\0';
	snprintf(res, sizeof(res), "%s.%s", md5buf, vserv);
	return(res);
}

#ifdef	POST_CRYPTXTRACE
/*
 * XTRAMANGLEMAX - the size of XTRAMangle()'s result: the base64 of a
 * 639-byte xtrace, salted: 16 + 640 bytes, 876 characters (a posting-host or
 * posting-account of Injection-Info is shorter)
 */
#define XTRAMANGLEMAX	900

char *XTRAMangle(char *xtrace, char *cryptpw)
{
	static char res[XTRAMANGLEMAX];
	char *c = aes_encrypt(cryptpw, (unsigned char *)xtrace, strlen(xtrace));
	if (c != NULL) {
	    snprintf(res, sizeof(res), "%s", c);
	    free(c);
	    return res;
	}
	return "unavailable";
}
#endif



/*
 * PostDate() - t as an RFC 5322 3.3 <date-time> in UTC, the form RFC 5536
 *		3.1.1 wants generated: "Thu, 05 Nov 2026 12:00:00 +0000 (UTC)"
 *		(not the obsolete "GMT" zone; the names are fixed, not the
 *		locale's).  Returns buf.
 */
const char *
PostDate(char *buf, int size, time_t t)
{
    static const char *wd[] = { "Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat" };
    static const char *mo[] = { "Jan", "Feb", "Mar", "Apr", "May", "Jun",
				"Jul", "Aug", "Sep", "Oct", "Nov", "Dec" };
    struct tm tm;

    if (gmtime_r(&t, &tm) == NULL) {
	t = 0;
	gmtime_r(&t, &tm);
    }
    snprintf(buf, size, "%s, %02d %s %04d %02d:%02d:%02d +0000 (UTC)",
	wd[tm.tm_wday], tm.tm_mday, mo[tm.tm_mon], tm.tm_year + 1900,
	tm.tm_hour, tm.tm_min, tm.tm_sec);
    return(buf);
}

/*
 * PostDateCheck() - RFC 5537 3.5 step 3 for a poster's Date or
 *		Injection-Date header (h, l bytes, the name nameLen long):
 *		refused if it cannot be read, if it is more than 24 hours
 *		in the future, or if it is older than the feeder accepts
 *		(feedermaxacceptage, never less than 72 hours; no limit when
 *		that is 0).  Returns the 441 reply, or NULL.
 */
const char *
PostDateCheck(const char *h, int l, int nameLen, const char *name)
{
    static char msg[96];
    char v[256];
    int n = l - nameLen - 1;	/* after "Name:" */
    time_t now = time(NULL);
    time_t d;

    if (n < 0)
	n = 0;
    if (n >= (int)sizeof(v))
	n = sizeof(v) - 1;
    memcpy(v, h + nameLen + 1, n);
    v[n] = 0;
    if ((d = parsedate(v)) == (time_t)-1) {
	snprintf(msg, sizeof(msg), "441 Bad %s header\r\n", name);
	return(msg);
    }
    if ((long long)d - (long long)now > 24 * 60 * 60) {
	snprintf(msg, sizeof(msg), "441 %s is in the future\r\n", name);
	return(msg);
    }
    if (DOpts.FeederMaxAcceptAge > 0) {
	long long maxAge = DOpts.FeederMaxAcceptAge;

	if (maxAge < 72 * 60 * 60)
	    maxAge = 72 * 60 * 60;
	if ((long long)now - (long long)d > maxAge) {
	    snprintf(msg, sizeof(msg), "441 %s is too old\r\n", name);
	    return(msg);
	}
    }
    return(NULL);
}

/*
 * injQuoted() - a <quoted-string> (RFC 5322 3.2.4) for an Injection-Info
 *		 parameter value: '"' and '\\' escaped, control characters
 *		 left out.
 */
static void
injQuoted(MBufHead *mb, const char *v)
{
    char buf[NI_MAXHOST + 1024];
    int n = 0;

    buf[n++] = '"';
    for (; *v && n < (int)sizeof(buf) - 3; ++v) {
	unsigned char c = (unsigned char)*v;

	if (c < 0x20 || c == 0x7f)
	    continue;
	if (c == '"' || c == '\\')
	    buf[n++] = '\\';
	buf[n++] = c;
    }
    buf[n++] = '"';
    MBWrite(mb, buf, n);
}

/*
 * PostInjectionHeaders() - Injection-Info (RFC 5536 3.2.8) and, with
 *		addDate, Injection-Date (3.2.7) for a post (F-07).
 *
 *	Injection-Info carries what NNTP-Posting-Host, X-Trace and
 *	X-Complaints-To carried, each in its own parameter (RFC 5536 3.2.8):
 *	posting-host, unless "showposthost no", is the client's host and
 *	address; posting-account, only with "showposter yes", is the name
 *	the client logged in with.  With a cryptpw both are encrypted as
 *	X-Trace is, "C=<base64>" ("G=gen,C=..." with a generation), so the
 *	admin can read them back with the cryptpw (openssl enc -d
 *	-aes-256-cbc -md sha256 -a -A).  mail-complaints-to is abuseto.
 *	No logging-data:
 *	the "post ok" log line has the Message-ID, which finds the post.
 *	Folded before each parameter (3.2.8: folding only around the ";").
 */
/*
 * injIdent() - the injecting agent's <path-identity> for Injection-Info:
 *		the postpath element that comes right before "!.POSTED" in
 *		the Path (the last one of a postpath "a!b"), else hostname.
 *		Empty when neither is set.
 */
static const char *
injIdent(const Vserver *vs, char *buf, int size)
{
    const char *p = vs->vs_PostPath;

    if (*p) {
	const char *q = strrchr(p, '!');

	snprintf(buf, size, "%s", q ? q + 1 : p);
    } else {
	snprintf(buf, size, "%s", vs->vs_HostName);
    }
    return(buf);
}

/*
 * injCrypted() - plain as an Injection-Info parameter value encrypted with
 *		  cryptpw as X-Trace is: "C=<base64>", or "G=gen,C=<base64>".
 */
#ifdef	POST_CRYPTXTRACE
static void
injCrypted(MBufHead *mb, const char *plain, const char *cryptpw, const char *cryptgen)
{
    char enc[XTRAMANGLEMAX + 72];	/* "G=", the generation (60), ",C=" and XTRAMangle() */

    if (cryptgen)
	snprintf(enc, sizeof(enc), "G=%.60s,C=%s", cryptgen, XTRAMangle((char *)plain, (char *)cryptpw));
    else
	snprintf(enc, sizeof(enc), "C=%s", XTRAMangle((char *)plain, (char *)cryptpw));
    injQuoted(mb, enc);
}
#endif

void
PostInjectionHeaders(MBufHead *mb, Connection *conn, time_t t, const char *cryptpw, const char *cryptgen, int addDate)
{
    const Vserver *vs = conn->co_Auth.dr_VServerDef;
    char ident[DNSHOSTLEN];
    char addr[NI_MAXHOST + 8];		/* the client's address, for posting-host */
    const char *a;

    /* NetAddrToSt() returns a static buffer: copy each form */
    a = NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 0, 0);
    snprintf(addr, sizeof(addr), "%s", a ? a : "");

    if (addDate) {
	char db[40];

	MBPrintf(mb, "Injection-Date: %s\r\n", PostDate(db, sizeof(db), t));
	conn->co_Flags |= COF_POSTINJDATE;
    }

    /* the caller writes the old trace headers when there is no ident */
    if (injIdent(vs, ident, sizeof(ident))[0] == 0)
	return;
    MBPrintf(mb, "Injection-Info: %s", ident);

    if (! conn->co_Auth.dr_ReaderDef->rd_TurnOffNNPH && ! vs->vs_HidePostHost) {
	char hv[sizeof(conn->co_Auth.dr_Host) + sizeof(addr) + 2];

	if (addr[0] == 0 || strcmp(conn->co_Auth.dr_Host, addr) == 0)
	    snprintf(hv, sizeof(hv), "%s", conn->co_Auth.dr_Host);
	else
	    snprintf(hv, sizeof(hv), "%s:%s", conn->co_Auth.dr_Host, addr);
	MBPrintf(mb, ";\r\n\tposting-host=");
#ifdef	POST_CRYPTXTRACE
	if (cryptpw)
	    injCrypted(mb, hv, cryptpw, cryptgen);
	else
#else
	/* without the encryption built in, the hourly hash */
	if (cryptpw)
	    injQuoted(mb, NNPHMangle((char *)vs->vs_ClusterName,
		    conn->co_Auth.dr_Host, (char *)cryptpw));
	else
#endif
	    injQuoted(mb, hv);
    }

    if (vs->vs_ShowPoster && *conn->co_Auth.dr_AuthUser) {
	MBPrintf(mb, ";\r\n\tposting-account=");
#ifdef	POST_CRYPTXTRACE
	if (cryptpw)
	    injCrypted(mb, conn->co_Auth.dr_AuthUser, cryptpw, cryptgen);
	else
#endif
	    injQuoted(mb, conn->co_Auth.dr_AuthUser);
    }

    if (*vs->vs_AbuseTo) {
	MBPrintf(mb, ";\r\n\tmail-complaints-to=");
	injQuoted(mb, vs->vs_AbuseTo);
    }
    MBPrintf(mb, "\r\n");
}

/*
 * Check to see if the header named in "little" matches the line
 * in big, including simple RFC1036 conformance check (i.e. 
 * little of "Message-ID" errors out on "Message-ID:<foo>" due 
 * to missing whitespace).
 */

int
HeaderCmp(const char *big, const char *little, char **errMsg)
{
	size_t n;
	int rval;

	n = strlen(little);

	if (((rval = strncasecmp(big, little, n))) == 0) {

		// Verify the colon-whitespace
		if (*(big + n) == ':') {
			if (*(big + n + 1) != ' ' &&
			    *(big + n + 1) != '\t') {
				*errMsg = "441 Header does not conform to RFC1036\r\n";
			}
		} else {
			rval = 1;
		}
	}
	return(rval);
}




/*
 * PathPosted() - does a Path header field body (len bytes) contain the
 *		  "POSTED" <diag-keyword> (RFC 5537 3.2.1: ".POSTED", optionally
 *		  followed by "." and a host), the mark an injecting agent leaves?
 *		  In any case: an ABNF string is case-insensitive (RFC 5234 2.3).
 */
static int
PathPosted(const char *p, int len)
{
    int i;

    for (i = 0; i + 7 <= len; ++i) {
	if ((i == 0 || p[i-1] == '!' || p[i-1] == ' ' || p[i-1] == '\t') &&
	    strncasecmp(p + i, ".POSTED", 7) == 0 &&
	    (i + 7 == len || strchr("!.\r\n \t", p[i+7]) != NULL))
	    return(1);
    }
    return(0);
}

#define CANLOCK_HDRMAX	1024	/* longest Cancel-Lock or Cancel-Key value of a poster that we add to */
#define CANLOCK_ELEMMAX	400	/* longest element in it: keeps a header line below 998 bytes */
#define CANLOCK_LISTMAX	(CANLOCK_HDRMAX + 2 * CANLOCK_MAXSECRETS * 2 * 2 * 64)

/*
 * cancelWordEnds() - 1 if the word "cancel" of a Control or Also-Control
 *		      header ends at p (n bytes of the header, its line end
 *		      included, follow the word).  A CR ends it only at the
 *		      end of a line: the feeder and dreaderd leave out any
 *		      other CR and read "cancel", CR and "x" as "cancelx".
 */
static int
cancelWordEnds(const char *p, int n)
{
    if (n < 1)
	return(0);
    if (*p == '\r')
	return(n > 1 && p[1] == '\n');
    return(isspace((unsigned char)*p) != 0);
}

/*
 * canLockTarget() - copy the Message-ID that the value of a "Control: cancel"
 * or "Supersedes" header names (n bytes at v) into buf, which must hold
 * MAXMSGIDLEN + 1 bytes.  buf is empty when the value is not a Message-ID.
 */
static void
canLockTarget(const char *v, int n, char *buf)
{
    int i;
    int len;

    buf[0] = 0;
    while (n > 0 && (*v == ' ' || *v == '\t' || *v == '\r' || *v == '\n')) {
	++v;
	--n;
    }
    if (n < 3 || *v != '<')
	return;
    for (i = 1; i < n && v[i] != '>'; ++i) {
	if (v[i] == '<' || v[i] == ' ' || v[i] == '\t' || v[i] == '\r' || v[i] == '\n')
	    return;
    }
    len = i + 1;
    if (i >= n || len > MAXMSGIDLEN)
	return;
    memcpy(buf, v, len);
    buf[len] = 0;
}

/*
 * canLockUid() - the user-id that goes into the user's Cancel-Key (RFC 8315
 * section 4) for this connection, or NULL when it has none: the AUTHINFO
 * user (not one that was ignored), or the client's address, as the readerdef
 * addcanlockuser says.
 */
static const char *
canLockUid(Connection *conn, char *buf, int bufLen)
{
    const char *u = conn->co_Auth.dr_AuthUser;

    switch (conn->co_Auth.dr_ReaderDef->rd_AddCanLockUser) {
    case CANLOCK_USER_NONE:
	return(NULL);
    case CANLOCK_USER_IP:
	snprintf(buf, bufLen, "%s", NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 0, 0));
	return(*buf ? buf : NULL);
    }
    if (*u == 0 || *u == '!' || (conn->co_Auth.dr_Flags & DF_IGNORED_AUTH_LONG))
	return(NULL);
    snprintf(buf, bufLen, "%s", u);
    return(buf);
}

/*
 * canLockAppend() - append the element "scheme:value" (no space first in an
 * empty list) to the list in out, outLen bytes.  Returns 0 when it doesn't
 * fit.
 */
static int
canLockAppend(char *out, int outLen, const char *element)
{
    int n = strlen(out);

    if (n + (n ? 1 : 0) + (int)strlen(element) + 1 > outLen)
	return(0);
    snprintf(out + n, outLen - n, "%s%s", n ? " " : "", element);
    return(1);
}

/*
 * canLockLocks() - append the Cancel-Lock elements for each secret in
 * secrets and a user-id ("" for the admin secrets) to out: sha256, and sha1
 * unless the vserverdef has canlocksha1 no (deprecated by RFC 8315 section 6,
 * kept for older readers and servers that only know it).  Like INN, every
 * secret makes its locks, so articles stay cancellable while a secret is
 * being replaced.
 */
static void
canLockLocks(char *out, int outLen, const Vserver *vs, const char secrets[][CANLOCK_SECRETLEN], const char *uid, const char *mid)
{
    static const char *schemes[] = { "sha256", "sha1" };
    int i;
    int j;

    for (j = 0; j < CANLOCK_MAXSECRETS && secrets[j][0]; ++j) {
	for (i = 0; i < 2; ++i) {
	    char lock[192];

	    if (i == 1 && vs->vs_NoCanLockSha1)
		break;
	    if (CanLockLock(schemes[i], secrets[j], uid, mid, lock, sizeof(lock)) < 0 ||
		!canLockAppend(out, outLen, lock))
		logit(LOG_ERR, "Cancel-Lock: cannot make a %s lock for %s", schemes[i], mid);
	}
    }
}

/*
 * canLockKeys() - append the Cancel-Key elements for the target of a cancel
 * or supersede to out: one per user secret and scheme, as INN's nnrpd adds
 * them.
 */
static void
canLockKeys(char *out, int outLen, const Vserver *vs, const char *uid, const char *target)
{
    static const char *schemes[] = { "sha256", "sha1" };
    int i;
    int j;

    for (j = 0; j < CANLOCK_MAXSECRETS && vs->vs_CanLockUser[j][0]; ++j) {
	for (i = 0; i < 2; ++i) {
	    char key[192];

	    if (i == 1 && vs->vs_NoCanLockSha1)
		break;
	    if (CanLockKey(schemes[i], vs->vs_CanLockUser[j], uid, target, key, sizeof(key)) < 0 ||
		!canLockAppend(out, outLen, key))
		logit(LOG_ERR, "Cancel-Key: cannot make a %s key for %s", schemes[i], target);
	}
    }
}

/*
 * canLockCapture() - copy the value of the header called name that starts at
 * hdr (l bytes with its folded lines) into buf, unfolded and without the
 * white space around it.  Returns 1 on success, 0 when it doesn't fit or an
 * element is longer than CANLOCK_ELEMMAX (a real lock or key is 100 bytes or
 * less).
 */
static int
canLockCapture(const char *hdr, int l, const char *name, char *buf, int bufLen)
{
    char *v = buf;
    int n;

    if (CanLockFindHeader(hdr, l, name, buf, bufLen) != 1)
	return(0);
    n = strlen(v);
    while (n > 0 && isspace((unsigned char)v[n - 1]))
	v[--n] = 0;
    while (isspace((unsigned char)*v))
	++v;
    memmove(buf, v, strlen(v) + 1);
    for (v = buf; *v; v += n) {
	v += strspn(v, " ");
	n = strcspn(v, " ");
	if (n > CANLOCK_ELEMMAX)
	    return(0);
    }
    return(1);
}

/*
 * canLockEmit() - write a header called name with the elements in list,
 * folded before 76 columns (RFC 5322) so that it stays a legal line however
 * many elements there are.
 */
static void
canLockEmit(MBufHead *mb, const char *name, const char *list)
{
    int col = strlen(name) + 1;
    int first = 1;

    MBPrintf(mb, "%s:", name);
    while (*list) {
	int n;

	list += strspn(list, " ");
	n = strcspn(list, " ");
	if (n == 0)
	    break;
	if (!first && col + 1 + n > 76) {
	    MBWrite(mb, "\r\n\t", 3);
	    col = 8;
	} else {
	    MBWrite(mb, " ", 1);
	    col += 1;
	}
	MBWrite(mb, list, n);
	col += n;
	list += n;
	first = 0;
    }
    MBWrite(mb, "\r\n", 2);
}

/* RFC 5536 3.1.4: reserved whole names/components, not substrings. */
static int
PostReservedName(const char *name, int len, int control, int point)
{
    int start = 0;
    int i;

    if ((len == 6 && strncasecmp(name, "poster", 6) == 0) ||
	(len == 4 && strncasecmp(name, "junk", 4) == 0))
	return(1);
    for (i = 0; i <= len; ++i) {
	if (i == len || name[i] == '.') {
	    int n = i - start;
	    const char *p = name + start;

	    if (n == 3 && (strncasecmp(p, "all", 3) == 0 ||
			  strncasecmp(p, "ctl", 3) == 0))
		return(1);
	    if (start == 0 &&
		((n == 7 && strncasecmp(p, "example", 7) == 0) ||
		 (n == 2 && strncasecmp(p, "to", 2) == 0 && (!point || len <= 3)) ||
		 (n == 7 && strncasecmp(p, "control", 7) == 0 && !control)))
		return(1);
	    start = i + 1;
	}
    }
    return(0);
}

static const char *
PostReservedGroup(const char *groups, int control, int point)
{
    static char name[MAXGNAME + 1];

    while (*groups) {
	const char *end = strchr(groups, ',');
	int n = end ? (int)(end - groups) : (int)strlen(groups);

	if (PostReservedName(groups, n, control, point)) {
	    snprintf(name, sizeof(name), "%.*s", n, groups);
	    return(name);
	}
	if (!end)
	    break;
	groups = end + 1;
    }
    return(NULL);
}

/*
 * Strict POST policy for RFC 5536 2.2: each physical header line is at
 * most 998 octets without CRLF. Folded fields may be longer in total.
 * Stop at the header/body separator; transport limits handle the body.
 */
static int
PostHeaderLinesFit(const char *base, int len)
{
    int start = 0;
    int i;

    for (i = 0; i < len; ++i) {
	if (base[i] == '\n') {
	    int n = i - start;

	    if (n > 0 && base[i - 1] == '\r')
		--n;
	    if (n == 0)
		return(1);
	    if (n > 998)
		return(0);
	    start = i + 1;
	}
    }
    return(len - start <= 998);
}

/* RFC 5536 3.3.1: an unsigned decimal, no comments or folding. */
static int
PostLinesValid(const char *header, int len)
{
    const char *p = header + 6;
    const char *end = header + len;
    const char *digits;

    if (end > p && end[-1] == '\n')
        --end;
    if (end > p && end[-1] == '\r')
        --end;
    while (p < end && (*p == ' ' || *p == '\t'))
        ++p;
    digits = p;
    while (p < end && *p >= '0' && *p <= '9')
        ++p;
    if (p == digits)
        return(0);
    while (p < end && (*p == ' ' || *p == '\t'))
        ++p;
    return(p == end);
}

/*
 * NNPostBuffer() - called when client connection post buffer contains the
 *		    entire article.  We need to check the article headers
 *		    and post it as appropriate.  If we are unable to post it
 *		    immediately, we queue it.
 *
 * STEPS:
 *	(1) remove headers otherwise generated internally (for security)
 *	(2) add internally generated headers
 *	
 * Internally generated headers:
 *	Path:			(removed, generated; refused with a POSTED entry)
 *	Date:			(kept; with rfc5537 checked against the RFC 5537
 *				 3.5 step 3 window; generated if missing, RFC 5322 form)
 *	Lines:			(kept; generated only in legacy mode when missing)
 *	Message-ID:		(checked, RFC 5536 3.1.3 syntax with rfc5537; generated)
 *	NNTP-Posting-Date:	(refused; generated without rfc5537, optionally)
 *	NNTP-Posting-Host:	(refused; generated without rfc5537)
 *	X-Trace:		(refused; generated without rfc5537)
 *	X-Complaints-To:	(refused; generated without rfc5537)
 *	Injection-Date:		(kept, window checked as Date; with rfc5537 generated when
 *				 we supplied the Message-ID or Date)
 *	Xref:			(refused, RFC 5537 3.5)
 *	Injection-Info:		(refused, RFC 5537 3.5; generated with rfc5537)
 *	Distribution:		(checked, generated)
 *
 * Errors:
 *	441 Article has no body -- just headers
 *	441 Required "XXX" header is missing (Subject, From, Newsgroups)
 *	441 435 Bad Message-ID
 */

void
NNPostBuffer(Connection *conn)
{
    int artLen;
    int haveMsgId = 0;
    int nMsgId = 0;		/* Message-ID headers seen, kept or not */
    int haveSubject = 0;
    int haveFrom = 0;
    int haveDate = 0;
    int haveLines = 0;
    int haveInjDate = 0;
    int haveApproved = 0;
    int controlPurpose = 0;
    int pointPurpose = 0;
    const char *refused;
    char refusedStatus = 0;
    static char refusedMsg[MAXGNAME + 64];
    int mod;
    const char *modErr = NULL;
    int haveNewsgroups = 0;
    int haveOrganization = 0;
    int haveDist = 0;
    const Vserver *vs = conn->co_Auth.dr_VServerDef;
    char canTarget[MAXMSGIDLEN + 1];	/* what a cancel or supersede withdraws */
    char canLockIn[CANLOCK_HDRMAX];	/* the poster's own Cancel-Lock, to add to */
    char canKeyIn[CANLOCK_HDRMAX];	/* and Cancel-Key */
    int haveCanLock = 0;
    int haveCanKey = 0;
    int tooBig = 0;
    int canLockMerge = 0;		/* the header was taken out: written again with ours */
    int canKeyMerge = 0;
    char *errMsg = NULL;
    char *newsGrps = NULL, *newsGrps2 = NULL;
    int badNgLine = 0;		/* white space between two Newsgroups names */
    char *base = MBNormalize(&conn->co_ArtBuf, &artLen);
#ifdef	POST_CRYPTXTRACE
    /*
     * "time hostname pid !user/ident@[address]:port": 20 + 1 +
     * DNSHOSTLEN - 1 + 1 + 11 + 1 + 1 + AUTHLEN - 1 + 1 + 15 + 1 + about 70
     */
    char xtrace[640];
#endif
    MBufHead	tmbuf;

    MBInit(&tmbuf, -1, &conn->co_MemPool, &conn->co_BufPool);
    canTarget[0] = 0;

    conn->co_Flags &= ~COF_POSTINJDATE;
    if (!errMsg && conn->co_Flags & COF_POSTTOOBIG) {
	conn->co_Flags &= ~COF_POSTTOOBIG;
	tooBig = 1;
	errMsg = "441 Article too big for this server\r\n";
    }
    /* RFC 5537 3.5 step 2; the Xref line was taken out while reading */
    if (conn->co_Flags & COF_POSTXREF) {
	conn->co_Flags &= ~COF_POSTXREF;
	if (!errMsg)
	    errMsg = "441 Xref header not allowed in a post\r\n";
    }

#ifdef	POST_CFILTERHOOK
    if (! errMsg) {
	errMsg = PostCFilter(base, artLen, conn);
    }
#endif
#ifdef        POST_XFILTERHOOK
    if (DOpts.PostXFilter && ! errMsg) {
      errMsg = PostXFilter(base, artLen, conn);
    }
#endif


    /* RFC 5536 2.2 permits acceptance; strict mode chooses to refuse it. */
    if (!errMsg && vs->vs_Rfc5537 && !PostHeaderLinesFit(base, artLen))
	errMsg = "441 Header line too long (limit 998 octets)\r\n";

    /*
     * Output Path: line
     */

    /*
     * RFC 5537 3.2.1 step 2 (F-07, with "rfc5537 yes"): the injecting
     * agent's path-identity followed by the "!.POSTED" diagnostic.  Without a postpath diablo
     * adds the first path-identity, and a diagnostic cannot come first,
     * so a post gets ".POSTED" only with a postpath.  The Path grows to
     * the left: in a postpath "a!b" the injecting agent is "b", the one
     * before ".POSTED", and Injection-Info names it too (injIdent()).
     */
    if (*vs->vs_PostPath && vs->vs_Rfc5537)
	MBPrintf(&tmbuf, "Path: %s!.POSTED!not-for-mail\r\n", vs->vs_PostPath);
    else
	MBPrintf(&tmbuf, "Path: %s%snot-for-mail\r\n",
		conn->co_Auth.dr_VServerDef->vs_PostPath, 
		(*conn->co_Auth.dr_VServerDef->vs_PostPath ? "!" : ""));

    /*
     * Scan Headers, check for required headers
     */

    while (artLen > 1 && !(base[0] == '\n') && !(base[0] == '\r' && base[1] == '\n')) {
	int l;
	int keep = 1;

	/*
	 * extract header.  Headers can be multi-line so deal with that.
	 */

	for (l = 0; l < artLen; ++l) {
	    if (base[l] == '\r' && 
		base[l+1] == '\n' &&
		(l + 2 >= artLen || (base[l+2] != ' ' && base[l+2] != '\t'))
	    ) {
		l += 2;
		break;
	    }
	}

	/*
	 * A post is still dot-stuffed here (NNAcceptArticle() leaves it as
	 * it goes to the post server), and the server takes a first dot off
	 * each line (RFC 3977 3.1.1).  So a header line that starts with a
	 * dot is another line there than the one the checks below see:
	 * ".Control: x" is a Control header, a dot and a TAB start a
	 * continuation line.  A continuation line starts with a space or
	 * TAB, and though RFC 5322 3.6.8 allows a dot in a field name, no
	 * standard header has a name that starts with one: refused.
	 */
	if (*base == '.' && errMsg == NULL)
	    errMsg = "441 Header line starts with a dot\r\n";

	/*
	 * The copies of the values that the checks below go by end at a NUL,
	 * but the header is passed on whole, and the post server reads the
	 * lines after the NUL too.  No header may have one (RFC 5536 2.2).
	 */
	if (errMsg == NULL && memchr(base, 0, l) != NULL)
	    errMsg = "441 Header contains a NUL\r\n";

	/*
	 * Only the first line of the post can start with a space or TAB here
	 * (a later one is a part of the header before it).  It would go
	 * behind our Path line and continue that.
	 */
	if ((*base == ' ' || *base == '\t') && errMsg == NULL)
	    errMsg = "441 First header line starts with a space or TAB\r\n";

	/*
	 * check against specials
	 */
	if (HeaderCmp(base, "Subject", &errMsg) == 0) {
	    /*
	     * Subject, From, Newsgroups, Date and Message-ID may each be
	     * there once (RFC 5536 section 3).  A second one is refused:
	     * the checks here saw the last, a reader shows the first.
	     */
	    if (haveSubject && errMsg == NULL)
		errMsg = "441 More than one Subject header\r\n";
	    haveSubject = 1;
	} else if (HeaderCmp(base, "From", &errMsg) == 0) {
#ifdef	POST_CKADDRESS
	    char *ptr = zallocStrTrim(&conn->co_MemPool, base+5, l - 5);
	    if (ptr && *ptr) {
		HeaderCleanFrom(ptr);
		/*
		 * If somebody realm authenticated, then they are
		 * unconditionally allowed to use that address to post
		 */
		if (! (strchr(ptr, '@') &&
		       !(conn->co_Auth.dr_Flags & DF_IGNORED_AUTH_LONG) &&
		       *conn->co_Auth.dr_AuthUser &&
		       ! strcasecmp(ptr, conn->co_Auth.dr_AuthUser))) {
			/*
			 * Otherwise we sanity check the address
			 */
			if (ckaddress(ptr)) {
			    errMsg = "441 From: address not in Internet syntax\r\n";
			}
		}
	    }
	    zfreeStr(&conn->co_MemPool, &ptr);
#endif
	    if (haveFrom && errMsg == NULL)
		errMsg = "441 More than one From header\r\n";
	    haveFrom = 1;
	    {
		char *ptr = zallocStrTrim(&conn->co_MemPool, base + 5, l - 5);

		if (*ptr == 0 && errMsg == NULL)	/* as good as none */
		    errMsg = "441 Required \"From\" header is missing\r\n";
		zfreeStr(&conn->co_MemPool, &ptr);
	    }
	} else if (HeaderCmp(base, "Approved", &errMsg) == 0) {
	    haveApproved = 1;
	} else if (HeaderCmp(base, "Newsgroups", &errMsg) == 0) {
	    if (haveNewsgroups) {
		if (errMsg == NULL)
		    errMsg = "441 More than one Newsgroups header\r\n";
		zfreeStr(&conn->co_MemPool, &newsGrps);
		zfreeStr(&conn->co_MemPool, &newsGrps2);
	    }
	    haveNewsgroups = 1;
	    newsGrps = zallocStrTrim(&conn->co_MemPool, base + 11, l - 11);
	    newsGrps2 = zallocStrTrim2(&conn->co_MemPool, ',', base + 11, l - 11);
	    /*
	     * White space between two names (RFC 5536 3.1.4 allows it only
	     * around the commas) is refused.  White space around a comma is
	     * fine ("a, b", "a ,b": D-207).  The group checks below go by the
	     * plain comma list, as the feeder does (D-206); it goes into a
	     * copy of its own size for zfreeStr().
	     */
	    if (NewsgroupsSpaceInName(newsGrps2)) {
		badNgLine = 1;
	    } else {
		int n = strlen(newsGrps2) + 1;
		char *t;

		NormalizeNewsgroups(newsGrps2);
		t = zallocStr(&conn->co_MemPool, newsGrps2);
		zfree(&conn->co_MemPool, newsGrps2, n);
		newsGrps2 = t;
#ifdef	POST_CLEANUPNEWSGROUPSLINE
		if (!vs->vs_Rfc5537 && strcmp(newsGrps, newsGrps2))
		    keep = 2;	/* keep = 2 overloaded to mean substitute ng hdr */
#endif
	    }
	} else if (HeaderCmp(base, "Organization", &errMsg) == 0) {
	    haveOrganization = 1;
	} else if (HeaderCmp(base, "Injection-Date", &errMsg) == 0) {
	    haveInjDate = 1;	/* kept as it is (RFC 5537 3.5 step 11) */
	    if (errMsg == NULL && vs->vs_Rfc5537)
		errMsg = (char *)PostDateCheck(base, l, 14, "Injection-Date");
	} else if (HeaderCmp(base, "Date", &errMsg) == 0) {
	    if (haveDate && errMsg == NULL)
		errMsg = "441 More than one Date header\r\n";
	    haveDate = 1;
	    if (errMsg == NULL && vs->vs_Rfc5537)
		errMsg = (char *)PostDateCheck(base, l, 4, "Date");
	} else if (HeaderCmp(base, "Distribution", &errMsg) == 0) {
	    /*
	     * Keep supplied Distribution text. Refuse an empty value in RFC
	     * mode; legacy mode may discard it and generate a replacement.
	     */
	    {
		char *ptr = zallocStrTrim2(&conn->co_MemPool, 0, base+13, l - 13);
		if (ptr && *ptr)
		    haveDist = 1;
		else if (vs->vs_Rfc5537 && errMsg == NULL)
		    errMsg = "441 Empty Distribution header rejected\r\n";
		zfreeStr(&conn->co_MemPool, &ptr);
	    }
	    if (haveDist == 0)
		keep = 0;
	} else if (HeaderCmp(base, "Path", &errMsg) == 0) {
	    /* JG19990907 path element count and reject */
	    char *ptr = zallocStrTrim2(&conn->co_MemPool, '!', base+5, l - 5);
	    if (conn->co_Auth.dr_ReaderDef->rd_PathComponents && ptr && *ptr) {
		char *p = ptr;
		int count = 0;
		while ((p = strchr(p + 1, '!')))
			count++;
		if (count > conn->co_Auth.dr_ReaderDef->rd_PathComponents)
			errMsg = "441 Can't inject non-local news article\r\n";

#ifdef POST_CKPATHLOOP
		if (strstr(ptr, POST_CKPATHLOOP))
			errMsg = "441 Can't reinject news article\r\n";
#endif
	    }
	    zfreeStr(&conn->co_MemPool, &ptr);
	    /* RFC 5537 3.5 step 2: an article an injecting agent has seen */
	    if (PathPosted(base + 5, l - 5))
		errMsg = "441 Already injected: Path has a POSTED entry\r\n";
	    keep = 0;	/* delete */
	} else if (HeaderCmp(base, "Date", &errMsg) == 0) {
	    keep = 0;	/* delete */
	} else if (HeaderCmp(base, "Lines", &errMsg) == 0) {
	    if (vs->vs_Rfc5537 && errMsg == NULL) {
		if (haveLines)
		    errMsg = "441 More than one Lines header\r\n";
		else if (!PostLinesValid(base, l))
		    errMsg = "441 Invalid Lines header\r\n";
	    }
	    haveLines = 1;	/* RFC 5537 3.5 step 6: keep the poster's header */
	} else if (HeaderCmp(base, "Message-ID", &errMsg) == 0) {
	    if (nMsgId++ > 0 && errMsg == NULL)
		errMsg = "441 More than one Message-ID header\r\n";
#ifdef	POST_FORCEMSGID
	    keep = 0;   /* delete */
#else
	    const char *msgmsgid;

	    /*
	     * RFC 5537 3.5 step 2 (F-07): with "rfc5537 yes" the Message-ID
	     * must be a msg-id as RFC 5536 3.1.3 defines it; without, the
	     * lax check dreaderd always made.
	     */
	    if (strcmp((msgmsgid = MsgId(base + 11, NULL)), "<>") == 0 ||
		strchr(base, '@') == NULL ||
		(vs->vs_Rfc5537 && !MsgIdStrict(base + 11, l - 11))
	    ) {
		keep = 0;	/* delete */
		errMsg = "441 435 Bad Message-ID\r\n";
		if (conn->co_IHaveMsgId)
		    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
	    } else {
		keep = 1;
		haveMsgId = 1;
		/* the id NNTPPost() made, or an earlier Message-ID header's */
		if (conn->co_IHaveMsgId)
		    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
		conn->co_IHaveMsgId = zallocStr(&conn->co_MemPool, msgmsgid);
	    }
#endif
#ifdef	POST_BOFHCLEANUP
	/* JG19990304 other cleanups */
	} else if (HeaderCmp(base, "Date-Received", &errMsg) == 0) {
		errMsg = "441 Obsolete \"Date-Received\" header rejected\r\n";
	} else if (HeaderCmp(base, "Received", &errMsg) == 0) {
		errMsg = "441 Obsolete \"Received\" header rejected\r\n";
	} else if (HeaderCmp(base, "Posted", &errMsg) == 0) {
		errMsg = "441 Obsolete \"Posted\" header rejected\r\n";
	} else if (HeaderCmp(base, "Posting-Version", &errMsg) == 0) {
		errMsg = "441 Obsolete \"Posting-Version\" header rejected\r\n";
	} else if (HeaderCmp(base, "Relay-Version", &errMsg) == 0) {
		errMsg = "441 Obsolete \"Relay-Version\" header rejected\r\n";
	} else if (HeaderCmp(base, "To", &errMsg) == 0) {
		if (!vs->vs_Rfc5537)
		    errMsg = "441 Obsolete \"To\" header rejected\r\n";
	} else if (HeaderCmp(base, "Cc", &errMsg) == 0) {
		if (!vs->vs_Rfc5537)
		    errMsg = "441 Obsolete \"Cc\" header rejected\r\n";
#endif
	} else if (HeaderCmp(base, "X-Complaints-To", &errMsg) == 0) {
		errMsg = "441 Illegal \"X-Complaints-To\" header rejected\r\n";
	} else if (HeaderCmp(base, "NNTP-Posting-Date", &errMsg) == 0) {
		errMsg = "441 Illegal \"NNTP-Posting-Date\" header rejected\r\n";
	} else if (HeaderCmp(base, "NNTP-Posting-Host", &errMsg) == 0) {
		errMsg = "441 Illegal \"NNTP-Posting-Host\" header rejected\r\n";
	} else if (HeaderCmp(base, "X-Trace", &errMsg) == 0) {
		errMsg = "441 Illegal \"X-Trace\" header rejected\r\n";
	} else if (HeaderCmp(base, "Injection-Info", &errMsg) == 0) {
	    /* RFC 5537 3.5 step 2: only an injecting agent writes it */
	    errMsg = "441 Injection-Info header not allowed in a post\r\n";
	} else if (HeaderCmp(base, "Xref", &errMsg) == 0) {
	    /* RFC 5537 3.5 step 2; before, it was removed silently */
	    errMsg = "441 Xref header not allowed in a post\r\n";
	} else if (HeaderCmp(base, "Control", &errMsg) == 0) {
		const char *p = base + 8;
		const char *end = base + l;

		while (p < end && (*p == ' ' || *p == '\t'))
		    ++p;
		controlPurpose = p < end && *p != '\r' && *p != '\n';
		pointPurpose = ((end - p > 5 && strncasecmp(p, "ihave", 5) == 0 &&
				isspace((unsigned char)p[5])) ||
			       (end - p > 6 && strncasecmp(p, "sendme", 6) == 0 &&
				isspace((unsigned char)p[6])));
		/* the whole word: "cancelx" is another command (RFC 5536 3.2.3) */
		if (strncasecmp(base, "Control: cancel", 15) ||
		    !cancelWordEnds(base + 15, l - 15)) {
			if (! (conn->co_Auth.dr_Flags & DF_CONTROLPOST)) {
				errMsg = "441 Illegal \"Control\" message rejected\r\n";
			}
		} else {
			canLockTarget(base + 15, l - 15, canTarget);
#ifdef	POST_RESTRICTCANCEL
			char *ptr = zallocStrTrim(&conn->co_MemPool, base+15, l - 15);
			
			if (ptr && *ptr && (strstr(ptr,
			       conn->co_Auth.dr_VServerDef->vs_ClusterName) == 0))
			    errMsg = "441 Illegal Cancel Message-ID\r\n";
			zfreeStr(&conn->co_MemPool, &ptr);
#endif
		}
	} else if (HeaderCmp(base, "Also-Control", &errMsg) == 0) {
		if (strncasecmp(base, "Also-Control: cancel", 20) ||
		    !cancelWordEnds(base + 20, l - 20)) {
			if (! (conn->co_Auth.dr_Flags & DF_CONTROLPOST))
				errMsg = "441 Illegal \"Control\" message rejected\r\n";
		} else {
#ifdef	POST_RESTRICTCANCEL
			char *ptr = zallocStrTrim(&conn->co_MemPool, base+20, l - 20);
			
			if (ptr && *ptr && (strstr(ptr, 
			       conn->co_Auth.dr_VServerDef->vs_ClusterName) == 0))
			    errMsg = "441 Illegal Cancel Message-ID\r\n";
			zfreeStr(&conn->co_MemPool, &ptr);
#endif
		}
	} else if (HeaderCmp(base, "Cancel-Lock", &errMsg) == 0) {
	    /*
	     * Only one is allowed (RFC 8315 section 2), so our locks are
	     * appended to the poster's, as INN does.  When we add locks, a
	     * second header, or one we can't append to (too long), is
	     * refused: passing it on would let the poster switch our locks
	     * off, or leave two headers.
	     */
	    if (vs->vs_CanLockAdmin[0][0] || vs->vs_CanLockUser[0][0]) {
		if (haveCanLock++ > 0) {
		    if (errMsg == NULL)
			errMsg = "441 More than one Cancel-Lock header\r\n";
		} else if (canLockCapture(base, l, "Cancel-Lock", canLockIn, sizeof(canLockIn))) {
		    canLockMerge = 1;
		    keep = 0;
		} else if (errMsg == NULL) {
		    errMsg = "441 Cancel-Lock header too long\r\n";
		}
	    } else {
		++haveCanLock;
	    }
	} else if (HeaderCmp(base, "Cancel-Key", &errMsg) == 0) {
	    if (vs->vs_CanLockUser[0][0]) {
		if (haveCanKey++ > 0) {
		    if (errMsg == NULL)
			errMsg = "441 More than one Cancel-Key header\r\n";
		} else if (canLockCapture(base, l, "Cancel-Key", canKeyIn, sizeof(canKeyIn))) {
		    canKeyMerge = 1;
		    keep = 0;
		} else if (errMsg == NULL) {
		    errMsg = "441 Cancel-Key header too long\r\n";
		}
	    } else {
		++haveCanKey;
	    }
	} else if (HeaderCmp(base, "Supersedes", &errMsg) == 0) {
	    canLockTarget(base + 11, l - 11, canTarget);
#ifdef	POST_RESTRICTCANCEL
		char *ptr = zallocStrTrim(&conn->co_MemPool, base+11, l - 11);
		
		if (ptr && *ptr && (strstr(ptr,
			       conn->co_Auth.dr_VServerDef->vs_ClusterName) == 0))
		    errMsg = "441 Illegal Supersedes Message-ID\r\n";
		zfreeStr(&conn->co_MemPool, &ptr);
#endif
	}
	if (keep == 2) {	/* Overloaded to mean "clean up ng line" */
	    MBWrite(&tmbuf, "Newsgroups: ", 12);
	    MBWrite(&tmbuf, newsGrps2, strlen(newsGrps2));
	    MBWrite(&tmbuf, "\r\n", 2);
	} else if (keep)
	    MBWrite(&tmbuf, base, l);
	base += l;
	artLen -= l;
    }

    /*
     * Check errors
     */

    if (haveNewsgroups == 0) {
	errMsg = "441 Required \"Newsgroups\" header is missing\r\n";
    } else if (badNgLine || *newsGrps2 == 0) {	/* or no name in it */
	errMsg = "441 Invalid newsgroup(s) line\r\n";
    } else if (vs->vs_Rfc5537 &&
	       (refused = PostReservedGroup(newsGrps2, controlPurpose, pointPurpose)) != NULL) {
	/* RFC 5537 3.5 step 4; the legacy opt-out permits local agreements. */
	snprintf(refusedMsg, sizeof(refusedMsg),
	    "441 Reserved newsgroup name: %s\r\n", ReplyEcho(refused));
	errMsg = refusedMsg;
    } else if ((refused = PostRefusedGroup(newsGrps2, &refusedStatus)) != NULL) {
	/*
	 * Like INN: status "n" means no local posting (articles from
	 * peers are still accepted), "x" no posting at all.  This is a
	 * permission, so it applies with or without checkpostgroups.
	 */
	snprintf(refusedMsg, sizeof(refusedMsg),
	    "441 Posting to %s is not allowed (status %c)\r\n",
	    refused, refusedStatus);
	errMsg = refusedMsg;
    } else if (conn->co_Auth.dr_ReaderDef->rd_CheckPostGroups &&
	       BreakIfBadGroup(newsGrps2, conn) != 0) {
	errMsg = "441 Nonexistent newsgroup(s)\r\n";
    }

    /*
     * Approving articles for moderated groups is a privilege, as with
     * INN's readers.conf access "A": without it, Approved: is refused
     * instead of letting the article bypass moderation.
     */
    if (haveApproved && !conn->co_Auth.dr_ReaderDef->rd_AllowApprove)
	errMsg = "441 You are not allowed to approve postings\r\n";
    if (haveFrom == 0)
	errMsg = "441 Required \"From\" header is missing\r\n";
    if (haveSubject == 0)
	errMsg = "441 Required \"Subject\" header is missing\r\n";
    if (artLen <= 2)
	errMsg = "441 Article has no body -- just headers\r\n";
    /* what is missing can be the line that was too long, or come after it */
    if (tooBig)
	errMsg = "441 Article too big for this server\r\n";

    /*
     * If no error, add our own headers
     */
    if (errMsg == NULL) {
	time_t t = time(NULL);

	/*
	 * Add Date:
	 */
	if (haveDate == 0) {
	    char buf[40];

	    MBPrintf(&tmbuf, "Date: %s\r\n", PostDate(buf, sizeof(buf), t));
	}
	/*
	 * RFC 5536 3.3.1: do not generate Lines by default.  The explicit
	 * legacy mode may add one, but never replace a poster's own header.
	 */
	if (!vs->vs_Rfc5537 && !haveLines) {
	    int lines = 0;
	    int i;

	    for (i = 2; i < artLen; ++i) {
		if (base[i] == '\n')
		    ++lines;
	    }
	    if (base[i-1] != '\n')	/* last line not terminated? */
		++lines;
	    MBPrintf(&tmbuf, "Lines: %d\r\n", lines);
	}
	/*
	 * Add Message-ID:
	 */
	if (haveMsgId == 0) {
	    if (conn->co_IHaveMsgId == NULL)
		GenerateMessageID(conn);
	    MBPrintf(&tmbuf, "Message-ID: %s\r\n", conn->co_IHaveMsgId);
	}
	/*
	 * Add Cancel-Lock and Cancel-Key (RFC 8315), like INN's nnrpd: the
	 * admin locks go in every article, the user locks when we know who
	 * the poster is, both after those of the poster's own header.  For
	 * the poster's own cancel or supersede we add the matching keys.
	 */
	if (vs->vs_CanLockAdmin[0][0] || vs->vs_CanLockUser[0][0]) {
	    char uidBuf[sizeof(conn->co_Auth.dr_AuthUser) + 64];
	    const char *uid = canLockUid(conn, uidBuf, sizeof(uidBuf));
	    char list[CANLOCK_LISTMAX];

	    list[0] = 0;
	    if (canLockMerge)
		snprintf(list, sizeof(list), "%s", canLockIn);
	    if (canLockMerge || !haveCanLock) {
		canLockLocks(list, sizeof(list), vs, vs->vs_CanLockAdmin, "", conn->co_IHaveMsgId);
		if (uid)
		    canLockLocks(list, sizeof(list), vs, vs->vs_CanLockUser, uid, conn->co_IHaveMsgId);
	    }
	    if (list[0])
		canLockEmit(&tmbuf, "Cancel-Lock", list);

	    list[0] = 0;
	    if (canKeyMerge)
		snprintf(list, sizeof(list), "%s", canKeyIn);
	    if (canTarget[0] && uid && (canKeyMerge || !haveCanKey))
		canLockKeys(list, sizeof(list), vs, uid, canTarget);
	    if (list[0])
		canLockEmit(&tmbuf, "Cancel-Key", list);
	}
	/*
	 * Add Distribution:
	 */
	if (haveDist == 0 && newsGrps2) {
	    GenerateDistribution(&tmbuf, newsGrps2);
	}

	if (!haveOrganization && *conn->co_Auth.dr_VServerDef->vs_Org) {
		MBPrintf(&tmbuf, "Organization: %s\r\n",
			conn->co_Auth.dr_VServerDef->vs_Org);
	}
	if (*conn->co_Auth.dr_VServerDef->vs_Comments) {
		if (! strstr(conn->co_Auth.dr_VServerDef->vs_Comments, "\\n")) {
			MBPrintf(&tmbuf, "X-Comments: %s\r\n",
				conn->co_Auth.dr_VServerDef->vs_Comments);
		} else {
			/* This is sinful even for me. JG20030118 */
			char buf[512], *ptr, *head;
			int commentnum = 1;

			snprintf(buf, sizeof(buf), "%s", conn->co_Auth.dr_VServerDef->vs_Comments);
			head = buf;
			while ((ptr = strstr(head, "\\n"))) {
				*ptr = '\0';
				MBPrintf(&tmbuf, "X-Comments-%d: %s\r\n",
					commentnum++, head);
				head = ptr + 2;
			}
			MBPrintf(&tmbuf, "X-Comments-%d: %s\r\n",
				commentnum++, head);
		}
	}

	char cryptbuf[64];
	char *cryptpw = NULL;
	char *cryptgen = NULL;
	if (*conn->co_Auth.dr_VServerDef->vs_CryptPw) {
		strncpy(cryptbuf, conn->co_Auth.dr_VServerDef->vs_CryptPw,
						sizeof(cryptbuf) - 1);
		cryptbuf[sizeof(cryptbuf) - 1] = 0;

		// support G=generation,P=password format.
		char *s = strtok(cryptbuf, ",");
		while (s) {
			if (strncmp(s, "G=", 2) == 0)
				cryptgen = s + 2;
			if (strncmp(s, "P=", 2) == 0)
				cryptpw = s + 2;
			s = strtok(NULL, ",");
		}
		if (cryptpw == NULL)
			cryptpw = conn->co_Auth.dr_VServerDef->vs_CryptPw;
	}

	char identBuf[DNSHOSTLEN];

	if (!vs->vs_Rfc5537 || injIdent(vs, identBuf, sizeof(identBuf))[0] == 0) {
	/*
	 * rfc5537 no (F-07, explicit opt-out): the trace headers dreaderd always wrote,
	 * and no Injection-Info or Injection-Date.  Also without a postpath
	 * and a hostname: Injection-Info needs a path-identity, and the
	 * trace data must not be lost.
	 */
#if defined  POST_NNTP_POSTING_DATE_GMT || defined POST_NNTP_POSTING_DATE_LOCALTIME
		/*
		 * Add NNTP-Posting-Date:
		 */
		{
		    char buf[64];
		    struct tm *tp;

#ifdef POST_NNTP_POSTING_DATE_GMT
		    tp = gmtime(&t);
		    strftime(buf, sizeof(buf), "%d %b %Y %H:%M:%S GMT", tp);
#else
		    tp = localtime(&t);
		    strftime(buf, sizeof(buf), "%d %b %Y %H:%M:%S %Z", tp);
#endif
		    MBPrintf(&tmbuf, "NNTP-Posting-Date: %s\r\n", buf);
		}
#endif

		/*
		 * Add NNTP-Posting-Host:
		 */
		if (! conn->co_Auth.dr_ReaderDef->rd_TurnOffNNPH) {
		    if (cryptpw)
		        MBPrintf(&tmbuf, "NNTP-Posting-Host: %s\r\n",
			    NNPHMangle(conn->co_Auth.dr_VServerDef->vs_ClusterName,
				    conn->co_Auth.dr_Host, cryptpw));
		    else
		        MBPrintf(&tmbuf, "NNTP-Posting-Host: %s\r\n", conn->co_Auth.dr_Host);
		}

		/*
		 * Add X-Trace:
		 */
#ifdef  POST_CRYPTXTRACE
		if (cryptpw) {
		    snprintf(xtrace, sizeof(xtrace), "%lu %s %d %s%s%s%s%s%s",
			(unsigned long)t,
			conn->co_Auth.dr_VServerDef->vs_HostName,
			(int)getpid(),              /* should probably be slot id */
			(conn->co_Auth.dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
			*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
			*conn->co_Auth.dr_AuthUser ? "/" : "",
			*conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
			*conn->co_Auth.dr_IdentUser ? "@" : "",
			NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 1, 1)
		    );
		    if (cryptgen) {
			MBPrintf(&tmbuf, "X-Trace: G=%s,C=%s\r\n", cryptgen,
			    XTRAMangle(xtrace, cryptpw));
		    } else {
			MBPrintf(&tmbuf, "X-Trace: C=%s\r\n", XTRAMangle(xtrace, cryptpw));
		    }
		} else
#endif
		    MBPrintf(&tmbuf, "X-Trace: %lu %s %d %s%s%s%s%s%s\r\n",
			(unsigned long)t,
			conn->co_Auth.dr_VServerDef->vs_HostName,
			(int)getpid(),		/* should probably be slot id */
			(conn->co_Auth.dr_Flags & DF_IGNORED_AUTH_LONG ? "!" : ""),
			*conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
			*conn->co_Auth.dr_AuthUser ? "/" : "",
			*conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
			*conn->co_Auth.dr_IdentUser ? "@" : "",
			NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 1, 1)
		    );
		if (*conn->co_Auth.dr_VServerDef->vs_AbuseTo)
			MBPrintf(&tmbuf, "X-Complaints-To: %s\r\n",
				conn->co_Auth.dr_VServerDef->vs_AbuseTo);
	} else {
	    /*
	     * RFC 5537 3.5 steps 10 and 11 (F-07): Injection-Info in place
	     * of NNTP-Posting-Host, X-Trace and X-Complaints-To, with the
	     * same data, and Injection-Date where the standard wants one.
	     */
	    PostInjectionHeaders(&tmbuf, conn, t, cryptpw, cryptgen,
		haveInjDate == 0 && (haveMsgId == 0 || haveDate == 0));
	}
    }

    /*
     * blank line and article body
     */

    if (errMsg == NULL) {
	MBWrite(&tmbuf, base, artLen);
    }
    MBFree(&conn->co_ArtBuf);

    /*
     * If no error, pump out to ready server or queue for transmission, 
     * else write the error out and throw away.
     *
     * When POSTing to a moderated group, the article is mailed to the
     * moderator and NOT otherwise posted, even if crossposted to non-moderated
     * groups.
     */

    if (errMsg == NULL) {
	/*
	 * Copy into co_ArtBuf for transmission/mailing
	 */
	MBCopy(&tmbuf, &conn->co_ArtBuf);
	MBFree(&tmbuf);

	/*
	 * The post log (path_postlog, else the general log): "post ok" when
	 * dreaderd's checks pass; a "post refused" line follows when the
	 * moderator mail or the server refuses it after all.
	 */
	LogPost(
	    LOG_NOTICE,
	    "%s%s%s%s%s (%s) post ok %s %d",
	    *conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
	    *conn->co_Auth.dr_AuthUser ? "/" : "",
	    (conn->co_Auth.dr_IdentUser[0] ? conn->co_Auth.dr_IdentUser : ""),
	    (conn->co_Auth.dr_IdentUser[0] ? "@" : ""),
	    conn->co_Auth.dr_Host,
	    NetAddrToSt(0, (struct sockaddr *)&conn->co_Auth.dr_Addr, 1, 1, 1),
	    conn->co_IHaveMsgId,
	    conn->co_ArtBuf.mh_Bytes
	);

	conn->co_ClientPostCount++;
	conn->co_Auth.dr_PostCount++;
	/*
	 * dr_PostBytes is not added to here: NNAcceptArticle() counted the
	 * lines of this article as they were read.
	 */

	if (newsGrps2 && haveApproved == 0 &&
	    (mod = MailIfModerated(newsGrps2, conn, &modErr)) >= 0
	) {
	    /*
	     * Moderated and unapproved: never posted.  Either it was
	     * mailed to the moderator, or the poster is told why not.
	     */
	    if (mod != 0)
		PostLogRefused(conn, conn->co_IHaveMsgId, modErr);
	    if (conn && conn->co_IHaveMsgId)
		zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
	    MBFree(&conn->co_ArtBuf);
	    if (mod == 0) {
		MBLogPrintf(conn, &conn->co_TMBuf, "240 Article mailed to moderator\r\n");
	    } else {
		MBLogPrintf(conn, &conn->co_TMBuf, "%s", modErr);
		conn->co_Auth.dr_PostFailCount++;
	    }
	    NNCommand(conn);
	} else {
	    NNServerRequest(conn, NULL, conn->co_IHaveMsgId, 0, SREQ_POST, 0, -1, 0);
	    /*
	     * Wait for the post server's answer, as a fetch does
	     * (NNArticleRetrieveByMessageId()): the client's next lines are
	     * read as commands after the 240 or 441, never as more lines of
	     * the article on its way, nor as a second "." that would post
	     * the buffer again.  A request that was answered at once has
	     * already given the client back to NNCommand().
	     */
	    if (conn->co_SReq != NULL)
		NNWaitThread(conn);
	}
    } else {
	PostLogRefused(conn, conn->co_IHaveMsgId, errMsg);
	MBLogPrintf(conn, &conn->co_TMBuf, "%s", errMsg);
	MBFree(&tmbuf);
	conn->co_Auth.dr_PostFailCount++;
	NNCommand(conn);
    }
    if (newsGrps)
	zfreeStr(&conn->co_MemPool, &newsGrps);
    if (newsGrps2)
	zfreeStr(&conn->co_MemPool, &newsGrps2);
    trimPool(&conn->co_MemPool);	/* NNCommand() did it while they were in use */
}

/*
 * NNPostCommand1() - called when article has been queued to a server 
 *		      connection, in the server's context, to post the
 *		      article.
 *
 * SEQUENCE:
 */

void
NNPostCommand1(Connection *conn)
{
    ServReq *sreq = conn->co_SReq;

    /*
     * The client went away while its post waited behind another one on
     * this connection (NNTerminate() cleared sr_CConn, its article is
     * gone with it): nothing to offer.  NNFinishSReq() frees the request
     * and starts the next one.
     */
    if (sreq->sr_CConn == NULL) {
	NNFinishSReq(conn, NULL, 0);
	return;
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "ihave %s\r\n", sreq->sr_MsgId);
    NNPostResponse1(conn);
}

/*
 * postServerTimedOut() - flag T of dserver.hosts for a post server: 1 when
 *			  its reply is overdue.  The time counts from the
 *			  IHAVE, or from the last bytes the server took: a
 *			  large article may need longer than T to go out.
 *			  Looked at by the pass over all descriptors, at
 *			  least every 30 seconds or so.  The caller closes
 *			  the connection as after a lost one: its posts go
 *			  to the next post server, or to a new connection.
 */
static int
postServerTimedOut(Connection *conn)
{
    ServReq *sreq = conn->co_SReq;
    int timeout = conn->co_Desc->d_Timeout;
    time_t now = time(NULL);

    if (timeout == 0 || sreq == NULL ||
	    now <= sreq->sr_SentTime + timeout ||
	    now <= conn->co_LastActiveTime + timeout)
	return(0);
    logit(LOG_ERR, "Timeout elapsed waiting for %s to answer post %s, closing post server",
	conn->co_Desc->d_Id, sreq->sr_MsgId);
    return(1);
}

void
NNPostResponse1(Connection *conn)
{
    /*ServReq *sreq = conn->co_SReq;*/
    char *buf;
    int len;
    int cut;		/* the connection closed inside the line */

    conn->co_Func = NNPostResponse1;
    conn->co_State = "pores1";

    len = MBReadLine(&conn->co_RMBuf, &buf);
    /*
     * The first time the connection closes inside the line, it is lost as
     * one that closes before the line: the post goes to the next one.  The
     * second time the client gets the part of the line in a 441, also when
     * it is one of a 335: nobody is there to take the article.  A post
     * that got no answer before (postNoAnswer()) counts as the first time.
     */
    cut = (len > 0 && conn->co_RMBuf.mh_NoNL);
    if (cut && conn->co_SReq->sr_Ended++ == 0) {
	forgetServerAddr(conn);		/* begin with the first address */
	NNServerTerminate(conn);
	return;
    }
    if (len > 0) {
	int code;

	LogCmd(conn, '<', buf);
	code = NntpCode(buf);
	if (code == 335 && !cut) {
	    NNPostArticle1(conn);
	} else {
	    char errMsg[256];

	    /*
	     * Not a refusal IHAVE has (or no code at all): lines may follow
	     * that the next post would read as its reply.  The client gets
	     * the 441, and the connection is closed (COF_BROKEN).
	     */
	    if (!(code == 435 || code == 436 || code == 400 || code == 480 ||
		    code == 500 || code == 501 || code == 502 || code == 503)) {
		logit(LOG_ERR, "ihave(%s) unexpected reply: %s", conn->co_Desc->d_Id, buf);
		conn->co_Flags |= COF_BROKEN;
	    }
	    if (code != 435 && code != 436)	/* not about this article */
		forgetServerAddr(conn);

	    MBFree(&conn->co_ArtBuf);

	    if (len >= 1 && buf[len-1] == 0)
		--len;
	    if (len >= 1 && buf[len-1] == '\r')
		--len;
	    if (len > sizeof(errMsg) - 32)
		len = sizeof(errMsg) - 32;
	    strcpy(errMsg, "441 ");
	    bcopy(buf, errMsg + 4, len);
	    errMsg[4+len] = '\r';
	    errMsg[5+len] = '\n';
	    errMsg[6+len] = 0;
	    /* the server refused the IHAVE, or its reply was cut again */
	    if (conn->co_SReq != NULL)
		PostLogRefused(conn->co_SReq->sr_CConn, conn->co_SReq->sr_MsgId, errMsg);
	    if (cut && conn->co_SReq->sr_CConn != NULL)
		conn->co_SReq->sr_CConn->co_Auth.dr_PostFailCount++;
	    NNFinishSReq(conn, errMsg, 0);
	}
    } else if (len < 0 || postServerTimedOut(conn)) {
	postNoAnswer(conn, len < 0);
    } /* else we haven't gotten the reponse yet */
}

void
NNPostArticle1(Connection *conn)
{
    ServReq *sreq = conn->co_SReq;
    MBuf *mb;
    char last = 0;

    conn->co_Func = NNPostArticle1;
    conn->co_State = "poart1";

    /*
     * The client went away after the IHAVE was sent, and its article
     * with it.  A "." now would offer the server an empty article, which
     * a lax server could store.  Close the connection instead, so the
     * server stores nothing (a server that loses the connection before
     * the "." keeps no article); NNServerTerminate() frees this request
     * and gives the posts queued behind it to the next connection.
     */
    if (sreq == NULL || sreq->sr_CConn == NULL) {
	logit(LOG_INFO, "post(%s): client gone after IHAVE %s, closing",
	    conn->co_Desc->d_Id, sreq ? sreq->sr_MsgId : "");
	NNServerTerminate(conn);
	return;
    }

    /*
     * Queue the whole article for the post server at once, and leave
     * the client's copy in place until the post is answered
     * (NNFinishSReq() frees it).  If this server goes away before its
     * answer, NNServerTerminate() gives the post to the next server,
     * which then gets the whole article again, not only what was left
     * of it.  And a client that goes away from now on (idle or session
     * timeout) no longer cuts the article short: the whole article and
     * its "." line are already in the post server's output buffer.
     *
     * Every line in co_ArtBuf ends with CR LF (NNAcceptArticle(),
     * NNPostBuffer()), as it is sent; dot-stuffing is kept as posted.
     */
    for (mb = sreq->sr_CConn->co_ArtBuf.mh_MBuf; mb != NULL; mb = mb->mb_Next) {
	int n = mb->mb_Size - mb->mb_Index;

	if (n > 0) {
	    MBWrite(&conn->co_TMBuf, mb->mb_Buf + mb->mb_Index, n);
	    last = mb->mb_Buf[mb->mb_Size - 1];
	}
    }
    if (last != 0 && last != '\n')
	MBPrintf(&conn->co_TMBuf, "\r\n");
    MBPrintf(&conn->co_TMBuf, ".\r\n");
    NNPostResponse2(conn);
}

/*
 * postFreeIHaveMsgId() - the post of client cc is answered: free its
 *			  Message-ID.  Called before NNFinishSReq(): after it
 *			  conn->co_SReq is the next queued post, of another
 *			  client, whose Message-ID is still needed for its
 *			  own "240 <id> Article posted".
 */
static void
postFreeIHaveMsgId(Connection *cc)
{
    if (cc != NULL && cc->co_IHaveMsgId != NULL)
	zfreeStr(&cc->co_MemPool, &cc->co_IHaveMsgId);
}

/*
 * postNoAnswer() - the connection ended, or its time (flag T) was over, before
 *		    the post server had answered the article, or the IHAVE.
 *		    The post is offered again, once: that has no end with a
 *		    server that does it each time.  After the second time
 *		    another post server that is connected gets it, or the
 *		    client a 441.  A reply to IHAVE that was cut counts as
 *		    one of the two.  A connection that closes before any
 *		    reply to IHAVE (silent) has a limit of its own, silentMax:
 *		    the server may be restarted, and the post waits for it.
 *		    When the next server is lost too, the post can come back;
 *		    endedMax of all these are the end at any server.  As
 *		    spoolReplyEnded().
 */
static void
postNoAnswer(Connection *conn, int silent)
{
    static const char reply[] = "441 No answer from the post server to this article\r\n";
    const int silentMax = 5;		/* a restart closes once or twice */
    const int endedMax = 10;
    ServReq *sreq = conn->co_SReq;
    Connection *cc = sreq ? sreq->sr_CConn : NULL;

    if (cc == NULL ||
	    ((silent ? ++sreq->sr_Silent < silentMax : sreq->sr_Ended++ == 0) &&
	     sreq->sr_Ended + sreq->sr_Silent < endedMax)) {
	if (!silent)
	    forgetServerAddr(conn);	/* begin with the first address */
	NNServerTerminate(conn);
	return;
    }
    logit(LOG_ERR, "post server %s: no answer to the %s of post %s (failed try %d)",
	conn->co_Desc->d_Id, conn->co_Func == NNPostResponse1 ? "IHAVE" : "article",
	sreq->sr_MsgId, silent ? sreq->sr_Silent : sreq->sr_Ended);
    conn->co_Flags |= COF_BROKEN;
    NNFinishSReq(conn, reply, sreq->sr_Ended + sreq->sr_Silent < endedMax);
    if (cc->co_SReq == NULL) {	/* no other server has it now */
	PostLogRefused(cc, cc->co_IHaveMsgId, reply);
	cc->co_Auth.dr_PostFailCount++;
    }
}

void
NNPostResponse2(Connection *conn)
{
    char *buf;
    int len;

    conn->co_Func = NNPostResponse2;
    conn->co_State = "pores2";

    if ((len = MBReadLine(&conn->co_RMBuf, &buf)) > 0) {
	int code;

	LogCmd(conn, '<', buf);
	code = NntpCode(buf);
	/*
	 * Neither 235 nor a refusal the end of a post has (or no code at
	 * all): lines may follow that the next post would read as its reply.
	 * The client gets a 441, never a retry (the server may have taken the
	 * article: a second offer could store it twice), and the connection
	 * is closed (COF_BROKEN).
	 */
	if (!(code == 235 || code == 435 || code == 436 || code == 437 ||
		code == 400 || code == 480 || code == 500 || code == 501 ||
		code == 502 || code == 503)) {
	    logit(LOG_ERR, "post(%s) unexpected reply: %s", conn->co_Desc->d_Id, buf);
	    conn->co_Flags |= COF_BROKEN;
	}
	if (code != 235 && code != 435 && code != 436 && code != 437)
	    forgetServerAddr(conn);		/* not about this article */
	if (conn->co_SReq == NULL || conn->co_SReq->sr_CConn == NULL) {
	    /* Client has gone away. we don't care any more */
	    NNFinishSReq(conn, NULL, 0);
	} else if (code == 235) {
	    char msgbuf[1024];
	    snprintf(msgbuf, sizeof(msgbuf), "240 %s Article posted\r\n",
			conn->co_SReq->sr_CConn->co_IHaveMsgId != NULL ?
				conn->co_SReq->sr_CConn->co_IHaveMsgId : "");
	    postFreeIHaveMsgId(conn->co_SReq->sr_CConn);
	    NNFinishSReq(conn, msgbuf, 0);
	} else {
	    char errMsg[256];

	    MBFree(&conn->co_ArtBuf);

	    if (len >= 1 && buf[len-1] == 0)
		--len;
	    if (len >= 1 && buf[len-1] == '\r')
		--len;
	    if (len > sizeof(errMsg) - 32)
		len = sizeof(errMsg) - 32;
	    strcpy(errMsg, "441 ");
	    bcopy(buf, errMsg + 4, len);
	    errMsg[4+len] = '\r';
	    errMsg[5+len] = '\n';
	    errMsg[6+len] = 0;
	    /* the server refused the article */
	    if (conn->co_SReq != NULL && conn->co_SReq->sr_CConn != NULL)
		PostLogRefused(conn->co_SReq->sr_CConn, conn->co_SReq->sr_MsgId, errMsg);
	    postFreeIHaveMsgId(conn->co_SReq->sr_CConn);
	    NNFinishSReq(conn, errMsg, 0);
	}
    } else if (len < 0 || postServerTimedOut(conn)) {
	postNoAnswer(conn, 0);
    } /* else we haven't gotten the reponse yet */
}

/*
 * PostRefusedGroup() -	the first group in the comma-separated list whose
 *			status forbids local posting ("n" or "x"), or NULL.
 *			*pstatus gets that status character.
 */

const char *
PostRefusedGroup(char *groups, char *pstatus)
{
    static char name[MAXGNAME + 1];
    int i = 0;

    while (groups[i]) {
	int j;
	char c;

	for (j = i; groups[j] && groups[j] != ','; ++j)
	    ;
	c = groups[j];
	groups[j] = 0;

	if (j > i && j - i <= MAXGNAME) {
	    const char *rec;
	    int recLen;

	    rec = KPDBReadRecord(KDBActive, groups + i, KP_LOCK_RO, &recLen);
	    if (rec != NULL) {
		int slen = 0;
		const char *s = KPDBGetField(rec, recLen, "S", &slen, NULL);
		int k;

		/* "=other.group" is an INN alias (dsyncgroups copies it), not flags */
		if (s && slen > 0 && s[0] == '=')
		    s = NULL;
		for (k = 0; s && k < slen; ++k) {
		    if (s[k] == 'n' || s[k] == 'x') {
			*pstatus = s[k];
			snprintf(name, sizeof(name), "%s", groups + i);
			break;
		    }
		}
		KPDBUnlock(KDBActive, rec);
		if (s && k < slen) {
		    groups[j] = c;
		    return(name);
		}
	    }
	}
	i = j;
	if ((groups[j] = c) == ',')
	    ++i;
    }
    return(NULL);
}

/*
 * BreakIfBadGroup() -	if posting to a nonexistent or S=x group, stop
 *
 */

int
BreakIfBadGroup(char *groups, Connection *conn)
{
    int r = 0;
    int rval = 0;
    struct GroupList *accessgroups = conn->co_Auth.dr_PostGroupDef->gr_Groups;

    int i = 0;

    while (groups[i]) {
	int j;
	char c;

	for (j = i; groups[j] && groups[j] != ','; ++j)
	    ;

	if (j - i > MAXGNAME) {
	    r = -1;
	    break;
	}

	c = groups[j];
	groups[j] = 0;

	if (i != j) {
		if (accessgroups != NULL && !GroupFindWild(groups + i, accessgroups)) {
		    groups[j] = c;	/* the caller frees strlen() + 1 bytes */
		    r = -1;
		    break;
		}
		if ((rval = CheckValidRestrictedGroup(groups + i))) {
			r = rval;
		}
	}
	i = j;
	if ((groups[j] = c) == ',')
	    ++i;
    }
    return(r);
}


/*
 * MailIfModerated() -	if the article goes to a moderated group (and was
 *			not approved), mail it to the moderator instead of
 *			posting it.
 *
 *	As in INN and RFC 5537, only the moderator of the first moderated
 *	group in Newsgroups: gets it, even when crossposted to several.
 *
 *	Return -1 if no group is moderated (post normally), 0 if the
 *	article was mailed, 1 if it can't be (no moderator, or the mail
 *	failed); *perr then holds the 441 reply.  The article is never
 *	posted in the last two cases.
 */

int
MailIfModerated(char *groups, Connection *conn, const char **perr)
{
    static char err[MAXGNAME + 128];
    char mailDest[512];
    int i = 0;

    err[0] = 0;
    while (groups[i]) {
	int j;
	char c;
	int moderated;

	for (j = i; groups[j] && groups[j] != ','; ++j)
	    ;
	c = groups[j];
	groups[j] = 0;
	moderated = (j > i && CheckGroupModeration(groups + i) == 0);

	if (moderated) {
	    int r = ModeratorAddress(groups + i, mailDest, sizeof(mailDest));

	    if (r < 0) {
		logit(LOG_ERR, "no moderator for %s (moderators file)", groups + i);
		snprintf(err, sizeof(err),
		    "441 No moderator known for %s, article not posted\r\n", groups + i);
	    } else if (MailToModerator(conn, mailDest) < 0) {
		snprintf(err, sizeof(err),
		    "441 Unable to mail article to the moderator of %s\r\n", groups + i);
	    }
	    groups[j] = c;
	    if (r < 0 || err[0]) {
		*perr = err;
		return(1);
	    }
	    return(0);
	}
	i = j;
	if ((groups[j] = c) == ',')
	    ++i;
    }
    return(-1);
}

/*
 * ModeratorAddress() - submission address for a moderated group from the
 *			moderators file: the first line whose pattern
 *			matches.  As in INN, at most one %s is replaced by
 *			the group name with dots changed to dashes, and %%
 *			is a literal %.  Return 0, or -1 if no line matches
 *			or the entry is unusable.
 */

int
ModeratorAddress(const char *group, char *addr, size_t addrLen)
{
    FILE *fi;
    char buf[1024];
    int r = -1;

    if ((fi = fopen(PatLibExpand(ModeratorsPat), "r")) == NULL)
	return(-1);
    while (r < 0 && fgets(buf, sizeof(buf), fi) != NULL) {
	char *pat = buf;
	char *mod;
	char *end;
	size_t n = 0;
	int subst = 0;
	int bad = 0;

	while (*pat == ' ' || *pat == '\t')
	    ++pat;
	if (*pat == '#' || *pat == '\n' || *pat == 0)
	    continue;
	if ((mod = strchr(pat, ':')) == NULL)
	    continue;
	*mod++ = 0;
	for (end = mod; *end && *end != '\n' && *end != '\r' &&
					*end != ' ' && *end != '\t'; ++end)
	    ;
	*end = 0;
	if (*mod == 0 || WildCmp(pat, group) != 0)
	    continue;

	for (; *mod && !bad; ++mod) {
	    if (*mod == '%' && mod[1] == 's' && !subst) {
		const char *g;

		for (g = group; *g && n + 1 < addrLen; ++g)
		    addr[n++] = (*g == '.') ? '-' : *g;
		subst = 1;
		++mod;
	    } else if (*mod == '%' && mod[1] == '%') {
		if (n + 1 < addrLen)
		    addr[n++] = '%';
		++mod;
	    } else if (*mod == '%') {
		bad = 1;		/* a second %s, or %d etc. */
	    } else if (n + 1 < addrLen) {
		addr[n++] = *mod;
	    } else {
		bad = 1;		/* too long */
	    }
	}
	addr[n] = 0;
	if (bad || n == 0 || addr[0] == '-' || strpbrk(addr, ",;<>\"'`$|&") != NULL) {
	    logit(LOG_ERR, "moderators: unusable address for %s", group);
	    break;
	}
	r = 0;
    }
    fclose(fi);
    return(r);
}

/*
 * MailToModerator() -  send the article to the moderator.
 *
 *	The address is passed to the mailer as an argument (as INN's mta
 *	"%s" does) instead of letting it read recipients from the
 *	headers with -t, so nothing in the article can add recipients.
 *
 *	We have to unescape the posted article and we cannot pass certain
 *	headers.  We cannot pass Path: because the moderator may forward
 *	it, causing the posting news machine to miss the approved posting
 *	made by the moderator (because it will have locked itself out due
 *	to the Path: ).  We also do not pass To:, Cc:, or Bcc: headers
 *	(nor their Resent- forms): the news client handles those, and the
 *	only recipient is the moderator.
 *
 *	Return 0 if the mailer took it (exit status 0), -1 otherwise.
 */

int
MailToModerator(Connection *conn, const char *mailDest)
{
    pid_t pid;
    int fds[3];
    int status = 0;
    int r = -1;
    char *argv[6] = { SENDMAIL_PATH, SENDMAIL_ARG0, "-i", NULL, NULL };

    argv[3] = (char *)mailDest;

    if ((pid = RunProgramPipe(fds, RPF_STDOUT, argv, NULL)) > 0) {
	FILE *fo;
	int writeErr = 1;

	if ((fo = fdopen(fds[1], "w")) != NULL) {
	    int artLen = 0;
	    int lastLineOk = 1;
	    int inHeaders = 1;
	    int b = 0;
	    char *base = MBNormalize(&conn->co_ArtBuf, &artLen);

	    fprintf(fo, "To: %s\n", mailDest);

	    while (b < artLen) {
		int i;
		int l;
		int lineOk = 1;

		for (i = b; i < artLen && base[i] != '\n'; ++i)
		    ;
		if (i < artLen && base[i] == '\n')
		    ++i;

		/*
		 * Length of line including CR+LF
		 */
		l = i - b;

		/*
		 * Remove CR+LF or LF (LF will be added back in the email)
		 */
		if (l > 0 && base[i-1] == '\n') {
		    --l;
		    if (l > 0 && base[i-2] == '\r')
			--l;
		}

		/*
		 * Get rid of leading dot if dot-escaping
		 */
		if (l > 0 && base[b] == '.') {
		    --l;
		    ++b;
		}

		/*
		 * Process headers, output line.   The lastLineOk stuff is
		 * to handle header line continuation.
		 */

		if (inHeaders) {
		    if (l == 0) {
			inHeaders = 0;
		    } else if (base[b] == ' ' || base[b] == '\t') {
			lineOk = lastLineOk;
		    } else if (l >= 3 && !strncasecmp(base + b, "To:", 3)) {
			lineOk = 0;
		    } else if (l >= 3 && !strncasecmp(base + b, "Cc:", 3)) {
			lineOk = 0;
		    } else if (l >= 4 && !strncasecmp(base + b, "Bcc:", 4)) {
			lineOk = 0;
		    } else if (l >= 7 && !strncasecmp(base + b, "Resent-", 7)) {
			lineOk = 0;
		    } else if (l >= 5 && !strncasecmp(base + b, "Path:", 5)) {
			lineOk = 0;
		    } else if (l >= 15 && !strncasecmp(base + b, "Injection-Info:", 15)) {
			/*
			 * RFC 5537 3.5 step 7: forwarded before Injection-Info
			 * and Injection-Date are added; the moderator's own
			 * post injects it (and would be refused with them).
			 */
			lineOk = 0;
		    } else if (l >= 15 && !strncasecmp(base + b, "Injection-Date:", 15) &&
			(conn->co_Flags & COF_POSTINJDATE)) {
			lineOk = 0;
		    }
		}
		if (lineOk) {
		    fwrite(base + b, l, 1, fo);
		    fputc('\n', fo);
		}
		lastLineOk = lineOk;
		b = i;
	    }
	    fflush(fo);
	    writeErr = ferror(fo);
	    fclose(fo);
	} else {
	    close(fds[1]);
	}
	waitpid(pid, &status, 0);
	if (!writeErr && WIFEXITED(status) && WEXITSTATUS(status) == 0)
	    r = 0;
	else
	    logit(LOG_ERR, "mailing to moderator %s failed (%s exit %d)",
		mailDest, SENDMAIL_PATH,
		WIFEXITED(status) ? WEXITSTATUS(status) : -1);
    } else {
	logit(LOG_ERR, "unable to run %s to mail moderator %s", SENDMAIL_PATH, mailDest);
    }
    return(r);
}

int
CheckGroupModeration(const char *group)
{
    const char *rec;
    int recLen;
    int r = -1;

    rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen);
    if (rec != NULL) {
        int slen;
        const char *s = KPDBGetField(rec, recLen, "S", &slen, NULL);
	/* "=other.group" is an INN alias (dsyncgroups copies it), not flags */
        if (s && !(slen > 0 && s[0] == '=')) {
            int i;

	    for (i = 0; i < slen; ++i) {
		if (s[i] == 'm')
                    r = 0;
            }
        }
        KPDBUnlock(KDBActive, rec);
    }
    return(r);
}

int
CheckValidRestrictedGroup(const char *group)
{
    const char *rec;
    int recLen;
    int r = -1;

    /* Allow posting into a (currently) nonexistent group.  We will create */
    if (DOpts.ReaderAutoAddToActive)
	r = 0;

    rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen);

    if (rec != NULL) {
        int slen;
        const char *s = KPDBGetField(rec, recLen, "S", &slen, NULL);
	r = 0;
	/* "=other.group" is an INN alias (dsyncgroups copies it), not flags */
        if (s && !(slen > 0 && s[0] == '=')) {
            int i;

	    for (i = 0; i < slen; ++i) {
		if (s[i] == 'x')
                    r = 1;
            }
        }
        KPDBUnlock(KDBActive, rec);
    }
    return(r);
}

/*
 * GenerateDistribution(): generate a distribution header.  At the moment
 *			   we only generate one distribution tag, even if
 *			   crossposting, using the earliest highest-weight
 *			   tag found in distrib.pats.
 *
 *			   If we cannot find any matches, no Distribution:
 *			   header is generated.
 */

void
GenerateDistribution(MBufHead *mbuf, char *newsGrps)
{
    FILE *fi; 
    int bestWeight = -1;
    char *bestDist = NULL;

    if ((fi = fopen(PatLibExpand(DistribDotPatsPat), "r")) != NULL) {
        char buf[256];
    
        while (fgets(buf, sizeof(buf), fi) != NULL) {
	    char *weight = strtok(buf, ":\r\n");
	    char *pattern = weight ? strtok(NULL, ":\r\n") : NULL;
	    char *value = pattern ? strtok(NULL, ":\r\n") : NULL;
	    int i = 0;

	    if (value == NULL || 
	        weight == NULL || 
		weight[0] == '#' ||
		weight[0] == 0
	    ) {
		continue;
	    }
	    while (newsGrps[i]) {
		int j;
		char c;

		for (j = i; newsGrps[j] && newsGrps[j] != ','; ++j)
		    ;
		c = newsGrps[j];
		newsGrps[j] = 0;
		if (WildCmp(pattern, newsGrps + i) == 0) {
		    if (strtol(weight, NULL, 0) > bestWeight) {
			zfreeStr(&SysMemPool, &bestDist);
			bestWeight = strtol(weight, NULL, 0);
			bestDist = zallocStr(&SysMemPool, value);
		    }
		}
		newsGrps[j] = c;
		if (newsGrps[j] != ',')
		    break;
		i = j + 1;
	    }
        }
        fclose(fi);
    }
    if (bestDist) {
	MBPrintf(mbuf, "Distribution: %s\r\n", bestDist);
	zfreeStr(&SysMemPool, &bestDist);
    }
}



#if POST_XFILTERHOOK

char *
PostXFilter(char *base, int artLen, Connection *conn);
{
    const char *badCmd = "441 Unable to exec postxfilter program\r\n";
    int fds[2];
    pid_t pid;

    if ((pid = RunProgramPipe(fds, RPF_STDIN|RPF_STDOUT,
                                      DOpts.PostXFilter, NULL)) > 0) {
      /*
       * write article to postxfilter, result answer
       */
      char buf[1025];
      int n;
      int lcr = 0;
      FILE *fo = fdopen(fds[1], "w");

      for (n = 0; n < artLen; ++n) {
          if (lcr == 0 && art[n] == '\r') {
              lcr = 1;
              continue;
          }
          if (art[n] == '\n')
              lcr = 0;
          if (lcr) {
              fputc('\r', fo);
          }
          fputc((int)(uint8)art[n], fo);
          lcr = 0;
      }
      fflush(fo);
      if (ferror(fo))
          logit(LOG_ERR, "write error sending article to postxfilter");
      fclose(fo);

      {
          int v = 0;
          for (n = 0; n < sizeof(buf); n += v) {
              v = read(fds[0], buf + n, sizeof(buf) - n);
              if (v <= 0)
                  break;
          }
          if (n > 0 && buf[n-1] == '\n')
              --n;
          if (n > 0 && buf[n-1] == '\r')
              --n;
          if (n == sizeof(buf))
              --n;
          buf[n] = 0;

          /*
           * if non-null answer, PostXFilter succeeded
           */
          if (n) {
              if (*buf == '2') {
                  badCmd = NULL;
              } else {
                  badCmd = buf;
              }
          } else {
              badCmd = "441 postxfilter failed\r\n";
          }
      }
      close(fds[0]);
      waitpid(pid, NULL, 0);
    } else {
      logit(LOG_ERR, "Unable to run %s", DOpts.PostXFilter);
    }
    return(badCmd);
}

#endif /* POST_XFILTERHOOK */


