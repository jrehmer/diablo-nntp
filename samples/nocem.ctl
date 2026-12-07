##  nocem.ctl - the NoCeM issuers and notice types dnocem(8) acts on (DIABLO)
##
##  Format (the same as INN's nocem.ctl, so INN's file can be used):
##	issuer:type[,type...]
##  issuer	the address in the notice's Issuer pseudo header; it must be
##		equal (case does not matter), not just a part of it
##  type	a notice type (the Type pseudo header), or * for every type
##
##  Lines that start with # and blank lines are ignored.
##
##  A notice is acted on only when its issuer and type are listed here AND
##  the issuer's public key is in the keyring (default /news/pgp/ncmring.gpg,
##  dnocem -k), and gpgv finds the notice's signature good, made by a key
##  whose user id's address is the issuer's address (ignoring case).
##  Import a key with:
##	gpg --no-default-keyring --keyring /news/pgp/ncmring.gpg --import key.asc
##
##  Nothing is trusted until you enable it: review the issuers below, remove
##  the # of the lines you want, and add their keys.  The list is taken from
##  INN's sample of 2026-06-09, which is based on the NoCeM registry:
##	<https://rosalind.home.xs4all.nl/nocemreg/nocemreg.html>

#bleachbot@httrack.com:site,spam
#i2pn2-nocem@i2pn2.org:spam
#news@uni-berlin.de:Admincancel
#nocem@chmurka.net:spam
#nocem@eternal-september.org:bot,misplaced_binary,spam
#pgpmoose@killfile.org:pgpmoose-forged-moderation
#robot@pasdenom.info:site,spam
