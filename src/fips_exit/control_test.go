package fips_exit

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const (
	a1 = "fd11:2233:4455:6677:8899:aabb:ccdd:0001"
	a2 = "fd11:2233:4455:6677:8899:aabb:ccdd:0002"
)

func addr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return a
}

func TestPingReportsTheDaemonsEpochAndShape(t *testing.T) {
	exit := newFakeExit(t)
	exit.mu.Lock()
	exit.epoch = 42
	exit.counts = true
	exit.mu.Unlock()

	stat, err := exit.Control().Ping()
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if stat.Epoch != 42 || !stat.Resolver || !stat.Counts || stat.Accounts != 0 {
		t.Fatalf("stat = %+v, want epoch 42, resolver true, counts true, accounts 0", stat)
	}
}

// The epoch is how a gate notices that the exit restarted and its account table
// is empty. It must be read from the daemon, never assumed.
func TestEpochChangesWhenTheDaemonRestarts(t *testing.T) {
	exit := newFakeExit(t)
	first, err := exit.Control().Ping()
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	exit.mu.Lock()
	exit.epoch = 2
	exit.mu.Unlock()
	second, err := exit.Control().Ping()
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if first.Epoch == second.Epoch {
		t.Fatalf("epoch did not change across a restart: %d and %d", first.Epoch, second.Epoch)
	}
}

func TestPutMakesAnAccountAndReportsSeats(t *testing.T) {
	exit := newFakeExit(t)
	seats, err := exit.Control().Put("pkg-1", 1000, 0, 0, []netip.Addr{addr(t, a1)}, 0)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if len(seats) != 1 || seats[0].Addr != addr(t, a1) || !seats[0].V4 {
		t.Fatalf("seats = %+v, want one v4 seat at %s", seats, a1)
	}
	acct, ok := exit.accountNamed("pkg-1")
	if !ok {
		t.Fatal("account was not made")
	}
	if acct.granted != 1000 {
		t.Fatalf("granted = %d, want 1000", acct.granted)
	}
}

// THE PROPERTY THAT MAKES A RETRY SAFE: put raises numbers, it never lowers
// them. A gate that reconciles after a lost reply must not be able to shrink a
// balance by re-sending an older total.
func TestPutNeverLowersANumber(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	if _, err := ctl.Put("pkg", 5000, 100, 50, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("put: %v", err)
	}
	// A stale total arrives late.
	if _, err := ctl.Put("pkg", 1000, 10, 5, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("second put: %v", err)
	}
	acct, _ := exit.accountNamed("pkg")
	if acct.granted != 5000 || acct.usedIn != 100 || acct.usedOut != 50 {
		t.Fatalf("a stale put lowered the account: %+v", acct)
	}
}

// A GATE MUST BE ABLE TO RELY ON THIS: re-pushing an account without an end does
// not silently make a time-limited session unlimited.
func TestPutDoesNotClearAnExistingEnd(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	end := uint64(time.Now().Add(time.Hour).Unix())
	if _, err := ctl.Put("timed", 1_000_000, 0, 0, []netip.Addr{addr(t, a1)}, end); err != nil {
		t.Fatalf("put: %v", err)
	}
	// The gate reconciles and forgets the end.
	if _, err := ctl.Put("timed", 1_000_000, 0, 0, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("second put: %v", err)
	}
	acct, _ := exit.accountNamed("timed")
	if acct.until != end {
		t.Fatalf("a put without an end cleared it: until = %d, want %d", acct.until, end)
	}
}

// ...but Until can move an end earlier, which is what a revocation needs.
func TestUntilCanShortenASession(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	far := time.Now().Add(24 * time.Hour)
	if _, err := ctl.Put("timed", 1_000_000, 0, 0, []netip.Addr{addr(t, a1)}, uint64(far.Unix())); err != nil {
		t.Fatalf("put: %v", err)
	}
	soon := time.Now().Add(time.Minute)
	if err := ctl.Until("timed", soon); err != nil {
		t.Fatalf("until: %v", err)
	}
	acct, _ := exit.accountNamed("timed")
	if acct.until != uint64(soon.Unix()) {
		t.Fatalf("until = %d, want %d", acct.until, soon.Unix())
	}
}

