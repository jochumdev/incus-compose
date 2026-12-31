package project

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/shared"
)

// labelIncusComposePrefix is the instance config prefix for incus-compose labels.
const labelIncusComposePrefix = "user.label.incus-compose."

// healthdRestartPolicies are the restart values ic-healthd acts on, so a
// service carrying one wants watching without a healthcheck of its own.
var healthdRestartPolicies = []string{"always", "on-failure", "unless-stopped"}

func buildPlatform(service types.ServiceConfig) (string, error) {
	if service.Build == nil {
		return "", nil
	}
	if len(service.Build.Platforms) > 1 {
		return "", fmt.Errorf("build.platforms with multiple platforms is not supported")
	}
	if len(service.Build.Platforms) == 1 {
		return service.Build.Platforms[0], nil
	}
	return service.Platform, nil
}

// serviceToInstance translates a compose service to an Incus instance.
// Environment vars become instance config, labels become user metadata.
// Volumes default to bind mounts for paths starting with / or ., otherwise named volumes.
func serviceToInstance(c *client.Client, p *types.Project, serviceName string, options *ResourcesOptions, index, scale int) (*client.Instance, []client.Resource, error) {
	service, ok := p.Services[serviceName]
	if !ok {
		return nil, nil, fmt.Errorf("service %q not found", serviceName)
	}

	var errs error
	resources := []client.Resource{}

	oneOff := options.oneOff
	if oneOff != nil && oneOff.Service != serviceName {
		oneOff = nil
	}

	marks := options.marks
	defaults := options.defaults
	if oneOff != nil {
		service = oneOffService(service, oneOff)
		marks = oneOffMarks(marks)
	}

	config, err := instanceConfig(c, service, p.Name, defaults, marks)
	if err != nil {
		errs = errors.Join(errs, err)
	}

	image, err := instanceImage(c, service)
	if err != nil {
		errs = errors.Join(errs, err)
	}
	if image == nil {
		return nil, nil, errs
	}
	resources = append(resources, image)

	instanceName := instanceName(service, index, scale)
	if oneOff != nil {
		instanceName = oneOff.Name
	}

	devices, networks, err := instanceNetworkDevices(c, p, service, instanceName, options)
	if err != nil {
		errs = errors.Join(errs, err)
	}
	resources = append(resources, networks...)

	if options != nil && options.noDNS {
		delete(config, "user.label.dns.aliases")
	} else if scale == 1 || index == 1 {
		_, hasAliases := config["user.label.dns.aliases"]
		if !hasAliases {
			var dnsAliases []string
			for _, name := range service.NetworksByPriority() {
				sNet := service.Networks[name]
				if sNet == nil {
					continue
				}

				for _, alias := range sNet.Aliases {
					alias = strings.TrimSpace(alias)
					if alias == "" {
						continue
					}

					// ic-dns treats names with dots as relative to the zone unless terminated with a dot.
					if strings.Contains(alias, ".") && !strings.HasSuffix(alias, ".") {
						alias += "."
					}

					if !slices.Contains(dnsAliases, alias) {
						dnsAliases = append(dnsAliases, alias)
					}
				}
			}

			if len(dnsAliases) > 0 {
				config["user.label.dns.aliases"] = strings.Join(dnsAliases, ",")
			}
		}
	}

	// Read ahead of the proxy devices, which depend on the NICs among them, and
	// appended last so they override the generated ones.
	extraDevices, err := serviceExtraDevices(service)
	if err != nil {
		errs = errors.Join(errs, err)
	}

	devices, err = instanceProxyDevices(c, devices, extraDevices, service)
	if err != nil {
		errs = errors.Join(errs, err)
	}

	// User override - https://github.com/compose-spec/compose-spec/blob/main/05-services.md#user
	// A name resolves against the image, which is not pulled yet here.
	var target string
	if options != nil {
		target = options.target
	}
	volumes, files, volumeResources, err := instanceVolumeDevices(c, p, service, image, service.User, target)
	if err != nil {
		errs = errors.Join(errs, err)
	}
	devices = append(devices, volumes...)
	resources = append(resources, volumeResources...)

	devices = append(devices, extraDevices...)

	if oneOff != nil {
		devices = append(devices, oneOffDevice(oneOff))
	}

	profiles, err := serviceExtraProfiles(service)
	if err != nil {
		errs = errors.Join(errs, err)
	}

	secrets, err := instanceSecrets(p, service)
	if err != nil {
		errs = errors.Join(errs, err)
	}
	files = append(files, secrets...)

	configs, err := instanceConfigs(p, service)
	if err != nil {
		errs = errors.Join(errs, err)
	}
	files = append(files, configs...)

	err = checkEntrypoint(service)
	if err != nil {
		errs = errors.Join(errs, err)
	}

	instanceResources := slices.Clone(resources)

	var (
		instanceFiles []client.InstanceFile
		preRun        []*client.Instance
		seededVolumes = make(map[string]bool)
	)

	hasPreStart := len(service.PreStart) > 0

	for i, hook := range service.PreStart {
		if !hook.PerReplica && index > 1 {
			continue
		}

		runnerName := fmt.Sprintf("%s-pre_start-%d", service.Name, i)
		if hook.PerReplica {
			runnerName = fmt.Sprintf("%s-pre_start-%d", instanceName, i)
		}

		hookImageName := hook.Image
		var hookImage client.Resource
		if hookImageName != "" && hookImageName != service.Image {
			img, err := c.Resource(client.KindImage, hookImageName, &client.ImageConfig{
				Platform: service.Platform,
			})
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			hookImg, ok := img.(*client.Image)
			if ok {
				err = hookImg.AddService(service.Name, service.Platform)
				if err != nil {
					errs = errors.Join(errs, err)
				}
			}
			hookImage = img
			resources = append(resources, img)
		} else {
			hookImage = image
			hookImageName = image.Name()
		}

		runnerDevices := filterRunnerDevices(devices)

		var runnerFiles []client.InstanceFile
		for _, f := range files {
			if isVolumeFile(runnerDevices, f.Target) {
				volTarget := volumeDevicePath(runnerDevices, f.Target)
				if !seededVolumes[volTarget] {
					runnerFiles = append(runnerFiles, f)
					seededVolumes[volTarget] = true
				}
			} else {
				runnerFiles = append(runnerFiles, f)
			}
		}

		runnerExtensions := maps.Clone(config)
		if runnerExtensions == nil {
			runnerExtensions = map[string]string{}
		}
		for key, val := range hook.Environment {
			if val != nil {
				runnerExtensions["environment."+key] = *val
			}
		}
		if hook.Privileged {
			runnerExtensions["security.privileged"] = "true"
		}
		runnerExtensions[OneOffKey] = "true"
		runnerExtensions[shared.HealthEnabledKey] = "false"
		runnerExtensions["user.incus-compose.hook"] = "pre_start"
		runnerExtensions["user.incus-compose.hook.index"] = strconv.Itoa(i)

		hookUser := hook.User
		if hookUser == "" {
			hookUser = service.User
		}

		hookWorkingDir := hook.WorkingDir
		if hookWorkingDir == "" {
			hookWorkingDir = service.WorkingDir
		}

		runnerCommand := append(slices.Clone(hook.Entrypoint), hook.Command...)

		hookHash, err := preStartConfigHash(hook, p.WorkingDir)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		runnerCfg := &client.InstanceConfig{
			ServiceName:   service.Name,
			ConfigHash:    hookHash,
			NoAutoVolumes: options.noAutoVolumes,
			Image:         hookImageName,
			Resources:     []client.Resource{hookImage},
			Extensions:    runnerExtensions,
			Devices:       runnerDevices,
			Profiles:      profiles,
			Files:         runnerFiles,
			Command:       runnerCommand,
			User:          hookUser,
			WorkingDir:    hookWorkingDir,
			Target:        target,
			IgnoreStack:   true,
		}

		rInst, err := c.Resource(client.KindInstance, runnerName, runnerCfg)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		runnerInstance, ok := rInst.(*client.Instance)
		if !ok {
			errs = errors.Join(errs, client.ErrUnknown.WithKindName(client.KindInstance, runnerName))
			continue
		}

		preRun = append(preRun, runnerInstance)
	}

	var postRun []client.PostRunHook
	if len(service.PostStart) > 0 {
		postRun = make([]client.PostRunHook, 0, len(service.PostStart))
		for _, hook := range service.PostStart {
			env := make(map[string]string, len(service.Environment)+len(hook.Environment))
			for k, v := range service.Environment {
				if v != nil {
					env[k] = *v
				}
			}
			for k, v := range hook.Environment {
				if v != nil {
					env[k] = *v
				}
			}

			user := hook.User
			if user == "" {
				user = service.User
			}

			workingDir := hook.WorkingDir
			if workingDir == "" {
				workingDir = service.WorkingDir
			}

			postRun = append(postRun, client.PostRunHook{
				Command:     hook.Command,
				User:        user,
				Privileged:  hook.Privileged || service.Privileged,
				WorkingDir:  workingDir,
				Environment: env,
			})
		}
	}

	if errs != nil {
		return nil, nil, errs
	}

	if hasPreStart {
		for _, f := range files {
			if !isVolumeFile(devices, f.Target) {
				instanceFiles = append(instanceFiles, f)
			}
		}
	} else {
		instanceFiles = files
	}

	var configHash string
	if oneOff == nil {
		configHash, err = serviceHash(service, slices.Concat(secrets, configs), p.WorkingDir)
		if err != nil {
			return nil, nil, err
		}
	}

	instCfg := &client.InstanceConfig{
		ServiceName:   service.Name,
		ConfigHash:    configHash,
		NoAutoVolumes: options.noAutoVolumes,
		Image:         image.Name(),
		Resources:     instanceResources,
		Extensions:    config,
		Devices:       devices,
		Profiles:      profiles,
		Files:         instanceFiles,
		Dependencies:  instanceDependencyWaits(c, p, service, options),
		Entrypoint:    service.Entrypoint,
		Command:       service.Command,
		GroupAdd:      service.GroupAdd,
		User:          service.User,
		WorkingDir:    service.WorkingDir,
		Target:        target,
		PreRun:        preRun,
		PostRun:       postRun,
	}

	ir, err := c.Resource(client.KindInstance, instanceName, instCfg)
	if err != nil {
		return nil, nil, err
	}

	instance, ok := ir.(*client.Instance)
	if !ok {
		return nil, nil, client.ErrUnknown.WithKindName(client.KindInstance, instanceName)
	}

	return instance, resources, nil
}

