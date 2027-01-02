
/*
 * NNTP.C	- general nntp reader commands
 *
 *	Reader-specific NNTP commands
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"

Prototype void NNTPQuit(Connection *conn, char **pptr);
Prototype void NNTPAuthInfo(Connection *conn, char **pptr);
Prototype void NNTPXNumbering(Connection *conn, char **pptr);
Prototype void NNTPArticle(Connection *conn, char **pptr);
Prototype void NNTPHead(Connection *conn, char **pptr);
Prototype void NNTPBody(Connection *conn, char **pptr);
Prototype void NNTPDate(Connection *conn, char **pptr);
Prototype void NNTPGroup(Connection *conn, char **pptr);
Prototype void NNTPLast(Connection *conn, char **pptr);
Prototype void NNTPNext(Connection *conn, char **pptr);
Prototype void NNTPStat(Connection *conn, char **pptr);
Prototype int SelectGroup(Connection *conn, const char *group);
Prototype int StoreErrorReply(Connection *conn);
Prototype int GroupBounds(Connection *conn, const char *group, artno_t *pbeg, artno_t *pend);
Prototype void SetGroup(Connection *conn, const char *group, artno_t artBeg, artno_t artEnd, int empty);
Prototype int ArtNoWindow(const char *group, artno_t *pbeg, artno_t *pend);
Prototype int NoGroupReply(Connection *conn);
Prototype const char *ArtDeniedReply(const Connection *conn);
Prototype int ArtAccessCheckNeeded(const Connection *conn);
Prototype const char *ArtAccessDenied(const Connection *conn, const char *hdr, int len, int complete);
Prototype int NoCurrentArticle(Connection *conn);
Prototype int IsArticleNumber(const char *s);
Prototype void NNExecuteOnRange(Connection *conn, const char *artid, int mode);
Prototype int GoodRC(Connection *conn);
Prototype const char *GoodResId(Connection *conn);
Prototype void DumpOVHeaders(Connection *conn, const char *ovdata, int ovlen);

void NNArticleRetrieve(Connection *conn, const char *artid, const char *artopts, int mode);
void NNArticleRetrieveByArtNo(Connection *conn, artno_t artNo, int current);

void
NNTPQuit(Connection *conn, char **pptr)
{
     /*
      * Print closing banner
      */
     MBLogPrintf(conn, &conn->co_TMBuf, "205 Transferred %.0f bytes in %lu article%s, %lu group%s.  Disconnecting.\r\n", conn->co_ClientTotalByteCount, conn->co_ClientTotalArticleCount, conn->co_ClientTotalArticleCount != 1 ? "s" : "", conn->co_ClientGroupCount, conn->co_ClientGroupCount != 1 ? "s" : "");
     NNTerminate(conn);
}

/*
 * xnumbering rfc3977
 */

void 
NNTPXNumbering(Connection *conn, char **pptr)
{
    char *mode = parseword(pptr, " \t");
    int ok = 0;

    if (mode) {
	if (strcasecmp(mode, "rfc3977") == 0) {
	    conn->co_Numbering = CON_RFC3977;
	    MBLogPrintf(conn, &conn->co_TMBuf, "203 Mode Command RFC3977 Numbering OK.\r\n");
	    ok = 1;
	}
	if (strcasecmp(mode, "rfc977") == 0) {
	    conn->co_Numbering = CON_RFC977;
	    MBLogPrintf(conn, &conn->co_TMBuf, "203 Mode Command RFC977 Numbering OK.\r\n");
	    ok = 1;
	}
	if (strcasecmp(mode, "window") == 0) {
	    conn->co_Numbering = CON_WINDOW;
	    MBLogPrintf(conn, &conn->co_TMBuf, "203 Mode Command Windowed Numbering OK.\r\n");
	    ok = 1;
	}
    }
    if (ok == 0)
	MBLogPrintf(conn, &conn->co_TMBuf, "500 Syntax error or bad command\r\n");
    /*
     * An article without a number of its own in this mode, such as one below
     * the window, is no longer the current one: the number that the client
     * sees for it is the number of another article.
     */
    else if (conn->co_GroupName != NULL &&
	     artno_input(conn->co_ArtBeg, conn->co_ArtEnd,
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering),
		conn->co_Numbering) != conn->co_ArtNo)
	conn->co_ArtNo = 0;
    NNCommand(conn);
}

