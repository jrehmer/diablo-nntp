#!/bin/sh
# Check that the HTML written by feeder-stats.pl is well formed where it was
# not: the out/in ratio cell of an outgoing feed that has no incoming
# counterpart was written as "&#133;</tr>" (no </td>, and a Windows-1252
# character reference).  Usage: sh test-html.sh [path/to/feeder-stats.pl]
LC_ALL=C; export LC_ALL	# the fixtures use English month names, as syslog does
PL=${1:-$(dirname "$0")/feeder-stats.pl}
T=$(mktemp -d "${TMPDIR:-/tmp}/fstest.XXXXXX") || exit 2
trap 'rm -rf "$T"' EXIT

# Old perls have getopts.pl and timelocal.pl; newer ones no longer do.
if ! perl -e 'require "getopts.pl"; require "timelocal.pl"' 2>/dev/null; then
	mkdir "$T/lib"
	printf 'use Getopt::Std;\nsub Getopts { my ($spec) = @_; getopts ($spec); }\n1;\n' > "$T/lib/getopts.pl"
	printf 'use Time::Local;\n1;\n' > "$T/lib/timelocal.pl"
	PERL5LIB="$T/lib${PERL5LIB:+:$PERL5LIB}"; export PERL5LIB
fi
printf '#!/bin/sh\nexit 0\n' > "$T/doutq"
chmod 755 "$T/doutq"
FEEDER_STATS_QUEUECMD="$T/doutq"; export FEEDER_STATS_QUEUECMD

mkdir "$T/cfg" "$T/www"
printf 'label GLOBAL\nend\nlabel peera\n    inhost peera.example.com\nend\n' > "$T/cfg/dnewsfeeds"
printf 'link: peera.example.com https://peera.example.com/status\n' > "$T/cfg/feeder-stats.conf"
: > "$T/cfg/diablo.hosts"
D=$(date +%Y%m%d)
TS=$(date '+%b %e %H:%M:%S')
{
	echo "$TS news diablo[100]: peera.example.com secs=60 ihave=0 chk=100 takethis=10 rec=10 acc=10 ref=1 precom=0 postcom=0 his=0 badmsgid=0 ifilthash=0 rej=1 ctl=0 spam=0 err=0 recbytes=1000 accbytes=1000 rejbytes=10 (1/sec)"
	echo "$TS diablo[100]: legacy.example.com secs=60 ihave=0 chk=20 rec=8 rej=0 predup=0 posdup=0 pcoll=0 spam=0 err=0 added=8 bytes=800 (1/sec)"
	echo "$TS news diablo[100]: peera.example.com rejstats rej=4 failsafe=0 misshdrs=0 tooold=4 err=0"
	echo "$TS news diablo[100]: DIABLO uptime=3:14 arts=18 tested=18 bytes=1800 fed=700"
	echo "$TS news diablo[100]: Maintenance note: compare DIABLO uptime=9:00 against the previous report"
	echo "$TS news diablo[100]: Audit copied a log record: diablo[101]: archive.example.com secs=60 ihave=0 chk=20 rec=8 rej=0 predup=0 posdup=0 pcoll=0 spam=0 err=0 added=8 bytes=800 (1/sec)"
	printf '%s news diablo[100]: Config line "Header & notes" expects <value>\n' "$TS"
	# an outgoing feed that never fed us: its ratio column says so
	echo "$TS news newslink[200]: out.example.org:/news/queue dir/outonly.S00001 final secs=60 acc=7 dup=1 rej=1 tot=9 bytes=7000 (1/min) avpend=1.0 x"
	echo "$TS news newslink[201]: relay.example.org:/news/dqueue/relay connect: 203 example /news/dqueue/example final secs=60 acc=8 dup=1 rej=1 tot=10 bytes=8000 (streaming)"
	echo "$TS news diablo[100]: SpamFilter/by-post-rate copy #1: <first@example.org> 15 client.example.org (example)"
	# The subject quotes another category. Only the leading category counts.
	echo "$TS news diablo[100]: SpamFilter/by-dup-body copy #1: <third@example.org> 30 third.example.org (by-post-rate copy #1: <copy@example.org> 44 quoted.example.org)"
	echo "$TS news diablo[100]: Audit copied a log record: SpamFilter/by-dup-body copy #1: <second@example.org> 20 other.example.org (example)"
} > "$T/news.notice"

