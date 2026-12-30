// Package project loads Docker Compose files and configures client resources.
//
// This package is not a passive loader. It actively drives resource creation
// by calling into the client package. The typical flow is:
//
//  1. CLI creates a client.Client
//  2. project.Load() parses the compose file
//  3. project.ToStack() configures resources on the client and builds a Stack
//  4. CLI runs the Stack to execute operations on Incus
package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adrg/xdg"
	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/errdefs"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/compose-spec/compose-go/v2/utils"
	"github.com/dominikbraun/graph"
	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/shared"
)

// ErrNoComposeFile says there was no compose file to load, so a caller that can
// work without one can tell that apart from a broken one.
var ErrNoComposeFile = errors.New("no compose.yaml found, either change to a directory with a `compose.yaml` or use `--file`")

// LoadOptions holds configuration for Load and LoadModel.
type LoadOptions struct {
	// Project name
	Name string

	// Compose configuration file paths
	Files []string

	// Working directory (if empty, uses current directory or path of first file)
	WorkingDir string

	// Alternative environment files
	EnvFiles []string

	// Profiles to enable
	Profiles []string

	// OsEnv includes OS environment variables in project env (default: false for portability)
	OsEnv bool

	// InstanceMarks is config stamped on every instance the project creates.
	InstanceMarks map[string]string

	// ProjectMarks is config stamped on the Incus project itself.
	ProjectMarks map[string]string

	// NetworkDriver is the network driver override (auto, ovn, bridge).
	NetworkDriver string

	// NetworkUplink is the OVN network uplink override.
	NetworkUplink string

	// Remote is the Incus remote name used to resolve {remote}_pre.yaml and
	// {remote}_post.yaml in the user config directory.
	Remote string

	// WarningFunc is called with schema-valid attributes the runtime does not
	// honor. Nil disables detection.
	WarningFunc func([]loader.UnsupportedAttribute)
}

// LoadOption is a functional option for LoadProject.
type LoadOption func(*LoadOptions)

// LoadName sets the project name.
func LoadName(name string) LoadOption {
	return func(o *LoadOptions) {
		o.Name = name
	}
}

// LoadFiles sets the compose configuration file paths.
func LoadFiles(files []string) LoadOption {
	return func(o *LoadOptions) {
		o.Files = files
	}
}

// LoadWorkingDir sets the working directory.
func LoadWorkingDir(dir string) LoadOption {
	return func(o *LoadOptions) {
		o.WorkingDir = dir
	}
}

// LoadEnvFiles sets alternative environment files.
func LoadEnvFiles(files []string) LoadOption {
	return func(o *LoadOptions) {
		o.EnvFiles = files
	}
}

// LoadProfiles sets the profiles to enable.
func LoadProfiles(profiles []string) LoadOption {
	return func(o *LoadOptions) {
		o.Profiles = profiles
	}
}

// LoadInstanceMarks stamps config on every instance the project creates.
func LoadInstanceMarks(marks map[string]string) LoadOption {
	return func(o *LoadOptions) {
		o.InstanceMarks = marks
	}
}

// LoadProjectMarks stamps config on the Incus project itself.
func LoadProjectMarks(marks map[string]string) LoadOption {
	return func(o *LoadOptions) {
		o.ProjectMarks = marks
	}
}

// LoadOsEnv includes OS environment variables in the project environment.
// Without this, only .env files and compose file env vars are used (more portable).
func LoadOsEnv() LoadOption {
	return func(o *LoadOptions) {
		o.OsEnv = true
	}
}

// LoadNetworkDriver sets the network driver override.
func LoadNetworkDriver(driver string) LoadOption {
	return func(o *LoadOptions) {
		o.NetworkDriver = driver
	}
}

// LoadNetworkUplink sets the OVN network uplink override.
func LoadNetworkUplink(uplink string) LoadOption {
	return func(o *LoadOptions) {
		o.NetworkUplink = uplink
	}
}

