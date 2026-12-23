package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDoverctlConversionMissingSource checks ordinary mistakes in the source
// method. No verbosity option is needed to report the unconverted group. With
// clean in the same command, refusal must preserve every overview/data byte.
func TestDoverctlConversionMissingSource(t *testing.T) {
	t.Run("new_destination", conversionNewDestination)
	t.Run("quiet_group", conversionQuietGroup)
	for _, src := range []string{"md5-64/32", "md5-32/256", "hierarchy"} {
		for _, clean := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/clean_%t", src, clean), func(t *testing.T) {
				const group = "e2e.test"
				s, db, home, before := convertCheckSite(t, group, "md5-32/32", false)
				files := filesWithBytes(t, home)
				active := conversionActiveRecords(t, db)
				// Exercise the sort on reopen without waiting for a slow run.
				later := time.Now().Add(5 * time.Second)
				if err := os.Chtimes(db, later, later); err != nil {
					t.Fatal(err)
				}
				args := []string{"convert", src, "crc"}
				if clean {
					args = append(args, "clean")
				}
				out, err := s.TryRun("doverctl", args...)
				t.Logf("doverctl %v: %v\n%s", args, err, out)
				if !conversionExitOne(err) || !strings.Contains(out, "Skipping "+group+": source over file ") ||
					!strings.Contains(out, "not found and no destination over file naming the group") ||
					!strings.Contains(out, "Conversion failed: no selected nonempty group") {
					t.Errorf("want failure and missing-source diagnostic without -v:\n%s", out)
				}
				if clean && (!strings.Contains(out, "Clean skipped:") || strings.Contains(out, "Scanning group directories")) {
					t.Errorf("clean must be skipped after an incomplete conversion:\n%s", out)
				}
				if !reflect.DeepEqual(filesWithBytes(t, home), files) {
					t.Fatal("wrong source method changed overview/data files")
				}
				if !bytes.Equal(conversionActiveRecords(t, db), active) {
					t.Fatal("wrong source method changed active records")
				}
				restartReader(t, s)
				if got := readOver(t, s, group, 6); !reflect.DeepEqual(got, before) {
					t.Errorf("wrong source method changed readable overview: before %q, after %q", before, got)
				}
			})
		}
	}
}

func conversionExitOne(err error) bool {
	ee, ok := err.(*exec.ExitError)
	return ok && ee.ExitCode() == 1
}

// A reader started with the new method can make a second, genuine over
// file. Its header cannot tell us that the old overview was moved.
func conversionNewDestination(t *testing.T) {
	const group = "e2e.test"
	st := fakeserver.NewStore()
	st.AddGroup(group, "two overview layouts")
	s := NewReaderSite(t, ReaderOptions{
		Spool:  fakeserver.New(t, fakeserver.Options{Store: st}),
		Groups: []string{group},
		Config: map[string]string{"readergrouphash": "md5-32/32"},
		Files:  map[string]string{"dexpire.ctl": "e2e.*:x30:e4\n"},
	})
	home := strings.TrimSpace(s.Run(t, "dpath", "group"))
	for i := 1; i <= 6; i++ {
		feedReader(t, s, st, group, newArticle(msgID(t), group, "old layout", "body"))
	}
	if got := readOver(t, s, group, 6); len(got) != 6 {
		t.Fatalf("old layout: want six lines, got %q", got)
	}
	s.Proc.Stop()
	old := cleanDirsOver(t, s, group)
	setReaderHash(t, s, "crc")
	restartReader(t, s)
	feedReader(t, s, st, group, newArticle(msgID(t), group, "new layout", "body"))
	s.Proc.Stop()
	dst := cleanDirsOver(t, s, group)
	before := filesWithBytes(t, home)
	for _, file := range []string{old, cleanDirsMD5Data(t, old, 0), cleanDirsMD5Data(t, old, 4), dst} {
		if len(before[file]) == 0 {
			t.Fatalf("setup: missing or empty %s", file)
		}
	}
	for _, dry := range []bool{true, false} {
		args := []string{"convert", "md5-64/32", "crc", "clean"}
		if dry {
			args = append([]string{"-n"}, args...)
		}
		out, err := s.TryRun("doverctl", args...)
		if !conversionExitOne(err) || !strings.Contains(out, "destination over file "+dst+" names the group") ||
			!strings.Contains(out, "Clean skipped: a nonempty group") || strings.Contains(out, "removing") {
			t.Errorf("doverctl %v: want exit 1 and no clean, got %v\n%s", args, err, out)
		}
		if !reflect.DeepEqual(filesWithBytes(t, home), before) {
			t.Fatalf("doverctl %v changed files in the two layouts", args)
		}
	}
}

