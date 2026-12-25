package e2e

// D-575: an option set in more than one place of dnewsfeeds. The label itself counts first, then
// its grouprefs in their order, then GLOBAL, then the built-in value.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// groupdefOptions are the options of dnewsfeeds with one value: the field that dfeedtest -F
// shows, the option with two values, and what the field shows when the option is set nowhere.
// x is never the built-in value. The first 22 are the options of dspoolout that did nothing in a
// groupdef as soon as there was a GLOBAL label.
var groupdefOptions = []struct{ field, x, y, builtin string }{
	{"Port", "port 1192", "port 1193", "119"},
	{"StartDelay", "startdelay 2", "startdelay 3", "0"},
	{"TransmitBuf", "transmitbuf 5002", "transmitbuf 5003", "0"},
	{"ReceiveBuf", "receivebuf 6002", "receivebuf 6003", "0"},
	{"TOS", "settos 2", "settos 3", "0"},
	{"MaxParallel", "maxparallel 5", "maxparallel 6", "2"},
	{"NoStream", "stream off", "stream on", "0"},
	{"DelayFeed", "delayfeed 12", "delayfeed 13", "0"},
	{"DelayInFeed", "delayinfeed 22", "delayinfeed 23", "0"},
	{"RealTime", "realtime on", "realtime off", "0"},
	{"ConnLife", "connlife 3602", "connlife 3603", "0"},
	{"Notify", "notify on", "notify off", "0"},
	{"MaxQueueFile", "maxqueue 32", "maxqueue 33", "0"},
	{"Headfeed", "headfeed on", "headfeed off", "0"},
	{"PreserveBytes", "preservebytes on", "preservebytes off", "0"},
	{"GenLines", "genlines on", "genlines off", "0"},
	{"Check", "check off", "check nortcheck", "1"},
	{"Compress", "compress 2", "compress 3", "0"},
	{"QueueSkip", "queueskip 7", "queueskip 8", "0"},
	{"NoBatch", "nobatch on", "nobatch off", "0"},
	{"MaxStream", "maxstream 9", "maxstream 10", "16"},
	{"Priority", "priority 11", "priority 12", "0"},

	{"BindAddress", "bindaddress 192.0.2.2", "bindaddress 192.0.2.3", "ALL"},
	{"LogAfter", "logafter 42", "logafter 43", "-1"},
	{"GreetTimeout", "greettimeout 52", "greettimeout 53", "-1"},
	{"ReconnectDelay", "reconnectdelay 62", "reconnectdelay 63", "-1"},
	{"Logarts", "logarts accept", "logarts reject", "NONE"},
	{"Hours", "hours 2-4", "hours 3-5", "ALL"},
	{"MaxCrossPost", "maxcross 72", "maxcross 73", "0"},
	{"MinCrossPost", "mincross 2", "mincross 3", "0"},
	{"MaxArtSize", "maxsize 102k", "maxsize 103k", "0"},
	{"MinArtSize", "minsize 102", "minsize 103", "0"},
	{"TextBinary", "textbinary 2k", "textbinary 3k", "0"},
	{"MaxPathLen", "maxpath 82", "maxpath 83", "0"},
	{"MinPathLen", "minpath 2", "minpath 3", "0"},
	{"MaxConnect", "maxconnect 92", "maxconnect 93", "0"},
	{"MaxInboundRate", "maxinboundrate 1000002", "maxinboundrate 1000003", "-1"},
	{"Dist", "adddist world", "adddist local", "NONE"},
	{"NoDist", "deldist world", "deldist local", "NONE"},
	{"PerLineFlushOpt", "rtflush", "nortflush", "0"},
	{"NoMisMatch", "nomismatch", "domismatch", "0"},
	{"SpamFeedOpt", "nospam", "onlyspam", "0"},
	{"ThrottleDelay", "throttle_delay 112", "throttle_delay 113", "0"},
	{"ThrottleLines", "throttle_lines 122", "throttle_lines 123", "0"},
	{"FeederTXBuf", "feedertxbuf 7002", "feedertxbuf 7003", "0"},
	{"FeederRXBuf", "feederrxbuf 8002", "feederrxbuf 8003", "0"},
	{"ReadOnly", "readonly", "readonly", "0"}, // off counts as not set
	{"WhereIs", "whereis", "whereis", "0"},    // the same
	{"IncomingPriority", "incomingpriority 3", "incomingpriority 4", "0"},
	{"PrecommitReject", "precomreject", "noprecomreject", "0"},
	{"ArtTypes", "arttypes binary", "arttypes mime", ""},
}

