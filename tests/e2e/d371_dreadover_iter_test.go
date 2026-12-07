package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// d371Cases are two groups whose over file names are the same at iteration 0 with the
// readergrouphash of the case (crcCollideA/B: doverctl_crc_iter_test.go, md5CollidePopulated/
// Empty1: dexpireover_crc_iter_test.go), as TestDoverctlConvertIterCollision uses them.
var d371Cases = []struct {
	name, hash string
	a, b       string // a keeps iteration 0, b gets ITER 000001
}{
	{"crc", "crc", crcCollideA, crcCollideB},
	{"md5", "md5-32:2/256", md5CollidePopulated, md5CollideEmpty1},
}

// d371Site makes a reader site with readergrouphash hash and the groups a and b, and feeds one
// article ("Subject: d371 article of <group>") to a and then, with feedB, one to b. dreaderd finds
// a's over file at b's name of iteration 0 and gives b ITER 000001 and the files of iteration 1,
// as in TestDoverctlConvertIterCollision; without feedB, b has no ITER and no files. dreaderd is
// stopped. It returns the site, the group home and a's over file name (iteration 0, as
// `dgrpctl listgrouphashfile` gives it for a, which has no ITER).
func d371Site(t *testing.T, hash, a, b string, feedB bool) (s *Site, home, overA string) {
	t.Helper()
	st := fakeserver.NewStore()
	st.AddGroup(a, "d371 test group")
	st.AddGroup(b, "d371 test group")
	spool := fakeserver.New(t, fakeserver.Options{Store: st})
	s = NewReaderSite(t, ReaderOptions{Spool: spool, Groups: []string{a, b},
		Config: map[string]string{"readergrouphash": hash}})
	home = strings.TrimSpace(s.Run(t, "dpath", "group"))
	fed := []string{a}
	if feedB {
		fed = append(fed, b)
	}
	for _, g := range fed {
		feedReader(t, s, st, g, newArticle(msgID(t), g, "d371 article of "+g, "body"))
		readOver(t, s, g, 1)
	}
	s.Proc.Stop()

	db := filepath.Join(s.Dir, "dactive.kp")
	if got := activeIter(t, db, a); got != "" {
		t.Fatalf("test setup: ITER of %s is %q, want none", a, got)
	}
	wantIter := ""
	if feedB {
		wantIter = "000001"
	}
	if got := activeIter(t, db, b); got != wantIter {
		t.Fatalf("test setup: ITER of %s is %q, want %q", b, got, wantIter)
	}
	f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", a))
	if len(f) != 2 || f[1] != a {
		t.Fatalf("dgrpctl listgrouphashfile %s: %q", a, f)
	}
	overA = f[0]
	for i, g := range fed {
		if h := overGroup(t, filepath.Join(home, iterName(t, overA, i))); h != g {
			t.Fatalf("test setup: the over file of iteration %d (%s) names %q, want %s", i, iterName(t, overA, i), h, g)
		}
	}
	return s, home, overA
}

// d371Run runs the Diablo program name with the site's configuration and returns its standard
// output and standard error; the test fails if it does not exit (a signal, the hang guard).
func d371Run(t *testing.T, s *Site, name string, args ...string) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testkit.Deadline())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.Bin, name), args...)
	cmd.Dir = s.Dir
	cmd.Env = append(os.Environ(), s.Env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.Exited()) {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, o.String(), e.String())
	}
	return o.String(), e.String()
}

