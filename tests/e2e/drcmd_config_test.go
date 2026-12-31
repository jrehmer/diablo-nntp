package e2e

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// notChanged is the answer of "drcmd config <directive> <value>" for a directive that cannot be
// changed while dreaderd is running.
func notChanged(directive string) string {
	return fmt.Sprintf(`Not changed: '%s'.
While dreaderd is running, drcmd config can change only readerdnscachettl, readerdnscachenegttl, readerdnsqueue and readerdnswait.
To change another reader directive, edit diablo.config and restart dreaderd.
`, directive)
}

// drcmdFixed are the directives that "drcmd config" took before D-412 without effect on the
// reader, feed and DNS processes that ran, and four names that it never took.
var drcmdFixed = strings.Fields(`
	remember feedermaxacceptage strictdate maxconnect hostcacherebuildtime feederlogfrequency
	activedrop precommittime postcommittime feederxrefslave feederxrefsync displayadminversion
	autoaddtoactive feederautoaddtoactive feedermaxheadersize readerautoaddtoactive
	readerdetaillog readeridenttimeout readerauthtimeout readerinitialtimeout readerthreads
	readercache readercachehashsize readernewnewsmaxlen readerlistmaxlen readerxpatmaxlen
	readerxover readercanlock readersupersedelock feederrtstats internalfilter
	rejectartswithnul rejectartswithbarecr newsmaster readercrash readerban xrefhost
	feederxrefhost readerxrefhost readerxrefslavehost feederfilter readercachedirs newsadmin
	hostname feederhostname readerhostname feederbuffersize feedermaxartsize readermaxartsize
	feedernocem feedernocemspool readernocem readernocemfetch nocemgroups feederarttypes
	feederpreloadart spoolpreloadart postxfilter pgpverifyargs
	readerforks path_home readerdnswai ReaderCanLock`)

// TestDrcmdConfig (D-412): "drcmd config" changes the four directives that only the main process
// of dreaderd uses, in any case of letters. It refuses a bad value for them, and any value for
// another directive or an unknown name, and then nothing in the list changes. The list has a '*'
// at every other directive. Fails on main: 55 of the 63 names get
// "Set", and 24 lines of the list that need a '*' have none.
func TestDrcmdConfig(t *testing.T) {
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool})
	before := s.Run(t, "drcmd", "config")
	for _, d := range drcmdFixed {
		if out := s.Run(t, "drcmd", "config", d, "7"); out != notChanged(d) {
			t.Errorf("drcmd config %s 7: %q, want it refused", d, out)
		}
	}
	if after := s.Run(t, "drcmd", "config"); after != before {
		t.Errorf("drcmd config after the refused changes:\n%s\nwant as before:\n%s", after, before)
	}

	var free []string
	for _, l := range strings.Split(strings.TrimSpace(before), "\n")[1:] {
		if !strings.HasPrefix(l, "*") {
			free = append(free, strings.Split(l, ":")[0])
		}
	}
	slices.Sort(free)
	want := []string{"readerdnscachenegttl", "readerdnscachettl", "readerdnsqueue", "readerdnswait"}
	if !slices.Equal(free, want) {
		t.Errorf("directives shown without a '*': %v, want %v", free, want)
	}

	for _, d := range append(want, "ReaderDnsWait") {
		show := strings.ToLower(d) + ": 7\n"
		if out := s.Run(t, "drcmd", "config", d, "7"); out != "Set '"+d+"' to '7'\n" {
			t.Errorf("drcmd config %s 7: %q, want it set", d, out)
		}
		if out := s.Run(t, "drcmd", "config", d, "7x"); !strings.Contains(out, "Invalid option for config command: "+d+" 7x\n") {
			t.Errorf("drcmd config %s 7x: %q, want it refused", d, out)
		}
		if out := s.Run(t, "drcmd", "config", d); !strings.HasSuffix(out, "\n"+show) {
			t.Errorf("drcmd config %s: %q, want %q", d, out, show)
		}
	}
	if out := s.Run(t, "drcmd", "dnscache"); !strings.Contains(out, " ttl=7 negttl=7 ") {
		t.Errorf("drcmd dnscache: %q, want ttl=7 negttl=7", out)
	}
}

