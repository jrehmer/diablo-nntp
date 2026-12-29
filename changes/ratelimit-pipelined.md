- dreaderd: with a `ratelimit` that is not the same for all commands, a command sent before the reply to the one before it was out no longer changes the limit of
  that reply: an article or list still queued goes out at its own command's limit before the next command is run (D-741).
