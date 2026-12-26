package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// TestHostsPrefix (D-680): in front of a host in diablo.hosts, "IP:" means that the entry is
// compared with the address of the peer only, and "FQDN:" that a pattern is compared with its name
// only. 127.0.0.3 has the name peer.dnsorder.test (a preloaded resolver, see dnsOrderSource) and
// 127.0.0.4 has none that its address confirms. Each entry is tried in diablo.hosts and, as a
// control, on an inhost line of dnewsfeeds: the same peers get 200, the others 502. Entries without
// a prefix are compared as before: by address when they look like one ("*" too), else by name.
//
// Two lines that both fit ("two-lines"): the one that is compared with the address gives its label,
// also when the "FQDN:*" line stands before it.
//
// **Fails** on main 2d462d72 for diablo.hosts and the entries marked "main": the prefix was taken
// off there, but had no effect. There the first of the two lines gives the label.
func TestHostsPrefix(t *testing.T) {
	if !preloadHost(false) {
		t.Skip("the DNS shim uses LD_PRELOAD")
	}
	so := preloadShim(t, "dnsorder", withMark(dnsOrderSource))
	mode := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(mode, []byte("name:peer.dnsorder.test"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{lockFaultEnv(so), "DNSORDER_MODE=" + mode}
	for _, c := range []struct {
		name, entry    string
		named, unnamed bool // which of 127.0.0.3 and 127.0.0.4 gets in
	}{
		{"fqdn-all", "FQDN:*", true, false}, // main: both
		{"fqdn-name-pattern", "FQDN:*.dnsorder.test", true, false},
		{"fqdn-address-pattern", "FQDN:127.0.0.*", false, false}, // main: both
		{"fqdn-network", "FQDN:127.0.0.0/8", false, false},       // main: both
		{"fqdn-name", "FQDN:peer.dnsorder.test", true, false},
		{"fqdn-address", "FQDN:127.0.0.4", false, true},
		{"ip-all", "IP:*", true, true},
		{"ip-name-pattern", "IP:*.dnsorder.test", false, false}, // main: 127.0.0.3
		{"ip-address-pattern", "IP:127.0.0.*", true, true},
		{"ip-network", "IP:127.0.0.0/8", true, true},
		{"ip-name", "IP:peer.dnsorder.test", true, false},
		{"ip-address", "IP:127.0.0.4", false, true},
		{"all", "*", true, true},
		{"name-pattern", "*.dnsorder.test", true, false},
		{"address-pattern", "127.0.0.*", true, true},
		{"network", "127.0.0.0/8", true, true},
		{"name", "peer.dnsorder.test", true, false},
		{"address", "127.0.0.4", false, true},
	} {
		label := GlobalLabel + "label hosts\n    addgroup *\n"
		for _, f := range []struct{ name, feeds, hosts string }{
			{"diablo.hosts", label + "end\n", c.entry + "\thosts\n"},
			{"diablo.hosts-colon", label + "end\n", c.entry + ": hosts\n"},
			{"diablo.hosts-old", label + "end\n", c.entry + ":hosts\n"},
			{"dnewsfeeds", label + "    inhost " + c.entry + "\nend\n", ""},
		} {
			t.Run(c.name+"/"+f.name, func(t *testing.T) {
				d := &dnsOrderSite{Site: NewSite(t, SiteOptions{Newsfeeds: f.feeds,
					Files: map[string]string{"diablo.hosts": "# no host\n" + f.hosts}, Env: env})}
				for _, p := range []struct {
					ip  string
					let bool
				}{{"127.0.0.3", c.named}, {"127.0.0.4", c.unnamed}} {
					want := "502 "
					if p.let {
						want = "200 "
					}
					if g, _ := d.greet(t, p.ip, 10*time.Second); !strings.HasPrefix(g, want) {
						t.Errorf("%s: %s gets %q, want %s", c.entry, p.ip, g, want)
					}
				}
			})
		}
	}

	const names, addrs = "FQDN:*", "127.0.0.0/8"
	labels := GlobalLabel + "label names\n    addgroup *\n%NAMES%end\nlabel addrs\n    addgroup *\n%ADDRS%end\n"
	for _, c := range []struct{ name, namesHost, addrsHost, hosts string }{
		{"diablo.hosts", "", "", names + "\tnames\n" + addrs + "\taddrs\n"}, // main: names
		{"diablo.hosts-turned", "", "", addrs + "\taddrs\n" + names + "\tnames\n"},
		{"dnewsfeeds", "    inhost " + names + "\n", "    inhost " + addrs + "\n", ""},
	} {
		t.Run("two-lines/"+c.name, func(t *testing.T) {
			d := &dnsOrderSite{Site: NewSite(t, SiteOptions{
				Newsfeeds: strings.NewReplacer("%NAMES%", c.namesHost, "%ADDRS%", c.addrsHost).Replace(labels),
				Files:     map[string]string{"diablo.hosts": "# no host\n" + c.hosts}, Env: env})}
			if g, _ := d.greet(t, "127.0.0.3", 10*time.Second); !strings.HasPrefix(g, "200 ") {
				t.Fatalf("127.0.0.3 gets %q, want 200", g)
			}
			line := ""
			testkit.WaitFor(t, 10*time.Second, "the log line with the label", func() bool {
				for l := range strings.Lines(generalLog(d.Site)) {
					if strings.Contains(l, "Connection ") && strings.Contains(l, " 127.0.0.3 [") {
						line = strings.TrimSpace(l)
					}
				}
				return line != ""
			})
			if !strings.HasSuffix(line, " [addrs]") {
				t.Errorf("%q, want the label addrs", line)
			}
		})
	}
}
