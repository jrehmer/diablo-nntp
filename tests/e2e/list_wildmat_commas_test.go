package e2e

import (
	"slices"
	"strings"
	"testing"
)

// TestReaderListWildmatCommas: the argument of LIST ACTIVE, LIST NEWSGROUPS, LIST ACTIVE.TIMES
// and XGTITLE is a wildmat (RFC 3977 4.1, 4.2): patterns with commas between them, "!" before a
// pattern excludes the groups it matches, and the last pattern that matches a group decides.
// dreaderd took the comma and the "!" as characters of a group name, so "comp.*,misc.*" got 215
// and an empty list. Each group is listed once. 127.0.0.2 has listgroups: no wildmat shows it a
// group outside that groupdef.
func TestReaderListWildmatCommas(t *testing.T) {
	const access = `vserverdef DEFAULT
    hostname ` + PathHost + `
end
groupdef some
    group comp.*
    group !comp.os.*
end
readerdef all
    read yes
end
readerdef some
    read yes
    listgroups some
end
access 127.0.0.1 all
access 127.0.0.2 some
`
	all := []string{"comp.lang.c", "comp.lang.go", "comp.os.linux", "e2e.other", "e2e.test", "misc.test"}
	visible := []string{"comp.lang.c", "comp.lang.go"} // for 127.0.0.2
	_, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{Spool: spool, Access: access, Groups: all})
	full := s.dialFrom(t, "127.0.0.1")
	defer full.Close()
	some := s.dialFrom(t, "127.0.0.2")
	defer some.Close()

	for _, tc := range []struct {
		wildmat string
		want    []string
	}{
		// one pattern, as before
		{"*", all},
		{"comp.lang.c", []string{"comp.lang.c"}},
		{"comp.lang.?", []string{"comp.lang.c"}},
		{"COMP.LANG.C", nil},
		{"nosuch.group", nil},
		{"comp.lang.[c]", nil},
		{`comp.lang.\c`, nil},
		// more than one
		{"a,*", all},
		{"*,x", all},
		{"comp.lang.c,misc.test", []string{"comp.lang.c", "misc.test"}},
		{"comp.lang.c,comp.lang.c,comp.*", []string{"comp.lang.c", "comp.lang.go", "comp.os.linux"}},
		{"e2e.*,misc.*", []string{"e2e.other", "e2e.test", "misc.test"}},
		// "!", and the last pattern that matches decides
		{"comp.*,!comp.lang.go", []string{"comp.lang.c", "comp.os.linux"}},
		{"comp.*,!comp.lang.*,comp.lang.go", []string{"comp.lang.go", "comp.os.linux"}},
		{"!comp.*,*", all},
		{"*,!*", nil},
		{"!comp.*", nil},
		{"!comp.lang.c", nil},
		// empty patterns are left out, also a "!" without a pattern
		{"comp.lang.c,", []string{"comp.lang.c"}},
		{",comp.lang.c", []string{"comp.lang.c"}},
		{"comp.lang.c,,misc.test", []string{"comp.lang.c", "misc.test"}},
		{"misc.test,!", []string{"misc.test"}},
		{"!", nil},
		{",", nil},
		{",,,", nil},
		// bytes above 127 in a pattern
		{"comp.\u00e9*,misc.test", []string{"misc.test"}},
	} {
		for _, lc := range listCommands {
			full.ExpectCmd(lc.code, "%s %s", lc.cmd, tc.wildmat)
			got := listGroupNames(full.ReadDotLines())
			slices.Sort(got)
			want := slices.Sorted(slices.Values(tc.want))
			if !slices.Equal(got, want) {
				t.Errorf("%s %s: %q, want %q", lc.cmd, tc.wildmat, got, want)
			}

			some.ExpectCmd(lc.code, "%s %s", lc.cmd, tc.wildmat)
			got = listGroupNames(some.ReadDotLines())
			slices.Sort(got)
			want = slices.DeleteFunc(want, func(g string) bool { return !slices.Contains(visible, g) })
			if !slices.Equal(got, want) {
				t.Errorf("%s %s with listgroups: %q, want %q", lc.cmd, tc.wildmat, got, want)
			}
		}
	}

	// each command of one write has the patterns of its own argument
	full.MustSend("LIST ACTIVE comp.*,!comp.os.*\r\nLIST ACTIVE misc.test\r\nLIST ACTIVE ,\r\nLIST ACTIVE\r\nDATE\r\n")
	for _, want := range [][]string{visible, {"misc.test"}, nil, all} {
		if code, line, err := full.ReadStatus(); err != nil || code != 215 {
			t.Fatalf("LIST ACTIVE in one write: %q %v", line, err)
		}
		got := listGroupNames(full.ReadDotLines())
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("LIST ACTIVE in one write: %s, want %s", strings.Join(got, " "), strings.Join(want, " "))
		}
	}
	if code, line, err := full.ReadStatus(); err != nil || code != 111 {
		t.Errorf("DATE after the LIST commands: %q %v", line, err)
	}
}
