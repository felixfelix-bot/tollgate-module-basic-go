package fips_exit

import (
	"errors"
	"net/netip"
	"testing"
	"time"
)

// A gate wired to a fake exit, with a buyer whose key derives the address the
// exit will see. This is the whole path: verify the claim, ask the exit, read
// usage, grant.
type harness struct {
	exit  *fakeExit
	gate  *Gate
	buyer buyer
	terms Terms
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	exit := newFakeExit(t)
	now := baseTime
	b := newBuyer(t)
	exitKey := newBuyer(t).key

	gate := &Gate{
		Exit:   exit.Control(),
		Nonces: NewNonceCache(64, now),
		Now:    func() time.Time { return now },
	}
	return &harness{
		exit:  exit,
		gate:  gate,
		buyer: b,
		now:   now,
		terms: Terms{ExitKey: exitKey, PriceSats: 210, Mode: BillingBytes, Bytes: 1_000_000, TTL: 10 * time.Minute},
	}
}

// purchased builds a claim over the harness's terms, as a buyer would.
func (h *harness) purchased(t *testing.T, account string) Purchase {
	t.Helper()
	challenge, err := h.gate.Issue(h.terms)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	claim := Claim{
		Challenge: challenge,
		Buyer:     h.buyer.key,
		Sig:       h.buyer.sign(t, challenge.Canonical()),
	}
	return Purchase{Claim: claim, Account: account}
}

// THE THING THAT WAS NEVER CONNECTED: a verified claim becomes an account the
// exit actually applies, at the address the transport observed.
func TestVerifiedClaimBecomesAnAccount(t *testing.T) {
	h := newHarness(t)
	p := h.purchased(t, "pkg-abc")
	source := h.buyer.key.OuterAddress()

	usage, err := h.gate.Admit(p, h.terms, source)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if usage.Granted != h.terms.Bytes {
		t.Fatalf("granted = %d, want %d", usage.Granted, h.terms.Bytes)
	}

	// The exit really holds it, with the buyer as a member.
	acct, ok := h.exit.accountNamed("pkg-abc")
	if !ok {
		t.Fatal("the exit has no account after a successful admit")
	}
	if acct.granted != h.terms.Bytes {
		t.Fatalf("exit granted = %d, want %d", acct.granted, h.terms.Bytes)
	}
	if len(acct.members) != 1 || acct.members[0] != source.String() {
		t.Fatalf("exit members = %v, want [%s]", acct.members, source)
	}
}

// A CLAIM THAT DOES NOT VERIFY MUST NEVER REACH THE SOCKET. Granting is the
// irreversible half, so a stolen npub has to fail before any command is sent.
func TestStolenNpubNeverReachesTheExit(t *testing.T) {
	h := newHarness(t)
	p := h.purchased(t, "pkg-stolen")
	p.Claim.Buyer = newBuyer(t).key // someone else's key, signed by ours

	if _, err := h.gate.Admit(p, h.terms, p.Claim.Buyer.OuterAddress()); !errors.Is(err, ErrClaimSignature) {
		t.Fatalf("admit with a stolen npub = %v, want ErrClaimSignature", err)
	}
	if sent := h.exit.Commands(); len(sent) != 0 {
		t.Fatalf("a claim that failed verification still sent commands: %v", sent)
	}
}

// A claim proved from another peer's tunnel fails at binding, before the socket.
func TestClaimFromAnotherTunnelNeverReachesTheExit(t *testing.T) {
	h := newHarness(t)
	p := h.purchased(t, "pkg-other")
	otherTunnel := newBuyer(t).key.OuterAddress()

	if _, err := h.gate.Admit(p, h.terms, otherTunnel); !errors.Is(err, ErrClaimUnbound) {
		t.Fatalf("admit from another tunnel = %v, want ErrClaimUnbound", err)
	}
	if sent := h.exit.Commands(); len(sent) != 0 {
		t.Fatalf("an unbound claim still sent commands: %v", sent)
	}
}

