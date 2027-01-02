package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// networkLoadOptions converts up's network flags, where empty leaves the compose file's value.
func networkLoadOptions(driver, uplink string) []project.LoadOption {
	loadOpts := []project.LoadOption{}

	if driver != "" {
		loadOpts = append(loadOpts, project.LoadNetworkDriver(driver))
	}

	if uplink != "" {
		loadOpts = append(loadOpts, project.LoadNetworkUplink(uplink))
	}

	return loadOpts
}

func newUpCommand(g *globalFlags) *cli.Command {
	var recreate bool
	var noStart bool
	var timeout time.Duration
	var dependencyTimeout time.Duration
	var scales []string
	var pullPolicy string
	var build bool
	var builder string
	var noBuild bool
	var noDeps bool
	var detach bool
	var noHealthd bool
	var externalHealthd bool
	var healthdBinary string
	var healthdIncus string
	var healthdNetwork string
	var healthdScope string
	var noDNS bool
	var networkDriver string
	var networkUplink string
	var allowLocalStorage bool
	var removeOrphans bool
	var services []string

	return &cli.Command{
		Name:      "up",
		Usage:     "Create and start containers",
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:        "recreate",
				Usage:       "Recreate containers by deleting them first",
				Destination: &recreate,
			},
			&cli.BoolFlag{
				Name:        "no-start",
				Usage:       "Don't start containers after creating (implies --detach)",
				Destination: &noStart,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_NO_START"),
			},
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for stopping/starting a service",
				Value:       2 * time.Minute,
				Destination: &timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_TIMEOUT"),
			},
			&cli.DurationFlag{
				Name:        "dependency-timeout",
				Usage:       "Max time to wait for service_healthy depends_on (0 = no limit)",
				Value:       5 * time.Minute,
				Destination: &dependencyTimeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_DEPENDENCY_TIMEOUT"),
			},
			&cli.StringSliceFlag{
				Name:        "scale",
				Usage:       "Scale SERVICE to NUM instances (service=num)",
				Destination: &scales,
				Sources:     cli.EnvVars("INCUS_COMPOSE_SCALE"),
			},
			&cli.StringFlag{
				Name:        "pull",
				Usage:       `Pull image before running ("always"|"missing"|"never"|"policy")`,
				Value:       "policy",
				Destination: &pullPolicy,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_PULL"),
			},
			&cli.BoolFlag{
				Name:        "build",
				Usage:       "Build images before starting containers",
				Destination: &build,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_BUILD"),
			},
			&cli.StringFlag{
				Name:        "builder",
				Usage:       "Preferred builder, binary name or absolute path. Empty for auto-detect.",
				Destination: &builder,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_BUILDER"),
			},
			&cli.BoolFlag{
				Name:        "no-build",
				Usage:       "Do not build images even if missing",
				Destination: &noBuild,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_NO_BUILD"),
			},
			&cli.BoolFlag{
				Name:        "no-deps",
				Usage:       "Don't start linked services",
				Destination: &noDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_NO_DEPS"),
			},
			&cli.BoolFlag{
				Name:        "detach",
				Aliases:     []string{"d"},
				Usage:       "Detached mode: run containers in the background",
				Destination: &detach,
				Sources:     cli.EnvVars("INCUS_COMPOSE_UP_DETACH"),
			},
			&cli.BoolFlag{
				Name:        "no-healthd",
				Usage:       "Don't create healthd sidecar for healthchecks",
				Destination: &noHealthd,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NO_HEALTHD"),
			},
			&cli.BoolFlag{
				Name:        "external-healthd",
				Usage:       "Use healthd but do not try to create or lookup it",
				Destination: &externalHealthd,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXTERNAL_HEALTHD"),
			},
			&cli.StringFlag{
				Name:        "healthd-binary",
				Usage:       "Path to local ic-healthd binary (uses images:alpine/edge instead of OCI image)",
				Destination: &healthdBinary,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_BINARY"),
			},
			&cli.StringFlag{
				Name:        "healthd-incus",
				Usage:       `Connection URL of the incus to connect to from inside the sidecar. Empty = detect the ip from the bridge we are connected too`,
				Destination: &healthdIncus,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_INCUS"),
			},
			&cli.StringFlag{
				Name:        "healthd-network",
				Usage:       "Incus bridge for healthd to use (default: the network of the project it runs in)",
				Destination: &healthdNetwork,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_NETWORK"),
			},
			&cli.StringFlag{
				Name:        "healthd-scope",
				Usage:       "Which healthd watches this project: `global` (shared, in its own project) or `project` (a sidecar of its own); loses to a scope the project already carries",
				Destination: &healthdScope,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_SCOPE"),
			},
			&cli.BoolFlag{
				Name:        "no-dns",
				Usage:       "Don't start or configure DNS for the project",
				Destination: &noDNS,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NO_DNS", "INCUS_COMPOSE_DISABLE_DNS"),
			},
			&cli.StringFlag{
				Name:        "network-driver",
				Usage:       `Network driver to use: "auto" (default), "ovn", or "bridge"`,
				Destination: &networkDriver,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NETWORK_DRIVER"),
				Validator: func(v string) error {
					if v == "" {
						return nil
					}
					switch v {
					case "auto", "ovn", "bridge":
						return nil
					default:
						return fmt.Errorf("invalid network-driver %q: must be auto, ovn, or bridge", v)
					}
				},
			},
			&cli.StringFlag{
				Name:        "network-uplink",
				Usage:       `Uplink network for OVN networks (e.g. "incusbr0")`,
				Destination: &networkUplink,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NETWORK_UPLINK"),
			},
			&cli.BoolFlag{
				Name:        "allow-local-storage",
				Usage:       `Allow multi-replica deployments on a cluster even when the storage pool is not shared`,
				Destination: &allowLocalStorage,
				Sources:     cli.EnvVars("INCUS_COMPOSE_ALLOW_LOCAL_STORAGE"),
			},
			&cli.BoolFlag{
				Name:        "remove-orphans",
				Usage:       "Remove containers for services not defined in the Compose file",
				Destination: &removeOrphans,
				Sources:     cli.EnvVars("INCUS_COMPOSE_REMOVE_ORPHANS"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			scale, err := parseScale(scales)
			if err != nil {
				return err
			}

			noColor := noColor(ctx)

			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}
			if err := globalClient.Connect(); err != nil {
				return err
			}

			loadOpts := append(buildLoadOptions(ctx, g), networkLoadOptions(networkDriver, networkUplink)...)
			p, err := project.New().Load(ctx, loadOpts...)
			if err != nil {
				globalClient.LogError("Loading the project", "error", err)
				return errLogged.Wrap(err)
			}

			for _, s := range slices.Concat(services, slices.Sorted(maps.Keys(scale))) {
				_, ok := p.Services[s]
				if !ok {
					err := client.ErrNotFound.WithKindName(client.KindInstance, s)
					globalClient.LogError("Service not found", "service", s)
					return errLogged.Wrap(err)
				}
			}

			if externalHealthd {
				p.ClientConfig.Healthd.External = true
			}
			// Before anything reads it: a --recreate runs down first, which
			// removes the DNS wiring unless DNS is off.
			if !noDNS && !p.ClientConfig.DNS.Disabled && globalClient.Restricted() {
				globalClient.LogWarn(restrictedDNSWarning)
				p.ClientConfig.DNS.Disabled = true
			}
			if allowLocalStorage {
				p.ClientConfig.AllowLocalStorage = true
			}

			c, err := globalClient.EnsureProject(
				p.Name,
				client.EnsureProjectWithCreate(),
				client.EnsureProjectWithConfig(p.ClientConfig.XIncus),
				client.EnsureProjectWithNetworkDriver(p.ClientConfig.Network.Driver),
			)
			if err != nil {
				globalClient.LogError("Getting the incus project", "error", err)
				return errLogged.Wrap(err)
			}
			defer c.WarnError(c.Done, "Failure during Client.Done()")

			// Persist the resolved pool so down finds volumes without --storage-pool.
			err = globalClient.UpdateProjectConfig(p.Name, map[string]string{
				storagePoolKey: c.Config().DefaultStoragePool,
			})
			if err != nil {
				globalClient.LogWarn("Persisting the storage pool", "error", err)
			}

			err = c.Open()
			if err != nil {
				globalClient.LogError("Opening the project client", "error", err)
				return errLogged.Wrap(err)
			}

			c.LogDebug("Running on network type", "type", c.NetworkType())

			// The recreate client has own errors it ignores and it registers
			// its own hooks (DNSWatcher).
			rc := c.Clone()

			// Cloned here, before progress and the DNS watcher attach to c:
			// Clone copies hooks, and pull attaches the progress renderer
			// itself, so cloning later would report every pull action twice.
			// Its resource cache stays separate, so the instances pull builds
			// before DNS defaults are set do not shadow the ensure's.
			pullC := c.Clone()

			// We start all resources, just ignore that warning but let progress know them (so add before - LIFO - progress runs before).
			c.IgnoreError(client.ActionStart, client.ErrRunning)
			c.IgnoreError(client.ActionStop, client.ErrNotRunning)

			// Register the DNS Watcher after the progress renderer so progress waits for the dns changes.
			err = c.RegisterDNSWatcher()
			if err != nil {
				globalClient.LogError("Registering the DNS watcher", "project", p.Name, "error", err)
				return errLogged.Wrap(err)
			}

			usesHealthd := !noHealthd
			if usesHealthd && !healthdInUseByProject(globalClient, p) {
				usesHealthd = false
			}

			buildMode := client.BuildAuto
			if build {
				buildMode = client.BuildForce
			} else if noBuild {
				buildMode = client.BuildNever
			}
			buildInfo := client.BuildInfo{
				Mode:             buildMode,
				PreferredBuilder: builder,
			}

			runOptions := []client.Option{client.OptionTimeout(timeout)}
			if !p.ClientConfig.Healthd.External && !usesHealthd {
				runOptions = append(runOptions, client.OptionNoHealthd())
			}

			if p.ClientConfig.Healthd.External {
				runOptions = append(runOptions, client.OptionExternalHealthd())
			}

			args := filterResourcesArgs{
				OnlyServices:     services,
				WithDependencies: !noDeps,
				Reverse:          recreate,
			}

			// "missing" and the legacy "policy" are the default, as is anything unknown.
			pullMode := client.PullMissing
			switch pullPolicy {
			case "always":
				pullMode = client.PullAlways
			case "never":
				pullMode = client.PullNever
			}

			var progress *progressRenderer
			if !g.Debug {
				progress = newProgressRenderer(cmd.Root().ErrWriter, progressMode(ctx), noColor, "up")
				progress.Start(ctx, c)
				defer progress.Stop(c)
			}

			// The ensure below carries no pull mode, so this is where --pull
			// lands. Built images stay with builtServices, healthd with healthdUp.
			err = pull(ctx, p, pullC, pullArgs{
				Services:        services,
				WithDeps:        !noDeps,
				IgnoreBuildable: true,
				Pull:            pullMode,
				Scale:           scale,
				Workers:         g.Workers,
				Debug:           g.Debug,
				Writer:          cmd.Root().ErrWriter,
				Progress:        progress,
			})
			if err != nil {
				return err
			}

			// A rebuilt image only reaches an instance created from it again.
			downServices, downNoDeps := services, noDeps
			if !recreate && buildMode == client.BuildForce {
				downServices = builtServices(p, args)
				downNoDeps = true
				recreate = len(downServices) > 0
				c.LogDebug("Recreating built services", "services", downServices)
			}

			if recreate {
				err = down(ctx, p, rc, downArgs{
					Project:       false,
					Volumes:       false,
					Images:        false,
					Timeout:       timeout,
					NoDeps:        downNoDeps,
					NoNetworks:    len(downServices) != 0,
					Services:      downServices,
					Workers:       g.Workers,
					Debug:         g.Debug,
					Scale:         scale,
					Writer:        cmd.Root().ErrWriter,
					Reverse:       true,
					NoHealthd:     !usesHealthd,
					RemoveOrphans: removeOrphans,

					// A delete that failed here must not look like success: the
					// ensure below would accept the surviving instance and exit 0.
					ReportErrors: true,
					Progress:     progress,
				})
				if err != nil {
					return err
				}
			}

			if usesHealthd && !p.ClientConfig.Healthd.External {
				err = healthdUp(ctx, p, c, healthdUpArgs{
					Binary:   healthdBinary,
					Image:    healthdImage(),
					Incus:    healthdIncus,
					Network:  healthdNetwork,
					Scope:    healthdScope,
					Pull:     pullPolicy,
					Timeout:  timeout,
					Workers:  g.Workers,
					Debug:    g.Debug,
					Trace:    g.Trace,
					Writer:   cmd.Root().ErrWriter,
					Progress: progress,
				})
				if err != nil {
					return err
				}
			}

			// Only now, after the --recreate down: that one deletes the
			// project's networks, so it has to take the DNS sidecar and wiring
			// attached to them down too, or the delete fails with "in use".
			var dnsConfigs map[string]string
			var dnsSubject string
			if noDNS {
				p.ClientConfig.DNS.Disabled = true
			}

			usesDNS := !p.ClientConfig.DNS.Disabled
			if usesDNS {
				err = dnsUp(ctx, p, c, dnsUpArgs{
					Image:    dnsImage(),
					Pull:     pullPolicy,
					Timeout:  timeout,
					Workers:  g.Workers,
					Debug:    g.Debug,
					Trace:    g.Trace,
					Writer:   cmd.Root().ErrWriter,
					Progress: progress,
				})
				if err != nil {
					return err
				}

				dnsAddrs, err := resolveDNSIPs(ctx, c, timeout)
				if err != nil {
					c.LogError("Getting dns daemon IP", "error", err)
					return errLogged.Wrap(err)
				}
				dnsIP := dnsAddrs[0].String()
				dnsSubject = formatHostCIDRs(dnsAddrs)

				zone := p.ClientConfig.DNS.Zone
				if zone == "" {
					pConfig, pErr := c.Global().ProjectConfig(p.Name)
					if pErr == nil && pConfig[shared.DNSZoneKey] != "" {
						zone = pConfig[shared.DNSZoneKey]
					} else {
						zone = p.Name + "." + project.DefaultDNSZoneSuffix
					}
				}
				dnsProjectConfig := map[string]string{shared.DNSZoneKey: zone}
				if p.ClientConfig.DNS.Transfer || len(p.ClientConfig.DNS.AllowTransfer) > 0 {
					dnsProjectConfig[shared.DNSTransferKey] = "true"
				}
				err = c.Global().UpdateProjectConfig(p.Name, dnsProjectConfig)
				if err != nil {
					c.LogError("Updating project dns zone", "error", err)
					return errLogged.Wrap(err)
				}

				dnsConfigs = map[string]string{
					"oci.dns.nameservers": dnsIP,
					"oci.dns.search":      strings.TrimSuffix(zone, "."),
				}

				if p.InstanceDefaults == nil {
					p.InstanceDefaults = map[string]string{}
				}
				maps.Copy(p.InstanceDefaults, dnsConfigs)
			}

			// Sidecar images carry a HEALTHCHECK on /ready, but with --no-healthd
			// nothing executes it, so up waits for readiness itself. Every sidecar
			// brought up above is checked through the same wait.
			if usesHealthd && !p.ClientConfig.Healthd.External {
				hc, _, herr := healthdClient(p, c)
				if herr != nil {
					c.LogError("Finding healthd", "error", herr)
					return errLogged.Wrap(herr)
				}
				if hc != c {
					if herr = hc.Open(); herr != nil {
						c.LogError("Opening the healthd project", "error", herr)
						return errLogged.Wrap(herr)
					}
					defer hc.WarnError(hc.Done, "Failure during Client.Done()")
				}
				name, herr := hc.FindHealthd()
				if herr != nil {
					c.LogError("Finding healthd", "error", herr)
					return errLogged.Wrap(herr)
				}
				err = waitSidecarReady(ctx, timeout, name, hc.IncusProject(), 9153, os.Getenv("INCUS_COMPOSE_HEALTHD_HTTP_TOKEN"))
				if err != nil {
					c.LogError("Waiting for healthd to be ready", "error", err)
					return errLogged.Wrap(err)
				}
			}
			if usesDNS {
				name, proj, derr := findDNS(ctx, c)
				if derr != nil {
					c.LogError("Finding the dns daemon", "error", derr)
					return errLogged.Wrap(derr)
				}
				err = waitSidecarReady(ctx, timeout, name, proj, 9153, os.Getenv("INCUS_COMPOSE_DNS_HTTP_TOKEN"))
				if err != nil {
					c.LogError("Waiting for the dns daemon to be ready", "error", err)
					return errLogged.Wrap(err)
				}
			}

			resources, err := p.Resources(ctx, c, project.ResourcesScale(scale), project.ResourcesRemoveSurplus())
			if err != nil {
				c.LogError("Getting project resources in reCreate", "error", err)
				return errLogged.Wrap(err)
			}

			order, err := p.ServiceOrder(false)
			if err != nil {
				c.LogError("Getting the service dependency order", "error", err)
				return errLogged.Wrap(err)
			}

			myResources := filterResources(p, resources, args)

			stack := client.NewStack(c, client.StackWorkers(g.Workers), client.StackFailFast())
			stack.AddOrdered(order, myResources)

			c.LogDebug("Ensure", "resources", stack.All())

			startOptions := append(append([]client.Option{}, runOptions...), client.OptionCreate())
			if buildInfo.Mode != client.BuildAuto || buildInfo.PreferredBuilder != "" {
				startOptions = append(startOptions, client.OptionBuild(buildInfo))
			}
			startOptions = append(startOptions, client.OptionDependencyTimeout(dependencyTimeout))

			err = stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, startOptions...)
			if err != nil {
				c.LogError("Ensuring resources", "error", err)
				return errLogged.Wrap(err)
			}

			orphans, err := findOrphanInstances(ctx, c, resources)
			if err != nil {
				c.LogWarn("Listing orphaned instances", "error", err)
			} else if len(orphans) > 0 {
				if removeOrphans {
					err = removeOrphanInstances(ctx, c, orphans, g.Workers, timeout)
					if err != nil {
						c.LogError("Removing orphaned instances", "error", err)
						return errLogged.Wrap(err)
					}
				} else {
					orphanNames := make([]string, len(orphans))
					for i, o := range orphans {
						orphanNames[i] = o.Name
					}
					c.LogWarn(
						fmt.Sprintf("Found orphan instances (%s) for this project. If you removed or renamed this service in your compose file, you can run this command with the --remove-orphans flag to clean it up.", strings.Join(orphanNames, ", ")),
						"orphans", orphanNames,
					)
				}
			}

			// A replaced image only reaches an instance created from it again,
			// so the ones the ensure above found on the previous fingerprint are
			// torn down and made from the new one, as are the ones created from
			// an older service config. Not gated on the pull policy: compose's
			// `up` recreates a container whose image changed, whatever changed
			// it, `pull` included (#271). An instance with an image override in
			// force is the exception: something outside the compose file moved
			// it to another image on purpose.
			stale := staleInstances(myResources)
			if len(stale) > 0 {
				c.LogDebug("Recreating outdated instances", "instances", stale)

				myResources, stack, err = recreateStaleInstances(ctx, p, c, recreateStaleArgs{
					Stale:        stale,
					Scale:        scale,
					FilterArgs:   args,
					Order:        order,
					Workers:      g.Workers,
					Timeout:      timeout,
					StartUpdated: !noStart,
					StartOptions: startOptions,
					BackfillDNS:  len(dnsConfigs) > 0,
					Pull:         pullMode,
				})
				if err != nil {
					return err
				}
			}

			if len(dnsConfigs) > 0 {
				for _, res := range myResources {
					for _, r := range res {
						inst, ok := r.(*client.Instance)
						if ok && inst.IsEnsured() {
							err = backfillDNSConfigs(ctx, inst)
							if err != nil {
								c.LogError("Adding DNS configs to instance", "instance", inst.Name(), "error", err)
								return errLogged.Wrap(err)
							}
						}
					}
				}
			}

			stampDNSACLSubject(myResources, dnsSubject)

			// Start
			startFilter := func(r client.Resource) bool {
				if noStart && r.Kind() == client.KindInstance {
					return false
				}

				return r.IsEnsured()
			}

			err = stack.ForActionF(client.ActionStart, startFilter).Run(ctx, client.ActionStart, startOptions...)
			if err != nil {
				c.LogError("Starting resources", "error", err)
				return errLogged.Wrap(err)
			}

			// Nothing was started, so there is nothing to stream logs from.
			if detach || noStart {
				_ = c.Done()
				return nil
			}

			// Stop rendering progress before streaming logs; it is idempotent so
			// the deferred call above becomes a no-op.
			if progress != nil {
				progress.Stop(c)
			}

			logsCtx, stopNotify := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stopNotify()

			_ = logs(logsCtx, c, logsArgs{
				Instances: projectInstances(ctx, c, p, slices.Sorted(maps.Keys(myResources))...),
				Follow:    true,
				Writer:    cmd.Root().Writer,
			})

			// The interrupt that ended the log stream should stop the
			// services but preserve instances, volumes and networks,
			// matching the behavior of `docker compose up` on Ctrl-C.
			return stop(ctx, p, rc, stopArgs{
				Timeout:  timeout,
				NoDeps:   noDeps,
				Services: services,
				Workers:  g.Workers,
				Debug:    g.Debug,
				Scale:    scale,
				Writer:   cmd.Root().ErrWriter,
				Reverse:  true,
			})
		},
	}
}

