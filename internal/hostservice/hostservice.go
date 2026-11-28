// Package hostservice runs a lerd service on the macOS host instead of its
// container, as nginx does beside native PHP. The container's quadlet stays the
// record of the service's shape: the host unit listens where it published.
package hostservice

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/geodro/lerd/internal/config"
	"github.com/geodro/lerd/internal/hostbin"
)

// recipe is how one service family runs on the host.
type recipe struct {
	binary    string // the server binary a Homebrew formula ships
	checker   string // validates a data file before the server is given it
	formula   string // the Homebrew formula without a version suffix
	dataMount string // where the container mounts its data directory
}

var recipes = map[string]recipe{
	"redis": {binary: "redis-server", checker: "redis-check-rdb", formula: "redis", dataMount: "/data"},
}

// Supported reports whether name has a host recipe.
func Supported(name string) bool { _, ok := recipes[name]; return ok }

// Names lists the services with a host recipe, for error messages.
func Names() []string {
	out := make([]string, 0, len(recipes))
	for n := range recipes {
		out = append(out, n)
	}
	return out
}

// Active reports whether name is placed on the host and has a recipe to run there.
func Active(name string) bool { return Supported(name) && config.ServiceOnHost(name) }

// DataDir is the host server's own data directory, never the container's.
func DataDir(name string) string { return filepath.Join(config.NativeServiceDir(name), "data") }

// ConfPath is the config lerd writes for the host server.
func ConfPath(name string) string {
	return filepath.Join(config.NativeServiceDir(name), name+".conf")
}

// Publish is one PublishPort line of the container's quadlet.
type Publish struct {
	IP            string // "" when the line names none
	HostPort      int
	ContainerPort int
}

// Publishes reads the PublishPort lines of a quadlet, the addresses the host
// server takes over.
func Publishes(quadlet string) []Publish {
	var out []Publish
	for _, line := range strings.Split(quadlet, "\n") {
		spec, ok := strings.CutPrefix(strings.TrimSpace(line), "PublishPort=")
		if !ok {
			continue
		}
		if p, ok := parsePublish(spec); ok {
			out = append(out, p)
		}
	}
	return out
}

func parsePublish(spec string) (Publish, bool) {
	spec, _, _ = strings.Cut(spec, "/")
	ip := ""
	if strings.HasPrefix(spec, "[") {
		end := strings.Index(spec, "]:")
		if end < 0 {
			return Publish{}, false
		}
		ip, spec = spec[1:end], spec[end+2:]
	}
	segs := strings.Split(spec, ":")
	switch {
	case len(segs) == 3 && ip == "":
		ip, segs = segs[0], segs[1:]
	case len(segs) != 2:
		return Publish{}, false
	}
	host, err1 := strconv.Atoi(segs[0])
	ctr, err2 := strconv.Atoi(segs[1])
	if err1 != nil || err2 != nil || host <= 0 || ctr <= 0 {
		return Publish{}, false
	}
	return Publish{IP: ip, HostPort: host, ContainerPort: ctr}, true
}

// ContainerDataDir is the host directory the container mounts its data from.
func ContainerDataDir(name, quadlet string) (string, error) {
	r, ok := recipes[name]
	if !ok {
		return "", fmt.Errorf("%s has no host runtime", name)
	}
	for _, line := range strings.Split(quadlet, "\n") {
		vol, ok := strings.CutPrefix(strings.TrimSpace(line), "Volume=")
		if !ok {
			continue
		}
		parts := strings.Split(vol, ":")
		if len(parts) >= 2 && parts[1] == r.dataMount {
			return parts[0], nil
		}
	}
	return "", fmt.Errorf("the container unit mounts nothing at %s", r.dataMount)
}

// Image is the quadlet's Image= value.
func Image(quadlet string) string {
	for _, line := range strings.Split(quadlet, "\n") {
		if img, ok := strings.CutPrefix(strings.TrimSpace(line), "Image="); ok {
			return strings.TrimSpace(img)
		}
	}
	return ""
}

