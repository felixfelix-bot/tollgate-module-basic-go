package fips_exit

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Control is the fips-exitd control socket: the one channel through which a gate
// grants, inspects and revokes an account.
//
// The contract this speaks is `fips-exitd`'s, not ours. It is a Unix stream
// socket, one command per line, words separated by spaces, and every reply is
// one or more lines ending in a line that starts with `ok` or `err`. Every
// command carries TOTALS, never differences, so a command whose reply was lost
// is safe to send again: `grant` to a value already granted changes nothing and
// `put` only raises numbers. That property is the reason this client may retry
// at all, and it is why nothing here sends a delta.
//
// What this type deliberately does not do: decide anything. It does not verify a
// Claim, hold a wallet, or choose who may buy. It sends what the gate decided
// and reports what the exit answered, including the exit's own refusals, which
// are data (`err no-account`, `err name`) and not Go errors to be retried.
type Control struct {
	// Path is the socket, `/run/fips-exit/control.sock` by default.
	Path string
	// Timeout bounds a single command, because a gate that blocks forever on a
	// wedged daemon stops metering everyone else. Zero means DefaultTimeout.
	Timeout time.Duration
}

// DefaultControlPath is where fips-exitd opens the socket when ACCESS=paid and
// the path was not overridden.
const DefaultControlPath = "/run/fips-exit/control.sock"

// DefaultTimeout bounds one command round trip. The daemon answers from memory
// under a lock; a second is already generous, and a gate polling usage should
// not have one slow poll stall the others.
const DefaultTimeout = 2 * time.Second

// Errors a gate must be able to tell apart. Everything the exit *replies* with
// is an ErrExitRefused carrying the reply's reason; these are the failures that
// are ours.
var (
	// ErrControlConnect reports that the socket could not be opened: the daemon
	// is not running, ACCESS is not paid, or the gate is not in the group the
	// socket is opened to. Distinct from a refusal because it is the case where
	// nobody is being metered.
	ErrControlConnect = errors.New("fips_exit: cannot reach the exit control socket")
	// ErrControlProtocol reports a reply this client cannot parse: not the
	// daemon's shape at all. Treated as fatal for the connection rather than
	// guessed at.
	ErrControlProtocol = errors.New("fips_exit: unreadable reply from the exit control socket")
	// ErrControlTimeout reports a command that got no reply in time. The command
	// may still have been applied: all of them are idempotent, so the caller
	// reconciles by asking, never by assuming either way.
	ErrControlTimeout = errors.New("fips_exit: the exit control socket did not answer in time")
	// ErrNoAccounts reports the daemon started without ACCESS=paid or
	// CLIENT_COUNTS=on: it has no accounts to speak of, so every account command
	// is refused with `err no-accounts-here`.
	ErrNoAccounts = errors.New("fips_exit: the exit is not running with accounts")
)

// Refusal is the exit's own `err <reason>`, carried as data.
type Refusal struct {
	// Command is the verb that was refused, for the caller's log.
	Command string
	// Reason is the daemon's word, exactly as sent: `no-account`, `name`,
	// `arguments`, `too-many-accounts`, `no-accounts-here`, …
	Reason string
}

func (r Refusal) Error() string {
	return fmt.Sprintf("fips_exit: the exit refused %s: %s", r.Command, r.Reason)
}

// Is lets errors.Is match a refusal by reason, so a caller can single out
// `no-account` without string matching.
func (r Refusal) Is(target error) bool {
	other, ok := target.(Refusal)
	return ok && other.Reason == r.Reason
}

// Usage is one account as the daemon reports it: the totals it has, not a delta.
type Usage struct {
	Name    string
	Granted uint64
	UsedIn  uint64
	UsedOut uint64
	// Until is when the account ends, in Unix seconds; 0 for no end.
	Until uint64
}

// Spent is Granted against both directions. The daemon cuts off on this sum, so
// a gate comparing "how much is left" must use the same arithmetic or it will
// disagree with the exit at the boundary.
func (u Usage) Spent() uint64 { return u.UsedIn + u.UsedOut }

// Remaining is what is left before the daemon stops carrying, floored at zero.
func (u Usage) Remaining() uint64 {
	if u.Spent() >= u.Granted {
		return 0
	}
	return u.Granted - u.Spent()
}

// Ended reports whether the account has a time bound that has passed, which
// stops it whatever is left of its bytes.
func (u Usage) Ended(now time.Time) bool {
	return u.Until != 0 && !now.Before(time.Unix(int64(u.Until), 0))
}

// Seat is how one member address sits, as the answer to `put` and `members`.
//
// V4 is false when the address's derived inner IPv4 is another client's: that
// member is carried for IPv6 only. A gate that sold a package on the promise of
// "the internet" must treat V4=false as a reduced product, not as success —
// fips2go sends IPv4 only, so such a member cannot reach the web.
type Seat struct {
	Addr netip.Addr
	V4   bool
}

