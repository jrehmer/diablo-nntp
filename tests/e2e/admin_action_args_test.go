package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// KPDBReOpen may sort on open. Ignore the header and the eight sort-offset
// bytes after each record's status. Keep status, key, values and record order.
func conversionActiveRecords(t *testing.T, db string) []byte {
	t.Helper()
	data, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	_, records, ok := bytes.Cut(data, []byte("\n"))
	if !ok || len(records) == 0 {
		t.Fatal("missing active records")
	}
	for line := range bytes.SplitSeq(records, []byte("\n")) {
		if len(line) >= 15 { // KEY_OFF in lib/kpdb.c
			clear(line[1:9])
		}
	}
	return records
}

// TestDoverctlConversionActionOrder checks both action orders with the configuration
// naming either the old or new layout. The overview must remain readable after conversion.
// A dry run must preserve the overview files and active records and must not advise switching.
func TestDoverctlConversionActionOrder(t *testing.T) {
	for _, src := range []string{"crc", `md5-32/32`} {
		for _, configured := range []string{"old", "new"} {
			for _, order := range []string{"convert_first", "clean_first"} {
				t.Run(src+"/"+configured+"/"+order, func(t *testing.T) {
					const group = "e2e.test"
					const dst = "hierarchy"
					s, db, home, before := convertCheckSite(t, group, src, false)
					if configured == "new" {
						s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"\nreadergrouphash "+dst+"\n")
					}
					args := []string{"convert", src, dst, "clean"}
					if order == "clean_first" {
						args = []string{"clean", "convert", src, dst}
					}
					snap := filesWithBytes(t, home)
					dbBefore := conversionActiveRecords(t, db)
					// Exercise the reopen sort without waiting for a slow run.
					later := time.Now().Add(5 * time.Second)
					if err := os.Chtimes(db, later, later); err != nil {
						t.Fatal(err)
					}
					out, err := s.TryRun("doverctl", append([]string{"-n", "-v"}, args...)...)
					if err != nil {
						t.Fatalf("dry run %v: %v\n%s", args, err, out)
					}
					if strings.Contains(out, "Don't forget to set the new hash method") {
						t.Errorf("dry run advises changing the configuration:\n%s", out)
					}
					if !reflect.DeepEqual(filesWithBytes(t, home), snap) {
						t.Fatal("dry run changed overview files")
					}
					if !bytes.Equal(conversionActiveRecords(t, db), dbBefore) {
						t.Fatal("dry run changed active records")
					}
					out, err = s.TryRun("doverctl", append([]string{"-v"}, args...)...)
					if err != nil {
						t.Fatalf("%v: %v\n%s", args, err, out)
					}
					if !strings.Contains(out, "Converting from ") || !strings.Contains(out, "Converted "+group+"\n") ||
						!strings.Contains(out, "Scanning group directories") {
						t.Errorf("both actions must run:\n%s", out)
					}
					if !strings.Contains(out, "Don't forget to set the new hash method") {
						t.Errorf("real conversion lost the configuration reminder:\n%s", out)
					}
					s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"\nreadergrouphash "+dst+"\n")
					restartReader(t, s)
					if got := readOver(t, s, group, 6); !reflect.DeepEqual(got, before) {
						t.Errorf("conversion changed overview: before %q, after %q", before, got)
					}
				})
			}
		}
	}
}

// TestDoverctlUnknownActionPreservesOverview checks that stray words cannot cause a
// partial clean or conversion, even with readergrouphash already set to the new layout.
func TestDoverctlUnknownActionPreservesOverview(t *testing.T) {
	for _, args := range [][]string{
		{"clean", "bogus"},
		{"bogus", "clean"},
		{"convert", "crc", "hierarchy", "clean", "bogus"},
		{"clean", "convert", "crc", "hierarchy", "bogus"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			s, db, home, before := convertCheckSite(t, "e2e.test", "crc", false)
			s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"\nreadergrouphash hierarchy\n")
			snap := filesWithBytes(t, home)
			dbBefore, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.TryRun("doverctl", args...)
			if err == nil || !strings.Contains(out, "Unknown action: bogus") {
				t.Errorf("%v: %v, want argument refusal:\n%s", args, err, out)
			}
			if !reflect.DeepEqual(filesWithBytes(t, home), snap) {
				t.Fatal("unknown action changed overview files")
			}
			if got, err := os.ReadFile(db); err != nil || !bytes.Equal(got, dbBefore) {
				t.Fatalf("unknown action changed active file: %v", err)
			}
			s.WriteFile(t, "diablo.config", s.ReadFile(t, "diablo.config")+"\nreadergrouphash crc\n")
			restartReader(t, s)
			if got := readOver(t, s, "e2e.test", 6); !reflect.DeepEqual(got, before) {
				t.Errorf("refused command changed overview: before %q, after %q", before, got)
			}
		})
	}
}

