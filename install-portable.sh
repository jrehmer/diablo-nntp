#!/bin/sh
# Shared installer for GNU Make and BSD Make. Run from the source root.
set -eu

mode=${1:?usage: install-portable.sh install|bininstall|uninstall|show-owners|set-owners}
prefix=${2:-/news}
destdir=${3:-}
owner=${4:-news}
group=${5:-news}
make=${6:-make}		# the make the admin runs, for the messages
make=${make##*/}
ownervar=${7:-INSTALL_OWNER}	# its variable for the owner

case "$mode" in install|bininstall|uninstall|show-owners|set-owners) ;; *) echo "Unknown action: $mode" >&2; exit 2 ;; esac
case "$prefix" in /*) ;; *) echo "PREFIX must be absolute" >&2; exit 2 ;; esac
case "$prefix" in /) echo "PREFIX must not be /" >&2; exit 2 ;; esac
case "$mode:$destdir" in show-owners:?*|set-owners:?*)
    echo "$mode does not work with DESTDIR: it is only for an installed site.  Nothing was changed.  Run it again without DESTDIR." >&2
    exit 2 ;;
esac
case "$destdir" in ''|/*) ;; *) echo "DESTDIR must be absolute" >&2; exit 2 ;; esac
prefix=${prefix%/}
destdir=${destdir%/}
root="${destdir}${prefix}"
# yes if root works on a live site: only then does it matter who else can change the paths
asroot=no
[ -n "$destdir" ] || [ "$(id -u)" -ne 0 ] || asroot=yes
os=$(uname) lsacl=ls noacl="setfacl -b"	# noacl: the command that removes an ACL
[ "$os" != SunOS ] || lsacl=/usr/bin/ls noacl="/usr/bin/chmod A-"	# the ls of GNU does not show ACLs there

# Configuration files installed from samples/ (dactive.kp is handled apart).
CONFIG_FILES="dcontrol.ctl dexpire.ctl diablo.config distrib.pats dnewsfeeds \
    dreader.access dserver.hosts dspool.ctl moderators"

# Programs that earlier versions built and this one no longer does.  A build
# tree that built an earlier version still has them in dbin/ (a checkout and
# make leave them there), so they are not installed from there, and uninstall
# leaves a copy that an earlier install put in place.
REMOVED_PROGS="diconvhist"

# Scripts in adm/ of earlier versions that this one no longer has.
REMOVED_ADM="rc.news biweekly.atrim.dexpire old.biweekly.atrim.dexpire"

# The directories that the installer manages, each one after the directory it is in.
MANAGED_DIRS="dbin samples samples/adm samples/archive samples/feeder samples/feeder+reader samples/reader \
    samples/init samples/init/systemd samples/init/freebsd samples/init/smf samples/init/sysv \
    adm man man/man5 man/man8"

if [ -z "$destdir" ] && [ "$mode" != uninstall ]; then
    [ -d "$root" ] || { echo "Missing installation directory: $root (create it first)" >&2; exit 1; }
    id "$owner" >/dev/null 2>&1 || { echo "Missing installation user: $owner" >&2; exit 1; }
    if command -v getent >/dev/null 2>&1; then
        getent group "$group" >/dev/null 2>&1 || { echo "Missing installation group: $group" >&2; exit 1; }
    fi
fi

# The files that the installer manages (programs, scripts, samples, manual pages) are
# owned by root.  The home directory is owned by root too and has the sticky bit, so that
# news can create files in it.  Data and configuration files are owned by news (owner).  A site set up by
# an earlier version is changed only when the admin agrees (see OWNERS).  In every
# case a new file or directory gets the owner of the directory it is made in.

# ownerof <path>: the name of its owner; nothing for a path that is not there.
ownerof() { ls -ld "$1" 2>/dev/null | awk '{ print $3; exit }'; }
# set_owner <path> [owner]: owner is that of its directory unless given.  With -h, so
# that a symbolic link is never followed.  Owner and group in one call: news can rename the
# path as soon as it owns it.
set_owner() {
    if [ -z "$destdir" ]; then
	chown -h "${2:-$(ownerof "$(dirname "$1")/.")}:$group" "$1"
    fi
}

# closed <path>: yes for a directory of root that nobody else can write to, sticky if others can
# but it has the sticky bit (they cannot rename or remove what root owns in it), acl if it has an
# ACL (ls shows a "+"), whose rights the mode does not show, no for all else, also a symbolic link.
closed() {
    LC_ALL=C $lsacl -ldn "$1" 2>/dev/null | awk '
	NR == 1 && /^d/ {
	    if ($1 ~ /[+]$/) is = "acl"
	    else if ($3 == 0) is = ($1 !~ /^d....w/ && $1 !~ /^d.......w/) ? "yes" : ($1 ~ /^.........[tT]/) ? "sticky" : ""
	}
	END { if (is == "") is = "no"; print is }'
}
# rootpath look|check <symbolic link>: prints the directory it leads to.  Status 1, and prints the
# first directory or link on the way instead, if others than root can change that.  With look, the
# directories that set-owners gives to root are passed over.  What is above the home directory
# is not looked at, unless a symbolic link leads there.
rootpath() (
    home=$(cd "$root" && pwd -P) at="" left=$2 n=0 later=""
    case $2 in "$root"/*) at=$home left=${2#"$root"} ;; esac
    [ "$1" = check ] || for d in "" $MANAGED_DIRS; do later=$later$nl$home${d:+/$d}$nl; done
    while :; do
	left=${left#"${left%%[!/]*}"}
	[ -n "$left" ] || { printf '%s\n' "${at:-/}"; exit 0; }
	name=${left%%/*}
	left=${left#"$name"}
	case $(closed "${at:-/}") in yes|sticky) ;; *)
	    case $later in *"$nl${at:-/}$nl"*) ;; *) printf '%s\n' "${at:-/}"; exit 1 ;; esac ;;
	esac
	case $name in .) continue ;; ..) at=${at%/*}; continue ;; esac
	if [ -L "$at/$name" ]; then
	    n=$((n + 1))
	    LC_ALL=C ls -ldn "$at/$name" | awk 'NR == 1 && $2 == 1 && $3 == 0 { ok = 1 } END { exit !ok }' && [ $n -lt 20 ] ||
		{ printf '%s\n' "$at/$name"; exit 1; }
	    left=$(readlink "$at/$name")/$left
	    case $left in /*) at="" ;; esac
	else
	    at=$at/$name
	fi
    done
)
# managed_dirs look|check [dir]: goes over the home directory and the managed directories in it, or
# over one.  Status 1, after a message, for what the admin has to correct: a symbolic link that
# others than root can change, a directory with an ACL, something that is no directory.  With
# check also status 2, and the path in $wrong, for a directory that set-owners has to change.
managed_dirs() {
    for md in ${2:-. $MANAGED_DIRS}; do
	wrong=$root/$md
	[ "$md" != . ] || wrong=$root
	at=$wrong
	if [ -L "$wrong" ]; then
	    at=$(rootpath "$1" "$wrong") || {
		echo "Stopped: $wrong is a symbolic link, and others than root can change where it leads: look at $at.  If you do not know it, find out who made it.  If it is yours: root must own it (chown -h root $at).  If it is a directory, nobody else may write to it (chmod go-w $at) and it must have no ACL ($noacl $at).  If it is a symbolic link, it must have only one hard link." >&2
		return 1
	    }
	elif [ ! -e "$wrong" ]; then
	    continue
	fi
	is=$(closed "$at") fix=$noacl
	# a default ACL on UFS, which ls does not show
	[ "$os" != FreeBSD ] || [ -z "$(getfacl -dq "$at" 2>/dev/null)" ] || is=acl fix="setfacl -k"
	if [ ! -d "$at" ]; then
	    echo "Stopped: $wrong is not a directory.  Look at it, and rename or remove it." >&2
	    return 1
	elif [ "$is" = acl ]; then
	    echo "Stopped: $at has an ACL, which can give others the right to write to it or to new files in it.  Look at it, then remove it as root: $fix $at" >&2
	    return 1
	fi
	case $1:$is:$md in look:*|*:yes:*|*:sticky:.) ;; *) return 2 ;; esac
    done
}
# must_be_ready <what was not done>: stops if root cannot work in the site yet.
must_be_ready() {
    managed_dirs check && return 0
    [ $? = 1 ] || echo "$1  Others than root can change $wrong.  Run this first, as root: $(later)" >&2
    exit 1
}

# make_dir <dir> [mode]: a directory the installer manages (programs, samples,
# manual pages): created if missing, and always set to mode and group.
make_dir() {
    if [ ! -d "$1" ]; then (umask 022; mkdir ${destdir:+-p} "$1"); set_owner "$1"; fi
    if [ $asroot = yes ] && ! managed_dirs check "${1#"$root/"}"; then
	echo "Stopped: $1 has changed during the installation.  Look at it, then run this again." >&2
	exit 1
    fi
    chmod "${2:-755}" "$1"
    [ -n "$destdir" ] || chgrp "$group" "$1/."
}
# make_data_dir <dir> [mode]: an operational directory (spool, queue, the home
# directory, logs): created with mode and owner when it is missing, and left
# as the admin has it when it exists (a mount point, a mode or owner chosen
# for it).  The one exception is the private mode 750 (log, run): an existing
# directory is only closed to others (o-rwx), never opened, never given a new
# owner.
make_data_dir() {
    if [ ! -d "$1" ]; then
	if [ $asroot = yes ]; then
	    at=${1%/*}
	    [ ! -L "$at" ] || at=$(rootpath check "$at") || :
	    case $(closed "$at") in yes|sticky) ;; *)
		echo "NOTE: $1 is missing.  Root does not create it, because others than root can change $at.  Run this as the user $owner: mkdir $1" >&2
		return 0 ;;
	    esac
	fi
	if [ "${2:-755}" = 750 ]; then (umask 027; mkdir ${destdir:+-p} "$1"); else (umask 022; mkdir ${destdir:+-p} "$1"); fi
	set_owner "$1" "$owner"
    elif [ "${2:-755}" = 750 ]; then
	# from inside.  If it is a symbolic link, only when the directory it leads to is
	# owned by news.
	(
	    cd "$1" || exit 1
	    if [ "$(pwd -P)" = "$(cd "$root" && pwd -P)/${1##*/}" ] || [ "$(ownerof .)" = "$owner" ]; then
		chmod o-rwx .
	    fi
	)
    fi
}
# scan <find arguments>: print the paths find lists.  Called in a command
# substitution (never as the left side of a pipe), so that a find that fails
# stops the installer instead of being hidden by the loop that reads its output.
scan() {
    scan_out=$(find "$@" -print) || { echo "install-portable.sh: find $* failed" >&2; exit 1; }
    [ -z "$scan_out" ] || printf '%s\n' "$scan_out"
}
# removed_prog <dbin/name>: name is in REMOVED_PROGS.
removed_prog() {
    for rp in $REMOVED_PROGS; do
        [ "${1##*/}" = "$rp" ] && return 0
    done
    return 1
}
# private_dir <dir>: makes a directory of root with mode 700 for new files.
private_dir() {
    mkdir -m 700 "$1" || {
	[ -z "$(ownerof "$1")" ] || echo "$1 is in the way.  It is owned by $(ownerof "$1").  Look at it, remove it, and run this again." >&2
	return 1
    }
}
# copy_file <source> <destination> <mode> [owner]: owner as for set_owner.  The
# temporary file is always a new one (set -C), never the target of a symbolic link; it is
# renamed over the destination last, so what was there stays until the copy is whole.
# Root makes it in a private directory beside the destination.  With - as the source, the
# content is the standard input, and a file that is there is not replaced.
# A subshell keeps helper variables from changing the caller's source and
# destination (notably before printing the path of an adm replacement).
copy_file() (
    src=$1 dst=$2 mode_bits=$3 dir=""
    tmp="${dst}.new.$$" to=$dst
    if [ $asroot = yes ]; then
	private_dir "${dst%/*}/.owners.new" || exit 1
	dir=${dst%/*}/.owners.new tmp=${dst%/*}/.owners.new/${dst##*/} to=${dst%/*}/.
    fi
    rm -f "$tmp"
    trap 'rm -f "$tmp"; [ -z "$dir" ] || rmdir "$dir"' 0
    (umask 077; set -C; cat "$src" > "$tmp") || exit 1
    chmod "$mode_bits" "$tmp" && set_owner "$tmp" "${4:-$(ownerof "${dst%/*}/.")}" || exit 1
    [ "$src" != "$dst" ] || touch -r "$src" "$tmp"
    if [ "$src" = - ]; then ln "$tmp" "$to"; exit; fi
    # settings: the new file is on the disk before the old one goes
    if [ "$to" = "$root/." ] && [ -s "$dst" ]; then sync; fi
    mv -f "$tmp" "$to"
)

# OWNERS
#
# A site that an earlier version has set up: what differs from the owners described
# above is shown to the admin as a list, and changed only when the admin agrees.
nl='
'
changes=""	# "<mode, - to keep it, or new> <path>", one line for each path to change
listing=""	# the lines of the list the admin sees
asked=""	# not empty when the admin is asked after the list
foreign=""	# what is in dbin and adm and not from us
hints=""	# what the admin should look at before

line() { listing="$listing$(printf '  %-39s %-17s %s' "$1" "$2" "$3")$nl"; }
hint() { hints="$hints  * $1$nl"; }
# plain <text>: without control characters, for names and lines that are not ours.
plain() { printf '%s' "$1" | LC_ALL=C tr '\001-\037\177' '?'; }

# awk functions: digits(s), the permissions of an "ls -l" line as chmod takes them,
# and ours(m), the mode for a file that the installer manages: writable only by its
# owner, readable and executable by the group (news) where the owner can read and execute
# it, without a set-uid or set-gid bit.
awkmodes='
    function digits(s,   i, d, c, m, x) {
	for (i = 0; i < 3; i++) {
	    d = 0; c = substr(s, 4 + 3 * i, 1)
	    if (substr(s, 2 + 3 * i, 1) == "r") d += 4
	    if (substr(s, 3 + 3 * i, 1) == "w") d += 2
	    if (c == "x" || c == "s" || c == "t") d += 1
	    if (c != "x" && c != "-") x += (i == 0) ? 4 : (i == 1) ? 2 : 1
	    m = m d
	}
	return (x ? x : "") m
    }
    function ours(m,   n, u, g, o) {
	n = length(m); u = substr(m, n - 2, 1); g = substr(m, n - 1, 1); o = substr(m, n, 1)
	if (g % 4 >= 2) g -= 2
	if (o % 4 >= 2) o -= 2
	if (u >= 4 && g < 4) g += 4
	if (u % 2 == 1 && g % 2 == 0) g += 1
	return u g o
    }'
modeof() { LC_ALL=C ls -ld "$1" | awk "$awkmodes"' { print digits($1); exit }'; }
whose() { LC_ALL=C ls -ld "$1" | awk '{ print $3 ":" $4; exit }'; }

# one <path> <mode>: a path with a line of its own in the list.  A directory that has
# the set-gid bit (its files get its group) keeps it.
one() {
    now=$(whose "$1") m=$(modeof "$1") new=$2
    if [ -d "$1" ]; then
	case $m in [2367]???) case $new in ????) new=3${new#?} ;; *) new=2$new ;; esac ;; esac
    fi
    if [ "$now" != "root:$group" ] || [ "$m" != "$new" ]; then
	line "${1%/.}" "$now $m" "root:$group $new"
	changes="$changes$new $1$nl"
    fi
}
# directory <path>: a directory that the installer manages, mode 755.  If it is a
# symbolic link, the directory it leads to and the link must both be owned by root.
directory() {
    one "$1/." 755
    if [ -L "$1" ]; then
	now=$(whose "$1")
	[ "${now%%:*}" = root ] || { line "$1 (symbolic link)" "$now" "root:$group"; changes="$changes- $1$nl"; }
	links="$links$1$nl"
    fi
}
# many <label> <path>...: paths that change in the same way are one line together;
# @D@ and @F@ in the label are the numbers of directories and files.  Directories
# get 755, as at each install; for files see ours() above.
many() {
    label=$1
    shift
    [ $# -gt 0 ] || return 0
    # "C <mode> <path>" for each path to change, "L <dirs>|<files>|<now>|<after>"
    found=$(LC_ALL=C ls -ld "$@" | awk "$awkmodes"'
	{
	    who = $3 ":" $4; mode = digits($1); isdir = ($1 ~ /^d/)
	    new = isdir ? "755" : ours(mode)
	    if (isdir && length(mode) == 4 && substr(mode, 1, 1) == "2") new = "2755"
	    if (who == want && mode "" == new "") next
	    path = $0
	    for (i = 1; i <= 8; i++) sub(/^[^ ]+ +/, "", path)
	    print "C " new " " path
	    k = (mode "" == new "") ? who "|" want : who " " mode "|" want " " new
	    if (!(k in d)) { kind[++n] = k; d[k] = f[k] = 0 }
	    if (isdir) d[k]++; else f[k]++
	}
	END { for (i = 1; i <= n; i++) print "L " d[kind[i]] "|" f[kind[i]] "|" kind[i] }
    ' want="root:$group" -)
    [ -n "$found" ] || return 0
    changes="$changes$(printf '%s\n' "$found" | sed -n 's/^C //p')$nl"
    while IFS='|' read -r d f before after; do
	line "$(printf '%s\n' "$label" | sed "s/@D@/$d/; s/@F@/$f/")" "$before" "$after"
    done <<END
$(printf '%s\n' "$found" | sed -n 's/^L //p')
END
}

# ours dbin|adm <name>: a file that this or an earlier version has installed.
ours() {
    case $1 in
	dbin) [ "$2" = dreaderd ] || [ -f "util/$2.c" ] || [ -f "sup/$2.c" ] || [ -f "dbin/$2" ] || removed_prog "$2" ;;
	adm) case " $REMOVED_ADM " in *" ${2%.new} "*) return 0 ;; esac
	    [ -f "samples/adm/${2%.new}" ] ;;
    esac
}

# compare: look at the installation, fill $changes, $listing and $foreign.
compare() {
    changes="" listing="" foreign="" links=""
    m=$(modeof "$root/.")
    m=${m#"${m%?}"}
    case $m in [2367]) m=$((m - 2)) ;; esac
    one "$root/." "177$m"
    # The settings of diablo-ctl must be owned by root and readable by news.  They are
    # the first change after the home directory, and the last line of the list.
    f=$root/diablo-ctl.conf; shown=$listing; listing=""
    if [ -L "$f" ] || { [ -e "$f" ] && [ ! -f "$f" ]; }; then
	label="not a regular file"; [ ! -L "$f" ] || label="symbolic link"
	[ "$(ownerof "$f")" = root ] || { line "$f ($label)" "$(whose "$f")" "root:$group"; changes="$changes- $f$nl"; }
    elif [ -f "$f" ]; then
	m=$(modeof "$f")
	readable=no
	case $m in *[4567]) readable=yes ;; *[4567]?) [ "$(whose "$f")" != "root:$group" ] || readable=yes ;; esac
	case $m in *[2367]|*[2367]?) readable=no ;; esac	# others can write to it
	[ "$(ownerof "$f")" = root ] && [ $readable = yes ] || one "$f" 640
    else
	line "$f" "does not exist" "root:$group 640"
	changes="${changes}new $f$nl"
    fi
    settings=$listing; listing=$shown
    for dir in dbin adm; do
	[ -d "$root/$dir" ] || continue
	directory "$root/$dir"
	set --
	for f in "$root/$dir"/* "$root/$dir"/.[!.]*; do
	    if [ -f "$f" ] && [ ! -L "$f" ] && ours "$dir" "${f##*/}"; then
		set -- "$@" "$f"
	    elif [ -e "$f" ] || [ -L "$f" ]; then
		label=$(plain "$f"); [ -d "$f" ] && [ ! -L "$f" ] && label="$label (directory)"
		foreign="$foreign$(printf '  %-39s %s' "$label" "$(whose "$f") $(modeof "$f")")$nl"
	    fi
	done
	case $dir in
	    dbin) many "$root/dbin, @F@ programs" "$@" ;;
	    adm) many "$root/adm, @F@ scripts and settings" "$@" ;;
	esac
    done
    for dir in samples man; do
	[ -d "$root/$dir" ] || continue
	case $dir in
	    samples) names=$(scan samples -type d; scan samples -type f) ;;
	    man) names="man${nl}man/man5${nl}man/man8$nl$(scan man -type f | sed -n 's,.*/\(.*\.\([58]\)\)$,man/man\2/\1,p')" ;;
	esac
	set --
	oldifs=$IFS; IFS=$nl; set -f
	for f in $names; do
	    if [ ! -L "$root/$f" ]; then
		[ ! -e "$root/$f" ] || set -- "$@" "$root/$f"
	    elif [ -d "$root/$f" ]; then	# as in directory()
		case " $MANAGED_DIRS " in *" $f "*) set -- "$@" "$root/$f/." ;; esac
	    fi
	done
	IFS=$oldifs; set +f
	many "$root/$dir, @D@ directories, @F@ files" "$@"
    done
    listing="$listing$settings"
}

