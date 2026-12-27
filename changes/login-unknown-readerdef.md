- dreaderd: a login whose password file, database or backend names a readerdef that `dreader.access` does not define is now refused, and the general log names the user and the readerdef. Before, the user got the rights of the readerdef `DEFAULT` (D-681).
  Before the upgrade, compare these with the readerdefs in `dreader.access`:
  - the third field of the password file of `file`;
  - the names stored behind the passwords in the database of `db`;
  - the `110 <readerdef>` answers of a Perl script or a netremote server;
  - the Filter-Id that a RADIUS server sends. dreaderd takes a Filter-Id for the name of the readerdef. Users of a server that sends it for another purpose had `DEFAULT` until now and are refused after the upgrade.

  Trailing blanks and a CR (a file with CR LF line ends) are part of the name, and so is a LF at the end of a Perl script's answer. After the upgrade, the log says `the authentication backend names the readerdef` for a name that is not defined.
