package main

import (
	"context"
	"path/filepath"
	"testing"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

func TestFilterOrphanInstances(t *testing.T) {
	t.Parallel()

	mkInst := func(name string, cfg map[string]string) incusApi.InstanceFull {
		return incusApi.InstanceFull{
			Instance: incusApi.Instance{
				Name: name,
				InstancePut: incusApi.InstancePut{
					Config: cfg,
				},
			},
		}
	}

	declared := map[string]struct{}{
		"web-1": {},
		"db-1":  {},
	}

	instances := []incusApi.InstanceFull{
		// Declared services must never be treated as orphans.
		mkInst("web-1", map[string]string{managedKey: "true", project.ServiceLabelKey: "web"}),
		mkInst("db-1", map[string]string{managedKey: "true", project.ServiceLabelKey: "db"}),
		// Removed / renamed managed services (including scaled replicas).
		mkInst("old-2", map[string]string{managedKey: "true", project.ServiceLabelKey: "old"}),
		mkInst("old-1", map[string]string{managedKey: "true", project.ServiceLabelKey: "old"}),
		mkInst("legacy-1", map[string]string{managedKey: "true", project.ServiceLabelKey: "legacy"}),
		// Unmanaged / hand-created instances must be excluded.
		mkInst("manual-box", map[string]string{}),
		mkInst("manual-with-service", map[string]string{project.ServiceLabelKey: "ghost"}),
		mkInst("managed-no-service", map[string]string{managedKey: "true"}),
		mkInst("managed-false", map[string]string{managedKey: "false", project.ServiceLabelKey: "ghost"}),
		// Internal / special instances must be excluded.
		mkInst("ic-healthd", map[string]string{
			managedKey:                        "true",
			project.ServiceLabelKey:           "healthd",
			client.HealthKeyPrefix + "daemon": "true",
		}),
		mkInst("ic-dns", map[string]string{
			managedKey:               "true",
			project.ServiceLabelKey:  "dns",
			shared.DNSDaemonScopeKey: shared.DNSScopeProject,
		}),
		mkInst("web-run-abc123", map[string]string{
			managedKey:              "true",
			project.ServiceLabelKey: "web",
			project.OneOffKey:       "true",
		}),
		mkInst("ic-temp-123", map[string]string{
			managedKey:              "true",
			project.ServiceLabelKey: "img",
			client.TempInstanceKey:  "true",
		}),
	}

	got := filterOrphanInstances(instances, declared)
	names := make([]string, len(got))
	for i, inst := range got {
		names[i] = inst.Name
	}

	assert.Equal(t, []string{"legacy-1", "old-1", "old-2"}, names)
}

func TestRemoveOrphansFlags(t *testing.T) {
	tests := []struct {
		name string
		cmd  func(*globalFlags) *cli.Command
		args []string
		env  map[string]string
		want bool
	}{
		{
			name: "up default false",
			cmd:  newUpCommand,
			args: []string{"up"},
			want: false,
		},
		{
			name: "up --remove-orphans",
			cmd:  newUpCommand,
			args: []string{"up", "--remove-orphans"},
			want: true,
		},
		{
			name: "up env var",
			cmd:  newUpCommand,
			args: []string{"up"},
			env:  map[string]string{"INCUS_COMPOSE_REMOVE_ORPHANS": "true"},
			want: true,
		},
		{
			name: "down default false",
			cmd:  newDownCommand,
			args: []string{"down"},
			want: false,
		},
		{
			name: "down --remove-orphans",
			cmd:  newDownCommand,
			args: []string{"down", "--remove-orphans"},
			want: true,
		},
		{
			name: "down env var",
			cmd:  newDownCommand,
			args: []string{"down"},
			env:  map[string]string{"INCUS_COMPOSE_REMOVE_ORPHANS": "true"},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cmd := tt.cmd(&globalFlags{})
			var got bool
			cmd.Action = func(_ context.Context, c *cli.Command) error {
				got = c.Bool("remove-orphans")
				return nil
			}

			require.NoError(t, cmd.Run(t.Context(), tt.args))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestE2EUpOrphansWarnAndRemove(t *testing.T) {
	testlib.SkipE2E(t)
	t.Parallel()

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose-full.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
  old:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    volumes:
      - olddata:/data
volumes:
  olddata: {}
`,
		"compose-trimmed.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
`,
	})
	composeFull := filepath.Join(dir, "compose-full.yaml")
	composeTrimmed := filepath.Join(dir, "compose-trimmed.yaml")

	networks := plannedNetworkNames(ctx, t, pn, composeFull)
	require.NotEmpty(t, networks)

	testlib.CleanupCompose(t, pn, "-f", composeFull, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd", "--network-driver", "bridge")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)

	for _, name := range []string{"web-1", "old-1"} {
		ok, err := c.InstanceExists(name)
		require.NoError(t, err)
		require.True(t, ok, "instance %q should exist after initial up", name)
	}

	// Verify old has bridge DNS records before removal.
	require.NotEmpty(t, dnsServiceIPs(t, c, networks, "old"), "old should resolve in bridge DNS before removal")

	// Create an unmanaged hand-created instance in the same project to verify
	// orphan cleanup never touches unmanaged instances.
	conn, err := c.Connection()
	require.NoError(t, err)

	pool := c.Config().DefaultStoragePool
	rootDevices := map[string]map[string]string{
		"root": {"type": "disk", "path": "/", "pool": pool},
	}

	op, err := conn.CreateInstance(ctx, c.IncusProject(), incusApi.InstancesPost{
		Name: "manual-box",
		InstancePut: incusApi.InstancePut{
			Devices: rootDevices,
		},
		Source: incusApi.InstanceSource{
			Type: "none",
		},
	}, nil)
	require.NoError(t, err)
	_, err = iclient.WaitOperation(ctx, op)
	require.NoError(t, err)

	// Create a one-off instance with OneOffKey to verify up --remove-orphans
	// does not remove running/existing one-offs.
	op, err = conn.CreateInstance(ctx, c.IncusProject(), incusApi.InstancesPost{
		Name: "web-run-keepme",
		InstancePut: incusApi.InstancePut{
			Config: map[string]string{
				managedKey:              "true",
				project.ServiceLabelKey: "web",
				project.OneOffKey:       "true",
			},
			Devices: rootDevices,
		},
		Source: incusApi.InstanceSource{
			Type: "none",
		},
	}, nil)
	require.NoError(t, err)
	_, err = iclient.WaitOperation(ctx, op)
	require.NoError(t, err)

	// 1. up without --remove-orphans warns and keeps old-1.
	_, stderr, err := testlib.RunComposeStderr(ctx, t, pn, "", nil,
		"-f", composeTrimmed, "up", "--detach", "--no-dns", "--no-healthd", "--network-driver", "bridge")
	require.NoError(t, err)
	assert.Contains(t, stderr, "old-1")
	assert.Contains(t, stderr, "--remove-orphans")

	ok, err := c.InstanceExists("old-1")
	require.NoError(t, err)
	require.True(t, ok, "old-1 must remain when --remove-orphans is not set")

	// 2. up --remove-orphans deletes old-1 and clears its DNS record, while
	// keeping web-1, manual-box, one-off, and persistent volume olddata.
	_, stderr, err = testlib.RunComposeStderr(ctx, t, pn, "", nil,
		"-f", composeTrimmed, "up", "--detach", "--no-dns", "--no-healthd", "--network-driver", "bridge", "--remove-orphans")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "Found orphan instances")

	ok, err = c.InstanceExists("old-1")
	require.NoError(t, err)
	assert.False(t, ok, "old-1 should be removed by up --remove-orphans")

	for _, survivor := range []string{"web-1", "manual-box", "web-run-keepme"} {
		ok, err = c.InstanceExists(survivor)
		require.NoError(t, err)
		assert.True(t, ok, "%q must survive up --remove-orphans", survivor)
	}

	assert.Empty(t, dnsServiceIPs(t, c, networks, "old"), "old DNS records should be cleared after orphan removal")
	assert.NotEmpty(t, dnsServiceIPs(t, c, networks, "web"), "web should still resolve in DNS")

	// Verify persistent volume olddata was NOT deleted.
	_, _, err = conn.GetStoragePoolVolume(ctx, c.IncusProject(), pool, "custom", "vol-olddata", nil)
	assert.NoError(t, err, "persistent volume olddata must not be deleted by up --remove-orphans")
}

func TestE2EDownRemoveOrphans(t *testing.T) {
	testlib.SkipE2E(t)
	t.Parallel()

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose-full.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
  old:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
    volumes:
      - olddata:/data
volumes:
  olddata: {}
`,
		"compose-trimmed.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
`,
	})
	composeFull := filepath.Join(dir, "compose-full.yaml")
	composeTrimmed := filepath.Join(dir, "compose-trimmed.yaml")

	testlib.CleanupCompose(t, pn, "-f", composeFull, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd", "--network-driver", "bridge")
	require.NoError(t, err)

	c := projectClient(ctx, t, pn)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeTrimmed, "down", "--no-dns", "--no-healthd", "--remove-orphans")
	require.NoError(t, err)

	for _, gone := range []string{"web-1", "old-1"} {
		ok, err := c.InstanceExists(gone)
		require.NoError(t, err)
		assert.False(t, ok, "instance %q should be removed by down --remove-orphans", gone)
	}

	// Persistent volume must survive down --remove-orphans without --volumes.
	conn, err := c.Connection()
	require.NoError(t, err)
	pool := c.Config().DefaultStoragePool
	_, _, err = conn.GetStoragePoolVolume(ctx, c.IncusProject(), pool, "custom", "vol-olddata", nil)
	assert.NoError(t, err, "persistent volume olddata must survive down --remove-orphans without --volumes")
}

