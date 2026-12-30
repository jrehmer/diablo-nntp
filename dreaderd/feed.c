
/*
 * FEED.C
 *
 *	Feed-related NNTP commands.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"

Prototype void NNTPMode(Connection *conn, char **pptr);
Prototype void NNTPIHave(Connection *conn, char **pptr);
Prototype void NNTPCheck(Connection *conn, char **pptr);
Prototype void NNTPTakeThis(Connection *conn, char **pptr);
Prototype void NNDiscardArticleStart(Connection *conn, const char *reply);
Prototype void NNDiscardArticle(Connection *conn);
Prototype void NNTPPost(Connection *conn, char **pptr);
Prototype int ValidXRef(const char *buf, int len);
Prototype int NocemFeedEnd(Connection *conn, int accepted, const char *msgid);
Prototype void NocemFetchWait(Connection *conn);
Prototype void NocemFetchStart(Connection *conn);
Prototype void NocemFetchLine(Connection *conn, char *buf, int len);
Prototype void NocemFetchDone(Connection *conn, const char *msgid, const char *server, const char *ctl);
static void nocemHeaderLine(Connection *conn, const char *buf, int len);
static void nocemStart(Connection *conn);
static void nocemBodyLine(Connection *conn, const char *buf, int len);

/*
 * readernocemfetch: how long (seconds) the feed waits for the body of a
 * notice from the spool servers before it drops the notice and goes on
 */
#define NOCEM_FETCH_TIMEOUT	60

void NNAcceptArticleStart(Connection *conn, const char *msgid);
Prototype void NNAcceptArticle(Connection *conn);
Prototype int ArtMaxLine(int posted);
Prototype const char *ArtMaxLineName(int posted);

void DebugData(const char *h, const void *buf, int n);

/*
 * mode stream
 * mode reader
 * mode headfeed
 */

void 
NNTPMode(Connection *conn, char **pptr)
{
    char *mode = parseword(pptr, " \t");
    int ok = 0;

    if (mode) {
	if (strcasecmp(mode, "stream") == 0) {
	    /*
	     * CHECK and TAKETHIS exist only in transit mode (COF_SERVER), so
	     * streaming is only offered there (RFC 4644 2.3: 501 otherwise,
	     * and CAPABILITIES lists STREAMING only there).
	     */
	    if (conn->co_Flags & COF_SERVER) {
		conn->co_Flags |= COF_STREAM;
		MBLogPrintf(conn, &conn->co_TMBuf, "203 StreamOK.\r\n");
	    } else {
		MBLogPrintf(conn, &conn->co_TMBuf, "501 MODE STREAM not available in reader mode\r\n");
	    }
	    ok = 1;
	}
	if (strcasecmp(mode, "headfeed") == 0) {
	    if (conn->co_Flags & COF_SERVER) {
		conn->co_Flags |= COF_HEADFEED;
		MBLogPrintf(conn, &conn->co_TMBuf, "250 Mode Command OK.\r\n");
	    } else {
		MBLogPrintf(conn, &conn->co_TMBuf, "500 Mode Command Failed, no server access.\r\n");
	    }
	    ok = 1;
	}
	if (strcasecmp(mode, "reader") == 0) {
	    if (conn->co_Auth.dr_Flags & DF_FEEDONLY) {
		MBLogPrintf(conn, &conn->co_TMBuf, "500 Mode Command Failed, feed-only connection.\r\n");
		ok = 1;
	    } else {
		if (conn->co_Flags & COF_SERVER) {
		    /*
		     * Once out of server mode, you cant get back in and
		     * the reader-mode flags apply.
		     */
		    conn->co_Flags &= ~COF_SERVER;
		}
		NNWriteHello(conn);
		return;
	    }
	}
    }
    if (ok == 0)
	MBLogPrintf(conn, &conn->co_TMBuf, "500 Syntax error or bad command\r\n");
    NNCommand(conn);
}

/*
 *
 */

void 
NNTPIHave(Connection *conn, char **pptr)
{
    if (conn->co_Flags & COF_SERVER) {
	const char *origmsgid = "<>";
	const char *msgid = MsgId(parseword(pptr, ""), &origmsgid);

	if (strcmp(msgid, "<>") == 0) {
	    /* the id as sent, made fit for a reply line (ReplyEcho()) */
	    MBLogPrintf(conn, &conn->co_TMBuf, "435 %s Bad Message-ID\r\n",
							ReplyEcho(origmsgid));
	    NNCommand(conn);
	    return;
	}

	conn->co_Flags &= ~(COF_IHAVE|COF_POST|COF_POSTTOOBIG|COF_POSTXREF);
#ifdef SQLITE_READER_ENABLED
	if (DOpts.ReaderOverLive && !OvWriterAvailable()) {
	    MBLogPrintf(conn, &conn->co_TMBuf, "436 Overview unavailable\r\n");
	    NNCommand(conn);
	    return;
	}
#endif
	conn->co_Flags |= COF_IHAVE;
	MBLogPrintf(conn, &conn->co_TMBuf, "335\r\n");
	NNAcceptArticleStart(conn, msgid);
    } else {
	MBLogPrintf(conn, &conn->co_TMBuf, "480 Transfer permission denied\r\n");
	NNCommand(conn);
    }
}

