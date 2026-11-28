package hostservice

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Conn is the few redis commands a runtime switch needs, over RESP, so the
// switch reaches either runtime the same way at its published address.
type Conn struct {
	c net.Conn
	r *bufio.Reader
}

// Dial opens a connection to a redis at addr.
func Dial(addr string) (*Conn, error) {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	return &Conn{c: c, r: bufio.NewReader(c)}, nil
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Do sends one command and returns its reply: a string for simple, bulk and
// integer replies, []any for arrays, nil for a null, an error for an error reply.
func (c *Conn) Do(args ...string) (any, error) {
	_ = c.c.SetDeadline(time.Now().Add(120 * time.Second))
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(c.c, b.String()); err != nil {
		return nil, err
	}
	return readReply(c.r)
}

// String is Do for a command answering one string.
func (c *Conn) String(args ...string) (string, error) {
	v, err := c.Do(args...)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

var errProtocol = errors.New("redis: malformed reply")

func readReply(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errProtocol
	}
	body := line[1:]
	switch line[0] {
	case '+', ':':
		return body, nil
	case '-':
		return nil, errors.New(body)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, errProtocol
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, errProtocol
		}
		if n < 0 {
			return nil, nil
		}
		out := make([]any, n)
		for i := range out {
			if out[i], err = readReply(r); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, errProtocol
}

// DBStats is one database's line of INFO keyspace.
type DBStats struct{ Keys, Expires int }

// Keyspace parses INFO keyspace into per-database counts.
func Keyspace(info string) map[string]DBStats {
	out := map[string]DBStats{}
	for _, line := range strings.Split(info, "\n") {
		db, fields, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.HasPrefix(db, "db") {
			continue
		}
		var st DBStats
		for _, f := range strings.Split(fields, ",") {
			k, v, _ := strings.Cut(f, "=")
			n, _ := strconv.Atoi(v)
			switch k {
			case "keys":
				st.Keys = n
			case "expires":
				st.Expires = n
			}
		}
		out[db] = st
	}
	return out
}

// CompareKeyspace checks a copy against the original it was loaded from. Keys
// without a TTL must match exactly; keys with one may only be fewer, since a
// TTL can lapse between the save and the load. Returns "" when they agree.
func CompareKeyspace(before, after map[string]DBStats) string {
	var diffs []string
	for _, db := range sortedDBs(before, after) {
		b, a := before[db], after[db]
		if b.Keys-b.Expires != a.Keys-a.Expires {
			diffs = append(diffs, fmt.Sprintf("%s has %d keys without a TTL, expected %d", db, a.Keys-a.Expires, b.Keys-b.Expires))
		}
		if a.Expires > b.Expires {
			diffs = append(diffs, fmt.Sprintf("%s has %d keys with a TTL, more than the %d saved", db, a.Expires, b.Expires))
		}
	}
	return strings.Join(diffs, "; ")
}

// FormatKeyspace renders counts for a message, e.g. "db0=10 db1=2".
func FormatKeyspace(ks map[string]DBStats) string {
	var parts []string
	for _, db := range sortedDBs(ks, nil) {
		parts = append(parts, fmt.Sprintf("%s=%d", db, ks[db].Keys))
	}
	if len(parts) == 0 {
		return "empty"
	}
	return strings.Join(parts, " ")
}

func sortedDBs(a, b map[string]DBStats) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]DBStats{a, b} {
		for db := range m {
			if !seen[db] {
				seen[db] = true
				out = append(out, db)
			}
		}
	}
	// Numeric order, so db10 follows db9.
	num := func(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "db")); return n }
	sort.Slice(out, func(i, j int) bool { return num(out[i]) < num(out[j]) })
	return out
}
