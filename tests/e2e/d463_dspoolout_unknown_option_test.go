package e2e

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDspooloutUnknownOption (D-463): dspoolout with an option it does not know must stop with
// exit status 1 and "Illegal option: <option>" on standard error and in the general log, and
// do nothing else: "-h" alone, "-q -x" (after a valid option) and "-y fake" (before a label).
//
// A running site with the batch label fake to a fake peer has a rotated queue file with two
// articles (and the sequence file), the active queue file with one, and one more article that
// the master has queued but not written there yet. After the refused run dqueue has the same
// files with the same content (so nothing was rotated, and no flush wrote that article's
// line), and the peer has seen no connection. A plain dspoolout then sends all four articles.
//
// Fails on 77569938 (all three): the option was ignored and a normal run followed (exit 0).
func TestDspooloutUnknownOption(t *testing.T) {
	for _, c := range []struct {
		name, option string
		args         []string
	}{
		{"help", "-h", []string{"-h"}},
		{"after a valid option", "-x", []string{"-q", "-x"}},
		{"before a label", "-y", []string{"-y", OutLabel}},
	} {
		t.Run(c.name, func(t *testing.T) {
			peer, got := newPeer(t, &fakeserver.PeerOptions{})
			s, q := d425SiteFeeds(t, peer, strings.Replace(OutNewsfeeds, "    hostname 127.0.0.1\n",
				"    hostname 127.0.0.1\n    port "+strconv.Itoa(peer.Port())+"\n", 1))
			ids := s.Inject(t, "e2e.test", 2)
			s.waitQueue(t, OutLabel, 2)
			s.Run(t, "dspoolout", "-n") // rotates, starts nothing
			ids = append(ids, s.Inject(t, "e2e.test", 1)...)
			s.waitQueue(t, OutLabel, 1)
			ids = append(ids, s.Inject(t, "e2e.test", 1)...)
			testkit.WaitFor(t, 10*time.Second, "the master has queued the four articles", func() bool {
				return strings.Contains(s.Dicmd(t, "rawstats"), " arts=4 ")
			})
			before := queueDirFiles(t, q)
			for _, name := range []string{OutLabel, OutLabel + ".S00000", "." + OutLabel + ".seq"} {
				if before[name] == "" {
					t.Fatalf("setup: no dqueue/%s, or it is empty: %q", name, before)
				}
			}

			out, err := s.TryRun("dspoolout", c.args...)
			noSanitizerReport(t, out)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("dspoolout %s: %v, want exit status 1", strings.Join(c.args, " "), err)
			}
			if want := "dspoolout: Illegal option: " + c.option + "\n"; !strings.Contains(out, want) {
				t.Errorf("no %q in the output:\n%s", want, out)
			}
			if want := "Illegal option: " + c.option + "\n"; !strings.Contains(generalLog(s), want) {
				t.Errorf("no %q in the general log", want)
			}
			if strings.Contains(out, "Flushing feeds") {
				t.Errorf("dspoolout sent a flush to diablo:\n%s", out)
			}
			if after := queueDirFiles(t, q); !maps.Equal(after, before) {
				t.Errorf("dqueue has changed:\nbefore %q\nafter  %q", before, after)
			}
			if n := peer.Accepted(); n != 0 {
				t.Errorf("%d connections to the peer: a dnewslink was started", n)
			}
			if t.Failed() {
				return
			}

			s.Run(t, "dspoolout")
			var sent []string
			testkit.WaitFor(t, 15*time.Second, "the peer has the four queued articles", func() bool {
				sent = got.list()
				return len(sent) >= len(ids)
			})
			slices.Sort(sent) // the two queue files may go out at the same time
			slices.Sort(ids)
			if !slices.Equal(sent, ids) {
				t.Errorf("a plain dspoolout after it: the peer accepted %q, want %q", sent, ids)
			}
		})
	}
}

// queueDirFiles returns the content of each file in the queue directory q, by name.
func queueDirFiles(t *testing.T, q string) map[string]string {
	t.Helper()
	ents, err := os.ReadDir(q)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(q, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(b)
	}
	return files
}
