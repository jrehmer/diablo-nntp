/*-
 * Copyright (c) 1998 Joe Greco and sol.net Network Services
 * All rights reserved.
 *
 * Redistribution and use in source and binary forms, with or without
 * modification, are permitted provided that the following conditions
 * are met:
 * 1. Redistributions of source code must retain the above copyright
 *    notice, this list of conditions and the following disclaimer.
 * 2. Redistributions in binary form must reproduce the above copyright
 *    notice, this list of conditions and the following disclaimer in the
 *    documentation and/or other materials provided with the distribution.
 *
 * THIS SOFTWARE IS PROVIDED BY THE AUTHOR AND CONTRIBUTORS ``AS IS'' AND
 * ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
 * IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
 * ARE DISCLAIMED.  IN NO EVENT SHALL THE AUTHOR OR CONTRIBUTORS BE LIABLE
 * FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
 * DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS
 * OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION)
 * HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT
 * LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY
 * OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF
 * SUCH DAMAGE.
 *
 */

/* Todo:	option for only filtering headers
 *		option for "early abort" like Cyclone does
 */

#include "defs.h"
#include <poll.h>	/* lib/defs.h includes it only when USE_POLL is set */

/*
 * Seconds the filter has for one article, to take it and to answer.  The
 * master queues no article for the feeds in that time.
 */
#define FILTER_TIMEOUT	60

/*
 * Seconds without a filter after one that hung (each start can cost the
 * master FILTER_TIMEOUT), and at least after one that failed but still runs
 * (it may be saving its state).
 */
#define FILTER_HUNG_PAUSE	300
#define FILTER_ALIVE_PAUSE	10

/* milliseconds to wait for the rest of an answer that did not end its line */
#define FILTER_REST_WAIT	5000

Prototype int DiabFilter(char *fpath, char *loc, int wireformat);
Prototype void DiabFilter_freeMem(void);
Prototype void DiabFilterClose(int dowait);
Prototype void DiabFilterReaped(pid_t pid);

static long long filterNowMs(void);
static time_t filterNow(void);
static int filterWait(int fd, int events, time_t end);
static ssize_t writeAll(int fd, char *buf, ssize_t len, time_t end);
static ssize_t readAnswer(void);
static void dropOldAnswer(time_t end);
void filter_failed(char *reason, char *fpath);
void open_filter_program(char *fpath);
int sizeit(int len);

int filter_fd_stdin = -1;
int filter_fd_stdout = -1;
int filter_fail_count = 0;
time_t filter_try_again = 0;
time_t filter_last_fail = -300;	/* none yet: filterNow() can begin at 0 */
pid_t filter_pid = 0;
static int filter_timed_out = 0;	/* for filter_failed() */
static char *filter_loc = NULL;		/* the article, for the log */
/* see dropOldAnswer() */
static int filter_open_line = 0;	/* the last read did not end with a LF */
static int filter_line_feed = 0;	/* a LF came since the last article */
static int filter_no_rest[2];		/* no rest came, without and behind a LF */

int filter_abufsiz = 0;
int filter_nbufsiz = 0;
char *filter_abuf = NULL;
char *filter_nbuf = NULL;
MemPool *filter_abufPool = NULL;
MemPool *filter_nbufPool = NULL;

/* milliseconds of a clock that a step of the wall clock does not move */
static long long
filterNowMs(void)
{
#ifdef CLOCK_MONOTONIC
    struct timespec ts;

    if (clock_gettime(CLOCK_MONOTONIC, &ts) == 0)
	return(ts.tv_sec * 1000LL + ts.tv_nsec / 1000000);
#endif
    return(time(NULL) * 1000LL);
}

static time_t
filterNow(void)
{
    return(filterNowMs() / 1000);
}

/*
 * Wait until fd is ready for events, at most until end (filterNow()).
 * Returns 0, or -1 with errno set, at the limit to ETIMEDOUT.  A filter
 * program is killed then with its process group: one that hangs does not see
 * that its pipes are closed.  Only while it is our child, running or not yet
 * reaped, is the number of the group surely its own (DiabFilterReaped()).
 * What it left behind lives on once its exit status has been collected, and
 * so does a program that left the group (setsid).
 */