// dumpedLabels returns the labels of dfeedtest -F (not GLOBAL, the filter labels and the
// groupdefs) with the value of each field.
func dumpedLabels(t *testing.T, s *Site) map[string]map[string]string {
	t.Helper()
	_, dump, ok := strings.Cut(s.Run(t, "dfeedtest", "-F"), "** LABELS **\n")
	if !ok {
		t.Fatalf("dfeedtest -F has no labels: %s", dump)
	}
	labels := map[string]map[string]string{}
	var label map[string]string
	for _, l := range strings.Split(dump, "\n") {
		if name, ok := strings.CutPrefix(l, "label "); ok {
			label = map[string]string{}
			labels[name] = label
		} else if f, v, ok := strings.Cut(l, ":"); ok && label != nil {
			label[strings.TrimSpace(f)] = strings.TrimSpace(v)
		}
	}
	return labels
}

// TestDnewsfeedsGroupdefBeforeGlobal: dfeedtest -F shows the options each label gets. X and Y are
// groupdefs with every option of groupdefOptions, set to x and y; "want" names the label, or the
// built-in values, that a label must be like. The labels lx and ly have the lines themselves.
// Fails before the fix: with a GLOBAL label, also an empty one, the 22 options at the top are
// never taken from a groupdef; with a value in GLOBAL that one is taken instead of the groupdef's,
// for all options; and without a GLOBAL label an option set nowhere is -1, or 0 after a groupref.
func TestDnewsfeedsGroupdefBeforeGlobal(t *testing.T) {
	var x, y string
	builtin := map[string]string{}
	for _, o := range groupdefOptions {
		x += "    " + o.x + "\n"
		y += "    " + o.y + "\n"
		builtin[o.field] = o.builtin
	}
	const plain = "    groupref PLAIN\n"
	defs := "groupdef X\n" + x + "end\ngroupdef Y\n" + y + "end\n" +
		"groupdef NESTX\n    groupref X\n    groupref Y\nend\n" +
		"groupdef PLAIN\n    delgroup e2e.never\nend\n" +
		outLabel("lx", x) + outLabel("ly", y)
	type want map[string]string
	for _, c := range []struct {
		name, global string
		labels       []string // name, lines
		want         want
	}{
		{"GLOBAL is empty", GlobalLabel,
			[]string{"ref", "    groupref X\n", "nested", "    groupref NESTX\n", "xy", "    groupref X\n    groupref Y\n",
				"yx", "    groupref Y\n    groupref X\n", "own", "    groupref X\n" + y, "plain", plain, "none", ""},
			want{"ref": "lx", "nested": "lx", "xy": "lx", "yx": "ly", "own": "ly", "plain": "", "none": ""}},
		{"GLOBAL sets them too", "label GLOBAL\n" + y + "end\n",
			[]string{"ref", "    groupref X\n", "nested", "    groupref NESTX\n", "own", "    groupref X\n" + y, "plain", plain, "none", ""},
			want{"ref": "lx", "nested": "lx", "own": "ly", "plain": "ly", "none": "ly"}},
		{"GLOBAL has a groupref", "label GLOBAL\n    groupref X\nend\n",
			[]string{"ref", "    groupref Y\n", "own", y, "plain", plain, "none", ""},
			want{"ref": "ly", "own": "ly", "plain": "lx", "none": "lx"}},
		{"GLOBAL has a groupref and lines of its own", "label GLOBAL\n    groupref X\n" + y + "end\n",
			[]string{"none", ""}, want{"none": "ly"}},
		{"no GLOBAL", "",
			[]string{"ref", "    groupref X\n", "own", "    groupref X\n" + y, "plain", plain, "none", ""},
			want{"ref": "lx", "own": "ly", "plain": "", "none": ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			feeds := c.global + defs
			for i := 0; i < len(c.labels); i += 2 {
				feeds += outLabel(c.labels[i], c.labels[i+1])
			}
			got := dumpedLabels(t, NewSite(t, SiteOptions{Newsfeeds: feeds, NoStart: true}))
			for _, o := range groupdefOptions {
				if v, ok := got["lx"][o.field]; o.field != "TOS" && (!ok || v == o.builtin || v == got["ly"][o.field] && o.y != o.x) {
					t.Errorf("setup: %q in the label shows as %q, the built-in value is %q, %q shows as %q",
						o.x, v, o.builtin, o.y, got["ly"][o.field])
				}
			}
			for i := 0; i < len(c.labels); i += 2 {
				name := c.labels[i]
				like, as := builtin, "the built-in value"
				if l := c.want[name]; l != "" {
					like, as = got[l], "as in label "+l
				}
				var wrong []string
				for _, o := range groupdefOptions {
					v, ok := got[name][o.field]
					if o.field == "TOS" && !ok { // not on every system
						continue
					}
					if w := like[o.field]; v != w {
						wrong = append(wrong, fmt.Sprintf("%s %s for %s", o.field, v, w))
					}
				}
				if len(wrong) != 0 {
					t.Errorf("label %s: %d of %d options are not %s: %s", name, len(wrong), len(groupdefOptions), as, strings.Join(wrong, ", "))
				}
			}
		})
	}
}