perl "$PL" -d "$D" -C "$T/cfg" -l "$T/news.notice" -o "$T/out.html" -w "$T/www" > "$T/stdout" 2>&1 ||
	{ echo "FAIL: feeder-stats.pl failed"; cat "$T/stdout"; exit 1; }

perl "$PL" -t -d "$D" -C "$T/cfg" -l "$T/news.notice" -o "$T/out.txt" -w "$T/www" > "$T/stdout" 2>&1 ||
	{ echo "FAIL: feeder-stats.pl text report failed"; cat "$T/stdout"; exit 1; }

fail=0
open=$(grep -o '<td[ >]' "$T/out.html" | wc -l)
close=$(grep -o '</td>' "$T/out.html" | wc -l)
if [ "$open" != "$close" ]; then
	echo "FAIL: $open <td> but $close </td>"; fail=1
fi
if grep -q '&#13[0-9];' "$T/out.html"; then
	echo "FAIL: Windows-1252 character reference in the HTML"; fail=1
fi
if ! grep -q 'out&nbsp;only</td>' "$T/out.html"; then
	echo "FAIL: no 'out only' cell found (the fixture should produce one)"; fail=1
fi
check() {
	if ! grep -Fq -- "$2" "$1"; then
		echo "FAIL: $3"; fail=1
	fi
}
reject() {
	if grep -Fq -- "$2" "$1"; then
		echo "FAIL: $3"; fail=1
	fi
}
check "$T/out.html" 'DIABLO uptime=3:14' 'the actual uptime record was lost'
reject "$T/out.html" 'DIABLO uptime=9:00' 'a maintenance note replaced the uptime record'
reject "$T/out.html" 'archive.example.com' 'a quoted diagnostic was counted as an incoming feed'
reject "$T/out.txt" 'archive.example.com' 'a quoted diagnostic was counted in the text report'
check "$T/out.txt" 'legacy.example.com' 'the hostless legacy summary was lost'
check "$T/out.txt" 'out.example.org' 'the actual outgoing summary was lost'
reject "$T/out.txt" 'relay.example.org' 'a connect diagnostic was counted as an outgoing feed'
# Check the counts independently of the host displayed in the spam table.
if ! awk '
	/Summary of Spam Activity/ { spam = 1; next }
	spam && NF == 4 && $4 ~ /^[0-9]+$/ { rate += $2; dup += $3; total += $4 }
	END { exit !(rate == 1 && dup == 1 && total == 2) }
' "$T/out.txt"; then
	echo "FAIL: expected one post-rate and one duplicate-body record, ignoring quoted text"; fail=1
fi
# In the incoming article table the host and seven totals precede
# Check, Ihave, Spam and TooOld. Count from the start of the row.
if ! awk '$1 == "peera.example.com" && $2 == 10 && $12 == 4 { found = 1 } END { exit !found }' "$T/out.txt"; then
	echo "FAIL: the current feed summary or rejstats count was lost"; fail=1
fi
check "$T/out.html" '<a href="https://peera.example.com/status">peera.example.com</a>' 'the configured feed link was lost'
reject "$T/out.txt" '<a href=' 'HTML link appeared in the text report'
check "$T/out.html" 'Config line &quot;Header &amp; notes&quot; expects &lt;value&gt;' 'ordinary diagnostic text was not encoded for HTML'
check "$T/out.txt" 'Config line "Header & notes" expects <value>' 'text output changed the literal diagnostic'
[ $fail = 0 ] && echo "ok: feeder-stats HTML" || exit 1