void
NNTPAuthInfo(Connection *conn, char **pptr)
{
    char *type = parseword(pptr, " \t");
    char *args = NULL;
    int ok = 0;

    if (type != NULL)
	args = strcasecmp(type, "pass") == 0 ? *pptr : parseword(pptr, " \t");

    /*
     * RFC 4643: no second login after a successful one (502), and PASS
     * only after USER (482).  A login is the 281, whatever the password
     * was (an authdef may accept an empty one); a connection allowed by
     * its address alone has not logged in and may still use AUTHINFO.
     */
    if (conn->co_Flags & COF_AUTHINFO) {
	MBLogPrintf(conn, &conn->co_TMBuf, "502 Already authenticated\r\n");
	NNCommand(conn);
	return;
    }
    if (type && strcasecmp(type, "pass") == 0 && *conn->co_Auth.dr_AuthUser == 0) {
	MBLogPrintf(conn, &conn->co_TMBuf, "482 Authentication commands issued out of sequence\r\n");
	NNCommand(conn);
	return;
    }

    /*
     * A user or password of up to AUTHLEN - 1 (254) octets, as an
     * authdef takes them; a longer one gets 501 and is not cut.
     */
    if (type && args && strlen(args) < AUTHLEN) {
	if (strcasecmp(type, "user") == 0) {
	    strncpy(conn->co_Auth.dr_AuthUser, args,
				sizeof(conn->co_Auth.dr_AuthUser) - 1);
	    conn->co_Auth.dr_AuthUser[sizeof(conn->co_Auth.dr_AuthUser) - 1] = '\0';
	    ok = 1;
	    conn->co_Auth.dr_Flags |= DF_AUTHREQUIRED;
	    MBLogPrintf(conn, &conn->co_TMBuf, "381 PASS required\r\n");
	} else if (strcasecmp(type, "pass") == 0 &&
				*conn->co_Auth.dr_AuthUser) {
            strncpy(conn->co_Auth.dr_AuthPass, args,
				sizeof(conn->co_Auth.dr_AuthPass) - 1);
	    conn->co_Auth.dr_AuthPass[sizeof(conn->co_Auth.dr_AuthPass) - 1] = '\0';
	    conn->co_Auth.dr_Flags &= ~DF_AUTHREQUIRED;
	    conn->co_Auth.dr_ResultFlags = DR_REQUIRE_DNS;
	    return;
	}
    }
    if (ok == 0)
	MBLogPrintf(conn, &conn->co_TMBuf, "501 user Name|pass Password\r\n");
    if (ok > 0)
	NNCommand(conn);
}

void 
NNTPArticle(Connection *conn, char **pptr)
{
    char *msgid = parseword(pptr, " \t");

    NNArticleRetrieve(conn, msgid, parseword(pptr, " \t"), COM_ARTICLEWVF);
}

void 
NNTPHead(Connection *conn, char **pptr)
{
    char *msgid = parseword(pptr, " \t");

    NNArticleRetrieve(conn, msgid, parseword(pptr, " \t"), COM_HEAD);
}

void 
NNTPBody(Connection *conn, char **pptr)
{
    char *msgid = parseword(pptr, " \t");

    NNArticleRetrieve(conn, msgid, parseword(pptr, " \t"), COM_BODYWVF);
}

void
GroupStats(Connection *conn)
{
    if ((conn->co_GroupName != NULL) &&
	(conn->co_Auth.dr_Flags & DF_GROUPLOG)) {

	char statbuf[1024];

        snprintf(statbuf, sizeof(statbuf), "group %s articles %lu bytes %.0f", conn->co_GroupName, conn->co_ClientGroupArticleCount, conn->co_ClientGroupByteCount);
	LogCmd(conn, '$', statbuf);
	if (conn->co_ClientGroupArticleCount)
            logit(LOG_INFO, "info %s%s%s%s%s %s",
                *conn->co_Auth.dr_AuthUser ? conn->co_Auth.dr_AuthUser : "",
                *conn->co_Auth.dr_AuthUser ? "/" : "",
                *conn->co_Auth.dr_IdentUser ? conn->co_Auth.dr_IdentUser : "",
                *conn->co_Auth.dr_IdentUser ? "@" : "",
		conn->co_Auth.dr_Host,
                statbuf);
	conn->co_ClientGroupArticleCount = 0;
	conn->co_ClientGroupByteCount = 0.0;
    }
}

void 
NNTPGroup(Connection *conn, char **pptr)
{
    char *group = parseword(pptr, " \t");
    artno_t dispArtBeg;
    artno_t dispArtEnd;
    int empty;

    ++conn->co_Auth.dr_GrpCount;

    if (group == NULL || strlen(group) > MAXGNAME || 
	parseword(pptr, " \t") != NULL
    ) {
	MBLogPrintf(conn, &conn->co_TMBuf, "501 newsgroup\r\n");
	NNCommand(conn);
	return;
    }
    if ((empty = SelectGroup(conn, group)) < 0) {
	if (StoreErrorReply(conn))
	    return;
	MBLogPrintf(conn, &conn->co_TMBuf, "411 No such group %s\r\n", ReplyEcho(group));
	NNCommand(conn);
	return;
    }
    dispArtBeg = artno_nb(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering);
    dispArtEnd = artno_ne(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering);

    MBLogPrintf(conn, &conn->co_TMBuf, "211 %lld %lld %lld %s\r\n",
	empty ? 0LL : dispArtEnd - dispArtBeg + 1, dispArtBeg, dispArtEnd, group
    );
    NNCommand(conn);
}

/*
 * ArtDeniedReply() - D-195: the answer for an article in no group the
 *		      reader may read, as INN's: 480 while the client may
 *		      still log in (a connection allowed by its address may
 *		      use AUTHINFO, and the login can select another readerdef
 *		      with other groups), 502 after a login.
 */
