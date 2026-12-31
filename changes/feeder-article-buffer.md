- diablo: with `wireformat on`, `feederarttypes off` and a `feederbuffersize` from 128k to 512k, a connection that gets
  articles too large for its buffer but small enough for a 1 MiB buffer uses the larger buffer for later articles.
  This saves CPU time and can take up to 896 KiB more memory per connection. Storing an article too large for
  that buffer or one compressed on the spool resets the buffer to the configured size.
