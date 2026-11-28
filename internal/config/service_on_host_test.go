package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServiceOnHost_marker(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if ServiceOnHost("redis") || ServiceOnHost("") {
		t.Fatal("on the host before anything placed it there")
	}
	if err := SetServiceOnHost("redis", true); err != nil {
		t.Fatal(err)
	}
	if !ServiceOnHost("redis") {
		t.Fatal("marker not read back")
	}
	if got := ServicesOnHost(); len(got) != 1 || got[0] != "redis" {
		t.Fatalf("ServicesOnHost = %v", got)
	}
	data := filepath.Join(NativeServiceDir("redis"), "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SetServiceOnHost("redis", false); err != nil {
		t.Fatal(err)
	}
	if ServiceOnHost("redis") || len(ServicesOnHost()) != 0 {
		t.Fatal("still on the host after going back")
	}
	// Going back drops only the marker; the host's data stays.
	if _, err := os.Stat(data); err != nil {
		t.Fatalf("going back removed the native data dir: %v", err)
	}
	if err := SetServiceOnHost("redis", false); err != nil {
		t.Fatalf("clearing an absent marker: %v", err)
	}
}