const char *
ArtDeniedReply(const Connection *conn)
{
    if (conn->co_Flags & COF_AUTHINFO)
	return("502 Read access denied for this article\r\n");
    return("480 Read access denied for this article\r\n");
}

/*
 * ArtAccessCheckNeeded() - D-195: does a request by message-id from this
 *		   reader need the groups check of ArtAccessDenied()?  Only
 *		   when its readerdef has a "groups" list (no list: all
 *		   groups) and the request was by message-id (by number the
 *		   group was already checked by SelectGroup()).
 */
int
ArtAccessCheckNeeded(const Connection *conn)
{
    return(conn != NULL && conn->co_RequestFlags == ARTFETCH_MSGID &&
	conn->co_Auth.dr_GroupDef != NULL &&
	conn->co_Auth.dr_GroupDef->gr_Groups != NULL);
}

/*
 * artGroupReadable() - is the group name at g (l bytes) in the reader's
 *			groups list?
 */
static int
artGroupReadable(const Connection *conn, const char *g, int l)
{
    char name[512];

    if (l <= 0 || l >= (int)sizeof(name))
	return(0);
    memcpy(name, g, l);
    name[l] = 0;
    return(GroupFindWild(name, conn->co_Auth.dr_GroupDef->gr_Groups));
}

/*
 * ArtAccessDenied() - D-195: the reply for an article this reader may not
 *		   read, or NULL if it may.  hdr (len bytes) is the article's
 *		   header (CRLF or LF lines; it stops at the empty line), or
 *		   only its Xref and Newsgroups lines; complete says it holds
 *		   the whole header even without the empty line.  A line of
 *		   CR LF is taken for the empty line: from a file with LF line
 *		   ends, where it is a header line, pass only those lines.  As
 *		   INN's PERMartok(): the groups are taken from Xref (the
 *		   first word, the server, and each ":number" dropped), else
 *		   from Newsgroups; the article is readable if any of them is
 *		   in the reader's groups list, and also if it has neither
 *		   header (but not when the header was cut short before the
 *		   end: then it is refused).  The reply is ArtDeniedReply().
 */
const char *
ArtAccessDenied(const Connection *conn, const char *hdr, int len, int complete)
{
    const char *p = hdr;
    const char *e = hdr + len;
    const char *xb = NULL, *xe = NULL;	/* Xref value, folded lines too */
    const char *nb = NULL, *ne = NULL;	/* Newsgroups value */
    int in = 0;				/* 1: in Xref, 2: in Newsgroups */
    int found;

    if (!ArtAccessCheckNeeded(conn))
	return(NULL);

    while (p < e) {
	const char *nl = memchr(p, '\n', e - p);
	const char *le = nl ? nl : e;
	int ll = le - p;

	if (ll > 0 && p[ll - 1] == '\r')
	    --ll;
	if (ll == 0) {
	    complete = 1;		/* end of the header */
	    break;
	}
	if (*p == ' ' || *p == '\t') {
	    if (in == 1)
		xe = p + ll;
	    else if (in == 2)
		ne = p + ll;
	} else if (xb == NULL && ll >= 5 && strncasecmp(p, "Xref:", 5) == 0) {
	    xb = p + 5;
	    xe = p + ll;
	    in = 1;
	} else if (nb == NULL && ll >= 11 && strncasecmp(p, "Newsgroups:", 11) == 0) {
	    nb = p + 11;
	    ne = p + ll;
	    in = 2;
	} else {
	    in = 0;
	}
	p = nl ? nl + 1 : e;
    }

    found = 0;
    if (xb != NULL) {
	/* "Xref: server group:number ...": skip the server, cut each ":number" */
	const char *q = xb;
	int word = 0;

	while (q < xe) {
	    const char *w;

	    while (q < xe && (*q == ' ' || *q == '\t' || *q == '\r' || *q == '\n'))
		++q;
	    w = q;
	    while (q < xe && *q != ' ' && *q != '\t' && *q != '\r' && *q != '\n')
		++q;
	    if (q == w)
		break;
	    if (word++ > 0) {
		const char *c = memchr(w, ':', q - w);

		if (c != NULL) {
		    found = 1;
		    if (artGroupReadable(conn, w, c - w))
			return(NULL);
		}
	    }
	}
    }
    if (!found && nb != NULL) {
	const char *q = nb;

	while (q < ne) {
	    const char *w;

	    while (q < ne && (*q == ',' || *q == ' ' || *q == '\t' || *q == '\r' || *q == '\n'))
		++q;
	    w = q;
	    while (q < ne && *q != ',' && *q != ' ' && *q != '\t' && *q != '\r' && *q != '\n')
		++q;
	    if (q == w)
		break;
	    found = 1;
	    if (artGroupReadable(conn, w, q - w))
		return(NULL);
	}
    }
    return((found || !complete) ? ArtDeniedReply(conn) : NULL);
}

/*
 * ArtNoWindow() - the numbers a reader command by number may read: NB..NE of
 *		   the active record, with NB raised to NE - (2^31 - 1).  An
 *		   overview record keeps 31 bits of its number (OA_ARTNOEQ),
 *		   so it also matches the numbers k * 2^31 away on its slot;
 *		   no two numbers in this window are that far apart (D-344).
 *		   Articles below the window GROUP reports (SelectGroup()) that
 *		   the index still holds stay readable, as before.  A live
 *		   SQLite store keeps the whole number: no limit there.
 *		   Returns 0, or -1 if the group has no active record.
 */