// TestDrcmdConfigCancelMode (D-412): dreaderd runs with "readercanlock auth", and "drcmd config
// readercanlock none" is refused. The feed process that runs and one that is started later both
// execute a cancel under auth. Fails on main: drcmd says "Set", the feed process that runs goes
// on under auth, and the later one refuses the cancel (none).
func TestDrcmdConfigCancelMode(t *testing.T) {
	skipWithoutCanLockMode(t)
	s, st := canLockSiteAny(t, "auth")
	r := s.Reader(t)
	defer r.Close()
	underAuth := func(when string) {
		t.Helper()
		id := msgID(t)
		feedAndSettle(t, s, st, r, newArticle(id, "e2e.test", "target", "body"))
		feedAndSettle(t, s, st, r, cancelArticle(t, id, "e2e.test"))
		want := "cancel " + id + ": target has no Cancel-Lock, executed (readercanlock auth), 1 item(s)"
		testkit.WaitFor(t, 10*time.Second, "the cancel in the general log", func() bool {
			return strings.Contains(generalLog(s), "cancel "+id+": ")
		})
		if !strings.Contains(generalLog(s), want) {
			t.Errorf("%s: no line %q in the general log", when, want)
		}
	}

	if out := s.Run(t, "drcmd", "config", "readercanlock", "none"); out != notChanged("readercanlock") {
		t.Errorf("drcmd config readercanlock none: %q, want it refused", out)
	}
	if out := s.Run(t, "drcmd", "config", "readercanlock"); !strings.HasSuffix(out, "\n*readercanlock: auth\n") {
		t.Errorf("drcmd config readercanlock: %q, want *readercanlock: auth", out)
	}
	underAuth("the feed process that runs")

	kids := procChildren(t, s.Proc.Pid())
	signalReader(t, s, feedPid(t, s), syscall.SIGKILL)
	// an idle main process looks for lost ones every 10 s
	testkit.WaitFor(t, 30*time.Second, "a new feed process", func() bool {
		return slices.ContainsFunc(procChildren(t, s.Proc.Pid()), func(p int) bool { return !slices.Contains(kids, p) })
	})
	underAuth("a feed process started later")
}

var feedForkLine = regexp.MustCompile(`forked feed child process ([0-9]+)\r?\n`)

// feedPid returns the pid of the feed process that dreaderd -d started first.
func feedPid(t *testing.T, s *Site) int {
	t.Helper()
	pid := 0
	testkit.WaitFor(t, 10*time.Second, "the line of the feed process", func() bool {
		if m := feedForkLine.FindStringSubmatch(s.Proc.Stderr()); m != nil {
			pid, _ = strconv.Atoi(m[1])
		}
		return pid != 0
	})
	return pid
}

// TestDicmdConfigListUnchanged (D-412): the feeder still takes these directives with "dicmd
// config" and shows them without a '*', unlike dreaderd. Passes on main.
func TestDicmdConfigListUnchanged(t *testing.T) {
	s := NewSite(t, SiteOptions{})
	for _, d := range []struct{ name, value string }{
		{"displayadminversion", "0"}, {"newsadmin", "adm@example.com"}, {"newsmaster", "master"}, {"feedermaxartsize", "5000"},
	} {
		if out := s.Dicmd(t, "config", d.name, d.value); !strings.Contains(out, "Set '"+d.name+"' to '"+d.value+"'") {
			t.Errorf("dicmd config %s %s: %q, want it set", d.name, d.value, out)
		}
		if out := s.Dicmd(t, "config", d.name); !strings.Contains(out, "\n"+d.name+": "+d.value) {
			t.Errorf("dicmd config %s: %q, want %s without a '*'", d.name, out, d.value)
		}
	}
}
