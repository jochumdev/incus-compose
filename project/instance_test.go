package project

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/testlib"
	"github.com/lxc/incus-compose/shared"
)

func TestFormatMemoryLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		bytes int64
		want  string
	}{
		{name: "gib", bytes: 2 << 30, want: "2GiB"},
		{name: "mib", bytes: 512 << 20, want: "512MiB"},
		{name: "kib", bytes: 64 << 10, want: "64KiB"},
		{name: "bytes", bytes: 1537, want: "1537B"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, formatMemoryLimit(tt.bytes))
		})
	}
}

func TestApplyRestartPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		policy string
		want   map[string]string
	}{
		{name: "always", policy: "always", want: map[string]string{"boot.autostart": "true"}},
		{name: "on failure", policy: "on-failure", want: map[string]string{"boot.autostart": "true", "boot.autorestart": "true"}},
		{name: "unless stopped", policy: "unless-stopped", want: map[string]string{}},
		{name: "no", policy: "no", want: map[string]string{"boot.autostart": "false"}},
		{name: "default", policy: "", want: map[string]string{"boot.autostart": "false"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := map[string]string{}
			applyRestartPolicy(config, tt.policy)
			assert.Equal(t, tt.want, config)
		})
	}
}

func TestFormatTmpfsSize(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "", formatTmpfsSize(nil))
	assert.Equal(t, "", formatTmpfsSize(&types.ServiceVolumeTmpfs{}))
	assert.Equal(t, "4096", formatTmpfsSize(&types.ServiceVolumeTmpfs{Size: 4096}))
}

func TestParseSecretOwnershipAndMode(t *testing.T) {
	t.Parallel()

	mode := types.FileMode(0o640)

	// Neither given leaves the owner unset, so the file lands as the instance user.
	assert.Nil(t, secretOwner("", ""))
	assert.Equal(t, &client.Owner{UID: 1000}, secretOwner("1000", ""))
	assert.Equal(t, &client.Owner{UID: 1000, GID: 1001}, secretOwner("1000", "1001"))
	assert.Equal(t, &client.Owner{}, secretOwner("not-a-number", ""))
	assert.Equal(t, 0o400, parseSecretMode(nil))
	assert.Equal(t, 0o440, parseSecretMode(&mode))
}

func TestCheckEntrypoint(t *testing.T) {
	t.Parallel()

	// Both explicitly empty leaves nothing to exec.
	err := checkEntrypoint(types.ServiceConfig{
		Name:          "web",
		ContainerSpec: types.ContainerSpec{Entrypoint: types.ShellCommand{}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web")

	// An explicitly empty entrypoint is fine as long as a command remains.
	require.NoError(t, checkEntrypoint(types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Entrypoint: types.ShellCommand{},
			Command:    types.ShellCommand{"httpd"},
		},
	}))

	// An unset entrypoint is never an error, with or without a command.
	require.NoError(t, checkEntrypoint(types.ServiceConfig{Name: "web"}))
	require.NoError(t, checkEntrypoint(types.ServiceConfig{
		Name:          "web",
		ContainerSpec: types.ContainerSpec{Command: types.ShellCommand{"httpd"}},
	}))
}

func TestNetworkExtensionsExtractsXIncus(t *testing.T) {
	t.Parallel()

	proj, err := New().Load(t.Context(), LoadWorkingDir(fixturePath("with-network-ranges")))
	require.NoError(t, err)

	exts, err := networkExtensions(proj.Networks["backend"])
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"ipv4.address":     "10.200.0.1/24",
		"ipv4.dhcp.ranges": "10.200.0.100-10.200.0.200",
		"ipv6.address":     "fd42:1::1/64",
	}, exts)
	// Never nil: callers write defaults such as ipv4.nat into it.
	emptyExts, err := networkExtensions(types.NetworkConfig{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{}, emptyExts)
}

func TestNetworkExtensionsIPAM(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		config    types.NetworkConfig
		want      map[string]string
		expectErr bool
	}{
		{
			name: "subnet and gateway calculates ipv4.address",
			config: types.NetworkConfig{
				Driver: "bridge",
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv4.address": "192.168.178.1/25",
			},
		},
		{
			name: "subnet without gateway fails",
			config: types.NetworkConfig{
				Driver: "bridge",
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet: "192.168.178.0/25",
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "ipv6 subnet and gateway calculates ipv6.address",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "fd00:dead:beef::/64",
							Gateway: "fd00:dead:beef::1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv6.address": "fd00:dead:beef::1/64",
			},
		},
		{
			name: "x-incus overrides ipam",
			config: types.NetworkConfig{
				Extensions: types.Extensions{
					"x-incus": map[string]any{
						"ipv4.address": "10.0.0.1/24",
					},
				},
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv4.address": "10.0.0.1/24",
			},
		},
		{
			name: "x-incus overrides ipam with none",
			config: types.NetworkConfig{
				Extensions: types.Extensions{
					"x-incus": map[string]any{
						"ipv4.address": "none",
					},
				},
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv4.address": "none",
			},
		},
		{
			name: "x-incus overrides ipam with empty string",
			config: types.NetworkConfig{
				Extensions: types.Extensions{
					"x-incus": map[string]any{
						"ipv4.address": "",
					},
				},
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv4.address": "",
			},
		},
		{
			name: "gateway not in subnet fails",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "10.0.0.1",
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "invalid subnet fails",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "not-a-cidr",
							Gateway: "192.168.178.1",
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "invalid gateway fails",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "not-an-ip",
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "dual-stack IPv4 and IPv6 pools",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
						{
							Subnet:  "fd00:dead:beef::/64",
							Gateway: "fd00:dead:beef::1",
						},
					},
				},
			},
			want: map[string]string{
				"ipv4.address": "192.168.178.1/25",
				"ipv6.address": "fd00:dead:beef::1/64",
			},
		},
		{
			name: "multiple IPv4 pools rejected",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
						{
							Subnet:  "192.168.178.128/25",
							Gateway: "192.168.178.129",
						},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "more than 2 pools rejected",
			config: types.NetworkConfig{
				Ipam: types.IPAMConfig{
					Config: []*types.IPAMPool{
						{
							Subnet:  "192.168.178.0/25",
							Gateway: "192.168.178.1",
						},
						{
							Subnet:  "fd00:dead:beef::/64",
							Gateway: "fd00:dead:beef::1",
						},
						{
							Subnet:  "10.0.0.0/24",
							Gateway: "10.0.0.1",
						},
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := networkExtensions(tt.config)
			if tt.expectErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestServiceXIncusExtensionsExtractsXIncus(t *testing.T) {
	t.Parallel()

	proj, err := New().Load(t.Context(), LoadWorkingDir(fixturePath("with-incus-options")))
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"limits.memory":       "1024MB",
		"limits.cpu":          "2",
		"security.nesting":    "false",
		"oci.dns.nameservers": "9.9.9.9",
	}, serviceXIncusExtensions(proj.Services["web"]))
	assert.Nil(t, serviceXIncusExtensions(types.ServiceConfig{}))
}

func TestInstanceName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		service types.ServiceConfig
		index   int
		scale   int
		want    string
	}{
		{name: "default", service: types.ServiceConfig{Name: "web"}, index: 1, scale: 1, want: "web-1"},
		{name: "container name single", service: types.ServiceConfig{Name: "web", ContainerName: "mydb"}, index: 1, scale: 1, want: "mydb"},
		{name: "container name scaled", service: types.ServiceConfig{Name: "web", ContainerName: "mydb"}, index: 2, scale: 3, want: "mydb-2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, instanceName(tt.service, tt.index, tt.scale))
		})
	}
}

func TestInstanceConfig(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	val := "bar"
	retries := uint64(3)
	service := types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Environment: types.MappingWithEquals{"FOO": &val, "SKIP": nil},
			Labels:      types.Labels{"com.example": "x"},
			Command:     types.ShellCommand{"/bin/sh", "-c", "echo hi"},
			DNS:         types.StringList{"8.8.8.8", "1.1.1.1"},
			DNSSearch:   types.StringList{"example.com"},
			DomainName:  "example.com",
		},
		WorkloadSpec: types.WorkloadSpec{
			HealthCheck: &types.HealthCheckConfig{
				Test:    types.HealthCheckTest{"CMD", "curl", "-f", "http://localhost"},
				Retries: &retries,
			},
		},
		Restart: "always",
		Deploy: &types.DeployConfig{
			Resources: types.Resources{
				Limits: &types.Resource{NanoCPUs: 2, MemoryBytes: 512 << 20},
			},
		},
	}

	config, err := instanceConfig(c, service, "", nil, nil)
	require.NoError(t, err)

	assert.Equal(t, "bar", config["environment.FOO"])
	assert.NotContains(t, config, "environment.SKIP")
	assert.Equal(t, "x", config["user.label.com.example"])
	// The entrypoint is assembled in the client layer (image entrypoint +
	// AppendEntrypoint), so instanceConfig no longer emits oci.entrypoint.
	assert.NotContains(t, config, "oci.entrypoint")
	assert.Equal(t, "true", config["boot.autostart"])
	assert.Equal(t, "always", config[client.HealthKeyPrefix+"restart"])
	assert.Equal(t, "200ms/100ms", config["limits.cpu.allowance"])
	assert.Equal(t, "512MiB", config["limits.memory"])
	assert.NotContains(t, config, client.HealthStatusKey,
		"ic-healthd is the only writer of the status; a value here is one it has to correct")
	assert.Equal(t, `["CMD","curl","-f","http://localhost"]`, config[client.HealthKeyPrefix+"test"])
	assert.Equal(t, "3", config[client.HealthKeyPrefix+"retries"])
	assert.Equal(t, "8.8.8.8,1.1.1.1", config["oci.dns.nameservers"])
	assert.Equal(t, "example.com", config["oci.dns.search"])
	assert.Equal(t, "example.com", config["oci.dns.domain"])
}

// What the compose file says about health is what stops the image's own
// HEALTHCHECK being read in client.Instance.create, so these two keys carry it.
func TestInstanceConfigHealthCheckDisable(t *testing.T) {
	t.Parallel()

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	interval := types.Duration(5 * time.Second)

	for _, tt := range []struct {
		name    string
		check   *types.HealthCheckConfig
		restart string
		enabled string
		test    string
	}{
		{
			name: "saying nothing leaves both unset, which is what lets the image speak",
		},
		{
			name:    "a restart policy alone is watched without a test of its own",
			restart: "always",
			enabled: "true",
		},
		{
			name:    "a declared check is enabled and carries its test",
			check:   &types.HealthCheckConfig{Test: types.HealthCheckTest{"CMD", "true"}},
			enabled: "true",
			test:    `["CMD","true"]`,
		},
		{
			// The test key is what stops the image being read, so overriding a
			// duration alone must not write one.
			name:    "a block overriding only a duration keeps the image's test",
			check:   &types.HealthCheckConfig{Interval: &interval},
			enabled: "true",
		},
		{
			name:    "disable leaves nothing to watch",
			check:   &types.HealthCheckConfig{Disable: true},
			enabled: "false",
		},
		{
			name:    "disable with a restart policy is watched with a no-op probe",
			check:   &types.HealthCheckConfig{Disable: true},
			restart: "always",
			enabled: "true",
			test:    `["NONE"]`,
		},
		{
			name:    "test NONE is the spelling of disable the image uses",
			check:   &types.HealthCheckConfig{Test: types.HealthCheckTest{"NONE"}},
			enabled: "false",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config, err := instanceConfig(c, types.ServiceConfig{
				Name:    "web",
				Restart: tt.restart,
				WorkloadSpec: types.WorkloadSpec{
					HealthCheck: tt.check,
				},
			}, "", nil, nil)
			require.NoError(t, err)

			if tt.enabled == "" {
				assert.NotContains(t, config, shared.HealthEnabledKey)
			} else {
				assert.Equal(t, tt.enabled, config[shared.HealthEnabledKey])
			}

			if tt.test == "" {
				assert.NotContains(t, config, client.HealthKeyPrefix+"test")
			} else {
				assert.Equal(t, tt.test, config[client.HealthKeyPrefix+"test"])
			}
		})
	}
}

