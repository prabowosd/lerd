package config

import (
	"os"
	"path/filepath"
	"sort"
)

// NativeServiceDir holds what a service runs on the host with: its config, its
// own data directory and the marker saying it runs there. The container's data
// directory is never shared with it.
func NativeServiceDir(name string) string {
	return filepath.Join(DataDir(), "native-services", name)
}

func serviceOnHostMarker(name string) string {
	return filepath.Join(NativeServiceDir(name), "on-host")
}

// ServiceOnHost reports whether a service was last placed on the host rather
// than in its container.
func ServiceOnHost(name string) bool {
	if name == "" {
		return false
	}
	_, err := os.Stat(serviceOnHostMarker(name))
	return err == nil
}

// SetServiceOnHost records where a service runs. Going back to the container
// keeps the native directory and its data; only the marker goes.
func SetServiceOnHost(name string, on bool) error {
	marker := serviceOnHostMarker(name)
	if !on {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	GuardRealWrite(marker)
	return os.WriteFile(marker, nil, 0o644)
}

// ServicesOnHost lists the services placed on the host, sorted.
func ServicesOnHost() []string {
	matches, _ := filepath.Glob(filepath.Join(DataDir(), "native-services", "*", "on-host"))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(filepath.Dir(m)))
	}
	sort.Strings(out)
	return out
}