// LoadRemote sets the remote name used to resolve {remote}_pre.yaml and
// {remote}_post.yaml in the user config directory.
func LoadRemote(remote string) LoadOption {
	return func(o *LoadOptions) {
		o.Remote = remote
	}
}

// LoadWarningFunc sets the callback invoked with schema-valid attributes the
// runtime does not honor. Nil leaves detection disabled.
func LoadWarningFunc(fn func([]loader.UnsupportedAttribute)) LoadOption {
	return func(o *LoadOptions) {
		o.WarningFunc = fn
	}
}

// ConfigDir returns the incus-compose user configuration directory.
func ConfigDir() string {
	dir := os.Getenv("INCUS_COMPOSE_CONFIG_DIR")
	if dir != "" {
		return dir
	}

	dir = os.Getenv("XDG_CONFIG_HOME")
	if dir != "" {
		return filepath.Join(dir, "incus-compose")
	}

	return filepath.Join(xdg.ConfigHome, "incus-compose")
}

// RemoteConfigFiles returns the existing {remote}_pre.yaml and
// {remote}_post.yaml files in the user configuration directory.
func RemoteConfigFiles(remote string) []string {
	if remote == "" {
		return nil
	}

	dir := ConfigDir()
	var files []string

	for _, suffix := range []string{"_pre.yaml", "_post.yaml"} {
		candidate, err := filepath.Abs(filepath.Join(dir, remote+suffix))
		if err != nil {
			continue
		}

		_, err = os.Stat(candidate)
		if err == nil {
			files = append(files, candidate)
		}
	}

	return files
}

// NewLoadOptions creates LoadOptions with the given options applied.
func NewLoadOptions(opts ...LoadOption) LoadOptions {
	res := LoadOptions{
		Files:    []string{},
		Profiles: []string{},
	}

	for _, o := range opts {
		o(&res)
	}

	return res
}

// LoadModel loads the raw compose model without interpolation.
// Useful for extracting variable definitions before resolution.
func LoadModel(ctx context.Context, opts ...LoadOption) (map[string]any, error) {
	options := NewLoadOptions(opts...)

	cliOptions, err := buildProjectOptions(options, cli.WithInterpolation(false))
	if err != nil {
		return nil, err
	}

	model, err := cliOptions.LoadModel(ctx)
	if errors.Is(err, errdefs.ErrNotFound) {
		return nil, ErrNoComposeFile
	}

	return model, err
}

// Project wraps a Docker Compose project with Incus client integration.
type Project struct {
	*types.Project `yaml:",inline"`

	ClientConfig XICProject `json:"-" yaml:"-"`

	// NeedsBridge is set by Load when a published port asks for NAT, which
	// Incus refuses in a project that has the networks feature.
	NeedsBridge bool `json:"-" yaml:"-"`

	// InstanceMarks is stamped on every instance; see LoadInstanceMarks.
	InstanceMarks map[string]string `json:"-" yaml:"-"`

	// InstanceDefaults is applied before service config; services may override it.
	InstanceDefaults map[string]string `json:"-" yaml:"-"`
}

// XICNetwork is the x-incus-compose.network block.
type XICNetwork struct {
	Driver string `mapstructure:"driver"`
	Uplink string `mapstructure:"uplink"`
}

// XICProject is the typed view of the top-level x-incus-compose extension.
type XICProject struct {
	Backup  client.BackupConfig `mapstructure:"backup"`
	Healthd XICHealthd
	DNS     XICDNS
	Network XICNetwork
	XIncus  map[string]string

	// SleepImage is the image `run` takes its blocking helper from. Empty means the
	// one this build ships; `run --init` overrides both.
	SleepImage string

	// NoAutoVolumes is x-incus-compose.auto-volumes: false, which leaves the
	// paths an image declares as volumes to Incus.
	NoAutoVolumes bool

	// AllowLocalStorage is x-incus-compose.allow-local-storage: true, which
	// permits scaling services on a cluster even when the storage pool is not shared.
	AllowLocalStorage bool
}

