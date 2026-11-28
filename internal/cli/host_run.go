package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

// NewHostRunCmd returns the hidden `lerd host-run` command a service's host unit
// starts: it runs the server and relays the container port other containers
// dial to the port the server listens on, so one launchd job holds both.
func NewHostRunCmd() *cobra.Command {
	var relays []string
	cmd := &cobra.Command{
		Use:           "host-run --relay listen=target -- <server> [args...]",
		Short:         "Run a service on the host with its relays (internal)",
		Hidden:        true,
		Args:          cobra.MinimumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: false,
		RunE: func(_ *cobra.Command, args []string) error {
			return hostRun(relays, args)
		},
	}
	cmd.Flags().StringArrayVar(&relays, "relay", nil, "listen=target TCP relay, e.g. 127.0.0.1:6379=127.0.0.1:6381")
	return cmd
}

// parseRelay splits a listen=target relay spec.
func parseRelay(spec string) (listen, target string, err error) {
	listen, target, ok := strings.Cut(spec, "=")
	if !ok || listen == "" || target == "" {
		return "", "", fmt.Errorf("relay %q is not listen=target", spec)
	}
	return listen, target, nil
}

// hostRun binds every relay before the server starts, so a port someone else
// holds fails the job instead of leaving containers talking to that someone.
func hostRun(relays, args []string) error {
	var listeners []net.Listener
	defer func() {
		for _, ln := range listeners {
			ln.Close()
		}
	}()
	for _, spec := range relays {
		listen, target, err := parseRelay(spec)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			return fmt.Errorf("relay %s: %w", listen, err)
		}
		listeners = append(listeners, ln)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go relayTCPConn(c, target)
			}
		}()
	}

	child := exec.Command(args[0], args[1:]...)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		return err
	}
	// launchd stops the job with SIGTERM; the server gets it to save and exit.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for s := range sigs {
			_ = child.Process.Signal(s)
		}
	}()
	err := child.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	return err
}