int
ArtNoWindow(const char *group, artno_t *pbeg, artno_t *pend)
{
    int recLen;
    artno_t artBeg;
    artno_t artEnd;
    const char *rec;

    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL)
	return(-1);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverLive) {
	KPDBUnlock(KDBActive, rec);
	return(OvSqliteNumbers(group, pbeg, pend, NULL) ? 0 : -1);
    }
#endif
    artBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "0"), NULL, 10);
    artEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "0"), NULL, 10);
    KPDBUnlock(KDBActive, rec);
    if (artEnd > LLONG_MIN + 0x7FFFFFFFLL && artBeg < artEnd - 0x7FFFFFFFLL)
	artBeg = artEnd - 0x7FFFFFFFLL;
    *pbeg = artBeg;
    *pend = artEnd;
    return(0);
}

/*
 * GroupBounds() - the numbers of group for GROUP and LISTGROUP: check the
 *		   reader's group access, read the active record, fix up the
 *		   range. Return -1 for no such group, 1 for a known empty
 *		   live group and 0 otherwise. At LLONG_MAX the watermarks
 *		   alone cannot distinguish an empty group from one article.
 */
int
GroupBounds(Connection *conn, const char *group, artno_t *pbeg, artno_t *pend)
{
    int recLen;
    artno_t artBeg;
    artno_t artEnd;
    const char *rec;
    OverInfo *ov;
    struct GroupList *groups = conn->co_Auth.dr_GroupDef->gr_Groups;

    if (groups != NULL && !GroupFindWild(group, groups))
	return(-1);
    if ((rec = KPDBReadRecord(KDBActive, group, KP_LOCK_RO, &recLen)) == NULL)
	return(-1);
    artBeg = strtoll(KPDBGetField(rec, recLen, "NB", NULL, "-1"), NULL,10);
    artEnd = strtoll(KPDBGetField(rec, recLen, "NE", NULL, "-1"), NULL,10);
    KPDBUnlock(KDBActive, rec);

    /*
     * Handle range fixup
     */

#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite) {
	if (DOpts.ReaderOverLive) {
	    int empty;

	    return(OvSqliteNumbers(group, pbeg, pend, &empty) ? empty : -1);
	}
	*pbeg = artBeg;
	*pend = artEnd;
	return(OvSqliteBounds(group, pbeg, artEnd) ? 0 : -1);
    }
#endif
    if (artBeg > artEnd) {
	artBeg = artEnd;
    }

    if ((ov = GetOverInfo(group)) != NULL) {
	/*
	 * artEnd has the slot of artEnd - oh_MaxArts.  That one's record is
	 * still there if artEnd got its number, but was then refused.
	 * doverstore-export looks at the slot in the same way.
	 */
	if (artBeg <= artEnd - ov->ov_Head->oh_MaxArts) {
	    const OverArt *oa;

	    artBeg = artEnd - ov->ov_Head->oh_MaxArts;
	    oa = GetOverArt(ov, artBeg, NULL);
	    if (!OA_ARTNOEQ(artBeg, oa->oa_ArtNo) || !OA_ARTVALID(oa))
		++artBeg;
	}
	PutOverInfo(ov);
    } else {
	if (artBeg < artEnd - DEFMAXARTSINGROUP) {
	    artBeg = artEnd - DEFMAXARTSINGROUP;
	}
    }
    if (artEnd == 0 && artBeg != 1) {
	artBeg = 1;
    }
    *pbeg = artBeg;
    *pend = artEnd;
    return(0);
}

/*
 * SetGroup() - make group the current group, with the numbers that
 *		GroupBounds() gave, and the first one the current article.
 */
void
SetGroup(Connection *conn, const char *group, artno_t artBeg, artno_t artEnd, int empty)
{
    GroupStats(conn);
    conn->co_ClientGroupCount++;

    if (conn->co_GroupName != group) {
	zfreeStr(&conn->co_MemPool, &conn->co_GroupName);
	conn->co_GroupName = zallocStr(&conn->co_MemPool, group);
    }

    conn->co_ArtNo = artno_low(artBeg, artEnd, conn->co_Numbering);
    conn->co_ArtBeg = artBeg;
    conn->co_ArtEnd = artEnd;
    if (empty || artEnd < artBeg)
	conn->co_ArtNo = 0;	/* empty: no current article */
}

/*
 * StoreErrorReply() - no status line was sent yet: if the overview store
 *		       failed (OverStoreFailed()), answer 403 and return 1.
 */
int
StoreErrorReply(Connection *conn)
{
    if (!OverStoreFailed())
	return(0);
    MBLogPrintf(conn, &conn->co_TMBuf, OVERSTORE_ERROR);
    NNCommand(conn);
    return(1);
}