func TestE2EScaledInstancesGapAndOrphans(t *testing.T) {
	testlib.SkipE2E(t)
	t.Parallel()

	ctx := t.Context()
	pn := t.Name()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose-full.yaml": `services:
  web:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
  keep:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
`,
		"compose-keep-only.yaml": `services:
  keep:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
`,
	})
	composeFull := filepath.Join(dir, "compose-full.yaml")
	composeKeepOnly := filepath.Join(dir, "compose-keep-only.yaml")

	testlib.CleanupCompose(t, pn, "-f", composeFull, "down", "--project")

	c := projectClient(ctx, t, pn, client.EnsureProjectWithCreate())
	conn, err := c.Connection()
	require.NoError(t, err)

	deleteInstance := func(name string) {
		t.Helper()
		stopOp, err := conn.UpdateInstanceState(ctx, c.IncusProject(), name, incusApi.InstanceStatePut{
			Action: "stop",
			Force:  true,
		}, "")
		require.NoError(t, err)
		_, err = iclient.WaitOperation(ctx, stopOp)
		require.NoError(t, err)

		delOp, err := conn.DeleteInstance(ctx, c.IncusProject(), name)
		require.NoError(t, err)
		_, err = iclient.WaitOperation(ctx, delOp)
		require.NoError(t, err)
	}

	// 1. Scale web=3, manually delete web-2 (creating a gap), then plain up:
	// web-3 must be reconciled down without recreating web-2 and without an orphan warning.
	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd", "--scale=web=3")
	require.NoError(t, err)

	deleteInstance("web-2")

	_, stderr, err := testlib.RunComposeStderr(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "Found orphan instances")

	ok, err := c.InstanceExists("web-1")
	require.NoError(t, err)
	assert.True(t, ok, "web-1 should remain after downscale reconciliation")

	for _, gone := range []string{"web-2", "web-3"} {
		ok, err = c.InstanceExists(gone)
		require.NoError(t, err)
		assert.False(t, ok, "%q should not exist after downscale reconciliation across gap", gone)
	}

	// 2. Scale web=3, manually delete web-2, then plain down (no --scale):
	// down must reach web-3 across the gap.
	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd", "--scale=web=3")
	require.NoError(t, err)

	deleteInstance("web-2")

	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "down", "--no-dns", "--no-healthd")
	require.NoError(t, err)

	for _, gone := range []string{"web-1", "web-2", "web-3", "keep-1"} {
		ok, err = c.InstanceExists(gone)
		require.NoError(t, err)
		assert.False(t, ok, "%q should be removed by down across gap", gone)
	}

	// 3. Scale web=3, remove web from compose.yaml, then up --remove-orphans:
	// all three replicas (web-1, web-2, web-3) must be detected and removed.
	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeFull, "up", "--detach", "--no-dns", "--no-healthd", "--scale=web=3")
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pn, "", nil,
		"-f", composeKeepOnly, "up", "--detach", "--no-dns", "--no-healthd", "--remove-orphans")
	require.NoError(t, err)

	for _, gone := range []string{"web-1", "web-2", "web-3"} {
		ok, err = c.InstanceExists(gone)
		require.NoError(t, err)
		assert.False(t, ok, "orphaned scaled replica %q should be removed", gone)
	}

	ok, err = c.InstanceExists("keep-1")
	require.NoError(t, err)
	assert.True(t, ok, "keep-1 should remain")
}
