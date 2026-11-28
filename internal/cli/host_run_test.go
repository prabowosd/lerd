package cli

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// The relay carries a connection to the target while the server runs.
func TestHostRun_relaysWhileTheServerRuns(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("hello"))
		c.Close()
	}()
	listen := freeAddr(t)
	done := make(chan error, 1)
	go func() { done <- hostRun([]string{listen + "=" + target.Addr().String()}, []string{"/bin/sleep", "2"}) }()

	var c net.Conn
	for range 40 {
		if c, err = net.Dial("tcp", listen); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if c == nil {
		t.Fatalf("relay never listened: %v", err)
	}
	got, _ := io.ReadAll(c)
	c.Close()
	if string(got) != "hello" {
		t.Errorf("relayed %q", got)
	}
	if err := <-done; err != nil {
		t.Errorf("hostRun = %v", err)
	}
}

// A relay port someone else holds fails before the server starts.
func TestHostRun_takenRelayPortStartsNothing(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	marker := filepath.Join(t.TempDir(), "ran")
	err = hostRun([]string{held.Addr().String() + "=127.0.0.1:1"}, []string{"/usr/bin/touch", marker})
	if err == nil || !strings.Contains(err.Error(), "relay") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the server started with its relay unbound")
	}
}

func TestHostRun_badRelaySpec(t *testing.T) {
	if err := hostRun([]string{"nonsense"}, []string{"/usr/bin/true"}); err == nil {
		t.Fatal("accepted a relay with no target")
	}
}
