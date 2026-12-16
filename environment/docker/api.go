package docker

import (
	"context"

	"emperror.dev/errors"
	"github.com/containerd/errdefs/pkg/errhttp"
	"github.com/docker/docker/api/types/container"
)

// ContainerInspect returns the Docker inspect response for this environment's
// container via the official Docker client.
func (e *Environment) ContainerInspect(ctx context.Context) (container.InspectResponse, error) {
	return e.client.ContainerInspect(ctx, e.Id)
}

// httpStatusError keeps the original error message while matching the error
// class (not found, conflict, etc.) for the response status code.
type httpStatusError struct {
	err    error
	errdef error
}

func (e *httpStatusError) Error() string {
	return e.err.Error()
}

func (e *httpStatusError) Unwrap() error {
	return e.err
}

func (e *httpStatusError) Is(target error) bool {
	return errors.Is(e.errdef, target)
}

// statusError is the equivalent of the Docker client's own handling of error
// responses, so callers can use cerrdefs.IsNotFound and friends on the result.
func statusError(err error, statusCode int) error {
	if err == nil {
		return nil
	}
	return &httpStatusError{err: err, errdef: errhttp.ToNative(statusCode)}
}
