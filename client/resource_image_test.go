package client

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/shared"
)

// ----------------------------------------------------------------------------
// Local-only Tests (no Incus required)
// ----------------------------------------------------------------------------

func TestUploadReaderReportsProgress(t *testing.T) {
	t.Parallel()

	var events []Progress
	p := &uploadProgress{
		total:    100,
		interval: 0,
		report: func(sent, total int64) {
			events = append(events, uploadEvent("cache", sent, total))
		},
	}

	r := p.Wrap(bytes.NewReader(make([]byte, 100)))
	buf := make([]byte, 30)
	for {
		_, err := r.Read(buf)
		if err != nil {
			break
		}
	}

	// One event per read at a zero interval; the EOF read moves no bytes, so
	// it reports nothing new.
	percents := make([]int, 0, len(events))
	for _, ev := range events {
		percents = append(percents, ev.Percent)
	}
	require.Equal(t, []int{30, 60, 90, 100}, percents)
}

func TestUploadReaderThrottles(t *testing.T) {
	t.Parallel()

	var events []Progress
	p := &uploadProgress{
		total:    100,
		interval: time.Hour,
		report: func(sent, total int64) {
			events = append(events, uploadEvent("cache", sent, total))
		},
	}

	r := p.Wrap(bytes.NewReader(make([]byte, 100)))
	buf := make([]byte, 30)
	for {
		_, err := r.Read(buf)
		if err != nil {
			break
		}
	}

	// The first read reports, the reads inside the interval stay quiet, and
	// the terminal read still reports the full count.
	percents := make([]int, 0, len(events))
	for _, ev := range events {
		percents = append(percents, ev.Percent)
	}
	require.Equal(t, []int{30, 100}, percents)
}

// failReader reads data once and then fails with err; with withData the
// data and the error come back on the same read.
type failReader struct {
	data     []byte
	err      error
	withData bool
	sent     bool
}

func (r *failReader) Read(b []byte) (int, error) {
	if r.sent {
		return 0, r.err
	}
	r.sent = true
	if r.withData {
		return copy(b, r.data), r.err
	}
	return copy(b, r.data), nil
}

func TestUploadReaderReadError(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")
	buf := make([]byte, 30)

	newProgress := func(events *[]Progress) *uploadProgress {
		return &uploadProgress{
			total:    10,
			interval: time.Hour,
			report: func(sent, total int64) {
				*events = append(*events, uploadEvent("cache", sent, total))
			},
		}
	}

	t.Run("error with data inside the interval still reports", func(t *testing.T) {
		var events []Progress
		p := newProgress(&events)
		// Simulate a recent event so only the error, not the interval,
		// can trigger this report.
		p.last = time.Now()

		r := p.Wrap(&failReader{data: make([]byte, 10), err: boom, withData: true})
		_, err := r.Read(buf)
		require.ErrorIs(t, err, boom)
		require.Len(t, events, 1)
		require.Equal(t, 100, events[0].Percent)
	})

	t.Run("silent error after unreported data reports the final count", func(t *testing.T) {
		var events []Progress
		p := newProgress(&events)
		p.last = time.Now()

		r := p.Wrap(&failReader{data: make([]byte, 10), err: boom})
		_, err := r.Read(buf)
		require.NoError(t, err)
		_, err = r.Read(buf)
		require.ErrorIs(t, err, boom)
		require.Len(t, events, 1)
		require.Equal(t, 100, events[0].Percent)
	})

	t.Run("error after a reported count does not duplicate", func(t *testing.T) {
		var events []Progress
		p := newProgress(&events)

		r := p.Wrap(&failReader{data: make([]byte, 10), err: boom})
		_, err := r.Read(buf)
		require.NoError(t, err)
		_, err = r.Read(buf)
		require.ErrorIs(t, err, boom)
		require.Len(t, events, 1)
		require.Equal(t, 100, events[0].Percent)
	})
}

