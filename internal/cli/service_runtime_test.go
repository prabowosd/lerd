package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geodro/lerd/internal/config"
	"github.com/geodro/lerd/internal/hostservice"
)

// fakeRedisServer is one runtime's redis as the switch sees it.
type fakeRedisServer struct {
	runID      string
	keyspace   string
	appendonly string
	paused     bool
	saved      bool
}

type fakeRedisConn struct{ s *fakeRedisServer }

func (c fakeRedisConn) String(args ...string) (string, error) {
	v, err := c.Do(args...)
	s, _ := v.(string)
	return s, err
}

func (c fakeRedisConn) Do(args ...string) (any, error) {
	switch strings.ToUpper(strings.Join(args, " ")) {
	case "PING":
		return "PONG", nil
	case "CONFIG GET APPENDONLY":
		return []any{"appendonly", c.s.appendonly}, nil
	case "CONFIG GET DBFILENAME":
		return []any{"dbfilename", "dump.rdb"}, nil
	case "CLIENT PAUSE 120000 WRITE":
		c.s.paused = true
		return "OK", nil
	case "CLIENT UNPAUSE":
		c.s.paused = false
		return "OK", nil
	case "INFO KEYSPACE":
		return "# Keyspace\r\n" + c.s.keyspace, nil
	case "INFO SERVER":
		return "# Server\r\nrun_id:" + c.s.runID + "\r\n", nil
	case "SAVE":
		c.s.saved = true
		return "OK", nil
	}
	return nil, fmt.Errorf("unexpected command %v", args)
}

func (fakeRedisConn) Close() error { return nil }

// switchRig fakes podman, launchd and both redis runtimes for the switch.
type switchRig struct {
	calls     []string
	up        string // "container", "host" or ""
	container *fakeRedisServer
	host      *fakeRedisServer
	ctrDir    string
	taken     map[string]bool
	hostCheck error
	imgCheck  error
	// loads decides what the runtime starting next holds.
	hostLoads, ctrLoads string
}

