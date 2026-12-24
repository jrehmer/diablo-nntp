package e2e

// The dnewsfeeds options "greettimeout N" and "reconnectdelay N" (D-341): dspoolout passes
// them to the batch and the realtime dnewslink as -t N (the wait for the greeting and for
// every reply, which also caps the 10 s connect wait per address) and -w N (the wait before
// trying again after a failed connection or pass).

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// dspooloutKinds runs dspoolout -n -v and returns each label's batch and realtime dnewslink
// arguments (the realtime line has -r or -r-1), by the label of its -b argument.
func dspooloutKinds(t *testing.T, s *Site) (batch, realtime map[string][]string) {
	t.Helper()
	out, err := s.TryRun("dspoolout", "-n", "-v")
	noSanitizerReport(t, out)
	if err != nil {
		t.Fatalf("dspoolout -n -v: %v\n%.800s", err, out)
	}
	batch, realtime = map[string][]string{}, map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "dnewslink" {
			continue
		}
		rt := false
		label := ""
		for _, a := range f[1:] {
			if a == "-r" || a == "-r-1" {
				rt = true
			}
			if b, ok := strings.CutPrefix(a, "-b"); ok {
				label, _, _ = strings.Cut(b, ".S")
			}
		}
		if rt {
			realtime[label] = f
		} else {
			batch[label] = f
		}
	}
	return batch, realtime
}

// timerArgs is the -t and the -w argument of a dnewslink command line ("" when there is none).
func timerArgs(args []string) (string, string) {
	var tArg, wArg string
	for _, a := range args {
		if strings.HasPrefix(a, "-t") && tArg == "" {
			tArg = a
		}
		if strings.HasPrefix(a, "-w") && wArg == "" {
			wArg = a
		}
	}
	return tArg, wArg
}

func timerLabel(name, extra string) string {
	return "label " + name + "\n    hostname 127.0.0.1\n    addgroup *\n    realtime on\n" + extra + "end\n"
}

const timerQueue = "D.00000000/B.0000 <a@b> 0,1\n"

// checkTimers checks the -t and -w arguments of the batch and the realtime line of each label
// in want ({"-t7", "-w3"}; "" = no such argument).
func checkTimers(t *testing.T, step string, batch, realtime map[string][]string, want map[string][2]string) {
	t.Helper()
	for l, w := range want {
		for kind, links := range map[string]map[string][]string{"batch": batch, "realtime": realtime} {
			args, ok := links[l]
			if !ok {
				t.Errorf("%s: no %s dnewslink line for label %s (batch %v, realtime %v)", step, kind, l, batch, realtime)
				continue
			}
			if tArg, wArg := timerArgs(args); tArg != w[0] || wArg != w[1] {
				t.Errorf("%s: label %s, %s dnewslink: -t %q -w %q, want %q %q (%s)",
					step, l, kind, tArg, wArg, w[0], w[1], strings.Join(args, " "))
			}
		}
	}
}

func tosArgs(args []string) []string {
	var tos []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-Q") {
			tos = append(tos, arg)
		}
	}
	return tos
}

// TestDnewsfeedsSetTOS checks that dspoolout -n -v shows -Q16 for "settos 16"
// in both batch and realtime commands, and omits -Q for an unset label.
func TestDnewsfeedsSetTOS(t *testing.T) {
	feeds := GlobalLabel + timerLabel("marked", "    settos 16\n") + timerLabel("plain", "")
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
	for _, label := range []string{"marked", "plain"} {
		s.WriteFile(t, "dqueue/"+label, timerQueue)
	}
	batch, realtime := dspooloutKinds(t, s)
	for kind, links := range map[string]map[string][]string{"batch": batch, "realtime": realtime} {
		for label, want := range map[string][]string{"marked": {"-Q16"}, "plain": nil} {
			args, ok := links[label]
			if !ok {
				t.Errorf("no %s dnewslink line for label %s", kind, label)
				continue
			}
			if got := tosArgs(args); !slices.Equal(got, want) {
				t.Errorf("%s dnewslink line for label %s has TOS args %q, want %q: %q", kind, label, got, want, args)
			}
		}
	}
}

