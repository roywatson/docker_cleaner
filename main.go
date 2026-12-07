// Command clean stops and removes the Docker containers, images and volumes
// named in a YAML config (default clean.yml). Run with -dry-run to preview.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/term"
)

// Exit codes. 2 is left to the flag package, which uses it for bad flags.
const (
	exitOK      = 0 // everything planned was removed (or was already gone)
	exitError   = 1 // the run couldn't start or finish, or some items failed
	exitSkipped = 3 // finished, but some items were skipped because they're still in use
)

func main() {
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Usage: %s [flags] [config.yml]\n\n", os.Args[0])
		fmt.Fprintln(out, "Stops and removes the Docker containers, images and volumes named in a YAML config.")
		fmt.Fprintln(out, "Shows the plan first, then asks for confirmation (or pass -yes).")
		fmt.Fprintln(out, "The config file can be given as -config PATH or as the only argument; flags must come first.")
		fmt.Fprintln(out, "\nFlags:")
		flag.PrintDefaults()
		fmt.Fprintln(out, "\nExit status:")
		fmt.Fprintln(out, "  0  everything planned was removed, or was already gone (also: dry run, nothing to do, cancelled)")
		fmt.Fprintln(out, "  1  error: bad config, Docker unreachable, timeout, refused without -yes, interrupted, or some items failed")
		fmt.Fprintln(out, "  2  bad command-line flags or arguments")
		fmt.Fprintln(out, "  3  finished, but some images or volumes were skipped because something else still uses them")
	}
	configPath := flag.String("config", "clean.yml", "path to the YAML config listing containers, images and volumes to remove")
	dryRun := flag.Bool("dry-run", false, "list what would be stopped and removed, then exit without changing anything")
	yes := flag.Bool("yes", false, "make the changes without asking for confirmation (required when not run in a terminal)")
	timeout := flag.Duration("timeout", 2*time.Minute, "give up on any single Docker call that takes longer than this (e.g. 30s, 5m); must be positive")
	flag.Parse()

	configSet := false
	flag.Visit(func(f *flag.Flag) { configSet = configSet || f.Name == "config" })
	path, err := resolveConfigPath(*configPath, configSet, flag.Args())
	if err == nil && *timeout <= 0 {
		err = fmt.Errorf("-timeout must be positive, got %s", *timeout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		flag.Usage()
		os.Exit(2) // same status the flag package uses for bad flags
	}

	fmt.Println("RUN/START |=////////////////////////////////////////////////////")
	code, err := run(path, *dryRun, *yes, *timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	fmt.Printf("END/RUN (exit %d) |=////////////////////////////////////////////////////\n", code)
	os.Exit(code)
}

func run(configPath string, dryRun, yes bool, timeout time.Duration) (int, error) {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return exitError, err
	}

	host, source, err := resolveDockerHost(os.Getenv, os.UserHomeDir)
	if err != nil {
		return exitError, err
	}
	opts := []client.Opt{client.FromEnv}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	// The client negotiates the API version with the daemon by default.
	cli, err := client.New(opts...)
	if err != nil {
		return exitError, fmt.Errorf("creating Docker client: %w", err)
	}
	defer cli.Close()
	fmt.Printf("Docker: %s (from %s)\n", cli.DaemonHost(), source)

	// Every Docker call gets its own deadline: see timeoutAPI.
	api := timeoutAPI{api: cli, timeout: timeout}
	return clean(api, cfg, dryRun, yes, ioSession{
		in:          os.Stdin,
		out:         os.Stdout,
		interactive: isTerminal(os.Stdin),
		interrupt:   interruptible,
	})
}

// ioSession is what clean needs from the outside world. run passes the real
// terminal and signal handling; tests pass fakes.
type ioSession struct {
	in          io.Reader
	out         io.Writer
	interactive bool // in is a terminal, so the user can be asked
	// interrupt returns the context execute runs under, which ends on
	// Ctrl-C, and a cleanup function (see interruptible).
	interrupt func() (ctx context.Context, cleanup func())
}

// clean lists what cfg targets, shows the plan, and, unless it's a dry run
// or the user declines, stops and removes it. It returns the exit status.
func clean(api dockerAPI, cfg CleanRoot, dryRun, yes bool, sess ioSession) (int, error) {
	plan, err := collectPlan(api, cfg)
	if err != nil {
		return exitError, err
	}
	printPlan(sess.out, plan)

	switch {
	case plan.IsEmpty():
		fmt.Fprintln(sess.out, "Nothing to do.")
		return exitOK, nil
	case dryRun:
		fmt.Fprintln(sess.out, "Dry run: nothing was changed.")
		return exitOK, nil
	}

	ok, err := confirm(sess.in, sess.out, sess.interactive, yes)
	if err != nil {
		return exitError, err
	}
	if !ok {
		fmt.Fprintln(sess.out, "Cancelled: nothing was changed.")
		return exitOK, nil
	}
	// Ctrl-C handling only while there's work in progress: ending it as soon
	// as execute returns means a late Ctrl-C can't claim to be "finishing the
	// current step" when everything is already done.
	ctx, cleanup := sess.interrupt()
	summary, err := execute(ctx, api, plan, sess.out)
	cleanup()
	summary.print(sess.out)
	if err != nil {
		return exitError, err
	}
	return exitCode(summary)
}

