package client

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/shared"
)

// ----------------------------------------------------------------------------
// Local-only Tests (no Incus required)
// ----------------------------------------------------------------------------

func TestStorageVolumeResource_ReturnsSameInstance(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r1, err := c.Resource(KindStorageVolume, "test-same", &StorageVolumeConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindStorageVolume, "test-same", &StorageVolumeConfig{})
	require.NoError(t, err)

	require.Same(t, r1, r2)
}

func TestStorageVolumeResource_DifferentNamesAreDifferent(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r1, err := c.Resource(KindStorageVolume, "volume-a", &StorageVolumeConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindStorageVolume, "volume-b", &StorageVolumeConfig{})
	require.NoError(t, err)

	require.NotSame(t, r1, r2)
}

func TestStorageVolumeIncusName_PrefixedWithProject(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r, err := c.Resource(KindStorageVolume, "mydata", &StorageVolumeConfig{})
	require.NoError(t, err)

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	require.Equal(t, "mydata", vol.Name())
	require.Equal(t, "vol-mydata", vol.IncusName())
}

func TestStorageVolumeExternal_IncusName(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	tests := []struct {
		name   string
		volume string
		config *StorageVolumeConfig
		want   string
	}{
		{
			name:   "keeps the compose name without the vol- prefix",
			volume: "photos",
			config: &StorageVolumeConfig{External: true},
			want:   "photos",
		},
		{
			name:   "takes the override name",
			volume: "pics",
			config: &StorageVolumeConfig{External: true, OverrideName: "family-photos"},
			want:   "family-photos",
		},
		{
			name:   "a long name is not hashed",
			volume: "ext-" + strings.Repeat("a", MaxIncusNameLen),
			config: &StorageVolumeConfig{External: true},
			want:   "ext-" + strings.Repeat("a", MaxIncusNameLen),
		},
		{
			name:   "a managed volume keeps the vol- prefix on its override name",
			volume: "managed",
			config: &StorageVolumeConfig{OverrideName: "family-photos"},
			want:   "vol-family-photos",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r, err := c.Resource(KindStorageVolume, tt.volume, tt.config)
			require.NoError(t, err)

			assert.Equal(t, tt.volume, r.Name())
			assert.Equal(t, tt.want, r.IncusName())
		})
	}
}

func TestStorageVolumeLegacyName(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r, err := c.Resource(KindStorageVolume, "bind-seed-data", &StorageVolumeConfig{
		LegacyName: "bind-/home/user/project/data",
	})
	require.NoError(t, err)

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	assert.Equal(t, "vol-bind-seed-data", vol.IncusName())
	assert.Equal(t, "vol-bind-home-user-project-data", vol.legacyIncusName)
}

func TestStorageVolumeConfig_DefaultPool(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r, err := c.Resource(KindStorageVolume, "default-pool", &StorageVolumeConfig{})
	require.NoError(t, err)

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	require.Equal(t, c.Config().DefaultStoragePool, vol.Config.Pool)
}

func TestStorageVolumeConfig_CustomPool(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "volume-test")

	r, err := c.Resource(KindStorageVolume, "custom-pool", &StorageVolumeConfig{Pool: "mypool"})
	require.NoError(t, err)

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	require.Equal(t, "mypool", vol.Config.Pool)
}

// ----------------------------------------------------------------------------
// Ensure Tests
// ----------------------------------------------------------------------------