// Grant is a total, not an addition: the same grant twice is one grant.
func TestGrantIsATotalNotAnAddition(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	if _, err := ctl.Put("pkg", 100, 0, 0, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := ctl.Grant("pkg", 500); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if err := ctl.Grant("pkg", 500); err != nil {
		t.Fatalf("grant again: %v", err)
	}
	acct, _ := exit.accountNamed("pkg")
	if acct.granted != 500 {
		t.Fatalf("granted = %d, want 500 — a second grant added instead of setting", acct.granted)
	}
}

func TestUsageReportsBothDirectionsAndTheEnd(t *testing.T) {
	exit := newFakeExit(t)
	exit.setAccount("pkg", account{granted: 1000, usedIn: 300, usedOut: 100, until: 99})
	got, err := exit.Control().Usage("pkg")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("usage returned %d accounts", len(got))
	}
	u := got[0]
	if u.Granted != 1000 || u.UsedIn != 300 || u.UsedOut != 100 || u.Until != 99 {
		t.Fatalf("usage = %+v", u)
	}
	// The daemon cuts off on the sum of both directions, not on either alone.
	if u.Spent() != 400 {
		t.Fatalf("spent = %d, want 400", u.Spent())
	}
	if u.Remaining() != 600 {
		t.Fatalf("remaining = %d, want 600", u.Remaining())
	}
}

func TestRemainingFloorsAtZeroWhenOver(t *testing.T) {
	u := Usage{Granted: 100, UsedIn: 80, UsedOut: 80}
	if u.Remaining() != 0 {
		t.Fatalf("remaining = %d, want 0", u.Remaining())
	}
}

func TestEndedRespectsTheTimeBound(t *testing.T) {
	now := time.Now()
	u := Usage{Until: uint64(now.Add(-time.Second).Unix())}
	if !u.Ended(now) {
		t.Fatal("an account whose end has passed must read as ended")
	}
	u = Usage{Until: uint64(now.Add(time.Hour).Unix())}
	if u.Ended(now) {
		t.Fatal("an account ending in an hour must not read as ended")
	}
	u = Usage{}
	if u.Ended(now) {
		t.Fatal("no end must not read as ended")
	}
}