void 
NNTPCheck(Connection *conn, char **pptr)
{
    const char *origmsgid = "<>";
    const char *msgid = MsgId(parseword(pptr, " \t"), &origmsgid);

    if (conn->co_Flags & COF_SERVER) {
	if (strcmp(msgid, "<>") == 0)
	    MBLogPrintf(conn, &conn->co_TMBuf, "438 %s\r\n", ReplyEcho(origmsgid));
#ifdef SQLITE_READER_ENABLED
	else if (DOpts.ReaderOverLive) {
	    if (OvWriterAvailable() && OvWriterCheck(conn, msgid))
		return;
	    MBLogPrintf(conn, &conn->co_TMBuf, "431 %s\r\n", msgid);
	}
#endif
	else
	    MBLogPrintf(conn, &conn->co_TMBuf, "238 %s\r\n", msgid);
    } else {
	MBLogPrintf(conn, &conn->co_TMBuf, "500 What?\r\n");
    }
    NNCommand(conn);
}

void 
NNTPTakeThis(Connection *conn, char **pptr)
{
    const char *origmsgid = "<>";
    const char *msgid = MsgId(parseword(pptr, ""), &origmsgid);

    conn->co_Flags &= ~(COF_IHAVE|COF_POST|COF_POSTTOOBIG|COF_POSTXREF);

    /*
     * The article follows the command without waiting for an answer (RFC
     * 4644 2.5.2): a refused TAKETHIS must read and drop it too, or its
     * lines would be taken for commands.  The command table lets TAKETHIS
     * through on a server (transit) connection only.
     */
    if (conn->co_Flags & COF_SERVER) {
	if (strcmp(msgid, "<>") == 0) {
	    /*
	     * 439 with the message-id as sent (its first word, bounded), if
	     * every byte of it is printable US-ASCII; else, or with none, "<>".
	     */
	    char reply[MAXMSGIDLEN + 8];
	    size_t n = strcspn(origmsgid, " \t\r\n");
	    size_t i;

	    if (n > MAXMSGIDLEN)
		n = MAXMSGIDLEN;
	    for (i = 0; i < n; ++i) {
		unsigned char c = (unsigned char)origmsgid[i];

		if (c < 0x21 || c > 0x7e)
		    break;
	    }
	    if (n == 0 || i < n) {
		origmsgid = "<>";
		n = 2;
	    }
	    snprintf(reply, sizeof(reply), "439 %.*s", (int)n, origmsgid);
	    NNDiscardArticleStart(conn, reply);
#ifdef SQLITE_READER_ENABLED
	} else if (DOpts.ReaderOverLive && !OvWriterAvailable()) {
	    /* Stop here. No following octet can be parsed as a command. */
	    MBLogPrintf(conn, &conn->co_TMBuf, "400 Overview unavailable\r\n");
	    NNTerminate(conn);
#endif
	} else
	    NNAcceptArticleStart(conn, msgid);
    } else {
	MBLogPrintf(conn, &conn->co_TMBuf, "500 What?\r\n");
	NNCommand(conn);
    }
}

void
NNTPPost(Connection *conn, char **pptr)
{
    char *rcode;
    char *rdesc;

    if (conn->co_Auth.dr_Flags & DF_POST) {
	conn->co_Flags &= ~(COF_IHAVE|COF_POST|COF_POSTTOOBIG|COF_POSTXREF);
	conn->co_Flags |= COF_POST;
	GenerateMessageID(conn);
#ifdef POST_FORCEMSGID
	rcode = "345";
	rdesc = "(forced)";
#else
	rcode = "340";
	rdesc = "(desired)";
#endif
	MBLogPrintf(conn, &conn->co_TMBuf, "340 %s %s %s\r\n",
					rcode, conn->co_IHaveMsgId, rdesc);
	NNAcceptArticleStart(conn, NULL);
    } else {
	PostLogRefused(conn, NULL, "440 Posting Not Allowed.");
	MBLogPrintf(conn, &conn->co_TMBuf, "440 Posting Not Allowed.\r\n");
	NNCommand(conn);
    }
}

void
NNAcceptArticleStart(Connection *conn, const char *msgid)
{
    if (msgid) {
	if (conn->co_IHaveMsgId)
	    zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
	conn->co_IHaveMsgId = zallocStr(&conn->co_MemPool, msgid);
    }
    conn->co_Flags |= COF_INHEADER;
    conn->co_Flags &= ~(COF_WASCONTROL|COF_DROPHEADER|COF_FEEDXREF);
    conn->co_Flags |= COF_MAYNOTCLOSE;
    conn->co_ByteCounter = 0.0;
    conn->co_BytesHeader = 0;
    conn->co_LinesHeader = -1;
    conn->co_BodyLines = 0;
    conn->co_PrevCrlf = 1;	/* the command line ended the line before */
    MBFree(&conn->co_ArtBuf);
    NocemFeedEnd(conn, 0, NULL);	/* a candidate left from a broken article */
    conn->co_NcmState = 0;
    NNAcceptArticle(conn);
}