# same <file> <file>: true if they have the same contents.  Not with cmp: a small system
# may not have it.
same() { sum1=$(cksum < "$1") && sum2=$(cksum < "$2") && [ "$sum1" = "$sum2" ]; }

# look_first: what may stop working, or stays open, after the change.
look_first() {
    hints=""
    writes=$( { crontab -u "$owner" -l 2>/dev/null || crontab -l "$owner" 2>/dev/null; } | awk '
	/^[ \t]*#/ { next }
	{ s = $0
	  while ((i = index(s, ">")) > 0) {
	      s = substr(s, i + 1); sub(/^[>|& \t"]*/, "", s)
	      for (d = 1; d <= 2; d++) {
		  dir = p "/" (d == 1 ? "adm" : "dbin")
		  if (index(s, dir "/") == 1) { print dir "|" $0; next }
	      }
	  } }' p="$root" -) || writes=""
    while IFS='|' read -r dir entry; do
	[ -z "$dir" ] || hint "This line in the crontab of user $owner writes into $dir and will fail:$nl      $(plain "$entry")"
    done <<END
$writes
END
    home=$( { getent passwd "$owner" 2>/dev/null || grep "^$owner:" /etc/passwd; } | cut -d: -f6)
    if [ -n "$home" ] && [ -f "$home/.ssh/authorized_keys" ] &&
	[ "$(cd "$home" 2>/dev/null && pwd -P)" = "$(cd "$root" && pwd -P)" ]; then
	hint "$owner logs in with an ssh key, and its home is $root.  sshd will refuse the$nl    key, because the group $group can write to $root."
    fi
    gid=$( { getent group "$group" 2>/dev/null || grep "^$group:" /etc/group; } | cut -d: -f3)
    members=$( { { getent group "$group" 2>/dev/null || grep "^$group:" /etc/group; } | cut -d: -f4 | tr ',' '\n'
	{ getent passwd 2>/dev/null || cat /etc/passwd; } | awk -F: '$4 == g { print $1 }' g="$gid" -; } |
	sort -u | sed "/^$owner\$/d; /^\$/d" | tr '\n' ' ')
    [ -z "$members" ] ||
	hint "These accounts are in the group $group and could create files in $root: ${members% }"
    for f in "$root"/log/*.log "$root"/dhistory "$root"/dhistory.* "$root"/dactive.kp "$root"/dhosts.cache "$root"/cache.* \
	"$root"/feedstats "$root"/pcommit.cache "$root"/spam.*.cache "$root"/dexpover.dat "$root"/.*lock "$root"/.dexpireover; do
	if [ -f "$f" ] && [ ! -L "$f" ] && [ "$(ownerof "$f")" = root ]; then
	    hint "$f is owned by root, so the daemons cannot write to it.$nl    If a cron job of root uses it, run that job as $owner first.  Then run:$nl      chown $owner:$group $f"
	fi
    done
    # Linux: with 2, only its owner can open a file there with O_CREAT, not even root
    if [ "$(cat /proc/sys/fs/protected_regular 2>/dev/null)" = 2 ]; then
	hint "On this system root can then no longer open some files that are owned by $owner in $root:$nl    Linux refuses that (fs.protected_regular is 2).  Some of Diablo's programs and scripts then$nl    fail when root runs them.  Run them as $owner, also from cron.  Root can also no longer save$nl    the settings files with some editors, nor add to them with >>.  Edit them as $owner."
    fi
    oldifs=$IFS; IFS=$nl
    for f in $links; do
	hint "$f is a symbolic link to $(plain "$(readlink "$f")").$nl    The directory that contains $(plain "$(readlink "$f")") must also be owned by root."
    done
    IFS=$oldifs
    # only when it has more than comments
    f=$root/diablo-ctl.conf
    if [ -f "$f" ] && [ ! -L "$f" ] && [ -n "$(sed '/^[[:space:]]*#/d; /^[[:space:]]*$/d' "$f" 2>/dev/null)" ]; then
	hint "$f exists.  Check its contents${asked:+ before you answer}."
    fi
    if [ -f "$root/adm/diablo-ctl" ] && ! same samples/adm/diablo-ctl "$root/adm/diablo-ctl"; then
	hint "$root/adm/diablo-ctl is not the new version.  Move diablo-ctl.new over it:$nl    only the new one checks who can change diablo-ctl.conf."
    fi
}

print_list() {
    look_first
    cat <<END
Since Diablo 7.0.1 the programs, the scripts and $root itself are owned by root,
so that root starts only files that nobody else can change.  This site still has
the owners of an earlier version.  These changes would be made:

$(printf '  %-39s %-17s %s' '' now after)
$listing
After that only root can edit the scripts in $root/adm and install Diablo.  The
daemons and the cron jobs of $owner work as before: they can create files in
$root and replace their own.  Your data, your other configuration files and the
running daemons are not touched.
END
    [ -z "$foreign" ] || printf '\n%s\n%s' "Not from Diablo, so not changed.  Please decide about them yourself:" "$foreign"
    [ -z "$hints" ] || printf '\n%s\n%s' "Please look at this first:" "$hints"
    echo
}

# later: the command that makes the changes.
later() {
    c="$make set-owners"
    [ "$prefix" = /news ] || c="$c PREFIX=$prefix"
    [ "$owner" = news ] || c="$c $ownervar=$owner"
    [ "$group" = news ] || [ "$owner" = news ] || c="$c INSTALL_GROUP=$group"	# see group_ok
    echo "$c"
}

# group_ok: news can write to the home directory as a member of its group.  Daemons that
# root starts, and all that diablo-ctl runs as news, are only in the group news.
# group_ok [end of the message]
group_ok() {
    end=${1:-Nothing was changed.}
    if [ "$owner" = news ] && [ "$group" != news ]; then
	echo "INSTALL_GROUP is $group.  The daemons run in the group news, so they could not create files in $root.  $end  Use INSTALL_GROUP=news."
	return 1
    fi
    case " $(id -Gn "$owner" 2>/dev/null) " in *" $group "*) return 0 ;; esac
    echo "Not possible: the account $owner is not in the group $group.  $end"
    return 1
}

# remove_left: what an interrupted run has left, also one of 7.0.1 (.own.new, file and copy).  Only
# when root owns it.  The file that a copy was for is still in its place.
remove_left() {
    for d in . $MANAGED_DIRS; do
	d=$root/$d
	[ "$(ownerof "$d/.own.new")" != root ] || rm -f "$d/.own.new" || :
	[ -d "$d/.owners.new" ] && [ ! -L "$d/.owners.new" ] && [ "$(ownerof "$d/.owners.new")" = root ] || continue
	if [ "$d" = "$root/." ]; then
	    for f in $CONFIG_FILES dactive.kp diablo-ctl.conf file copy; do rm -f "$d/.owners.new/$f"; done
	    for f in spool/news spool/group spool/cache spool; do [ ! -d "$d/.owners.new/$f" ] || rmdir "$d/.owners.new/$f" || :; done
	else
	    rm -f "$d/.owners.new"/*
	fi
	rmdir "$d/.owners.new" || :
    done
}

# own_file <file> <mode>: replaces a file by a copy that is owned by root.  A new copy has no
# other hard link and no set-uid bit, and no process has it open.  When this is interrupted,
# the file is there as it was, and the next run removes what is left.  A file that root
# owns already stays if the copy would give its group more rights, and so does a file of
# somebody else than news and root.  What fails is said on the standard output.
own_file() (
    exec 2>&1
    f=$1 m=$2
    set -f
    set -- $(LC_ALL=C ls -ld "$f")
    case ${1:-} in -*) ;; *) echo "not a regular file"; exit 1 ;; esac
    [ "$2" = 1 ] || { echo "it has more than one hard link"; exit 1; }
    if [ "$3" != "$owner" ] && [ "$3" != root ]; then
	echo "it is owned by $3, not by $owner or root.  Look at it"
	exit 1
    elif [ "$3" = root ]; then
	was=$(modeof "$f") new=${m%?}
	[ "$4" != "$group" ] || was=${was%?}
	if [ $((${new#"${new%?}"} & ~${was#"${was%?}"})) -ne 0 ]; then
	    echo "root owns it already, and the group $group would get more rights.  Look at it.  If it belongs to Diablo, run: chown root:$group $f; chmod $m $f"
	    exit 1
	fi
    fi
    copy_file "$f" "$f" "$m" root
)

# new_settings: create diablo-ctl.conf without any settings.  It never replaces a file (see copy_file).
new_settings() (
    copy_file - "$root/diablo-ctl.conf" 640 root 2>&1 <<END
# Settings for diablo-ctl.  $prefix/samples/adm/diablo-ctl.conf shows the settings
# that you can use here.  diablo-ctl uses its defaults for all others.
# This file must be owned by root and readable by the group $group.  Keep it, even if
# it has no settings.
END
)

# change_owners: make the changes of $changes, and look again.  The home directory
# comes first, then each directory before its files.
change_owners() {
    remove_left
    failed=""
    while read -r m f; do
	[ -n "$f" ] || continue
	if [ "$m" = new ]; then
	    err=$(new_settings) || failed="$failed Failed: $f: $err$nl"
	elif [ -f "$f" ] && [ ! -L "$f" ]; then
	    err=$(own_file "$f" "$m") || failed="$failed Failed: $f: $err$nl"
	else
	    # the home directory gets its owner last, so that news can create files in it all the time
	    err=$( { if [ "$f" = "$root/." ]; then chgrp "$group" "$f" && chmod "$m" "$f"; fi &&
		chown -h root "$f" && chgrp -h "$group" "$f" &&
		if [ "$m" != - ] && [ ! -L "$f" ]; then chmod "$m" "$f"; fi; } 2>&1) ||
		failed="$failed Failed: ${f%/.}: $err$nl"
	fi
    done <<END
$changes
END
    compare
    [ -n "$failed$changes" ] || return 0
    if [ -n "$failed" ]; then
	printf 'Not everything was changed. %s' "$failed"
    else
	printf 'Not everything was changed.  These changes are still missing:\n%s' "$listing"
    fi
    return 1
}

# nothing_runs <text>: true if ps shows that no process has news as its real or effective user.  Else says
# what to do, after the text.  By number; the ps of busybox knows only names.  The list must
# have this process too, or ps does not show what is needed.
nothing_runs() {
    number=$(id -u "$owner")
    who=$number self=0
    [ "$number" != 0 ] || return 0
    list=$(ps -A -o pid,uid,ruid,args 2>/dev/null) || { who=$owner self=root; list=$(ps -A -o pid,user,ruser,args 2>/dev/null); } || list=""
    running=$(printf '%s\n' "$list" | LC_ALL=C tr '\001-\011\013-\037\177' '?' | awk '
	$1 == shell && $2 == self { ok = 1 }
	$2 == who || $3 == who { pid = $1; sub(/^ *[^ ]+ +[^ ]+ +[^ ]+ */, ""); print "  " pid " " $0 }
	END { exit !ok }' who="$who" self="$self" shell=$$ -) || {
	echo "$1  ps does not show which processes are running.  This command must list process $$ with the user number 0: ps -A -o pid,uid,ruid,args  Correct that, then run this again." >&2
	return 1
    }
    [ -n "$running" ] || return 0
    cat >&2 <<END
$1  These processes with the user number $number ($owner) are running:
$running
Processes in a container, jail or zone with this number count too.  A process shown as <defunct> has ended, but
its parent has not collected it: it goes away when you end the parent process.  Stop the daemons and take out
the crontab of $owner, see "Who owns the files" in INSTALL.  Then run this again.
END
    return 1
}
# migrate: change_owners for a site that is in use.  Nothing of news may run then.  The links and
# the list are from before this was so: look again, and stop if the admin has seen another list.
migrate() {
    incomplete="not all owners were changed: see above.  Run as root: $(later)"
    seen=$listing$foreign
    nothing_runs "Nothing was changed." && managed_dirs look || return 1
    compare
    if [ "$listing$foreign" != "$seen" ]; then
	echo "Nothing was changed.  The list is not the same any more.  Run this again and look at the new list." >&2
	return 1
    fi
    change_owners || return 1
    incomplete="it is not certain that nothing of $owner was running while the owners were changed: see above"
    nothing_runs "The owners are changed, but look at this and at the files." || return 1
    incomplete=""
}
# new_site: true if $changes has nothing but the home directory and a new diablo-ctl.conf.
new_site() {
    while read -r m f; do
	case $m:$f in :|new:*|*:"$root/.") ;; *) return 1 ;; esac
    done <<END