func TestUploadEvent(t *testing.T) {
	t.Parallel()

	ev := uploadEvent("cache", 50, 200)
	require.Equal(t, 25, ev.Percent)
	require.Contains(t, ev.Text, "Uploading to cache")
	require.Contains(t, ev.Text, "25%")

	ev = uploadEvent("cache", 200, 200)
	require.Equal(t, 100, ev.Percent)

	// An unknown total reports no percent, only the bytes sent.
	ev = uploadEvent("project", 1024, 0)
	require.Equal(t, -1, ev.Percent)
	require.Contains(t, ev.Text, "Uploading to project")
	require.NotContains(t, ev.Text, "%")
}

func TestImageParsing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		imageName         string
		expectedRemote    string
		expectedImage     string
		expectedIncusName string
		wantErr           bool
	}{
		{
			name:              "full docker reference",
			imageName:         "docker.io/library/alpine:3.18",
			expectedRemote:    "docker.io",
			expectedImage:     "library/alpine:3.18",
			expectedIncusName: "docker.io/library/alpine:3.18",
		},
		{
			name:              "full github reference",
			imageName:         "ghcr.io/linuxcontainers/alpine:latest",
			expectedRemote:    "ghcr.io",
			expectedImage:     "linuxcontainers/alpine:latest",
			expectedIncusName: "ghcr.io/linuxcontainers/alpine:latest",
		},
		{
			name:              "short reference defaults to docker.io",
			imageName:         "nginx:alpine",
			expectedRemote:    "docker.io",
			expectedImage:     "library/nginx:alpine",
			expectedIncusName: "docker.io/library/nginx:alpine",
		},
		{
			name:              "ghcr.io reference",
			imageName:         "ghcr.io/someorg/someimage:v1.0",
			expectedRemote:    "ghcr.io",
			expectedImage:     "someorg/someimage:v1.0",
			expectedIncusName: "ghcr.io/someorg/someimage:v1.0",
		},
		{
			name:              "localhost converted to local",
			imageName:         "localhost/myimage:latest",
			expectedRemote:    "local",
			expectedImage:     "myimage:latest",
			expectedIncusName: "local/myimage:latest",
		},
		{
			name:              "image with no tag gets latest",
			imageName:         "alpine",
			expectedRemote:    "docker.io",
			expectedImage:     "library/alpine:latest",
			expectedIncusName: "docker.io/library/alpine:latest",
		},
		{
			name:              "it adds library",
			imageName:         "docker.io/nginx:alpine",
			expectedRemote:    "docker.io",
			expectedImage:     "library/nginx:alpine",
			expectedIncusName: "docker.io/library/nginx:alpine",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := NewOfflineClient(t.Context(), "test")
			img, err := newImage(c, tt.imageName, &ImageConfig{})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectedRemote, img.Remote())
			require.Equal(t, tt.expectedImage, img.image)
			require.Equal(t, tt.expectedIncusName, img.IncusName())
		})
	}
}

func TestImageResource_SameIncusNameReturnsSameObject(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r1, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	require.Same(t, r1, r2, "same image name must return the same object")
}

