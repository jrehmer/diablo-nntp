- diablo: a Message-ID that the offer filter refuses no longer stays reserved, so the next CHECK or IHAVE of it is not
  answered "try again later" for an article that nobody is sending.
- diablo: the same when the connection ends in the middle of an article that was offered with CHECK or IHAVE.
- diablo: with a `dontstore` metaspool an article that the history does not take is no longer answered 235 or 239: a
  duplicate is refused, and after a failed history write the peer is asked to offer it again.
