package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
)

// TestE2EReadCommandsChangeNothing edits the compose file after up, so a read
// command that ensures what the file asks for shows up in the server's state.
func TestE2EReadCommandsChangeNothing(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)
	testlib.SkipLocalStorageCluster(t)

	ctx := t.Context()
	pn := t.Name()
	before := `services:
  web:
    image: docker.io/alpine:edge
    volumes: ["data:/data"]
    x-incus:
      oci.entrypoint: sh
volumes:
  data:
`
	after := `x-incus:
  user.added: later
services:
  web:
    image: docker.io/alpine:edge
    volumes: ["data:/data"]
    x-incus:
      oci.entrypoint: sh
      user.added: later
volumes:
  data:
`
	dir := testlib.WriteTempFiles(t, map[string]string{"compose.yaml": before})
	compose := filepath.Join(dir, "compose.yaml")
	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")
	t.Cleanup(func() { deleteBackupProject(context.Background(), t, testlib.ProjectName(pn)) })

	for _, args := range [][]string{
		{"up", "--detach", "--no-healthd", "--no-dns"},
		{"backup", "create"},
		{"up", "--detach", "--no-healthd", "--no-dns", "--scale", "web=3"},
	} {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose}, args...)...)
		require.NoError(t, err, args)
	}
	require.NoError(t, os.WriteFile(compose, []byte(after), 0o600))

	c := projectClient(ctx, t, pn)
	conn, err := c.Connection()
	require.NoError(t, err)

	state := func() string {
		project, _, err := conn.GetProject(ctx, c.IncusProject())
		require.NoError(t, err)
		instances, err := conn.GetInstances(ctx, c.IncusProject(), nil)
		require.NoError(t, err)
		networks, err := conn.GetNetworks(ctx, c.IncusProject())
		require.NoError(t, err)

		// Networks live in the default project, next to those of parallel tests.
		networks = slices.DeleteFunc(networks, func(n incusApi.Network) bool {
			return !strings.HasPrefix(n.Description, "incus-compose: "+c.IncusProject()+":")
		})
		require.NotEmpty(t, networks)

		// Incus lists the users in no particular order.
		for i := range networks {
			slices.Sort(networks[i].UsedBy)
		}

		out := map[string]any{"project": project.Config, "networks": networks}
		for _, inst := range instances {
			out[inst.Name] = []any{inst.Status, inst.Config, inst.Devices}
		}
		text, err := json.MarshalIndent(out, "", " ")
		require.NoError(t, err)
		return string(text)
	}

	want := state()
	for _, name := range []string{"web-1", "web-2", "web-3"} {
		require.Contains(t, want, `"`+name+`"`)
	}

	for _, tt := range []struct {
		args    []string
		wantErr string
	}{
		{args: []string{"ps", "--all"}},
		{args: []string{"list"}},
		{args: []string{"ls", "--all"}},
		{args: []string{"logs"}},
		{args: []string{"config"}},
		{args: []string{"port", "--index", "2", "web", "80"}, wantErr: "No published port"},
		{args: []string{"backup", "list"}},
		{args: []string{"backup", "verify"}},
	} {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose}, tt.args...)...)
		if tt.wantErr != "" {
			assert.ErrorContains(t, err, tt.wantErr, tt.args)
		} else {
			assert.NoError(t, err, tt.args)
		}
		assert.Equal(t, want, state(), "%v must change nothing", tt.args)
	}
}

func TestE2EReadCommandsCreateNoProject(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	ctx := t.Context()
	pn := t.Name()
	cache := client.SanitizeProjectName(testlib.ProjectName(pn) + "-cache")
	dir := testlib.WriteTempFiles(t, map[string]string{"compose.yaml": "services:\n  web:\n    image: docker.io/alpine:edge\n"})
	compose := filepath.Join(dir, "compose.yaml")

	gc, err := client.NewTestClient(ctx)
	require.NoError(t, err)
	require.NoError(t, gc.Connect())
	conn, err := gc.Connection()
	require.NoError(t, err)

	for _, args := range [][]string{{"ls"}, {"ps"}, {"list"}, {"logs"}, {"port", "web", "80"}, {"backup", "list"}} {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose, "--image-cache", cache}, args...)...)
		if args[0] == "ls" {
			require.NoError(t, err)
		} else {
			require.Error(t, err, args)
		}

		for _, name := range []string{cache, client.SanitizeProjectName(testlib.ProjectName(pn))} {
			_, _, err := conn.GetProject(ctx, name)
			if !assert.Error(t, err, "%v must not create the project %s", args, name) {
				_ = conn.DeleteProject(ctx, name, nil)
			}
		}
	}
}

