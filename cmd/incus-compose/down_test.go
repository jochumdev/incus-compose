package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/shared"
)

func TestDownFlags(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		env         map[string]string
		wantErr     string
		wantRmi     string
		wantVolumes bool
		wantImages  bool
	}{
		{
			name:    "down --rmi without arg errors",
			args:    []string{"down", "--rmi"},
			wantErr: "flag needs an argument: --rmi",
		},
		{
			name:    "down --rmi with following flag errors",
			args:    []string{"down", "--rmi", "--volumes"},
			wantErr: `must be "local" or "all"`,
		},
		{
			name:    "down --rmi invalid errors",
			args:    []string{"down", "--rmi", "invalid"},
			wantErr: `must be "local" or "all"`,
		},
		{
			name:       "down --rmi local",
			args:       []string{"down", "--rmi", "local"},
			wantRmi:    "local",
			wantImages: true,
		},
		{
			name:       "down --rmi all",
			args:       []string{"down", "--rmi", "all"},
			wantRmi:    "all",
			wantImages: true,
		},
		{
			name:        "down --rmi local --volumes",
			args:        []string{"down", "--rmi", "local", "--volumes"},
			wantRmi:     "local",
			wantImages:  true,
			wantVolumes: true,
		},
		{
			name:        "down --volumes",
			args:        []string{"down", "--volumes"},
			wantVolumes: true,
		},
		{
			name:    "down with invalid INCUS_COMPOSE_DOWN_RMI errors",
			args:    []string{"down"},
			env:     map[string]string{"INCUS_COMPOSE_DOWN_RMI": "invalid"},
			wantErr: `must be "local" or "all"`,
		},
		{
			name:       "down with valid INCUS_COMPOSE_DOWN_RMI",
			args:       []string{"down"},
			env:        map[string]string{"INCUS_COMPOSE_DOWN_RMI": "local"},
			wantRmi:    "local",
			wantImages: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cmd := newDownCommand(&globalFlags{})
			var capturedRmi string
			var capturedVolumes bool
			var capturedImages bool

			cmd.Action = func(ctx context.Context, c *cli.Command) error {
				capturedRmi = c.String("rmi")
				capturedVolumes = c.Bool("volumes")
				capturedImages = c.Bool("images") || c.String("rmi") == "local" || c.String("rmi") == "all"
				return nil
			}

			err := cmd.Run(t.Context(), tt.args)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantRmi, capturedRmi)
			assert.Equal(t, tt.wantVolumes, capturedVolumes)
			assert.Equal(t, tt.wantImages, capturedImages)
		})
	}

	t.Run("down <service> --volumes flag parsing", func(t *testing.T) {
		cmd := newDownCommand(&globalFlags{})
		var capturedVolumes bool
		var capturedArgs []string

		cmd.Action = func(ctx context.Context, c *cli.Command) error {
			capturedVolumes = c.Bool("volumes")
			capturedArgs = c.StringArgs("service")
			return nil
		}

		err := cmd.Run(t.Context(), []string{"down", "app", "--volumes"})
		require.NoError(t, err)
		assert.True(t, capturedVolumes, "volumes flag should be true")
		assert.Equal(t, []string{"app"}, capturedArgs)
	})
}

// TestServiceArguments covers every command that documents services, since one
// that does not declare them silently acts on the whole project.
func TestServiceArguments(t *testing.T) {
	t.Parallel()

	tested := 0
	err := newRootCommand().Walk(func(cmd *cli.Command) error {
		if cmd.ArgsUsage != "[SERVICE...]" {
			return nil
		}

		tested++

		var services []string
		cmd.Before = nil
		cmd.Action = func(_ context.Context, c *cli.Command) error {
			services = c.StringArgs("service")
			return nil
		}

		require.NoError(t, cmd.Run(t.Context(), []string{cmd.Name, "web", "db"}))
		assert.Equal(t, []string{"web", "db"}, services, cmd.Name)

		return nil
	})
	require.NoError(t, err)
	assert.NotZero(t, tested)
}