// XICHealthd is the x-incus-compose.healthd block.
type XICHealthd struct {
	Incus    string
	Network  string
	External bool

	// Scope is HealthScopeProject or HealthScopeGlobal; empty means unset.
	Scope string

	// Workers and RestartWorkers size the daemon's pools; 0 means unset.
	Workers        int
	RestartWorkers int

	// XIncus is Incus instance config for the sidecar, e.g. limits.*.
	XIncus map[string]string
}

// XICDNS is the x-incus-compose.dns block.
type XICDNS struct {
	Disabled      bool     `mapstructure:"disabled"`
	Incus         string   `mapstructure:"incus"`
	Network       string   `mapstructure:"network"`
	IPv4Address   string   `mapstructure:"ipv4_address"`
	IPv6Address   string   `mapstructure:"ipv6_address"`
	NoMetrics     bool     `mapstructure:"no_metrics"`
	Scope         string   `mapstructure:"scope"`
	Zone          string   `mapstructure:"zone"`
	AllowTransfer []string `mapstructure:"allow_transfer"`
	Transfer      bool     `mapstructure:"transfer"`
	Forwarders    []string `mapstructure:"forwarders"`

	// XIncus is Incus instance config for the sidecar, e.g. limits.*.
	XIncus map[string]string
}

// DefaultDNSZoneSuffix is the default TLD suffix used when no zone is specified.
const DefaultDNSZoneSuffix = "incus"

// New creates a new Project.
func New() *Project {
	return &Project{ClientConfig: XICProject{
		Healthd: XICHealthd{XIncus: map[string]string{}},
		DNS:     XICDNS{XIncus: map[string]string{}},
		Network: XICNetwork{},
		XIncus:  map[string]string{},
	}}
}

