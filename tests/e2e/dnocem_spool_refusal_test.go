package e2e

// D-504: dcancel -s leaves a spool file as it is, with exit status 2, when removing an article
// would move a kept one. dnocem -h -s has expired the history entry by then, so it is done with
// the notice: these tests check that, and what stays an error.

import (
	"bytes"
	"os"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
)

// leftInSpool is in dnocem's log line for articles dcancel -s did not remove.
const leftInSpool = "dcancel -s left one or more articles in the spool until they expire there"

// spoolRefusalSite starts a feeder with config and three articles in one spool file. It returns
// their Message-IDs, the file, its bytes and its three article records.
func spoolRefusalSite(t *testing.T, k *nocemKeys, config map[string]string) (*Site, []string, string, []byte, []spoolRec) {
	t.Helper()
	s := nocemFeeder(t, k, config)
	ids := s.Inject(t, "e2e.test", 3)
	file := onlySpoolFile(t, s)
	old := readSpoolFile(t, file)
	recs := spoolRecs(t, old)
	if len(recs) != 3 {
		t.Fatalf("%s: %d article records, want 3", file, len(recs))
	}
	return s, ids, file, old, recs
}

func readSpoolFile(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// expectSpool checks that the spool file holds want, that STAT gives 430 for each Message-ID of
// expired, and that ARTICLE gives each one of served with its own body.
func expectSpool(t *testing.T, s *Site, file string, want []byte, expired, served []string) {
	t.Helper()
	if now := readSpoolFile(t, file); !bytes.Equal(now, want) {
		t.Errorf("%s: %d bytes, not the %d bytes wanted", file, len(now), len(want))
	}
	p := s.Peer(t)
	for _, id := range expired {
		if code, line := p.Cmd("STAT %s", id); code != 430 {
			t.Errorf("STAT %s: %s, want 430", id, line)
		}
	}
	for _, id := range served {
		if code, line := p.Cmd("ARTICLE %s", id); code != 220 {
			t.Errorf("ARTICLE %s: %s, want 220", id, line)
		} else if body := p.ReadDotLines(); !containsLine(body, "body of "+id) {
			t.Errorf("ARTICLE %s: not its own body: %q", id, body)
		}
	}
	p.ExpectCmd(205, "QUIT")
}

// TestDnocemSpoolRefusal: dnocem -Q with -s and a signed notice for one of three articles in one
// spool file.
//   - middle: dcancel -s refuses (exit 2). With -h dnocem exits 0, the notice leaves the queue,
//     one log line says that articles were left in the spool, the history entry is expired (STAT
//     430), the spool file is byte for byte the same and the kept articles are served.
//   - end: dcancel -s removes the article, the rest of the file is the same, exit 0, no such line.
//   - refusal and error: a second listed article is alone in another spool file with a damaged
//     header, so dcancel exits 1: dnocem exits 1 and the notice stays queued.
//   - middle without -h: the article is still served, so status 2 is an error: exit 1, the notice
//     stays queued.
//   - in use, with and without -h: the listed article is the last one of a spool file that a feeder
//     connection still has open (D-284): the same as middle.
func TestDnocemSpoolRefusal(t *testing.T) {
	k := newNocemKeys(t)

	t.Run("middle", func(t *testing.T) {
		s, ids, file, old, _ := spoolRefusalSite(t, k, nil)
		dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[1])
		out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
		if !strings.Contains(out, "Refusing to rewrite") {
			t.Fatalf("dcancel -s did not refuse to rewrite the spool file")
		}
		want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s\n"
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("exit %d, want 0 and a summary ending in %q", code, want)
		}
		if n := strings.Count(out, leftInSpool); n != 1 {
			t.Errorf("%d output lines with %q, want 1", n, leftInSpool)
		}
		if n := strings.Count(generalLog(s), leftInSpool); n != 1 {
			t.Errorf("%d lines with %q in the general log, want 1", n, leftInSpool)
		}
		if exists(path) {
			t.Errorf("the notice is still queued")
		}
		expectSpool(t, s, file, old, ids[1:2], []string{ids[0], ids[2]})
	})

	t.Run("end", func(t *testing.T) {
		s, ids, file, old, recs := spoolRefusalSite(t, k, nil)
		dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[2])
		out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
		want := "history: 1 expired, 0 not in history, 0 refused ahead; spool: 1 to dcancel -s\n"
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out, leftInSpool) {
			t.Errorf("exit %d, want 0, a summary ending in %q and no %q", code, want, leftInSpool)
		}
		if exists(path) {
			t.Errorf("the notice is still queued")
		}
		expectSpool(t, s, file, old[:recs[2].off], ids[2:], ids[:2])
	})

	t.Run("refusal and error", func(t *testing.T) {
		s, ids, file, old, _ := spoolRefusalSite(t, k, nil)
		bad := s.Inject(t, "e2e.test", 1)[0] // each connection writes to a spool file of its own
		badFile := spoolFileOf(t, s, bad)
		if badFile == file {
			t.Fatalf("%s is in %s with the first three articles, want another file", bad, file)
		}
		b := readSpoolFile(t, badFile)
		b[0] = 0 // Magic1: dcancel stops with "Invalid article header"
		if err := os.WriteFile(badFile, b, 0o644); err != nil {
			t.Fatal(err)
		}
		dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[1], bad)
		out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-h", "-s")
		if !strings.Contains(out, "Refusing to rewrite") || !strings.Contains(out, "Invalid article header") {
			t.Fatalf("dcancel -s did not both refuse one spool file and fail on the other")
		}
		want := "spool: 2 to dcancel -s, which failed (exit 1)\n"
		if code != 1 || !strings.Contains(out, want) || strings.Contains(out, leftInSpool) {
			t.Errorf("exit %d, want 1, a summary ending in %q and no %q", code, want, leftInSpool)
		}
		if !exists(path) {
			t.Errorf("the notice left the queue though dcancel -s failed")
		}
		if !bytes.Equal(readSpoolFile(t, badFile), b) {
			t.Errorf("%s changed though dcancel -s failed on it", badFile)
		}
		expectSpool(t, s, file, old, []string{ids[1], bad}, []string{ids[0], ids[2]})
	})

	t.Run("middle without -h", func(t *testing.T) {
		s, ids, file, old, _ := spoolRefusalSite(t, k, nil)
		dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[1])
		out, code := runQueue(t, s, "-G", k.gpgv, "-Q", dir, "-s")
		want := "spool: 1 to dcancel -s, which failed (exit 2)\n"
		if code != 1 || !strings.Contains(out, want) || strings.Contains(out, leftInSpool) {
			t.Errorf("exit %d, want 1, a summary ending in %q and no %q", code, want, leftInSpool)
		}
		if !exists(path) {
			t.Errorf("the notice left the queue though its article is still served")
		}
		expectSpool(t, s, file, old, nil, ids)
	})

	for _, opt := range []string{"-h", ""} {
		t.Run("in use "+opt, func(t *testing.T) {
			s := nocemFeeder(t, k, nil)
			ids := []string{msgID(t), msgID(t)}
			dir, path := queueFeederNotice(t, s, k, "feeder", "e2e-1", ids[1]) // before the articles: the file is open for 10 quiet seconds
			p := s.Peer(t)
			for _, id := range ids {
				spoolIhave(t, p, id, "body of "+id)
			}
			file := onlySpoolFile(t, s)
			old := readSpoolFile(t, file)
			out, err := runWith(t, s, "", nil, "dnocem", append([]string{"-G", k.gpgv, "-Q", dir, "-s"}, strings.Fields(opt)...)...)
			t.Logf("dnocem -s %s: %v\n%s", opt, err, out)
			if !strings.Contains(out, "diablo still writes to it") {
				t.Fatalf("dcancel -s did not refuse the spool file in use")
			}
			if done := opt != ""; (err == nil) != done || exists(path) == done || strings.Contains(out, leftInSpool) != done {
				t.Errorf("exit %v, notice queued: %v, want success and an empty queue: %v", err, exists(path), done)
			}
			if opt == "" {
				expectSpool(t, s, file, old, nil, ids)
			} else {
				expectSpool(t, s, file, old, ids[1:], ids[:1])
			}
			p.Close()
		})
	}
}

