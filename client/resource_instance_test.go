package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/shared"
)

// ----------------------------------------------------------------------------
// SanitizeInstanceName Tests
// ----------------------------------------------------------------------------

func TestSanitizeInstanceName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		input             string
		expected          string
		checkHashFallback bool
	}{
		{
			name:     "simple name",
			input:    "web",
			expected: "web",
		},
		{
			name:     "underscore replacement",
			input:    "my_service",
			expected: "my-service",
		},
		{
			name:     "uppercase to lowercase",
			input:    "MyService",
			expected: "myservice",
		},
		{
			name:     "special characters",
			input:    "my service!",
			expected: "my-service",
		},
		{
			name:              "very long name uses hash",
			input:             "this-is-a-very-long-service-name-that-exceeds-the-63-character-limit-for-incus-instances",
			checkHashFallback: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := SanitizeIncusName(tt.input, -1)

			if tt.checkHashFallback {
				require.Len(t, result, 32)
				require.Regexp(t, "^[0-9a-f]{32}$", result)
			} else {
				require.Equal(t, tt.expected, result)
			}
			require.LessOrEqual(t, len(result), MaxIncusNameLen)
		})
	}
}

// TestResolveEntrypoint covers the compose entrypoint/command combinations.
func TestResolveEntrypoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		imageEntrypoint string
		entrypoint      []string
		command         []string
		want            string
	}{
		{
			name: "neither set leaves the image alone",
			want: "",
		},
		{
			name:            "command alone keeps the image entrypoint and replaces its command",
			imageEntrypoint: "caddy",
			command:         []string{"httpd", "-f"},
			want:            "caddy httpd -f",
		},
		{
			name:    "command alone against an image with no entrypoint is the command",
			command: []string{"redis-server", "--appendonly", "yes"},
			want:    "redis-server --appendonly yes",
		},
		{
			name:       "entrypoint alone replaces the image argv",
			entrypoint: []string{"httpd", "-f", "-p", "8080"},
			want:       "httpd -f -p 8080",
		},
		{
			name:       "entrypoint and command concatenate",
			entrypoint: []string{"/bin/sh", "-c"},
			command:    []string{"echo hello"},
			want:       "/bin/sh -c 'echo hello'",
		},
		{
			name:       "empty entrypoint with a command runs the command alone",
			entrypoint: []string{},
			command:    []string{"httpd", "-f"},
			want:       "httpd -f",
		},
		{
			name:       "entrypoint discards the image entrypoint entirely",
			entrypoint: []string{"httpd"},
			want:       "httpd",
		},
		{
			name:       "arguments needing quotes survive the round trip",
			entrypoint: []string{"/bin/sh", "-c", `echo "a b" && $HOME`},
			want:       `/bin/sh -c 'echo "a b" && $HOME'`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, resolveEntrypoint(tt.imageEntrypoint, tt.entrypoint, tt.command))
		})
	}
}

func TestInstanceCreateRejectsInvalidGroupAdd(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		groupAdd     []string
		instanceType incusApi.InstanceType
		want         string
	}{
		{
			name:     "named group",
			groupAdd: []string{"staff"},
			want:     `invalid group_add GID "staff"`,
		},
		{
			name:     "empty GID",
			groupAdd: []string{""},
			want:     `invalid group_add GID ""`,
		},
		{
			name:     "GID over uint32",
			groupAdd: []string{"4294967296"},
			want:     `invalid group_add GID "4294967296"`,
		},
		{
			name:         "virtual machine",
			groupAdd:     []string{"12345"},
			instanceType: incusApi.InstanceTypeVM,
			want:         "group_add is not supported for virtual machines",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewOfflineClient(t.Context(), "test")
			res, err := c.Resource(KindInstance, "web", &InstanceConfig{
				Type:     tt.instanceType,
				GroupAdd: tt.groupAdd,
			})
			require.NoError(t, err)

			inst, ok := res.(*Instance)
			require.True(t, ok)

			err = inst.create(t.Context())
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// TestInstanceEnsureAddsMissingConfigOnly pins that Ensure compares keys, not
// values: a missing one is added, an existing one keeps what it holds.
func TestInstanceEnsureAddsMissingConfigOnly(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "ensure-addmissing-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	create, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image: image.Name(),
		Extensions: map[string]string{
			HealthStatusKey: shared.HealthStatusStarting,
			"user.keep.me":  "original",
		},
	})
	require.NoError(t, err)

	stack := NewStack(c)
	stack.Add(image, create)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	conn, err := c.Connection()
	require.NoError(t, err)

	inst, ok := create.(*Instance)
	require.True(t, ok)

	// Stand in for ic-healthd reporting, and for a key nobody declared.
	require.NoError(t, conn.PatchInstanceConfig(ctx, c.incusProject, inst.IncusName(), map[string]string{
		HealthStatusKey: HealthStatusHealthy,
		"user.theirs":   "set-by-hand",
	}))

	// Declare one new key, and a different value for one already carried.
	inst.Config.Extensions["user.added.later"] = "true"
	inst.Config.Extensions["user.keep.me"] = "changed"
	inst.Config.ConfigHash = "v1:later"

	require.NoError(t, RunAction(ctx, inst, ActionEnsure))

	got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)

	require.Equal(t, "true", got.Config["user.added.later"], "a declared key the instance lacks must be added")
	require.Equal(t, HealthStatusHealthy, got.Config[HealthStatusKey],
		"an existing key keeps its value: resetting this would undo ic-healthd on every up")
	require.Equal(t, "original", got.Config["user.keep.me"],
		"a changed value still needs --recreate; keys are compared, values are not")
	require.Equal(t, "set-by-hand", got.Config["user.theirs"], "a key nobody declared must survive")
	require.NotContains(t, got.Config, ConfigHashKey, "the hash is written at create only, never added to an older instance")
}