// TestE2EDownServiceVolumes pins that down <service> --volumes deletes the service's volumes.
func TestE2EDownServiceVolumes(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "with-volume", "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	pc, err := gc.EnsureProject(pn)
	require.NoError(t, err)

	pool := pc.Config().DefaultStoragePool

	volumes := func() []string {
		t.Helper()

		out, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose,
			"incus", "storage", "volume", "list", pool, "--format=csv", "-c", "n")
		require.NoError(t, err)

		names := []string{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(line, "vol-") {
				names = append(names, line)
			}
		}

		return names
	}

	require.NotEmpty(t, volumes(), "volume should exist after up")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "app")
	require.NoError(t, err)
	assert.NotEmpty(t, volumes(), "volume should still exist after down without --volumes")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "app", "--volumes")
	require.NoError(t, err)

	assert.Empty(t, volumes(), "down <service> --volumes should delete the service's volume")
}

// TestE2EExternalVolume pins that an external volume must exist, is mounted
// under its own name, and survives down --volumes.
func TestE2EExternalVolume(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "with-external-volume", "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	// The Incus project does not exist before the first up, so the volume can
	// only be created after it.
	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.Error(t, err, "up must fail while the external volume is missing")

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	pc, err := gc.EnsureProject(pn)
	require.NoError(t, err)

	pool := pc.Config().DefaultStoragePool

	volumes := func() []string {
		t.Helper()

		out, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose,
			"incus", "storage", "volume", "list", pool, "type=custom", "--format=csv", "-c", "n")
		require.NoError(t, err)

		return strings.Split(strings.TrimSpace(out), "\n")
	}

	assert.NotContains(t, volumes(), "photos", "a failed up must not create the external volume")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose,
		"incus", "storage", "volume", "create", pool, "photos")
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	assert.NotContains(t, volumes(), "vol-photos", "an external volume must not get the vol- prefix")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "--volumes")
	require.NoError(t, err)

	assert.Contains(t, volumes(), "photos", "down --volumes must keep the external volume")
}