func newSwitchRig(t *testing.T, startOn string) *switchRig {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ks := "db0:keys=100,expires=90,avg_ttl=1\r\ndb6:keys=5,expires=0,avg_ttl=0\r\n"
	r := &switchRig{
		up:        startOn,
		container: &fakeRedisServer{runID: "ctr-1", keyspace: ks, appendonly: "no"},
		host:      &fakeRedisServer{runID: "host-1", keyspace: ks, appendonly: "no"},
		ctrDir:    t.TempDir(),
		taken:     map[string]bool{},
		hostLoads: ks,
		ctrLoads:  ks,
	}
	if startOn == "host" {
		if err := config.SetServiceOnHost("redis", true); err != nil {
			t.Fatal(err)
		}
	}
	quadlet := "Image=docker.io/library/redis:7.4.10-alpine\nPublishPort=127.0.0.1:6381:6379\nPublishPort=[::1]:6381:6379\nVolume=" + r.ctrDir + ":/data:z\n"
	runs := 1
	saved := []any{svcRTQuadletFn, svcRTEnsureRunningFn, svcRTDialFn, svcRTStopContainerFn, svcRTStartUnitFn, svcRTStopUnitFn, svcRTWriteUnitFn, svcRTHostsFn, svcRTBindableFn, svcRTEnsureBinaryFn, svcRTCheckHostFn, svcRTCheckImageFn, svcRTSleep, svcRTReadyTimeout}
	t.Cleanup(func() {
		svcRTQuadletFn = saved[0].(func(string) (string, error))
		svcRTEnsureRunningFn = saved[1].(func(string) error)
		svcRTDialFn = saved[2].(func(string) (redisConn, error))
		svcRTStopContainerFn = saved[3].(func(string) error)
		svcRTStartUnitFn = saved[4].(func(string) error)
		svcRTStopUnitFn = saved[5].(func(string) error)
		svcRTWriteUnitFn = saved[6].(func(string) error)
		svcRTHostsFn = saved[7].(func() error)
		svcRTBindableFn = saved[8].(func(string) bool)
		svcRTEnsureBinaryFn = saved[9].(func(string, string, io.Writer) error)
		svcRTCheckHostFn = saved[10].(func(string, string, string) error)
		svcRTCheckImageFn = saved[11].(func(string, string) error)
		svcRTSleep = saved[12].(func(time.Duration))
		svcRTReadyTimeout = saved[13].(time.Duration)
	})
	svcRTQuadletFn = func(string) (string, error) { return quadlet, nil }
	svcRTEnsureRunningFn = func(string) error { r.calls = append(r.calls, "ensure"); return nil }
	svcRTDialFn = func(addr string) (redisConn, error) {
		switch {
		case r.up == "host" && (addr == "127.0.0.1:6381" || addr == "127.0.0.1:6379"):
			return fakeRedisConn{r.host}, nil
		case r.up == "container" && addr == "127.0.0.1:6381":
			return fakeRedisConn{r.container}, nil
		}
		return nil, errors.New("connection refused")
	}
	svcRTStopContainerFn = func(string) error { r.calls = append(r.calls, "stop-container"); r.up = ""; return nil }
	svcRTStopUnitFn = func(string) error { r.calls = append(r.calls, "stop-unit"); r.up = ""; return nil }
	svcRTStartUnitFn = func(string) error {
		runs++
		if config.ServiceOnHost("redis") {
			r.calls = append(r.calls, "start-host")
			r.up, r.host = "host", &fakeRedisServer{runID: fmt.Sprintf("host-%d", runs), keyspace: r.hostLoads, appendonly: "no"}
		} else {
			r.calls = append(r.calls, "start-container")
			r.up, r.container = "container", &fakeRedisServer{runID: fmt.Sprintf("ctr-%d", runs), keyspace: r.ctrLoads, appendonly: "no"}
		}
		return nil
	}
	svcRTWriteUnitFn = func(string) error {
		r.calls = append(r.calls, fmt.Sprintf("unit(host=%v)", config.ServiceOnHost("redis")))
		return nil
	}
	svcRTHostsFn = func() error { r.calls = append(r.calls, "hosts"); return nil }
	svcRTBindableFn = func(addr string) bool { return !r.taken[addr] && !(addr == "127.0.0.1:6381" && r.up != "") }
	svcRTEnsureBinaryFn = func(string, string, io.Writer) error { return nil }
	svcRTCheckHostFn = func(string, string, string) error { return r.hostCheck }
	svcRTCheckImageFn = func(string, string) error { return r.imgCheck }
	svcRTSleep = func(time.Duration) {}
	svcRTReadyTimeout = 200 * time.Millisecond
	return r
}