func TestInstanceConfigResourceLimits(t *testing.T) {
	t.Parallel()

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	tests := []struct {
		name       string
		cpus       float32
		memLimit   types.UnitBytes
		limits     *types.Resource
		xIncus     map[string]any
		want       map[string]string
		notPresent []string
	}{
		{
			name:   "integer cpu and memory",
			limits: &types.Resource{NanoCPUs: 2, MemoryBytes: 512 << 20},
			want: map[string]string{
				"limits.cpu.allowance": "200ms/100ms",
				"limits.memory":        "512MiB",
			},
			// limits.cpu pins a cpuset rather than capping usage, so compose
			// cpus must never land there.
			notPresent: []string{"limits.cpu"},
		},
		{
			name:   "fractional cpu",
			limits: &types.Resource{NanoCPUs: 0.5},
			want: map[string]string{
				"limits.cpu.allowance": "50ms/100ms",
			},
			notPresent: []string{"limits.cpu", "limits.memory"},
		},
		{
			name:   "sub-millisecond cpu keeps a non-zero quota",
			limits: &types.Resource{NanoCPUs: 0.001},
			want: map[string]string{
				"limits.cpu.allowance": "1ms/100ms",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name:     "service-level cpus and mem_limit",
			cpus:     2,
			memLimit: 512 << 20,
			want: map[string]string{
				"limits.cpu.allowance": "200ms/100ms",
				"limits.memory":        "512MiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name: "service-level fractional cpus",
			cpus: 0.5,
			want: map[string]string{
				"limits.cpu.allowance": "50ms/100ms",
			},
			notPresent: []string{"limits.cpu", "limits.memory"},
		},
		{
			name:     "deploy limits win over service-level",
			cpus:     1,
			memLimit: 256 << 20,
			limits:   &types.Resource{NanoCPUs: 4, MemoryBytes: 1 << 30},
			want: map[string]string{
				"limits.cpu.allowance": "400ms/100ms",
				"limits.memory":        "1GiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name:   "service-level cpus fills what deploy leaves out",
			cpus:   2,
			limits: &types.Resource{MemoryBytes: 512 << 20},
			want: map[string]string{
				"limits.cpu.allowance": "200ms/100ms",
				"limits.memory":        "512MiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name:     "service-level mem_limit fills what deploy leaves out",
			memLimit: 512 << 20,
			limits:   &types.Resource{NanoCPUs: 2},
			want: map[string]string{
				"limits.cpu.allowance": "200ms/100ms",
				"limits.memory":        "512MiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name:   "deploy fractional cpus replaces a service-level value",
			cpus:   4,
			limits: &types.Resource{NanoCPUs: 0.25},
			want: map[string]string{
				"limits.cpu.allowance": "25ms/100ms",
			},
			notPresent: []string{"limits.cpu", "limits.memory"},
		},
		{
			name:     "x-incus overrides service-level cpus and mem_limit",
			cpus:     2,
			memLimit: 512 << 20,
			xIncus: map[string]any{
				"limits.cpu.allowance": "400ms/100ms",
				"limits.memory":        "1GiB",
			},
			want: map[string]string{
				"limits.cpu.allowance": "400ms/100ms",
				"limits.memory":        "1GiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			name:   "x-incus overrides the allowance and memory",
			limits: &types.Resource{NanoCPUs: 2, MemoryBytes: 512 << 20},
			xIncus: map[string]any{
				"limits.cpu.allowance": "25%",
				"limits.memory":        "1GiB",
			},
			want: map[string]string{
				"limits.cpu.allowance": "25%",
				"limits.memory":        "1GiB",
			},
			notPresent: []string{"limits.cpu"},
		},
		{
			// x-incus is raw passthrough, so pinning stays available to anyone
			// who wants it alongside the allowance we derive.
			name:   "x-incus can still pin a cpuset",
			limits: &types.Resource{NanoCPUs: 2},
			xIncus: map[string]any{
				"limits.cpu": "0-3",
			},
			want: map[string]string{
				"limits.cpu":           "0-3",
				"limits.cpu.allowance": "200ms/100ms",
			},
			notPresent: []string{"limits.memory"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			service := types.ServiceConfig{
				Name: "web",
				ContainerSpec: types.ContainerSpec{
					CPUS:     tt.cpus,
					MemLimit: tt.memLimit,
				},
			}
			if tt.limits != nil {
				service.Deploy = &types.DeployConfig{
					Resources: types.Resources{Limits: tt.limits},
				}
			}

			if tt.xIncus != nil {
				service.Extensions = types.Extensions{"x-incus": tt.xIncus}
			}

			config, err := instanceConfig(c, service, "test", nil, nil)
			require.NoError(t, err)

			for key, value := range tt.want {
				assert.Equal(t, value, config[key])
			}
			for _, key := range tt.notPresent {
				assert.NotContains(t, config, key)
			}
		})
	}
}

func TestInstanceConfigSysctls(t *testing.T) {
	t.Parallel()

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	service := types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Sysctls: types.Mapping{
				"net.ipv4.conf.all.src_valid_mark": "1",
				"net.ipv6.conf.all.disable_ipv6":   "0",
			},
		},
	}

	config, err := instanceConfig(c, service, "test", nil, nil)
	require.NoError(t, err)

	assert.Equal(t, "1", config["linux.sysctl.net.ipv4.conf.all.src_valid_mark"])
	assert.Equal(t, "0", config["linux.sysctl.net.ipv6.conf.all.disable_ipv6"])
}

func TestInstanceConfigMinimal(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	config, err := instanceConfig(c, types.ServiceConfig{Name: "web"}, "project1", nil, nil)
	require.NoError(t, err)
	// Only the default restart policy is applied.
	assert.Equal(t, map[string]string{
		"boot.autostart":                   "false",
		"user.label.incus-compose.project": "project1",
		"user.label.incus-compose.service": "web",
	}, config)
}

func TestInstanceConfigXIncusOverrides(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	proj, err := New().Load(t.Context(), LoadWorkingDir(fixturePath("with-incus-options")))
	require.NoError(t, err)

	config, err := instanceConfig(c, proj.Services["web"], "", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "1024MB", config["limits.memory"])
	assert.Equal(t, "2", config["limits.cpu"])
	assert.Equal(t, "false", config["security.nesting"])
	// x-incus wins over the compose `dns:` field for the same Incus key.
	assert.Equal(t, "9.9.9.9", config["oci.dns.nameservers"])
}

func TestInstanceConfigDefaultsPrecedence(t *testing.T) {
	t.Parallel()

	// Offline: defaults and marks are applied unconditionally, without the
	// Incus72Extension gate that only covers service.DNS/dns_search.
	c := client.NewOfflineClient(t.Context(), "test")

	defaults := map[string]string{
		"oci.dns.nameservers": "10.0.0.53",
		"oci.dns.search":      "project.incus",
	}

	t.Run("defaults applied when service has no dns", func(t *testing.T) {
		t.Parallel()
		config, err := instanceConfig(c, types.ServiceConfig{Name: "web"}, "test", defaults, nil)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.53", config["oci.dns.nameservers"])
		assert.Equal(t, "project.incus", config["oci.dns.search"])
	})

	t.Run("marks override defaults", func(t *testing.T) {
		t.Parallel()
		marks := map[string]string{
			"oci.dns.nameservers": "1.2.3.4",
		}
		config, err := instanceConfig(c, types.ServiceConfig{Name: "web"}, "test", defaults, marks)
		require.NoError(t, err)
		assert.Equal(t, "1.2.3.4", config["oci.dns.nameservers"])
		assert.Equal(t, "project.incus", config["oci.dns.search"])
	})
}

func TestInstanceConfigDNSDisabled(t *testing.T) {
	t.Parallel()

	// Offline: the dns.disabled opt-out deletes keys regardless of extensions.
	c := client.NewOfflineClient(t.Context(), "test")

	defaults := map[string]string{
		"oci.dns.nameservers": "10.0.0.53",
		"oci.dns.search":      "project.incus",
	}

	t.Run("x-incus-compose dns disabled clears defaults", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{
			Name: "web",
			Extensions: types.Extensions{
				"x-incus-compose": map[string]any{
					"dns": map[string]any{
						"disabled": true,
					},
				},
			},
		}
		config, err := instanceConfig(c, service, "test", defaults, nil)
		require.NoError(t, err)
		assert.NotContains(t, config, "oci.dns.nameservers")
		assert.NotContains(t, config, "oci.dns.search")
	})
}

func TestInstanceConfigDNSPrecedenceWithExtension(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	if !c.Global().HasExtension(shared.Incus72Extension) {
		t.Skip("DNS tests require at least incus 7.2 or 7.0.1 LTS")
	}

	defaults := map[string]string{
		"oci.dns.nameservers": "10.0.0.53",
		"oci.dns.search":      "project.incus",
	}

	t.Run("service dns overrides defaults nameservers and suppresses default search", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				DNS: types.StringList{"9.9.9.9"},
			},
		}
		config, err := instanceConfig(c, service, "test", defaults, nil)
		require.NoError(t, err)
		assert.Equal(t, "9.9.9.9", config["oci.dns.nameservers"])
		assert.NotContains(t, config, "oci.dns.search")
	})

	t.Run("service dns_search overrides defaults search", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				DNSSearch: types.StringList{"example.com"},
			},
		}
		config, err := instanceConfig(c, service, "test", defaults, nil)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.53", config["oci.dns.nameservers"])
		assert.Equal(t, "example.com", config["oci.dns.search"])
	})

	t.Run("service dns and dns_search both override defaults", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				DNS:       types.StringList{"9.9.9.9"},
				DNSSearch: types.StringList{"example.com"},
			},
		}
		config, err := instanceConfig(c, service, "test", defaults, nil)
		require.NoError(t, err)
		assert.Equal(t, "9.9.9.9", config["oci.dns.nameservers"])
		assert.Equal(t, "example.com", config["oci.dns.search"])
	})
}

func TestInstanceDependencyWaits(t *testing.T) {
	t.Parallel()

	t.Run("scale from options", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Services: types.Services{"db": {Name: "db"}}}
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			DependsOn: types.DependsOnConfig{
				"db": {Condition: types.ServiceConditionHealthy},
			},
		}}
		deps := instanceDependencyWaits(nil, p, service, &ResourcesOptions{Scale: map[string]int{"db": 2}})
		assert.Equal(t, map[string]string{
			"db-1": client.HealthStatusHealthy,
			"db-2": client.HealthStatusHealthy,
		}, deps)
	})

	t.Run("scale from replicas", func(t *testing.T) {
		t.Parallel()
		reps := 3
		p := &types.Project{Services: types.Services{"db": {Name: "db", Deploy: &types.DeployConfig{Replicas: &reps}}}}
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			DependsOn: types.DependsOnConfig{
				"db": {Condition: types.ServiceConditionHealthy},
			},
		}}
		deps := instanceDependencyWaits(nil, p, service, &ResourcesOptions{})
		assert.Equal(t, map[string]string{
			"db-1": client.HealthStatusHealthy,
			"db-2": client.HealthStatusHealthy,
			"db-3": client.HealthStatusHealthy,
		}, deps)
	})

	t.Run("container name", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Services: types.Services{"db": {Name: "db", ContainerName: "mydb"}}}
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			DependsOn: types.DependsOnConfig{
				"db": {Condition: types.ServiceConditionHealthy},
			},
		}}
		deps := instanceDependencyWaits(nil, p, service, &ResourcesOptions{})
		assert.Equal(t, map[string]string{"mydb": client.HealthStatusHealthy}, deps)
	})

	t.Run("non-healthy condition skipped", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Services: types.Services{"db": {Name: "db"}}}
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			DependsOn: types.DependsOnConfig{
				"db": {Condition: types.ServiceConditionStarted},
			},
		}}
		assert.Empty(t, instanceDependencyWaits(nil, p, service, &ResourcesOptions{}))
	})

	t.Run("no dependencies", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, instanceDependencyWaits(nil, &types.Project{}, types.ServiceConfig{Name: "web"}, &ResourcesOptions{}))
	})
}

func TestInstanceSecrets(t *testing.T) {
	// Not parallel: the "environment source" subtest uses t.Setenv, which panics
	// under a parallel ancestor.

	t.Run("file source", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "secret.txt")
		require.NoError(t, os.WriteFile(path, []byte("s3cr3t"), 0o600))
		p := &types.Project{Secrets: types.Secrets{"db_pw": {File: path}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Secrets: []types.ServiceSecretConfig{{Source: "db_pw", Target: "db_pw"}}}}

		secrets, err := instanceSecrets(p, service)
		require.NoError(t, err)
		require.Len(t, secrets, 1)
		require.Equal(t, "db_pw", secrets[0].Target)
		// An unset owner falls back to the image's oci.uid/oci.gid.
		assert.Nil(t, secrets[0].Owner)

		// A start closes the reader after pushing it, and the next start in the
		// same process reads it again.
		require.NoError(t, secrets[0].Content.Close())

		content, err := io.ReadAll(secrets[0].Content)
		require.NoError(t, err)
		assert.Equal(t, "s3cr3t", string(content))
	})

	t.Run("environment source", func(t *testing.T) {
		// Not parallel: uses t.Setenv.
		p := &types.Project{Secrets: types.Secrets{"s": {Environment: "MY_SECRET"}}, Environment: map[string]string{"MY_SECRET": "envval"}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Secrets: []types.ServiceSecretConfig{{Source: "s", Target: "s"}}}}

		secrets, err := instanceSecrets(p, service)
		require.NoError(t, err)
		require.Len(t, secrets, 1)
		require.Equal(t, "s", secrets[0].Target)
	})

	t.Run("undefined secret", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Secrets: []types.ServiceSecretConfig{{Source: "missing"}}}}
		_, err := instanceSecrets(&types.Project{}, service)
		require.Error(t, err)
	})

	t.Run("no source", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Secrets: types.Secrets{"s": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Secrets: []types.ServiceSecretConfig{{Source: "s"}}}}
		_, err := instanceSecrets(p, service)
		require.Error(t, err)
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Secrets: types.Secrets{"s": {File: filepath.Join(t.TempDir(), "nope")}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Secrets: []types.ServiceSecretConfig{{Source: "s"}}}}
		_, err := instanceSecrets(p, service)
		require.Error(t, err)
	})
}

