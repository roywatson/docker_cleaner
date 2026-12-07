package main

import (
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
)

// Plan is everything a run will stop and remove. It is built from Docker's
// listings without touching Docker, so it can be printed (-dry-run) and tested.
type Plan struct {
	Containers []DockerContainer
	Images     []DockerImage
	Volumes    []DockerVolume
}

// IsEmpty reports whether the plan has nothing to stop or remove.
func (p Plan) IsEmpty() bool {
	return len(p.Containers) == 0 && len(p.Images) == 0 && len(p.Volumes) == 0
}

type DockerContainer struct {
	ID       string
	State    string
	IsUp     bool
	IsPaused bool
	Names    []string
	ImageID  string
}

// Name returns the container's names without Docker's leading "/", e.g.
// "jobotapi" or, for a container with several names, "jobotapi, api".
func (c DockerContainer) Name() string {
	names := make([]string, len(c.Names))
	for i, n := range c.Names {
		names[i] = strings.TrimPrefix(n, "/")
	}
	return strings.Join(names, ", ")
}

type DockerImage struct {
	ID     string
	Reason string   // why it was selected: the matching tag/label, or inferredReason
	Refs   []string // what to pass to ImageRemove: specific tags, or the ID
	Kept   []string // the image's other tags, which stay (so the image itself stays)
}

type DockerVolume struct {
	Name string
}

const inferredReason = "used by targeted container"

// buildPlan selects the containers, images and volumes that match cfg.
// Each resource appears at most once.
//
// Images matched by tag lose only the matching tags; an image matched by a
// label value, or used by a targeted container (only when
// cfg.RemoveContainerImages is set), is removed with all its tags.
func buildPlan(cfg CleanRoot, containers []container.Summary, images []image.Summary, volumes []volume.Volume) Plan {
	var plan Plan
	seenImages := map[string]bool{}

	for _, c := range containers {
		if !matchesAnyTarget(c.Names, cfg.Containers) {
			continue
		}
		plan.Containers = append(plan.Containers, DockerContainer{
			ID:       c.ID,
			State:    string(c.State),
			IsUp:     c.State == container.StateRunning || c.State == container.StateRestarting || c.State == container.StatePaused,
			IsPaused: c.State == container.StatePaused,
			Names:    c.Names,
			ImageID:  c.ImageID,
		})
		if cfg.RemoveContainerImages && !seenImages[c.ImageID] {
			seenImages[c.ImageID] = true
			plan.Images = append(plan.Images, DockerImage{ID: c.ImageID, Reason: inferredReason})
		}
	}

	tagsByID := make(map[string][]string, len(images))
	parentByID := make(map[string]string, len(images))
	for _, img := range images {
		tagsByID[img.ID] = img.RepoTags
		parentByID[img.ID] = img.ParentID
		if seenImages[img.ID] {
			continue
		}
		if reason, refs, ok := imageMatch(img.ID, img.RepoTags, img.Labels, cfg.Images); ok {
			seenImages[img.ID] = true
			var kept []string
			for _, tag := range allRefs(img.ID, img.RepoTags) {
				if tag != img.ID && !slices.Contains(refs, tag) {
					kept = append(kept, tag)
				}
			}
			plan.Images = append(plan.Images, DockerImage{ID: img.ID, Reason: reason, Refs: refs, Kept: kept})
		}
	}
	for i := range plan.Images {
		if plan.Images[i].Reason == inferredReason {
			plan.Images[i].Refs = allRefs(plan.Images[i].ID, tagsByID[plan.Images[i].ID])
		}
	}

	sortChildrenFirst(plan.Images, parentByID)

	for _, v := range volumes {
		if matchesAnyTarget([]string{v.Name}, cfg.Volumes) {
			plan.Volumes = append(plan.Volumes, DockerVolume{Name: v.Name})
		}
	}
	return plan
}

