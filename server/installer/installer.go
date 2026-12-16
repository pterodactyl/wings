package installer

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server"
)

type Installer struct {
	server            *server.Server
	StartOnCompletion bool
}

type ServerDetails struct {
	UUID              string `json:"uuid"`
	StartOnCompletion bool   `json:"start_on_completion"`
}

// New validates the received data to ensure that all the required fields
// have been passed along in the request. This should be manually run before
// calling Execute().
func New(ctx context.Context, manager *server.Manager, details ServerDetails) (*Installer, error) {
	if u, err := uuid.Parse(details.UUID); err != nil || u.Version() != 4 {
		return nil, NewValidationError("uuid provided was not in a valid format")
	}

	c, err := manager.Client().GetServerConfiguration(ctx, details.UUID)
	if err != nil {
		if !remote.IsRequestError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("installer: could not get server configuration from remote API: %w", err)
	}

	// Create a new server instance using the configuration we wrote to the disk
	// so that everything gets instantiated correctly on the struct.
	s, err := manager.InitServer(details.UUID, c)
	if err != nil {
		return nil, fmt.Errorf("installer: could not init server instance: %w", err)
	}
	i := Installer{server: s, StartOnCompletion: details.StartOnCompletion}
	return &i, nil
}

// Server returns the server instance.
func (i *Installer) Server() *server.Server {
	return i.server
}
