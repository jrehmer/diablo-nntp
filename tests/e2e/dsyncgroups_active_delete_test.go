package e2e

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A rejected ACTIVE row makes absence from the list insufficient evidence for -D.
// Valid creates and number updates must still take effect in that run.
func TestDsyncgroupsMalformedActivePreservesGroups(t *testing.T) {
	for _, source := range []string{"file", "socket"} {
		for _, tc := range []struct {
			name, group, line string
			description       bool
		}{
			{"missing_numbers", "e2e.bad", "e2e.bad", false},
			{"missing_begin", "e2e.bad", "e2e.bad 10", false},
			{"missing_status", "e2e.bad", "e2e.bad 10 1", false},
			{"extra_field", "e2e.bad", "e2e.bad 10 1 y extra", false},
			{"negative_end", "e2e.bad", "e2e.bad -1 1 y", false},
			{"negative_begin", "e2e.bad", "e2e.bad 10 -1 y", false},
			{"negative_with_description", "e2e.bad", "e2e.bad -1 1 y", true},
			{"invalid_name", "e2e.bad.", "e2e.bad. 10 1 y", false},
			{"end_text", "e2e.bad", "e2e.bad text 1 y", false},
			{"begin_suffix", "e2e.bad", "e2e.bad 10 1x y", false},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.keep", "e2e.gone"}, NoStart: true})
				db := filepath.Join(s.Dir, "dactive.kp")
				// Older versions could create the trailing-dot name used here.
				for _, field := range []string{"NB=0000000100", "NE=0000000200", "S=y"} {
					s.Run(t, "dkp", "-w", db, tc.group, field)
				}
				before := kpFields(t, s, tc.group)
				if before == nil || before["NE"] != "0000000200" {
					t.Fatalf("setup: %s fields = %v", tc.group, before)
				}
				lines := []string{"e2e.keep 20 1 y", tc.line, "e2e.new 5 1 y"}
				args := []string{"-a", "-D", "-NE"}
				if source == "file" {
					s.WriteFile(t, "active.txt", strings.Join(lines, "\n")+"\n.\n")
					args = append(args, "-G", filepath.Join(s.Dir, "active.txt"))
				} else {
					var descriptions []string
					if tc.description {
						descriptions = []string{tc.group + "\tA description."}
					}
					port := dsyncPeer{Active: lines, Newsgroups: descriptions}.listen(t)
					args = append(args, "-h", "127.0.0.1", "-p", strconv.Itoa(port))
				}
				out := s.Run(t, "dsyncgroups", args...)
				if (tc.name == "missing_status" || tc.name == "extra_field" || tc.name == "end_text" || tc.name == "begin_suffix") &&
					!strings.Contains(out, "Malformed active line - skipping : "+tc.group) {
					t.Errorf("missing group name in diagnostic:\n%s", out)
				}
				if !strings.Contains(out, "1 list lines were skipped: not deleting groups (-D)") {
					t.Errorf("missing incomplete-list warning:\n%s", out)
				}
				for _, group := range []string{tc.group, "e2e.gone", "e2e.keep", "e2e.new"} {
					if kpFields(t, s, group) == nil {
						t.Errorf("%s absent after malformed ACTIVE list:\n%s", group, out)
					}
				}
				if after := kpFields(t, s, tc.group); after != nil && (after["NB"] != before["NB"] || after["NE"] != before["NE"]) {
					t.Errorf("rejected row changed %s: before %v, after %v", tc.group, before, after)
				}
				if ne := deepRevNE(t, db, "e2e.keep"); ne != "0000000020" {
					t.Errorf("valid update: NE=%s, want 0000000020\n%s", ne, out)
				}
			})
		}
	}
}

// Whitespace and intentional wildcard exclusions do not make a complete list incomplete.
// A genuinely absent matching group must still be deleted with -D.
func TestDsyncgroupsCompleteActiveDeletesAbsentGroups(t *testing.T) {
	for _, source := range []string{"file", "socket"} {
		for _, tc := range []struct {
			name, sep string
			extras    []string
			wild      bool
		}{
			{"spaces", " ", nil, false},
			{"tabs", "\t", nil, false},
			{"blank_lines", " ", []string{"", " \t "}, false},
			{"excluded_malformed", " ", []string{"other.bad", "other.bad. -1 1 y"}, true},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.keep", "e2e.gone", "other.keep"}, NoStart: true})
				db := filepath.Join(s.Dir, "dactive.kp")
				lines := append([]string{strings.Join([]string{"e2e.keep", "20", "1", "y"}, tc.sep)}, tc.extras...)
				args := []string{"-a", "-D", "-NE"}
				if tc.wild {
					args = append(args, "-w", "e2e.*")
				}
				if source == "file" {
					s.WriteFile(t, "active.txt", strings.Join(lines, "\n")+"\n.\n")
					args = append(args, "-G", filepath.Join(s.Dir, "active.txt"))
				} else {
					port := dsyncPeer{Active: lines}.listen(t)
					args = append(args, "-h", "127.0.0.1", "-p", strconv.Itoa(port))
				}
				out := s.Run(t, "dsyncgroups", args...)
				if strings.Contains(out, "not deleting groups") {
					t.Errorf("complete list disabled deletion:\n%s", out)
				}
				if kpFields(t, s, "e2e.keep") == nil {
					t.Fatalf("listed group deleted:\n%s", out)
				}
				if kpFields(t, s, "e2e.gone") != nil {
					t.Errorf("absent matching group retained:\n%s", out)
				}
				if tc.wild && kpFields(t, s, "other.keep") == nil {
					t.Errorf("wildcard-excluded local group deleted:\n%s", out)
				}
				if ne := deepRevNE(t, db, "e2e.keep"); ne != "0000000020" {
					t.Errorf("NE=%s, want 0000000020\n%s", ne, out)
				}
			})
		}
	}
}

// Oversized numeric rows retain the existing per-group protection: they do not
// turn off deletion for unrelated groups absent from an otherwise complete list.
func TestDsyncgroupsOversizedActiveKeepsNumberGuard(t *testing.T) {
	for _, source := range []string{"file", "socket"} {
		t.Run(source, func(t *testing.T) {
			s := NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Groups: []string{"e2e.big", "e2e.gone"}, NoStart: true})
			before := kpFields(t, s, "e2e.big")
			if before == nil {
				t.Fatal("setup: e2e.big missing")
			}
			const line = "e2e.big 99999999999999999999 1 y"
			args := []string{"-a", "-D", "-NE"}
			if source == "file" {
				s.WriteFile(t, "active.txt", line+"\n.\n")
				args = append(args, "-G", filepath.Join(s.Dir, "active.txt"))
			} else {
				port := dsyncPeer{Active: []string{line}}.listen(t)
				args = append(args, "-h", "127.0.0.1", "-p", strconv.Itoa(port))
			}
			out := s.Run(t, "dsyncgroups", args...)
			if !strings.Contains(out, "Article number out of range - skipping : e2e.big") || strings.Contains(out, "not deleting groups") {
				t.Errorf("oversized-number guard changed:\n%s", out)
			}
			after := kpFields(t, s, "e2e.big")
			if after == nil || after["NB"] != before["NB"] || after["NE"] != before["NE"] {
				t.Errorf("oversized row changed the known group: before %v, after %v\n%s", before, after, out)
			}
			if kpFields(t, s, "e2e.gone") != nil {
				t.Errorf("complete list did not delete absent group:\n%s", out)
			}
		})
	}
}
