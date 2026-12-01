package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNextFreePort(t *testing.T) {
	t.Parallel()

	// The seed hashes to 40008, one below the top of the range.
	rng := [2]uint32{40000, 40009}
	start, ok := nextFreePort("tcp", rng, "web-1/tcp/80")
	require.True(t, ok)
	require.Equal(t, uint32(40008), start)

	used := func(keys ...string) map[string]struct{} {
		m := map[string]struct{}{}
		for _, k := range keys {
			m[k] = struct{}{}
		}
		return m
	}

	t.Run("the seed decides the start", func(t *testing.T) {
		t.Parallel()
		again, _ := nextFreePort("tcp", rng, "web-1/tcp/80")
		other, _ := nextFreePort("tcp", rng, "web-2/tcp/80")
		assert.Equal(t, start, again)
		assert.NotEqual(t, start, other)
	})

	t.Run("a used port is skipped", func(t *testing.T) {
		t.Parallel()
		port, ok := nextFreePort("tcp", rng, "web-1/tcp/80", used("tcp/40008"))
		assert.True(t, ok)
		assert.Equal(t, uint32(40009), port)
	})

	t.Run("the walk wraps at the top", func(t *testing.T) {
		t.Parallel()
		port, ok := nextFreePort("tcp", rng, "web-1/tcp/80", used("tcp/40008", "tcp/40009"))
		assert.True(t, ok)
		assert.Equal(t, rng[0], port)
	})

	t.Run("a single-port range", func(t *testing.T) {
		t.Parallel()
		port, ok := nextFreePort("tcp", [2]uint32{8080, 8080}, "web-1/tcp/80")
		assert.True(t, ok)
		assert.Equal(t, uint32(8080), port)
	})

	t.Run("a full range has no port", func(t *testing.T) {
		t.Parallel()
		_, ok := nextFreePort("tcp", [2]uint32{8080, 8081}, "web-1/tcp/80", used("tcp/8080", "tcp/8081"))
		assert.False(t, ok)
	})

	t.Run("tcp and udp are independent", func(t *testing.T) {
		t.Parallel()
		port, ok := nextFreePort("tcp", [2]uint32{8080, 8080}, "web-1/tcp/80", used("udp/8080"))
		assert.True(t, ok)
		assert.Equal(t, uint32(8080), port)
	})
}

func TestAddUsedPorts(t *testing.T) {
	t.Parallel()

	used := map[string]struct{}{}
	addUsedPorts(used, "tcp:0.0.0.0:8080")
	addUsedPorts(used, "udp:[::]:9000-9002,9010")
	addUsedPorts(used, "unix:/run/socket")

	assert.Equal(t, map[string]struct{}{
		"tcp/8080": {},
		"udp/9000": {},
		"udp/9001": {},
		"udp/9002": {},
		"udp/9010": {},
	}, used)
}

// A bad range is refused before anything is listed, so the client never
// connects here.
func TestClaimPortBadRange(t *testing.T) {
	t.Parallel()

	c := New(t.Context())
	for _, rng := range [][2]uint32{{0, 0}, {0, 10}, {9000, 8000}, {60000, 70000}} {
		_, err := c.ClaimPort(t.Context(), "tcp", rng, "web-1/tcp/80")
		require.ErrorContains(t, err, "bad host port range", "%v", rng)
	}
}

func TestClaimPortSkipsAMarkedPort(t *testing.T) {
	t.Parallel()

	// Loaded already, so ClaimPort asks Incus nothing; only the mark holds
	// the port, as for a taker the earlier listing did not show.
	gc := &GlobalClient{}
	gc.ports.loaded = true
	gc.markPortUsed("tcp", 40000)

	_, err := gc.ClaimPort(t.Context(), "tcp", [2]uint32{40000, 40000}, "web-1/proxy-tcp-auto-80")
	require.ErrorContains(t, err, "no free tcp host port in 40000-40000")

	port, err := gc.ClaimPort(t.Context(), "udp", [2]uint32{40000, 40000}, "web-1/proxy-udp-auto-80")
	require.NoError(t, err)
	assert.Equal(t, uint32(40000), port)
}

func TestPortClaimsReserveAndRelease(t *testing.T) {
	t.Parallel()

	gc := &GlobalClient{}
	gc.ports.loaded = true
	gc.reservePort("tcp", 8080)

	_, err := gc.ClaimPort(t.Context(), "tcp", [2]uint32{8080, 8080}, "api-1/proxy-tcp-auto-80")
	require.ErrorContains(t, err, "no free tcp host port in 8080-8080")

	gc.releasePort("tcp", 8080)

	port, err := gc.ClaimPort(t.Context(), "tcp", [2]uint32{8080, 8080}, "api-1/proxy-tcp-auto-80")
	require.NoError(t, err)
	assert.Equal(t, uint32(8080), port)
}

func TestReleaseInstancePorts(t *testing.T) {
	t.Parallel()

	gc := &GlobalClient{}
	gc.ports.loaded = true
	gc.ports.claimed = map[string]struct{}{
		"tcp/8000": {},
		"tcp/8001": {},
		"tcp/9000": {},
	}
	gc.markPortUsed("tcp", 8000)

	gc.releaseInstancePorts(map[string]map[string]string{
		"proxy-tcp-auto-80": {"type": "proxy", "listen": "tcp:0.0.0.0:8000"},
		"proxy-tcp-auto-81": {"type": "proxy", "listen": "tcp:0.0.0.0:8001"},
		"proxy-reverse":     {"type": "proxy", "bind": "instance", "listen": "tcp:127.0.0.1:9000"},
	})

	assert.False(t, gc.ports.loaded, "delete invalidates the Incus snapshot")
	assert.NotContains(t, gc.ports.claimed, "tcp/8000")
	assert.NotContains(t, gc.ports.claimed, "tcp/8001")
	assert.Contains(t, gc.ports.claimed, "tcp/9000", "instance-bound proxies do not release host claims")
	assert.Contains(t, gc.ports.blocked, "tcp/8000", "externally taken ports stay blocked")
}