func TestImageResource_NormalizedFormReturnsSameObject(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r1, err := c.Resource(KindImage, "docker.io/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindImage, "docker.io/library/nginx:alpine", &ImageConfig{})
	require.NoError(t, err)

	require.Same(t, r1, r2, "short and canonical form must return the same object")
}

func TestImageResource_ReturnsSameInstance(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r1, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.Same(t, r1, r2)
}

func TestImageResource_DifferentNamesAreDifferent(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r1, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	r2, err := c.Resource(KindImage, "docker.io/library/busybox:1.37", &ImageConfig{})
	require.NoError(t, err)

	require.NotSame(t, r1, r2)
}

func TestImageIncusName_MatchesInput(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	image, ok := r.(*Image)
	require.True(t, ok)
	require.Equal(t, "docker.io/library/busybox:latest", image.Name())
	require.Equal(t, "docker.io/library/busybox:latest", image.IncusName())
}

func TestImageConfig_RemoteAndImageParsed(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r, err := c.Resource(KindImage, "docker.io/library/alpine:3.18", &ImageConfig{})
	require.NoError(t, err)

	image, ok := r.(*Image)
	require.True(t, ok)
	require.Equal(t, "docker.io", image.Remote())
	require.Equal(t, "library/alpine:3.18", image.image)
}

// ----------------------------------------------------------------------------
// Ensure Tests
// ----------------------------------------------------------------------------

func TestImageEnsure(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	tests := []struct {
		name    string
		image   string
		opts    []Option
		wantErr bool
	}{
		{
			name:  "with create busybox",
			image: "docker.io/library/busybox:latest",
			opts:  []Option{OptionCreate()},
		},
		{
			name:  "with create github",
			image: "ghcr.io/ghcr-library/busybox:glibc",
			opts:  []Option{OptionCreate()},
		},
		{
			name:    "without create fails",
			image:   "docker.io/library/busybox:glibc",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRandomTestClient(t, "image-ensure-")

			r, err := c.Resource(KindImage, tt.image, &ImageConfig{})
			require.NoError(t, err)

			actionCtx := ctx

			// Bounded, so a regression fails here instead of sitting in copyToCache's retry.
			if tt.wantErr {
				var cancel context.CancelFunc

				actionCtx, cancel = context.WithTimeout(ctx, 2*time.Minute)
				defer cancel()
			}

			err = RunAction(actionCtx, r, ActionEnsure, tt.opts...)
			if tt.wantErr {
				require.Error(t, err)
				require.ErrorIs(t, err, ErrNotFound)
				require.NotErrorIs(t, err, context.DeadlineExceeded,
					"a missing image must fail fast, not sit in the retry")
				require.False(t, r.IsEnsured())
			} else {
				require.NoError(t, err)
				require.True(t, r.IsEnsured())

				image, ok := r.(*Image)
				require.True(t, ok)
				require.NotNil(t, image.State().IncusAlias)
			}
		})
	}
}

func TestImageEnsure_Idempotent(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-idempotent-")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.True(t, r.IsEnsured())

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.True(t, r.IsEnsured())
}

func TestImageEnsure_WithoutCreate_ThenWithCreate(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-retry-")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure)
	require.Error(t, err)
	require.False(t, r.IsEnsured())

	err = RunAction(ctx, r, ActionEnsure, OptionCreate())
	require.NoError(t, err)
	require.True(t, r.IsEnsured())
}

func TestImageEnsure_ExistingImage_NewResource(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-existing-")

	r1, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r1, ActionEnsure, OptionCreate()))
	require.True(t, r1.IsEnsured())

	newClient, err := c.globalClient.getProject(c.project)
	require.NoError(t, err)

	r2, err := newClient.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r2, ActionEnsure))
	require.True(t, r2.IsEnsured())
	require.False(t, r2.Created(), "fetched resource should have Created() false")
}

func TestImageEnsure_ExistsOnNewClient(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-persist-")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	newClient, err := c.globalClient.getProject(c.project)
	require.NoError(t, err)

	r2, err := newClient.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r2, ActionEnsure))
	require.True(t, r2.IsEnsured())
}

// ----------------------------------------------------------------------------
// Delete Tests
// ----------------------------------------------------------------------------

func TestImageDelete(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	tests := []struct {
		name   string
		ensure bool
	}{
		{
			name:   "image exists removed",
			ensure: true,
		},
		{
			name: "no image is noop",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newRandomTestClient(t, "image-delete-")

			r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
			require.NoError(t, err)

			if tt.ensure {
				require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
				require.True(t, r.IsEnsured())
			}

			require.NoError(t, RunAction(ctx, r, ActionDelete, OptionForce()))

			if tt.ensure {
				alias, _, _ := c.incus.GetImageAlias(ctx, c.incusProject, r.(*Image).IncusName(), nil)
				require.Nil(t, alias, "image should be gone after Delete")
			}
		})
	}
}

func TestImageDelete_NotEnsured_NoError(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-delne-")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionDelete))
}

// ----------------------------------------------------------------------------
// Properties Test
// ----------------------------------------------------------------------------