// dsyncgroups can assign a number range before the reader has ever
// needed an over file. A second group with real files still converts.
func conversionQuietGroup(t *testing.T) {
	for _, clean := range []bool{false, true} {
		t.Run(fmt.Sprintf("clean_%t", clean), func(t *testing.T) {
			const group = "e2e.test"
			s, db, home, before := convertCheckSite(t, group, "crc", false)
			s.WriteFile(t, "active.txt", "e2e.idle 50000 40000 y\n.\n")
			s.Run(t, "dsyncgroups", "-G", filepath.Join(s.Dir, "active.txt"), "-f", db, "-g", "-N")
			if f := kpFields(t, s, "e2e.idle"); f["NB"] != "0000040000" || f["NE"] != "0000050000" {
				t.Fatalf("setup: unexpected idle range %v", f)
			}
			files := filesWithBytes(t, home)
			args := []string{"convert", "crc", "hierarchy"}
			if clean {
				args = append(args, "clean")
			}
			for _, dry := range []bool{true, false} {
				a := args
				if dry {
					a = append([]string{"-n"}, args...)
				}
				out, err := s.TryRun("doverctl", a...)
				if (clean && !conversionExitOne(err)) || (!clean && err != nil) ||
					strings.Contains(out, "Clean skipped:") != clean ||
					!strings.Contains(out, "Skipping e2e.idle: source over file ") ||
					!strings.Contains(out, "Skipped 1 nonempty group") || strings.Contains(out, "Conversion failed:") {
					t.Errorf("doverctl %v: %v\n%s", a, err, out)
				}
				if dry && (strings.Contains(out, "Don't forget to set") || !reflect.DeepEqual(filesWithBytes(t, home), files)) {
					t.Fatalf("dry run changed files or advised switching methods:\n%s", out)
				}
			}
			if out, err := s.TryRun("doverctl", "convert", "crc", "hierarchy"); err != nil ||
				!strings.Contains(out, "Skipped 2 nonempty group") {
				t.Errorf("repeat with one destination and one quiet group: %v\n%s", err, out)
			}
			setReaderHash(t, s, "hierarchy")
			restartReader(t, s)
			if got := readOver(t, s, group, 6); !reflect.DeepEqual(got, before) {
				t.Errorf("converted overview: before %q, after %q", before, got)
			}
		})
	}
}

// TestDoverctlConversionRepeatDestination checks a completed conversion.
// A rerun can succeed on its own but cannot authorize a combined clean.
func TestDoverctlConversionRepeatDestination(t *testing.T) {
	for _, dst := range []string{"crc", "hierarchy"} {
		t.Run(dst, func(t *testing.T) {
			const group = "e2e.test"
			s, _, home, before := convertCheckSite(t, group, "md5-32/32", false)
			args := []string{"convert", "md5-32/32", dst, "clean"}
			if out, err := s.TryRun("doverctl", args...); err != nil {
				t.Fatalf("correct conversion: %v\n%s", err, out)
			}
			files := filesWithBytes(t, home)
			if len(files) == 0 {
				t.Fatal("correct conversion left no overview/data files")
			}
			if out, err := s.TryRun("doverctl", args[:3]...); err != nil || !strings.Contains(out, "names the group") {
				t.Fatalf("repeat completed conversion: %v\n%s", err, out)
			}
			if out, err := s.TryRun("doverctl", args...); !conversionExitOne(err) ||
				!strings.Contains(out, "Clean skipped: a nonempty group") {
				t.Fatalf("repeat with clean: want skipped clean and exit 1, got %v\n%s", err, out)
			}
			if !reflect.DeepEqual(filesWithBytes(t, home), files) {
				t.Fatal("repeat conversion changed destination files")
			}
			setReaderHash(t, s, dst)
			if out, err := s.TryRun("doverctl", "-v", "clean"); err != nil || !strings.Contains(out, "Scanning group directories") {
				t.Fatalf("separate clean: %v\n%s", err, out)
			}
			restartReader(t, s)
			if got := readOver(t, s, group, 6); !reflect.DeepEqual(got, before) {
				t.Errorf("conversion changed readable overview: before %q, after %q", before, got)
			}
		})
	}
}

// TestDoverctlConversionEmptyWithoutIndex allows both new empty-group ranges
// without requiring an overview file that has never been created.
func TestDoverctlConversionEmptyWithoutIndex(t *testing.T) {
	for _, begin := range []int{0, 1} {
		t.Run(fmt.Sprintf("NB_%d_NE_0", begin), func(t *testing.T) {
			const group = "e2e.empty"
			st := fakeserver.NewStore()
			st.AddGroup(group, "empty conversion control")
			s := NewReaderSite(t, ReaderOptions{
				Spool:  fakeserver.New(t, fakeserver.Options{Store: st}),
				Groups: []string{group},
				Config: map[string]string{"readergrouphash": "md5-32/32"},
			})
			s.Proc.Stop()
			db := filepath.Join(s.Dir, "dactive.kp")
			for _, field := range []string{fmt.Sprintf("NB=%010d", begin), "NE=0000000000"} {
				if out := dkpRun(t, "", "-w", db, group, field); strings.Contains(out, "rror") {
					t.Fatalf("set empty group range: %s", out)
				}
			}
			home := strings.TrimSpace(s.Run(t, "dpath", "group"))
			if got := filesWithBytes(t, home); len(got) != 0 {
				t.Fatalf("empty group unexpectedly has overview/data files: %v", got)
			}
			if out, err := s.TryRun("doverctl", "convert", "md5-32/32", "crc", "clean"); err != nil {
				t.Fatalf("empty group conversion should succeed: %v\n%s", err, out)
			}
			if got := filesWithBytes(t, home); len(got) != 0 {
				t.Errorf("empty group conversion created files: %v", got)
			}
		})
	}
}