static int
filterWait(int fd, int events, time_t end)
{
    struct pollfd pfd;
    time_t left;
    int r;

    pfd.fd = fd;
    pfd.events = events;
    while ((left = end - filterNow()) > 0) {
	if ((r = poll(&pfd, 1, (int)left * 1000)) > 0)
	    return(0);
	if (r < 0 && errno != EINTR)
	    return(-1);
    }
    logit(LOG_ERR, "External filter did not answer within %d seconds for article %s, closing it",
	FILTER_TIMEOUT, filter_loc);
    filter_timed_out = 1;
    if (filter_pid > 0)
	kill(-filter_pid, SIGKILL);
    errno = ETIMEDOUT;
    return(-1);
}

static ssize_t
writeAll(int fd, char *buf, ssize_t len, time_t end)
{
    size_t off = 0;
    ssize_t res;

    while (len) {
	if (filterWait(fd, POLLOUT, end) < 0)
	    return -1;
	if ((res = write(fd, buf+off, len)) > 0) {
	    off += res;
	    len -= res;
	} else if (res == 0) {
	    /* no progress: a retry would loop forever */
	    errno = EIO;
	    return off;
	} else if (errno != EAGAIN)
	    return res;
    }
    return off;
}

static ssize_t
readAnswer(void)
{
    /* one byte short of the buffer: DiabFilter() ends the answer with a NUL */
    ssize_t n = read(filter_fd_stdout, filter_abuf, filter_abufsiz - 1);

    if (n > 0) {
	filter_open_line = (filter_abuf[n - 1] != '\n');
	if (memchr(filter_abuf, '\n', n) != NULL) {
	    filter_line_feed = 1;
	    filter_no_rest[0] = 0;
	}
    }
    return(n);
}

/*
 * What the filter has sent before an article goes out is no answer to it, but
 * the rest of an earlier one that came in parts, or a second line (D-663).
 * If the last answer did not end its line, wait for the rest, FILTER_REST_WAIT
 * in all, but not past end.  If the line has no end then, the filter may send
 * no line ends, or something behind the last one: do not wait each time.
 */
static void
dropOldAnswer(time_t end)
{
    struct pollfd pfd;
    long long rest = filterNowMs() + FILTER_REST_WAIT;
    long long left;
    int r;

    if (rest > end * 1000LL)
	rest = end * 1000LL;
    pfd.fd = filter_fd_stdout;
    pfd.events = POLLIN;
    do {
	left = 0;
	if (filter_open_line && !filter_no_rest[filter_line_feed])
	    left = rest - filterNowMs();
	r = poll(&pfd, 1, (left > 0) ? (int)left : 0);
	if (r == 0 || (r < 0 && errno != EINTR) || (r > 0 && readAnswer() <= 0))
	    break;
	/* go on until nothing is there, but not for ever */
    } while (filterNowMs() < rest + 1000);
    if (filter_open_line)
	filter_no_rest[filter_line_feed] = 1;
    filter_line_feed = 0;
}

void
DiabFilter_freeMem(void)
{
	if (filter_abufPool) {
		freePool(&filter_abufPool);
		filter_abufPool = NULL;
		filter_abuf = NULL;
	}

	if (filter_nbufPool) {
		freePool(&filter_nbufPool);
		filter_nbufPool = NULL;
		filter_nbuf = NULL;
	}
}

void 
filter_failed(char *reason, char *fpath)
{
	int delay;
	time_t now = filterNow();

	if (filter_timed_out) {
		filter_timed_out = 0;
		delay = FILTER_HUNG_PAUSE;
	} else {
		/* Yeah, yeah, it's hokey. */
		if (now - filter_last_fail < 300) {
			filter_fail_count++;
		} else if (filter_fail_count > 0) {
			filter_fail_count--;
		}
		filter_last_fail = now;
		delay = filter_fail_count * filter_fail_count;
		delay = (delay > 900) ? 900 : delay;
	}
	filter_try_again = now + delay;
	logit(LOG_ERR, "diab-filter(%s): filter failed, %s, sleeping for %d seconds\n", fpath, reason, delay);
}

