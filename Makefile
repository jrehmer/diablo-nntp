
# Diablo 6 portable GNU Make build system
# Platforms: Linux, GNU/Hurd, FreeBSD, illumos (SmartOS, OmniOS, etc.)
#
# Linux:   make -j4
# Hurd:    make -j4
# FreeBSD: gmake -j4
# illumos: gmake -j4
#
# Native FreeBSD make uses the separate BSDmakefile.

.DEFAULT_GOAL := all

UNAME_S := $(shell uname -s)

# Build tools
ifeq ($(UNAME_S),FreeBSD)
CC = clang
else
CC = gcc
endif

AR ?= ar
RANLIB ?= ranlib

# Version defaults shared with BSDmakefile; override with VERS=... SUBREV=...
include build-version.mk

# Compiler settings
CPPFLAGS += -I. -DVERS=\"$(VERS)\" -DSUBREV=\"$(SUBREV)\"
# The allocation tracker of lib/zalloc.c and the caller notes of the mbuf
# calls are for debugging and cost time on every allocation; off unless
# asked for:  make DEBUG_ALLOC="-DDEBUG_ZALLOC -DDEBUG_MBUF"
# Both flags together, and from a clean tree ("make clean" first, also when
# switching back): the objects do not depend on the flags, and a MemPool
# built with DEBUG_ZALLOC is laid out differently.
CPPFLAGS += $(DEBUG_ALLOC)

CFLAGS ?= -O2 -g -Wall -Wstrict-prototypes -fno-common
CFLAGS += -MMD -MP

LDFLAGS += -Lobj
LDLIBS += -lfilter -ldiablo -lm -lcrypto

# The libraries behind the optional features (zlib, libcanlock, Berkeley DB, cdb, PAM,
# Perl, RADIUS) are found by ./configure, which sets the options in lib/vendor.h and writes
# their compiler and linker flags, and the programs they add (OPTIONAL_PROGS), to config.mk.
# Run it before make.
ifeq ($(wildcard config.mk),)
ifeq ($(filter clean distclean show-owners set-owners,$(MAKECMDGOALS)),)
$(error config.mk not found: run ./configure first (see INSTALL))
endif
endif
-include config.mk

# Platform-specific settings

ifeq ($(UNAME_S),FreeBSD)
LDLIBS += -lmd
endif

ifneq ($(filter Linux GNU,$(UNAME_S)),)
CPPFLAGS += -D_FILE_OFFSET_BITS=64
endif

# illumos platform configuration
ifneq ($(filter SunOS illumos,$(UNAME_S)),)

CPPFLAGS += -D_LARGEFILE_SOURCE -D_FILE_OFFSET_BITS=64
CPPFLAGS += -D_XOPEN_SOURCE=600 -D__EXTENSIONS__

# illumos networking libraries.
ILLUMOS_NET_LIBS = -lnsl -lsocket -lposix4
LDLIBS += $(ILLUMOS_NET_LIBS) -lmd

# Compatibility implementation for libradius srandomdev().
ILLUMOS_COMPAT_OBJS = obj/compat_srandomdev.o

endif

# Source files

LIB_SRCS = \
    lib/global.c lib/node.c lib/xopen.c lib/buffer.c \
    lib/wildcmp.c lib/history.c lib/expire.c lib/newsfeed.c \
    lib/parsedate.c lib/sigs.c lib/lock.c lib/alloc.c \
    lib/subs.c lib/xmap.c lib/precommit.c lib/spamfilter.c \
    lib/strerror.c lib/memcpy.c lib/zalloc.c lib/config.c \
    lib/kpdb.c lib/active.c lib/msgid.c lib/hash.c \
    lib/psstat.c lib/runprog.c lib/snprintf.c lib/fatal.c \
    lib/log.c lib/logtime.c lib/iplist.c lib/dgp.c \
    lib/pgp.c lib/hostauth.c lib/strsep.c lib/groupfind.c \
    lib/spool.c lib/arttype.c lib/stats.c lib/dmd5.c \
    lib/notify.c lib/wildmat.c lib/include.c lib/hashfeed.c \
    lib/dgzip.c lib/canlock.c lib/nocem.c

FILTER_SRCS = \
    filter/diab-filter.c filter/diab-read.c filter/socket.c

