package e2e

// D-486: a label with a groupref got logafter 0 and reconnectdelay 0 when nobody had set them:
// the 0 a groupdef starts with was taken for a value set there.

import (
	"regexp"
	"strings"
	"testing"
)

// TestDspooloutGrouprefOptions: the -l (logafter) and -w (reconnectdelay) that dspoolout -v -n
// prints for the realtime dnewslink of a label with a groupref. Set nowhere, neither is
// passed, so dnewslink takes its defaults (1000 and 10). Set in the label, GLOBAL, the groupdef
// or a groupdef that one refers to, the value is passed, also 0.
func TestDspooloutGrouprefOptions(t *testing.T) {
	const (
		ref   = "    realtime on\n    groupref PLAIN\n"
		plain = "groupdef PLAIN\n    delgroupany *.binaries*\nend\n"
		set   = "    logafter 500\n    reconnectdelay 5\n"
	)
	for _, c := range []struct {
		name, global, opts, defs, want string
	}{
		{"no groupref", "", "    realtime on\n", plain, ""},
		{"set nowhere", "", ref, plain, ""},
		{"set in the label", "", ref + set, plain, "-l500 -w5"},
		{"set in GLOBAL", set, ref, plain, "-l500 -w5"},
		{"set in the groupdef", "", ref, "groupdef PLAIN\n" + set + "end\n", "-l500 -w5"},
		{"0 in the groupdef", "", ref, "groupdef PLAIN\n    logafter 0\n    reconnectdelay 0\nend\n", "-l0 -w0"},
		{"set one groupdef further", "", ref, "groupdef PLAIN\n    groupref MORE\nend\ngroupdef MORE\n" + set + "end\n", "-l500 -w5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := NewSite(t, SiteOptions{Newsfeeds: outqFeeds(9, c.global, c.opts, c.defs), Setup: linkBin})
			s.WriteFile(t, "dqueue/"+OutLabel, string(d425Entry(0))) // dspoolout needs a queue file
			out := s.Run(t, "dspoolout", "-v", "-n")
			i := strings.Index(out, d425RunRealtime+"dnewslink ")
			if i < 0 {
				t.Fatalf("no command line of a realtime dnewslink:\n%s", out)
			}
			line, _, _ := strings.Cut(out[i+len(d425RunRealtime):], "\n")
			if got := strings.Join(regexp.MustCompile(`-[lw]\d+\b`).FindAllString(line, -1), " "); got != c.want {
				t.Errorf("dspoolout passes %q for logafter and reconnectdelay, want %q; command line: %s", got, c.want, line)
			}
		})
	}
}

// TestDspooloutGrouprefNoGlobal: a dnewsfeeds without a GLOBAL label. A label with a groupref
// that sets neither realtime nor nobatch stays a batch feed: dspoolout starts a batch dnewslink
// for its queue file and no realtime one.
func TestDspooloutGrouprefNoGlobal(t *testing.T) {
	s := NewSite(t, SiteOptions{Setup: linkBin, Newsfeeds: "label " + OutLabel +
		"\n    hostname 127.0.0.1\n    port 9\n    addgroup *\n    maxparallel 2\n    groupref PLAIN\nend\n" +
		"groupdef PLAIN\n    delgroupany *.binaries*\nend\n"})
	s.WriteFile(t, "dqueue/"+OutLabel, string(d425Entry(0)))
	out := s.Run(t, "dspoolout", "-v", "-n")
	if !strings.Contains(out, d425RunBatch) || strings.Contains(out, d425RunRealtime) {
		t.Errorf("want a batch dnewslink and no realtime one:\n%s", out)
	}
}