// TestDnewsfeedsGroupdefZero: a 0 or off in a groupdef is a value for the options of dspoolout and
// for delayinfeed, which diablo uses, so it switches off what GLOBAL has on. For the limits of the articles, such as maxsize, 0 counts as
// not set, there and in the label, as before.
func TestDnewsfeedsGroupdefZero(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: "label GLOBAL\n    maxqueue 10\n    headfeed on\n    realtime on\n    check off\n    delayinfeed 3600\n    maxsize 1m\nend\n" +
		"groupdef OFF\n    maxqueue 0\n    headfeed off\n    realtime off\n    check on\n    delayinfeed 0\n    maxsize 0\nend\n" + outLabel("ref", "    groupref OFF\n")})
	got := dumpedLabels(t, s)["ref"]
	for f, w := range map[string]string{"MaxQueueFile": "0", "Headfeed": "0", "RealTime": "0", "Check": "1", "DelayInFeed": "0", "MaxArtSize": "1048576"} {
		if got[f] != w {
			t.Errorf("%s is %s, want %s", f, got[f], w)
		}
	}
}

// TestDnewsfeedsNegativeNumbers: a negative number in GLOBAL is a value: the labels that do not set
// the option get it, as in 7.0-REL (maxparallel -1 starts a batch dnewslink for each of up to 32
// queue files). In a label or a groupdef it is the same as no line, so GLOBAL's value or the
// built-in one counts. Only startdelay -1 counts there too, and dspoolout passes -r-1 to a realtime
// dnewslink for it. In the dump of a groupdef, -1 is an option that is not set.
func TestDnewsfeedsNegativeNumbers(t *testing.T) {
	var minus, x string
	number := func(o string) (name, v string, ok bool) { // connlife takes no negative number
		name, v, _ = strings.Cut(o, " ")
		return name, v, strings.Trim(v, "0123456789") == "" && name != "connlife"
	}
	for _, o := range groupdefOptions[:22] {
		if name, _, ok := number(o.x); ok {
			minus += "    " + name + " -1\n"
			x += "    " + o.x + "\n"
		}
	}
	labels := outLabel("none", "") + outLabel("minus", minus) + outLabel("ref", "    groupref MINUS\n") + outLabel("plain", "    groupref PLAIN\n") +
		"groupdef MINUS\n" + minus + "end\ngroupdef PLAIN\n    delgroup e2e.never\nend\n"
	for _, c := range []struct {
		name, global string
		want         map[string]string // of each label: "-1", "x" or "builtin"
	}{
		{"in GLOBAL", "label GLOBAL\n" + minus + "end\n", map[string]string{"none": "-1", "minus": "-1", "ref": "-1", "plain": "-1"}},
		{"GLOBAL has a value", "label GLOBAL\n" + x + "end\n", map[string]string{"none": "x", "minus": "x", "ref": "x", "plain": "x"}},
		{"GLOBAL is empty", GlobalLabel, map[string]string{"none": "builtin", "minus": "builtin", "ref": "builtin", "plain": "builtin"}},
		{"no GLOBAL", "", map[string]string{"none": "builtin", "minus": "builtin", "ref": "builtin", "plain": "builtin"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Newsfeeds: c.global + labels})
			got := dumpedLabels(t, s)
			for _, o := range groupdefOptions[:22] {
				name, v, ok := number(o.x)
				if !ok {
					continue
				}
				for label, w := range c.want {
					want := map[string]string{"-1": "-1", "x": v, "builtin": o.builtin}[w]
					if name == "startdelay" && (label == "minus" || label == "ref") {
						want = "-1"
					}
					if have, ok := got[label][o.field]; have != want && (ok || o.field != "TOS") {
						t.Errorf("label %s: %s is %s, want %s", label, o.field, have, want)
					}
				}
			}
			if _, d, _ := strings.Cut(s.Run(t, "dfeedtest", "-F"), "\nlabel PLAIN\n"); !strings.Contains(strings.ReplaceAll(d, " ", ""), "\nPort:-1\n") {
				t.Errorf("the groupdef PLAIN is not shown with Port -1:\n%.2000s", d)
			}
		})
	}
	for _, c := range []struct{ name, global, opts, extra string }{
		{"startdelay in GLOBAL", "    startdelay -1\n", "    realtime on\n", ""},
		{"startdelay in the label", "    startdelay 5\n", "    realtime on\n    startdelay -1\n", ""},
		{"startdelay in the groupdef", "    startdelay 5\n", "    realtime on\n    groupref D\n", "groupdef D\n    startdelay -1\nend\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{NoStart: true, Setup: linkBin, Newsfeeds: outqFeeds(9, c.global, c.opts, c.extra)})
			s.WriteFile(t, "dqueue/"+OutLabel, string(d425Entry(0)))
			if out := s.Run(t, "dspoolout", "-v", "-n"); !strings.Contains(out, " -r-1 ") {
				t.Errorf("no -r-1 for the realtime dnewslink:\n%s", out)
			}
		})
	}
}