/*
 * ArtMaxLine() - the longest line (newline included) taken in an article.
 *
 *	An article is passed on as it is, so a line can be as long as the
 *	largest article: readermaxartsize for a post (posted), and for an
 *	article from a feed or a spool server feedermaxartsize if that is
 *	larger, the limit of the feeder that has stored it.  Never below
 *	CLIENT_MAXLINE.  Without a limit, a connection that never ends its
 *	line would make the process grow without end.
 */
int
ArtMaxLine(int posted)
{
    int max = (DOpts.ReaderMaxArtSize > 0) ? DOpts.ReaderMaxArtSize : ARTLINE_ANYSIZE;

    if (!posted) {
	int f = (DOpts.FeederMaxArtSize > 0) ? DOpts.FeederMaxArtSize : ARTLINE_ANYSIZE;

	if (max < f)
	    max = f;
    }
    if (max < CLIENT_MAXLINE)
	max = CLIENT_MAXLINE;
    if (max > INT_MAX / 2)	/* the buffer sizes are ints */
	max = INT_MAX / 2;
    return(max);
}

/*
 * ArtMaxLineName() - what sets ArtMaxLine(), for a log line.
 */
const char *
ArtMaxLineName(int posted)
{
    int r = (DOpts.ReaderMaxArtSize > 0) ? DOpts.ReaderMaxArtSize : ARTLINE_ANYSIZE;
    int f = (DOpts.FeederMaxArtSize > 0) ? DOpts.FeederMaxArtSize : ARTLINE_ANYSIZE;

    if (ArtMaxLine(posted) == INT_MAX / 2)
	return("no longer line can be taken");
    if (r < CLIENT_MAXLINE && (posted || f < CLIENT_MAXLINE))
	return(posted ? "the minimum, a larger readermaxartsize in diablo.config raises it" :
	    "the minimum, a larger feedermaxartsize in diablo.config raises it");
    return((posted || r > f) ? "limit set by readermaxartsize in diablo.config" :
	"limit set by feedermaxartsize in diablo.config");
}

/*
 * artTooBig() - the article coming in will be refused.  Nothing of the rest
 *		 is kept, so its longer lines are dropped as they come.
 */
static void
artTooBig(Connection *conn)
{
    conn->co_Flags |= COF_POSTTOOBIG;
    conn->co_RMBuf.mh_MaxLine = CLIENT_MAXLINE;
}