// TestDnewsfeedsConnTimers: input dnewsfeeds labels with and without greettimeout and
// reconnectdelay, each with a queue entry and realtime on, then dspoolout -n -v. Expected: a
// label's greettimeout N gives both its batch and its realtime dnewslink -tN, its
// reconnectdelay N gives -wN; a label without them gets neither (dnewslink keeps 600 and 10)
// unless GLOBAL sets them, and a label's own value wins over GLOBAL's. Fails before: the
// options are unknown, so no -t or -w is passed.
func TestDnewsfeedsConnTimers(t *testing.T) {
	t.Run("per label", func(t *testing.T) {
		feeds := GlobalLabel +
			timerLabel("both", "    greettimeout 7\n    reconnectdelay 3\n") +
			timerLabel("greet", "    greettimeout 2147483\n") +
			timerLabel("wait0", "    reconnectdelay 0\n") +
			timerLabel("none", "")
		s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
		for _, l := range []string{"both", "greet", "wait0", "none"} {
			s.WriteFile(t, "dqueue/"+l, timerQueue)
		}
		batch, realtime := dspooloutKinds(t, s)
		checkTimers(t, "per label", batch, realtime, map[string][2]string{
			"both":  {"-t7", "-w3"},
			"greet": {"-t2147483", ""},
			"wait0": {"", "-w0"},
			"none":  {"", ""},
		})
	})

	t.Run("from GLOBAL", func(t *testing.T) {
		feeds := "label GLOBAL\n    greettimeout 30\n    reconnectdelay 5\nend\n" +
			timerLabel("plain", "") +
			timerLabel("own", "    greettimeout 4\n    reconnectdelay 1\n") +
			timerLabel("half", "    reconnectdelay 0\n")
		s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
		for _, l := range []string{"plain", "own", "half"} {
			s.WriteFile(t, "dqueue/"+l, timerQueue)
		}
		batch, realtime := dspooloutKinds(t, s)
		checkTimers(t, "from GLOBAL", batch, realtime, map[string][2]string{
			"plain": {"-t30", "-w5"},
			"own":   {"-t4", "-w1"},
			"half":  {"-t30", "-w0"},
		})
	})
}

// TestDnewsfeedsConnTimersEdited: one site, dnewsfeeds edited between dspoolout -n -v runs.
// Input and expected, step by step: label a without the options (no -t, no -w); greettimeout 7
// and reconnectdelay 3 added (-t7 -w3); changed to 9 and 0 (-t9 -w0); both removed again (no
// -t, no -w); label b removed (no dnewslink line for b any more). Each step is checked on
// the batch and the realtime line.
func TestDnewsfeedsConnTimersEdited(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: GlobalLabel + timerLabel("a", "") + timerLabel("b", ""), NoStart: true})
	s.WriteFile(t, "dqueue/a", timerQueue)
	s.WriteFile(t, "dqueue/b", timerQueue)

	for _, step := range []struct {
		name  string
		a     string
		withB bool
		want  [2]string
	}{
		{"initial", "", true, [2]string{"", ""}},
		{"added", "    greettimeout 7\n    reconnectdelay 3\n", true, [2]string{"-t7", "-w3"}},
		{"changed", "    greettimeout 9\n    reconnectdelay 0\n", true, [2]string{"-t9", "-w0"}},
		{"removed", "", true, [2]string{"", ""}},
		{"label b removed", "", false, [2]string{"", ""}},
	} {
		feeds := GlobalLabel + timerLabel("a", step.a)
		if step.withB {
			feeds += timerLabel("b", "    greettimeout 5\n")
		}
		if step.name != "initial" {
			s.WriteFile(t, "dnewsfeeds", feeds)
		}
		batch, realtime := dspooloutKinds(t, s)
		want := map[string][2]string{"a": step.want}
		if step.withB && step.name != "initial" {
			want["b"] = [2]string{"-t5", ""}
		}
		checkTimers(t, step.name, batch, realtime, want)
		_, inBatch := batch["b"]
		_, inRealtime := realtime["b"]
		if inBatch != step.withB || inRealtime != step.withB {
			t.Errorf("%s: dnewslink lines for label b: batch %v, realtime %v, want %v", step.name, inBatch, inRealtime, step.withB)
		}
	}
}