func TestStorageVolumeEnsure(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	tests := []struct {
		name     string
		volume   string
		config   *StorageVolumeConfig
		opts     []Option
		wantErr  bool
		validate func(*testing.T, Resource)
	}{
		{
			name:   "with create",
			volume: "test-vol",
			config: &StorageVolumeConfig{},
			opts:   []Option{OptionCreate()},
		},
		{
			name:    "without create fails",
			volume:  "non-existent",
			config:  &StorageVolumeConfig{},
			wantErr: true,
			validate: func(t *testing.T, r Resource) {
				t.Helper()
				require.False(t, r.IsEnsured())
			},
		},
		{
			name:   "shifted volume",
			volume: "test-shifted",
			config: &StorageVolumeConfig{Shifted: true, Owner: &Owner{UID: 1000, GID: 1000}},
			opts:   []Option{OptionCreate()},
			validate: func(t *testing.T, r Resource) {
				t.Helper()
				vol, ok := r.(*StorageVolume)
				require.True(t, ok)
				require.NotNil(t, vol.State().IncusVolume)
				require.Equal(t, "true", vol.State().IncusVolume.Config["security.shifted"])
				require.Equal(t, "1000", vol.State().IncusVolume.Config["initial.uid"])
				require.Equal(t, "1000", vol.State().IncusVolume.Config["initial.gid"])
			},
		},
		{
			name:   "extra config",
			volume: "test-extra",
			config: &StorageVolumeConfig{Extensions: map[string]string{"size": "5GiB"}},
			opts:   []Option{OptionCreate()},
			validate: func(t *testing.T, r Resource) {
				t.Helper()
				vol, ok := r.(*StorageVolume)
				require.True(t, ok)
				require.Equal(t, "5GiB", vol.State().IncusVolume.Config["size"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRandomTestClient(t, "volume-ensure-")

			r, err := c.Resource(KindStorageVolume, tt.volume, tt.config)
			require.NoError(t, err)

			err = RunAction(ctx, r, ActionEnsure, tt.opts...)
			if tt.wantErr {
				require.Error(t, err)
				require.ErrorIs(t, err, ErrNotFound)
			} else {
				require.NoError(t, err)
				require.True(t, r.IsEnsured())
			}
			if tt.validate != nil {
				tt.validate(t, r)
			}
		})
	}
}

func TestStorageVolumeEnsure_Idempotent(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-idempotent-")

	r, err := c.Resource(KindStorageVolume, "test-idempotent", &StorageVolumeConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.True(t, r.IsEnsured())

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.True(t, r.IsEnsured())
}

func TestStorageVolumeEnsure_WithoutCreate_ThenWithCreate(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-retry-")

	r, err := c.Resource(KindStorageVolume, "test-retry", &StorageVolumeConfig{})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure)
	require.Error(t, err)
	require.False(t, r.IsEnsured())

	err = RunAction(ctx, r, ActionEnsure, OptionCreate())
	require.NoError(t, err)
	require.True(t, r.IsEnsured())
}

func TestStorageVolumeEnsure_ShiftedVolume_Start(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-shifted-")

	r, err := c.Resource(KindStorageVolume, "test-shifted", &StorageVolumeConfig{
		Shifted: true,
		Owner:   &Owner{UID: 1000, GID: 1000},
	})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, r, ActionStart))
}

func TestStorageVolumeEnsure_HealthdShiftedVolume(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-healthd-")

	ir, err := c.Resource(KindImage, "ghcr.io/lxc/incus-compose/ic-healthd:latest", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, ir, ActionEnsure, OptionCreate()))

	r, err := c.Resource(KindStorageVolume, "test-healthd-shifted", &StorageVolumeConfig{
		Shifted:       true,
		ImageResource: ir,
	})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	require.NotNil(t, vol.State().IncusVolume)
	require.Equal(t, "true", vol.State().IncusVolume.Config["security.shifted"])
	require.Equal(t, "65534", vol.State().IncusVolume.Config["initial.uid"])
	require.Equal(t, "65534", vol.State().IncusVolume.Config["initial.gid"])
}

