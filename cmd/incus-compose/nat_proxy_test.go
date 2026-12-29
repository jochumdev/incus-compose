package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/shared"
)

// TestE2ENatProxy verifies that published ports create NAT proxy devices
// with the correct configuration (nat=true, wildcard connect address).
func TestE2ENATProxy(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "with-ports", "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	tests := []e2eTest{
		{
			name:            "up",
			args:            []string{"-f", compose, "up", "--detach"},
			snapshotList:    true,
			snapStripHealth: true,
		},
	}

	runE2ETests(ctx, t, pn, tests)

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)
	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-nat-1", nil)
	require.NoError(t, err)

	proxyDev, ok := inst.Devices["proxy-tcp-8081"]
	require.True(t, ok, "proxy-tcp-8081 device should exist")
	assert.Equal(t, "proxy", proxyDev["type"])
	assert.Equal(t, "true", proxyDev["nat"])
	assert.Equal(t, "tcp:0.0.0.0:8081", proxyDev["listen"])
	assert.Equal(t, "tcp:0.0.0.0:80", proxyDev["connect"])

	assert.Equal(t, map[string]string{
		"type":    "proxy",
		"listen":  "tcp:[::]:8081",
		"connect": "tcp:[::]:80",
		"nat":     "true",
	}, inst.Devices["proxy-tcp-8081-v6"])
}

// TestE2ENATProxyWithoutHostPort verifies that the IPv4 and IPv6 devices of a
// NAT port without a host port listen on the one claimed number.
func TestE2ENATProxyWithoutHostPort(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - target: "80"
        x-incus-compose:
          nat: true
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	port, ok := strings.CutPrefix(inst.Devices["proxy-tcp-auto-80"]["listen"], "tcp:0.0.0.0:")
	require.True(t, ok, "proxy-tcp-auto-80 device should exist")
	assert.Equal(t, "tcp:[::]:"+port, inst.Devices["proxy-tcp-auto-80-v6"]["listen"])
}

// TestE2ENATProxyNoIPv6 verifies that a service whose NIC has no IPv6 address
// starts with the IPv4 NAT device alone.
func TestE2ENATProxyNoIPv6(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - published: "18371"
        target: "80"
        x-incus-compose:
          nat: true
    networks:
      frontend:
        x-incus:
          ipv6.address: none

networks:
  frontend:
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	assert.Contains(t, inst.Devices, "proxy-tcp-18371")
	assert.NotContains(t, inst.Devices, "proxy-tcp-18371-v6")
}

func TestE2ENATProxyWithPort(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - published: "8080"
        target: "80"
        x-incus-compose:
          nat: true
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	proxy, ok := inst.Devices["proxy-tcp-8080"]
	require.True(t, ok, "proxy-tcp-8080 device should exist")
	assert.Contains(t, proxy["connect"], "0.0.0.0:80")
	assert.Equal(t, "true", proxy["nat"])
}

func TestE2ENATProxyWithPortAndStaticIP(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)
	testlib.SkipNoExtension(t, shared.Incus73Extension, "nat tests with static ip require at least incus 7.3 or 7.0.2 LTS")

	ctx := t.Context()
	pn := t.Name()

	// Created ahead of `up` to query the result; a NAT port needs bridge, so
	// the project must not be created under features.networks.
	c := projectClient(ctx, t, pn, client.EnsureProjectWithCreate(), client.EnsureProjectWithNetworkDriver("bridge"))
	conn, err := c.Connection()
	require.NoError(t, err)

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - published: "8080"
        target: "80"
        x-incus-compose:
          nat: true
    networks:
      frontend:
        ipv4_address: 10.131.245.2/24

networks:
  frontend:
    x-incus:
      ipv4.address: 10.131.245.1/24
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	proxy, ok := inst.Devices["proxy-tcp-8080"]
	require.True(t, ok, "proxy-8080 device should exist")
	assert.Contains(t, proxy["connect"], "10.131.245.2:80")
	assert.Equal(t, "true", proxy["nat"])
}

// TestE2ERawNATProxy verifies that a proxy device under x-incus-compose.devices
// reaches Incus with exactly the declared keys.
func TestE2ERawNATProxy(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	// Created ahead of `up`: a NAT proxy needs a bridge, and raw devices do
	// not select the network driver.
	c := projectClient(ctx, t, pn, client.EnsureProjectWithCreate(), client.EnsureProjectWithNetworkDriver("bridge"))
	conn, err := c.Connection()
	require.NoError(t, err)

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    x-incus-compose:
      devices:
        proxy-80:
          type: proxy
          listen: tcp:0.0.0.0:18370
          connect: tcp:0.0.0.0:80
          nat: "true"
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	inst, _, err := conn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"type":    "proxy",
		"listen":  "tcp:0.0.0.0:18370",
		"connect": "tcp:0.0.0.0:80",
		"nat":     "true",
	}, inst.Devices["proxy-80"])
}

// TestE2ENATProxyNoIPv6Macvlan verifies that a macvlan NIC, which NAT cannot
// use, does not bring the IPv6 device back.
func TestE2ENATProxyNoIPv6Macvlan(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	networks, err := conn.GetNetworks(ctx, incusApi.ProjectDefaultName)
	require.NoError(t, err)

	i := slices.IndexFunc(networks, func(n incusApi.Network) bool {
		return n.Managed && n.Type == "bridge" && !strings.HasPrefix(n.Name, "ic-")
	})
	if i < 0 {
		t.Skip("no managed bridge in the default project to parent a macvlan network")
	}

	netName := fmt.Sprintf("icmv%x", time.Now().UnixNano()&0xffffffff)
	require.NoError(t, conn.CreateNetwork(ctx, incusApi.ProjectDefaultName, incusApi.NetworksPost{
		Name:       netName,
		Type:       "macvlan",
		NetworkPut: incusApi.NetworkPut{Config: map[string]string{"parent": networks[i].Name}},
	}, nil))
	// Registered ahead of CleanupCompose, so it runs once the project is gone.
	t.Cleanup(func() {
		err := conn.DeleteNetwork(context.Background(), incusApi.ProjectDefaultName, netName)
		if err != nil {
			t.Errorf("deleting network %s: %v", netName, err)
		}
	})

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - published: "18378"
        target: "80"
        x-incus-compose:
          nat: true
    networks:
      frontend:
        x-incus:
          ipv6.address: none
      lan:

networks:
  frontend:
  lan:
    external: true
    name: ` + netName + `
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)
	projectConn, err := c.Connection()
	require.NoError(t, err)

	inst, _, err := projectConn.GetInstance(ctx, c.IncusProject(), "web-1", nil)
	require.NoError(t, err)

	assert.Contains(t, inst.Devices, "proxy-tcp-18378")
	assert.NotContains(t, inst.Devices, "proxy-tcp-18378-v6")
}
