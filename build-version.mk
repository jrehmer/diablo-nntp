# Diablo release identification (shared by GNU Make and BSD Make).
# Override at build time: make VERS=6 SUBREV=REL-20261024
#
# Release identifiers after 6-CUR-20261024-BWH have no site suffix.
# The identifier is VERS-SUBREV: the next release, 7.0-REL, sets
# VERS ?= 7.0 and SUBREV ?= REL below when it is cut.
# A site that wants its own mark adds it at build time, for example
# make SUBREV=CUR-20261024-MYSITE
VERS ?= 6
SUBREV ?= CUR-20261024-BWH
