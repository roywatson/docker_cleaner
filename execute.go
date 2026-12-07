package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// outcome is one item the run could not simply remove.
type outcome struct {
	What string // e.g. "volume jobot-db"
	Err  error
}

// Counts holds one number per kind of resource.
type Counts struct {
	Containers, Images, Volumes int
}

func (c Counts) String() string {
	return fmt.Sprintf("%s, %s, %s",
		plural(c.Containers, "container"), plural(c.Images, "image"), plural(c.Volumes, "volume"))
}

func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Summary counts what a run did, per item in the plan: an image counts once
// however many of its tags were removed. Skipped items are still in use by
// something this run didn't target; Failed items hit any other error. Those
// two are listed per tag for images, so the exact reference is shown.
type Summary struct {
	Removed  Counts
	Untagged int    // images that lost the targeted tags but were kept, because they have other tags
	Gone     Counts // already gone before the run got to them
	Skipped  []outcome
	Failed   []outcome
	NotDone  []string // only after an interruption: what was left, e.g. "container x: stopped, not removed"
}

func (s *Summary) skip(out io.Writer, what string, err error) {
	fmt.Fprintf(out, "Skipped %s: %v\n", what, err)
	s.Skipped = append(s.Skipped, outcome{what, err})
}

func (s *Summary) fail(out io.Writer, what string, err error) {
	fmt.Fprintf(out, "Failed %s: %v\n", what, err)
	s.Failed = append(s.Failed, outcome{what, err})
}

func (s Summary) print(out io.Writer) {
	fmt.Fprintln(out, "* Summary *")
	fmt.Fprintf(out, "Removed: %s.\n", s.Removed)
	if s.Untagged > 0 {
		fmt.Fprintf(out, "Untagged, not removed (other tags remain): %s.\n", plural(s.Untagged, "image"))
	}
	fmt.Fprintf(out, "Already gone: %s.\n", s.Gone)
	fmt.Fprintf(out, "Skipped (still in use): %d. Failed: %d.\n", len(s.Skipped), len(s.Failed))
	for _, group := range []struct {
		title string
		items []outcome
	}{{"Skipped", s.Skipped}, {"Failed", s.Failed}} {
		if len(group.items) == 0 {
			continue
		}
		fmt.Fprintf(out, "%s:\n", group.title)
		for _, o := range group.items {
			fmt.Fprintf(out, "  %s: %v\n", o.What, o.Err)
		}
	}
	if len(s.NotDone) > 0 {
		fmt.Fprintf(out, "Not done (interrupted): %d.\n", len(s.NotDone))
		for _, item := range s.NotDone {
			fmt.Fprintf(out, "  %s\n", item)
		}
	}
}

// progress records how far a run got, so an interrupted run can report
// what it left undone.
type progress struct {
	stopped  map[string]bool // container IDs stopped and not yet removed
	finished map[string]bool // container IDs, image refs and volume names with a final outcome
}

func (p progress) notDone(plan Plan) []string {
	var items []string
	for _, c := range plan.Containers {
		switch {
		case p.finished["container "+c.ID]:
		case p.stopped[c.ID]:
			items = append(items, "container "+c.Name()+": stopped, not removed")
		default:
			items = append(items, "container "+c.Name()+": not reached")
		}
	}
	for _, img := range plan.Images {
		var left []string
		for _, ref := range img.Refs {
			if !p.finished["image "+ref] {
				left = append(left, ref)
			}
		}
		if len(left) > 0 {
			items = append(items, "image "+strings.Join(left, ", ")+": not reached")
		}
	}
	for _, v := range plan.Volumes {
		if !p.finished["volume "+v.Name] {
			items = append(items, "volume "+v.Name+": not reached")
		}
	}
	return items
}

