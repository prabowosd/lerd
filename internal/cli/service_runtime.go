package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/geodro/lerd/internal/config"
	"github.com/geodro/lerd/internal/feedback"
	"github.com/geodro/lerd/internal/hostservice"
	"github.com/geodro/lerd/internal/platform"
	"github.com/geodro/lerd/internal/podman"
	"github.com/geodro/lerd/internal/serviceops"
)

// Service runtimes, the words `lerd service runtime` takes.
const (
	serviceRuntimeContainer = "container"
	serviceRuntimeNative    = "native"
)

// newServiceRuntimeCmd returns `lerd service runtime <service> [container|native]`.
func newServiceRuntimeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "runtime <service> [container|native]",
		Short: "Show or set where a service runs (macOS only, redis only for now)",
		Long: `Show or set whether a service runs in its container or on the macOS host.

  container  the service runs in its Podman container. Default.

  native     Homebrew's build runs as a launchd job on the address the container
             published (127.0.0.1 and ::1 on the same port), so no .env changes.
             Containers keep reaching it by its container name, which lerd points
             at the host gateway, through a relay on the container's own port.

The switch saves the running copy, loads it into the other runtime, and only
records the switch once every database holds the same keys; otherwise it goes
back to where it was. The container's data directory is never written by the
host server: native keeps its own copy, and switching back carries the newest
data into the container after setting the container's previous file aside.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			name := args[0]
			if !hostservice.Supported(name) {
				return fmt.Errorf("%s has no native runtime; only %s can run on the host", name, strings.Join(hostservice.Names(), ", "))
			}
			current := serviceRuntimeContainer
			if config.ServiceOnHost(name) {
				current = serviceRuntimeNative
			}
			if len(args) == 1 {
				fmt.Printf("%s runtime: %s\n", name, current)
				return nil
			}
			mode := args[1]
			if mode != serviceRuntimeContainer && mode != serviceRuntimeNative {
				return fmt.Errorf("unknown runtime %q, expected %q or %q", mode, serviceRuntimeContainer, serviceRuntimeNative)
			}
			if mode == serviceRuntimeNative && !serviceNativeSupported() {
				return errors.New("the native service runtime is macOS only")
			}
			feedback.Begin()
			if mode == current {
				feedback.Line(name + " runtime already " + mode)
				return nil
			}
			var err error
			if mode == serviceRuntimeNative {
				err = switchServiceToHost(name, os.Stdout)
			} else {
				err = switchServiceToContainer(name, os.Stdout)
			}
			if err != nil {
				return err
			}
			feedback.Done(name + " runtime set to " + feedback.Val(mode) + " (was " + current + ")")
			return nil
		},
	}
}

// Seams for the switch, so a test drives it without podman, launchd or redis.
var (
	serviceNativeSupported = func() bool { return platform.Current.NativePHPRuntime }
	svcRTQuadletFn         = hostservice.InstalledQuadlet
	svcRTEnsureRunningFn   = serviceops.EnsureServiceRunning
	svcRTDialFn            = func(addr string) (redisConn, error) { return hostservice.Dial(addr) }
	svcRTStopContainerFn   = func(unit string) error {
		out, err := podman.Cmd("stop", "-t", "20", unit).CombinedOutput()
		if err != nil {
			return fmt.Errorf("podman stop %s: %v: %s", unit, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	svcRTStartUnitFn = podman.StartUnit
	svcRTStopUnitFn  = podman.StopUnit
	// Rewriting the quadlet writes the unit for wherever the marker now says.
	svcRTWriteUnitFn = serviceops.EnsureDefaultPresetQuadlet
	svcRTHostsFn     = podman.WriteContainerHosts
	svcRTBindableFn  = func(addr string) bool {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		ln.Close()
		return true
	}
	svcRTEnsureBinaryFn  = ensureHostServiceBinary
	svcRTCheckHostFn     = checkDataOnHost
	svcRTCheckImageFn    = checkDataInImage
	svcRTReadyTimeout    = 60 * time.Second
	svcRTPortFreeTimeout = 20 * time.Second
	svcRTHostVersionFn   = hostservice.Version
	svcRTSleep           = time.Sleep
	svcRTNow             = time.Now
)

// redisConn is the slice of a redis connection the switch uses.
type redisConn interface {
	String(args ...string) (string, error)
	Do(args ...string) (any, error)
	Close() error
}

// frozen is what a runtime held when the switch froze it.
type frozen struct {
	keyspace map[string]hostservice.DBStats
	runID    string
	dbfile   string
}

// freezeAndSave pauses writes, reads the key counts, and saves to disk, so what
// is counted is what is on disk. The pause outlives the stop that follows.
func freezeAndSave(addr string) (frozen, error) {
	c, err := svcRTDialFn(addr)
	if err != nil {
		return frozen{}, fmt.Errorf("reaching redis at %s: %w", addr, err)
	}
	defer c.Close()
	if v, err := configValue(c, "appendonly"); err == nil && v == "yes" {
		return frozen{}, fmt.Errorf("redis runs with appendonly on, and the switch carries dump.rdb only: turn it off in %s, run lerd service restart redis, then switch", config.ServiceTuningFile("redis"))
	}
	dbfile, err := configValue(c, "dbfilename")
	if err != nil || dbfile == "" {
		return frozen{}, fmt.Errorf("reading dbfilename: %v", err)
	}
	if _, err := c.String("CLIENT", "PAUSE", "120000", "WRITE"); err != nil {
		return frozen{}, fmt.Errorf("pausing writes: %w", err)
	}
	info, err := c.String("INFO", "keyspace")
	if err != nil {
		_, _ = c.String("CLIENT", "UNPAUSE")
		return frozen{}, err
	}
	runID := infoField(mustInfo(c, "server"), "run_id")
	if _, err := c.String("SAVE"); err != nil {
		_, _ = c.String("CLIENT", "UNPAUSE")
		return frozen{}, fmt.Errorf("saving: %w", err)
	}
	return frozen{keyspace: hostservice.Keyspace(info), runID: runID, dbfile: dbfile}, nil
}

// unpause lets writes through again on a runtime the switch did not stop.
func unpause(addr string) {
	if c, err := svcRTDialFn(addr); err == nil {
		_, _ = c.String("CLIENT", "UNPAUSE")
		c.Close()
	}
}

func configValue(c redisConn, key string) (string, error) {
	v, err := c.Do("CONFIG", "GET", key)
	if err != nil {
		return "", err
	}
	if arr, ok := v.([]any); ok && len(arr) == 2 {
		s, _ := arr[1].(string)
		return s, nil
	}
	return "", fmt.Errorf("CONFIG GET %s answered nothing", key)
}

func mustInfo(c redisConn, section string) string {
	s, _ := c.String("INFO", section)
	return s
}

func infoField(info, key string) string {
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
			return v
		}
	}
	return ""
}

// awaitLoaded waits for a redis at addr that is not the run named notRunID to
// finish loading, then returns its key counts and run id.
func awaitLoaded(addr, notRunID string) (map[string]hostservice.DBStats, string, error) {
	deadline := svcRTNow().Add(svcRTReadyTimeout)
	var last error
	for svcRTNow().Before(deadline) {
		c, err := svcRTDialFn(addr)
		if err == nil {
			pong, perr := c.String("PING")
			if perr == nil && pong == "PONG" {
				runID := infoField(mustInfo(c, "server"), "run_id")
				info, ierr := c.String("INFO", "keyspace")
				c.Close()
				if ierr == nil && runID != "" && runID != notRunID {
					return hostservice.Keyspace(info), runID, nil
				}
				last = fmt.Errorf("still the runtime being left (run %s)", runID)
			} else {
				c.Close()
				last = perr // LOADING while the file is read
			}
		} else {
			last = err
		}
		svcRTSleep(250 * time.Millisecond)
	}
	return nil, "", fmt.Errorf("redis at %s did not come up within %s: %v", addr, svcRTReadyTimeout, last)
}

// awaitFree waits until nothing holds addr, the stopped runtime's publish.
func awaitFree(addr string) error {
	deadline := svcRTNow().Add(svcRTPortFreeTimeout)
	for svcRTNow().Before(deadline) {
		if svcRTBindableFn(addr) {
			return nil
		}
		svcRTSleep(250 * time.Millisecond)
	}
	return fmt.Errorf("%s is still held after the stop; find the holder with: lsof -nP -iTCP:%s -sTCP:LISTEN", addr, addr[strings.LastIndex(addr, ":")+1:])
}

// verifyCopy compares the key counts the other runtime loaded with the frozen ones.
func verifyCopy(before frozen, after map[string]hostservice.DBStats) error {
	if diff := hostservice.CompareKeyspace(before.keyspace, after); diff != "" {
		return fmt.Errorf("the copy does not match (%s); saved %s, loaded %s",
			diff, hostservice.FormatKeyspace(before.keyspace), hostservice.FormatKeyspace(after))
	}
	return nil
}

// verifyRelay checks the relay containers dial reaches the run just started.
func verifyRelay(quadlet, runID string) error {
	relay, err := hostservice.Relay(quadlet)
	if err != nil || relay == "" {
		return err
	}
	listen, _, _ := strings.Cut(relay, "=")
	c, err := svcRTDialFn(listen)
	if err != nil {
		return fmt.Errorf("the relay containers use (%s) does not answer: %w", listen, err)
	}
	defer c.Close()
	if got := infoField(mustInfo(c, "server"), "run_id"); got != runID {
		return fmt.Errorf("the relay at %s reaches run %q, not the host redis (%s)", listen, got, runID)
	}
	return nil
}

// copyDataFile copies src to dst through a synced temporary file beside dst, so
// a crash mid-copy never leaves a half-written data file under its real name.
func copyDataFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".lerd-tmp"
	config.GuardRealWrite(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	config.GuardRealWrite(dst)
	return os.Rename(tmp, dst)
}

// placeService records where name runs, rewrites its unit and the containers'
// hosts file for it, and starts it.
func placeService(name string, onHost bool) error {
	if err := config.SetServiceOnHost(name, onHost); err != nil {
		return err
	}
	if err := svcRTWriteUnitFn(name); err != nil {
		return fmt.Errorf("writing the %s unit: %w", name, err)
	}
	if err := svcRTHostsFn(); err != nil {
		return fmt.Errorf("pointing containers at %s: %w", name, err)
	}
	return svcRTStartUnitFn("lerd-" + name)
}

// switchServiceToHost moves a running service from its container to the host.
func switchServiceToHost(name string, w io.Writer) error {
	unit := "lerd-" + name
	quadlet, err := svcRTQuadletFn(name)
	if err != nil {
		return err
	}
	addr, err := hostservice.Addr(quadlet)
	if err != nil {
		return err
	}
	ctrDir, err := hostservice.ContainerDataDir(name, quadlet)
	if err != nil {
		return err
	}
	if err := svcRTEnsureBinaryFn(name, hostservice.Image(quadlet), w); err != nil {
		return err
	}
	if relay, _ := hostservice.Relay(quadlet); relay != "" {
		listen, _, _ := strings.Cut(relay, "=")
		if !svcRTBindableFn(listen) {
			return fmt.Errorf("%s is taken on the host, and containers would reach whatever holds it instead of %s: stop it (lsof -nP -iTCP:%s -sTCP:LISTEN), then switch", listen, name, listen[strings.LastIndex(listen, ":")+1:])
		}
	}
	if err := svcRTEnsureRunningFn(name); err != nil {
		return fmt.Errorf("starting the %s container to save from: %w", name, err)
	}

	fmt.Fprintf(w, "Saving %s in its container\n", name)
	before, err := freezeAndSave(addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "  saved %s\n", hostservice.FormatKeyspace(before.keyspace))
	if err := svcRTStopContainerFn(unit); err != nil {
		unpause(addr)
		return err
	}
	// From here the container is down: every failure puts it back.
	rollback := func(cause error) error {
		_ = svcRTStopUnitFn(unit)
		if err := placeService(name, false); err != nil {
			return fmt.Errorf("%w; putting the container back also failed: %v (run: lerd service start %s)", cause, err, name)
		}
		return fmt.Errorf("%w; %s is back in its container", cause, name)
	}
	if err := awaitFree(addr); err != nil {
		return rollback(err)
	}
	copied := filepath.Join(hostservice.DataDir(name), before.dbfile)
	if err := copyDataFile(filepath.Join(ctrDir, before.dbfile), copied); err != nil {
		return rollback(fmt.Errorf("copying the data to the host: %w", err))
	}
	if err := svcRTCheckHostFn(name, hostservice.Image(quadlet), copied); err != nil {
		return rollback(err)
	}
	fmt.Fprintf(w, "Starting %s on the host\n", name)
	if err := placeService(name, true); err != nil {
		return rollback(err)
	}
	after, runID, err := awaitLoaded(addr, before.runID)
	if err != nil {
		return rollback(err)
	}
	if err := verifyCopy(before, after); err != nil {
		return rollback(err)
	}
	if err := verifyRelay(quadlet, runID); err != nil {
		return rollback(err)
	}
	fmt.Fprintf(w, "  loaded %s\n", hostservice.FormatKeyspace(after))
	return nil
}

// switchServiceToContainer carries the host's data back into the container. The
// container's previous file is set aside, never overwritten in place.
func switchServiceToContainer(name string, w io.Writer) error {
	unit := "lerd-" + name
	quadlet, err := svcRTQuadletFn(name)
	if err != nil {
		return err
	}
	addr, err := hostservice.Addr(quadlet)
	if err != nil {
		return err
	}
	ctrDir, err := hostservice.ContainerDataDir(name, quadlet)
	if err != nil {
		return err
	}
	image := hostservice.Image(quadlet)
	if err := svcRTEnsureRunningFn(name); err != nil {
		return fmt.Errorf("starting %s on the host to save from: %w", name, err)
	}

	fmt.Fprintf(w, "Saving %s on the host\n", name)
	before, err := freezeAndSave(addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "  saved %s\n", hostservice.FormatKeyspace(before.keyspace))
	if err := svcRTStopUnitFn(unit); err != nil {
		unpause(addr)
		return err
	}
	saved := filepath.Join(hostservice.DataDir(name), before.dbfile)
	backHome := func(cause error) error {
		_ = svcRTStopUnitFn(unit)
		if err := placeService(name, true); err != nil {
			return fmt.Errorf("%w; restarting it on the host also failed: %v (run: lerd service start %s)", cause, err, name)
		}
		return fmt.Errorf("%w; %s is still on the host", cause, name)
	}
	if err := awaitFree(addr); err != nil {
		return backHome(err)
	}
	// The container's own redis decides whether it can read what the host wrote.
	if err := svcRTCheckImageFn(image, saved); err != nil {
		return backHome(fmt.Errorf("%w\nThe host's %s wrote a file the container's (%s) cannot read. Move the container to the host's version first (%s), or stay native", err, name, image, updateHint(name, svcRTHostVersionFn(name, image))))
	}

	stamp := svcRTNow().Format("20060102-150405")
	live := filepath.Join(ctrDir, before.dbfile)
	aside := live + ".before-native-" + stamp
	hadOwn := false
	if _, err := os.Stat(live); err == nil {
		config.GuardRealWrite(aside)
		if err := os.Rename(live, aside); err != nil {
			return backHome(fmt.Errorf("setting the container's file aside: %w", err))
		}
		hadOwn = true
	}
	// Undo puts the container's own file back where it was.
	restore := func(cause error) error {
		_ = svcRTStopUnitFn(unit)
		if hadOwn {
			config.GuardRealWrite(live)
			if err := os.Rename(aside, live); err != nil {
				return fmt.Errorf("%w; restoring %s also failed: %v (it is at %s)", cause, live, err, aside)
			}
		} else {
			_ = os.Remove(live)
		}
		return backHome(cause)
	}
	if err := copyDataFile(saved, live); err != nil {
		return restore(fmt.Errorf("copying the data into the container: %w", err))
	}
	fmt.Fprintf(w, "Starting %s in its container\n", name)
	if err := placeService(name, false); err != nil {
		return restore(err)
	}
	after, _, err := awaitLoaded(addr, before.runID)
	if err != nil {
		return restore(err)
	}
	if err := verifyCopy(before, after); err != nil {
		return restore(err)
	}
	fmt.Fprintf(w, "  loaded %s\n", hostservice.FormatKeyspace(after))
	if hadOwn {
		fmt.Fprintf(w, "  the container's previous file is kept at %s\n", aside)
	}
	return nil
}

// checkDataOnHost runs the host server's own checker on the copied file.
func checkDataOnHost(name, image, path string) error {
	checker, ok := hostservice.Checker(name, image)
	if !ok {
		return fmt.Errorf("%s is missing beside the host's %s: brew reinstall %s", hostservice.CheckerName(name), name, name)
	}
	if out, err := exec.Command(checker, path).CombinedOutput(); err != nil {
		return fmt.Errorf("the host's %s cannot read the container's data: %s", name, lastLine(string(out)))
	}
	return nil
}

// checkDataInImage runs the container image's checker on a host file, read-only.
func checkDataInImage(image, path string) error {
	dir, file := filepath.Dir(path), filepath.Base(path)
	out, err := podman.Cmd("run", "--rm", "-v", dir+":/check:ro", image, "redis-check-rdb", "/check/"+file).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s cannot read %s: %s", image, path, lastLine(string(out)))
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// ensureHostServiceBinary installs the Homebrew formula that runs name, the
// closest version to the container's image that Homebrew carries.
func ensureHostServiceBinary(name, image string, w io.Writer) error {
	if _, ok := hostservice.Binary(name, image); ok {
		return nil
	}
	brew, ok := hostNginxLookFn("brew")
	if !ok {
		return fmt.Errorf("%s is not installed on the host and Homebrew is missing to provide it: install Homebrew (https://brew.sh), then switch again", name)
	}
	var last error
	for _, formula := range hostservice.Formulas(name, image) {
		if exec.Command(brew, "info", formula).Run() != nil {
			continue // Homebrew carries no such version
		}
		fmt.Fprintf(w, "Installing %s with Homebrew, to run %s on the host\n", formula, name)
		if last = brewInstallFn(brew, formula, w); last == nil {
			break
		}
	}
	if _, ok := hostservice.Binary(name, image); !ok {
		return fmt.Errorf("installing %s failed (%v): brew install %s, then switch again", name, last, name)
	}
	return nil
}

// updateHint names the update that moves the container to the host's major.minor.
func updateHint(name, hostVersion string) string {
	parts := strings.Split(hostVersion, ".")
	if len(parts) < 2 {
		return "lerd service update " + name + " <tag>"
	}
	return "lerd service update " + name + " " + parts[0] + "." + parts[1] + "-alpine"
}