func TestInstanceConfigs(t *testing.T) {
	t.Run("file source", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config.txt")
		require.NoError(t, os.WriteFile(path, []byte("config-value"), 0o644))
		p := &types.Project{Configs: types.Configs{"app": {File: path}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app", Target: "/etc/app.conf"}}}}

		configs, err := instanceConfigs(p, service)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, "/etc/app.conf", configs[0].Target)
		assert.Nil(t, configs[0].Owner)

		// The same content is pushed again after a start closed it.
		require.NoError(t, configs[0].Content.Close())

		content, err := io.ReadAll(configs[0].Content)
		require.NoError(t, err)
		assert.Equal(t, "config-value", string(content))
	})

	t.Run("content source", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Configs: types.Configs{"app": {Content: "inline-config"}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app", Target: "/etc/app.conf"}}}}

		configs, err := instanceConfigs(p, service)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, "/etc/app.conf", configs[0].Target)
	})

	t.Run("environment source", func(t *testing.T) {
		p := &types.Project{Configs: types.Configs{"app": {Environment: "MY_CONFIG", Content: "env-value"}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app", Target: "/etc/app.conf"}}}}

		configs, err := instanceConfigs(p, service)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, "/etc/app.conf", configs[0].Target)
	})

	t.Run("environment not found", func(t *testing.T) {
		p := &types.Project{Configs: types.Configs{"app": {Environment: "MISSING"}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app"}}}}
		_, err := instanceConfigs(p, service)
		require.Error(t, err)
	})

	t.Run("undefined config", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "missing"}}}}
		_, err := instanceConfigs(&types.Project{}, service)
		require.Error(t, err)
	})

	t.Run("no source", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Configs: types.Configs{"app": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app"}}}}
		_, err := instanceConfigs(p, service)
		require.Error(t, err)
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Configs: types.Configs{"app": {File: filepath.Join(t.TempDir(), "nope")}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app"}}}}
		_, err := instanceConfigs(p, service)
		require.Error(t, err)
	})

	t.Run("default target", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config.txt")
		require.NoError(t, os.WriteFile(path, []byte("val"), 0o644))
		p := &types.Project{Configs: types.Configs{"app": {File: path}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Configs: []types.ServiceConfigObjConfig{{Source: "app"}}}}

		configs, err := instanceConfigs(p, service)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		assert.Equal(t, "/app", configs[0].Target)
	})
}

func TestServiceToInstanceUser(t *testing.T) {
	t.Parallel()

	opts := &ResourcesOptions{}

	// A fresh client per call: c.Resource deduplicates by name, so a shared
	// client would hand every subtest the same cached "web-1" instance.
	build := func(user string) (*client.Instance, error) {
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Image: "docker.io/nginx:alpine", User: user}}
		p := &types.Project{Services: types.Services{"web": service}}
		inst, _, err := serviceToInstance(c, p, "web", opts, 1, 1)
		return inst, err
	}

	t.Run("uid only", func(t *testing.T) {
		t.Parallel()
		inst, err := build("1000")
		require.NoError(t, err)
		assert.Equal(t, "1000", inst.Config.User)
	})

	t.Run("uid and gid", func(t *testing.T) {
		t.Parallel()
		inst, err := build("1000:1001")
		require.NoError(t, err)
		assert.Equal(t, "1000:1001", inst.Config.User)
	})

	t.Run("no user", func(t *testing.T) {
		t.Parallel()
		inst, err := build("")
		require.NoError(t, err)
		assert.Empty(t, inst.Config.User)
		assert.NotContains(t, inst.Config.Extensions, "oci.uid")
	})

	// A name is carried through untouched; only the image resolves it, and it
	// is not pulled at translation time.
	t.Run("named user", func(t *testing.T) {
		t.Parallel()
		inst, err := build("netbox:root")
		require.NoError(t, err)
		assert.Equal(t, "netbox:root", inst.Config.User)
		assert.NotContains(t, inst.Config.Extensions, "oci.uid")
	})
}

func TestServiceToInstanceGroupAdd(t *testing.T) {
	t.Parallel()

	c := client.NewOfflineClient(t.Context(), "test")
	service := types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Image:    "docker.io/nginx:alpine",
			GroupAdd: []string{"12345", "23456"},
		},
	}
	p := &types.Project{Services: types.Services{"web": service}}

	inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"12345", "23456"}, inst.Config.GroupAdd)
}

func TestServiceToInstanceWorkingDir(t *testing.T) {
	t.Parallel()

	opts := &ResourcesOptions{}

	build := func(dir string) (*client.Instance, error) {
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Image: "docker.io/nginx:alpine", WorkingDir: dir}}
		p := &types.Project{Services: types.Services{"web": service}}
		inst, _, err := serviceToInstance(c, p, "web", opts, 1, 1)
		return inst, err
	}

	// The instance sets oci.cwd on create, not through Extensions.
	t.Run("set", func(t *testing.T) {
		t.Parallel()
		inst, err := build("/app")
		require.NoError(t, err)
		assert.Equal(t, "/app", inst.Config.WorkingDir)
		assert.NotContains(t, inst.Config.Extensions, "oci.cwd")
	})

	t.Run("unset keeps the image's", func(t *testing.T) {
		t.Parallel()
		inst, err := build("")
		require.NoError(t, err)
		assert.Empty(t, inst.Config.WorkingDir)
		assert.NotContains(t, inst.Config.Extensions, "oci.cwd")
	})
}

func TestServiceToInstancePorts(t *testing.T) {
	t.Parallel()

	t.Run("pre-7.0 server uses userspace proxy", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
			},
			WorkloadSpec: types.WorkloadSpec{
				Ports: []types.ServicePortConfig{{Published: "8080", Target: 80}},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}
		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
		require.Len(t, inst.Config.Devices, 1)
		assert.False(t, inst.Config.Devices[0].Config.Proxy.Nat)
		assert.Equal(t, "127.0.0.1", inst.Config.Devices[0].Config.Proxy.ConnectAddr)
	})

	t.Run("no ports succeeds on pre-7.0 server", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Image: "docker.io/nginx:alpine"}}
		p := &types.Project{Services: types.Services{"web": service}}
		_, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
	})
}

func TestServiceExtraDevices(t *testing.T) {
	t.Parallel()

	t.Run("raw devices", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"devices": map[string]any{
					"gpu0": map[string]any{"type": "gpu", "gputype": "physical"},
				},
			},
		}}

		devices, err := serviceExtraDevices(service)
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "gpu0", devices[0].Name)
		assert.Equal(t, "gpu", devices[0].Config.DeviceType)
		assert.Equal(t, "physical", devices[0].Config.Extensions["gputype"])

		// Round-trips to a raw Incus device passed through verbatim.
		name, cfg, derr := devices[0].ToIncusDevice()
		require.Nil(t, derr)
		assert.Equal(t, "gpu0", name)
		assert.Equal(t, map[string]string{"type": "gpu", "gputype": "physical"}, cfg)
	})

	// prefetchVolumes() skips a path only when devicePath() reports a device
	// covering it, and devicePath() reads Config.Disk.Path / Config.Tmpfs.Path --
	// never Extensions. Leaving them unset makes the device invisible to that
	// check, so an auto-volume is created for an already-covered path.
	t.Run("typed mount point is populated so the auto-volume check can see it", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"devices": map[string]any{
					"app-config": map[string]any{
						"type": "disk", "pool": "default",
						"source": "web-config", "path": "/config",
					},
				},
			},
		}}

		devices, err := serviceExtraDevices(service)
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "/config", devices[0].Config.Disk.Path,
			"Disk.Path must be set or devicePath() cannot see this mount")

		// And rendering is unchanged: Extensions are copied last, so they still
		// win with the identical value.
		_, cfg, derr := devices[0].ToIncusDevice()
		require.Nil(t, derr)
		assert.Equal(t, map[string]string{
			"type": "disk", "pool": "default",
			"source": "web-config", "path": "/config",
		}, cfg)
	})

	t.Run("tmpfs mount point is populated too", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "influxdb", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"devices": map[string]any{
					"scratch": map[string]any{"type": "tmpfs", "path": "/var/lib/influxdb2"},
				},
			},
		}}

		devices, err := serviceExtraDevices(service)
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "/var/lib/influxdb2", devices[0].Config.Tmpfs.Path)
	})

	t.Run("missing type errors", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"devices": map[string]any{"bad": map[string]any{"foo": "bar"}},
			},
		}}
		_, err := serviceExtraDevices(service)
		require.Error(t, err)
	})

	t.Run("device not a map errors", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{"devices": map[string]any{"bad": "nope"}},
		}}
		_, err := serviceExtraDevices(service)
		require.Error(t, err)
	})

	t.Run("no extension", func(t *testing.T) {
		t.Parallel()
		devices, err := serviceExtraDevices(types.ServiceConfig{Name: "web"})
		require.NoError(t, err)
		assert.Nil(t, devices)
	})

	t.Run("devices come in name order", func(t *testing.T) {
		t.Parallel()
		names := []string{"eth0", "eth1", "eth2", "eth3", "eth4", "eth5", "eth6", "eth7"}
		raw := map[string]any{}
		for _, name := range names {
			raw[name] = map[string]any{"type": "nic", "nictype": "bridged"}
		}

		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{"devices": raw},
		}}

		devices, err := serviceExtraDevices(service)
		require.NoError(t, err)

		got := make([]string, 0, len(devices))
		for _, device := range devices {
			got = append(got, device.Name)
		}

		assert.Equal(t, names, got)
	})
}

func TestServiceExtraProfiles(t *testing.T) {
	t.Parallel()

	t.Run("profiles list", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"profiles": []any{"lan", "gpu"},
			},
		}}

		profiles, err := serviceExtraProfiles(service)
		require.NoError(t, err)
		assert.Equal(t, []string{"lan", "gpu"}, profiles)
	})

	t.Run("non-string entry errors", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{
				"profiles": []any{"lan", 5},
			},
		}}
		_, err := serviceExtraProfiles(service)
		require.Error(t, err)
	})

	t.Run("no extension", func(t *testing.T) {
		t.Parallel()
		profiles, err := serviceExtraProfiles(types.ServiceConfig{Name: "web"})
		require.NoError(t, err)
		assert.Nil(t, profiles)
	})

	t.Run("empty list is nil", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", Extensions: types.Extensions{
			"x-incus-compose": map[string]any{"profiles": []any{}},
		}}
		profiles, err := serviceExtraProfiles(service)
		require.NoError(t, err)
		assert.Nil(t, profiles)
	})
}

