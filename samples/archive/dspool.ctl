# Sample dspool.ctl for an archive.  See ../dspool.ctl for all options.
#
# No minfree, maxsize or keeptime: dexpire finds nothing to remove.
#
spool 00
end
metaspool archive
    spool	00
end
expire	*	archive
