package hostservice

import (
	"bufio"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geodro/lerd/internal/config"
)

const redisQuadlet = `[Container]
Image=docker.io/library/redis:7.4.10-alpine
ContainerName=lerd-redis
PublishPort=127.0.0.1:6381:6379
PublishPort=[::1]:6381:6379
Volume=/home/u/.local/share/lerd/hosts:/etc/hosts:ro,z
Volume=/home/u/.local/share/lerd/data/redis:/data:z
`

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// fakeBrew makes lookups see only the given files, so no test reads the
// developer's own Homebrew.
func fakeBrew(t *testing.T, files ...string) {
	t.Helper()
	prevLook, prevStat := lookFn, statFn
	t.Cleanup(func() { lookFn, statFn = prevLook, prevStat })
	set := map[string]bool{}
	for _, f := range files {
		set[f] = true
	}
	lookFn = func(name string) (string, bool) {
		if name == "brew" {
			return "/opt/homebrew/bin/brew", true
		}
		for f := range set {
			if filepath.Base(f) == name && strings.HasPrefix(f, "/usr/bin/") {
				return f, true
			}
		}
		return "", false
	}
	statFn = func(p string) (fs.FileInfo, error) {
		if set[p] {
			return os.Stat(os.DevNull)
		}
		return nil, fs.ErrNotExist
	}
}

func TestPublishes_readsBothLoopbacks(t *testing.T) {
	got := Publishes(redisQuadlet)
	want := []Publish{{"127.0.0.1", 6381, 6379}, {"::1", 6381, 6379}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Publishes = %+v, want %+v", got, want)
	}
}

func TestParsePublish_shapes(t *testing.T) {
	cases := map[string]Publish{
		"6379:6379":           {"", 6379, 6379},
		"0.0.0.0:6381:6379":   {"0.0.0.0", 6381, 6379},
		"[::]:6381:6379/tcp":  {"::", 6381, 6379},
		"127.0.0.1:7000:6379": {"127.0.0.1", 7000, 6379},
	}
	for spec, want := range cases {
		if got, ok := parsePublish(spec); !ok || got != want {
			t.Errorf("parsePublish(%q) = %+v, %v; want %+v", spec, got, ok, want)
		}
	}
	for _, bad := range []string{"", "abc", "[::1]6381:6379", "1:2:3:4", "x:6379"} {
		if _, ok := parsePublish(bad); ok {
			t.Errorf("parsePublish(%q) accepted a malformed spec", bad)
		}
	}
}

func TestPorts_needsAPublish(t *testing.T) {
	if _, _, err := Ports("[Container]\nImage=redis\n"); err == nil {
		t.Fatal("a unit with no publish gave ports")
	}
	host, ctr, err := Ports(redisQuadlet)
	if err != nil || host != 6381 || ctr != 6379 {
		t.Fatalf("Ports = %d, %d, %v", host, ctr, err)
	}
}

func TestBindAddrs(t *testing.T) {
	if got := bindAddrs(Publishes(redisQuadlet), 6381); got != "127.0.0.1 -::1" {
		t.Errorf("loopback bind = %q", got)
	}
	wide := []Publish{{"0.0.0.0", 6381, 6379}, {"::", 6381, 6379}}
	if got := bindAddrs(wide, 6381); got != "* -::*" {
		t.Errorf("LAN bind = %q", got)
	}
	if got := bindAddrs(nil, 6381); got != "127.0.0.1" {
		t.Errorf("empty bind = %q, want loopback", got)
	}
}

func TestConfig_listensWhereTheContainerPublished(t *testing.T) {
	isolate(t)
	conf, err := Config("redis", redisQuadlet)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"port 6381\n", "bind 127.0.0.1 -::1\n", "dir " + DataDir("redis") + "\n", "daemonize no\n"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "\ninclude ") {
		t.Error("included a tuning file that does not exist")
	}
	tuning := config.ServiceTuningFile("redis")
	if err := os.MkdirAll(filepath.Dir(tuning), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tuning, []byte("maxmemory-policy allkeys-lru\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conf, _ = Config("redis", redisQuadlet)
	if !strings.HasSuffix(conf, "include "+tuning+"\n") {
		t.Errorf("the tuning file is not included last:\n%s", conf)
	}
	if strings.Contains(conf, "/data/redis") {
		t.Error("the host server was pointed at the container's data directory")
	}
}

func TestConfig_unknownService(t *testing.T) {
	if _, err := Config("mysql", redisQuadlet); err == nil {
		t.Fatal("rendered a host config for a service with no recipe")
	}
}

func TestRelay(t *testing.T) {
	got, err := Relay(redisQuadlet)
	if err != nil || got != "127.0.0.1:6379=127.0.0.1:6381" {
		t.Fatalf("Relay = %q, %v", got, err)
	}
	same, err := Relay("PublishPort=127.0.0.1:6379:6379\n")
	if err != nil || same != "" {
		t.Fatalf("a relay onto the same port: %q, %v", same, err)
	}
}

func TestUnit_runsBehindTheRelay(t *testing.T) {
	isolate(t)
	fakeBrew(t, "/opt/homebrew/opt/redis/bin/redis-server")
	unit, err := Unit("redis", redisQuadlet)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unit, " host-run --relay 127.0.0.1:6379=127.0.0.1:6381 -- /opt/homebrew/opt/redis/bin/redis-server "+ConfPath("redis")+"\n") {
		t.Errorf("unit does not run redis behind the relay:\n%s", unit)
	}
	if !strings.Contains(unit, "Restart=always") {
		t.Error("unit is not kept alive")
	}
	direct, _ := Unit("redis", "Image=redis:7.4\nPublishPort=127.0.0.1:6379:6379\n")
	if strings.Contains(direct, "host-run") {
		t.Errorf("relayed a service whose ports match:\n%s", direct)
	}
}