func TestStorageVolumeEnsure_ShiftedVolumeUnensuredImage(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-unensured-")

	ir, err := c.Resource(KindImage, "ghcr.io/lxc/incus-compose/ic-healthd:latest", &ImageConfig{})
	require.NoError(t, err)
	require.False(t, ir.IsEnsured())

	r, err := c.Resource(KindStorageVolume, "test-unensured-image", &StorageVolumeConfig{
		Shifted:       true,
		ImageResource: ir,
	})
	require.NoError(t, err)

	// initial.uid is applied at creation, so a volume made before the image is
	// ensured would carry 0/0 for good and fail every later Start.
	err = RunAction(ctx, r, ActionEnsure, OptionCreate())
	require.ErrorIs(t, err, ErrNotEnsured)

	vol, ok := r.(*StorageVolume)
	require.True(t, ok)
	assert.False(t, vol.IsEnsured(), "no half-configured volume may be left behind")
}

func TestStorageVolumeEnsure_ExistsOnNewClient(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-persist-")

	r, err := c.Resource(KindStorageVolume, "test-persist", &StorageVolumeConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	newClient, err := c.globalClient.getProject(c.project)
	require.NoError(t, err)

	r2, err := newClient.Resource(KindStorageVolume, "test-persist", &StorageVolumeConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r2, ActionEnsure))
	require.True(t, r2.IsEnsured())
}

// ----------------------------------------------------------------------------
// Delete Tests
// ----------------------------------------------------------------------------

func TestStorageVolumeDelete(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	tests := []struct {
		name   string
		ensure bool
	}{
		{
			name:   "after ensure",
			ensure: true,
		},
		{
			name: "not ensured no error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRandomTestClient(t, "volume-delete-")

			r, err := c.Resource(KindStorageVolume, "test-delete", &StorageVolumeConfig{})
			require.NoError(t, err)

			if tt.ensure {
				require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
				require.True(t, r.IsEnsured())
			}

			require.NoError(t, RunAction(ctx, r, ActionDelete, OptionForce()))
			require.False(t, r.IsEnsured())
		})
	}
}

// ----------------------------------------------------------------------------
// External Volume Tests
// ----------------------------------------------------------------------------

// createExternalVolume creates a plain volume the way a user would outside
// compose, and returns its Incus name.
func createExternalVolume(t *testing.T, c *Client, name string) string {
	t.Helper()

	r, err := c.Resource(KindStorageVolume, name, &StorageVolumeConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(t.Context(), r, ActionEnsure, OptionCreate()))

	return r.IncusName()
}

func TestStorageVolumeExternal_EnsureFailsIfNotExists(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-ext-")

	r, err := c.Resource(KindStorageVolume, "missing-external", &StorageVolumeConfig{External: true})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure, OptionCreate())
	require.ErrorIs(t, err, ErrNotFound)
	require.False(t, r.IsEnsured())

	conn, err := c.Connection()
	require.NoError(t, err)

	_, _, err = conn.GetStoragePoolVolume(ctx, c.incusProject, c.Config().DefaultStoragePool, "custom", "missing-external", nil)
	assert.True(t, incusApi.StatusErrorCheck(err, http.StatusNotFound), "an external volume must not be created, got %v", err)
}

func TestStorageVolumeExternal_DeleteIsNoOp(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-extdel-")

	incusName := createExternalVolume(t, c, "test-ext-del")

	extClient, err := c.globalClient.getProject(c.project)
	require.NoError(t, err)

	r, err := extClient.Resource(KindStorageVolume, "data", &StorageVolumeConfig{External: true, OverrideName: incusName})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure))
	require.True(t, r.IsEnsured())

	require.NoError(t, RunAction(ctx, r, ActionDelete, OptionForce()))
	require.False(t, r.IsEnsured())

	conn, err := c.Connection()
	require.NoError(t, err)

	_, _, err = conn.GetStoragePoolVolume(ctx, c.incusProject, c.Config().DefaultStoragePool, "custom", incusName, nil)
	require.NoError(t, err, "an external volume must survive a delete")
}