// TestDnewsfeedsConnTimersBadValues: a greettimeout that is not a whole number of at least 1
// and at most 2147483 (0 would make dnewslink wait for ever, and dnewslink keeps the timeout
// in milliseconds in an int), and a reconnectdelay that is not a whole number of at least 0
// (dnewslink sleep()s it as unsigned: -1 would be 136 years), are refused: each is logged
// with its dnewsfeeds line ("Newsfeed config line N, command in unexpected position or
// command requires argument") and nothing is passed. Fails before for the log: there the
// options are unknown ("unknown command").
func TestDnewsfeedsConnTimersBadValues(t *testing.T) {
	bad := []string{
		"greettimeout 0", "greettimeout -1", "greettimeout 12x", "greettimeout 2147484", "greettimeout",
		"reconnectdelay -1", "reconnectdelay 3s", "reconnectdelay 2147483648", "reconnectdelay",
	}
	feeds := GlobalLabel
	var labels []string
	for i, b := range bad {
		l := "bad" + strconv.Itoa(i)
		labels = append(labels, l)
		feeds += timerLabel(l, "    "+b+"\n")
	}
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true,
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	for _, l := range labels {
		s.WriteFile(t, "dqueue/"+l, timerQueue)
	}
	batch, realtime := dspooloutKinds(t, s)
	want := map[string][2]string{}
	for _, l := range labels {
		want[l] = [2]string{"", ""}
	}
	checkTimers(t, "bad values", batch, realtime, want)

	log := generalLog(s)
	lines := strings.Split(feeds, "\n")
	for _, b := range bad {
		n := 0
		for i, line := range lines {
			if strings.TrimSpace(line) == b {
				n = i + 1
			}
		}
		msg := fmt.Sprintf("Newsfeed config line %d, command in unexpected position or command requires argument", n)
		if !strings.Contains(log, msg) {
			t.Errorf("%q (line %d): no %q in the general log:\n%s", b, n, msg, log)
		}
	}
}

// TestDnewsfeedsGreetTimeoutFallback: dnewsfeeds label "out" with greettimeout 2, its peer
// name resolving to ::1 and then 127.0.0.1. On ::1 a server accepts the connection and never
// sends a greeting; on 127.0.0.1 the peer greets with 200. Input: one queued entry, then
// dspoolout (for real: it starts the batch dnewslink). Expected: dspoolout passes -t2, the ::1
// address is given up after about 2 s ("no greeting (closed, or none within 2 s)") and the
// entry is offered over 127.0.0.1, well within 20 s. Fails before: greettimeout is unknown,
// dnewslink waits its default 600 s for the greeting and nothing is offered in 20 s.
func TestDnewsfeedsGreetTimeoutFallback(t *testing.T) {
	srv, offered := refusingPeer(t, "127.0.0.1:0")
	v6 := net.JoinHostPort("::1", strconv.Itoa(srv.Port()))
	if l, err := net.Listen("tcp6", v6); err != nil {
		t.Skipf("no IPv6 loopback listener on %s: %v", v6, err)
	} else {
		l.Close()
	}
	silent := fakeserver.New(t, fakeserver.Options{Addr: v6, NoGreeting: true})
	env, _ := gaiShimEnv(t, "::1", "127.0.0.1")
	feeds := GlobalLabel + "label out\n    hostname " + dualName + "\n    port " + strconv.Itoa(srv.Port()) +
		"\n    addgroup *\n    greettimeout 2\nend\n"
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true,
		Config: map[string]string{"path_generallog": "%s/general.log"}})
	linkBin(t, s)
	dnlSpool(t, s)
	id := "<greettimeout@e2e.test>"
	s.WriteFile(t, "dqueue/out", "D.00000001/B.0001 "+id+" 0,100\n")
	t.Cleanup(func() {
		for _, pid := range sitePids(t, s, "dnewslink") {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})

	start := time.Now()
	// dspoolout's output goes to a file: the dnewslink it starts inherits it and outlives it.
	outFile := filepath.Join(t.TempDir(), "dspoolout.out")
	f, err := os.Create(outFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(filepath.Join(s.Bin, "dspoolout"), "-v")
	cmd.Dir = s.Dir
	cmd.Env = append(append(os.Environ(), s.Env...), env...)
	cmd.Stdout, cmd.Stderr = f, f
	runErr := cmd.Run()
	b, _ := os.ReadFile(outFile)
	out := string(b)
	noSanitizerReport(t, out)
	if runErr != nil {
		t.Fatalf("dspoolout: %v\n%s", runErr, out)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "dnewslink ") && strings.Contains(l, "-bout.S") {
			line = l
		}
	}
	if tArg, _ := timerArgs(strings.Fields(line)); tArg != "-t2" {
		t.Fatalf("dspoolout's batch dnewslink line has -t %q, want \"-t2\": %q\n%s", tArg, line, out)
	}
	testkit.WaitFor(t, 20*time.Second, "the entry offered over 127.0.0.1", func() bool {
		return len(offered()) > 0
	})
	took := time.Since(start)
	var log string
	testkit.WaitFor(t, 10*time.Second, "dnewslink's final line in general.log", func() bool {
		log = generalLog(s)
		return strings.Contains(log, " final secs=")
	})
	t.Logf("offered after %v, %d connection(s) to [::1]\n%s", took.Round(time.Millisecond), silent.Accepted(), log)
	if got := offered(); len(got) != 1 || got[0] != id {
		t.Errorf("the IPv4 peer was offered %q, want [%s]", got, id)
	}
	if want := v6 + " out.S00000 connect: no greeting (closed, or none within 2 s) ("; !strings.Contains(log, want) {
		t.Errorf("no log line %q for [::1]", want)
	}
	if took < 1500*time.Millisecond {
		t.Errorf("offered after %v: the silent greeting did not cost the 2 s wait (scenario?)", took)
	}
}

