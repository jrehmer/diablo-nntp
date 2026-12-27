package e2e

// The diablo master waits for the external filter (feederfilter): how long, and what it does
// with a filter that failed (D-219, D-220). Helpers: filter_firstline_test.go.

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
)

// firstRunFilter is an external filter that does what first says when it is started for the
// first time and judges by the subject ("spam") every time after that.
func firstRunFilter(first string) string {
	return `#!/bin/sh
exec 2> /dev/null
cr=$(printf '\r')
article() {
    ans=335
    while IFS= read -r line; do
        printf '%s\n' "$line" >> @home@/filter.log
        case "$line" in
        "Subject: spam$cr") ans="435 spam" ;;
        ".$cr") return 0 ;;
        esac
    done
    return 1
}
if [ ! -e @home@/filter.first ]; then
    : > @home@/filter.first
    ` + first + `
    exit 0
fi
while article; do echo "$ans"; done
`
}

// logWithin waits up to d until the general log of the site has text.
func logWithin(s *Site, d time.Duration, text string) bool {
	return outqWithin(d, func() bool { return strings.Contains(generalLog(s), text) })
}

// filterShimSource is an LD_PRELOAD shim for diablo. While the file exists, $FILTERSHIM.wall puts
// the wall clock (time()) ahead by the seconds in it, $FILTERSHIM.mono does the same with
// CLOCK_MONOTONIC (-100: it stands at 100), $FILTERSHIM.nonblock makes fcntl(F_SETFL, O_NONBLOCK) fail,
// $FILTERSHIM.intr interrupts each poll() for input on one descriptor after that many milliseconds
// without any, and $FILTERSHIM.frac moves CLOCK_MONOTONIC so that a process that finds the file reads
// a second with that many milliseconds; from then on the clock goes on as usual.
const filterShimSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>

/* <time.h> of NetBSD renames the function: the libc symbol has the same new name */
#ifdef __NetBSD__
#define GETTIME_NAME "__clock_gettime50"
#else
#define GETTIME_NAME "clock_gettime"
#endif

typedef int (*fcntl_fn)(int, int, ...);
typedef int (*gettime_fn)(clockid_t, struct timespec *);
typedef int (*poll_fn)(struct pollfd *, nfds_t, int);
#define gettime(id, ts) ((gettime_fn)dlsym(RTLD_NEXT, GETTIME_NAME))(id, ts)

/* the number in $FILTERSHIM<ext>, 0 when there is no such file */
static long
shim(const char *ext)
{
    char name[4200], buf[32];
    ssize_t n;
    int fd;

    snprintf(name, sizeof(name), "%s%s", getenv("FILTERSHIM"), ext);
    if ((fd = open(name, O_RDONLY)) < 0)
	return(0);
    n = read(fd, buf, sizeof(buf) - 1);
    close(fd);
    buf[n > 0 ? n : 0] = 0;
    return(atol(buf));
}

int
clock_gettime(clockid_t id, struct timespec *ts)
{
    int r = gettime(id, ts), e = errno;
    long n = id == CLOCK_MONOTONIC ? shim(".mono") : 0;
    long f = id == CLOCK_MONOTONIC ? shim(".frac") : 0;
    static long frac, add;

    if (f != frac) {
	frac = f;
	add = f * 1000000 - ts->tv_nsec;
	if (add < 0)
	    add += 1000000000;
    }
    if (f != 0 && (ts->tv_nsec += add) >= 1000000000) {
	ts->tv_nsec -= 1000000000;
	ts->tv_sec++;
    }
    ts->tv_sec = n < 0 ? -n : ts->tv_sec + n;
    errno = e;
    return(r);
}

time_t
time(time_t *p)
{
    struct timespec now;
    int e = errno;

    gettime(CLOCK_REALTIME, &now);
    now.tv_sec += shim(".wall");
    if (p != NULL)
	*p = now.tv_sec;
    errno = e;
    return(now.tv_sec);
}

int
poll(struct pollfd *p, nfds_t n, int ms)
{
    poll_fn real = (poll_fn)dlsym(RTLD_NEXT, "poll");
    long intr = n == 1 && p->events == POLLIN ? shim(".intr") : 0;
    int r;

    if (intr == 0 || ms <= intr)
	return(real(p, n, ms));
    if ((r = real(p, n, (int)intr)) == 0) {
	errno = EINTR;
	r = -1;
    }
    return(r);
}