func filterRunnerDevices(devices []client.InstanceDevice) []client.InstanceDevice {
	out := make([]client.InstanceDevice, 0, len(devices))
	for _, dev := range devices {
		if dev.Config.DeviceType == client.InstanceDeviceTypeProxy {
			continue
		}
		out = append(out, dev)
	}
	return out
}

func isVolumeFile(devices []client.InstanceDevice, target string) bool {
	for _, dev := range devices {
		if dev.Config.DeviceType == client.InstanceDeviceTypeDisk && client.CoversPath(dev.Config.Disk.Path, target) {
			return true
		}
	}
	return false
}

func volumeDevicePath(devices []client.InstanceDevice, target string) string {
	for _, dev := range devices {
		if dev.Config.DeviceType == client.InstanceDeviceTypeDisk && client.CoversPath(dev.Config.Disk.Path, target) {
			return dev.Config.Disk.Path
		}
	}
	return ""
}

// OneOffKey marks the instances `run` created, which `up` leaves alone and
// `down` takes with it.
const OneOffKey = "user.incus-compose.oneoff"

// ServiceLabelKey holds the service an instance was made from.
const ServiceLabelKey = labelIncusComposePrefix + "service"

// oneOffService rewrites a service into the one-off `docker compose run`
// creates: one instance, no ports of its own, nothing restarting it, and the
// blocking helper in place of the command, which an exec runs instead.
func oneOffService(service types.ServiceConfig, oneOff *OneOff) types.ServiceConfig {
	// A proxy device would fight the running service for the same listener.
	if !oneOff.ServicePorts {
		service.Ports = nil
	}

	service.Restart = ""
	service.HealthCheck = nil
	service.PreStart = nil
	service.PostStart = nil

	// Deploy also carries the resource limits, which a one-off keeps.
	if service.Deploy != nil {
		deploy := *service.Deploy
		deploy.Replicas = nil
		deploy.RestartPolicy = nil
		service.Deploy = &deploy
	}

	service.Entrypoint = types.ShellCommand{oneOff.Entrypoint}
	service.Command = nil

	return service
}

// oneOffDevice mounts the tools volume, read-only because a one-off has no
// business writing to what every other one-off in the project runs from.
func oneOffDevice(oneOff *OneOff) client.InstanceDevice {
	return client.InstanceDevice{
		Name: oneOff.Volume.Name(),
		Config: client.InstanceDeviceConfig{
			DeviceType: client.InstanceDeviceTypeDisk,
			Disk: client.InstanceDeviceDiskConfig{
				StorageVolumeConfig: &client.StorageVolumeConfig{Pool: oneOff.Volume.Config.Pool},
				Source:              oneOff.Volume.IncusName(),
				Path:                oneOff.Mount,
				ReadOnly:            true,
			},
		},
	}
}

// oneOffMarks adds what tells the rest of incus-compose, and ic-healthd, that
// this instance is nobody's declared service.
func oneOffMarks(marks map[string]string) map[string]string {
	out := maps.Clone(marks)
	if out == nil {
		out = map[string]string{}
	}

	out[OneOffKey] = "true"
	out[shared.HealthEnabledKey] = "false"

	return out
}

// instanceConfig builds the Incus instance config map from a compose service.
// Environment vars become environment.* keys, labels become user.* keys, and
// restart/resource/healthcheck settings and raw x-incus options are merged in.
func instanceConfig(c *client.Client, service types.ServiceConfig, projectName string, defaults, marks map[string]string) (map[string]string, error) {
	config := make(map[string]string, len(service.Environment)+len(service.Labels))
	maps.Copy(config, defaults)

	// Environment variables
	for key, val := range service.Environment {
		if val != nil {
			config["environment."+key] = *val
		}
	}

	// Labels as user config
	for key, val := range service.Labels {
		config["user.label."+key] = val
	}

	config[ServiceLabelKey] = service.Name
	config[labelIncusComposePrefix+"project"] = projectName

	// Privileged.
	if service.Privileged {
		config["security.privileged"] = "true"
	}

	// Sysctls -- verified live against a real cluster: linux.sysctl.<key>
	// applies immediately and persists across restart, on both privileged
	// and unprivileged OCI application containers.
	for key, val := range service.Sysctls {
		config["linux.sysctl."+key] = val
	}

	// Restart policy
	restartPolicy := serviceRestartPolicy(service)
	applyRestartPolicy(config, restartPolicy)
	if restartPolicy != "" {
		config[client.HealthKeyPrefix+"restart"] = restartPolicy
	}

	// Resource limits
	applyResourceLimits(config, resourceLimits(service))

	// `disable: true` and `test: [NONE]` are the compose spec's two ways to say
	// "no check". A block overriding only a duration keeps the image's test.
	suppressed := service.HealthCheck != nil &&
		(service.HealthCheck.Disable ||
			(len(service.HealthCheck.Test) > 0 && service.HealthCheck.Test[0] == "NONE"))

	restarts := slices.Contains(healthdRestartPolicies, restartPolicy)

	// The opt-in ic-healthd requires. Set before x-incus, so a service can turn
	// it off again with `user.healthcheck.enabled: "false"`.
	if (service.HealthCheck != nil && !suppressed) || restarts {
		config[shared.HealthEnabledKey] = "true"
	} else if service.HealthCheck != nil {
		config[shared.HealthEnabledKey] = "false"
	}

	// Written only where healthd would synthesize it anyway, so a declared but
	// disabled check still says the image's must not be read in its place.
	if suppressed && restarts {
		config[client.HealthKeyPrefix+"test"] = `["NONE"]`
	}

	if service.HealthCheck != nil && !suppressed {
		if len(service.HealthCheck.Test) > 0 {
			testB, err := json.Marshal(service.HealthCheck.Test)
			if err != nil {
				return nil, fmt.Errorf("converting service %q healthcheck test: %w", service.Name, err)
			}

			config[client.HealthKeyPrefix+"test"] = string(testB)
		}

		if service.HealthCheck.StartPeriod != nil {
			config[client.HealthKeyPrefix+"start_period"] = service.HealthCheck.StartPeriod.String()
		}

		if service.HealthCheck.StartInterval != nil {
			config[client.HealthKeyPrefix+"start_interval"] = service.HealthCheck.StartInterval.String()
		}

		if service.HealthCheck.Interval != nil {
			config[client.HealthKeyPrefix+"interval"] = service.HealthCheck.Interval.String()
		}

		if service.HealthCheck.Retries != nil {
			config[client.HealthKeyPrefix+"retries"] = strconv.FormatUint(*service.HealthCheck.Retries, 10)
		}

		if service.HealthCheck.Timeout != nil {
			config[client.HealthKeyPrefix+"timeout"] = service.HealthCheck.Timeout.String()
		}
	}

	// DNS - https://github.com/compose-spec/compose-spec/blob/main/05-services.md#dns
	dnsDisabled := serviceDNSDisabled(service)
	if c.Global().HasExtension(shared.Incus72Extension) && !dnsDisabled {
		if len(service.DNS) > 0 {
			config["oci.dns.nameservers"] = strings.Join(service.DNS, ",")
			// Setting dns: without dns_search: suppresses the default search domain.
			if len(service.DNSSearch) == 0 {
				delete(config, "oci.dns.search")
			}
		}
		if len(service.DNSSearch) > 0 {
			config["oci.dns.search"] = strings.Join(service.DNSSearch, ",")
		}
		if service.DomainName != "" {
			config["oci.dns.domain"] = service.DomainName
		}
	} else if dnsDisabled {
		delete(config, "oci.dns.nameservers")
		delete(config, "oci.dns.search")
	}

	// Apply x-incus extensions (raw Incus options)
	if xIncusOpts := serviceXIncusExtensions(service); len(xIncusOpts) > 0 {
		for k, v := range xIncusOpts {
			config[k] = v
		}
	}

	// After x-incus, so a service cannot drop what the caller marked it with.
	maps.Copy(config, marks)

	return config, nil
}

