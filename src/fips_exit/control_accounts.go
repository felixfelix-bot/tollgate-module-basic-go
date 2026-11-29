package fips_exit

import (
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Account name rules, copied from the daemon's own parser: 1 to 64 characters of
// A-Z a-z 0-9 . _ - . Checked here so a name the daemon would refuse is our
// error before a command is sent, and so an account name can never be built out
// of caller input that carries a space or a newline into the command line.
const maxAccountName = 64

// MaxMembers is the daemon's ceiling on one account's members.
const MaxMembers = 32

// ValidAccountName reports whether the daemon would accept this account name.
func ValidAccountName(name string) bool {
	if len(name) == 0 || len(name) > maxAccountName {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// fipsAddress is the daemon's address rule: an IPv6 address in fd00::/8. It
// refuses anything else, so refusing it here keeps a malformed peer key out of
// the command line instead of half-applying an account.
func fipsAddress(addr netip.Addr) (string, error) {
	if !addr.IsValid() || !addr.Is6() || addr.Is4In6() {
		return "", fmt.Errorf("fips_exit: %s is not a FIPS address", addr)
	}
	if addr.As16()[0] != 0xfd {
		return "", fmt.Errorf("fips_exit: %s is not in fd00::/8", addr)
	}
	return addr.String(), nil
}

// Put makes an account or raises it to these totals, replacing its members.
//
// `until` is the end in Unix seconds, 0 for none. The daemon only ever moves an
// end LATER on an existing account, so a re-push cannot shorten a session that
// was extended meanwhile — and, importantly, a Put that omits the end (zero)
// does not clear one either. That means the gate must send the end it actually
// sold every time; the daemon will not remember it for us across its own
// restart.
func (c Control) Put(name string, granted, usedIn, usedOut uint64, members []netip.Addr, until uint64) ([]Seat, error) {
	command, err := putCommand(name, granted, usedIn, usedOut, members, until)
	if err != nil {
		return nil, err
	}
	r, err := c.run(command)
	if err != nil {
		return nil, err
	}
	// put answers on its terminator line: `ok <addr> v4 <addr> v4 …`.
	if len(r.body) != 0 {
		return nil, fmt.Errorf("%w: put answered %d extra lines", ErrControlProtocol, len(r.body))
	}
	return parseSeats(r.ok)
}

func putCommand(name string, granted, usedIn, usedOut uint64, members []netip.Addr, until uint64) (string, error) {
	if !ValidAccountName(name) {
		return "", fmt.Errorf("fips_exit: %q is not an account name", name)
	}
	addresses, err := memberWord(members)
	if err != nil {
		return "", err
	}
	// Always spell the end, even when it is zero: the daemon's parser accepts
	// the field either way, and writing it removes any doubt about which end
	// this command meant.
	return fmt.Sprintf("put %s %d %d %d %s %d", name, granted, usedIn, usedOut, addresses, until), nil
}

// memberWord renders the comma-separated member list, or `-` for none.
func memberWord(members []netip.Addr) (string, error) {
	if len(members) == 0 {
		return "-", nil
	}
	if len(members) > MaxMembers {
		return "", fmt.Errorf("fips_exit: %d members is more than the exit allows (%d)", len(members), MaxMembers)
	}
	seen := make(map[netip.Addr]struct{}, len(members))
	words := make([]string, 0, len(members))
	for _, member := range members {
		word, err := fipsAddress(member)
		if err != nil {
			return "", err
		}
		if _, dup := seen[member]; dup {
			return "", fmt.Errorf("fips_exit: %s is listed twice", member)
		}
		seen[member] = struct{}{}
		words = append(words, word)
	}
	// Sorted so the same set always renders the same command, which makes a
	// retry byte-identical and a log line comparable between runs.
	sort.Strings(words)
	return strings.Join(words, ","), nil
}

// Grant raises an account's granted bytes to this total. It is a total, not an
// addition: granting 500 twice leaves 500, which is what makes a retry after a
// lost reply safe.
func (c Control) Grant(name string, granted uint64) error {
	if !ValidAccountName(name) {
		return fmt.Errorf("fips_exit: %q is not an account name", name)
	}
	_, err := c.run(fmt.Sprintf("grant %s %d", name, granted))
	return err
}

// Until sets when an account ends, whatever is left of its bytes; 0 removes the
// end. Unlike Put, this CAN move an end earlier, which is what a revocation
// needs.
func (c Control) Until(name string, at time.Time) error {
	if !ValidAccountName(name) {
		return fmt.Errorf("fips_exit: %q is not an account name", name)
	}
	var seconds uint64
	if !at.IsZero() {
		if at.Unix() < 0 {
			return fmt.Errorf("fips_exit: end %s is before the epoch", at)
		}
		seconds = uint64(at.Unix())
	}
	_, err := c.run(fmt.Sprintf("until %s %d", name, seconds))
	return err
}

// Members replaces an account's members without touching its numbers or its end.
func (c Control) Members(name string, members []netip.Addr) ([]Seat, error) {
	if !ValidAccountName(name) {
		return nil, fmt.Errorf("fips_exit: %q is not an account name", name)
	}
	addresses, err := memberWord(members)
	if err != nil {
		return nil, err
	}
	r, err := c.run(fmt.Sprintf("members %s %s", name, addresses))
	if err != nil {
		return nil, err
	}
	if len(r.body) != 0 {
		return nil, fmt.Errorf("%w: members answered %d extra lines", ErrControlProtocol, len(r.body))
	}
	return parseSeats(r.ok)
}

// Usage reports one account, or every account when name is empty.
//
// An empty name asks for all, which the daemon always answers; a named account
// it does not know is the refusal `no-account`, returned here as a Refusal.
func (c Control) Usage(name string) ([]Usage, error) {
	command := "usage"
	if name != "" {
		if !ValidAccountName(name) {
			return nil, fmt.Errorf("fips_exit: %q is not an account name", name)
		}
		command = "usage " + name
	}
	r, err := c.run(command)
	if err != nil {
		return nil, err
	}
	out := make([]Usage, 0, len(r.body))
	for _, line := range r.body {
		u, err := parseUsage(line)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func parseUsage(line string) (Usage, error) {
	// account <name> <granted> <used_in> <used_out> <until>
	fields := strings.Fields(line)
	if len(fields) != 6 || fields[0] != "account" {
		return Usage{}, fmt.Errorf("%w: usage line %q", ErrControlProtocol, line)
	}
	numbers := make([]uint64, 4)
	for i, word := range fields[2:] {
		n, err := strconv.ParseUint(word, 10, 64)
		if err != nil {
			return Usage{}, fmt.Errorf("%w: usage line %q", ErrControlProtocol, line)
		}
		numbers[i] = n
	}
	return Usage{
		Name:    fields[1],
		Granted: numbers[0],
		UsedIn:  numbers[1],
		UsedOut: numbers[2],
		Until:   numbers[3],
	}, nil
}

// Check asks what would happen if this address joined, BEFORE any money moves.
// It is the only way to learn that a peer's derived inner IPv4 is already held,
// which would sell it a package it cannot use with fips2go (IPv4 only).
func (c Control) Check(addr netip.Addr) (Check, error) {
	word, err := fipsAddress(addr)
	if err != nil {
		return Check{}, err
	}
	r, err := c.run("check " + word)
	if err != nil {
		return Check{}, err
	}
	if len(r.body) != 0 {
		return Check{}, fmt.Errorf("%w: check answered %d extra lines", ErrControlProtocol, len(r.body))
	}
	return parseCheck(r.ok)
}

func parseCheck(line string) (Check, error) {
	// ok static | ok member <account> v4|no4 | ok free v4|no4
	fields := strings.Fields(strings.TrimPrefix(line, "ok "))
	if len(fields) == 0 {
		return Check{}, fmt.Errorf("%w: check line %q", ErrControlProtocol, line)
	}
	switch fields[0] {
	case "static":
		return Check{Verdict: "static"}, nil
	case "member":
		if len(fields) != 3 {
			return Check{}, fmt.Errorf("%w: check line %q", ErrControlProtocol, line)
		}
		return Check{Verdict: "member", Account: fields[1], V4: fields[2] == "v4"}, nil
	case "free":
		if len(fields) != 2 {
			return Check{}, fmt.Errorf("%w: check line %q", ErrControlProtocol, line)
		}
		return Check{Verdict: "free", V4: fields[1] == "v4"}, nil
	default:
		return Check{}, fmt.Errorf("%w: check line %q", ErrControlProtocol, line)
	}
}

// Drop removes an account and its members.
//
// This is the one command that destroys the numbers. The daemon answers a later
// `usage <name>` with `no-account`, so a gate MUST read usage before dropping if
// it needs the final window — the exit cannot give it back afterwards.
func (c Control) Drop(name string) error {
	if !ValidAccountName(name) {
		return fmt.Errorf("fips_exit: %q is not an account name", name)
	}
	_, err := c.run("drop " + name)
	return err
}

// parseSeats reads the answer to put and members: one line per member.
func parseSeats(line string) ([]Seat, error) {
	// ok <addr> v4|no4 <addr> v4|no4 …  (and possibly nothing at all after ok)
	fields := strings.Fields(strings.TrimPrefix(line, "ok"))
	seats := make([]Seat, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		if i+1 >= len(fields) {
			return nil, fmt.Errorf("%w: seat line %q", ErrControlProtocol, line)
		}
		addr, err := netip.ParseAddr(fields[i])
		if err != nil {
			return nil, fmt.Errorf("%w: seat line %q", ErrControlProtocol, line)
		}
		seats = append(seats, Seat{Addr: addr, V4: fields[i+1] == "v4"})
	}
	return seats, nil
}
