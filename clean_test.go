package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
)

// These tests drive clean, the whole run after the Docker connection is
// made: list, plan, confirm, execute, summary and exit status. The most
// important checks are on the safety guarantees: a dry run, a refusal or a
// "no" must make no changes at all.

var cleanCfg = CleanRoot{
	Containers: []string{"zz-*"},
	Images:     []string{"zz-img"},
	Volumes:    []string{"zz-vol"},
}

// newCleanDocker returns a fake daemon holding two targeted containers, a
// targeted image and volume, and one container and volume that aren't
// targeted.
func newCleanDocker() *fakeDocker {
	return &fakeDocker{
		containers: []container.Summary{
			{ID: "c-a", Names: []string{"/zz-a"}, State: "running"},
			{ID: "c-b", Names: []string{"/zz-b"}, State: "exited"},
			{ID: "c-other", Names: []string{"/other"}, State: "running"},
		},
		images:  []image.Summary{{ID: "sha256:img", RepoTags: []string{"zz-img:latest"}}},
		volumes: []volume.Volume{{Name: "zz-vol"}, {Name: "other"}},
	}
}

// changes returns the calls that change something, i.e. all but the lists.
func changes(f *fakeDocker) []string {
	var names []string
	for _, c := range f.calls {
		if !strings.HasSuffix(c.method, "List") {
			names = append(names, c.String())
		}
	}
	return names
}

// fakeInterrupt stands in for interruptible: it hands out ctx and records
// whether, and when, the cleanup function was called.
type fakeInterrupt struct {
	ctx      context.Context
	started  int
	cleanups int
}

func (fi *fakeInterrupt) interrupt() (context.Context, func()) {
	fi.started++
	if fi.ctx == nil {
		fi.ctx = context.Background()
	}
	return fi.ctx, func() { fi.cleanups++ }
}

// session returns an ioSession reading answer, writing to out.
func session(answer string, interactive bool, out *strings.Builder, fi *fakeInterrupt) ioSession {
	return ioSession{in: strings.NewReader(answer), out: out, interactive: interactive, interrupt: fi.interrupt}
}

func TestCleanMakesNoChangesUnlessConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dryRun, yes bool
		interactive bool
		answer      string
		wantCode    int
		wantErr     error
		wantOut     string
	}{
		{name: "dry run", dryRun: true, wantOut: "Dry run: nothing was changed."},
		{name: "dry run wins over -yes", dryRun: true, yes: true, wantOut: "Dry run: nothing was changed."},
		{name: "no terminal, no -yes", wantCode: exitError, wantErr: errNeedsConfirmation},
		{name: "answer n", interactive: true, answer: "n\n", wantOut: "Cancelled: nothing was changed."},
		{name: "empty answer", interactive: true, answer: "\n", wantOut: "Cancelled: nothing was changed."},
		{name: "input closed", interactive: true, answer: "", wantOut: "Cancelled: nothing was changed."},
		{name: "other answer", interactive: true, answer: "sure\n", wantOut: "Cancelled: nothing was changed."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCleanDocker()
			fi := &fakeInterrupt{}
			var out strings.Builder
			code, err := clean(f, cleanCfg, tc.dryRun, tc.yes, session(tc.answer, tc.interactive, &out, fi))

			if got := changes(f); len(got) != 0 {
				t.Errorf("made changes %q; want none", got)
			}
			if code != tc.wantCode || !errors.Is(err, tc.wantErr) {
				t.Errorf("= %d, %v; want %d, %v", code, err, tc.wantCode, tc.wantErr)
			}
			if !strings.Contains(out.String(), "Containers (2):") {
				t.Errorf("plan not shown:\n%s", out.String())
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output missing %q:\n%s", tc.wantOut, out.String())
			}
			if fi.started != 0 {
				t.Error("Ctrl-C handling started, though nothing was run")
			}
		})
	}
}

func TestCleanNothingToDo(t *testing.T) {
	f := newCleanDocker()
	var out strings.Builder
	cfg := CleanRoot{Containers: []string{"no-such-*"}}
	// Not interactive and no -yes: with nothing to do, it mustn't ask or refuse.
	code, err := clean(f, cfg, false, false, session("", false, &out, &fakeInterrupt{}))
	if code != exitOK || err != nil {
		t.Errorf("= %d, %v; want %d, nil", code, err, exitOK)
	}
	if !strings.Contains(out.String(), "Nothing to do.") || strings.Contains(out.String(), "[y/N]") {
		t.Errorf("want \"Nothing to do.\" and no question:\n%s", out.String())
	}
	if got := changes(f); len(got) != 0 {
		t.Errorf("made changes %q; want none", got)
	}
}

func TestCleanRemovesWhenConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yes         bool
		interactive bool
		answer      string
	}{
		{name: "answer y", interactive: true, answer: "y\n"},
		{name: "answer YES", interactive: true, answer: " YES \n"},
		{name: "-yes, no terminal", yes: true},
		{name: "-yes, terminal", yes: true, interactive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCleanDocker()
			fi := &fakeInterrupt{}
			f.onCall = func(c call) {
				if !strings.HasSuffix(c.method, "List") && fi.cleanups > 0 {
					t.Errorf("%s made after Ctrl-C handling ended", c)
				}
			}
			var out strings.Builder
			code, err := clean(f, cleanCfg, false, tc.yes, session(tc.answer, tc.interactive, &out, fi))
			if code != exitOK || err != nil {
				t.Fatalf("= %d, %v; want %d, nil\n%s", code, err, exitOK, out.String())
			}

			want := []string{
				"ContainerStop c-a",
				"ContainerRemove c-a",
				"ContainerRemove c-b",
				"ImageRemove zz-img:latest",
				"VolumeRemove zz-vol",
			}
			if got := changes(f); !slices.Equal(got, want) {
				t.Errorf("changes:\n got %q\nwant %q", got, want)
			}
			if fi.started != 1 || fi.cleanups != 1 {
				t.Errorf("Ctrl-C handling started %d and ended %d times; want 1 and 1", fi.started, fi.cleanups)
			}

			o := out.String()
			for _, want := range []string{"Removed: 2 containers, 1 image, 1 volume."} {
				if !strings.Contains(o, want) {
					t.Errorf("output missing %q:\n%s", want, o)
				}
			}
			// The question, if asked, comes after the plan and before any change.
			if q := strings.Index(o, "[y/N]"); tc.yes && q >= 0 {
				t.Errorf("asked despite -yes:\n%s", o)
			} else if !tc.yes && !(strings.Index(o, "* Plan *") < q && q < strings.Index(o, "* Stopping Containers *")) {
				t.Errorf("want plan, then question, then changes:\n%s", o)
			}
		})
	}
}

func TestCleanExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errs     map[string]error
		wantCode int
		wantErr  bool
		wantOut  string
	}{
		{name: "all removed", wantCode: exitOK},
		{name: "already gone counts as success", errs: map[string]error{"VolumeRemove zz-vol": errNotFound}, wantCode: exitOK, wantOut: "Already gone: 0 containers, 0 images, 1 volume."},
		{name: "in use is skipped", errs: map[string]error{"VolumeRemove zz-vol": errConflict}, wantCode: exitSkipped, wantOut: "Skipped (still in use): 1. Failed: 0."},
		{name: "failure", errs: map[string]error{"ContainerRemove c-b": errBoom}, wantCode: exitError, wantErr: true, wantOut: "Skipped (still in use): 0. Failed: 1."},
		{name: "failure beats skipped", errs: map[string]error{"ContainerRemove c-b": errBoom, "VolumeRemove zz-vol": errConflict}, wantCode: exitError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCleanDocker()
			f.errs = tc.errs
			var out strings.Builder
			code, err := clean(f, cleanCfg, false, true, session("", false, &out, &fakeInterrupt{}))
			if code != tc.wantCode || (err != nil) != tc.wantErr {
				t.Errorf("= %d, %v; want %d, error %v", code, err, tc.wantCode, tc.wantErr)
			}
			if !strings.Contains(out.String(), "* Summary *") {
				t.Errorf("no summary:\n%s", out.String())
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output missing %q:\n%s", tc.wantOut, out.String())
			}
		})
	}
}

func TestCleanListErrorChangesNothing(t *testing.T) {
	f := newCleanDocker()
	f.errs = map[string]error{"VolumeList ": errBoom}
	var out strings.Builder
	code, err := clean(f, cleanCfg, false, true, session("", false, &out, &fakeInterrupt{}))
	if code != exitError || !errors.Is(err, errBoom) {
		t.Errorf("= %d, %v; want %d, errBoom", code, err, exitError)
	}
	if got := changes(f); len(got) != 0 {
		t.Errorf("made changes %q after a failed list; want none", got)
	}
	if strings.Contains(out.String(), "* Plan *") {
		t.Errorf("printed a plan from incomplete lists:\n%s", out.String())
	}
}

func TestCleanInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newCleanDocker()
	f.onCall = func(c call) {
		if c.String() == "ContainerStop c-a" {
			cancel() // Ctrl-C while the first container is stopping
		}
	}
	fi := &fakeInterrupt{ctx: ctx}
	var out strings.Builder
	code, err := clean(f, cleanCfg, false, true, session("", false, &out, fi))

	if code != exitError || !errors.Is(err, context.Canceled) {
		t.Errorf("= %d, %v; want %d, context.Canceled", code, err, exitError)
	}
	if want := []string{"ContainerStop c-a"}; !slices.Equal(changes(f), want) {
		t.Errorf("changes = %q; want %q (finish the stop, then nothing more)", changes(f), want)
	}
	if fi.cleanups != 1 {
		t.Errorf("Ctrl-C handling ended %d times; want 1", fi.cleanups)
	}
	for _, want := range []string{
		"* Summary *",
		"Not done (interrupted): 4.",
		"container zz-a: stopped, not removed",
		"container zz-b: not reached",
		"image zz-img:latest: not reached",
		"volume zz-vol: not reached",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}
