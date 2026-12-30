- diablo: with `wireformat on`, `feederarttypes off` and a `feederbuffersize` from 128k to 512k, a connection that gets
  large articles keeps an article buffer of 1 MiB, instead of growing a smaller one again for each article. This takes
  less CPU time, and up to 896 KiB more memory for each connection. A spool with `compresslvl` in
  dspool.ctl does not gain from it.
