package e2e

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// deepRevSync runs dsyncgroups against a peer that lists the active lines, and returns the
// output.
func deepRevSync(t *testing.T, s *Site, active []string, args ...string) string {
	t.Helper()
	port := dsyncPeer{Active: active}.listen(t)
	a := append([]string{"-h", "127.0.0.1", "-p", strconv.Itoa(port)}, args...)
	return s.Run(t, "dsyncgroups", a...)
}

// deepRevRefused is deepRevSync for a run that refuses a number: exit status 1 (D-351).
func deepRevRefused(t *testing.T, s *Site, active []string, args ...string) string {
	t.Helper()
	port := dsyncPeer{Active: active}.listen(t)
	a := append([]string{"-h", "127.0.0.1", "-p", strconv.Itoa(port)}, args...)
	return runRefused(t, s, "dsyncgroups", a...)
}

// deepRevNE returns the NE field of the group's record in the KP database db.
func deepRevNE(t *testing.T, db, group string) string {
	t.Helper()
	live, _, _ := kpRecords(t, db, group)
	if len(live) != 1 {
		t.Fatalf("%s: %d live records for %s: %q", db, len(live), group, live)
	}
	for _, f := range strings.Fields(live[0]) {
		if v, ok := strings.CutPrefix(f, "NE="); ok {
			return v
		}
	}
	t.Fatalf("no NE in %q", live[0])
	return ""
}

// TestDeepRevDsyncgroupsLargeNumbers (L7-07): article numbers are 64 bit, but dsyncgroups
// kept the distance between the local and the remote end number in an int and computed the
// percentage for -P as int * 100.
//
//   - a remote end number 5000000000 against a local 10 gave NE=0705032704 (the distance cut
//     to 32 bit) instead of 5000000000;
//   - with -P 50, a local 1000 and a remote 30001000, the percentage (3000000 %) overflowed
//     to a negative number, so the limit of 50 % was not applied and NE became 30001000
//     instead of 1500.
func TestDeepRevDsyncgroupsLargeNumbers(t *testing.T) {
	t.Run("distance", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		db := filepath.Join(s.Dir, "deeprev.kp")
		deepRevSync(t, s, []string{"alpha 10 1 y"}, "-F", db, "-g", "-a", "-NE")
		if ne := deepRevNE(t, db, "alpha"); ne != "0000000010" {
			t.Fatalf("setup: NE=%s, want 0000000010", ne)
		}
		out := deepRevSync(t, s, []string{"alpha 5000000000 1 y"}, "-f", db, "-a", "-NE", "-v")
		if ne := deepRevNE(t, db, "alpha"); ne != "5000000000" {
			t.Errorf("NE=%s after a sync with a remote end number 5000000000\n%s", ne, out)
		}
	})
	t.Run("percent", func(t *testing.T) {
		s := NewSite(t, SiteOptions{NoStart: true})
		db := filepath.Join(s.Dir, "deeprev.kp")
		deepRevSync(t, s, []string{"alpha 1000 1 y"}, "-F", db, "-g", "-a", "-NE")
		if ne := deepRevNE(t, db, "alpha"); ne != "0000001000" {
			t.Fatalf("setup: NE=%s, want 0000001000", ne)
		}
		out := deepRevSync(t, s, []string{"alpha 30001000 1 y"}, "-f", db, "-a", "-NE", "-P", "50", "-v")
		if ne := deepRevNE(t, db, "alpha"); ne != "0000001500" {
			t.Errorf("NE=%s after a sync limited to 50%% (-P 50) from 1000, want 0000001500\n%s", ne, out)
		}
	})
}