// TestNocemTriggerFeederSpoolRefusal: the case "middle" of TestDnocemSpoolRefusal through the
// daemon: feedernocem and feedernocemspool on, the notice fed with IHAVE. The run diablo starts
// handles the notice (the queue is empty after it) and logs that articles were left in the spool.
func TestNocemTriggerFeederSpoolRefusal(t *testing.T) {
	nocemDefaultGpgv(t)
	k := newNocemKeys(t)
	s, ids, file, old, _ := spoolRefusalSite(t, k, map[string]string{"feedernocem": "on", "feedernocemspool": "on"})
	lines, _ := noticeLines(nocemArticle(k.clearsign(t, nocemIssuer, nocemText(nocemFields{}, ids[1]+" e2e.test"))))
	p := s.Peer(t)
	ihave(t, p, lines)
	p.ExpectCmd(205, "QUIT")
	testkit.WaitFor(t, testkit.Deadline(), "the run done in the log", func() bool {
		g := generalLog(s)
		return strings.Contains(g, ": run done, 1 notices, 0 left") || strings.Contains(g, ": run done, 0 notices, 1 left")
	})
	g := generalLog(s)
	if !strings.Contains(g, ": run done, 1 notices, 0 left") || !strings.Contains(g, "spool: 1 to dcancel -s\n") {
		t.Errorf("the run left the notice in the queue, want it handled with \"spool: 1 to dcancel -s\":\n%s", g)
	}
	if n := strings.Count(g, leftInSpool); n != 1 {
		t.Errorf("%d lines with %q in the general log, want 1", n, leftInSpool)
	}
	if names, _ := queueFiles(t, s, "feeder"); len(names) != 0 {
		t.Errorf("still queued: %q", names)
	}
	expectSpool(t, s, file, old, ids[1:2], []string{ids[0], ids[2]})
}
