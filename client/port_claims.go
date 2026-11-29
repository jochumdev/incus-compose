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
// "<proto>/<port>": those Incus reported when first asked and those handed out
// since. The listen address is ignored, as 0.0.0.0 clashes with every other.
type portClaims struct {
	mu     sync.Mutex
	loaded bool
	used   map[string]struct{}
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

		if c.ports.used == nil {
			c.ports.used = make(map[string]struct{})
		}

		for _, inst := range instances {
			for _, device := range inst.ExpandedDevices {
				if device["type"] == InstanceDeviceTypeProxy {
					addUsedPorts(c.ports.used, device["listen"])
				}
			}
		}

		c.ports.loaded = true
	}

	port, ok := nextFreePort(c.ports.used, proto, rng, seed)
	if !ok {
		return 0, fmt.Errorf("no free %s host port in %d-%d", proto, rng[0], rng[1])
	}

	c.ports.used[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}

	return port, nil
}

// markPortUsed records a port found taken at start, so no later claim of this
// process returns it, even when the listing ClaimPort loads did not show it.
func (c *GlobalClient) markPortUsed(proto string, port uint32) {
	c.ports.mu.Lock()
	defer c.ports.mu.Unlock()

	if c.ports.used == nil {
		c.ports.used = make(map[string]struct{})
	}

	c.ports.used[fmt.Sprintf("%s/%d", proto, port)] = struct{}{}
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
// the top, and returns the first port used does not hold for proto.
func nextFreePort(used map[string]struct{}, proto string, rng [2]uint32, seed string) (uint32, bool) {
	size := rng[1] - rng[0] + 1

	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	start := h.Sum32() % size

	for i := range size {
		port := rng[0] + (start+i)%size
		_, taken := used[fmt.Sprintf("%s/%d", proto, port)]
		if !taken {
			return port, true
		}
	}

	return 0, false
}