DR_SRCS = \
    dreaderd/main.c dreaderd/thread.c dreaderd/reader.c \
    dreaderd/dns.c dreaderd/mbuf.c dreaderd/subs.c \
    dreaderd/list.c dreaderd/feed.c dreaderd/xover.c \
    dreaderd/nntp.c dreaderd/misc.c dreaderd/post.c \
    dreaderd/server.c dreaderd/group.c dreaderd/spool.c \
    dreaderd/cache.c dreaderd/rtstatus.c dreaderd/control.c \
    dreaderd/wildorcmp.c dreaderd/cancel.c \
    dreaderd/post-addr-ck.c dreaderd/cleanfrom.c \
    dreaderd/msg.c dreaderd/dfa.c dreaderd/filealloc.c \
    dreaderd/crypto.c dreaderd/dnscache.c dreaderd/ovsqlite.c dreaderd/ovwriter.c

UTIL_PROGS = \
    dicmd drcmd didump dilookup dexpire didate \
    diload doutq dspaminfo dspoolout \
    diloadfromspool dreadart dkp pgpverify dsyncgroups \
    dexpireover dreadover dpath dprimehostcache dstart \
    dclient dfeedinfo dlockhistory dfeedtest doverctl \
    drequeue dhisbench dhisexpire dhisctl dexpirecache \
    dcancel dexpirescoring diablo dnewslink dgrpctl djoblog dspoolrefeed dnocem \
    $(OPTIONAL_PROGS)

SUP_PROGS = plock showlocks

# Object file lists

LIB_OBJS := $(patsubst lib/%.c,obj/lib_%.o,$(LIB_SRCS))
FILTER_OBJS := $(patsubst filter/%.c,obj/filter_%.o,$(FILTER_SRCS))
DR_OBJS := $(patsubst dreaderd/%.c,obj/dr_%.o,$(DR_SRCS))

DR_LIB_OBJS := $(filter-out obj/dr_main.o,$(DR_OBJS))

UTIL_OBJS := $(addprefix obj/util_,$(addsuffix .o,$(UTIL_PROGS)))
SUP_OBJS := $(addprefix obj/sup_,$(addsuffix .o,$(SUP_PROGS)))

PROTOS := obj/lib-protos.h obj/filter-protos.h obj/dreaderd-protos.h

BINS := dbin/dreaderd $(addprefix dbin/,$(UTIL_PROGS) $(SUP_PROGS))

# Editing the shared version defaults rebuilds objects with updated version strings.
$(LIB_OBJS) $(FILTER_OBJS) $(DR_OBJS) $(UTIL_OBJS) $(SUP_OBJS): build-version.mk

# Main targets

.PHONY: all clean distclean install bininstall uninstall show-owners set-owners help

all: $(BINS) obj/libdreader.a

# Output directories.
# Order-only prerequisites prevent unnecessary rebuilds.

obj dbin:
	mkdir -p $@

# Generated prototype headers

obj/lib-protos.h: $(LIB_SRCS) | obj
	@grep -h 'Prototype' $(LIB_SRCS) > $@.tmp || test $$? -eq 1
	@mv $@.tmp $@

obj/filter-protos.h: $(FILTER_SRCS) | obj
	@grep -h 'Prototype' $(FILTER_SRCS) > $@.tmp || test $$? -eq 1
	@mv $@.tmp $@

obj/dreaderd-protos.h: $(DR_SRCS) | obj
	@grep -h 'Prototype' $(DR_SRCS) > $@.tmp || test $$? -eq 1
	@mv $@.tmp $@

# Compilation rules

obj/lib_%.o: lib/%.c obj/lib-protos.h | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

obj/filter_%.o: filter/%.c obj/filter-protos.h obj/lib-protos.h | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

obj/dr_%.o: dreaderd/%.c $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

obj/util_%.o: util/%.c $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

obj/sup_%.o: sup/%.c $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

# illumos compatibility object

obj/compat_srandomdev.o: compat/srandomdev.c | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

# Static libraries

obj/libdiablo.a: $(LIB_OBJS)
	$(AR) rcs $@ $^
	$(RANLIB) $@

obj/libfilter.a: $(FILTER_OBJS)
	$(AR) rcs $@ $^
	$(RANLIB) $@