func TestInstanceImage(t *testing.T) {
	t.Parallel()

	c := client.NewOfflineClient(t.Context(), "test")

	t.Run("pull", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Image: "docker.io/nginx:alpine"}})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		assert.Contains(t, img.IncusName(), "nginx")
		assert.Contains(t, img.Config.Services, "web")
	})

	t.Run("build defaults image name", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: "."}}})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		assert.Contains(t, img.IncusName(), "web")
	})

	t.Run("relative dockerfile resolves against the context", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{
			Name: "dfrel",
			WorkloadSpec: types.WorkloadSpec{
				Build: &types.BuildConfig{Context: "/ctx", Dockerfile: "Dockerfile"},
			},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, "/ctx/Dockerfile", img.Config.Build.Dockerfile)
	})

	t.Run("containerfile is used when the context has no dockerfile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch\n"), 0o600))
		res, err := instanceImage(c, types.ServiceConfig{
			Name:         "cfonly",
			WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: dir, Dockerfile: "Dockerfile"}},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, filepath.Join(dir, "Containerfile"), img.Config.Build.Dockerfile)
	})

	t.Run("dockerfile wins over a containerfile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
		res, err := instanceImage(c, types.ServiceConfig{
			Name:         "cfboth",
			WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: dir, Dockerfile: "Dockerfile"}},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, filepath.Join(dir, "Dockerfile"), img.Config.Build.Dockerfile)
	})

	t.Run("missing dockerfile and containerfile keeps the dockerfile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		res, err := instanceImage(c, types.ServiceConfig{
			Name:         "cfnone",
			WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: dir, Dockerfile: "Dockerfile"}},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, filepath.Join(dir, "Dockerfile"), img.Config.Build.Dockerfile)
	})

	t.Run("dangling dockerfile symlink does not fall back to a containerfile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch\n"), 0o600))
		require.NoError(t, os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "Dockerfile")))
		res, err := instanceImage(c, types.ServiceConfig{
			Name:         "cflink",
			WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: dir, Dockerfile: "Dockerfile"}},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, filepath.Join(dir, "Dockerfile"), img.Config.Build.Dockerfile)
	})

	t.Run("another dockerfile name does not fall back to a containerfile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch\n"), 0o600))
		res, err := instanceImage(c, types.ServiceConfig{
			Name:         "cfother",
			WorkloadSpec: types.WorkloadSpec{Build: &types.BuildConfig{Context: dir, Dockerfile: "Other.df"}},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, filepath.Join(dir, "Other.df"), img.Config.Build.Dockerfile)
	})

	t.Run("absolute dockerfile is left alone", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{
			Name: "dfabs",
			WorkloadSpec: types.WorkloadSpec{
				Build: &types.BuildConfig{Context: "/ctx", Dockerfile: "/elsewhere/Dockerfile"},
			},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, "/elsewhere/Dockerfile", img.Config.Build.Dockerfile)
	})

	t.Run("empty dockerfile stays empty", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{
			Name: "dfnone",
			WorkloadSpec: types.WorkloadSpec{
				Build: &types.BuildConfig{Context: "/ctx"},
			},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Empty(t, img.Config.Build.Dockerfile)
	})

	t.Run("build with multiple platforms errors but still builds image", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{
			Name: "web",
			WorkloadSpec: types.WorkloadSpec{
				Build: &types.BuildConfig{Context: ".", Platforms: []string{"linux/amd64", "linux/arm64"}},
			},
		})
		require.Error(t, err)
		assert.NotNil(t, res)
	})

	t.Run("custom builder x-incus-compose", func(t *testing.T) {
		t.Parallel()
		res, err := instanceImage(c, types.ServiceConfig{
			Name: "nixservice",
			ContainerSpec: types.ContainerSpec{
				Image: "ghcr.io/nix-containers/images/valkey:latest",
			},
			WorkloadSpec: types.WorkloadSpec{
				Build: &types.BuildConfig{
					Extensions: types.Extensions{
						"x-incus-compose": map[string]any{
							"builder": "nix2container",
							"args":    []string{"github:nix-containers/images#valkey"},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		img, ok := res.(*client.Image)
		require.True(t, ok)
		require.NotNil(t, img.Config.Build)
		assert.Equal(t, "nix2container", img.Config.Build.CustomBuilder)
		assert.Equal(t, []string{"github:nix-containers/images#valkey"}, img.Config.Build.CustomBuilderArgs)
		assert.Equal(t, ".", img.Config.Build.Context)
		assert.Equal(t, "ghcr.io/nix-containers/images/valkey:latest", img.Name())
	})
}

func TestInstanceNetworkDevicesNetworkMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mode string
		warn bool
	}{
		{mode: "none", warn: false},
		{mode: "host", warn: true},
		{mode: "service:db", warn: true},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			c := client.NewOfflineClient(t.Context(), "test",
				client.ClientLogger(slog.New(slog.NewTextHandler(&logs, nil))),
			)

			service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
				NetworkMode: tt.mode,
			}}

			devices, _, err := instanceNetworkDevices(c, &types.Project{}, service, "")
			require.NoError(t, err)
			assert.Empty(t, devices)

			if tt.warn {
				assert.Contains(t, logs.String(), "is not supported; the instance gets no network")
				assert.Contains(t, logs.String(), "network_mode="+tt.mode)
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

func TestInstanceNetworkDevices(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	t.Run("with static ip", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{"frontend": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {Ipv4Address: "10.0.0.5",
					Extensions: types.Extensions{"x-incus": map[string]any{"ipv4.gateway": "10.0.0.1"}},
				},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "eth0", devices[0].Name)
		assert.Equal(t, client.InstanceDeviceTypeNic, devices[0].Config.DeviceType)
		assert.Equal(t, "10.0.0.5", devices[0].Config.Extensions["ipv4.address"])
		require.Len(t, resources, 1)
		assert.Equal(t, client.KindNetwork, resources[0].Kind())
	})

	t.Run("no networks", func(t *testing.T) {
		t.Parallel()
		devices, resources, err := instanceNetworkDevices(c, &types.Project{}, types.ServiceConfig{Name: "web"}, "")
		require.NoError(t, err)
		assert.Empty(t, devices)
		assert.Empty(t, resources)
	})

	t.Run("mac address sets hwaddr", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{"frontend": {}, "backend": {}, "admin": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {MacAddress: "00:16:3e:00:00:01"},
				"backend":  {},
				"admin":    nil,
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 3)

		byNetwork := map[string]map[string]string{}
		for _, device := range devices {
			byNetwork[device.Config.Network.Name()] = device.Config.Extensions
		}

		assert.Equal(t, "00:16:3e:00:00:01", byNetwork["frontend"]["hwaddr"])
		assert.NotContains(t, byNetwork["backend"], "hwaddr")
		assert.NotContains(t, byNetwork["admin"], "hwaddr")
	})

	t.Run("x-incus hwaddr overrides mac address", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{"frontend": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					MacAddress: "00:16:3e:00:00:01",
					Extensions: types.Extensions{"x-incus": map[string]any{"hwaddr": "00:16:3e:00:00:02"}},
				},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "00:16:3e:00:00:02", devices[0].Config.Extensions["hwaddr"])
	})

	t.Run("service mac address goes to the primary network", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name     string
			networks map[string]*types.ServiceNetworkConfig
			want     map[string]string
		}{
			{
				name:     "single network",
				networks: map[string]*types.ServiceNetworkConfig{"frontend": nil},
				want:     map[string]string{"frontend": "00:16:3e:00:00:01"},
			},
			{
				name: "highest priority wins",
				networks: map[string]*types.ServiceNetworkConfig{
					"backend":  {},
					"frontend": {Priority: 10},
				},
				want: map[string]string{"frontend": "00:16:3e:00:00:01"},
			},
			{
				name: "equal priority goes by name",
				networks: map[string]*types.ServiceNetworkConfig{
					"frontend": nil,
					"backend":  nil,
				},
				want: map[string]string{"backend": "00:16:3e:00:00:01"},
			},
			{
				name: "same address on the primary network",
				networks: map[string]*types.ServiceNetworkConfig{
					"frontend": {MacAddress: "00:16:3e:00:00:01"},
				},
				want: map[string]string{"frontend": "00:16:3e:00:00:01"},
			},
			{
				name: "secondary network keeps its own address",
				networks: map[string]*types.ServiceNetworkConfig{
					"backend":  nil,
					"frontend": {MacAddress: "00:16:3e:00:00:02"},
				},
				want: map[string]string{
					"backend":  "00:16:3e:00:00:01",
					"frontend": "00:16:3e:00:00:02",
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				p := &types.Project{Networks: types.Networks{"frontend": {}, "backend": {}}}
				service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
					MacAddress: "00:16:3e:00:00:01",
					Networks:   tt.networks,
				}}

				devices, _, err := instanceNetworkDevices(c, p, service, "")
				require.NoError(t, err)
				require.Len(t, devices, len(tt.networks))

				got := map[string]string{}
				for _, device := range devices {
					hwaddr, ok := device.Config.Extensions["hwaddr"]
					if ok {
						got[device.Config.Network.Name()] = hwaddr
					}
				}

				assert.Equal(t, tt.want, got)
			})
		}
	})

	t.Run("service mac address conflicting with the primary network errors", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{"frontend": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			MacAddress: "00:16:3e:00:00:01",
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {MacAddress: "00:16:3e:00:00:02"},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `primary network "frontend"`)
		require.Len(t, devices, 1)
		assert.Equal(t, "00:16:3e:00:00:02", devices[0].Config.Extensions["hwaddr"])
	})

	t.Run("service mac address without a network is ignored", func(t *testing.T) {
		t.Parallel()

		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			MacAddress: "00:16:3e:00:00:01",
		}}

		devices, _, err := instanceNetworkDevices(c, &types.Project{}, service, "")
		require.NoError(t, err)
		assert.Empty(t, devices)
	})

	t.Run("nics are numbered by network priority then name", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{"alpha": {}, "bravo": {}, "charlie": {}, "delta": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"charlie": nil,
				"alpha":   {},
				"delta":   {Priority: 5},
				"bravo":   nil,
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)

		got := map[string]string{}
		for _, device := range devices {
			got[device.Name] = device.Config.Network.Name()
		}

		assert.Equal(t, map[string]string{
			"eth0": "delta",
			"eth1": "alpha",
			"eth2": "bravo",
			"eth3": "charlie",
		}, got)
	})

	t.Run("network address none or unset does not error", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{
			"frontend": {Extensions: types.Extensions{"x-incus": map[string]any{
				"ipv4.address": "10.0.1.1/24",
				"ipv6.address": "none",
			}}},
			"backend": {},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {},
				"backend":  {},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		assert.Len(t, devices, 2)
	})

	t.Run("static ip on a network with no address errors", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{
			"frontend": {},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {Ipv4Address: "10.0.0.5"},
			},
		}}

		_, _, err := instanceNetworkDevices(c, p, service, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "with no address")
	})

	t.Run("gateway false allows a static ip on an address-less network", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"frontend": {},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					Ipv4Address: "10.0.0.5",
					Extensions:  types.Extensions{"x-incus-compose": map[string]any{"gateway": false}},
				},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "10.0.0.5", devices[0].Config.Extensions["ipv4.address"])
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv4.gateway"])
	})

	t.Run("gateway false writes no gateway on a network with a known address", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"frontend": {Extensions: types.Extensions{"x-incus": map[string]any{"ipv4.address": "10.0.0.1/24"}}},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {Extensions: types.Extensions{"x-incus-compose": map[string]any{"gateway": false}}},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv4.gateway"])
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv6.gateway"])
	})

	t.Run("static ip on an external network takes the gateway and prefix from incus", func(t *testing.T) {
		t.Parallel()

		conn, err := c.GlobalConnection()
		require.NoError(t, err)

		// Any default-project network with an address does; a stock install
		// names it incusbr0, a cluster may not have one at all.
		networks, err := conn.GetNetworks(t.Context(), "default")
		require.NoError(t, err)

		name := ""
		for _, n := range networks {
			if n.Config["ipv4.address"] != "" && (name == "" || n.Name < name) {
				name = n.Name
			}
		}
		if name == "" {
			t.Skip("no network with an ipv4.address in the default project")
		}

		live, _, err := conn.GetNetwork(t.Context(), "default", name)
		require.NoError(t, err)
		gateway, subnet, err := net.ParseCIDR(live.Config["ipv4.address"])
		require.NoError(t, err)
		ones, _ := subnet.Mask.Size()

		p := &types.Project{Networks: types.Networks{
			"ext-gateway": {External: true, Name: name},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ext-gateway": {Ipv4Address: "10.0.0.5"},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, fmt.Sprintf("10.0.0.5/%d", ones), devices[0].Config.Extensions["ipv4.address"])
		assert.Equal(t, gateway.String(), devices[0].Config.Extensions["ipv4.gateway"])
	})

	t.Run("static ip on a missing external network skips the gateway check", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"ext-missing": {External: true, Name: "ic-test-no-such-network"},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ext-missing": {Ipv4Address: "10.0.0.5"},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)
	})

	t.Run("ovn network driver and parent", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus75Extension, "For ovn on a network you need at least incus 7.5 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"ovn-backend": {
				Driver: "ovn",
				Extensions: types.Extensions{
					"x-incus-compose": map[string]any{
						"parent": "incusbr0",
					},
				},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ovn-backend": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "ovn", netRes.Config.Type)
		assert.Equal(t, "incusbr0", netRes.Config.Extensions["network"])
	})

	t.Run("ovn network driver and uplink", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus75Extension, "For ovn on a network you need at least incus 7.5 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"ovn-uplink-net": {
				Driver: "ovn",
				Extensions: types.Extensions{
					"x-incus-compose": map[string]any{
						"uplink": "my-uplink",
					},
				},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ovn-uplink-net": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "ovn", netRes.Config.Type)
		assert.Equal(t, "my-uplink", netRes.Config.Extensions["network"])
	})

	t.Run("ovn network driver and top-level uplink", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus75Extension, "For ovn on a network you need at least incus 7.5 or 7.0.2 LTS")

		p := &types.Project{
			Networks: types.Networks{
				"ovn-top-uplink-net": {
					Driver: "ovn",
				},
			},
			Extensions: types.Extensions{
				"x-incus-compose": map[string]any{
					"network": map[string]any{
						"uplink": "top-uplink",
					},
				},
			},
		}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ovn-top-uplink-net": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "ovn", netRes.Config.Type)
		assert.Equal(t, "top-uplink", netRes.Config.Extensions["network"])
	})

	t.Run("ovn network driver falls back to bridge without 7.5 extension", func(t *testing.T) {
		t.Parallel()

		offlineClient := client.NewOfflineClient(t.Context(), "test")

		p := &types.Project{Networks: types.Networks{
			"ovn-backend": {
				Driver: "ovn",
				Extensions: types.Extensions{
					"x-incus-compose": map[string]any{
						"parent": "incusbr0",
					},
					"x-incus": map[string]any{
						"security.acls": "my-acl",
					},
				},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ovn-backend": {
					Extensions: types.Extensions{
						"x-incus": map[string]any{
							"security.acls": "nic-acl",
						},
					},
				},
			},
		}}

		devices, resources, err := instanceNetworkDevices(offlineClient, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "bridge", netRes.Config.Type)
		assert.Empty(t, netRes.Config.Extensions["network"])
		assert.Empty(t, netRes.Config.Extensions["security.acls"])
		assert.Empty(t, devices[0].Config.Extensions["security.acls"])
	})

	t.Run("auto network driver falls back to bridge without 7.5 extension", func(t *testing.T) {
		t.Parallel()

		offlineClient := client.NewOfflineClient(t.Context(), "test")

		p := &types.Project{Networks: types.Networks{
			"backend": {
				Driver: "auto",
				Extensions: types.Extensions{
					"x-incus-compose": map[string]any{
						"parent": "incusbr0",
					},
				},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"backend": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(offlineClient, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "bridge", netRes.Config.Type)
		assert.Empty(t, netRes.Config.Extensions["network"])
	})

	t.Run("bridge network driver ignores top-level uplink", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{
			Networks: types.Networks{
				"bridge-top-uplink-net": {
					Driver: "bridge",
				},
			},
			Extensions: types.Extensions{
				"x-incus-compose": map[string]any{
					"network": map[string]any{
						"uplink": "top-uplink",
					},
				},
			},
		}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"bridge-top-uplink-net": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "bridge", netRes.Config.Type)
		assert.NotContains(t, netRes.Config.Extensions, "network")
	})

	t.Run("bridge network driver ignores xic uplink", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{
			Networks: types.Networks{
				"bridge-xic-uplink-net": {
					Driver: "bridge",
					Extensions: types.Extensions{
						"x-incus-compose": map[string]any{
							"uplink": "my-uplink",
						},
					},
				},
			},
		}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"bridge-xic-uplink-net": {},
			},
		}}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "bridge", netRes.Config.Type)
		assert.NotContains(t, netRes.Config.Extensions, "network")
	})

	t.Run("gateway true still requires an address", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{
			"frontend": {},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					Ipv4Address: "10.0.0.5",
					Extensions:  types.Extensions{"x-incus-compose": map[string]any{"gateway": true}},
				},
			},
		}}

		_, _, err := instanceNetworkDevices(c, p, service, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "with no address")
	})

	t.Run("a non-internal x-incus-compose key does not force gateway=none", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"frontend": {Extensions: types.Extensions{"x-incus": map[string]any{
				"ipv4.address": "10.0.1.1/24",
			}}},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					Ipv4Address: "10.0.1.5",
					Extensions:  types.Extensions{"x-incus-compose": map[string]any{"network": "somebridge"}},
				},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "10.0.1.1", devices[0].Config.Extensions["ipv4.gateway"])
	})

	t.Run("internal true still forces gateway=none", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"frontend": {Extensions: types.Extensions{"x-incus": map[string]any{
				"ipv4.address": "10.0.1.1/24",
			}}},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					Ipv4Address: "10.0.1.5",
					Extensions:  types.Extensions{"x-incus-compose": map[string]any{"internal": true}},
				},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv4.gateway"])
	})

	t.Run("internal network gets gateway none without a static address", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{"isolated": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"isolated": {Extensions: types.Extensions{"x-incus-compose": map[string]any{"internal": true}}},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv4.gateway"])
		assert.Equal(t, "none", devices[0].Config.Extensions["ipv6.gateway"])
		assert.NotContains(t, devices[0].Config.Extensions, "ipv4.address")
	})

	t.Run("an ordinary address-less network still gets no gateway key", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{"frontend": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.NotContains(t, devices[0].Config.Extensions, "ipv4.gateway")
		assert.NotContains(t, devices[0].Config.Extensions, "ipv6.gateway")
	})

	t.Run("an external network is named by its compose name", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Networks: types.Networks{
			"ext-named": {External: true, Name: "incusbr0"},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ext-named": {},
			},
		}}

		_, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, resources, 1)
		assert.Equal(t, "incusbr0", resources[0].IncusName())
	})

	t.Run("a managed network is named by its compose name", func(t *testing.T) {
		t.Parallel()

		p := &types.Project{Name: "proj", Networks: types.Networks{
			"man-named": {Name: "custom-net"},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"man-named": {},
			},
		}}

		_, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, resources, 1)
		assert.Equal(t, "custom-net", resources[0].IncusName())
	})

	t.Run("a managed network without a name keeps its x-incus-compose.network", func(t *testing.T) {
		t.Parallel()

		// compose-go fills Name in with {project}_{key} when no `name:` is given.
		p := &types.Project{Name: "proj", Networks: types.Networks{
			"man-plain": {
				Name:       "proj_man-plain",
				Extensions: types.Extensions{"x-incus-compose": map[string]any{"network": "man-bridge"}},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"man-plain": {},
			},
		}}

		_, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, resources, 1)
		assert.Equal(t, "man-bridge", resources[0].IncusName())
	})

	t.Run("an external network without a name keeps its x-incus-compose.network", func(t *testing.T) {
		t.Parallel()

		// compose-go fills Name in with the key when no `name:` is given.
		p := &types.Project{Networks: types.Networks{
			"ext-plain": {
				External:   true,
				Name:       "ext-plain",
				Extensions: types.Extensions{"x-incus-compose": map[string]any{"network": "ext-bridge"}},
			},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"ext-plain": {},
			},
		}}

		_, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, resources, 1)
		assert.Equal(t, "ext-bridge", resources[0].IncusName())
	})

	t.Run("static ip on an address-less network is allowed with an explicit nic gateway", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		p := &types.Project{Networks: types.Networks{
			"frontend": {},
		}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Networks: map[string]*types.ServiceNetworkConfig{
				"frontend": {
					Ipv4Address: "10.0.0.5",
					Ipv6Address: "fd42::5",
					Extensions: types.Extensions{"x-incus": map[string]any{
						"ipv4.gateway": "10.0.0.1",
						"ipv6.gateway": "fd42::1",
					}},
				},
			},
		}}

		devices, _, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "10.0.0.5", devices[0].Config.Extensions["ipv4.address"])
		assert.Equal(t, "fd42::5", devices[0].Config.Extensions["ipv6.address"])
	})

	t.Run("ipam config calculates ipv4.address and gateway", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{
			Name: "proj",
			Networks: types.Networks{
				"lan": {
					Driver: "bridge",
					Ipam: types.IPAMConfig{
						Config: []*types.IPAMPool{
							{
								Subnet:  "192.168.178.0/25",
								Gateway: "192.168.178.1",
							},
						},
					},
				},
			},
		}
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Networks: map[string]*types.ServiceNetworkConfig{
					"lan": {
						Ipv4Address: "192.168.178.10",
					},
				},
			},
		}

		devices, resources, err := instanceNetworkDevices(c, p, service, "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		assert.Equal(t, "192.168.178.10/25", devices[0].Config.Extensions["ipv4.address"])
		assert.Equal(t, "192.168.178.1", devices[0].Config.Extensions["ipv4.gateway"])

		netRes, ok := resources[0].(*client.Network)
		require.True(t, ok)
		assert.Equal(t, "192.168.178.1/25", netRes.Config.Extensions["ipv4.address"])
		assert.Equal(t, "true", netRes.Config.Extensions["ipv4.nat"])
		assert.Equal(t, "bridge", netRes.Config.Type)
	})
}

