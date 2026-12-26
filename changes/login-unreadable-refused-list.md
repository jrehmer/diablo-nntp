- dreaderd: when a list of refused users (`db/reject.db`, or a `!` list in an authdef) cannot be read, the login is now refused and the general log names the list and the reason. Before, the user was taken as not listed (D-682). No `reject.db`, and an empty one, still reject nobody.
  Before the upgrade, if `db/reject.db` is there:
  - the news user must be able to read it;
  - it must be a Berkeley DB btree file that this dreaderd can open, or empty. A hash file, or a file of another library version, was ignored without a word until now and refuses every login after the upgrade.

  When every login is refused, look in the log for `cannot read the reject database`.