// Load loads a compose project with full interpolation and validation.
func (p *Project) Load(ctx context.Context, opts ...LoadOption) (*Project, error) {
	options := NewLoadOptions(opts...)

	var extraOpts []cli.ProjectOptionsFn
	if options.WarningFunc != nil {
		extraOpts = append(extraOpts, cli.WithLoadOptions(
			unusedAttributesLoadOption(options.WarningFunc),
		))
	}

	cliOptions, err := buildProjectOptions(options, extraOpts...)
	if err != nil {
		return p, err
	}

	cp, err := cliOptions.LoadProject(ctx)
	if errors.Is(err, errdefs.ErrNotFound) {
		return p, ErrNoComposeFile
	}

	if err != nil {
		return p, err
	}

	p.Project = cp

	err = validateAffinity(p.Services, p.DisabledServices)
	if err != nil {
		return p, err
	}

	for _, svc := range p.Services {
		for _, port := range svc.Ports {
			if port.Extensions == nil {
				continue
			}

			var ext struct {
				Nat bool `mapstructure:"nat"`
			}
			ok, err := port.Extensions.Get("x-incus-compose", &ext)
			if err == nil && ok && ext.Nat {
				p.NeedsBridge = true
			}
		}
	}

	if p.Extensions != nil {
		var ext struct {
			Backup client.BackupConfig `mapstructure:"backup"`

			// A pointer: absent means on, which a bool cannot say.
			AutoVolumes *bool `mapstructure:"auto-volumes"`

			AllowLocalStorage bool `mapstructure:"allow-local-storage"`

			SleepImage string `mapstructure:"sleep-image"`

			Healthd struct {
				Incus          string         `mapstructure:"incus"`
				Network        string         `mapstructure:"network"`
				External       bool           `mapstructure:"external"`
				Scope          string         `mapstructure:"scope"`
				Workers        int            `mapstructure:"workers"`
				RestartWorkers int            `mapstructure:"restart-workers"`
				XIncus         map[string]any `mapstructure:"x-incus"`
			} `mapstructure:"healthd"`

			DNS struct {
				Disabled      bool           `mapstructure:"disabled"`
				Incus         string         `mapstructure:"incus"`
				Network       string         `mapstructure:"network"`
				IPv4Address   string         `mapstructure:"ipv4_address"`
				IPv6Address   string         `mapstructure:"ipv6_address"`
				NoMetrics     bool           `mapstructure:"no_metrics"`
				Scope         string         `mapstructure:"scope"`
				Zone          string         `mapstructure:"zone"`
				AllowTransfer []string       `mapstructure:"allow_transfer"`
				Transfer      bool           `mapstructure:"transfer"`
				Forwarders    []string       `mapstructure:"forwarders"`
				XIncus        map[string]any `mapstructure:"x-incus"`
			} `mapstructure:"dns"`

			Network struct {
				Driver string `mapstructure:"driver"`
				Uplink string `mapstructure:"uplink"`
			} `mapstructure:"network"`

			NetworkDriver string `mapstructure:"network-driver"`
		}
		ok, err := p.Extensions.Get("x-incus-compose", &ext)
		if err != nil {
			return nil, err
		}
		if ok {
			p.ClientConfig.Network.Driver = ext.Network.Driver
			if p.ClientConfig.Network.Driver == "" && ext.NetworkDriver != "" {
				p.ClientConfig.Network.Driver = ext.NetworkDriver
			}
			p.ClientConfig.Network.Uplink = ext.Network.Uplink

			p.ClientConfig.Healthd.Incus = ext.Healthd.Incus
			p.ClientConfig.Healthd.Network = ext.Healthd.Network
			p.ClientConfig.Healthd.External = ext.Healthd.External
			p.ClientConfig.Healthd.Scope = ext.Healthd.Scope
			p.ClientConfig.Healthd.Workers = ext.Healthd.Workers
			p.ClientConfig.Healthd.RestartWorkers = ext.Healthd.RestartWorkers
			p.ClientConfig.Backup = ext.Backup
			p.ClientConfig.NoAutoVolumes = ext.AutoVolumes != nil && !*ext.AutoVolumes
			p.ClientConfig.AllowLocalStorage = ext.AllowLocalStorage
			p.ClientConfig.SleepImage = ext.SleepImage

			p.ClientConfig.DNS.Disabled = ext.DNS.Disabled
			p.ClientConfig.DNS.Incus = ext.DNS.Incus
			p.ClientConfig.DNS.Network = ext.DNS.Network
			p.ClientConfig.DNS.IPv4Address = ext.DNS.IPv4Address
			p.ClientConfig.DNS.IPv6Address = ext.DNS.IPv6Address
			p.ClientConfig.DNS.NoMetrics = ext.DNS.NoMetrics
			p.ClientConfig.DNS.Scope = ext.DNS.Scope
			p.ClientConfig.DNS.Zone = ext.DNS.Zone

			p.ClientConfig.DNS.AllowTransfer = ext.DNS.AllowTransfer
			p.ClientConfig.DNS.Transfer = ext.DNS.Transfer
			p.ClientConfig.DNS.Forwarders = ext.DNS.Forwarders
			if len(p.ClientConfig.DNS.AllowTransfer) > 0 {
				p.ClientConfig.DNS.Transfer = true
			}
			if !p.ClientConfig.DNS.Disabled && p.ClientConfig.DNS.Zone == "" {
				p.ClientConfig.DNS.Zone = p.Name + "." + DefaultDNSZoneSuffix
			}

			for k, v := range ext.Healthd.XIncus {
				p.ClientConfig.Healthd.XIncus[k] = fmt.Sprint(v)
			}
			for k, v := range ext.DNS.XIncus {
				p.ClientConfig.DNS.XIncus[k] = fmt.Sprint(v)
			}
		}

		var raw map[string]any
		ok, err = p.Extensions.Get("x-incus", &raw)
		if ok || err == nil {
			if p.ClientConfig.XIncus == nil {
				p.ClientConfig.XIncus = map[string]string{}
			}

			for k, v := range raw {
				p.ClientConfig.XIncus[k] = fmt.Sprint(v)
			}
		}
	}

	// Last, so x-incus cannot drop them.
	p.InstanceMarks = options.InstanceMarks
	maps.Copy(p.ClientConfig.XIncus, options.ProjectMarks)

	if !p.ClientConfig.DNS.Disabled && p.ClientConfig.DNS.Zone == "" {
		p.ClientConfig.DNS.Zone = p.Name + "." + DefaultDNSZoneSuffix
	}

	if options.NetworkDriver != "" {
		p.ClientConfig.Network.Driver = options.NetworkDriver
	}
	if options.NetworkUplink != "" {
		p.ClientConfig.Network.Uplink = options.NetworkUplink
	}

	if p.ClientConfig.Network.Driver == "" {
		p.ClientConfig.Network.Driver = "auto"
	}

	switch p.ClientConfig.Network.Driver {
	case "auto", "ovn", "bridge":
	default:
		return nil, fmt.Errorf("invalid network driver %q: must be auto, ovn, or bridge", p.ClientConfig.Network.Driver)
	}

	if p.NeedsBridge {
		if p.ClientConfig.Network.Driver == "ovn" {
			return nil, fmt.Errorf("network driver %q cannot be used: a published port asks for NAT, which needs a bridge network", p.ClientConfig.Network.Driver)
		}

		p.ClientConfig.Network.Driver = "bridge"
	}

	return p, nil
}