func TestInstanceProxyDevices(t *testing.T) {
	t.Parallel()
	testlib.SkipLocal(t)

	gc, err := client.NewTestClient(t.Context())
	require.NoError(t, err)
	c, err := gc.EnsureProject("default")
	require.NoError(t, err)

	if !c.Global().HasExtension(shared.Incus72Extension) {
		t.Skip("Nat tests require at least incus 7.2 or 7.0.1 LTS")
	}

	t.Run("published port with nat no static IP", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{
					Published:  "8080",
					Target:     80,
					Protocol:   "tcp",
					Extensions: types.Extensions{"x-incus-compose": struct{ Nat bool }{Nat: true}},
				},
			},
		}}

		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 2)
		assert.Equal(t, "proxy-tcp-8080", devices[0].Name)
		proxy := devices[0].Config.Proxy
		assert.Equal(t, "0.0.0.0", proxy.ListenAddr)
		assert.Equal(t, uint32(8080), proxy.ListenPort)
		assert.Equal(t, "0.0.0.0", proxy.ConnectAddr)
		assert.Equal(t, uint32(80), proxy.ConnectPort)
		assert.True(t, proxy.Nat)

		assert.Equal(t, "proxy-tcp-8080-v6", devices[1].Name)
		proxy = devices[1].Config.Proxy
		assert.Equal(t, "::", proxy.ListenAddr)
		assert.Equal(t, uint32(8080), proxy.ListenPort)
		assert.Equal(t, "::", proxy.ConnectAddr)
		assert.Equal(t, uint32(80), proxy.ConnectPort)
		assert.True(t, proxy.Nat)
	})

	t.Run("published port with nat and static IP", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS")

		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{
					Published:  "8080",
					Target:     80,
					Protocol:   "tcp",
					Extensions: types.Extensions{"x-incus-compose": struct{ Nat bool }{Nat: true}},
				},
			},
		}}

		devices := []client.InstanceDevice{
			{
				Name: "eth0",
				Config: client.InstanceDeviceConfig{
					DeviceType: client.InstanceDeviceTypeNic,
					Extensions: map[string]string{
						"ipv4.address": "10.0.0.100/24",
					},
				},
			},
		}

		devices, err := instanceProxyDevices(c, devices, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 3)
		assert.Equal(t, "proxy-tcp-8080", devices[1].Name)
		proxy := devices[1].Config.Proxy
		assert.Equal(t, "0.0.0.0", proxy.ListenAddr)
		assert.Equal(t, uint32(8080), proxy.ListenPort)
		assert.Equal(t, "10.0.0.100", proxy.ConnectAddr)
		assert.Equal(t, uint32(80), proxy.ConnectPort)
		assert.True(t, proxy.Nat)

		assert.Equal(t, "proxy-tcp-8080-v6", devices[2].Name)
		assert.Equal(t, "::", devices[2].Config.Proxy.ConnectAddr)
	})

	natPort := func(hostIP string, published string, target uint32) types.ServicePortConfig {
		return types.ServicePortConfig{
			HostIP:     hostIP,
			Published:  published,
			Target:     target,
			Protocol:   "tcp",
			Extensions: types.Extensions{"x-incus-compose": struct{ Nat bool }{Nat: true}},
		}
	}

	nic := func(name string, extensions map[string]string) client.InstanceDevice {
		return client.InstanceDevice{
			Name: name,
			Config: client.InstanceDeviceConfig{
				DeviceType: client.InstanceDeviceTypeNic,
				Extensions: extensions,
			},
		}
	}

	proxiesWithRaw := func(t *testing.T, nics []client.InstanceDevice, raw []client.InstanceDevice, ports ...types.ServicePortConfig) []client.InstanceDevice {
		t.Helper()

		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{Ports: ports}}
		devices, err := instanceProxyDevices(c, nics, raw, service)
		require.NoError(t, err)

		return devices[len(nics):]
	}

	proxies := func(t *testing.T, nics []client.InstanceDevice, ports ...types.ServicePortConfig) []client.InstanceDevice {
		t.Helper()

		return proxiesWithRaw(t, nics, nil, ports...)
	}

	// Planned only: a resource creates nothing in Incus until it is ensured.
	networkNIC := func(t *testing.T, name string, netType string, extensions map[string]string) client.InstanceDevice {
		t.Helper()

		network, err := c.Resource(client.KindNetwork, "proxy-nic-"+netType, &client.NetworkConfig{Type: netType})
		require.NoError(t, err)

		device := nic(name, extensions)
		device.Config.Network = network

		return device
	}

	t.Run("nat with an IPv4 host IP listens on it alone", func(t *testing.T) {
		t.Parallel()
		devices := proxies(t, nil, natPort("0.0.0.0", "8080", 80))
		require.Len(t, devices, 1)
		assert.Equal(t, "0.0.0.0", devices[0].Config.Proxy.ListenAddr)
		assert.Equal(t, "0.0.0.0", devices[0].Config.Proxy.ConnectAddr)
	})

	t.Run("nat with an IPv6 host IP connects to the IPv6 wildcard", func(t *testing.T) {
		t.Parallel()
		devices := proxies(t, nil, natPort("::", "8080", 80))
		require.Len(t, devices, 1)
		assert.Equal(t, "proxy-tcp-8080", devices[0].Name)
		assert.Equal(t, "::", devices[0].Config.Proxy.ListenAddr)
		assert.Equal(t, "::", devices[0].Config.Proxy.ConnectAddr)
	})

	t.Run("nat with static addresses connects to each family's own", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "nat with a static ip needs at least incus 7.3 or 7.0.2 LTS")

		nics := []client.InstanceDevice{
			nic("eth0", map[string]string{"ipv4.address": "none", "ipv6.address": "none"}),
			nic("eth1", map[string]string{"ipv4.address": "10.0.0.100/24", "ipv6.address": "fd42::100/64"}),
		}

		devices := proxies(t, nics, natPort("", "8080", 80), natPort("fd42::1", "8081", 80))
		require.Len(t, devices, 3)
		assert.Equal(t, "10.0.0.100", devices[0].Config.Proxy.ConnectAddr)
		assert.Equal(t, "fd42::100", devices[1].Config.Proxy.ConnectAddr)
		assert.Equal(t, "fd42::1", devices[2].Config.Proxy.ListenAddr)
		assert.Equal(t, "fd42::100", devices[2].Config.Proxy.ConnectAddr)
	})

	t.Run("nat stays on IPv4 when every NIC has no IPv6 address", func(t *testing.T) {
		t.Parallel()
		nics := []client.InstanceDevice{
			nic("eth0", map[string]string{"ipv6.address": "none"}),
			nic("eth1", map[string]string{"ipv6.address": "none"}),
		}

		devices := proxies(t, nics, natPort("", "8080", 80))
		require.Len(t, devices, 1)
		assert.Equal(t, "0.0.0.0", devices[0].Config.Proxy.ListenAddr)
	})

	t.Run("a macvlan NIC does not carry IPv6 nat", func(t *testing.T) {
		t.Parallel()
		nics := []client.InstanceDevice{
			networkNIC(t, "eth0", "bridge", map[string]string{"ipv6.address": "none"}),
			networkNIC(t, "eth1", "macvlan", nil),
		}

		devices := proxies(t, nics, natPort("", "8080", 80))
		require.Len(t, devices, 1)
		assert.Equal(t, "0.0.0.0", devices[0].Config.Proxy.ListenAddr)
	})

	t.Run("a macvlan NIC's static IPv6 address is not connected to", func(t *testing.T) {
		t.Parallel()
		nics := []client.InstanceDevice{
			networkNIC(t, "eth0", "bridge", nil),
			networkNIC(t, "eth1", "macvlan", map[string]string{"ipv6.address": "fd42::100/64"}),
		}

		devices := proxies(t, nics, natPort("", "8080", 80))
		require.Len(t, devices, 2)
		assert.Equal(t, "::", devices[1].Config.Proxy.ConnectAddr)
	})

	t.Run("a raw NIC counts by its nictype", func(t *testing.T) {
		t.Parallel()
		for nictype, want := range map[string]int{"macvlan": 1, "bridged": 2} {
			nics := []client.InstanceDevice{
				networkNIC(t, "eth0", "bridge", map[string]string{"ipv6.address": "none"}),
			}
			raw := []client.InstanceDevice{nic("lan", map[string]string{"nictype": nictype})}

			devices := proxiesWithRaw(t, nics, raw, natPort("", "8080", 80))
			assert.Len(t, devices, want, nictype)
		}
	})

	t.Run("a raw NIC replaces the generated one of its name", func(t *testing.T) {
		t.Parallel()
		nics := []client.InstanceDevice{networkNIC(t, "eth0", "bridge", nil)}
		raw := []client.InstanceDevice{nic("eth0", map[string]string{"nictype": "bridged", "ipv6.address": "none"})}

		devices := proxiesWithRaw(t, nics, raw, natPort("", "8080", 80))
		require.Len(t, devices, 1)
		assert.Equal(t, "0.0.0.0", devices[0].Config.Proxy.ListenAddr)
	})

	for published, name := range map[string]string{
		"8080":      "proxy-tcp-8080",
		"":          "proxy-tcp-auto-80",
		"8000-8010": "proxy-tcp-auto-80",
	} {
		t.Run("a raw device replacing the IPv4 one leaves out its IPv6 pair, host port "+strconv.Quote(published), func(t *testing.T) {
			t.Parallel()
			raw := []client.InstanceDevice{{Name: name, Config: client.InstanceDeviceConfig{DeviceType: "none"}}}

			devices := proxiesWithRaw(t, nil, raw, natPort("", published, 80))
			require.Len(t, devices, 1)
			assert.Equal(t, name, devices[0].Name)
		})
	}

	t.Run("a routed NIC needs a static IPv6 address", func(t *testing.T) {
		t.Parallel()
		raw := []client.InstanceDevice{nic("eth0", map[string]string{"nictype": "routed"})}

		devices := proxiesWithRaw(t, nil, raw, natPort("", "8080", 80))
		assert.Len(t, devices, 1)
	})

	t.Run("a routed NIC with a static IPv6 address carries IPv6 nat", func(t *testing.T) {
		t.Parallel()
		testlib.SkipNoExtension(t, shared.Incus73Extension, "nat with a static ip needs at least incus 7.3 or 7.0.2 LTS")

		raw := []client.InstanceDevice{nic("eth0", map[string]string{"nictype": "routed", "ipv6.address": "fd42::100"})}

		devices := proxiesWithRaw(t, nil, raw, natPort("", "8080", 80))
		require.Len(t, devices, 2)
		assert.Equal(t, "fd42::100", devices[1].Config.Proxy.ConnectAddr)
	})

	t.Run("nat after a port without it keeps its own connect address", func(t *testing.T) {
		t.Parallel()
		devices := proxies(t, nil,
			types.ServicePortConfig{Published: "8079", Target: 79, Protocol: "tcp"},
			natPort("", "8080", 80),
		)
		require.Len(t, devices, 3)
		assert.Equal(t, "127.0.0.1", devices[0].Config.Proxy.ConnectAddr)
		assert.Equal(t, "0.0.0.0", devices[1].Config.Proxy.ConnectAddr)
		assert.Equal(t, "::", devices[2].Config.Proxy.ConnectAddr)
	})

	t.Run("published port without nat", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{Published: "8080", Target: 80, Protocol: "tcp"},
			},
		}}

		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "proxy-tcp-8080", devices[0].Name)
		proxy := devices[0].Config.Proxy
		assert.Equal(t, "0.0.0.0", proxy.ListenAddr)
		assert.Equal(t, uint32(8080), proxy.ListenPort)
		assert.Equal(t, "127.0.0.1", proxy.ConnectAddr)
		assert.Equal(t, uint32(80), proxy.ConnectPort)
		assert.False(t, proxy.Nat)
	})

	t.Run("bad published port", func(t *testing.T) {
		t.Parallel()
		for _, published := range []string{"not-a-port", "70000"} {
			service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
				Ports: []types.ServicePortConfig{
					{Published: published, Target: 80},
				},
			}}
			_, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
			require.Error(t, err, published)
		}
	})

	t.Run("no host port is claimed at create", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{Target: 80},
				{HostIP: "127.0.0.1", Target: 81, Protocol: "udp"},
				{Published: "0", Target: 82},
				{Published: "00", Target: 83},
			},
		}}

		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 4)
		assert.Equal(t, "proxy-tcp-auto-80", devices[0].Name)
		proxy := devices[0].Config.Proxy
		assert.Equal(t, "0.0.0.0", proxy.ListenAddr)
		assert.Equal(t, uint32(0), proxy.ListenPort)
		assert.Equal(t, client.EphemeralPortRange, proxy.ListenRange)
		assert.Equal(t, uint32(80), proxy.ConnectPort)

		assert.Equal(t, "proxy-udp-auto-81", devices[1].Name)
		assert.Equal(t, "127.0.0.1", devices[1].Config.Proxy.ListenAddr, "the host IP is kept")

		assert.Equal(t, "proxy-tcp-auto-82", devices[2].Name, "port 0 is claimed like no port")
		assert.Equal(t, client.EphemeralPortRange, devices[2].Config.Proxy.ListenRange)

		assert.Equal(t, "proxy-tcp-auto-83", devices[3].Name, "zero-padded 0 is claimed like no port")
		assert.Equal(t, client.EphemeralPortRange, devices[3].Config.Proxy.ListenRange)
	})

	t.Run("duplicate target ports get distinct device names", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{HostIP: "127.0.0.1", Target: 80},
				{HostIP: "192.168.1.5", Target: 80},
			},
		}}

		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 2)
		assert.Equal(t, "proxy-tcp-auto-80", devices[0].Name)
		assert.Equal(t, "proxy-tcp-auto-80-1", devices[1].Name)
	})

	t.Run("a host port range is claimed from", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{Published: "8000-8010", Target: 80},
			},
		}}

		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "proxy-tcp-auto-80", devices[0].Name)
		assert.Equal(t, uint32(0), devices[0].Config.Proxy.ListenPort)
		assert.Equal(t, [2]uint32{8000, 8010}, devices[0].Config.Proxy.ListenRange)
	})

	t.Run("bad host port range", func(t *testing.T) {
		t.Parallel()
		for _, published := range []string{"9000-8000", "8000-8000", "0-10", "8000-70000", "a-b"} {
			service := types.ServiceConfig{Name: "web", WorkloadSpec: types.WorkloadSpec{
				Ports: []types.ServicePortConfig{
					{Published: published, Target: 80},
				},
			}}
			_, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
			require.ErrorContains(t, err, published)
		}
	})

	t.Run("no ports", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web"}
		devices, err := instanceProxyDevices(c, []client.InstanceDevice{}, nil, service)
		require.NoError(t, err)
		assert.Empty(t, devices)
	})
}

