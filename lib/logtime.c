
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
 * Return the start of a log line, without the program name, in the format
 * logformat chose:
 *
 *	diablo	 2000-04-14 13:24:59.296		(as LogTime())
 *	syslog	 Apr 14 13:24:59 host			(RFC 3164, section 4.1.2)
 *	rfc3339	 2000-04-14T13:24:59.296123-05:00 host	(RFC 3339, section 5.6)
 *
 * The time is local time.  The system converts it (localtime_r(), and
 * strftime() for the fields and the offset from UTC: "%z", +hhmm, written
 * +hh:mm as RFC 3339 has it).  The month names come from a table, as RFC
 * 3164 has them, whatever locale the process runs in (an embedded Perl may
 * set one from the environment).  The caller adds " name[pid]: " for the
 * syslog forms.  This function is not thread safe.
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
    time_t now;
    char date[64];
    char zone[16];

    if (LogFormat != LOGFORMAT_SYSLOG && LogFormat != LOGFORMAT_RFC3339)
	return(LogTime());

    gettimeofday(&tv, NULL);
    now = tv.tv_sec;
    if (localtime_r(&now, &lt) == NULL)
	return(LogTime());

    if (LogFormat == LOGFORMAT_SYSLOG) {
	/* %e pads the day of the month with a space: "Apr  4" */
	if (strftime(date, sizeof(date), "%e %H:%M:%S", &lt) == 0)
	    return(LogTime());
	snprintf(result, sizeof(result), "%s %s %s",
	    Month[lt.tm_mon], date, logHost());
	return(result);
    }

    if (strftime(date, sizeof(date), "%Y-%m-%dT%H:%M:%S", &lt) == 0)
	return(LogTime());
    switch (strftime(zone, sizeof(zone), "%z", &lt)) {
    case 0:
	zone[0] = 0;	/* no offset known: none written */
	break;
    case 5:
	/* +hhmm -> +hh:mm */
	zone[6] = 0;
	zone[5] = zone[4];
	zone[4] = zone[3];
	zone[3] = ':';
	break;
    }
    snprintf(result, sizeof(result), "%s.%06ld%s %s",
	date, (long)tv.tv_usec, zone, logHost());
    return(result);
}