void
NNAcceptArticle(Connection *conn)
{
    char *buf;
    int len = 0;
    int maxl = 1000;
    int bareLF;
    int thisCrlf;
    int prevCrlf;

    conn->co_Func = NNAcceptArticle;
    conn->co_State = "accart";

    /*
     * a line too long is dropped, not buffered, and the article refused
     * once it is complete, the connection stays open.
     */
    conn->co_RMBuf.mh_SkipLong = 1;
    if ((conn->co_Flags & COF_POSTTOOBIG) == 0)
	conn->co_RMBuf.mh_MaxLine = ArtMaxLine(conn->co_Flags & COF_POST);

    while (--maxl > 0 && (len = MBReadLine(&conn->co_RMBuf, &buf)) > 0) {
	if (conn->co_RMBuf.mh_LongLine) {
	    conn->co_RMBuf.mh_LongLine = 0;
	    /* the Message-ID of a post may still come: see the post log */
	    if (conn->co_Flags & COF_POSTTOOBIG)
		;
	    else if (conn->co_Flags & COF_POST)
		logit(LOG_NOTICE, "%s: post refused: a line longer than %d bytes (%s)",
		    conn->co_Auth.dr_Host, conn->co_RMBuf.mh_MaxLine, ArtMaxLineName(1));
	    else
		logit(LOG_NOTICE, "%s: article %s refused: a line longer than %d bytes (%s)",
		    conn->co_Auth.dr_Host,
		    conn->co_IHaveMsgId ? conn->co_IHaveMsgId : "-",
		    conn->co_RMBuf.mh_MaxLine, ArtMaxLineName(0));
	    artTooBig(conn);
	    /* its ending is known once the line is dropped: mh_LongCR */
	    conn->co_PrevCrlf = -1;
	    NocemFeedEnd(conn, 0, NULL);	/* a line is missing from the copy */
	    continue;
	}
	thisCrlf = (len >= 2 && buf[len-2] == '\r');
	prevCrlf = (conn->co_PrevCrlf < 0) ?
		    conn->co_RMBuf.mh_LongCR : conn->co_PrevCrlf;
	conn->co_PrevCrlf = thisCrlf;
	/*
	 * expected EOF, ".\r\n".  A POST also takes ".\n" because some
	 * idiotic newsreaders (like old versions of netscape) don't do the
	 * right thing.  A fed article (IHAVE, TAKETHIS) ends only on CRLF
	 * "." CRLF (RFC 3977 3.1.1): a "." the peer ended with a bare LF,
	 * or one after a bare LF, is data.
	 */
	if ((conn->co_Flags & COF_POST) ?
	    ((len == 3 && strcmp(buf, ".\r") == 0) ||
	     (len == 2 && strcmp(buf, ".") == 0)) :
	    (prevCrlf && len == 3 && strcmp(buf, ".\r") == 0)
	) {
	    if (conn->co_Flags & COF_HEADFEED)	/* can't use bytecounter */
		conn->co_ByteCounter = 0.0;

	    /*
	     * the next line is a command.  Set before the calls below: they
	     * can read it already, and the start of another article with it.
	     */
	    conn->co_Flags &= ~COF_MAYNOTCLOSE;
	    conn->co_RMBuf.mh_SkipLong = 0;
	    conn->co_RMBuf.mh_MaxLine = CLIENT_MAXLINE;

	    if (conn->co_Flags & COF_POST) {
		NNPostBuffer(conn);
	    } else {
		NNFeedOverview(conn);
	    }
	    return;
	}

	/*
	 * We normally unescape dots, but if this article reception is for
	 * a POST command we leave them intact so we do not have to 
	 * re-escape them when the article buffer is passed on.
	 */

	if ((conn->co_Flags & COF_POST) == 0) {
	    if (prevCrlf && len > 0 && buf[0] == '.') {
		++buf;
		--len;
	    }
	}

	/*
	 * end of headers ?
	 * control message ?
	 */

	bareLF = ((conn->co_Flags & COF_POST) &&
		    (len == 1 || buf[len-2] != '\r'));

	if ((conn->co_Flags & COF_INHEADER) == 0) {
	    ++conn->co_BodyLines;
	    if (conn->co_NcmFo != NULL)
		nocemBodyLine(conn, buf, len);
	}

	if (conn->co_Flags & COF_INHEADER) {
	    char ch = tolower((unsigned char)*buf);
	    if (DOpts.ReaderNocem && (conn->co_Flags & COF_POST) == 0)
		nocemHeaderLine(conn, buf, len);
	    /*
	     * A header line dropped below (Bytes:, an Xref: not kept) sets
	     * COF_DROPHEADER, and its continuation lines (those that start
	     * with a space or TAB, RFC 5322 2.2.3) are dropped too: kept,
	     * they would be read as a part of the header before it (after
	     * Newsgroups:, as more groups).  The next line that does not
	     * start so, a new header or the blank line, ends the drop.
	     */
	    if (ch != ' ' && ch != '\t')
		conn->co_Flags &= ~COF_DROPHEADER;
	    if (conn->co_Flags & COF_DROPHEADER) {
		len = 0;
	    } else if (strcmp(buf, "\r") == 0 || len == 1) {	/* CRLF or LF only */
		conn->co_Flags &= ~COF_INHEADER;
		if (DOpts.ReaderNocem && (conn->co_Flags & COF_POST) == 0 &&
		    (conn->co_NcmState & (NCMS_GROUP|NCMS_SUBJ|NCMS_REFS)) ==
		    (NCMS_GROUP|NCMS_SUBJ))
		    nocemStart(conn);
	    } else if (ch == 'b' && strncasecmp(buf, "Bytes:", 6) == 0) {
		/*
		 * save received Bytes: header (for header-only feed), but
		 * do not write the header out.  dnewslink -H sends
		 * "Bytes: <size> <lines>": the body line count for the
		 * overview's :lines; an older one sends the size alone.
		 */
		char *e;
		long l;

		conn->co_BytesHeader = strtol(buf + 6, &e, 10);
		while (*e == ' ' || *e == '\t')
		    ++e;
		if (*e >= '0' && *e <= '9' &&
		    (l = strtol(e, NULL, 10)) >= 0 && l < 0x7FFFFFFF)
		    conn->co_LinesHeader = (int)l;
		len = 0;
		conn->co_Flags |= COF_DROPHEADER;
	    } else if (ch == 'c' && strncasecmp(buf, "Control:", 8) == 0) {
		conn->co_Flags |= COF_WASCONTROL;
	    } else if (ch == 'x' && strncasecmp(buf, "Xref:", 5) == 0) {
		/*
		 * strip XRef: unless it's one we want.  A post must not
		 * have one at all (RFC 5537 3.5): NNPostBuffer refuses it.
		 */
		if (conn->co_Flags & COF_POST) {
		    conn->co_Flags |= COF_POSTXREF|COF_DROPHEADER;
		    len = 0;
		} else {
		    int form = ValidXRef(buf, len);

		    /*
		     * A field older readers would have dropped must not
		     * displace an earlier Xref.  Drop continuations too.
		     */
		    if (form < 0 || (form > 0 && (conn->co_Flags & COF_FEEDXREF))) {
			conn->co_Flags |= COF_DROPHEADER;
			len = 0;
		    } else {
			conn->co_Flags |= COF_FEEDXREF;
		    }
		}
	    }
	}

	/*
	 * buffer the article, but don't bother buffering the article body
	 * for a fed article.  BUT, if it's a Control: message, we need the
	 * whole body so we can pgp-verify it
	 */

	conn->co_Auth.dr_PostBytes += len;
	conn->co_ByteCounter += len;

	if (conn->co_Flags & COF_POSTTOOBIG)
	    ;

	else if ((conn->co_Flags & COF_INHEADER) || (conn->co_Flags & (COF_POST|COF_WASCONTROL))) {
	    /* with this line: a line alone can be as long as an article */
	    if (DOpts.ReaderMaxArtSize > 0 && len > 0 &&
		len + bareLF > DOpts.ReaderMaxArtSize - conn->co_ArtBuf.mh_Bytes) {
		artTooBig(conn);
		len = 0;
	    } else if (len > 0 && bareLF) {
		/*
		 * a posted line ended by LF alone is stored with CR LF: the
		 * checks on the posted article see each header line on its
		 * own, and the post server gets every line, the last body
		 * line too, ended by CR LF, so the "." line after it ends
		 * the article there (a server that ends an article only on
		 * CRLF "." CRLF, as diablo does, waits for more otherwise)
		 */
		MBWrite(&conn->co_ArtBuf, buf, len - 1);
		buf = "\r\n";
		len = 2;
	    } else if (len > 0) {
		buf[len-1] = '\n';
	    }
	    MBWrite(&conn->co_ArtBuf, buf, len);
	}
    }
    if (maxl > 0) {
	/*
	 * MBReadLine() ended the loop: -1 at the end of the input, 0 when
	 * no whole line is there yet (it put the descriptor in RFds again)
	 */
	if (len < 0)
	    NNTerminate(conn);
    } else {
	/*
	 * more lines were pending, wake us up immediately, after we've
	 * processed some other people.  Told by the line limit, not by
	 * len: a header line dropped above leaves len 0, and when it is
	 * the last line of the pass, MBReadLine() is not called again.  It
	 * took the descriptor out of RFds, so without the bit in WFds the
	 * connection would wait for the pass over all descriptors: about
	 * every 30 seconds in a reader process, and in a feed-only process
	 * only with readernocem and readernocemfetch on (else never).
	 */
	FD_SET(conn->co_Desc->d_Fd, &WFds);
    }
}