// A reused nonce is refused, so a captured claim cannot buy twice.
func TestAReplayedClaimIsRefused(t *testing.T) {
	h := newHarness(t)
	p := h.purchased(t, "pkg-replay")
	source := h.buyer.key.OuterAddress()

	if _, err := h.gate.Admit(p, h.terms, source); err != nil {
		t.Fatalf("first admit: %v", err)
	}
	if _, err := h.gate.Admit(p, h.terms, source); !errors.Is(err, ErrNonceReused) {
		t.Fatalf("second admit with the same claim = %v, want ErrNonceReused", err)
	}
}

// THE ONE THAT COSTS MONEY IF MISSED: a peer whose inner IPv4 is another
// client's would be IPv6-only, and fips2go speaks IPv4. It must be refused
// before the sale, not discovered as an unusable package afterwards.
func TestIPv6OnlyMemberIsRefusedBeforeTheSale(t *testing.T) {
	h := newHarness(t)
	// A different peer already took the inner IPv4 this one would derive.
	source := h.buyer.key.OuterAddress()
	_, inner := Derive(h.buyer.key)
	clashing := netip.AddrFrom16(inner.As16())
	// The fake reports any existing member's address as taken by "member".
	h.exit.setAccount("someone-else", account{granted: 1, members: []string{clashing.String()}})
	h.exit.mu.Lock()
	h.exit.v4Held = map[string]bool{source.String(): false}
	h.exit.mu.Unlock()

	p := h.purchased(t, "pkg-v6")
	_, err := h.gate.Admit(p, h.terms, source)
	if !errors.Is(err, ErrNoInnerV4) {
		t.Fatalf("admit of an IPv6-only member = %v, want ErrNoInnerV4", err)
	}
}

// An address on the operator's static list is carried unmetered; selling it an
// account takes money for access it already has.
func TestStaticallyListedAddressIsNotSold(t *testing.T) {
	h := newHarness(t)
	source := h.buyer.key.OuterAddress()
	h.exit.mu.Lock()
	h.exit.static = map[string]bool{source.String(): true}
	h.exit.mu.Unlock()

	p := h.purchased(t, "pkg-static")
	if _, err := h.gate.Admit(p, h.terms, source); !errors.Is(err, ErrAlreadyListed) {
		t.Fatalf("admit of a listed address = %v, want ErrAlreadyListed", err)
	}
}

// A time-sold session is a grant too large to use up PLUS an end, and the end is
// what stops it — without the gate running.
func TestTimeSoldSessionCarriesAnEnd(t *testing.T) {
	h := newHarness(t)
	h.terms.Mode = BillingTime
	h.terms.Duration = 90 * time.Minute
	p := h.purchased(t, "pkg-time")
	source := h.buyer.key.OuterAddress()

	usage, err := h.gate.Admit(p, h.terms, source)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	want := uint64(h.now.Add(90 * time.Minute).Unix())
	if usage.Until != want {
		t.Fatalf("until = %d, want %d", usage.Until, want)
	}
	if usage.Granted != timeGrant {
		t.Fatalf("granted = %d, want the time grant %d", usage.Granted, timeGrant)
	}
	acct, _ := h.exit.accountNamed("pkg-time")
	if acct.until != want {
		t.Fatalf("the exit's end = %d, want %d", acct.until, want)
	}
}

// A top-up raises the grant and keeps the usage the exit has already counted.
// It must not reset usedIn to zero, which would hand the buyer free bytes.
func TestATopUpKeepsTheUsageAlreadyCounted(t *testing.T) {
	h := newHarness(t)
	source := h.buyer.key.OuterAddress()
	h.exit.setAccount("pkg-top", account{granted: 100, usedIn: 40, usedOut: 10, members: []string{source.String()}})

	p := h.purchased(t, "pkg-top")
	usage, err := h.gate.Admit(p, h.terms, source)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if usage.UsedIn != 40 || usage.UsedOut != 10 {
		t.Fatalf("the top-up reset usage: %+v", usage)
	}
	// The returned usage is built from what the gate read, so the assertion that
	// matters is on the EXIT's own state: a Put that sent zeros would hand the
	// buyer the bytes already spent while this function still reported them.
	acct, _ := h.exit.accountNamed("pkg-top")
	if acct.usedIn != 40 || acct.usedOut != 10 {
		t.Fatalf("the exit's usage was reset by the top-up: %+v", acct)
	}
	// The grant moves to the larger of what was there and what was bought.
	if usage.Granted != h.terms.Bytes {
		t.Fatalf("granted = %d, want %d", usage.Granted, h.terms.Bytes)
	}
}