// builtServices returns the in-scope services whose image comes from a build
// config, sorted. A service that only consumes such an image is in there too.
func builtServices(p *project.Project, args filterResourcesArgs) []string {
	// filterResources selects by service name; the resources are just payload.
	scope := map[string][]client.Resource{}
	for name := range p.Services {
		scope[name] = nil
	}

	images := map[string]bool{}
	for _, s := range p.Services {
		if s.Build != nil && s.Image != "" {
			images[s.Image] = true
		}
	}

	services := []string{}
	for name := range filterResources(p, scope, args) {
		s := p.Services[name]
		if s.Build != nil || images[s.Image] {
			services = append(services, name)
		}
	}
	slices.Sort(services)

	return services
}

// staleInstances returns the ensured instances created from an older service
// config or from an image other than the one their service's image now resolves
// to in the project, unless an image override is in force, sorted by Incus
// name.
func staleInstances(resources map[string][]client.Resource) []client.Resource {
	stale := []client.Resource{}

	for _, res := range resources {
		var image *client.Image
		for _, r := range res {
			i, ok := r.(*client.Image)
			if ok {
				image = i
				break
			}
		}

		if image == nil {
			continue
		}

		for _, r := range res {
			instance, ok := r.(*client.Instance)
			if !ok {
				continue
			}

			// Nil for one the ensure just created, which already runs the new image.
			info := instance.State().IncusInstance
			if info == nil {
				continue
			}

			// An updater that moved the instance off its service's image, and
			// said so, is not undone: #271 is about a change to the image the
			// compose file names, and this instance deliberately runs another.
			overridden := client.ImageOverridden(info.Config, image.IncusName())
			if instance.ConfigChanged() || (!overridden && imageChanged(info.Config["volatile.base_image"], image.State().IncusAlias)) {
				stale = append(stale, instance)
			}
		}
	}

	slices.SortFunc(stale, func(a, b client.Resource) int {
		return strings.Compare(a.IncusName(), b.IncusName())
	})

	return stale
}