/* the main loop has reaped pid: another process can get that number now */
void
DiabFilterReaped(pid_t pid)
{
	if (pid == filter_pid)
		filter_pid = 0;
}

/*
 * dowait 0: only close.  1: at the end of diablo, wait up to 10 s for the
 * filter to end by itself.  2: the filter failed and the master has feeds to
 * serve: wait up to 1 s, for the log.  One that takes longer is left to the
 * wait3() of the master, and the next one is not started at once beside it.
 */
void 
DiabFilterClose(int dowait)
{
	int status, rval, loop;

	if (! (filter_fd_stdin < 0)) {
		close(filter_fd_stdin);
		filter_fd_stdin = -1;
	}
	if (! (filter_fd_stdout < 0)) {
		close(filter_fd_stdout);
		filter_fd_stdout = -1;
		filter_open_line = filter_line_feed = 0;
		filter_no_rest[0] = filter_no_rest[1] = 0;
	}
	if (dowait && filter_pid) {
		for (loop = 0; loop <= 10; loop++) {
			if ((rval = waitpid(filter_pid, &status, WNOHANG)) < 0) {
				logit(LOG_ERR, "External filter waitpid for %d failed: %m", filter_pid);
				filter_pid = 0;
				return;
			}
			if (rval == 0) {
				/* still running: status is not set */
				if (loop == 10)
					break;
				if (dowait == 2)
					usleep(100000);
				else
					sleep(1);
				continue;
			}
			if (WIFEXITED(status)) {
				if (WEXITSTATUS(status)) {
					logit(LOG_ERR, "External filter returned exit %d", WEXITSTATUS(status));
				} else {
					logit(LOG_NOTICE, "External filter exited normally");
				}
				filter_pid = 0;
				return;
			}
			if (WIFSIGNALED(status)) {
				logit(LOG_ERR, "External filter exited on signal %d", WTERMSIG(status));
				filter_pid = 0;
				return;
			}
			sleep(1);
		}
		if (dowait == 2) {
			time_t now = filterNow();

			if (filter_try_again < now + FILTER_ALIVE_PAUSE)
				filter_try_again = now + FILTER_ALIVE_PAUSE;
			logit(LOG_ERR, "External filter (pid %d) is still running 1 second after it failed, no new one for %d seconds",
				(int)filter_pid, (int)(filter_try_again - now));
		} else {
			logit(LOG_ERR, "filter failed to exit");
		}
		filter_pid = 0;
		return;
	}
}

