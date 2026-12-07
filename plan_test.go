package main

import (
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
)

func TestMatchesAnyTarget(t *testing.T) {
	tests := []struct {
		names, targets []string
		want           bool
	}{
		{[]string{"/jobotapi"}, []string{"jobotapi"}, true},
		{[]string{"/jobotapi-backup"}, []string{"jobotapi"}, false},
		{[]string{"/old-jobotdb-prod"}, []string{"jobotdb"}, false},
		{[]string{"/jobot-jobotapi-1"}, []string{"*jobotapi*"}, true},
		{[]string{"jobot-db"}, []string{"jobot-db"}, true},
		{[]string{"jobot-db-prod-snapshot"}, []string{"jobot-db"}, false},
		{[]string{"/x", "/jobotdb"}, []string{"jobotapi", "jobotdb"}, true},
		{[]string{"/jobotapi"}, nil, false},
	}
	for _, tt := range tests {
		if got := matchesAnyTarget(tt.names, tt.targets); got != tt.want {
			t.Errorf("matchesAnyTarget(%q, %q) = %v, want %v", tt.names, tt.targets, got, tt.want)
		}
	}
}

func TestRepoName(t *testing.T) {
	for in, want := range map[string]string{
		"jobotapi:latest":             "jobotapi",
		"jobotapi":                    "jobotapi",
		"localhost:5000/jobotapi:1.2": "localhost:5000/jobotapi",
		"localhost:5000/jobotapi":     "localhost:5000/jobotapi",
	} {
		if got := repoName(in); got != want {
			t.Errorf("repoName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestImageMatch(t *testing.T) {
	tests := []struct {
		name       string
		tags       []string
		labels     map[string]string
		targets    []string
		wantReason string
		wantRefs   []string
		wantOK     bool
	}{
		{"repo name", []string{"jobotapi:latest"}, nil, []string{"jobotapi"}, "jobotapi:latest", []string{"jobotapi:latest"}, true},
		{"similar repo", []string{"jobotapi-old:latest"}, nil, []string{"jobotapi"}, "", nil, false},
		{"full tag", []string{"jobotapi:1.2"}, nil, []string{"jobotapi:1.2"}, "jobotapi:1.2", []string{"jobotapi:1.2"}, true},
		{"other tag", []string{"jobotapi:1.2"}, nil, []string{"jobotapi:1.3"}, "", nil, false},
		{
			"only matching tags are removed",
			[]string{"jobotapi:latest", "registry.example/x:prod", "jobotapi:1.2"}, nil, []string{"jobotapi"},
			"jobotapi:latest, jobotapi:1.2", []string{"jobotapi:latest", "jobotapi:1.2"}, true,
		},
		{
			"plain target no longer matches a label value",
			[]string{"a:1"}, map[string]string{"app": "jobotapi"}, []string{"jobotapi"},
			"", nil, false,
		},
		{
			"label target removes the whole image",
			[]string{"a:1", "b:2"}, map[string]string{"app": "jobotapi"}, []string{"label:app=jobotapi"},
			"label app=jobotapi", []string{"a:1", "b:2"}, true,
		},
		{"label target on untagged image", nil, map[string]string{"app": "jobotapi"}, []string{"label:app=jobotapi"}, "label app=jobotapi", []string{"sha256:id"}, true},
		{"label value glob", nil, map[string]string{"app": "jobotapi-v2"}, []string{"label:app=jobotapi*"}, "label app=jobotapi-v2", []string{"sha256:id"}, true},
		{"label key must match exactly", nil, map[string]string{"application": "jobotapi"}, []string{"label:app=jobotapi"}, "", nil, false},
		{"label value must match", nil, map[string]string{"app": "other"}, []string{"label:app=jobotapi"}, "", nil, false},
		{"label target never matches tags", []string{"app:latest"}, nil, []string{"label:app=latest"}, "", nil, false},
		{
			"tag match wins over label match",
			[]string{"jobotapi:latest", "keep:1"}, map[string]string{"app": "jobotapi"}, []string{"label:app=jobotapi", "jobotapi"},
			"jobotapi:latest", []string{"jobotapi:latest"}, true,
		},
		{"dangling tag", []string{"<none>:<none>"}, nil, []string{"<none>*"}, "", nil, false},
	}
	for _, tt := range tests {
		reason, refs, ok := imageMatch("sha256:id", tt.tags, tt.labels, tt.targets)
		if reason != tt.wantReason || !reflect.DeepEqual(refs, tt.wantRefs) || ok != tt.wantOK {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q, %v)", tt.name, reason, refs, ok, tt.wantReason, tt.wantRefs, tt.wantOK)
		}
	}
}

func TestAllRefs(t *testing.T) {
	tests := []struct {
		tags []string
		want []string
	}{
		{[]string{"a:1", "a:latest"}, []string{"a:1", "a:latest"}},
		{[]string{"<none>:<none>"}, []string{"sha256:a"}},
		{nil, []string{"sha256:a"}},
	}
	for _, tt := range tests {
		if got := allRefs("sha256:a", tt.tags); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("allRefs(%q) = %q, want %q", tt.tags, got, tt.want)
		}
	}
}

// fixture: containers sharing images, a paused one, near-miss names, a
// shared base image (postgres) and an extra unrelated tag on the api image.
func planFixture() ([]container.Summary, []image.Summary, []volume.Volume) {
	containers := []container.Summary{
		// Matches two targets ("api" via a second name, and "jobotapi"): added once.
		{ID: "c1", Names: []string{"/jobotapi", "/api"}, State: "running", ImageID: "sha256:api"},
		// Shares c1's image: the image is added once.
		{ID: "c2", Names: []string{"/api"}, State: "paused", ImageID: "sha256:api"},
		{ID: "c3", Names: []string{"/jobotdb"}, State: "exited", ImageID: "sha256:pg"},
		{ID: "c4", Names: []string{"/jobotdb-backup"}, State: "running", ImageID: "sha256:pg"},
	}
	images := []image.Summary{
		{ID: "sha256:api", RepoTags: []string{"jobotapi:latest", "jobotapi:1.2", "registry.example/x:prod"}},
		{ID: "sha256:pg", RepoTags: []string{"postgres:18-alpine"}},
		{ID: "sha256:old", RepoTags: []string{"jobotapi-old:latest"}},
	}
	volumes := []volume.Volume{{Name: "jobot-db"}, {Name: "jobot-db-prod-snapshot"}}
	return containers, images, volumes
}

var wantFixtureContainers = []DockerContainer{
	{ID: "c1", State: "running", IsUp: true, Names: []string{"/jobotapi", "/api"}, ImageID: "sha256:api"},
	{ID: "c2", State: "paused", IsUp: true, IsPaused: true, Names: []string{"/api"}, ImageID: "sha256:api"},
	{ID: "c3", State: "exited", Names: []string{"/jobotdb"}, ImageID: "sha256:pg"},
}

func TestBuildPlan(t *testing.T) {
	cfg := CleanRoot{
		Containers: []string{"api", "jobotapi", "jobotdb"},
		Images:     []string{"jobotapi"},
		Volumes:    []string{"jobot-db"},
	}
	containers, images, volumes := planFixture()

	got := buildPlan(cfg, containers, images, volumes)

	// Default: containers' images are not removed, so postgres is kept, and
	// the "jobotapi" target removes only the jobotapi tags.
	want := Plan{
		Containers: wantFixtureContainers,
		Images: []DockerImage{
			// registry.example/x:prod doesn't match, so it stays, and so does the image.
			{ID: "sha256:api", Reason: "jobotapi:latest, jobotapi:1.2", Refs: []string{"jobotapi:latest", "jobotapi:1.2"}, Kept: []string{"registry.example/x:prod"}},
		},
		Volumes: []DockerVolume{{Name: "jobot-db"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildPlan:\n got %+v\nwant %+v", got, want)
	}
}

func TestBuildPlanRemoveContainerImages(t *testing.T) {
	cfg := CleanRoot{
		Containers:            []string{"api", "jobotapi", "jobotdb"},
		Images:                []string{"jobotapi"},
		RemoveContainerImages: true,
	}
	containers, images, volumes := planFixture()

	got := buildPlan(cfg, containers, images, volumes)

	// Opted in: each targeted container's image is removed whole (all tags),
	// including the shared postgres image, and the images: target adds nothing new.
	want := Plan{
		Containers: wantFixtureContainers,
		Images: []DockerImage{
			{ID: "sha256:api", Reason: inferredReason, Refs: []string{"jobotapi:latest", "jobotapi:1.2", "registry.example/x:prod"}},
			{ID: "sha256:pg", Reason: inferredReason, Refs: []string{"postgres:18-alpine"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildPlan:\n got %+v\nwant %+v", got, want)
	}
}

func TestBuildPlanEmptyConfigSelectsNothing(t *testing.T) {
	containers, images, volumes := planFixture()
	got := buildPlan(CleanRoot{RemoveContainerImages: true}, containers, images, volumes)
	if !reflect.DeepEqual(got, Plan{}) || !got.IsEmpty() {
		t.Errorf("got %+v, want empty plan", got)
	}
}

func TestContainerName(t *testing.T) {
	for _, tt := range []struct {
		names []string
		want  string
	}{
		{[]string{"/jobotapi"}, "jobotapi"},
		{[]string{"/jobotapi", "/api"}, "jobotapi, api"},
		{nil, ""},
	} {
		if got := (DockerContainer{Names: tt.names}).Name(); got != tt.want {
			t.Errorf("Name(%q) = %q, want %q", tt.names, got, tt.want)
		}
	}
}

func TestBuildPlanRemovesChildImagesFirst(t *testing.T) {
	// base <- mid <- leaf (leaf is built on mid, which is built on base),
	// listed parent-first, as Docker may list them, plus an unrelated image.
	images := []image.Summary{
		{ID: "sha256:base", RepoTags: []string{"jobot-base:1"}},
		{ID: "sha256:other", RepoTags: []string{"jobot-other:1"}},
		{ID: "sha256:mid", ParentID: "sha256:base", RepoTags: []string{"jobot-mid:1"}},
		{ID: "sha256:leaf", ParentID: "sha256:mid", RepoTags: []string{"jobot-leaf:1"}},
	}
	got := buildPlan(CleanRoot{Images: []string{"jobot-*"}}, nil, images, nil)

	var order []string
	for _, img := range got.Images {
		order = append(order, img.ID)
	}
	// Deepest first; images with no parent keep their listed order.
	want := []string{"sha256:leaf", "sha256:mid", "sha256:base", "sha256:other"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
}

func TestSortChildrenFirstSurvivesParentCycle(t *testing.T) {
	images := []DockerImage{{ID: "a"}, {ID: "b"}}
	sortChildrenFirst(images, map[string]string{"a": "b", "b": "a"}) // must terminate
	if len(images) != 2 {
		t.Fatalf("lost images: %+v", images)
	}
}