func TestImageProperties(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-props-")

	r, err := c.Resource(KindImage, "ghcr.io/lxc/incus-compose/ic-healthd:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	image, ok := r.(*Image)
	require.True(t, ok)
	assert.Equal(t, "ghcr.io/lxc/incus-compose/ic-healthd:latest", image.Name())
	assert.Equal(t, "/", image.State().Cwd)
	assert.Equal(t, 65534, int(image.State().UID))
	assert.Equal(t, 65534, int(image.State().GID))
}

func TestImageFromCache(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-from-cache-")

	r, err := c.Resource(KindImage, "docker.io/library/alpine:3.21", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, r, ActionDelete))

	img, ok := r.(*Image)
	require.True(t, ok)

	// Get should fail after delete.
	_, err = img.get(ctx)
	require.Error(t, err)

	// Create should work without a source (no panic) as we have the image in cache.
	img.source = nil
	require.NoError(t, img.create(ctx, NewOptions()))
}

func TestImagePullNever_StoreHit(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-pull-never-hit-")

	r, err := c.Resource(KindImage, "docker.io/library/alpine:3.21", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.NoError(t, RunAction(ctx, r, ActionDelete))

	img, ok := r.(*Image)
	require.True(t, ok)
	_, err = img.get(ctx)
	require.Error(t, err)

	// Served from the cache without ever consulting the source.
	img.source = nil
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate(), OptionPullMode(PullNever)))
}

func TestImagePullNever_StoreMiss(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-pull-never-miss-")

	// A name the shared test cache cannot already hold; never is expected to
	// fail without contacting the registry at all.
	name := "docker.io/library/ic-absent-" + strings.ToLower(shared.RandString(8)) + ":latest"
	r, err := c.Resource(KindImage, name, &ImageConfig{})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure, OptionCreate(), OptionPullMode(PullNever))
	require.ErrorIs(t, err, ErrNotFound)
}

func TestImageBuild_StoreHitSkipsBuilder(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()

	// Seed the cache under the alias the build would produce.
	seed := newRandomTestClient(t, "image-build-seed-")
	r, err := seed.Resource(KindImage, "docker.io/library/alpine:3.20", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	// Another project wanting the same alias must copy from the cache. The
	// context does not exist, so invoking the builder would fail.
	c := newRandomTestClient(t, "image-build-cachehit-")
	b, err := c.Resource(KindImage, "docker.io/library/alpine:3.20", &ImageConfig{
		Build: &BuildConfig{Context: "/nonexistent-build-context"},
	})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, b, ActionEnsure, OptionCreate()))
	require.True(t, b.IsEnsured())
}

func TestAddServicePlatform(t *testing.T) {
	t.Parallel()

	// A typo is one service's mistake, not two services disagreeing. Reporting
	// it here would fail project load, which down needs to succeed, so it is
	// resolveArch's at Ensure - and it must not surface as a conflict.
	t.Run("a platform that does not parse", func(t *testing.T) {
		t.Parallel()

		img := &Image{incusName: "docker.io/library/nginx:alpine"}
		img.Config.Platform = "linux/x86-64"

		require.NoError(t, img.AddService("web", "linux/x86-64"))
		require.NoError(t, img.AddService("api", "linux/x86-64"))

		_, _, err := img.resolvePlatform("linux/x86-64")
		require.ErrorIs(t, err, ErrNoPlatform)
	})

	// Services load in map order, so both orderings have to end up reporting
	// the unusable one rather than one of them running on the other's.
	t.Run("a typo beside a valid platform, either order", func(t *testing.T) {
		t.Parallel()

		for _, order := range [][2]string{
			{"linux/amd64", "linux/pdp11"},
			{"linux/pdp11", "linux/amd64"},
		} {
			img := &Image{incusName: "docker.io/library/nginx:alpine"}
			img.Config.Platform = order[0]

			require.NoError(t, img.AddService("a", order[0]))
			require.NoError(t, img.AddService("b", order[1]))

			_, _, err := img.resolvePlatform(img.requestedPlatform())
			require.ErrorIs(t, err, ErrNoPlatform, "%v", order)
		}
	})

	// One service's build.platforms and platform are not two services either.
	t.Run("build.platforms against platform on one service", func(t *testing.T) {
		t.Parallel()

		img := &Image{incusName: "docker.io/me/app:dev"}
		img.Config.Platform = "linux/amd64"
		img.Config.Build = &BuildConfig{Context: ".", Platform: "linux/arm64"}

		require.NoError(t, img.AddService("app", "linux/amd64"))
	})

	t.Run("one platform, spelled two ways", func(t *testing.T) {
		t.Parallel()

		img := &Image{incusName: "docker.io/library/nginx:alpine"}
		img.Config.Platform = "linux/arm64"

		require.NoError(t, img.AddService("web", "linux/arm64"))
		require.NoError(t, img.AddService("api", "linux/arm64/v8"))
		require.NoError(t, img.AddService("worker", ""))
	})

	t.Run("an unset platform takes the explicit one", func(t *testing.T) {
		t.Parallel()

		img := &Image{incusName: "docker.io/library/nginx:alpine"}

		require.NoError(t, img.AddService("web", ""))
		require.NoError(t, img.AddService("api", "linux/arm64"))
		require.Equal(t, "linux/arm64", img.Config.Platform)
	})

	t.Run("two services, two architectures", func(t *testing.T) {
		t.Parallel()

		img := &Image{incusName: "docker.io/library/nginx:alpine"}
		img.Config.Platform = "linux/amd64"

		require.NoError(t, img.AddService("web", "linux/amd64"))

		err := img.AddService("api", "linux/arm64")
		require.ErrorIs(t, err, ErrPlatformConflict)
	})
}

