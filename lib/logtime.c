
/*
 * LIB/LOGTIME.C
 *
 */

#include "defs.h"

Prototype const char *LogTime(void);

/*
 * Return the current local time in msec resolution in a format usable for log entries:
 *
 * 	2000-04-14 13:24:59.296.
 *
 * This function is not thread safe.
 */

const char
*LogTime(void)
{
    static char result[128];
    struct timeval tv;
    struct tm *t;

    gettimeofday(&tv, NULL);
    t = localtime((const time_t *)&tv.tv_sec);

    snprintf(result, sizeof(result), "%04d-%02d-%02d %02d:%02d:%02d.%03d",
	t->tm_year + 1900, t->tm_mon + 1, t->tm_mday,
	t->tm_hour, t->tm_min, t->tm_sec, (int)(tv.tv_usec / 1000));
    return result;
}

Prototype int LogFormat;
Prototype const char *LogStamp(void);
Prototype int SetLogFormat(const char *opt);

/*
 * logformat in diablo.config: how a line in a log file that Diablo writes
 * itself begins (path_generallog, path_incominglog, path_drincominglog and
 * path_postlog when they name a file or a "|prog", and the logs of djoblog).
 * Lines sent to syslog are not affected: syslog writes its own head.
 */
int LogFormat = LOGFORMAT_DIABLO;

/*
 * SetLogFormat() - set LogFormat from a logformat value: diablo, syslog or
 *		    rfc3339, in any case.  Returns 0, or -1 for another value
 *		    (LogFormat is not changed then).
 */
int
SetLogFormat(const char *opt)
{
    if (opt == NULL)
	return(-1);
    if (strcasecmp(opt, "diablo") == 0)
	LogFormat = LOGFORMAT_DIABLO;
    else if (strcasecmp(opt, "syslog") == 0)
	LogFormat = LOGFORMAT_SYSLOG;
    else if (strcasecmp(opt, "rfc3339") == 0)
	LogFormat = LOGFORMAT_RFC3339;
    else
	return(-1);
    return(0);
}

/*
 * logHost() - the host name in a syslog-style line: gethostname() up to its
 *	       first dot, as syslog daemons write it by default.  Looked up
 *	       once.
 */
static const char *
logHost(void)
{
    static char host[256];

    if (host[0] == 0) {
	char *p;

	/* gethostname() need not end a name it cuts short with a 0 */
	if (gethostname(host, sizeof(host) - 1) != 0 || host[0] == 0)
	    snprintf(host, sizeof(host), "localhost");
	host[sizeof(host) - 1] = 0;
	if ((p = strchr(host, '.')) != NULL && p != host)
	    *p = 0;
    }
    return(host);
}

/*
 * dayNumber() - the number of days from a fixed day to the day of t (its
 *		 tm_year and tm_yday), in the proleptic Gregorian calendar.
 *		 Only differences of it are used.
 */
static long
dayNumber(const struct tm *t)
{
    long y = t->tm_year + 1900L - 1;	/* the years before t's */

    return(y * 365 + y / 4 - y / 100 + y / 400 + t->tm_yday);
}

/*
 * Return the start of a log line, without the program name, in the format
 * logformat chose:
 *
 *	diablo	 2000-04-14 13:24:59.296		(as LogTime())
 *	syslog	 Apr 14 13:24:59 host			(RFC 3164, section 4.1.2)
 *	rfc3339	 2000-04-14T13:24:59.296123-05:00 host	(RFC 3339, section 5.6)
 *
 * The time is local time.  The caller adds " name[pid]: " for the syslog
 * forms.  This function is not thread safe.
 */
const char *
LogStamp(void)
{
    static const char *Month[] = {
	"Jan", "Feb", "Mar", "Apr", "May", "Jun",
	"Jul", "Aug", "Sep", "Oct", "Nov", "Dec"
    };
    static char result[384];
    struct timeval tv;
    struct tm lt;
    struct tm gt;
    time_t now;
    long off;

    if (LogFormat != LOGFORMAT_SYSLOG && LogFormat != LOGFORMAT_RFC3339)
	return(LogTime());

    gettimeofday(&tv, NULL);
    now = tv.tv_sec;
    if (localtime_r(&now, &lt) == NULL || gmtime_r(&now, &gt) == NULL)
	return(LogTime());

    if (LogFormat == LOGFORMAT_SYSLOG) {
	/* the day of the month is padded with a space: "Apr  4" */
	snprintf(result, sizeof(result), "%s %2d %02d:%02d:%02d %s",
	    Month[lt.tm_mon], lt.tm_mday, lt.tm_hour, lt.tm_min, lt.tm_sec,
	    logHost());
	return(result);
    }

    /*
     * The offset of local time from UTC, from the difference of the two
     * broken-down times (struct tm has no tm_gmtoff on every system).
     * The days are counted across the end of a year, and a zone more
     * than a day from UTC (TZ=XXX-24:30) can make them differ by two.
     */
    off = (dayNumber(&lt) - dayNumber(&gt)) * 86400L +
	(lt.tm_hour - gt.tm_hour) * 3600L + (lt.tm_min - gt.tm_min) * 60L +
	(lt.tm_sec - gt.tm_sec);
    /*
     * RFC 3339 (section 5.6) writes the offset in hours and minutes below
     * 24 hours.  A zone whose offset has seconds (TZ=XXX-5:30:30) or is a
     * whole day (TZ=XXX-24) is written in UTC, as +00:00, so the line
     * still names the right moment.
     */
    if (off % 60 != 0 || labs(off) >= 24 * 3600L) {
	lt = gt;
	off = 0;
    }
    off /= 60;		/* minutes */

    snprintf(result, sizeof(result),
	"%04d-%02d-%02dT%02d:%02d:%02d.%06ld%c%02ld:%02ld %s",
	lt.tm_year + 1900, lt.tm_mon + 1, lt.tm_mday,
	lt.tm_hour, lt.tm_min, lt.tm_sec, (long)tv.tv_usec,
	(off < 0) ? '-' : '+', labs(off) / 60, labs(off) % 60,
	logHost());
    return(result);
}
