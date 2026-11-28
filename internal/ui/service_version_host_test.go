package ui

import (
	"strings"
	"testing"

	"github.com/geodro/lerd/internal/config"
)

func TestServiceVersionFor_marksAHostService(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if got := serviceVersionFor("redis", "docker.io/library/redis:7.4.10-alpine", nil); got != "v7.4.10" {
		t.Errorf("container version = %q", got)
	}
	_ = config.SetServiceOnHost("redis", true)
	if got := serviceVersionFor("redis", "docker.io/library/redis:7.4.10-alpine", nil); !strings.HasSuffix(got, "(host)") {
		t.Errorf("host version = %q", got)
	}
}