func TestProjectArchOK(t *testing.T) {
	t.Parallel()

	oci := &imageSource{info: &iclient.ConfigRemoteInfo{Protocol: "oci"}}

	tests := []struct {
		name     string
		arch     string
		platform string
		build    *BuildConfig
		source   *imageSource
		stored   string
		ok       bool
	}{
		{
			name: "nothing resolved yet", stored: "x86_64", ok: true,
		},
		{
			name: "the architecture asked for",
			arch: "x86_64", platform: "amd64", source: oci, stored: "x86_64", ok: true,
		},
		{
			name: "another architecture entirely",
			arch: "aarch64", platform: "arm64", source: oci, stored: "x86_64", ok: false,
		},
		{
			// incusd reads the manifest's architecture field, which has no
			// variant, so a pinned v7 lands as armv6l.
			name: "a pulled arm variant, as incusd labels it",
			arch: "armv7l", platform: "arm/v7", source: oci, stored: "armv6l", ok: true,
		},
		{
			// buildMetadataTar writes r.arch, so the same allowance would
			// reject what the build just imported.
			name: "a built arm variant, as we label it",
			arch: "armv7l", platform: "arm/v7", source: oci, stored: "armv7l", ok: true,
			build: &BuildConfig{Context: "."},
		},
		{
			name: "a built image of another architecture",
			arch: "armv7l", platform: "arm/v7", source: oci, stored: "x86_64", ok: false,
			build: &BuildConfig{Context: "."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			img := &Image{arch: tt.arch, platform: tt.platform, source: tt.source}
			img.Config.Build = tt.build

			require.Equal(t, tt.ok, img.projectArchOK(tt.stored))
		})
	}
}

// lockableImage returns an Image with its cache resolved, ready for lockStore.
func lockableImage(ctx context.Context, t *testing.T, c *Client, name string) *Image {
	_, err := c.globalClient.EnsureProject(c.globalClient.config.GlobalProject, EnsureProjectWithCreate())
	require.NoError(t, err)

	r, err := c.Resource(KindImage, name, &ImageConfig{})
	require.NoError(t, err)

	img, ok := r.(*Image)
	require.True(t, ok)
	require.NoError(t, img.setupCacheAndSource(ctx))

	return img
}

func TestImageLockStore_SameAliasSerializes(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	name := "docker.io/library/ic-lock-" + strings.ToLower(shared.RandString(8)) + ":latest"
	a := lockableImage(ctx, t, newRandomTestClient(t, "image-lock-same-a-"), name)
	b := lockableImage(ctx, t, newRandomTestClient(t, "image-lock-same-b-"), name)

	release, err := a.lockStore(ctx)
	require.NoError(t, err)

	// The t.Fatal below returns without reaching the release further down.
	release = sync.OnceFunc(release)
	defer release()

	acquired := make(chan error, 1)
	go func() {
		releaseB, err := b.lockStore(ctx)
		if releaseB != nil {
			releaseB()
		}
		acquired <- err
	}()

	select {
	case <-acquired:
		t.Fatal("second lock acquired while the first was held")
	case <-time.After(time.Second):
	}

	release()

	select {
	case err := <-acquired:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("second lock never acquired after release")
	}
}