// Check is the answer to `check`: what would happen if this address joined.
type Check struct {
	// Verdict is `static`, `member`, or `free`.
	Verdict string
	// Account is set when Verdict is `member`.
	Account string
	// V4 is whether the address would (or does) get its derived inner IPv4.
	V4 bool
}

// Stat is the daemon's own report about itself.
type Stat struct {
	// Epoch is the daemon's start time. A change means it restarted, its
	// account table is empty, and the gate must push everything again — an
	// account put back without its `until` would be carried with no end.
	Epoch    uint64
	Accounts int
	Resolver bool
	Counts   bool
}

// dial opens one connection for one command. Every command is its own
// connection: the daemon answers one line at a time and a gate must not hold a
// session open across a restart it cannot see.
func (c Control) dial() (net.Conn, error) {
	path := c.Path
	if path == "" {
		path = DefaultControlPath
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrControlConnect, path, err)
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %v", ErrControlConnect, err)
	}
	return conn, nil
}

// say sends one line and returns its reply lines, the trailing `ok`/`err` line
// included.
func (c Control) say(command string) ([]string, error) {
	conn, err := c.dial()
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	// The daemon refuses an over-long line rather than reading it; keep well
	// inside its 4096-byte limit so a long member list is our error, not a
	// truncation it silently accepted.
	if len(command) > 4000 {
		return nil, fmt.Errorf("%w: command is %d bytes", ErrControlProtocol, len(command))
	}
	if _, err := fmt.Fprintf(conn, "%s\n", command); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrControlProtocol, err)
	}

	reader := bufio.NewReader(conn)
	var lines []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if os.IsTimeout(err) {
				return lines, fmt.Errorf("%w (command %q)", ErrControlTimeout, firstWord(command))
			}
			// A closed socket before any terminator is a protocol failure, not
			// a clean answer: the caller must not read a partial reply as one.
			return lines, fmt.Errorf("%w: %v", ErrControlProtocol, err)
		}
		line = strings.TrimSuffix(line, "\n")
		lines = append(lines, line)
		if strings.HasPrefix(line, "ok") || strings.HasPrefix(line, "err ") {
			return lines, nil
		}
		if len(lines) > 20000 {
			return lines, fmt.Errorf("%w: reply did not terminate", ErrControlProtocol)
		}
	}
}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i >= 0 {
		return s[:i]
	}
	return s
}

// reply is a parsed answer: the payload lines that precede the terminator, and
// the terminator line itself.
//
// The distinction matters because the daemon has two reply shapes. `usage` and
// `clients` send one line per record and then a bare `ok <n>`. `stat`, `check`,
// `put` and `members` put their entire answer ON the terminator line
// (`ok epoch=…`, `ok member pkg v4`). A client that discards the terminator
// loses the second shape completely.
type reply struct {
	body []string
	// ok is the terminator line, kept whole: `ok`, `ok 3`, `ok epoch=1 …`.
	ok string
}

func finish(command string, lines []string) (reply, error) {
	if len(lines) == 0 {
		return reply{}, fmt.Errorf("%w: empty reply to %q", ErrControlProtocol, firstWord(command))
	}
	last := lines[len(lines)-1]
	if rest, ok := strings.CutPrefix(last, "err "); ok {
		reason := strings.TrimSpace(rest)
		if reason == "no-accounts-here" {
			return reply{}, fmt.Errorf("%w: %v", ErrNoAccounts, Refusal{Command: firstWord(command), Reason: reason})
		}
		return reply{}, Refusal{Command: firstWord(command), Reason: reason}
	}
	if strings.HasPrefix(last, "ok") {
		return reply{body: lines[:len(lines)-1], ok: last}, nil
	}
	return reply{}, fmt.Errorf("%w: reply to %q ended with %q", ErrControlProtocol, firstWord(command), last)
}

// Ping asks the daemon about itself. It is the cheapest way to learn whether the
// socket is usable and whether the daemon has restarted since the gate last
// spoke to it, so a gate calls it before pushing state rather than after.
func (c Control) Ping() (Stat, error) {
	r, err := c.run("stat")
	if err != nil {
		return Stat{}, err
	}
	if len(r.body) != 0 {
		return Stat{}, fmt.Errorf("%w: stat answered %d extra lines", ErrControlProtocol, len(r.body))
	}
	return parseStat(r.ok)
}

func (c Control) run(command string) (reply, error) {
	lines, err := c.say(command)
	if err != nil {
		return reply{}, err
	}
	return finish(command, lines)
}

func parseStat(line string) (Stat, error) {
	// ok epoch=<n> accounts=<n> resolver=<0|1> counts=<0|1>
	var s Stat
	for _, field := range strings.Fields(line) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return Stat{}, fmt.Errorf("%w: stat field %q", ErrControlProtocol, field)
		}
		switch key {
		case "epoch":
			s.Epoch = n
		case "accounts":
			s.Accounts = int(n)
		case "resolver":
			s.Resolver = n == 1
		case "counts":
			s.Counts = n == 1
		}
	}
	return s, nil
}