void
open_filter_program(char *fpath)
{
	int stdinfds[2];
	int stdoutfds[2];
	int nfd;
	pid_t newpid;

	if (filter_try_again) {
		if (filterNow() < filter_try_again) {
			return;
		}
		filter_try_again = 0;
	}

	if (! (*fpath == '/')) {
		/* Not a path name!  Guess that it is a TCP connection */
		if ((nfd = connect_tcp_socket(fpath, 0, 0)) < 0) {
			logit(LOG_ERR, "couldnt connect to remote filter (%s): %m", fpath);
			filter_failed("couldnt connect to remote filter", fpath);
			return;
		}
		filter_fd_stdin = nfd;
		filter_fd_stdout = nfd;

		if (fcntl(filter_fd_stdin, F_SETFD, 1) < 0) {
			logit(LOG_ERR, "fcntl filter stdin: %m");
		}
		if (fcntl(filter_fd_stdout, F_SETFD, 1) < 0) {
			logit(LOG_ERR, "fcntl filter stdout: %m");
		}
		filter_pid = 0;

		/* a write that blocks would have no time limit */
		if (fcntl(filter_fd_stdin, F_SETFL, O_NONBLOCK) < 0) {
			logit(LOG_ERR, "fcntl filter nonblock: %m");
			filter_failed("cant set nonblocking", fpath);
			DiabFilterClose(0);
			return;
		}

		/* "Woohoo!" */
		logit(LOG_NOTICE, "filter connected to remote filter");
		return;
	}

	if (pipe(stdinfds) < 0) {
		filter_failed("cant create pipe", fpath);
		return;
	}

	if (pipe(stdoutfds) < 0) {
		filter_failed("cant create pipe", fpath);
		close(stdinfds[0]);
		close(stdinfds[1]);
		return;
	}

	/* before the fork: a write that blocks would have no time limit */
	if (fcntl(stdinfds[1], F_SETFL, O_NONBLOCK) < 0) {
		logit(LOG_ERR, "fcntl filter nonblock: %m");
		filter_failed("cant set nonblocking", fpath);
		close(stdinfds[0]);
		close(stdinfds[1]);
		close(stdoutfds[0]);
		close(stdoutfds[1]);
		return;
	}

	/* We foolishly assume SIGPIPE has been handled elsewhere as SIG_IGN */
	/* Assumption is the mother ... XXX */

	if ((newpid = fork()) < 0) {
		filter_failed("cant create child process", fpath);
		close(stdinfds[0]);
		close(stdinfds[1]);
		close(stdoutfds[0]);
		close(stdoutfds[1]);
		return;
	}

	if (! newpid) {
		/* Child processing. */

		/* filterWait() kills the filter with all that it started */
		setpgid(0, 0);

		if (dup2(stdinfds[0], fileno(stdin)) < 0) {
			filter_failed("cant dup2 stdin", fpath);
			close(stdinfds[0]);
			close(stdinfds[1]);
			close(stdoutfds[0]);
			close(stdoutfds[1]);
			exit(1);
		}
		close(stdinfds[0]);
		close(stdinfds[1]);

		if (dup2(stdoutfds[1], fileno(stdout)) < 0) {
			filter_failed("cant dup2 stdout", fpath);
			close(fileno(stdin));
			close(stdoutfds[0]);
			close(stdoutfds[1]);
			exit(1);
		}
		close(stdoutfds[0]);
		close(stdoutfds[1]);

		execl(fpath, fpath, NULL);
		filter_failed("cant exec external filter", fpath);
		close(fileno(stdin));
		close(fileno(stdout));
		exit(1);
	}
	/* Parent processing. */

	close(stdinfds[0]);
	close(stdoutfds[1]);

	filter_fd_stdin = stdinfds[1];
	filter_fd_stdout = stdoutfds[0];

	if (fcntl(filter_fd_stdin, F_SETFD, 1) < 0) {
		logit(LOG_ERR, "fcntl filter stdin: %m");
	}
	if (fcntl(filter_fd_stdout, F_SETFD, 1) < 0) {
		logit(LOG_ERR, "fcntl filter stdout: %m");
	}
	filter_pid = newpid;

	/* "Woohoo!" */
	logit(LOG_NOTICE, "External filter launched");
	return;
}

int 
sizeit(int len)
{
	int c = 0;

	while (len >>= 1) {
		c++;
	}
	len = 2;
	while (c--) {
		len <<= 1;
	}
	return(len);
}