func writeData(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readData(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSwitchServiceToHost_copiesAndVerifies(t *testing.T) {
	r := newSwitchRig(t, "container")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	if err := switchServiceToHost("redis", io.Discard); err != nil {
		t.Fatal(err)
	}
	if !config.ServiceOnHost("redis") || r.up != "host" {
		t.Fatalf("not on the host: marker=%v up=%s", config.ServiceOnHost("redis"), r.up)
	}
	if got := strings.Join(r.calls, ","); got != "ensure,stop-container,unit(host=true),hosts,start-host" {
		t.Errorf("calls = %s", got)
	}
	if got := readData(t, filepath.Join(hostservice.DataDir("redis"), "dump.rdb")); got != "CONTAINER" {
		t.Errorf("host copy = %q", got)
	}
	// The container's own file is left exactly as it was.
	if got := readData(t, filepath.Join(r.ctrDir, "dump.rdb")); got != "CONTAINER" {
		t.Errorf("the container's file changed: %q", got)
	}
}

func TestSwitchServiceToHost_mismatchPutsTheContainerBack(t *testing.T) {
	r := newSwitchRig(t, "container")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	r.hostLoads = "db0:keys=99,expires=90,avg_ttl=1\r\ndb6:keys=5,expires=0,avg_ttl=0\r\n"
	err := switchServiceToHost("redis", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), "back in its container") {
		t.Fatalf("err = %v", err)
	}
	if config.ServiceOnHost("redis") || r.up != "container" {
		t.Fatalf("not rolled back: marker=%v up=%s", config.ServiceOnHost("redis"), r.up)
	}
	if !strings.HasSuffix(strings.Join(r.calls, ","), "stop-unit,unit(host=false),hosts,start-container") {
		t.Errorf("rollback calls = %v", r.calls)
	}
}

func TestSwitchServiceToHost_unreadableDataRollsBack(t *testing.T) {
	r := newSwitchRig(t, "container")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	r.hostCheck = errors.New("Can't handle RDB format version 12")
	if err := switchServiceToHost("redis", io.Discard); err == nil || !strings.Contains(err.Error(), "RDB format") {
		t.Fatalf("err = %v", err)
	}
	if config.ServiceOnHost("redis") || r.up != "container" {
		t.Fatal("started on the host with a file it cannot read")
	}
	for _, c := range r.calls {
		if c == "start-host" {
			t.Fatal("started the host server before the check passed")
		}
	}
}

func TestSwitchServiceToHost_refusesATakenRelayPort(t *testing.T) {
	r := newSwitchRig(t, "container")
	r.taken["127.0.0.1:6379"] = true
	err := switchServiceToHost("redis", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "lsof -nP -iTCP:6379") {
		t.Fatalf("err = %v", err)
	}
	if len(r.calls) != 0 || r.up != "container" {
		t.Errorf("touched the container before refusing: %v", r.calls)
	}
}

func TestSwitchServiceToHost_refusesAppendOnly(t *testing.T) {
	r := newSwitchRig(t, "container")
	r.container.appendonly = "yes"
	if err := switchServiceToHost("redis", io.Discard); err == nil || !strings.Contains(err.Error(), "appendonly") {
		t.Fatalf("err = %v", err)
	}
	if r.up != "container" || r.container.paused {
		t.Error("the container was stopped or left paused")
	}
}

func TestSwitchServiceToHost_relayToAnotherServerFails(t *testing.T) {
	r := newSwitchRig(t, "container")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	stranger := &fakeRedisServer{runID: "someone-else", appendonly: "no"}
	dial := svcRTDialFn
	svcRTDialFn = func(addr string) (redisConn, error) {
		if addr == "127.0.0.1:6379" {
			return fakeRedisConn{stranger}, nil
		}
		return dial(addr)
	}
	if err := switchServiceToHost("redis", io.Discard); err == nil || !strings.Contains(err.Error(), "relay") {
		t.Fatalf("err = %v", err)
	}
	if config.ServiceOnHost("redis") {
		t.Error("recorded the switch with containers reaching another server")
	}
}

func TestSwitchServiceToContainer_carriesTheHostDataBack(t *testing.T) {
	r := newSwitchRig(t, "host")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	writeData(t, filepath.Join(hostservice.DataDir("redis"), "dump.rdb"), "HOST")
	if err := switchServiceToContainer("redis", io.Discard); err != nil {
		t.Fatal(err)
	}
	if config.ServiceOnHost("redis") || r.up != "container" {
		t.Fatalf("not back in the container: marker=%v up=%s", config.ServiceOnHost("redis"), r.up)
	}
	if got := readData(t, filepath.Join(r.ctrDir, "dump.rdb")); got != "HOST" {
		t.Errorf("the container did not get the host's data: %q", got)
	}
	asides, _ := filepath.Glob(filepath.Join(r.ctrDir, "dump.rdb.before-native-*"))
	if len(asides) != 1 || readData(t, asides[0]) != "CONTAINER" {
		t.Errorf("the container's previous file was not kept: %v", asides)
	}
	if got := readData(t, filepath.Join(hostservice.DataDir("redis"), "dump.rdb")); got != "HOST" {
		t.Error("the host's copy was removed")
	}
}

func TestSwitchServiceToContainer_newerFileStaysNative(t *testing.T) {
	r := newSwitchRig(t, "host")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	writeData(t, filepath.Join(hostservice.DataDir("redis"), "dump.rdb"), "HOST")
	r.imgCheck = errors.New("Can't handle RDB format version 13")
	prevVer := svcRTHostVersionFn
	t.Cleanup(func() { svcRTHostVersionFn = prevVer })
	svcRTHostVersionFn = func(string, string) string { return "8.12.0" }
	err := switchServiceToContainer("redis", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "lerd service update redis 8.12-alpine") || !strings.Contains(err.Error(), "still on the host") {
		t.Fatalf("err = %v", err)
	}
	if !config.ServiceOnHost("redis") || r.up != "host" {
		t.Fatal("left the host without a container that can read its data")
	}
	if got := readData(t, filepath.Join(r.ctrDir, "dump.rdb")); got != "CONTAINER" {
		t.Errorf("the container's file was touched: %q", got)
	}
}

func TestSwitchServiceToContainer_mismatchRestoresTheContainerFile(t *testing.T) {
	r := newSwitchRig(t, "host")
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	writeData(t, filepath.Join(hostservice.DataDir("redis"), "dump.rdb"), "HOST")
	r.ctrLoads = "db0:keys=10,expires=0,avg_ttl=0\r\n"
	if err := switchServiceToContainer("redis", io.Discard); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err = %v", err)
	}
	if !config.ServiceOnHost("redis") || r.up != "host" {
		t.Fatal("not back on the host")
	}
	if got := readData(t, filepath.Join(r.ctrDir, "dump.rdb")); got != "CONTAINER" {
		t.Errorf("the container's own file was not restored: %q", got)
	}
	if asides, _ := filepath.Glob(filepath.Join(r.ctrDir, "dump.rdb.before-native-*")); len(asides) != 0 {
		t.Errorf("an aside copy was left behind after restoring: %v", asides)
	}
}

