package main

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/shared"
)

// portDevices is what `up` leaves on an instance publishing 8080:80,
// 8443:443/udp and 9090:80, next to devices port has no business matching.
var portDevices = map[string]map[string]string{
	"eth0": {
		"type":    "nic",
		"network": "portproject-default",
	},
	"proxy-8080": {
		"type":    "proxy",
		"listen":  "tcp:0.0.0.0:8080",
		"connect": "tcp:127.0.0.1:80",
	},
	"proxy-8081": {
		"type":    "proxy",
		"listen":  "tcp:0.0.0.0:8081",
		"connect": "tcp:0.0.0.0:80",
		"nat":     "true",
	},
	"proxy-8443": {
		"type":    "proxy",
		"listen":  "udp:127.0.0.1:8443",
		"connect": "udp:127.0.0.1:443",
	},
	"proxy-8666": {
		"type":    "proxy",
		"listen":  "tcp:[fd42::1]:8666",
		"connect": "tcp:[::1]:666",
	},
	"proxy-reverse": {
		"type":    "proxy",
		"bind":    "instance",
		"listen":  "tcp:127.0.0.1:9000",
		"connect": "tcp:127.0.0.1:9000",
	},
}

func TestPublishedPort(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		port     string
		want     string
	}{
		{name: "two devices publish 80, the lowest device name wins", protocol: "tcp", port: "80", want: "0.0.0.0:8080"},
		{name: "udp is a port of its own", protocol: "udp", port: "443", want: "127.0.0.1:8443"},
		{name: "an IPv6 binding keeps its brackets", protocol: "tcp", port: "666", want: "[fd42::1]:8666"},
		{name: "the protocol has to match", protocol: "udp", port: "80"},
		{name: "an unpublished port is not found", protocol: "tcp", port: "8080"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listen, ok := publishedPort(portDevices, tt.protocol, tt.port)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, listen)
		})
	}
}

func TestPublishedPortNoDevices(t *testing.T) {
	listen, ok := publishedPort(nil, "tcp", "80")
	assert.False(t, ok)
	assert.Empty(t, listen)
	assert.Empty(t, proxyPorts(nil))
}

func TestProxyPorts(t *testing.T) {
	assert.Equal(t, []string{"80/tcp", "80/tcp", "443/udp", "666/tcp"}, proxyPorts(portDevices))
}

func TestPsPorts(t *testing.T) {
	assert.Equal(t, []string{
		"0.0.0.0:8080->80/tcp",
		"0.0.0.0:8081->80/tcp",
		"127.0.0.1:8443->443/udp",
		"[fd42::1]:8666->666/tcp",
	}, psPorts(portDevices))
	assert.Empty(t, psPorts(nil))
}

// TestE2EPort asks for the host side of a plain and of a NAT proxy, then for a
// port that is not published. The ports are the test's own: `with-ports` binds
// 8080/8081 on the host and TestE2ENATProxy runs in parallel with this one.
func TestE2EPort(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
    ports:
      - "18080:80"
      - "18053:53/udp"

  web-nat:
    image: docker.io/alpine:edge
    ports:
      - published: "18081"
        target: "80"
        x-incus-compose:
          nat: true
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	tests := []struct {
		name    string
		flags   []string
		service string
		port    string
		want    string
	}{
		{name: "a published port", service: "web", port: "80", want: "0.0.0.0:18080"},
		{name: "a nat published port", service: "web-nat", port: "80", want: "0.0.0.0:18081"},
		{name: "udp is a port of its own", flags: []string{"--protocol", "udp"}, service: "web", port: "53", want: "0.0.0.0:18053"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-f", compose, "port"}, tt.flags...)
			args = append(args, tt.service, tt.port)

			stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, args...)
			require.NoError(t, err)
			assert.Equal(t, tt.want, strings.TrimSpace(stdout))
		})
	}

	t.Run("the tcp port is not the udp one", func(t *testing.T) {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "port", "web", "53")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "53/udp", "the error names the ports the instance does have")
	})

	t.Run("a stopped instance answers too", func(t *testing.T) {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "stop", "web")
		require.NoError(t, err)

		stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "port", "web", "80")
		require.NoError(t, err)
		assert.Equal(t, "0.0.0.0:18080", strings.TrimSpace(stdout))
	})
}