func TestUnit_missingBinaryNamesTheInstall(t *testing.T) {
	fakeBrew(t)
	_, err := Unit("redis", redisQuadlet)
	if err == nil || !strings.Contains(err.Error(), "brew install redis") {
		t.Fatalf("err = %v, want the brew install remediation", err)
	}
}

func TestFormulas_matchTheImageFirst(t *testing.T) {
	got := strings.Join(Formulas("redis", "docker.io/library/redis:7.4.10-alpine"), ",")
	if got != "redis@7.4,redis@7,redis" {
		t.Errorf("Formulas = %s", got)
	}
	if got := strings.Join(Formulas("redis", "redis:latest"), ","); got != "redis" {
		t.Errorf("rolling tag Formulas = %s", got)
	}
	if got := strings.Join(Formulas("redis", "localhost:5000/redis"), ","); got != "redis" {
		t.Errorf("registry port read as a tag: %s", got)
	}
	if Formulas("mysql", "mysql:8") != nil {
		t.Error("formulas for a service with no recipe")
	}
}

func TestBinary_prefersTheMatchingKeg(t *testing.T) {
	fakeBrew(t, "/opt/homebrew/opt/redis/bin/redis-server", "/opt/homebrew/opt/redis@7.4/bin/redis-server")
	if got, ok := Binary("redis", "redis:7.4.10-alpine"); !ok || got != "/opt/homebrew/opt/redis@7.4/bin/redis-server" {
		t.Errorf("Binary = %q, %v; want the redis@7.4 keg", got, ok)
	}
	if got, _ := Binary("redis", "redis:8.2"); got != "/opt/homebrew/opt/redis/bin/redis-server" {
		t.Errorf("Binary for 8.2 = %q, want the unversioned formula", got)
	}
}

func TestBinary_fallsBackToPath(t *testing.T) {
	fakeBrew(t, "/usr/bin/redis-server")
	if got, ok := Binary("redis", "redis:7.4"); !ok || got != "/usr/bin/redis-server" {
		t.Errorf("Binary = %q, %v", got, ok)
	}
}

func TestChecker_besideTheServer(t *testing.T) {
	fakeBrew(t, "/opt/homebrew/opt/redis/bin/redis-server", "/opt/homebrew/opt/redis/bin/redis-check-rdb")
	if got, ok := Checker("redis", "redis:7.4"); !ok || got != "/opt/homebrew/opt/redis/bin/redis-check-rdb" {
		t.Errorf("Checker = %q, %v", got, ok)
	}
	fakeBrew(t, "/opt/homebrew/opt/redis/bin/redis-server")
	if _, ok := Checker("redis", "redis:7.4"); ok {
		t.Error("found a checker that is not there")
	}
}

func TestContainerDataDir(t *testing.T) {
	got, err := ContainerDataDir("redis", redisQuadlet)
	if err != nil || got != "/home/u/.local/share/lerd/data/redis" {
		t.Fatalf("ContainerDataDir = %q, %v", got, err)
	}
	if _, err := ContainerDataDir("redis", "Volume=/x:/etc/hosts\n"); err == nil {
		t.Error("found a data dir in a unit that mounts none")
	}
}

func TestVersion_parsesAndRemembers(t *testing.T) {
	fakeBrew(t, "/opt/homebrew/opt/redis/bin/redis-server")
	prev := versionFn
	t.Cleanup(func() { versionFn = prev })
	calls := 0
	versionFn = func(string) (string, error) {
		calls++
		return "Redis server v=8.0.2 sha=00000000:1 malloc=libc bits=64\n", nil
	}
	versionMemo.Lock()
	versionMemo.m = map[string]string{}
	versionMemo.Unlock()
	for range 3 {
		if got := Version("redis", "redis:7.4"); got != "8.0.2" {
			t.Fatalf("Version = %q", got)
		}
	}
	if calls != 1 {
		t.Errorf("ran --version %d times, want once", calls)
	}
	versionFn = func(string) (string, error) { return "", errors.New("boom") }
	fakeBrew(t)
	if got := Version("redis", "redis:7.4"); got != "" {
		t.Errorf("Version with no binary = %q", got)
	}
}

