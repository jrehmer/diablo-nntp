package e2e

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func overviewFileHashes(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	hashes := make(map[string][32]byte)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		hashes[path] = sha256.Sum256(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hashes
}

func gzipOverviewFixture(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zip := gzip.NewWriter(&buf)
	if _, err := zip.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	writeOver(t, path+".gz", buf.Bytes())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return len(data)
}

func TestOfflineOverviewSQLite(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if tool == "" {
		t.Skip("set DIABLO_OVERVIEW_TOOL to the path of util/doverstore.py for the optional tool test")
	}
	os.Unsetenv("OVLEGACY_SIPHASH") // only for the fixtures that need it
	for _, fixture := range []struct{ name, layout, hash string }{
		{"crc", "crc", "crc"},
		{"hierarchy", "hierarchy", "crc"},
		{"md5_32_with_prime", "md5-32/32/32", "prime"},
		{"md5_32_at_group_root", `md5-32:1\1`, "crc"},
		{"md5_64", "md5-64/32/32", "crc"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			testOfflineOverviewSQLite(t, tool, fixture.layout, fixture.hash)
		})
	}
}

func testOfflineOverviewSQLite(t *testing.T, tool, layout, hash string) {
	t.Helper()
	const crosspostNumber = "2199023255784"
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.other", "e2e.empty"},
		Config: map[string]string{"readergrouphash": layout, "readerxrefslavehost": PathHost, "hash": hash},
		Files:  map[string]string{"dexpire.ctl": "*:x30:l1:a128:e32\ne2e.other:e256\n"},
	})
	var articles [][]string
	var cancelID string
	var firstID string
	for number := 1; number <= 72; number++ {
		if number == 2 {
			continue
		}
		id := msgID(t)
		groups := "e2e.test"
		xref := fmt.Sprintf("Xref: %s e2e.test:%d", PathHost, number)
		if number == 1 {
			firstID = id
			groups += ",e2e.other"
			xref += " e2e.other:" + crosspostNumber
		}
		if number == 3 {
			cancelID = id
		}
		article := newArticle(id, groups, fmt.Sprintf("snapshot article %d", number), "body", "second line")
		articles = append(articles, append([]string{xref, "X-Extra: café", "\tfolded value"}, article...))
	}
	feedReader(t, s, st, "e2e.test", articles...)
	waitGroup(t, s, "211 72 1 72")
	s.Proc.Stop()
	s.Run(t, "dgrpctl", "adjust", "e2e.other", "NB", "="+crosspostNumber)
	if out, err := runWith(t, s, cancelID+"\n", nil, "dgrpctl", "masscancel", "e2e.test"); err != nil || !strings.Contains(out, ">> cancelled e2e.test:3") {
		t.Fatalf("cancel overview before taking the snapshot: %v\n%s", err, out)
	}
	indexPath := overIndexPath(t, s, "e2e.test")
	index, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	const slotSize = 32
	order := binary.NativeEndian
	headerLen := int(order.Uint32(index[8:]))
	if headerLen < 16 || len(index) < headerLen+6*slotSize {
		t.Fatalf("unexpected fixture index size %d (header %d)", len(index), headerLen)
	}
	// Keep one old article in its slot and mark another slot expired.
	asOf := time.Now().Unix()
	order.PutUint32(index[headerLen+4*slotSize+24:], uint32(asOf-2*86400))
	order.PutUint32(index[headerLen+5*slotSize:], ^uint32(1))
	writeOver(t, indexPath, index)

	if layout == "hierarchy" {
		gzipOverviewFixture(t, filepath.Join(filepath.Dir(indexPath), "d.0.e2e.test"))
		t.Log("using gzip overview data for e2e.test")
	}

	work := t.TempDir()
	snapshot := filepath.Join(work, "native")
	if err := os.CopyFS(snapshot, os.DirFS(filepath.Join(s.Dir, "spool", "group"))); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"dactive.kp", "dexpire.ctl"} {
		data, err := os.ReadFile(filepath.Join(s.Dir, file))
		if err != nil {
			t.Fatal(err)
		}
		writeOver(t, filepath.Join(snapshot, file), data)
	}
	before := overviewFileHashes(t, snapshot)
	for path := range before {
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	database := filepath.Join(work, "overview.sqlite")
	command := func(action, active, groupRoot, expire, exporter string, options ...string) *exec.Cmd {
		args := []string{tool, action, "--layout", layout, "--hash", hash, "--active", active, "--group-root", groupRoot,
			"--expire-ctl", expire, "--exporter", filepath.Join(s.Bin, exporter), database}
		return exec.Command("python3", append(args, options...)...)
	}
	run := func(action, active, groupRoot, expire, exporter string, options ...string) string {
		t.Helper()
		out, err := command(action, active, groupRoot, expire, exporter, options...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", action, err, out)
		}
		t.Logf("%s %s: %s", action, exporter, out)
		return string(out)
	}
	active := filepath.Join(snapshot, "dactive.kp")
	expire := filepath.Join(snapshot, "dexpire.ctl")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		path := database + suffix
		contents := []byte("fixture sidecar")
		writeOver(t, path, contents)
		out, err := command("convert", active, snapshot, expire, "doverstore-export").CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte(path)) {
			t.Fatalf("conversion did not reject %s: %v\n%s", suffix, err, out)
		}
		if _, err := os.Lstat(database); !os.IsNotExist(err) {
			t.Fatalf("conversion published a database with an existing %s: %v", suffix, err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, contents) {
			t.Fatalf("conversion changed the %s fixture: %v", suffix, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	run("convert", active, snapshot, expire, "doverstore-export", "--as-of", fmt.Sprint(asOf))
	run("verify", active, snapshot, expire, "doverstore-export")
	if layout == "crc" && hash == "crc" {
		original := database
		database = filepath.Join(work, "incomplete.sqlite")
		wrongLayout := []string{"--layout", "hierarchy-full"}
		if out, err := command("convert", active, snapshot, expire, "doverstore-export", wrongLayout...).CombinedOutput(); err == nil ||
			!bytes.Contains(out, []byte("no matching overview index")) {
			t.Fatalf("conversion accepted the wrong layout: %v\n%s", err, out)
		}
		if _, err := os.Lstat(database); !os.IsNotExist(err) {
			t.Fatalf("conversion published an incomplete database: %v", err)
		}
		allow := append(wrongLayout, "--allow-missing-indexes")
		run("convert", active, snapshot, expire, "doverstore-export", allow...)
		if out, err := command("verify", active, snapshot, expire, "doverstore-export", wrongLayout...).CombinedOutput(); err == nil ||
			!bytes.Contains(out, []byte("no matching overview index")) {
			t.Fatalf("verification accepted missing indexes: %v\n%s", err, out)
		}
		run("verify", active, snapshot, expire, "doverstore-export", allow...)

		payload, err := os.ReadFile(original)
		if err != nil {
			t.Fatal(err)
		}
		const enableWAL = `import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
try:
    assert db.execute("PRAGMA journal_mode = WAL").fetchone() == ("wal",)
finally:
    db.close()
`
		assertNoSidecars := func(phase string) {
			t.Helper()
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(database + suffix); !os.IsNotExist(err) {
					t.Fatalf("archive sidecar %s %s verification: %v", database+suffix, phase, err)
				}
			}
		}
		for _, journal := range []struct {
			mode    string
			version byte
		}{{"delete", 1}, {"wal", 2}} {
			archive := filepath.Join(work, journal.mode+"-archive")
			if err := os.Mkdir(archive, 0o755); err != nil {
				t.Fatal(err)
			}
			database = filepath.Join(archive, "overview.sqlite")
			if err := os.WriteFile(database, payload, 0o644); err != nil {
				t.Fatal(err)
			}
			if journal.mode == "wal" {
				if out, err := exec.Command("python3", "-c", enableWAL, database).CombinedOutput(); err != nil {
					t.Fatalf("prepare WAL archive: %v\n%s", err, out)
				}
			}
			header, err := os.ReadFile(database)
			if err != nil {
				t.Fatal(err)
			}
			// The SQLite header stores the write and read format versions at offsets 18 and 19.
			if len(header) < 20 || header[18] != journal.version || header[19] != journal.version {
				t.Fatalf("archive does not have %s journal mode", journal.mode)
			}
			assertNoSidecars("before")
			if err := os.Chmod(database, 0o444); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(archive, 0o555); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(archive, 0o755)
			run("verify", active, snapshot, expire, "doverstore-export")
			assertNoSidecars("after")
		}
		database = filepath.Join(work, "delete-archive", "overview.sqlite")
		if err := os.Chmod(filepath.Dir(database), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(database, 0o644); err != nil {
			t.Fatal(err)
		}
		editIndex := "import sqlite3, sys; db = sqlite3.connect(sys.argv[1]); db.executescript(sys.argv[2]); db.close()"
		for _, edit := range []struct{ name, sql string }{
			{"missing", "DROP INDEX article_by_message_id"},
			{"partial", "CREATE INDEX article_by_message_id ON article (message_id) WHERE message_id IS NOT NULL"},
			{"nonbinary", "DROP INDEX article_by_message_id; CREATE INDEX article_by_message_id ON article (message_id COLLATE NOCASE)"},
		} {
			if out, err := exec.Command("python3", "-c", editIndex, database, edit.sql).CombinedOutput(); err != nil {
				t.Fatalf("make index %s on archive copy: %v\n%s", edit.name, err, out)
			}
			if out, err := command("verify", active, snapshot, expire, "doverstore-export").CombinedOutput(); err == nil ||
				!bytes.Contains(out, []byte("article_by_message_id")) {
				t.Fatalf("verification accepted a %s SQLite index: %v\n%s", edit.name, err, out)
			}
		}
		database = original
	}
	if out := run("verify", filepath.Join(s.Dir, "dactive.kp"), filepath.Join(s.Dir, "spool", "group"),
		filepath.Join(s.Dir, "dexpire.ctl"), "ovlegacy-test"); !strings.Contains(out, "verified 3 groups and 69 rows") {
		t.Errorf("unexpected overview fixture size: %q", out)
	}
	if out, err := command("convert", active, snapshot, expire, "doverstore-export").CombinedOutput(); err == nil {
		t.Fatalf("conversion replaced its destination: %s", out)
	}
	// e2e.other has 128 slots and one article. The low mark of GROUP, which ovlegacy-test compares,
	// is the number 128 below NE only while the article of that number is there, as NE has its slot.
	number, err := strconv.ParseInt(crosspostNumber, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	converted := database
	for _, tc := range []struct {
		name          string
		nb, ne, first int64
	}{
		{"written", number - 128, number, number - 127},
		{"refused", number, number + 128, number},
	} {
		s.Run(t, "dgrpctl", "adjust", "e2e.other", "NB", fmt.Sprintf("=%d", tc.nb))
		s.Run(t, "dgrpctl", "adjust", "e2e.other", "NE", fmt.Sprintf("=%d", tc.ne))
		database = filepath.Join(work, tc.name+".sqlite")
		for _, step := range [][2]string{{"convert", "doverstore-export"}, {"verify", "ovlegacy-test"}} {
			run(step[0], filepath.Join(s.Dir, "dactive.kp"), filepath.Join(s.Dir, "spool", "group"), filepath.Join(s.Dir, "dexpire.ctl"), step[1])
		}
		const first = `import sqlite3, sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT first FROM newsgroup WHERE name = ?", (b"e2e.other",)).fetchone()[0])`
		if out, err := exec.Command("python3", "-c", first, database).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != strconv.FormatInt(tc.first, 10) {
			t.Errorf("%s: the low mark of e2e.other is %q (%v), want %d", tc.name, out, err, tc.first)
		}
	}
	database = converted
	s.Run(t, "dgrpctl", "adjust", "e2e.other", "NE", "="+crosspostNumber)
	const corrupt = `import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    assert db.execute("SELECT number FROM membership WHERE number > 2147483647").fetchall() == [(int(sys.argv[2]),)]
    assert db.execute("SELECT COUNT(DISTINCT article_id) FROM membership WHERE number IN (1, ?)", (sys.argv[2],)).fetchone() == (1,)
    db.execute("UPDATE article SET header = ? WHERE id = (SELECT min(id) FROM article)", (b"changed",))
`
	if out, err := exec.Command("python3", "-c", corrupt, database, crosspostNumber).CombinedOutput(); err != nil {
		t.Fatalf("change fixture payload: %v\n%s", err, out)
	}
	if out, err := command("verify", active, snapshot, expire, "doverstore-export").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("row mismatch")) {
		t.Errorf("verification did not find the changed payload: %v\n%s", err, out)
	}
	// Reuse the group files with a separate copy of the active file in which
	// the high-number group's original low bound still includes the gap.
	s.Run(t, "dgrpctl", "adjust", "e2e.other", "NB", "=1")
	sparseActive := filepath.Join(work, "sparse.kp")
	data, err := os.ReadFile(filepath.Join(s.Dir, "dactive.kp"))
	if err != nil {
		t.Fatal(err)
	}
	writeOver(t, sparseActive, data)
	if err := os.Chmod(sparseActive, 0o444); err != nil {
		t.Fatal(err)
	}
	database = filepath.Join(work, "sparse.sqlite")
	if out := run("convert", sparseActive, snapshot, expire, "doverstore-export", "--as-of", fmt.Sprint(asOf)); !strings.Contains(out, "converted 3 groups and 69 rows") {
		t.Errorf("sparse conversion changed the row count: %q", out)
	}
	run("verify", sparseActive, snapshot, expire, "doverstore-export")
	const sparseBounds = `import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    high = int(sys.argv[2])
    (group, low, end, first) = db.execute("SELECT id, low, high, first FROM newsgroup WHERE name = ?", (b"e2e.other",)).fetchone()
    assert (low, end, first) == (1, high, high - 127), (low, end, first) # 128 slots
    assert db.execute("SELECT number FROM membership WHERE group_id = ?", (group,)).fetchall() == [(high,)]
`
	if out, err := exec.Command("python3", "-c", sparseBounds, database, crosspostNumber).CombinedOutput(); err != nil {
		t.Fatalf("sparse bounds and number: %v\n%s", err, out)
	}
	if os.Getenv("E2E_SQLITE_READER") == "1" && layout == "crc" && hash == "crc" {
		testSQLiteSnapshotReader(t, s, database, firstID, crosspostNumber)
	}
	if after := overviewFileHashes(t, snapshot); !maps.Equal(before, after) {
		t.Errorf("offline conversion or verification changed the native source")
	}
}

func TestOfflineOverviewSQLiteShortGzip(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if tool == "" {
		t.Skip("set DIABLO_OVERVIEW_TOOL to the path of util/doverstore.py for the optional tool test")
	}
	os.Unsetenv("OVLEGACY_SIPHASH") // only for the fixtures that need it
	st, spool := spoolStore(t)
	s := NewReaderSite(t, ReaderOptions{
		Spool:  spool,
		Groups: []string{"e2e.test", "e2e.short"},
		Config: map[string]string{"readergrouphash": "hierarchy"},
		Files:  map[string]string{"dexpire.ctl": "*:x30:l1:a128:e32\n"},
	})
	feedReader(t, s, st, "e2e.short", newArticle("<short@gzip.test>", "e2e.short", "short", "body"))
	feedReader(t, s, st, "e2e.test", newArticle(msgID(t), "e2e.test", "unaffected", "body"))
	waitGroup(t, s, "211 1 1 1")
	s.Proc.Stop()

	run := func(action, exporter, database string) string {
		t.Helper()
		out, err := exec.Command("python3", tool, action, "--layout", "hierarchy",
			"--active", filepath.Join(s.Dir, "dactive.kp"),
			"--group-root", filepath.Join(s.Dir, "spool", "group"),
			"--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"),
			"--exporter", filepath.Join(s.Bin, exporter), database).CombinedOutput()
		if err != nil {
			t.Fatalf("%s with %s: %v\n%s", action, exporter, err, out)
		}
		return string(out)
	}
	work := t.TempDir()
	if out := run("convert", "doverstore-export", filepath.Join(work, "plain.sqlite")); !strings.Contains(out, "converted 2 groups and 2 rows") {
		t.Fatalf("expected both rows before compression: %s", out)
	}
	dataPath := filepath.Join(filepath.Dir(overIndexPath(t, s, "e2e.short")), "d.0.e2e.short")
	if size := gzipOverviewFixture(t, dataPath); size < 1 || size >= 256 {
		t.Fatalf("expected an overview extent smaller than 256 bytes, got %d", size)
	}
	database := filepath.Join(work, "short-gzip.sqlite")
	if out := run("convert", "doverstore-export", database); strings.Contains(out, "rows skipped") || !strings.Contains(out, "converted 2 groups and 2 rows") {
		t.Fatalf("expected both rows with a short gzip extent: %s", out)
	}
	if out := run("verify", "ovlegacy-test", database); !strings.Contains(out, "verified 2 groups and 2 rows") {
		t.Fatalf("legacy reader did not verify both overview rows: %s", out)
	}
}

// TestOfflineOverviewSQLiteStaleRecord (D-667): in the fixtures of newStaleSite the number S was
// never given, and in that of newSlaveOrderSite the slot of S holds the record of the article 1.
// The converted database must have the numbers that the legacy reader has: only N, and none. A
// database that has a row for S, as made before the fix, is refused by verify. The overview does
// not say which hash its Message-IDs have, so N must be there with each method, without an option.
// **Fails** on da8a12b2: the database had S with the header of N, or of S with the size and lines
// of the article 1.
func TestOfflineOverviewSQLiteStaleRecord(t *testing.T) {
	tool := os.Getenv("DIABLO_OVERVIEW_TOOL")
	if tool == "" {
		t.Skip("set DIABLO_OVERVIEW_TOOL to the path of util/doverstore.py for the optional tool test")
	}
	os.Unsetenv("OVLEGACY_SIPHASH") // only for the fixtures that need it
	stale := func(o staleOpts) func(t *testing.T) (*Site, string) {
		return func(t *testing.T) (*Site, string) {
			s, g, _, _ := newStaleSite(t, o)
			return s, g
		}
	}
	for _, v := range []struct {
		name string
		site func(t *testing.T) (*Site, string)
		want string // the numbers of the group in the database
	}{
		{"distinct", stale(staleOpts{}), fmt.Sprint(staleN)},
		{"sameid", stale(staleOpts{sameID: true}), fmt.Sprint(staleN)},
		{"distinct-xrefslave", stale(staleOpts{slave: true}), fmt.Sprint(staleN)},
		{"sameid-xrefslave", stale(staleOpts{sameID: true, slave: true}), fmt.Sprint(staleN)},
		{"distinct-control-barelf", stale(staleOpts{bareLF: true}), fmt.Sprint(staleN)},
		{"sameid-control-barelf", stale(staleOpts{sameID: true, bareLF: true}), fmt.Sprint(staleN)},
		{"siphash", stale(staleOpts{config: map[string]string{"msgidhash": "siphash"}}), fmt.Sprint(staleN)},
		{"siphash-xrefslave", stale(staleOpts{slave: true, config: map[string]string{"msgidhash": "siphash"}}), fmt.Sprint(staleN)},
		{"prime", stale(staleOpts{config: map[string]string{"hash": "prime", "msgidhash": "hash", "readergrouphash": "hierarchy"}}), fmt.Sprint(staleN)},
		{"slaveorder", func(t *testing.T) (*Site, string) {
			s, _, _ := newSlaveOrderSite(t)
			return s, "e2e.test"
		}, ""},
	} {
		t.Run(v.name, func(t *testing.T) {
			s, g := v.site(t)
			// ovlegacy-test asks for each number from NB on
			s.Run(t, "dgrpctl", "adjust", g, "NB", "="+strconv.FormatInt(staleS-1, 10))
			s.Proc.Stop()
			database := filepath.Join(t.TempDir(), "stale.sqlite")
			run := func(action, exporter string) (string, error) {
				layout, hash := "crc", "crc"
				if v.name == "prime" {
					layout = "hierarchy" // its paths do not depend on --hash
					if exporter == "ovlegacy-test" {
						hash = "prime"
					}
				}
				cmd := exec.Command("python3", tool, action, "--layout", layout, "--hash", hash,
					"--active", filepath.Join(s.Dir, "dactive.kp"),
					"--group-root", filepath.Join(s.Dir, "spool", "group"),
					"--expire-ctl", filepath.Join(s.Dir, "dexpire.ctl"),
					"--exporter", filepath.Join(s.Bin, exporter), database)
				if strings.HasPrefix(v.name, "siphash") {
					cmd.Env = append(os.Environ(), "OVLEGACY_SIPHASH=1")
				}
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			sql := func(query string) string {
				t.Helper()
				out, err := exec.Command("python3", "-c", `import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    print(*(row[0] for row in db.execute(sys.argv[2], sys.argv[3:])))
`, database, query, g).CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", query, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			if out, err := run("convert", "doverstore-export"); err != nil {
				t.Fatalf("convert: %v\n%s", err, out)
			}
			numbers := "SELECT number FROM membership WHERE group_id = (SELECT id FROM newsgroup WHERE name = CAST(? AS BLOB)) ORDER BY number"
			if got := sql(numbers); got != v.want {
				t.Errorf("numbers of %s in the database: %q, want %q", g, got, v.want)
			}
			for _, exporter := range []string{"doverstore-export", "ovlegacy-test"} {
				if out, err := run("verify", exporter); err != nil {
					t.Errorf("verify with %s: %v\n%s", exporter, err, out)
				}
			}
			if v.want == "" || t.Failed() {
				return
			}
			// the row that the old converter wrote for S: the article of N
			sql(fmt.Sprintf("INSERT INTO membership SELECT group_id, %d, article_id, received, article_size, lines FROM membership "+
				"WHERE group_id = (SELECT id FROM newsgroup WHERE name = CAST(? AS BLOB))", staleS))
			if out, err := run("verify", "doverstore-export"); err == nil || !strings.Contains(out, "row mismatch") {
				t.Errorf("verify of a database with a row for %d: %v, want a row mismatch\n%s", staleS, err, out)
			}
		})
	}
}