// TestDspooloutGroupdefOptions: dspoolout -v -n with six old queue files does the same for a label
// that refers to a groupdef with the options and for one that has them itself: the same dnewslink
// command lines, the same queue files skipped and removed. Fails before the fix: the options in the
// groupdef do nothing.
func TestDspooloutGroupdefOptions(t *testing.T) {
	const common = "    transmitbuf 5002\n    receivebuf 6002\n    stream off\n    delayfeed 12\n    headfeed on\n    preservebytes on\n" +
		"    genlines on\n    check off\n    compress 2\n    maxstream 9\n    settos 2\n"
	args := []string{" -i ", " -HB ", " -I ", " -L ", " -Z2 ", " -T5002 ", " -R6002 ", " -W12 ", " -M9 ", " -Q2 "}
	for _, c := range []struct {
		name, opts string
		args       []string
		queue      []int
	}{
		{"batch", common + "    maxparallel 3\n    queueskip 1\n    maxqueue 4\n", args, []int{3, 4, 5, 6}},
		{"realtime", common + "    realtime on\n    notify on\n    connlife 3602\n    nobatch on\n", append([]string{" -r ", " -o" + OutLabel + " ", " -K3602 "}, args...), []int{0, 1, 2, 3, 4, 5, 6}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := func(opts, extra string) (string, []int) {
				t.Helper()
				s := NewSite(t, SiteOptions{NoStart: true, Setup: linkBin, Newsfeeds: outqFeeds(9, "", opts, extra)})
				q := filepath.Join(s.Dir, "dqueue")
				if err := os.MkdirAll(q, 0o755); err != nil {
					t.Fatal(err)
				}
				d425Backlog(t, q, 6)
				out, err := s.TryRun("dspoolout", "-v", "-n")
				if err != nil {
					t.Logf("dspoolout: %v", err)
				}
				out = regexp.MustCompile(`dt=-?\d+`).ReplaceAllString(out, "dt=N") // seconds
				return strings.ReplaceAll(out, s.Dir, "SITE"), d425Queue(t, q)
			}
			own, ownQ := run(c.opts, "")
			for _, a := range c.args {
				if !strings.Contains(own, a) {
					t.Fatalf("setup: no %q for a label with the options:\n%s", a, own)
				}
			}
			if !slices.Equal(ownQ, c.queue) {
				t.Fatalf("setup: queue files %v for a label with the options, want %v", ownQ, c.queue)
			}
			ref, refQ := run("    groupref OPTS\n", "groupdef OPTS\n"+c.opts+"end\n")
			if ref != own {
				t.Errorf("with the options in a groupdef dspoolout says\n%s\nwith the same options in the label\n%s", ref, own)
			}
			if !slices.Equal(refQ, ownQ) {
				t.Errorf("queue files with the options in a groupdef: %v, in the label: %v", refQ, ownQ)
			}
		})
	}
}

// TestFeederGroupdefMaxsize: a running diablo with maxsize 100k in GLOBAL and 2k in the groupdef of
// a label: an article of 10 kB goes to the label without the groupref only, a short one to both.
// Fails before the fix: the 10 kB article goes to both.
func TestFeederGroupdefMaxsize(t *testing.T) {
	s := NewSite(t, SiteOptions{Newsfeeds: "label GLOBAL\n    maxsize 100k\nend\ngroupdef SMALL\n    maxsize 2k\nend\n" +
		peerLabel + outLabel("ref", "    addgroup *\n    groupref SMALL\n") + outLabel("plain", "    addgroup *\n")})
	short, long := msgID(t), msgID(t)
	injectLines(t, s, long, newArticle(long, "e2e.test", "10 kB", slices.Repeat([]string{strings.Repeat("words ", 10)}, 170)...))
	injectLines(t, s, short, newArticle(short, "e2e.test", "short", "body"))
	s.waitQueue(t, "plain", 2) // the main process queues an article for all labels in one step
	for label, want := range map[string][]string{"ref": {short}, "plain": {long, short}} {
		q := strings.Join(s.queue(t, label), "\n")
		for _, id := range []string{long, short} {
			if got := strings.Contains(q, id); got != slices.Contains(want, id) {
				t.Errorf("the %s article is queued for %s: %v", map[bool]string{true: "10 kB", false: "short"}[id == long], label, got)
			}
		}
	}
}