// execute stops and removes everything in plan, carrying on past problems
// so that one bad item doesn't leave the rest in place:
//
//   - already gone (not found): counted as gone
//   - still in use by something this run didn't target (conflict): skipped
//   - any other error: failed; a container that couldn't be stopped isn't
//     removed
//
// A paused container that this run unpaused but then couldn't stop is paused
// again.
//
// Ending ctx (Ctrl-C) stops the run between steps: the Docker call in
// progress is allowed to finish, so no item is left half-done, and execute
// returns the summary so far, including what was left undone, with an
// error. Per-call time limits (-timeout) come from the timeoutAPI wrapper.
func execute(ctx context.Context, cli dockerAPI, plan Plan, out io.Writer) (Summary, error) {
	var s Summary
	p := progress{stopped: map[string]bool{}, finished: map[string]bool{}}
	runCtx := ctx
	interrupted := func() bool { return runCtx.Err() != nil }
	stop := func() (Summary, error) {
		s.NotDone = p.notDone(plan)
		return s, fmt.Errorf("interrupted before finishing: %w", runCtx.Err())
	}
	ctx = context.WithoutCancel(ctx) // for the Docker calls: see above

	fmt.Fprintln(out, "* Stopping Containers *")
	stopTimeout := 5
	stopOpts := client.ContainerStopOptions{Timeout: &stopTimeout}
	skipRemove := map[string]bool{} // containers already gone, or that couldn't be stopped
	for _, c := range plan.Containers {
		if interrupted() {
			return stop()
		}
		what := "container " + c.Name()
		if c.IsPaused {
			// A paused container can't handle the stop signal; unpause it first.
			if _, err := cli.ContainerUnpause(ctx, c.ID, client.ContainerUnpauseOptions{}); err != nil {
				skipRemove[c.ID] = true
				p.finished["container "+c.ID] = true
				if cerrdefs.IsNotFound(err) {
					fmt.Fprintf(out, "%s already gone.\n", what)
					s.Gone.Containers++
				} else {
					s.fail(out, what, fmt.Errorf("unpausing: %w", err))
				}
				continue
			}
		}
		if c.IsUp {
			if _, err := cli.ContainerStop(ctx, c.ID, stopOpts); err != nil {
				skipRemove[c.ID] = true
				p.finished["container "+c.ID] = true
				switch {
				case cerrdefs.IsNotFound(err):
					fmt.Fprintf(out, "%s already gone.\n", what)
					s.Gone.Containers++
				case c.IsPaused:
					// It was paused before this run unpaused it: put it back
					// rather than leave it running.
					if _, perr := cli.ContainerPause(ctx, c.ID, client.ContainerPauseOptions{}); perr != nil {
						s.fail(out, what, fmt.Errorf("stopping: %w; it was paused, and is now left running because pausing it again also failed: %v", err, perr))
					} else {
						s.fail(out, what, fmt.Errorf("stopping: %w; paused it again, as it was before", err))
					}
				default:
					s.fail(out, what, fmt.Errorf("stopping: %w", err))
				}
				continue
			}
			fmt.Fprintf(out, "%s stopped.\n", what)
			p.stopped[c.ID] = true
		}
	}

	fmt.Fprintln(out, "* Remove Containers *")
	for _, c := range plan.Containers {
		if skipRemove[c.ID] {
			continue
		}
		if interrupted() {
			return stop()
		}
		what := "container " + c.Name()
		p.finished["container "+c.ID] = true // whatever happens next
		// RemoveVolumes deletes the container's anonymous volumes; named volumes
		// are untouched (they are only removed if targeted under volumes:).
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{RemoveVolumes: true}); err != nil {
			if cerrdefs.IsNotFound(err) {
				fmt.Fprintf(out, "%s already gone.\n", what)
				s.Gone.Containers++
			} else {
				s.fail(out, what, err)
			}
			continue
		}
		fmt.Fprintf(out, "%s removed.\n", what)
		s.Removed.Containers++
	}

	fmt.Fprintln(out, "* Remove Images *")
	// Never Force: a conflict means a container this run did not target still
	// uses the image, so it is skipped instead of being deleted out from under
	// that container.
	for _, img := range plan.Images {
		// An image counts as removed if every tag was removed or already gone
		// (and at least one was removed), as gone if all were already gone.
		// If it keeps other tags, it was untagged rather than removed.
		var removed, gone, problems int
		for _, ref := range img.Refs {
			if interrupted() {
				return stop()
			}
			what := "image " + ref
			p.finished[what] = true // whatever happens next
			if _, err := cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
				switch {
				case cerrdefs.IsNotFound(err):
					fmt.Fprintf(out, "%s already gone.\n", what)
					gone++
				case cerrdefs.IsConflict(err):
					s.skip(out, what, err)
					problems++
				default:
					s.fail(out, what, err)
					problems++
				}
				continue
			}
			fmt.Fprintf(out, "%s removed.\n", what)
			removed++
		}
		switch {
		case problems > 0:
		case removed > 0 && len(img.Kept) > 0:
			s.Untagged++
		case removed > 0:
			s.Removed.Images++
		case gone > 0:
			s.Gone.Images++
		}
	}

	fmt.Fprintln(out, "* Remove Volumes *")
	// A conflict means a container this run did not target still uses the
	// volume (Force doesn't override that), so it is skipped.
	for _, v := range plan.Volumes {
		if interrupted() {
			return stop()
		}
		what := "volume " + v.Name
		p.finished[what] = true // whatever happens next
		if _, err := cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{}); err != nil {
			switch {
			case cerrdefs.IsNotFound(err):
				fmt.Fprintf(out, "%s already gone.\n", what)
				s.Gone.Volumes++
			case cerrdefs.IsConflict(err):
				s.skip(out, what, err)
			default:
				s.fail(out, what, err)
			}
			continue
		}
		fmt.Fprintf(out, "%s removed.\n", what)
		s.Removed.Volumes++
	}
	return s, nil
}