// TestDeepRevDsyncgroupsNumberBounds (Terra, second review of L7-07): dsyncgroups formatted
// the NB, NE and NX numbers with sprintf("%010lld") into 16-byte buffers. A number of 16
// digits or more from the remote's LIST ACTIVE ran past the buffer on the stack. Numbers above
// 10^14 (far above any real group) are now refused with a message, and the group keeps its
// numbers; a number just below the bound is still taken.
func TestDeepRevDsyncgroupsNumberBounds(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "deeprev.kp")
	deepRevSync(t, s, []string{"alpha 10 1 y", "beta 10 1 y", "gamma 10 1 y"}, "-F", db, "-g", "-a", "-NE")

	port := dsyncPeer{Active: []string{
		"alpha 1000000000000000 1 y",    // 16 digits
		"beta 99999999999999999999 1 y", // 20 digits, past 64 bits
		"gamma 99999999999999 1 y",      // 14 digits: still taken
	}}.listen(t)
	out, err := s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-v")
	if exitCode(t, out, err) != 1 { // a number was refused (D-351)
		t.Fatalf("dsyncgroups with 16- and 20-digit remote numbers: %v\n%s", err, out)
	}
	for _, g := range []string{"alpha", "beta"} {
		if !strings.Contains(out, "Article number out of range - skipping : "+g) {
			t.Errorf("%s: no \"out of range\" line:\n%s", g, out)
		}
		if ne := deepRevNE(t, db, g); ne != "0000000010" {
			t.Errorf("%s: NE=%s after a remote number past the bound, want it kept at 0000000010", g, ne)
		}
	}
	if ne := deepRevNE(t, db, "gamma"); ne != "99999999999999" {
		t.Errorf("gamma: NE=%s, want 99999999999999\n%s", ne, out)
	}
	// with -D (delete local groups the remote does not list) a group that the remote
	// lists with a bad number is still listed: it must stay (Terra, review of this fix)
	port = dsyncPeer{Active: []string{
		"alpha 1000000000000000 1 y",
		"beta 99999999999999999999 1 y",
		"gamma 99999999999999 1 y",
	}}.listen(t) // a fake peer takes one connection
	out, err = s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-D", "-v")
	if exitCode(t, out, err) != 1 { // a number was refused (D-351)
		t.Fatalf("dsyncgroups -D: %v\n%s", err, out)
	}
	for _, g := range []string{"alpha", "beta", "gamma"} {
		if live, _, _ := kpRecords(t, db, g); len(live) != 1 {
			t.Errorf("dsyncgroups -D: %s has %d live records, want 1 (it is listed by the remote)\n%s", g, len(live), out)
		}
	}
	// a local record with such a number (dactive.kp written by something else): skipped
	// with the same message, not a crash (oc-1, review of this fix)
	for _, f := range []string{"NB=0000000001", "NE=1000000000000000", "NX=0000000001"} {
		s.Run(t, "dkp", "-w", db, "delta", f) // dkp -w stores one field per call
	}
	if live, _, _ := kpRecords(t, db, "delta"); len(live) != 1 || !strings.Contains(live[0], "NE=1000000000000000") {
		t.Fatalf("setup: dkp did not write delta with NE=1000000000000000: %q", live)
	}
	port = dsyncPeer{Active: []string{"gamma 99999999999999 1 y"}}.listen(t)
	out, err = s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-v")
	if exitCode(t, out, err) != 1 { // a number was refused (D-351)
		t.Fatalf("dsyncgroups with a local NE of 16 digits: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Article number out of range - skipping : delta") {
		t.Errorf("no \"out of range\" line for the local record delta:\n%s", out)
	}
	// with -g a remote line for delta must not make it a new group that is written over
	// its record, and -D must not delete it (Terra, re-review of this fix)
	port = dsyncPeer{Active: []string{"delta 50 1 y", "gamma 99999999999999 1 y"}}.listen(t)
	out, err = s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-g", "-a", "-NE", "-v")
	if exitCode(t, out, err) != 1 { // a number was refused (D-351)
		t.Fatalf("dsyncgroups -g with a remote line for delta: %v\n%s", err, out)
	}
	if ne := deepRevNE(t, db, "delta"); ne != "1000000000000000" || strings.Contains(out, "Creating delta") {
		t.Errorf("dsyncgroups -g wrote over the local record of delta: NE=%s\n%s", ne, out)
	}
	port = dsyncPeer{Active: []string{"gamma 99999999999999 1 y"}}.listen(t)
	out, err = s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-D", "-v")
	if exitCode(t, out, err) != 1 { // a number was refused (D-351)
		t.Fatalf("dsyncgroups -D: %v\n%s", err, out)
	}
	if live, _, _ := kpRecords(t, db, "delta"); len(live) != 1 {
		t.Errorf("dsyncgroups -D deleted delta, whose record it leaves alone\n%s", out)
	}
	// 4294967296 is 0 once cut to an int (oc-1, review of this fix)
	// (port 1 refuses: the message tells a refused value from a failed connect)
	port = 1
	for _, p := range []string{"10001", "-1", "4294967296", "50x"} {
		if out, err := s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-P", p); err == nil ||
			!strings.Contains(out, "-P must be") {
			t.Errorf("dsyncgroups -P %s was taken:\n%s", p, out)
		}
	}
	// -n, added to the remote number, is checked as a long too, within -10^9..10^9
	for _, n := range []string{"1000000001", "-1000000001", "4294967296", "5x"} {
		if out, err := s.TryRun("dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-a", "-NE", "-n", n); err == nil ||
			!strings.Contains(out, "-n must be") {
			t.Errorf("dsyncgroups -n %s was taken:\n%s", n, out)
		}
	}
}

