package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// denynodns and denymismatcheddns in a readerdef: an access line with such a readerdef refuses
// the client when it is the line that decides. It was skipped, and an earlier line that matched
// let the client in.
//
// The names come from the resolver shim of dnscache_test.go.

const denyGoodIP = "127.1.0.1" // has a name that leads back to it

// denyOption is one of the two options, a client it refuses, and what the log says then. The BSD
// jobs of ci-matrix.yml give lo0 the addresses the tests dial from: badIP must be one of them.
type denyOption struct{ option, badIP, log string }

var denyOptions = []denyOption{
	{"denynodns", "127.9.1.1", "Denying host with no DNS entry: 127.9.1.1"},
	{"denymismatcheddns", "127.7.1.1", "Denying host with mismatched Fwd/Rev DNS entry: 127.7.1.1"},
}

// defs is a dreader.access without access lines. The readerdefs whose name starts with strict
// have the option. rp, fred, joe and strict may post, so a client of theirs is greeted with 200;
// ro, strictfred and fredro may only read.
func (o denyOption) defs(vs, more string) string {
	deny := "    " + o.option + " yes\nend\n"
	return "vserverdef own\n    hostname own.example\n    interface 127.0.0.1\n" + vs + "end\n" +
		"authdef fred\n    user fred\n    pass pw\nend\n" +
		"authdef joe\n    user joe\n    pass pw\nend\n" +
		"authdef realm\n    realm a.example\n    user fred\n    pass pw\nend\n" +
		"readerdef none\nend\n" +
		"readerdef rp\n    read yes\n    post yes\nend\n" +
		"readerdef ro\n    read yes\nend\n" +
		"readerdef fred\n    read yes\n    post yes\n    auth fred\nend\n" +
		"readerdef fredro\n    read yes\n    auth fred\nend\n" +
		"readerdef joe\n    read yes\n    post yes\n    auth joe\nend\n" +
		"readerdef strict\n    read yes\n    post yes\n" + deny +
		"readerdef strictfred\n    read yes\n    auth fred\n" + deny +
		"readerdef strictrealm\n    read yes\n    auth realm\n" + deny + more
}

// denySite starts a reader with the resolver shim and these files, dreader.access and others.
func denySite(t *testing.T, sh *dnsShim, access string, files map[string]string) *Site {
	t.Helper()
	return NewReaderSite(t, ReaderOptions{SpoolAddr: "127.0.0.1:1", Access: access, Files: files,
		Env: []string{"LD_PRELOAD=" + sh.so, "DSHIM_COUNT=" + sh.log}})
}

// denyCase is a client, good or bad for the option, and the access lines it meets; @net is the /16
// of the client. Without a user want is the code of the greeting, with one that of the answer to
// AUTHINFO PASS, and post is then the code of a POST. refused: the log has the line of the option.
type denyCase struct {
	name, lines string
	good        bool
	user, pass  string
	want, post  int
	refused     bool
}

// runDenyCases runs each case for each option twice: with the access lines in dreader.access, and
// in the accessfile of a vserver (one site for all cases, the file is read at each connection).
// more are further definitions of dreader.access.
func runDenyCases(t *testing.T, options []denyOption, more string, cases []denyCase) {
	t.Helper()
	sh := buildDNSShim(t)
	for _, o := range options {
		t.Run(o.option, func(t *testing.T) {
			own := denySite(t, sh, o.defs("    accessfile %s/access.own\n", more)+"access * rp\n",
				map[string]string{"access.own": "access * rp\n"})
			for _, c := range cases {
				ip := o.badIP
				if c.good {
					ip = denyGoodIP
				}
				lines := strings.ReplaceAll(c.lines, "@net", strings.Join(strings.Split(ip, ".")[:2], ".")+".0.0/16")
				t.Run(c.name, func(t *testing.T) {
					c.check(t, denySite(t, sh, o.defs("", more)+lines, nil), o, ip, "dreader.access")
					own.WriteFile(t, "access.own", lines)
					c.check(t, own, o, ip, "accessfile")
				})
			}
		})
	}
}

