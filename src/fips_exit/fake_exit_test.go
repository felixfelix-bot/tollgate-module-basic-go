package fips_exit

import (
	"bufio"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeExit is a stand-in for fips-exitd's control socket, written against the
// real parser's behaviour rather than against this client's hopes: one command
// per line, totals raised but never lowered, `put` moving an end only later,
// members replaced, and `drop` taking the account away entirely.
//
// It exists so the client's semantics can be tested on a machine with no mesh.
// It is NOT evidence that a real exit behaves this way — the daemon's own tests
// in its repository are. What this proves is that the client speaks the same
// shape and refuses the same mistakes.
type fakeExit struct {
	mu       sync.Mutex
	listener net.Listener
	path     string

	accounts   map[string]*account
	epoch      uint64
	resolver   bool
	counts     bool
	noAccounts bool
	// static is the operator's list: carried unmetered, never sold.
	static map[string]bool
	// v4Held overrides whether a member gets its derived inner IPv4, so a test
	// can reproduce the IPv6-only case without deriving a collision.
	v4Held   map[string]bool
	commands []string
	closed   bool
}

type account struct {
	granted uint64
	usedIn  uint64
	usedOut uint64
	until   uint64
	members []string
}

func newFakeExit(t *testing.T) *fakeExit {
	t.Helper()
	dir, err := os.MkdirTemp("", "fake-exit")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	path := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeExit{
		listener: listener,
		path:     path,
		accounts: make(map[string]*account),
		static:   make(map[string]bool),
		v4Held:   make(map[string]bool),
		epoch:    1,
		resolver: true,
	}
	go f.serve()
	t.Cleanup(f.Close)
	return f
}

func (f *fakeExit) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	f.mu.Unlock()
	_ = f.listener.Close()
}

func (f *fakeExit) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeExit) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSuffix(line, "\n")
		reply := f.reply(line)
		if _, err := conn.Write([]byte(reply)); err != nil {
			return
		}
	}
}

// Control returns a client pointed at this fake.
func (f *fakeExit) Control() Control { return Control{Path: f.path} }

// Commands returns every line received, for asserting what was sent.
func (f *fakeExit) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.commands...)
	return out
}

func (f *fakeExit) setAccount(name string, a account) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[name] = &a
}

func (f *fakeExit) accountNamed(name string) (account, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accounts[name]
	if !ok {
		return account{}, false
	}
	return *a, true
}

