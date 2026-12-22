package e2e

// dnocem's queue (-Q) and notices it can never act on: a notice must leave the queue once it is
// handled, or the queue fills and later notices wait behind it.
//   - dnocem -r and an article whose Newsgroups header names twice a group this reader does not
//     carry, with another such group sorting after it: the second pass's list of groups was
//     freed wrongly (one name twice), and dnocem aborted with the notice still first in the
//     queue.
//   - a notice whose signature block holds no signature (a blank line only, base64 or text that
//     is no OpenPGP packet): gpgv says NODATA and exits 2; dnocem took that for a gpgv failure
//     and kept the notice queued.
//   - dnocem -h -s and an article whose spool file dexpire has removed: dcancel -s failed at the
//     open of the old file (exit 1), so dnocem kept the notice queued.

import (
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// nocemPoll polls ok for up to sec seconds and returns whether it became true.
func nocemPoll(sec int, ok func() bool) bool {
	end := time.Now().Add(time.Duration(sec) * time.Second)
	for {
		if ok() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// repeatedGroupCases: the Newsgroups of the first article. The reader has e2e.test (and
// e2e.other), not e2e.none.a or e2e.none.b, so these go to the second scan.
var repeatedGroupCases = []struct{ name, groups string }{
	{"control no repeat", "e2e.test,e2e.none.a,e2e.none.b"},
	{"control repeat sorts last", "e2e.test,e2e.none.a,e2e.none.b,e2e.none.b"},
	{"repeat", "e2e.test,e2e.none.a,e2e.none.a,e2e.none.b"},
}

// TestDnocemReaderRepeatedNewsgroup: two articles, one valid notice for each, queued in name
// order. dnocem -Q -r must exit 0, hide both articles and leave the queue empty. The first
// article's Newsgroups is what differs between the cases. A second run shows whether the
// queue gets past the notice.
func TestDnocemReaderRepeatedNewsgroup(t *testing.T) {
	k := newNocemKeys(t)
	for _, tc := range repeatedGroupCases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := msgID(t), msgID(t)
			s, _, c := nocemReader(t, k, nil,
				newArticle(a, tc.groups, "spam a", "body"), newArticle(b, "e2e.test", "spam b", "body"))
			waitCount(t, c, "e2e.test", 2)
			dir, first := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{id: "n1"}, a+" e2e.test"))))
			second := filepath.Join(dir, "0000000002.1.1")
			if err := os.WriteFile(second, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
				nocemText(nocemFields{id: "n2"}, b+" e2e.test")))), 0o640); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r")
				got, _ := readerIds(t, c, "e2e.test")
				if code != 0 || strings.Contains(out, "free()") || strings.Contains(out, "AddressSanitizer") {
					t.Errorf("run %d: dnocem -Q -r ended with status %d (-1: a signal), want 0", run, code)
				}
				if exists(first) || exists(second) {
					t.Errorf("run %d: still queued: first %v, second %v", run, exists(first), exists(second))
				}
				if hasString(got, a) || hasString(got, b) {
					t.Errorf("run %d: still listed: first article %v, second article %v", run, hasString(got, a), hasString(got, b))
				}
			}
		})
	}
}

// TestNocemTriggerReaderRepeatedNewsgroup: the same through dreaderd's feed with readernocem
// on: the notice for the article is fed, then a notice for another article, each of which
// starts dnocem. Both articles must be hidden and the queue empty within 15 s.
func TestNocemTriggerReaderRepeatedNewsgroup(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	for _, tc := range repeatedGroupCases {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, c, b := nocemReaderSite(t, k, nil)
			a := msgID(t)
			feedReader(t, s, st, "e2e.test", newArticle(a, tc.groups, "spam a", "body"))
			waitCount(t, c, "e2e.test", 2)
			for i, id := range []string{a, b} {
				l, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
				feedReader(t, s, st, "news.lists.filters", l)
				testkit.WaitFor(t, testkit.Deadline(), "dnocem started", func() bool {
					return strings.Count(generalLog(s), "run started") > i
				})
			}
			ok := nocemPoll(15, func() bool {
				names, _ := queueFiles(t, s, "reader")
				got, _ := readerIds(t, c, "e2e.test")
				return len(names) == 0 && !hasString(got, a) && !hasString(got, b)
			})
			if !ok {
				names, _ := queueFiles(t, s, "reader")
				got, _ := readerIds(t, c, "e2e.test")
				g := generalLog(s)
				t.Errorf("15 s after the second notice: queued %v; first article listed %v, second %v; log: %d run started, %d run done",
					names, hasString(got, a), hasString(got, b), strings.Count(g, "run started"), strings.Count(g, "run done"))
			}
		})
	}
}

