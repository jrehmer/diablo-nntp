#!/bin/sh
# Shared installer for GNU Make and BSD Make. Run from the source root.
set -eu

mode=${1:?usage: install-portable.sh install|bininstall|uninstall}
prefix=${2:-/news}
destdir=${3:-}
owner=${4:-news}
group=${5:-news}

case "$mode" in install|bininstall|uninstall) ;; *) echo "Unknown action: $mode" >&2; exit 2 ;; esac
case "$prefix" in /*) ;; *) echo "PREFIX must be absolute" >&2; exit 2 ;; esac
case "$prefix" in /) echo "PREFIX must not be /" >&2; exit 2 ;; esac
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

if [ -z "$destdir" ] && [ "$mode" != uninstall ]; then
    [ -d "$root" ] || { echo "Missing installation directory: $root (create it first)" >&2; exit 1; }
    id "$owner" >/dev/null 2>&1 || { echo "Missing installation user: $owner" >&2; exit 1; }
    if command -v getent >/dev/null 2>&1; then
        getent group "$group" >/dev/null 2>&1 || { echo "Missing installation group: $group" >&2; exit 1; }
    fi
fi

set_owner() {
    if [ -z "$destdir" ]; then chown "$owner" "$1" && chgrp "$group" "$1"; fi
}
# make_dir <dir> [mode]: a directory the installer manages (programs, samples,
# manual pages): created if missing, and always set to mode and owner.
make_dir() {
    [ -d "$1" ] || mkdir -p "$1"
    chmod "${2:-755}" "$1"
    set_owner "$1"
}
# make_data_dir <dir> [mode]: an operational directory (spool, queue, the home
# directory, logs): created with mode and owner when it is missing, and left
# as the admin has it when it exists (a mount point, a mode or owner chosen
# for it).  The one exception is the private mode 750 (log, run): an existing
# directory is only closed to others (o-rwx), never opened, never given a new
# owner.
make_data_dir() {
    if [ ! -d "$1" ]; then
	mkdir -p "$1"
	chmod "${2:-755}" "$1"
	set_owner "$1"
    elif [ "${2:-755}" = 750 ]; then
	chmod o-rwx "$1"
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
# A subshell keeps helper variables from changing the caller's source and
# destination (notably before printing the path of an adm replacement).
copy_file() (
    src=$1 dst=$2 mode_bits=$3
    tmp="${dst}.new.$$"
    cp "$src" "$tmp"
    chmod "$mode_bits" "$tmp"
    set_owner "$tmp"
    mv -f "$tmp" "$dst"
)

if [ "$mode" != uninstall ]; then
    # The programs must have been built (make): an empty dbin/ is no install.
    built=""
    for src in dbin/*; do
        [ -f "$src" ] && ! removed_prog "$src" && { built=1; break; }
    done
    [ -n "$built" ] || { echo "No programs in dbin/: build first (make), then install" >&2; exit 1; }
    make_data_dir "$root"
    for dir in dbin samples samples/adm samples/feeder samples/feeder+reader samples/reader \
        samples/init samples/init/systemd samples/init/freebsd samples/init/smf samples/init/sysv \
        adm man man/man5 man/man8; do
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
            tmp="${dst}.new.$$"
            # samples/ isn't replaced yet: this is the content in use now.
            # (Not "cp $dst": the link is absolute, outside a DESTDIR stage.)
            cp "$root/samples/$name" "$tmp"
            chmod 640 "$tmp"
            set_owner "$tmp"
            rm -f "$dst"
            mv -f "$tmp" "$dst"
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
                copy_file "samples/$name" "$dst" 640
            elif [ -f "$dst" ] && [ -n "$(find "$dst" -perm -0004 -print 2>/dev/null)" ]; then
                echo "NOTE: $dst is readable by everyone; chmod 640 is recommended" >&2
            fi
        done
        # The active file starts empty (KP databases get their header on the
        # first open); samples/dactive.kp is only an example.
        dst="$root/dactive.kp"
        if [ ! -e "$dst" ] && [ ! -L "$dst" ]; then
            : > "$dst"
            chmod 644 "$dst"
            set_owner "$dst"
        fi
    fi
    # The cron and maintenance scripts, executable.  A locally changed script
    # is kept; the new version is installed next to it as <name>.new.
    for src in samples/adm/*; do
        [ -f "$src" ] || continue
        dst="$root/adm/${src##*/}"
        bits=644
        [ -x "$src" ] && bits=755
        if [ -f "$dst" ] && ! cmp -s "$src" "$dst"; then
            copy_file "$src" "$dst.new" "$bits"
            echo "NOTE: $dst was changed locally; the new version is $dst.new" >&2
        else
            copy_file "$src" "$dst" "$bits"
        fi
    done
    echo "$mode complete: $root"
else
    [ -d "$root" ] || { echo "Nothing to uninstall: $root"; exit 0; }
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
        if [ -f "$dst" ] && cmp -s "$src" "$dst"; then rm -f "$dst"; fi
        rm -f "$dst.new"
    done
    # Preserve locally modified samples and manual pages.
    files=$(scan samples -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        dst="$root/$src"
        if [ -f "$dst" ] && cmp -s "$src" "$dst"; then rm -f "$dst"; fi
    done
    files=$(scan man -type f)
    printf '%s\n' "$files" | while IFS= read -r src; do
        [ -n "$src" ] || continue
        case "$src" in
            *.5) dst="$root/man/man5/${src##*/}" ;;
            *.8) dst="$root/man/man8/${src##*/}" ;;
            *) continue ;;
        esac
        if [ -f "$dst" ] && cmp -s "$src" "$dst"; then rm -f "$dst"; fi
    done
    # Executables are build-managed; do not remove data, logs or configuration directories.
    for src in dbin/*; do
        [ -f "$src" ] || continue
        removed_prog "$src" && continue
        rm -f "$root/$src"
    done
    echo "Uninstalled build-managed files from $root; operational directories and modified files preserved."
fi
