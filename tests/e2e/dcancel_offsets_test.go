package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/nntp-testkit/client"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// cancelOffsetSite leaves a closed spool file and an ordinary, unconsumed feed queue.
// A stopped feeder makes byte comparisons independent of background history writes.
func cancelOffsetSite(t *testing.T, compressed, equal bool) (*Site, []string, string, []byte) {
	t.Helper()
	o := SiteOptions{Newsfeeds: OutNewsfeeds}
	if compressed {
		o.SpoolCtl = compressedSpoolCtl
	}
	s := NewSite(t, o)
	p := s.Peer(t)
	var ids []string
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("<offset-%d-%s@e2e.test>", i, strings.Repeat("m", 60))
		ids = append(ids, id)
		n := 1
		if !equal {
			n += i * 4
		}
		body := make([]string, n)
		for j := range body {
			body[j] = "queued body of " + id
		}
		p.ExpectCmd(335, "IHAVE %s", id)
		p.MustSend(client.Stuff(newArticle(id, "e2e.test", "queued", body...)))
		p.ExpectStatus(235, "IHAVE "+id)
	}
	p.ExpectCmd(205, "QUIT")
	q := s.waitQueue(t, OutLabel, 3)
	file := strings.Fields(q[0])[0]
	for _, line := range q {
		if fields := strings.Fields(line); len(fields) < 3 || fields[0] != file {
			t.Fatalf("articles are not all in one spool file: %q", q)
		}
	}
	s.shutdown(t)
	select {
	case <-s.Proc.Done():
	default:
		t.Fatal("test feeder did not stop before snapshots")
	}
	path := filepath.Join(s.Dir, "spool", "news", file)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recs := spoolRecs(t, old)
	if len(recs) != 3 {
		t.Fatalf("spool has %d records, want 3", len(recs))
	}
	if equal && (recs[0].end-recs[0].off != recs[1].end-recs[1].off ||
		recs[1].end-recs[1].off != recs[2].end-recs[2].off) {
		t.Fatal("equal-size fixture did not produce equal physical records")
	}
	return s, ids, path, old
}

// TestDcancelPreservesQueuedOffsets checks refusal for first/middle cancellation,
// safe tail/whole-file removal, and the chosen -a versus -s history policy. Queued
// canceled articles may still be sent; every retained article must arrive intact.
func TestDcancelPreservesQueuedOffsets(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, mode := range []string{"-a", "-s", "-h -s", "-h"} {
			for _, target := range []int{0, 1, 2, 3} { // 3 means all records
				if (mode == "-h" && target != 0) || (mode == "-h -s" && target != 1) {
					continue
				}
				t.Run(fmt.Sprintf("compressed_%t/%s/target_%d", compressed, mode, target), func(t *testing.T) {
					s, ids, path, old := cancelOffsetSite(t, compressed, false)
					recs := spoolRecs(t, old)
					root := filepath.Join(s.Dir, "spool")
					before := filesWithBytes(t, root)
					hist := filepath.Join(s.Dir, "dhistory")
					history, err := os.ReadFile(hist)
					if err != nil {
						t.Fatal(err)
					}
					in := strings.Join(ids, "\n") + "\n"
					if target < 3 {
						in = ids[target] + "\n"
					}
					refused := mode != "-h" && target < 2
					out, code := dcancelStatus(t, s, in, strings.Fields(mode)...)
					t.Logf("dcancel %s exit %d:\n%s", mode, code, out)
					wantCode := 0
					if refused {
						wantCode = 2
					}
					if code != wantCode {
						t.Errorf("exit %d, want %d", code, wantCode)
					}
					if refused || mode == "-h" {
						if !reflect.DeepEqual(filesWithBytes(t, root), before) {
							t.Error("refusal/history-only cancellation changed spool bytes or left a temporary file")
						}
						if !strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") {
							t.Errorf("incorrect physical-removal counters:\n%s", out)
						}
					} else if target == 3 {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Fatalf("whole-file cancellation did not remove spool: %v", err)
						}
						if !strings.Contains(out, "Rewrote 1 spool files with 3 articles removed") {
							t.Errorf("incorrect whole-file counters:\n%s", out)
						}
					} else {
						now, err := os.ReadFile(path)
						if err != nil || !bytes.Equal(now, old[:recs[2].off]) {
							t.Fatalf("safe tail removal did not preserve retained record offsets/bytes: %v", err)
						}
						if !strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
							t.Errorf("incorrect tail-removal counters:\n%s", out)
						}
					}
					if refused {
						if !strings.Contains(out, "Refusing to rewrite") || !strings.Contains(out, "spool file unchanged") {
							t.Errorf("missing offset-refusal diagnostic:\n%s", out)
						}
						// Retrying must not turn a refusal into a compaction or change offsets.
						out, code = dcancelStatus(t, s, in, strings.Fields(mode)...)
						if code != 2 || !strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") ||
							!reflect.DeepEqual(filesWithBytes(t, root), before) {
							t.Errorf("retry changed refused file or reported success (exit %d):\n%s", code, out)
						}
						if mode == "-s" {
							if now, err := os.ReadFile(hist); err != nil || !bytes.Equal(now, history) {
								t.Errorf("refused -s changed history: %v", err)
							}
						}
					}
					for i, id := range ids {
						selected := target == 3 || i == target
						expired := selected && (!refused || mode != "-s")
						exp, found := histExp(t, s, hist, id)
						if !found || (exp&expfExpired != 0) != expired {
							t.Errorf("history %s: found=%t exp=%d, want expired=%t", id, found, exp, expired)
						}
						if !selected {
							art := s.Run(t, "dreadart", id)
							if !strings.Contains(art, "Message-ID: "+id) || !strings.Contains(art, "queued body of "+id) {
								t.Errorf("retained article not readable under its own history offset:\n%s", art)
							}
						}
					}
					if target == 3 {
						return
					}
					var mu sync.Mutex
					arts := map[string][]string{}
					peer := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
						OnArticle: func(id string, lines []string) {
							mu.Lock()
							defer mu.Unlock()
							arts[id] = append([]string(nil), lines...)
						},
					})})
					t.Logf("dnewslink:\n%s", s.dnewslink(t, peer, OutLabel))
					mu.Lock()
					defer mu.Unlock()
					for i, id := range ids {
						if i == target {
							t.Logf("canceled article was queued and may still be sent: %s sent=%t", id, arts[id] != nil)
							continue
						}
						h, _ := splitArticle(arts[id])
						if headerValue(h, "Message-ID") != id || !containsLine(arts[id], "queued body of "+id) {
							t.Errorf("peer lost or misidentified retained article %s: %q", id, arts[id])
						}
					}
				})
			}
		}
	}
}