/*
 * NNDiscardArticleStart() and its state NNDiscardArticle() - read the article
 * that follows a refused TAKETHIS up to its terminating dot and throw it
 * away, then answer reply (500 if none is kept).  The peer
 * sends the article without waiting for an answer (RFC 4644 2.5.2): if it
 * were not read here, its lines would be taken for commands.  The answer is
 * kept with the connection (a reader process serves many at once).  The
 * article ends as an accepted one does (NNAcceptArticle()): only on CRLF
 * "." CRLF, a "." after a bare LF or ended by one is data.
 */

void
NNDiscardArticle(Connection *conn)
{
    char *buf;
    int len = 0;
    int maxl = 1000;
    int prevCrlf;

    conn->co_Func = NNDiscardArticle;
    conn->co_State = "discard";
    conn->co_RMBuf.mh_SkipLong = 1;

    while (--maxl > 0 && (len = MBReadLine(&conn->co_RMBuf, &buf)) > 0) {
	if (conn->co_RMBuf.mh_LongLine) {
	    conn->co_RMBuf.mh_LongLine = 0;
	    conn->co_PrevCrlf = -1;	/* as in NNAcceptArticle() */
	    continue;
	}
	prevCrlf = (conn->co_PrevCrlf < 0) ?
		    conn->co_RMBuf.mh_LongCR : conn->co_PrevCrlf;
	conn->co_PrevCrlf = (len >= 2 && buf[len-2] == '\r');
	if (prevCrlf && len == 3 && strcmp(buf, ".\r") == 0) {
	    conn->co_Flags &= ~COF_MAYNOTCLOSE;
	    conn->co_RMBuf.mh_SkipLong = 0;
	    MBLogPrintf(conn, &conn->co_TMBuf, "%s\r\n",
		conn->co_DiscardReply ? conn->co_DiscardReply : "500 What?");
	    zfreeStr(&conn->co_MemPool, &conn->co_DiscardReply);
	    NNCommand(conn);
	    return;
	}
    }
    if (len <= 0) {
	if (len < 0)
	    NNTerminate(conn);
    } else {
	FD_SET(conn->co_Desc->d_Fd, &WFds);
    }
}

void
NNDiscardArticleStart(Connection *conn, const char *reply)
{
    char note[] = "dropping the article of a refused TAKETHIS";

    zfreeStr(&conn->co_MemPool, &conn->co_DiscardReply);
    conn->co_DiscardReply = zallocStr(&conn->co_MemPool, reply);
    conn->co_Flags |= COF_MAYNOTCLOSE;
    conn->co_PrevCrlf = 1;	/* the command line ended the line before */
    /* with the command log (readerdetaillog, logcmd): tests wait for this */
    LogCmd(conn, '-', note);
    NNDiscardArticle(conn);
}

/*
 * Return 0 for a host matched by older readers, 1 for a match that
 * needs a tab before or after the host or a fold just after it.
 * Return -1 if XRefSlaveHost is disabled, -2 for a mismatch.
 */

int
ValidXRef(const char *buf, int len)
{
    /*
     * strip XRef: unless it's one we want
     */
    int l;
    int lp;
    int tab = 0;
    const char *p;

    if (DOpts.ReaderXRefSlaveHost == NULL)
	return(-1);

    l = strlen(DOpts.ReaderXRefSlaveHost);
    p = buf + 5;
    lp = len - 5;

    while (lp > 0 && (*p == ' ' || *p == '\t')) {
	if (*p == '\t')
	    tab = 1;
	--lp;
	++p;
    }
    if (lp <= l || strncasecmp(DOpts.ReaderXRefSlaveHost, p, l) != 0)
	return(-2);
    /*
     * RFC 5536 3.2.14: the first location may be on a continuation
     * line.  MBReadLine counts the LF but replaces it with a NUL.
     * Accept CR only at the end of this line, never inside the host.
     * AssignArticleNo still needs a location in the complete field.
     */
    if (p[l] == ' ')
	return(tab);
    if (p[l] == '\t' || (lp - l == 2 && p[l] == '\r' && p[l+1] == 0))
	return(1);
    return(-2);
}