// imageChanged reports whether the project alias differs from the image the
// instance runs today.
func imageChanged(baseImage string, alias *incusApi.ImageAliasesEntry) bool {
	return alias != nil && alias.Target != "" && alias.Target != baseImage
}

// parseScale parses replica counts of the form "service=num".
func parseScale(values []string) (map[string]int, error) {
	scale := map[string]int{}
	for _, value := range values {
		service, replicas, ok := strings.Cut(value, "=")
		if !ok || service == "" {
			return nil, fmt.Errorf("invalid scale %q: must be SERVICE=NUM", value)
		}

		n, err := strconv.Atoi(replicas)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid scale %q: the replica count must be a non-negative integer", value)
		}

		scale[service] = n
	}

	return scale, nil
}

type recreateStaleArgs struct {
	Stale        []client.Resource
	Scale        map[string]int
	FilterArgs   filterResourcesArgs
	Order        []string
	Workers      int
	Timeout      time.Duration
	StartUpdated bool
	StartOptions []client.Option
	BackfillDNS  bool
	Pull         client.PullMode
}

type staleBatch struct {
	service       string
	instances     []client.Resource
	delay         time.Duration
	failureAction string
	startInBatch  bool
}

// buildStaleBatches groups stale instances into recreate batches: services with
// deploy.update_config are split into batches of size parallelism, while all
// other stale instances are recreated together in a single batch.
func buildStaleBatches(p *project.Project, c *client.Client, stale []client.Resource, order []string) []staleBatch {
	byService := map[string][]client.Resource{}
	var unbatched []client.Resource

	for _, r := range stale {
		inst, ok := r.(*client.Instance)
		if !ok {
			continue
		}
		svc, hasSvc := p.Services[inst.Config.ServiceName]
		if hasSvc && svc.Deploy != nil && svc.Deploy.UpdateConfig != nil {
			byService[inst.Config.ServiceName] = append(byService[inst.Config.ServiceName], inst)
		} else {
			unbatched = append(unbatched, inst)
		}
	}

	var batches []staleBatch
	if len(unbatched) > 0 {
		batches = append(batches, staleBatch{
			instances:     unbatched,
			failureAction: "pause",
		})
	}

	for _, svcName := range order {
		svcStale := byService[svcName]
		if len(svcStale) == 0 {
			continue
		}

		uc := p.Services[svcName].Deploy.UpdateConfig
		if uc.Order == "start-first" && c != nil {
			c.LogWarn(
				"deploy.update_config.order: start-first is not supported for in-place instance recreation; using stop-first",
				"service", svcName,
			)
		}

		failureAction := "pause"
		if uc.FailureAction != "" {
			failureAction = uc.FailureAction
		}

		chunks := batchStaleInstances(svcStale, uc.Parallelism)
		for idx, chunk := range chunks {
			var delay time.Duration
			if idx < len(chunks)-1 {
				delay = time.Duration(uc.Delay)
			}
			batches = append(batches, staleBatch{
				service:       svcName,
				instances:     chunk,
				delay:         delay,
				failureAction: failureAction,
				startInBatch:  true,
			})
		}
	}

	return batches
}

