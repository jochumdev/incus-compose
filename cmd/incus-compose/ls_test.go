package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

func TestParseLsFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     []string
		wantLen int
		wantErr string
	}{
		{
			name:    "empty",
			raw:     nil,
			wantLen: 0,
		},
		{
			name:    "single name filter",
			raw:     []string{"name=my-penpot"},
			wantLen: 1,
		},
		{
			name:    "anchored regex",
			raw:     []string{"name=^my-penpot$"},
			wantLen: 1,
		},
		{
			name:    "multiple name filters",
			raw:     []string{"name=alpha", "name=beta"},
			wantLen: 2,
		},
		{
			name:    "missing equals",
			raw:     []string{"name"},
			wantErr: "expected key=value",
		},
		{
			name:    "empty key",
			raw:     []string{"=foo"},
			wantErr: "expected key=value",
		},
		{
			name:    "unsupported key",
			raw:     []string{"status=running"},
			wantErr: `invalid filter "status"`,
		},
		{
			name:    "invalid regex",
			raw:     []string{"name=[unclosed"},
			wantErr: "invalid filter regex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseLsFilters(tt.raw)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Len(t, got, tt.wantLen)
		})
	}
}

func makeLsProject(name string, config map[string]string) incusApi.Project {
	return incusApi.Project{
		Name: name,
		ProjectPut: incusApi.ProjectPut{
			Config: config,
		},
	}
}

func makeLsInstance(proj, name string, code incusApi.StatusCode, status string, config map[string]string) incusApi.InstanceFull {
	return incusApi.InstanceFull{
		Instance: incusApi.Instance{
			Name:       name,
			Project:    proj,
			Status:     status,
			StatusCode: code,
			InstancePut: incusApi.InstancePut{
				Config: config,
			},
		},
	}
}