func TestInstanceVolumeDevices(t *testing.T) {
	t.Parallel()

	c := client.NewOfflineClient(t.Context(), "test")

	t.Run("named volume", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Volumes: types.Volumes{"data": {}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "volume", Source: "data", Target: "/data"},
			},
		}}

		devices, files, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, files)
		require.Len(t, devices, 1)
		assert.Equal(t, client.InstanceDeviceTypeDisk, devices[0].Config.DeviceType)
		assert.Equal(t, "/data", devices[0].Config.Disk.Path)
		assert.Len(t, resources, 1)
	})

	t.Run("named volume with x-incus extensions", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Volumes: types.Volumes{"data": {
			Extensions: types.Extensions{"x-incus": map[string]any{"size": "5GiB"}},
		}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "volume", Source: "data", Target: "/data"},
			},
		}}

		devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)
		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
		assert.Equal(t, "5GiB", devices[0].Config.Disk.StorageVolumeConfig.Extensions["size"])
	})

	t.Run("named volume with security.shifted=false", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Volumes: types.Volumes{"data": {
			Extensions: types.Extensions{"x-incus": map[string]any{"security.shifted": "false"}},
		}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "volume", Source: "data", Target: "/data"},
			},
		}}

		devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)
		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
		assert.False(t, devices[0].Config.Disk.StorageVolumeConfig.Shifted)
		assert.Equal(t, "false", devices[0].Config.Disk.StorageVolumeConfig.Extensions["security.shifted"])
	})

	t.Run("named volume inline x-incus overrides named definition", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Volumes: types.Volumes{"data": {
			Extensions: types.Extensions{"x-incus": map[string]any{"security.shifted": "true"}},
		}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "volume", Source: "data", Target: "/data",
					Extensions: types.Extensions{"x-incus": map[string]any{"security.shifted": "false"}},
				},
			},
		}}

		devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)
		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
		assert.Equal(t, "false", devices[0].Config.Disk.StorageVolumeConfig.Extensions["security.shifted"])
		assert.False(t, devices[0].Config.Disk.StorageVolumeConfig.Shifted)
		assert.False(t, devices[0].Config.Disk.Shift)
	})

	t.Run("named volume with x-incus-compose pool", func(t *testing.T) {
		t.Parallel()
		p := &types.Project{Volumes: types.Volumes{"data": {
			Extensions: types.Extensions{"x-incus-compose": map[string]any{"pool": "fast"}},
		}}}
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "volume", Source: "data", Target: "/data"},
			},
		}}

		devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)
		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
		assert.Equal(t, "fast", devices[0].Config.Disk.StorageVolumeConfig.Pool)
	})

	// compose-go fills Name in, so these fill it in the way the loader would.
	t.Run("volume named by the compose file", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name         string
			source       string
			volume       types.VolumeConfig
			wantName     string
			wantExternal bool
		}{
			{
				name:     "a managed volume takes the name: the file gives it",
				source:   "managed",
				volume:   types.VolumeConfig{Name: "family-photos"},
				wantName: "vol-family-photos",
			},
			{
				name:     "a managed volume without one is named after its key",
				source:   "unnamed",
				volume:   types.VolumeConfig{Name: "test_unnamed"},
				wantName: "vol-unnamed",
			},
			{
				name:         "an external volume keeps the name: verbatim",
				source:       "photos",
				volume:       types.VolumeConfig{External: true, Name: "family-photos"},
				wantName:     "family-photos",
				wantExternal: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				p := &types.Project{Name: "test", Volumes: types.Volumes{tt.source: tt.volume}}
				service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
					Volumes: []types.ServiceVolumeConfig{
						{Type: "volume", Source: tt.source, Target: "/data"},
					},
				}}

				devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
				require.NoError(t, err)
				require.Len(t, devices, 1)
				require.Len(t, resources, 1)
				assert.Equal(t, tt.wantName, resources[0].IncusName())
				assert.Equal(t, tt.wantExternal, devices[0].Config.Disk.StorageVolumeConfig.External)
			})
		}
	})

	// Requires go1.27
	// compose-go sets Name, so these fill it in the way the loader would.
	// volumeTests := []struct {
	// 	name         string
	// 	source       string
	// 	volume       types.VolumeConfig
	// 	wantName     string
	// 	wantExternal bool
	// }{
	// 	{
	// 		name:         "external volume is named by its compose name",
	// 		source:       "photos",
	// 		volume:       types.VolumeConfig{External: true, Name: "photos"},
	// 		wantName:     "photos",
	// 		wantExternal: true,
	// 	},
	// 	{
	// 		name:         "external volume is named by its name field",
	// 		source:       "pics",
	// 		volume:       types.VolumeConfig{External: true, Name: "family-photos"},
	// 		wantName:     "family-photos",
	// 		wantExternal: true,
	// 	},
	// 	{
	// 		name:     "managed volume ignores the project-prefixed name",
	// 		source:   "managed",
	// 		volume:   types.VolumeConfig{Name: "test_managed"},
	// 		wantName: "vol-managed",
	// 	},
	// }

	// for _, tt := range volumeTests {
	// 	t.Run(tt.name, func(t *testing.T) {
	// 		t.Parallel()
	// 		p := &types.Project{Volumes: types.Volumes{tt.source: tt.volume}}
	// 		service := types.ServiceConfig{Name: "web", Volumes: []types.ServiceVolumeConfig{
	// 			{Type: "volume", Source: tt.source, Target: "/data"},
	// 		}}

	// 		devices, _, resources, err := instanceVolumeDevices(c, p, service, nil, "", "")
	// 		require.NoError(t, err)
	// 		require.Len(t, devices, 1)
	// 		require.Len(t, resources, 1)
	// 		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
	// 		assert.Equal(t, tt.wantName, resources[0].IncusName())
	// 		assert.Equal(t, tt.wantExternal, devices[0].Config.Disk.StorageVolumeConfig.External)
	// 	})
	// }

	t.Run("bind seed file", func(t *testing.T) {
		t.Parallel()
		file := filepath.Join(t.TempDir(), "seed.conf")
		require.NoError(t, os.WriteFile(file, []byte("hello"), 0o644))
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "bind", Source: file, Target: "/etc/app.conf",
					Extensions: types.Extensions{"x-incus-compose": map[string]any{"seed": true}},
				},
			},
		}}

		devices, files, resources, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, devices)
		assert.Empty(t, resources)

		var found client.InstanceFile
		for _, f := range files {
			if f.Target == "/etc/app.conf" {
				found = f
				break
			}
		}
		require.NotEmpty(t, found.Target)
		assert.Equal(t, file, found.File)
	})

	t.Run("bind seed directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "bind", Source: dir, Target: "/mnt",
					Extensions: types.Extensions{"x-incus-compose": map[string]any{"seed": true}},
				},
			},
		}}

		devices, files, resources, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, files)
		require.Len(t, devices, 1)
		assert.Equal(t, client.InstanceDeviceTypeDisk, devices[0].Config.DeviceType)
		require.NotNil(t, devices[0].Config.Disk.StorageVolumeConfig)
		assert.Equal(t, dir, devices[0].Config.Disk.StorageVolumeConfig.HostPath)
		require.Len(t, resources, 1)
	})

	t.Run("bind seed directory uses path relative to working dir", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		seedDir := filepath.Join(workDir, "data", "subdir")
		require.NoError(t, os.MkdirAll(seedDir, 0o755))

		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "bind", Source: seedDir, Target: "/mnt",
					Extensions: types.Extensions{"x-incus-compose": map[string]any{"seed": true}},
				},
			},
		}}

		proj := &types.Project{WorkingDir: workDir}
		devices, _, resources, err := instanceVolumeDevices(c, proj, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, resources, 1)

		// Device name uses the relative path
		assert.Equal(t, "vol-seed-data-subdir", devices[0].Name)

		// Volume config has the legacy name set for migration
		volConfig := devices[0].Config.Disk.StorageVolumeConfig
		require.NotNil(t, volConfig)
		assert.Equal(t, "bind-"+seedDir, volConfig.LegacyName)
		assert.Empty(t, volConfig.OverrideName)
	})

	t.Run("bind seed directory with x-incus-compose.name override", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		seedDir := filepath.Join(workDir, "data")
		require.NoError(t, os.MkdirAll(seedDir, 0o755))

		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "bind", Source: seedDir, Target: "/mnt",
					Extensions: types.Extensions{"x-incus-compose": map[string]any{"seed": true, "name": "my-custom-name"}},
				},
			},
		}}

		proj := &types.Project{WorkingDir: workDir}
		devices, _, _, err := instanceVolumeDevices(c, proj, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)

		// Device name uses the custom name
		assert.Equal(t, "vol-seed-my-custom-name", devices[0].Name)

		// Volume config has the override name set
		volConfig := devices[0].Config.Disk.StorageVolumeConfig
		require.NotNil(t, volConfig)
		assert.Equal(t, "my-custom-name", volConfig.OverrideName)
		assert.Equal(t, "bind-"+seedDir, volConfig.LegacyName)
	})

	t.Run("bind mount with security.shifted=false", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "bind", Source: dir, Target: "/mnt", Extensions: types.Extensions{"x-incus": map[string]any{"security.shifted": "false"}}},
			},
		}}

		devices, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, client.InstanceDeviceTypeDisk, devices[0].Config.DeviceType)
		assert.False(t, devices[0].Config.Disk.Shift)
	})

	t.Run("tmpfs", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "tmpfs", Target: "/cache"},
			},
		}}

		devices, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, client.InstanceDeviceTypeTmpfs, devices[0].Config.DeviceType)
		assert.Equal(t, "/cache", devices[0].Config.Tmpfs.Path)
	})

	t.Run("tmpfs short form", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Tmpfs: types.StringList{"/short-size:size=16m", "/short-plain"},
		}}

		devices, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 2)
		assert.Equal(t, client.InstanceDeviceTypeTmpfs, devices[0].Config.DeviceType)
		assert.Equal(t, "/short-size", devices[0].Config.Tmpfs.Path)
		assert.Equal(t, "16777216", devices[0].Config.Tmpfs.Size)
		assert.Equal(t, "/short-plain", devices[1].Config.Tmpfs.Path)
		assert.Empty(t, devices[1].Config.Tmpfs.Size)
	})

	t.Run("tmpfs short form unsupported option", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		c := client.NewOfflineClient(t.Context(), "test",
			client.ClientLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		)
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Tmpfs: types.StringList{"/foo:size=1g,ro"},
		}}

		devices, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "/foo", devices[0].Config.Tmpfs.Path)
		assert.Equal(t, "1073741824", devices[0].Config.Tmpfs.Size)
		assert.Contains(t, logs.String(), "Ignoring unsupported tmpfs option")
		assert.Contains(t, logs.String(), "option=ro")
	})

	t.Run("tmpfs short form invalid size", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Tmpfs: types.StringList{"/foo:size=abc"},
		}}

		_, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid tmpfs size "abc" for service "web"`)
	})

	t.Run("bind directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "bind", Source: dir, Target: "/mnt"},
			},
		}}

		devices, files, resources, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, files)
		require.Len(t, devices, 1)
		assert.Equal(t, client.InstanceDeviceTypeDisk, devices[0].Config.DeviceType)
		assert.Empty(t, resources)
	})

	t.Run("unknown type", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "weird", Source: "x", Target: "/y"},
			},
		}}
		_, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.Error(t, err)
	})

	t.Run("missing bind source", func(t *testing.T) {
		t.Parallel()
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "bind", Source: filepath.Join(t.TempDir(), "nope"), Target: "/m"},
			},
		}}
		_, _, _, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.Error(t, err)
	})

	t.Run("remote bind mount skips local stat", func(t *testing.T) {
		t.Parallel()
		src := filepath.Join(t.TempDir(), "remote-only")
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{
					Type: "bind", Source: src, Target: "/m",
					Extensions: types.Extensions{"x-incus-compose": map[string]any{"remote": true}},
				},
			},
		}}
		devices, files, resources, err := instanceVolumeDevices(c, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, files)
		assert.Empty(t, resources)
		require.Len(t, devices, 1)
		assert.Equal(t, src, devices[0].Config.Disk.Source)
		assert.Equal(t, "/m", devices[0].Config.Disk.Path)
	})

	t.Run("allow-remote-mounts client option skips local stat", func(t *testing.T) {
		t.Parallel()
		rc := client.NewOfflineClient(t.Context(), "test-remote", client.ClientAllowRemoteMounts(true))
		src := filepath.Join(t.TempDir(), "remote-only")
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: "bind", Source: src, Target: "/m"},
			},
		}}
		devices, files, resources, err := instanceVolumeDevices(rc, &types.Project{}, service, nil, "", "")
		require.NoError(t, err)
		assert.Empty(t, files)
		assert.Empty(t, resources)
		require.Len(t, devices, 1)
		assert.Equal(t, src, devices[0].Config.Disk.Source)
		assert.Equal(t, "/m", devices[0].Config.Disk.Path)
	})
}

// TestVolumePrefetchTarget pins that a declared volume starts from what the
// image ships at its target, unless the compose file says nocopy.
func TestVolumePrefetchTarget(t *testing.T) {
	t.Parallel()

	prefetchOf := func(t *testing.T, vol types.ServiceVolumeConfig, name string) string {
		t.Helper()

		// A client of its own: Resource() memoises by name, so a shared one
		// would hand the second case the first case's volume.
		c := client.NewOfflineClient(t.Context(), "prefetch-target-"+name)

		p := &types.Project{Volumes: types.Volumes{"conf": {}}}
		service := types.ServiceConfig{Name: name, ContainerSpec: types.ContainerSpec{Volumes: []types.ServiceVolumeConfig{vol}}}

		image, err := c.Resource(client.KindImage, "docker.io/nginx:alpine", &client.ImageConfig{})
		require.NoError(t, err)

		_, _, resources, err := instanceVolumeDevices(c, p, service, image, "", "")
		require.NoError(t, err)
		require.Len(t, resources, 1)

		vr, ok := resources[0].(*client.StorageVolume)
		require.True(t, ok)

		return vr.Config.Prefetch
	}

	assert.Equal(t, "/etc/nginx/conf.d", prefetchOf(t,
		types.ServiceVolumeConfig{Type: "volume", Source: "conf", Target: "/etc/nginx/conf.d"}, "web"))

	assert.Empty(t, prefetchOf(t,
		types.ServiceVolumeConfig{
			Type:   "volume",
			Source: "conf",
			Target: "/etc/nginx/conf.d",
			Volume: &types.ServiceVolumeVolume{NoCopy: true},
		}, "nocopy"), "nocopy means the volume starts empty")
}

// TestOneOffService pins the rewrite `run` does before the translation: docker
// forces scale to 1, clears the restart policy and drops the ports, and the
// entrypoint becomes the helper an exec attaches to.
func TestOneOffService(t *testing.T) {
	t.Parallel()

	replicas := 3
	limits := types.Resource{NanoCPUs: 1.5}

	service := types.ServiceConfig{
		Name:    "web",
		Restart: "always",
		WorkloadSpec: types.WorkloadSpec{
			Ports:       []types.ServicePortConfig{{Target: 80, Published: "8080"}},
			HealthCheck: &types.HealthCheckConfig{Test: types.HealthCheckTest{"CMD", "true"}},
		},
		ContainerSpec: types.ContainerSpec{
			Entrypoint: types.ShellCommand{"/docker-entrypoint.sh"},
			Command:    types.ShellCommand{"nginx"},
		},
		Deploy: &types.DeployConfig{Replicas: &replicas, Resources: types.Resources{Limits: &limits}},
	}

	got := oneOffService(service, &OneOff{Entrypoint: "/incus-compose-tools/abc/sleep-x86_64"})

	assert.Empty(t, got.Ports, "a proxy device would fight the running service for the listener")
	assert.Empty(t, got.Restart)
	assert.Nil(t, got.HealthCheck)
	assert.Equal(t, types.ShellCommand{"/incus-compose-tools/abc/sleep-x86_64"}, got.Entrypoint)
	assert.Empty(t, got.Command)

	require.NotNil(t, got.Deploy)
	assert.Nil(t, got.Deploy.Replicas, "a one-off is a single instance")
	assert.Equal(t, &limits, got.Deploy.Resources.Limits, "but it keeps the limits")
	assert.Nil(t, got.PreStart)
	assert.Nil(t, got.PostStart)

	assert.Equal(t, 3, replicas, "the declared service must not be touched")
	assert.NotNil(t, service.HealthCheck)
	assert.Len(t, service.Ports, 1)
}

// TestOneOffServiceKeepsPorts covers `run -P`, where the ports are the point.
func TestOneOffServiceKeepsPorts(t *testing.T) {
	t.Parallel()

	service := types.ServiceConfig{
		Name: "web",
		WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{{Target: 80, Published: "8080"}},
		},
	}

	got := oneOffService(service, &OneOff{Entrypoint: "/sleep", ServicePorts: true})
	assert.Len(t, got.Ports, 1)
}

// TestOneOffMarks pins what tells the rest of incus-compose, and ic-healthd,
// that this instance is nobody's declared service.
func TestOneOffMarks(t *testing.T) {
	t.Parallel()

	got := oneOffMarks(map[string]string{"user.mine": "kept"})

	assert.Equal(t, "kept", got["user.mine"])
	assert.Equal(t, "true", got[OneOffKey])
	assert.Equal(t, "false", got[shared.HealthEnabledKey],
		"a one-off is not something healthd restarts")

	assert.NotPanics(t, func() { oneOffMarks(nil) })
}

func TestServiceToInstancePreStart(t *testing.T) {
	t.Parallel()

	t.Run("default image and per_replica false", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		envVal := "bar"
		hookEnvVal := "override"
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
				Environment: types.MappingWithEquals{
					"FOO": &envVal,
				},
			},
			PreStart: []types.PreStartHook{
				{
					ContainerSpec: types.ContainerSpec{
						Command:    types.ShellCommand{"echo", "init"},
						WorkingDir: "/app",
						Environment: types.MappingWithEquals{
							"FOO": &hookEnvVal,
							"BAR": &envVal,
						},
					},
					PerReplica: false,
				},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}

		// Replica 1 has PreRun
		inst1, res1, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 2)
		require.NoError(t, err)
		require.Len(t, inst1.Config.PreRun, 1)

		runner := inst1.Config.PreRun[0]
		assert.Equal(t, "web-pre_start-0", runner.Name())
		assert.True(t, runner.Config.IgnoreStack)
		assert.True(t, runner.Ignored())
		assert.Equal(t, "docker.io/nginx:alpine", runner.Config.Image)
		assert.Equal(t, []string{"echo", "init"}, runner.Config.Command)
		assert.Equal(t, "/app", runner.Config.WorkingDir)
		assert.Equal(t, "override", runner.Config.Extensions["environment.FOO"])
		assert.Equal(t, "bar", runner.Config.Extensions["environment.BAR"])
		assert.Equal(t, "pre_start", runner.Config.Extensions["user.incus-compose.hook"])
		assert.Equal(t, "0", runner.Config.Extensions["user.incus-compose.hook.index"])

		// The hook's own hash, so a kept runner is replaced when it changes.
		assert.Regexp(t, `^v1:[0-9a-f]{64}$`, runner.Config.ConfigHash)
		assert.NotEqual(t, inst1.Config.ConfigHash, runner.Config.ConfigHash)

		// Runner is only in PreRun, not in returned resources
		assert.NotContains(t, res1, runner)

		// Replica 2 does not have PreRun when per_replica is false
		c2 := client.NewOfflineClient(t.Context(), "test")
		inst2, _, err := serviceToInstance(c2, p, "web", &ResourcesOptions{}, 2, 2)
		require.NoError(t, err)
		assert.Empty(t, inst2.Config.PreRun)
	})

	t.Run("custom image and per_replica true", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
			},
			PreStart: []types.PreStartHook{
				{
					ContainerSpec: types.ContainerSpec{
						Image:      "docker.io/busybox:latest",
						Command:    types.ShellCommand{"sh", "-c", "touch /init"},
						Privileged: true,
					},
					PerReplica: true,
				},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}

		inst1, res1, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 2)
		require.NoError(t, err)
		require.Len(t, inst1.Config.PreRun, 1)
		assert.Equal(t, "web-1-pre_start-0", inst1.Config.PreRun[0].Name())
		assert.Equal(t, "docker.io/busybox:latest", inst1.Config.PreRun[0].Config.Image)
		assert.Equal(t, "true", inst1.Config.PreRun[0].Config.Extensions["security.privileged"])

		// Custom image must be in resources
		hasCustomImage := false
		for _, r := range res1 {
			if r.Kind() == client.KindImage && r.Name() == "docker.io/busybox:latest" {
				hasCustomImage = true
				break
			}
		}
		assert.True(t, hasCustomImage, "custom hook image must be included in resources")

		// Replica 2 also gets PreRun when per_replica is true
		c2 := client.NewOfflineClient(t.Context(), "test")
		inst2, _, err := serviceToInstance(c2, p, "web", &ResourcesOptions{}, 2, 2)
		require.NoError(t, err)
		require.Len(t, inst2.Config.PreRun, 1)
		assert.Equal(t, "web-2-pre_start-0", inst2.Config.PreRun[0].Name())
	})

	t.Run("filters proxy and tmpfs devices from runner", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image:   "docker.io/nginx:alpine",
				Tmpfs:   types.StringList{"/tmp"},
				Volumes: []types.ServiceVolumeConfig{{Type: "bind", Source: t.TempDir(), Target: "/data"}},
			},
			WorkloadSpec: types.WorkloadSpec{
				Ports: []types.ServicePortConfig{{Target: 80, Published: "8080"}},
			},
			PreStart: []types.PreStartHook{
				{
					ContainerSpec: types.ContainerSpec{
						Command: types.ShellCommand{"echo", "prep"},
					},
				},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}

		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
		require.Len(t, inst.Config.PreRun, 1)
		runner := inst.Config.PreRun[0]
		hasTmpfs := false
		for _, dev := range runner.Config.Devices {
			assert.NotEqual(t, client.InstanceDeviceTypeProxy, dev.Config.DeviceType, "proxy devices must be filtered out")
			if dev.Config.DeviceType == client.InstanceDeviceTypeTmpfs {
				hasTmpfs = true
			}
		}
		assert.True(t, hasTmpfs, "tmpfs devices must be kept on runner")
	})

	t.Run("seeds volume files to pre_start runner only", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		hostDir := testlib.WriteTempFiles(t, map[string]string{
			"seed.conf": "data",
		})
		seedFile := filepath.Join(hostDir, "seed.conf")

		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
				Volumes: []types.ServiceVolumeConfig{
					{
						Type:   "bind",
						Source: seedFile,
						Target: "/data/seed.conf",
						Extensions: types.Extensions{
							"x-incus-compose": map[string]any{"seed": true},
						},
					},
					{
						Type:   "bind",
						Source: hostDir,
						Target: "/data",
					},
				},
			},
			PreStart: []types.PreStartHook{
				{
					ContainerSpec: types.ContainerSpec{
						Command: types.ShellCommand{"echo", "init"},
					},
				},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}

		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
		require.Len(t, inst.Config.PreRun, 1)

		runner := inst.Config.PreRun[0]
		require.Len(t, runner.Config.Files, 1, "runner should receive the volume seed file")
		assert.Equal(t, "/data/seed.conf", runner.Config.Files[0].Target)

		assert.Empty(t, inst.Config.Files, "main instance should not re-seed the volume file")
	})
}

func TestServiceToInstancePostStart(t *testing.T) {
	t.Parallel()
	c := client.NewOfflineClient(t.Context(), "test")
	envVal := "base"
	hookEnvVal := "override"
	extraVal := "extra"
	service := types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Image:      "docker.io/nginx:alpine",
			User:       "1000",
			WorkingDir: "/var/www",
			Environment: types.MappingWithEquals{
				"BASE":  &envVal,
				"CLASH": &envVal,
			},
		},
		PostStart: []types.ServiceHook{
			{
				Command:    types.ShellCommand{"touch", "/ready"},
				User:       "0",
				Privileged: true,
				WorkingDir: "/tmp",
				Environment: types.MappingWithEquals{
					"CLASH": &hookEnvVal,
					"EXTRA": &extraVal,
				},
			},
		},
	}
	p := &types.Project{Services: types.Services{"web": service}}

	inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
	require.NoError(t, err)
	require.Len(t, inst.Config.PostRun, 1)

	hook := inst.Config.PostRun[0]
	assert.Equal(t, []string{"touch", "/ready"}, hook.Command)
	assert.Equal(t, "0", hook.User)
	assert.True(t, hook.Privileged)
	assert.Equal(t, "/tmp", hook.WorkingDir)
	assert.Equal(t, "base", hook.Environment["BASE"])
	assert.Equal(t, "override", hook.Environment["CLASH"])
	assert.Equal(t, "extra", hook.Environment["EXTRA"])

	t.Run("passes the hook's own user through", func(t *testing.T) {
		t.Parallel()
		// A client of its own: the resource cache is keyed by kind and name,
		// so `web` would otherwise be the instance the outer test made.
		otherClient := client.NewOfflineClient(t.Context(), "test")
		otherService := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
				User:  "1000",
			},
			PostStart: []types.ServiceHook{
				{
					Command: types.ShellCommand{"whoami"},
					User:    "root:wheel",
				},
			},
		}
		otherProj := &types.Project{Services: types.Services{"web": otherService}}
		inst, _, err := serviceToInstance(otherClient, otherProj, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
		require.Len(t, inst.Config.PostRun, 1)
		assert.Equal(t, "root:wheel", inst.Config.PostRun[0].User)
	})
}

func TestServiceToInstance_DNSAliases(t *testing.T) {
	t.Parallel()

	newProject := func() (*client.Client, *types.Project) {
		c := client.NewOfflineClient(t.Context(), "test")
		service := types.ServiceConfig{
			Name: "web",
			ContainerSpec: types.ContainerSpec{
				Image: "docker.io/nginx:alpine",
				Networks: map[string]*types.ServiceNetworkConfig{
					"default": {
						Aliases: []string{"frontend", "web.mydomain.lan"},
					},
				},
			},
		}
		p := &types.Project{Services: types.Services{"web": service}}
		return c, p
	}

	t.Run("sets user.label.dns.aliases when DNS is enabled", func(t *testing.T) {
		t.Parallel()

		c, p := newProject()
		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{noDNS: false}, 1, 1)
		require.NoError(t, err)

		aliases := inst.Config.Extensions["user.label.dns.aliases"]
		assert.Equal(t, "frontend,web.mydomain.lan.", aliases)
	})

	t.Run("orders aliases by network priority then name", func(t *testing.T) {
		t.Parallel()

		c, p := newProject()
		service := p.Services["web"]
		service.Networks = map[string]*types.ServiceNetworkConfig{
			"charlie": {Aliases: []string{"c"}},
			"alpha":   {Aliases: []string{"a"}},
			"delta":   {Aliases: []string{"d"}, Priority: 5},
			"bravo":   {Aliases: []string{"b"}},
		}
		p.Services["web"] = service

		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)
		assert.Equal(t, "d,a,b,c", inst.Config.Extensions["user.label.dns.aliases"])
	})

	t.Run("omits user.label.dns.aliases when noDNS is true", func(t *testing.T) {
		t.Parallel()

		c, p := newProject()
		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{noDNS: true}, 1, 1)
		require.NoError(t, err)

		_, hasAliases := inst.Config.Extensions["user.label.dns.aliases"]
		assert.False(t, hasAliases, "user.label.dns.aliases must not be set when noDNS is true")
	})

	t.Run("only assigns aliases to replica 1 when scaled", func(t *testing.T) {
		t.Parallel()

		c, p := newProject()
		inst1, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 2)
		require.NoError(t, err)

		aliases1 := inst1.Config.Extensions["user.label.dns.aliases"]
		assert.Equal(t, "frontend,web.mydomain.lan.", aliases1)

		c2 := client.NewOfflineClient(t.Context(), "test")
		inst2, _, err := serviceToInstance(c2, p, "web", &ResourcesOptions{}, 2, 2)
		require.NoError(t, err)

		_, hasAliases2 := inst2.Config.Extensions["user.label.dns.aliases"]
		assert.False(t, hasAliases2, "replica 2 must not have user.label.dns.aliases")
	})
}

func TestServiceToInstanceConfigHash(t *testing.T) {
	t.Parallel()

	service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{Image: "docker.io/nginx:alpine"}}
	p := &types.Project{Services: types.Services{"web": service}}

	t.Run("service", func(t *testing.T) {
		t.Parallel()
		c := client.NewOfflineClient(t.Context(), "test")
		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)

		want, err := ServiceConfigHash(p, service)
		require.NoError(t, err)
		assert.Equal(t, want, inst.Config.ConfigHash)
	})

	t.Run("contents", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "app.conf")
		require.NoError(t, os.WriteFile(path, []byte("one"), 0o644))
		service := types.ServiceConfig{Name: "web", ContainerSpec: types.ContainerSpec{
			Image:   "docker.io/nginx:alpine",
			Configs: []types.ServiceConfigObjConfig{{Source: "app", Target: "/etc/app.conf"}},
		}}
		p := &types.Project{
			Services: types.Services{"web": service},
			Configs:  types.Configs{"app": {File: path}},
		}

		c := client.NewOfflineClient(t.Context(), "test")
		inst, _, err := serviceToInstance(c, p, "web", &ResourcesOptions{}, 1, 1)
		require.NoError(t, err)

		// config --hash prints what the instance build folded in.
		want, err := ServiceConfigHash(p, service)
		require.NoError(t, err)
		assert.Regexp(t, `^v2:[0-9a-f]{64}$`, want)
		assert.Equal(t, want, inst.Config.ConfigHash)
	})
}
