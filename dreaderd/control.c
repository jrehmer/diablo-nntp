
/*
 * CONTROL.C
 *
 * Control: cancel <message-id>
 *
 * Control: newgroup groupname [y/m[oderated]
 *	For your newsgroups file:
 *	groupname		comment
 *
 *	Group submission address: moderator-email
 *
 * Control: rmgroup groupname
 *
 * Control: checkgroups
 *	(message body contains)
 *	groupname		comment
 *	(missing groups are deleted?)
 *
 * Approved: 	(is a required header)
 * X-PGP-Sig: 	(is a required header for pgp-authentication)
 * X-DGPSig:	(is a required header for dgp-authentication)
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"
#include "overstore.h"

#define MAXCMDARGS	8

Prototype void ExecuteControl(Connection *conn, const char *ctl, const char *art, int artLen);
Prototype void FreeControl(Connection *conn);
Prototype void ExecuteSupersedes(Connection *conn, const char *supers, const char *msgid, const char *art, int artLen);

Control *ParseControl(Connection *conn, const char *cmd, const char *from, const char *addr, const char *newsgroup);
void SendMail(FILE *logf, long lpos, char *hostname, const char *cmd, const char *arg);
const char *PerformControl(Connection *conn, Control *ctl, const char **cmd, const char *art, const char *body, int bodyLen, char *groups, const char *from);
const char *CtlCancel(Connection *conn, Control *ctl, const char **cmd, const char *art, const char *body, int bodyLen, char *groups);
const char *CtlNewGroup(Connection *conn, Control *ctl, const char **cmd, const char *body, int bodyLen);
const char *CtlRmGroup(Connection *conn, Control *ctl, const char **cmd, const char *body, int bodyLen);
const char *CgRun(Connection *conn, Control *ctl, const char *art, int artLen, const char *body, int bodyLen, const char *sender, const char *from, int hasPGP, const char *pgpUnlisted, int hasDGP, const char *ctlMsg);
int CtlFromMatches(const char *pat, const char *from, const char *addr, const char *action);
static char *CgSenderAddr(const char *hdr);
static int CgSenderMatches(const char *pat, const char *addr);
static void CtlLogArticle(FILE *fo, const char *art, int artLen);
static const char *CtlDateBad(const char *art, int artLen, char *date, int dateSize);
#if DIABLO_PGP_SUPPORT
static int SigListNames(const char *sig, int sigLen, const char *name);
#endif
const char *locateXTrace(const char *art, int headLen, int *pxtLen);

static const char *SupersedeBy;	/* see below, before cancelWhat() */