// Ports are the host port the server listens on and the container port other
// containers dial, from the quadlet's first publish.
func Ports(quadlet string) (hostPort, containerPort int, err error) {
	pubs := Publishes(quadlet)
	if len(pubs) == 0 {
		return 0, 0, fmt.Errorf("the container unit publishes no port to take over")
	}
	return pubs[0].HostPort, pubs[0].ContainerPort, nil
}

// bindAddrs is redis's bind line for the quadlet's publishes. IPv6 is optional
// (the leading "-"), so a host without ::1 still starts.
func bindAddrs(pubs []Publish, port int) string {
	var v4, v6 []string
	seen := map[string]bool{}
	for _, p := range pubs {
		if p.HostPort != port || seen[p.IP] {
			continue
		}
		seen[p.IP] = true
		switch {
		case p.IP == "" || p.IP == "0.0.0.0":
			v4 = append(v4, "*")
		case p.IP == "::":
			v6 = append(v6, "-::*")
		case strings.Contains(p.IP, ":"):
			v6 = append(v6, "-"+p.IP)
		default:
			v4 = append(v4, p.IP)
		}
	}
	if len(v4) == 0 {
		v4 = []string{"127.0.0.1"}
	}
	return strings.Join(append(v4, v6...), " ")
}

// Config renders the host server's config from the container's quadlet. The
// user's tuning file is included last, the same file the container loads.
func Config(name, quadlet string) (string, error) {
	if !Supported(name) {
		return "", fmt.Errorf("%s has no host runtime", name)
	}
	port, _, err := Ports(quadlet)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# Written by lerd for " + name + " on the host. Tune it in the file included below.\n")
	fmt.Fprintf(&b, "port %d\n", port)
	fmt.Fprintf(&b, "bind %s\n", bindAddrs(Publishes(quadlet), port))
	fmt.Fprintf(&b, "dir %s\n", DataDir(name))
	b.WriteString("daemonize no\n")
	if tuning := config.ServiceTuningFile(name); fileExists(tuning) {
		fmt.Fprintf(&b, "include %s\n", tuning)
	}
	return b.String(), nil
}

// Relay is the listen=target pair other containers reach the host server
// through: they dial the container port on the host gateway, which gvproxy
// delivers to host loopback. Empty when both ports are the same.
func Relay(quadlet string) (string, error) {
	host, ctr, err := Ports(quadlet)
	if err != nil {
		return "", err
	}
	if host == ctr {
		return "", nil
	}
	return fmt.Sprintf("127.0.0.1:%d=127.0.0.1:%d", ctr, host), nil
}

// Unit renders the service-manager unit that runs name on the host.
func Unit(name, quadlet string) (string, error) {
	bin, ok := Binary(name, Image(quadlet))
	if !ok {
		return "", fmt.Errorf("%s is not installed on the host: brew install %s", recipes[name].binary, recipes[name].formula)
	}
	relay, err := Relay(quadlet)
	if err != nil {
		return "", err
	}
	exec := bin + " " + ConfPath(name)
	if relay != "" {
		exec = config.LerdBinary() + " host-run --relay " + relay + " -- " + exec
	}
	return "[Unit]\nDescription=Lerd " + name + " (host)\nAfter=network.target\n\n" +
		"[Service]\nExecStart=" + exec + "\nRestart=always\n\n" +
		"[Install]\nWantedBy=default.target\n", nil
}

// WriteConfig writes the host server's config and data directory.
func WriteConfig(name, quadlet string) error {
	conf, err := Config(name, quadlet)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(DataDir(name), 0o755); err != nil {
		return err
	}
	path := ConfPath(name)
	if b, err := os.ReadFile(path); err == nil && string(b) == conf {
		return nil
	}
	config.GuardRealWrite(path)
	return os.WriteFile(path, []byte(conf), 0o644)
}

// Seams so a test never resolves the developer's own Homebrew.
var (
	lookFn = hostbin.Look
	statFn = os.Stat
)

