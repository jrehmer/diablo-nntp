#!/bin/sh
# Check the ratio column (In:Out) of the outgoing feeds in feeder-stats.pl
# on made-up log lines.  Usage: sh test-ratio.sh [path/to/feeder-stats.pl]
# Needs perl with Math::BigFloat; no news server, no network.
LC_ALL=C; export LC_ALL	# the fixtures use English month names, as syslog does
PL=${1:-$(dirname "$0")/feeder-stats.pl}
T=$(mktemp -d "${TMPDIR:-/tmp}/fstest.XXXXXX") || exit 2
trap 'rm -rf "$T"' EXIT
fail=0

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

mkdir "$T/cfg" "$T/www" "$T/top"
# two hosts of one peer have different names; site-text and site-bin are two
# feeds of one site, so both have the same path name and Top1000 rank
cat > "$T/cfg/dnewsfeeds" <<'EOF'
label twohosts
    inhost	send.two.example
    inhost	192.0.2.0/28
    hostname	take.two.example
end
label site-text
    inhost	text.site.example
    hostname	text.site.example
    alias	site.example
end
label site-bin
    inhost	bin.site.example
    hostname	bin.site.example
    alias	site.example
end
label gives
    host	gives.example
end
label takes
    host	takes.example
end
label silent
    host	silent.example
end
label refuses
    host	refuses.example
end
label Case
    inhost	from.case.example
end
label case
    hostname	to.case.example
end
label same-in
    inhost	same.example
end
label same-out
    hostname	same.example
end
EOF
: > "$T/cfg/diablo.hosts"
{
	printf '\tRank\tWeight\tPathname\n========================================\n'
	printf '\t1\t9.0\tsite.example\n'
	i=2; while [ $i -le 12 ]; do printf '\t%d\t1.0\tfiller%d.example.org\n' $i $i; i=$((i + 1)); done
} > "$T/top/current"

D=$(date +%Y%m%d)
TS=$(date '+%b %e %H:%M:%S')
came() {	# came HOST ARTICLES KB-PER-ARTICLE REJECTED-KB
	echo "$TS news diablo[100]: $1 secs=60 ihave=0 chk=5000 takethis=$2 rec=$2 acc=$2 ref=0 precom=0 postcom=0 his=0 badmsgid=0 ifilthash=0 rej=1 ctl=0 spam=0 err=0 recbytes=$(($2 * $3 * 1024)) accbytes=$(($2 * $3 * 1024)) rejbytes=$(($4 * 1024)) (1/sec)"
}
went() {	# went HOST LABEL ARTICLES KB-PER-ARTICLE REJECTED
	echo "$TS news dnewslink[200]: $1:/news/dqueue/$2.S00001 final secs=60 acc=$3 dup=0 rej=$5 tot=$3 bytes=$(($3 * $4 * 1024)) (1/min) avpend=1.0 x"
}
{
	came send.two.example 60 1 10;	came 192.0.2.5 40 1 10
	went take.two.example twohosts 270 2 20		# volume 100:540, rejected 20:40
	came text.site.example 100 1 0;	went text.site.example site-text 50 1 0
	came bin.site.example 1000 1 0;	went bin.site.example site-bin 500 1 0
	came gives.example 640 1 0;	went gives.example gives 100 1 0
	came takes.example 20 1 0;	went takes.example takes 1000 1 0
	came silent.example 0 1 0;	went silent.example silent 7 1 0
	came refuses.example 5 1 50;	went refuses.example refuses 0 1 500
	came from.case.example 100 1 0;	went to.case.example case 50 1 0
	came Upper.example 10 1 0;	went upper.example gone 30 1 0
	came same.example 10 1 0;		went same.example same-out 10 1 0
	came nolabel.example 30 1 0;	went nolabel.example gone 45 1 0
} > "$T/news.notice"

