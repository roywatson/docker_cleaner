package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

// call is one recorded request to the fake Docker API.
type call struct {
	method string
	id     string
	opts   any

	deadline time.Duration // time left until the call's deadline, or -1 if none
	ctxErr   error         // the call's context error when it was made
}

func (c call) String() string { return c.method + " " + c.id }

// fakeDocker records every call and returns the error configured for
// "Method id" (e.g. "ImageRemove a:1"), so tests can drive each error path.
// onCall, if set, runs during each call (e.g. to cancel a context).
type fakeDocker struct {
	calls  []call
	errs   map[string]error
	onCall func(call)

	containers []container.Summary
	images     []image.Summary
	volumes    []volume.Volume
}

func (f *fakeDocker) record(ctx context.Context, method, id string, opts any) error {
	c := call{method: method, id: id, opts: opts, deadline: -1}
	if dl, ok := ctx.Deadline(); ok {
		c.deadline = time.Until(dl)
	}
	// onCall runs while the call is "in progress", so anything it does (such
	// as cancelling a context, like Ctrl-C would) is visible to the call.
	if f.onCall != nil {
		f.onCall(c)
	}
	c.ctxErr = ctx.Err()
	f.calls = append(f.calls, c)
	return f.errs[method+" "+id]
}

func (f *fakeDocker) ContainerList(ctx context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{Items: f.containers}, f.record(ctx, "ContainerList", "", o)
}

func (f *fakeDocker) ImageList(ctx context.Context, o client.ImageListOptions) (client.ImageListResult, error) {
	return client.ImageListResult{Items: f.images}, f.record(ctx, "ImageList", "", o)
}

func (f *fakeDocker) VolumeList(ctx context.Context, o client.VolumeListOptions) (client.VolumeListResult, error) {
	return client.VolumeListResult{Items: f.volumes}, f.record(ctx, "VolumeList", "", o)
}

func (f *fakeDocker) ContainerPause(ctx context.Context, id string, o client.ContainerPauseOptions) (client.ContainerPauseResult, error) {
	return client.ContainerPauseResult{}, f.record(ctx, "ContainerPause", id, o)
}

func (f *fakeDocker) ContainerUnpause(ctx context.Context, id string, o client.ContainerUnpauseOptions) (client.ContainerUnpauseResult, error) {
	return client.ContainerUnpauseResult{}, f.record(ctx, "ContainerUnpause", id, o)
}

func (f *fakeDocker) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	return client.ContainerStopResult{}, f.record(ctx, "ContainerStop", id, o)
}

func (f *fakeDocker) ContainerRemove(ctx context.Context, id string, o client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	return client.ContainerRemoveResult{}, f.record(ctx, "ContainerRemove", id, o)
}

func (f *fakeDocker) ImageRemove(ctx context.Context, id string, o client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	return client.ImageRemoveResult{}, f.record(ctx, "ImageRemove", id, o)
}

func (f *fakeDocker) VolumeRemove(ctx context.Context, id string, o client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	return client.VolumeRemoveResult{}, f.record(ctx, "VolumeRemove", id, o)
}

var (
	errNotFound = fmt.Errorf("daemon: no such object: %w", cerrdefs.ErrNotFound)
	errConflict = fmt.Errorf("daemon: in use: %w", cerrdefs.ErrConflict)
	errBoom     = errors.New("daemon: boom")
)

// executePlan has a paused, a running and an exited container, a
// multi-tagged image, an untagged image and two volumes.
var executePlan = Plan{
	Containers: []DockerContainer{
		{ID: "c-paused", Names: []string{"/paused"}, State: "paused", IsUp: true, IsPaused: true},
		{ID: "c-running", Names: []string{"/running"}, State: "running", IsUp: true},
		{ID: "c-exited", Names: []string{"/exited"}, State: "exited"},
	},
	Images: []DockerImage{
		{ID: "sha256:a", Refs: []string{"a:1", "a:2"}},
		{ID: "sha256:b", Refs: []string{"sha256:b"}},
	},
	Volumes: []DockerVolume{{Name: "v1"}, {Name: "v2"}},
}

func callNames(calls []call) []string {
	names := make([]string, len(calls))
	for i, c := range calls {
		names[i] = c.String()
	}
	return names
}