// TestD371DreadoverIter (D-371): dreadover built the names of a group's over and data files with
// iteration 0 and never read the group's ITER in dactive.kp. With crc or md5, the second of two
// groups whose name hash is the same has ITER 000001 and its files at the names of iteration 1;
// dreadover opened the files of iteration 0, the other group's, and printed them as this
// group's overview.
//
// Input: the colliding groups a and b of d371Cases (crc and md5-32:2/256), one article fed to a
// and then one to b by dreaderd (b gets ITER 000001); `dreadover -v b:1` and `dreadover -h b`.
// Expected: -v prints "GROUPINFO:b:1<TAB><over file of iteration 1>", the data file of
// iteration 1 and b's record ("Subject: d371 article of b"), nothing of a's, nothing on standard
// error; -h prints "head gname: b". **Fails** on main 0d6df3de: the files of iteration 0 and
// a's record, "head gname: a".
func TestD371DreadoverIter(t *testing.T) {
	for _, tc := range d371Cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, overA := d371Site(t, tc.hash, tc.a, tc.b, true)
			overB := iterName(t, overA, 1)

			out, errOut := d371Run(t, s, "dreadover", "-v", tc.b+":1")
			if want := "GROUPINFO:" + tc.b + ":1\t" + overB + "\t"; !strings.HasPrefix(out, want) {
				t.Errorf("dreadover -v %s:1 does not start with %q", tc.b, want)
			}
			if want := "\t" + iterDataName(overB) + "\tdataFilePos="; !strings.Contains(out, want) {
				t.Errorf("dreadover -v %s:1 does not read the data file of iteration 1 (no %q)", tc.b, want)
			}
			if !strings.Contains(out, "Subject: d371 article of "+tc.b+"\r\n") {
				t.Errorf("dreadover -v %s:1 does not print the record of %s", tc.b, tc.b)
			}
			if strings.Contains(out, "d371 article of "+tc.a) {
				t.Errorf("dreadover -v %s:1 prints the record of %s, the group of the files of iteration 0", tc.b, tc.a)
			}
			if errOut != "" {
				t.Errorf("dreadover -v %s:1 standard error: %q", tc.b, errOut)
			}
			if t.Failed() {
				t.Logf("dreadover -v %s:1:\n%s", tc.b, out)
			}

			out, errOut = d371Run(t, s, "dreadover", "-h", tc.b)
			if !strings.Contains(out, "\thead gname: "+tc.b+"\n") || errOut != "" {
				t.Errorf("dreadover -h %s: want \"head gname: %s\" and no error, got:\n%s%s", tc.b, tc.b, out, errOut)
			}
		})
	}
}

