package fips_exit

import (
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

// Gate turns a verified Claim into a fips-exitd account. It is the seam between
// the two halves that were built separately: the decision (claim.go, which
// proves who is asking and for which tunnel) and the enforcement (the exit's
// accounts, which the daemon applies).
//
// The division of labour is the one both designs assume:
//
//   - The gate decides. It verifies the claim, checks the exit can seat the
//     member, and reads usage before taking money.
//   - The exit applies. It learns only "this address belongs to account A,
//     which may use N bytes until T".
//   - The gate is the truth after a restart. The daemon keeps accounts in
//     memory; when its epoch changes, the gate pushes everything again.
//
// What this type deliberately does not do: verify payment, hold a wallet, or
// decide a price. Those belong above it. It also does not make the exit
// trustworthy — a passing test here says the sequencing is right, not that a
// live daemon behaved.
type Gate struct {
	// Exit is the control socket.
	Exit Control
	// Nonces is the replay bound for challenges. It is in-memory only, which is
	// why the challenge TTL has to stay short.
	Nonces *NonceCache
	// Now is the clock, defaulting to time.Now. Tests set it.
	Now func() time.Time
}

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Terms is what the gate offers a buyer before any money moves.
type Terms struct {
	// ExitKey is the exit's own peer key, which the challenge is signed by and
	// bound to: a proof for one exit is useless at another.
	ExitKey PeerKey
	// PriceSats is what the purchase costs.
	PriceSats uint64
	// Mode is what the grant is bounded by.
	Mode BillingMode
	// Bytes is the grant for BillingBytes.
	Bytes uint64
	// Duration bounds a BillingTime session. Zero means no time bound.
	Duration time.Duration
	// TTL bounds how long the bought access lasts once granted, independent of
	// Duration: it is how long the challenge stays valid, so a replay cannot
	// stretch a session.
	TTL time.Duration
}

// Purchase is a claim that has been verified and is ready to become an account.
type Purchase struct {
	Claim Claim
	// Account names the account in the daemon. It must satisfy the exit's own
	// name rule.
	Account string
}

// Issue makes the challenge a buyer must sign. Delivery is out of band from
// payment, which is the point: the buyer signs terms it was shown, and the
// signature cannot be moved to cheaper terms.
func (g *Gate) Issue(terms Terms) (Challenge, error) {
	if terms.TTL <= 0 {
		return Challenge{}, errors.New("fips_exit: terms need a positive TTL")
	}
	return NewChallenge(cryptorand.Reader, g.now(), terms.TTL, terms.ExitKey, terms.PriceSats, terms.Mode)
}

// Admit is the whole purchase in the order that cannot lose money: it verifies
// the claim, asks the exit whether the member can actually be seated, reads
// usage for the account BEFORE touching it, and only then grants.
//
// The order matters at every step:
//
//  1. Verify first. A claim that fails here must not reach the socket at all,
//     because granting an account is the irreversible half.
//  2. Check second. `check free v4` failing means this peer's derived inner IPv4
//     is held by someone else, so the member would be carried for IPv6 only.
//     fips2go sends IPv4 only, so that is a package the buyer cannot use. It
//     must be refused before payment, not discovered afterwards.
//  3. Usage third, and before the grant. The gate needs the totals it is about
//     to raise so that a restart-and-repush does not look like fresh usage.
//  4. Grant last.
func (g *Gate) Admit(p Purchase, terms Terms, observedSource netip.Addr) (Usage, error) {
	if err := p.Claim.Verify(g.now(), observedSource); err != nil {
		return Usage{}, err
	}
	if g.Nonces != nil {
		if err := g.Nonces.Use(p.Claim.Challenge.Nonce, p.Claim.Challenge.ExpiresAt, g.now()); err != nil {
			return Usage{}, err
		}
	}
	if !ValidAccountName(p.Account) {
		// The account name is derived from the buyer's key by the caller, so a
		// bad one is a programming error, not a refusal to bill.
		return Usage{}, fmt.Errorf("fips_exit: %q is not an account name", p.Account)
	}

	member := observedSource
	seated, err := g.Exit.Check(member)
	if err != nil {
		return Usage{}, err
	}
	switch seated.Verdict {
	case "free":
		if !seated.V4 {
			return Usage{}, ErrNoInnerV4
		}
	case "member":
		// Already ours to serve: a top-up, not a new sale.
	default:
		// `static`: this address is on the operator's list and is carried
		// unmetered. Selling it an account would take money for access it
		// already has, so this is refused rather than silently accepted.
		return Usage{}, ErrAlreadyListed
	}

	granted, until := terms.grant(g.now())

	// Read before writing: the totals the account has now, so the push is a
	// genuine total and not a reset.
	var usedIn, usedOut uint64
	existing, err := g.Exit.Usage(p.Account)
	if err != nil {
		var refusal Refusal
		if !errors.As(err, &refusal) || refusal.Reason != "no-account" {
			return Usage{}, err
		}
		// A new account: no totals yet, which is exactly zero.
	} else if len(existing) > 0 {
		usedIn, usedOut = existing[0].UsedIn, existing[0].UsedOut
		// A top-up raises the grant; it never moves the end earlier, and the
		// daemon would not let it anyway.
		if existing[0].Granted > granted {
			granted = existing[0].Granted
		}
	}

	if _, err := g.Exit.Put(p.Account, granted, usedIn, usedOut, []netip.Addr{member}, until); err != nil {
		return Usage{}, err
	}
	return Usage{Name: p.Account, Granted: granted, UsedIn: usedIn, UsedOut: usedOut, Until: until}, nil
}

// ErrNoInnerV4 reports that the member's derived inner IPv4 address is another
// client's, so it would be carried for IPv6 only. fips2go speaks IPv4, which
// makes this a purchase that cannot work: refuse it before the money moves.
var ErrNoInnerV4 = errors.New("fips_exit: this peer's inner IPv4 is held by another client; it would be IPv6-only and fips2go cannot use it")

// ErrAlreadyListed reports an address that is on the operator's static list. It
// is carried without metering, so selling it an account takes money for access
// it already has.
var ErrAlreadyListed = errors.New("fips_exit: this address is on the operator's list and is carried unmetered")

// grant is the numbers a sale puts on the account, and its end if it has one.
func (t Terms) grant(now time.Time) (uint64, uint64) {
	var granted uint64
	var until uint64
	switch t.Mode {
	case BillingTime:
		// A session sold as time is a grant too large to use up, plus an end.
		// The end is what actually stops it, and it does so without the gate
		// running — which is the whole reason `until` exists.
		granted = timeGrant
		if t.Duration > 0 {
			until = uint64(now.Add(t.Duration).Unix())
		}
	case BillingBytes:
		granted = t.Bytes
	}
	return granted, until
}

// timeGrant is the byte ceiling put on a time-sold account. It is the daemon's
// own maximum for one number divided down, chosen so that a real session cannot
// exhaust it in the time it is sold for and so that adding traffic to it cannot
// wrap.
const timeGrant uint64 = 1 << 40 // one tebibyte

// Repush is what a gate calls when the exit has restarted. The daemon keeps
// accounts in memory and its epoch changes on every start, so after a change the
// gate must put every account back — WITH its end, because a put that omits one
// leaves the daemon with no end at all for a session sold as time.
//
// Everything in accounts is pushed; nothing is invented. Accounts the gate no
// longer knows about are left alone rather than dropped, because a drop here
// would be the gate guessing about money it cannot see.
func (g *Gate) Repush(accounts []Usage) error {
	for _, a := range accounts {
		if !ValidAccountName(a.Name) {
			return fmt.Errorf("fips_exit: %q is not an account name", a.Name)
		}
		// members are replaced separately by the caller that knows them; this
		// only restores the numbers and the end.
		if _, err := g.Exit.Put(a.Name, a.Granted, a.UsedIn, a.UsedOut, nil, a.Until); err != nil {
			return err
		}
	}
	return nil
}

// EndSession closes an account the way that keeps the last window of usage: it
// reads the totals FIRST, because drop destroys them and a later usage answers
// `no-account`. The returned Usage is the final one, or zero if the account had
// already gone.
func (g *Gate) EndSession(account string) (Usage, error) {
	final, err := g.Exit.Usage(account)
	if err != nil {
		var refusal Refusal
		if errors.As(err, &refusal) && refusal.Reason == "no-account" {
			return Usage{}, nil
		}
		return Usage{}, err
	}
	var last Usage
	if len(final) > 0 {
		last = final[0]
	}
	if err := g.Exit.Drop(account); err != nil {
		var refusal Refusal
		if errors.As(err, &refusal) && refusal.Reason == "no-account" {
			return last, nil
		}
		return last, err
	}
	return last, nil
}
