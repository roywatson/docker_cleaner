//go:build integration

// Integration tests: run the cleaner against a real Docker daemon, to check
// what the fake in the unit tests can only assume, such as how the daemon
// reports "not found" and "in use", and how paused containers and
// anonymous volumes behave. They're opt-in, as they need Docker running and
// take about 10 seconds:
//
//	go test -tags integration -run Integration -v ./...
//
// They use the same daemon as the tool itself (DOCKER_HOST, the Docker
// context). Everything they create is named after a random per-run prefix,
// zz-cleaner-test-<id> for what the cleaner should remove and
// zz-cleaner-keep-<id> for bystanders it must leave alone, and their configs
// target only that prefix. Each test removes what it created, even if it
// fails. busybox:latest is pulled if it's missing.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const baseImage = "busybox:latest"

// itest is one integration test's connection and resource names.
type itest struct {
	t      *testing.T
	ctx    context.Context
	cli    *client.Client
	target string // prefix of what the cleaner should remove
	keep   string // prefix of bystanders it must not touch
}

func newITest(t *testing.T) *itest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)

	host, source, err := resolveDockerHost(os.Getenv, os.UserHomeDir)
	if err != nil {
		t.Fatal(err)
	}
	opts := []client.Opt{client.FromEnv}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	cli, err := client.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		t.Fatalf("Docker isn't reachable at %s (from %s): %v", cli.DaemonHost(), source, err)
	}

	b := make([]byte, 4)
	rand.Read(b)
	id := hex.EncodeToString(b)
	it := &itest{t: t, ctx: ctx, cli: cli, target: "zz-cleaner-test-" + id, keep: "zz-cleaner-keep-" + id}
	t.Cleanup(it.removeAll)
	it.ensureBaseImage()
	return it
}

func (it *itest) ensureBaseImage() {
	it.t.Helper()
	if _, err := it.cli.ImageInspect(it.ctx, baseImage); err == nil {
		return
	} else if !cerrdefs.IsNotFound(err) {
		it.t.Fatal(err)
	}
	resp, err := it.cli.ImagePull(it.ctx, baseImage, client.ImagePullOptions{})
	if err != nil {
		it.t.Fatalf("pulling %s: %v", baseImage, err)
	}
	defer resp.Close()
	if err := resp.Wait(it.ctx); err != nil {
		it.t.Fatalf("pulling %s: %v", baseImage, err)
	}
}

// ours reports whether name belongs to this test run.
func (it *itest) ours(name string) bool {
	name = strings.TrimPrefix(name, "/")
	return strings.HasPrefix(name, it.target) || strings.HasPrefix(name, it.keep)
}

// removeAll force-removes everything this test run created, whatever state
// the test left it in. It uses its own context, so it runs even after a
// timeout.
func (it *itest) removeAll() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Each kind is cleaned up even if listing another failed.
	if cs, err := it.cli.ContainerList(ctx, client.ContainerListOptions{All: true}); err != nil {
		it.t.Errorf("cleanup: %v", err)
	} else {
		for _, c := range cs.Items {
			if len(c.Names) > 0 && it.ours(c.Names[0]) {
				it.cli.ContainerUnpause(ctx, c.ID, client.ContainerUnpauseOptions{})
				if _, err := it.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
					it.t.Errorf("cleanup: removing container %s: %v", c.Names[0], err)
				}
			}
		}
	}
	if is, err := it.cli.ImageList(ctx, client.ImageListOptions{}); err != nil {
		it.t.Errorf("cleanup: %v", err)
	} else {
		for _, img := range is.Items {
			for _, tag := range img.RepoTags {
				if !it.ours(tag) {
					continue
				}
				// Not found: an earlier tag's removal already took the image.
				if _, err := it.cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
					it.t.Errorf("cleanup: removing image %s: %v", tag, err)
				}
			}
		}
	}
	if vs, err := it.cli.VolumeList(ctx, client.VolumeListOptions{}); err != nil {
		it.t.Errorf("cleanup: %v", err)
	} else {
		for _, v := range vs.Items {
			if it.ours(v.Name) {
				if _, err := it.cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true}); err != nil {
					it.t.Errorf("cleanup: removing volume %s: %v", v.Name, err)
				}
			}
		}
	}
}

// Commands for test containers. quickStop exits as soon as it's asked to;
// slowStop ignores the stop signal (sleep is process 1, which has no default
// handler), so stopping it takes the cleaner's full 5-second grace period.
var (
	quickStop = []string{"sh", "-c", "trap 'exit 0' TERM; sleep 600 & wait"}
	slowStop  = []string{"sleep", "600"}
)

