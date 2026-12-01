package main

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// How an instance maps to Docker objects (talking to the Docker Engine API
// directly; no docker CLI, no Compose):
//
//	network    orch-<instance>       one per instance, own /28 subnet
//	container  orch-<instance>-app   the application
//	volume     orch-<instance>-data  the tenant's data (if the app has any)
//
// Traefik is attached to every instance network, because it must reach the
// application. Nothing else is: instances cannot reach each other, the
// orchestrator or its database.

const labelInstance = "orchestrator.instance" // which instance an object belongs to

// Docker is the container engine as the orchestrator uses it. Every
// operation can be repeated safely after a crash: it finishes the job
// instead of failing or doing it twice.
type Docker struct {
	cli   *client.Client
	proxy string // name of the Traefik container

	// netMu makes network creation one at a time, so two instances starting
	// at the same moment cannot pick the same free subnet.
	netMu sync.Mutex
}

func NewDocker(proxy string) (*Docker, error) {
	cli, err := client.New(client.FromEnv) // the local socket by default
	if err != nil {
		return nil, err
	}
	return &Docker{cli: cli, proxy: proxy}, nil
}

func (d *Docker) Close() error { return d.cli.Close() }

// ContainerName is also how Traefik reaches the application.
func ContainerName(instance string) string { return "orch-" + instance + "-app" }

func networkName(instance string) string { return "orch-" + instance }

func volumeName(instance string) string { return "orch-" + instance + "-data" }

// Up creates network, volume and container and starts the application.
func (d *Docker) Up(ctx context.Context, name string, app App, env map[string]string) error {
	if err := d.ensureNetwork(ctx, name); err != nil {
		return fmt.Errorf("network: %w", err)
	}

	var mounts []mount.Mount
	if app.DataPath != "" {
		// Creating an existing volume returns it: old data is found again.
		_, err := d.cli.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name: volumeName(name), Labels: map[string]string{labelInstance: name},
		})
		if err != nil {
			return fmt.Errorf("volume: %w", err)
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: volumeName(name), Target: app.DataPath})
	}

	if _, err := d.cli.ImageInspect(ctx, app.Image); cerrdefs.IsNotFound(err) {
		pull, err := d.cli.ImagePull(ctx, app.Image, client.ImagePullOptions{})
		if err != nil {
			return fmt.Errorf("image %s: %w", app.Image, err)
		}
		err = pull.Wait(ctx)
		pull.Close()
		if err != nil {
			return fmt.Errorf("image %s: %w", app.Image, err)
		}
	}

	// A container left over from an interrupted attempt would clash by name.
	if err := d.removeContainer(ctx, name); err != nil {
		return err
	}

	var envList []string
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	created, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: ContainerName(name),
		Config: &container.Config{
			Image:  app.Image,
			Cmd:    app.Command,
			Env:    envList,
			Labels: map[string]string{labelInstance: name},
		},
		HostConfig: &container.HostConfig{
			Mounts:    mounts,
			Resources: container.Resources{Memory: app.MemoryMB * 1024 * 1024},
			// Docker itself starts the container again after a reboot.
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			SecurityOpt:   []string{"no-new-privileges:true"},
		},
		// No ports are published on the host. Traefik reaches the container
		// through the instance network.
		NetworkingConfig: &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{networkName(name): {}},
		},
	})
	if err != nil {
		return fmt.Errorf("create container: %w", err)
	}
	if _, err := d.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	return d.checkAlive(ctx, created.ID)
}

// checkAlive waits a moment and reports an application that has already
// crashed, with the end of its log. It does not tell whether the
// application is ready to answer requests.
func (d *Docker) checkAlive(ctx context.Context, id string) error {
	select {
	case <-time.After(3 * time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}
	res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	s := res.Container.State
	if s.Running && !s.Restarting && res.Container.RestartCount == 0 {
		return nil
	}
	return fmt.Errorf("the application exited (code %d)%s", s.ExitCode, d.logTail(ctx, id))
}

func (d *Docker) logTail(ctx context.Context, id string) string {
	logs, err := d.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "5"})
	if err != nil {
		return ""
	}
	defer logs.Close()
	var out bytes.Buffer
	// Docker interleaves stdout and stderr in one framed stream; StdCopy unpacks it.
	if _, err := stdcopy.StdCopy(&out, &out, logs); err != nil || out.Len() == 0 {
		return ""
	}
	return ": " + strings.TrimSpace(out.String())
}