// TestInstanceStartFastExit pins that reading an instance whose main process is
// just gone does not fail with the "Invalid PID -1" Incus answers then.
func TestInstanceStartFastExit(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "fast-exit-")

	image, err := c.Resource(KindImage, "docker.io/alpine:latest", &ImageConfig{})
	require.NoError(t, err)
	inst, err := c.Resource(KindInstance, "fast", &InstanceConfig{
		Image:      image.Name(),
		Entrypoint: []string{"true"},
	})
	require.NoError(t, err)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	// One start hits the moment only sometimes.
	for range 20 {
		err := RunAction(ctx, inst, ActionStart, OptionNoHealthd())
		if err != nil {
			require.NotContains(t, err.Error(), "Invalid PID")
		}
	}
}

// TestInstanceConfigPatchOnlyTouchesNamedKeys pins the semantics
// SetHealthCheckingStopped relies on.
func TestInstanceConfigPatchOnlyTouchesNamedKeys(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "patch-config-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image: image.Name(),
		Extensions: map[string]string{
			HealthStatusKey:             shared.HealthStatusStarting,
			HealthStoppedKey:            "true",
			HealthKeyPrefix + "restart": "unless-stopped",
			"user.keep.me":              "untouched",
		},
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))
	require.True(t, inst.IsEnsured())

	conn, err := c.Connection()
	require.NoError(t, err)

	before, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)
	require.NotEmpty(t, before.Description, "fixture needs a description to detect wiping")
	require.NotEmpty(t, before.Devices, "fixture needs devices to detect wiping")

	// Stand in for ic-healthd writing its own key.
	require.NoError(t, conn.PatchInstanceConfig(ctx, c.incusProject, inst.IncusName(),
		map[string]string{HealthStatusKey: HealthStatusHealthy}))

	require.NoError(t, inst.SetHealthCheckingStopped(ctx, false))

	got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)

	require.Equal(t, "false", got.Config[HealthStoppedKey], "the key we asked for must be written")
	require.Equal(t, HealthStatusHealthy, got.Config[HealthStatusKey], "another writer's key must survive")
	require.Equal(t, "unless-stopped", got.Config[HealthKeyPrefix+"restart"])
	require.Equal(t, "untouched", got.Config["user.keep.me"])
	require.Equal(t, before.Description, got.Description, "PATCH must not wipe the description")
	require.Equal(t, before.Devices, got.Devices, "PATCH must not wipe devices")
	require.Equal(t, before.Profiles, got.Profiles, "PATCH must not wipe profiles")
	require.Equal(t, before.Architecture, got.Architecture, "PATCH must not wipe the architecture")
}

func TestInstanceAddConfigs(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "add-configs-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image: image.Name(),
		Extensions: map[string]string{
			"user.existing": "original-val",
		},
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))
	require.True(t, inst.IsEnsured())

	err = inst.AddConfigs(ctx, map[string]string{
		"user.existing": "new-val",
		"user.fresh":    "added-val",
	})
	require.NoError(t, err)

	conn, err := c.Connection()
	require.NoError(t, err)

	got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)

	assert.Equal(t, "original-val", got.Config["user.existing"], "existing config key must be skipped")
	assert.Equal(t, "added-val", got.Config["user.fresh"], "new config key must be added")
}