func TestStorageVolumeExternal_StartSkipsShiftCheck(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "volume-extshift-")

	// Not shifted, so a managed volume with this config would fail the check.
	incusName := createExternalVolume(t, c, "test-ext-shift")

	extClient, err := c.globalClient.getProject(c.project)
	require.NoError(t, err)

	r, err := extClient.Resource(KindStorageVolume, "data", &StorageVolumeConfig{
		External:     true,
		OverrideName: incusName,
		Shifted:      true,
		Owner:        &Owner{UID: 1000, GID: 1000},
	})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure))

	require.NoError(t, RunAction(ctx, r, ActionStart))
}

// ----------------------------------------------------------------------------
// Hook Tests
// ----------------------------------------------------------------------------

func TestStorageVolumeHooks(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	tests := []struct {
		name string
		run  func(*testing.T, *Client)
	}{
		{
			name: "before is called",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				called := false
				c.AddHookBefore(func(_ context.Context, action Action, r Resource, _ Options, err error) error {
					if action == ActionEnsure && r.Kind() == KindStorageVolume {
						called = true
					}
					return err
				})
				r, err := c.Resource(KindStorageVolume, "test-before-hook", &StorageVolumeConfig{})
				require.NoError(t, err)
				require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
				require.True(t, called, "before hook should have been called")
			},
		},
		{
			name: "after is called",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				called := false
				c.AddHookAfter(func(_ context.Context, action Action, r Resource, _ Options, err error) error {
					if action == ActionEnsure && r.Kind() == KindStorageVolume {
						called = true
					}
					return err
				})
				r, err := c.Resource(KindStorageVolume, "test-after-hook", &StorageVolumeConfig{})
				require.NoError(t, err)
				require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
				require.True(t, called, "after hook should have been called")
			},
		},
		{
			name: "after receives error",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				var receivedErr error
				c.AddHookAfter(func(_ context.Context, action Action, r Resource, _ Options, err error) error {
					if action == ActionEnsure && r.Kind() == KindStorageVolume {
						receivedErr = err
					}
					return err
				})
				r, err := c.Resource(KindStorageVolume, "non-existent", &StorageVolumeConfig{})
				require.NoError(t, err)
				_ = RunAction(ctx, r, ActionEnsure)
				require.NotNil(t, receivedErr, "after hook should receive the error")
			},
		},
		{
			name: "before can abort",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				c.AddHookBefore(func(_ context.Context, _ Action, r Resource, _ Options, err error) error {
					if r.Name() == "abort-me" {
						return ErrAborted
					}
					return err
				})
				r, err := c.Resource(KindStorageVolume, "abort-me", &StorageVolumeConfig{})
				require.NoError(t, err)
				err = RunAction(ctx, r, ActionEnsure, OptionCreate())
				require.ErrorIs(t, err, ErrAborted)
				require.False(t, r.IsEnsured())
			},
		},
		{
			name: "after can modify error",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				c.AddHookAfter(func(_ context.Context, _ Action, _ Resource, _ Options, err error) error {
					if err != nil {
						return ErrAborted
					}
					return nil
				})
				r, err := c.Resource(KindStorageVolume, "non-existent", &StorageVolumeConfig{})
				require.NoError(t, err)
				err = RunAction(ctx, r, ActionEnsure)
				require.ErrorIs(t, err, ErrAborted)
			},
		},
		{
			name: "delete action",
			run: func(t *testing.T, c *Client) {
				t.Helper()
				var lastAction Action
				c.AddHookBefore(func(_ context.Context, a Action, _ Resource, _ Options, err error) error {
					lastAction = a
					return err
				})
				r, err := c.Resource(KindStorageVolume, "test-delete-hook", &StorageVolumeConfig{})
				require.NoError(t, err)
				require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
				require.Equal(t, ActionEnsure, lastAction)
				require.NoError(t, RunAction(ctx, r, ActionDelete))
				require.Equal(t, ActionDelete, lastAction)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRandomTestClient(t, "volume-hook-")
			tt.run(t, c)
		})
	}
}