obj/libdreader.a: $(DR_LIB_OBJS)
	$(AR) rcs $@ $^
	$(RANLIB) $@

# Reader daemon

dbin/dreaderd: $(DR_OBJS) $(ILLUMOS_COMPAT_OBJS) obj/libfilter.a obj/libdiablo.a | dbin
	$(CC) $(LDFLAGS) $(DR_OBJS) $(ILLUMOS_COMPAT_OBJS) -o $@ $(LDLIBS) $(SQLITE_READER_LIBS)

# Utility executables

define util_rule
dbin/$(1): obj/util_$(1).o obj/libfilter.a obj/libdiablo.a | dbin
	$$(CC) $$(LDFLAGS) obj/util_$(1).o -o $$@ $$(LDLIBS)
endef

$(foreach prog,$(UTIL_PROGS),$(eval $(call util_rule,$(prog))))

ifneq ($(strip $(SQLITE_READER_LIBS)),)
all: dbin/doverwriter
dbin/doverwriter: util/doverwriter.c obj/libfilter.a obj/libdiablo.a $(PROTOS) | dbin
	$(CC) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ $< $(LDLIBS) $(SQLITE_READER_LIBS) -lz

obj/writer-test: tests/overview/writer_driver.c util/doverwriter.c obj/libfilter.a obj/libdiablo.a $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ $< $(LDLIBS) $(SQLITE_READER_LIBS) -lz
endif

# Native source reader for the opt-in offline SQLite tool.
$(eval $(call util_rule,doverstore-export))

# Test oracle using the unmodified reader code on a disposable fixture.
obj/ovlegacy_main.o: dreaderd/main.c $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -Dmain=legacy_daemon_main -c $< -o $@

obj/ovlegacy_test.o: tests/overview/legacy_oracle.c $(PROTOS) | obj
	$(CC) $(CPPFLAGS) $(CFLAGS) -c $< -o $@

dbin/ovlegacy-test: obj/ovlegacy_test.o obj/ovlegacy_main.o $(DR_LIB_OBJS) $(ILLUMOS_COMPAT_OBJS) obj/libfilter.a obj/libdiablo.a | dbin
	$(CC) $(LDFLAGS) obj/ovlegacy_test.o obj/ovlegacy_main.o $(DR_LIB_OBJS) $(ILLUMOS_COMPAT_OBJS) -o $@ $(LDLIBS) $(SQLITE_READER_LIBS)

# Support executables

define sup_rule
dbin/$(1): obj/sup_$(1).o obj/libfilter.a obj/libdiablo.a | dbin
	$$(CC) $$(LDFLAGS) obj/sup_$(1).o -o $$@ $$(LDLIBS)
endef

$(foreach prog,$(SUP_PROGS),$(eval $(call sup_rule,$(prog))))

# Installation
# Preserve the original Diablo layout under /news.
# DESTDIR permits staged installations.

PREFIX ?= /news
DESTDIR ?=
INSTALL_OWNER ?= news
INSTALL_GROUP ?= news

# The name of make, for the messages.  Not MAKE itself in the commands: make would
# run them with -n too.
MAKENAME = $(notdir $(MAKE))

# install-portable.sh takes these as arguments (as BSDmakefile passes them),
# not from the environment.
install bininstall uninstall: all
	@sh ./install-portable.sh "$@" "$(PREFIX)" "$(DESTDIR)" \
	  "$(INSTALL_OWNER)" "$(INSTALL_GROUP)" "$(MAKENAME)"

# The owners of an installed site: show what would change, change it.
show-owners set-owners:
	@sh ./install-portable.sh "$@" "$(PREFIX)" "$(DESTDIR)" \
	  "$(INSTALL_OWNER)" "$(INSTALL_GROUP)" "$(MAKENAME)"

# Maintenance

clean:
	rm -rf obj dbin

distclean: clean
	rm -f config.mk

help:
	@echo 'Targets: all clean distclean install bininstall uninstall help'
	@echo '         show-owners set-owners (the owners of an installed site)'
	@echo 'Default installation prefix: /news'
	@echo 'Use PREFIX=/path to override the installation prefix.'
	@echo 'Use DESTDIR=/path for staged installations.'

# Automatically generated compiler dependencies
-include $(wildcard obj/*.d)