// deepRevField returns field f (NE, NX, ...) of the group's record in the KP database db.
func deepRevField(t *testing.T, db, group, f string) string {
	t.Helper()
	live, _, _ := kpRecords(t, db, group)
	if len(live) != 1 {
		t.Fatalf("%s: %d live records for %s: %q", db, len(live), group, live)
	}
	for _, kv := range strings.Fields(live[0]) {
		if v, ok := strings.CutPrefix(kv, f+"="); ok {
			return v
		}
	}
	t.Fatalf("no %s in %q", f, live[0])
	return ""
}

// TestDeepRevDsyncgroupsAdditionBound (Sol R3, re-review of the number bound): a remote number
// just below 10^14 is taken, but -n added to it could make NE and NX above 10^14, a record the
// next run refuses to load as its own. Such a result is now refused as a remote number that
// high would be: the group keeps its numbers, and the next sync still updates it.
func TestDeepRevDsyncgroupsAdditionBound(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "deeprev.kp")
	deepRevSync(t, s, []string{"alpha 10 1 y"}, "-F", db, "-g", "-a", "-NE", "-XE")
	if ne, nx := deepRevField(t, db, "alpha", "NE"), deepRevField(t, db, "alpha", "NX"); ne != "0000000010" || nx != "0000000010" {
		t.Fatalf("setup: NE=%s NX=%s, want 0000000010", ne, nx)
	}
	out := deepRevRefused(t, s, []string{"alpha 99999999999999 1 y"}, "-f", db, "-a", "-NE", "-XE", "-n", "1000", "-v")
	for _, f := range []string{"NE", "NX"} {
		if v := deepRevField(t, db, "alpha", f); v != "0000000010" {
			t.Errorf("%s=%s after a remote number 10^14-1 and -n 1000, want it kept at 0000000010\n%s", f, v, out)
		}
		if !strings.Contains(out, "Article number out of range - skipping "+f+" : alpha") {
			t.Errorf("no \"out of range\" line for %s:\n%s", f, out)
		}
	}
	// the record still loads: the next sync updates it (a record it could not load would
	// be taken as a new group, -a)
	out = deepRevSync(t, s, []string{"alpha 20 1 y"}, "-f", db, "-a", "-NE", "-v")
	if ne := deepRevField(t, db, "alpha", "NE"); ne != "0000000020" || !strings.Contains(out, "Updating alpha") {
		t.Errorf("NE=%s after the next sync with 20, want 0000000020 by an update of the record\n%s", ne, out)
	}

	// a large negative -n is refused the same way, not written as a negative number
	// (Terra, check of round 2)
	out = deepRevRefused(t, s, []string{"alpha 30 1 y"}, "-f", db, "-a", "-NE", "-n", "-1000000000", "-v")
	if ne := deepRevField(t, db, "alpha", "NE"); ne != "0000000020" || !strings.Contains(out, "Article number out of range - skipping NE : alpha") {
		t.Errorf("NE=%s after -n -1000000000, want it kept at 0000000020 with an \"out of range\" line\n%s", ne, out)
	}

	// a refused update of a group whose NE is 0 leaves 0, not 1 (0 counts as 1 only for
	// the percentage); the low number changing in the same run (-NB) writes the record
	s.Run(t, "dkp", "-w", db, "beta", "NB=0000000001")
	s.Run(t, "dkp", "-w", db, "beta", "NE=0000000000")
	out = deepRevRefused(t, s, []string{"beta 99999999999999 7 y"}, "-f", db, "-a", "-NE", "-NB", "-n", "1000", "-v")
	if nb := deepRevField(t, db, "beta", "NB"); nb != "0000000007" {
		t.Fatalf("setup: beta NB=%s, want 0000000007 (the record must be written)\n%s", nb, out)
	}
	if ne := deepRevField(t, db, "beta", "NE"); ne != "0000000000" {
		t.Errorf("beta: NE=%s after a refused update, want 0000000000\n%s", ne, out)
	}
}