// instanceImage resolves the image resource for a service, building from a
// Dockerfile when service.Build is set, otherwise pulling service.Image.
func instanceImage(c *client.Client, service types.ServiceConfig) (client.Resource, error) {
	var errs error

	imageName := service.Image
	cfg := &client.ImageConfig{Platform: service.Platform}
	if service.Build != nil {
		if imageName == "" {
			imageName = "localhost/" + service.Name
		}
		platform, err := buildPlatform(service)
		if err != nil {
			errs = errors.Join(errs, err)
		}
		// compose-go resolves build.context to an absolute path but leaves
		// build.dockerfile untouched, and the builder resolves a relative
		// --file against its own working directory instead of the context.
		dockerfile := service.Build.Dockerfile
		if dockerfile != "" && !filepath.IsAbs(dockerfile) {
			dockerfile = filepath.Join(service.Build.Context, dockerfile)
		}

		// compose-go fills in "Dockerfile" when the file sets no dockerfile,
		// which hides a context that only has a Containerfile. podman-compose
		// falls back to it, so do the same; a Dockerfile still wins. An
		// explicit "dockerfile: Dockerfile" cannot be told apart and falls
		// back too.
		if service.Build.Dockerfile == "Dockerfile" {
			// Lstat, so a dangling Dockerfile symlink still fails in the builder
			// instead of building the Containerfile.
			_, err = os.Lstat(dockerfile)
			if errors.Is(err, fs.ErrNotExist) {
				containerfile := filepath.Join(service.Build.Context, "Containerfile")
				_, err = os.Stat(containerfile)
				if err == nil {
					dockerfile = containerfile
				}
			}
		}

		buildCfg := &client.BuildConfig{
			Context:          service.Build.Context,
			Dockerfile:       dockerfile,
			DockerfileInline: service.Build.DockerfileInline,
			Target:           service.Build.Target,
			Platform:         platform,
			NoCache:          service.Build.NoCache,
			Pull:             service.Build.Pull,
			Args:             service.Build.Args.ToMapping(),
		}
		if len(service.Build.Args) > 0 {
			buildCfg.Args = make(map[string]string, len(service.Build.Args))
			for k, v := range service.Build.Args {
				if v != nil {
					buildCfg.Args[k] = *v
				}
			}
		}
		if service.Build.Extensions != nil {
			var ext struct {
				Builder string   `mapstructure:"builder"`
				Args    []string `mapstructure:"args"`
			}
			ok, extErr := service.Build.Extensions.Get("x-incus-compose", &ext)
			if extErr != nil {
				errs = errors.Join(errs, fmt.Errorf("parsing build.x-incus-compose: %w", extErr))
			} else if ok {
				buildCfg.CustomBuilder = ext.Builder
				buildCfg.CustomBuilderArgs = ext.Args
			}
		}
		if buildCfg.CustomBuilder != "" && buildCfg.Context == "" {
			buildCfg.Context = "."
		}
		cfg.Build = buildCfg
	}

	image, err := c.Resource(client.KindImage, imageName, cfg)
	if err != nil {
		return nil, errors.Join(errs, err)
	}

	img, ok := image.(*client.Image)
	if !ok {
		return nil, errors.Join(errs, errors.New("not an image"))
	}
	err = img.AddService(service.Name, service.Platform)
	if err != nil {
		return nil, errors.Join(errs, err)
	}

	return image, errs
}

// withPrefix completes a bare address with the network's prefix, leaving it
// untouched when the network has no address to take one from.
func withPrefix(address, networkAddress string) string {
	if address == "" || strings.Contains(address, "/") {
		return address
	}

	_, network, err := net.ParseCIDR(networkAddress)
	if err != nil {
		return address
	}

	ones, _ := network.Mask.Size()

	return fmt.Sprintf("%s/%d", address, ones)
}

// instanceNetworkDevices builds the NIC devices (eth0, eth1, ...) for a service's
// networks along with the network resources they reference.
func instanceNetworkDevices(c *client.Client, p *types.Project, service types.ServiceConfig, instanceName string, opts ...*ResourcesOptions) ([]client.InstanceDevice, []client.Resource, error) {
	var errs error
	devices := []client.InstanceDevice{}
	resources := []client.Resource{}

	// compose-go leaves a service with `network_mode` set without networks,
	// so only `none` gets what it asked for.
	if service.NetworkMode != "" && service.NetworkMode != "none" {
		c.LogWarn(
			"`network_mode` other than `none` is not supported; the instance gets no network",
			"service", service.Name,
			"network_mode", service.NetworkMode,
		)
	}

	var uplink string
	if len(opts) > 0 && opts[0] != nil && opts[0].uplink != "" {
		uplink = opts[0].uplink
	} else if p != nil && p.Extensions != nil {
		// Parse x-incus-compose.network.uplink
		xic, ok := p.Extensions["x-incus-compose"].(map[string]any)
		if ok {
			netConf, ok := xic["network"].(map[string]any)
			if ok {
				u, ok := netConf["uplink"].(string)
				if ok {
					uplink = u
				}
			}
		}
	}

	// Docker Compose connects networks in this order, so eth0 is the primary
	// one; ranging over the map would number the NICs differently per instance.
	networks := service.NetworksByPriority()

	// Docker Compose gives a service-level mac_address to the primary network
	// and rejects a different one set there (prepareContainerMACAddress).
	var primaryNetwork string
	if service.MacAddress != "" && len(networks) == 0 {
		c.LogWarn("Ignoring `mac_address`: the service has no network", "service", service.Name)
	} else if service.MacAddress != "" {
		primaryNetwork = networks[0]
		primary := service.Networks[primaryNetwork]
		if primary != nil && primary.MacAddress != "" && primary.MacAddress != service.MacAddress {
			errs = errors.Join(errs, fmt.Errorf(
				"service %q: mac_address %q differs from mac_address %q on its primary network %q",
				service.Name, service.MacAddress, primary.MacAddress, primaryNetwork,
			))
		}
	}

	ethIdx := 0
	for _, name := range networks {
		sNet := service.Networks[name]
		network, netConfig, gateway4, gateway6, missing, err := ensureProjectNetwork(c, p, name, service.Name, uplink)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		extensions := map[string]string{}
		userExtensions := map[string]string{}
		noGateway := false
		internal := false
		if sNet != nil && sNet.Extensions != nil {
			userExtensions = xIncusExtensions(sNet.Extensions)
			_, hasNICACL := userExtensions["security.acls"]
			if hasNICACL && !c.Global().HasExtension(shared.Incus75Extension) {
				c.LogWarn(
					"For `security.acls` on a network you need at least incus 7.5 or 7.0.2 LTS",
					"service", service.Name,
					"network", name,
				)
				delete(userExtensions, "security.acls")
			}

			var ext struct {
				Internal bool  `mapstructure:"internal"`
				Gateway  *bool `mapstructure:"gateway"`
			}
			_, err := sNet.Extensions.Get("x-incus-compose", &ext)
			if err == nil && ext.Internal {
				gateway4 = "none"
				gateway6 = "none"
				internal = true
			}

			// `gateway: false` keeps the default route off this NIC, whether or
			// not the network's gateway is known.
			noGateway = ext.Gateway != nil && !*ext.Gateway
			if noGateway {
				gateway4 = "none"
				gateway6 = "none"
			}
		}

		ipv4Address, ipv6Address, macAddress := "", "", ""
		if sNet != nil {
			ipv4Address = sNet.Ipv4Address
			ipv6Address = sNet.Ipv6Address
			macAddress = sNet.MacAddress
		}

		// Incus applies a gateway on a NIC only next to a CIDR address, while
		// compose spells a static address as a bare IP.
		ipv4Address = withPrefix(ipv4Address, netConfig.Extensions["ipv4.address"])
		ipv6Address = withPrefix(ipv6Address, netConfig.Extensions["ipv6.address"])

		if macAddress == "" && name == primaryNetwork {
			macAddress = service.MacAddress
		}

		if macAddress != "" {
			extensions["hwaddr"] = macAddress
		}

		// A gateway set on the NIC supplies what the missing network address would
		// have; `x-incus-compose.gateway: false` says the instance needs none.
		// A gone external network skips the check: up fails at Ensure with
		// not-found, and down must still plan the teardown.
		if !missing && !noGateway &&
			((ipv4Address != "" && netConfig.Extensions["ipv4.address"] == "" && userExtensions["ipv4.gateway"] == "") ||
				(ipv6Address != "" && netConfig.Extensions["ipv6.address"] == "" && userExtensions["ipv6.gateway"] == "")) {
			errs = errors.Join(
				errs,
				fmt.Errorf(
					"service %q: cannot assign a static IP on network %q with no address - the gateway isn't known until the network is created; set an explicit CIDR on the network instead",
					service.Name, name,
				),
			)
			continue
		}

		// `internal: true` is a request for no gateway, so it must be written with
		// or without a static address — otherwise the "none" computed above is
		// discarded and the instance silently keeps a default route.
		writeGateway4 := ipv4Address != "" || internal || noGateway
		writeGateway6 := ipv6Address != "" || internal || noGateway

		if ((writeGateway4 && gateway4 == "none") || (writeGateway6 && gateway6 == "none")) &&
			!c.Global().HasExtension(shared.Incus73Extension) {
			c.LogWarn(
				"For `gateway=none` on a network you need at least incus 7.3 or 7.0.2 LTS",
				"service", service.Name,
				"network", name,
			)
			continue
		}

		if ipv4Address != "" {
			extensions["ipv4.address"] = ipv4Address
		}

		if writeGateway4 {
			extensions["ipv4.gateway"] = gateway4
		}

		if ipv6Address != "" {
			extensions["ipv6.address"] = ipv6Address
		}

		if writeGateway6 {
			extensions["ipv6.gateway"] = gateway6
		}

		// Whatever we set before, `x-incus` overrides it.
		maps.Copy(extensions, userExtensions)

		if sNet != nil && len(sNet.Aliases) > 0 {
			network.CNames[instanceName] = sNet.Aliases
		}

		nicConfig := client.InstanceDeviceConfig{
			DeviceType: client.InstanceDeviceTypeNic,
			Network:    network,
			Extensions: extensions,
		}

		devices = append(devices, client.InstanceDevice{
			Name:   fmt.Sprintf("eth%d", ethIdx),
			Config: nicConfig,
		})
		ethIdx++

		resources = append(resources, network)
	}

	return devices, resources, errs
}

