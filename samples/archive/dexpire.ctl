# Sample dexpire.ctl for an archive.  See ../dexpire.ctl for all options.
#
# No x, l or j: the overview keeps and lists all articles.
#
# a is the size of a new overview index, i the smallest size it can get.
# An article takes 32 bytes.  When the index is full, a new article takes
# the place of the oldest one until dexpireover has made the index larger.
# So give a large group more room than it has articles.
#
*:a2048:i2048
# comp.lang.c:a2097152:i2097152
