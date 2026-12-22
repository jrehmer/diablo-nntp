#!/bin/sh
# feeder-stats.pl counts reader sessions from the line dreaderd writes when a
# connection closes (and once more when a client logs in with AUTHINFO):
#   closed from [user/][ident@]<host> (<address>:<port>) groups=N arts=N
#   bytes=N posts=N postbytes=N postfail=N vserv=<name> secs=N
#   [utime=N stime=N][ proxied=1]
# Each of the three kinds of time stamp has a session with and without the
# vserv= field.  The reader table of the text and of the HTML report must show
# the connections, groups, articles, bytes and posts per /24 (IPv4) or /48
# (IPv6) and in total, and no session may be listed as curious activity.  The
# HTML report must close every table it opens.
# Usage: sh test-readers.sh [path/to/feeder-stats.pl]
# Needs perl with Math::BigFloat; no news server, no network.
LC_ALL=C; export LC_ALL	# the fixtures use English month names, as syslog does
PL=${1:-$(dirname "$0")/feeder-stats.pl}
T=$(mktemp -d "${TMPDIR:-/tmp}/fstest.XXXXXX") || exit 2
trap 'rm -rf "$T"' EXIT
fail=0

printf '#!/bin/sh\nexit 0\n' > "$T/doutq"
chmod 755 "$T/doutq"
FEEDER_STATS_QUEUECMD="$T/doutq"; export FEEDER_STATS_QUEUECMD
mkdir "$T/cfg" "$T/www"
printf 'label GLOBAL\nend\n' > "$T/cfg/dnewsfeeds"
: > "$T/cfg/diablo.hosts"
# one date call, so that the day and the time agree at midnight
NOW=$(date '+%Y%m%d|%Y|%m|%d|%b|%H:%M:%S')
IFS='|' read -r D Y M DD MON HMS <<EOT
$NOW
EOT
TRAD="$MON $(echo "$DD" | sed 's/^0/ /') $HMS news dreaderd[100]:"
RFC="$Y-$M-${DD}T$HMS.123456-06:00 news dreaderd[100]:"
OWN="$Y-$M-$DD $HMS.123 dreaderd:"

cat > "$T/news.notice" <<EOT
$TRAD closed from client.example.com (192.0.2.7:38165) groups=1 arts=2 bytes=100 posts=1 postbytes=10 postfail=0 secs=60
$TRAD closed from alice/client.example.com (192.0.2.8:38166) groups=3 arts=4 bytes=200 posts=0 postbytes=0 postfail=0 vserv=news secs=60
$RFC closed from 2001:db8:1::7 ([2001:db8:1::7]:59923) groups=5 arts=6 bytes=300 posts=2 postbytes=20 postfail=1 vserv=news.example.com secs=60
$RFC closed from ident@host.example.org (198.51.100.4:4000) groups=7 arts=8 bytes=400 posts=0 postbytes=0 postfail=0 secs=60
$OWN closed from !bob/host.example.org (198.51.100.5:4001) groups=9 arts=10 bytes=5000 posts=3 postbytes=30 postfail=0 vserv=news secs=60 utime=0.001 stime=0.002 proxied=1
$OWN closed from v6.example.net ([2001:db8:1:2::9]:4000) groups=11 arts=12 bytes=600 posts=1 postbytes=10 postfail=0 secs=60
EOT

# <key> <connections> <groups> <articles> <bytes> <posts>
cat > "$T/want" <<EOT
192.0.2 2 4 6 300 1
198.51.100 2 16 18 5400 3
2001:db8:1 2 16 18 900 3
Total 6 36 42 6600 7
EOT

# run <report file> [-t]
run() {
	perl "$PL" $2 -d "$D" -C "$T/cfg" -l "$T/news.notice" -o "$1" -w "$T/www" > "$T/stdout" 2>&1 ||
		{ echo "FAIL: feeder-stats.pl failed ($1)"; cat "$T/stdout"; fail=1; return 1; }
	grep -q 'closed from' "$1" && { echo "FAIL: a session is listed as curious activity (${1##*/})"; fail=1; }
	return 0
}

# check <name of the report>: the rows in $T/got must be the wanted ones
check() {
	sort "$T/got" > "$T/got.sorted"
	sort "$T/want" | diff - "$T/got.sorted" > "$T/diff" ||
		{ echo "FAIL: $1: reader table differs (< wanted, > got)"; cat "$T/diff"; fail=1; }
}

if run "$T/out.txt" -t; then
	# the rows below the title and the column names, with single blanks
	awk '/Summary of Reader Activity/ { on = 1; getline; next }
	     on && NF == 6 { $1 = $1; print; if ($1 == "Total") on = 0 }' "$T/out.txt" > "$T/got"
	grep -q '^ *Host *Conns *Groups *Arts *Bytes *Posts *$' "$T/out.txt" ||
		{ echo "FAIL: text: no column names above the reader table"; fail=1; }
	check text
fi
if run "$T/out.html"; then
	perl -0777 -ne '
		(undef, $t) = split /Summary of Reader Activity<\/h3>/, $_;
		($t) = split /<\/table>/, $t // "";
		for (split /<\/tr>/, $t // "") {
			s/<[^>]*>/ /g;
			@f = split;
			print "@f\n" if @f == 6 && $f[1] =~ /^\d+$/;
		}' "$T/out.html" > "$T/got"
	check HTML
	opened=$(grep -c '<table' "$T/out.html")
	closed=$(grep -c '</table>' "$T/out.html")
	[ "$opened" = "$closed" ] ||
		{ echo "FAIL: HTML: $opened lines open a table, $closed close one"; fail=1; }
fi

[ $fail = 0 ] && echo "ok: feeder-stats counts dreaderd's reader sessions" || exit 1