void
ExecuteControl(Connection *conn, const char *ctlMsg, const char *art, int artLen)
{
    const char *body;
    const char *newsgroup = NULL;
    char *from = NULL;
    char *sender = NULL;
    const char *addrHdr;	/* Sender: or From:, for dcontrol.ctl */
    char *addr;			/* the sender's address in it */
    char *groups = NULL;
    char *cmdBuf;
    const char *cmd[MAXCMDARGS];
    int nargs = 0;
    int cmdBufLen;
#if DIABLO_PGP_SUPPORT
    int hasXPGPSig = 0;		/* PGP signature	*/
    const char *pgpSig = NULL;	/* the X-PGP-Sig value, after the colon */
    int pgpSigLen = 0;
#endif
#if DIABLO_DGP_SUPPORT    
    int hasXDGPSig = 0;
#endif
    const char *badCmd = NULL;
    Control *ctl = NULL;
    int dupHeaders = 0;
    int notHeader = 0;		/* a signed message with a line that is no header */
    const char *pgpUnlisted = NULL; /* a header acted on is not in the signed list */

    /*
     * control command and arguments
     */

    cmdBufLen = strlen(ctlMsg) + 1;
    cmdBuf = zalloc(&conn->co_MemPool, cmdBufLen);
    strcpy(cmdBuf, ctlMsg);

    {
	char *ptr = cmdBuf;

	while (nargs < MAXCMDARGS && (cmd[nargs] = parseword(&ptr, " \t")) != NULL)
	    ++nargs;
	while (nargs < MAXCMDARGS)
	    cmd[nargs++] = NULL;
    }

    if (cmd[0] == NULL) {
	if (DebugOpt)
	    printf("NULL control\n");
	zfree(&conn->co_MemPool, cmdBuf, cmdBufLen);
	return;
    }

    /*
     * PGP authenticate
     */

    if (DebugOpt)
	printf("Control Message received: %s %s\n", cmd[0], cmd[1]);

    /*
     * Scan headers for lines we need to locate the correct control.ctl line.
     *
     * Note that the Control: header stored in cmd[] may have been synthesized
     * (see ExecuteSupersedes), and thus not match the Control: header in the
     * article, or there may not even *be* a Control: header in the article.
     */

    {
	const char *line;
	int l = 0;
	int nControl = 0;
	int nFrom = 0;
	int nSender = 0;
	int nNewsgroups = 0;
	int nPGPSig = 0;
	int nNotHeader = 0;

	for (line = art; line < art + artLen; line += l + 1) {
	    for (l = line - art; l < artLen; ++l) {
		if (art[l] == '\n') {
		    /*
		     * A fed article has CR LF line ends: "\r\n" is the empty
		     * line too, and a body line after it that starts with a
		     * space or tab is not a continuation of a header.
		     */
		    if (l + 1 >= artLen ||		/* end of article */
			l == line - art ||		/* blank line	  */
			(l == line - art + 1 && *line == '\r') || /* CRLF blank line */
			(art[l+1] != ' ' && art[l+1] != '\t') /* !header ext */
		    ) {
			break;
		    }
		}
	    }
	    l -= line - art;

	    if (l > 0 && !(l == 1 && line[0] == '\r')) {
		/*
		 * A header field starts with its name, printable characters
		 * but the colon, then the colon (RFC 5322 2.2; white space
		 * before the colon is the obsolete syntax of 4.5.8, allowed).
		 */
		int k = 0;

		while (k < l && line[k] > ' ' && line[k] < 127 && line[k] != ':')
		    ++k;
		if (k > 0) {
		    while (k < l && (line[k] == ' ' || line[k] == '\t'))
			++k;
		}
		if (k == 0 || k >= l || line[k] != ':')
		    ++nNotHeader;
	    }

	    if (l == 0 || (l == 1 && line[0] == '\r')) {
		/* out of headers */
		break;
	    } else if (strncasecmp(line, "Control:", 8) == 0) {
		++nControl;
	    } else if (strncasecmp(line, "From:", 5) == 0) {
		++nFrom;
		zfreeStr(&conn->co_MemPool, &from);
		from = zallocStrTrim2(&conn->co_MemPool, 0, line + 5, l - 5);
	    } else if (strncasecmp(line, "Sender:", 7) == 0) {
		++nSender;
		zfreeStr(&conn->co_MemPool, &sender);
		sender = zallocStrTrim2(&conn->co_MemPool, 0, line + 7, l - 7);
	    } else if (strncasecmp(line, "Newsgroups:", 11) == 0) {
		++nNewsgroups;
		zfreeStr(&conn->co_MemPool, &groups);
		groups = zallocStrTrim2(&conn->co_MemPool, ',', line + 11, l - 11);
#if DIABLO_PGP_SUPPORT
	    } else if (strncasecmp(line, "X-PGP-Sig:", 10) == 0) {
		++nPGPSig;
		hasXPGPSig = 1;
		pgpSig = line + 10;
		pgpSigLen = l - 10;
#endif
#if DIABLO_DGP_SUPPORT    
	    } else if (strncasecmp(line, "X-DGPSig:", 9) == 0) {
		hasXDGPSig = 1;
#endif

	    }

	}
	body = line;

	/*
	 * A control message with any of these twice is never executed: the
	 * article's Control: that is acted on, and the From:, Sender: and
	 * Newsgroups: matched against dcontrol.ctl, are the last ones, while a
	 * signature covers the first.
	 */
	if (nControl > 1 || nFrom > 1 || nSender > 1 || nNewsgroups > 1 || nPGPSig > 1)
	    dupHeaders = 1;

	/*
	 * Nor is a signed one whose headers, as split here (up to the first
	 * empty line), have a line that is not a header field: that is what
	 * body lines look like when the empty line after the headers is
	 * missing.  pgpverify must split the article where this does, or it
	 * verifies another body than the one acted on.
	 */
	if (nNotHeader > 0 && nPGPSig > 0)
	    notHeader = 1;
    }

#if DIABLO_PGP_SUPPORT
    /*
     * A good signature covers the body and only the headers that the list
     * in its X-PGP-Sig header names: any other header may have been added or
     * changed after signing.  So a verify- line takes the signature only
     * when the list names each header acted on here: the Control: header,
     * or, when the article supersedes another (ExecuteSupersedes()), its
     * Supersedes: header; the From: header, which picks the dcontrol.ctl
     * line; and for a checkgroups the Sender: header, which is used in
     * place of From: when it is not empty.  The signed control messages of
     * the hierarchies name Subject, Control, Message-ID, Date, From and
     * Sender.
     */
    if (hasXPGPSig) {
	if (SupersedeBy != NULL && !SigListNames(pgpSig, pgpSigLen, "Supersedes"))
	    pgpUnlisted = "pgp signature does not cover the Supersedes: header\n";
	else if (SupersedeBy == NULL && !SigListNames(pgpSig, pgpSigLen, "Control"))
	    pgpUnlisted = "pgp signature does not cover the Control: header\n";
	else if (!SigListNames(pgpSig, pgpSigLen, "From"))
	    pgpUnlisted = "pgp signature does not cover the From: header\n";
	else if (strcasecmp(cmd[0], "checkgroups") == 0 && sender && sender[0] &&
	    !SigListNames(pgpSig, pgpSigLen, "Sender"))
	    pgpUnlisted = "pgp signature does not cover the Sender: header\n";
    }
#endif

    /*
     * newsgroup - newgroup and rmgroup only
     * messageid - cancel only
     */

    if (strcasecmp(cmd[0], "newgroup") == 0) {
	if (cmd[1] == NULL)
	    badCmd = "no argument to newgroup\n";
	else
	    newsgroup = cmd[1];
    } else if (strcasecmp(cmd[0], "rmgroup") == 0) {
	if (cmd[1] == NULL)
	    badCmd = "no argument to rmgroup\n";
	else
	    newsgroup = cmd[1];
    } else if (strcasecmp(cmd[0], "cancel") == 0) {
	if (cmd[1] == NULL) {
	    badCmd = "no argument to cancel\n";
	} else {
	    cmd[1] = MsgId(cmd[1], NULL);
	    if (strcmp(cmd[1], "<>") == 0)
		badCmd = "bad message-id in cancel\n";
	}
    } else if (strcasecmp(cmd[0], "checkgroups") == 0) {
	;
    }
    if (badCmd == NULL && notHeader) {
	badCmd = "signed control message with a line in its headers that is not a header field\n";
	logit(LOG_NOTICE, "control %s %s refused: signed, and a line in its headers is not "
	    "a header field (empty line after the headers missing?)", cmd[0], cmd[1] ? cmd[1] : "");
    }
    if (badCmd == NULL && dupHeaders) {
	badCmd = "duplicate Control:, From:, Sender:, Newsgroups: or X-PGP-Sig: header\n";
	logit(LOG_NOTICE, "control %s %s refused: duplicate Control:, From:, "
	    "Sender:, Newsgroups: or X-PGP-Sig: header", cmd[0], cmd[1] ? cmd[1] : "");
    }

    /*
     * Locate match in dcontrol.ctl.  The <from> patterns are compared with the
     * address of Sender:, or of From: without a Sender: or with an empty one.
     * A Sender: that the signature of a signed message does not cover may have
     * been added after signing: it picks no line, From: does (a checkgroups with
     * one is not verified, see above).
     */

    addrHdr = (sender && sender[0]) ? sender : from;
#if DIABLO_PGP_SUPPORT
    if (hasXPGPSig && strcasecmp(cmd[0], "checkgroups") != 0 &&
	!SigListNames(pgpSig, pgpSigLen, "Sender"))
	addrHdr = from;
#endif
    addr = CgSenderAddr(addrHdr);
    if (badCmd == NULL && addr == NULL)
	badCmd = "out of memory\n";

    if (badCmd == NULL && 
	(ctl = ParseControl(conn, cmd[0], from, addr, newsgroup)) != NULL
    ) {
	/*
	 * log control message content
	 */

	if (ctl->ct_LogFo)
	    CtlLogArticle(ctl->ct_LogFo, art, artLen);

	/*
	 * With readercontrolagecheck a message that a line of dcontrol.ctl
	 * would act on is not acted on when its Date is outside
	 * feedermaxacceptage (D-396).  The replacement of an article through
	 * Supersedes: is not checked; a Control: header beside it is.
	 */
	if (DOpts.ReaderControlAgeCheck && SupersedeBy == NULL &&
	    ((ctl->ct_Flags & CTF_EXECUTE) || strcasecmp(cmd[0], "checkgroups") == 0)
	) {
	    char date[64];		/* the size of dateBuf in LoadArticle() */

	    if ((badCmd = CtlDateBad(art, artLen, date, sizeof(date))) != NULL) {
		logit(LOG_NOTICE, "control %s %s refused: %s: %s", cmd[0],
		    cmd[1] ? cmd[1] : "", badCmd, date);
		if (strcasecmp(cmd[0], "checkgroups") == 0) {
		    ctl->ct_Flags &= ~CTF_MAIL;	/* CgRun() decides on mail */
		    if (ctl->ct_LogFo)
			fprintf(ctl->ct_LogFo, ">> unable to execute control (%s)\n", badCmd);
		}
	    }
	}

	/*
	 * options
	 */

	/****************************************************************
	 *		GLUE FOR PGP/DGP VERIFICATION			*
	 ****************************************************************
	 *
	 */

	if (strcasecmp(cmd[0], "checkgroups") == 0) {
	    /*
	     * Every checkgroups line that matches the sender is used, as in
	     * INN's controlchan, each with its own verification.
	     */
	    int hasPGP = 0;
	    int hasDGP = 0;

#if DIABLO_PGP_SUPPORT
	    hasPGP = hasXPGPSig;
#endif
#if DIABLO_DGP_SUPPORT
	    hasDGP = hasXDGPSig;
#endif
	    if (badCmd == NULL)
		badCmd = CgRun(conn, ctl, art, artLen, body, artLen - (body - art), (sender && sender[0]) ? sender : from, from, hasPGP, pgpUnlisted, hasDGP, ctlMsg);
	} else if (ctl->ct_Flags & CTFF_VERIFY) {
	    /*
	     * On success, verification routine will clear other CTFF_VERIFY
	     * flags.
	     */

	    if (badCmd == NULL && (ctl->ct_Flags & CTF_DGPVERIFY)) {
#if DIABLO_DGP_SUPPORT
		if (hasXDGPSig)
		    badCmd = DGPVerify(ctl, art, artLen);
		else
		    badCmd = "dgp verification required, signature missing\n";
		if (badCmd == NULL && ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> dgp verification required, validated ok\n");
#else
		badCmd = "dgp verification required, not compiled in\n";
#endif
	    }
	    if (badCmd == NULL && (ctl->ct_Flags & CTF_PGPVERIFY)) {
#if DIABLO_PGP_SUPPORT
		if (hasXPGPSig && pgpUnlisted)
		    badCmd = pgpUnlisted;	/* as a bad signature */
		else if (hasXPGPSig)
		    badCmd = PGPVerify(ctl, art, artLen);
		else
		    badCmd = "pgp verification required, signature missing\n";
		if (badCmd == NULL && ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> pgp verification required, validated ok\n");
#else
		badCmd = "pgp verification required, not compiled in\n";
#endif
	    }
	} else {
	    if (ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> dgp/pgp verification not requested\n");
	}

	if (strcasecmp(cmd[0], "checkgroups") == 0) {
	    ;				/* done by CgRun() */
	} else if ((ctl->ct_Flags & CTF_EXECUTE)) {
	    if (ctl->ct_LogFo) {
		if (badCmd) {
		    fprintf(ctl->ct_LogFo, ">> unable to execute control (%s)\n", badCmd);
		} else {
		    fprintf(ctl->ct_LogFo, ">> executing control:\n");
		}
	    }
	    if (badCmd == NULL)
		badCmd = PerformControl(conn, ctl, cmd, art, body, artLen - (body - art), groups, from);
	} else {
	    if (ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> control message dropped\n");
	    
	}
    } else {
	if (badCmd == NULL)
	    badCmd = "Control %s not in dcontrol.ctl\n";
    }

    /*
     * Final logging
     */

    if (ctl && ctl->ct_LogFo) {
	if (badCmd) {
	    fprintf(ctl->ct_LogFo, ">>");
	    fprintf(ctl->ct_LogFo, "%s", (newsgroup ? newsgroup : "?"));
	    fprintf(ctl->ct_LogFo, ">> processing failed\n");
	} else {
	    fprintf(ctl->ct_LogFo, ">> processing completed ok\n");
	}
    }

    /*
     * Mail (extract information from logfile or temporary file)
     */

    if (ctl && ctl->ct_LogFo) {
	if (ctl->ct_Flags & CTF_MAIL) {
	    fprintf(ctl->ct_LogFo, ">> mail requested\n");
	    fflush(ctl->ct_LogFo);
	    SendMail(ctl->ct_LogFo, ctl->ct_LogSeekPos,
		conn->co_Auth.dr_VServerDef->vs_HostName, cmd[0], cmd[1]);
	} else {
	    fprintf(ctl->ct_LogFo, ">> mail not requested\n");
	}
    }

    /*
     * Debugging
     */

    if (badCmd && DebugOpt && ctl && ctl->ct_LogFo) {
	char tmp[128];

	fflush(ctl->ct_LogFo);
	fseek(ctl->ct_LogFo, ctl->ct_LogSeekPos, 0);
	while (fgets(tmp, sizeof(tmp), ctl->ct_LogFo) != NULL)
	    fputs(tmp, stdout);
	fseek(ctl->ct_LogFo, 0L, 2);
    } else if (badCmd && DebugOpt) {
	printf(badCmd, (newsgroup ? newsgroup : "?"));
    }

    /*
     * Done
     */

    zfreeStr(&conn->co_MemPool, &from);
    zfreeStr(&conn->co_MemPool, &sender);
    free(addr);
    zfreeStr(&conn->co_MemPool, &groups);
    zfree(&conn->co_MemPool, cmdBuf, cmdBufLen);
    FreeControl(conn);
}

#if DIABLO_PGP_SUPPORT
/*
 * SigListNames() - whether the list of signed headers of an X-PGP-Sig header
 * names the header called name.  sig is the value of the header (after the
 * colon, with its continuation lines), sigLen bytes.  It is read as pgpverify
 * (util/pgpverify.c) reads it: the list is the second word, words separated
 * by spaces and line ends (not by tabs), and the names in it by commas; a
 * name matches without regard to letter case, as pgpverify finds the header
 * it signs.  A CR counts as a line end: the article has CR LF line ends here
 * and LF ones in pgpverify, which refuses an article with any other CR.
 */
#define SIGSEP(c)	((c) == ' ' || (c) == '\r' || (c) == '\n')

static int
SigListNames(const char *sig, int sigLen, const char *name)
{
    int nameLen = strlen(name);
    int i = 0;

    while (i < sigLen && SIGSEP(sig[i]))	/* the version */
	++i;
    while (i < sigLen && !SIGSEP(sig[i]))
	++i;
    while (i < sigLen && SIGSEP(sig[i]))	/* the list */
	++i;
    while (i < sigLen && !SIGSEP(sig[i])) {
	int n = i;

	while (n < sigLen && sig[n] != ',' && !SIGSEP(sig[n]))
	    ++n;
	if (n - i == nameLen && strncasecmp(sig + i, name, nameLen) == 0)
	    return(1);
	i = (n < sigLen && sig[n] == ',') ? n + 1 : n;
    }
    return(0);
}

#undef SIGSEP
#endif

/*
 * The log=/doit= file that ParseControl() opened for the message, as named in
 * dcontrol.ctl ("" for none).
 */
static char CtlLogName[256];

/*
 * CtlLogArticle() - the article, as the control log starts each message.
 */
static void
CtlLogArticle(FILE *fo, const char *art, int artLen)
{
    int i;
    int phead = 1;
    time_t t = time(NULL);
    struct tm *tp = localtime(&t);
    char tbuf[64];

    strftime(tbuf, sizeof(tbuf), "%c", tp);
    fprintf(fo, "\nCONTROL %s\n", tbuf);

    for (i = 0; i < artLen; ++i) {
	if (art[i] == '\r')
	    continue;
	if (phead) {
	    fprintf(fo, "<< ");
	    phead = 0;
	}
	fputc((int)(uint8)art[i], fo);
	if (art[i] == '\n')
	    phead = 1;
    }
    fprintf(fo, "\n");
}

/*
 * CtlDateBad() - why a control message with this Date is not acted on, or NULL:
 * feedermaxacceptage and strictdate, as the feeder applies them to every
 * article (LoadArticle(), util/diablo.c).  The Date is copied to date as there:
 * without the spaces before it, only the first line of a folded one, and cut
 * when it is too long.  So both apply the same rule, each at its own time, to
 * an article with one Date line that fits in one input buffer of the feeder.
 */
static const char *
CtlDateBad(const char *art, int artLen, char *date, int dateSize)
{
    time_t d;
    long long dt;
    int i;
    int e;

    *date = 0;
    for (i = 0; i < artLen; i = e + 1) {
	for (e = i; e < artLen && art[e] != '\n'; ++e)
	    ;
	if (e == i || (e == i + 1 && art[i] == '\r'))
	    break;			/* empty line: end of headers */
	if (e - i >= 5 && strncasecmp(art + i, "Date:", 5) == 0) {
	    diablo_strlcpynl(date, art + i + 5, e - i - 5, dateSize);
	    break;
	}
    }
    if (DOpts.FeederMaxAcceptAge <= 0)
	return(NULL);
    if ((d = parsedate(date)) == (time_t)-1)
	return(DOpts.FeederStrictDate ? "Date: cannot be read (strictdate)" : NULL);
    dt = (long long)time(NULL) - (long long)d;
    if (dt > DOpts.FeederMaxAcceptAge || dt < -(long long)DOpts.FeederMaxAcceptAge)
	return("Date: outside feedermaxacceptage");
    return(NULL);
}

/*
 * CtlTempLog() - a temporary file for the log of a control message that has no
 * log file, for the mail.
 */
static void
CtlTempLog(Connection *conn, Control *ctl)
{
    char path[256];
    int fd;

    /*
     * mkstemp: a fixed name in /tmp could be replaced by a symlink
     * between remove() and open() (GHSA-7prm-44hq-cpq3).
     */
    snprintf(path, sizeof(path), "/tmp/dreaderd.ctl%d.XXXXXX",
							(int)getpid());

    if ((fd = mkstemp(path)) >= 0) {
	if (DebugOpt)
	    printf("created temporary log/copy file %s\n", path);
	if ((ctl->ct_LogFo = fdopen(fd, "r+")) != NULL) {
	    ctl->ct_TmpFileName = zallocStr(&conn->co_MemPool, path);
	    ctl->ct_LogSeekPos = 0;
	} else {
	    close(fd);
	    remove(path);
	}
    }
}

/*
 * CtlUnconditional() - a dcontrol.ctl line with these actions, words with commas
 * between them, carries a message out without asking for a signature, as
 * ParseControl() reads them: a "doit" with no "drop" after it, and no "verify-..."
 * or "dgpverify".  The other words (log, mail, break) do not matter.
 */
static int
CtlUnconditional(const char *action)
{
    int doit = 0;

    while (*action) {
	int n = strcspn(action, "=,\n");

	if (n == 4 && strncmp(action, "doit", 4) == 0)
	    doit = 1;
	else if (n == 4 && strncmp(action, "drop", 4) == 0)
	    doit = 0;
	else if ((n >= 7 && strncmp(action, "verify-", 7) == 0) ||
	    (n == 9 && strncmp(action, "dgpverify", 9) == 0))
	    return(0);
	action += strcspn(action, ",\n");
	action += strspn(action, ",\n");
    }
    return(doit);
}

/*
 * CtlFromMatches() - the <from> pattern of a dcontrol.ctl line matches the
 * sender's address addr (CgSenderAddr()), upper and lower case alike, as for the
 * checkgroups lines (CgSenderMatches()).
 *
 * Or it matches the From: header as it is, as before D-398: the whole header, or
 * the address in <...> or before or after a space, upper and lower case differ.
 * This counts for every line but one that carries out without a condition
 * (CtlUnconditional(action), its actions not yet split), so that a line that held
 * a message back, or asked for its signature, still does when Sender: has another
 * address.  It counts for that line too when the pattern has a character that no
 * such address has (a space, '<', '>', a quote ...): it was written for the header.
 */
int
CtlFromMatches(const char *pat, const char *from, const char *addr, const char *action)
{
    char tmp[512];
    const char *p;

    if (CgSenderMatches(pat, addr))
	return(1);
    for (p = pat; *p; ++p) {
	if (!isalnum((int)(uint8)*p) && strchr("-+_.@%*?|", *p) == NULL)
	    break;
    }
    if (*p == 0 && CtlUnconditional(action))
	return(0);

    if (WildOrCmp(pat, from) == 0)
	return(1);
    if (strlen(pat) > 128)
	return(0);
    sprintf(tmp, "*<%s>*|* %s|%s *", pat, pat, pat);
    return(WildOrCmp(tmp, from) == 0);
}

Control *
ParseControl(Connection *conn, const char *cmd, const char *from, const char *addr, const char *newsgroup)
{
    FILE *fi;
    char buf[256];
    int tooLong;
    int lineNo = 0;
    Control *ctl = NULL;

    if (DebugOpt) {
	printf(
	    "ParseControl '%s' '%s' '%s' '%s'\n",
	    ((cmd) ? cmd : "?"),
	    ((from) ? from : "?"),
	    addr,
	    ((newsgroup) ? newsgroup : "?")
	);
    }

    FreeControl(conn);
    CtlLogName[0] = 0;

    /*
     * Check From: before opening dcontrol.ctl: returning without the
     * fclose() leaked one descriptor per control article without From:
     * (GHSA-qjg5-xp53-hj7h).
     */
    if (from == NULL)
	return(NULL);
    if ((fi = fopen(PatLibExpand(DControlCtlPat), "r")) == NULL)
	return(NULL);

    while (ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	++lineNo;
	if (tooLong) {
	    /* its tail must not be read as a line of its own (D-94) */
	    /* ConfigGets() takes sizeof(buf) - 1 characters before the newline */
	    logit(LOG_ERR, "%s: line %d too long (at most %d characters), ignored",
		PatLibExpand(DControlCtlPat), lineNo, (int)sizeof(buf) - 1);
	    continue;
	}
	char *smsg;
	char *sfrom;
	char *sgroups;
	char *saction;

	if (buf[0] == '\n' || buf[0] == '#' ||
	    (smsg = strtok(buf, ":\n")) == NULL ||
	    smsg[0] == '#'
	) {
	    continue;
	}
	if ((sfrom = strtok(NULL, ":\n")) == NULL)
	    continue;
	if ((sgroups = strtok(NULL, ":\n")) == NULL)
	    continue;
	if ((saction = strtok(NULL, ":\n")) == NULL)
	    continue;

	/*
	 * control message type must match
	 */

	if (strcmp(smsg, "all") != 0 && strcasecmp(cmd, smsg) != 0)
	    continue;

	/*
	 * The sender must match
	 */
	if (!CtlFromMatches(sfrom, from, addr, saction))
	    continue;

	/*
	 * Newsgroups must match
	 */
	if (newsgroup && WildOrCmp(sgroups, newsgroup) != 0)
	    continue;

	if (DebugOpt)
	    printf("Control authenticated with %s:%s:%s:%s\n", smsg, sfrom, sgroups, saction);

	if (ctl) {
	    zfreeStr(&conn->co_MemPool, &ctl->ct_Msg);
	    zfreeStr(&conn->co_MemPool, &ctl->ct_From);
	    zfreeStr(&conn->co_MemPool, &ctl->ct_Groups);
	    ctl->ct_Flags &= ~(CTF_EXECUTE|CTF_MAIL|CTF_DGPVERIFY|CTF_PGPVERIFY|CTF_DROP); /* XXX */
	    /* the later line decides the verifier too (D-110) */
	    zfreeStr(&conn->co_MemPool, &ctl->ct_Verify);
	} else {
	    ctl = zalloc(&conn->co_MemPool, sizeof(Control));
	}
	ctl->ct_Msg = zallocStr(&conn->co_MemPool, smsg);
	ctl->ct_From = zallocStr(&conn->co_MemPool, sfrom);
	ctl->ct_Groups = zallocStr(&conn->co_MemPool, sgroups);

	for (saction = strtok(saction, ",\n"); saction; saction = strtok(NULL, ",\n")) {
	    char *logFile;

	    if ((logFile = strchr(saction, '=')) != NULL)
		*logFile++ = 0;

	    if (strcmp(saction, "doit") == 0) {
		ctl->ct_Flags |= CTF_EXECUTE;
	    } else if (strcmp(saction, "break") == 0) {
		ctl->ct_Flags |= CTF_BREAK;
	    } else if (strcmp(saction, "drop") == 0) {
		ctl->ct_Flags &= ~CTF_EXECUTE;
		ctl->ct_Flags |= CTF_DROP;
	    } else if (strcmp(saction, "log") == 0) {
		;
	    } else if (strcmp(saction, "mail") == 0) {
		ctl->ct_Flags |= CTF_MAIL;
	    } else if (strncmp(saction, "verify-", 7) == 0) {
		/*
		 * require PGP authentication
		 */
		ctl->ct_Flags |= CTF_PGPVERIFY;
		if ((ctl->ct_Flags & CTF_DROP) == 0)
		    ctl->ct_Flags |= CTF_EXECUTE;
		zfreeStr(&conn->co_MemPool, &ctl->ct_Verify);
		ctl->ct_Verify = zallocStr(&conn->co_MemPool, saction + 7);
	    } else if (strcmp(saction, "dgpverify") == 0) {
		/*
		 * require DGP authentication
		 */
		ctl->ct_Flags |= CTF_DGPVERIFY;
		if ((ctl->ct_Flags & CTF_DROP) == 0)
		    ctl->ct_Flags |= CTF_EXECUTE;
	    }
	    if (logFile) {
		int fd;
		if (ctl->ct_LogFo) {
		    fflush(ctl->ct_LogFo);
		    hflock(fileno(ctl->ct_LogFo), 0, XLOCK_UN);
		    fclose(ctl->ct_LogFo);
		    /*
		     * Forget the closed handle now: if the reopen below fails
		     * (fd < 0) ct_LogFo would otherwise stay pointing at a
		     * closed FILE*, which the temp-file fallback test, every
		     * later fprintf(), and FreeControl's fclose() would all
		     * use/close again.
		     */
		    ctl->ct_LogFo = NULL;
		}

		CtlLogName[0] = 0;
		if (logFile[0] == '/')
		    fd = xopen(O_RDWR|O_CREAT, 0640, "%s", logFile);
		else
		    fd = xopen(O_RDWR|O_CREAT, 0640, "%s/%s", PatExpand(LogHomePat), logFile);

		if (DebugOpt)
		    printf("creating log file %s fd = %d\n", logFile, fd);

		/*
		 * Other readers append to the same log: without the lock
		 * do not log this message there.
		 */
		if (fd >= 0 && hflock(fd, 0, XLOCK_EX) < 0) {
		    logit(LOG_ERR, "Unable to lock control log %s: %s",
			logFile, strerror(errno));
		    close(fd);
		    fd = -1;
		}
		if (fd >= 0 && (ctl->ct_LogFo = fdopen(fd, "r+")) == NULL) {
		    hflock(fd, 0, XLOCK_UN);
		    close(fd);
		    fd = -1;
		}
		if (fd >= 0) {
		    fseek(ctl->ct_LogFo, 0L, 2);
		    ctl->ct_LogSeekPos = ftell(ctl->ct_LogFo);
		    ctl->ct_Flags |= CTF_LOG;
		    snprintf(CtlLogName, sizeof(CtlLogName), "%s", logFile);
		}
	    }
	}
	if (ctl && ctl->ct_Flags & CTF_BREAK)
	    break;
    }
    fclose(fi);

    /*
     * temporary file
     */

    if (ctl && ctl->ct_LogFo == NULL) {
	if (DebugOpt || (ctl->ct_Flags & (CTF_MAIL|CTF_LOG)))
	    CtlTempLog(conn, ctl);
    }
    conn->co_Ctl = ctl;

    return(ctl);
}

void
FreeControl(Connection *conn)
{
    Control *ctl;

    if ((ctl = conn->co_Ctl) != NULL) {
	if (ctl->ct_LogFo) {
	    fflush(ctl->ct_LogFo);
	    hflock(fileno(ctl->ct_LogFo), 0, XLOCK_UN);
	    fclose(ctl->ct_LogFo);
	}
	if (ctl->ct_TmpFileName)
	    remove(ctl->ct_TmpFileName);

	zfreeStr(&conn->co_MemPool, &ctl->ct_Msg);
	zfreeStr(&conn->co_MemPool, &ctl->ct_From);
	zfreeStr(&conn->co_MemPool, &ctl->ct_Verify);
	zfreeStr(&conn->co_MemPool, &ctl->ct_Groups);
	zfreeStr(&conn->co_MemPool, &ctl->ct_TmpFileName);

	zfree(&conn->co_MemPool, ctl, sizeof(Control));
	conn->co_Ctl = NULL;
    }
}

/*
 * SendMail() - send mail to administrator
 *
 * Mail is sent to MAIL_ADMIN_ADDR.  This cannot block, so queue the mail with -odq
 */

void
SendMail(FILE *logf, long lpos, char *hostname, const char *cmd, const char *arg)
{
    pid_t pid;
    char *argv[] = { SENDMAIL_PATH, SENDMAIL_ARG0, "-t", "-odq", NULL };
    int fds[3];

    if ((pid = RunProgramPipe(fds, RPF_STDOUT, argv, NULL)) > 0) {
	FILE *fo = fdopen(fds[1], "w");
	char buf[128];

	fprintf(fo, "To: %s\n", safestr(DOpts.NewsMaster, "news"));
	fprintf(fo, "From: news@%s\n", hostname);
	fprintf(fo, "Subject: Control message %s %s\n", cmd, (arg ? arg : ""));
	fprintf(fo, "\n");
	fseek(logf, lpos, 0);
	while (fgets(buf, sizeof(buf), logf) != NULL)
	    fputs(buf, fo);
	fclose(fo);
	waitpid(pid, NULL, 0);
    } else {
	logit(LOG_ERR, "Unable to run sendmail (trying to email control message)");
    }
}

/*
 * PerformControl() - perform control function
 */

const char *
PerformControl(Connection *conn, Control *ctl, const char **cmd, const char *art, const char *body, int bodyLen, char *groups, const char *from)
{
    const char *badCmd = NULL;

    if (strcasecmp(cmd[0], "cancel") == 0 && cmd[1]) {
#ifndef	DIRTYSPOOL
	badCmd = CtlCancel(conn, ctl, cmd, art, body, bodyLen, groups);
#endif
    } else if (strcasecmp(cmd[0], "newgroup") == 0 && cmd[1]) {
	badCmd = CtlNewGroup(conn, ctl, cmd, body, bodyLen);
    } else if (strcasecmp(cmd[0], "rmgroup") == 0 && cmd[1]) {
	badCmd = CtlRmGroup(conn, ctl, cmd, body, bodyLen);
    } else {
	badCmd = "Unknown control\n";
    }
    return(badCmd);
}

/*
 * CANCEL - cancel an article.  cmd[1] is the "<message-id>" of the article.
 *
 * Cancels are messy because dreaderd is oriented towards group/article-number
 * combinations.  message-id's are used to lookup articles in remote spools, but
 * dreaderd does not index overview information by message-id!
 *
 * What we do is take the newsgroup list and scan the overview data for the
 * message-id.
 *
 * 1) Find OverInfo (index) for group (no locking)
 * 2) Lock index
 * 3) Lookup article info (OverArt)
 * 4) Write cancelled article
 * 5) Unlock index
 */

/*
 * While ExecuteSupersedes() runs its dummy cancel: the Message-ID of the
 * superseding article, so that CtlCancel() logs the decision as
 * "supersede <old> by <new>" instead of "cancel <old>" (D-205).
 */
static const char *SupersedeBy;

/* "cancel <id>" or "supersede <id> by <new id>" for the logs */
static const char *
cancelWhat(char *buf, size_t size, const char *id)
{
    if (SupersedeBy != NULL)
	snprintf(buf, size, "supersede %s by %s", id, SupersedeBy);
    else
	snprintf(buf, size, "cancel %s", id);
    return(buf);
}

/*
 * The Cancel-Lock mode that applies to the request being run: a supersede
 * (ExecuteSupersedes() running its dummy cancel) uses readersupersedelock if
 * that is set and readercanlock otherwise; a cancel always uses readercanlock.
 * *opt gets the name of the option in force, for the log.
 */
static int
canLockMode(const char **opt)
{
    if (SupersedeBy != NULL && DOpts.ReaderSupersedeLock != CANLOCK_INHERIT) {
	*opt = "readersupersedelock";
	return(DOpts.ReaderSupersedeLock);
    }
    *opt = "readercanlock";
    return(DOpts.ReaderCanLock);
}

/*
 * canLockDecide() - whether a cancel or supersede of the article artNo in ov
 * may be executed under readercanlock (RFC 8315).  ckey is the Cancel-Key
 * value of the cancelling article, or NULL.  Returns 1 to execute, -1 to
 * refuse, and sets *why for the log.
 */
static int
canLockDecide(OverInfo *ov, artno_t artNo, const char *ckey, const char **why,
	      const OverStorePoint *point)
{
    const char *data;
    int hlen = 0;
    char lock[1024];
    int r;
    const char *opt;
    int mode = canLockMode(&opt);
    static char whyBuf[96];

    switch (mode) {
    case CANLOCK_ALL:
	snprintf(whyBuf, sizeof(whyBuf), "not checked (%s all)", opt);
	*why = whyBuf;
	return(1);
    case CANLOCK_NONE:
	snprintf(whyBuf, sizeof(whyBuf), "refused (%s none)", opt);
	*why = whyBuf;
	return(-1);
    }
    if (point) {
	data = point->header;
	hlen = point->headerLen;
    } else if ((data = GetOverRecord(ov, artNo, &hlen, NULL, NULL, NULL, NULL)) == NULL) {
	*why = "refused, headers of the target not available";
	return(-1);
    }
    r = CanLockFindHeader(data, hlen, "Cancel-Lock", lock, sizeof(lock));
    if (r < 0) {
	*why = "refused, Cancel-Lock of the target too long";
	return(-1);
    }
    if (r == 0) {
	if (mode == CANLOCK_AUTH) {
	    snprintf(whyBuf, sizeof(whyBuf),
		"target has no Cancel-Lock, executed (%s auth)", opt);
	    *why = whyBuf;
	    return(1);
	}
	*why = "refused, target has no Cancel-Lock";
	return(-1);
    }
    if (ckey == NULL) {
	*why = "refused, no Cancel-Key";
	return(-1);
    }
    if (CanLockVerify(ckey, lock)) {
	*why = "Cancel-Key verified";
	return(1);
    }
#ifdef	CANLOCK_ENABLED
    *why = "refused, Cancel-Key does not match";
#else
    *why = "refused, Cancel-Key not checked: this build has no libcanlock";
#endif
    return(-1);
}

/*
 * The overview index records one cancel (or supersede) may scan in all the
 * groups it names, newest article first (FindCanceledMsg()): ten times what a
 * reader's lookup by message-id looks at in its group (READER_MSGID_SCAN in
 * xover.c), as a cancel names several groups.  The feed process takes no
 * other article while it scans.
 *
 * The limit is shared out among the groups (cancelShares()), so that every
 * group named is searched: when all of them can be searched to their end
 * within it, they are; otherwise each group gets the same share, a group
 * needing less than that gets what it needs and leaves the rest to the
 * others.  What a group does not use (its copy found early, found by
 * number, or skipped) goes to the groups after it.  A group is searched
 * within the range of numbers its share was counted on (CancelScanSize()),
 * so articles numbered meanwhile by other feed processes, above that range,
 * do not use it up; those, and a group with no record then, are reached
 * only by number.  An article numbered inside the range whose record is
 * written later is found by the scan only if the record is there before the
 * scan, which goes from the top down, passes its slot; if it is written
 * after that, only a lookup at its Xref number can still reach it (once a
 * copy's Xref is loaded: for a group after that copy, or for one before it
 * with no copy found).
 * Once a copy is found and its Xref: header could be read
 * (cancelXrefLoad()), that header lists every group the article was stored
 * in: a group after the copy that it does not name is skipped, not
 * searched (this article is not there; a separate article with the same
 * Message-ID there is not looked for), and a group searched in part before
 * the copy that it does not name is no longer counted as such.  A group it
 * names is looked up at the numbers the Xref gives it (cancelXrefFind():
 * the number the feed took, and the one written as <group>:<digits> if
 * another), a record each, not counted against the limit: every group
 * after the copy, and every group before it with no copy found (searched
 * in part, searched to its end, or empty when the cancel began), once.
 * The scan is used only where the Xref gives the group no number or none
 * of them is the article, and only for a group after the copy.  Without a
 * readable Xref (readerxover trackonly, older than the age limit, a header
 * over OVER_HMAPSIZE / 2) every group is searched within its share.  A
 * group whose scan used up its share without the article being found is
 * logged (cancelLookupStopped()); copies found are handled as before
 * (cancelled when the readercanlock check passes).  A copy in a group of
 * the Xref that the cancel does not name is
 * not touched.
 */
#define CANCEL_MSGID_SCAN	1000000

/* a group of a cancel's Newsgroups list (cancelGroups()) */
typedef struct CancelGroup {
    char	*cg_Name;	/* NUL-terminated, in the list */
    artno_t	cg_Need;	/* CancelScanSize(): -1 not in the active file */
    artno_t	cg_Beg;		/* and the range of numbers it counted */
    artno_t	cg_End;
    artno_t	cg_Share;	/* its share of the lookup limit */
    int		cg_State;	/* CGS_ */
    int		cg_Found;	/* a copy of the target was found in it */
} CancelGroup;

#define CGS_TODO	0	/* not looked up yet */
/*
 * CGS_DONE: searched to its end, its copy found, not in a copy's Xref, or
 * empty when the cancel began and looked up by number without a copy.
 * CGS_EMPTY: in the active file, but nothing to scan when the cancel began
 * (CancelScanSize() 0: no record, no overview index, the record unreadable,
 * or NE below NB).
 */
#define CGS_DONE	1
#define CGS_PART	2	/* its share was used up: searched in part */
#define CGS_REPEAT	3	/* named earlier in the list too */
#define CGS_EMPTY	4

/* list order of the names, the same names sorted next to each other */
static int
cancelGroupCmp(const void *a, const void *b)
{
    const CancelGroup *pa = *(const CancelGroup * const *)a;
    const CancelGroup *pb = *(const CancelGroup * const *)b;
    int r = strcmp(pa->cg_Name, pb->cg_Name);

    if (r == 0)
	r = (pa > pb) - (pa < pb);	/* the array is in list order */
    return(r);
}

/*
 * cancelGroups() - the groups of the comma-separated Newsgroups list of a
 * cancel, in list order, each once (the first time it is named), in a
 * zalloc()ed array of *pn entries of which the first *png are used.  White
 * space separates names as a comma does, as for the feed's own list
 * (NormalizeNewsgroups(), D-621).  The separators after the names are
 * replaced by NULs (CtlCancel() makes them commas); an empty name is left
 * out.  Names compare byte for byte, as the active file
 * and the feed (ArtNumAssigned()) compare them.  A list may hold tens of
 * thousands of names, so the repeats are found by sorting (n log n), as
 * ListActiveGroups() does, not by comparing each name with all earlier ones.
 * Names beyond what one allocation can hold are not looked up.  NULL (and
 * *pn, *png 0) for a list with no name.
 */
static CancelGroup *
cancelGroups(Connection *conn, char *groups, int *pn, int *png)
{
    CancelGroup *cg;
    CancelGroup **sorted;
    char *p;
    int n = 0;
    int i;
    int k;

    *pn = *png = 0;
    if (groups == NULL)
	return(NULL);
    for (p = groups; *p; ) {
	char *e = p + strcspn(p, ", \t");

	if (e > p)
	    ++n;
	p = (*e) ? e + 1 : e;
    }
    if (n == 0)
	return(NULL);
    if (n > INT_MAX / (int)sizeof(CancelGroup))
	n = INT_MAX / (int)sizeof(CancelGroup);
    cg = zalloc(&conn->co_MemPool, n * sizeof(CancelGroup));
    for (i = 0, p = groups; *p && i < n; ) {
	char *e = p + strcspn(p, ", \t");

	if (e > p)
	    cg[i++].cg_Name = p;
	if (*e) {
	    *e = 0;
	    p = e + 1;
	} else {
	    p = e;
	}
    }
    sorted = zalloc(&conn->co_MemPool, n * sizeof(CancelGroup *));
    for (i = 0; i < n; ++i)
	sorted[i] = &cg[i];
    qsort(sorted, n, sizeof(CancelGroup *), cancelGroupCmp);
    for (i = 1; i < n; ++i) {
	if (strcmp(sorted[i]->cg_Name, sorted[i - 1]->cg_Name) == 0)
	    sorted[i]->cg_State = CGS_REPEAT;	/* equal names sort by place */
    }
    zfree(&conn->co_MemPool, sorted, n * sizeof(CancelGroup *));
    for (i = k = 0; i < n; ++i) {
	if (cg[i].cg_State != CGS_REPEAT)
	    cg[k++] = cg[i];
    }
    *pn = n;
    *png = k;
    return(cg);
}

static int
cancelArtNoCmp(const void *a, const void *b)
{
    artno_t na = *(const artno_t *)a;
    artno_t nb = *(const artno_t *)b;

    return((na > nb) - (na < nb));
}

/*
 * cancelShares() - shares limit out among the groups of cg (ng of them)
 * that have index records to scan (cg_Need > 0), and returns the sum of the
 * shares, no more than limit.  If all the groups can be searched to their
 * end within limit, each share is what its group needs.  Otherwise there is
 * a level: a group needing less than that gets what it needs, every other
 * group gets the level, the most that keeps the sum within limit.  Found by
 * going through the needs from the smallest up: each in turn gets what it
 * needs while that is no more than an equal part of what is left.
 */
static artno_t
cancelShares(Connection *conn, CancelGroup *cg, int ng, artno_t limit)
{
    artno_t *need;
    artno_t left = limit;
    artno_t level = -1;	/* -1: every group gets what it needs */
    artno_t sum = 0;
    int m = 0;
    int i;

    for (i = 0; i < ng; ++i) {
	if (cg[i].cg_Need > 0)
	    ++m;
    }
    if (m == 0)
	return(0);
    need = zalloc(&conn->co_MemPool, m * sizeof(artno_t));
    for (i = m = 0; i < ng; ++i) {
	if (cg[i].cg_Need > 0)
	    need[m++] = cg[i].cg_Need;
    }
    qsort(need, m, sizeof(artno_t), cancelArtNoCmp);
    for (i = 0; i < m; ++i) {
	if (need[i] > left / (m - i)) {
	    level = left / (m - i);
	    break;
	}
	left -= need[i];
    }
    zfree(&conn->co_MemPool, need, m * sizeof(artno_t));
    for (i = 0; i < ng; ++i) {
	if (cg[i].cg_Need > 0) {
	    cg[i].cg_Share = (level < 0 || cg[i].cg_Need < level) ?
		cg[i].cg_Need : level;
	    sum += cg[i].cg_Share;
	}
    }
    return(sum);
}

/* a token of an Xref: header with a ':' (cancelXrefLoad()) */
typedef struct CancelXref {
    const char	*cx_Tok;	/* NUL-terminated, in xs_Buf */
} CancelXref;

typedef struct CancelXrefs {
    char	*xs_Feed;	/* the header's value as the feed reads it */
    char	*xs_Buf;	/* xs_Feed split into tokens (same offsets) */
    int		xs_BufLen;
    CancelXref	*xs_Ent;	/* sorted by token (strcmp()), then place */
    int		xs_Alloc;	/* entries allocated */
    int		xs_N;		/* entries used */
} CancelXrefs;

static int
cancelXrefCmp(const void *a, const void *b)
{
    const CancelXref *pa = a;
    const CancelXref *pb = b;
    int r = strcmp(pa->cx_Tok, pb->cx_Tok);

    if (r == 0)
	r = (pa->cx_Tok > pb->cx_Tok) - (pa->cx_Tok < pb->cx_Tok);
    return(r);
}

/*
 * cancelXrefLoad() - the tokens of the Xref: header of the article artNo of
 * ov, a copy of the target found by a cancel, into *xs; 1 if one of them has
 * a ':' (a token that can name a group; a group name may start with ':').
 * The overview data keeps the header as the feed wrote it: an Xref: header
 * dreaderd made from the numbers it gave the article in each of its groups
 * (WriteOverview(): "<host> <group>:<number> ..."), or, in xref slave mode
 * (readerxrefslavehost), the feed's Xref: header whose numbers it took
 * (AssignArticleNo(); an Xref: of another host is stripped, dreaderd/feed.c
 * ValidXRef()).  Either way the numbers are the reader's own.  When more
 * than one Xref remains, read the last one with its continuation lines.
 *
 * The feed reads the value with zallocStrTrim2(): CR and LF removed, white
 * space trimmed at both ends and after a ','; a NUL ends it.  The same call
 * makes xs_Feed here, so xs_Feed is byte for byte what the feed matched.
 * XrefLocator() takes the first "<group>:" after a space or, if there is
 * none, the first after a tab.  The feed assigns a number only for a
 * positive decimal that fits, ended by a space, a tab or the end.
 * xs_Buf is xs_Feed with ' ' and '\t' made NULs: every place the feed can
 * match starts a token here.  cancelXrefFind() counts a group as named by
 * any token starting with "<group>:" (a group name may hold a ':'), so a
 * group the feed stored the article in is always named, and CtlCancel()
 * skips a group that is not.  0 when the header cannot be read (readerxover
 * trackonly keeps none, it is older than the group's age limit, or over
 * OVER_HMAPSIZE / 2: GetOverRecord()) or has no token with a ':'.
 */
static int
cancelXrefLoad(Connection *conn, CancelXrefs *xs, OverInfo *ov, artno_t artNo)
{
    const char *data;
    int hlen = 0;
    int off;
    int nl;
    int beg = -1;
    int end = -1;
    int i;
    int k;
    int m;
    int n;
    char *p;

    if ((data = GetOverRecord(ov, artNo, &hlen, NULL, NULL, NULL, NULL)) == NULL ||
	hlen <= 0)
	return(0);
    for (off = 0; off < hlen; off = nl + 1) {
	for (nl = off; nl < hlen && data[nl] != '\n'; ++nl)
	    ;
	if (nl == off || (nl == off + 1 && data[off] == '\r'))
	    break;
	if (data[off] == ' ' || data[off] == '\t') {
	    if (end == off)
		end = (nl < hlen) ? nl + 1 : nl;	/* continuation */
	} else if (nl - off >= 5 && strncasecmp(data + off, "Xref:", 5) == 0) {
	    beg = off + 5;
	    end = (nl < hlen) ? nl + 1 : nl;
	}
    }
    if (beg < 0 || end <= beg)
	return(0);
    xs->xs_Feed = zallocStrTrim2(&conn->co_MemPool, ',', data + beg, end - beg);
    m = strlen(xs->xs_Feed);
    xs->xs_BufLen = m + 1;
    xs->xs_Buf = zalloc(&conn->co_MemPool, xs->xs_BufLen);
    for (n = k = 0; k < m; ++k) {
	char c = xs->xs_Feed[k];

	if (c == ' ' || c == '\t')
	    c = 0;
	else if (c == ':')
	    ++n;
	xs->xs_Buf[k] = c;
    }
    xs->xs_Buf[m] = 0;
    if (n == 0)
	return(0);
    xs->xs_Ent = zalloc(&conn->co_MemPool, n * sizeof(CancelXref));
    xs->xs_Alloc = n;
    for (i = 0, p = xs->xs_Buf; p < xs->xs_Buf + m; ) {
	char *tok = p;

	if (*p == 0) {
	    ++p;
	    continue;
	}
	while (*p)
	    ++p;
	if (strchr(tok, ':') == NULL)
	    continue;
	xs->xs_Ent[i++].cx_Tok = tok;
    }
    xs->xs_N = i;
    if (i > 1)
	qsort(xs->xs_Ent, i, sizeof(CancelXref), cancelXrefCmp);
    return(i > 0);
}

/*
 * tok against the string "<group>:" (gl the length of group), in the order
 * of strcmp(), but 0 for every tok that starts with it: those tokens are
 * next to each other in the sorted entries.
 */
static int
cancelXrefPrefixCmp(const char *tok, const char *group, size_t gl)
{
    int r = strncmp(tok, group, gl);

    if (r == 0)
	r = (int)(unsigned char)tok[gl] - (int)(unsigned char)':';
    return(r);
}

/*
 * cancelXrefDigits() - 1 and the number in *pnum if d is all digits, at
 * least one, and a number from 1 to LLONG_MAX (leading zeros allowed, any
 * number of them); else 0.  The form WriteOverview() writes, and the only
 * one AssignArticleNo() takes from an Xref: (a positive decimal that fits,
 * followed by a space, a tab or the end): in a token here, which ends at
 * the first space or tab, that is a rest of digits only.
 */
static int
cancelXrefDigits(const char *d, artno_t *pnum)
{
    artno_t num = 0;

    if (*d == 0)
	return(0);
    for (; *d >= '0' && *d <= '9'; ++d) {
	if (num > (LLONG_MAX - (*d - '0')) / 10)
	    return(0);		/* more than LLONG_MAX */
	num = num * 10 + (*d - '0');
    }
    if (*d != 0 || num < 1)
	return(0);
    *pnum = num;
    return(1);
}

/*
 * cancelXrefFind() - the numbers *xs gives group, into nums (two at most),
 * and how many; -1 if no token starts with "<group>:" (the article is not
 * in that group), 0 if some do but give no number to look up (the group is
 * scanned).  First, in every mode, try the first "<group>:" after a
 * space in xs_Feed if present, using the number after the colon if it is
 * one cancelXrefDigits() takes.  If it is not, today's feed gave the
 * group no number (it dropped the group), but a feed before the Xref number
 * validation took strtoll() of what follows there, 1 if that was below 1,
 * and an article it stored is still in the overview after an upgrade: that
 * number is used instead, so such a copy is still reached by number (a
 * copy the new feed did not store is simply not found there).  Also try
 * the first "<group>:" with a valid digits-only number, if different.
 * This finds a feed's tab-separated entry when none follows a space.
 * It also finds WriteOverview()'s number when another group's name
 * starts with "<group>:".  A number is only used once
 * FindCanceledMsgAt() has checked that the record is the article.  Each
 * group of a cancel is looked for once with a loaded Xref, and a token is
 * in the run of as many groups as it has ':' at most; each reading of
 * digits stops at the first byte that is not a digit, a ':' among them
 * (strtoll() of the old reading may first pass blanks and a sign, once per
 * group), so all the calls of one cancel stay within a small multiple of
 * the header's size, plus the binary searches.
 */
static int
cancelXrefFind(const CancelXrefs *xs, const char *group, artno_t *nums)
{
    size_t gl = strlen(group);
    const char *feedTok = NULL;
    const char *exactTok = NULL;
    artno_t exactNo = 0;
    int named = 0;
    int nn = 0;
    int lo = 0;
    int hi = xs->xs_N;

    while (lo < hi) {
	int mid = lo + (hi - lo) / 2;

	if (cancelXrefPrefixCmp(xs->xs_Ent[mid].cx_Tok, group, gl) < 0)
	    lo = mid + 1;
	else
	    hi = mid;
    }
    for (; lo < xs->xs_N &&
	cancelXrefPrefixCmp(xs->xs_Ent[lo].cx_Tok, group, gl) == 0; ++lo) {
	const char *tok = xs->xs_Ent[lo].cx_Tok;
	size_t off = tok - xs->xs_Buf;
	artno_t num;

	named = 1;
	if (off > 0 && xs->xs_Feed[off - 1] == ' ' &&
	    (feedTok == NULL || tok < feedTok))
	    feedTok = tok;
	if ((exactTok == NULL || tok < exactTok) &&
	    cancelXrefDigits(tok + gl + 1, &num)) {
	    exactTok = tok;
	    exactNo = num;
	}
    }
    if (named == 0)
	return(-1);
    if (feedTok != NULL) {
	if (!cancelXrefDigits(feedTok + gl + 1, &nums[nn])) {
	    /* the reading of a feed before the validation (see above) */
	    artno_t v = strtoll(xs->xs_Feed + (feedTok - xs->xs_Buf) + gl + 1, NULL, 10);

	    nums[nn] = (v < 1) ? 1 : v;
	}
	++nn;
    }
    if (exactTok != NULL && (nn == 0 || nums[0] != exactNo))
	nums[nn++] = exactNo;
    return(nn);
}

static void
cancelXrefFree(Connection *conn, CancelXrefs *xs)
{
    if (xs->xs_Ent != NULL)
	zfree(&conn->co_MemPool, xs->xs_Ent, xs->xs_Alloc * sizeof(CancelXref));
    if (xs->xs_Buf != NULL)
	zfree(&conn->co_MemPool, xs->xs_Buf, xs->xs_BufLen);
    if (xs->xs_Feed != NULL)
	zfreeStr(&conn->co_MemPool, &xs->xs_Feed);
    bzero(xs, sizeof(*xs));
}

/*
 * cancelXrefCopy() - the copy of msgid in group at a number *xs gives the
 * group (cancelXrefFind(), each checked by FindCanceledMsgAt()), with its
 * number in *partNo, or NULL.  *pnn is what cancelXrefFind() returned: -1
 * when *xs does not name group (this article is not there; a separate
 * article with the same Message-ID there is not looked for).
 */
static OverInfo *
cancelXrefCopy(const CancelXrefs *xs, const char *group, const char *msgid, artno_t *partNo, int *pnn)
{
    artno_t nums[2];
    OverInfo *ov;
    int k;

    if ((*pnn = cancelXrefFind(xs, group, nums)) < 0)
	return(NULL);
    for (k = 0; k < *pnn; ++k) {
	if ((ov = FindCanceledMsgAt(group, msgid, nums[k])) != NULL) {
	    *partNo = nums[k];
	    return(ov);
	}
    }
    return(NULL);
}

/*
 * A cancel (or supersede) for id searched ngroups groups in part, the first
 * of them group: their share of the lookup limit (CANCEL_MSGID_SCAN) was used
 * up, and the article was not found in them by the Xref: of a copy either.
 */
static void
cancelLookupStopped(Control *ctl, const char *id, int ngroups, const char *group)
{
    char what[2 * MAXMSGIDLEN + 32];

    logit(LOG_NOTICE, "%s: lookup limit of %d overview index records reached, %d group(s) searched in part, the first %s",
	cancelWhat(what, sizeof(what), id), CANCEL_MSGID_SCAN, ngroups, group);
    if (DebugOpt)
	printf("CtlCancel %s: lookup limit of %d index records reached, %d group(s) searched in part, the first %s\n",
	    id, CANCEL_MSGID_SCAN, ngroups, group);
    if (ctl->ct_LogFo) {
	fprintf(ctl->ct_LogFo, ">> control %s, lookup limit of %d index records reached, %d group(s) searched in part, the first %s\n",
	    (SupersedeBy != NULL) ? "supersede" : "cancel", CANCEL_MSGID_SCAN, ngroups, group);
    }
}

/*
 * cancelCopy() - a copy of the target, the article artNo of ov, found: it
 * counts, is checked against its own Cancel-Lock (canLockDecide()) and is
 * cancelled when that check passes.  *pexec and *prefused count the copies
 * cancelled and refused (or not marked because of an error); *pwhyExec and
 * *pwhyRefused get the reason of the first of each.  Releases ov.
 */
static void
cancelCopy(OverInfo *ov, artno_t artNo, const char *ckey, int *pcount,
    int *pexec, int *prefused, const char **pwhyExec, const char **pwhyRefused)
{
    const char *w;
    int errors = CancelOverErrors;

    ++*pcount;
    /*
     * canLockDecide()'s own buffer, which w may point to, gets the
     * same text for every copy of one request (the mode is the same).
     */
    if (canLockDecide(ov, artNo, ckey, &w, NULL) > 0) {
	CancelOverArt(ov, artNo);
	if (CancelOverErrors != errors) {
	    if ((*prefused)++ == 0)
		*pwhyRefused = "not done, error writing the overview index";
	} else if ((*pexec)++ == 0) {
	    *pwhyExec = w;
	}
    } else if ((*prefused)++ == 0) {
	*pwhyRefused = w;
    }
    PutOverInfo(ov);
}

const char *
CtlCancel(Connection *conn, Control *ctl, const char **cmd, const char *art, const char *body, int bodyLen, char *groups)
{
    char *ptr;
    int executed = 0;		/* copies found and cancelled */
    int refused = 0;		/* copies found whose check failed */
    const char *whyExec = NULL;	/* why the first executed copy passed */
    const char *whyRefused = NULL; /* why the first refused copy failed */
    int validGroups = 0;
    int count = 0;
    char ckeyBuf[1024];
    const char *ckey = NULL;
    const char *why = NULL;
    char what[2 * MAXMSGIDLEN + 32];
    const char *kind = (SupersedeBy != NULL) ? "supersede" : "cancel";
    const char *opt;
    int mode = canLockMode(&opt);
    char whyBuf[256];
    artno_t scanLeft = CANCEL_MSGID_SCAN;
    artno_t reserved;	/* the shares of the groups not searched yet */
    CancelGroup *cg;
    CancelXrefs xs;
    OverInfo *xrefOv = NULL;	/* the copy whose Xref: was loaded */
    artno_t xrefNo = -1;
    artno_t xrefDepth = 0;	/* the records looked at to find it */
    int xrefGroup = -1;
    int nAlloc;
    int ng;
    int i;
    int partly = 0;	/* groups searched in part */
    const char *firstPart = NULL;
    size_t glen;

#ifdef SQLITE_READER_ENABLED
    /*
     * A live cancel is applied after its own article is inserted. Recording
     * that same ID as absent would make every retry conflict with itself.
     * Ignore just this action, leaving any other Supersedes intact.
     */
    if (DOpts.ReaderOverLive && conn->co_IHaveMsgId &&
	strcmp(cmd[1], conn->co_IHaveMsgId) == 0) {
	char logbuf[1024];

	snprintf(logbuf, sizeof(logbuf), "%s cancels itself, not run", cmd[1]);
	LogCmd(conn, '-', logbuf);
	if (DRIncomingLogPat != NULL)
	    LogIncoming("%s - %s%s", conn->co_Auth.dr_Host, "", logbuf);
	return(NULL);
    }
#endif

    /*
     * readercanlock none (readersupersedelock none for a supersede) executes no cancel or supersede (as INN's docancels
     * none): refuse it here, before the overview of its groups is scanned
     * for the target (D-203).  Before, every cancel cost that scan, only to
     * be refused by canLockDecide() or, for a target not here, dropped.
     */
    if (mode == CANLOCK_NONE) {
	snprintf(whyBuf, sizeof(whyBuf), "refused (%s none)", opt);
	why = whyBuf;
	logit(LOG_NOTICE, "%s: %s, 0 item(s)",
	    cancelWhat(what, sizeof(what), cmd[1]), why);
	if (DebugOpt)
	    printf("CtlCancel %s: %s, not looked up: %s\n", cmd[1], why, safestr(groups, ""));
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> control %s, not looked up, %s\n", kind, why);
	return(NULL);
    }

    /*
     * Cancel-Key of the cancelling (or superseding) article, if any.
     */

    if (CanLockFindHeader(art, body - art, "Cancel-Key", ckeyBuf, sizeof(ckeyBuf)) > 0)
	ckey = ckeyBuf;

    /*
     * Find the target in each group; check each copy found against its own
     * Cancel-Lock (see readercanlock) and cancel only the copies that pass.
     * A copy in another group with the same Message-ID may carry another
     * Cancel-Lock, or none, so one copy's result does not decide another's.
     */

    /*
     * A cancel is identified by its Control: message-id, but the target is
     * found by scanning the overview of the groups named in the article.  The
     * header check normally guarantees a Newsgroups: header, but we do not
     * index by message-id: with no groups there is nothing to scan, so this is
     * a safe no-op (not a NULL walk).
     *
     * A group named more than once is looked up once, in the order of the
     * list.  The scans share CANCEL_MSGID_SCAN index records (cancelShares()):
     * each group may scan its share plus what the groups before it left
     * unused (scanLeft less the shares of the groups after it).  Once a copy
     * is found and its Xref: loaded, a group after it that the Xref does not
     * name is skipped: not scanned, its share left to the groups after it
     * (scanLeft is not touched).  A group it names is looked up at its
     * numbers first (FindCanceledMsgAt(), two at most) and scanned only if
     * none is the article.  Every group before the copy that had no copy
     * found is looked up at its numbers once if the Xref names it (also one
     * searched to its end: a copy may have been stored after its range was
     * read); one searched in part that the Xref does not name no longer
     * counts as searched in part.
     */
    CancelOverErrors = 0;
    glen = (groups != NULL) ? strlen(groups) : 0;
    bzero(&xs, sizeof(xs));
    cg = cancelGroups(conn, groups, &nAlloc, &ng);
#ifdef SQLITE_READER_ENABLED
    if (DOpts.ReaderOverLive) {
	for (i = 0; i < ng; ++i) {
	    OverStorePoint point;
	    char digest[65];
	    artno_t number;
	    const char *w;
	    const char *name = cg[i].cg_Name;
	    int status = OvSqliteCancelTarget(name, cmd[1], &number, digest, &point);

	    if (status < 0) {
		OvWriterCancel(conn, -1, NULL, NULL, NULL);
		break;
	    }
	    if (status)
		++validGroups;
	    if (status == 1)
		OvWriterCancel(conn, 0, name, NULL, cmd[1]);
	    if (status != 2)
		continue;
	    ++count;
	    if (canLockDecide(NULL, number, ckey, &w, &point) > 0) {
		OvWriterCancel(conn, number, name, digest, cmd[1]);
		if (!executed++)
		    whyExec = w;
	    } else if (!refused++) {
		whyRefused = w;
	    }
	}
	goto scanned;
    }
#endif
    for (i = 0; i < ng; ++i) {
	if ((cg[i].cg_Need = CancelScanSize(cg[i].cg_Name, &cg[i].cg_Beg, &cg[i].cg_End)) >= 0)
	    ++validGroups;
    }
    reserved = cancelShares(conn, cg, ng, scanLeft);

    for (i = 0; i < ng; ++i) {
	CancelGroup *g = &cg[i];
	OverInfo *ov = NULL;
	artno_t artNo = -1;
	artno_t allowed;
	artno_t left;
	artno_t n;
	int nn;
	int loaded;
	int j;

	if (g->cg_Need < 0) {
	    g->cg_State = CGS_DONE;	/* not in the active file */
	    continue;
	}
	if (g->cg_Need == 0) {
	    /*
	     * Empty when the cancel began: nothing to scan, but a copy may
	     * have been stored since (another feed process): with a loaded
	     * Xref it is looked up by number, now or once a copy is found.
	     */
	    g->cg_State = CGS_EMPTY;
	    if (xs.xs_N > 0) {
		g->cg_State = CGS_DONE;
		if ((ov = cancelXrefCopy(&xs, g->cg_Name, cmd[1], &n, &nn)) != NULL) {
		    g->cg_Found = 1;
		    cancelCopy(ov, n, ckey, &count, &executed, &refused, &whyExec, &whyRefused);
		}
	    }
	    continue;
	}
	reserved -= g->cg_Share;
	allowed = scanLeft - reserved;
	g->cg_State = CGS_DONE;
	if (xs.xs_N > 0 &&
	    (ov = cancelXrefCopy(&xs, g->cg_Name, cmd[1], &artNo, &nn)) == NULL &&
	    nn < 0)
	    continue;	/* not in its Xref: same-Message-ID articles not looked for */
	if (ov == NULL) {
	    left = allowed;
	    ov = FindCanceledMsg(g->cg_Name, cmd[1], &artNo, &left, g->cg_Beg, g->cg_End);
	    if (left < 0) {
		scanLeft -= allowed;
		g->cg_State = CGS_PART;
	    } else {
		scanLeft -= allowed - left;
	    }
	}
	if (ov == NULL)
	    continue;
	g->cg_Found = 1;

	/*
	 * A copy: its Xref: is read before it is cancelled (the header goes
	 * with it), until one copy has an Xref:.  Then every group before
	 * this one that is in the active file and had no copy found is
	 * looked up by number, once: one searched in part, one empty when
	 * the cancel began, and one searched to its end too, as a copy may
	 * have been stored in it after its range was read (another feed
	 * process).  One searched in part that the Xref does not name no
	 * longer counts as such; the others keep their state.  The groups
	 * after it are skipped or looked up by number before they are
	 * scanned.  The copy with that Xref: is itself cancelled last, below.
	 */
	loaded = 0;
	if (xs.xs_N == 0) {
	    if (cancelXrefLoad(conn, &xs, ov, artNo))
		loaded = 1;
	    else
		cancelXrefFree(conn, &xs);
	}
	if (loaded) {
	    xrefOv = ov;
	    xrefNo = artNo;
	    xrefDepth = allowed - left;
	    xrefGroup = i;
	} else {
	    cancelCopy(ov, artNo, ckey, &count, &executed, &refused, &whyExec, &whyRefused);
	}
	for (j = 0; loaded && j < i; ++j) {
	    if (cg[j].cg_Need < 0 || cg[j].cg_Found)
		continue;
	    if ((ov = cancelXrefCopy(&xs, cg[j].cg_Name, cmd[1], &n, &nn)) != NULL) {
		cg[j].cg_State = CGS_DONE;
		cg[j].cg_Found = 1;
		cancelCopy(ov, n, ckey, &count, &executed, &refused, &whyExec, &whyRefused);
	    } else if (cg[j].cg_State == CGS_EMPTY ||
		(cg[j].cg_State == CGS_PART && nn < 0)) {
		cg[j].cg_State = CGS_DONE;	/* not here, or not by number */
	    }
	}
    }
    /*
     * When a group could not be searched, or a copy not be marked, the cancel
     * comes again (D-787).  Then the copy whose Xref: has the numbers of the
     * others stays: without it a copy deep in a big group would not be found.
     * But only if the next lookup is sure to find it: its share can be smaller
     * then, as a group with an index that could not be used (cg_Need 0 here)
     * needs one too.  And not for a Supersedes, which is not run again.
     */
    if (xrefOv != NULL && CancelOverErrors && SupersedeBy == NULL) {
	for (i = 0; i < ng; ++i) {
	    if (cg[i].cg_Need == 0 && cg[i].cg_End >= cg[i].cg_Beg)
		cg[i].cg_Need = cg[i].cg_End - cg[i].cg_Beg + 1;
	}
	cancelShares(conn, cg, ng, CANCEL_MSGID_SCAN);
	if (xrefDepth > cg[xrefGroup].cg_Share)
	    xrefGroup = -1;
    } else {
	xrefGroup = -1;
    }
    if (xrefGroup >= 0) {
	++count;
	if (refused++ == 0)
	    whyRefused = "not done, error in another group";
	PutOverInfo(xrefOv);
    } else if (xrefOv != NULL) {
	cancelCopy(xrefOv, xrefNo, ckey, &count, &executed, &refused, &whyExec, &whyRefused);
    }
    for (i = 0; i < ng; ++i) {
	if (cg[i].cg_State == CGS_PART && partly++ == 0)
	    firstPart = cg[i].cg_Name;
    }
    if (partly > 0)
	cancelLookupStopped(ctl, cmd[1], partly, firstPart);
#ifdef SQLITE_READER_ENABLED
scanned:
#endif
    cancelXrefFree(conn, &xs);
    if (cg != NULL)
	zfree(&conn->co_MemPool, cg, nAlloc * sizeof(CancelGroup));
    for (ptr = groups; ptr != NULL && ptr < groups + glen; ++ptr) {
	if (*ptr == 0)
	    *ptr = ',';		/* cancelGroups() split the list */
    }

    /*
     * If we could not find the article anywhere and if at least one of the
     * groups is valid, the cancel goes into the pre-cancel cache and the
     * article is cancelled if it comes in later on.  That skips the
     * Cancel-Lock check, so it is only done with readercanlock all; under
     * the other modes such early cancels are dropped, as INN does.
     *
     * A cancel whose lookup stopped at the limit (CANCEL_MSGID_SCAN) before
     * it found the target is handled the same way, but its reason says
     * "lookup limit reached": the target may be here, beyond the limit.  The
     * pre-cancel entry is still made under readercanlock all, as for any
     * target not found: it only refuses a copy fed later, which that mode
     * would cancel anyway, and does not touch an article already here.
     *
     * So is one for which the overview index of a group could not be used
     * (CancelOverErrors): the target may be in that group.  The feed answers
     * such a cancel with 400, and it is offered again (D-787); a Supersedes
     * is not run again.  The control log ends with "processing failed".
     */

    if (count == 0) {
	const char *notFound = CancelOverErrors ?
	    "target not found, an overview index cannot be used" : (partly > 0) ?
	    "lookup limit reached" : "target not here yet";

	if (validGroups && mode == CANLOCK_ALL) {
#ifdef SQLITE_READER_ENABLED
	    if (DOpts.ReaderOverLive)
		OvWriterCancel(conn, 0, NULL, NULL, cmd[1]);
	    else
#endif
		EnterCancelCache(cmd[1]);
	    snprintf(whyBuf, sizeof(whyBuf), "%s, pre-cancel cached",
		notFound);
	    why = whyBuf;
	} else if (validGroups) {
	    snprintf(whyBuf, sizeof(whyBuf),
		"%s, %s (%s)", notFound,
		(CancelOverErrors && SupersedeBy == NULL) ? "not done" : "dropped", opt);
	    why = whyBuf;
	} else {
	    why = "no valid groups, nothing canceled";
	}
    } else if (refused == 0) {
	why = whyExec;
    } else if (executed == 0) {
	why = whyRefused;
    } else {
	/* some copies passed their check and some did not */
	snprintf(whyBuf, sizeof(whyBuf), "partly executed (%s; %d of %d %s)",
	    whyExec, refused, count, whyRefused);
	why = whyBuf;
    }
    if (mode != CANLOCK_ALL)
	logit((executed > 0 && refused == 0) ? LOG_INFO : LOG_NOTICE,
	    "%s: %s, %d item(s)", cancelWhat(what, sizeof(what), cmd[1]), why,
	    executed);
    if (DebugOpt)
	printf("CtlCancel %s: %s, %d items found: %s\n", cmd[1], why, count, safestr(groups, ""));
    if (ctl->ct_LogFo) {
	fprintf(ctl->ct_LogFo, ">> control %s, %d items found, %s\n",
	    kind, count, why);
    }
    return(CancelOverErrors ? "an overview index cannot be used\n" : NULL);
}

/*
 * CtlStatusChange() - what a newgroup or checkgroups whose flag is 'y' or 'm' does
 * to the status (S) of a group that exists, rec being its record: 1 the status
 * becomes the flag, 0 it says the same already, -1 it stays as it is.  Only y and m
 * change into each other: n, x, j and "=group" were set on this server (D-473,
 * D-479), and "ym" is m (diablo-files(5)).  A group without a status gets the flag
 * (LIST ACTIVE shows it as n).  The status is copied to status (size bytes) for the
 * log.
 */
static int
CtlStatusChange(const char *rec, int recLen, char flag, char *status, int size)
{
    int len = 0;
    const char *p = KPDBGetField(rec, recLen, "S", &len, NULL);
    char now = 'y';
    int local = 0;
    int i;

    if (p == NULL)
	len = 0;
    for (i = 0; i < len; ++i) {
	if (p[i] == 'm')
	    now = 'm';
	else if (p[i] != 'y')
	    local = 1;
    }
    if (len >= size)
	len = size - 1;
    if (len > 0)
	memcpy(status, p, len);
    status[len] = 0;
    if (local)
	return(-1);
    return(len == 0 || now != flag);
}

/*
 * NEWGROUP -
 */

/*
 * CtlNewGroup() and CtlRmGroup() return NULL when the message was carried out or
 * there was nothing to do: the group was made, changed or removed, or an rmgroup
 * found no such group.  The control log, and the mail of a mail line, then end
 * with ">> processing completed ok".  For an illegal group name, and when a new
 * group cannot be made as its name is too long for the reader's files, they
 * return a text, and log and mail end with ">> processing failed" (D-766).
 */
const char *
CtlNewGroup(Connection *conn, Control *ctl, const char **cmd, const char *body, int bodyLen)
{
    const char *flags = "y";
    const char *rec;
    int recLen;
    char *moderator = NULL;
    char *description = NULL;
    int cmd1Len = strlen(cmd[1]);
    int isNew = 0;
    int hasCts = 0;
    char status[MAXGNAME + 1];		/* "=" and a group name */

    if (ValidGroupName(cmd[1]) < 0) {
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Newgroup: Illegal newsgroup name\n");
	return("newgroup: illegal newsgroup name\n");
    }
    /*
     * cmd[2] may be NULL, 'y', or 'm'.
     */
    if (cmd[2] && cmd[2][0] == 'm')
	flags = "m";

    /*
     * Read and lock the record.  If the record does not exist, create a new
     * record (and lock that).
     */

    rec = KPDBReadRecord(KDBActive, cmd[1], KP_LOCK, &recLen);
    if (rec == NULL) {
	const char *why;

	/*
	 * A group whose files the reader layout cannot name is not made
	 * (D-334; RFC 5537 section 5.1: an agent may decline any control
	 * message).  An existing one is still changed below.
	 */
	if ((why = HierGroupNameTooLong(cmd[1], &DOpts.ReaderGroupHashMethod)) != NULL) {
	    logit(LOG_NOTICE, "newgroup %s not made: %s", cmd[1], why);
	    if (ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> Newgroup: group %s not created: %s\n", cmd[1], why);
	    return("newgroup: group not created\n");
	}
	/*
	 * Create if absent (D-254): the group may have been made, and
	 * numbered, since the read above.  Then it is the existing group
	 * below (locked): NB and NE stay.
	 */
	if (KPDBCreate(KDBActive, cmd[1], "NB", "0000000001", KP_LOCK) == 0) {
	    KPDBWrite(KDBActive, cmd[1], "NE", "0000000000", KP_LOCK_CONTINUE);
	    isNew = 1;
	} else {
	    rec = KPDBReadRecord(KDBActive, cmd[1], 0, &recLen);
	}
    }
    if (rec != NULL) {
	if (KPDBGetField(rec, recLen, "CTS", NULL, NULL) != NULL)
	    hasCts = 1;
    }

    /*
     * Look for:  'For your newsgroups file:', next line: 'groupname comment'
     * Look for:  'Group submission address: moderator_email'
     */

    {
	int i;
	int l = 0;
	int lookFor = 0;
	int alone = 0;		/* saw a line with the name alone */

	for (i = 0; i < bodyLen; i = l) {
	    for (l = i; l < bodyLen && body[l] != '\n'; ++l)
		;
	    if (l < bodyLen)
		++l;
	    if (strncmp(body + i, "For your newsgroups file:", 25) == 0) {
		lookFor = 5;
		alone = 0;
	    }
	    if (moderator == NULL && strncmp(body + i, "Group submission address:", 25) == 0)
		moderator = zallocStrTrim(&conn->co_MemPool, body + i + 25, l - i - 25);
	    if (lookFor && description == NULL) {
		int e = l;	/* the end of the line without blanks */

		--lookFor;
		while (e > i && isspace((unsigned char)body[e - 1]))
		    --e;
		if (e - i >= cmd1Len && strncmp(body + i, cmd[1], cmd1Len) == 0) {
		    if (e - i == cmd1Len)
			alone = 1;
		    else if (body[i + cmd1Len] == ' ' || body[i + cmd1Len] == '\t')
			description = zallocStrTrim(&conn->co_MemPool, body + i + cmd1Len, e - i - cmd1Len);
		} else if (alone && e == i) {
		    lookFor = 0;	/* an empty line behind it ends the list */
		}
	    }
	}
    }

    if (moderator) {
	SanitizeString(moderator);
	KPDBWriteEncode(KDBActive, cmd[1], "M", moderator, KP_LOCK_CONTINUE);
    }
    if (description) {
	SanitizeDescString(description);
	if (description[0])
	    KPDBWriteEncode(KDBActive, cmd[1], "GD", description, KP_LOCK_CONTINUE);
    }

    {
	/*
	 * add creation-time-stamp and last-modified-time-stamp
	 * for group.
	 */
	char tsBuf[64];

	sprintf(tsBuf, "%08x", (int)time(NULL));
	if (hasCts == 0)
	    KPDBWrite(KDBActive, cmd[1], "CTS", tsBuf, KP_LOCK_CONTINUE);
	KPDBWrite(KDBActive, cmd[1], "LMTS", tsBuf, KP_LOCK_CONTINUE);
    }

    if (isNew == 0 &&
	(rec = KPDBReadRecord(KDBActive, cmd[1], 0, &recLen)) != NULL &&
	CtlStatusChange(rec, recLen, flags[0], status, sizeof(status)) < 0) {
	KPDBUnlock(KDBActive, rec);
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Newgroup: Group %s keeps its status %s, not changed to %s\n", cmd[1], status, flags);
	flags = status;
    } else {
	KPDBWrite(KDBActive, cmd[1], "S", flags, KP_UNLOCK);
    }

    if (ctl->ct_LogFo) {
	if (isNew) {
	    fprintf(ctl->ct_LogFo, ">> Newgroup: Created new group %s flags=%s\n",
		cmd[1], 
		flags
	    );
	} else {
	    fprintf(ctl->ct_LogFo, 
		">> Newgroup: updated group %s flags=%s moderator=%s description=%s\n",
		cmd[1], 
		flags,
		(moderator ? moderator : "no chg"),
		(description ? description : "no chg")
	    );
	}
    }
    zfreeStr(&conn->co_MemPool, &moderator);	/* after the log line */
    zfreeStr(&conn->co_MemPool, &description);
    return(NULL);
}

const char *
CtlRmGroup(Connection *conn, Control *ctl, const char **cmd, const char *body, int bodyLen)
{
    const char *rec;
    int recLen;

    if (ValidGroupName(cmd[1]) < 0) {
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Rmgroup: Illegal newsgroup name\n");
	return("rmgroup: illegal newsgroup name\n");
    }

    /*
     * Note that the record isn't locked in this case.
     */

    if ((rec = KPDBReadRecord(KDBActive, cmd[1], 0, &recLen)) != NULL) {
	KPDBDelete(KDBActive, cmd[1]);
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> RmGroup: Deleted group %s\n", cmd[1]);
    } else {
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Rmgroup: group %s does not exist\n", cmd[1]);
    }
    return(NULL);
}

/*
 * checkgroups, as INN documents control.ctl and docheckgroups.
 *
 *	The sender is the address of Sender: (else From:), reduced to one address in
 *	lower case as INN's controlchan does.  Every checkgroups (or "all") line of
 *	dcontrol.ctl whose <from> matches it is used, not only the last one; a line
 *	with an action this does not know is ignored.  The lines are taken from the
 *	last to the first, and a line acts on the groups that match its <newsgroups>
 *	pattern and the pattern of no later line that was used, so that a later line
 *	wins:
 *
 *	    doit, verify-*		the groups are checked (below).  A verify line
 *					whose signature is missing or bad is skipped,
 *					as if it were not there.  One whose signature
 *					cannot be checked (no pgpverify, its exit
 *					status 2) leaves its groups alone, as a log
 *					line does.  So does a verify- line that names
 *					a version 3 (PGP 2.x) key by its fingerprint,
 *					and an answer of pgpverify without a
 *					fingerprint or with lines that are no names
 *					(PGPSignerMatches()).
 *	    dgpverify			not implemented: leaves its groups alone.
 *	    drop			the groups are left out of the list, so that
 *					a group of them that exists is removed by an
 *					earlier doit line that covers it.
 *	    log, mail			nothing is changed; the lines of the message
 *					for the groups are written to the control log
 *					(and mailed with mail).
 *
 *	A line's =xxx log gets what that line does.  INN 2.7's docheckgroups also
 *	removes a group that a later line covers; this follows INN's documentation
 *	and leaves it.
 *
 *	The arguments of the message limit it to a scope (D-472; RFC 5537 section
 *	5.2.3, CgParseScope()): with "checkgroups de !de.alt" every line acts only on
 *	groups of de.* that are not in de.alt.*.  A group outside the scope is left
 *	alone, whether the message lists it or not.  Without a hierarchy among the
 *	arguments the message covers the hierarchies of the groups it lists.
 *
 *	A check is INN's docheckgroups.  The body has 'groupname description' lines
 *	(a description with "(Moderated)" is a moderated group), and every group in
 *	it that the line acts on is checked against the active file.  The description
 *	is optional (RFC 5537 section 4.2): a line with the name alone says that the
 *	group exists, and one that does keeps its description and its moderated flag:
 *
 *	    - the description of a group that exists is updated;
 *	    - the moderated flag of a group that exists is corrected; any other status
 *	      (n, x, j, =group) was set on this server and stays (CtlStatusChange());
 *	    - a group that is missing is created (an addition);
 *	    - a group of a top-level hierarchy of the checked groups that is in the
 *	      scope, matches the pattern, no later line's pattern and is not in the
 *	      list is removed (a removal).
 *
 *	An addition or a flag correction is only made where a newgroup of that group
 *	from the sender would be executed, and a removal only where an rmgroup would
 *	(D-200): the last newgroup (rmgroup) or "all" line of dcontrol.ctl that matches
 *	the sender and the group, as ParseControl() finds it for a newgroup
 *	(CtlFromMatches(); "break" ends the scan),
 *	must be doit or verify-<key>; verify-<key> only when the checkgroups line was
 *	verified with that key; no such line, drop, log, mail and dgpverify allow
 *	nothing.  So "newgroup:*:*:drop" also stops checkgroups from creating groups.
 *	The changes that are not allowed are written to the control log as the
 *	dgrpctl commands that make them.  (INN's controlchan does not look at the
 *	newgroup and rmgroup lines for a checkgroups.)
 *
 *	The descriptions are always updated.  The additions, flag corrections (status
 *	changes) and removals are only made when no limit is exceeded; beyond that they
 *	are written to the control log as the dgrpctl commands that make them, and not
 *	made.  (In those commands the group and the description are in single quotes,
 *	DgrpctlArgs(): the admin runs them in a shell.)  A limit is a line of INN's
 *		/maxdocheckgroups/:<from>:<newsgroups>:<number>
 *	each change of a group counts for the last such line that matches the sender
 *	and the group; the default is 10.  A leftover "maxcheckgroups:" line, the
 *	spelling main had before /maxdocheckgroups/ (never in a release), is logged
 *	and not used (D-438).
 *
 *	A group that matches a line of the file "localgroups" (path_lib, one group or
 *	wildcard per line, '#' comments) is left alone: its description and flag are
 *	not changed, it is not created and never removed.  The descriptions of groups
 *	that the message does not list are never touched, removed or not.
 */

#define CG_MAXDOCHECKGROUPS	10
#define CG_MAXLINE		512

#define CGR_CHECK	1	/* doit, verify-*, dgpverify */
#define CGR_DROP	2	/* drop */
#define CGR_REPORT	3	/* log, mail */

typedef struct CgRule {
    char *cr_Groups;
    char *cr_Verify;		/* the key of verify-<key>, or NULL */
    char *cr_Log;		/* the line's =xxx log, or NULL */
    int   cr_Kind;
    int   cr_Flags;		/* CTF_PGPVERIFY, CTF_DGPVERIFY, CTF_MAIL */
    const char *cr_Signer;	/* pgpverify's answer once the verify- line accepted it (CgRun()), else NULL */
} CgRule;

typedef struct CgLimit {
    char *cl_Groups;
    int   cl_Max;
} CgLimit;

typedef struct CgEnt {
    char *ce_Group;
    char *ce_Desc;
    char  ce_Flags;		/* 'y' or 'm' */
    char  ce_Alone;		/* the name alone: a group that exists stays as it is */
    char  ce_Ok;		/* a newgroup of it would be executed */
} CgEnt;

#define CGG_ALL		0
#define CGG_NEWGROUP	1
#define CGG_RMGROUP	2

/*
 * A newgroup, rmgroup or "all" line of dcontrol.ctl whose <from> matches the
 * checkgroups sender: what a newgroup or rmgroup from that sender would do.
 */
typedef struct CgGrpRule {
    int   gr_Type;		/* CGG_* */
    char *gr_Groups;
    char *gr_Verify;		/* the key of the last verify-<key>, or NULL */
    int   gr_Flags;		/* CTF_EXECUTE, CTF_DROP, CTF_PGPVERIFY, CTF_DGPVERIFY, CTF_BREAK */
} CgGrpRule;

/*
 * The scope of a checkgroups: the names in its Control: header (CgParseScope()).
 * Each group of the message and of the active file is compared with all of them, so
 * their number is limited: the sender chooses it, and the feed process takes no
 * other article meanwhile.  None of the 2,213 messages of an archive of
 * control.checkgroups names more than 2; the Big 8 in one message would be 8.
 */
#define CG_MAXSCOPE		64

typedef struct CgScope {
    int   sc_Count;		/* 0: no scope, every group is in it */
    struct {
	const char *sn_Name;	/* in the Control: value, not 0-terminated */
	int   sn_Len;
	int   sn_Not;		/* with "!" */
    } sc_Names[CG_MAXSCOPE];
} CgScope;

static int
CgCompare(const void *a, const void *b)
{
    return(strcmp(((const CgEnt *)a)->ce_Group, ((const CgEnt *)b)->ce_Group));
}

/*
 * CgSenderAddr() - the sender as the lines of dcontrol.ctl are matched against it,
 * made as INN's controlchan (cleanaddr) makes it from Sender: or From:: the
 * comment, from the first '(' to the last ')' with the white space around it,
 * is removed; of a <...> the text from the last '<' before the last '>' to
 * that '>' is taken; every character but letters, digits and -+_.@% becomes
 * '_', a leading '-' too; lower case.  The result is malloc()ed, NULL when out
 * of memory.
 */
static char *
CgSenderAddr(const char *hdr)
{
    char *tmp;
    char *buf;
    const char *lp;
    const char *rp;
    const char *b;
    const char *e;
    int n = 0;

    if ((tmp = strdup(hdr ? hdr : "")) == NULL)
	return(NULL);
    if ((buf = malloc(strlen(tmp) + 1)) == NULL) {
	free(tmp);
	return(NULL);
    }
    {
	char *open = strchr(tmp, '(');
	char *close = open ? strrchr(open, ')') : NULL;

	if (open && close) {
	    while (open > tmp && (open[-1] == ' ' || open[-1] == '\t'))
		--open;
	    ++close;
	    while (*close == ' ' || *close == '\t')
		++close;
	    memmove(open, close, strlen(close) + 1);
	}
    }
    b = tmp;
    e = tmp + strlen(tmp);
    if ((rp = strrchr(tmp, '>')) != NULL) {
	for (lp = rp; lp > tmp && lp[-1] != '<'; --lp)
	    ;
	if (lp > tmp) {
	    b = lp;
	    e = rp;
	}
    }
    for (; b < e; ++b) {
	int c = (uint8)*b;

	if (!isalnum(c) && strchr("-+_.@%", c) == NULL)
	    c = '_';
	if (n == 0 && c == '-')
	    c = '_';
	buf[n++] = tolower(c);
    }
    buf[n] = 0;
    free(tmp);
    return(buf);
}

/*
 * The <from> pattern of a line matches the sender's address (lower case both).
 */
static int
CgSenderMatches(const char *pat, const char *addr)
{
    char lpat[256];
    int i;

    for (i = 0; pat[i] && i < (int)sizeof(lpat) - 1; ++i)
	lpat[i] = tolower((int)(uint8)pat[i]);
    lpat[i] = 0;
    return(pat[i] == 0 && WildOrCmp(lpat, addr) == 0);
}

/*
 * The checkgroups lines and the limits of dcontrol.ctl that match the sender's
 * address, in file order.  A line with an action it does not know is ignored,
 * with a warning, as INN does.  A matching line with "break" ends the scan, as in
 * ParseControl().  Returns -1 when memory runs out (nothing is returned then).
 */
static int
CgReadRules(const char *addr, CgRule **prules, int *pnRules, CgLimit **plimits, int *pnLimits)
{
    FILE *fi = fopen(PatLibExpand(DControlCtlPat), "r");
    char buf[256];
    CgRule *rules = NULL;
    CgLimit *limits = NULL;
    int nRules = 0;
    int nLimits = 0;
    int failed = 0;
    int tooLong;
    int i;

    while (fi != NULL && !failed && ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	char *smsg;
	char *sfrom;
	char *sgroups;
	char *saction;
	int isLimit;

	if (tooLong)
	    continue;		/* ParseControl() logs it */
	if (buf[0] == '\n' || buf[0] == '#' ||
	    (smsg = strtok(buf, ":\n")) == NULL ||
	    smsg[0] == '#'
	) {
	    continue;
	}
	if ((sfrom = strtok(NULL, ":\n")) == NULL ||
	    (sgroups = strtok(NULL, ":\n")) == NULL ||
	    (saction = strtok(NULL, ":\n")) == NULL
	) {
	    continue;
	}
	if (strcasecmp(smsg, "maxcheckgroups") == 0) {
	    /* removed before 7.0 (D-438): the default or a /maxdocheckgroups/ limit applies */
	    logit(LOG_ERR, "dcontrol.ctl: maxcheckgroups: lines are no longer read, the line for %s is ignored: use /maxdocheckgroups/",
		sgroups);
	    continue;
	}
	isLimit = (strcasecmp(smsg, "/maxdocheckgroups/") == 0);
	if (!isLimit && strcmp(smsg, "all") != 0 && strcasecmp(smsg, "checkgroups") != 0)
	    continue;
	if (!CgSenderMatches(sfrom, addr))
	    continue;

	if (isLimit) {
	    long v = strtol(saction, NULL, 10);
	    CgLimit *nl;

	    if (v < 0 || v >= 100000000)
		continue;
	    if ((nl = realloc(limits, (nLimits + 1) * sizeof(CgLimit))) == NULL) {
		failed = 1;
		break;
	    }
	    limits = nl;
	    if ((limits[nLimits].cl_Groups = strdup(sgroups)) == NULL) {
		failed = 1;
		break;
	    }
	    limits[nLimits].cl_Max = (int)v;
	    ++nLimits;
	} else {
	    CgRule r;
	    CgRule *nr;
	    char *a;
	    char *logName = NULL;
	    int check = 0;
	    int drop = 0;
	    int brk = 0;
	    int known = 0;
	    int unknown = 0;

	    memset(&r, 0, sizeof(r));
	    for (a = strtok(saction, ",\n"); a; a = strtok(NULL, ",\n")) {
		char *logFile;

		if ((logFile = strchr(a, '=')) != NULL)
		    *logFile++ = 0;
		if (strcmp(a, "doit") == 0) {
		    check = known = 1;
		} else if (strcmp(a, "drop") == 0) {
		    drop = known = 1;
		} else if (strcmp(a, "log") == 0) {
		    known = 1;
		} else if (strcmp(a, "mail") == 0) {
		    r.cr_Flags |= CTF_MAIL;
		    known = 1;
		} else if (strcmp(a, "break") == 0) {
		    brk = 1;
		} else if (strncmp(a, "verify-", 7) == 0 && a[7]) {
		    check = known = 1;
		    r.cr_Flags |= CTF_PGPVERIFY;
		    free(r.cr_Verify);
		    if ((r.cr_Verify = strdup(a + 7)) == NULL)
			failed = 1;
		} else if (strcmp(a, "dgpverify") == 0) {
		    check = known = 1;
		    r.cr_Flags |= CTF_DGPVERIFY;
		} else {
		    logit(LOG_ERR, "dcontrol.ctl: unknown action \"%s\", checkgroups line for %s ignored",
			a, sgroups);
		    unknown = 1;
		}
		if (logFile)
		    logName = logFile;
	    }
	    if (!failed && known && !unknown) {
		r.cr_Kind = drop ? CGR_DROP : check ? CGR_CHECK : CGR_REPORT;
		r.cr_Groups = strdup(sgroups);
		if (logName)
		    r.cr_Log = strdup(logName);
		if (r.cr_Groups == NULL || (logName && r.cr_Log == NULL) ||
		    (nr = realloc(rules, (nRules + 1) * sizeof(CgRule))) == NULL
		) {
		    failed = 1;
		} else {
		    rules = nr;
		    rules[nRules++] = r;
		    memset(&r, 0, sizeof(r));
		}
	    }
	    free(r.cr_Groups);
	    free(r.cr_Verify);
	    free(r.cr_Log);
	    if (brk)
		break;
	}
    }
    if (fi != NULL)
	fclose(fi);
    if (failed) {
	for (i = 0; i < nRules; ++i) {
	    free(rules[i].cr_Groups);
	    free(rules[i].cr_Verify);
	    free(rules[i].cr_Log);
	}
	for (i = 0; i < nLimits; ++i)
	    free(limits[i].cl_Groups);
	free(rules);
	free(limits);
	rules = NULL;
	limits = NULL;
	nRules = nLimits = 0;
    }
    *prules = rules;
    *pnRules = nRules;
    *plimits = limits;
    *pnLimits = nLimits;
    return(failed ? -1 : 0);
}

static void
CgFreeGrpRules(CgGrpRule *grules, int nGrules)
{
    int i;

    for (i = 0; i < nGrules; ++i) {
	free(grules[i].gr_Groups);
	free(grules[i].gr_Verify);
    }
    free(grules);
}

/*
 * The newgroup, rmgroup and "all" lines of dcontrol.ctl that match the sender
 * (the From: header and the sender's address addr), in file order, with their
 * actions read as ParseControl() reads them.  The <from> pattern is matched as
 * for a real newgroup or rmgroup (CtlFromMatches()), so "would be executed" is
 * what a newgroup from this sender would get.  Returns -1 when memory runs out
 * (nothing is returned then).
 */
static int
CgReadGrpRules(const char *from, const char *addr, CgGrpRule **pgrules, int *pnGrules)
{
    FILE *fi = fopen(PatLibExpand(DControlCtlPat), "r");
    char buf[256];
    int tooLong;
    CgGrpRule *grules = NULL;
    int nGrules = 0;
    int failed = 0;

    while (fi != NULL && !failed && ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	char *smsg;
	char *sfrom;
	char *sgroups;
	char *saction;
	char *a;
	CgGrpRule g;
	CgGrpRule *ng;

	if (tooLong)
	    continue;		/* ParseControl() logs it */
	if (buf[0] == '\n' || buf[0] == '#' ||
	    (smsg = strtok(buf, ":\n")) == NULL ||
	    smsg[0] == '#'
	) {
	    continue;
	}
	if ((sfrom = strtok(NULL, ":\n")) == NULL ||
	    (sgroups = strtok(NULL, ":\n")) == NULL ||
	    (saction = strtok(NULL, ":\n")) == NULL
	) {
	    continue;
	}
	memset(&g, 0, sizeof(g));
	if (strcmp(smsg, "all") == 0)
	    g.gr_Type = CGG_ALL;
	else if (strcasecmp(smsg, "newgroup") == 0)
	    g.gr_Type = CGG_NEWGROUP;
	else if (strcasecmp(smsg, "rmgroup") == 0)
	    g.gr_Type = CGG_RMGROUP;
	else
	    continue;
	if (from == NULL || !CtlFromMatches(sfrom, from, addr, saction))
	    continue;
	for (a = strtok(saction, ",\n"); a; a = strtok(NULL, ",\n")) {
	    char *eq;

	    if ((eq = strchr(a, '=')) != NULL)
		*eq = 0;
	    if (strcmp(a, "doit") == 0) {
		g.gr_Flags |= CTF_EXECUTE;
	    } else if (strcmp(a, "break") == 0) {
		g.gr_Flags |= CTF_BREAK;
	    } else if (strcmp(a, "drop") == 0) {
		g.gr_Flags &= ~CTF_EXECUTE;
		g.gr_Flags |= CTF_DROP;
	    } else if (strncmp(a, "verify-", 7) == 0) {
		g.gr_Flags |= CTF_PGPVERIFY;
		if ((g.gr_Flags & CTF_DROP) == 0)
		    g.gr_Flags |= CTF_EXECUTE;
		free(g.gr_Verify);
		if ((g.gr_Verify = strdup(a + 7)) == NULL)
		    failed = 1;
	    } else if (strcmp(a, "dgpverify") == 0) {
		g.gr_Flags |= CTF_DGPVERIFY;
		if ((g.gr_Flags & CTF_DROP) == 0)
		    g.gr_Flags |= CTF_EXECUTE;
	    }
	}
	if (!failed && (g.gr_Groups = strdup(sgroups)) != NULL &&
	    (ng = realloc(grules, (nGrules + 1) * sizeof(CgGrpRule))) != NULL
	) {
	    grules = ng;
	    grules[nGrules++] = g;
	} else {
	    free(g.gr_Groups);
	    free(g.gr_Verify);
	    failed = 1;
	}
    }
    if (fi != NULL)
	fclose(fi);
    if (failed) {
	CgFreeGrpRules(grules, nGrules);
	grules = NULL;
	nGrules = 0;
    }
    *pgrules = grules;
    *pnGrules = nGrules;
    return(failed ? -1 : 0);
}

/*
 * A newgroup (type CGG_NEWGROUP) or rmgroup (CGG_RMGROUP) of the group from the
 * sender would be executed, as ParseControl() decides it: its last matching line
 * is doit, or verify-<key> that accepts the key that signed the checkgroups, the
 * signer the checkgroups line (rule) was verified with (PGPSignerAccepted(), the
 * rules of PGPSignerMatches()).  So verify-<name> and verify-<fingerprint> lines
 * count as the same key when each accepts that signer.  dgpverify is never
 * verified for a checkgroups.
 */
static int
CgGrpAllowed(const CgGrpRule *grules, int nGrules, int type, const char *group, const CgRule *rule)
{
    const CgGrpRule *last = NULL;
    int i;

    for (i = 0; i < nGrules; ++i) {
	if (grules[i].gr_Type != CGG_ALL && grules[i].gr_Type != type)
	    continue;
	if (WildOrCmp(grules[i].gr_Groups, group) != 0)
	    continue;
	last = &grules[i];
	if (last->gr_Flags & CTF_BREAK)
	    break;
    }
    if (last == NULL || (last->gr_Flags & CTF_EXECUTE) == 0)
	return(0);
    if (last->gr_Flags & CTF_DGPVERIFY)
	return(0);
    if (last->gr_Flags & CTF_PGPVERIFY) {
	/* the line accepts the key that signed, however each line names it */
	if (!(rule->cr_Flags & CTF_PGPVERIFY) || rule->cr_Signer == NULL)
	    return(0);
	return(PGPSignerAccepted(last->gr_Verify, rule->cr_Signer));
    }
    return(1);
}

/*
 * The limit that a change of the group counts for: the last /maxdocheckgroups/
 * line that matches it, or nLimits for the default.
 */
static int
CgLimitFor(const CgLimit *limits, int nLimits, const char *group)
{
    int i;

    for (i = nLimits - 1; i >= 0; --i) {
	if (WildOrCmp(limits[i].cl_Groups, group) == 0)
	    return(i);
    }
    return(nLimits);
}

/*
 * The scope of a message (RFC 5537 section 5.2.3) from args, what follows
 * "checkgroups" in its Control: header: names of hierarchies, "!" before one that is
 * left out, and a serial number ("#" and digits), which is not looked at.  The
 * names stay in args.  Returns NULL, or the reason why the scope cannot be used: an
 * argument that is not a group name (StrictGroupName()), such as "!de.alt.*", as
 * what the sender meant to leave out is not known then, or too many names.
 */
static const char *
CgParseScope(const char *args, CgScope *scope)
{
    int len;

    scope->sc_Count = 0;
    for (args += strspn(args, " \t"); *args; args += strspn(args, " \t")) {
	const char *p = args;
	int not = 0;

	len = strcspn(args, " \t");
	args += len;
	if (*p == '#')
	    continue;
	if (*p == '!') {
	    not = 1;
	    ++p;
	    --len;
	}
	if (!StrictGroupName(p, len))
	    return("an argument is not the name of a hierarchy");
	if (scope->sc_Count == CG_MAXSCOPE)
	    return("too many names of hierarchies");
	scope->sc_Names[scope->sc_Count].sn_Name = p;
	scope->sc_Names[scope->sc_Count].sn_Len = len;
	scope->sc_Names[scope->sc_Count].sn_Not = not;
	++scope->sc_Count;
    }
    return(NULL);
}

/*
 * The group is in the scope: it is under a name without "!" and, whatever their
 * order, under none with "!".  A name covers the group of that name and all below
 * it.  Without a name every group is in the scope, with "!" names only none is.
 */
static int
CgInScope(const char *group, const CgScope *scope)
{
    int in = 0;
    int i;

    for (i = 0; i < scope->sc_Count; ++i) {
	const char *p = scope->sc_Names[i].sn_Name;
	int len = scope->sc_Names[i].sn_Len;

	if (*group != *p || strncmp(group, p, len) != 0 ||
	    (group[len] != 0 && group[len] != '.'))
	    continue;
	if (scope->sc_Names[i].sn_Not)
	    return(0);
	in = 1;
    }
    return(in || scope->sc_Count == 0);
}

/*
 * The group is one a line acts on: it matches include, is in the scope of the
 * message, and matches neither exclude (the patterns of the later lines) nor drop
 * (the patterns of later drop lines); NULL is an empty pattern.
 */
static int
CgActsOn(const char *group, const char *include, const char *exclude, const char *drop, const CgScope *scope)
{
    if (WildOrCmp(include, group) != 0)
	return(0);
    if (!CgInScope(group, scope))
	return(0);
    if (exclude && WildOrCmp(exclude, group) == 0)
	return(0);
    if (drop && WildOrCmp(drop, group) == 0)
	return(0);
    return(1);
}

/*
 * Add a pattern to a '|' separated list; -1 when memory runs out.
 */
static int
CgAppend(char **plist, const char *pat)
{
    size_t len = *plist ? strlen(*plist) : 0;
    char *nl = realloc(*plist, len + strlen(pat) + 2);

    if (nl == NULL)
	return(-1);
    sprintf(nl + len, "%s%s", len ? "|" : "", pat);
    *plist = nl;
    return(0);
}

/*
 * The patterns of the file "localgroups" (path_lib), as one '|' separated
 * wildcard in *ppat (NULL for none); -1 when memory runs out.
 */
static int
CgLocalGroups(char **ppat)
{
    FILE *fi = fopen(PatLibExpand("%s/localgroups"), "r");
    char buf[256];
    int r = 0;
    int tooLong;
    int lineNo = 0;

    *ppat = NULL;
    if (fi == NULL)
	return(0);
    while (r == 0 && ConfigGets(buf, sizeof(buf), fi, &tooLong) != NULL) {
	char *g = strtok(buf, " \t\r\n");

	++lineNo;
	if (g == NULL || g[0] == '#')
	    continue;
	if (tooLong) {
	    /* its tail must not be read as a pattern of its own */
	    /* ConfigGets() takes sizeof(buf) - 1 characters before the newline */
	    logit(LOG_ERR, "%s: line %d too long (at most %d characters), ignored",
		PatLibExpand("%s/localgroups"), lineNo, (int)sizeof(buf) - 1);
	    continue;
	}
	r = CgAppend(ppat, g);
    }
    fclose(fi);
    if (r < 0) {
	free(*ppat);
	*ppat = NULL;
    }
    return(r);
}

/*
 * The next 'groupname description' line of the body at *pi: the name in group
 * (MAXGNAME), the cleaned description in *pdesc (in line, CG_MAXLINE; "" when the
 * line has the name alone) and in *pflag 'm' for a line with "(Moderated)", else
 * 'y'.  Of a line too long for line only the end of the description is lost, the
 * group is listed all the same (D-474).  Returns 0 at the end of the body, -1 for a
 * line to skip: also for a word alone that no active group has as its name, when no
 * new group may have it (RFC 5537 section 5.2) or it starts with "--", as every MIME
 * boundary line does.
 */
static int
CgNextLine(const char *body, int bodyLen, int *pi, char *line, char *group, char **pdesc, char *pflag)
{
    int i = *pi;
    int l;
    int n;
    int recLen;
    char *newsgroup;
    char *description;

    if (i >= bodyLen)
	return(0);
    for (l = i; l < bodyLen && body[l] != '\n'; ++l)
	;
    if (l < bodyLen)
	++l;
    *pi = l;
    while (i < l && (body[i] == ' ' || body[i] == '\t'))
	++i;			/* the name is at the start of line, never cut */
    n = l - i;
    if (n >= CG_MAXLINE)
	n = CG_MAXLINE - 1;
    memcpy(line, body + i, n);
    line[n] = 0;
    *pflag = 'y';
    for (n = i; n + 11 <= l; ++n) {
	if (strncmp(body + n, "(Moderated)", 11) == 0)
	    *pflag = 'm';
    }

    if ((newsgroup = strtok(line, " \t\r\n")) == NULL)
	return(-1);
    if (ValidGroupName(newsgroup) < 0)		/* valid group name	*/
	return(-1);
    if (strlen(newsgroup) >= MAXGNAME)
	return(-1);
    if (strchr(newsgroup, '.') == NULL)		/* sanity check 	*/
	return(-1);
    if ((description = strtok(NULL, "\r\n")) == NULL)
	description = newsgroup + strlen(newsgroup);
    description += strspn(description, " \t");	/* blanks only: the name alone */
    if (description[0] == 0 &&
	(strncmp(newsgroup, "--", 2) == 0 || !StrictGroupName(newsgroup, strlen(newsgroup))) &&
	KPDBReadRecord(KDBActive, newsgroup, 0, &recLen) == NULL)
	return(-1);
    strcpy(group, newsgroup);

    /*
     * clean up the description
     */
    SanitizeDescString(description);
    {
	int dl = strlen(description);
	while (*description == ' ' || *description == '\t') {
	    ++description;
	    --dl;
	}
	while (dl > 0 && (description[dl-1] == ' ' || description[dl-1] == '\t')) {
	    description[--dl] = 0;
	}
	if (dl > 255)
	    description[255] = 0;
    }
    *pdesc = description;
    return(1);
}

/*
 * A complete record for a group that did not exist, as CtlNewGroup() makes it.
 * Returns 1 when it made the record, and 0 when the group exists by now (made,
 * and perhaps numbered, since the caller looked): that one is left as it is.
 */
static int
CgCreate(const char *group, char flags, const char *description)
{
    char tsBuf[64];
    char fl[2];

    fl[0] = flags;
    fl[1] = 0;
    sprintf(tsBuf, "%08x", (int)time(NULL));
    if (KPDBCreate(KDBActive, group, "NB", "0000000001", KP_LOCK) != 0) {
	KPDBWrite(KDBActive, group, NULL, NULL, KP_UNLOCK);
	return(0);
    }
    KPDBWrite(KDBActive, group, "NE", "0000000000", KP_LOCK_CONTINUE);
    if (description[0])
	KPDBWriteEncode(KDBActive, group, "GD", description, KP_LOCK_CONTINUE);
    KPDBWrite(KDBActive, group, "CTS", tsBuf, KP_LOCK_CONTINUE);
    KPDBWrite(KDBActive, group, "LMTS", tsBuf, KP_LOCK_CONTINUE);
    KPDBWrite(KDBActive, group, "S", fl, KP_UNLOCK);
    return(1);
}

/*
 * The check of one doit or verify line (see above) for the groups of the message
 * that CgActsOn() takes.  Returns the number of those groups, or -1 when memory
 * runs out (the check stops there).
 *
 * A change counts for its /maxdocheckgroups/ line.
 */
static int
CgCheck(Control *ctl, const char *body, int bodyLen, const char *include, const char *exclude, const char *drop, const CgLimit *limits, int nLimits, const CgRule *rule, const CgGrpRule *grules, int nGrules, const CgScope *scope)
{
    int i;
    int r;
    int pos = 0;
    CgEnt *ents = NULL;
    int nEnts = 0;
    int maxEnts = 0;
    char **hier = NULL;		/* top-level hierarchies of the list */
    int nHier = 0;
    char **gone = NULL;		/* groups to remove */
    int nGone = 0;
    int maxGone = 0;
    int nAdd = 0;
    int nFlags = 0;
    int noAdd = 0;		/* not allowed by the newgroup lines */
    int noFlags = 0;
    char **kept = NULL;		/* removals the rmgroup lines do not allow */
    int noGone = 0;
    int maxKept = 0;
    int *counts = NULL;		/* changes per limit, [nLimits] is the default */
    int shown;			/* the limit for the log line */
    int doit;
    int recOff;
    int recLen;
    int failed = 1;		/* until the end */
    char *local;
    char status[MAXGNAME + 1];	/* "=" and a group name */

    if (CgLocalGroups(&local) < 0)
	return(-1);

    for (;;) {
	char tmp[CG_MAXLINE];
	char newsgroup[MAXGNAME];
	char *description;
	char flag;

	if ((r = CgNextLine(body, bodyLen, &pos, tmp, newsgroup, &description, &flag)) == 0)
	    break;
	if (r < 0)
	    continue;

	/*
	 * The group must be one this line acts on, and must not be a local group.
	 */
	if (!CgActsOn(newsgroup, include, exclude, drop, scope))
	    continue;
	if (local && WildOrCmp(local, newsgroup) == 0)
	    continue;

	if (nEnts == maxEnts) {
	    CgEnt *ne;

	    maxEnts = maxEnts ? maxEnts * 2 : 256;
	    if ((ne = realloc(ents, maxEnts * sizeof(CgEnt))) == NULL)
		goto out;
	    ents = ne;
	}
	ents[nEnts].ce_Group = strdup(newsgroup);
	ents[nEnts].ce_Desc = strdup(description);
	ents[nEnts].ce_Flags = flag;
	ents[nEnts].ce_Alone = (description[0] == 0 && flag == 'y');
	if (ents[nEnts].ce_Group == NULL || ents[nEnts].ce_Desc == NULL) {
	    ++nEnts;			/* freed at out */
	    goto out;
	}
	++nEnts;
    }
    if (nEnts == 0) {
	failed = 0;
	goto out;
    }
    if ((counts = calloc(nLimits + 1, sizeof(int))) == NULL)
	goto out;

    /*
     * Sorted by name, a name twice in the list counts once (the first, or one
     * that has more than the name).
     */
    qsort(ents, nEnts, sizeof(CgEnt), CgCompare);
    {
	int k = 0;

	for (i = 0; i < nEnts; ++i) {
	    if (k > 0 && strcmp(ents[k-1].ce_Group, ents[i].ce_Group) == 0) {
		if (ents[k-1].ce_Alone) {
		    CgEnt e = ents[k-1];

		    ents[k-1] = ents[i];
		    ents[i] = e;
		}
		free(ents[i].ce_Group);
		free(ents[i].ce_Desc);
		continue;
	    }
	    ents[k++] = ents[i];
	}
	nEnts = k;
    }

    /*
     * The top-level hierarchies of the list: only they are checked for groups to remove.
     */
    for (i = 0; i < nEnts; ++i) {
	const char *g = ents[i].ce_Group;
	int hl = strcspn(g, ".");
	int h;

	for (h = 0; h < nHier; ++h) {
	    if ((int)strlen(hier[h]) == hl && strncmp(hier[h], g, hl) == 0)
		break;
	}
	if (h == nHier) {
	    char **nh = realloc(hier, (nHier + 1) * sizeof(char *));

	    if (nh == NULL)
		goto out;
	    hier = nh;
	    if ((hier[nHier] = malloc(hl + 1)) == NULL)
		goto out;
	    memcpy(hier[nHier], g, hl);
	    hier[nHier][hl] = 0;
	    ++nHier;
	}
    }

    /*
     * Count the additions and the flags to correct, those a newgroup would make.
     */
    for (i = 0; i < nEnts; ++i) {
	const char *rec = KPDBReadRecord(KDBActive, ents[i].ce_Group, 0, &recLen);

	ents[i].ce_Ok = CgGrpAllowed(grules, nGrules, CGG_NEWGROUP, ents[i].ce_Group, rule);
	if (rec == NULL) {
	    /* never added (D-334): logged below, not counted */
	    if (HierGroupNameTooLong(ents[i].ce_Group, &DOpts.ReaderGroupHashMethod) != NULL)
		continue;
	    if (!ents[i].ce_Ok) {
		++noAdd;
		continue;
	    }
	    ++nAdd;
	    ++counts[CgLimitFor(limits, nLimits, ents[i].ce_Group)];
	} else if (!ents[i].ce_Alone) {
	    int change = CtlStatusChange(rec, recLen, ents[i].ce_Flags, status, sizeof(status));

	    if (change < 0 && ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> Checkgroups: Group %s keeps its status %s, not changed to %c\n", ents[i].ce_Group, status, ents[i].ce_Flags);
	    if (change > 0) {
		if (!ents[i].ce_Ok) {
		    ++noFlags;
		    continue;
		}
		++nFlags;
		++counts[CgLimitFor(limits, nLimits, ents[i].ce_Group)];
	    }
	}
    }

    /*
     * The groups of those hierarchies that the line acts on and the list does not have
     * (a dropped group is not in the list).  Not a group without a dot in its name:
     * CgNextLine() skips the line of one, so it may be listed.
     */
    for (recOff = KPDBScanFirst(KDBActive, 0, &recLen);
	recOff;
	recOff = KPDBScanNext(KDBActive, recOff, 0, &recLen)
    ) {
	int groupLen;
	char grpbuf[MAXGNAME];
	CgEnt key;
	const char *rec = KPDBReadRecordAt(KDBActive, recOff, 0, NULL);
	const char *group = KPDBGetField(rec, recLen, NULL, &groupLen, NULL);
	int hl;
	int h;

	if (group == NULL || groupLen <= 0 || groupLen >= MAXGNAME)
	    continue;
	memcpy(grpbuf, group, groupLen);
	grpbuf[groupLen] = 0;
	hl = strcspn(grpbuf, ".");
	for (h = 0; h < nHier; ++h) {
	    if ((int)strlen(hier[h]) == hl && strncmp(hier[h], grpbuf, hl) == 0)
		break;
	}
	if (h == nHier || grpbuf[hl] == 0 || !CgActsOn(grpbuf, include, exclude, NULL, scope))
	    continue;
	if (local && WildOrCmp(local, grpbuf) == 0)
	    continue;
	key.ce_Group = grpbuf;
	if (bsearch(&key, ents, nEnts, sizeof(CgEnt), CgCompare) != NULL)
	    continue;
	if (!CgGrpAllowed(grules, nGrules, CGG_RMGROUP, grpbuf, rule)) {
	    if (noGone == maxKept) {
		char **nk;

		maxKept = maxKept ? maxKept * 2 : 64;
		if ((nk = realloc(kept, maxKept * sizeof(char *))) == NULL)
		    goto out;
		kept = nk;
	    }
	    if ((kept[noGone] = strdup(grpbuf)) == NULL)
		goto out;
	    ++noGone;
	    continue;
	}
	if (nGone == maxGone) {
	    char **ng;

	    maxGone = maxGone ? maxGone * 2 : 64;
	    if ((ng = realloc(gone, maxGone * sizeof(char *))) == NULL)
		goto out;
	    gone = ng;
	}
	if ((gone[nGone] = strdup(grpbuf)) == NULL)
	    goto out;
	++nGone;
	++counts[CgLimitFor(limits, nLimits, grpbuf)];
    }

    /*
     * Additions, flag corrections and removals only within every limit; the descriptions always.
     */
    doit = 1;
    shown = nLimits;
    for (i = 0; i <= nLimits; ++i) {
	int max = (i < nLimits) ? limits[i].cl_Max : CG_MAXDOCHECKGROUPS;

	if (counts[i] > max) {
	    if (doit)
		shown = i;
	    doit = 0;
	} else if (doit && counts[i] > counts[shown]) {
	    shown = i;
	}
    }
    if (ctl->ct_LogFo && (nAdd + nFlags + nGone)) {
	fprintf(ctl->ct_LogFo, ">> Checkgroups: %d to add, %d to change, %d to remove (limit %d%s%s): %s (newsgroups %s)\n",
	    nAdd, nFlags, nGone,
	    (shown < nLimits) ? limits[shown].cl_Max : CG_MAXDOCHECKGROUPS,
	    (shown < nLimits) ? " for " : "",
	    (shown < nLimits) ? limits[shown].cl_Groups : "",
	    doit ? "made" : "NOT made, the commands follow",
	    include);
    }

    for (i = 0; i < nEnts; ++i) {
	const char *g = ents[i].ce_Group;
	const char *rec = KPDBReadRecord(KDBActive, g, KP_LOCK, &recLen);
	const char *why;

	if (rec == NULL &&
	    (why = HierGroupNameTooLong(g, &DOpts.ReaderGroupHashMethod)) != NULL) {
	    /* the reader layout cannot name its files (D-334) */
	    if (ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> Checkgroups: Group %s not added: %s\n", g, why);
	    continue;
	} else if (rec == NULL && !ents[i].ce_Ok) {
	    continue;			/* logged below */
	} else if (rec == NULL) {
	    if (doit) {
		if (CgCreate(g, ents[i].ce_Flags, ents[i].ce_Desc)) {
		    if (ctl->ct_LogFo)
			fprintf(ctl->ct_LogFo, ">> Checkgroups: Added group %s flags=%c\n", g, ents[i].ce_Flags);
		    continue;
		}
		/*
		 * Another creator made it since the look above (D-312): check
		 * it as a group that was there, status and description, as
		 * newgroup does.  Its numbers stay (D-254).
		 */
		if (ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> Checkgroups: Group %s was made meanwhile, checked as an existing group\n", g);
		if ((rec = KPDBReadRecord(KDBActive, g, KP_LOCK, &recLen)) == NULL)
		    continue;			/* removed again */
	    } else {
		if (ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, "dgrpctl newgroup %s\n", DgrpctlArgs(g, ents[i].ce_Flags, ents[i].ce_Desc));
		continue;
	    }
	}
	{
	    const char *p;
	    int wrongFlags;
	    int wrongDesc;

	    wrongFlags = (!ents[i].ce_Alone && CtlStatusChange(rec, recLen, ents[i].ce_Flags, status, sizeof(status)) > 0);
	    p = KPDBGetFieldDecode(rec, recLen, "GD", NULL, NULL);
	    wrongDesc = (ents[i].ce_Desc[0] && (p == NULL || strcmp(p, ents[i].ce_Desc) != 0));

	    if (!doit && wrongFlags && ents[i].ce_Ok && ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, "dgrpctl modgroup %s\n", DgrpctlArgs(g, ents[i].ce_Flags, ents[i].ce_Desc));
	    if (!doit || !ents[i].ce_Ok)
		wrongFlags = 0;			/* only the description */
	    if (!wrongDesc && !wrongFlags) {
		KPDBUnlock(KDBActive, rec);
		continue;
	    }
	    {
		char tsBuf[64];
		char fl[2];

		fl[0] = ents[i].ce_Flags;
		fl[1] = 0;
		sprintf(tsBuf, "%08x", (int)time(NULL));
		if (wrongDesc)
		    KPDBWriteEncode(KDBActive, g, "GD", ents[i].ce_Desc, KP_LOCK_CONTINUE);
		KPDBWrite(KDBActive, g, "LMTS", tsBuf, wrongFlags ? KP_LOCK_CONTINUE : KP_UNLOCK);
		if (wrongFlags) {
		    KPDBWrite(KDBActive, g, "S", fl, KP_UNLOCK);	/* releases the lock */
		    if (ctl->ct_LogFo)
			fprintf(ctl->ct_LogFo, ">> Checkgroups: Changed group %s flags=%c\n", g, ents[i].ce_Flags);
		}
	    }
	}
    }
    for (i = 0; i < nGone; ++i) {
	if (doit) {
	    if (KPDBReadRecord(KDBActive, gone[i], 0, &recLen) != NULL) {
		KPDBDelete(KDBActive, gone[i]);
		if (ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> Checkgroups: Deleted group %s\n", gone[i]);
	    }
	} else if (ctl->ct_LogFo) {
	    fprintf(ctl->ct_LogFo, "dgrpctl rmgroup %s\n", DgrpctlArgs(gone[i], 0, NULL));
	}
    }

    /*
     * The changes a newgroup or rmgroup would not make: the commands that make them.
     */
    if ((noAdd + noFlags + noGone) && ctl->ct_LogFo) {
	fprintf(ctl->ct_LogFo, ">> Checkgroups: %d to add, %d to change, %d to remove: not allowed by the newgroup/rmgroup lines of dcontrol.ctl, NOT made, the commands follow (newsgroups %s)\n",
	    noAdd, noFlags, noGone, include);
	for (i = 0; i < nEnts; ++i) {
	    const char *g = ents[i].ce_Group;
	    const char *rec;
	    const char *p;
	    uint32 plen;

	    if (ents[i].ce_Ok)
		continue;
	    if ((rec = KPDBReadRecord(KDBActive, g, 0, &recLen)) == NULL) {
		if (HierGroupNameTooLong(g, &DOpts.ReaderGroupHashMethod) != NULL)
		    continue;		/* "not added" above (D-334) */
		fprintf(ctl->ct_LogFo, "dgrpctl newgroup %s\n", DgrpctlArgs(g, ents[i].ce_Flags, ents[i].ce_Desc));
		continue;
	    }
	    if (ents[i].ce_Alone || CtlStatusChange(rec, recLen, ents[i].ce_Flags, status, sizeof(status)) <= 0)
		continue;
	    p = KPDBGetField(rec, recLen, "S", (int *)&plen, "n");
	    if (p == NULL || plen != 1 || p[0] != ents[i].ce_Flags)
		fprintf(ctl->ct_LogFo, "dgrpctl modgroup %s\n", DgrpctlArgs(g, ents[i].ce_Flags, ents[i].ce_Desc));
	}
	for (i = 0; i < noGone; ++i)
	    fprintf(ctl->ct_LogFo, "dgrpctl rmgroup %s\n", DgrpctlArgs(kept[i], 0, NULL));
    }
    failed = 0;
out:
    r = failed ? -1 : nEnts;
    for (i = 0; i < nEnts; ++i) {
	free(ents[i].ce_Group);
	free(ents[i].ce_Desc);
    }
    free(ents);
    for (i = 0; i < nHier; ++i)
	free(hier[i]);
    free(hier);
    for (i = 0; i < nGone; ++i)
	free(gone[i]);
    free(gone);
    for (i = 0; i < noGone; ++i)
	free(kept[i]);
    free(kept);
    free(counts);
    free(local);
    return(r);
}

/*
 * A log or mail line: the lines of the message for the groups that CgActsOn() takes
 * are written to the control log, nothing is changed.  Returns their number.
 */
static int
CgReport(Control *ctl, const char *body, int bodyLen, const char *include, const char *exclude, const char *drop, const CgScope *scope)
{
    int pos = 0;
    int n = 0;
    int r;

    for (;;) {
	char tmp[CG_MAXLINE];
	char newsgroup[MAXGNAME];
	char *description;
	char flag;

	if ((r = CgNextLine(body, bodyLen, &pos, tmp, newsgroup, &description, &flag)) == 0)
	    break;
	if (r < 0 || !CgActsOn(newsgroup, include, exclude, drop, scope))
	    continue;
	if (ctl->ct_LogFo) {
	    if (n == 0)
		fprintf(ctl->ct_LogFo, ">> Checkgroups: not acted on (newsgroups %s):\n", include);
	    fprintf(ctl->ct_LogFo, ">> %s\t%s\n", newsgroup, description);
	}
	++n;
    }
    return(n);
}

/*
 * CgOpenLog() - a line's own =xxx log (as in ParseControl()), locked, after the
 * article; NULL when it cannot be opened or locked.
 */
static FILE *
CgOpenLog(const char *name, const char *art, int artLen)
{
    FILE *fo;
    int fd;

    if (name[0] == '/')
	fd = xopen(O_RDWR|O_CREAT, 0640, "%s", name);
    else
	fd = xopen(O_RDWR|O_CREAT, 0640, "%s/%s", PatExpand(LogHomePat), name);
    if (fd < 0)
	return(NULL);
    if (hflock(fd, 0, XLOCK_EX) < 0) {
	logit(LOG_ERR, "Unable to lock control log %s: %s", name, strerror(errno));
	close(fd);
	return(NULL);
    }
    if ((fo = fdopen(fd, "a")) == NULL) {
	hflock(fd, 0, XLOCK_UN);
	close(fd);
	return(NULL);
    }
    CtlLogArticle(fo, art, artLen);
    return(fo);
}

/*
 * CgRun() - a checkgroups control message: the lines of dcontrol.ctl that match the
 * sender (Sender:, else From:, reduced to one address), from the last to the first
 * (see above).  pgpverify runs at most once.  A verify line whose signature is
 * missing or bad is skipped; one whose signature cannot be checked at all (no
 * pgpverify, its exit status 2, dgpverify, which is not implemented) blocks: its
 * groups are left alone, as by a log line.  pgpUnlisted, when not NULL, says which
 * header acted on the list of signed headers leaves out (ExecuteControl()): a
 * verify line is then skipped as for a bad signature, and pgpverify is not run.
 * ctlMsg is the value of the Control: header, "checkgroups" and the scope of the
 * message (CgParseScope()).  When such a verify line had groups of the message to
 * act on (local groups do not count) and no doit or verify line checked any,
 * nothing was done: that is an error, also when a log line reported the groups
 * (D-760).
 */
const char *
CgRun(Connection *conn, Control *ctl, const char *art, int artLen, const char *body, int bodyLen, const char *sender, const char *from, int hasPGP, const char *pgpUnlisted, int hasDGP, const char *ctlMsg)
{
    CgRule *rules;
    CgLimit *limits;
    int nRules;
    int nLimits;
    char *addr;
    CgGrpRule *grules = NULL;
    int nGrules = 0;
    char *exclude = NULL;	/* the patterns of the later lines used */
    char *drop = NULL;		/* the patterns of the later drop lines */
    char signer[PGP_SIGNER_MAX];
    const char *pgpBad = NULL;
    int pgpDone = 0;
    int pgpCannot = 0;
    const char *bad = NULL;
    int acted = 0;
    int refused = 0;		/* a verify line with groups to act on did not verify */
    int checked = 0;		/* a doit or verify line checked groups of the message */
    int mail = 0;
    int i;
    CgScope scope;
    const char *badScope;

    ctlMsg += strspn(ctlMsg, " \t");
    ctlMsg += strcspn(ctlMsg, " \t");		/* what follows "checkgroups" */
    badScope = CgParseScope(ctlMsg, &scope);

    if ((addr = CgSenderAddr(sender)) == NULL)
	return("checkgroups: out of memory\n");
    i = CgReadRules(addr, &rules, &nRules, &limits, &nLimits);
    if (i == 0 && CgReadGrpRules(from, addr, &grules, &nGrules) < 0) {
	for (i = 0; i < nRules; ++i) {
	    free(rules[i].cr_Groups);
	    free(rules[i].cr_Verify);
	    free(rules[i].cr_Log);
	}
	free(rules);
	for (i = 0; i < nLimits; ++i)
	    free(limits[i].cl_Groups);
	free(limits);
	i = -1;
    }
    free(addr);
    if (i < 0)
	return("checkgroups: out of memory\n");

    for (i = 0; i < nRules; ++i) {
	if (rules[i].cr_Flags & CTF_MAIL)
	    mail = 1;
    }
    if (mail && ctl->ct_LogFo == NULL) {
	CtlTempLog(conn, ctl);
	if (ctl->ct_LogFo)
	    CtlLogArticle(ctl->ct_LogFo, art, artLen);
    }

    if (badScope) {
	/* no line is used; the arguments, of any length, are in the article above */
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Checkgroups: nothing done, unusable scope in the Control: header: %s\n", badScope);
	bad = "checkgroups: unusable scope in the Control: header\n";
    }

    for (i = nRules - 1; i >= 0 && bad == NULL; --i) {
	CgRule *rule = &rules[i];
	FILE *saved = ctl->ct_LogFo;
	FILE *own = NULL;
	int n = 0;

	/*
	 * A line's own log, when it is not the one ParseControl() chose, and
	 * only for a line that has groups of the message to act on (a catch-all
	 * line whose groups later lines took logs nothing).
	 */
	if (rule->cr_Kind != CGR_DROP && rule->cr_Log && strcmp(rule->cr_Log, CtlLogName) != 0) {
	    int some;

	    ctl->ct_LogFo = NULL;
	    some = CgReport(ctl, body, bodyLen, rule->cr_Groups, exclude, drop, &scope);
	    if (rule->cr_Log[0] && some > 0 && (own = CgOpenLog(rule->cr_Log, art, artLen)) != NULL)
		ctl->ct_LogFo = own;
	}

	if (rule->cr_Kind == CGR_DROP) {
	    if (ctl->ct_LogFo)
		fprintf(ctl->ct_LogFo, ">> Checkgroups: dropped (newsgroups %s)\n", rule->cr_Groups);
	    if (CgAppend(&drop, rule->cr_Groups) < 0)
		bad = "checkgroups: out of memory\n";
	} else {
	    const char *vbad = NULL;
	    int cannot = 0;

	    if (rule->cr_Flags & CTF_DGPVERIFY) {
		(void)hasDGP;
		vbad = "dgp verification is not implemented\n";
		cannot = 1;
	    }
	    if (vbad == NULL && (rule->cr_Flags & CTF_PGPVERIFY)) {
#if DIABLO_PGP_SUPPORT
		if (!hasPGP) {
		    vbad = "pgp verification required, signature missing\n";
		} else if (pgpUnlisted) {
		    vbad = pgpUnlisted;		/* as a bad signature: skipped */
		} else {
		    if (!pgpDone) {
			pgpBad = PGPSigner(art, artLen, signer, sizeof(signer), &pgpCannot);
			pgpDone = 1;
		    }
		    if (pgpBad) {
			vbad = pgpBad;
			cannot = pgpCannot;
		    } else {
			/* the key the line names: fingerprint or name, see PGPSignerMatches() */
			vbad = PGPSignerMatches(ctl, rule->cr_Verify, signer, &cannot);
			if (vbad == NULL)
			    rule->cr_Signer = signer;	/* for CgGrpAllowed() */
		    }
		}
#else
		(void)hasPGP;
		(void)pgpUnlisted;
		vbad = "pgp verification required, not compiled in\n";
		cannot = 1;
#endif
	    }
	    if (vbad && !refused) {
		FILE *fo = ctl->ct_LogFo;
		char *skip;		/* the local groups, which CgCheck() leaves alone, and exclude */

		ctl->ct_LogFo = NULL;		/* only count them */
		if (CgLocalGroups(&skip) < 0 || (exclude && CgAppend(&skip, exclude) < 0))
		    bad = "checkgroups: out of memory\n";
		else if (CgReport(ctl, body, bodyLen, rule->cr_Groups, skip, drop, &scope) > 0)
		    refused = 1;
		free(skip);
		ctl->ct_LogFo = fo;
	    }
	    if (vbad && cannot) {
		if (ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> Checkgroups: cannot verify, groups left alone (newsgroups %s): %s",
			rule->cr_Groups, vbad);
		if (CgAppend(&exclude, rule->cr_Groups) < 0)
		    bad = "checkgroups: out of memory\n";
	    } else if (vbad) {
		if (ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> Checkgroups: skipped (newsgroups %s): %s", rule->cr_Groups, vbad);
	    } else {
		if ((rule->cr_Flags & CTFF_VERIFY) && ctl->ct_LogFo)
		    fprintf(ctl->ct_LogFo, ">> Checkgroups: verified (newsgroups %s)\n", rule->cr_Groups);
		if (rule->cr_Kind == CGR_CHECK)
		    n = CgCheck(ctl, body, bodyLen, rule->cr_Groups, exclude, drop, limits, nLimits, rule, grules, nGrules, &scope);
		else
		    n = CgReport(ctl, body, bodyLen, rule->cr_Groups, exclude, drop, &scope);
		if (n < 0 || CgAppend(&exclude, rule->cr_Groups) < 0)
		    bad = "checkgroups: out of memory\n";
		if (rule->cr_Kind == CGR_CHECK && n > 0)
		    checked = 1;
		acted = 1;
	    }
	}
	if (own) {
	    fflush(own);
	    hflock(fileno(own), 0, XLOCK_UN);
	    fclose(own);
	}
	ctl->ct_LogFo = saved;
    }
    if (bad == NULL && !acted)
	bad = "checkgroups: no line of dcontrol.ctl acted on it\n";
    if (bad == NULL && refused && !checked) {
	if (ctl->ct_LogFo)
	    fprintf(ctl->ct_LogFo, ">> Checkgroups: nothing done, the signature was not verified\n");
	bad = "checkgroups: signature not verified\n";
    }
    ctl->ct_Flags &= ~CTF_MAIL;		/* the checkgroups lines decide */
    if (mail)
	ctl->ct_Flags |= CTF_MAIL;

    for (i = 0; i < nRules; ++i) {
	free(rules[i].cr_Groups);
	free(rules[i].cr_Verify);
	free(rules[i].cr_Log);
    }
    free(rules);
    for (i = 0; i < nLimits; ++i)
	free(limits[i].cl_Groups);
    free(limits);
    CgFreeGrpRules(grules, nGrules);
    free(exclude);
    free(drop);
    return(bad);
}

/*
 * ExecuteSupersedes(): cancel the article pointed to by the supersedes.
 * We dummy-up a cancel control.
 */

void
ExecuteSupersedes(Connection *conn, const char *supers, const char *msgid, const char *art, int artLen)
{
    char *cmd = zalloc(&conn->co_MemPool, strlen(supers) + 32);

    sprintf(cmd, "cancel %s", supers);
    SupersedeBy = (msgid != NULL && *msgid) ? msgid : "<unknown>";
    ExecuteControl(conn, cmd, art, artLen);
    SupersedeBy = NULL;
    zfree(&conn->co_MemPool, cmd, strlen(supers) + 32);
}

const char *
locateXTrace(const char *art, int headLen, int *pxtLen)
{
    while (headLen > 0) {
	int len;

	for (len = 0; len < headLen && art[len] != '\n'; ++len)
	    ;
	if (len < headLen)
	    ++len;
	if (len > 8 && strncasecmp(art, "X-Trace:", 8) == 0) {
	    art += 8;
	    len -= 8;
	    while (len && (*art == ' ' || *art == '\t')) {
		++art;
		--len;
	    }
	    for (headLen = 0; headLen < len; ++headLen) {
		if (art[headLen] == ' ' ||
		    art[headLen] == '\t' ||
		    art[headLen] == '\r' ||
		    art[headLen] == '\n'
		) {
		    break;
		}
	    }
	    break;
	}
	headLen -= len;
	art += len;
    }
    if (headLen <= 0) {
	headLen = 0;
	art = NULL;
    }
    *pxtLen = headLen;
    return(art);
}

