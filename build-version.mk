# Diablo release identification (shared by GNU Make and BSD Make).
# Override at build time: make VERS=7.0.2 SUBREV=REL-MYSITE
#
# Release identifiers after 6-CUR-20261024-BWH have no site suffix.
# The identifier is VERS-SUBREV: this release, 7.0.2-REL, sets
# VERS ?= 7.0.2 and SUBREV ?= REL below.
# A site that wants its own mark adds it at build time, for example
# make VERS=7.0.2 SUBREV=REL-MYSITE
VERS ?= 7.0.2
SUBREV ?= REL
