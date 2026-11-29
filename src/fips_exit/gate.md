# The gate: driving a paid FIPS exit's accounts

Scope: `control.go`, `control_accounts.go`, `gate.go` in package `fips_exit`.
It speaks `fips-exitd`'s control socket and connects the peer-claim layer
(`claim.go`) to the exit's accounts. It holds no wallet, checks no payment, and
decides no price.

## Why this exists

Two halves were built separately and neither had a caller:
`claim.go` proves *who* is asking and *for which tunnel*; the exit's accounts
apply *how much and until when*. Nothing joined them, so a verified claim could
not become access and an account could not be scoped to a buyer.

The split is the one both designs assume:

```
        gate (this package)                   exit (fips-exitd)
   verify the claim, refuse early   ──▶   put / grant / until / drop
   decide, then speak the socket          apply, in memory
   the truth after a restart        ◀──   usage / stat (epoch)
```

## The order in `Admit`, and why it cannot be reordered

1. **Verify.** A claim that fails here must never reach the socket. `put` is the
   irreversible half, so a stolen npub has to be refused before any command is
   sent. Tested by `TestStolenNpubNeverReachesTheExit` and
   `TestClaimFromAnotherTunnelNeverReachesTheExit`, both of which assert the
   fake exit received **no commands at all**.
2. **`check`.** The daemon derives a member's inner IPv4 from its key, and two
   peers can collide on it. The second is carried **IPv6 only**, and fips2go
   sends IPv4 only — so that is a package the buyer cannot use. It is refused
   with `ErrNoInnerV4` before money moves, not discovered afterwards.
3. **`usage` before `put`.** The push must carry the totals the account
   already has. This is defensive rather than load-bearing — the daemon only
   ever *raises* numbers, so a push of zeros could not lower them anyway (that
   redundancy is why mutating this step does not fail a test).
4. **`put`.** Last, because it is the step that admits someone.

An address on the operator's static list gets `ErrAlreadyListed`: it is carried
unmetered, and selling it an account takes money for access it already has.

## What a gate must do because the socket cannot

These are not gaps in the exit; they are the other side of the contract.

- **The end belongs to the gate.** Accounts live in the daemon's memory and are
  gone after a restart. `put` never shortens an end and never clears one, but it
  also cannot *remember* one the gate fails to send. `Repush` therefore carries
  each account's `until`; `TestRepushRestoresTheEndAfterARestart` fails loudly if
  it stops, because the consequence is a time-sold session carried forever.
- **`stat`'s epoch is the restart signal.** A changed epoch means an empty table
  and a full repush. The gate reads it; nothing is assumed.
- **Bytes between the last `usage` and a restart are forgiven**, in the client's
  favour. Never compute a refund from `granted - used` alone; reconcile against
  what was last observed and accept that the delta is a gift.
- **`usage` is a poll, so the cutoff is soft.** The daemon stops on
  `used_in + used_out`, and the packet that crosses the line is still carried
  (one per thread). A session sold by **time** must lean on `until` for the hard
  stop and treat bytes as something to watch, not to enforce.

## The one thing that cannot be worked around

`drop` destroys the numbers, and a later `usage <name>` answers `err no-account`.
So `EndSession` **reads usage first, then drops**, and returns the final window;
`TestUsageAfterDropIsRefused` pins the loss so nobody writes the wrong order.
A gate that drops before reading loses the last bytes of every session.

## Reply shapes

The daemon has two, and a client that conflates them loses half its answers:

- `usage` / `clients`: one line per record, then a bare `ok <n>`.
- `stat` / `check` / `put` / `members`: the whole answer **on the terminator
  line** — `ok epoch=1 accounts=0 resolver=1 counts=0`, `ok member pkg v4`,
  `ok fd11::1 v4`.

`finish` keeps both: payload lines and the terminator.

## What is deliberately not here

- No payment verification, no Cashu, no price list, no HTTP. A caller settles
  money and then calls `Admit`.
- No persistence. The gate's own store of sold accounts is the caller's, and it
  must be durable — the daemon's is not.
- **No live exit was exercised.** These tests run against a fake that mirrors the
  daemon's parser (`main.rs`, `control_reply`), including its refusals. That
  proves the client speaks the right shape and refuses the right mistakes. It
  does **not** prove a real `fips-exitd` behaves this way: the daemon needs raw
  sockets, a TUN and a `fd…` mesh address to start, so the live run belongs on a
  machine with a mesh.

## Socket access

`/run/fips-exit/control.sock` is opened to group `fips-exit` (mode 0660, its
directory 0750) when `ACCESS=paid`. A gate running as a separate service user
must be in that group; with `--control` the socket stays root's alone. If the
group is missing the daemon says so and the socket stays root-only, which
surfaces here as `ErrControlConnect`, not as a refusal.
