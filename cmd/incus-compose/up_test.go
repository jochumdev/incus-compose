package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/cmd/incus-compose/version"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/project"
)

func TestVersionCommand(t *testing.T) {
	// Not parallel: mutates the package-global version.Version.
	oldVersion := version.Version
	version.Version = "v1.2.3"
	defer func() { version.Version = oldVersion }()

	out := &bytes.Buffer{}
	require.NoError(t, newVersionCommand().Action(t.Context(), &cli.Command{Writer: out}))
	assert.Equal(t, "incus-compose version v1.2.3\n", out.String())
}

func TestResolveHealthdImage(t *testing.T) {
	// Not parallel: mutates the package-global version.Version.
	oldVersion := version.Version
	version.Version = "v1.2.3"
	defer func() { version.Version = oldVersion }()

	assert.Equal(t,
		"ghcr.io/lxc/incus-compose/ic-healthd:1.2.3",
		resolveImageVersion("ghcr.io/lxc/incus-compose/ic-healthd:{version}"),
	)
	assert.Equal(t, "custom:latest", resolveImageVersion("custom:latest"))
}

func TestBuiltServices(t *testing.T) {
	t.Parallel()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"Dockerfile": "FROM docker.io/alpine:latest\n",
		"compose.yaml": `name: built
services:
  app:
    image: localhost/app:latest
    build:
      context: .
  consumer:
    image: localhost/app:latest
  plain:
    image: docker.io/alpine:edge
  dependent:
    image: docker.io/alpine:edge
    depends_on:
      - app
`})

	p, err := project.New().Load(t.Context(), project.LoadFiles([]string{filepath.Join(dir, "compose.yaml")}))
	require.NoError(t, err)

	tests := []struct {
		name string
		args filterResourcesArgs
		want []string
	}{
		{name: "whole project", args: filterResourcesArgs{}, want: []string{"app", "consumer"}},
		{name: "the builder", args: filterResourcesArgs{OnlyServices: []string{"app"}}, want: []string{"app"}},
		{name: "a consumer of the built image", args: filterResourcesArgs{OnlyServices: []string{"consumer"}}, want: []string{"consumer"}},
		{name: "nothing built in scope", args: filterResourcesArgs{OnlyServices: []string{"plain"}}, want: []string{}},
		{
			name: "a dependency is in scope",
			args: filterResourcesArgs{OnlyServices: []string{"dependent"}, WithDependencies: true},
			want: []string{"app"},
		},
		{name: "no-deps drops it again", args: filterResourcesArgs{OnlyServices: []string{"dependent"}}, want: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, builtServices(p, tt.args))
		})
	}
}