static int
call(const char *name, int fd, int cmd, void *arg)
{
    fcntl_fn real = (fcntl_fn)dlsym(RTLD_NEXT, name);

    if (real == NULL)
	real = (fcntl_fn)dlsym(RTLD_NEXT, "fcntl");
    /* not the way back to blocking: the main process needs that for dicmd on illumos */
    return(cmd == F_SETFL && ((long)arg & O_NONBLOCK) && shim(".nonblock") > 0 ? (errno = EINVAL, -1) : real(fd, cmd, arg));
}

#define WRAP(name) \
int name(int fd, int cmd, ...) \
{ \
    va_list va; \
    void *arg; \
    va_start(va, cmd); \
    arg = va_arg(va, void *); \
    va_end(va); \
    return(call(#name, fd, cmd, arg)); \
}

WRAP(fcntl)
WRAP(fcntl64)
`

// filterShim returns the environment that loads the shim, and set, which writes $FILTERSHIM.<what>.
func filterShim(t *testing.T) (env []string, set func(what string, n int)) {
	t.Helper()
	so := preloadShim(t, "filtershim", filterShimSource)
	base := filepath.Join(t.TempDir(), "shim")
	return []string{lockFaultEnv(so), "FILTERSHIM=" + base}, func(what string, n int) {
		// in one step: diablo reads it at any time
		err := os.WriteFile(base+".new", []byte(strconv.Itoa(n)), 0o644)
		if err = errors.Join(err, os.Rename(base+".new", base+"."+what)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFilterFailedNotWaitedFor (D-219): the filter reads the article, closes its output without
// an answer and stays there (it ends when the test removes its directory). The master takes it
// as failed and must go on with the feeds soon: from the line "filter failed, read" in the
// general log to "is still running" it may take 5 s (it is 1 s, and 10 s before the fix), and
// the article is then in the queues of both feeds, not judged. No new filter may run beside the
// old one for 10 s: an article 5 s later is not judged, and one after the pause is. The test
// puts the clocks ahead for that; a step of the wall clock must not end the pause.
func TestFilterFailedNotWaitedFor(t *testing.T) {
	env, set := filterShim(t)
	s := filterSite(t, firstRunFilter(`article
    exec >&-
    while [ -e @home@/filter.first ]; do sleep 1; done`), "", nil, env...)
	id := msgID(t)
	injectLines(t, s, id, newArticle(id, "e2e.test", "ham", "body"))
	if !logWithin(s, 20*time.Second, "filter failed, read") {
		t.Fatal("no \"filter failed, read\" in the general log 20 s after the article")
	}
	start := time.Now()
	if !logWithin(s, 20*time.Second, "is still running 1 second after it failed, no new one for 10 seconds") {
		t.Fatalf("the general log does not say that the filter still runs, 20 s after it failed:\n%s", generalLog(s))
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the master waited %.1f s for the failed filter to end, want about 1 s", d.Seconds())
	}
	for _, label := range []string{OutLabel, "spamonly"} {
		if !outqWithin(10*time.Second, func() bool { return queued(t, s, label, id)[0] }) {
			t.Errorf("the article is not in the queue of %s", label)
		}
	}
	set("wall", 1000)
	set("mono", 5)
	early, spam := msgID(t), msgID(t)
	injectLines(t, s, early, newArticle(early, "e2e.test", "spam", "body"))
	if !outqWithin(10*time.Second, func() bool { return queued(t, s, OutLabel, early)[0] }) {
		t.Error("a new filter was started beside the one that still runs")
	}
	set("mono", 11)
	injectLines(t, s, spam, newArticle(spam, "e2e.test", "spam", "body"))
	if !outqWithin(10*time.Second, func() bool { return queued(t, s, "spamonly", spam)[0] }) {
		t.Error("the spam article after the pause is not in the onlyspam feed")
	}
	if queued(t, s, OutLabel, spam)[0] {
		t.Error("the spam article after the pause is in the nospam feed: no filter judged it")
	}
}

// pidGone reports whether the process pid has ended. A zombie counts: the process that takes
// orphans may not reap them (Linux, in a container).
func pidGone(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return true
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err == nil && strings.Contains(string(b), ") Z ")
}

// filterHangs is a filter that starts another program, as a wrapper script does, and never
// answers. The other program does not see that the pipes are closed; it writes its pid.
const filterHangs = `sh -c 'echo $$ > @home@/filter.pid; while [ -e @home@/filter.first ]; do sleep 1; done'`

// remoteFilter is a filter on a TCP port. It reads the first article and answers on that
// connection only when late is closed, with 335; on every later connection it answers at once
// by the subject. At the end of the test it lets go of the first one, also when the test failed
// before late. It returns the address as feederfilter takes it.
func remoteFilter(t *testing.T, late <-chan struct{}) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = l.Close() })
	go func() {
		for n := 0; ; n++ {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				answer := "335\r\n"
				for r := bufio.NewScanner(c); r.Scan(); {
					if n > 0 && r.Text() == "Subject: spam" {
						answer = "435 spam\r\n"
					} else if r.Text() == "." {
						if n == 0 {
							select {
							case <-late:
							case <-done:
								return
							}
						}
						_, _ = c.Write([]byte(answer))
						answer = "335\r\n"
					}
				}
			}()
		}
	}()
	return strings.Replace(l.Addr().String(), ":", ".", 1)
}

// injectOnConn is injectLines on an open connection: while the master waits for the filter it
// takes no new one.
func injectOnConn(p *client.Conn, id string, lines []string) {
	p.ExpectCmd(335, "IHAVE %s", id)
	p.MustSend(client.Stuff(lines))
	p.ExpectStatus(235, "IHAVE "+id)
}

// TestFilterHangs (D-220): the external filter does not answer for the first article. The peer
// sends that one and a second one ("ham") on one connection. The master must give the filter up
// after 60 s (the test waits 100 s), name the article in the log and go on: the second article
// reaches the nospam feed. The filter then gets a pause of 300 s, and the test puts the clocks
// ahead: a third article ("spam") 280 s later is not judged, also when the wall clock makes a step
// of 1000 s, and a fourth one ("spam"), after the pause, must get its own verdict from the new
// filter and reach only the onlyspam feed. The cases, at the same time:
//   - no answer: the filter reads the article, then hangs ("ends meanwhile": a program it left does);
//   - does not read: it hangs at once, and the article (325 KB) does not fit in the pipe;
//   - remote: a filter on a TCP port that answers the first article ("335", not spam) after it
//     was given up: that is not the answer for the fourth article.
//
// The program that hung must be gone, also the one that the filter script had started. Fails
// before the fix: after 100 s the master still waits for the filter.
//
// In the case "slow" the filter answers after 5 s: that verdict counts, and the filter stays. In the
// case "ended" the filter starts a program that does the work, and ends. diablo reaps it, and another
// process group could then get its number: the master must give up the program that hangs at the
// second article, but send no signal.
func TestFilterHangs(t *testing.T) {
	hungLine := regexp.MustCompile(`External filter did not answer within 60 seconds for article \S+/B\.[0-9a-f]+:[0-9]+,[0-9]+, closing it`)
	late := make(chan struct{})
	for _, tc := range []struct {
		name, filter, failed, ended string
		body                        []string
	}{
		{"no answer", firstRunFilter("article\n    " + filterHangs), "read", "on signal 9", []string{"body"}},
		{"does not read", firstRunFilter(filterHangs), "write", "on signal 9", hexLines(1, 5000)},
		{"ends meanwhile", firstRunFilter("exec 3<&0\n    (article; " + filterHangs + ") <&3 &"), "read", "normally", []string{"body"}},
		{"remote", "", "read", "", []string{"body"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, set := filterShim(t)
			conf := map[string]string{}
			if tc.filter == "" {
				conf["feederfilter"] = remoteFilter(t, late)
			}
			s := filterSite(t, tc.filter, "", conf, env...)
			first, ham, early, spam := msgID(t), msgID(t), msgID(t), msgID(t)
			p := s.Peer(t)
			start := time.Now()
			injectOnConn(p, first, newArticle(first, "e2e.test", "spam", tc.body...))
			injectOnConn(p, ham, newArticle(ham, "e2e.test", "ham", "body"))
			if !logWithin(s, 100*time.Second, "filter failed, "+tc.failed) {
				t.Fatalf("the master still waits for the filter after 100 s (no \"filter failed, %s\" in the general log)", tc.failed)
			}
			if tc.filter == "" {
				close(late)
			}
			if d := time.Since(start); d < 59*time.Second {
				t.Errorf("the master gave the filter up after %.1f s, want 60 s", d.Seconds())
			}
			if log := generalLog(s); !hungLine.MatchString(log) || !strings.Contains(log, "sleeping for 300 seconds") {
				t.Errorf("the general log does not name the article or the pause of 300 s:\n%s", log)
			}
			set("wall", 1000)
			set("mono", 280)
			injectOnConn(p, early, newArticle(early, "e2e.test", "spam", "body"))
			if !outqWithin(10*time.Second, func() bool { return queued(t, s, OutLabel, early)[0] }) {
				t.Error("the spam article 280 s after the filter was given up is not in the nospam feed: the pause was shorter")
			}
			set("mono", 301)
			injectOnConn(p, spam, newArticle(spam, "e2e.test", "spam", "body"))
			if !outqWithin(20*time.Second, func() bool { return queued(t, s, "spamonly", spam)[0] }) {
				t.Errorf("the spam article after the filter was given up is not in the onlyspam feed")
			}
			if got := queued(t, s, OutLabel, first, ham, spam); !slices.Equal(got, []bool{true, true, false}) {
				t.Errorf("queued for the nospam feed (first, ham, spam): %v, want [true true false]", got)
			}
			if tc.filter == "" {
				return
			}
			b, _ := os.ReadFile(filepath.Join(s.Dir, "filter.pid"))
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatalf("filter.pid: %v", err)
			}
			if !outqWithin(10*time.Second, func() bool { return pidGone(pid) }) {
				t.Errorf("the program that hung is still there (pid %d)", pid)
			}
			if log := generalLog(s); !strings.Contains(log, "External filter exited "+tc.ended) {
				t.Errorf("the general log does not say how the filter ended:\n%s", log)
			}
		})
	}
	t.Run("slow", func(t *testing.T) {
		t.Parallel()
		s := filterSite(t, firstRunFilter(`article; sleep 5; echo "$ans"
    while article; do echo "$ans"; done`), "", nil)
		spam, ham := msgID(t), msgID(t)
		injectLines(t, s, spam, newArticle(spam, "e2e.test", "spam", "body"))
		if !logWithin(s, 20*time.Second, "External filter launched") {
			t.Fatal("diablo did not start the external filter")
		}
		injectLines(t, s, ham, newArticle(ham, "e2e.test", "ham", "body"))
		filterJudged(t, s, []string{spam, ham}, []bool{false, true}, []bool{true, false}, 2)
		if log := generalLog(s); strings.Contains(log, "filter failed") {
			t.Errorf("the slow filter was taken as failed:\n%s", log)
		}
	})
	t.Run("ended", func(t *testing.T) {
		t.Parallel()
		s := filterSite(t, firstRunFilter(`echo $$ > @home@/filter.first; exec 3<&0
    (article; echo "$ans"; article; `+filterHangs+`) <&3 &`), "", nil)
		pid := func(name string) int {
			n, err := strconv.Atoi(strings.TrimSpace(mustRead(t, filepath.Join(s.Dir, name))))
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		ham, spam := msgID(t), msgID(t)
		injectLines(t, s, ham, newArticle(ham, "e2e.test", "ham", "body"))
		filterJudged(t, s, []string{ham}, []bool{true}, []bool{false}, 1)
		if !outqWithin(20*time.Second, func() bool { return syscall.Kill(pid("filter.first"), 0) == syscall.ESRCH }) {
			t.Fatal("setup: diablo did not reap the filter program that ended")
		}
		injectLines(t, s, spam, newArticle(spam, "e2e.test", "spam", "body"))
		if !logWithin(s, 100*time.Second, "filter failed, read") || !outqWithin(10*time.Second, func() bool { return queued(t, s, OutLabel, spam)[0] }) {
			t.Error("the master still waits for the filter")
		}
		if pidGone(pid("filter.pid")) {
			t.Error("diablo sent a signal to a process group that it no longer knows as that of the filter")
		}
	})
}

// TestFilterNotNonblocking (D-220): diablo cannot make its end of the pipe or the connection to the
// filter nonblocking (a preloaded library refuses it). A write could then block without a limit, so
// that filter must not be used: the article, too big for the pipe of a filter that never reads,
// goes to both feeds, not judged, and so do the next five. Fails without the check: the master
// waits in write() or for the answer. The pauses after the first three failures must be 0, 1 and 4 s,
// also when the monotonic clock is still under 300 s, as on a host that has just started. The other
// three come 400 s apart: 1, 0 and 0 s (D-618: the count of the failures went below 0, and the pause
// is its square: 0, 1 and 4 s, and longer with each further one).
func TestFilterNotNonblocking(t *testing.T) {
	for name, clock := range map[string]int{"program": 100, "remote": 1000} {
		t.Run(name, func(t *testing.T) {
			env, set := filterShim(t)
			conf := map[string]string{}
			if name == "remote" {
				conf["feederfilter"] = remoteFilter(t, nil)
			}
			s := filterSite(t, firstRunFilter(filterHangs), "", conf, env...)
			p := s.Peer(t)
			s.Dicmd(t, "status") // answered only after diablo made its pipe from the peer's process nonblocking
			set("nonblock", 1)   // now: the connection of the peer is there
			// seconds after the first one, when the pause of the one before is over
			for i, at := range []int{0, 1, 4, 404, 804, 1204} {
				id, body := msgID(t), []string{"body"}
				if i == 0 {
					body = hexLines(1, 5000)
				}
				set("mono", -clock-at)
				injectOnConn(p, id, newArticle(id, "e2e.test", "ham", body...))
				for _, label := range []string{OutLabel, "spamonly"} {
					if !outqWithin(10*time.Second, func() bool { return queued(t, s, label, id)[0] }) {
						t.Errorf("article %d is not in the queue of %s", i+1, label)
					}
				}
			}
			var pauses []string
			for _, m := range regexp.MustCompile(`failed, cant set nonblocking, sleeping for (\d+) seconds`).FindAllStringSubmatch(generalLog(s), -1) {
				pauses = append(pauses, m[1])
			}
			if want := []string{"0", "1", "4", "1", "0", "0"}; !slices.Equal(pauses, want) {
				t.Errorf("pauses of %q seconds after \"cant set nonblocking\" in the general log, want %q", pauses, want)
			}
		})
	}
}

// TestFilterAnswerInParts (D-663): what an external filter sends beside the first part of an answer belongs
// to that article. Four articles, spam, ham, spam and ham, must get their own verdicts when the filter
//   - sends an answer in two parts, "43" and 0.3 s later "5 text", while the next article waits already;
//   - sends a second line after the answer (the next article comes after that);
//   - sends no line end, or a NUL behind the line end, in the same write or 0.3 s later in one of its
//     own. diablo waits 5 s for the rest of the first answer, and not again: the filter has all four
//     within 12 s;
//   - sends the NUL only when the next article comes. It counts as the answer to that article, so only the
//     time is checked: again 12 s;
//   - sends the rest of the first answer only when the next article comes, after those 5 s. It counts for
//     that article, which goes to both feeds. The third one comes when all is sent, and for the rest of
//     its answer diablo must wait again.
//
// All but "no line end", "NUL behind it" and "late NUL" fail before the fix: the rest is taken for the answer to
// the next article, which goes to both feeds then, and later articles get the verdict of an earlier one.
func TestFilterAnswerInParts(t *testing.T) {
	// whole: the articles that wait until the answers before them are there
	for _, tc := range []struct{ name, answer, whole string }{
		{"two parts", `printf %s "${ans%?}"; sleep 0.3; echo "5 text"`, ""},
		{"second line", `echo "$ans"; sleep 0.3; echo "a second line"`, "123"},
		{"no line end", `printf %s "$ans"`, ""},
		// one write: the printf of bash makes two of it, and the NUL can miss the wait then
		{"NUL behind it", `printf '%s\n\000' "$ans" > @home@/answer; cat @home@/answer`, ""},
		{"NUL in its own write", `echo "$ans"; sleep 0.3; printf '\000'`, "123"},
		{"late NUL", `echo "$ans"; read -r line; printf '\000'`, ""},
		{"late part", `printf %s "${ans%?}"; [ -s @home@/filter.done ] && sleep 0.3 || read -r line; echo "5 text"`, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := filterSite(t, `#!/bin/sh
cr=$(printf '\r')
ans=335
while IFS= read -r line; do
    printf '%s\n' "$line" >> @home@/filter.log
    case "$line" in
    "Subject: spam$cr") ans=435 ;;
    ".$cr") `+tc.answer+`; ans=335; echo >> @home@/filter.done ;;
    esac
