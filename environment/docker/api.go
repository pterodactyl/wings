package docker

import (
	"context"

	"github.com/docker/docker/api/types/container"
)

// ContainerInspect returns the Docker inspect response for this environment's
// container via the official Docker client.
func (e *Environment) ContainerInspect(ctx context.Context) (container.InspectResponse, error) {
	return e.client.ContainerInspect(ctx, e.Id)
}