func ensureProjectNetwork(c *client.Client, p *types.Project, name, serviceName, uplink string) (*client.Network, *client.NetworkConfig, string, string, bool, error) {
	netConfig := &client.NetworkConfig{}
	gateway4, gateway6 := "none", "none"

	var networkDef types.NetworkConfig
	var defOk bool
	if p != nil {
		networkDef, defOk = p.Networks[name]
	}

	if defOk {
		netConfig.External = bool(networkDef.External)
		exts, err := networkExtensions(networkDef)
		if err != nil {
			return nil, nil, "", "", false, fmt.Errorf("network %q: %w", name, err)
		}
		netConfig.Extensions = exts
		if netConfig.Extensions == nil {
			netConfig.Extensions = map[string]string{}
		}
		if networkDef.Driver != "" {
			netConfig.Type = networkDef.Driver
		}
		isOVN := netConfig.Type == "ovn" || ((netConfig.Type == "" || netConfig.Type == "auto") && c.FeaturesNetworks())
		if (isOVN || netConfig.Type == "ovn" || netConfig.Type == "auto") && !c.Global().HasExtension(shared.Incus75Extension) {
			if netConfig.Type == "ovn" {
				c.LogWarn(
					"For ovn on a network you need at least incus 7.5 or 7.0.2 LTS",
					"service", serviceName,
					"network", name,
				)
			}
			netConfig.Type = "bridge"
			isOVN = false
		}
		if isOVN && netConfig.Extensions["network"] == "" && uplink != "" {
			netConfig.Extensions["network"] = uplink
		}
		if !isOVN {
			delete(netConfig.Extensions, "network")
		}
		_, hasACL := netConfig.Extensions["security.acls"]
		if hasACL && !c.Global().HasExtension(shared.Incus75Extension) {
			c.LogWarn(
				"For `security.acls` on a network you need at least incus 7.5 or 7.0.2 LTS",
				"service", serviceName,
				"network", name,
			)
			delete(netConfig.Extensions, "security.acls")
		}
		// compose-go always fills Name in, with the key for an external network
		// and {project}_{key} otherwise; anything else is a `name:` the user
		// wrote, and it beats the extension.
		defaultName := name
		if !netConfig.External {
			defaultName = p.Name + "_" + name
		}

		netConfig.OverrideName = xICInstanceNetwork(networkDef)
		if networkDef.Name != "" && networkDef.Name != defaultName {
			netConfig.OverrideName = networkDef.Name
		}

		// Incus documents "auto" for ipv4.address/ipv6.address, but it is
		// broken upstream (fix pending), so leave the key unset instead.
		// Keep treating the empty value as the auto case afterwards too,
		// for backward compatibility.
		if !networkDef.Internal {
			v, ok := netConfig.Extensions["ipv4.address"]
			if ok && v != "none" && v != "" {
				ip, _, err := net.ParseCIDR(v)
				if err != nil {
					return nil, nil, "", "", false, fmt.Errorf("failed to parse the gateway IPv4 for network %q: %w", name, err)
				}
				gateway4 = ip.String()
			}
			v, ok = netConfig.Extensions["ipv6.address"]
			if ok && v != "none" && v != "" {
				ip, _, err := net.ParseCIDR(v)
				if err != nil {
					return nil, nil, "", "", false, fmt.Errorf("failed to parse the gateway IPv6 for network %q: %w", name, err)
				}
				gateway6 = ip.String()
			}

			_, ok = netConfig.Extensions["ipv4.nat"]
			if !ok {
				netConfig.Extensions["ipv4.nat"] = "true"
			}
			_, ok = netConfig.Extensions["ipv6.nat"]
			if !ok {
				netConfig.Extensions["ipv6.nat"] = "true"
			}
		}
	}

	// An external `<project>:<network>` names a managed network of another
	// compose project, whose Incus name only that project's client derives.
	netClient := c
	netName := name

	if netConfig.External && strings.Contains(netConfig.OverrideName, ":") {
		owner, network, _ := strings.Cut(netConfig.OverrideName, ":")
		if owner == "" || network == "" || strings.Contains(network, ":") {
			return nil, nil, "", "", false, fmt.Errorf("network %q: %q must be `<project>:<network>` or a plain network name", name, netConfig.OverrideName)
		}

		owned, err := c.Global().EnsureProject(owner)
		if err != nil {
			return nil, nil, "", "", false, fmt.Errorf("network %q: %w", name, err)
		}

		netClient = owned
		netName = network
		netConfig.OverrideName = ""
	}

	rNetwork, err := netClient.Resource(client.KindNetwork, netName, netConfig)
	if err != nil {
		return nil, nil, "", "", false, err
	}

	network, ok := rNetwork.(*client.Network)
	if !ok {
		return nil, nil, "", "", false, fmt.Errorf("failed to get network: %q", name)
	}

	if defOk && network.Config.ACL == nil {
		err := configureNetworkACL(c, p, name, serviceName, uplink, networkDef, network)
		if err != nil {
			return nil, nil, "", "", false, fmt.Errorf("network %q: %w", name, err)
		}
	}

	// An external network that Incus manages carries its own gateway in
	// ipv4.address / ipv6.address; use it when the compose file names none.
	missing := false
	if netConfig.External && !networkDef.Internal && (gateway4 == "none" || gateway6 == "none") {
		live, err := network.LookupExternal()
		if err == nil {
			ip, _, err := net.ParseCIDR(live["ipv4.address"])
			if gateway4 == "none" && err == nil {
				gateway4 = ip.String()
				netConfig.Extensions["ipv4.address"] = live["ipv4.address"]
			}

			ip, _, err = net.ParseCIDR(live["ipv6.address"])
			if gateway6 == "none" && err == nil {
				gateway6 = ip.String()
				netConfig.Extensions["ipv6.address"] = live["ipv6.address"]
			}
		} else if errors.Is(err, client.ErrNotFound) {
			// The network is gone; callers skip the gateway checks and let
			// Ensure report the not-found.
			missing = true
		}
	}

	return network, netConfig, gateway4, gateway6, missing, nil
}