// Formulas are the Homebrew formulas that can run a service on image, best
// first: the one matching the container's major.minor, its major, then the
// unversioned formula.
func Formulas(name, image string) []string {
	r, ok := recipes[name]
	if !ok {
		return nil
	}
	var out []string
	if tag := imageVersion(image); tag != "" {
		parts := strings.Split(tag, ".")
		if len(parts) >= 2 {
			out = append(out, r.formula+"@"+parts[0]+"."+parts[1])
		}
		out = append(out, r.formula+"@"+parts[0])
	}
	return append(out, r.formula)
}

// imageVersion is the numeric part of an image tag: redis:7.4.10-alpine is 7.4.10.
func imageVersion(image string) string {
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i:], "/") {
		return ""
	}
	tag := image[i+1:]
	end := 0
	for end < len(tag) && (tag[end] == '.' || (tag[end] >= '0' && tag[end] <= '9')) {
		end++
	}
	return strings.Trim(tag[:end], ".")
}

// brewPrefixes are Homebrew's install prefixes, the one brew itself lives in first.
func brewPrefixes() []string {
	out := []string{}
	if brew, ok := lookFn("brew"); ok {
		out = append(out, filepath.Dir(filepath.Dir(brew)))
	}
	for _, p := range []string{"/opt/homebrew", "/usr/local"} {
		if len(out) == 0 || out[0] != p {
			out = append(out, p)
		}
	}
	return out
}

// Binary resolves the host server for name, preferring a formula whose version
// matches image; keg-only versioned formulas live under opt/ only.
func Binary(name, image string) (string, bool) {
	r, ok := recipes[name]
	if !ok {
		return "", false
	}
	for _, f := range Formulas(name, image) {
		for _, prefix := range brewPrefixes() {
			p := filepath.Join(prefix, "opt", f, "bin", r.binary)
			if info, err := statFn(p); err == nil && !info.IsDir() {
				return p, true
			}
		}
	}
	return lookFn(r.binary)
}

// Checker is the data file checker shipped beside the host server binary.
func Checker(name, image string) (string, bool) {
	bin, ok := Binary(name, image)
	if !ok {
		return "", false
	}
	p := filepath.Join(filepath.Dir(bin), recipes[name].checker)
	if _, err := statFn(p); err != nil {
		return "", false
	}
	return p, true
}

// CheckerName is the checker binary's name, the one the container image ships too.
func CheckerName(name string) string { return recipes[name].checker }

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// versionFn runs a server binary's --version; a seam for tests.
var versionFn = func(bin string) (string, error) {
	out, err := exec.Command(bin, "--version").Output()
	return string(out), err
}

// Version is the host server's version, e.g. 8.0.2, or "" when unknown.
func Version(name, image string) string {
	bin, ok := Binary(name, image)
	if !ok {
		return ""
	}
	info, err := statFn(bin)
	if err != nil {
		return ""
	}
	key := bin + "@" + info.ModTime().String()
	versionMemo.Lock()
	defer versionMemo.Unlock()
	if v, ok := versionMemo.m[key]; ok {
		return v
	}
	out, err := versionFn(bin)
	if err != nil {
		return ""
	}
	v := ""
	for _, f := range strings.Fields(out) {
		if after, ok := strings.CutPrefix(f, "v="); ok {
			v = after
			break
		}
	}
	versionMemo.m[key] = v
	return v
}

// versionMemo keeps each binary's version until it changes on disk, since the
// dashboard asks on every snapshot.
var versionMemo = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// InstalledQuadlet reads the container unit a host service mirrors.
func InstalledQuadlet(name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(config.QuadletDir(), "lerd-"+name+".container"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%s is not installed: lerd service start %s", name, name)
		}
		return "", err
	}
	return string(b), nil
}

// Addr is the loopback address the service answers on, either runtime.
func Addr(quadlet string) (string, error) {
	port, _, err := Ports(quadlet)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("127.0.0.1:%d", port), nil
}

// Ping reports whether a redis answers PONG at addr.
func Ping(addr string) error {
	c, err := Dial(addr)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := c.String("PING")
	if err != nil {
		return err
	}
	if s != "PONG" {
		return fmt.Errorf("PING answered %q", s)
	}
	return nil
}