// TestDnewsfeedsConnTimersExec: what dspoolout really starts, not only what it prints. Input:
// label "out" with realtime on, greettimeout 7, reconnectdelay 3 and settos 16, one queued
// entry, its peer on 127.0.0.1 accepting connections but sending no greeting (so both
// dnewslinks wait there), then dspoolout. Expect -t7, -w3 and -Q16 in both command lines
// (/proc/<pid>/cmdline). Before D-349, realtime lacked -Q16.
func TestDnewsfeedsConnTimersExec(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the dnewslink command lines from /proc/<pid>/cmdline")
	}
	silent := fakeserver.New(t, fakeserver.Options{Addr: "127.0.0.1:0", NoGreeting: true})
	feeds := GlobalLabel + "label out\n    hostname 127.0.0.1\n    port " + strconv.Itoa(silent.Port()) +
		"\n    addgroup *\n    realtime on\n    greettimeout 7\n    reconnectdelay 3\n    settos 16\nend\n"
	s := NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true})
	linkBin(t, s)
	dnlSpool(t, s)
	s.WriteFile(t, "dqueue/out", "D.00000001/B.0001 <exec@e2e.test> 0,100\n")
	t.Cleanup(func() {
		for _, pid := range sitePids(t, s, "dnewslink") {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	outFile := filepath.Join(t.TempDir(), "dspoolout.out")
	f, err := os.Create(outFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(filepath.Join(s.Bin, "dspoolout"))
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Run(); err != nil {
		b, _ := os.ReadFile(outFile)
		t.Fatalf("dspoolout: %v\n%s", err, b)
	}
	got := map[string][]string{}
	testkit.WaitFor(t, 10*time.Second, "a batch and a realtime dnewslink", func() bool {
		for _, pid := range sitePids(t, s, "dnewslink") {
			b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
			if err != nil {
				continue
			}
			args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
			kind := "batch"
			for _, a := range args {
				if a == "-r" || a == "-r-1" {
					kind = "realtime"
				}
			}
			got[kind] = args
		}
		return len(got) == 2
	})
	for _, kind := range []string{"batch", "realtime"} {
		if tArg, wArg := timerArgs(got[kind]); tArg != "-t7" || wArg != "-w3" {
			t.Errorf("%s dnewslink runs with -t %q -w %q, want \"-t7\" \"-w3\": %q", kind, tArg, wArg, got[kind])
		}
		if tos := tosArgs(got[kind]); !slices.Equal(tos, []string{"-Q16"}) {
			t.Errorf("%s dnewslink runs with TOS args %q, want [\"-Q16\"]: %q", kind, tos, got[kind])
		}
	}
}