// TestE2EPortForward checks the incus command line port-forward hands off,
// which is all of it that is ours - the rest is `incus port-forward`. The
// service publishes nothing, which is the case port-forward exists for.
func TestE2EPortForward(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)
	testlib.SkipNoExtension(t, shared.Incus73Extension, "port-forward tests require at least incus 7.3 or 7.0.2 LTS")

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "a listen port of its own", args: []string{"80", "18080"}, want: "port-forward web-1 80 18080"},
		{name: "no listen port listens on the target port", args: []string{"80"}, want: "port-forward web-1 80 80"},
		{name: "an address goes through verbatim", args: []string{"0.0.0.0:80", "[::1]:18080"}, want: "port-forward web-1 0.0.0.0:80 [::1]:18080"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-f", compose, "port-forward", "--dry-run", "web"}, tt.args...)

			stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, args...)
			require.NoError(t, err)

			execPath, cmdLine, ok := strings.Cut(strings.TrimSpace(stdout), " ")
			require.True(t, ok, "unexpected output: %q", stdout)
			assert.Equal(t, "incus", filepath.Base(execPath))
			assert.Equal(t, tt.want, cmdLine)
		})
	}
}

// TestE2EPortEphemeral publishes ports with no host side, and one with a host
// range, and checks each lands on a port of its range that a second `up`
// leaves alone.
func TestE2EPortEphemeral(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    ports:
      - "8888"
      - "3000-3001"
      - "19000-19002:81"

  replica:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    deploy:
      replicas: 2
    ports:
      - "8888"
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	port := func(args ...string) uint64 {
		t.Helper()
		stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose, "port"}, args...)...)
		require.NoError(t, err)

		host, p, err := net.SplitHostPort(strings.TrimSpace(stdout))
		require.NoError(t, err)
		assert.Equal(t, "0.0.0.0", host)

		n, err := strconv.ParseUint(p, 10, 16)
		require.NoError(t, err)
		return n
	}

	queries := [][]string{
		{"web", "8888"},
		{"web", "3000"},
		{"web", "3001"},
		{"web", "81"},
		{"--index", "0", "replica", "8888"},
		{"--index", "1", "replica", "8888"},
	}

	ports := make([]uint64, len(queries))
	for i, q := range queries {
		ports[i] = port(q...)
	}

	for i, p := range ports {
		if queries[i][1] == "81" {
			assert.True(t, p >= 19000 && p <= 19002, "81 is published inside its range, got %d", p)
			continue
		}

		assert.True(t, p >= 32768 && p <= 60999, "%v is published on an ephemeral port, got %d", queries[i], p)
	}

	assert.NotEqual(t, ports[4], ports[5], "two replicas get two ports")

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	again, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)
	assert.Equal(t, inst.CreatedAt, again.CreatedAt, "a second up must not recreate")
	assert.Equal(t, inst.Config[client.ConfigHashKey], again.Config[client.ConfigHashKey])

	for i, q := range queries {
		assert.Equal(t, ports[i], port(q...), "a second up keeps the port of %v", q)
	}

	stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "ps", "--format", "json")
	require.NoError(t, err)

	var entries []struct {
		IncusName string   `json:"incus_name"`
		Ports     []string `json:"ports"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &entries))

	var webPorts []string
	for _, e := range entries {
		if e.IncusName == "web-1" {
			webPorts = e.Ports
		}
	}

	assert.Contains(t, webPorts, "0.0.0.0:"+strconv.FormatUint(ports[0], 10)+"->8888/tcp", "ps shows the port `port` printed")
}

// TestE2EPortEphemeralClash takes a stopped instance's claimed host port with
// another project's fixed one, and checks its start moves to another port.
func TestE2EPortEphemeralClash(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	blocker := pn + "Blocker"

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    ports:
      - "8888"
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	port := func() string {
		t.Helper()
		stdout, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "port", "web", "8888")
		require.NoError(t, err)

		_, p, err := net.SplitHostPort(strings.TrimSpace(stdout))
		require.NoError(t, err)
		return p
	}

	taken := port()

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "stop")
	require.NoError(t, err)

	blockerDir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  blocker:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    ports:
      - "` + taken + `:80"
`,
	})
	blockerCompose := filepath.Join(blockerDir, "compose.yaml")

	testlib.CleanupCompose(t, blocker, "-f", blockerCompose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, blocker, "", nil, "-f", blockerCompose, "up", "--detach")
	require.NoError(t, err)

	_, stderr, err := testlib.RunComposeStderr(ctx, t, pn, "", nil, "-f", compose, "start")
	require.NoError(t, err)

	moved := port()
	assert.NotEqual(t, taken, moved, "the start moves off the taken port")
	assert.Contains(t, stderr, "A published host port is taken")
	assert.Contains(t, stderr, "taken="+taken)
	assert.Contains(t, stderr, "port="+moved)

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)
	assert.Equal(t, "Running", inst.Status)
}