/*
 * readernocem (F-04): a fed article of a nocemgroups group whose (first)
 * Subject starts with "@@" and a word character and that has no
 * References is copied, as it comes in, into a temporary file of the
 * reader's NoCeM queue: the headers kept so far (CR LF line ends; the
 * feed drops Bytes: and an Xref: it does not keep), a blank line, and
 * every body line, its dot-stuffing undone.  The feed does not keep the
 * body of an article otherwise, and the copy does not count towards
 * readermaxartsize.  NocemFeedEnd() queues it (and starts dnocem) when the
 * article was accepted and its body had "@@BEGIN NCM HEADERS"; else, and
 * for a copy over NocemMaxArt() bytes (feedermaxartsize), it is dropped.
 * An accepted article dropped for want of that line is logged: a
 * header-only feed (MODE HEADFEED) never sends it (D-373).  With
 * readernocemfetch on, the body of such a notice is fetched from a spool
 * server (dserver.hosts) instead, as for a reader's ARTICLE, into the copy
 * (NocemFeedEnd(), then NocemFetchStart(), NocemFetchLine() and
 * NocemFetchDone() from the spool server's side).
 */

static int
nocemIsHeader(const char *buf, int len, const char *name)
{
    int l = strlen(name);

    return(len > l && strncasecmp(buf, name, l) == 0);
}

/* the groups in buf (a header line, len bytes with its end), nocemgroups? */
static void
nocemGroups(Connection *conn, const char *buf, int len)
{
    char tmp[1024];
    int l = len;

    /* a longer line is looked at in its first 1023 bytes */
    if (l > (int)sizeof(tmp) - 1)
	l = sizeof(tmp) - 1;
    memcpy(tmp, buf, l);
    tmp[l] = 0;
    if (NocemGroupsMatch(tmp))
	conn->co_NcmState |= NCMS_GROUP;
}

static void
nocemHeaderLine(Connection *conn, const char *buf, int len)
{
    if (buf[0] == ' ' || buf[0] == '\t') {
	if (conn->co_NcmState & NCMS_INNG)
	    nocemGroups(conn, buf, len - 1);
	return;
    }
    conn->co_NcmState &= ~NCMS_INNG;
    if (nocemIsHeader(buf, len, "Newsgroups:")) {
	conn->co_NcmState |= NCMS_INNG;
	nocemGroups(conn, buf + 11, len - 1 - 11);
    } else if (nocemIsHeader(buf, len, "Subject:")) {
	if ((conn->co_NcmState & NCMS_SUBJSEEN) == 0) {
	    char tmp[16];
	    int s = 8;
	    int l;

	    conn->co_NcmState |= NCMS_SUBJSEEN;
	    /* the blanks before the value, however many, then its start */
	    while (s < len - 1 && (buf[s] == ' ' || buf[s] == '\t'))
		++s;
	    l = len - 1 - s;
	    if (l > (int)sizeof(tmp) - 1)
		l = sizeof(tmp) - 1;
	    memcpy(tmp, buf + s, l);
	    tmp[l] = 0;
	    if (NocemSubjectOK(tmp))
		conn->co_NcmState |= NCMS_SUBJ;
	}
    } else if (nocemIsHeader(buf, len, "References:")) {
	conn->co_NcmState |= NCMS_REFS;
    }
}

static void
nocemDrop(Connection *conn, const char *why)
{
    if (conn->co_NcmFo != NULL) {
	if (why != NULL)
	    logit(LOG_NOTICE, "nocem: %s: %s", conn->co_NcmTmp, why);
	fclose(conn->co_NcmFo);
	conn->co_NcmFo = NULL;
	NocemQueueAbort(conn->co_NcmTmp);
    }
    free(conn->co_NcmTmp);
    conn->co_NcmTmp = NULL;
}

static void
nocemStart(Connection *conn)
{
    char tmp[PATH_MAX];
    MBuf *mb;
    int fd;

    nocemDrop(conn, NULL);
    if ((fd = NocemQueueOpen("reader", tmp, sizeof(tmp))) < 0)
	return;
    if ((conn->co_NcmFo = fdopen(fd, "w")) == NULL ||
	(conn->co_NcmTmp = strdup(tmp)) == NULL) {
	if (conn->co_NcmFo != NULL)
	    fclose(conn->co_NcmFo);
	else
	    close(fd);
	conn->co_NcmFo = NULL;
	NocemQueueAbort(tmp);
	return;
    }
    conn->co_NcmBytes = 0;
    for (mb = conn->co_ArtBuf.mh_MBuf; mb != NULL; mb = mb->mb_Next) {
	fwrite(mb->mb_Buf + mb->mb_Index, 1, mb->mb_Size - mb->mb_Index, conn->co_NcmFo);
	conn->co_NcmBytes += mb->mb_Size - mb->mb_Index;
    }
    conn->co_NcmHead = conn->co_NcmBytes;
    fputs("\r\n", conn->co_NcmFo);
}