func TestBuildLsEntries(t *testing.T) {
	t.Parallel()

	managed := map[string]string{managedKey: "true", shared.HealthEnabledKey: "true"}

	projects := []incusApi.Project{
		makeLsProject("default", nil),
		makeLsProject("unmanaged", map[string]string{managedKey: "false"}),
		makeLsProject("incus-compose", map[string]string{managedKey: "true"}),
		makeLsProject("incus-compose-cache", map[string]string{managedKey: "true"}),
		makeLsProject("zeta", managed),
		makeLsProject("alpha", managed),
		makeLsProject("stopped-app", managed),
		makeLsProject("empty-app", managed),
		makeLsProject("paused-app", managed),
		makeLsProject("sidecar-only", managed),
	}

	instances := []incusApi.InstanceFull{
		// alpha: 2 running, 1 stopped, plus sidecars and one-off that must be ignored
		makeLsInstance("alpha", "web-1", incusApi.Running, "Running", map[string]string{managedKey: "true"}),
		makeLsInstance("alpha", "api-1", incusApi.Running, "Running", map[string]string{managedKey: "true"}),
		makeLsInstance("alpha", "worker-1", incusApi.Stopped, "Stopped", map[string]string{managedKey: "true"}),
		makeLsInstance("alpha", "ic-healthd-alpha", incusApi.Running, "Running", map[string]string{
			managedKey:                        "true",
			client.HealthKeyPrefix + "daemon": "true",
		}),
		makeLsInstance("alpha", "ic-dns-alpha", incusApi.Running, "Running", map[string]string{
			managedKey:               "true",
			shared.DNSDaemonScopeKey: shared.DNSScopeProject,
		}),
		makeLsInstance("alpha", "web-run-1", incusApi.Running, "Running", map[string]string{
			managedKey:        "true",
			project.OneOffKey: "true",
		}),
		// zeta: 1 running
		makeLsInstance("zeta", "db-1", incusApi.Running, "Running", map[string]string{managedKey: "true"}),
		// stopped-app: 2 stopped
		makeLsInstance("stopped-app", "web-1", incusApi.Stopped, "Stopped", map[string]string{managedKey: "true"}),
		makeLsInstance("stopped-app", "db-1", incusApi.Stopped, "Stopped", map[string]string{managedKey: "true"}),
		// paused-app: 1 frozen
		makeLsInstance("paused-app", "web-1", incusApi.Frozen, "Frozen", map[string]string{managedKey: "true"}),
		// sidecar-only: only a running healthd sidecar, no service instances
		makeLsInstance("sidecar-only", "ic-healthd-sidecar-only", incusApi.Running, "Running", map[string]string{
			managedKey:                        "true",
			client.HealthKeyPrefix + "daemon": "true",
		}),
		// global project: running shared sidecar, must never appear
		makeLsInstance("incus-compose", "ic-healthd", incusApi.Running, "Running", map[string]string{
			managedKey:                        "true",
			client.HealthKeyPrefix + "daemon": "true",
		}),
		// default project: unmanaged
		makeLsInstance("default", "pet", incusApi.Running, "Running", nil),
	}

	exclude := []string{"incus-compose", "incus-compose-cache"}

	tests := []struct {
		name    string
		all     bool
		empty   bool
		filters []string
		want    []lsEntry
	}{
		{
			name: "default shows only active projects and active instance counts",
			all:  false,
			want: []lsEntry{
				{Name: "alpha", Status: "running(2)", ConfigFiles: ""},
				{Name: "paused-app", Status: "paused(1)", ConfigFiles: ""},
				{Name: "zeta", Status: "running(1)", ConfigFiles: ""},
			},
		},
		{
			name: "all includes stopped projects but none without counted instances",
			all:  true,
			want: []lsEntry{
				{Name: "alpha", Status: "exited(1), running(2)", ConfigFiles: ""},
				{Name: "paused-app", Status: "paused(1)", ConfigFiles: ""},
				{Name: "stopped-app", Status: "exited(2)", ConfigFiles: ""},
				{Name: "zeta", Status: "running(1)", ConfigFiles: ""},
			},
		},
		{
			name:  "empty adds projects without counted instances",
			all:   true,
			empty: true,
			want: []lsEntry{
				{Name: "alpha", Status: "exited(1), running(2)", ConfigFiles: ""},
				{Name: "empty-app", Status: "", ConfigFiles: ""},
				{Name: "paused-app", Status: "paused(1)", ConfigFiles: ""},
				{Name: "sidecar-only", Status: "", ConfigFiles: ""},
				{Name: "stopped-app", Status: "exited(2)", ConfigFiles: ""},
				{Name: "zeta", Status: "running(1)", ConfigFiles: ""},
			},
		},
		{
			name:    "filter by substring matches multiple projects",
			all:     true,
			filters: []string{"name=-app$"},
			want: []lsEntry{
				{Name: "paused-app", Status: "paused(1)", ConfigFiles: ""},
				{Name: "stopped-app", Status: "exited(2)", ConfigFiles: ""},
			},
		},
		{
			name:    "filter by exact anchored name",
			all:     true,
			filters: []string{"name=^stopped-app$"},
			want: []lsEntry{
				{Name: "stopped-app", Status: "exited(2)", ConfigFiles: ""},
			},
		},
		{
			name:    "multiple name filters match any",
			all:     false,
			filters: []string{"name=^alpha$", "name=^zeta$"},
			want: []lsEntry{
				{Name: "alpha", Status: "running(2)", ConfigFiles: ""},
				{Name: "zeta", Status: "running(1)", ConfigFiles: ""},
			},
		},
		{
			name:    "filter with no match returns empty slice",
			all:     true,
			filters: []string{"name=^nonexistent$"},
			want:    []lsEntry{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			filters, err := parseLsFilters(tt.filters)
			require.NoError(t, err)

			got := buildLsEntries(projects, instances, exclude, tt.all, tt.empty, filters)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLsInstanceStatusFallback(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "starting", lsInstanceStatus(makeLsInstance("p", "a", incusApi.Starting, "Starting", nil)))
	assert.Equal(t, "unknown", lsInstanceStatus(makeLsInstance("p", "a", 0, "", nil)))
}

func TestWriteLsOutput(t *testing.T) {
	t.Parallel()

	entries := []lsEntry{
		{Name: "alpha", Status: "running(2)", ConfigFiles: ""},
		{Name: "beta", Status: "exited(1)", ConfigFiles: ""},
	}

	t.Run("table format", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, entries, "table", false, true)
		require.NoError(t, err)

		out := buf.String()
		assert.Contains(t, out, "NAME")
		assert.Contains(t, out, "STATUS")
		assert.Contains(t, out, "CONFIG FILES")
		assert.Contains(t, out, "alpha")
		assert.Contains(t, out, "running(2)")
		assert.Contains(t, out, "beta")
		assert.Contains(t, out, "exited(1)")
	})

	t.Run("compact format draws no frame", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, entries, "compact", false, true)
		require.NoError(t, err)

		assert.NotContains(t, buf.String(), "+")
		assert.Contains(t, buf.String(), "alpha")
		assert.Contains(t, buf.String(), "beta")
	})

	t.Run("table format empty prints the header frame only", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, []lsEntry{}, "table", false, true)
		require.NoError(t, err)

		lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
		require.Len(t, lines, 3)
		assert.Contains(t, lines[1], "NAME")
		assert.Contains(t, lines[1], "STATUS")
		assert.Contains(t, lines[1], "CONFIG FILES")
	})

	t.Run("json format matches docker compose keys", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, entries, "json", false, false)
		require.NoError(t, err)

		var raw []map[string]any
		err = json.Unmarshal(buf.Bytes(), &raw)
		require.NoError(t, err)
		require.Len(t, raw, 2)
		assert.Equal(t, map[string]any{
			"Name":        "alpha",
			"Status":      "running(2)",
			"ConfigFiles": "",
		}, raw[0])
		assert.Equal(t, map[string]any{
			"Name":        "beta",
			"Status":      "exited(1)",
			"ConfigFiles": "",
		}, raw[1])
	})

	t.Run("json format empty encodes as array not null", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, nil, "json", false, false)
		require.NoError(t, err)
		assert.Equal(t, "[]\n", buf.String())
	})

	t.Run("quiet prints only project names regardless of format", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, entries, "json", true, false)
		require.NoError(t, err)
		assert.Equal(t, "alpha\nbeta\n", buf.String())
	})

	t.Run("invalid format returns error", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		err := writeLsOutput(&buf, entries, "yaml", false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid format")
	})
}

func TestLsCommandFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "invalid format",
			args:    []string{"ls", "--format", "yaml"},
			wantErr: `invalid value "yaml" for flag "--format"`,
		},
		{
			name:    "malformed filter",
			args:    []string{"ls", "--filter", "bad"},
			wantErr: "expected key=value",
		},
		{
			name:    "unsupported filter key",
			args:    []string{"ls", "--filter", "status=running"},
			wantErr: `invalid filter "status"`,
		},
		{
			name:    "invalid filter regex",
			args:    []string{"ls", "--filter", "name=[bad"},
			wantErr: "invalid filter regex",
		},
		{
			name:    "unexpected positional argument",
			args:    []string{"ls", "extra"},
			wantErr: "ls takes no arguments",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newLsCommand(&globalFlags{})
			err := cmd.Run(t.Context(), tt.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func runLsSubprocess(ctx context.Context, t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()

	env := []string{"GORACE=halt_on_error=1"}
	if cover := os.Getenv(testlib.EnvCoverDir); cover != "" {
		env = append(env, "GOCOVERDIR="+cover)
	}

	return testlib.Exec(ctx, t, cwd, env, testlib.ComposeBin(t), args...)
}

func TestLsCommand(t *testing.T) {
	testlib.SkipLocal(t)
	t.Parallel()

	ctx := t.Context()
	pnRun := testlib.ProjectName(t.Name() + "-run")
	pnStop := testlib.ProjectName(t.Name() + "-stop")

	composeRun := testlib.Fixture(t, "two-services", "compose.yaml")
	composeStop := testlib.Fixture(t, "simple", "compose.yaml")

	testlib.CleanupCompose(t, pnRun, "-f", composeRun, "down", "--project")
	testlib.CleanupCompose(t, pnStop, "-f", composeStop, "down", "--project")

	_, err := testlib.RunCompose(ctx, t, pnRun, "", nil, "-f", composeRun, "up", "--detach")
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pnStop, "", nil, "-f", composeStop, "up", "--detach")
	require.NoError(t, err)

	_, err = testlib.RunCompose(ctx, t, pnStop, "", nil, "-f", composeStop, "stop")
	require.NoError(t, err)

	// Run ls from an empty directory with no compose.yaml and no -p flag.
	emptyDir := t.TempDir()

	t.Run("default omits stopped project and shows running count", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--format", "json", "--filter", "name=^"+pnRun+"$")
		require.NoError(t, err)

		var entries []lsEntry
		err = json.Unmarshal([]byte(out), &entries)
		require.NoError(t, err)
		require.Equal(t, []lsEntry{
			{Name: pnRun, Status: "running(2)", ConfigFiles: ""},
		}, entries)

		out, err = runLsSubprocess(ctx, t, emptyDir, "ls", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)
		assert.Equal(t, "[]\n", out)
	})

	t.Run("empty alone includes stopped project with its status", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--empty", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)

		var entries []lsEntry
		err = json.Unmarshal([]byte(out), &entries)
		require.NoError(t, err)
		require.Equal(t, []lsEntry{
			{Name: pnStop, Status: "exited(1)", ConfigFiles: ""},
		}, entries)
	})

	t.Run("all includes stopped project", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--all", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)

		var entries []lsEntry
		err = json.Unmarshal([]byte(out), &entries)
		require.NoError(t, err)
		require.Equal(t, []lsEntry{
			{Name: pnStop, Status: "exited(1)", ConfigFiles: ""},
		}, entries)
	})

	t.Run("quiet lists project names only", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "-a", "-q",
			"--filter", "name=^"+pnRun+"$",
			"--filter", "name=^"+pnStop+"$",
		)
		require.NoError(t, err)
		assert.Equal(t, pnRun+"\n"+pnStop+"\n", out)
	})

	t.Run("table format prints header and row", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--filter", "name=^"+pnRun+"$")
		require.NoError(t, err)

		assert.Contains(t, out, "NAME")
		assert.Contains(t, out, "STATUS")
		assert.Contains(t, out, "CONFIG FILES")
		assert.Contains(t, out, pnRun)
		assert.Contains(t, out, "running(2)")
	})

	t.Run("global project is excluded", func(t *testing.T) {
		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--all", "--format", "json")
		require.NoError(t, err)

		var entries []lsEntry
		err = json.Unmarshal([]byte(out), &entries)
		require.NoError(t, err)

		for _, e := range entries {
			assert.NotEqual(t, defaultGlobalProject, e.Name)
			assert.NotEqual(t, client.DefaultCacheProject, e.Name)
		}
	})

	t.Run("down without --project keeps empty project in ls --empty only", func(t *testing.T) {
		_, err := testlib.RunCompose(ctx, t, pnStop, "", nil, "-f", composeStop, "down")
		require.NoError(t, err)

		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--all", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)
		assert.Equal(t, "[]\n", out)

		out, err = runLsSubprocess(ctx, t, emptyDir, "ls", "--empty", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)

		var entries []lsEntry
		err = json.Unmarshal([]byte(out), &entries)
		require.NoError(t, err)
		require.Equal(t, []lsEntry{
			{Name: pnStop, Status: "", ConfigFiles: ""},
		}, entries)
	})

	t.Run("down --project removes project from ls --empty", func(t *testing.T) {
		_, err := testlib.RunCompose(ctx, t, pnStop, "", nil, "-f", composeStop, "down", "--project")
		require.NoError(t, err)

		out, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--empty", "--format", "json", "--filter", "name=^"+pnStop+"$")
		require.NoError(t, err)
		assert.Equal(t, "[]\n", out)
	})

	t.Run("validation errors fail cleanly", func(t *testing.T) {
		_, err := runLsSubprocess(ctx, t, emptyDir, "ls", "--format", "yaml")
		require.Error(t, err)

		_, err = runLsSubprocess(ctx, t, emptyDir, "ls", "--filter", "bad")
		require.Error(t, err)

		_, err = runLsSubprocess(ctx, t, emptyDir, "ls", "--filter", "status=running")
		require.Error(t, err)

		_, err = runLsSubprocess(ctx, t, emptyDir, "ls", "unexpected-arg")
		require.Error(t, err)
	})
}