func (c denyCase) check(t *testing.T, s *Site, o denyOption, ip, file string) {
	t.Helper()
	logged, all := logLines(s, o.log), logLines(s, "Denying host")
	conn := s.dialFrom(t, ip)
	defer conn.Close()
	line := conn.Greeting
	code, _ := strconv.Atoi(line[:3])
	if c.user != "" {
		if code != 200 && code != 201 {
			t.Errorf("%s: client %s got the greeting %q, want 200 or 201", file, ip, line)
			return
		}
		conn.ExpectCmd(381, "AUTHINFO USER %s", c.user)
		code, line = conn.Cmd("AUTHINFO PASS %s", c.pass)
	}
	if code != c.want {
		t.Errorf("%s: client %s got %q, want %d", file, ip, line, c.want)
	} else if code == 281 {
		if code, line = conn.Cmd("POST"); code != c.post {
			t.Errorf("%s: POST after the login: %q, want %d", file, line, c.post)
		}
	}
	// the DNS worker logs before it answers
	logged, all = logLines(s, o.log)-logged, logLines(s, "Denying host")-all
	if want := map[bool]int{true: 1}[c.refused]; logged != want || all != want {
		t.Errorf("%s: %d log lines with %q and %d with \"Denying host\", want %d", file, logged, o.log, all, want)
	}
}

// TestAccessDenyOptions: the client at the connection. The strict line refuses it when it is the
// last one that matches, or ends the search with "|". A later line can let the client in. A strict
// line with an auth counts, as without the option, only when no line before it matched. The log
// names each refused client once, and none that is let in.
func TestAccessDenyOptions(t *testing.T) {
	const wide = "access 127.0.0.0/8 ro\n"
	runDenyCases(t, denyOptions, "", []denyCase{
		{name: "strict line last", lines: wide + "access @net strict\n", want: 502, refused: true},
		{name: "strict line alone", lines: "access @net strict\n", want: 502, refused: true},
		{name: "two strict lines", lines: "access @net strict\naccess 127.* strict\n", want: 502, refused: true},
		{name: "stop mark", lines: "access @net |strict\n" + wide, want: 502, refused: true},
		{name: "later line lets in", lines: "access @net strict\n" + wide, want: 201},
		{name: "good name", lines: wide + "access @net strict\n", good: true, want: 200},
		{name: "good name, stop mark", lines: "access @net |strict\n" + wide, good: true, want: 200},
		{name: "auth, strict line alone", lines: "access @net strictfred\n", want: 502, refused: true},
		{name: "auth, strict line last", lines: wide + "access @net strictfred\n", want: 201},
		{name: "auth, later line", lines: "access @net strict\naccess 127.0.0.0/8 fred\n", want: 502, refused: true},
	})
}

// TestAccessDenyOptionsLogin: the client at AUTHINFO. A strict line whose auth accepts the login
// refuses it, unless a later line accepts it too. One whose auth does not fit the login does not
// count.
func TestAccessDenyOptionsLogin(t *testing.T) {
	const wide = "access 127.0.0.0/8 "
	runDenyCases(t, denyOptions, "", []denyCase{
		{name: "strict line last", lines: wide + "fred\naccess @net strictfred\n",
			user: "fred", pass: "pw", want: 481, refused: true},
		{name: "stop mark", lines: wide + "ro\naccess @net |strictfred\n" + wide + "fred\n",
			user: "fred", pass: "pw", want: 481, refused: true},
		{name: "later line accepts", lines: wide + "ro\naccess @net strictfred\n" + wide + "fred\n",
			user: "fred", pass: "pw", want: 281, post: 340},
		{name: "strict line without auth first", lines: "access @net strict\n" + wide + "ro\n" + wide + "fred\n",
			user: "fred", pass: "pw", want: 281, post: 340},
		{name: "other user", lines: wide + "joe\naccess @net strictfred\n",
			user: "joe", pass: "pw", want: 281, post: 340},
		{name: "other realm", lines: wide + "joe\naccess @net strictrealm\n",
			user: "joe", pass: "pw", want: 281, post: 340},
		{name: "wrong password", lines: wide + "fred\naccess @net strictfred\n",
			user: "fred", pass: "wrong", want: 481},
		{name: "good name", lines: wide + "fred\naccess @net strictfred\n", good: true,
			user: "fred", pass: "pw", want: 281, post: 440},
	})
}