func TestExecuteHappyPath(t *testing.T) {
	f := &fakeDocker{}
	var out strings.Builder
	summary, err := execute(context.Background(), f, executePlan, &out)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"ContainerUnpause c-paused", // paused: unpause first, then stop
		"ContainerStop c-paused",
		"ContainerStop c-running",
		// c-exited is not up: no stop
		"ContainerRemove c-paused",
		"ContainerRemove c-running",
		"ContainerRemove c-exited",
		"ImageRemove a:1",
		"ImageRemove a:2",
		"ImageRemove sha256:b",
		"VolumeRemove v1",
		"VolumeRemove v2",
	}
	if got := callNames(f.calls); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n got %q\nwant %q", got, want)
	}
	if wantSummary := (Summary{Removed: Counts{Containers: 3, Images: 2, Volumes: 2}}); !reflect.DeepEqual(summary, wantSummary) {
		t.Errorf("summary = %+v, want %+v", summary, wantSummary)
	}
	if code, err := exitCode(summary); code != exitOK || err != nil {
		t.Errorf("exitCode = %d, %v; want %d", code, err, exitOK)
	}

	for _, c := range f.calls {
		switch o := c.opts.(type) {
		case client.ContainerStopOptions:
			if o.Timeout == nil || *o.Timeout != 5 {
				t.Errorf("%s: stop timeout = %v, want 5", c, o.Timeout)
			}
		case client.ContainerRemoveOptions:
			if !o.RemoveVolumes || o.Force {
				t.Errorf("%s: options = %+v, want RemoveVolumes and no Force", c, o)
			}
		case client.ImageRemoveOptions:
			if !o.PruneChildren || o.Force {
				t.Errorf("%s: options = %+v, want PruneChildren and no Force", c, o)
			}
		case client.VolumeRemoveOptions:
			if o.Force {
				t.Errorf("%s: options = %+v, want no Force", c, o)
			}
		}
	}

	for _, msg := range []string{"container paused stopped.", "container exited removed.", "image a:2 removed.", "volume v2 removed."} {
		if !strings.Contains(out.String(), msg) {
			t.Errorf("output missing %q:\n%s", msg, out.String())
		}
	}
}

func TestExecuteSkipsNotFoundAndConflicts(t *testing.T) {
	f := &fakeDocker{errs: map[string]error{
		"ContainerUnpause c-paused": errNotFound, // gone: neither stopped nor removed
		"ContainerStop c-running":   errNotFound, // gone: not removed
		"ContainerRemove c-exited":  errNotFound,
		"ImageRemove a:1":           errConflict, // in use by an untargeted container
		"ImageRemove sha256:b":      errNotFound,
		"VolumeRemove v1":           errConflict, // in use: must not stop the run
	}}
	var out strings.Builder
	summary, err := execute(context.Background(), f, executePlan, &out)
	if err != nil {
		t.Fatalf("execute returned %v, want nil: skips are not errors", err)
	}

	want := []string{
		"ContainerUnpause c-paused",
		"ContainerStop c-running",
		"ContainerRemove c-exited",
		"ImageRemove a:1",
		"ImageRemove a:2", // continues with the image's next tag
		"ImageRemove sha256:b",
		"VolumeRemove v1",
		"VolumeRemove v2", // continues past the in-use volume
	}
	if got := callNames(f.calls); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n got %q\nwant %q", got, want)
	}

	// Image a: one tag skipped, so it counts as neither removed nor gone.
	wantRemoved := Counts{Volumes: 1}
	wantGone := Counts{Containers: 3, Images: 1}
	if summary.Removed != wantRemoved || summary.Gone != wantGone || len(summary.Failed) != 0 {
		t.Errorf("summary = %+v, want removed %+v, gone %+v, 0 failed", summary, wantRemoved, wantGone)
	}
	var skipped []string
	for _, o := range summary.Skipped {
		skipped = append(skipped, o.What)
	}
	if want := []string{"image a:1", "volume v1"}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped = %q, want %q", skipped, want)
	}
	if code, err := exitCode(summary); code != exitSkipped || err != nil {
		t.Errorf("exitCode = %d, %v; want %d", code, err, exitSkipped)
	}

	for _, msg := range []string{
		"container paused already gone.",
		"container running already gone.",
		"Skipped image a:1:",
		"image sha256:b already gone.",
		"Skipped volume v1:",
		"volume v2 removed.",
	} {
		if !strings.Contains(out.String(), msg) {
			t.Errorf("output missing %q:\n%s", msg, out.String())
		}
	}
	if strings.Contains(out.String(), "container running stopped.") {
		t.Errorf("reported a failed stop as successful:\n%s", out.String())
	}
}