// container creates a container from busybox; start starts it.
func (it *itest) container(name string, cmd []string, start bool, cfg func(*container.Config, *container.HostConfig)) string {
	it.t.Helper()
	config := &container.Config{Image: baseImage, Cmd: cmd}
	host := &container.HostConfig{}
	if cfg != nil {
		cfg(config, host)
	}
	res, err := it.cli.ContainerCreate(it.ctx, client.ContainerCreateOptions{Name: name, Config: config, HostConfig: host})
	if err != nil {
		it.t.Fatalf("creating container %s: %v", name, err)
	}
	if start {
		if _, err := it.cli.ContainerStart(it.ctx, res.ID, client.ContainerStartOptions{}); err != nil {
			it.t.Fatalf("starting container %s: %v", name, err)
		}
	}
	return res.ID
}

func (it *itest) volume(name string) {
	it.t.Helper()
	if _, err := it.cli.VolumeCreate(it.ctx, client.VolumeCreateOptions{Name: name}); err != nil {
		it.t.Fatalf("creating volume %s: %v", name, err)
	}
}

func (it *itest) inspect(name string) (container.InspectResponse, bool) {
	it.t.Helper()
	res, err := it.cli.ContainerInspect(it.ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return container.InspectResponse{}, false
	} else if err != nil {
		it.t.Fatal(err)
	}
	return res.Container, true
}

func (it *itest) volumeExists(name string) bool {
	it.t.Helper()
	_, err := it.cli.VolumeInspect(it.ctx, name, client.VolumeInspectOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		it.t.Fatal(err)
	}
	return err == nil
}

func (it *itest) imageExists(ref string) bool {
	it.t.Helper()
	_, err := it.cli.ImageInspect(it.ctx, ref)
	if err != nil && !cerrdefs.IsNotFound(err) {
		it.t.Fatal(err)
	}
	return err == nil
}

// noInterrupt is an ioSession.interrupt for runs that aren't interrupted.
func noInterrupt() (context.Context, func()) { return context.Background(), func() {} }