// setNumbers writes NB, NE and NX of group into the KP database db.
func setNumbers(t *testing.T, s *Site, db, group string, nb, ne, nx int) {
	t.Helper()
	for _, f := range []struct {
		name string
		n    int
	}{{"NB", nb}, {"NE", ne}, {"NX", nx}} {
		s.Run(t, "dkp", "-w", db, group, fmt.Sprintf("%s=%010d", f.name, f.n))
	}
}

// TestDsyncgroupsRangeOption (D-698): -NR sets the low number so that the group has as many
// article numbers as on the remote. It did nothing without -NB, -NE or -NX. A group without
// articles, and the high number, stay as they are.
func TestDsyncgroupsRangeOption(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	setNumbers(t, s, db, "e2e.range", 1, 1000, 7)
	setNumbers(t, s, db, "e2e.expired", 1001, 1000, 7)
	list := []string{"e2e.range 500 401 y", "e2e.expired 500 401 y", "e2e.new 500 401 y"}
	out := deepRevSync(t, s, list, "-f", db, "-g", "-NR", "-v")
	for group, want := range map[string][2]string{
		"e2e.range":   {"0000000901", "0000001000"},
		"e2e.expired": {"0000001001", "0000001000"},
		"e2e.new":     {"0000000001", "0000000000"},
	} {
		if nb, ne := deepRevField(t, db, group, "NB"), deepRevField(t, db, group, "NE"); nb != want[0] || ne != want[1] {
			t.Errorf("%s: NB=%s NE=%s after -NR, want %s %s\n%s", group, nb, ne, want[0], want[1], out)
		}
	}
}

// TestDsyncgroupsOneArticle (D-698): the number that is stored is the remote's plus -n. A
// difference of 0 was raised to 1, so a new group with one article got 2, and a group that
// had the sum already went one up in each second run. Only -P still raises its step to 1.
func TestDsyncgroupsOneArticle(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	check := func(want, out string) {
		t.Helper()
		if ne, nx := deepRevField(t, db, "alpha", "NE"), deepRevField(t, db, "alpha", "NX"); ne != want || nx != want {
			t.Errorf("NE=%s NX=%s, want %s\n%s", ne, nx, want, out)
		}
	}
	check("0000000001", deepRevSync(t, s, []string{"alpha 1 1 y"}, "-F", db, "-g", "-NE", "-X"))
	check("0000000002", deepRevSync(t, s, []string{"alpha 9 1 y"}, "-f", db, "-NE", "-X", "-P", "10"))
	check("0000000012", deepRevSync(t, s, []string{"alpha 9 1 y"}, "-f", db, "-NE", "-X", "-n", "3"))
	check("0000000012", deepRevSync(t, s, []string{"alpha 9 1 y"}, "-f", db, "-NE", "-X", "-n", "3"))
}