func TestDcancelEqualSizeRefusal(t *testing.T) {
	s, ids, _, _ := cancelOffsetSite(t, false, true)
	before := filesWithBytes(t, filepath.Join(s.Dir, "spool"))
	out, code := dcancelStatus(t, s, ids[0]+"\n", "-s")
	if code != 2 || !strings.Contains(out, "Refusing to rewrite") ||
		!reflect.DeepEqual(filesWithBytes(t, filepath.Join(s.Dir, "spool")), before) {
		t.Fatalf("equal-sized records were compacted (exit %d):\n%s", code, out)
	}
}

// A file-size limit causes an ordinary write failure without filling a filesystem.
func TestDcancelFailedTempWritePreservesSpool(t *testing.T) {
	s, ids, _, _ := cancelOffsetSite(t, false, false)
	root := filepath.Join(s.Dir, "spool")
	before := filesWithBytes(t, root)
	hist := filepath.Join(s.Dir, "dhistory")
	history, err := os.ReadFile(hist)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `trap '' XFSZ; ulimit -f 0 || exit 99; exec "$0" -s`, filepath.Join(s.Bin, "dcancel"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdin = strings.NewReader(ids[2] + "\n")
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 ||
		!strings.Contains(string(out), "Error writing article") ||
		!strings.Contains(string(out), "Rewrote 0 spool files with 0 articles removed") {
		t.Fatalf("temp-write failure: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(filesWithBytes(t, root), before) {
		t.Fatal("failed temporary write changed spool or left temporary file")
	}
	if now, err := os.ReadFile(hist); err != nil || !bytes.Equal(now, history) {
		t.Fatalf("failed temporary write changed history: %v", err)
	}
}

func TestDcancelOffsetStatus(t *testing.T) {
	t.Run("dry-run", func(t *testing.T) {
		s, ids, _, _ := cancelOffsetSite(t, false, false)
		root := filepath.Join(s.Dir, "spool")
		before := filesWithBytes(t, root)
		for _, mode := range []string{"-a", "-s"} {
			out, code := dcancelStatus(t, s, ids[1]+"\n", mode, "-n")
			if code != 0 || !strings.Contains(out, "   FILE: B.") ||
				strings.Contains(out, "Rewriting:") || strings.Contains(out, "Refusing to rewrite") {
				t.Fatalf("dcancel %s -n should list candidates only (exit %d):\n%s", mode, code, out)
			}
			if exp, found := histExp(t, s, filepath.Join(s.Dir, "dhistory"), ids[1]); !found || exp&expfExpired != 0 {
				t.Fatalf("dcancel %s -n changed history: found=%t exp=%d", mode, found, exp)
			}
			if !reflect.DeepEqual(filesWithBytes(t, root), before) {
				t.Fatalf("dcancel %s -n changed the spool", mode)
			}
		}
	})

	t.Run("already-expired", func(t *testing.T) {
		s, ids, _, _ := cancelOffsetSite(t, false, false)
		root := filepath.Join(s.Dir, "spool")
		before := filesWithBytes(t, root)
		in := ids[1] + "\n"
		dcancelRun(t, s, in, "-h")
		if exp, found := histExp(t, s, filepath.Join(s.Dir, "dhistory"), ids[1]); !found || exp&expfExpired == 0 {
			t.Fatalf("middle article not expired: found=%t exp=%d", found, exp)
		}
		_, stderr, err := runWithStdin(s, in, "dcancel", "-s")
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 ||
			!strings.Contains(stderr, "Refusing to rewrite") || !reflect.DeepEqual(filesWithBytes(t, root), before) {
			t.Fatalf("dcancel -s after a separate history cancel: %v\n%s", err, stderr)
		}
	})

	t.Run("error-wins", func(t *testing.T) {
		s := NewSite(t, SiteOptions{})
		ids := s.Inject(t, "e2e.test", 3)
		bad := s.Inject(t, "e2e.test", 1)[0]
		s.shutdown(t)
		select {
		case <-s.Proc.Done():
		default:
			t.Fatal("test feeder did not stop")
		}
		good := spoolFileOf(t, s, ids[1])
		broken := spoolFileOf(t, s, bad)
		if good == broken || good != spoolFileOf(t, s, ids[0]) || good != spoolFileOf(t, s, ids[2]) {
			t.Fatal("fixture needs three articles in one file and a fourth in a different file")
		}
		// A short header is a real read error, even where a missing file is harmless.
		if err := os.Truncate(broken, 1); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(s.Dir, "spool")
		before := filesWithBytes(t, root)
		for _, in := range []string{ids[1] + "\n" + bad + "\n", bad + "\n" + ids[1] + "\n"} {
			out, code := dcancelStatus(t, s, in, "-s")
			if code != 1 || !strings.Contains(out, "Refusing to rewrite") ||
				!strings.Contains(out, "Error reading article header") ||
				!strings.Contains(out, "Rewrote 0 spool files with 0 articles removed") ||
				!reflect.DeepEqual(filesWithBytes(t, root), before) {
				t.Fatalf("dcancel -s for %q (exit %d):\n%s", in, code, out)
			}
		}
	})

	t.Run("missing-neighbor", func(t *testing.T) {
		s, ids, path, old := cancelOffsetSite(t, false, false)
		recs := spoolRecs(t, old)
		hist := filepath.Join(s.Dir, "dhistory")
		// Model a canceled article left in the spool after its history entry aged out.
		out, code := dcancelStatus(t, s, ids[1]+"\n", "-a")
		if code != 2 {
			t.Fatalf("initial -a (exit %d):\n%s", code, out)
		}
		dump, stderr, err := runWithStdin(s, "", "didump", hist)
		if err != nil {
			t.Fatalf("didump: %v\n%s", err, stderr)
		}
		var keep []string
		for _, line := range strings.Split(dump, "\n") {
			if !strings.HasPrefix(line, "DUMP ") || !strings.Contains(line, fmt.Sprintf(" boff=%d ", recs[1].off)) {
				keep = append(keep, line)
			}
		}
		if _, stderr, err := runWithStdin(s, strings.Join(keep, "\n"), "diload", "-f", hist+".new"); err != nil {
			t.Fatalf("diload: %v\n%s", err, stderr)
		}
		if err := os.Rename(hist+".new", hist); err != nil {
			t.Fatal(err)
		}
		for i, id := range ids {
			if _, found := histExp(t, s, hist, id); found != (i != 1) {
				t.Fatalf("rebuilt history: article %d found=%t", i, found)
			}
		}
		// Removing the first would move the unknown record. Removing the tail cannot.
		out, code = dcancelStatus(t, s, ids[0]+"\n", "-a")
		if code != 2 || !strings.Contains(out, fmt.Sprintf("retained article at %d would move", recs[1].off)) {
			t.Fatalf("-a must protect the unknown record (exit %d):\n%s", code, out)
		}
		if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, old) {
			t.Fatalf("refusal changed the original spool: %v", err)
		}
		out, code = dcancelStatus(t, s, ids[2]+"\n", "-a")
		if code != 0 || !strings.Contains(out, "Rewrote 1 spool files with 1 articles removed") {
			t.Fatalf("safe tail removal (exit %d):\n%s", code, out)
		}
		if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, old[:recs[2].off]) {
			t.Fatalf("tail removal lost or moved a retained record: %v", err)
		}
		if _, found := histExp(t, s, hist, ids[1]); found {
			t.Fatal("rewrite re-created the missing history record")
		}
	})
}
