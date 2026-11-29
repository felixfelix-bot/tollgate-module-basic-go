- **A paid FIPS exit's accounts can now be driven by a TollGate gate.**
  `fips_exit.Control` speaks `fips-exitd`'s control socket — `put`, `grant`,
  `until`, `members`, `usage`, `check`, `drop`, `stat` — as totals rather than
  differences, so a command whose reply was lost is safe to resend. `Gate.Admit`
  joins the peer-claim layer to those accounts in the only order that cannot lose
  money: verify the claim, ask the exit whether the member can actually be seated
  (a colliding inner IPv4 means IPv6-only, which fips2go cannot use), read usage,
  then grant. `Gate.EndSession` reads usage *before* dropping, because `drop`
  destroys the numbers and the last window of a session is otherwise lost.
  `Gate.Repush` restores every account with its end after the daemon's epoch
  changes, since accounts live in the daemon's memory and a push that forgot the
  end would carry a time-sold session forever. No payment, wallet or price logic
  is here; a caller settles money and then admits.
