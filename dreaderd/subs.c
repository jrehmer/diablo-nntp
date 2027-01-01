
/*
 * DREADERD/SUBS.C
 *
 *	Misc subroutines.
 *
 * (c)Copyright 1998, Matthew Dillon, All Rights Reserved.  Refer to
 *    the COPYRIGHT file in the base directory of this distribution
 *    for specific rights granted.
 */

#include "defs.h"

Prototype char *parseword(char **pptr, char *toks);
Prototype void SetCurrentGroup(Connection *conn, const char *group);
Prototype int shash(const char *s);
Prototype int SetTimeRestrict(TimeRestrict *tr, const char *yymmdd, const char *hhmmss, const char *gmt);
Prototype void GenerateMessageID(Connection *conn);
Prototype void ReplyLine(char *buf, size_t size, const char *admin, const char *tail, const char *ctl, ...);
Prototype void dumpConnectionInfo(Connection *conn);
Prototype artno_t artno_nb(artno_t nb, artno_t ne, int numberingmode);
Prototype artno_t artno_ne(artno_t nb, artno_t ne, int numberingmode);
Prototype artno_t artno_art(artno_t nb, artno_t ne, artno_t art, int numberingmode);
Prototype artno_t artno_input(artno_t nb, artno_t ne, artno_t in, int numberingmode);
Prototype artno_t artno_low(artno_t nb, artno_t ne, int numberingmode);
Prototype int artno_parse(const char *s, char **pend, artno_t *pv);


artno_t
artno_nb(artno_t nb, artno_t ne, int numberingmode) {
	if (numberingmode == CON_RFC3977) {
		if (nb > 0x7FFFFFFFLL) {
			nb = 0x7FFFFFFFLL;
		}
	}
	if (numberingmode == CON_RFC977) {
		/* no action */
	}
	if (numberingmode == CON_WINDOW) {
		artno_t reduce;
		reduce = ne / 1500000000;
		reduce *= 1500000000;
		if (reduce) {
			reduce -= 500000000;
		}
		if (nb < ne - 500000000) {
			nb = ne - 500000000;
		}
		nb -= reduce;
	}
	return(nb);
}

artno_t
artno_ne(artno_t nb, artno_t ne, int numberingmode) {
	if (numberingmode == CON_RFC3977) {
		if (ne > 0x7FFFFFFFLL) {
			ne = 0x7FFFFFFFLL;
		}
	}
	if (numberingmode == CON_RFC977) {
		/* no action */
	}
	if (numberingmode == CON_WINDOW) {
		artno_t reduce;
		reduce = ne / 1500000000;
		reduce *= 1500000000;
		if (reduce) {
			reduce -= 500000000;
		}
		ne -= reduce;
	}
	return(ne);
}

artno_t
artno_art(artno_t nb, artno_t ne, artno_t art, int numberingmode) {
	if (numberingmode == CON_RFC3977) {
		if (art > 0x7FFFFFFFLL) {
			art = 0x7FFFFFFFLL;
		}
	}
	if (numberingmode == CON_RFC977) {
		/* no action */
	}
	if (numberingmode == CON_WINDOW) {
		artno_t reduce;
		reduce = ne / 1500000000;
		reduce *= 1500000000;
		if (reduce) {
			reduce -= 500000000;
		}
		if (nb < ne - 500000000) {
			nb = ne - 500000000;
		}
		nb -= reduce;
		ne -= reduce;
		art -= reduce;
		if (art < nb) {
			art = nb;
		}
	}
	return(art);
}

artno_t
artno_input(artno_t nb, artno_t ne, artno_t in, int numberingmode) {
	/*
	 * We may need to adjust user-supplied artnos in the 
	 * case of CON_WINDOW and CON_RFC3977.
	 */

	if (numberingmode == CON_RFC3977) {
		if (in > 0x7FFFFFFFLL) {
			return(-1);
		}
	}
	if (numberingmode == CON_WINDOW &&
	    in < artno_nb(nb, ne, numberingmode)) {
		return(0);	/* below the low mark of GROUP: no article */
	}

	{
		/* not from nb with CON_WINDOW: artno_nb() raises it to the window too */
		artno_t delta = (numberingmode == CON_WINDOW) ?
			ne - artno_ne(nb, ne, numberingmode) :
			nb - artno_nb(nb, ne, numberingmode);

		/* a huge client number must not overflow: no such article */
		if ((delta > 0 && in > LLONG_MAX - delta) ||
		    (delta < 0 && in < LLONG_MIN - delta))
			return(-1);
		in += delta;
	}

	return(in);
}