// batchStaleInstances splits a service's stale instances into batches of size
// parallelism (1 when parallelism is nil, or a single batch when *parallelism == 0).
func batchStaleInstances(instances []client.Resource, parallelism *uint64) [][]client.Resource {
	if len(instances) == 0 {
		return nil
	}

	batchSize := 1
	if parallelism != nil {
		if *parallelism == 0 || int(*parallelism) >= len(instances) {
			return [][]client.Resource{instances}
		}
		batchSize = int(*parallelism)
	}

	var batches [][]client.Resource
	for i := 0; i < len(instances); i += batchSize {
		end := min(i+batchSize, len(instances))
		batches = append(batches, instances[i:end])
	}

	return batches
}

// recreateStaleInstances tears down and recreates outdated instances, honoring
// deploy.update_config batching when configured.
func recreateStaleInstances(ctx context.Context, p *project.Project, c *client.Client, args recreateStaleArgs) (map[string][]client.Resource, *client.Stack, error) {
	var myResources map[string][]client.Resource
	var stack *client.Stack

	for _, batch := range buildStaleBatches(p, c, args.Stale, args.Order) {
		batchNames := make(map[string]bool, len(batch.instances))
		for _, r := range batch.instances {
			batchNames[r.IncusName()] = true
		}

		// Read before the delete, which takes the overrides with the instances,
		// and ensured before it, so an override image that cannot be had fails
		// the batch while its instances still run.
		overrides, err := ensureImageOverrides(ctx, c, batch.instances, args.Pull)
		if err != nil {
			if batch.failureAction == "continue" {
				c.LogWarn("Rolling update failed ensuring image overrides, continuing", "service", batch.service, "error", err)
				continue
			}
			c.LogError("Ensuring image overrides", "error", err)
			return nil, nil, errLogged.Wrap(err)
		}

		// The image the stale instance ran goes with it. Delete removes what
		// the alias points at now, which a pull may already have moved to the
		// new image, so take it only when the target is still the one this
		// instance ran. Ensure without create only reads, and Delete no-ops
		// on an image that was never ensured.
		var oldImages []client.Resource
		if c.IncusProject() != incusApi.ProjectDefaultName && c.FeaturesImages() {
			for _, r := range batch.instances {
				inst, ok := r.(*client.Instance)
				if !ok {
					continue
				}

				info := inst.State().IncusInstance
				if info == nil {
					continue
				}

				alias := info.Config["user.image_alias"]
				base := info.Config["volatile.base_image"]
				if alias == "" || base == "" {
					continue
				}

				res, err := c.Resource(client.KindImage, alias, &client.ImageConfig{})
				if err != nil {
					c.LogWarn("Preparing the replaced image", "image", alias, "error", err)
					continue
				}

				img, ok := res.(*client.Image)
				if !ok {
					continue
				}

				// Not old when the recreate runs the same image again: the
				// ensure after the delete needs it ensured, and deleting it
				// would break the recreate. An override in force is what the
				// instance runs instead of its service's image.
				willRun := inst.Config.Image
				if ov, ok := overrides[inst.IncusName()]; ok {
					willRun = ov
				}

				cur, err := c.Resource(client.KindImage, willRun, nil)
				if err != nil || cur.IncusName() == img.IncusName() {
					continue
				}

				err = img.Ensure(ctx)
				if err != nil {
					c.LogWarn("Reading the replaced image", "image", alias, "error", err)
					continue
				}

				if img.State().IncusAlias == nil || img.State().IncusAlias.Target != base {
					continue
				}

				// A tag and a digest pinning the same image get different aliases
				// but resolve to one fingerprint. Delete removes by fingerprint,
				// so the old alias goes only when the new image is a different one.
				curImg, ok := cur.(*client.Image)
				if ok {
					err = curImg.Ensure(ctx)
					if err == nil && curImg.State().IncusAlias != nil && curImg.State().IncusAlias.Target == base {
						continue
					}
				}

				oldImages = append(oldImages, img)
			}
		}

		downStack := client.NewStack(c, client.StackSortDescending(), client.StackWorkers(args.Workers))
		downStack.Add(batch.instances...)
		downStack.Add(oldImages...)

		err = downStack.ForAction(client.ActionStop).Run(ctx, client.ActionStop, client.OptionTimeout(args.Timeout))
		if err != nil {
			if batch.failureAction == "continue" {
				c.LogWarn("Rolling update failed stopping batch, continuing", "service", batch.service, "error", err)
				continue
			}
			c.LogError("Stopping outdated instances", "error", err)
			return nil, nil, errLogged.Wrap(err)
		}

		err = downStack.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete, client.OptionTimeout(args.Timeout))
		if err != nil {
			if batch.failureAction == "continue" {
				c.LogWarn("Rolling update failed deleting batch, continuing", "service", batch.service, "error", err)
				continue
			}
			c.LogError("Deleting outdated instances", "error", err)
			return nil, nil, errLogged.Wrap(err)
		}

		// Delete drops them from the client, so Start below runs on
		// the resources this rebuild registers rather than the dead ones.
		resources, err := p.Resources(ctx, c, project.ResourcesScale(args.Scale), project.ResourcesRemoveSurplus())
		if err != nil {
			c.LogError("Getting project resources after the teardown", "error", err)
			return nil, nil, errLogged.Wrap(err)
		}

		myResources = filterResources(p, resources, args.FilterArgs)

		for name, image := range overrides {
			// Missing when the new file no longer has the instance, e.g. scaled down.
			r, err := c.Resource(client.KindInstance, name, nil)
			if err != nil {
				continue
			}

			inst, ok := r.(*client.Instance)
			if !ok {
				continue
			}

			c.LogInfo("Recreating on its image override", "instance", inst.Name(), "image", image)
			inst.Config.ImageOverride = image
		}

		stack = client.NewStack(c, client.StackWorkers(args.Workers), client.StackFailFast())
		stack.AddOrdered(args.Order, myResources)

		inBatch := func(r client.Resource) bool {
			return batchNames[r.IncusName()]
		}

		err = stack.ForActionF(client.ActionEnsure, inBatch).Run(ctx, client.ActionEnsure, args.StartOptions...)
		if err != nil {
			if batch.failureAction == "continue" {
				c.LogWarn("Rolling update failed ensuring batch, continuing", "service", batch.service, "error", err)
				continue
			}
			c.LogError("Ensuring the recreated instances", "error", err)
			return nil, nil, errLogged.Wrap(err)
		}

		if batch.startInBatch && args.StartUpdated {
			if args.BackfillDNS {
				for _, r := range myResources[batch.service] {
					inst, ok := r.(*client.Instance)
					if ok && batchNames[inst.IncusName()] && inst.IsEnsured() {
						err = backfillDNSConfigs(ctx, inst)
						if err != nil {
							c.LogError("Adding DNS configs to instance", "instance", inst.Name(), "error", err)
							return nil, nil, errLogged.Wrap(err)
						}
					}
				}
			}

			err = stack.ForActionF(client.ActionStart, inBatch).Run(ctx, client.ActionStart, args.StartOptions...)
			if err != nil {
				if batch.failureAction == "continue" {
					c.LogWarn("Rolling update failed starting batch, continuing", "service", batch.service, "error", err)
					continue
				}
				c.LogError("Starting recreated instances", "service", batch.service, "error", err)
				return nil, nil, errLogged.Wrap(err)
			}
		}

		if batch.delay > 0 {
			t := time.NewTimer(batch.delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, nil, ctx.Err()
			case <-t.C:
			}
		}
	}

	return myResources, stack, nil
}