// interruptible returns a context that ends on the first Ctrl-C (or
// SIGTERM), so execute can finish its current step, print the summary and
// stop. After that first signal, the default handling is restored, so a
// second Ctrl-C quits at once. Call cleanup when done.
func interruptible() (ctx context.Context, cleanup func()) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	finished := make(chan struct{})
	go func() {
		<-ctx.Done()
		select {
		case <-finished: // ended by cleanup, not by a signal
			return
		default:
		}
		stop()
		fmt.Fprintln(os.Stderr, "\nInterrupted: finishing the current step, then stopping. Press Ctrl-C again to quit at once.")
	}()
	return ctx, func() {
		close(finished)
		stop()
	}
}

// resolveConfigPath decides which config file to use from the -config flag
// and the arguments left after the flags. Go stops parsing flags at the
// first non-flag argument, so anything after it, including flags such as
// -dry-run, would otherwise be silently ignored; that's rejected here.
func resolveConfigPath(configFlag string, configFlagSet bool, args []string) (string, error) {
	switch {
	case len(args) == 0:
		return configFlag, nil
	case len(args) > 1:
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				return "", fmt.Errorf("flag %s comes after the config file %q, so it would be ignored; put flags first", a, args[0])
			}
		}
		return "", fmt.Errorf("too many arguments %q: give one config file", args)
	case configFlagSet:
		return "", fmt.Errorf("config file given twice: -config %q and argument %q; use one", configFlag, args[0])
	}
	return args[0], nil
}

// exitCode maps a finished run's summary to the process exit status.
func exitCode(s Summary) (int, error) {
	switch {
	case len(s.Failed) > 0:
		return exitError, fmt.Errorf("%d item(s) could not be removed", len(s.Failed))
	case len(s.Skipped) > 0:
		return exitSkipped, nil
	}
	return exitOK, nil
}

// collectPlan lists Docker's containers, images and volumes and selects the
// ones cfg targets.
func collectPlan(cli dockerAPI, cfg CleanRoot) (Plan, error) {
	ctx := context.Background()

	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return Plan{}, fmt.Errorf("listing containers: %w", err)
	}
	images, err := cli.ImageList(ctx, client.ImageListOptions{All: true})
	if err != nil {
		return Plan{}, fmt.Errorf("listing images: %w", err)
	}
	volumes, err := cli.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return Plan{}, fmt.Errorf("listing volumes: %w", err)
	}
	return buildPlan(cfg, containers.Items, images.Items, volumes.Items), nil
}

func printPlan(out io.Writer, plan Plan) {
	fmt.Fprintln(out, "* Plan *")
	fmt.Fprintf(out, "Containers (%d):\n", len(plan.Containers))
	for _, c := range plan.Containers {
		fmt.Fprintf(out, "  %s  %s  %.12s\n", c.Name(), c.State, c.ID)
	}
	order := ""
	if len(plan.Images) > 1 {
		order = ", removed in this order"
	}
	fmt.Fprintf(out, "Images (%d)%s:\n", len(plan.Images), order)
	for _, img := range plan.Images {
		keeps := ""
		if len(img.Kept) > 0 {
			keeps = "; image kept, as it's also tagged " + strings.Join(img.Kept, ", ")
		}
		fmt.Fprintf(out, "  remove %s  (matched: %s%s)  %.19s\n", strings.Join(img.Refs, ", "), img.Reason, keeps, img.ID)
	}
	fmt.Fprintf(out, "Volumes (%d):\n", len(plan.Volumes))
	for _, v := range plan.Volumes {
		fmt.Fprintf(out, "  %s\n", v.Name)
	}
}

// isTerminal reports whether f is an interactive terminal, as opposed to a
// pipe, a file or /dev/null (a character device, but not a terminal).
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

var errNeedsConfirmation = errors.New("refusing to make changes without confirmation: not running in a terminal, so pass -yes (or use -dry-run to preview)")

// confirm decides whether to go ahead with the plan: yes skips the question;
// otherwise the user must answer "y" or "yes" in a terminal. Without a
// terminal there is no one to ask, so it refuses.
func confirm(in io.Reader, out io.Writer, interactive, yes bool) (bool, error) {
	if yes {
		return true, nil
	}
	if !interactive {
		return false, errNeedsConfirmation
	}
	fmt.Fprint(out, "Stop and remove everything listed above? [y/N] ")
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("reading confirmation: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}