// TestCloneInstancesFollowLifecycleEvents pins that instances on a cloned client
// are kept fresh by the project client's listener; nothing else wakes them.
func TestCloneInstancesFollowLifecycleEvents(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "clone-events-")

	// A phase of restart: its own hooks and its own resources.
	rc := c.Clone()

	imageResource, err := rc.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := rc.Resource(KindInstance, "web", &InstanceConfig{
		Image:      image.Name(),
		Extensions: map[string]string{HealthStatusKey: shared.HealthStatusStarting},
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(rc)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	conn, err := c.Connection()
	require.NoError(t, err)

	// Stand in for ic-healthd reporting a verdict, once the wait below is parked.
	go func() {
		time.Sleep(2 * time.Second)

		_ = conn.PatchInstanceConfig(ctx, c.incusProject, inst.IncusName(),
			map[string]string{HealthStatusKey: HealthStatusHealthy})
	}()

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	require.NoError(t, inst.waitForHealthCheck(waitCtx),
		"the wait must be woken by the listener, which only reaches resources it knows about")
}

// TestFetchIntoAStateLeavesTheInstanceAlone pins the property the health wait
// rests on: a fetch handed a state of its own publishes nothing, so a poll
// cannot rewind a verdict another instance is waiting for.
//
// The client is deliberately never opened. Its event listener is the only other
// thing allowed to replace the published state, and it would race the pointer
// comparison below.
func TestFetchIntoAStateLeavesTheInstanceAlone(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	gc, err := NewTestClient(testContext(t))
	require.NoError(t, err)

	name := "fetch-isolation-" + strings.ToLower(shared.RandString(12))
	c, err := createProjectClient(gc, name)
	require.NoError(t, err)

	deleteProjectOnCleanup(t, gc, name)

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image:      image.Name(),
		Extensions: map[string]string{HealthStatusKey: shared.HealthStatusStarting},
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	require.NoError(t, inst.fetch(ctx, nil))
	published := inst.State()
	require.False(t, healthy(published), "it is not healthy before anyone reports")

	conn, err := c.Connection()
	require.NoError(t, err)
	require.NoError(t, conn.PatchInstanceConfig(ctx, c.incusProject, inst.IncusName(),
		map[string]string{HealthStatusKey: HealthStatusHealthy}))

	local := &InstanceState{}
	require.NoError(t, inst.fetch(ctx, local))

	assert.True(t, healthy(local), "the caller's own state sees the verdict")
	assert.Same(t, published, inst.State(), "the instance's state was not replaced")
}

// TestInstanceStoppedLeavesTheStatusAlone pins the single-writer rule: a stop
// writes the intent marker ic-healthd reads, and nothing else.
func TestInstanceStoppedLeavesTheStatusAlone(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "stopped-status-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image: image.Name(),
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	// Healthd is on by default, which is the case this pins.
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	conn, err := c.Connection()
	require.NoError(t, err)

	got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)
	require.Empty(t, got.Config[HealthStatusKey],
		"with a daemon to report, the instance is created without a status of its own")

	// Stand in for ic-healthd having reported on it.
	require.NoError(t, conn.PatchInstanceConfig(ctx, c.incusProject, inst.IncusName(),
		map[string]string{HealthStatusKey: HealthStatusHealthy}))

	require.NoError(t, inst.SetHealthCheckingStopped(ctx, true))

	got, _, err = conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)
	require.Equal(t, "true", got.Config[HealthStoppedKey], "the marker is what a stop writes")
	require.Equal(t, HealthStatusHealthy, got.Config[HealthStatusKey],
		"the status is the daemon's alone; it writes stopped from the event it sees")

	require.NoError(t, inst.SetHealthCheckingStopped(ctx, false))

	got, _, err = conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)
	require.Equal(t, "false", got.Config[HealthStoppedKey])
	require.Equal(t, HealthStatusHealthy, got.Config[HealthStatusKey])
}

// TestInstanceWithoutHealthdReportsUnknown pins the other half of the rule:
// with no daemon to report, the instance says so.
func TestInstanceWithoutHealthdReportsUnknown(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "nohealthd-status-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	image, ok := imageResource.(*Image)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image: image.Name(),
	})
	require.NoError(t, err)
	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).
		Run(ctx, ActionEnsure, OptionCreate(), OptionNoHealthd()))

	conn, err := c.Connection()
	require.NoError(t, err)

	got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
	require.NoError(t, err)
	require.Equal(t, shared.HealthStatusUnknown, got.Config[HealthStatusKey])
	require.Empty(t, got.Config[HealthStoppedKey], "there is no daemon to hold back")
}

