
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
Prototype int OverHeaderIsArticle(const char *r, int len, const char *group, artno_t artNo, hash_t msgHash);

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
 *	     and not contain any embedded '<', space, or TAB.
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
	if (s[i] == '<' || s[i] == '\t' || s[i] == ' ' || s[i] == '\r' || s[i] == '\n') {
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
    if (i >= MAXMSGIDLEN || (s[i] && s[i] != ' ' && s[i] != '\t' &&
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
 * OverHeaderIsArticle() - whether the header r[0..len) that the reader's
 *	overview data holds for a record is the header of the article artNo
 *	of group, the record's Message-ID hash being msgHash (D-344).
 *
 *	An overview record keeps 31 bits of its number, and its header is
 *	read from the data file of the number asked for, so a record of
 *	artNo - k * 2^31 can point at another article's header there.  The
 *	header is taken as dreaderd's feed takes it (NNFeedOverview(),
 *	AssignArticleNo()): the logical lines before the blank line, the
 *	last Xref: and the last Message-ID: header counting.  If the Xref:
 *	has an entry for group (after its first word, the host: "group:n"),
 *	the header is artNo's when n is artNo (n below 1 counts as 1, as
 *	there): the feed writes the reader's own Xref: with the numbers it
 *	assigns, and in xref slave mode the number is the Xref:'s.  Else
 *	(no Xref: before the blank line, e.g. an article whose header ends
 *	with a bare LF, where the reader's Xref: goes after it) the hash of
 *	the Message-ID must be msgHash; no Message-ID: is no match.
 */
int
OverHeaderIsArticle(const char *r, int len, const char *group, artno_t artNo, hash_t msgHash)
{
    const char *mv = NULL;
    const char *xv = NULL;
    int mlen = 0;
    int xlen = 0;
    int off;
    int l;
    char sbuf[512];
    char *buf;
    hash_t hv;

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
	    mv = r + off + 11;
	    mlen = l - 11;
	} else if (l >= 5 && strncasecmp(r + off, "Xref:", 5) == 0) {
	    xv = r + off + 5;
	    xlen = l - 5;
	}
    }
    if (xv != NULL) {
	int glen = strlen(group);
	const char *test;
	int found = 0;
	artno_t n = 0;

	if ((buf = headerValue(xv, xlen, ',', sbuf, sizeof(sbuf))) == NULL)
	    return(0);
	for (test = strchr(buf, ' '); test; test = strchr(test, ' ')) {
	    ++test;
	    if (strncmp(test, group, glen) == 0 && test[glen] == ':') {
		n = strtoll(test + glen + 1, NULL, 10);
		found = 1;
		break;
	    }
	}
	if (buf != sbuf)
	    free(buf);
	if (found)
	    return(((n < 1) ? 1 : n) == artNo);
    }
    if (mv == NULL)
	return(0);
    if ((buf = headerValue(mv, mlen, 0, sbuf, sizeof(sbuf))) == NULL)
	return(0);
    hv = msgidhash(buf);
    if (buf != sbuf)
	free(buf);
    return(hv.h1 == msgHash.h1 && hv.h2 == msgHash.h2);
}