// reply mirrors control_reply() in the daemon.
func (f *fakeExit) reply(line string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, line)

	words := strings.Fields(line)
	if len(words) == 0 {
		return "err syntax\n"
	}
	verb := words[0]

	aboutAccounts := verb == "put" || verb == "grant" || verb == "until" || verb == "members" || verb == "drop"
	if aboutAccounts && f.noAccounts {
		return "err no-accounts-here\n"
	}

	switch verb {
	case "stat":
		counts := 0
		if f.counts {
			counts = 1
		}
		resolver := 0
		if f.resolver {
			resolver = 1
		}
		return "ok epoch=" + u64(f.epoch) + " accounts=" + u64(uint64(len(f.accounts))) +
			" resolver=" + u64(uint64(resolver)) + " counts=" + u64(uint64(counts)) + "\n"

	case "put":
		if len(words) < 6 || len(words) > 7 {
			return "err arguments\n"
		}
		name := words[1]
		if !ValidAccountName(name) {
			return "err name\n"
		}
		granted, ok1 := parseU64(words[2])
		usedIn, ok2 := parseU64(words[3])
		usedOut, ok3 := parseU64(words[4])
		if !ok1 || !ok2 || !ok3 {
			return "err number\n"
		}
		members, ok := parseMembers(words[5])
		if !ok {
			return "err address\n"
		}
		var until uint64
		hasUntil := len(words) == 7
		if hasUntil {
			u, ok := parseU64(words[6])
			if !ok {
				return "err number\n"
			}
			until = u
		}
		made := false
		if _, exists := f.accounts[name]; !exists {
			if len(f.accounts) >= 16384 {
				return "err too-many-accounts\n"
			}
			f.accounts[name] = &account{}
			made = true
		}
		acct := f.accounts[name]
		acct.granted = max(acct.granted, granted)
		acct.usedIn = max(acct.usedIn, usedIn)
		acct.usedOut = max(acct.usedOut, usedOut)
		// An end is set when the account is made, and afterwards only moved
		// later. A put without one changes nothing about it.
		if hasUntil && until != 0 {
			if made || acct.until == 0 || until > acct.until {
				acct.until = until
			}
		}
		if !f.replaceMembers(name, members) {
			return "err too-many-members\n"
		}
		return seatLine(acct.members)

	case "grant":
		if len(words) != 3 {
			return "err arguments\n"
		}
		acct, ok := f.accounts[words[1]]
		if !ok {
			return "err no-account\n"
		}
		n, ok := parseU64(words[2])
		if !ok {
			return "err number\n"
		}
		acct.granted = max(acct.granted, n)
		return "ok\n"

	case "until":
		if len(words) != 3 {
			return "err arguments\n"
		}
		acct, ok := f.accounts[words[1]]
		if !ok {
			return "err no-account\n"
		}
		n, ok := parseU64(words[2])
		if !ok {
			return "err number\n"
		}
		// This one may move an end either way, and to none.
		acct.until = n
		return "ok\n"

	case "members":
		if len(words) != 3 {
			return "err arguments\n"
		}
		name := words[1]
		if _, ok := f.accounts[name]; !ok {
			return "err no-account\n"
		}
		members, ok := parseMembers(words[2])
		if !ok {
			return "err address\n"
		}
		if !f.replaceMembers(name, members) {
			return "err too-many-members\n"
		}
		return seatLine(f.accounts[name].members)

	case "drop":
		if len(words) != 2 {
			return "err arguments\n"
		}
		if _, ok := f.accounts[words[1]]; !ok {
			return "err no-account\n"
		}
		delete(f.accounts, words[1])
		return "ok\n"

	case "usage":
		if len(words) > 2 {
			return "err arguments\n"
		}
		if len(words) == 2 {
			acct, ok := f.accounts[words[1]]
			if !ok {
				return "err no-account\n"
			}
			return usageLine(words[1], *acct) + "ok 1\n"
		}
		var out strings.Builder
		names := make([]string, 0, len(f.accounts))
		for name := range f.accounts {
			names = append(names, name)
		}
		sortStrings(names)
		for _, name := range names {
			out.WriteString(usageLine(name, *f.accounts[name]))
		}
		return out.String() + "ok " + u64(uint64(len(names))) + "\n"

	case "check":
		if len(words) != 2 {
			return "err arguments\n"
		}
		if _, ok := parseAddress(words[1]); !ok {
			return "err address\n"
		}
		word := func(v4 bool) string {
			if v4 {
				return "v4"
			}
			return "no4"
		}
		hasV4 := true
		if held, set := f.v4Held[words[1]]; set {
			hasV4 = held
		}
		if f.static[words[1]] {
			return "ok static\n"
		}
		for name, acct := range f.accounts {
			for _, member := range acct.members {
				if member == words[1] {
					return "ok member " + name + " " + word(hasV4) + "\n"
				}
			}
		}
		return "ok free " + word(hasV4) + "\n"

	case "clients":
		return "ok 0\n"
	}
	return "err command\n"
}

func (f *fakeExit) replaceMembers(name string, members []string) bool {
	acct := f.accounts[name]
	if len(members) > MaxMembers {
		return false
	}
	acct.members = members
	return true
}

func seatLine(members []string) string {
	var out strings.Builder
	out.WriteString("ok")
	for _, member := range members {
		out.WriteString(" ")
		out.WriteString(member)
		out.WriteString(" v4")
	}
	out.WriteString("\n")
	return out.String()
}

func usageLine(name string, a account) string {
	return "account " + name + " " + u64(a.granted) + " " + u64(a.usedIn) + " " + u64(a.usedOut) + " " + u64(a.until) + "\n"
}

func parseMembers(word string) ([]string, bool) {
	if word == "-" {
		return nil, true
	}
	parts := strings.Split(word, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if _, ok := parseAddress(part); !ok {
			return nil, false
		}
		out = append(out, part)
	}
	return out, true
}

func parseAddress(word string) (string, bool) {
	addr, err := netip.ParseAddr(word)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return "", false
	}
	if addr.As16()[0] != 0xfd {
		return "", false
	}
	return addr.String(), true
}

func u64(n uint64) string { return strconv.FormatUint(n, 10) }

func sortStrings(s []string) { sort.Strings(s) }

// parseU64 is the daemon's rule: digits only.
func parseU64(word string) (uint64, bool) {
	if word == "" {
		return 0, false
	}
	for i := 0; i < len(word); i++ {
		if word[i] < '0' || word[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(word, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