// TestD371DgrpctlListGroupHashFileIter (D-371): `dgrpctl listgrouphashfile` printed the over
// file name of iteration 0 for every group; for a group with ITER above 0 that is the name of
// another group's file.
//
// Input: as TestD371DreadoverIter (b has ITER 000001); `dgrpctl listgrouphashfile b`, then
// `dgrpctl listgrouphashfile 'e2e.*'` (the loop over the active file). Expected: "<over file of
// iteration 1> b", a file whose header names b; with the wildmat the same line for b and
// "<over file of iteration 0> a" for a (in either order). **Fails** on main 0d6df3de: the name of
// iteration 0 for b, a's file.
func TestD371DgrpctlListGroupHashFileIter(t *testing.T) {
	for _, tc := range d371Cases {
		t.Run(tc.name, func(t *testing.T) {
			s, home, overA := d371Site(t, tc.hash, tc.a, tc.b, true)
			overB := iterName(t, overA, 1)

			got := s.Run(t, "dgrpctl", "listgrouphashfile", tc.b)
			if want := overB + " " + tc.b + "\n"; got != want {
				t.Errorf("dgrpctl listgrouphashfile %s = %q, want %q", tc.b, got, want)
			} else if g := overGroup(t, filepath.Join(home, overB)); g != tc.b {
				t.Errorf("the file %s names %q, want %s", overB, g, tc.b)
			}

			lines := strings.SplitAfter(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.*"), "\n")
			want := []string{overA + " " + tc.a + "\n", overB + " " + tc.b + "\n", ""}
			slices.Sort(lines)
			slices.Sort(want)
			if !slices.Equal(lines, want) {
				t.Errorf("dgrpctl listgrouphashfile 'e2e.*' = %q, want %q", lines, want)
			}
		})
	}
}

// TestD371DreadoverOtherGroupHeader (D-371): a group with no usable ITER keeps iteration 0, as
// before; when the over file there belongs to another group (its header names that group,
// header version 2 and later, as dreaderd's OpenOverInfo() decides), dreadover printed that
// file's overview as the group's. It now reports the file on standard error and prints nothing
// of it.
//
// Input: the colliding groups of d371Cases, a fed (its files at iteration 0), and b: never fed (no
// ITER, no files: no_iter), fed and then its ITER set to 000000 with dkp (iter_zero), or fed and
// then removed with `dgrpctl rmgroup` (not_in_active); `dreadover -v b:1`, `dreadover -a` and
// (b in the active file) `dreadover -h b`. Expected: -v prints "\t(over file <path> belongs to
// group a, not b)" on standard error and no record (no dataFilePos, no "d371 article of"); -a
// lists a and not b; with b in the active file, -a and -h b print "b (over file <path> belongs
// to group a)" on standard error, and -h b nothing on standard output. **Fails** on main
// 0d6df3de: -v prints a's record as b's, -a lists b with a's maxarts, -h b prints a's header, no
// error.
func TestD371DreadoverOtherGroupHeader(t *testing.T) {
	for _, tc := range d371Cases {
		for _, v := range []string{"no_iter", "iter_zero", "not_in_active"} {
			t.Run(tc.name+"_"+v, func(t *testing.T) {
				s, home, overA := d371Site(t, tc.hash, tc.a, tc.b, v != "no_iter")
				db := filepath.Join(s.Dir, "dactive.kp")
				switch v {
				case "iter_zero":
					if o := dkpRun(t, "", "-w", db, tc.b, "ITER=000000"); strings.Contains(o, "rror") {
						t.Fatalf("dkp -w %s ITER=000000: %s", tc.b, o)
					}
				case "not_in_active":
					s.Run(t, "dgrpctl", "rmgroup", tc.b)
					if live, _, _ := kpRecords(t, db, tc.b); len(live) != 0 {
						t.Fatalf("test setup: %s is still in dactive.kp: %q", tc.b, live)
					}
				}
				path := filepath.Join(home, overA)

				out, errOut := d371Run(t, s, "dreadover", "-v", tc.b+":1")
				if want := "\t(over file " + path + " belongs to group " + tc.a + ", not " + tc.b + ")\n"; errOut != want {
					t.Errorf("dreadover -v %s:1 standard error = %q, want %q", tc.b, errOut, want)
				}
				if strings.Contains(out, "dataFilePos=") || strings.Contains(out, "d371 article of") {
					t.Errorf("dreadover -v %s:1 prints the record of the other group's file:\n%s", tc.b, out)
				}

				wantErr := ""
				if v != "not_in_active" {
					wantErr = tc.b + " (over file " + path + " belongs to group " + tc.a + ")\n"
				}
				out, errOut = d371Run(t, s, "dreadover", "-a")
				if !regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(tc.a)+`:[0-9]+$`).MatchString(out) ||
					strings.Contains(out, tc.b+":") || errOut != wantErr {
					t.Errorf("dreadover -a: want a line %s:<maxarts>, none of %s, standard error %q; got:\n%s%s", tc.a, tc.b, wantErr, out, errOut)
				}

				if v != "not_in_active" {
					out, errOut = d371Run(t, s, "dreadover", "-h", tc.b)
					if out != "" || errOut != wantErr {
						t.Errorf("dreadover -h %s: want no output and %q on standard error; got:\n%s%s", tc.b, wantErr, out, errOut)
					}
				}
			})
		}
	}
}