// TestDcancelUnexpireRejectsSpool exercises both orders with and without -n, on live
// and history-cancelled entries, in plain and compressed spool files. The stopped test
// feeder cannot change the history or spool while their complete bytes are compared.
func TestDcancelUnexpireRejectsSpool(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("compressed_%t/cancelled_%t", compressed, cancelled), func(t *testing.T) {
				opts := SiteOptions{}
				if compressed {
					opts.SpoolCtl = compressedSpoolCtl
				}
				s := NewSite(t, opts)
				ids := s.Inject(t, "e2e.test", 2)
				s.shutdown(t)
				select {
				case <-s.Proc.Done():
				default:
					t.Fatal("test feeder did not stop before the snapshots")
				}
				if cancelled {
					dcancelRun(t, s, ids[0]+"\n", "-h")
				}
				hist := filepath.Join(s.Dir, "dhistory")
				histBefore, err := os.ReadFile(hist)
				if err != nil {
					t.Fatal(err)
				}
				spoolDir := filepath.Join(s.Dir, "spool")
				spoolBefore := filesWithBytes(t, spoolDir)
				for _, mode := range []string{"-a", "-s"} {
					for _, reverse := range []bool{false, true} {
						for _, dry := range []bool{false, true} {
							args := []string{mode, "-u"}
							if reverse {
								args = []string{"-u", mode}
							}
							if dry {
								args = append(args, "-n")
							}
							out, code := dcancelStatus(t, s, ids[0]+"\n", args...)
							if code != 1 || !strings.Contains(out, "-u cannot be combined") {
								t.Errorf("%v: exit %d, want refusal:\n%s", args, code, out)
							}
							if got, err := os.ReadFile(hist); err != nil || !bytes.Equal(got, histBefore) {
								t.Fatalf("%v changed history: %v", args, err)
							}
							if !reflect.DeepEqual(filesWithBytes(t, spoolDir), spoolBefore) {
								t.Fatalf("%v changed spool files", args)
							}
						}
					}
				}
				// Valid history-only unexpiry still works in either option order.
				for _, args := range [][]string{{"-h", "-u"}, {"-u", "-h"}} {
					dcancelRun(t, s, ids[0]+"\n", "-h")
					if exp, found := histExp(t, s, hist, ids[0]); !found || exp&expfExpired == 0 {
						t.Fatalf("history-only cancel did not mark %s expired", ids[0])
					}
					dcancelRun(t, s, ids[0]+"\n", args...)
					if exp, found := histExp(t, s, hist, ids[0]); !found || exp&expfExpired != 0 {
						t.Errorf("%v did not clear history cancellation", args)
					}
					if !reflect.DeepEqual(filesWithBytes(t, spoolDir), spoolBefore) {
						t.Fatalf("%v changed spool files", args)
					}
					for _, id := range ids {
						out := s.Run(t, "dreadart", id)
						if !strings.Contains(out, "Message-ID: "+id) {
							t.Errorf("dreadart %s did not return the article:\n%s", id, out)
						}
					}
				}
			})
		}
	}
}

// TestDcancelUnexpireRejectsReader supplies an actual group:number entry and checks
// both reader-index bytes and readable overview, including the otherwise harmless -n case.
func TestDcancelUnexpireRejectsReader(t *testing.T) {
	s, db, home, before := convertCheckSite(t, "e2e.test", "crc", false)
	snap := filesWithBytes(t, home)
	dbBefore, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-r", "-u"}, {"-u", "-r"}, {"-r", "-u", "-n"}, {"-u", "-r", "-n"}} {
		out, code := dcancelStatus(t, s, "e2e.test:1\n", args...)
		if code != 1 || !strings.Contains(out, "-u cannot be combined") {
			t.Errorf("%v: exit %d, want refusal:\n%s", args, code, out)
		}
		if !reflect.DeepEqual(filesWithBytes(t, home), snap) {
			t.Fatal("invalid unexpiry changed overview files")
		}
		if got, err := os.ReadFile(db); err != nil || !bytes.Equal(got, dbBefore) {
			t.Fatalf("invalid unexpiry changed active file: %v", err)
		}
	}
	restartReader(t, s)
	if got := readOver(t, s, "e2e.test", 6); !reflect.DeepEqual(got, before) {
		t.Errorf("refused reader unexpiry changed overview: before %q, after %q", before, got)
	}
}