/*
 * artno_low() - the article that the low mark of GROUP stands for: nb, but
 *		 with CON_WINDOW not below the window.
 */
artno_t
artno_low(artno_t nb, artno_t ne, int numberingmode)
{
	return(artno_input(nb, ne, artno_nb(nb, ne, numberingmode), numberingmode));
}

/*
 * artno_parse() - strtoll() of an article number a client sent, into *pv,
 *		   and its end into *pend (if not NULL).  Returns -1 for a
 *		   number that does not fit in an artno_t: strtoll() sets
 *		   ERANGE and gives LLONG_MAX, which would stand for the
 *		   article 9223372036854775807.  The caller answers 501, as
 *		   for any malformed number (RFC 3977 section 3.2.1, D-344);
 *		   leading zeroes are no overflow.
 */
int
artno_parse(const char *s, char **pend, artno_t *pv)
{
	char *e;

	errno = 0;
	*pv = strtoll(s, &e, 10);
	if (pend != NULL)
		*pend = e;
	return((errno == ERANGE) ? -1 : 0);
}

char *
parseword(char **pptr, char *toks)
{
    char *base = *pptr;
    int i;

    for (i = 0; base[i] && strchr(toks, base[i]) == NULL; ++i)
	;
    if (base[i]) {
	int j;

	base[i] = 0;
	for (j = i + 1; base[j] && strchr(toks, base[j]) != NULL; ++j)
	    ;
	*pptr = base + j;
    } else {
	*pptr = base + i;
	if (i == 0)
	    base = NULL;
    }
    return(base);
}

void
SetCurrentGroup(Connection *conn, const char *group)
{
    zfreeStr(&conn->co_MemPool, &conn->co_GroupName);
    conn->co_GroupName = zallocStr(&conn->co_MemPool, group);
}

int
shash(const char *s)
{
    unsigned int hv = 0xAFC32344;

    if (s == NULL)
	return(0);
    while (*s) {
	hv = (hv << 5) ^ *s ^ (hv >> 23);
	++s;
    }
    return(hv ^ (hv >> 16));
}