func TestActive_needsMarkerAndRecipe(t *testing.T) {
	isolate(t)
	if Active("redis") {
		t.Fatal("active with no marker")
	}
	if err := config.SetServiceOnHost("redis", true); err != nil {
		t.Fatal(err)
	}
	if err := config.SetServiceOnHost("mysql", true); err != nil {
		t.Fatal(err)
	}
	if !Active("redis") || Active("mysql") {
		t.Errorf("Active(redis)=%v Active(mysql)=%v", Active("redis"), Active("mysql"))
	}
}

func TestKeyspace(t *testing.T) {
	ks := Keyspace("# Keyspace\r\ndb0:keys=4714,expires=4518,avg_ttl=1,subexpiry=0\r\ndb12:keys=5,expires=0,avg_ttl=0\r\n")
	if ks["db0"] != (DBStats{4714, 4518}) || ks["db12"] != (DBStats{5, 0}) || len(ks) != 2 {
		t.Fatalf("Keyspace = %+v", ks)
	}
	if got := FormatKeyspace(ks); got != "db0=4714 db12=5" {
		t.Errorf("FormatKeyspace = %q", got)
	}
	if FormatKeyspace(nil) != "empty" {
		t.Error("empty keyspace not said")
	}
}

func TestCompareKeyspace(t *testing.T) {
	before := map[string]DBStats{"db0": {100, 90}, "db6": {5, 0}}
	if d := CompareKeyspace(before, map[string]DBStats{"db0": {97, 87}, "db6": {5, 0}}); d != "" {
		t.Errorf("lapsed TTLs counted as a mismatch: %s", d)
	}
	if d := CompareKeyspace(before, map[string]DBStats{"db0": {100, 90}}); !strings.Contains(d, "db6") {
		t.Errorf("a missing database passed: %q", d)
	}
	if d := CompareKeyspace(before, map[string]DBStats{"db0": {99, 90}, "db6": {5, 0}}); !strings.Contains(d, "without a TTL") {
		t.Errorf("a lost persistent key passed: %q", d)
	}
	if d := CompareKeyspace(before, map[string]DBStats{"db0": {101, 91}, "db6": {5, 0}}); !strings.Contains(d, "more than") {
		t.Errorf("extra TTL keys passed: %q", d)
	}
	if d := CompareKeyspace(map[string]DBStats{}, map[string]DBStats{"db3": {1, 0}}); !strings.Contains(d, "db3") {
		t.Errorf("a database the original lacked passed: %q", d)
	}
}

// fakeRedis answers each command with the next canned reply.
func fakeRedis(t *testing.T, replies ...string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for _, reply := range replies {
			if _, err := readReply(r); err != nil {
				return
			}
			_, _ = c.Write([]byte(reply))
		}
	}()
	return ln.Addr().String()
}

func TestConn_replies(t *testing.T) {
	addr := fakeRedis(t, "+PONG\r\n", "$5\r\nhello\r\n", "*2\r\n$10\r\nappendonly\r\n$2\r\nno\r\n", "-ERR nope\r\n", ":42\r\n", "$-1\r\n")
	c, err := Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if s, err := c.String("PING"); err != nil || s != "PONG" {
		t.Errorf("PING = %q, %v", s, err)
	}
	if s, _ := c.String("GET", "k"); s != "hello" {
		t.Errorf("bulk = %q", s)
	}
	v, _ := c.Do("CONFIG", "GET", "appendonly")
	if arr, ok := v.([]any); !ok || len(arr) != 2 || arr[1] != "no" {
		t.Errorf("array = %#v", v)
	}
	if _, err := c.Do("BAD"); err == nil || err.Error() != "ERR nope" {
		t.Errorf("error reply = %v", err)
	}
	if s, _ := c.String("INCR", "n"); s != "42" {
		t.Errorf("integer = %q", s)
	}
	if v, err := c.Do("GET", "missing"); v != nil || err != nil {
		t.Errorf("null = %#v, %v", v, err)
	}
}

func TestPing_rejectsAnythingButPong(t *testing.T) {
	if err := Ping(fakeRedis(t, "-LOADING Redis is loading\r\n")); err == nil {
		t.Error("a loading redis passed the ping")
	}
	if err := Ping(fakeRedis(t, "+PONG\r\n")); err != nil {
		t.Error(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	done := make(chan error, 1)
	go func() { done <- Ping(addr) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a closed port answered")
		}
	case <-time.After(5 * time.Second):
		t.Error("ping to a closed port hung")
	}
}