$changes
END
}
# installed: true if there is a site for show-owners and set-owners, or a part of one.
installed() {
    for f in dbin adm samples man; do
	[ -z "$(ownerof "$root/$f")" ] || return 0
    done
    case $(ownerof "$root/diablo-ctl.conf") in ''|root) return 1 ;; esac
}

show_owners() {
    managed_dirs look || return 1
    compare
    if [ -z "$changes" ]; then echo "The owners are as they should be: nothing to change."; return 0; fi
    print_list
    echo "To make these changes, run as root: $(later)"
}

set_owners() {
    [ "$(id -u)" -eq 0 ] || { echo "Run this as root: $(later)" >&2; return 1; }
    managed_dirs look || return 1
    if managed_dirs check; then remove_left; fi
    compare
    if [ -z "$changes" ]; then echo "The owners are as they should be: nothing to change."; return 0; fi
    # nobody may change a file after the admin has read the list
    nothing_runs "Nothing was changed." || return 1
    print_list
    group_ok || return 1
    migrate || return 1
    echo "Done: all owners and modes in the list are changed."
}

# owners_for_install: before anything is copied.  A new site gets the owners without
# a question; a site with other owners is asked about, at a terminal.
owners_for_install() {
    existing=no ready=no
    if [ -d "$root/dbin" ] || [ -d "$root/adm" ]; then existing=yes; fi
    if [ "$(id -u)" -eq 0 ]; then
	# before anything is made or changed
	[ "$(ownerof "$root/.")" != root ] || group_ok || exit 1
	managed_dirs look || exit 1
	if managed_dirs check; then ready=yes; remove_left; fi
    elif [ $existing = no ] && [ "$(ownerof "$root/.")" = root ]; then
	echo "$root is owned by root.  Run the installation as root." >&2
	exit 1
    fi
    # Without a question, as this changes no owner.
    f=$root/diablo-ctl.conf
    if [ $ready = yes ] && [ -k "$root/." ] && [ ! -e "$f" ] && [ ! -L "$f" ]; then
	err=$(new_settings) || { echo "Failed: $f: $err" >&2; exit 1; }
    fi
    compare
    new_site || existing=yes
    if [ -n "$changes" ]; then
	if [ "$(id -u)" -ne 0 ]; then
	    [ $existing = no ] || { print_list; echo "The owners stay as they are.  To change them later, run as root: $(later)"; }
	elif [ $existing = no ]; then
	    group_ok || exit 1
	    if [ $ready = yes ]; then change_owners; else migrate; fi || exit 1
	else
	    # as in set_owners
	    if [ -t 0 ] && [ -t 1 ] && nothing_runs "The owners stay as they are."; then asked=yes; fi
	    print_list
	    if ! group_ok "The owners were not changed."; then
		:
	    elif [ -n "$asked" ]; then
		printf 'Make these changes now? [y/N] '
		read -r answer || answer=""
		case $answer in
		    [Yy]|[Yy][Ee][Ss])
			if migrate; then echo "Done: all owners and modes in the list are changed."; fi ;;
		    *) echo "The owners stay as they are.  To change them later, run as root: $(later)" ;;
		esac
	    else
		{ [ -t 0 ] && [ -t 1 ]; } || echo "No terminal to ask at."
		echo "The owners stay as they are.  To make these changes, run as root: $(later)"
	    fi
	    echo
	fi
    fi
    [ $asroot = no ] || must_be_ready "Nothing was installed."
    if [ "$(id -u)" -ne 0 ] && [ "$(ownerof "$root/dbin/.")" = root ]; then
	echo "$root/dbin is owned by root.  Run the installation as root." >&2
	exit 1
    fi
}