/* buf: a body line, len bytes with its end (the last byte is not data) */
static void
nocemBodyLine(Connection *conn, const char *buf, int len)
{
    static const char m[] = "@@BEGIN NCM HEADERS";
    const char *p = buf;

    if (len <= 0)
	return;
    if (conn->co_NcmBytes + len > NocemMaxArt()) {
	char why[128];

	snprintf(why, sizeof(why), "notice dropped: more than %ld bytes (%s)",
	    NocemMaxArt(), NocemMaxArtName());
	nocemDrop(conn, why);
	return;
    }
    if (len - 1 >= 2 && p[0] == '-' && p[1] == ' ')
	p += 2;
    if (buf + len - 1 - p >= (int)sizeof(m) - 1 && memcmp(p, m, sizeof(m) - 1) == 0)
	conn->co_NcmState |= NCMS_MARK;
    fwrite(buf, 1, len - 1, conn->co_NcmFo);
    fputc('\n', conn->co_NcmFo);
    conn->co_NcmBytes += len;
}

/* the copy is complete: queue it (rename it into place, start dnocem) */
static void
nocemQueue(Connection *conn)
{
    int bad = (fflush(conn->co_NcmFo) != 0 || ferror(conn->co_NcmFo));
    int err = errno;

    /* a failed fclose (EIO, a deferred NFS write error) loses the copy too */
    if (fclose(conn->co_NcmFo) != 0 && !bad) {
	bad = 1;
	err = errno;
    }
    conn->co_NcmFo = NULL;
    if (bad) {
	logit(LOG_ERR, "nocem: cannot write %s: %s", conn->co_NcmTmp, strerror(err));
	NocemQueueAbort(conn->co_NcmTmp);
    } else {
	(void)NocemQueueCommit("reader", conn->co_NcmTmp);
    }
    free(conn->co_NcmTmp);
    conn->co_NcmTmp = NULL;
}

/*
 * nocemFetch() - readernocemfetch: ask the spool servers for the article
 * id (a notice a header-only feed took) as a reader's ARTICLE does
 * (NNServerRequest()), with the connection in COM_NOCEMFETCH: the spool
 * side writes nothing to the peer, only the body lines into the copy, and
 * calls NocemFetchDone() at the end.  The answer to the article (235/239)
 * is sent first; the connection reads no command until then.  Returns 1
 * if the fetch was started (or done), 0 if the notice was dropped.
 */
static int
nocemFetch(Connection *conn, const char *id)
{
    char why[MAXMSGIDLEN + 128];

    if (strcmp(id, "<>") == 0) {
	nocemDrop(conn, "notice dropped: header-only feed, and no Message-ID to fetch its body by");
	return(0);
    }
    if (NReadServers == 0) {
	snprintf(why, sizeof(why), "notice %s dropped: header-only feed, and no spool server (dserver.hosts) to fetch its body from", id);
	nocemDrop(conn, why);
	return(0);
    }
    conn->co_NcmFetchTime = time(NULL);
    conn->co_ArtMode = COM_NOCEMFETCH;
    conn->co_RequestFlags = 0;		/* no reader's groups check (D-195) */
    MBFlush(conn, &conn->co_TMBuf);
    NNServerRequest(conn, NULL, id, 0, SREQ_RETRIEVE, 0, 0, 0);
    if (conn->co_SReq != NULL)
	NocemFetchWait(conn);
    return(1);
}

/*
 * NocemFetchWait() - the feed connection while the body of a notice is
 * fetched: it reads no command.  Called again for output, and in the pass
 * over all descriptors (every 30 seconds or so): after NOCEM_FETCH_TIMEOUT
 * seconds the request is let go as NNTerminate() lets go that of a client
 * that has gone, the notice is dropped, and the feed goes on.  A request
 * still queued behind another one is sent later and its answer thrown
 * away.  A spool server that has the request out (no answer yet, or one
 * cut short) is closed, as the T timeout of dserver.hosts would close
 * it: T is off by default, and every later fetch would wait behind it.
 */
void
NocemFetchWait(Connection *conn)
{
    ServReq *sreq = conn->co_SReq;

    conn->co_Func = NocemFetchWait;
    conn->co_State = "ncmfetch";
    FD_CLR(conn->co_Desc->d_Fd, &RFds);
    if (sreq != NULL && time(NULL) - conn->co_NcmFetchTime >= NOCEM_FETCH_TIMEOUT) {
	Connection *sconn = sreq->sr_SConn;
	char why[MAXMSGIDLEN + 128];

	snprintf(why, sizeof(why), "notice %s dropped: no spool server sent its body within %d seconds",
	    sreq->sr_MsgId, NOCEM_FETCH_TIMEOUT);
	/*
	 * sconn has the request out: it is closed in its own turn of the
	 * main loop (NNServerTerminate() as its next function, woken
	 * through WFds), as the T timeout closes a server, and the main
	 * loop removes it in that turn.  Closed from here, it would stay
	 * in the list until its turn, and a dserver.hosts pass in between
	 * would find it there and open no new connection.
	 * NNServerTerminate() frees the request (it has no client now)
	 * and moves the requests queued after it; the late answer is
	 * never read.
	 */
	if (sconn != NULL && sconn->co_SReq == sreq && (sconn->co_Flags & COF_INPROGRESS)) {
	    logit(LOG_ERR, "nocem: spool server %s did not answer request %s within %d seconds, closing it",
		sconn->co_Desc->d_Id, sreq->sr_MsgId, NOCEM_FETCH_TIMEOUT);
	    sconn->co_Func = NNServerTerminate;
	    FD_SET(sconn->co_Desc->d_Fd, &WFds);
	}
	sreq->sr_CConn = NULL;
	conn->co_SReq = NULL;
	conn->co_ArtMode = COM_ARTICLE;
	nocemDrop(conn, why);
	NNCommand(conn);
    }
}