/* SelectGroup() - both, as GROUP does. Returns the result of GroupBounds(). */
int
SelectGroup(Connection *conn, const char *group)
{
    artno_t artBeg;
    artno_t artEnd;
    int empty;

    if ((empty = GroupBounds(conn, group, &artBeg, &artEnd)) < 0)
	return(-1);
    SetGroup(conn, group, artBeg, artEnd, empty);
    return(empty);
}

/*
 * NoGroupReply() - no group is selected, or the one that was has been removed
 *		    since (no record in the active file): answer 412 and
 *		    return 1.  For each command that needs the group.
 *		    RFC 3977 wants 412 for an invalid group and does not say
 *		    what a removed one is (D-683).  It is no longer selected
 *		    then: a new group of that name has other articles under
 *		    these numbers.
 *		    The lookup keeps the record it found, so ArtNoWindow()
 *		    after it does not search again.
 */
int
NoGroupReply(Connection *conn)
{
    int recLen;

    if (conn->co_GroupName != NULL) {
	if (KPDBReadRecord(KDBActive, conn->co_GroupName, 0, &recLen) != NULL)
	    return(0);
	GroupStats(conn);
	zfreeStr(&conn->co_MemPool, &conn->co_GroupName);
	/* as before the first GROUP: badRange() looks at the numbers too */
	conn->co_ArtNo = conn->co_ArtBeg = conn->co_ArtEnd = 0;
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "412 No newsgroup selected\r\n");
    NNCommand(conn);
    return(1);
}

/*
 * NoCurrentArticle() - the selected group has no current article (it is
 *			empty, or the current number is outside it): RFC 3977
 *			answers 420 then.  A number above the range of GROUP
 *			is an article that came since, if NE is as high now.
 */
int
NoCurrentArticle(Connection *conn)
{
    artno_t low;
    artno_t high;

    return(conn->co_ArtNo < conn->co_ArtBeg ||
	   (conn->co_ArtNo > conn->co_ArtEnd &&
	    (ArtNoWindow(conn->co_GroupName, &low, &high) < 0 ||
	     conn->co_ArtNo > high)));
}

/*
 * IsArticleNumber() - s is a non-empty string of digits.
 */
int
IsArticleNumber(const char *s)
{
    if (s == NULL || *s == 0)
	return(0);
    for (; *s; ++s) {
	if (!isdigit((int)(unsigned char)*s))
	    return(0);
    }
    return(1);
}

#ifdef SQLITE_READER_ENABLED
/* A gap can cover billions of numbers. Seek to actual rows, and give
 * other connections a turn if a page of them has aged out. */
static void
SqliteMove(Connection *conn, int forward)
{
    artno_t saved = conn->co_ArtNo;
    artno_t end = conn->co_ListEndNo;
    artno_t *cursor = &conn->co_ListBegNo;
    int found = OvSqliteSeek(conn->co_GroupName, cursor, end, forward);

    if (found > 0) {
	const char *id;
	int len;

	conn->co_ArtNo = *cursor;
	if (NNRetrieveHead(conn, &len, &id, NULL, NULL, NULL)) {
	    MBLogPrintf(conn, &conn->co_TMBuf,
		"223 %lld %s Article retrieved; request text separately.\r\n",
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, *cursor, conn->co_Numbering), id);
	    NNCommand(conn);
	    return;
	}
	conn->co_ArtNo = saved;
	if (*cursor == end)
	    found = 0;
	else
	    *cursor += forward ? 1 : -1;
    }
    if (StoreErrorReply(conn))
	return;
    if (found) {
	FD_SET(conn->co_Desc->d_Fd, &WFds);
	return;
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "%s", forward ?
	"421 No next to retrieve.\r\n" : "422 No previous to retrieve.\r\n");
    NNCommand(conn);
}

static void SqliteNext(Connection *conn) { SqliteMove(conn, 1); }
static void SqliteLast(Connection *conn) { SqliteMove(conn, 0); }

static void
SqliteStartMove(Connection *conn, int forward, int window, artno_t low, artno_t high)
{
    artno_t beg = conn->co_ArtBeg;
    artno_t end = conn->co_ArtEnd;
    artno_t cur = conn->co_ArtNo;
    int mode = conn->co_Numbering;

    if (mode == CON_WINDOW && !forward && beg < end - 500000000)
	beg = end - 500000000;
    if (mode == CON_RFC3977 && forward && end > 0x7FFFFFFFLL)
	end = 0x7FFFFFFFLL;
    if (low < beg)
	low = beg;
    /* LAST from an article that came after GROUP looks at all that came since */
    if (high > end && (forward || cur <= end))
	high = end;
    if (window || low > high || (forward ? cur >= high : cur <= low)) {
	if (StoreErrorReply(conn))
	    return;
	MBLogPrintf(conn, &conn->co_TMBuf, "%s", forward ?
	    "421 No next to retrieve.\r\n" : "422 No previous to retrieve.\r\n");
	NNCommand(conn);
	return;
    }
    conn->co_ListBegNo = forward ? (cur < low ? low : cur + 1) : (cur > high ? high : cur - 1);
    conn->co_ListEndNo = forward ? high : low;
    conn->co_Func = forward ? SqliteNext : SqliteLast;
    conn->co_State = forward ? "next" : "last";
    SqliteMove(conn, forward);
}
#endif