int 
SetTimeRestrict(TimeRestrict *tr, const char *yymmdd, const char *hhmmss, const char *gmt)
{
    time_t t = time(NULL);
    struct tm tmv = { 0 };
    struct tm *tp = localtime(&t);
    const time_t tmax = (time_t)(~0ULL >> (65 - 8 * sizeof(time_t)));

    if (yymmdd == NULL || hhmmss == NULL)
	return(-1);

    /*
     * Handle various cases of year specification:
     *
     * yyyymmdd	= 4 digit year (RFC 3977 7.3.2), taken as given
     * 1yymmdd  = 3 digit year from non-y2k clients (years 2000 - 2099)
     * yymmdd   = 2 digit year that conforms to NNTP spec
     *
     * All digits, no more and no less; month, day and time must exist.
     * Seconds go to 60 (leap second, RFC 3977 7.3.2); mktime() carries it.
     * The two digit year keeps the old +/-50 years window around today (270101
     * is 2027), which is not RFC 3977's "past century" rule (a compatibility
     * exception).
     */
    {
	static const char mdays[12] = { 31,29,31,30,31,30,31,31,30,31,30,31 };
	size_t len = strlen(yymmdd);
	int year4 = 0;
	int ycent = 0;

	if (strspn(yymmdd, "0123456789") != len ||
	    strspn(hhmmss, "0123456789") != 6 || hhmmss[6] != 0)
	    return(-1);
	switch(len) {
	case 8:
	    if (sscanf(yymmdd, "%4d%2d%2d", &year4,
					&tmv.tm_mon, &tmv.tm_mday) != 3 ||
		year4 < 1900)
		return(-1);
	    tmv.tm_year = year4 - 1900;
	    ycent = 1;
	    break;
	case 7:
	    if (yymmdd[0] != '1' ||
		sscanf(yymmdd, "1%2d%2d%2d", &tmv.tm_year,
					&tmv.tm_mon,&tmv.tm_mday) != 3)
		return(-1);
	    tmv.tm_year += 100;
	    ycent = 1;
	    break;
	case 6:
	    if (sscanf(yymmdd, "%2d%2d%2d", &tmv.tm_year,
					&tmv.tm_mon,&tmv.tm_mday) != 3)
		return(-1);
	    break;
	default:
	    return (-1);
	}

	if (sscanf(hhmmss, "%2d%2d%2d", &tmv.tm_hour,&tmv.tm_min,&tmv.tm_sec) != 3)
	    return(-1);
	if (tmv.tm_mon < 1 || tmv.tm_mon > 12 || tmv.tm_mday < 1 ||
	    tmv.tm_mday > mdays[tmv.tm_mon - 1] ||
	    tmv.tm_hour > 23 || tmv.tm_min > 59 || tmv.tm_sec > 60)
	    return(-1);
	--tmv.tm_mon;
	if (!ycent) {
	    /*
	     * Handle year rollover, aka '00 - 99' == -99.
	     */
	    tmv.tm_year += (tp->tm_year / 100) * 100;

	    if (tp->tm_year - tmv.tm_year < -50)
		tmv.tm_year -= 100;
	    else if (tp->tm_year - tmv.tm_year > 50)
		tmv.tm_year += 100;
	}
	/* 29 February only in a leap year */
	if (tmv.tm_mon == 1 && tmv.tm_mday == 29) {
	    int y = tmv.tm_year + 1900;
	    if (y % 4 != 0 || (y % 100 == 0 && y % 400 != 0))
		return(-1);
	}
    }

    tmv.tm_isdst = -1;

    t = mktime(&tmv);

    /*
     * mktime() gives -1 for a date it cannot express, with a 32-bit time_t
     * one after 2038-01-19: take the largest time_t.  -1 is also a real
     * time, but only of a date in 1969 or 1970.
     */
    if (t == (time_t)-1 && tmv.tm_year > 70) {
	tr->tr_Time = tmax;
	return(0);
    }

    /*
     * don't use localtime, use gmt.  Figure out the GMT offset.
     */

    if (gmt && strcasecmp(gmt, "GMT") == 0) {
        struct tm lt = *localtime(&t);
        struct tm gt = *gmtime(&t);
        int dt =
            (lt.tm_sec + lt.tm_min * 60 + lt.tm_hour * (60 * 60)) -
            (gt.tm_sec + gt.tm_min * 60 + gt.tm_hour * (60 * 60));
        if (lt.tm_year != gt.tm_year)
            dt += (lt.tm_year > gt.tm_year) ? 24 * 60 * 60 : -24 * 60 * 60;
        else if (lt.tm_yday != gt.tm_yday)
            dt += (lt.tm_yday > gt.tm_yday) ? 24 * 60 * 60 : -24 * 60 * 60;
        t = (dt > 0 && t > tmax - dt) ? tmax : t + dt;	/* no overflow */
    }
    tr->tr_Time = t;
    return(0);
}

void
GenerateMessageID(Connection *conn)
{
    char msgid[512];
    static time_t LastT;
    static int MsgIdCounter;
    time_t t;
  
    t = time(NULL);
    if (LastT != t) {
	LastT = t;
	MsgIdCounter = 0;
    }

    /*
     * A Message-ID has at most MAXMSGIDLEN octets (RFC 5536 3.1.3), and
     * MsgId() (lib/msgid.c), which dreaderd and the feeder check ids
     * with, takes one only shorter than that in an older Diablo (D-385),
     * and the post may go to such a feeder: the id made here has
     * at most MAXMSGIDLEN - 1.  The cluster name may have up to 255
     * characters: of a long one only the last labels that fit are taken (a
     * domain of the site still).
     */
    {
	const char *dom = conn->co_Auth.dr_VServerDef->vs_ClusterName;
	int n = snprintf(msgid, sizeof(msgid), "<%08lx$%d$%d$%x@>",
	    (long)t,
	    MsgIdCounter,
	    (int)getpid(),
	    shash(conn->co_Auth.dr_VServerDef->vs_HostName));
	int room = MAXMSGIDLEN - 1 - n;

	while ((int)strlen(dom) > room) {
	    const char *dot = strchr(dom, '.');

	    if (dot == NULL) {
		dom += strlen(dom) - room;	/* one long label: its end */
		break;
	    }
	    dom = dot + 1;
	}
	snprintf(msgid + n - 1, sizeof(msgid) - (n - 1), "%s>", dom);
    }
    ++MsgIdCounter;
    if (DebugOpt)
	printf("Generated Message-ID: %s\n", msgid);
    /* the id of an earlier post that was refused before it was sent */
    if (conn->co_IHaveMsgId)
	zfreeStr(&conn->co_MemPool, &conn->co_IHaveMsgId);
    conn->co_IHaveMsgId = zallocStr(&conn->co_MemPool, msgid);
}