// TestAccessDenyOptionsBackendReaderdef: the options of the readerdef that an auth backend names
// for the login ("110 <readerdef>") refuse the client too. The one that the backend of a strict
// line names does not let the client in, and is not given to a client whom a later line lets in;
// nor does the one of a later line that does not count (here its user is another one).
func TestAccessDenyOptionsBackendReaderdef(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const reader = "readerdef bystrict\n    read yes\n    auth bystrict\nend\n"
	cases := []denyCase{
		{name: "names a strict one", lines: "access @net bystrict\n",
			user: "fred", pass: "pw", want: 481, refused: true},
		{name: "names a strict one, good name", lines: "access @net bystrict\n", good: true,
			user: "fred", pass: "pw", want: 281, post: 340},
	}
	t.Run("file", func(t *testing.T) {
		rp := "    file " + write("rp", "fred:pw:rp\n") + "\n"
		runDenyCases(t, denyOptions, "authdef bystrict\n    file "+write("strict", "fred:pw:strict\n")+"\nend\n"+reader+
			"authdef byrp\n"+rp+"end\n"+
			"readerdef strictbyrp\n    read yes\n    auth byrp\n    denynodns yes\n    denymismatcheddns yes\nend\n"+
			"authdef byrpjoe\n"+rp+"    user joe\n    pass pw\nend\n"+
			"readerdef byrpjoe\n    read yes\n    auth byrpjoe\nend\n",
			append(cases, []denyCase{
				{name: "of a strict line", lines: "access 127.0.0.0/8 fred\naccess @net strictbyrp\n",
					user: "fred", pass: "pw", want: 481, refused: true},
				{name: "of a strict line, later line accepts",
					lines: "access 127.0.0.0/8 ro\naccess @net strictbyrp\naccess 127.0.0.0/8 fredro\n",
					user:  "fred", pass: "pw", want: 281, post: 440},
				{name: "of a later line that does not count",
					lines: "access 127.0.0.0/8 ro\naccess @net strictfred\naccess 127.0.0.0/8 byrpjoe\n",
					user:  "fred", pass: "pw", want: 481, refused: true},
			}...))
	})
	t.Run("perl", func(t *testing.T) {
		builtWith(t, "PERL auth request", "Perl support (PERL_ENABLED)")
		script := write("auth.pl", "sub checkuser { return \"110 strict\"; }\n1;\n")
		runDenyCases(t, denyOptions, "authdef bystrict\n    perl "+script+"\nend\n"+reader, cases)
	})
}

// backendAnswerDefs are readerdefs whose password file names a readerdef for fred ("110 ..."), or
// refuses fred; ro may only read, the others may post. nofred and mixed do not accept fred:
// the file of nofred does not have fred, and that of mixed names rp, but the user of its authdef
// is joe. options are further lines of these two.
func backendAnswerDefs(t *testing.T, options string) string {
	dir := t.TempDir()
	def := func(name, content, auth, options string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return "authdef " + name + "\n    file " + path + "\n" + auth + "end\n" +
			"readerdef " + name + "\n    read yes\n    post yes\n    auth " + name + "\n" + options + "end\n"
	}
	return def("closed", "fred:pw:502 Account closed", "", "") +
		def("namesro", "fred:pw:ro", "", "") +
		def("namesrp", "fred:pw:rp", "", "") +
		def("nofred", "joe:pw", "", options) +
		def("mixed", "fred:pw:rp", "    user joe\n    pass pw\n", options)
}