// instanceProxyDevices builds proxy devices for every published port.
func instanceProxyDevices(c *client.Client, devices, extra []client.InstanceDevice, service types.ServiceConfig) ([]client.InstanceDevice, error) {
	var errs error

	var static4, static6 string
	usedNames := make(map[string]struct{}, len(devices)+len(service.Ports))
	for _, dev := range devices {
		usedNames[dev.Name] = struct{}{}
		if dev.Config.DeviceType != client.InstanceDeviceTypeNic {
			continue
		}

		addr, _, _ := strings.Cut(dev.Config.Extensions["ipv4.address"], "/")
		if static4 == "" && addr != "none" {
			static4 = addr
		}
	}

	// A raw device replaces the generated one of its name.
	effective := slices.DeleteFunc(slices.Clone(devices), func(dev client.InstanceDevice) bool {
		return slices.ContainsFunc(extra, func(e client.InstanceDevice) bool { return e.Name == dev.Name })
	})

	var hasNIC, hasIPv6NIC bool
	for _, dev := range append(effective, extra...) {
		if dev.Config.DeviceType != client.InstanceDeviceTypeNic {
			continue
		}

		hasNIC = true
		if !nicCarriesIPv6NAT(dev) {
			continue
		}

		hasIPv6NIC = true
		addr, _, _ := strings.Cut(dev.Config.Extensions["ipv6.address"], "/")
		if static6 == "" && addr != "none" {
			static6 = addr
		}
	}

	unique := func(base string) string {
		name := base
		for suffix := 1; ; suffix++ {
			_, exists := usedNames[name]
			if !exists {
				usedNames[name] = struct{}{}
				return name
			}

			name = fmt.Sprintf("%s-%d", base, suffix)
		}
	}

	natSupported := func(connectAddr string, port types.ServicePortConfig) bool {
		if connectAddr == "0.0.0.0" || connectAddr == "::" {
			if c.Global().HasExtension(shared.Incus72Extension) {
				return true
			}

			c.LogWarn("For nat you need at least incus 7.2 or 7.0.1 LTS",
				"service", service.Name,
				"port", port.Published,
			)

			return false
		}

		if c.Global().HasExtension(shared.Incus73Extension) {
			return true
		}

		c.LogWarn(
			"For nat with a static ip you need at least incus 7.2 or 7.0.1 LTS",
			"service", service.Name,
			"port", port.Published,
		)

		return false
	}

	for _, port := range service.Ports {
		nat := false
		if port.Extensions != nil {
			var ext struct {
				Nat bool `mapstructure:"nat"`
			}
			ok, err := port.Extensions.Get("x-incus-compose", &ext)
			if ok && err == nil && ext.Nat {
				nat = true
			}
		}

		listenIP := port.HostIP
		if listenIP == "" {
			listenIP = "0.0.0.0"
		}

		// NAT cannot mix IP versions between listen and connect.
		connectAddr := "127.0.0.1"
		if nat {
			if strings.Contains(listenIP, ":") {
				connectAddr = cmp.Or(static6, "::")
			} else {
				connectAddr = cmp.Or(static4, "0.0.0.0")
			}

			if !natSupported(connectAddr, port) {
				continue
			}
		}

		proto := port.Protocol
		if proto == "" {
			proto = "tcp"
		}

		// No host port, or a range of them: one is claimed when the instance
		// is created, under a name that does not carry it. Port 0 too, which
		// Incus would bind to a port it never reports.
		name := fmt.Sprintf("proxy-%s-auto-%d", proto, port.Target)
		var lPort uint64
		var listenRange [2]uint32
		first, last, isRange := strings.Cut(port.Published, "-")
		switch {
		case port.Published == "" || port.Published == "0":
			listenRange = client.EphemeralPortRange
		case isRange:
			lo, loErr := strconv.ParseUint(first, 10, 16)
			hi, hiErr := strconv.ParseUint(last, 10, 16)
			if loErr != nil || hiErr != nil || lo == 0 || lo >= hi {
				errs = errors.Join(errs, fmt.Errorf("bad publishing port range %q: must be two ports, the lower first", port.Published))
				continue
			}

			listenRange = [2]uint32{uint32(lo), uint32(hi)}
		default:
			var err error
			lPort, err = strconv.ParseUint(port.Published, 10, 16)
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("bad publishing port %q must be a number: %w", port.Published, err))
				continue
			}

			if lPort == 0 {
				listenRange = client.EphemeralPortRange
			} else {
				name = fmt.Sprintf("proxy-%s-%d", proto, lPort)
			}
		}

		name = unique(name)

		devices = append(devices, client.InstanceDevice{
			Name: name,
			Config: client.InstanceDeviceConfig{
				DeviceType: client.InstanceDeviceTypeProxy,
				Proxy: client.InstanceDeviceProxyConfig{
					ListenType:  proto,
					ListenAddr:  listenIP,
					ListenPort:  uint32(lPort),
					ListenRange: listenRange,
					ConnectType: proto,
					ConnectAddr: connectAddr,
					ConnectPort: port.Target,
					Nat:         nat,
				},
			},
		})

		// A raw device that replaces the IPv4 device replaces the published port.
		if slices.ContainsFunc(extra, func(e client.InstanceDevice) bool { return e.Name == name }) {
			continue
		}

		connect6 := cmp.Or(static6, "::")
		// Without a NIC of its own the instance takes one from a profile.
		if !nat || port.HostIP != "" || (hasNIC && !hasIPv6NIC) || !natSupported(connect6, port) {
			continue
		}

		device := devices[len(devices)-1]
		device.Name = unique(name + "-v6")
		device.Config.Proxy.ListenAddr = "::"
		device.Config.Proxy.ConnectAddr = connect6
		if lPort == 0 {
			device.Config.Proxy.PortFrom = name
		}

		devices = append(devices, device)
	}

	return devices, errs
}

// nicCarriesIPv6NAT reports whether Incus can point an IPv6 NAT rule at the NIC.
func nicCarriesIPv6NAT(dev client.InstanceDevice) bool {
	nicType := dev.Config.Extensions["nictype"]
	if nicType == "" {
		// Unknown counts as bridged; a missing network fails later, in Ensure.
		nicType = "bridged"

		network, ok := dev.Config.Network.(*client.Network)
		if ok {
			// An external network's configured type is only the default. A
			// failed lookup leaves it at that.
			if network.Config.External {
				_, _ = network.LookupExternal()
			}

			netType := network.Config.Type
			incusNet := network.State().IncusNetwork
			if incusNet != nil {
				netType = incusNet.Type
			}

			if netType != "" && netType != "bridge" {
				nicType = netType
			}
		}
	}

	addr, _, _ := strings.Cut(dev.Config.Extensions["ipv6.address"], "/")
	switch nicType {
	case "bridged":
		return addr != "none"
	case "routed":
		// Incus detects dynamic addresses on bridged NICs only.
		return net.ParseIP(addr) != nil
	default:
		return false
	}
}