// TestD371DreadoverIterZeroControl (D-371, control): a group at iteration 0 (no ITER), and a
// group with ITER 000001 in a hierarchy layout (whose names have no iteration), give the same
// output as before the change, byte for byte. Passes on main 0d6df3de as well.
//
// Input: e2e.test (NB=1, NE=300) with an over file of 1000 slots (header version 4, its own
// name, 256 entries per data file) and article 1 in slot 1 (data at 0, 55 bytes, received
// 1700000000, 1000 bytes, hash 952a1fae.54dcbdde), the data file of base 0 with the record, at
// the names `dgrpctl listgrouphashfile` gives (checked to be of iteration 0); readergrouphash
// crc, md5-32:2/256, hierarchy, and hierarchy with ITER=000001. Expected: listgrouphashfile
// prints that name; `dreadover -v e2e.test:1` prints exactly "GROUPINFO:e2e.test:1<TAB><over>
// <TAB>maxarts=1000<TAB>pos=308<TAB><data><TAB>dataFilePos=0<TAB>size=55<TAB>received=1700000000
// <TAB>bytes=1000<TAB>hash=952a1fae.54dcbdde", the record, a line of 68 dashes and an empty line;
// `-h e2e.test` and `-a` their lines; nothing on standard error.
func TestD371DreadoverIterZeroControl(t *testing.T) {
	for _, tc := range []struct {
		name, hash, iter string
		over             *regexp.Regexp // the name of iteration 0 that listgrouphashfile gives
	}{
		{"crc", "crc", "", regexp.MustCompile(`^[0-9a-f]{2}/over\.0\.[0-9a-f]{8}\.[0-9a-f]{8}$`)},
		{"md5", "md5-32:2/256", "", regexp.MustCompile(`^(.+/)?[a-z0-5]+\.0\.o\.32\.0$`)},
		{"hierarchy", "hierarchy", "", regexp.MustCompile(`^e2e/o\.0\.e2e\.test$`)},
		{"hierarchy_iter1", "hierarchy", "000001", regexp.MustCompile(`^e2e/o\.0\.e2e\.test$`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, home := overSite(t, map[string]string{"readergrouphash": tc.hash})
			if tc.iter != "" {
				if o := dkpRun(t, "", "-w", filepath.Join(s.Dir, "dactive.kp"), "e2e.test", "ITER="+tc.iter); strings.Contains(o, "rror") {
					t.Fatalf("dkp -w e2e.test ITER=%s: %s", tc.iter, o)
				}
			}
			f := strings.Fields(s.Run(t, "dgrpctl", "listgrouphashfile", "e2e.test"))
			if len(f) != 2 || f[1] != "e2e.test" || !tc.over.MatchString(f[0]) {
				t.Fatalf("dgrpctl listgrouphashfile e2e.test: %q, want a name matching %s", f, tc.over)
			}
			over := f[0]
			data := filepath.Join(filepath.Dir(over), "d.0.e2e.test")
			if tc.hash != "hierarchy" {
				data = iterDataName(over)
			}

			raw := []byte("Subject: d371 control\r\nMessage-ID: <d371@example.com>\r\n\x00")
			head := overHead("e2e.test")
			index := append(head, make([]byte, 1000*32)...)
			slot := index[len(head)+32:] // article 1 % 1000
			o := binary.NativeEndian
			o.PutUint32(slot[0:], 1)                  // oa_ArtNo
			o.PutUint32(slot[4:], 0)                  // oa_SeekPos
			o.PutUint32(slot[8:], uint32(len(raw)-1)) // oa_Bytes
			o.PutUint32(slot[12:], 0x952a1fae)        // oa_MsgHash.h1
			o.PutUint32(slot[16:], 0x54dcbdde)        // oa_MsgHash.h2
			o.PutUint32(slot[20:], 1000)              // oa_ArtSize
			o.PutUint32(slot[24:], 1700000000)        // oa_TimeRcvd
			if err := os.MkdirAll(filepath.Join(home, filepath.Dir(over)), 0o755); err != nil {
				t.Fatal(err)
			}
			writeOver(t, filepath.Join(home, over), index)
			writeOver(t, filepath.Join(home, data), raw)

			want := fmt.Sprintf("GROUPINFO:e2e.test:1\t%s\tmaxarts=1000\tpos=%d\t%s\tdataFilePos=0\tsize=%d\treceived=1700000000\tbytes=1000\thash=952a1fae.54dcbdde\n%s%s\n\n",
				over, len(head)+32, data, len(raw)-1, raw[:len(raw)-1], strings.Repeat("-", 68))
			for _, c := range []struct {
				args []string
				want string
			}{
				{[]string{"-v", "e2e.test:1"}, want},
				{[]string{"-h", "e2e.test"}, "e2e.test:\n\tNB: 1\n\tmaxarts: 1000\n\thead version: 4\n\thead gname: e2e.test\n\tdata entries: 256\n"},
				{[]string{"-a"}, "e2e.test:1000\n"},
			} {
				out, errOut := d371Run(t, s, "dreadover", c.args...)
				if out != c.want || errOut != "" {
					t.Errorf("dreadover %s:\n%q\nstandard error %q\nwant:\n%q", strings.Join(c.args, " "), out, errOut, c.want)
				}
			}
		})
	}
}
