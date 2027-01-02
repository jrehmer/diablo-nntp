# Diablo

Diablo is a Usenet news (NNTP) server. It has two daemons:

- **`diablo`, the feeder,** takes articles from other news servers, stores them in its spool, and refuses those it already has: it looks up their Message-IDs in its history file. It sends the articles on to other servers with `dnewslink`.
- **`dreaderd`, the reader,** serves newsreaders. It keeps the active file (the list of groups) and the overview (the headers from which a newsreader shows a list of articles), and fetches the articles from one or more spool servers, for example from a `diablo` on the same machine.

A site can run the feeder alone, the reader alone, or both, on one machine or on several.

Matthew Dillon wrote Diablo. This repository continues it from 6-CUR of 2017, for FreeBSD, illumos and Linux.

## Current Release

The current release is **[7.0.3-REL](https://github.com/jrehmer/diablo-nntp/releases/tag/7.0.3-REL)** of 1 January 2027. It corrects faults of 7.0.2-REL. The problems of all [38 security advisories](https://github.com/jrehmer/diablo-nntp/security/advisories) are fixed in it, so please upgrade if you run an older version.

**Upgrading from 7.0.2-REL:** read the [upgrade notes](CHANGELOG.md#upgrade-notes-from-702-rel) first.

**Upgrading from 7.0.1-REL:** read the [upgrade notes of 7.0.2-REL](CHANGELOG.md#upgrade-notes-from-701-rel) first, and then those above.

**Upgrading from 7.0-REL:** read the [upgrade notes of 7.0.1-REL](CHANGELOG.md#upgrade-notes-from-70-rel) first, and then those above. Some lines in the configuration files work in another way now.

**Upgrading from 5.1-REL or 6-CUR:** read the [upgrade notes of 7.0-REL](CHANGELOG.md#upgrade-notes) first, and then those above. Your history, active file, spool and overview are used as they are, but some lines in the configuration files that older versions accepted now keep a daemon from starting.

Some of what is new since 6-CUR:

- `./configure` finds the optional libraries, and the build uses GNU Make or FreeBSD's own make. `xmake` is no longer needed.
- `adm/diablo-ctl` starts, stops and checks the daemons. `samples/init` has files for systemd, FreeBSD rc.d, SMF and SysV init.
- Signed control messages are verified with GnuPG's `gpgv`. PGP 2.x is no longer supported.
- Cancel-Lock (RFC 8315), with libcanlock: `dreaderd` checks it before it carries out a cancel, and can add it to posts.
- NoCeM notices can be carried out, by the feeder and by the reader (off by default).
- Posts follow RFC 5536 and RFC 5537 by default.
- `msgidhash siphash` is a stronger hash for the Message-IDs in the history. New installations get it from the sample configuration.

[CHANGELOG.md](CHANGELOG.md) has the full list.

## Documentation

| File | What it is for |
|---|---|
| [INSTALL](INSTALL) | Installing Diablo step by step, logging, starting at boot |
| [CHANGELOG.md](CHANGELOG.md) | What changed, with the [upgrade notes](CHANGELOG.md#upgrade-notes-from-702-rel) |
| [README.SERVER](README.SERVER) | How the feeder works and how to set it up |
| [README.READER](README.READER) | How the reader works and how to set it up |
| [README.PGP](README.PGP) | Verifying signed control messages |
| [samples/](samples) | Commented examples of the configuration files; [samples/init/README](samples/init/README) for starting at boot |
| `man/` | Manual pages of all programs, and `diablo-files(5)` for the files |
| [ISSUES.md](ISSUES.md) | Known problems, open and fixed |
| [SECURITY.md](SECURITY.md) | Supported versions, and how to report a security problem |
| [tests/e2e/README.md](tests/e2e/README.md) | The test suite |

Older files, kept for reference: [TUNING_NOTES](TUNING_NOTES) (its figures are from 2001), [RELEASE_NOTES](RELEASE_NOTES) (changes up to the original 6-CUR) and [BUILD-HISTORY.md](BUILD-HISTORY.md) (the change from `xmake` to standard make).

## Reporting Problems

Please report bugs as [GitHub issues](https://github.com/jrehmer/diablo-nntp/issues), with the version (`diablo -V`), the operating system, and the configuration and log lines that belong to the problem. Take passwords and secrets out first.

**Do not report security problems there: issues are public.** [SECURITY.md](SECURITY.md) says how to report them privately.

## Supported Platforms

| Operating System | Make Implementation | Compiler | Build Command | Status |
|---|---|---|---|---|
| Linux | GNU Make | GCC | `make -j4` | Tested: Ubuntu (x86-64 and arm64), Debian, Fedora, AlmaLinux, Rocky Linux, openSUSE Leap, Arch Linux, Alpine |
| FreeBSD | BSD Make | Clang | `make -j4` | Validated |
| FreeBSD | GNU Make | Clang (or GCC) | `gmake -j4` | Tested with Clang; GCC optional |
| OmniOS (illumos) | GNU Make | GCC | `gmake -j4` | Tested |
| SmartOS (illumos) | GNU Make | GCC | `gmake -j4` | Validated |
| NetBSD | GNU Make | GCC | `gmake -j4` | Tested |
| Debian GNU/Hurd amd64 | GNU Make | GCC | `make -j1` | C build and `tests/portability/d18.sh`; no Go, so no e2e |

**Tested** means that the [automatic checks on GitHub](.github/workflows/ci-matrix.yml) build Diablo there and run the test suite once a day; that file also has the versions, except for OmniOS. **Validated** means that it was built and run there by hand.

On NetBSD, a reader's connection is sometimes closed right after the greeting. This is a fault in the NetBSD kernel ([kern/61243](https://gnats.netbsd.org/61243)).

On NetBSD, `./configure` does not look in `/usr/pkg`, where pkgsrc installs its packages. If there is no `/opt/local` yet, make it a link to that directory first (`mkdir -p /opt && ln -s /usr/pkg /opt/local`), as the automatic checks do, and look that `./configure` then says `canlock: on`. Without Cancel-Lock the default setting refuses every cancel.

Traditional Solaris Make is not supported. On illumos systems, use GNU Make (`gmake`) rather than the system's native `make` when it is Solaris Make.

OpenBSD builds (GNU Make, Clang; CI checks the build) but is not supported: it has no unified buffer cache, so the readers' `MAP_SHARED` maps do not see the `pwrite()` writes of other processes. See [ISSUES.md D-171](ISSUES.md#d-171-on-openbsd-readers-do-not-see-writes-through-their-shared-maps).

## Build Requirements

A working C compiler and the appropriate Make implementation are required.

**FreeBSD requires neither GCC nor GNU Make (`gmake`) for a standard build.** Its base system provides Clang and native BSD Make, which automatically reads `BSDmakefile`. Administrators may optionally install GCC and/or GNU Make if they prefer those tools; GNU Make reads the separate top-level `Makefile`.

Core dependencies include:

- OpenSSL development headers and libraries (`libcrypto`).
- zlib development headers and libraries.
- Standard system development headers and libraries.

The other libraries are optional. `./configure` (below) looks for each of them and turns on the options that this host can build.

The availability and installation commands for these dependencies vary by operating system and package repository.

### Linux Build Packages

On RPM-based Linux distributions that provide these package names, install the following development packages before building:

```sh
sudo dnf install zlib-devel libdb-devel openssl-devel libcanlock-devel
```

On Debian and Ubuntu (tested on Ubuntu 26.04):

```sh
sudo apt install gcc make libssl-dev zlib1g-dev libdb5.3-dev libcanlock-dev
```

On RPM-based systems, add `gcc` and `make` to the `dnf` line if they aren't installed.

These supply the zlib, Berkeley DB, Cancel-Lock and OpenSSL headers and libraries of the tested Linux configuration. Other Linux distributions may use different package names. The optional libraries are listed under "Optional Features" below.

**The news user:** create the `news` user and group and the directory `/news` before `make install`; see `INSTALL`.

### SmartOS Build Packages

On SmartOS (pkgsrc), install the following before building:

```sh
pkgin -y install gcc13 gmake db4 openssl libcanlock
```

`db4` (Berkeley DB) and `libcanlock` (Cancel-Lock) are optional: `./configure` turns on the features whose libraries are installed. `cdb` and `p5-*` are not in the list, nor is `libradius`: the pkgsrc version cannot send the Message-Authenticator that Diablo requires, so every RADIUS login would be refused (see `INSTALL`).

This list was tested in a `base-64-lts` 25.4.0 zone without `libradius`: `gmake -j8` built all programs of 7.0-REL. The only warning came from Perl's own header file.

After `gmake install`, two SmartOS details:

- **Cron and the news user.** SmartOS creates new accounts locked (`*LK*` in `/etc/shadow`), and cron refuses their jobs (`'news' not allowed to execute cronjobs`), so `dspoolout` and the `adm` scripts never run. Mark the account as having no password instead; it still can't log in:

  ```sh
  passwd -N news
  ```

- **Feeder and reader in one zone.** `diablo` and `dreaderd` both listen on port 119 by default. Move the feeder to another port and point the reader's post server at it:

  ```
  # diablo.config
  feederbindport  120
  # dserver.hosts
  localhost       s1o1p120
  ```

  and start diablo with `-P 120` (`DIABLO_OPTS` in `diablo-ctl.conf`).

### Optional Features and `./configure`

Run `./configure` first, then `make` (`gmake` on FreeBSD with GNU Make and on illumos). `./configure` probes the host for each optional library by compiling and linking a small test program, then

- sets the matching option in `lib/vendor.h` to `#define` where the library works and to `#undef` where it does not, and
- writes `config.mk` with the compiler and linker flags that the makefiles need (package prefixes such as `/usr/local` and `/opt/local`, the libraries, Perl's embedding flags). `Makefile` and `BSDmakefile` include it; it is not committed.

All of these options are `#undef` in `lib/vendor.h` as shipped, and `make` stops with an error until `./configure` has written `config.mk`. Run `./configure` again after installing or removing a library, and `make clean` before the next `make`. `lib/vendor.h` is changed by it; keep your own edits of the other options, which it does not touch.

| Option in `lib/vendor.h` | `./configure` name | Needs | Used for |
|---|---|---|---|
| `CANLOCK_ENABLED` | `canlock` | libcanlock 3.3.0 or later (`libcanlock-3/canlock.h`) | Cancel-Lock checks and generation (RFC 8315) |
| `DB_ENABLED`, `REJECT_DB` | `db` | Berkeley DB with the 1.85 interface, `dbopen()`: `db_185.h` and `-ldb` (`db4`, `db5`) on Linux and illumos, the C library on FreeBSD | DB authentication and the reject database (`<path_home>/db/reject.db`) |
| `CDB_ENABLED` | `cdb` | a cdb library with `cdb_seek()`: tinycdb (`libcdb-dev` on Debian and Ubuntu); the cdb of FreeBSD ports and pkgsrc no longer has it | CDB authentication |
| `PAM_ENABLED` | `pam` | `security/pam_appl.h`, `-lpam` | PAM authentication |
| `PERL_ENABLED` | `perl` | an embeddable perl (`perl.h`, `libperl`; Debian `libperl-dev`) | Perl authentication (an authdef `perl <script>`) |
| `RADIUS_ENABLED`, `RADIUS_RADCLI` | `radius` | the BSD `radlib.h` with `libradius` (FreeBSD base; the one in pkgsrc is too old), or radcli 1.5.0 or later (`radcli/radcli.h`; Fedora `radcli-devel`, Arch `radcli`; the packages of Debian 13, Ubuntu 22.04 to 26.04, openSUSE Leap 16 and Alpine 3.24 are older) | RADIUS authentication |
| `SQLITE_READER_ENABLED` | `sqlite` | SQLite 3.24 or newer | Overview snapshots and an optional live writer for dreaderd. Off by default. See [conversion and reader setup](util/doverstore.md) and [operating the writer](util/doverwriter.md). |

`./configure --without-NAME` leaves an option off without looking, `./configure --with-NAME` stops with an error if the host cannot build it, `./configure --with-radcli` uses radcli even where libradius is found, and `./configure -n` only reports. For example `./configure --without-perl --without-pam`.

On Linux, zlib and OpenSSL are the only libraries `make` needs besides the compiler and the system headers (on Alpine also `linux-headers`); the optional ones you install are picked up. A typical Debian or Ubuntu set is `libdb-dev libcanlock-dev libpam0g-dev libperl-dev libcdb-dev`.

**Perl authentication against an htpasswd file.** `contrib/htpasswd-auth.pl` is a ready-made `perl` script for an authdef (`PERL_ENABLED`): it checks the user and password against an Apache `htpasswd` file, which it reads again on every login attempt, so a new user, a changed password or a removed one counts at once. It checks `$apr1$` (Apache MD5), `{SHA}` and `{SSHA}` itself and gives everything else to the C library's `crypt(3)`, so the schemes of the platform work: DES, `$1$`, `$5$`, `$6$`, bcrypt (`$2y$`, `htpasswd -B`) and yescrypt where the library has them. Copy it to `/news` and use `authdef webusers` / `perl /news/htpasswd-auth.pl -f /news/htpasswd` in `dreader.access`: the words after the script are its arguments (`-f FILE`, and `--plaintext` to accept plain text entries; double quotes keep a path with spaces together), and an authdef with another `-f` file has its own interpreter. The header of the script has an example. A change of the script itself needs a restart of dreaderd. DES crypt looks at the first 8 characters of the password only.

**Cancel-Lock.** Without libcanlock no Cancel-Key can be verified: the default `readercanlock require-auth` then refuses every cancel and supersede (dreaderd logs a warning at start), `readercanlock all` executes them unchecked, and the Cancel-Lock tests skip.

**Reject database.** A build without the option `db` does not check `<path_home>/db/reject.db`: the users listed there can log in. dreaderd logs this at its start and at each login while that file is there.

**RADIUS.** On FreeBSD it uses the BSD `radlib.h` library; on Linux it uses radcli. On SmartOS use radcli 1.5.0 or later, built from source, or a newer libradius that has `rad_put_message_authentic()` (see `INSTALL`). If the old pkgsrc libradius is installed as well, run `./configure --with-radcli`. The `radius <file>` of an authdef is a BSD `radius.conf` (`auth host[:port] secret [timeout [tries]]`) with either library; with radcli the file can also be a radcli `radiusclient.conf` (a line `authserver ...`), and a line `dictionary <path>` names the radcli dictionary if it is not where `./configure` found it. A secret with `:` or `,` is not supported with radcli. radcli must be 1.5.0 or later: with an older one (Debian 13 has 1.2.11) `./configure` leaves RADIUS off, and dreaderd refuses the logins of an authdef `radius`.

## Building Diablo

### FreeBSD — Native BSD Make

```sh
./configure
make -j4
```

The `BSDmakefile` is selected automatically by FreeBSD's native Make implementation. **No GCC or `gmake` installation is necessary:** FreeBSD's base-system Clang and BSD Make are sufficient.

Install libcanlock first (`pkg install libcanlock`) to get Cancel-Lock; the package puts its header and library under `/usr/local`, which `./configure` finds.

### FreeBSD — GNU Make

```sh
./configure
gmake -j4
```

GNU Make uses the top-level `Makefile`. This is an optional alternative to the native BSD Make build; GCC is also optional. To build with GNU Make and GCC explicitly, use:

```sh
gmake CC=gcc -j4
```

Install `gmake` and GCC separately if you choose this combination; they are not required for the default FreeBSD build.

### SmartOS and OmniOS

```sh
./configure
gmake -j4
```

GNU Make detects illumos through the `SunOS` operating-system identifier and applies the appropriate platform-specific configuration.

### Linux

```sh
./configure
make -j4
```

### Debian GNU/Hurd

```sh
apt install build-essential libssl-dev zlib1g-dev libdb-dev libcanlock-dev
./configure
make -j1
sh tests/portability/d18.sh
```

Hurd has no `PATH_MAX`; Diablo's fixed path buffers use 4096 bytes there, so keep
installation and spool paths short. Go has no Hurd port, so `tests/e2e` does not
run there.

## Build Version Configuration

Both build systems read the shared `build-version.mk` file.

In this release the file has:

```makefile
VERS ?= 7.0.3
SUBREV ?= REL
```

These values produce the version identifier **`7.0.3-REL`**. The same definitions are used by GNU `Makefile` and FreeBSD `BSDmakefile`.

The identifier is `VERS`, a hyphen, then `SUBREV`. A site that wants its own mark in the reported version adds it at build time with a `SUBREV` override, as shown below.

To override the version without editing the file:

```sh
# GNU Make (SmartOS, OmniOS, Linux, or optional FreeBSD GNU Make)
gmake VERS=7.0.3 SUBREV=REL-MYSITE -j4

# Native FreeBSD BSD Make
make VERS=7.0.3 SUBREV=REL-MYSITE -j4
```

On Linux, substitute `make` for `gmake` where appropriate. Editing `build-version.mk` causes object files to rebuild because both Makefiles declare it as a prerequisite. **When changing `VERS` or `SUBREV` only via command-line overrides, perform a clean build first**, since a variable-value change alone does not trigger recompilation:

```sh
gmake clean
gmake VERS=7.0.3 SUBREV=REL-MYSITE -j4
```

## Build Output

Compilation generates files in two directories:

| Directory | Contents |
|---|---|
| `obj/` | Object files, static libraries, generated prototype headers, and dependency files |
| `dbin/` | Compiled Diablo executables |

Generated files are not intended to be committed to Git.

## Berkeley DB Detection

`./configure` finds the Berkeley DB 1.85 interface (`dbopen()`) the way the build needs it: on FreeBSD `<db.h>` in the C library, elsewhere `db_185.h` and a library (`-ldb`, `-ldb4`, `-ldb5`) in the system directories or under `/opt/local`, `/opt/ooce` and `/usr/local`, checked by compiling and linking a test program. It writes the include and library flags to `config.mk`.

| Distribution | Header Directory | Library |
|---|---|---|
| Debian, Ubuntu, Fedora | `/usr/include` | `-ldb` |
| SmartOS / pkgsrc | `/opt/local/include/db4` | `-ldb4` |
| OmniOS / OOCE | `/opt/ooce/include` | `-ldb` |
| FreeBSD | base system | C library |

If the installed Berkeley DB version, compiler, or library paths change, run `./configure` again and then `make clean`.

## illumos Compatibility

The build includes compatibility code for interfaces required by Diablo or its third-party dependencies.

### RADIUS Header Compatibility

`compat/smartos_radlib.h` supplies BSD compatibility definitions required by some pkgsrc RADIUS headers.

The compatibility header is included conditionally on illumos.

### srandomdev Compatibility

`compat/srandomdev.c` implements the BSD `srandomdev()` interface required by certain static RADIUS libraries.

The implementation seeds `random()` using `arc4random()`.

The illumos GNU Make reader link currently includes this compatibility object for the platform; the compatibility code supports RADIUS library expectations.

### Berkeley DB Compatibility

Diablo uses the Berkeley DB 1.85 API, including `dbopen()`.

On illumos, `dreaderd/dns.c` includes `db_185.h` as required for either DB authentication or the rejection database to access the compatibility API provided by supported Berkeley DB libraries.

### Platform-Specific Paths

`./configure` discovers the Berkeley DB, RADIUS and other optional libraries under the usual system and package directories.

Nonstandard installations may require additional configuration.

## Incremental and Parallel Builds

Both GNU Make and native FreeBSD Make support parallel compilation.

Examples:

```sh
gmake -j4
```

```sh
make -j4
```

Compiler-generated dependency files are used to track header dependencies.

Generated prototype headers and static libraries are also managed through Make dependencies.

A successful incremental build should not recompile or relink unchanged targets.

To inspect the commands Make would execute:

```sh
gmake -n
```

Or on FreeBSD with native Make:

```sh
make -n
```

If the build is up to date, no compilation or linking commands should appear.

**Archive timestamps:** Source archives should preserve valid Unix timestamps. Source files with modification times in the future can cause repeated recompilation.

Do not share the same `obj/` and `dbin/` directories between different operating systems or compiler configurations.

## Cleaning the Build

Remove generated build outputs:

```sh
gmake clean
```

Or with FreeBSD's native Make:

```sh
make clean
```

The `distclean` target is also available.

Cleaning removes generated objects, libraries, executables and dependency files. `distclean` also removes `config.mk`, which `./configure` writes; `lib/vendor.h` keeps the options it set.

It does not remove source files.

## Installation

The portable build system preserves Diablo's original installation layout.

The default installation prefix is:

`/news`

Both GNU Make and native FreeBSD Make use the shared installation script:

`install-portable.sh`

### Default Installation Layout

| Component | Default Path |
|---|---|
| Executables | `/news/dbin/` |
| Sample configurations (read-only reference) | `/news/samples/` |
| Configuration files (`diablo.config`, `dnewsfeeds`, `dreader.access`, ...) | `/news/` |
| Active file (`dactive.kp`, created empty) | `/news/` |
| Cron and maintenance scripts | `/news/adm/` |
| Article spool | `/news/spool/` |
| Queue | `/news/dqueue/` |
| Runtime files | `/news/run/` |
| Logs | `/news/log/` |
| Manual pages | `/news/man/man5/` and `/news/man/man8/` |

### Full Installation

```sh
gmake install
```

On FreeBSD with native Make:

```sh
make install
```

A live installation requires appropriate permissions and the configured `news` user and group.

The programs, the scripts, the samples, the manual pages and `/news` itself are owned by `root`. The configuration files and the data are owned by `news`. The exception is `/news/diablo-ctl.conf`, which is owned by `root`. At a site that was installed with an earlier version, `install` and `bininstall` show a list of the owners and modes that would change, and ask before they change them. `make show-owners` only shows this list. `make set-owners` shows it and makes the changes. See "Who owns the files" in `INSTALL`.

`install` copies the configuration files from `samples/` into `/news` as real files, mode 0640 (owner and group `news`, as `dreader.access` can hold secrets), but only those that don't exist yet: an existing configuration file is never overwritten, and one readable by everyone gets a note recommending `chmod 640`. `dactive.kp` is created empty (`samples/dactive.kp` is only an example). The scripts from `samples/adm` go to `/news/adm` with their execute bit; a locally changed script is kept and the new version is installed next to it as `<name>.new`.

Earlier installs symlinked the configuration files to `samples/`, which every install replaces. `install` and `bininstall` turn such symlinks into real files with the content in use, before `samples/` is updated, so a reinstall can't change the configuration.

### Binary Installation

```sh
gmake bininstall
```

This installs the executables, samples, scripts and manual pages without creating configuration files, making it suitable for updating an existing installation. The exception is `/news/diablo-ctl.conf`: if `/news` is owned by `root` and has the sticky bit (mode 1775), and this file does not exist, it is created without settings.

### Custom Installation Prefix

Override the default `/news` installation directory:

```sh
gmake PREFIX=/opt/diablo install
```

`PREFIX` only changes where the files are installed. The programs still look for their configuration in `/news` (compiled in), so start them with `-C /opt/diablo/diablo.config` or set `DIABLO_CONFIG_PATH`, and set `path_home` in that diablo.config.

### Staged Installation

Use `DESTDIR` to stage an installation without modifying the live filesystem:

```sh
gmake PREFIX=/news DESTDIR=/tmp/diablo-stage install
```

The resulting installation is located under:

`/tmp/diablo-stage/news/`

Staged installations intentionally skip ownership changes.

### Ownership

For live installations, the installer applies the configured owner and group, defaulting to `news:news`, to the configuration files and the data. The programs, the scripts, the samples, the manual pages, `/news` itself and `/news/diablo-ctl.conf` are owned by `root`, with the configured group. At a site that was installed with an earlier version, this is so only after `make set-owners`, or after you have answered yes to the question of `install` or `bininstall`.

For staged installations using `DESTDIR`, ownership changes are skipped to support packaging and testing without requiring root privileges.

### Uninstallation

```sh
gmake uninstall
```

For a staged installation:

```sh
gmake PREFIX=/news DESTDIR=/tmp/diablo-stage uninstall
```

The uninstall process is designed to preserve operational data, including article spools, history, queues, logs, and locally modified configuration files.

Review the installation prefix and destination carefully before running installation or uninstallation commands on a production server.

## Testing

`tests/e2e` has a suite of about 1,500 end-to-end tests. They start the real programs and talk to them over NNTP, as a peer, a newsreader or an administrator would. The [automatic checks on GitHub](https://github.com/jrehmer/diablo-nntp/actions) run it for every change on one system, and on all systems marked "Tested" above once a day. [tests/e2e/README.md](tests/e2e/README.md) says how to run it yourself. Do that on a machine you can throw away, not on a live news server.

The portable Makefiles are maintained separately:

- `Makefile` — GNU Make.
- `BSDmakefile` — Native FreeBSD Make.

Changes affecting source files, optional dependencies, or executable targets should be reflected in both build systems where applicable.

## License and Credits

[COPYRIGHT](COPYRIGHT) has the terms for using and redistributing Diablo. [CONTRIBUTORS](CONTRIBUTORS) lists the people who have worked on it.
