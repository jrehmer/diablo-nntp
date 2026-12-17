#!/bin/sh
# feeder-stats.pl reads log lines with three kinds of time stamp:
#   traditional syslog     Dec 16 05:03:07 host diablo[123]: ...
#   RFC 3339 (rsyslog's default file format; journalctl -o short-iso,
#   which before systemd v255 writes the offset without its colon, -0600)
#                          2026-12-16T05:03:07.123456-06:00 host diablo[123]: ...
#   Diablo's own log file  2026-12-16 05:03:07.123 diablo: ...
#                          (path_generallog set in diablo.config: no host, no pid)
# For each the incoming, outgoing and reader lines must be counted, and -d
# must leave out the lines of another day; for the two time stamps with a year,
# also the lines of the same day in another year.
# Usage: sh test-timestamps.sh [path/to/feeder-stats.pl]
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
IFS='|' read -r D Y M DD MON HMS <<EOF
$NOW
EOF
# another day of this month, and the same day of the year before
if [ "$DD" = 01 ]; then OD=02; else OD=01; fi
PY=$((Y - 1))
TRAD="$MON $(echo "$DD" | sed 's/^0/ /') $HMS"
TRADO="$MON $(echo "$OD" | sed 's/^0/ /') $HMS"

# lines PRE NL RD ID PEER ADDR: the incoming, outgoing and reader line for one
# peer; PRE is the time stamp and the host, NL dnewslink's tag, RD the reader's
# tag, ID the pid tag ("[100]" in syslog, "" in Diablo's own log), ADDR the
# reader's address (each peer its own /24: the text report shows readers by /24)
lines() {
	echo "$1 diablo$4: $5.example.com secs=60 ihave=0 chk=100 takethis=10 rec=10 acc=10 ref=1 precom=0 postcom=0 his=0 badmsgid=0 ifilthash=0 rej=1 ctl=0 spam=0 err=0 recbytes=1000 accbytes=1000 rejbytes=10 (1/sec)"
	echo "$1 $2$4: out.$5.example.net:/news/dqueue/$5.S00001 final secs=60 acc=7 dup=1 rej=1 tot=9 bytes=7000 (1/min) avpend=1.0 x"
	echo "$1 $3$4: closed from $5.example.org ($6:4000) groups=3 arts=4 bytes=5000 posts=0 postbytes=0 postfail=0 secs=60"
}

# <name of the case>|<stamp of today>|<stamp of another day>|<stamp of last year>|<pid tag>|<dnewslink's tag>|<reader's tag>
while IFS='|' read -r NAME NOWTS OTHERTS OLDTS ID NL RD; do
	{
		lines "$OTHERTS" "$NL" "$RD" "$ID" otherday 198.51.100.8
		[ -n "$OLDTS" ] && lines "$OLDTS" "$NL" "$RD" "$ID" lastyear 203.0.113.9
		lines "$NOWTS" "$NL" "$RD" "$ID" today 192.0.2.7
	} > "$T/news.notice"
	perl "$PL" -t -d "$D" -C "$T/cfg" -l "$T/news.notice" -o "$T/out.txt" -w "$T/www" > "$T/stdout" 2>&1 ||
		{ echo "FAIL: feeder-stats.pl failed ($NAME)"; cat "$T/stdout"; fail=1; continue; }
	grep -q 'today.example.com' "$T/out.txt" || { echo "FAIL: $NAME: no incoming row for today.example.com"; fail=1; }
	grep -q 'out.today.example.net' "$T/out.txt" || { echo "FAIL: $NAME: no outgoing row for out.today.example.net"; fail=1; }
	grep -q '192\.0\.2' "$T/out.txt" || { echo "FAIL: $NAME: no reader activity for 192.0.2 ($RD)"; fail=1; }
	if grep -Eq 'otherday|198\.51\.100' "$T/out.txt"; then echo "FAIL: $NAME: a line of another day was counted"; fail=1; fi
	if grep -Eq 'lastyear|203\.0\.113' "$T/out.txt"; then echo "FAIL: $NAME: a line of the same day last year was counted"; fail=1; fi
done <<CASES
traditional syslog|$TRAD news|$TRADO news||[100]|newslink|dreaderd
traditional syslog, no host|$TRAD|$TRADO||[100]|dnewslink|dreaderd
RFC 3339, microseconds and offset|$Y-$M-${DD}T$HMS.123456-06:00 news|$Y-$M-${OD}T$HMS.123456-06:00 news|$PY-$M-${DD}T$HMS.123456-06:00 news|[100]|newslink|dreaderd
RFC 3339, UTC|$Y-$M-${DD}T${HMS}Z diablo1|$Y-$M-${OD}T${HMS}Z diablo1|$PY-$M-${DD}T${HMS}Z diablo1|[100]|newslink|dreaderd
RFC 3339, journalctl short-iso offset|$Y-$M-${DD}T$HMS+0100 reader1|$Y-$M-${OD}T$HMS+0100 reader1|$PY-$M-${DD}T$HMS+0100 reader1|[100]|dnewslink|feed
Diablo log file|$Y-$M-$DD $HMS.123|$Y-$M-$OD $HMS.123|$PY-$M-$DD $HMS.123||newslink|dreaderd
Diablo log file, reader-dns child|$Y-$M-$DD $HMS.123|$Y-$M-$OD $HMS.123|$PY-$M-$DD $HMS.123||newslink|reader-dns
CASES

[ $fail = 0 ] && echo "ok: feeder-stats reads traditional, RFC 3339 and Diablo log file time stamps" || exit 1