/*
 * ReplyLine() - a response line in buf (size more than NNTP_MAXREPLY): the
 * code and text formatted from ctl, then " - " and admin (the newsadmin;
 * NULL or "" for none), then tail, then CRLF.  A response line has at most
 * NNTP_MAXREPLY octets with its CRLF (RFC 3977 3.1), and a host name and a
 * newsadmin of up to 255 characters each do not fit in one together: admin
 * is left out when the line would be longer with it, and a text that is
 * too long even without it (a long welcome text) is cut so that tail and
 * CRLF still fit, before a UTF-8 character that would not fit whole (RFC
 * 3977 10.2: the text is UTF-8).
 */
void
ReplyLine(char *buf, size_t size, const char *admin, const char *tail, const char *ctl, ...)
{
    va_list va;
    int lim = (size <= NNTP_MAXREPLY) ? (int)size - 1 : NNTP_MAXREPLY;
    int max = lim - 2 - (int)strlen(tail);	/* room for the text and admin */
    int n;

    if (max < 0)
	max = 0;
    va_start(va, ctl);
    n = vsnprintf(buf, size, ctl, va);
    va_end(va);
    if (n < 0)
	n = 0;
    if (n > max) {
	int k;

	/* buf[max] is the first octet cut off: not inside a character */
	n = max;
	for (k = 0; k < 3 && n > 0 && ((unsigned char)buf[n] & 0xC0) == 0x80; k++)
	    n--;
    }
    buf[n] = 0;
    if (admin != NULL && *admin && n + 3 + (int)strlen(admin) <= max)
	n += snprintf(buf + n, size - n, " - %s", admin);
    snprintf(buf + n, size - n, "%s\r\n", tail);
}

void
dumpConnectionInfo(Connection *conn)
{
    if (conn->co_Desc) {
    printf("ForkDesc ID            : %s\n", conn->co_Desc->d_Id);
    printf("         pid           : %d\n", conn->co_Desc->d_Pid);
    printf("         slot          : %d\n", conn->co_Desc->d_Slot);
    printf("         fd            : %d\n", conn->co_Desc->d_Fd);
    printf("         type          : 0x%x\n", conn->co_Desc->d_Type);
    printf("         active threads: %d\n", conn->co_Desc->d_Count);
    printf("         pri           : %d\n", conn->co_Desc->d_Pri);
    }
    printf(" Conn    state         : %s\n", conn->co_State);
    printf("         starttime     : %d\n", (int)conn->co_SessionStartTime);
    printf("         lastactivetime: %d\n", (int)conn->co_LastActiveTime);
    printf("         fcounter      : %d\n", conn->co_FCounter);
    printf("         bytecounter   : %.0f\n", conn->co_ByteCounter);
    printf("         bytesheader   : %d\n", conn->co_BytesHeader);
    printf("         flags         : 0x%x\n", conn->co_Flags);
    printf("         numbering     : %d\n", conn->co_Numbering);
    printf("         auth          : %s\n", conn->co_Auth.dr_ReaderName);
    printf("         group         : %s\n", conn->co_GroupName);
    printf("         ihavemsgid    : %s\n", conn->co_IHaveMsgId);
    printf("         listrec       : %d\n", conn->co_ListRec);
    printf("         listpat       : %s\n", conn->co_ListPat);
    printf("         listhdrs      : %s\n", conn->co_ListHdrs);
    printf("         listbegno     : %lld\n", conn->co_ListBegNo);
    printf("         listendno     : %lld\n", conn->co_ListEndNo);
    printf("         listcachemode : 0x%x\n", conn->co_ListCacheMode);
    printf("         artmode       : 0x%x\n", conn->co_ArtMode);
    printf("         artno         : %lld\n", conn->co_ArtNo);
    printf("         artbeg        : %lld\n", conn->co_ArtBeg);
    printf("         artend        : %lld\n", conn->co_ArtEnd);
    printf("         ratecounter   : %lld\n", conn->co_RateCounter);
}