// TestDsyncgroupsLiveGroup (D-698): dsyncgroups reads the local groups before it asks the
// remote, and wrote NE and NX back from that. While the remote sends its list, articles come
// in (NE and NX go from 100 to 105) and a group is removed. -NX and -XX must not lower the
// numbers, with a remote number below or above the 100, and still raise them to a number above
// the 105; the removed group must not come back.
func TestDsyncgroupsLiveGroup(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	groups := []string{"e2e.same", "e2e.between", "e2e.higher"}
	for _, g := range append([]string{"e2e.gone"}, groups...) {
		setNumbers(t, s, db, g, 1, 100, 100)
	}
	port := dsyncPeer{
		Active: []string{"e2e.gone 103 50 y", "e2e.same 100 50 y", "e2e.between 103 50 y", "e2e.higher 110 50 y"},
		BeforeDot: func() {
			cmds := [][]string{{"-x", db, "e2e.gone"}}
			for _, g := range groups {
				cmds = append(cmds, []string{"-w", db, g, "NE=0000000105"}, []string{"-w", db, g, "NX=0000000105"})
			}
			for _, c := range cmds {
				if out, err := s.TryRun("dkp", c...); err != nil {
					t.Errorf("dkp %v: %v\n%s", c, err, out)
				}
			}
		},
	}.listen(t)
	out := s.Run(t, "dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-NBX", "-XX", "-v")
	for i, want := range []string{"0000000105", "0000000105", "0000000110"} {
		g := groups[i]
		if nb := deepRevField(t, db, g, "NB"); nb != "0000000050" {
			t.Errorf("%s: NB=%s, want 0000000050", g, nb)
		}
		if ne, nx := deepRevField(t, db, g, "NE"), deepRevField(t, db, g, "NX"); ne != want || nx != want {
			t.Errorf("%s: NE=%s NX=%s, want %s", g, ne, nx, want)
		}
	}
	if live, _, _ := kpRecords(t, db, "e2e.gone"); len(live) != 0 {
		t.Errorf("the removed group is back: %q", live)
	}
	if !strings.Contains(out, "Updating e2e.gone: removed meanwhile, not updated\n") || t.Failed() {
		t.Errorf("output of dsyncgroups:\n%s", out)
	}
}

// TestDsyncgroupsLiveRange: -NR uses the range that is current when the
// record is locked. Never undo expiry, even when the group has emptied.
func TestDsyncgroupsLiveRange(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	for _, group := range []string{"e2e.arrived", "e2e.expired", "e2e.advanced", "e2e.same"} {
		setNumbers(t, s, db, group, 1, 1000, 7)
	}
	port := dsyncPeer{
		Active: []string{"e2e.arrived 500 401 y", "e2e.expired 500 401 y",
			"e2e.advanced 500 401 y", "e2e.same 1000 1 y"},
		BeforeDot: func() {
			for group, field := range map[string]string{
				"e2e.arrived":  "NE=0000001005",
				"e2e.expired":  "NB=0000001001",
				"e2e.advanced": "NB=0000000951",
				"e2e.same":     "NE=0000001005",
			} {
				if out, err := s.TryRun("dkp", "-w", db, group, field); err != nil {
					t.Errorf("dkp %s: %v\n%s", group, err, out)
				}
			}
		},
	}.listen(t)
	out := s.Run(t, "dsyncgroups", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-f", db, "-NR", "-v")
	for group, want := range map[string][2]string{
		"e2e.arrived":  {"0000000906", "0000001005"},
		"e2e.expired":  {"0000001001", "0000001000"},
		"e2e.advanced": {"0000000951", "0000001000"},
		"e2e.same":     {"0000000006", "0000001005"},
	} {
		nb, ne := deepRevField(t, db, group, "NB"), deepRevField(t, db, group, "NE")
		if nb != want[0] || ne != want[1] {
			t.Errorf("%s: NB=%s NE=%s after -NR, want %s %s\n%s", group, nb, ne, want[0], want[1], out)
		}
	}
}

// A downward adjustment must also be refused in the preview.
func TestDsyncgroupsUpwardPreview(t *testing.T) {
	s := NewSite(t, SiteOptions{NoStart: true})
	db := filepath.Join(s.Dir, "dactive.kp")
	setNumbers(t, s, db, "e2e.up", 1, 100, 100)
	args := []string{"-f", db, "-NX", "-XX", "-n", "-10", "-v"}
	for _, opts := range [][]string{append(args, "-z"), args} {
		out := deepRevSync(t, s, []string{"e2e.up 105 1 y"}, opts...)
		if strings.Contains(out, "NE=0000000095") || strings.Contains(out, "NX=0000000095") {
			t.Errorf("%v: announced a decrease\n%s", opts, out)
		}
		for _, field := range []string{"NE", "NX"} {
			if got := deepRevField(t, db, "e2e.up", field); got != "0000000100" {
				t.Errorf("%v: %s=%s, want 100", opts, field, got)
			}
		}
	}
}