// THE SPLIT I RAISED: drop destroys the numbers, so a gate must read usage
// first. This pins the loss so nobody writes the wrong order.
func TestUsageAfterDropIsRefused(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	if _, err := ctl.Put("ending", 1000, 400, 100, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := ctl.Drop("ending"); err != nil {
		t.Fatalf("drop: %v", err)
	}
	_, err := ctl.Usage("ending")
	if err == nil {
		t.Fatal("usage after drop answered; if the daemon has grown a settle-then-drop, this client can rely on it and this test should say so")
	}
	var refusal Refusal
	if !errors.As(err, &refusal) || refusal.Reason != "no-account" {
		t.Fatalf("usage after drop = %v, want a no-account refusal", err)
	}
}

func TestCheckSaysFreeMemberOrStatic(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()

	free, err := ctl.Check(addr(t, a1))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if free.Verdict != "free" || !free.V4 {
		t.Fatalf("check = %+v, want free with v4", free)
	}

	if _, err := ctl.Put("pkg", 100, 0, 0, []netip.Addr{addr(t, a1)}, 0); err != nil {
		t.Fatalf("put: %v", err)
	}
	member, err := ctl.Check(addr(t, a1))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if member.Verdict != "member" || member.Account != "pkg" || !member.V4 {
		t.Fatalf("check = %+v, want member pkg v4", member)
	}
}

// The daemon's own name rule, enforced before a command is built: an account
// name that carried a space or newline would otherwise become extra words.
func TestAccountNamesAreValidatedBeforeSending(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	for _, bad := range []string{"", "has space", "new\nline", "semi;colon", "quote\"d", strings.Repeat("x", 65)} {
		if _, err := ctl.Put(bad, 100, 0, 0, nil, 0); err == nil {
			t.Fatalf("put accepted %q as an account name", bad)
		}
		if err := ctl.Grant(bad, 100); err == nil {
			t.Fatalf("grant accepted %q", bad)
		}
		if err := ctl.Drop(bad); err == nil {
			t.Fatalf("drop accepted %q", bad)
		}
	}
	if len(exit.Commands()) != 0 {
		t.Fatalf("a rejected name still reached the daemon: %v", exit.Commands())
	}
}

// Addresses are the daemon's rule too: fd00::/8 only. A non-FIPS address must
// never be put on the command line.
func TestNonFIPSmembersAreRefusedBeforeSending(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	for _, bad := range []string{"2001:db8::1", "10.0.0.1", "::1"} {
		if _, err := ctl.Put("pkg", 100, 0, 0, []netip.Addr{addr(t, bad)}, 0); err == nil {
			t.Fatalf("put accepted %s as a member", bad)
		}
	}
	if len(exit.Commands()) != 0 {
		t.Fatalf("a refused address reached the daemon: %v", exit.Commands())
	}
}

func TestMembersAreSortedSoARetriedCommandIsIdentical(t *testing.T) {
	exit := newFakeExit(t)
	ctl := exit.Control()
	if _, err := ctl.Put("pkg", 100, 0, 0, []netip.Addr{addr(t, a2), addr(t, a1)}, 0); err != nil {
		t.Fatalf("put: %v", err)
	}
	first := exit.Commands()[0]
	if _, err := ctl.Put("pkg", 100, 0, 0, []netip.Addr{addr(t, a1), addr(t, a2)}, 0); err != nil {
		t.Fatalf("put again: %v", err)
	}
	second := exit.Commands()[1]
	if first != second {
		t.Fatalf("the same member set rendered two different commands:\n%s\n%s", first, second)
	}
}

// A daemon without accounts answers every account command with
// no-accounts-here, which is a configuration fact a gate must report, not retry.
func TestNoAccountsIsItsOwnError(t *testing.T) {
	exit := newFakeExit(t)
	exit.mu.Lock()
	exit.noAccounts = true
	exit.mu.Unlock()
	_, err := exit.Control().Put("pkg", 100, 0, 0, nil, 0)
	if !errors.Is(err, ErrNoAccounts) {
		t.Fatalf("put against a daemon without accounts = %v, want ErrNoAccounts", err)
	}
	// stat still answers, so a gate can tell "no accounts" from "no socket".
	if _, err := exit.Control().Ping(); err != nil {
		t.Fatalf("stat should still answer: %v", err)
	}
}

func TestNoSocketIsAConnectError(t *testing.T) {
	ctl := Control{Path: "/nonexistent/control.sock"}
	_, err := ctl.Ping()
	if !errors.Is(err, ErrControlConnect) {
		t.Fatalf("ping with no socket = %v, want ErrControlConnect", err)
	}
}

func TestUnknownAccountIsARefusalNotAProtocolError(t *testing.T) {
	exit := newFakeExit(t)
	_, err := exit.Control().Usage("ghost")
	var refusal Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("usage of an unknown account = %v, want a Refusal", err)
	}
	if refusal.Reason != "no-account" {
		t.Fatalf("refusal reason = %q, want no-account", refusal.Reason)
	}
	if errors.Is(err, ErrControlProtocol) {
		t.Fatal("a refusal must not be reported as a protocol error")
	}
}

// Usage with no name lists everything, which is how a gate reconciles after a
// restart without asking account by account.
func TestUsageListsEveryAccount(t *testing.T) {
	exit := newFakeExit(t)
	exit.setAccount("a", account{granted: 10})
	exit.setAccount("b", account{granted: 20})
	all, err := exit.Control().Usage("")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("usage listed %d accounts, want 2", len(all))
	}
}
