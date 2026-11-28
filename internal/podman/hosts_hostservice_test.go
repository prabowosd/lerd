package podman

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/geodro/lerd/internal/config"
)

// A service on the host keeps its container name, pointed at the host gateway.
func TestRenderContainerHosts_hostServiceAtTheGateway(t *testing.T) {
	prev := hostServicesFn
	t.Cleanup(func() { hostServicesFn = prev })
	hostServicesFn = func() []string { return []string{"redis"} }
	got := renderContainerHosts(&config.SiteRegistry{}, "192.168.127.254", "10.89.0.2", nil)
	if !strings.HasSuffix(got, "192.168.127.254 lerd-redis\n") {
		t.Errorf("lerd-redis not at the gateway:\n%s", got)
	}
}

func TestHostServicesFn_onlyServicesWithARecipe(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, name := range []string{"redis", "mysql"} {
		if err := config.SetServiceOnHost(name, true); err != nil {
			t.Fatal(err)
		}
	}
	prev := hostServicesFn
	t.Cleanup(func() { hostServicesFn = prev })
	hostServicesFn = defaultHostServices
	if got := hostServicesFn(); len(got) != 1 || got[0] != "redis" {
		t.Errorf("hostServicesFn = %v, want [redis]", got)
	}
}

// A host redis is ready when it answers at the port its container published,
// with no container to exec into.
func TestWaitReady_hostRedisAnswersOverTCP(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			for range 3 { // *1, $4, PING
				_, _ = r.ReadString('\n')
			}
			_, _ = c.Write([]byte("+PONG\r\n"))
			c.Close()
		}
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if err := os.MkdirAll(config.QuadletDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	quadlet := "Image=redis:7.4\nPublishPort=127.0.0.1:" + port + ":6379\n"
	if err := os.WriteFile(filepath.Join(config.QuadletDir(), "lerd-redis.container"), []byte(quadlet), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.SetServiceOnHost("redis", true); err != nil {
		t.Fatal(err)
	}
	if err := WaitReady("redis", 3*time.Second); err != nil {
		t.Fatal(err)
	}
}