// TestAccessDenyOptionsKeepBackendAnswer: the auth backend of a strict line is asked, but when the
// line does not count its answer changes nothing: the client gets what the backend of the line
// before says, a refusal of its own or a readerdef. So does a client with a good name.
func TestAccessDenyOptionsKeepBackendAnswer(t *testing.T) {
	var cases []denyCase
	for _, c := range []denyCase{
		{name: "refusal", lines: "access 127.0.0.0/8 closed\naccess @net nofred\n", want: 502},
		{name: "readerdef", lines: "access 127.0.0.0/8 namesro\naccess @net nofred\n", want: 281, post: 440},
		{name: "no readerdef", lines: "access 127.0.0.0/8 fredro\naccess @net mixed\n", want: 281, post: 440},
	} {
		c.user, c.pass = "fred", "pw"
		cases = append(cases, c)
		c.name, c.good = c.name+", good name", true
		cases = append(cases, c)
	}
	runDenyCases(t, denyOptions, backendAnswerDefs(t, "    denynodns yes\n    denymismatcheddns yes\n"), cases)
}

// TestAccessBackendAnswerOfItsLine (D-277): with several access lines that need a login, the answer
// of an auth backend counts for its own line only. The answer of the last backend that was asked
// decided, whichever line matched.
func TestAccessBackendAnswerOfItsLine(t *testing.T) {
	run := func(t *testing.T, defs, lines string, want, post int) {
		t.Helper()
		s := accessRulesSite(t, "readerdef ro\n    read yes\nend\nauthdef fred\n    user fred\n    pass pw\nend\n"+
			"readerdef fredro\n    read yes\n    auth fred\nend\n"+defs+lines)
		denyCase{user: "fred", pass: "pw", want: want, post: post}.check(t, s, denyOptions[0], "127.0.0.1", "dreader.access")
	}
	for _, c := range []struct {
		name, first, second string
		want, post          int
	}{
		{"refusal, next line does not accept", "closed", "nofred", 502, 0},
		{"readerdef, next line does not accept", "namesro", "nofred", 281, 440},
		{"no readerdef, next line names one but does not accept", "fredro", "mixed", 281, 440},
		{"readerdef, next line accepts without one", "namesrp", "fredro", 281, 440},
	} {
		t.Run(c.name, func(t *testing.T) {
			run(t, backendAnswerDefs(t, ""), "access 127.0.0.1 "+c.first+"\naccess 127.0.0.1 "+c.second+"\n", c.want, c.post)
		})
	}
	t.Run("two answers of one Perl script", func(t *testing.T) {
		builtWith(t, "PERL auth request", "Perl support (PERL_ENABLED)")
		script := filepath.Join(t.TempDir(), "auth.pl")
		if err := os.WriteFile(script, []byte("sub checkuser { return $_[0] =~ /@/ ? \"199 no\" : \"110 ro\"; }\n1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, "authdef one\n    perl "+script+"\nend\nauthdef two\n    addrealm a.example\n    perl "+script+"\nend\n"+
			"readerdef one\n    read yes\n    post yes\n    auth one\nend\nreaderdef two\n    read yes\n    post yes\n    auth two\nend\n",
			"access 127.0.0.1 one\naccess 127.0.0.1 two\n", 281, 440)
	})
}

// TestAccessNameLineNamesDiffer: an access line for a host name does not apply to a client whose
// forward and reverse names differ, with or without denymismatcheddns, and an earlier line by
// address still lets the client in. It was so before the change of the two options too.
func TestAccessNameLineNamesDiffer(t *testing.T) {
	const wide = "access 127.0.0.0/8 ro\n"
	runDenyCases(t, denyOptions[1:], "", []denyCase{
		{name: "rp", lines: wide + "access *.bench.test rp\n", want: 201},
		{name: "none", lines: wide + "access *.bench.test none\n", want: 201},
		{name: "strict", lines: wide + "access *.bench.test strict\n", want: 201},
		{name: "rp alone", lines: "access *.bench.test rp\n", want: 502},
		{name: "rp, good name", lines: wide + "access *.bench.test rp\n", good: true, want: 200},
		{name: "none, good name", lines: wide + "access *.bench.test none\n", good: true, want: 502},
	})
}