func TestParseScale(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		values  []string
		want    map[string]int
		wantErr string
	}{
		{name: "empty", values: nil, want: map[string]int{}},
		{name: "single", values: []string{"web=3"}, want: map[string]int{"web": 3}},
		{name: "zero", values: []string{"web=0"}, want: map[string]int{"web": 0}},
		{name: "multiple", values: []string{"web=3", "api=2"}, want: map[string]int{"web": 3, "api": 2}},
		{name: "last wins", values: []string{"web=2", "web=4"}, want: map[string]int{"web": 4}},
		{name: "a bare service", values: []string{"web"}, wantErr: `"web": must be SERVICE=NUM`},
		{name: "no service", values: []string{"=2"}, wantErr: `"=2": must be SERVICE=NUM`},
		{name: "no count", values: []string{"web="}, wantErr: `"web=": the replica count`},
		{name: "not a number", values: []string{"web=two"}, wantErr: `"web=two": the replica count`},
		{name: "a negative count", values: []string{"web=-1"}, wantErr: `"web=-1": the replica count`},
		{name: "a bad one after a good one", values: []string{"db=1", "web=x"}, wantErr: `"web=x": the replica count`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseScale(tt.values)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestCommandsRejectBadScale runs without a client in the context, so an error
// about the scale also proves it came before anything reached for the server.
func TestCommandsRejectBadScale(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cmd  *cli.Command
		args []string
		want string
	}{
		{name: "up", cmd: newUpCommand(&globalFlags{}), args: []string{"--scale", "web=-1"}, want: `invalid scale "web=-1"`},
		{name: "down", cmd: newDownCommand(&globalFlags{}), args: []string{"--scale", "web=-1"}, want: `invalid scale "web=-1"`},
		{name: "start", cmd: newStartCommand(&globalFlags{}), args: []string{"--scale", "web=-1"}, want: `invalid scale "web=-1"`},
		{name: "stop", cmd: newStopCommand(&globalFlags{}, "stop", ""), args: []string{"--scale", "web=-1"}, want: `invalid scale "web=-1"`},
		{name: "restart", cmd: newRestartCommand(&globalFlags{}), args: []string{"--scale", "web=-1"}, want: `invalid scale "web=-1"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.cmd.Run(t.Context(), append([]string{tt.name}, tt.args...))
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestEmptyScaleVariableIsNoScale(t *testing.T) {
	t.Setenv("INCUS_COMPOSE_SCALE", "")

	err := newUpCommand(&globalFlags{}).Run(t.Context(), []string{"up"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "invalid scale")
}

// TestImageChanged covers what up feeds the recreate teardown: an
// unensured image never recreates, a changed fingerprint does.
func TestImageChanged(t *testing.T) {
	t.Parallel()

	imgAlias := func(target string) *incusApi.ImageAliasesEntry {
		return &incusApi.ImageAliasesEntry{ImageAliasesEntryPut: incusApi.ImageAliasesEntryPut{Target: target}}
	}

	tests := []struct {
		name      string
		baseImage string
		alias     *incusApi.ImageAliasesEntry
		want      bool
	}{
		{
			name:      "an unchanged fingerprint does not recreate",
			baseImage: "same-fingerprint",
			alias:     imgAlias("same-fingerprint"),
			want:      false,
		},
		{
			name:      "a changed fingerprint recreates",
			baseImage: "old-fingerprint",
			alias:     imgAlias("new-fingerprint"),
			want:      true,
		},
		{
			name:      "no ensured alias never recreates",
			baseImage: "old-fingerprint",
			alias:     nil,
			want:      false,
		},
		{
			name:      "an empty alias target never recreates",
			baseImage: "old-fingerprint",
			alias:     imgAlias(""),
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, imageChanged(tt.baseImage, tt.alias))
		})
	}
}

func TestUpCommand_NetworkDriverFlag(t *testing.T) {
	t.Parallel()

	cmd := newUpCommand(&globalFlags{})
	var netDriverFlag *cli.StringFlag
	for _, f := range cmd.Flags {
		sf, ok := f.(*cli.StringFlag)
		if ok && sf.Name == "network-driver" {
			netDriverFlag = sf
			break
		}
	}

	require.NotNil(t, netDriverFlag, "network-driver flag must be defined on up command")
	assert.Equal(t, []string{"INCUS_COMPOSE_NETWORK_DRIVER"}, netDriverFlag.Sources.EnvKeys())

	// Test validator
	require.NotNil(t, netDriverFlag.Validator)
	assert.NoError(t, netDriverFlag.Validator(""))
	assert.NoError(t, netDriverFlag.Validator("auto"))
	assert.NoError(t, netDriverFlag.Validator("ovn"))
	assert.NoError(t, netDriverFlag.Validator("bridge"))
	assert.Error(t, netDriverFlag.Validator("invalid"))
	assert.Error(t, netDriverFlag.Validator("macvlan"))
}

func TestUpCommand_NetworkUplinkFlag(t *testing.T) {
	t.Parallel()

	cmd := newUpCommand(&globalFlags{})
	var netUplinkFlag *cli.StringFlag
	for _, f := range cmd.Flags {
		sf, ok := f.(*cli.StringFlag)
		if ok && sf.Name == "network-uplink" {
			netUplinkFlag = sf
			break
		}
	}

	require.NotNil(t, netUplinkFlag, "network-uplink flag must be defined on up command")
	assert.Equal(t, []string{"INCUS_COMPOSE_NETWORK_UPLINK"}, netUplinkFlag.Sources.EnvKeys())
}

func TestNetworkLoadOptions(t *testing.T) {
	t.Parallel()

	cmd := newUpCommand(&globalFlags{})
	var capturedOpts []project.LoadOption
	cmd.Action = func(_ context.Context, c *cli.Command) error {
		capturedOpts = networkLoadOptions(c.String("network-driver"), c.String("network-uplink"))
		return nil
	}

	err := cmd.Run(t.Context(), []string{"up", "--network-driver=ovn", "--network-uplink=incusbr0"})
	require.NoError(t, err)

	loadOpts := project.NewLoadOptions(capturedOpts...)
	assert.Equal(t, "ovn", loadOpts.NetworkDriver)
	assert.Equal(t, "incusbr0", loadOpts.NetworkUplink)
}

func TestUp_PreStartSeedsNotForwardedToMainInstance(t *testing.T) {
	t.Parallel()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"app.conf":  "listen 80;",
		"etc/dummy": "",
		"compose.yaml": `name: test-seed
services:
  web:
    image: docker.io/nginx:alpine
    volumes:
      - type: bind
        source: ./app.conf
        target: /etc/nginx/app.conf
        x-incus-compose:
          seed: true
      - type: bind
        source: ./etc
        target: /etc/nginx
    pre_start:
      - command: ["echo", "init"]
`,
	})

	composeFile := filepath.Join(dir, "compose.yaml")
	p, err := project.New().Load(t.Context(), project.LoadFiles([]string{composeFile}))
	require.NoError(t, err)

	c := client.NewOfflineClient(t.Context(), "default")
	resources, err := p.Resources(t.Context(), c)
	require.NoError(t, err)

	var inst *client.Instance
	for _, res := range resources["web"] {
		i, ok := res.(*client.Instance)
		if ok {
			inst = i
			break
		}
	}
	require.NotNil(t, inst)
	require.Len(t, inst.Config.PreRun, 1)

	runner := inst.Config.PreRun[0]
	require.Len(t, runner.Config.Files, 1, "runner should receive the volume seed file")
	assert.Equal(t, "/etc/nginx/app.conf", runner.Config.Files[0].Target)

	assert.Empty(t, inst.Config.Files, "main instance should not re-seed the volume file")
}

func TestBatchStaleInstances(t *testing.T) {
	t.Parallel()

	c := client.NewOfflineClient(t.Context(), "default")
	makeInst := func(name string) client.Resource {
		r, err := c.Resource(client.KindInstance, name, &client.InstanceConfig{ServiceName: "web"})
		require.NoError(t, err)
		return r
	}

	items := []client.Resource{makeInst("web-1"), makeInst("web-2"), makeInst("web-3")}

	// nil parallelism defaults to 1 per batch
	batches := batchStaleInstances(items, nil)
	require.Len(t, batches, 3)
	assert.Len(t, batches[0], 1)

	// parallelism == 2 splits into [2, 1]
	two := uint64(2)
	batches = batchStaleInstances(items, &two)
	require.Len(t, batches, 2)
	assert.Len(t, batches[0], 2)
	assert.Len(t, batches[1], 1)

	// parallelism == 0 puts all in one batch
	zero := uint64(0)
	batches = batchStaleInstances(items, &zero)
	require.Len(t, batches, 1)
	assert.Len(t, batches[0], 3)
}

func TestBuildStaleBatches(t *testing.T) {
	t.Parallel()

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `name: test-batches
services:
  plain:
    image: docker.io/alpine:edge
  rolling:
    image: docker.io/alpine:edge
    deploy:
      update_config:
        parallelism: 1
        delay: 2s
        failure_action: continue
        order: start-first
`,
	})

	p, err := project.New().Load(t.Context(), project.LoadFiles([]string{filepath.Join(dir, "compose.yaml")}))
	require.NoError(t, err)

	c := client.NewOfflineClient(t.Context(), "default")
	makeInst := func(name, svc string) client.Resource {
		r, err := c.Resource(client.KindInstance, name, &client.InstanceConfig{ServiceName: svc})
		require.NoError(t, err)
		return r
	}

	stalePlain := []client.Resource{makeInst("plain-1", "plain"), makeInst("plain-2", "plain")}
	batches := buildStaleBatches(p, c, stalePlain, []string{"plain", "rolling"})
	require.Len(t, batches, 1)
	assert.Len(t, batches[0].instances, 2)
	assert.False(t, batches[0].startInBatch)

	staleRolling := []client.Resource{makeInst("rolling-1", "rolling"), makeInst("rolling-2", "rolling")}
	batches = buildStaleBatches(p, c, staleRolling, []string{"plain", "rolling"})
	require.Len(t, batches, 2)
	assert.True(t, batches[0].startInBatch)
	assert.Equal(t, "continue", batches[0].failureAction)
}