void 
NNTPLast(Connection *conn, char **pptr)
{
    artno_t saveArtNo = conn->co_ArtNo;
    artno_t low;
    artno_t high;
    artno_t maxArts = DEFMAXARTSINGROUP;
    int window;
    OverInfo *ov;

    if (parseword(pptr, " \t") != NULL) {
	MBLogPrintf(conn, &conn->co_TMBuf, "501 Usage error\r\n");
	NNCommand(conn);
	return;
    }
    if (NoGroupReply(conn))
	return;
    if (NoCurrentArticle(conn)) {
	if (StoreErrorReply(conn))
	    return;
	MBLogPrintf(conn, &conn->co_TMBuf, "420 No current article selected\r\n");
	NNCommand(conn);
	return;
    }

    /*
     * Only numbers inside ArtNoWindow() now, as STAT reads them
     * (NNArticleRetrieveByArtNo()): GROUP's range is as of GROUP, and
     * NE may have moved since (D-344).
     */
    window = ArtNoWindow(conn->co_GroupName, &low, &high);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite) {
	SqliteStartMove(conn, 0, window, window ? 0 : low, window ? 0 : high);
	return;
    }
#endif
    /* no index, no article: look for it once, not again for each number */
    if ((ov = GetOverInfo(conn->co_GroupName)) == NULL)
	window = -1;
    else if (conn->co_ArtNo > conn->co_ArtEnd)
	maxArts = ov->ov_Head->oh_MaxArts;
    PutOverInfo(ov);
    while (artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering) > artno_nb(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering)) {
	const char *ovdata;
	const char *msgid;
	int ovlen;

	/*
	 * Below an article that came after GROUP can be a gap of any size:
	 * leave out the numbers that are neither in the range of GROUP nor
	 * in the one it would give now.
	 */
	if (conn->co_ArtNo > conn->co_ArtEnd &&
	    saveArtNo - conn->co_ArtNo >= maxArts)
	    conn->co_ArtNo = conn->co_ArtEnd;
	else
	    --conn->co_ArtNo;
	if (window == 0 && conn->co_ArtNo >= low && conn->co_ArtNo <= high &&
	    (ovdata = NNRetrieveHead(conn, &ovlen, &msgid, NULL, NULL, NULL)) != NULL) {
	    MBLogPrintf(conn, &conn->co_TMBuf, 
		"223 %lld %s Article retrieved; request text separately.\r\n", 
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering),
		msgid
	    );
	    NNCommand(conn);
	    return;
	}
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "422 No previous to retrieve.\r\n");
    conn->co_ArtNo = saveArtNo;
    NNCommand(conn);
}

void 
NNTPNext(Connection *conn, char **pptr)
{
    artno_t saveArtNo = conn->co_ArtNo;
    artno_t low;
    artno_t high;
    int window;
    OverInfo *ov;

    if (parseword(pptr, " \t") != NULL) {
	MBLogPrintf(conn, &conn->co_TMBuf, "501 Usage error\r\n");
	NNCommand(conn);
	return;
    }
    if (NoGroupReply(conn))
	return;
    if (NoCurrentArticle(conn)) {
	if (StoreErrorReply(conn))
	    return;
	MBLogPrintf(conn, &conn->co_TMBuf, "420 No current article selected\r\n");
	NNCommand(conn);
	return;
    }

    /*
     * Only numbers inside ArtNoWindow() now, as STAT reads them
     * (NNArticleRetrieveByArtNo()): GROUP's range is as of GROUP, and
     * NE may have moved since (D-344).
     */
    window = ArtNoWindow(conn->co_GroupName, &low, &high);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverSqlite) {
	SqliteStartMove(conn, 1, window, window ? 0 : low, window ? 0 : high);
	return;
    }
#endif
    /* no index, no article: look for it once, not again for each number */
    if ((ov = GetOverInfo(conn->co_GroupName)) == NULL)
	window = -1;
    PutOverInfo(ov);
    while (artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering) < artno_ne(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_Numbering)) {
	const char *ovdata;
	const char *msgid;
	int ovlen;

	++conn->co_ArtNo;
	if (window == 0 && conn->co_ArtNo >= low && conn->co_ArtNo <= high &&
	    (ovdata = NNRetrieveHead(conn, &ovlen, &msgid, NULL, NULL, NULL)) != NULL) {
	    MBLogPrintf(conn, &conn->co_TMBuf, 
		"223 %lld %s Article retrieved; request text separately.\r\n", 
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering),
		msgid
	    );
	    NNCommand(conn);
	    return;
	}
    }
    MBLogPrintf(conn, &conn->co_TMBuf, "421 No next to retrieve.\r\n");
    conn->co_ArtNo = saveArtNo;
    NNCommand(conn);
}

void 
NNTPStat(Connection *conn, char **pptr)
{
    char *msgid = parseword(pptr, " \t");

    NNArticleRetrieve(conn, msgid, parseword(pptr, " \t"), COM_STAT);
}

