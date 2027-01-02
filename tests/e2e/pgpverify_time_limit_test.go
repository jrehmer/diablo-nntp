package e2e

// The time limit of PGPSigner() (lib/pgp.c, D-397): a pgpverify that does not end is ended, with
// gpgv and what gpgv started, and the control message is not verified.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// alarmShimSource is an LD_PRELOAD shim: alarm(30), the time limit for pgpverify, is $ALARMSHIM
// seconds. Every other alarm stays as it is.
const alarmShimSource = `#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdlib.h>

typedef unsigned int (*alarm_fn)(unsigned int);

unsigned int
alarm(unsigned int secs)
{
    const char *s = getenv("ALARMSHIM");

    if (secs == 30 && s != NULL)
	secs = atoi(s);
    return ((alarm_fn)dlsym(RTLD_NEXT, "alarm"))(secs);
}
`

// slowPgpSite starts a reader site with one feed process whose limit for pgpverify is limit
// seconds. With gpgv true the lines are a stand-in gpgv that the real pgpverify runs, else a
// stand-in pgpverify. In the lines @pids@ is a file for the process numbers. It returns the site,
// its spool and a function that gives the numbers in that file.
func slowPgpSite(t *testing.T, limit int, dcontrol string, gpgv bool, lines ...string) (*Site, *fakeserver.Store, func() []int) {
	t.Helper()
	shim := preloadShim(t, "alarmshim", alarmShimSource)
	pids := filepath.Join(t.TempDir(), "pids")
	for i := range lines {
		lines[i] = strings.ReplaceAll(lines[i], "@pids@", pids)
	}
	config := map[string]string{"readerfeedforks": "1"}
	if gpgv {
		config["pgpverifyargs"] = pgpvScript(t, t.TempDir(), "gpgv-slow", lines...)
		lines = []string{fmt.Sprintf("echo $$ >> %s; exec %s \"$@\"", pids, filepath.Join(bin(t), "pgpverify"))}
	}
	s, st := pgpvSite(t, dcontrol, config, lines...)
	if err := os.Mkdir(filepath.Join(s.Dir, "tmp"), 0o777); err != nil {
		t.Fatal(err)
	}
	// TMPDIR: where pgpverify makes its temporary files
	startReaderEnv(t, s, lockFaultEnv(shim), fmt.Sprintf("ALARMSHIM=%d", limit), "TMPDIR="+filepath.Join(s.Dir, "tmp"))
	started := func() (n []int) {
		b, _ := os.ReadFile(pids)
		for _, f := range strings.Fields(string(b)) {
			if p, err := strconv.Atoi(f); err == nil && p > 1 {
				n = append(n, p)
			}
		}
		return n
	}
	t.Cleanup(func() {
		for _, p := range started() {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	})
	return s, st, started
}

// slowPgpFeed offers art on one feed connection and, once the verifier runs, opens a second one
// to the same feed process. It returns how long the reply to the article took and how long the
// greeting of the second connection took; both must come within most.
func slowPgpFeed(t *testing.T, s *Site, st *fakeserver.Store, started func() []int, art []string, most time.Duration) (reply, greeting time.Duration) {
	t.Helper()
	head, body := splitArticle(art)
	id := headerValue(head, "Message-ID")
	st.AddArticle("e2e.test", fakeserver.Article{MessageID: id, Headers: head, Body: body})
	p := s.dialFrom(t, PeerIP)
	p.ExpectCmd(335, "IHAVE %s", id)
	t0 := time.Now()
	p.MustSend(client.Stuff(art))
	if !outqWithin(10*time.Second, func() bool { return len(started()) > 0 }) {
		t.Fatal("the verifier was not started")
	}
	t1 := time.Now()
	p2 := s.dialFrom(t, PeerIP)
	greeting = time.Since(t1)
	p.ExpectStatus(235, "IHAVE "+id)
	reply = time.Since(t0)
	p2.ExpectCmd(205, "QUIT")
	p.ExpectCmd(205, "QUIT")
	if greeting > most || reply > most {
		t.Errorf("greeting of another feed connection after %v, reply to the control message after %v, want both within %v", greeting, reply, most)
	}
	return reply, greeting
}

// TestPgpverifyTimeLimit (D-397): a verifier that does not end is ended after the limit (4 seconds
// here, 30 without the shim). The control message gets its 235, is not carried out and is in the
// general log; another feed connection of the same process gets its greeting; the peer is not asked
// for the message again; no process and no temporary file stays.
//   - gpgv sleeps, in a process that a script started
//   - the same, and both ignore SIGTERM
//   - pgpverify reads nothing of an article larger than a pipe takes, and ignores SIGTERM, so
//     that it is SIGKILL that ends it, 2 seconds later
//   - pgpverify closes its output and then hangs, so that the limit comes while its end is waited
//     for, and a process it started ignores SIGTERM
//   - a checkgroups: the line leaves its groups alone, so an earlier doit line does not act on them
//
// Before the fix the greeting did not come while the verifier slept.
func TestPgpverifyTimeLimit(t *testing.T) {
	const limit = 4
	const sleeps = "echo $$ >> @pids@; sleep 300 & echo $! >> @pids@; wait"
	long := func(t *testing.T) []string {
		a := pgpvNewgroup(t)
		for range 4000 {
			a = append(a, strings.Repeat("x", 70))
		}
		return a
	}
	for _, tc := range []struct {
		name     string
		dcontrol string
		gpgv     bool
		script   []string
		art      func(t *testing.T) []string
		least    time.Duration // the reply cannot come before
		command  string
		log      string
	}{
		{"gpgv sleeps", pgpvNewgroupCtl, true, []string{sleeps}, pgpvNewgroup, limit * time.Second,
			"newgroup e2e.new", "pgp verification program took too long, ended"},
		{"gpgv ignores SIGTERM", pgpvNewgroupCtl, true, []string{"trap '' TERM", sleeps}, pgpvNewgroup, limit * time.Second,
			"newgroup e2e.new", "pgp verification program took too long, ended"},
		{"pgpverify reads nothing and ignores SIGTERM", pgpvNewgroupCtl, false, []string{"trap '' TERM", sleeps}, long, (limit + 2) * time.Second,
			"newgroup e2e.new", "pgp verification program took too long, ended"},
		{"pgpverify closes its output and hangs", pgpvNewgroupCtl, false,
			[]string{"echo $$ >> @pids@; (trap '' TERM; exec sleep 300 > /dev/null) & echo $! >> @pids@; exec >&-; cat > /dev/null; wait"},
			pgpvNewgroup, limit * time.Second, "newgroup e2e.new", "pgp verification program took too long, ended"},
		{"checkgroups", cgLogLine + "checkgroups:*:*:doit\ncheckgroups:*:e2e.*:verify-" + pgpvKeyFpr + "\n" + cgGroupLines, true, []string{sleeps},
			func(t *testing.T) []string {
				return cgArticle(t, "", []string{"X-PGP-Sig: 1.0 Subject,Control,Message-ID,Date,From,Sender e2e"},
					"e2e.test\tThe test group.", "e2e.new\tNew.")
			}, limit * time.Second, "checkgroups", "cannot verify, groups left alone (newsgroups e2e.*)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, started := slowPgpSite(t, limit, tc.dcontrol, tc.gpgv, tc.script...)
			art := tc.art(t)
			reply, _ := slowPgpFeed(t, s, st, started, art, 15*time.Second)
			if reply < tc.least-100*time.Millisecond {
				t.Errorf("reply after %v, want the limit to pass first (%v)", reply, tc.least)
			}
			pgpvWant(t, s, cgDone(t, s), false, tc.log)

			head, _ := splitArticle(art)
			want := fmt.Sprintf("pgpverify did not end within 30 seconds and was ended: %s (Control: %s) is not verified", headerValue(head, "Message-ID"), tc.command)
			if !logWithin(s, 5*time.Second, want) {
				t.Errorf("general log without %q:\n%s", want, generalLog(s))
			}
			if want := 2; len(started()) < want {
				t.Errorf("processes of the verifier: %v, want at least %d", started(), want)
			}
			for _, p := range started() {
				if !outqWithin(5*time.Second, func() bool { return pidGone(p) }) {
					t.Errorf("process %d of the verifier is still there", p)
				}
			}
			if left, err := os.ReadDir(filepath.Join(s.Dir, "tmp")); err != nil || len(left) != 0 {
				t.Errorf("temporary files of pgpverify: %v, %v", left, err)
			}
			if n := feedForks(s); n != 1 {
				t.Errorf("%d feed processes were started, want 1", n)
			}
		})
	}
}

// TestPgpverifyLateAnswer (D-397): an answer that comes late, but within the limit, counts, and the
// limit does not go on after it: the feed process serves later connections when it has passed.
// Passes before the fix too (a control).
func TestPgpverifyLateAnswer(t *testing.T) {
	const limit = 6
	s, st, started := slowPgpSite(t, limit, pgpvNewgroupCtl, false, "echo $$ >> @pids@; cat > /dev/null; sleep 1", pgpvEchoSigner)
	t0 := time.Now()
	slowPgpFeed(t, s, st, started, pgpvNewgroup(t), limit*time.Second)
	pgpvWant(t, s, cgDone(t, s), true, ">> pgp verification required, validated ok")
	time.Sleep(time.Until(t0.Add((limit + 1) * time.Second))) // the limit has passed
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "after the limit", "hello"))
	if n := feedForks(s); n != 1 {
		t.Errorf("%d feed processes were started, want 1", n)
	}
	if log := generalLog(s); strings.Contains(log, "pgpverify did not end") {
		t.Errorf("general log:\n%s", log)
	}
}