int 
DiabFilter(char *fpath, char *loc, int wireformat)
{
	int rval, count, eoln, nbytes, llen;
	char *aptr, *nptr, *pptr;
	time_t end;

	if (! loc || ! (aptr = strrchr(loc, ','))) {
		return(-1);
	}

	llen = atoi(aptr + 1);	/* get article length */

	/*
	 * diab_read() puts the article after sizeof(SpoolArtHdr) bytes and
	 * a NUL after it, also for an old record without a header.  The
	 * buffer is that rounded up to a power of two, and the stuffed copy
	 * twice that plus 6: both must fit an int, so the buffer is at
	 * most 2^29 (512 MB) and the record less than that.  A larger one
	 * passes unjudged, as an unreadable one does.
	 */
	if (llen < 0 ||
	    llen > (1 << 29) - 1 - (int)sizeof(SpoolArtHdr) - 1) {
		logit(LOG_ERR, "diab-filter(%s): cannot read article %s (too large), not filtered",
			fpath, loc);
		return(-1);
	}
	llen += sizeof(SpoolArtHdr) + 1;
	if (llen >= filter_abufsiz) {
		count = sizeit(llen);
		if (filter_abuf) {
			freePool(&filter_abufPool);
			filter_abufPool = NULL;
			filter_abuf = NULL;
		}
		aptr = nzalloc(&filter_abufPool, count);
		if (aptr == NULL) {
			logit(LOG_ERR, "zalloc %d failed", count);
			return(-1);
		}
		filter_abufsiz = count;
		filter_abuf = aptr;

		count = filter_abufsiz * 2 + 6;
		if (filter_nbuf) {
			freePool(&filter_nbufPool);
			filter_nbufPool = NULL;
			filter_nbuf = NULL;
		}
		nptr = nzalloc(&filter_nbufPool, count);
		if (nptr == NULL) {
			logit(LOG_ERR, "zalloc %d failed", count);
			return(-1);
		}
		filter_nbufsiz = count;
		filter_nbuf = nptr;
	}

	if (filter_fd_stdin < 0) {
		open_filter_program(fpath);
	}
	if (filter_fd_stdin < 0) {
		return(-1);
	}

	if ((rval = diab_read(loc, filter_abuf, filter_abufsiz)) < 0) {
		/* it passes unjudged, as with a failed filter: say so */
		logit(LOG_ERR, "diab-filter(%s): cannot read article %s, not filtered",
			fpath, loc);
		return(-1);
	}

	count = rval;
	aptr = filter_abuf + sizeof(SpoolArtHdr);
	nptr = filter_nbuf;
	pptr = aptr;
	/*
	 * In text mode the article starts at a line start: a first line
	 * beginning with "." is dot-stuffed like the other lines.  The
	 * feeder stores it unstuffed; sent as ".\r\n" it ended the article
	 * for the filter, which answered twice; with the answers in separate
	 * reads the following articles got the answer meant for the one
	 * before.  A wireformat article is stored stuffed; a bare LF before
	 * a dot goes out as CRLF with an added stuffing dot.
	 */
	eoln = wireformat ? 0 : 1;
	while (count--) {
		if (wireformat) {
			int stuff = *aptr == '\n' && *pptr != '\r' &&
			    count > 0 && aptr[1] == '.';

			if (stuff)
			    *nptr++ = '\r';
			if (*pptr == '\r' && *aptr == '\n')
			    eoln = 1;
			pptr = aptr;
			*nptr++ = *aptr++;
			if (stuff)
			    *nptr++ = '.';
		} else if (*aptr == '\n') {
			*nptr++ = '\r';
			*nptr++ = *aptr++;
			eoln = 1;
		} else {
			if (eoln) {
				if (*aptr == '.') {
					*nptr++ = '.';
				}
				eoln = 0;
			}
			*nptr++ = *aptr++;
		}
	}
	if (! eoln) {
		logit(LOG_ERR, "article did not end with a return: %s", loc);
		*nptr++ = '\r';
		*nptr++ = '\n';
	}
	if (!wireformat || rval < 5 || strncmp(nptr - 5, "\r\n.\r\n", 5) != 0) {
		*nptr++ = '.';
		*nptr++ = '\r';
		*nptr++ = '\n';
	}

	nbytes = nptr - filter_nbuf;

	/* Send the article to the filter ... */
	filter_loc = loc;
	end = filterNow() + FILTER_TIMEOUT;
	dropOldAnswer(end);
	if ((rval = writeAll(filter_fd_stdin, filter_nbuf, nbytes, end)) != nbytes) {
		logit(LOG_ERR, "filter write failure: wanted to write %d, wrote %d: %m", nbytes, rval);
		filter_failed("write", fpath);
		DiabFilterClose(2);
		return(-1);
	}

	/* Get the response of the filter: only its first octet counts */
	filter_abuf[0] = '\0';
	do {
		if ((rval = filterWait(filter_fd_stdout, POLLIN, end)) == 0)
			rval = readAnswer();
	} while (rval < 0 && errno == EAGAIN);
	if (rval <= 0) {
		logit(LOG_ERR, "filter read failure: got %d: %m", rval);
		filter_failed("read", fpath);
		DiabFilterClose(2);
		return(-1);
	}
	filter_abuf[rval] = '\0';
	if (DebugOpt > 1)
	    printf("External filter response: %s\n", filter_abuf);

	filter_abuf[rval] = '\0';

	if (*filter_abuf == '3') {
		return(0);
	}
	if (*filter_abuf == '4') {
		return(1);
	}
	logit(LOG_ERR, "filter read failure: got unknown response: %s",
			filter_abuf);
	return(-1);
}

