- diablo: a Message-ID that the offer filter refuses no longer stays reserved, so the next CHECK or IHAVE of it is not
  answered "try again later" for an article that nobody is sending (D-736).
- diablo: the same when the connection ends in the middle of an article that was offered with CHECK or IHAVE (D-737). A refused
  article gives free only a reservation of its own connection.
- diablo: with a `dontstore` metaspool an article that the history does not take is no longer answered 235 or 239: a
  duplicate is refused, and after a failed history write the peer is asked to offer it again (D-738).
- diablo: a session that loses its pipe to the master process no longer cuts the article it has just recorded out of
  the spool file (D-739).