// instanceVolumeDevices builds disk, bind, and tmpfs devices for a service's
// volumes plus the shm_size tmpfs. It returns any storage volume resources
// and the files map for single-file binds.
func instanceVolumeDevices(c *client.Client, p *types.Project, service types.ServiceConfig, image client.Resource, user string, volTarget string) ([]client.InstanceDevice, []client.InstanceFile, []client.Resource, error) {
	var errs error
	devices := []client.InstanceDevice{}
	resources := []client.Resource{}
	files := []client.InstanceFile{}

	for _, cVol := range service.Volumes {
		seed := false
		remote := false
		var volumeName string
		if cVol.Extensions != nil {
			var ext struct {
				Seed   bool   `mapstructure:"seed"`
				Remote bool   `mapstructure:"remote"`
				Name   string `mapstructure:"name"`
			}
			ok, err := cVol.Extensions.Get("x-incus-compose", &ext)
			if err != nil {
				return nil, nil, nil, err
			}

			if ok {
				seed = ext.Seed
				remote = ext.Remote
				volumeName = ext.Name
			}
		}

		cVol.Type = inferVolumeType(cVol)

		extensions := xIncusExtensions(p.Volumes[cVol.Source].Extensions)

		// Inline x-incus on the volume entry takes precedence over the named
		// volume definition (this is the only place binds can set it).
		for k, v := range xIncusExtensions(cVol.Extensions) {
			if extensions == nil {
				extensions = map[string]string{}
			}
			extensions[k] = v
		}

		shifted := true
		es, ok := extensions["security.shifted"]
		if ok && !util.IsTrue(es) {
			shifted = false
		}

		switch cVol.Type {
		case "volume":
			volDef := p.Volumes[cVol.Source]

			pool := volumeXIncusComposePool(volDef)
			if pool == "" {
				pool = c.Config().DefaultStoragePool
			}

			// Docker fills an empty volume from the image at its target, unless
			// the compose file says nocopy.
			prefetch := cVol.Target
			if cVol.Volume != nil && cVol.Volume.NoCopy {
				prefetch = ""
			}

			overrideName := volumeOverrideName(p.Name, cVol.Source, volDef)

			volConfig := &client.StorageVolumeConfig{
				External:      bool(volDef.External),
				OverrideName:  overrideName,
				Shifted:       shifted,
				ImageResource: image,
				User:          user,
				Pool:          pool,
				Prefetch:      prefetch,
				Target:        volTarget,
				Extensions:    extensions,
			}

			v, err := c.Resource(client.KindStorageVolume, cVol.Source, volConfig)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}

			resources = append(resources, v)

			devName := "vol-" + client.SanitizeIncusName(cVol.Source, client.MaxIncusNameLen-4)
			devConfig := client.InstanceDeviceConfig{
				DeviceType: client.InstanceDeviceTypeDisk,
				Disk: client.InstanceDeviceDiskConfig{
					StorageVolumeConfig: volConfig,
					Source:              v.IncusName(),
					Path:                cVol.Target,
					Shift:               shifted,
				},
			}

			if cVol.ReadOnly {
				devConfig.Disk.ReadOnly = true
			}

			devices = append(devices, client.InstanceDevice{Name: devName, Config: devConfig})
		case "bind":
			if seed {
				c.LogDebug("Will seed", "service", service.Name, "source", cVol.Source, "target", cVol.Target)

				info, err := os.Stat(cVol.Source)
				if err != nil {
					return nil, nil, nil, client.ErrUnknown.WithKindName(client.KindInstance, service.Name).Wrap(err)
				}

				if !info.IsDir() {
					files = append(files, client.InstanceFile{
						Target:    cVol.Target,
						File:      cVol.Source,
						Mode:      0o644,
						DirMode:   0o755,
						Overwrite: true,
					})
				} else {
					// Name the volume after the source path relative to the compose
					// file, so moving the project does not rename the volume. The
					// absolute path is kept as LegacyName so volumes created by the
					// old scheme are found before a new one is created.
					relPath, err := filepath.Rel(p.WorkingDir, cVol.Source)
					if err != nil {
						relPath = cVol.Source
					}

					nameSource := relPath
					if volumeName != "" {
						nameSource = volumeName
					}

					devName := "vol-seed-" + client.SanitizeIncusName(nameSource, client.MaxIncusNameLen-10)

					volConfig := &client.StorageVolumeConfig{
						Shifted:       shifted,
						ImageResource: image,
						User:          user,
						HostPath:      cVol.Source,
						Pool:          c.Config().DefaultStoragePool,
						Target:        volTarget,
						OverrideName:  volumeName,
						LegacyName:    "bind-" + cVol.Source,
					}

					v, err := c.Resource(client.KindStorageVolume, "bind-seed-"+relPath, volConfig)
					if err != nil {
						errs = errors.Join(errs, err)
						continue
					}

					resources = append(resources, v)

					devConfig := client.InstanceDeviceConfig{
						DeviceType: client.InstanceDeviceTypeDisk,
						Disk: client.InstanceDeviceDiskConfig{
							StorageVolumeConfig: volConfig,
							Source:              v.IncusName(),
							Path:                cVol.Target,
							Shift:               shifted,
						},
					}

					if cVol.ReadOnly {
						devConfig.Disk.ReadOnly = true
					}

					devices = append(devices, client.InstanceDevice{Name: devName, Config: devConfig})
				}
			} else {
				if !remote && !c.Config().AllowRemoteMounts {
					// Refuse bind without seed on remote hosts.
					err := c.Global().SameHost()
					if err != nil {
						return nil, nil, nil, fmt.Errorf("failed to add a bind-mount for service %v: %w", service.Name, err)
					}

					_, err = os.Stat(cVol.Source)
					if err != nil {
						return nil, nil, nil, client.ErrUnknown.WithKindName(client.KindInstance, service.Name).Wrap(err)
					}
				}

				devName := "bind-" + client.SanitizeIncusName(cVol.Source, client.MaxIncusNameLen-5)

				devConfig := client.InstanceDeviceConfig{
					DeviceType: client.InstanceDeviceTypeDisk,
					Disk: client.InstanceDeviceDiskConfig{
						Source: cVol.Source,
						Path:   cVol.Target,
						Shift:  shifted,
					},
				}

				if cVol.ReadOnly {
					devConfig.Disk.ReadOnly = true
				}

				devices = append(devices, client.InstanceDevice{Name: devName, Config: devConfig})
			}
		case "tmpfs":
			devName := fmt.Sprintf("tmpfs-%s", strings.ReplaceAll(cVol.Target, "/", "-"))
			devConfig := client.InstanceDeviceConfig{
				DeviceType: client.InstanceDeviceTypeTmpfs,
				Tmpfs: client.InstanceDeviceTmpfsConfig{
					Path: cVol.Target,
					Size: formatTmpfsSize(cVol.Tmpfs),
				},
			}
			devices = append(devices, client.InstanceDevice{Name: devName, Config: devConfig})
		default:
			err := fmt.Errorf("unknown volume type %q for service %q", cVol.Type, service.Name)
			errs = errors.Join(errs, err)
			continue
		}
	}

	// Another declaration for tmpfs devices. Short-form entries read
	// "path:opt1,opt2": docker compose cuts on the first ':' and the daemon
	// splits the remaining options on ','.
	if len(service.Tmpfs) > 0 {
		for idx, entry := range service.Tmpfs {
			path, options, _ := strings.Cut(entry, ":")
			dev := client.InstanceDevice{
				Name: fmt.Sprintf("tmpfs-%d", idx),
				Config: client.InstanceDeviceConfig{
					DeviceType: client.InstanceDeviceTypeTmpfs,
					Tmpfs: client.InstanceDeviceTmpfsConfig{
						Path: path,
					},
				},
			}
			for _, opt := range strings.Split(options, ",") {
				if opt == "" {
					continue
				}
				key, value, _ := strings.Cut(opt, "=")
				if key != "size" {
					c.LogWarn("Ignoring unsupported tmpfs option", "service", service.Name, "option", opt)
					continue
				}
				// UnitBytes parses "16m" and friends through UnmarshalJSON, the
				// same parser compose-go runs for the long form at load time.
				var size types.UnitBytes
				err := json.Unmarshal([]byte(strconv.Quote(value)), &size)
				if err != nil {
					errs = errors.Join(errs, fmt.Errorf("invalid tmpfs size %q for service %q: %w", value, service.Name, err))
					continue
				}
				dev.Config.Tmpfs.Size = strconv.FormatInt(int64(size), 10)
			}
			devices = append(devices, dev)
		}
	}

	// shm_size mounts a tmpfs at /dev/shm with the specified size.
	if service.ShmSize > 0 {
		devices = append(devices, client.InstanceDevice{
			Name: "shm",
			Config: client.InstanceDeviceConfig{
				DeviceType: client.InstanceDeviceTypeTmpfs,
				Tmpfs: client.InstanceDeviceTmpfsConfig{
					Path: "/dev/shm",
					Size: strconv.FormatInt(int64(service.ShmSize), 10),
				},
			},
		})
	}

	return devices, files, resources, errs
}

// instanceSecrets resolves a service's secrets from their compose definitions,
// reading content from a file or an environment variable.
func instanceSecrets(p *types.Project, service types.ServiceConfig) ([]client.InstanceFile, error) {
	var errs error
	result := []client.InstanceFile{}

	for _, svcSecret := range service.Secrets {
		secretDef, ok := p.Secrets[svcSecret.Source]
		if !ok {
			errs = errors.Join(errs, fmt.Errorf("secret %q not defined", svcSecret.Source))
			continue
		}

		switch {
		case secretDef.File != "":
			content, err := os.ReadFile(secretDef.File)
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("secret '%v' source not found or not readable", secretDef.File))
				continue
			}
			result = append(result, client.InstanceFile{
				Target:    svcSecret.Target,
				Content:   client.NewReaderFromBytes(content),
				Owner:     secretOwner(svcSecret.UID, svcSecret.GID),
				Mode:      parseSecretMode(svcSecret.Mode),
				Overwrite: true,
			})
		case secretDef.Environment != "":
			value, ok := p.Environment[secretDef.Environment]
			if !ok {
				errs = errors.Join(errs, fmt.Errorf("secret '%v' not found in the environment", secretDef.Environment))
				continue
			}

			result = append(result, client.InstanceFile{
				Target:    svcSecret.Target,
				Content:   client.NewReaderFromBytes([]byte(value)),
				Owner:     secretOwner(svcSecret.UID, svcSecret.GID),
				Mode:      parseSecretMode(svcSecret.Mode),
				Overwrite: true,
			})
		default:
			errs = errors.Join(errs, fmt.Errorf("secret '%v' has no source (file or environment)", svcSecret.Source))

			continue
		}
	}

	return result, errs
}