func TestSwitchServiceToContainer_hostDownNeverTouchesFiles(t *testing.T) {
	r := newSwitchRig(t, "")
	_ = config.SetServiceOnHost("redis", true)
	writeData(t, filepath.Join(r.ctrDir, "dump.rdb"), "CONTAINER")
	if err := switchServiceToContainer("redis", io.Discard); err == nil {
		t.Fatal("switched with nothing to save from")
	}
	if got := readData(t, filepath.Join(r.ctrDir, "dump.rdb")); got != "CONTAINER" {
		t.Errorf("the container's file was touched: %q", got)
	}
}

func TestParseRelay(t *testing.T) {
	l, tgt, err := parseRelay("127.0.0.1:6379=127.0.0.1:6381")
	if err != nil || l != "127.0.0.1:6379" || tgt != "127.0.0.1:6381" {
		t.Fatalf("parseRelay = %q %q %v", l, tgt, err)
	}
	for _, bad := range []string{"", "127.0.0.1:6379", "=x", "x="} {
		if _, _, err := parseRelay(bad); err == nil {
			t.Errorf("parseRelay(%q) accepted", bad)
		}
	}
}

func TestServiceRuntimeCmd_refusesAServiceWithNoRecipe(t *testing.T) {
	cmd := newServiceRuntimeCmd()
	cmd.SetArgs([]string{"mysql", "native"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "no native runtime") {
		t.Fatalf("err = %v", err)
	}
}

func TestServiceRuntimeCmd_refusesAnUnknownMode(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	cmd := newServiceRuntimeCmd()
	cmd.SetArgs([]string{"redis", "vm"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown runtime") {
		t.Fatalf("err = %v", err)
	}
}

func TestServiceRuntimeCmd_nativeIsMacOSOnly(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	prev := serviceNativeSupported
	t.Cleanup(func() { serviceNativeSupported = prev })
	serviceNativeSupported = func() bool { return false }
	cmd := newServiceRuntimeCmd()
	cmd.SetArgs([]string{"redis", "native"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "macOS only") {
		t.Fatalf("err = %v", err)
	}
}

func TestHostServiceProblem_namesTheFix(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if msg, fix := hostServiceProblem("redis"); msg == "" || !strings.Contains(fix, "lerd service runtime redis container") {
		t.Fatalf("a missing quadlet gave %q / %q", msg, fix)
	}
	if msg, _ := hostServiceProblem("mysql"); msg == "" {
		t.Fatal("a service with no recipe passed")
	}
}

func TestServiceStatusLabel_saysWhereItRuns(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if got := serviceStatusLabel("redis", "lerd-redis"); strings.Contains(got, "(host)") {
		t.Errorf("container redis labelled %q", got)
	}
	_ = config.SetServiceOnHost("redis", true)
	if got := serviceStatusLabel("redis", "lerd-redis"); !strings.HasPrefix(got, "redis ") || !strings.HasSuffix(got, "(host)") {
		t.Errorf("host redis labelled %q", got)
	}
}

func TestUpdateHint(t *testing.T) {
	if got := updateHint("redis", "8.0.2"); got != "lerd service update redis 8.0-alpine" {
		t.Errorf("updateHint = %q", got)
	}
	if got := updateHint("redis", ""); got != "lerd service update redis <tag>" {
		t.Errorf("updateHint unknown = %q", got)
	}
}