// nocemResign returns the clear-signed text with the lines between BEGIN and END PGP
// SIGNATURE replaced by block.
func nocemResign(t *testing.T, signed, block string) string {
	t.Helper()
	const b, e = "-----BEGIN PGP SIGNATURE-----\n", "-----END PGP SIGNATURE-----"
	i, j := strings.Index(signed, b), strings.Index(signed, e)
	if i < 0 || j < i {
		t.Fatalf("no signature block in %q", signed)
	}
	return signed[:i+len(b)] + block + signed[j:]
}

// nocemNoSignatureBlocks are the signed text with other signature blocks: none of them holds
// a good signature, and each notice must be refused and leave the queue. gpgv 2.4 says BADSIG
// for the changed text, BADARMOR for an armor without even a blank line, UNEXPECTED for a key
// packet, and NODATA for the others.
func nocemNoSignatureBlocks(t *testing.T, k *nocemKeys, signed string) []struct{ name, text string } {
	t.Helper()
	rnd := make([]byte, 96)
	rand.New(rand.NewSource(1)).Read(rnd)
	junk := base64.StdEncoding.EncodeToString(rnd)
	pub, err := k.run("", "--armor", "--export", nocemIssuer)
	if err != nil {
		t.Fatal(err)
	}
	// the armored key without its BEGIN and END lines
	l := strings.Split(strings.TrimSpace(string(pub)), "\n")
	key := strings.Join(l[1:len(l)-1], "\n") + "\n"
	// the blank line and the first base64 line of the signature: a signature packet cut short
	const b = "-----BEGIN PGP SIGNATURE-----\n"
	sig := strings.SplitN(signed[strings.Index(signed, b)+len(b):], "\n", 3)
	return []struct{ name, text string }{
		{"control text changed", strings.Replace(signed, "Notice-ID: ", "Notice-ID: x", 1)},
		{"control empty", nocemResign(t, signed, "")},
		{"blank line", nocemResign(t, signed, "\n")},
		{"random base64", nocemResign(t, signed, "\n"+junk[:64]+"\n"+junk[64:]+"\n")},
		{"not base64", nocemResign(t, signed, "\nthis is no signature\n")},
		{"signature cut short", nocemResign(t, signed, sig[0]+"\n"+sig[1]+"\n")},
		{"control public key packet", nocemResign(t, signed, key)},
	}
}

// TestDnocemNoSignatureInBlock: with the real gpgv, a notice of a listed issuer whose
// signature block holds no signature must be refused and leave the queue (exit 0), as one with
// a wrong signature does, and hide nothing. A good signature still hides its article.
func TestDnocemNoSignatureInBlock(t *testing.T) {
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "no spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))
	for _, tc := range nocemNoSignatureBlocks(t, k, signed) {
		t.Run(tc.name, func(t *testing.T) {
			dir, path := queueNotice(t, s, nocemArticle(tc.text))
			defer os.Remove(path)
			for run := 1; run <= 2; run++ {
				if run == 2 && !exists(path) {
					break
				}
				args := []string{"-G", k.gpgv, "-Q", dir, "-r"}
				if run == 1 {
					args = append([]string{"-d"}, args...) // gpgv's status lines
				}
				_, code := runQueue(t, s, args...)
				if code != 0 || exists(path) {
					t.Errorf("run %d: exit %d, still queued %v, want 0 and the notice gone", run, code, exists(path))
				}
			}
			if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id) {
				t.Errorf("a notice without a signature hid %s", id)
			}
		})
	}
	t.Run("control good signature", func(t *testing.T) {
		dir, path := queueNotice(t, s, nocemArticle(signed))
		if _, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 0 || exists(path) {
			t.Errorf("exit %d, still queued %v", code, exists(path))
		}
		if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
			t.Errorf("%s not hidden", id)
		}
	})
}

// tempCloseFailSource is an LD_PRELOAD shim: while the file CLOSEFAIL_FLAG exists, close() of
// dnocem's temporary file for gpgv (dnocem.XXXXXX) empties the file and reports EIO, as a file
// system can that reports a failed write only at the close.
const tempCloseFailSource = `#define _GNU_SOURCE
#define __EXTENSIONS__
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>
/*FDPATH*/
int
close(int fd)
{
    static int (*real)(int);
    const char *flag = getenv("CLOSEFAIL_FLAG");
    int bad = 0;
    int r;

    if (real == NULL)
	real = (int (*)(int))dlsym(RTLD_NEXT, "close");
    if (flag != NULL && access(flag, F_OK) == 0) {
	char path[4096];

	fdpath(fd, path, sizeof(path));
	bad = strstr(path, "/dnocem.") != NULL && ftruncate(fd, 0) == 0;
    }
    r = real(fd);
    if (bad && r == 0) {
	errno = EIO;
	return -1;
    }
    return r;
}
`

