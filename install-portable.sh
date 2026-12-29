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

# Directories whose contents the installer supplies.  Keep this in parent-first
# order: once a parent is root-owned and not writable by news, the names below
# it cannot be exchanged while the installer checks and uses them.
MANAGED_DIRS="dbin samples samples/adm samples/feeder samples/feeder+reader samples/reader \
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
# that a symbolic link is never followed.
set_owner() {
    if [ -z "$destdir" ]; then
	chown -h "${2:-$(ownerof "$(dirname "$1")/.")}" "$1" && chgrp -h "$group" "$1"
    fi
}
# make_dir <dir> [mode]: a directory the installer manages (programs, samples,
# manual pages): created if missing, and always set to mode and group.
make_dir() {
    if [ -L "$1" ]; then
	echo "Refusing symbolic link at installer-managed directory: $1" >&2
	return 1
    fi
    if [ ! -d "$1" ]; then mkdir -p "$1"; set_owner "$1"; fi
    if [ -L "$1" ] || [ ! -d "$1" ]; then
	echo "Installer-managed path is not a real directory: $1" >&2
	return 1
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
	if [ "${2:-755}" = 750 ]; then (umask 027; mkdir -p "$1"); else (umask 022; mkdir -p "$1"); fi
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
# copy_file <source> <destination> <mode> [owner]: owner as for set_owner.  The
# temporary file is always a new one (set -C), never the target of a symbolic link; it is
# renamed over the destination last, so what was there stays until the copy is whole.
# A subshell keeps helper variables from changing the caller's source and
# destination (notably before printing the path of an adm replacement).
copy_file() (
    src=$1 dst=$2 mode_bits=$3
    tmp="${dst}.new.$$"
    rm -f "$tmp"
    trap 'rm -f "$tmp"' 0
    (umask 077; set -C; cat "$src" > "$tmp") || exit 1
    chmod "$mode_bits" "$tmp" && set_owner "$tmp" ${4:+"$4"} && mv -f "$tmp" "$dst"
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
root_locked=no
root_before_owner=""
root_final_mode=""

# While the live home is locked, report its saved or accepted final settings to
# compare().  The temporary removal of write permission is not an ownership
# migration for the administrator to approve.
modeof() {
    if [ "$root_locked" = yes ] && [ "$1" = "$root/." ]; then
	printf '%s\n' "$root_final_mode"
    else
	LC_ALL=C ls -ld "$1" | awk "$awkmodes"' { print digits($1); exit }'
    fi
}
whose() {
    if [ "$root_locked" = yes ] && [ "$1" = "$root/." ]; then
	printf '%s\n' "$root_before_owner"
    else
	LC_ALL=C ls -ld "$1" | awk '{ print $3 ":" $4; exit }'
    fi
}

# check_managed_dirs: fail before a privileged pathname operation can follow a
# managed directory link.  The caller checks again after locking $root, so a
# name exchanged between the first check and the lock is rejected too.
check_managed_dirs() {
    [ ! -L "$root" ] || { echo "Refusing symbolic link at installation prefix: $root" >&2; return 1; }
    for dir in $MANAGED_DIRS; do
	p=$root/$dir
	if [ -L "$p" ]; then
	    echo "Refusing symbolic link at installer-managed directory: $p" >&2
	    return 1
	elif [ -e "$p" ] && [ ! -d "$p" ]; then
	    echo "Installer-managed path is not a directory: $p" >&2
	    return 1
	fi
    done
}

# lock_root: root may be mode 1775, so news can create a missing managed name.
# Remove every write bit before changing owners or creating managed paths.  If
# an old installation is still owned by news, the second chmod follows chown so
# that news cannot restore write access.  check_managed_dirs() then rejects any
# name that appeared during those operations.
unfinished_lock() {
    chmod "$root_final_mode" "$root/." || echo "Failed to restore mode $root_final_mode on $root" >&2
    return 1
}
lock_root() {
    [ "$root_locked" = no ] || return 0
    check_managed_dirs || return 1
    root_final_mode=$(modeof "$root/.")
    root_before_owner=$(whose "$root/.")
    chmod a-w "$root/." || return 1
    if [ "$(ownerof "$root/.")" != root ]; then
	chown root "$root/." || { unfinished_lock; return 1; }
    fi
    chmod a-w "$root/." || { unfinished_lock; return 1; }
    root_locked=yes
    trap 'restore_root_mode' 0
    check_managed_dirs
}

# restore_root_mode: called explicitly after a successful operation, and on an
# early shell exit so a failed installation does not leave the home locked.
restore_root_mode() {
    [ "$root_locked" = yes ] || return 0
    if chmod "$root_final_mode" "$root/."; then
	root_locked=no
	trap - 0
	return 0
    fi
    echo "Failed to restore mode $root_final_mode on $root" >&2
    return 1
}

# privileged_managed_dirs [locked]: after an accepted owner migration, every
# existing managed directory must be root-owned.  With locked, also require its
# mode to prevent non-root changes; install itself closes each parent before it
# works on descendants, while set-owners cleanup and uninstall do not.
privileged_managed_dirs() {
    check_managed_dirs || return 1
    for dir in $MANAGED_DIRS; do
	p=$root/$dir
	if [ -d "$p" ] && [ "$(ownerof "$p/.")" != root ]; then
	    echo "Privileged installer operation requires $p to be owned by root.  Run $(later), or run this operation as $owner." >&2
	    return 1
	fi
	if [ "${1:-}" = locked ] && [ -d "$p" ]; then
	    case $(modeof "$p/.") in
		*[2367]?|*[2367]) echo "Privileged installer operation requires $p not to be writable by non-root users." >&2; return 1 ;;
	    esac
	fi
    done
}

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
# directory <path>: a directory that the installer manages, mode 755.  show-owners
# can list an old symbolic link, but every operation that changes owners rejects it.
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
	    [ -L "$root/$f" ] || [ ! -e "$root/$f" ] || set -- "$@" "$root/$f"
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
In Diablo 7.0.1 the programs, the scripts and $root itself are owned by root, so
that root starts only files that nobody else can change.  This site still has the
owners of an earlier version.  These changes would be made:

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
    [ "$group" = news ] || c="$c INSTALL_GROUP=$group"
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

# remove_left: what an interrupted own_file() has left.  Only its own names, and only
# when root owns them.
remove_left() {
    d=$root/.owners.new
    if [ -d "$d" ] && [ ! -L "$d" ] && [ "$(ownerof "$d")" = root ]; then
	rm -f "$d/file" "$d/copy"; rmdir "$d" || :
    fi
    for d in dbin adm $(scan samples -type d) man man/man5 man/man8; do
	f=$root/$d/.own.new
	if [ -f "$f" ] && [ ! -L "$f" ] && [ "$(ownerof "$root/$d/.")" = root ] && [ "$(ownerof "$f")" = root ]; then rm -f "$f"; fi
    done
}

# own_file <file> <mode> <in place, yes or no>: replaces a file by a copy that is owned
# by root.  A new copy has no other hard link and no set-uid bit, and no process has it
# open.  Not in place: the copy is made from a hard link to the file, in a directory of
# its own that is owned by root with mode 700.  The copy is renamed
# over the file last: when this is interrupted, the file is there as it was, and the
# next run removes what is left.  What fails is said on the standard output.
own_file() (
    exec 2>&1
    f=$1 m=$2 src=$1 tmp=${1%/*}/.own.new priv=$root/.owners.new names=1
    was=$(ownerof "$f")
    if [ "$3" = no ] && [ "$was" != root ]; then
	if [ -e "$priv" ] || [ -L "$priv" ]; then
	    [ -d "$priv" ] && [ ! -L "$priv" ] && [ "$(ownerof "$priv")" = root ] && [ "$(modeof "$priv")" = 700 ] || {
		echo "$priv is not a private root-owned directory"; exit 1;
	    }
	    rm -f "$priv/file" "$priv/copy" && rmdir "$priv" || exit 1
	fi
	mkdir -m 700 "$priv" || exit 1
	src=$priv/file tmp=$priv/copy names=2
	trap 'rm -f "$src" "$tmp"; rmdir "$priv"' 0
	ln "$f" "$src" || exit 1
    else
	trap 'rm -f "$tmp"' 0
	rm -f "$tmp"
    fi
    set -f
    set -- $(LC_ALL=C ls -ld "$src")
    case ${1:-} in -*) ;; *) echo "not a regular file"; exit 1 ;; esac
    [ "$2" = $names ] || { echo "it has more than one hard link"; exit 1; }
    [ "$(ownerof "$src")" = "$was" ] || { echo "not a regular file"; exit 1; }
    (umask 077; set -C; cat "$src" > "$tmp") && chmod "$m" "$tmp" && chown "root:$group" "$tmp" &&
	touch -r "$src" "$tmp" && mv -f "$tmp" "$f" || exit 1
)

# new_settings: create diablo-ctl.conf without any settings.  It never replaces a file.
new_settings() (
    exec 2>&1
    f=$root/diablo-ctl.conf
    umask 027; set -C
    cat > "$f" <<END || exit 1
# Settings for diablo-ctl.  $prefix/samples/adm/diablo-ctl.conf shows the settings
# that you can use here.  diablo-ctl uses its defaults for all others.
# This file must be owned by root and readable by the group $group.  Keep it, even if
# it has no settings.
END
    [ -n "$destdir" ] || chown "root:$group" "$f" && chmod 640 "$f"
)

# change_owners: make the changes of $changes, and look again.  The home directory
# owner and group come first, but its writable final mode is deferred until all
# installation work is complete.
change_owners() {
    failed="" dir=""
    while read -r m f; do
	[ -n "$f" ] || continue
	if [ "$m" = new ]; then
	    err=$(new_settings) || failed="$failed Failed: $f: $err$nl"
	elif [ -f "$f" ] && [ ! -L "$f" ]; then
	    if [ "$dir" != "${f%/*}" ]; then
		# yes if the directory is owned by root and news cannot create files in it
		# (this is not so for the home directory)
		dir=${f%/*} inplace=no
		[ "$(ownerof "$dir/.")" != root ] || [ -k "$dir/." ] || inplace=yes
	    fi
	    err=$(own_file "$f" "$m" "$inplace") || failed="$failed Failed: $f: $err$nl"
	elif [ "$f" = "$root/." ] && [ "$root_locked" = yes ]; then
	    # Keep the home non-writable by news until every managed directory and
	    # file is in place.  compare() sees these accepted final settings.
	    if err=$( { chgrp "$group" "$f" && chown -h root "$f"; } 2>&1); then
		root_before_owner="root:$group"
		root_final_mode=$m
	    else
		failed="$failed Failed: ${f%/.}: $err$nl"
	    fi
	else
	    err=$( { chown -h root "$f" && chgrp -h "$group" "$f" &&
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

show_owners() {
    compare
    if [ -z "$changes" ]; then echo "The owners are as they should be: nothing to change."; return 0; fi
    print_list
    echo "To make these changes, run as root: $(later)"
}

set_owners() {
    [ "$(id -u)" -eq 0 ] || { echo "Run this as root: $(later)" >&2; return 1; }
    group_ok || return 1
    lock_root || return 1
    compare
    if [ -z "$changes" ]; then
	privileged_managed_dirs locked || return 1
	remove_left
	restore_root_mode || return 1
	echo "The owners are as they should be: nothing to change."
	return 0
    fi
    print_list
    change_owners || return 1
    privileged_managed_dirs locked || return 1
    remove_left
    restore_root_mode || return 1
    echo "Done: all owners and modes in the list are changed."
}

# owners_for_install: before anything is copied.  A new site gets the owners without
# a question; a site with other owners is asked about, at a terminal.
owners_for_install() {
    existing=no
    if [ -d "$root/dbin" ] || [ -d "$root/adm" ]; then existing=yes; fi
    if [ "$(id -u)" -eq 0 ]; then
	# before anything is made or changed
	[ "$(ownerof "$root/.")" != root ] || group_ok || exit 1
    elif [ $existing = no ] && [ "$(ownerof "$root/.")" = root ]; then
	echo "$root is owned by root.  Run the installation as root." >&2
	exit 1
    fi
    # Without a question, as this changes no owner.
    f=$root/diablo-ctl.conf
    if [ "$(id -u)" -eq 0 ] && [ "$(ownerof "$root/.")" = root ] && [ -k "$root/." ] && [ ! -e "$f" ] && [ ! -L "$f" ]; then
	err=$(new_settings) || { echo "Failed: $f: $err" >&2; exit 1; }
    fi
    compare
    if [ -n "$changes" ]; then
	if [ "$(id -u)" -ne 0 ]; then
	    [ $existing = no ] || { print_list; echo "The owners stay as they are.  To change them later, run as root: $(later)"; }
	elif [ $existing = no ]; then
	    group_ok || exit 1
	    lock_root || exit 1
	    change_owners || exit 1
	else
	    if [ -t 0 ] && [ -t 1 ]; then asked=yes; fi
	    print_list
	    if ! group_ok "The owners were not changed."; then
		:
	    elif [ -t 0 ] && [ -t 1 ]; then
		printf 'Make these changes now? [y/N] '
		read -r answer || answer=""
		case $answer in
		    [Yy]|[Yy][Ee][Ss])
			if lock_root && change_owners; then echo "Done: all owners and modes in the list are changed."; else incomplete=yes; fi ;;
		    *) echo "The owners stay as they are.  To change them later, run as root: $(later)" ;;
		esac
	    else
		echo "No terminal to ask at: the owners stay as they are.  To make these changes, run as root: $(later)"
	    fi
	    echo
	fi
    fi
    if [ "$(id -u)" -ne 0 ] && [ "$(ownerof "$root/dbin/.")" = root ]; then
	echo "$root/dbin is owned by root.  Run the installation as root." >&2
	exit 1
    fi
}

case "$mode" in show-owners|set-owners)
    [ -d "$root/dbin" ] || { echo "Diablo is not installed in $root: there is no $root/dbin.  Nothing was changed." >&2; exit 1; } ;;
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
    incomplete=no
    if [ -z "$destdir" ]; then
	# The documented installation is root-owned already.  Lock it before
	# compare() so a news-group member cannot claim a missing managed name.
	if [ "$(id -u)" -eq 0 ]; then
	    check_managed_dirs || exit 1
	    if [ "$(ownerof "$root/.")" = root ]; then lock_root || exit 1; fi
	fi
	owners_for_install || exit 1
	if [ "$(id -u)" -eq 0 ]; then
	    [ "$root_locked" = yes ] || {
		echo "Root installation stopped before copying into managed directories.  Run $(later), or install as $owner." >&2
		exit 1
	    }
	    privileged_managed_dirs || exit 1
	fi
    fi
    for dir in $MANAGED_DIRS; do
        make_dir "$root/$dir"
    done
    # Operational directories: made when missing, never reset (see make_data_dir).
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
    for name in $CONFIG_FILES dactive.kp; do
        dst="$root/$name"
        if [ -L "$dst" ] && [ "$(readlink "$dst")" = "$prefix/samples/$name" ]; then
            # samples/ isn't replaced yet: this is the content in use now.
            # (Not from "$dst": the link is absolute, outside a DESTDIR stage.)
            # The copy is renamed over the link.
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
        fi
    done
    if [ $incomplete = yes ]; then
	echo "The files are installed in $root, but not all owners were changed: see above.  Run as root: $(later)" >&2
	exit 1
    fi
    [ "$root_locked" = no ] || restore_root_mode
    echo "$mode complete: $root"
else
    [ -d "$root" ] || { echo "Nothing to uninstall: $root"; exit 0; }
    if [ -z "$destdir" ] && [ "$(id -u)" -eq 0 ]; then
	check_managed_dirs || exit 1
	[ "$(ownerof "$root/.")" = root ] || {
	    echo "Root uninstall stopped before removing files from managed directories.  Run $(later), or uninstall as $owner." >&2
	    exit 1
	}
	lock_root || exit 1
	privileged_managed_dirs locked || exit 1
    fi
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
        rm -f "$dst.new"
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
    [ "$root_locked" = no ] || restore_root_mode
    echo "Uninstalled build-managed files from $root; operational directories and modified files preserved."
fi