// Serving reports whether the application is running and Traefik can reach
// it. Both can be lost without the orchestrator taking part: a host restart
// stops the container, and recreating Traefik drops its attachments to the
// instance networks.
func (d *Docker) Serving(ctx context.Context, name string) (bool, error) {
	c, err := d.cli.ContainerInspect(ctx, ContainerName(name), client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !c.Container.State.Running {
		return false, nil
	}
	n, err := d.cli.NetworkInspect(ctx, networkName(name), client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, endpoint := range n.Network.Containers {
		if endpoint.Name == d.proxy {
			return true, nil
		}
	}
	return false, nil
}

// ensureNetwork creates the instance network if needed and attaches Traefik.
func (d *Docker) ensureNetwork(ctx context.Context, name string) error {
	d.netMu.Lock()
	defer d.netMu.Unlock()

	found, err := d.cli.NetworkInspect(ctx, networkName(name), client.NetworkInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		subnet, err := d.pickSubnet(ctx)
		if err != nil {
			return err
		}
		_, err = d.cli.NetworkCreate(ctx, networkName(name), client.NetworkCreateOptions{
			Driver: "bridge",
			IPAM:   &network.IPAM{Config: []network.IPAMConfig{{Subnet: subnet}}},
			Labels: map[string]string{labelInstance: name},
		})
		if err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		for _, endpoint := range found.Network.Containers {
			if endpoint.Name == d.proxy {
				return nil // already attached
			}
		}
	}
	_, err = d.cli.NetworkConnect(ctx, networkName(name), client.NetworkConnectOptions{Container: d.proxy})
	return err
}

// subnetPool is where instance networks get their addresses. Docker's own
// default pools run out after about thirty networks (measured on the test
// host), so the orchestrator hands out small /28 subnets itself: 4096 of
// them fit into this range.
var subnetPool = netip.MustParsePrefix("10.210.0.0/16")

// pickSubnet returns the first /28 of the pool that no Docker network uses.
func (d *Docker) pickSubnet(ctx context.Context) (netip.Prefix, error) {
	all, err := d.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return netip.Prefix{}, err
	}
	var used []netip.Prefix
	for _, n := range all.Items {
		for _, cfg := range n.IPAM.Config {
			used = append(used, cfg.Subnet)
		}
	}
	return freeSubnet(used)
}

// freeSubnet walks the pool in steps of 16 addresses (one /28 each).
func freeSubnet(used []netip.Prefix) (netip.Prefix, error) {
	for i := 0; i < 4096; i++ {
		candidate := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 210, byte(i / 16), byte(i % 16 * 16)}), 28)
		if !slices.ContainsFunc(used, func(u netip.Prefix) bool { return u.IsValid() && u.Overlaps(candidate) }) {
			return candidate, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("no free subnet left in %s", subnetPool)
}

// Down removes the container and the network. With withData the volume,
// the tenant's data, goes too.
func (d *Docker) Down(ctx context.Context, name string, withData bool) error {
	if err := d.removeContainer(ctx, name); err != nil {
		return err
	}
	// The disconnect may fail when already done; removing the network
	// below reports the real problems.
	d.cli.NetworkDisconnect(ctx, networkName(name), client.NetworkDisconnectOptions{Container: d.proxy, Force: true})
	if _, err := d.cli.NetworkRemove(ctx, networkName(name), client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove network: %w", err)
	}
	if withData {
		if _, err := d.cli.VolumeRemove(ctx, volumeName(name), client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove volume: %w", err)
		}
	}
	return nil
}

func (d *Docker) removeContainer(ctx context.Context, name string) error {
	grace := 10 // seconds to shut down cleanly
	d.cli.ContainerStop(ctx, ContainerName(name), client.ContainerStopOptions{Timeout: &grace})
	_, err := d.cli.ContainerRemove(ctx, ContainerName(name), client.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container: %w", err)
	}
	return nil
}