// instanceDependencyWaits builds the health-wait map for depends_on entries with
// condition: service_healthy, keyed by the dependency's sanitized instance names.
func instanceDependencyWaits(c *client.Client, p *types.Project, service types.ServiceConfig, options *ResourcesOptions) map[string]string {
	deps := map[string]string{}
	for depName, dep := range service.DependsOn {
		if dep.Condition != types.ServiceConditionHealthy {
			continue
		}
		depSvc := p.Services[depName]
		depScale := 1
		if s, ok := options.Scale[depName]; ok {
			depScale = s
		} else if depSvc.Deploy != nil && depSvc.Deploy.Replicas != nil {
			depScale = *depSvc.Deploy.Replicas
		} else if depSvc.Deploy != nil && depSvc.Deploy.Mode == "global" && c != nil && c.Global().IsClustered() {
			members, err := c.Global().ClusterMembers()
			if err == nil {
				candidates, cErr := filterClusterMembers(members, depSvc.Deploy.Placement.Constraints)
				if cErr == nil && len(candidates) > 0 {
					depScale = len(candidates)
				}
			}
		}
		if depSvc.ContainerName != "" {
			deps[client.SanitizeIncusName(depSvc.ContainerName, client.MaxIncusNameLen)] = client.HealthStatusHealthy
		} else {
			for i := 1; i <= depScale; i++ {
				deps[client.SanitizeIncusName(fmt.Sprintf("%s-%d", depName, i), client.MaxIncusNameLen)] = client.HealthStatusHealthy
			}
		}
	}

	return deps
}

// instanceName derives the instance name: container_name takes precedence,
// otherwise {service}-{index}. A container_name with scale > 1 is suffixed with
// the index to keep names unique.
func instanceName(service types.ServiceConfig, index, scale int) string {
	name := fmt.Sprintf("%s-%d", service.Name, index)
	if service.ContainerName != "" {
		if scale > 1 {
			name = fmt.Sprintf("%s-%d", service.ContainerName, index)
		} else {
			name = service.ContainerName
		}
	}
	return name
}

// resourceLimits resolves the two ways compose expresses limits: the v2-era
// service-level `cpus`/`mem_limit` and `deploy.resources.limits`, which wins
// where both carry a value, as in docker compose.
//
// The loader rejects the two disagreeing, but only when the deploy block sets
// the same key, so a service may legitimately arrive with one of each.
func resourceLimits(service types.ServiceConfig) types.Resource {
	limits := types.Resource{
		NanoCPUs:    types.NanoCPUs(service.CPUS),
		MemoryBytes: service.MemLimit,
	}

	if service.Deploy == nil || service.Deploy.Resources.Limits == nil {
		return limits
	}

	deploy := service.Deploy.Resources.Limits
	if deploy.NanoCPUs != 0 {
		limits.NanoCPUs = deploy.NanoCPUs
	}

	if deploy.MemoryBytes != 0 {
		limits.MemoryBytes = deploy.MemoryBytes
	}

	return limits
}

// applyResourceLimits maps Docker Compose resource limits to Incus config keys.
//
// CPU mapping: limits.cpu.allowance = "<cpus*100>ms/100ms".
//
// Memory mapping: limits.memory = human-readable size (GiB, MiB, KiB, or B).
func applyResourceLimits(config map[string]string, limits types.Resource) {
	if limits.NanoCPUs != 0 {
		config["limits.cpu.allowance"] = formatCPUAllowance(limits.NanoCPUs.Value())
	}
	if limits.MemoryBytes != 0 {
		config["limits.memory"] = formatMemoryLimit(int64(limits.MemoryBytes))
	}
}

// formatCPUAllowance converts a compose cpus count to an Incus CPU allowance.
//
// The time form is the one that caps: Incus reads it as a CFS quota over the
// period, which is what compose `cpus` means. Its percentage form only sets
// scheduler shares, so it bites under contention and never otherwise.
func formatCPUAllowance(cpus float32) string {
	const periodMS = 100

	// Rounding a sub-millisecond quota down to 0 would stop the instance dead.
	quota := max(int64(math.Round(float64(cpus)*periodMS)), 1)

	return fmt.Sprintf("%dms/%dms", quota, periodMS)
}

// formatMemoryLimit converts bytes to a human-readable Incus memory limit string.
func formatMemoryLimit(bytes int64) string {
	const (
		gib = 1 << 30
		mib = 1 << 20
		kib = 1 << 10
	)
	switch {
	case bytes%gib == 0:
		return fmt.Sprintf("%dGiB", bytes/gib)
	case bytes%mib == 0:
		return fmt.Sprintf("%dMiB", bytes/mib)
	case bytes%kib == 0:
		return fmt.Sprintf("%dKiB", bytes/kib)
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// applyRestartPolicy maps Docker Compose restart policies to Incus boot config.
//
// Mapping:
//   - "no" (default): boot.autostart=false
//   - "always": boot.autostart=true
//   - "on-failure": boot.autostart=true, boot.autorestart=true
//   - "unless-stopped": boot.autostart unset (uses last-state behavior)
func applyRestartPolicy(config map[string]string, policy string) {
	switch policy {
	case "always":
		config["boot.autostart"] = "true"
	case "on-failure":
		config["boot.autostart"] = "true"
		config["boot.autorestart"] = "true"
	case "unless-stopped":
		// Leave unset - Incus defaults to "last-state" behavior
	case "no", "":
		config["boot.autostart"] = "false"
	}
}

// formatTmpfsSize converts compose tmpfs size to a string.
func formatTmpfsSize(opts *types.ServiceVolumeTmpfs) string {
	if opts == nil || opts.Size == 0 {
		return ""
	}
	return strconv.FormatInt(int64(opts.Size), 10)
}

// instanceConfigs resolves a service's configs from their compose definitions,
// reading content from a file, inline content, or an environment variable.
func instanceConfigs(p *types.Project, service types.ServiceConfig) ([]client.InstanceFile, error) {
	var errs error
	result := []client.InstanceFile{}

	for _, svcConfig := range service.Configs {
		configDef, ok := p.Configs[svcConfig.Source]
		if !ok {
			errs = errors.Join(errs, fmt.Errorf("config %q not defined", svcConfig.Source))
			continue
		}

		target := svcConfig.Target
		if target == "" {
			target = "/" + svcConfig.Source
		}

		switch {
		case configDef.File != "":
			content, err := os.ReadFile(configDef.File)
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("config '%v' source not found or not readable", configDef.File))
				continue
			}
			result = append(result, client.InstanceFile{
				Target:    target,
				Content:   client.NewReaderFromBytes(content),
				Owner:     secretOwner(svcConfig.UID, svcConfig.GID),
				Mode:      parseConfigMode(svcConfig.Mode),
				Overwrite: true,
			})
		// Content will be populated by compose-go from its environment.
		case configDef.Content != "":
			result = append(result, client.InstanceFile{
				Target:    target,
				Content:   client.NewReaderFromBytes([]byte(configDef.Content)),
				Owner:     secretOwner(svcConfig.UID, svcConfig.GID),
				Mode:      parseConfigMode(svcConfig.Mode),
				Overwrite: true,
			})
		default:
			errs = errors.Join(errs, fmt.Errorf("config '%v' has no source (file or content - content would be populated from environment)", target))
			continue
		}
	}

	return result, errs
}

// parseConfigMode parses a file mode to int, defaulting to 0444. Per the
// compose-spec, the writable bit must be ignored for configs.
func parseConfigMode(mode *types.FileMode) int {
	if mode == nil {
		return 0o444
	}
	return int(*mode) &^ 0o222
}

// secretOwner reads a secret's uid/gid. Nil when neither is given, so the file
// lands as the instance user.
func secretOwner(uid string, gid string) *client.Owner {
	if uid == "" && gid == "" {
		return nil
	}

	owner := &client.Owner{}
	owner.UID, _ = strconv.ParseUint(uid, 10, 64)
	owner.GID, _ = strconv.ParseUint(gid, 10, 64)

	return owner
}