// TestIntegrationFullRun runs the tool as the command does, from a config
// file, through run: every kind of target, in every state, plus bystanders.
func TestIntegrationFullRun(t *testing.T) {
	it := newITest(t)
	tp, kp := it.target, it.keep

	it.container(tp+"-running", quickStop, true, nil)
	pausedID := it.container(tp+"-paused", quickStop, true, nil)
	if _, err := it.cli.ContainerPause(it.ctx, pausedID, client.ContainerPauseOptions{}); err != nil {
		t.Fatal(err)
	}
	// A never-started container with an anonymous volume, which removing
	// the container should remove too.
	it.container(tp+"-anon", quickStop, false, func(c *container.Config, _ *container.HostConfig) {
		c.Volumes = map[string]struct{}{"/data": {}}
	})
	anon, _ := it.inspect(tp + "-anon")
	if len(anon.Mounts) != 1 || anon.Mounts[0].Name == "" {
		t.Fatalf("want one anonymous volume, got mounts %+v", anon.Mounts)
	}
	anonVolume := anon.Mounts[0].Name
	it.volume(tp + "-vol")

	// An image of its own, selected by label, and a second tag on busybox,
	// which only loses that tag.
	srcID := it.container(tp+"-commit-src", quickStop, false, nil)
	if _, err := it.cli.ContainerCommit(it.ctx, srcID, client.ContainerCommitOptions{
		Reference: tp + "-img:latest",
		Changes:   []string{"LABEL purpose=" + tp},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := it.cli.ImageTag(it.ctx, client.ImageTagOptions{Source: baseImage, Target: tp + "-tag:latest"}); err != nil {
		t.Fatal(err)
	}

	// Bystanders: not targeted, so they must be left exactly as they are.
	it.container(kp+"-running", quickStop, true, nil)
	it.volume(kp + "-vol")

	path := filepath.Join(t.TempDir(), "clean.yml")
	config := "containers: [\"" + tp + "-*\"]\n" +
		"images: [\"label:purpose=" + tp + "\", \"" + tp + "-tag\"]\n" +
		"volumes: [\"" + tp + "-vol\"]\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	code, err := run(path, false, true, time.Minute)
	if code != exitOK || err != nil {
		t.Fatalf("run = %d, %v; want %d, nil", code, err, exitOK)
	}

	for _, name := range []string{"-running", "-paused", "-anon", "-commit-src"} {
		if _, ok := it.inspect(tp + name); ok {
			t.Errorf("container %s%s still exists", tp, name)
		}
	}
	if it.volumeExists(anonVolume) {
		t.Errorf("anonymous volume %s still exists", anonVolume)
	}
	if it.volumeExists(tp + "-vol") {
		t.Errorf("volume %s-vol still exists", tp)
	}
	if it.imageExists(tp + "-img:latest") {
		t.Errorf("image %s-img still exists", tp)
	}
	if it.imageExists(tp + "-tag:latest") {
		t.Errorf("tag %s-tag:latest still exists", tp)
	}
	if !it.imageExists(baseImage) {
		t.Errorf("%s was removed; only the extra tag should have been", baseImage)
	}
	if c, ok := it.inspect(kp + "-running"); !ok || !c.State.Running {
		t.Errorf("bystander container %s-running was touched", kp)
	}
	if !it.volumeExists(kp + "-vol") {
		t.Errorf("bystander volume %s-vol was removed", kp)
	}
}

// TestIntegrationInUseVolumeIsSkipped checks the daemon's "in use" error is
// recognised: a targeted volume still used by a container that isn't
// targeted is skipped, not removed, and the exit status says so.
func TestIntegrationInUseVolumeIsSkipped(t *testing.T) {
	it := newITest(t)
	tp, kp := it.target, it.keep
	it.volume(tp + "-vol")
	it.container(kp+"-user", quickStop, true, func(_ *container.Config, h *container.HostConfig) {
		h.Binds = []string{tp + "-vol:/data"}
	})

	var out strings.Builder
	sess := ioSession{in: strings.NewReader(""), out: &out, interrupt: noInterrupt}
	code, err := clean(timeoutAPI{api: it.cli, timeout: time.Minute}, CleanRoot{Volumes: []string{tp + "-vol"}}, false, true, sess)
	if code != exitSkipped || err != nil {
		t.Errorf("= %d, %v; want %d, nil\n%s", code, err, exitSkipped, out.String())
	}
	if !strings.Contains(out.String(), "Skipped (still in use): 1. Failed: 0.") {
		t.Errorf("want the volume skipped as in use:\n%s", out.String())
	}
	if !it.volumeExists(tp + "-vol") {
		t.Error("in-use volume was removed")
	}
}

// TestIntegrationAlreadyGone checks the daemon's "not found" error is
// recognised for each kind: something that disappears between the plan and
// the removal counts as already gone, not as a failure.
func TestIntegrationAlreadyGone(t *testing.T) {
	it := newITest(t)
	tp := it.target
	plan := Plan{
		Containers: []DockerContainer{{ID: tp + "-gone", Names: []string{"/" + tp + "-gone"}, IsUp: true}},
		Images:     []DockerImage{{ID: "sha256:none", Refs: []string{tp + "-gone:latest"}}},
		Volumes:    []DockerVolume{{Name: tp + "-gone"}},
	}
	summary, err := execute(it.ctx, timeoutAPI{api: it.cli, timeout: time.Minute}, plan, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Counts{Containers: 1, Images: 1, Volumes: 1}); summary.Gone != want || len(summary.Failed) != 0 {
		t.Errorf("gone = %+v, failed = %v; want %+v and no failures", summary.Gone, summary.Failed, want)
	}
}

// TestIntegrationInterrupt checks Ctrl-C against real, slow stops: the stop
// in progress finishes, nothing more is done, and the summary says what's
// left.
func TestIntegrationInterrupt(t *testing.T) {
	it := newITest(t)
	tp := it.target
	it.container(tp+"-a", slowStop, true, nil)
	it.container(tp+"-b", slowStop, true, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ctrl-C as the first (5-second) stop starts: triggered by the call
	// itself rather than a timer, so a slow machine can't fire it too early.
	api := stopHook{dockerAPI: timeoutAPI{api: it.cli, timeout: time.Minute}, onStop: cancel}
	var out strings.Builder
	sess := ioSession{
		in: strings.NewReader(""), out: &out,
		interrupt: func() (context.Context, func()) { return ctx, func() {} },
	}
	code, err := clean(api, CleanRoot{Containers: []string{tp + "-*"}}, false, true, sess)
	if code != exitError || !errors.Is(err, context.Canceled) {
		t.Errorf("= %d, %v; want %d, context.Canceled", code, err, exitError)
	}

	// Exactly one container was stopped (not removed); the other still runs.
	var stopped, running int
	for _, name := range []string{tp + "-a", tp + "-b"} {
		c, ok := it.inspect(name)
		switch {
		case !ok:
			t.Errorf("container %s was removed after the interrupt", name)
		case c.State.Running:
			running++
		default:
			stopped++
		}
	}
	if stopped != 1 || running != 1 {
		t.Errorf("stopped %d, running %d; want 1 and 1", stopped, running)
	}
	for _, want := range []string{"Not done (interrupted): 2.", ": stopped, not removed", ": not reached"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

// stopHook passes every call to the real client, but calls onStop as each
// ContainerStop starts, like Ctrl-C pressed while that container stops.
type stopHook struct {
	dockerAPI
	onStop func()
}

func (h stopHook) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	h.onStop()
	return h.dockerAPI.ContainerStop(ctx, id, o)
}