/*
 * NocemFetchStart() - a spool server answered 220: the copy goes back to
 * the notice's header and the blank line after it (a body sent again by
 * the next server, after one went away in the middle, is not added twice;
 * body lines of the header-only feed, if any, go too).
 */
void
NocemFetchStart(Connection *conn)
{
    long end = conn->co_NcmHead + 2;

    if (conn->co_NcmFo == NULL)
	return;
    conn->co_NcmState &= ~(NCMS_MARK|NCMS_FETCHED);
    conn->co_NcmBytes = conn->co_NcmHead;
    if (fflush(conn->co_NcmFo) != 0 || ftruncate(fileno(conn->co_NcmFo), (off_t)end) < 0 ||
	fseek(conn->co_NcmFo, end, SEEK_SET) < 0) {
	char why[256];

	snprintf(why, sizeof(why), "notice dropped: cannot rewrite the copy for the fetched body: %s",
	    strerror(errno));
	nocemDrop(conn, why);
    }
}

/*
 * NocemFetchLine() - a body line from the spool server (buf, len bytes
 * with its end, as NNSpoolResponse3() has it): its dot-stuffing undone, it
 * goes into the copy as a fed body line does, with the same size limit.
 */
void
NocemFetchLine(Connection *conn, char *buf, int len)
{
    if (conn->co_NcmFo == NULL)
	return;
    if (len > 1 && buf[0] == '.') {
	++buf;
	--len;
    }
    nocemBodyLine(conn, buf, len);
}

/*
 * NocemFetchDone() - the fetch of the body of notice msgid is over
 * (NNFinishSReq(); server names the spool server that answered last, ctl
 * is the reply a reader would have got when no body came): queue the copy
 * if the whole body came and has the marker line, else drop it and log
 * why.  The caller then reads the feed's next command.
 */
void
NocemFetchDone(Connection *conn, const char *msgid, const char *server, const char *ctl)
{
    char why[MAXMSGIDLEN + 256];

    conn->co_ArtMode = COM_ARTICLE;
    if (conn->co_NcmFo == NULL) {
	/* dropped while the body came (too large), and logged */
	nocemDrop(conn, NULL);
	return;
    }
    if ((conn->co_NcmState & NCMS_FETCHED) == 0) {
	snprintf(why, sizeof(why), "notice %s dropped: its body was not fetched (%s: %.*s)",
	    msgid, server, ctl ? (int)strcspn(ctl, "\r\n") : 0, ctl ? ctl : "");
    } else if ((conn->co_NcmState & NCMS_MARK) == 0) {
	snprintf(why, sizeof(why), "notice %s dropped: no @@BEGIN NCM HEADERS line in the body fetched from %s",
	    msgid, server);
    } else {
	logit(LOG_INFO, "nocem: notice %s: body fetched from %s", msgid, server);
	nocemQueue(conn);
	return;
    }
    nocemDrop(conn, why);
}

/*
 * NocemFeedEnd() - the fed article is done: queue its copy if it was
 * accepted and is a notice, else drop it (also when the connection goes).
 * msgid is the article's Message-ID (NULL when it was not accepted), for
 * the log line of a notice taken without its "@@BEGIN NCM HEADERS" line,
 * and for the fetch of its body: with readernocemfetch on, a notice from a
 * header-only feed gets its body from a spool server first.  Returns 1
 * while that fetch runs: the caller does not read the next command then,
 * NocemFetchDone() (or NocemFetchWait()) does.
 */
int
NocemFeedEnd(Connection *conn, int accepted, const char *msgid)
{
    if (conn->co_NcmFo == NULL) {
	free(conn->co_NcmTmp);
	conn->co_NcmTmp = NULL;
	return(0);
    }
    if (accepted && (conn->co_NcmState & NCMS_MARK)) {
	nocemQueue(conn);
	return(0);
    }
    if (accepted && (conn->co_Flags & COF_HEADFEED) && DOpts.ReaderNocemFetch)
	return(nocemFetch(conn, MsgId(msgid, NULL)));
    if (accepted) {
	/*
	 * a candidate the feed took, but no body line was the marker: once
	 * per article.  On a header-only feed there is no body at all.
	 */
	char why[MAXMSGIDLEN + 128];

	snprintf(why, sizeof(why), "notice %s dropped: no @@BEGIN NCM HEADERS line%s",
	    MsgId(msgid, NULL),
	    (conn->co_Flags & COF_HEADFEED) ? " (header-only feed)" : "");
	nocemDrop(conn, why);
	return(0);
    }
    nocemDrop(conn, NULL);
    return(0);
}
