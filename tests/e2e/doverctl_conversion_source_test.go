package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestDoverctlConversionMissingSource checks ordinary mistakes in the source
// method. No verbosity option is needed to report the unconverted group. With
// clean in the same command, refusal must preserve every overview/data byte.
func TestDoverctlConversionMissingSource(t *testing.T) {
	for _, src := range []string{"md5-64/32", "md5-32/256", "hierarchy"} {
		for _, clean := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/clean_%t", src, clean), func(t *testing.T) {
				const group = "e2e.test"
				s, db, home, before := convertCheckSite(t, group, "md5-32/32", false)
				files := filesWithBytes(t, home)
				active, err := os.ReadFile(db)
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"convert", src, "crc"}
				if clean {
					args = append(args, "clean")
				}
				out, err := s.TryRun("doverctl", args...)
				t.Logf("doverctl %v: %v\n%s", args, err, out)
				if err == nil || !strings.Contains(out, "Cannot convert "+group+": source over file ") ||
					!strings.Contains(out, "not found and no destination over file naming the group") {
					t.Errorf("want failure and missing-source diagnostic without -v:\n%s", out)
				}
				if clean && (!strings.Contains(out, "Clean skipped:") || strings.Contains(out, "Scanning group directories")) {
					t.Errorf("clean must be skipped after an incomplete conversion:\n%s", out)
				}
				if !reflect.DeepEqual(filesWithBytes(t, home), files) {
					t.Fatal("wrong source method changed overview/data files")
				}
				if got, err := os.ReadFile(db); err != nil || !bytes.Equal(got, active) {
					t.Fatalf("wrong source method changed the active file: %v", err)
				}
				restartReader(t, s)
				if got := readOver(t, s, group, 6); !reflect.DeepEqual(got, before) {
					t.Errorf("wrong source method changed readable overview: before %q, after %q", before, got)
				}
			})
		}
	}
}

// TestDoverctlConversionRepeatDestination checks that an owned destination index
// from a completed conversion allows the same command to run again with clean.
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
			if out, err := s.TryRun("doverctl", args...); err != nil {
				t.Fatalf("repeat completed conversion: %v\n%s", err, out)
			}
			if !reflect.DeepEqual(filesWithBytes(t, home), files) {
				t.Fatal("repeat conversion changed destination files")
			}
			s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"\nreadergrouphash "+dst+"\n")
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