func TestExecuteContinuesAfterErrors(t *testing.T) {
	all := []string{
		"ContainerUnpause c-paused", "ContainerStop c-paused", "ContainerStop c-running",
		"ContainerRemove c-paused", "ContainerRemove c-running", "ContainerRemove c-exited",
		"ImageRemove a:1", "ImageRemove a:2", "ImageRemove sha256:b",
		"VolumeRemove v1", "VolumeRemove v2",
	}
	without := func(drop ...string) []string {
		var calls []string
		for _, c := range all {
			if !slices.Contains(drop, c) {
				calls = append(calls, c)
			}
		}
		return calls
	}
	insertAfter := func(calls []string, after, extra string) []string {
		var out []string
		for _, c := range calls {
			out = append(out, c)
			if c == after {
				out = append(out, extra)
			}
		}
		return out
	}
	tests := []struct {
		failing    string // "Method id" that returns errBoom
		wantFailed string
		wantCalls  []string
	}{
		// A container that can't be unpaused or stopped isn't removed either.
		{"ContainerUnpause c-paused", "container paused", without("ContainerStop c-paused", "ContainerRemove c-paused")},
		// A paused container that was unpaused but couldn't be stopped is paused again.
		{"ContainerStop c-paused", "container paused", insertAfter(without("ContainerRemove c-paused"), "ContainerStop c-paused", "ContainerPause c-paused")},
		{"ContainerStop c-running", "container running", without("ContainerRemove c-running")},
		{"ContainerRemove c-exited", "container exited", all},
		{"ImageRemove a:2", "image a:2", all},
		{"VolumeRemove v1", "volume v1", all},
	}
	for _, tt := range tests {
		t.Run(tt.failing, func(t *testing.T) {
			f := &fakeDocker{errs: map[string]error{tt.failing: errBoom}}
			summary, err := execute(context.Background(), f, executePlan, &strings.Builder{})
			if err != nil {
				t.Fatalf("execute returned %v, want nil: it should carry on", err)
			}
			if got := callNames(f.calls); !reflect.DeepEqual(got, tt.wantCalls) {
				t.Errorf("calls:\n got %q\nwant %q", got, tt.wantCalls)
			}
			if len(summary.Failed) != 1 || summary.Failed[0].What != tt.wantFailed || !errors.Is(summary.Failed[0].Err, errBoom) {
				t.Errorf("failed = %+v, want one %q with errBoom", summary.Failed, tt.wantFailed)
			}
			if code, err := exitCode(summary); code != exitError || err == nil {
				t.Errorf("exitCode = %d, %v; want %d with an error", code, err, exitError)
			}
		})
	}
}

func TestExecuteRepausesAfterFailedStop(t *testing.T) {
	plan := Plan{Containers: []DockerContainer{{ID: "c-paused", Names: []string{"/paused"}, State: "paused", IsUp: true, IsPaused: true}}}
	for _, tt := range []struct {
		name     string
		pauseErr error
		wantMsg  string
	}{
		{"pause succeeds", nil, "paused it again, as it was before"},
		{"pause fails too", errBoom, "is now left running because pausing it again also failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{errs: map[string]error{"ContainerStop c-paused": errBoom, "ContainerPause c-paused": tt.pauseErr}}
			summary, err := execute(context.Background(), f, plan, &strings.Builder{})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"ContainerUnpause c-paused", "ContainerStop c-paused", "ContainerPause c-paused"}
			if got := callNames(f.calls); !reflect.DeepEqual(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
			if len(summary.Failed) != 1 || !strings.Contains(summary.Failed[0].Err.Error(), tt.wantMsg) {
				t.Errorf("failed = %+v, want message containing %q", summary.Failed, tt.wantMsg)
			}
		})
	}
}

