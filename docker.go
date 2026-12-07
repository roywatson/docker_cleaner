package main

import (
	"context"
	"time"

	"github.com/moby/moby/client"
)

// dockerAPI is the subset of the Docker client this tool uses. *client.Client
// satisfies it; tests use a fake to exercise the error handling.
type dockerAPI interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
	VolumeList(ctx context.Context, options client.VolumeListOptions) (client.VolumeListResult, error)

	ContainerPause(ctx context.Context, containerID string, options client.ContainerPauseOptions) (client.ContainerPauseResult, error)
	ContainerUnpause(ctx context.Context, containerID string, options client.ContainerUnpauseOptions) (client.ContainerUnpauseResult, error)
	ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ImageRemove(ctx context.Context, imageID string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error)
	VolumeRemove(ctx context.Context, volumeID string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
}

var _ dockerAPI = (*client.Client)(nil)

// timeoutAPI gives every Docker call its own deadline, so a hung daemon
// can't block a run forever, yet a large stack (many containers, each with
// a stop grace period) can't run out of time partway through.
type timeoutAPI struct {
	api     dockerAPI
	timeout time.Duration
}

var _ dockerAPI = timeoutAPI{}

func (t timeoutAPI) ContainerList(ctx context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ContainerList(ctx, o)
}

func (t timeoutAPI) ImageList(ctx context.Context, o client.ImageListOptions) (client.ImageListResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ImageList(ctx, o)
}

func (t timeoutAPI) VolumeList(ctx context.Context, o client.VolumeListOptions) (client.VolumeListResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.VolumeList(ctx, o)
}

func (t timeoutAPI) ContainerPause(ctx context.Context, id string, o client.ContainerPauseOptions) (client.ContainerPauseResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ContainerPause(ctx, id, o)
}

func (t timeoutAPI) ContainerUnpause(ctx context.Context, id string, o client.ContainerUnpauseOptions) (client.ContainerUnpauseResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ContainerUnpause(ctx, id, o)
}

func (t timeoutAPI) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ContainerStop(ctx, id, o)
}

func (t timeoutAPI) ContainerRemove(ctx context.Context, id string, o client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ContainerRemove(ctx, id, o)
}

func (t timeoutAPI) ImageRemove(ctx context.Context, id string, o client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.ImageRemove(ctx, id, o)
}

func (t timeoutAPI) VolumeRemove(ctx context.Context, id string, o client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.api.VolumeRemove(ctx, id, o)
}
