Keep reader `501 Bad range` replies within the 512-octet NNTP initial-line
limit and terminated with CRLF when an OVER, HDR, or LISTGROUP range is long.
The diagnostic shows a bounded prefix of the bad range so a following
pipelined reply starts on its own line.
