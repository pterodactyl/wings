package environment

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"emperror.dev/errors"
	"github.com/apex/log"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/pterodactyl/wings/config"
)

var dockerClient = sync.OnceValues(func() (*client.Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, errors.Wrap(err, "environment/docker: could not create client")
	}
	return cli, nil
})

// Docker returns a docker client to be used throughout the codebase. Once a
// client has been created it will be returned for all subsequent calls to this
// function.
func Docker() (*client.Client, error) {
	return dockerClient()
}

// ConfigureDocker configures the required network for the docker environment.
func ConfigureDocker(ctx context.Context) error {
	cli, err := Docker()
	if err != nil {
		return err
	}

	nw := config.Get().Docker.Network
	inspect, err := cli.NetworkInspect(ctx, nw.Name, client.NetworkInspectOptions{})
	if err != nil {
		if !cerrdefs.IsNotFound(err) {
			return err
		}

		log.Info("creating missing pterodactyl0 interface, this could take a few seconds...")
		if err := createDockerNetwork(ctx, cli); err != nil {
			return err
		}
		inspect, err = cli.NetworkInspect(ctx, nw.Name, client.NetworkInspectOptions{})
		if err != nil {
			return err
		}
	}
	resource := inspect.Network

	config.Update(func(c *config.Configuration) {
		c.Docker.Network.Driver = resource.Driver
		switch c.Docker.Network.Driver {
		case "host":
			c.Docker.Network.Interface = "127.0.0.1"
			c.Docker.Network.ISPN = false
		case "overlay", "weavemesh":
			c.Docker.Network.Interface = ""
			c.Docker.Network.ISPN = true
		default:
			c.Docker.Network.ISPN = false
		}
	})
	return nil
}

func ipamConfig(subnet, gateway string) (network.IPAMConfig, error) {
	var cfg network.IPAMConfig
	prefix, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil {
		return cfg, errors.Wrapf(err, "invalid subnet %q", subnet)
	}
	cfg.Subnet = prefix
	if gw := strings.TrimSpace(gateway); gw != "" {
		addr, err := netip.ParseAddr(gw)
		if err != nil {
			return cfg, errors.Wrapf(err, "invalid gateway %q", gateway)
		}
		cfg.Gateway = addr
	}
	return cfg, nil
}

// Creates a new network on the machine if one does not exist already.
func createDockerNetwork(ctx context.Context, cli *client.Client) error {
	nw := config.Get().Docker.Network
	enableIPv6 := true
	var ipamConfigs []network.IPAMConfig
	if nw.Interfaces.V4.Subnet != "" {
		cfg, err := ipamConfig(nw.Interfaces.V4.Subnet, nw.Interfaces.V4.Gateway)
		if err != nil {
			return err
		}
		ipamConfigs = append(ipamConfigs, cfg)
	}
	if nw.Interfaces.V6.Subnet != "" {
		cfg, err := ipamConfig(nw.Interfaces.V6.Subnet, nw.Interfaces.V6.Gateway)
		if err != nil {
			return err
		}
		ipamConfigs = append(ipamConfigs, cfg)
	}

	_, err := cli.NetworkCreate(ctx, nw.Name, client.NetworkCreateOptions{
		Driver:     nw.Driver,
		EnableIPv6: &enableIPv6,
		Internal:   nw.IsInternal,
		IPAM: &network.IPAM{
			Config: ipamConfigs,
		},
		Options: map[string]string{
			"encryption": "false",
			"com.docker.network.bridge.default_bridge":       "false",
			"com.docker.network.bridge.enable_icc":           strconv.FormatBool(nw.EnableICC),
			"com.docker.network.bridge.enable_ip_masquerade": "true",
			"com.docker.network.bridge.host_binding_ipv4":    "0.0.0.0",
			"com.docker.network.bridge.name":                 "pterodactyl0",
			"com.docker.network.driver.mtu":                  strconv.FormatInt(nw.NetworkMTU, 10),
		},
	})
	if err != nil {
		return err
	}
	if nw.Driver != "host" && nw.Driver != "overlay" && nw.Driver != "weavemesh" {
		config.Update(func(c *config.Configuration) {
			c.Docker.Network.Interface = c.Docker.Network.Interfaces.V4.Gateway
		})
	}
	return nil
}
