package client

import (
	"context"
	"fmt"
	"hash/fnv"
	"net"
	"strconv"
	"strings"
	"sync"
)

// portClaims records the host ports in use by proxy devices, keyed
// "<proto>/<port>": incus holds the last listing from Incus, claimed holds
// ports handed out or reserved by this process, and blocked holds ports found
// taken outside Incus at start. The listen address is ignored, as 0.0.0.0
// clashes with every other.
type portClaims struct {
	mu      sync.Mutex
	loaded  bool
	incus   map[string]struct{}
	claimed map[string]struct{}
	blocked map[string]struct{}
}

// ClaimPort picks a host port in rng that no proxy device the certificate can
// see listens on for proto, and no earlier claim of this process returned.
// The walk starts at a point seed decides, so a recreated instance usually
// gets its old port back. A range starting at 0, reversed or past 65535 is
// an error.
func (c *GlobalClient) ClaimPort(ctx context.Context, proto string, rng [2]uint32, seed string) (uint32, error) {
	if rng[0] == 0 || rng[0] > rng[1] || rng[1] > 65535 {
		return 0, fmt.Errorf("bad host port range %d-%d", rng[0], rng[1])
	}

	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	if !c.ports.loaded {
		conn, err := c.Connection()
		if err != nil {
			return 0, err
		}

		// A restricted certificate is not refused here: incusd drops the
		// instances it may not view, so the others stay invisible until a
		// start fails on one.
		instances, err := conn.GetInstancesAllProjects(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("listing used host ports: %w", err)
		}

		incusUsed := make(map[string]struct{})
		for _, inst := range instances {
			for _, device := range inst.ExpandedDevices {
				if device["type"] != InstanceDeviceTypeProxy {
					continue
				}

				// bind=instance/guest/container listens inside the instance, not on the host.
				if device["bind"] != "" && device["bind"] != "host" {
					continue
				}

				addUsedPorts(incusUsed, device["listen"])
			}
		}

		c.ports.incus = incusUsed
		c.ports.loaded = true
	}

	port, ok := nextFreePort(proto, rng, seed, c.ports.incus, c.ports.claimed, c.ports.blocked)
	if !ok {
		return 0, fmt.Errorf("no free %s host port in %d-%d", proto, rng[0], rng[1])
	}

	if c.ports.claimed == nil {
		c.ports.claimed = make(map[string]struct{})
	}

	c.ports.claimed[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}

	return port, nil
}

// markPortUsed records a port found taken at start, so no later claim of this
// process returns it, even when the listing ClaimPort loads did not show it.
func (c *GlobalClient) markPortUsed(proto string, port uint32) {
	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	if c.ports.blocked == nil {
		c.ports.blocked = make(map[string]struct{})
	}

	c.ports.blocked[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}
}

// reservePort records a fixed host port an instance is about to create, so a
// concurrent or later ClaimPort in the same process skips it.
func (c *GlobalClient) reservePort(proto string, port uint32) {
	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	if c.ports.claimed == nil {
		c.ports.claimed = make(map[string]struct{})
	}

	c.ports.claimed[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}
}

// releasePort drops a port reserved or claimed in this process after the
// create or patch that asked for it failed.
func (c *GlobalClient) releasePort(proto string, port uint32) {
	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	delete(c.ports.claimed, fmt.Sprintf("%s/%d", proto, port))
}

// releaseInstancePorts drops a deleted instance's host proxy ports from this
// process's claims and marks the Incus snapshot stale so the next ClaimPort
// sees freed ports (for example during a rolling update).
func (c *GlobalClient) releaseInstancePorts(devices map[string]map[string]string) {
	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	if len(c.ports.claimed) > 0 {
		freed := map[string]struct{}{}
		for _, device := range devices {
			if device["type"] != InstanceDeviceTypeProxy {
				continue
			}

			if device["bind"] != "" && device["bind"] != "host" {
				continue
			}

			addUsedPorts(freed, device["listen"])
		}

		for key := range freed {
			delete(c.ports.claimed, key)
		}
	}

	c.ports.loaded = false
}

// addUsedPorts records the ports of a proxy listen address such as
// "tcp:0.0.0.0:8080" or "tcp:[::]:8000-8010,9000".
func addUsedPorts(used map[string]struct{}, listen string) {
	proto, addr, ok := strings.Cut(listen, ":")
	if !ok {
		return
	}

	_, ports, err := net.SplitHostPort(addr)
	if err != nil {
		return
	}

	for part := range strings.SplitSeq(ports, ",") {
		first, last, isRange := strings.Cut(part, "-")
		lo, err := strconv.ParseUint(first, 10, 16)
		if err != nil {
			continue
		}

		hi := lo
		if isRange {
			hi, err = strconv.ParseUint(last, 10, 16)
			if err != nil {
				continue
			}
		}

		for port := lo; port <= hi; port++ {
			used[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}
		}
	}
}

// nextFreePort walks rng upward from the point seed hashes to, wrapping at
// the top, and returns the first port none of used holds for proto.
func nextFreePort(proto string, rng [2]uint32, seed string, used ...map[string]struct{}) (uint32, bool) {
	size := rng[1] - rng[0] + 1

	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	start := h.Sum32() % size

	for i := range size {
		port := rng[0] + (start+i)%size
		key := fmt.Sprintf("%s/%d", proto, port)
		taken := false
		for _, set := range used {
			_, taken = set[key]
			if taken {
				break
			}
		}

		if !taken {
			return port, true
		}
	}

	return 0, false
}