// TestE2EScaledReplicasSurvive pins that only a --scale removes the replicas
// an earlier up --scale added.
func TestE2EScaledReplicasSurvive(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)
	testlib.SkipLocalStorageCluster(t)

	ctx := t.Context()
	pn := t.Name()
	dir := testlib.WriteTempFiles(t, map[string]string{"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
    volumes: ["data:/data"]
    x-incus:
      oci.entrypoint: sh
  other:
    image: docker.io/alpine:edge
    x-incus:
      oci.entrypoint: sh
volumes:
  data:
`})
	compose := filepath.Join(dir, "compose.yaml")
	testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")
	t.Cleanup(func() { deleteBackupProject(context.Background(), t, testlib.ProjectName(pn)) })

	run := func(args ...string) {
		_, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose}, args...)...)
		require.NoError(t, err, args)
	}
	run("up", "--detach", "--no-healthd", "--no-dns", "--scale", "web=2", "--scale", "other=2")
	c := projectClient(ctx, t, pn)

	for _, step := range []struct {
		args   []string
		status string
	}{
		{args: []string{"pause"}, status: "Frozen"},
		{args: []string{"unpause"}, status: "Running"},
		{args: []string{"restart"}, status: "Running"},
		{args: []string{"backup", "create"}, status: "Running"},
		{args: []string{"stop"}, status: "Stopped"},
		{args: []string{"start"}, status: "Running"},
		{args: []string{"kill"}, status: "Stopped"},
	} {
		run(step.args...)
		for _, name := range []string{"web-1", "web-2", "other-1", "other-2"} {
			require.Equal(t, step.status, instanceStatus(t, c, name), "%s after %v", name, step.args)
		}
	}

	run("stop", "--scale", "web=1")
	for name, want := range map[string]bool{"web-1": true, "web-2": false, "other-1": true, "other-2": true} {
		ok, err := c.InstanceExists(name)
		require.NoError(t, err)
		assert.Equal(t, want, ok, name)
	}
}

// TestE2ERunRestoreKeepReplicas covers the commands that ensure
// instances only on the way to their own job.
func TestE2ERunRestoreKeepReplicas(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)
	testlib.SkipLocalStorageCluster(t)

	dir := testlib.WriteTempFiles(t, map[string]string{"compose.yaml": `services:
  web:
    image: docker.io/alpine:edge
    volumes: ["data:/data"]
    x-incus:
      oci.entrypoint: sh
  job:
    image: docker.io/alpine:edge
    depends_on: [web]
volumes:
  data:
`})
	compose := filepath.Join(dir, "compose.yaml")

	for _, tt := range []struct {
		name    string
		before  []string
		args    []string
		wantErr string
	}{
		{name: "run on running", args: []string{"run", "--rm", "-T", "job", "true"}},
		{name: "run on stopped", before: []string{"kill", "web"}, args: []string{"run", "--rm", "-T", "job", "true"}},
		{name: "restore", before: []string{"backup", "create", "--live"}, args: []string{"backup", "restore", "--yes"}, wantErr: "web-2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			pn := t.Name()
			testlib.CleanupCompose(t, pn, "-f", compose, "down", "--project")
			t.Cleanup(func() { deleteBackupProject(context.Background(), t, testlib.ProjectName(pn)) })

			run := func(args ...string) error {
				_, err := testlib.RunCompose(ctx, t, pn, "", nil, append([]string{"-f", compose}, args...)...)
				return err
			}

			require.NoError(t, run("up", "--detach", "--no-healthd", "--no-dns", "--scale", "web=2", "web"))
			if tt.before != nil {
				require.NoError(t, run(tt.before...))
			}

			err := run(tt.args...)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, "Refusing to restore")
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}

			c := projectClient(ctx, t, testlib.ProjectName(pn))
			for _, name := range []string{"web-1", "web-2"} {
				ok, err := c.InstanceExists(name)
				require.NoError(t, err)
				if assert.True(t, ok, "%s must survive", name) {
					assert.Equal(t, "Running", instanceStatus(t, c, name), name)
				}
			}
		})
	}
}