// ensureImageOverrides ensures the image of every override in force among
// stale instances, and answers those images by instance Incus name.
func ensureImageOverrides(ctx context.Context, c *client.Client, instances []client.Resource, pull client.PullMode) (map[string]string, error) {
	overrides := map[string]string{}

	for _, r := range instances {
		inst, ok := r.(*client.Instance)
		if !ok {
			continue
		}

		config := inst.State().IncusInstance.Config
		if config[client.ImageOverrideKey] == "" {
			continue
		}

		res, err := c.Resource(client.KindImage, inst.Config.Image, nil)
		if err != nil {
			return nil, err
		}

		service, ok := res.(*client.Image)
		if !ok {
			return nil, client.ErrUnknown.WithResource(res)
		}

		if !client.ImageOverridden(config, service.IncusName()) {
			continue
		}

		image, err := c.Resource(client.KindImage, config[client.ImageOverrideKey], &client.ImageConfig{Platform: service.Config.Platform})
		if err != nil {
			return nil, fmt.Errorf("image override of %s: %w", inst.Name(), err)
		}

		stack := client.NewStack(c)
		stack.Add(image)

		// The pull mode reaches an image only through its ensure here: up's
		// pull step covers the service images, not an override.
		err = stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, client.OptionCreate(), client.OptionPullMode(pull))
		if err != nil {
			return nil, fmt.Errorf("image override of %s, unset %s to recreate it on its service's image: %w", inst.Name(), client.ImageOverrideKey, err)
		}

		overrides[inst.IncusName()] = config[client.ImageOverrideKey]
	}

	return overrides, nil
}
