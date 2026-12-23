package e2e

import (
	"strings"
	"testing"
)

// TestDgrpctlOptionAfterCommand (D-559): "-C file" after the command word is an error. It was
// dropped without a word, and the command changed the active file of the default site.
func TestDgrpctlOptionAfterCommand(t *testing.T) {
	s, other := dgrpctlReaderSite(t), dgrpctlReaderSite(t)
	conf := other.Dir + "/diablo.config"
	before := s.Run(t, "dgrpctl", "listactive")
	for _, args := range [][]string{
		{"rmgroup", "e2e.test", "-C", conf},
		{"rmgroup", "e2e.test", "-C" + conf},
		{"newgroup", "e2e.new", "-C", conf},
		{"newgroup", "e2e.new", "y", "-C", conf},
		{"newgroup", "e2e.new", "y", `""`, "A group.", "-C", conf},
		{"adjust", "e2e.test", "NE", "+5", "-C" + conf},
		{"groupinfo", "e2e.test", "-C", conf},
	} {
		out, err := s.TryRun("dgrpctl", args...)
		if err == nil || !strings.Contains(out, "-C goes before the command: dgrpctl -C FILE "+args[0]) {
			t.Errorf("dgrpctl %s: %v and %q, want an error that says where -C goes", strings.Join(args, " "), err, out)
		}
	}
	if after := s.Run(t, "dgrpctl", "listactive"); after != before {
		t.Errorf("the active file of the default site changed:\n%s\nit was:\n%s", after, before)
	}
	s.Run(t, "dgrpctl", "-C", conf, "rmgroup", "e2e.test")
	if out := other.Run(t, "dgrpctl", "listactive"); strings.Contains(out, "e2e.test") {
		t.Errorf("-C before the command did not reach the other site:\n%s", out)
	}
}
