package docker

import (
	"context"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// ContainerInspect returns the Docker inspect response for this environment's
// container via the official Docker client.
func (e *Environment) ContainerInspect(ctx context.Context) (container.InspectResponse, error) {
	res, err := e.client.ContainerInspect(ctx, e.Id, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, err
	}
	return res.Container, nil
}