// InstanceNames returns the Incus instance names for the named services, or all
// services when none are given.
func (p *Project) InstanceNames(ctx context.Context, c *client.Client, services ...string) []string {
	if len(services) == 0 {
		services = p.ServiceNames()
	}

	var existing []incusApi.InstanceFull
	if c != nil {
		conn, err := c.Connection()
		if err == nil {
			list, lErr := conn.GetInstances(ctx, c.IncusProject(), nil)
			if lErr == nil {
				existing = list
			}
		}
	}

	seen := make(map[string]struct{}, len(services))

	var names []string
	for _, svcName := range services {
		_, ok := seen[svcName]
		if ok {
			continue
		}
		seen[svcName] = struct{}{}

		service, err := p.GetService(svcName)
		if err != nil {
			continue
		}

		replicas := 1
		if service.Deploy != nil && service.Deploy.Replicas != nil {
			replicas = *service.Deploy.Replicas
		} else if service.Deploy != nil && service.Deploy.Mode == "global" && c != nil && c.Global().IsClustered() {
			members, err := c.Global().ClusterMembers()
			if err == nil {
				candidates, cErr := filterClusterMembers(members, service.Deploy.Placement.Constraints)
				if cErr == nil && len(candidates) > 0 {
					replicas = len(candidates)
				}
			}
		}

		desiredNames := make(map[string]struct{}, replicas)
		for i := 1; i <= replicas; i++ {
			name := instanceName(service, i, replicas)
			names = append(names, name)
			desiredNames[client.SanitizeIncusName(name, -1)] = struct{}{}
		}

		var extra []string
		for _, inst := range existing {
			if inst.Config[ServiceLabelKey] != service.Name || util.IsTrue(inst.Config[OneOffKey]) {
				continue
			}

			_, ok := desiredNames[inst.Name]
			if ok {
				continue
			}

			extra = append(extra, inst.Name)
		}

		slices.Sort(extra)
		names = append(names, extra...)
	}

	return names
}

// ResourcesOptions configures how services are converted to stack operations.
type ResourcesOptions struct {
	Scale    map[string]int // service name -> replica count override
	marks    map[string]string
	defaults map[string]string

	// noAutoVolumes carries x-incus-compose.auto-volumes: false to the instances.
	noAutoVolumes bool

	// uplink carries x-incus-compose.network.uplink to the network devices.
	uplink string

	// oneOff replaces one service's declared instances with a single one-off.
	oneOff *OneOff

	// noDNS carries x-incus-compose.dns.disabled to the instances.
	noDNS bool

	// target sets the cluster member target for the current replica.
	target string

	// noPlacement skips cluster placement and volume location scanning (e.g. down, pull).
	noPlacement bool

	// keepSurplus leaves existing replicas outside the desired count unmarked.
	keepSurplus bool

	// keepUnscaled does so for the services Scale does not name.
	keepUnscaled bool
}

