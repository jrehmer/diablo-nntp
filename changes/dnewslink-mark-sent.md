- dnewslink: a realtime feed (`realtime` in dnewsfeeds) that is stopped and started again no longer sends the articles
  of its current queue file a second time (D-757). A reader that gives its own article numbers showed them twice.
  dnewslink now puts a `#` over the first character of an article's line in the queue file when the peer has accepted
  the article or refused it for good, and skips these lines later. Articles without such an answer are sent again, as
  before. The old version has marked nothing, so the restart for this upgrade still sends the current queue file again.
  OUTQ does not count the marked lines.
  **Going back to 7.0-REL or older:** first let dnewslink send the queue files, or empty the queue. Those versions can
  skip articles that follow a line with `#` (D-598).