case "$mode" in show-owners|set-owners)
    installed || { echo "Diablo is not installed in $root.  Nothing was changed." >&2; exit 1; } ;;
esac
case "$mode" in
    show-owners) show_owners; exit 0 ;;
    set-owners) set_owners; exit $? ;;
esac

if [ "$mode" != uninstall ]; then
    # The programs must have been built (make): an empty dbin/ is no install.
    built=""
    for src in dbin/*; do
        [ -f "$src" ] && ! removed_prog "$src" && { built=1; break; }
    done
    [ -n "$built" ] || { echo "No programs in dbin/: build first (make), then install" >&2; exit 1; }
    make_data_dir "$root"
    incomplete=""
    [ -n "$destdir" ] || owners_for_install
    for dir in $MANAGED_DIRS; do
        make_dir "$root/$dir"
    done
    # Operational directories: made when missing, never reset (see make_data_dir).
    if [ $asroot = yes ] && [ ! -e "$root/spool" ] && [ ! -L "$root/spool" ]; then
        # Complete before it is there: an interrupted run leaves no spool that is owned by root.
        private_dir "$root/.owners.new"
        (umask 022; cd "$root/.owners.new" && mkdir spool spool/news spool/group spool/cache && chown -R "$owner:$group" spool)
        mv -f "$root/.owners.new/spool" "$root/."
        rmdir "$root/.owners.new"
    fi
    for dir in dqueue spool spool/news spool/group spool/cache; do
        make_data_dir "$root/$dir"
    done
    # Logs and run files name clients and users: news user and group only.
    for dir in run log; do
        make_data_dir "$root/$dir" 750
    done
    for dir in dqueue spool spool/news spool/group spool/cache; do
        echo "NOTE: $root/$dir may require a dedicated mount point" >&2
    done
    # Configuration files are the admin's: real files, readable only by the
    # news user and group (dreader.access may hold secrets), never
    # overwritten.  Earlier installs symlinked them to samples/, which every
    # install replaces: turn such symlinks into real copies first, so a
    # reinstall can't change the configuration.
    kept=""
    for name in $CONFIG_FILES dactive.kp; do
        dst="$root/$name"
        if [ -L "$dst" ] && [ "$(readlink "$dst")" = "$prefix/samples/$name" ]; then
            # samples/ isn't replaced yet: this is the content in use now.
            # (Not from "$dst": the link is absolute, outside a DESTDIR stage.)
            # The copy is renamed over the link.
            if [ $asroot = yes ] && [ -z "$(LC_ALL=C ls -ld "$root/samples/$name" 2>/dev/null | awk '
                NR == 1 && /^-/ && $2 == 1 && ($3 == o || $3 == "root" && ($1 ~ /^.......r/ || $4 == g && $1 ~ /^....r/))' o="$owner" g="$group" -)" ]; then
                echo "Not changed: $dst is a symbolic link to $root/samples/$name, and that is not a regular file with only one hard link that belongs to $owner, or to root and $owner can read it.  Look at both, then replace $dst by a file with your settings." >&2
                kept="$kept $name"
                continue
            fi
            copy_file "$root/samples/$name" "$dst" 640 "$owner"
            echo "NOTE: $dst was a symlink to samples/$name; now a real file with the same content" >&2
        fi
    done
    for src in dbin/*; do
        [ -f "$src" ] || continue
        removed_prog "$src" && continue
        copy_file "$src" "$root/$src" 755
    done
    # Reference copies, read-only; scripts keep their execute bit.
    files=$(scan samples -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        # the settings of a configuration link that was not changed
        case " $kept " in *" ${src#samples/} "*) continue ;; esac
        if [ -x "$src" ]; then copy_file "$src" "$root/$src" 555; else copy_file "$src" "$root/$src" 444; fi
    done
    links=$(scan samples -type l)
    printf '%s\n' "$links" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        dst="$root/$src"
        [ -e "$dst" ] || [ -L "$dst" ] || ln -s "$(readlink "$src")" "$dst"
    done
    files=$(scan man -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        case "$src" in
            *.5) dst="$root/man/man5/${src##*/}" ;;
            *.8) dst="$root/man/man8/${src##*/}" ;;
            *) continue ;;
        esac
        copy_file "$src" "$dst" 644
    done
    if [ "$mode" = install ]; then
        for name in $CONFIG_FILES; do
            dst="$root/$name"
            if [ ! -e "$dst" ] && [ ! -L "$dst" ]; then
                copy_file "samples/$name" "$dst" 640 "$owner"
            elif [ -f "$dst" ] && [ -n "$(find "$dst" -perm -0004 -print 2>/dev/null)" ]; then
                echo "NOTE: $dst is readable by everyone; chmod 640 is recommended" >&2
            fi
        done
        # In a staged installation; else see new_settings above.
        if [ -n "$destdir" ] && [ ! -e "$root/diablo-ctl.conf" ] && [ ! -L "$root/diablo-ctl.conf" ]; then
            new_settings
        fi
        # The active file starts empty (KP databases get their header on the
        # first open); samples/dactive.kp is only an example.
        dst="$root/dactive.kp"
        if [ ! -e "$dst" ] && [ ! -L "$dst" ]; then
            copy_file /dev/null "$dst" 644 "$owner"
        fi
    fi
    # The cron and maintenance scripts, executable.  One that differs is
    # kept; the new version is installed next to it as <name>.new.
    for src in samples/adm/*; do
        [ -f "$src" ] || continue
        dst="$root/adm/${src##*/}"
        bits=644
        [ -x "$src" ] && bits=755
        if [ -f "$dst" ] && ! same "$src" "$dst"; then
            copy_file "$src" "$dst.new" "$bits"
            echo "NOTE: $dst differs from the new version, which is $dst.new" >&2
        else
            copy_file "$src" "$dst" "$bits"
            # A .new of an earlier installation, such as the older script after going back and
            # upgrading again, is only named: it can have the admin's changes.  A link is not read.
            if [ -f "$dst.new" ] && [ ! -L "$dst.new" ] && ! same "$src" "$dst.new"; then
                echo "NOTE: $dst.new is left from an earlier installation and differs from the new version.  $dst is the new version.  Do not move $dst.new over it before you have looked at both" >&2
            fi
        fi
    done
    if [ -n "$incomplete" ]; then
	echo "The files are installed in $root, but $incomplete" >&2
	exit 1
    fi
    if [ -n "$kept" ]; then
	echo "The other files are installed in $root, but these are still symbolic links, see above:$kept" >&2
	exit 1
    fi
    echo "$mode complete: $root"