// OneOff is the instance `run` builds from a service, in place of the ones the
// service declares.
type OneOff struct {
	// Service the one-off is made from.
	Service string

	// Name the instance takes, which carries a random suffix so runs of the
	// same service do not collide.
	Name string

	// Entrypoint blocks for as long as the instance lives. The command runs
	// through an exec into it, which is the only thing reporting its status.
	Entrypoint string

	// Volume holds Entrypoint, and is mounted read-only at Mount for it to exist.
	Volume *client.StorageVolume
	Mount  string

	// ServicePorts keeps the ports the service declares, as `run -P` does.
	ServicePorts bool
}

// ResourcesOneOff builds one service as a one-off instead of as it is declared.
func ResourcesOneOff(o OneOff) ResourcesOption {
	return func(opts *ResourcesOptions) {
		opts.oneOff = &o
	}
}

// ResourcesOption is a functional option for ToStack.
type ResourcesOption func(o *ResourcesOptions)

// ResourcesScale sets replica count overrides for services.
func ResourcesScale(scale map[string]int) ResourcesOption {
	return func(o *ResourcesOptions) {
		o.Scale = scale
	}
}

// ResourcesKeepSurplus leaves existing replicas outside the desired count unmarked.
func ResourcesKeepSurplus() ResourcesOption {
	return func(o *ResourcesOptions) {
		o.keepSurplus = true
	}
}

// ResourcesKeepUnscaled is ResourcesKeepSurplus for the services ResourcesScale does not name.
func ResourcesKeepUnscaled() ResourcesOption {
	return func(o *ResourcesOptions) {
		o.keepUnscaled = true
	}
}

// ResourcesNoPlacement skips cluster placement and volume location scanning.
func ResourcesNoPlacement() ResourcesOption {
	return func(o *ResourcesOptions) {
		o.noPlacement = true
	}
}

// ServiceOrder returns the services in dependency order.
func (p *Project) ServiceOrder(reverse bool) ([]string, error) {
	return ServiceGraph(p.Services, reverse)
}