func TestImageLockStore_DifferentAliasesDoNotBlock(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	suffix := strings.ToLower(shared.RandString(8))
	a := lockableImage(ctx, t, newRandomTestClient(t, "image-lock-diff-a-"), "docker.io/library/ic-locka-"+suffix+":latest")
	b := lockableImage(ctx, t, newRandomTestClient(t, "image-lock-diff-b-"), "docker.io/library/ic-lockb-"+suffix+":latest")

	release, err := a.lockStore(ctx)
	require.NoError(t, err)
	defer release()

	acquired := make(chan error, 1)
	go func() {
		releaseB, err := b.lockStore(ctx)
		if releaseB != nil {
			releaseB()
		}
		acquired <- err
	}()

	select {
	case err := <-acquired:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("a different alias blocked on an unrelated lock")
	}
}

func TestImageEnsure_ConcurrentSameImage(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	const workers = 4
	images := make([]*Image, workers)
	for i := range images {
		c := newRandomTestClient(t, "image-concurrent-same-")
		r, err := c.Resource(KindImage, "docker.io/library/alpine:3.21", &ImageConfig{})
		require.NoError(t, err)

		img, ok := r.(*Image)
		require.True(t, ok)
		images[i] = img
	}

	var wg sync.WaitGroup
	errs := make([]error, workers)

	for i, img := range images {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = RunAction(ctx, img, ActionEnsure, OptionCreate())
		}()
	}
	wg.Wait()

	// One alias, so every worker must end up on the same fingerprint.
	for i, err := range errs {
		require.NoError(t, err, i)
		require.True(t, images[i].IsEnsured(), i)
		require.Equal(t, images[0].State().IncusAlias.Target, images[i].State().IncusAlias.Target, i)
	}
}

func TestImageEnsure_ConcurrentDifferentImages(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	names := []string{
		"docker.io/library/alpine:3.21",
		"docker.io/library/alpine:3.20",
		"docker.io/library/busybox:latest",
	}

	images := make([]*Image, len(names))
	for i, name := range names {
		c := newRandomTestClient(t, "image-concurrent-diff-")
		r, err := c.Resource(KindImage, name, &ImageConfig{})
		require.NoError(t, err)

		img, ok := r.(*Image)
		require.True(t, ok)
		images[i] = img
	}

	var wg sync.WaitGroup
	errs := make([]error, len(names))

	for i, img := range images {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = RunAction(ctx, img, ActionEnsure, OptionCreate())
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, err := range errs {
		require.NoError(t, err, names[i])
		require.True(t, images[i].IsEnsured(), names[i])

		target := images[i].State().IncusAlias.Target
		require.False(t, seen[target], "distinct images share a fingerprint")
		seen[target] = true
	}
}

func TestImageEnsure_ProjectCopySurvivesCacheDeletion(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-cache-pruned-")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:1.33", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	img, ok := r.(*Image)
	require.True(t, ok)
	require.NotNil(t, img.cache)

	// Another project prunes the cache entry out from under us.
	cacheAlias, _, err := img.cache.incus.GetImageAlias(ctx, img.cache.incusProject, img.cacheAlias(), nil)
	require.NoError(t, err)

	op, err := img.cache.incus.DeleteImage(ctx, img.cache.incusProject, cacheAlias.Target)
	require.NoError(t, err)

	_, err = iclient.WaitOperation(ctx, op)
	require.NoError(t, err)

	_, _, err = img.cache.incus.GetImageAlias(ctx, img.cache.incusProject, img.cacheAlias(), nil)
	require.Error(t, err)

	// The project still holds it, so Ensure must answer from there.
	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
	require.True(t, r.IsEnsured())

	// A refill would mean it went looking past its own project.
	_, _, err = img.cache.incus.GetImageAlias(ctx, img.cache.incusProject, img.cacheAlias(), nil)
	require.Error(t, err, "ensure repopulated the cache instead of using the project copy")
}

func TestImagePullNever_NoCacheStoreMiss(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-never-nocache-")
	c.imageCache = nil

	r, err := c.Resource(KindImage, "docker.io/library/alpine:3.21", &ImageConfig{})
	require.NoError(t, err)

	// Without a cache the project is the store, and it is empty.
	err = RunAction(ctx, r, ActionEnsure, OptionCreate(), OptionPullMode(PullNever))
	require.ErrorIs(t, err, ErrNotFound)
}

func TestImageCreateDirect_NoSource(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-nosource-")
	c.imageCache = nil

	img := lockableImage(ctx, t, c, "docker.io/library/alpine:3.21")
	img.source = nil

	err := img.createDirect(ctx, NewOptions(OptionCreate()))
	require.ErrorIs(t, err, ErrImageSource)
}

func TestImageLockStore_NoCacheIsNoop(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-lock-nocache-")
	c.imageCache = nil

	img := lockableImage(ctx, t, c, "docker.io/library/alpine:3.21")
	require.Nil(t, img.cache)

	release, err := img.lockStore(ctx)
	require.NoError(t, err)
	require.NotNil(t, release)
	release()
}

func TestImageBuild_NeverErrors(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-build-never-")

	r, err := c.Resource(KindImage, "localhost/ic-build-never-"+strings.ToLower(shared.RandString(8))+":latest", &ImageConfig{
		Build: &BuildConfig{Context: "/nonexistent-build-context"},
	})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure, OptionCreate(), OptionBuild(BuildInfo{Mode: BuildNever}))
	require.Error(t, err)
	require.False(t, r.IsEnsured())
}