func TestStorageVolumeEnsure_ConcurrentCreate(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	// One project, one volume name, so every worker races to create it.
	c := newRandomTestClient(t, "volume-race-")
	name := "ic-vol-" + strings.ToLower(shared.RandString(6))

	const workers = 6
	vols := make([]Resource, workers)
	for i := range vols {
		r, err := newStorageVolume(c, name, &StorageVolumeConfig{})
		require.NoError(t, err)
		vols[i] = r
	}

	var wg sync.WaitGroup
	errs := make([]error, workers)
	start := make(chan struct{})

	for i, r := range vols {
		wg.Add(1)
		go func() {
			defer wg.Done()

			<-start

			errs[i] = RunAction(ctx, r, ActionEnsure, OptionCreate())
		}()
	}

	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, i)
		require.True(t, vols[i].IsEnsured(), i)
	}
}

// TestStorageVolumePrefetch fills a volume from the image's content at the
// path it will be mounted over, which is what docker does for an empty volume.
func TestStorageVolumePrefetch(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "volume-prefetch-")

	imgRes, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, imgRes, ActionEnsure, OptionCreate()))

	volRes, err := c.Resource(KindStorageVolume, "conf", &StorageVolumeConfig{
		Shifted:       true,
		ImageResource: imgRes,
		Prefetch:      "/etc/nginx/conf.d",
	})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))

	vol, ok := volRes.(*StorageVolume)
	require.True(t, ok)
	require.True(t, vol.Created())

	sc, err := vol.SFTP(ctx)
	require.NoError(t, err)

	defer func() { _ = sc.Close() }()

	f, err := sc.Open("/default.conf")
	require.NoError(t, err, "the image ships /etc/nginx/conf.d/default.conf, so the volume must have it")

	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Contains(t, string(content), "server", "the file must arrive with its contents")

	// A second ensure fetches, so nothing is created and nothing is copied again.
	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))
	assert.False(t, vol.Created(), "an ensure that fetched must not report a creation")

	conn, err := c.Connection()
	require.NoError(t, err)

	names, err := conn.GetInstanceNames(ctx, c.incusProject, nil)
	require.NoError(t, err)
	assert.Len(t, names, 1, "the instance the image is read through stays up for the run")

	require.NoError(t, c.Done())

	names, err = conn.GetInstanceNames(ctx, c.incusProject, nil)
	require.NoError(t, err)
	assert.Empty(t, names, "Client.Done must remove the instance the image was read through")
}

// TestStorageVolumePrefetchMissingPath pins that an image without the path
// leaves an empty volume rather than an error.
func TestStorageVolumePrefetchMissingPath(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "volume-prefetch-missing-")

	imgRes, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, imgRes, ActionEnsure, OptionCreate()))

	volRes, err := c.Resource(KindStorageVolume, "data", &StorageVolumeConfig{
		ImageResource: imgRes,
		Prefetch:      "/var/lib/nothing-here",
	})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))

	vol, ok := volRes.(*StorageVolume)
	require.True(t, ok)
	require.True(t, vol.IsEnsured(), "a path the image lacks is not a failure")

	sc, err := vol.SFTP(ctx)
	require.NoError(t, err)

	defer func() { _ = sc.Close() }()

	entries, err := sc.ReadDir("/")
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestStorageVolumeHostPathReseed(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "volume-hostpath-")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("v1"), 0o644))

	volRes, err := c.Resource(KindStorageVolume, "seed-dir", &StorageVolumeConfig{
		HostPath: dir,
	})
	require.NoError(t, err)

	vol, ok := volRes.(*StorageVolume)
	require.True(t, ok)

	// Ensure creates the volume; Start seeds it from HostPath.
	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))
	require.True(t, vol.Created())
	require.NoError(t, RunAction(ctx, volRes, ActionStart))

	sc, err := vol.SFTP(ctx)
	require.NoError(t, err)

	defer func() { _ = sc.Close() }()

	readVolumeFile := func(path string) string {
		t.Helper()

		f, openErr := sc.Open(path)
		require.NoError(t, openErr)

		defer func() { _ = f.Close() }()

		b, readErr := io.ReadAll(f)
		require.NoError(t, readErr)

		return string(b)
	}

	assert.Equal(t, "v1", readVolumeFile("/index.html"))

	// Write an extra file inside the volume that does not exist on the host.
	extra, err := sc.Create("/extra.txt")
	require.NoError(t, err)
	_, err = extra.Write([]byte("keep-me"))
	require.NoError(t, err)
	require.NoError(t, extra.Close())

	// Update the host file and add a new host file.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("v2-updated"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.html"), []byte("new-file"), 0o644))

	// Ensure only fetches the volume and must not re-seed.
	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))
	assert.False(t, vol.Created())
	assert.Equal(t, "v1", readVolumeFile("/index.html"))

	// Start re-seeds the volume, overwriting index.html and keeping extra.txt.
	require.NoError(t, RunAction(ctx, volRes, ActionStart))
	assert.Equal(t, "v2-updated", readVolumeFile("/index.html"))
	assert.Equal(t, "new-file", readVolumeFile("/new.html"))
	assert.Equal(t, "keep-me", readVolumeFile("/extra.txt"))

	// Missing HostPath fails with ErrCreate on Start.
	vol.Config.HostPath = filepath.Join(dir, "does-not-exist")
	err = RunAction(ctx, volRes, ActionStart)
	require.ErrorIs(t, err, ErrCreate)
}