// Resources converts the compose project services to client resources.
func (p *Project) Resources(ctx context.Context, c *client.Client, opts ...ResourcesOption) (map[string][]client.Resource, error) {
	options := &ResourcesOptions{}
	for _, o := range opts {
		o(options)
	}

	if !c.Global().HasExtension(shared.Incus75Extension) {
		switch p.ClientConfig.Network.Driver {
		case "ovn":
			c.LogWarn("For ovn network driver you need at least incus 7.5 or 7.0.2 LTS, forcing bridge")
			p.ClientConfig.Network.Driver = "bridge"
		case "auto":
			p.ClientConfig.Network.Driver = "bridge"
		}

		p.ClientConfig.Network.Uplink = ""
	}

	options.marks = p.InstanceMarks
	options.defaults = p.InstanceDefaults
	options.noAutoVolumes = p.ClientConfig.NoAutoVolumes
	options.uplink = p.ClientConfig.Network.Uplink
	options.noDNS = p.ClientConfig.DNS.Disabled

	var existing []incusApi.InstanceFull
	conn, err := c.Connection()
	if err == nil {
		list, lErr := conn.GetInstances(ctx, c.IncusProject(), nil)
		if lErr == nil {
			existing = list
		}
	}

	result := map[string][]client.Resource{}

	var errs error

	sp := &stackPlacement{}
	if !options.noPlacement {
		sp, err = p.resolveStackPlacement(ctx, c, existing)
		if err != nil {
			return nil, err
		}
	}

	var oneOffService string
	if options.oneOff != nil {
		oneOffService = options.oneOff.Service
	}

	// Determine the desired count and per-replica cluster targets:
	// CLI --scale > deploy.replicas / deploy.mode: global > 1.
	// A plain `up` reconciles to deploy.replicas in both directions, matching
	// `docker compose up`: a manual --scale applies only to that invocation,
	// and the next plain `up` restores replicas (scaling up or down).
	placements, warnings, err := resolveProjectPlacement(sp, p.Services, options.Scale, oneOffService, p.ClientConfig.AllowLocalStorage)
	if err != nil {
		return nil, err
	}

	for _, w := range warnings {
		c.LogWarn(w.message, w.args...)
	}

	// Configure instances
	for _, service := range p.Services {
		desired, targets := placements[service.Name].desired, placements[service.Name].targets

		desiredNames := make(map[string]struct{}, desired)
		for i := 1; i <= desired; i++ {
			replicaOpts := *options
			if i <= len(targets) {
				replicaOpts.target = targets[i-1]
			} else if c != nil && c.Global().IsClustered() {
				replicaOpts.target = c.Global().ServerName()
			}

			instance, instanceResources, err := serviceToInstance(c, p.Project, service.Name, &replicaOpts, i, desired)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}

			result[service.Name] = append(result[service.Name], instance)
			result[service.Name] = append(result[service.Name], instanceResources...)
			desiredNames[instance.IncusName()] = struct{}{}
		}

		// Discover existing surplus instances for this service (including across
		// non-contiguous gaps) and mark them for deletion (highest name first)
		// during Ensure. A one-off is not one of the service's instances, so it
		// reconciles nothing.
		if options.oneOff == nil || options.oneOff.Service != service.Name {
			var surplusNames []string
			for _, inst := range existing {
				if inst.Config[ServiceLabelKey] != service.Name || util.IsTrue(inst.Config[OneOffKey]) {
					continue
				}

				_, ok := desiredNames[inst.Name]
				if ok {
					continue
				}

				surplusNames = append(surplusNames, inst.Name)
			}

			slices.SortFunc(surplusNames, func(a, b string) int {
				return strings.Compare(b, a)
			})

			for _, name := range surplusNames {
				res, err := c.Resource(client.KindInstance, name, &client.InstanceConfig{
					ServiceName: service.Name,
				})
				if err != nil {
					errs = errors.Join(errs, err)
					continue
				}

				surplus, ok := res.(*client.Instance)
				if !ok {
					continue
				}

				_, scaled := options.Scale[service.Name]
				if !options.keepSurplus && (scaled || !options.keepUnscaled) {
					surplus.MarkDelete()
				}
				result[service.Name] = append(result[service.Name], surplus)
			}
		}
	}

	if errs != nil {
		return nil, errs
	}

	return result, nil
}

// ServiceGraph returns services in dependency order using topological sort.
// If reverse is true, returns reverse order (useful for shutdown).
func ServiceGraph(serviceConfigs types.Services, reverse bool) ([]string, error) {
	g := graph.New(graph.StringHash, graph.Directed(), graph.PreventCycles())

	// Add vertices
	for s := range maps.Values(serviceConfigs) {
		_ = g.AddVertex(s.Name)
	}

	// Add edges for dependencies that are in scope.
	for s := range maps.Values(serviceConfigs) {
		for dep := range s.DependsOn {
			if _, ok := serviceConfigs[dep]; !ok {
				continue
			}
			// Edge from dependency to dependent (dep must start before n)
			err := g.AddEdge(dep, s.Name)
			if err != nil && !errors.Is(err, graph.ErrEdgeAlreadyExists) {
				return nil, fmt.Errorf("adding dependency edge %s -> %s: %w", dep, s.Name, err)
			}
		}
	}

	order, err := graph.TopologicalSort(g)
	if err != nil {
		return nil, fmt.Errorf("topological sort: %w", err)
	}

	if reverse {
		slices.Reverse(order)
	}

	return order, nil
}