// TestInstanceFileUnderAVolume pins that a file targeted inside a volume is
// written into the volume, not into the rootfs the mount then hides.
func TestInstanceFileUnderAVolume(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "file-in-volume-")

	imgRes, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	volRes, err := c.Resource(KindStorageVolume, "conf", &StorageVolumeConfig{
		Shifted:       true,
		ImageResource: imgRes,
	})
	require.NoError(t, err)

	vol, ok := volRes.(*StorageVolume)
	require.True(t, ok)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image:      imgRes.Name(),
		Resources:  []Resource{imgRes, volRes},
		Extensions: map[string]string{"oci.entrypoint": "sh"},
		Devices: []InstanceDevice{{
			Name: "imgvol-etc-nginx-conf-d",
			Config: InstanceDeviceConfig{
				DeviceType: InstanceDeviceTypeDisk,
				Disk: InstanceDeviceDiskConfig{
					StorageVolumeConfig: &vol.Config,
					Source:              vol.IncusName(),
					Path:                "/etc/nginx/conf.d",
					Shift:               true,
				},
			},
		}},
		Files: []InstanceFile{{
			Target:    "/etc/nginx/conf.d/site.conf",
			Content:   NewReaderFromBytes([]byte("server { listen 8080; }\n")),
			Mode:      0o644,
			Overwrite: true,
		}},
	})
	require.NoError(t, err)

	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(imgRes, volRes, instRes)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, inst, ActionStart, OptionNoHealthd()))

	// The volume holds it under the mount point's path.
	vc, err := vol.SFTP(ctx)
	require.NoError(t, err)

	defer func() { _ = vc.Close() }()

	inVolume, err := vc.Lstat("/site.conf")
	require.NoError(t, err, "the file must be in the volume, not in the rootfs the volume hides")
	assert.Equal(t, int64(24), inVolume.Size())

	// And a running instance sees it where the compose file asked for it.
	conn, err := c.Connection()
	require.NoError(t, err)

	ic, err := conn.GetInstanceFileSFTP(ctx, c.incusProject, inst.IncusName())
	require.NoError(t, err)

	defer func() { _ = ic.Close() }()

	_, err = ic.Lstat("/etc/nginx/conf.d/site.conf")
	require.NoError(t, err, "the running instance must see the file at its target")
}

// TestInstanceFilePushedTwice pins that a file pushed again keeps its content.
// `up` starts a recreated instance in its batch and then again in its start
// pass, and the reader drained by the first push truncated the file to nothing.
func TestInstanceFilePushedTwice(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "push-twice-")

	imgRes, err := c.Resource(KindImage, "docker.io/library/busybox:glibc", &ImageConfig{})
	require.NoError(t, err)

	instRes, err := c.Resource(KindInstance, "app", &InstanceConfig{
		Image:     imgRes.Name(),
		Resources: []Resource{imgRes},
		Files: []InstanceFile{{
			Target:    "/run/secrets/db_password",
			Content:   NewReaderFromBytes([]byte("super-secret-password")),
			Mode:      0o600,
			Overwrite: true,
		}},
	})
	require.NoError(t, err)

	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(imgRes, instRes)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	require.NoError(t, inst.PushFiles(ctx, nil))
	require.NoError(t, inst.PushFiles(ctx, nil))

	conn, err := c.Connection()
	require.NoError(t, err)

	ic, err := conn.GetInstanceFileSFTP(ctx, c.incusProject, inst.IncusName())
	require.NoError(t, err)

	defer func() { _ = ic.Close() }()

	f, err := ic.Open("/run/secrets/db_password")
	require.NoError(t, err)

	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, "super-secret-password", string(content), "the second push must not truncate the file")
}

func TestInstanceGroupAdd(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "group-add-")

	imageResource, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	tests := []struct {
		name   string
		config *InstanceConfig
		groups []string
		rawLXC string
	}{
		{
			name: "compose groups",
			config: &InstanceConfig{
				Image:     imageResource.Name(),
				Resources: []Resource{imageResource},
				GroupAdd:  []string{"12345", "12345", "23456"},
				Extensions: map[string]string{
					"oci.entrypoint": "sh",
				},
			},
			groups: []string{"12345", "23456"},
			rawLXC: "lxc.init.groups = 12345,23456",
		},
		{
			name: "raw lxc overrides compose groups",
			config: &InstanceConfig{
				Image:     imageResource.Name(),
				Resources: []Resource{imageResource},
				GroupAdd:  []string{"12345", "12345", "23456"},
				Extensions: map[string]string{
					"oci.entrypoint": "sh",
					"raw.lxc":        "lxc.init.groups = 34567\n",
				},
			},
			groups: []string{"34567"},
			rawLXC: "lxc.init.groups = 34567",
		},
	}

	var instances []*Instance
	stack := NewStack(c)
	stack.Add(imageResource)
	for _, tt := range tests {
		instRes, err := c.Resource(KindInstance, tt.name, tt.config)
		require.NoError(t, err)

		inst, ok := instRes.(*Instance)
		require.True(t, ok)
		instances = append(instances, inst)
		stack.Add(inst)
	}

	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	conn, err := c.Connection()
	require.NoError(t, err)

	for i, inst := range instances {
		require.NoError(t, RunAction(ctx, inst, ActionStart, OptionNoHealthd()))

		got, _, err := conn.GetInstance(ctx, c.incusProject, inst.IncusName(), nil)
		require.NoError(t, err)
		assert.Contains(t, got.Config["raw.lxc"], tests[i].rawLXC)

		var command string
		for groupIndex, group := range tests[i].groups {
			if groupIndex > 0 {
				command += " && "
			}
			command += "grep '^Groups:' /proc/1/status | grep -qw '" + group + "'"
		}
		command += " && touch /tmp/group-add-ok"
		require.NoError(t, inst.Exec(ctx, "sh", "-c", command))

		sftp, err := conn.GetInstanceFileSFTP(ctx, c.incusProject, inst.IncusName())
		require.NoError(t, err)
		_, err = sftp.Lstat("/tmp/group-add-ok")
		require.NoError(t, err, "the init process should have the requested supplementary groups")
		require.NoError(t, sftp.Close())
	}
}

