package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geodro/lerd/internal/config"
	"github.com/geodro/lerd/internal/hostservice"
	"github.com/geodro/lerd/internal/podman"
)

// A quadlet rewrite of a service placed on the host heals its host unit rather
// than putting the container's plist back over it.
func TestAfterQuadletWrite_hostServiceGetsTheHostUnit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "redis-server"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	quadlet := "[Container]\nImage=docker.io/library/redis:7.4.10-alpine\nContainerName=lerd-redis\nPublishPort=127.0.0.1:6381:6379\nVolume=" + t.TempDir() + ":/data\n"
	plist := filepath.Join(home, "Library", "LaunchAgents", "lerd-redis.plist")

	if err := config.SetServiceOnHost("redis", true); err != nil {
		t.Fatal(err)
	}
	if err := podman.AfterQuadletWriteFn("lerd-redis", quadlet); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if strings.Contains(got, "podman") || !strings.Contains(got, "<string>host-run</string>") || !strings.Contains(got, hostservice.ConfPath("redis")) {
		t.Errorf("host plist wrong:\n%s", got)
	}
	if conf, err := os.ReadFile(hostservice.ConfPath("redis")); err != nil || !strings.Contains(string(conf), "port 6381") {
		t.Errorf("host config not written: %v\n%s", err, conf)
	}

	if err := config.SetServiceOnHost("redis", false); err != nil {
		t.Fatal(err)
	}
	if err := podman.AfterQuadletWriteFn("lerd-redis", quadlet); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(plist)
	if !strings.Contains(string(b), "podman") || strings.Contains(string(b), "host-run") {
		t.Errorf("container plist not restored:\n%s", b)
	}
}