done
`, "", nil)
			p := s.Peer(t)
			start := time.Now()
			var ids []string
			for i, subj := range []string{"spam", "ham", "spam", "ham"} {
				if strings.Contains(tc.whole, strconv.Itoa(i)) && !outqWithin(20*time.Second, func() bool {
					b, _ := os.ReadFile(filepath.Join(s.Dir, "filter.done"))
					return len(b) == i
				}) {
					t.Fatalf("the filter has not answered %d articles", i)
				}
				ids = append(ids, msgID(t))
				injectOnConn(p, ids[i], newArticle(ids[i], "e2e.test", subj, "body"))
			}
			// without filterJudged(): with a wrong verdict that takes 15 s itself
			if !outqWithin(12*time.Second-time.Since(start), func() bool {
				b, _ := os.ReadFile(filepath.Join(s.Dir, "filter.log"))
				return strings.Count(string(b), "\n.\r\n") == 4
			}) {
				t.Errorf("the filter did not get four articles within 12 s, want about 5 s: the master waits for the end of each answer")
			}
			if tc.name != "late NUL" {
				filterJudged(t, s, ids, []bool{false, true, false, true}, []bool{true, tc.name == "late part", true, false}, 4)
			}
		})
	}
}

// TestFilterRestWait (D-663): an external filter does not end the line of its first answer, and diablo waits for
// the rest before it sends the next article: 5 s in all.
//   - "one more part": one more byte comes after 3 s, and no line end. The second article must reach the
//     filter within 7.5 s. With 5 s for each part it took 8 s.
//   - "interrupted": nothing comes, and a preloaded library interrupts the wait each second. Within 7.5 s too.
//     When each interrupt began the 5 s again, the wait went on until the 60 s for the article were over.
//   - "one read": nothing comes in the 5 s. The rest comes with the second article, together with the first
//     part of the next answer, "5 tail\n33", and the end of that one a second later. The second article goes to
//     both feeds. The third one, a spam, must get its own verdict: diablo has to wait for a rest again, as
//     the line feed in the middle shows that the filter ends its lines. It took "5 ham" for the verdict.
//   - "two reads": the same, with a pause after the line feed.
func TestFilterRestWait(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		tail                bool // the second answer has the rest of the first one in it
	}{
		{"one more part", `printf 43; sleep 3; printf 5`, `echo "$ans"`, false},
		{"interrupted", `printf 435`, `echo "$ans"`, false},
		{"one read", `printf 43`, `printf '5 tail\n33'; : > @home@/filter.part; sleep 1; echo "5 ham"`, true},
		{"two reads", `printf 43`, `printf '5 tail\n'; sleep 0.5; printf 33; : > @home@/filter.part; sleep 1; echo "5 ham"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, set := filterShim(t)
			s := filterSite(t, `#!/bin/sh
cr=$(printf '\r')
ans=335 n=0
while IFS= read -r line; do
    printf '%s\n' "$line" >> @home@/filter.log
    case "$line" in
    "Subject: spam$cr") ans=435 ;;
    ".$cr") n=$((n+1))
        case $n in 1) `+tc.first+` ;; 2) `+tc.second+` ;; *) echo "$ans" ;; esac
        ans=335 ;;
    esac
done
`, "", nil, env...)
			if tc.name == "interrupted" {
				set("intr", 1000)
			}
			sent := func(n int) func() bool {
				return func() bool {
					b, _ := os.ReadFile(filepath.Join(s.Dir, "filter.log"))
					return strings.Count(string(b), "\n.\r\n") >= n
				}
			}
			p := s.Peer(t)
			ids := []string{msgID(t), msgID(t), msgID(t)}
			injectOnConn(p, ids[0], newArticle(ids[0], "e2e.test", "spam", "body"))
			injectOnConn(p, ids[1], newArticle(ids[1], "e2e.test", "ham", "body"))
			if !outqWithin(10*time.Second, sent(1)) {
				t.Fatal("the filter did not get the first article")
			}
			start := time.Now()
			if !outqWithin(20*time.Second, sent(2)) {
				t.Fatalf("the filter did not get the second article within 20 s\n%s", generalLog(s))
			}
			if d := time.Since(start); d > 7500*time.Millisecond {
				t.Errorf("the second article reached the filter %.1f s after the first, want about 5 s", d.Seconds())
			}
			if tc.tail && !outqWithin(10*time.Second, func() bool {
				_, err := os.Stat(filepath.Join(s.Dir, "filter.part"))
				return err == nil
			}) {
				t.Fatal("the filter did not answer the second article")
			}
			injectOnConn(p, ids[2], newArticle(ids[2], "e2e.test", "spam", "body"))
			filterJudged(t, s, ids, []bool{false, true, false}, []bool{true, tc.tail, true}, 3)
		})
	}
}