func TestStorageVolumeHostPathSeedProgress(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	ctx := t.Context()
	c := newRandomTestClient(t, "volume-seed-progress-")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("v1"), 0o644))

	volRes, err := c.Resource(KindStorageVolume, "seed-dir", &StorageVolumeConfig{HostPath: dir})
	require.NoError(t, err)

	vol, ok := volRes.(*StorageVolume)
	require.True(t, ok)

	// Operation watches call the handler from their own goroutines, so guard
	// it and keep only this volume's start events.
	var mu sync.Mutex
	var events []Progress

	c.Global().SetProgressHandler(func(action Action, r Resource, _ Options, p Progress) {
		if action != ActionStart || r != vol {
			return
		}

		mu.Lock()
		defer mu.Unlock()

		events = append(events, p)
	})
	defer c.Global().SetProgressHandler(nil)

	require.NoError(t, RunAction(ctx, volRes, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, volRes, ActionStart))

	mu.Lock()
	defer mu.Unlock()

	// One file is one add, and the first add emits immediately: the whole
	// total is copied, so the percentage is 100.
	require.Len(t, events, 1)
	assert.Equal(t, 100, events[0].Percent)
	assert.Contains(t, events[0].Text, "Seeding: 100%")
	assert.Contains(t, events[0].Text, units.GetByteSizeString(2, 2))
}

func TestStorageVolumeIncusName(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "vol-data", StorageVolumeIncusName("data", false, ""))
	assert.Equal(t, "vol-photos", StorageVolumeIncusName("data", false, "photos"))
	assert.Equal(t, "existing", StorageVolumeIncusName("existing", true, ""))
	assert.Equal(t, "shared_raw", StorageVolumeIncusName("data", true, "shared_raw"))
}

func TestStorageVolumeExternal_DeleteFiresNoHooks(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "myproject")
	r, err := c.Resource(KindStorageVolume, "ext-vol", &StorageVolumeConfig{External: true})
	require.NoError(t, err)

	calls := 0
	c.AddHookBefore(func(_ context.Context, _ Action, _ Resource, _ Options, _ error) error {
		calls++
		return nil
	})
	c.AddHookAfter(func(_ context.Context, _ Action, _ Resource, _ Options, _ error) error {
		calls++
		return nil
	})

	require.NoError(t, RunAction(t.Context(), r, ActionDelete))
	require.Zero(t, calls, "external volume delete must not emit progress hooks")
}