// parseSecretMode parses a file mode to int. Per the
// compose-spec, the writable bit must be ignored for secrets.
func parseSecretMode(mode *types.FileMode) int {
	if mode == nil {
		return 0o400
	}
	return int(*mode) &^ 0o222
}

// xICInstanceNetwork extracts the x-incus-compose.network string override
// from a compose network definition. Returns "" if not set.
func xICInstanceNetwork(networkDef types.NetworkConfig) string {
	var raw map[string]any
	ok, err := networkDef.Extensions.Get("x-incus-compose", &raw)
	if !ok || err != nil {
		return ""
	}
	n, ok := raw["network"].(string)
	if !ok {
		return ""
	}
	return n
}

// networkExtensions extracts Incus network config from x-incus and ipam.
func networkExtensions(networkDef types.NetworkConfig) (map[string]string, error) {
	result := map[string]string{}

	if len(networkDef.Ipam.Config) > 2 {
		return nil, fmt.Errorf("ipam.config with more than 2 pools is not supported")
	}

	for _, pool := range networkDef.Ipam.Config {
		if pool == nil {
			continue
		}
		if pool.Gateway == "" {
			return nil, fmt.Errorf("ipam gateway cannot be empty")
		}

		_, ipNet, err := net.ParseCIDR(pool.Subnet)
		if err != nil {
			return nil, fmt.Errorf("failed to parse subnet %q: %w", pool.Subnet, err)
		}

		gw := net.ParseIP(pool.Gateway)
		if gw == nil {
			return nil, fmt.Errorf("failed to parse gateway %q", pool.Gateway)
		}
		if !ipNet.Contains(gw) {
			return nil, fmt.Errorf("gateway %q is not in subnet %q", pool.Gateway, pool.Subnet)
		}

		ones, _ := ipNet.Mask.Size()
		addr := fmt.Sprintf("%s/%d", gw.String(), ones)

		key := "ipv6.address"
		if gw.To4() != nil {
			key = "ipv4.address"
		}
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("multiple %s pools are not supported", key[:4])
		}
		result[key] = addr
	}

	var raw map[string]any
	ok, err := networkDef.Extensions.Get("x-incus", &raw)
	if err != nil {
		return nil, err
	}
	if ok && len(raw) > 0 {
		for k, v := range raw {
			result[k] = fmt.Sprint(v)
		}
	}

	var xic xicNetworkConfig
	ok, err = networkDef.Extensions.Get("x-incus-compose", &xic)
	if err == nil && ok {
		if xic.Parent != "" {
			result["network"] = xic.Parent
		} else if xic.Uplink != "" {
			result["network"] = xic.Uplink
		}
	}

	return result, nil
}

// xIncusExtensions extracts the x-incus extension map from a compose
// volume definition or inline volume entry and returns it as a flat
// map[string]string for use as Incus volume config. Keys and values are taken
// verbatim from the x-incus YAML block.
func xIncusExtensions(ext types.Extensions) map[string]string {
	var raw map[string]any
	ok, err := ext.Get("x-incus", &raw)
	if !ok || err != nil || len(raw) == 0 {
		return map[string]string{}
	}

	result := make(map[string]string, len(raw))
	for k, v := range raw {
		result[k] = fmt.Sprint(v)
	}

	return result
}

// volumeXIncusComposePool extracts the pool name from x-incus-compose.pool on a
// compose volume definition.
func volumeXIncusComposePool(volDef types.VolumeConfig) string {
	var raw map[string]any
	ok, err := volDef.Extensions.Get("x-incus-compose", &raw)
	if !ok || err != nil {
		return ""
	}
	pool, ok := raw["pool"].(string)
	if !ok {
		return ""
	}
	return pool
}

// serviceDNSDisabled reports whether the service opts out of project DNS via
// x-incus-compose.dns.disabled: true.
func serviceDNSDisabled(service types.ServiceConfig) bool {
	var ext struct {
		DNS struct {
			Disabled bool `mapstructure:"disabled"`
		} `mapstructure:"dns"`
	}
	ok, err := service.Extensions.Get("x-incus-compose", &ext)
	return ok && err == nil && ext.DNS.Disabled
}

// serviceXIncusExtensions extracts the x-incus extension map from a compose service
// definition and returns it as a flat map[string]string for use as Incus instance
// config. Keys and values are taken verbatim from the x-incus YAML block.
func serviceXIncusExtensions(service types.ServiceConfig) map[string]string {
	var raw map[string]any
	ok, err := service.Extensions.Get("x-incus", &raw)
	if !ok || err != nil || len(raw) == 0 {
		return nil
	}

	result := make(map[string]string, len(raw))
	for k, v := range raw {
		result[k] = fmt.Sprint(v)
	}

	return result
}

// serviceExtraDevices extracts raw Incus devices from the x-incus-compose.devices
// block on a compose service. Each named entry becomes an instance device whose
// keys are passed verbatim to Incus; the `type` key selects the device type.
func serviceExtraDevices(service types.ServiceConfig) ([]client.InstanceDevice, error) {
	var raw map[string]any
	ok, err := service.Extensions.Get("x-incus-compose", &raw)
	if !ok || err != nil {
		return nil, nil //nolint:nilerr // missing/malformed extension means no extra devices
	}

	devicesRaw, ok := raw["devices"].(map[string]any)
	if !ok || len(devicesRaw) == 0 {
		return nil, nil
	}

	devices := make([]client.InstanceDevice, 0, len(devicesRaw))
	// Sorted, so the NAT proxy picks the same static address on every run.
	for _, name := range slices.Sorted(maps.Keys(devicesRaw)) {
		cfgMap, ok := devicesRaw[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("x-incus-compose.devices: device %q must be a map", name)
		}

		ext := make(map[string]string, len(cfgMap))
		for k, v := range cfgMap {
			ext[k] = fmt.Sprint(v)
		}

		if ext["type"] == "" {
			return nil, fmt.Errorf("x-incus-compose.devices: device %q is missing 'type'", name)
		}

		cfg := client.InstanceDeviceConfig{
			DeviceType: ext["type"],
			Extensions: ext,
		}

		// Mirror the mount point into the typed config as well as Extensions.
		// devicePath() -- which decides whether a path an image declares as a
		// VOLUME is already covered by a device -- reads Config.Disk.Path and
		// Config.Tmpfs.Path, never Extensions. Leaving them empty made every
		// x-incus-compose disk invisible to that check, so prefetchVolumes()
		// created an auto-volume for an already-covered path and Incus then
		// rejected the instance with "More than one disk device uses the same
		// path" -- after `up --recreate` had already deleted the old instance.
		//
		// Rendering is unaffected: toDiskDevice()/toTmpfsDevice() apply
		// maps.Copy(device, Extensions) last, so Extensions still win with the
		// identical value.
		switch ext["type"] {
		case client.InstanceDeviceTypeDisk:
			cfg.Disk.Path = ext["path"]
		case client.InstanceDeviceTypeTmpfs:
			cfg.Tmpfs.Path = ext["path"]
		}

		devices = append(devices, client.InstanceDevice{Name: name, Config: cfg})
	}

	return devices, nil
}

// serviceExtraProfiles extracts the x-incus-compose.profiles list from a
// compose service. It becomes the instance's full Incus profile list - same
// semantics as `incus launch --profile`, so a list that omits "default"
// leaves the instance without it.
func serviceExtraProfiles(service types.ServiceConfig) ([]string, error) {
	var raw map[string]any
	ok, err := service.Extensions.Get("x-incus-compose", &raw)
	if !ok || err != nil {
		return nil, nil //nolint:nilerr // missing/malformed extension means no extra profiles
	}

	profilesRaw, ok := raw["profiles"].([]any)
	if !ok || len(profilesRaw) == 0 {
		return nil, nil
	}

	profiles := make([]string, 0, len(profilesRaw))
	for _, p := range profilesRaw {
		name, ok := p.(string)
		if !ok {
			return nil, fmt.Errorf("x-incus-compose.profiles: entry %v must be a string", p)
		}
		profiles = append(profiles, name)
	}

	return profiles, nil
}

// checkEntrypoint rejects a service whose entrypoint and command are both
// explicitly empty, which would leave nothing to exec.
func checkEntrypoint(service types.ServiceConfig) error {
	if service.Entrypoint == nil || len(service.Entrypoint)+len(service.Command) > 0 {
		return nil
	}

	return fmt.Errorf("service %q sets an empty entrypoint and no command, leaving nothing to run", service.Name)
}