// TestE2EDownGoneExternalNetwork verifies down still plans and removes the
// project when an external network a service holds a static IP on has been
// deleted out of band, and that up then fails with the network not-found
// rather than the static IP message.
func TestE2EDownGoneExternalNetwork(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	netName := "ic-gone-" + strings.ToLower(shared.RandString(6))

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": fmt.Sprintf(`x-incus:
  features.networks: "false"

services:
  web:
    image: docker.io/library/busybox:1.37-glibc
    x-incus:
      oci.entrypoint: sh
    networks:
      ext:
        ipv4_address: 10.233.0.10

networks:
  ext:
    external: true
    name: %s
`, netName),
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	// The external network lives in the default project, outside incus-compose.
	require.NoError(t, conn.CreateNetwork(ctx, incusApi.ProjectDefaultName, incusApi.NetworksPost{
		Name: netName,
		Type: "bridge",
		NetworkPut: incusApi.NetworkPut{Config: map[string]string{
			"ipv4.address": "10.233.0.1/24",
			"ipv6.address": "none",
		}},
	}, nil))
	t.Cleanup(func() { _ = conn.DeleteNetwork(context.Background(), incusApi.ProjectDefaultName, netName) })

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	// Delete the instance and the network out of band, leaving the project
	// behind with a compose file that still references the gone network.
	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "incus", "delete", "web-1", "--force")
	require.NoError(t, err)
	require.NoError(t, conn.DeleteNetwork(ctx, incusApi.ProjectDefaultName, netName))

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "--project")
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.NotContains(t, err.Error(), "cannot assign a static IP")
}

// TestE2EDownProjectRevokesSidecarCerts verifies down --project revokes the
// trust-store certificates of the project's own dns and healthd sidecars,
// which the server-wide trust store would otherwise keep after the project
// is gone.
func TestE2EDownProjectRevokesSidecarCerts(t *testing.T) {
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := strings.ToLower(t.Name())

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `name: ` + pn + `
x-incus-compose:
  dns:
    scope: project
services:
  web:
    image: docker.io/library/busybox:glibc
    restart: unless-stopped
    entrypoint: ["/bin/sh", "-c", "mkdir -p /www && echo web-ok > /www/index.html && httpd -f -v -p 8080 -h /www"]
    healthcheck:
      test: ["CMD", "wget", "-q", "--spider", "http://127.0.0.1:8080"]
      interval: 5s
      timeout: 5s
      retries: 3
`,
	})
	compose := filepath.Join(dir, "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	// Background: cleanups run after t.Context() is canceled.
	certs := func() (map[string]string, error) {
		list, err := conn.GetCertificates(context.Background())
		if err != nil {
			return nil, err
		}
		out := make(map[string]string, len(list))
		for _, cert := range list {
			out[cert.Name] = cert.Fingerprint
		}
		return out, nil
	}

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach", "--healthd-scope", "project")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)
	dnsCert := dnsCertName(c.IncusProject(), false)
	healthdCert := healthdCertName(c.IncusProject(), false)

	// A failed run must not leave the certificates on the shared server:
	// delete them by name in cleanup, like restrictedCertificate does.
	t.Cleanup(func() {
		if testlib.KeepTestData() {
			return
		}
		names, err := certs()
		if err != nil {
			return
		}
		for _, name := range []string{dnsCert, healthdCert} {
			if fingerprint, ok := names[name]; ok {
				_ = conn.DeleteCertificate(context.Background(), fingerprint)
			}
		}
	})

	// The sidecars enroll asynchronously: the certificate appears when the
	// sidecar redeems its token, not when up mints it.
	require.Eventually(t, func() bool {
		names, err := certs()
		if err != nil {
			return false
		}
		_, dnsOK := names[dnsCert]
		_, healthdOK := names[healthdCert]
		return dnsOK && healthdOK
	}, 90*time.Second, time.Second, "the sidecar certificates never reached the trust store")

	// A plain down keeps the project and its volumes, so the certificates
	// stay for the next up to reuse; only --project revokes them.
	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down")
	require.NoError(t, err)

	names, err := certs()
	require.NoError(t, err)
	assert.Contains(t, names, dnsCert, "a plain down must keep the dns certificate")
	assert.Contains(t, names, healthdCert, "a plain down must keep the healthd certificate")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "--project")
	require.NoError(t, err)

	names, err = certs()
	require.NoError(t, err)
	assert.NotContains(t, names, dnsCert, "down --project must revoke the dns certificate")
	assert.NotContains(t, names, healthdCert, "down --project must revoke the healthd certificate")
}

// TestE2EDownUnknownService verifies that down with an unknown service name
// fails with an error rather than silently exiting 0.
func TestE2EDownUnknownService(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "with-volume", "compose.yaml")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "does-not-exist")
	require.Error(t, err)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "does-not-exist", "--volumes")
	require.Error(t, err)
}

// TestE2EDownProjectWithServices verifies down --project refuses services
// before it stops anything, as it would delete the whole project.
func TestE2EDownProjectWithServices(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "two-services", "compose.yaml")

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	conn, err := projectClient(ctx, t, testlib.ProjectName(pn)).GlobalConnection()
	require.NoError(t, err)

	incusProject := client.SanitizeProjectName(testlib.ProjectName(pn))

	running := func() []string {
		t.Helper()

		instances, err := conn.GetInstances(ctx, incusProject, nil)
		require.NoError(t, err)

		names := []string{}
		for _, inst := range instances {
			if inst.Status == "Running" {
				names = append(names, inst.Name)
			}
		}

		return names
	}

	before := running()
	require.Len(t, before, 2)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "web1", "--project")
	require.ErrorContains(t, err, "cannot be used with services")
	assert.ElementsMatch(t, before, running(), "a refused down must leave the instances alone")
}

// TestE2EDownMissingProject verifies down without an Incus project succeeds,
// says so, and does not create one.
func TestE2EDownMissingProject(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	compose := testlib.Fixture(t, "with-volume", "compose.yaml")

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	t.Cleanup(func() { _ = gc.DeleteProject(testlib.ProjectName(pn), true) })

	for _, args := range [][]string{{"down"}, {"down", "--volumes"}, {"down", "--project"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, stderr, err := testlib.RunComposeStderr(ctx, t, pn, "", nil, append([]string{"-f", compose}, args...)...)
			require.NoError(t, err)
			assert.Contains(t, stderr, "The project does not exist")

			_, _, err = conn.GetProject(ctx, client.SanitizeProjectName(testlib.ProjectName(pn)))
			assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "down must not create the project: %v", err)
		})
	}
}

// TestE2EDownProjectGoneBridge verifies down --project removes the
// certificates, bridge network and ACL of a project deleted by hand.
func TestE2EDownProjectGoneBridge(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `x-incus:
  features.networks: "false"

x-incus-compose:
  dns:
    scope: project

services:
  web:
    image: docker.io/library/busybox:1.37-glibc
    restart: unless-stopped
    x-incus:
      oci.entrypoint: sh

networks:
  default:
    x-incus-compose:
      acl:
        ingress:
          - action: allow
            from: 192.0.2.0/24
`,
	})
	compose := filepath.Join(dir, "compose.yaml")
	incusProject := client.SanitizeProjectName(testlib.ProjectName(pn))

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach", "--healthd-scope", "project")
	require.NoError(t, err)

	certs := func() []string {
		list, err := conn.GetCertificates(ctx)
		require.NoError(t, err)

		names := []string{}
		for _, cert := range list {
			ours := cert.Name == dnsCertName(incusProject, false) || cert.Name == healthdCertName(incusProject, false)
			// An earlier failed run may have left one of the same name.
			if ours && !slices.Contains(names, cert.Name) {
				names = append(names, cert.Name)
			}
		}

		return names
	}

	require.Eventually(t, func() bool { return len(certs()) == 2 }, 90*time.Second, time.Second,
		"the sidecar certificates never reached the trust store")

	networkName := client.SanitizeNetworkName(testlib.ProjectName(pn), "ic-", "default")
	_, _, err = conn.GetNetwork(ctx, incusApi.ProjectDefaultName, networkName)
	require.NoError(t, err)
	_, _, err = conn.GetNetworkACL(ctx, incusApi.ProjectDefaultName, networkName)
	require.NoError(t, err)

	require.NoError(t, gc.DeleteProject(testlib.ProjectName(pn), true))
	require.Len(t, certs(), 2, "the certificates outlive the project")
	_, _, err = conn.GetNetwork(ctx, incusApi.ProjectDefaultName, networkName)
	require.NoError(t, err, "the bridge network outlives the project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "--project")
	require.NoError(t, err)

	assert.Empty(t, certs(), "down --project must revoke the certificates")
	_, _, err = conn.GetNetwork(ctx, incusApi.ProjectDefaultName, networkName)
	assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "the network must be gone: %v", err)
	_, _, err = conn.GetNetworkACL(ctx, incusApi.ProjectDefaultName, networkName)
	assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "the network ACL must be gone: %v", err)
	_, _, err = conn.GetProject(ctx, incusProject)
	assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "the project must stay gone: %v", err)
}

// TestE2EDownProjectGoneOVN verifies down --project removes the shared DNS
// wiring of a project deleted by hand.
func TestE2EDownProjectGoneOVN(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)

	conn, err := gc.Connection()
	require.NoError(t, err)

	ovn, err := gc.DetectOVN()
	require.NoError(t, err)
	if !ovn {
		t.Skip("server does not support OVN networks")
	}

	compose := testlib.Fixture(t, "with-volume", "compose.yaml")
	incusProject := client.SanitizeProjectName(testlib.ProjectName(pn))
	aclName := client.SanitizeIncusName(testlib.ProjectName(pn)+"-dns", -1)

	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "up", "--detach")
	require.NoError(t, err)

	peers := func() []string {
		list, err := conn.GetNetworkPeers(ctx, defaultGlobalProject, defaultGlobalNetwork)
		require.NoError(t, err)

		names := []string{}
		for _, peer := range list {
			if strings.HasPrefix(peer.Name, incusProject+"-") {
				names = append(names, peer.Name)
			}
		}

		return names
	}

	require.NotEmpty(t, peers())

	require.NoError(t, gc.DeleteProject(testlib.ProjectName(pn), true))
	_, _, err = conn.GetNetworkACL(ctx, defaultGlobalProject, aclName)
	require.NoError(t, err, "the DNS ACL outlives the project")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil, "-f", compose, "down", "--project")
	require.NoError(t, err)

	_, _, err = conn.GetNetworkACL(ctx, defaultGlobalProject, aclName)
	assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "the DNS ACL must be gone: %v", err)
	assert.Empty(t, peers(), "the resolver must not keep a peer to the project")
}