// matchesAnyTarget reports whether any of names matches any of targets.
// A target is an exact name unless it uses glob syntax (path.Match: *, ?,
// [...]), e.g. "jobot*" or "*jobotapi*". Docker's leading "/" on container
// names is ignored. Targets must already have passed validateTargets.
func matchesAnyTarget(names []string, targets []string) bool {
	for _, name := range names {
		name = strings.TrimPrefix(name, "/")
		for _, target := range targets {
			if ok, _ := path.Match(target, name); ok {
				return true
			}
		}
	}
	return false
}

// repoName strips the tag from an image reference: "jobotapi:latest" ->
// "jobotapi", "localhost:5000/jobotapi:1.2" -> "localhost:5000/jobotapi".
func repoName(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// labelPrefix marks an images: target that matches a label instead of a tag:
// "label:KEY=VALUE", where KEY must match exactly and VALUE may be a glob.
const labelPrefix = "label:"

// parseLabelTarget splits "label:KEY=VALUE" into KEY and VALUE. ok is false
// if target isn't a label target.
func parseLabelTarget(target string) (key, value string, ok bool) {
	rest, isLabel := strings.CutPrefix(target, labelPrefix)
	if !isLabel {
		return "", "", false
	}
	key, value, _ = strings.Cut(rest, "=")
	return key, value, true
}

// imageMatch reports whether an image matches any target, why, and which
// references to remove.
//
// Plain targets are checked against each tag's repository name ("jobotapi")
// and full tag ("jobotapi:1.2"); only the matching tags are returned, so
// other tags on the same image survive.
//
// Failing that, "label:KEY=VALUE" targets are checked against the image's
// labels, and a match selects the whole image (all tags, or the ID if
// untagged). Images inherit labels from the image they are built on, so a
// label target also matches every image built from a matching one.
func imageMatch(id string, repoTags []string, labels map[string]string, targets []string) (reason string, refs []string, ok bool) {
	var tagTargets, labelTargets []string
	for _, target := range targets {
		if strings.HasPrefix(target, labelPrefix) {
			labelTargets = append(labelTargets, target)
		} else {
			tagTargets = append(tagTargets, target)
		}
	}

	for _, tag := range repoTags {
		if tag == "<none>:<none>" {
			continue
		}
		if matchesAnyTarget([]string{repoName(tag), tag}, tagTargets) {
			refs = append(refs, tag)
		}
	}
	if len(refs) > 0 {
		return strings.Join(refs, ", "), refs, true
	}

	for _, target := range labelTargets {
		key, pattern, _ := parseLabelTarget(target)
		value, has := labels[key]
		if !has {
			continue
		}
		if matched, _ := path.Match(pattern, value); matched {
			return "label " + key + "=" + value, allRefs(id, repoTags), true
		}
	}
	return "", nil, false
}

// allRefs returns the references that remove a whole image: each real tag,
// so multi-tagged images are untagged one by one (the last removal deletes
// the image), or the bare ID for an untagged image.
func allRefs(id string, repoTags []string) []string {
	var refs []string
	for _, tag := range repoTags {
		if tag != "<none>:<none>" {
			refs = append(refs, tag)
		}
	}
	if len(refs) == 0 {
		refs = []string{id}
	}
	return refs
}

// sortChildrenFirst orders images so that an image built on another one is
// removed before it: Docker refuses to delete an image that other images
// depend on. Images are ordered by how many ancestors they have, most
// first; images with no known parent (e.g. pulled ones) keep their order.
func sortChildrenFirst(images []DockerImage, parentByID map[string]string) {
	depth := func(id string) int {
		n := 0
		seen := map[string]bool{}
		for parent := parentByID[id]; parent != "" && !seen[parent]; parent = parentByID[parent] {
			seen[parent] = true // guards against a malformed parent cycle
			n++
		}
		return n
	}
	depths := make(map[string]int, len(images))
	for _, img := range images {
		depths[img.ID] = depth(img.ID)
	}
	sort.SliceStable(images, func(i, j int) bool {
		return depths[images[i].ID] > depths[images[j].ID]
	})
}