func TestImageBuild_WithoutCreateDoesNotBuild(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-build-nocreate-")

	// The context does not exist, so a build attempt would fail differently.
	r, err := c.Resource(KindImage, "localhost/ic-build-nocreate-"+strings.ToLower(shared.RandString(8))+":latest", &ImageConfig{
		Build: &BuildConfig{Context: "/nonexistent-build-context"},
	})
	require.NoError(t, err)

	err = RunAction(ctx, r, ActionEnsure)
	require.ErrorIs(t, err, ErrNotFound)
	require.False(t, r.IsEnsured())
}

func TestImageBuild_ForceIgnoresStoreHit(t *testing.T) {
	skipLocal(t)
	ctx := t.Context()

	// Seed the cache under the alias a build would produce.
	seed := newRandomTestClient(t, "image-build-force-seed-")
	s, err := seed.Resource(KindImage, "docker.io/library/alpine:3.20", &ImageConfig{})
	require.NoError(t, err)
	require.NoError(t, RunAction(ctx, s, ActionEnsure, OptionCreate()))

	// BuildForce must reach the builder despite the store hit, and the
	// context does not exist, so it has to fail.
	c := newRandomTestClient(t, "image-build-force-")
	b, err := c.Resource(KindImage, "docker.io/library/alpine:3.20", &ImageConfig{
		Build: &BuildConfig{Context: "/nonexistent-build-context"},
	})
	require.NoError(t, err)

	err = RunAction(ctx, b, ActionEnsure, OptionCreate(), OptionBuild(BuildInfo{Mode: BuildForce}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "building container image")
}

func TestImageNoCache(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-no-cache-")
	c.imageCache = nil

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))
}

// The refresh deletes the image between resolving its source and pulling it
// back, so anything cleared there is read from the registry a second time.
func TestImageClearStateKeepsWhatTheSourceHeld(t *testing.T) {
	t.Parallel()
	c := NewOfflineClient(t.Context(), "test")

	r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
	require.NoError(t, err)

	img, ok := r.(*Image)
	require.True(t, ok)

	img.updateState(func(s *ImageState) {
		s.IncusAlias = &incusApi.ImageAliasesEntry{Name: "docker.io/library/busybox:latest"}
		s.ETag = "an-etag"
		s.Size = 42
		s.Cmd = "sh"
		s.SourceChanged = true
	})

	img.clearState()

	state := img.State()
	require.False(t, img.IsEnsured())
	assert.Empty(t, state.ETag)
	assert.Zero(t, state.Size)

	assert.True(t, state.SourceChanged)
	assert.Equal(t, "sh", state.Cmd, "the config describes the content, not the fetch")
}