// TestDnocemTempFileCloseFails (D-469): when close() of the temporary file with the signed text
// fails, gpgv is not asked: dnocem exits 1, the notice stays queued and hides nothing. Once the
// close works, the next run acts on it. Without the check gpgv saw an empty file (NODATA), and
// the genuine notice was refused and removed.
func TestDnocemTempFileCloseFails(t *testing.T) {
	if runtime.GOOS == "freebsd" || runtime.GOOS == "netbsd" {
		t.Skip("the close() injector cannot go with the descriptor-name tracker these systems need (it defines close() too)")
	}
	so := preloadShim(t, "tempclosefail", withFdPath(tempCloseFailSource))
	flag := filepath.Join(t.TempDir(), "fail")
	k := newNocemKeys(t)
	id := msgID(t)
	s, _, c := nocemReader(t, k, nil, newArticle(id, "e2e.test", "spam", "body"))
	waitCount(t, c, "e2e.test", 1)
	s.Env = append(s.Env, lockFaultEnv(so), "CLOSEFAIL_FLAG="+flag)
	dir, path := queueNotice(t, s, nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))

	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 1 || !exists(path) {
		t.Errorf("close fails: exit %d, still queued %v, want 1 and the notice kept:\n%s", code, exists(path), out)
	}
	if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id) {
		t.Errorf("close fails: %s is hidden", id)
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	if out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-r"); code != 0 || exists(path) {
		t.Errorf("close works again: exit %d, still queued %v, want 0 and the notice gone:\n%s", code, exists(path), out)
	}
	if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
		t.Errorf("close works again: %s is not hidden", id)
	}
}

// TestNocemTriggerReaderNoSignatureInBlock: the same through the feed: such a notice is fed to
// dreaderd (readernocem on, dnocem with the gpgv it finds itself); it must be refused and leave
// the queue, and hide nothing.
func TestNocemTriggerReaderNoSignatureInBlock(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, "<x@e2e.test> e2e.test"))
	for _, tc := range nocemNoSignatureBlocks(t, k, signed) {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, c, id := nocemReaderSite(t, k, nil)
			l, nid := noticeLines(nocemArticle(strings.ReplaceAll(tc.text, "<x@e2e.test>", id)))
			feedReader(t, s, st, "news.lists.filters", l)
			if !nocemPoll(20, func() bool { return strings.Contains(generalLog(s), "run done") }) {
				t.Errorf("no run done in 20 s")
			}
			if names, _ := queueFiles(t, s, "reader"); len(names) != 0 {
				t.Errorf("the notice stays queued: %v", names)
			}
			if got, _ := readerIds(t, c, "e2e.test"); !hasString(got, id) {
				t.Errorf("the notice hid %s", id)
			}
			logNotice(t, s, nid)
			logNotice(t, s, "nocem/reader")
		})
	}
}

// TestNocemTriggerQueueFullNoSignature: 1000 notices without a signature are in the reader's
// queue (written there, as dreaderd would have queued them), then a genuine one is fed: it must
// be acted on, at the latest when it is fed once more after dnocem had a run, and the queue
// must drain. The control has 1000 notices with a wrong signature.
func TestNocemTriggerQueueFullNoSignature(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	for _, tc := range []struct {
		name  string
		empty bool
	}{{"control wrong signature", false}, {"no signature", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, c, id := nocemReaderSite(t, k, nil)
			signed := k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, msgID(t)+" e2e.test"))
			text := strings.Replace(signed, "Notice-ID: ", "Notice-ID: x", 1)
			if tc.empty {
				text = nocemResign(t, signed, "\n")
			}
			dir := filepath.Join(s.Dir, "nocem", "reader")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 1000; i++ {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("0000000001.1.%d", i)), []byte(nocemArticle(text)), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			for round := 1; round <= 2; round++ {
				l, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, id+" e2e.test"))))
				feedReader(t, s, st, "news.lists.filters", l)
				testkit.WaitFor(t, 5*testkit.Deadline(), "the run done", func() bool {
					return strings.Count(generalLog(s), "run done") >= round
				})
				names, _ := queueFiles(t, s, "reader")
				got, _ := readerIds(t, c, "e2e.test")
				t.Logf("round %d: %d files queued, article listed %v, %d \"queue full\" lines", round, len(names),
					hasString(got, id), strings.Count(generalLog(s), "queue full"))
			}
			if got, _ := readerIds(t, c, "e2e.test"); hasString(got, id) {
				t.Errorf("the genuine notice was dropped twice: %s is still listed", id)
			}
			if names, _ := queueFiles(t, s, "reader"); len(names) != 0 {
				t.Errorf("%d notices still queued", len(names))
			}
		})
	}
}