// TestInstanceWaitIPsWithoutNIC pins that an instance with no NIC, which is
// what `network_mode: none` gives, does not wait out the timeout for an
// address that cannot come.
func TestInstanceWaitIPsWithoutNIC(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "waitips-no-nic-")

	imgRes, err := c.Resource(KindImage, "docker.io/library/busybox:glibc", &ImageConfig{})
	require.NoError(t, err)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image:      imgRes.Name(),
		Resources:  []Resource{imgRes},
		Extensions: map[string]string{"oci.entrypoint": "sh"},
	})
	require.NoError(t, err)

	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(imgRes, instRes)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, inst, ActionStart, OptionNoHealthd()))

	start := time.Now()
	ips, err := inst.WaitIPs(ctx, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, ips)
	assert.Less(t, time.Since(start), 10*time.Second, "must not wait for an address with no NIC")
}

// TestInstancePrefetchVolumes pins that a path the image declares as a volume
// gets one of its own, prefetched, and that a declared mount wins over it.
func TestInstancePrefetchVolumes(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "prefetch-volumes-")

	// isso declares /config and /db, and keeps a database in the second.
	imgRes, err := c.Resource(KindImage, "ghcr.io/isso-comments/isso:latest", &ImageConfig{})
	require.NoError(t, err)

	declared, err := c.Resource(KindStorageVolume, "mine", &StorageVolumeConfig{})
	require.NoError(t, err)

	instRes, err := c.Resource(KindInstance, "isso", &InstanceConfig{
		ServiceName: "isso",
		Image:       imgRes.Name(),
		Resources:   []Resource{imgRes, declared},
		Extensions:  map[string]string{"oci.entrypoint": "sh"},
		Devices: []InstanceDevice{{
			Name: "vol-mine",
			Config: InstanceDeviceConfig{
				DeviceType: InstanceDeviceTypeDisk,
				Disk: InstanceDeviceDiskConfig{
					StorageVolumeConfig: &StorageVolumeConfig{Pool: c.Config().DefaultStoragePool},
					Source:              declared.IncusName(),
					Path:                "/config",
				},
			},
		}},
	})
	require.NoError(t, err)

	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(imgRes, declared, instRes)
	require.NoError(t, stack.ForAction(ActionEnsure).Run(ctx, ActionEnsure, OptionCreate()))

	require.Equal(t, []string{"/config", "/db"}, imgRes.(*Image).State().Volumes)

	devices := inst.State().IncusInstance.Devices
	require.Contains(t, devices, "imgvol-db", "the image declares /db and nothing else mounts there")
	assert.Equal(t, "/db", devices["imgvol-db"]["path"])
	assert.NotContains(t, devices, "imgvol-config", "a declared mount at the same target wins")

	// The volume it points at is one this client holds and can act on.
	auto, err := c.Resource(KindStorageVolume, prefetchVolumeName("isso", "/db"), nil)
	require.NoError(t, err)
	assert.Equal(t, devices["imgvol-db"]["source"], auto.IncusName())

	// A second client, which never created any of it, finds the same volume
	// through the instance alone - what down and backup rely on.
	other := c.Clone()

	adopted, err := other.Resource(KindInstance, "isso", &InstanceConfig{ServiceName: "isso"})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, adopted, ActionEnsure))

	found, err := other.Resource(KindStorageVolume, prefetchVolumeName("isso", "/db"), nil)
	require.NoError(t, err, "an instance must name its own volumes without its image")
	assert.Equal(t, auto.IncusName(), found.IncusName())
}

