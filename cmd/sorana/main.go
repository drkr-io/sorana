// Command sorana is the Sorana engine daemon and its operator CLI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

const usage = `Usage: sorana <command> [flags]

Commands:
  serve           run the daemon
  config check    validate the config and resolve its secrets
  config dump     print the effective config, secrets redacted
  models fetch    download model files
  matrix login    provision the Matrix device
  bench           measure engine-added latency
  version         print the version

Run "sorana <command> -h" for a command's flags.
`

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// errUsage marks a usage error whose message is already printed.
var errUsage = errors.New("usage")

// run executes one CLI invocation and returns its exit status.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	err := dispatch(ctx, args, stdout, stderr)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	default:
		_, _ = fmt.Fprintln(stderr, "sorana:", err)
		return 1
	}
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd, rest := "", []string(nil)
	if len(args) > 0 {
		cmd, rest = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve(ctx, rest, stderr)
	case "config":
		sub := ""
		if len(rest) > 0 {
			sub, rest = rest[0], rest[1:]
		}
		switch sub {
		case "check":
			return configCheck(rest, stdout, stderr)
		case "dump":
			return configDump(rest, stdout, stderr)
		}
		_, _ = fmt.Fprint(stderr, "Usage: sorana config check|dump [-config PATH]\n")
		return errUsage
	case "models":
		return modelsCmd(ctx, rest, stdout, stderr)
	case "matrix":
		if len(rest) > 0 && rest[0] == "login" {
			return matrixLogin(ctx, rest[1:], os.Stdin, stdout, stderr)
		}
	case "bench":
		return bench(rest, stdout, stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, "sorana", version)
		return nil
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return nil
	}
	_, _ = fmt.Fprint(stderr, usage)
	return errUsage
}

// flags returns a command's flag set with the shared -config flag.
func flags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("sorana "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", defaultConfigPath(), "config file `path`")
	return fs, path
}

// defaultConfigPath is $SORANA_CONFIG, else config.yaml in the user's
// config directory.
func defaultConfigPath() string {
	if p := os.Getenv("SORANA_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "sorana.yaml"
	}
	return filepath.Join(dir, "sorana", "config.yaml")
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(fs.Output(), "%s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return errUsage
	}
	return nil
}

// load reads and validates the config and checks that its secrets
// resolve.
func load(path string) (*config.Config, error) {
	c, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if err := c.ResolveSecrets(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func configCheck(args []string, stdout, stderr io.Writer) error {
	fs, path := flags("config check", stderr)
	if err := parse(fs, args); err != nil {
		return err
	}
	if _, err := load(*path); err != nil {
		return err
	}
	_, err := fmt.Fprintf(stdout, "%s: ok\n", *path)
	return err
}

func configDump(args []string, stdout, stderr io.Writer) error {
	fs, path := flags("config dump", stderr)
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	return c.Dump(stdout)
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	fs, path := flags("serve", stderr)
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := load(*path)
	if err != nil {
		return err
	}
	log, tel, err := setupTelemetry(ctx, c, stderr)
	if err != nil {
		return err
	}
	defer shutdownTelemetry(log, tel)
	resolved, err := ensureModels(ctx, c, log, c.Models.Offline)
	if err != nil {
		return err
	}
	reload := func() (*config.Config, error) { return load(*path) }
	d, err := daemon.New(c, daemon.Options{Version: version, Log: log, Reload: reload, Models: resolved, Telemetry: tel})
	if err != nil {
		return err
	}
	lis, err := daemon.Listen(c)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The first signal starts the orderly shutdown, bounded by
	// sessions.shutdown; a second one kills the process.
	context.AfterFunc(ctx, stop)
	log.Info("sorana serving", "version", version, "socket", c.Socket.Path, "agent", c.Agent, "max_sessions", c.Sessions.Max)
	if c.Remote != nil {
		log.Info("serving remote callers over mTLS", "address", lis[len(lis)-1].Addr().String())
	}
	err = d.Serve(ctx, lis...)
	log.Info("sorana stopped")
	return err
}
