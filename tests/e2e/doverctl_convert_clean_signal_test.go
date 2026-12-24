package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDoverctlConvertCleanSignal (D-317 with D-311, the merge of #537 with #536): SIGTERM while a
// preloaded strtoll() holds `convert hierarchy crc clean` in the active scan. Expected: exit
// status 1, the interrupt message on stderr, and "Clean skipped: the conversion was interrupted"
// on stdout, and the clean does not run, as the man page says: 00/stray, a file of no group in a
// directory of the crc layout, which a clean in that layout removes ("Deleting unknown/stale
// file"), is still there.
//   - clean_last_group: held at e2e.zz, the last record; every group handled, the over file of
//     e2e.test converted (gone from its hierarchy name).
//   - clean_cut: held at e2e.a, cut before e2e.b.
//
// Fails without the "Clean skipped" line in ScanInterrupted(): the exit there comes before
// main()'s clean gate, so an interrupted convert with clean said nothing about the clean.
func TestDoverctlConvertCleanSignal(t *testing.T) {
	so := preloadShim(t, "scanhold", holdOpendirSource+scanHoldPart)
	for _, tc := range []convertSignalCase{
		{name: "clean_last_group", held: "e2e.zz", emptyHeld: true, args: []string{"convert", "hierarchy", "crc", "clean"},
			stderr: "every group was handled", stdout: "Clean skipped: the conversion was interrupted",
			moreStdout: []string{"Don't forget to set the new hash method in diablo.config"}, anyFiles: true},
		{name: "clean_cut", held: "e2e.a", after: []string{"e2e.b"}, args: []string{"convert", "hierarchy", "crc", "clean"},
			stderr: "before the cut were handled", stdout: "Clean skipped: the conversion was interrupted", anyFiles: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var home string
			tc.setup = func(t *testing.T, h string) {
				home = h
				if err := os.MkdirAll(filepath.Join(h, "00"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeOver(t, filepath.Join(h, "00", "stray"), []byte("a file of no group"))
			}
			convertSignal(t, so, tc)
			if _, err := os.Stat(filepath.Join(home, "00", "stray")); err != nil {
				t.Errorf("00/stray, a file of no group, is gone: the clean ran (%v)", err)
			}
			if _, err := os.Stat(filepath.Join(home, "e2e", "o.0.e2e.test")); tc.name == "clean_last_group" && err == nil {
				t.Errorf("e2e/o.0.e2e.test is still at its hierarchy name: e2e.test was not converted")
			}
		})
	}
}