// TestInstancePauseUnpause covers the freeze/unfreeze round trip and the
// guards on either side of it.
func TestInstancePauseUnpause(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "pause-")

	image, err := c.Resource(KindImage, "docker.io/alpine:edge", &ImageConfig{})
	require.NoError(t, err)

	instRes, err := c.Resource(KindInstance, "web", &InstanceConfig{
		Image:      image.Name(),
		Extensions: map[string]string{"oci.entrypoint": "sh"},
	})
	require.NoError(t, err)

	inst, ok := instRes.(*Instance)
	require.True(t, ok)

	stack := NewStack(c)
	stack.Add(image, inst)
	require.NoError(t, stack.ForAction(ActionEnsure).
		Run(ctx, ActionEnsure, OptionCreate(), OptionNoHealthd()))

	require.ErrorIs(t, RunAction(ctx, inst, ActionPause), ErrNotRunning,
		"a stopped instance has nothing to freeze")

	require.NoError(t, RunAction(ctx, inst, ActionStart, OptionNoHealthd()))
	require.True(t, inst.Running())

	require.NoError(t, RunAction(ctx, inst, ActionPause))
	assert.True(t, inst.Frozen())
	assert.False(t, inst.Running(), "frozen and running never both hold")

	// The marker is what keeps ic-healthd from restarting out of the pause.
	assert.Equal(t, "true", inst.State().IncusInstance.Config[HealthStoppedKey])

	assert.ErrorIs(t, RunAction(ctx, inst, ActionPause), ErrPaused)

	require.NoError(t, RunAction(ctx, inst, ActionUnpause))
	assert.True(t, inst.Running())
	assert.False(t, inst.Frozen())
	assert.Equal(t, "false", inst.State().IncusInstance.Config[HealthStoppedKey])

	assert.ErrorIs(t, RunAction(ctx, inst, ActionUnpause), ErrNotPaused)
}

func TestInstanceConfigChanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		state  *InstanceState
		config string
		want   bool
	}{
		{name: "no state", state: &InstanceState{}, config: "v1:a"},
		{name: "no label", state: &InstanceState{IncusInstance: &incusApi.Instance{}}, config: "v1:a"},
		{name: "equal", state: &InstanceState{IncusInstance: &incusApi.Instance{InstancePut: incusApi.InstancePut{Config: map[string]string{ConfigHashKey: "v1:a"}}}}, config: "v1:a"},
		{name: "differ", state: &InstanceState{IncusInstance: &incusApi.Instance{InstancePut: incusApi.InstancePut{Config: map[string]string{ConfigHashKey: "v1:b"}}}}, config: "v1:a", want: true},
		{name: "empty config hash", state: &InstanceState{IncusInstance: &incusApi.Instance{InstancePut: incusApi.InstancePut{Config: map[string]string{ConfigHashKey: "v1:b"}}}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			inst := &Instance{Config: InstanceConfig{ConfigHash: tt.config}}
			inst.state.Store(tt.state)

			require.Equal(t, tt.want, inst.ConfigChanged())
		})
	}
}

// TestImageOverridden pins when an updater's image override holds against the
// service's image.
func TestImageOverridden(t *testing.T) {
	t.Parallel()

	const image = "docker.io/library/busybox:1.36-glibc"

	tests := []struct {
		name   string
		config map[string]string
		want   bool
	}{
		{name: "in force", config: map[string]string{ImageOverrideKey: "docker.io/library/busybox:1.37-glibc", ImageOverrideOfKey: image}, want: true},
		{name: "no override", config: map[string]string{ImageOverrideOfKey: image}},
		{name: "no override-of", config: map[string]string{ImageOverrideKey: "docker.io/library/busybox:1.37-glibc"}},
		{name: "set against another image", config: map[string]string{ImageOverrideKey: "docker.io/library/busybox:1.37-glibc", ImageOverrideOfKey: "docker.io/library/busybox:1.35-glibc"}},
		{name: "no keys", config: map[string]string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, ImageOverridden(tt.config, image))
		})
	}
}

// TestIsIdmapRace pins the start retry to the refusal incusd gives while a
// container sharing the volume is still being created, as CI saw it.
func TestIsIdmapRace(t *testing.T) {
	t.Parallel()

	assert.False(t, isIdmapRace(nil))
	assert.False(t, isIdmapRace(errors.New("Failed to start device \"data\": no such file")))
	assert.True(t, isIdmapRace(errors.New(`starting an instance: Failed to start device "incus-compose-tools": Failed mounting volume: Failed shifting custom storage volume "vol-incus-compose-tools" on storage pool "local": Idmaps of container "web-2-pre-start-0" and storage volume "vol-incus-compose-tools" are not identical`)))
	assert.True(t, isIdmapRace(errors.New("Idmaps of container and storage volume are not identical")))
}