// expiredSpoolSite starts a feeder (keeptime 1, dbin/, the issuer's key) with one article, and
// with expired set removes its spool directory with dexpire, as on a site whose spool is
// full: the history entry stays, with the spool location.
func expiredSpoolSite(t *testing.T, k *nocemKeys, expired bool) (*Site, string) {
	t.Helper()
	s := NewSite(t, SiteOptions{
		SpoolCtl: "spool 00\n    minfree 1m\n    keeptime 1\nend\nmetaspool trad\n    spool 00\nend\nexpire * trad\n",
		Setup: func(tb testing.TB, s *Site) {
			if err := os.Symlink(s.Bin, filepath.Join(s.Dir, "dbin")); err != nil {
				tb.Fatal(err)
			}
			if k != nil {
				k.install(t, s, nocemCtl)
			}
		}})
	id := s.Inject(t, "e2e.test", 1)[0]
	if expired {
		time.Sleep(2 * time.Second) // past keeptime 1
		newerSpoolDir(t, s)         // dexpire keeps the newest directory
		s.Run(t, "dexpire", "-a", "-v")
		if spoolHas(t, s, "body of "+id) {
			t.Fatalf("dexpire did not remove the article")
		}
		p := s.Peer(t)
		p.ExpectCmd(430, "STAT %s", id)
		p.ExpectCmd(435, "IHAVE %s", id) // still in the history
		p.ExpectCmd(205, "QUIT")
	}
	return s, id
}

// TestDnocemSpoolExpiredArticle: dnocem -Q -h -s for an article whose spool file dexpire has
// removed must be done with the notice (exit 0, queue empty), as for an article still in the
// spool, and as without -s.
func TestDnocemSpoolExpiredArticle(t *testing.T) {
	k := newNocemKeys(t)
	for _, tc := range []struct {
		name    string
		expired bool
		args    []string
	}{
		{"control in spool", false, []string{"-h", "-s"}},
		{"control no -s", true, []string{"-h"}},
		{"expired", true, []string{"-h", "-s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, id := expiredSpoolSite(t, k, tc.expired)
			dir := filepath.Join(s.Dir, "nocem", "feeder")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "0000000001.1.1")
			if err := os.WriteFile(path, []byte(nocemArticle(k.clearsign(t, nocemIssuer,
				nocemText(nocemFields{}, id+" e2e.test")))), 0o640); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				out, code := runQueue(t, s, append([]string{"-G", k.gpgv, "-Q", dir}, tc.args...)...)
				if code != 0 || exists(path) {
					t.Errorf("run %d: exit %d, still queued %v (dcancel failed: %v), want 0 and the notice gone",
						run, code, exists(path), strings.Contains(out, "dcancel -s exited with status"))
				}
			}
			if spoolHas(t, s, "body of "+id) {
				t.Errorf("the article is still in the spool")
			}
		})
	}
}

// TestDcancelSpoolFileGone: dcancel -s for an article whose spool file no longer exists (dexpire
// removed its directory) says so ("Already removed:") and exits 0. A spool file that exists but
// cannot be opened (mode 0; skipped as root) is still a failure: "Cannot open", exit 1.
func TestDcancelSpoolFileGone(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		s, id := expiredSpoolSite(t, nil, true)
		out, code := dcancelStatus(t, s, id+"\n", "-s")
		t.Logf("dcancel -s (exit %d):\n%s", code, out)
		if code != 0 || !strings.Contains(out, "Already removed: ") || strings.Contains(out, "Cannot open") {
			t.Errorf("dcancel -s for a removed spool file: exit %d, want 0 and \"Already removed:\"", code)
		}
	})
	t.Run("control unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root opens the file all the same")
		}
		s, id := expiredSpoolSite(t, nil, false)
		files, _ := filepath.Glob(filepath.Join(s.Dir, "spool", "news", "D.*", "B.*"))
		if len(files) != 1 {
			t.Fatalf("spool files: %v, want one", files)
		}
		if err := os.Chmod(files[0], 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(files[0], 0o644) })
		out, code := dcancelStatus(t, s, id+"\n", "-s")
		t.Logf("dcancel -s (exit %d):\n%s", code, out)
		if code != 1 || !strings.Contains(out, "Cannot open") {
			t.Errorf("dcancel -s for an unreadable spool file: exit %d, want 1 and \"Cannot open\"", code)
		}
	})
}