// TestFilterRestFraction (D-663): the 5 s that diablo waits for the rest of an answer are 5 s, wherever in a
// second of the clock the wait begins. The filter is on a TCP port, and the test is that filter. A preloaded
// library sets the fraction of the second when the second article ("ham") comes:
//   - "part": the wait begins at .900, one more byte comes after 0.2 s and the rest, with a line feed, after
//     4.5 s. Counted in whole seconds the wait ended after 4.2 s.
//   - "interrupted": the same without the byte, but the library interrupts the wait every 200 ms.
//   - "no rest": the wait begins at .100, and one more byte comes after 0.8 s. The article must reach the
//     filter after 5 s. In whole seconds it was 5.8 s.
//
// In the first two the article must reach the filter after the rest. In all of them it must get its own
// verdict: only the nospam feed gets it. A slow machine gets three tries.
func TestFilterRestFraction(t *testing.T) {
	type part struct {
		at   time.Duration
		text string
	}
	for _, tc := range []struct {
		name, first string
		frac, intr  int
		parts       []part
		from, to    time.Duration // when the article may reach the filter
	}{
		{"part", "4", 900, 0, []part{{200 * time.Millisecond, "3"}, {4500 * time.Millisecond, "5 text\n"}}, 4500 * time.Millisecond, 5500 * time.Millisecond},
		{"interrupted", "43", 900, 200, []part{{4500 * time.Millisecond, "5 text\n"}}, 4500 * time.Millisecond, 5500 * time.Millisecond},
		{"no rest", "4", 100, 0, []part{{800 * time.Millisecond, "3"}}, 4800 * time.Millisecond, 5600 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			try := func() error {
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				conn, got := make(chan net.Conn, 1), make(chan time.Time, 3)
				go func() {
					c, err := l.Accept()
					if err != nil {
						return
					}
					conn <- c
					for r := bufio.NewScanner(c); r.Scan(); {
						if r.Text() == "." {
							got <- time.Now()
						}
					}
				}()
				env, set := filterShim(t)
				s := filterSite(t, "", "", map[string]string{"feederfilter": strings.Replace(l.Addr().String(), ":", ".", 1)}, env...)
				p := s.Peer(t)
				defer p.Close()
				inject := func(subj string) string {
					id := msgID(t)
					injectOnConn(p, id, newArticle(id, "e2e.test", subj, "body"))
					return id
				}
				inSpam := func(id string) func() bool {
					return func() bool { return queued(t, s, "spamonly", id)[0] }
				}
				reached := func(n int) time.Time {
					select {
					case at := <-got:
						return at
					case <-time.After(20 * time.Second):
						t.Fatalf("article %d did not reach the filter within 20 s\n%s", n, generalLog(s))
						return time.Time{}
					}
				}
				first := inject("spam")
				reached(1)
				c := <-conn
				defer c.Close()
				answer := func(text string) {
					if _, err := c.Write([]byte(text)); err != nil {
						t.Fatal(err)
					}
				}
				answer(tc.first)
				if !outqWithin(10*time.Second, inSpam(first)) {
					t.Fatal("the first article is not in the queue of spamonly")
				}
				set("frac", tc.frac)
				set("intr", tc.intr)
				ham := inject("ham")
				start := time.Now()
				for _, part := range tc.parts {
					time.Sleep(time.Until(start.Add(part.at)))
					answer(part.text)
				}
				d := reached(2).Sub(start)
				answer("335\n")
				spam := inject("spam")
				reached(3)
				answer("435\n")
				if !outqWithin(10*time.Second, inSpam(spam)) {
					t.Fatal("the third article is not in the queue of spamonly")
				}
				if d < tc.from || d > tc.to {
					return fmt.Errorf("the second article reached the filter after %.2f s, want %.1f to %.1f s", d.Seconds(), tc.from.Seconds(), tc.to.Seconds())
				}
				if !queued(t, s, OutLabel, ham)[0] || inSpam(ham)() {
					return fmt.Errorf("the second article reached the filter after %.2f s and did not get its own verdict", d.Seconds())
				}
				return nil
			}
			for n := 1; ; n++ {
				err := try()
				if err == nil {
					return
				}
				if n == 3 {
					t.Fatal(err)
				}
				t.Logf("try %d: %v", n, err)
			}
		})
	}
}