void
NNArticleRetrieve(Connection *conn, const char *artid, const char *artopts, int mode)
{
    artno_t tooBig;

    conn->co_ArtMode = mode;

    ++conn->co_Auth.dr_ArtCount;

    conn->co_RequestFlags = ARTFETCH_MSGID;
    /*
     * requiregroupcmd: 412 without a group, but a number above
     * 9223372036854775807 is no number and gets the 501 below (D-344)
     */
    if (conn->co_Auth.dr_ReaderDef->rd_RequireGroupCmd &&
		!(artid != NULL && artid[0] != '<' && IsArticleNumber(artid) &&
		  artno_parse(artid, NULL, &tooBig) < 0) &&
		NoGroupReply(conn))
	return;
    if (artid == NULL) {
	if (NoGroupReply(conn))
	    return;
	if (NoCurrentArticle(conn)) {
	    if (StoreErrorReply(conn))
		return;
	    MBLogPrintf(conn, &conn->co_TMBuf, "420 No current article selected\r\n");
	    NNCommand(conn);
	    return;
	}
	NNArticleRetrieveByArtNo(conn, conn->co_ArtNo, 1);
    } else if (artid[0] != '<' && !IsArticleNumber(artid)) {
	/* neither an article number nor a message-id (RFC 3977 3.2.1) */
	MBLogPrintf(conn, &conn->co_TMBuf, "501 Syntax error: article number or message-id\r\n");
	NNCommand(conn);
    } else if (artid[0] != '<') {
	artno_t artNo;

	if (artno_parse(artid, NULL, &artNo) < 0) {
	    /* more than 9223372036854775807: no number (RFC 3977 3.2.1) */
	    MBLogPrintf(conn, &conn->co_TMBuf, "501 Syntax error: article number or message-id\r\n");
	    NNCommand(conn);
	    return;
	}
	if (NoGroupReply(conn))
	    return;
	NNArticleRetrieveByArtNo(conn, artno_input(conn->co_ArtBeg, conn->co_ArtEnd, artNo, conn->co_Numbering), 0);
    } else {
	artid = MsgId(artid, NULL);
	if (strcmp(artid, "<>") == 0) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "430 No such article\r\n");
	    NNCommand(conn);
	} else {
	    /*
	     * XXX this isn't clean.  We have to turn off verify mode
	     * when retrieving articles by message-id.  It works anyway.
	     * We also use WVF to ensure we don't use headers for
	     * retrieval by artno and not msgid.  BODY too (D-196): with
	     * COM_BODYWVF the spool path wrote the current article's
	     * number in "222 n <id>", where RFC 3977 6.2.3 wants 0.
	     */
	    if (mode == COM_ARTICLEWVF)
		conn->co_ArtMode = COM_ARTICLE;
	    else if (mode == COM_BODYWVF)
		conn->co_ArtMode = COM_BODY;
	    NNArticleRetrieveByMessageId(conn, artid, artopts, 0, 0, -1, 0);
	}
    }
}

void
NNArticleRetrieveByArtNo(Connection *conn, artno_t artNo, int current)
{
    const char *ovdata;
    const char *msgid;
    int ovlen, timeRcvd=0, grpIter=-1;
    artno_t endNo=0;
    artno_t low;
    artno_t high;
    artno_t saveArtNo = conn->co_ArtNo;

    if (DebugOpt)
	printf("ArtNo %lld\n", artNo);

    conn->co_RequestFlags = ARTFETCH_ARTNO;
    conn->co_ArtNo = artNo;
    /*
     * Only a number inside ArtNoWindow(): outside it the 31-bit record of
     * another number on the same slot can match, and its header would come
     * from this number's data file (D-344).
     */
    if (ArtNoWindow(conn->co_GroupName, &low, &high) < 0 ||
	artNo < low || artNo > high)
	ovdata = NULL;
    else
	ovdata = NNRetrieveHead(conn, &ovlen, &msgid, &timeRcvd, &grpIter, &endNo);
    if (ovdata != NULL) {
	
	/*
	 * COM_ARTICLEWVF requires that we verify that we have a valid article
	 * body prior to dumping a valid response code.  At this point we only
	 * have headers.  COM_ARTICLE allows us to dump the status & headers
	 * and then dump (article not available) as the body if we cannot 
	 * retrieve the article.
	 */

	if (conn->co_ArtMode != COM_ARTICLEWVF &&
	    conn->co_ArtMode != COM_BODYWVF
	) {
	    /*
	     * Dump status header
	     */

	    MBLogPrintf(conn, &conn->co_TMBuf, 
		"%03d %lld %s %s\r\n", 
		GoodRC(conn),
		artno_art(conn->co_ArtBeg, conn->co_ArtEnd, conn->co_ArtNo, conn->co_Numbering),
		msgid,
		GoodResId(conn)
	    );
	}

	/*
	 * Dump headers.  Do not dump them yet for COM_ARTICLEWVF.
	 */
	if (conn->co_ArtMode == COM_HEAD || conn->co_ArtMode == COM_ARTICLE) {
	    DumpOVHeaders(conn, ovdata, ovlen);
	}

	/*
	 * Blank line if both header & body (article)
	 */
	if (conn->co_ArtMode == COM_ARTICLE)
	    MBPrintf(&conn->co_TMBuf, "\r\n");

	/*
	 * Dump body (for COM_ARTICLEWVF, this also dumps the headers when
	 * we have verified that the body can be retrieved)
	 */

	if (conn->co_ArtMode == COM_ARTICLEWVF ||
	    conn->co_ArtMode == COM_BODYWVF
	) {
	    NNArticleRetrieveByMessageId(conn, msgid, NULL, 1, timeRcvd, grpIter, endNo);
	} else if (
	    conn->co_ArtMode == COM_ARTICLE || 
	    conn->co_ArtMode == COM_BODY
	) {
	    conn->co_ArtMode = COM_BODYNOSTAT;
	    NNArticleRetrieveByMessageId(conn, msgid, NULL, 1, timeRcvd, grpIter, endNo);
	} else {
	    if (conn->co_ArtMode != COM_STAT)
		MBPrintf(&conn->co_TMBuf, ".\r\n");
	    NNCommand(conn);
	}
    } else if (OverStoreFailed()) {
	conn->co_ArtNo = saveArtNo;
	MBLogPrintf(conn, &conn->co_TMBuf, OVERSTORE_ERROR);
	NNCommand(conn);
    } else if (current) {
	MBLogPrintf(conn, &conn->co_TMBuf, "420 Current article number is invalid\r\n");
	NNCommand(conn);
    } else {
	conn->co_ArtNo = saveArtNo;	/* only an article moves it (RFC 3977 6.2.1.2) */
	MBLogPrintf(conn, &conn->co_TMBuf, "423 No such article number in this group\r\n");
	NNCommand(conn);
    }
}