func TestExecuteInterruptFinishesCurrentStep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ctrl-C arrives while c-paused is being stopped.
	f := &fakeDocker{onCall: func(c call) {
		if c.String() == "ContainerStop c-paused" {
			cancel()
		}
	}}
	var out strings.Builder
	summary, err := execute(ctx, f, executePlan, &out)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want an interruption error", err)
	}
	// The stop in progress completes; nothing after it is started.
	want := []string{"ContainerUnpause c-paused", "ContainerStop c-paused"}
	if got := callNames(f.calls); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	for _, c := range f.calls {
		if c.ctxErr != nil {
			t.Errorf("%s ran with a cancelled context (%v): it should be allowed to finish", c, c.ctxErr)
		}
	}
	if !strings.Contains(out.String(), "container paused stopped.") || len(summary.Failed) != 0 {
		t.Errorf("want the stop reported as done and no failures; summary %+v, output:\n%s", summary, out.String())
	}
	// The summary says what was left.
	wantNotDone := []string{
		"container paused: stopped, not removed",
		"container running: not reached",
		"container exited: not reached",
		"image a:1, a:2: not reached",
		"image sha256:b: not reached",
		"volume v1: not reached",
		"volume v2: not reached",
	}
	if !reflect.DeepEqual(summary.NotDone, wantNotDone) {
		t.Errorf("NotDone:\n got %q\nwant %q", summary.NotDone, wantNotDone)
	}
}