// A top-up for less than the account already has must not shrink the grant: the
// buyer paid for the larger one.
func TestATopUpNeverShrinksAGrant(t *testing.T) {
	h := newHarness(t)
	source := h.buyer.key.OuterAddress()
	h.exit.setAccount("pkg-big", account{granted: 5_000_000, members: []string{source.String()}})

	h.terms.Bytes = 1000
	p := h.purchased(t, "pkg-big")
	usage, err := h.gate.Admit(p, h.terms, source)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if usage.Granted != 5_000_000 {
		t.Fatalf("granted = %d, want the existing 5000000", usage.Granted)
	}
}

// REPUSH: after the exit restarts its table is empty, so the gate must put every
// account back WITH its end. A push without the end would carry a time-sold
// session forever.
func TestRepushRestoresTheEndAfterARestart(t *testing.T) {
	h := newHarness(t)
	end := uint64(h.now.Add(time.Hour).Unix())
	accounts := []Usage{
		{Name: "pkg-a", Granted: 1000, UsedIn: 100, UsedOut: 50, Until: end},
		{Name: "pkg-b", Granted: 2000, UsedIn: 7, UsedOut: 3},
	}
	if err := h.gate.Repush(accounts); err != nil {
		t.Fatalf("repush: %v", err)
	}
	a, ok := h.exit.accountNamed("pkg-a")
	if !ok {
		t.Fatal("repush did not restore pkg-a")
	}
	if a.until != end {
		t.Fatalf("pkg-a end = %d, want %d — a repush that loses the end carries a timed session forever", a.until, end)
	}
	if a.granted != 1000 || a.usedIn != 100 || a.usedOut != 50 {
		t.Fatalf("pkg-a numbers = %+v", a)
	}
}

// END SESSION: read the totals, then drop — because drop destroys them and a
// later usage answers no-account.
func TestEndSessionReturnsTheFinalUsage(t *testing.T) {
	h := newHarness(t)
	source := h.buyer.key.OuterAddress()
	h.exit.setAccount("pkg-end", account{granted: 1000, usedIn: 400, usedOut: 100, members: []string{source.String()}})

	final, err := h.gate.EndSession("pkg-end")
	if err != nil {
		t.Fatalf("end session: %v", err)
	}
	if final.UsedIn != 400 || final.UsedOut != 100 {
		t.Fatalf("final usage = %+v, want the numbers as they stood", final)
	}
	if _, ok := h.exit.accountNamed("pkg-end"); ok {
		t.Fatal("the account survived an end session")
	}
}

// Ending a session that is already gone is not an error: a gate reconciling
// after a restart must be able to converge without treating absence as failure.
func TestEndSessionOfAMissingAccountIsNotAnError(t *testing.T) {
	h := newHarness(t)
	if _, err := h.gate.EndSession("never-was"); err != nil {
		t.Fatalf("end session of an unknown account = %v, want nil", err)
	}
}

// The gate must never grant an account for an exit that has no accounts at all:
// that is a misconfiguration to report, not a purchase to half-apply.
func TestAdmitAgainstADaemonWithoutAccountsFails(t *testing.T) {
	h := newHarness(t)
	h.exit.mu.Lock()
	h.exit.noAccounts = true
	h.exit.mu.Unlock()

	p := h.purchased(t, "pkg-noacct")
	_, err := h.gate.Admit(p, h.terms, h.buyer.key.OuterAddress())
	if !errors.Is(err, ErrNoAccounts) {
		t.Fatalf("admit against a daemon without accounts = %v, want ErrNoAccounts", err)
	}
}