// buildProjectOptions creates cli.ProjectOptions from LoadOptions.
func buildProjectOptions(options LoadOptions, extraOpts ...cli.ProjectOptionsFn) (*cli.ProjectOptions, error) {
	projectOptions := []cli.ProjectOptionsFn{}

	if options.WorkingDir != "" {
		projectOptions = append(projectOptions, cli.WithWorkingDirectory(options.WorkingDir))
	}

	// Include OS env if requested (full docker-compose compatibility)
	if options.OsEnv {
		projectOptions = append(projectOptions, cli.WithOsEnv)
	}

	// Load .env files with OS env available for interpolation but not added to project.
	// cli.WithDefaultConfigPath resolves the working directory from the discovered
	// compose file when options.WorkingDir wasn't set, so the env file options are
	// deliberately re-applied afterwards to resolve relative paths against it.
	//nolint:gocritic // intentional re-application after working dir resolution, not a copy/paste duplicate
	projectOptions = append(projectOptions,
		cli.WithEnvFiles(options.EnvFiles...),
		withDotEnvAndOsEnv, // Custom handler: uses OS env for interpolation only
		cli.WithConfigFileEnv,
		cli.WithDefaultConfigPath,
		cli.WithEnvFiles(options.EnvFiles...),
		withDotEnvAndOsEnv,
	)

	if options.Remote != "" {
		projectOptions = append(projectOptions, withRemoteConfigFiles(options.Remote))
	}

	if options.Name != "" {
		projectOptions = append(projectOptions, cli.WithName(options.Name))
	}

	if len(options.Profiles) > 0 {
		projectOptions = append(projectOptions, cli.WithProfiles(options.Profiles))
	}

	// Add any extra options (e.g., WithoutEnvironmentResolution)
	projectOptions = append(projectOptions, extraOpts...)

	return cli.NewProjectOptions(
		options.Files,
		projectOptions...,
	)
}

// getOsEnv returns OS environment variables as a map.
func getOsEnv() map[string]string {
	return utils.GetAsEqualsMap(os.Environ())
}

// withDotEnvAndOsEnv loads .env files using OS env for interpolation only.
// OS env variables are NOT added to the project environment unless LoadOsEnv is used.
// This provides portability while allowing .env files to reference system variables.
func withDotEnvAndOsEnv(o *cli.ProjectOptions) error {
	// Get OS env for interpolation
	osEnv := getOsEnv()

	// Merge current project env with OS env for lookups
	lookupEnv := make(map[string]string, len(osEnv)+len(o.Environment))
	maps.Copy(lookupEnv, osEnv)
	maps.Copy(lookupEnv, o.Environment)

	// Parse .env files using combined env for interpolation
	envMap, err := dotenv.GetEnvFromFile(lookupEnv, o.EnvFiles)
	if err != nil {
		return err
	}

	// Only merge the .env results into project environment
	o.Environment.Merge(envMap)
	return nil
}

// withRemoteConfigFiles wraps the project's compose files with
// {remote}_pre.yaml and {remote}_post.yaml from ConfigDir when present.
func withRemoteConfigFiles(remote string) cli.ProjectOptionsFn {
	return func(o *cli.ProjectOptions) error {
		if len(o.ConfigPaths) == 0 {
			return nil
		}

		// compose-go derives GetWorkingDir (and the default project name) from
		// ConfigPaths[0] when WorkingDir is unset; pin it before prepending pre.
		if o.WorkingDir == "" {
			wd, err := o.GetWorkingDir()
			if err != nil {
				return err
			}

			o.WorkingDir = wd
		}

		dir := ConfigDir()

		preFile, err := filepath.Abs(filepath.Join(dir, remote+"_pre.yaml"))
		if err == nil {
			_, err = os.Stat(preFile)
			if err == nil {
				o.ConfigPaths = slices.Insert(o.ConfigPaths, 0, preFile)
			}
		}

		postFile, err := filepath.Abs(filepath.Join(dir, remote+"_post.yaml"))
		if err == nil {
			_, err = os.Stat(postFile)
			if err == nil {
				o.ConfigPaths = append(o.ConfigPaths, postFile)
			}
		}

		return nil
	}
}