func TestImageResolveSource(t *testing.T) {
	t.Parallel()
	skipLocal(t)
	ctx := t.Context()
	c := newRandomTestClient(t, "image-resolve-source-")

	r, err := c.Resource(KindImage, "docker.io/library/alpine:3.22", &ImageConfig{})
	require.NoError(t, err)

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

	deletes := 0
	c.AddHookAfter(func(_ context.Context, action Action, r Resource, _ Options, err error) error {
		if action == ActionDelete && r.Kind() == KindImage {
			deletes++
		}

		return err
	})

	require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate(), OptionResolveSource()))

	img, ok := r.(*Image)
	require.True(t, ok)

	state := img.State()
	require.NotNil(t, state.IncusAlias)

	// The tag has not moved, so resolving the registry must not mark the
	// stored image as changed regardless of how incusd hashes its fingerprint.
	assert.False(t, state.SourceChanged)
	assert.Zero(t, deletes, "resolving a source deletes nothing")
}

func TestImageDeleteCache(t *testing.T) {
	t.Parallel()
	skipLocal(t)

	tests := []struct {
		name   string
		image  string
		opts   []Option
		cached bool
	}{
		{
			name:   "a plain delete leaves the cached copy",
			image:  "docker.io/library/busybox:1.35",
			cached: true,
		},
		{
			name:  "OptionCache takes the cached copy with it",
			image: "docker.io/library/busybox:1.34",
			opts:  []Option{OptionCache()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			// A cache of its own: deleting out of the shared one would pull an
			// image from under whatever else is copying it at that moment.
			cache := newRandomTestClient(t, "image-delete-store-")
			c := newRandomTestClient(t, "image-delete-cache-")

			r, err := c.Resource(KindImage, tt.image, &ImageConfig{CacheClient: cache})
			require.NoError(t, err)

			require.NoError(t, RunAction(ctx, r, ActionEnsure, OptionCreate()))

			img, ok := r.(*Image)
			require.True(t, ok)

			_, _, err = cache.incus.GetImageAlias(ctx, cache.incusProject, img.cacheAlias(), nil)
			require.NoError(t, err, "the ensure should have left %q in the cache", img.cacheAlias())

			require.NoError(t, RunAction(ctx, r, ActionDelete, tt.opts...))

			_, _, err = cache.incus.GetImageAlias(ctx, cache.incusProject, img.cacheAlias(), nil)
			if tt.cached {
				require.NoError(t, err, "a plain delete must leave the cache alone")

				return
			}

			require.Error(t, err, "the cached copy must be gone")
		})
	}
}

// ----------------------------------------------------------------------------
// Hook Tests
// ----------------------------------------------------------------------------

func TestImageHooks(t *testing.T) {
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
					if action == ActionEnsure && r.Kind() == KindImage {
						called = true
					}
					return err
				})
				r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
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
					if action == ActionEnsure && r.Kind() == KindImage {
						called = true
					}
					return err
				})
				r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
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
					if action == ActionEnsure && r.Kind() == KindImage {
						receivedErr = err
					}
					return err
				})
				r, err := c.Resource(KindImage, "docker.io/library/nonexistent:latest", &ImageConfig{})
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
					if r.Name() == "docker.io/library/abort-me:latest" {
						return ErrAborted
					}
					return err
				})
				r, err := c.Resource(KindImage, "docker.io/library/abort-me:latest", &ImageConfig{})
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
				r, err := c.Resource(KindImage, "docker.io/library/nonexistent:latest", &ImageConfig{})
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
				r, err := c.Resource(KindImage, "docker.io/library/busybox:latest", &ImageConfig{})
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
			c := newRandomTestClient(t, "image-hook-")
			tt.run(t, c)
		})
	}
}