run() {	# run OUTFILE [options]
	o=$1; shift
	perl "$PL" -T "$T/top" -d "$D" -C "$T/cfg" -l "$T/news.notice" -o "$o" -w "$T/www" "$@" > "$T/stdout" 2>&1 ||
		{ echo "FAIL: feeder-stats.pl failed"; cat "$T/stdout"; exit 1; }
}
want() {	# want FILE TABLE ROW RATIO
	got=$(awk -v t="^$2\\\\. " -v r="$3" '
		/^[0-9]+\. Summary/ { on = ($0 ~ t) }
		on && (r == "total" ? /^        +[0-9]/ : $1 == r) { n++; v = substr($0, length($0) - 13) }
		END { print (n == 1 ? v : (n + 0) " rows") }' "$1" | sed 's/^ *//')
	[ "$got" = "$4" ] || { echo "FAIL: $(basename "$1") table $2, $3: '$got', wanted '$4'"; fail=1; }
}

run "$T/plain" -t
run "$T/label" -t -L
for f in plain label; do
	two=take.two.example text=text.site.example bin=bin.site.example
	gives=gives.example takes=takes.example silent=silent.example
	[ $f = plain ] || { two=twohosts text=site-text bin=site-bin gives=gives takes=takes silent=silent; }
	want "$T/$f" 5 $two '1 : 2.7'		# 100 in, 270 out
	want "$T/$f" 6 $two '1 : 5.4'
	want "$T/$f" 7 $two '1 : 2'
	want "$T/$f" 5 $text '2 : 1'		# not the numbers of the other feed
	want "$T/$f" 5 $bin '2 : 1'
	want "$T/$f" 5 $gives '6.4 : 1'
	want "$T/$f" 5 $takes '1 : 50'
	want "$T/$f" 5 $silent 'out only'
	want "$T/$f" 7 $gives ''		# nothing rejected on both sides
	want "$T/$f" 5 total '1 : 1'		# 2015 in, 2062 out
	want "$T/$f" 6 total '1 : 1.2'		# 2015 in, 2332 out
	want "$T/$f" 7 total '1.8 : 1'		# 70 in, 40 out, all from two peers
done
for f in plain:refuses.example label:refuses; do
	want "$T/${f%%:*}" 7 "${f#*:}" ''	# it rejected all: no estimate
done
want "$T/plain" 5 same.example '1 : 1'		# two labels, one host name
want "$T/plain" 5 nolabel.example '1 : 1.5'	# in no label at all
want "$T/plain" 5 upper.example '1 : 3'		# host names: any case
want "$T/plain" 5 to.case.example 'out only'	# labels: Case is not case
want "$T/label" 5 case 'out only'
want "$T/label" 5 same-out 'out only'
want "$T/label" 5 nosuchfeed '0 rows'

run "$T/html"
for r in '1&nbsp;:&nbsp;2.7</td>' '<b>1&nbsp;:&nbsp;1</b>' '&hellip;</td>' '>Ratio (In:Out)</th>'; do
	grep -q -- "$r" "$T/html" || { echo "FAIL: html has no $r"; fail=1; }
done
grep -q '#1</td>' "$T/html" || { echo "FAIL: the Top1000 rank is gone"; fail=1; }

# An old log line without a size for the rejected articles: no estimate, which
# is not the same as nothing rejected.
rejlog() {	# rejlog REJECTED
	echo "$TS news diablo[100]: gives.example secs=60 ihave=0 chk=20 rec=20 rej=$1 predup=0 posdup=0 pcoll=0 spam=0 err=0 added=0 bytes=0 (1/sec)"
	went gives.example gives 1 1 2
}
rejlog 20 > "$T/news.notice"
run "$T/unknown" -t
want "$T/unknown" 7 gives.example ''
want "$T/unknown" 7 total ''
rejlog 0 > "$T/news.notice"
run "$T/zero" -t
want "$T/zero" 7 gives.example 'out only'
want "$T/zero" 7 total 'out only'

if [ $fail = 0 ]; then echo "ok: feeder-stats ratio"; else exit 1; fi