func TestClashedProxyDevice(t *testing.T) {
	t.Parallel()

	// The messages are what incusd returned on a start whose proxy listen was
	// taken; the IPv6 one names 0.0.0.0 after the bracketed address.
	tcp := "Error occurred when starting proxy device: Error: Failed to listen on 0.0.0.0:40000: listen tcp 0.0.0.0:40000: bind: address already in use"
	ipv6 := "Error occurred when starting proxy device: Error: Failed to listen on [::]:40000: listen tcp 0.0.0.0:40000: bind: address already in use"
	udp := "Error occurred when starting proxy device: Error: listen udp 0.0.0.0:40000: bind: address already in use"

	devices := map[string]map[string]string{
		"proxy-tcp-auto-8888": {"type": "proxy", "listen": "tcp:0.0.0.0:40000", "connect": "tcp:127.0.0.1:8888"},
		"proxy-tcp-auto-80":   {"type": "proxy", "listen": "tcp:0.0.0.0:40001", "connect": "tcp:127.0.0.1:80"},
		"proxy-udp-auto-53":   {"type": "proxy", "listen": "udp:0.0.0.0:40000", "connect": "udp:127.0.0.1:53"},
		"eth0":                {"type": "nic", "network": "default"},
	}

	auto80 := map[string]map[string]string{
		"proxy-tcp-auto-80": {"type": "proxy", "listen": "tcp:0.0.0.0:40000", "connect": "tcp:127.0.0.1:80"},
	}
	generated := InstanceDevice{Name: "proxy-tcp-auto-80", Config: InstanceDeviceConfig{
		DeviceType: InstanceDeviceTypeProxy,
		Proxy:      InstanceDeviceProxyConfig{ListenType: "tcp", ListenRange: EphemeralPortRange, ConnectPort: 80},
	}}
	raw := InstanceDevice{Name: "proxy-tcp-auto-80", Config: InstanceDeviceConfig{
		DeviceType: InstanceDeviceTypeProxy,
		Extensions: auto80["proxy-tcp-auto-80"],
	}}

	tests := []struct {
		name     string
		err      string
		devices  map[string]map[string]string
		declared []InstanceDevice
		want     string
	}{
		{name: "tcp", err: tcp, devices: devices, want: "proxy-tcp-auto-8888"},
		{
			name: "ipv6 listen",
			err:  ipv6,
			devices: map[string]map[string]string{
				"proxy-tcp-auto-8888": {"type": "proxy", "listen": "tcp:[::]:40000", "connect": "tcp:127.0.0.1:8888"},
			},
			want: "proxy-tcp-auto-8888",
		},
		{name: "udp", err: udp, devices: devices, want: "proxy-udp-auto-53"},
		{
			name:    "udp empty host",
			err:     "Error occurred when starting proxy device: Error: listen udp :40000: bind: address already in use",
			devices: devices,
			want:    "proxy-udp-auto-53",
		},
		{
			name: "instance-bound proxy",
			err:  tcp,
			devices: map[string]map[string]string{
				"proxy-tcp-auto-8888": {"type": "proxy", "bind": "instance", "listen": "tcp:0.0.0.0:40000", "connect": "tcp:127.0.0.1:8888"},
			},
		},
		{
			name: "fixed port",
			err:  tcp,
			devices: map[string]map[string]string{
				"proxy-tcp-40000": {"type": "proxy", "listen": "tcp:0.0.0.0:40000", "connect": "tcp:127.0.0.1:8888"},
			},
		},
		{
			name: "nat proxy",
			err:  tcp,
			devices: map[string]map[string]string{
				"proxy-tcp-auto-8888": {"type": "proxy", "listen": "tcp:0.0.0.0:40000", "connect": "tcp:10.0.0.2:8888", "nat": "true"},
			},
		},
		{
			name: "another port",
			err:  tcp,
			devices: map[string]map[string]string{
				"proxy-tcp-auto-80": {"type": "proxy", "listen": "tcp:0.0.0.0:4000", "connect": "tcp:127.0.0.1:80"},
			},
		},
		{name: "generated", err: tcp, devices: auto80, declared: []InstanceDevice{generated}, want: "proxy-tcp-auto-80"},
		{name: "raw", err: tcp, devices: auto80, declared: []InstanceDevice{raw}},
		{name: "raw over generated", err: tcp, devices: auto80, declared: []InstanceDevice{generated, raw}},
		{name: "unrelated error", err: "Failed to start device \"eth0\": no such network", devices: devices},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := clashedProxyDevice(errors.New(tt.err), tt.devices, tt.declared)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveLocalVolumeTarget(t *testing.T) {
	t.Parallel()

	type volSpec struct {
		name     string
		pool     string
		location string
	}

	tests := []struct {
		name      string
		explicit  string
		volumes   []volSpec
		want      string
		wantErr   bool
		wantTerms []string
	}{
		{
			name: "empty target and no volumes",
			want: "",
		},
		{
			name:    "empty target with single local volume",
			volumes: []volSpec{{name: "ic-dns", pool: "local", location: "node2"}},
			want:    "node2",
		},
		{
			name: "empty target with two local volumes on same member",
			volumes: []volSpec{
				{name: "a", pool: "local", location: "node2"},
				{name: "b", pool: "local", location: "node2"},
			},
			want: "node2",
		},
		{
			name: "empty target with local volumes on different members",
			volumes: []volSpec{
				{name: "a", pool: "local", location: "node1"},
				{name: "b", pool: "local", location: "node2"},
			},
			wantErr:   true,
			wantTerms: []string{"node1", "vol-b", "node2"},
		},
		{
			name:     "explicit target matching local volume",
			explicit: "node1",
			volumes:  []volSpec{{name: "a", pool: "local", location: "node1"}},
			want:     "node1",
		},
		{
			name:      "explicit target conflicting with local volume",
			explicit:  "node1",
			volumes:   []volSpec{{name: "a", pool: "local", location: "node2"}},
			wantErr:   true,
			wantTerms: []string{"node1", "vol-a", "node2"},
		},
		{
			name: "remote pool volume is skipped",
			volumes: []volSpec{
				{name: "shared", pool: "ceph", location: "node1"},
			},
			want: "",
		},
		{
			name: "none location is ignored",
			volumes: []volSpec{
				{name: "remote", pool: "local", location: "none"},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := NewOfflineClient(t.Context(), "test")
			c.globalClient.storagePoolRemote = map[string]bool{
				"local": false,
				"ceph":  true,
			}

			var devices []InstanceDevice
			for _, spec := range tt.volumes {
				cfg := &StorageVolumeConfig{Pool: spec.pool}
				res, err := c.Resource(KindStorageVolume, spec.name, cfg)
				require.NoError(t, err)

				vol := res.(*StorageVolume)
				vol.state.Store(&StorageVolumeState{
					IncusVolume: &incusApi.StorageVolume{Location: spec.location},
				})

				devices = append(devices, InstanceDevice{
					Name: spec.name,
					Config: InstanceDeviceConfig{
						DeviceType: InstanceDeviceTypeDisk,
						Disk: InstanceDeviceDiskConfig{
							StorageVolumeConfig: cfg,
							Source:              vol.IncusName(),
							Path:                "/data/" + spec.name,
						},
					},
				})
			}

			inst := &Instance{client: c}
			got, err := inst.resolveLocalVolumeTarget(t.Context(), nil, tt.explicit, devices)
			if tt.wantErr {
				require.Error(t, err)
				for _, term := range tt.wantTerms {
					assert.ErrorContains(t, err, term)
				}
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestInstanceFileHash(t *testing.T) {
	t.Parallel()

	hashOf := func(t *testing.T, f InstanceFile) string {
		t.Helper()
		sum, err := f.Hash()
		require.NoError(t, err)
		return sum
	}
	wantHex := func(b string) string {
		sum := sha256.Sum256([]byte(b))
		return hex.EncodeToString(sum[:])
	}

	t.Run("content", func(t *testing.T) {
		t.Parallel()
		f := InstanceFile{Target: "/etc/app.conf", Content: NewReaderFromBytes([]byte("one"))}
		assert.Equal(t, wantHex("one"), hashOf(t, f))
	})

	t.Run("content after a drain", func(t *testing.T) {
		t.Parallel()
		// A push drains the reader; hashing still reads it whole.
		f := InstanceFile{Target: "/etc/app.conf", Content: NewReaderFromBytes([]byte("one"))}
		_, err := io.Copy(io.Discard, f.Content)
		require.NoError(t, err)
		assert.Equal(t, wantHex("one"), hashOf(t, f))
	})

	t.Run("file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "app.conf")
		require.NoError(t, os.WriteFile(path, []byte("one"), 0o644))
		f := InstanceFile{Target: "/etc/app.conf", File: path}
		assert.Equal(t, wantHex("one"), hashOf(t, f))
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		f := InstanceFile{Target: "/etc/app.conf", File: filepath.Join(t.TempDir(), "nope")}
		_, err := f.Hash()
		require.Error(t, err)
	})

	t.Run("empty file hashes as empty content", func(t *testing.T) {
		t.Parallel()
		f := InstanceFile{Target: "/etc/app.conf"}
		assert.Equal(t, wantHex(""), hashOf(t, f))
	})

	t.Run("different content differs", func(t *testing.T) {
		t.Parallel()
		a := InstanceFile{Content: NewReaderFromBytes([]byte("one"))}
		b := InstanceFile{Content: NewReaderFromBytes([]byte("two"))}
		assert.NotEqual(t, hashOf(t, a), hashOf(t, b))
	})
}