func TestExecuteInterruptDuringRemoval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeDocker{onCall: func(c call) {
		if c.String() == "ImageRemove a:1" { // part-way through an image's tags
			cancel()
		}
	}}
	summary, err := execute(ctx, f, executePlan, &strings.Builder{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if want := (Counts{Containers: 3}); summary.Removed != want {
		t.Errorf("removed = %+v, want %+v", summary.Removed, want)
	}
	wantNotDone := []string{
		"image a:2: not reached", // a:1 was done; only the rest of the image is left
		"image sha256:b: not reached",
		"volume v1: not reached",
		"volume v2: not reached",
	}
	if !reflect.DeepEqual(summary.NotDone, wantNotDone) {
		t.Errorf("NotDone:\n got %q\nwant %q", summary.NotDone, wantNotDone)
	}
}

func TestExecuteCountsPartlyUntaggedImageAsUntagged(t *testing.T) {
	plan := Plan{Images: []DockerImage{
		{ID: "sha256:a", Refs: []string{"jobotapi:latest"}, Kept: []string{"registry.example/x:prod"}},
		{ID: "sha256:b", Refs: []string{"jobotdb:latest"}},
	}}
	summary, err := execute(context.Background(), &fakeDocker{}, plan, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	// Image a still exists (it keeps another tag), so it isn't "removed".
	if summary.Removed.Images != 1 || summary.Untagged != 1 {
		t.Errorf("removed images = %d, untagged = %d; want 1 and 1", summary.Removed.Images, summary.Untagged)
	}
	if len(summary.NotDone) != 0 {
		t.Errorf("NotDone = %q, want none for a completed run", summary.NotDone)
	}
}

func TestExecuteStopsWhenContextEnds(t *testing.T) {
	f := &fakeDocker{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := execute(ctx, f, executePlan, &strings.Builder{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("made calls after the context ended: %q", callNames(f.calls))
	}
}

func TestSummaryPrint(t *testing.T) {
	var out strings.Builder
	Summary{
		Removed:  Counts{Containers: 3, Images: 1},
		Untagged: 2,
		Gone:     Counts{Volumes: 2},
		Skipped:  []outcome{{"volume v1", errConflict}},
		Failed:   []outcome{{"image a:1", errBoom}},
		NotDone:  []string{"container x: stopped, not removed", "volume v2: not reached"},
	}.print(&out)
	for _, want := range []string{
		"Untagged, not removed (other tags remain): 2 images.",
		"Not done (interrupted): 2.\n  container x: stopped, not removed\n  volume v2: not reached",
		"Removed: 3 containers, 1 image, 0 volumes.",
		"Already gone: 0 containers, 0 images, 2 volumes.",
		"Skipped (still in use): 1. Failed: 1.",
		"Skipped:\n  volume v1: daemon: in use",
		"Failed:\n  image a:1: daemon: boom",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("summary output missing %q:\n%s", want, out.String())
		}
	}
}

func TestCollectPlan(t *testing.T) {
	f := &fakeDocker{
		containers: []container.Summary{{ID: "c1", Names: []string{"/jobotapi"}, State: "running", ImageID: "sha256:api"}},
		images:     []image.Summary{{ID: "sha256:api", RepoTags: []string{"jobotapi:latest"}}},
		volumes:    []volume.Volume{{Name: "jobot-db"}},
	}
	cfg := CleanRoot{Containers: []string{"jobotapi"}, Images: []string{"jobotapi"}, Volumes: []string{"jobot-db"}}

	got, err := collectPlan(f, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := Plan{
		Containers: []DockerContainer{{ID: "c1", State: "running", IsUp: true, Names: []string{"/jobotapi"}, ImageID: "sha256:api"}},
		Images:     []DockerImage{{ID: "sha256:api", Reason: "jobotapi:latest", Refs: []string{"jobotapi:latest"}}},
		Volumes:    []DockerVolume{{Name: "jobot-db"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("plan:\n got %+v\nwant %+v", got, want)
	}

	// Stopped containers and intermediate images must be listed too.
	if o := f.calls[0].opts.(client.ContainerListOptions); !o.All {
		t.Error("ContainerList without All: stopped containers would be missed")
	}
	if o := f.calls[1].opts.(client.ImageListOptions); !o.All {
		t.Error("ImageList without All")
	}
}

func TestCollectPlanListErrors(t *testing.T) {
	for failing, wantMsg := range map[string]string{
		"ContainerList ": "listing containers",
		"ImageList ":     "listing images",
		"VolumeList ":    "listing volumes",
	} {
		f := &fakeDocker{errs: map[string]error{failing: errBoom}}
		_, err := collectPlan(f, CleanRoot{})
		if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), wantMsg) {
			t.Errorf("%s: err = %v, want errBoom with %q", failing, err, wantMsg)
		}
	}
}

func TestPrintPlan(t *testing.T) {
	var out strings.Builder
	printPlan(&out, executePlan)
	for _, want := range []string{"Containers (3):", "  paused  paused", "Images (2), removed in this order:", "remove a:1, a:2", "Volumes (2):", "  v1\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("printPlan output missing %q:\n%s", want, out.String())
		}
	}
}

func TestTimeoutAPIGivesEveryCallItsOwnDeadline(t *testing.T) {
	f := &fakeDocker{}
	api := timeoutAPI{api: f, timeout: time.Minute}
	ctx := context.Background()

	// Every method of dockerAPI, called through the wrapper.
	_, _ = api.ContainerList(ctx, client.ContainerListOptions{})
	_, _ = api.ImageList(ctx, client.ImageListOptions{})
	_, _ = api.VolumeList(ctx, client.VolumeListOptions{})
	_, _ = api.ContainerPause(ctx, "c", client.ContainerPauseOptions{})
	_, _ = api.ContainerUnpause(ctx, "c", client.ContainerUnpauseOptions{})
	_, _ = api.ContainerStop(ctx, "c", client.ContainerStopOptions{})
	_, _ = api.ContainerRemove(ctx, "c", client.ContainerRemoveOptions{})
	_, _ = api.ImageRemove(ctx, "i", client.ImageRemoveOptions{})
	_, _ = api.VolumeRemove(ctx, "v", client.VolumeRemoveOptions{})

	if want := reflect.TypeFor[dockerAPI]().NumMethod(); len(f.calls) != want {
		t.Fatalf("made %d calls, but dockerAPI has %d methods: add the new one here", len(f.calls), want)
	}
	for _, c := range f.calls {
		// Each call gets close to the full minute, not what's left of a shared one.
		if c.deadline < 50*time.Second || c.deadline > time.Minute {
			t.Errorf("%s: deadline in %s, want about 1m", c.method, c.deadline)
		}
	}
}

func TestTimeoutAPIDeadlineExpires(t *testing.T) {
	api := timeoutAPI{api: &blockingDocker{}, timeout: 10 * time.Millisecond}
	_, err := api.ImageRemove(context.Background(), "x", client.ImageRemoveOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

// blockingDocker's ImageRemove waits until its context ends, like a hung daemon.
type blockingDocker struct{ fakeDocker }

func (*blockingDocker) ImageRemove(ctx context.Context, _ string, _ client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	<-ctx.Done()
	return client.ImageRemoveResult{}, ctx.Err()
}

func TestPrintPlanShowsKeptTags(t *testing.T) {
	var out strings.Builder
	printPlan(&out, Plan{Images: []DockerImage{{ID: "sha256:a", Reason: "jobotapi:latest", Refs: []string{"jobotapi:latest"}, Kept: []string{"registry.example/x:prod"}}}})
	if want := "image kept, as it's also tagged registry.example/x:prod"; !strings.Contains(out.String(), want) {
		t.Errorf("plan output missing %q:\n%s", want, out.String())
	}
}

func TestSummaryPrintOmitsEmptyLines(t *testing.T) {
	var out strings.Builder
	Summary{Removed: Counts{Containers: 1}}.print(&out)
	for _, unwanted := range []string{"Untagged", "Not done"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("summary shows %q with nothing to report:\n%s", unwanted, out.String())
		}
	}
}
