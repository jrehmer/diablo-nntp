
/*
 * LIB/MSGID.C
 *
 * (c)Copyright 1997, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution 
 *    for specific rights granted.
 */

#include "defs.h"

Prototype const char *MsgId(const char *s, const char **badmsgid);
Prototype int MsgIdStrict(const char *s, int len);
Prototype const char *XrefLocator(const char *xref, const char *group, size_t glen);
Prototype artno_t OverHeaderArticleNo(const char *r, int len, const char *group, hash_t msgHash);
Prototype int OverHeaderIsArticle(const char *r, int len, const char *group, artno_t artNo, hash_t msgHash);
Prototype int OverHeaderHasMsgHash(const char *r, int len, hash_t msgHash);

/*
 * atext of RFC 5322 3.2.3: letters, digits and these
 */
static int
isAtext(int c)
{
    return((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
	(c >= '0' && c <= '9') || (c != 0 && strchr("!#$%&'*+-/=?^_`{|}~", c) != NULL));
}

/*
 * dotAtomText() - skip a dot-atom-text (RFC 5322 3.2.3: 1*atext *("."
 *		   1*atext)) at *pp, before e.  Returns 0 if there is none
 *		   or a "." is not followed by atext ("a..b", "a.").
 */
static int
dotAtomText(const char **pp, const char *e)
{
    const char *p = *pp;

    for (;;) {
	const char *q = p;

	while (p < e && isAtext((unsigned char)*p))
	    ++p;
	if (p == q)
	    return(0);
	if (p < e && *p == '.') {
	    ++p;
	    continue;
	}
	break;
    }
    *pp = p;
    return(1);
}

/*
 * MsgIdStrict() - is the value of a Message-ID header (s, len bytes, from
 *		   after the colon to the end of the line) a msg-id as RFC
 *		   5536 3.1.3 defines it?  That is "<" id-left "@" id-right
 *		   ">", id-left a dot-atom-text, id-right a dot-atom-text or a
 *		   "[" *mdtext "]" literal, at most 250 octets, only white
 *		   space around it: no comment, no folding, no second "@",
 *		   no ".." or a "." at either end of id-left.  MsgId() is the
 *		   lax check dreaderd and diablo use otherwise.
 */
int
MsgIdStrict(const char *s, int len)
{
    const char *e = s + len;
    const char *p;

    if (e - s >= 2 && e[-2] == '\r' && e[-1] == '\n')
	e -= 2;
    else if (e > s && e[-1] == '\n')
	--e;
    while (s < e && (*s == ' ' || *s == '\t'))
	++s;
    while (e > s && (e[-1] == ' ' || e[-1] == '\t'))
	--e;
    if (e - s < 5 || e - s > MAXMSGIDLEN || *s != '<' || e[-1] != '>')
	return(0);
    p = s + 1;
    --e;
    if (!dotAtomText(&p, e) || p >= e || *p != '@')
	return(0);
    ++p;
    if (p < e && *p == '[') {
	/* mdtext: %d33-61 / %d63-90 / %d94-126 */
	for (++p; p < e && *p >= 33 && *p <= 126 &&
		*p != '>' && *p != '[' && *p != ']' && *p != '\\'; ++p)
	    ;
	if (p >= e || *p != ']')
	    return(0);
	++p;
    } else if (!dotAtomText(&p, e)) {
	return(0);
    }
    return(p == e);
}

/*
 * MsgId() - The message id must begin with a '<', end with a '>', 
 *	     and not contain any embedded '<', space, or control character
 *	     (below 0x20, which takes in TAB, CR and LF, or DEL): RFC 5536
 *	     3.1.3 builds a msg-id of printable US-ASCII (dot-atom-text,
 *	     no-fold-literal).  Octets above 0x7e are not refused here.
 *
 *	     Additionally, we require either nul or whitespace terminator
 *	     after the logical end of the message-id.
 *
 *	     WARNING!  Returned storage only good until next MsgId() call!
 *
 *	     If badmsgid is non-NULL, then an attempt is made to write
 *	     the bad message-id into that buffer
 */

const char *
MsgId(const char *s, const char **badmsgid)
{
    int i;
    static char LMsgId[MAXMSGIDLEN + 1];
    const char *badId = "<>";

    if (s == NULL) {
	if (badmsgid)
	    *badmsgid = badId;
	return(badId);
    }

    /*
     * Locate beginning of of message-id
     */
    while (*s && (*s == ' ' || *s == '\t' || *s == '\r' || *s == '\n'))
	++s;
    if (*s != '<') {
	if (badmsgid)
	    *badmsgid = s;
	return(badId);
    }

    /*
     * Locate end of message-id
     */

    for (i = 1; s[i] && s[i] != '>'; ++i) {
	unsigned char c = (unsigned char)s[i];

	if (c == '<' || c == ' ' || c < 0x20 || c == 0x7f) {
	    if (badmsgid)
		*badmsgid = s;
	    return(badId);
	}
    }

    if (s[i] != '>') {
	if (badmsgid)
	    *badmsgid = s;
	return(badId);
    }

    /*
     * Last character cannot be a '.'
     */
    if (i > 2 && s[i - 1] == '.') {
	if (badmsgid)
	    *badmsgid = s;
	return(badId);
    }

    /*
     * check length, check for garbage (note: whitespace after msgid 
     * is ok and may indicate a tagged-on comment).
     */

    ++i;
    if (i > MAXMSGIDLEN || (s[i] && s[i] != ' ' && s[i] != '\t' &&
					s[i] != '\r' && s[i] != '\n')) {
	if (badmsgid)
	    *badmsgid = s;
	return(badId);
    }

    bcopy(s, LMsgId, i);
    LMsgId[i] = 0;
    if (badmsgid)
	*badmsgid = LMsgId;
    return(LMsgId);
}


/*
 * headerValue() - a header value as dreaderd's feed takes it
 *		   (zallocStrTrim2()): blanks trimmed at both ends, CR and
 *		   LF dropped, blanks dropped after a sep character (0:
 *		   none), up to a NUL.  In sbuf if it fits, else malloc()ed
 *		   (NULL when that fails); the caller frees a result that is
 *		   not sbuf.
 */
static char *
headerValue(const char *v, int vlen, int sep, char *sbuf, int sbufLen)
{
    char *buf;
    int i;
    int n;
    int trim;

    while (vlen > 0 && (*v == ' ' || *v == '\t')) {
	++v;
	--vlen;
    }
    while (vlen > 0 && (v[vlen-1] == '\r' || v[vlen-1] == '\n' ||
			v[vlen-1] == ' ' || v[vlen-1] == '\t'))
	--vlen;
    buf = (vlen < sbufLen) ? sbuf : malloc(vlen + 1);
    if (buf == NULL)
	return(NULL);
    for (i = n = 0, trim = 1; i < vlen && v[i] != 0; ++i) {
	if (v[i] == '\r' || v[i] == '\n')
	    continue;
	if (trim && (v[i] == ' ' || v[i] == '\t'))
	    continue;
	buf[n++] = v[i];
	trim = (v[i] == sep);
    }
    buf[n] = 0;
    return(buf);
}

/*
 * overHeaderScan() - the last Message-ID: and the last Xref: header of the
 *		      header r[0..len), as dreaderd's feed takes them
 *		      (NNFeedOverview()): logical lines before the blank line
 *		      (CR LF or a bare LF).  The values (after the colon) go
 *		      to *pmv, *pmlen and *pxv, *pxlen, NULL if absent.
 *		      Since D-402 the feed refuses an article with more than
 *		      one Message-ID:, but overview data written before can
 *		      hold one.
 */
static void
overHeaderScan(const char *r, int len, const char **pmv, int *pmlen,
	       const char **pxv, int *pxlen)
{
    int off;
    int l;

    *pmv = *pxv = NULL;
    *pmlen = *pxlen = 0;
    for (off = 0; off < len; off += l + 1) {
	for (l = off; l < len; ++l) {
	    if (r[l] == '\n' &&
		(l + 1 >= len || l == off || (r[l+1] != ' ' && r[l+1] != '\t')))
		break;
	}
	l -= off;
	if (l == 0 || (l == 1 && r[off] == '\r'))
	    break;
	if (l >= 11 && strncasecmp(r + off, "Message-ID:", 11) == 0) {
	    *pmv = r + off + 11;
	    *pmlen = l - 11;
	} else if (l >= 5 && strncasecmp(r + off, "Xref:", 5) == 0) {
	    *pxv = r + off + 5;
	    *pxlen = l - 5;
	}
    }
}

/*
 * readerXrefLine() - the Xref: line dreaderd's WriteOverview() wrote into
 *		      the record r[0..len) when the header it was given had
 *		      none.  WriteOverview() takes the first line that starts
 *		      with CR LF (or is a CR at the end) as the end of the
 *		      header and puts its line before it, or at the end when
 *		      there is none: a bare-LF blank line is not one, so for a
 *		      control message whose header ends with a bare LF, kept
 *		      with its body as up to 7.0.2, the line is after the body,
 *		      or before the first empty CR LF line of the body.  The same scan
 *		      over the record stops right after that line: the bytes
 *		      before the insertion are the article's, which did not
 *		      stop it, and the inserted line does not start with CR.
 *		      So the line it returns is the one WriteOverview() wrote,
 *		      never a line of the article's body.  The value (after
 *		      "Xref:") goes to *pxv and *pxlen; 0 if that line is no Xref:.
 */
static int
readerXrefLine(const char *r, int len, const char **pxv, int *pxlen)
{
    int l;
    int b;
    int lnl = 1;

    for (l = 0; l < len; ++l) {
	if (r[l] == '\r' && (l + 1 >= len || r[l+1] == '\n')) {
	    if (lnl)
		break;
	}
	lnl = 0;
	if (r[l] == '\n')
	    lnl = 1;
    }
    if (l < 1 || r[l-1] != '\n')
	return(0);
    for (b = l - 1; b > 0 && r[b-1] != '\n'; --b)
	;
    if (l - b < 5 || strncasecmp(r + b, "Xref:", 5) != 0)
	return(0);
    *pxv = r + b + 5;
    *pxlen = l - b - 5;
    return(1);
}

/*
 * Find the number after "group:" in an unfolded Xref (RFC 5536 3.2.14).
 * Prefer the first match after a space, as older feeds did.  A duplicate
 * after a tab must not change the number of an existing overview record.
 * When no space introduces this group, use its first match after a tab.
 * The caller decides how to treat an invalid number.
 */
const char *
XrefLocator(const char *xref, const char *group, size_t glen)
{
    const char *tab = NULL;
    const char *p;

    for (p = strpbrk(xref, " \t"); p; p = strpbrk(p + 1, " \t")) {
	if (strncmp(p + 1, group, glen) == 0 && p[1 + glen] == ':') {
	    if (*p == ' ')
		return(p + glen + 2);
	    if (tab == NULL)
		tab = p + glen + 2;
	}
    }
    return(tab);
}

/*
 * xrefNumber() - the number of group's entry in the Xref: value xv[0..xlen),
 *		  found as AssignArticleNo() finds it, with the old feed's
 *		  strtoll() reading (below 1 counts as 1).  Returns 1 and
 *		  sets *pn, or 0 if there is no entry for group.  The first
 *		  word is the host, but with an empty one (dreaderd -X '')
 *		  WriteOverview() writes "Xref:  group:n", and the value
 *		  starts with the entry: a first word that is exactly
 *		  "group:<digits>" counts too (a host name has no ':').
 */
static int
xrefNumber(const char *xv, int xlen, const char *group, artno_t *pn)
{
    int glen = strlen(group);
    const char *test;
    int found = 0;
    char sbuf[512];
    char *buf;

    if ((buf = headerValue(xv, xlen, ',', sbuf, sizeof(sbuf))) == NULL)
	return(0);
    if (strncmp(buf, group, glen) == 0 && buf[glen] == ':') {
	const char *d = buf + glen + 1;

	while (isdigit((unsigned char)*d))
	    ++d;
	if (d > buf + glen + 1 && (*d == 0 || *d == ' ')) {
	    *pn = strtoll(buf + glen + 1, NULL, 10);
	    if (*pn < 1)
		*pn = 1;
	    found = 1;
	}
    }
    if (!found && (test = XrefLocator(buf, group, glen)) != NULL) {
	*pn = strtoll(test, NULL, 10);
	if (*pn < 1)
	    *pn = 1;
	found = 1;
    }
    if (buf != sbuf)
	free(buf);
    return(found);
}

/*
 * msgIdHashIs() - whether the Message-ID: value mv[0..mlen), taken as the
 *		   feed takes it, hashes to msgHash.  No value: no.
 */
static int
msgIdHashIs(const char *mv, int mlen, hash_t msgHash)
{
    char sbuf[512];
    char *buf;
    hash_t hv;

    if (mv == NULL || (buf = headerValue(mv, mlen, 0, sbuf, sizeof(sbuf))) == NULL)
	return(0);
    hv = msgidhash(buf);
    if (buf != sbuf)
	free(buf);
    return(hv.h1 == msgHash.h1 && hv.h2 == msgHash.h2);
}

/*
 * OverHeaderIsArticle() - whether the header r[0..len) that the reader's
 *	overview data holds for a record is the header of the article artNo
 *	of group, the record's Message-ID hash being msgHash (D-344).
 *
 *	An overview record keeps 31 bits of its number, and its header is
 *	read from the data file of the number asked for, so a record of
 *	artNo - k * 2^31 can point at another article's header there.  The
 *	number of an Xref: entry for group decides, if there is one: the
 *	feed strips every incoming Xref: but the readerxrefslavehost's
 *	(ValidXRef()), WriteOverview() writes the reader's own with the
 *	numbers it assigned when there is none, and in xref slave mode the
 *	number is the Xref:'s (AssignArticleNo()).  That Xref: is the last
 *	one of the header (overHeaderScan()), or, for a header that ends
 *	with a bare LF, the line WriteOverview() wrote after it
 *	(readerXrefLine()).  The hash of the Message-ID must be msgHash as
 *	well, with or without such an entry: in xref slave mode a lower
 *	number can come later and take the slot of artNo's record, and
 *	artNo's own header, the same length, can lie at that record's
 *	offset in artNo's data file, its Xref: naming artNo; the record,
 *	with its size and lines, is the other article's.
 */
int
OverHeaderIsArticle(const char *r, int len, const char *group, artno_t artNo, hash_t msgHash)
{
    artno_t n = OverHeaderArticleNo(r, len, group, msgHash);

    return(n == 0 || (n > 0 && n == artNo));
}

/*
 * Return the group's full Xref number, 0 for a matching Message-ID
 * hash without a group number, or -1 for a hash mismatch. A reader
 * accepts a hash alone when there is no number. Expiry needs proof
 * of the number itself before using an ambiguous slot as a receipt.
 */
artno_t
OverHeaderArticleNo(const char *r, int len, const char *group, hash_t msgHash)
{
    const char *mv;
    const char *xv;
    int mlen;
    int xlen;
    artno_t n;

    overHeaderScan(r, len, &mv, &mlen, &xv, &xlen);
    if (!msgIdHashIs(mv, mlen, msgHash))
	return(-1);
    if (xv != NULL && xrefNumber(xv, xlen, group, &n))
	return(n);
    if (readerXrefLine(r, len, &xv, &xlen) && xrefNumber(xv, xlen, group, &n))
	return(n);
    return(0);
}

/*
 * OverHeaderHasMsgHash() - whether the last Message-ID: of the header
 *			    r[0..len) (overHeaderScan()) hashes to msgHash.
 */
int
OverHeaderHasMsgHash(const char *r, int len, hash_t msgHash)
{
    const char *mv;
    const char *xv;
    int mlen;
    int xlen;

    overHeaderScan(r, len, &mv, &mlen, &xv, &xlen);
    return(msgIdHashIs(mv, mlen, msgHash));
}