else
    [ -d "$root" ] || { echo "Nothing to uninstall: $root"; exit 0; }
    [ $asroot = no ] || must_be_ready "Nothing was removed."
    # Remove only configuration symlinks (from earlier installs) that still
    # match our installed defaults; real configuration files stay.
    for name in $CONFIG_FILES dactive.kp; do
        dst="$root/$name"
        if [ -L "$dst" ] && [ "$(readlink "$dst")" = "$prefix/samples/$name" ]; then
            rm -f "$dst"
        fi
    done
    for src in samples/adm/*; do
        [ -f "$src" ] || continue
        dst="$root/adm/${src##*/}"
        if [ -f "$dst" ] && same "$src" "$dst"; then rm -f "$dst"; fi
        # A .new can have the admin's changes: only an unchanged copy goes.  A link is not read.
        if [ -f "$dst.new" ] && [ ! -L "$dst.new" ] && same "$src" "$dst.new"; then
            rm -f "$dst.new"
        elif [ -e "$dst.new" ] || [ -L "$dst.new" ]; then
            echo "NOTE: $dst.new was not removed: it is not an unchanged copy of the script of this release" >&2
        fi
    done
    # Preserve locally modified samples and manual pages.
    files=$(scan samples -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        dst="$root/$src"
        if [ -f "$dst" ] && same "$src" "$dst"; then rm -f "$dst"; fi
    done
    files=$(scan man -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        case "$src" in
            *.5) dst="$root/man/man5/${src##*/}" ;;
            *.8) dst="$root/man/man8/${src##*/}" ;;
            *) continue ;;
        esac
        if [ -f "$dst" ] && same "$src" "$dst"; then rm -f "$dst"; fi
    done
    # Executables are build-managed; do not remove data, logs or configuration directories.
    for src in dbin/*; do
        [ -f "$src" ] || continue
        removed_prog "$src" && continue
        rm -f "$root/$src"
    done
    echo "Uninstalled build-managed files from $root; operational directories and modified files preserved."
fi