void 
NNExecuteOnRange(Connection *conn, const char *artid, int mode)
{
    printf("ExecuteOnRange not implemented yet\n");
}

int
GoodRC(Connection *conn)
{
    switch(conn->co_ArtMode) {
    case COM_STAT:
	return(223);
    case COM_HEAD:
	return(221);
    case COM_ARTICLE:
    case COM_ARTICLEWVF:
	conn->co_ClientTotalArticleCount++;
	conn->co_ClientGroupArticleCount++;
	return(220);
    case COM_BODY:
    case COM_BODYWVF:
	conn->co_ClientTotalArticleCount++;
	conn->co_ClientGroupArticleCount++;
	return(222);
    }
    return(0);
}

const char *
GoodResId(Connection *conn)
{
    switch(conn->co_ArtMode) {
    case COM_STAT:
	return("status");
    case COM_HEAD:
	return("head");
    case COM_ARTICLE:
    case COM_ARTICLEWVF:
	return("article");
    case COM_BODY:
    case COM_BODYWVF:
	return("body");
    }
    return("?");
}

void
DumpOVHeaders(Connection *conn, const char *ovdata, int ovlen)
{
    char *vserver;
    int vslen;

    if (conn->co_Auth.dr_VServerDef)
	vserver = conn->co_Auth.dr_VServerDef->vs_ClusterName;
    else
	vserver = "";
    vslen = strlen(vserver);

    while (ovlen) {
	int i;
	char ch;

	for (i = 0; i < ovlen && ovdata[i] != '\n'; ++i)
	    ;
	if (i == 1 && ovdata[0] == '\r' && ovdata[1] == '\n')
	    break;
	if (ovdata[0] == '.')
	    MBPrintf(&conn->co_TMBuf, ".");
	ch = tolower((unsigned char)ovdata[0]);
	if (*vserver && !conn->co_Auth.dr_VServerDef->vs_NoReadPath &&
		ch == 'p' && strncasecmp(ovdata, "Path:", 5) == 0) {
	    int b = 5;
	    char newpath[DNSHOSTLEN + 1];	/* the cluster name and its '!' */

	    snprintf(newpath, sizeof(newpath), "%s!", vserver);

	    while (b < i && (ovdata[b] == ' ' || ovdata[b] == '\t'))
		++b;

	    MBWrite(&conn->co_TMBuf, ovdata, b);
	    i -= b;
	    ovlen -= b;
	    ovdata += b;
	    if (strncmp(newpath, ovdata, vslen + 1) != 0)
		MBWrite(&conn->co_TMBuf, newpath, vslen + 1);
	} else if (*vserver && !conn->co_Auth.dr_VServerDef->vs_NoXrefHostUpdate &&
		ch == 'x' && strncasecmp(ovdata, "Xref:", 5) == 0) {
	    int b = 5;

	    while (b < i && (ovdata[b] == ' ' || ovdata[b] == '\t'))
		++b;

	    MBWrite(&conn->co_TMBuf, ovdata, b);
	    MBWrite(&conn->co_TMBuf, vserver, vslen);

	    while (b < i && (ovdata[b] != ' ' && ovdata[b] != '\t'))
		++b;

	    i -= b;
	    ovlen -= b;
	    ovdata += b;
	}
	MBWrite(&conn->co_TMBuf, ovdata, i);
	if (i == 0 || ovdata[i-1] != '\r')
	    MBWrite(&conn->co_TMBuf, "\r\n", 2);
	else
	    MBWrite(&conn->co_TMBuf, "\n", 1);
	if (i < ovlen)
	    ++i;
	ovlen -= i;
	ovdata += i;
    }
}

