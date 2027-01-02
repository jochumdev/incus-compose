package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

type downArgs struct {
	Project       bool
	Volumes       bool
	Images        bool
	Timeout       time.Duration
	NoDeps        bool
	NoNetworks    bool
	Services      []string
	Workers       int
	Debug         bool
	Scale         map[string]int
	Writer        io.Writer
	Reverse       bool
	NoHealthd     bool
	NoDNS         bool
	RemoveOrphans bool

	// ReportErrors makes down return a teardown failure instead of only logging
	// it. `up --recreate` sets it, because it calls down() before the ensure
	// phase and a delete that silently failed leaves that ensure accepting the
	// surviving instance — a recreate that exits 0 and changes nothing. A plain
	// `down` stays best-effort.
	ReportErrors bool
	Progress     *progressRenderer
}

// down stops and removes the project's resources.
func down(ctx context.Context, p *project.Project, c *client.Client, args downArgs) error {
	noColor := noColor(ctx)

	// We stop all resources, just ignore that warning but let progress know them (so add before - LIFO - progress runs before).
	c.IgnoreError(client.ActionStop, client.ErrNotEnsured)
	c.IgnoreError(client.ActionStop, client.ErrNotRunning)
	c.IgnoreError(client.ActionEnsure, client.ErrNotFound)
	c.IgnoreError(client.ActionDelete, client.ErrNotEnsured)
	c.IgnoreError(client.ActionDelete, client.ErrNotFound)

	// Replicas of a service share one volume, so all but the last delete says this.
	c.IgnoreError(client.ActionDelete, client.ErrVolumeInUse)

	if args.Progress != nil {
		args.Progress.Attach(c)
	} else if !args.Debug {
		progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor, "down")
		progress.Start(ctx, c)
		defer progress.Stop(c)
	}

	// Register the DNS Watcher after the progress renderer so progress waits for the dns changes.
	if err := c.RegisterDNSWatcher(); err != nil {
		c.LogError("Registering the DNS watcher", "project", p.Name, "error", err)
		return errLogged.Wrap(err)
	}

	resources, err := p.Resources(ctx, c, project.ResourcesScale(args.Scale), project.ResourcesNoPlacement())
	if err != nil {
		c.LogError("Getting project resources in reCreate", "error", err)
		return errLogged.Wrap(err)
	}

	filterArgs := filterResourcesArgs{
		OnlyServices:     args.Services,
		WithDependencies: !args.NoDeps,
		Reverse:          args.Reverse,
	}

	if !args.Volumes && !args.Project {
		filterArgs.ExcludeKinds = append(filterArgs.ExcludeKinds, client.KindStorageVolume)
	}

	// Do not delete networks when we are not deleting all other resources.
	if len(args.Services) > 0 || args.NoNetworks {
		filterArgs.ExcludeKinds = append(filterArgs.ExcludeKinds, client.KindNetwork)
	}

	if !args.Images {
		filterArgs.ExcludeKinds = append(filterArgs.ExcludeKinds, client.KindImage)
	}

	order, err := p.ServiceOrder(args.Reverse)
	if err != nil {
		c.LogError("Getting the service dependency order", "error", err)
		return errLogged.Wrap(err)
	}

	myResources := filterResources(p, resources, filterArgs)

	var stack *client.Stack
	if args.Reverse {
		stack = client.NewStack(c, client.StackSortDescending(), client.StackWorkers(args.Workers))
	} else {
		stack = client.NewStack(c, client.StackWorkers(args.Workers))
	}
	stack.AddOrdered(order, myResources)

	// Only a sidecar this project owns comes down with it.
	if len(args.Services) == 0 && !args.NoHealthd {
		hc, h, err := healthdResolve(p, c)
		if err == nil && hc.IncusProject() == c.IncusProject() {
			stack.Add(h)
		}
	}

	if len(args.Services) == 0 && !args.NoDNS {
		dc, d, err := dnsResolve(p, c)
		if err == nil && dc.IncusProject() == c.IncusProject() {
			stack.Add(d)
		}
	}

	if args.RemoveOrphans {
		orphans, err := findOrphanInstances(ctx, c, resources)
		if err != nil {
			c.LogWarn("Listing orphaned instances", "error", err)
		} else if len(orphans) > 0 {
			orphanRes, err := orphanResources(c, orphans)
			if err != nil {
				c.LogWarn("Preparing orphaned instances", "error", err)
			} else {
				stack.Add(orphanRes...)
			}
		}
	}

	if err := stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure); err != nil {
		c.LogWarn("Getting resources", "error", err)
	}

	// An old tag leaves the image an instance ran behind the compose-file
	// ones. Delete no-ops on an unensured image and Ensure without create
	// only reads, so each is fetched by the alias the instance carries
	// before joining the stack.
	if args.Images && !args.Project && c.IncusProject() != incusApi.ProjectDefaultName && c.FeaturesImages() {
		var images []client.Resource
		for _, r := range stack.All() {
			inst, ok := r.(*client.Instance)
			if !ok {
				continue
			}

			info := inst.State().IncusInstance
			if info == nil {
				continue
			}

			alias := info.Config["user.image_alias"]
			if alias == "" {
				continue
			}

			res, err := c.Resource(client.KindImage, alias, &client.ImageConfig{})
			if err != nil {
				c.LogWarn("Preparing instance image", "image", alias, "error", err)
				continue
			}

			img, ok := res.(*client.Image)
			if !ok {
				continue
			}

			err = img.Ensure(ctx)
			if err != nil {
				c.LogWarn("Reading instance image", "image", alias, "error", err)
				continue
			}

			images = append(images, img)
		}

		stack.Add(images...)
	}

	runOpts := []client.Option{
		client.OptionForce(),
		client.OptionTimeout(args.Timeout),
	}

	// An instance brings its own volumes up, so it takes them down as well.
	if args.Volumes || args.Project {
		runOpts = append(runOpts, client.OptionVolumes())
	}

	if !p.ClientConfig.Healthd.External || args.NoHealthd {
		runOpts = append(runOpts, client.OptionNoHealthd())
	}

	errStop := stack.ForAction(client.ActionStop).Run(ctx, client.ActionStop, runOpts...)
	if errStop != nil {
		c.LogWarn("Stopping resources", "error", errStop)
	}

	// Before the networks go: the resolver's peer and ACL reference them, so
	// they have to be removed first or the delete fails with "in use".
	networksGo := args.Project || (len(args.Services) == 0 && !args.NoNetworks)
	if networksGo && !p.ClientConfig.DNS.Disabled {
		// No placement: this runs on the way down, which places nothing, and
		// resolving it would refuse scaled local-storage services the up allowed.
		dnsResources, err := p.Resources(ctx, c, project.ResourcesNoPlacement())
		if err != nil {
			c.LogError("Getting project resources", "error", err)
			return errLogged.Wrap(err)
		}

		err = removeDNSACLs(ctx, c.Global(), p, dnsResources)
		if err != nil {
			c.LogError("Removing the shared DNS wiring", "error", err)
			return errLogged.Wrap(err)
		}
	}

	errDel := stack.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete, runOpts...)
	if errDel != nil {
		c.LogWarn("Deleting resources", "error", errDel)
	}

	// A one-off is nobody's declared service, so the stack above never saw it.
	if len(args.Services) == 0 {
		removeOneOffs(ctx, c, args.Timeout)
	}

	if args.Project {
		// The trust store is server-wide and outlives the project: revoke the
		// sidecar certificates before it goes. They match by project-derived
		// name, so this only ever removes this project's own — even when a
		// plain down already deleted the sidecar instances.
		conn, err := c.GlobalConnection()
		if err != nil {
			return err
		}

		global := c.IncusProject() == c.Global().GlobalProject()
		err = healthdRevokeCert(ctx, conn, c.IncusProject(), global)
		if err != nil {
			c.LogWarn("Revoking the healthd certificate", "error", err)
			errDel = errors.Join(errDel, err)
		}
		err = dnsRevokeCert(ctx, conn, c.IncusProject(), false)
		if err != nil {
			c.LogWarn("Revoking the dns certificate", "error", err)
			errDel = errors.Join(errDel, err)
		}

		c.LogDebug("Deleting the project")
		err = c.Global().DeleteProject(c.Project(), true)
		if err != nil {
			c.LogError("Deleting the project", "error", err)
			return errLogged.Wrap(err)
		}
	}

	// Reported only now, so the one-offs and the project above are still cleaned
	// up. The kinds meaning "already gone" were filtered per resource by the
	// IgnoreError hooks at the top, so anything left here is a real failure.
	if errDel != nil && args.ReportErrors {
		return errLogged.Wrap(errDel)
	}

	return nil
}

// removeLeftovers removes what a project deleted by hand leaves outside itself:
// its sidecar certificates, bridge networks with their ACLs, and DNS ACL.
func removeLeftovers(ctx context.Context, gc *client.GlobalClient, p *project.Project) error {
	conn, err := gc.Connection()
	if err != nil {
		return err
	}

	incusProject := client.SanitizeProjectName(p.Name)
	errs := healthdRevokeCert(ctx, conn, incusProject, incusProject == gc.GlobalProject())
	errs = errors.Join(errs, dnsRevokeCert(ctx, conn, incusProject, false))

	if !p.ClientConfig.DNS.Disabled {
		err = removeDNSACLs(ctx, gc, p, nil)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("removing the shared DNS wiring: %w", err))
		}
	}

	// The description is the only thing on them that names the project.
	prefix := fmt.Sprintf(descriptionFormat, p.Name) + ":"

	networks, err := conn.GetNetworks(ctx, incusApi.ProjectDefaultName)
	if err != nil {
		return errors.Join(errs, fmt.Errorf("listing networks: %w", err))
	}

	for _, n := range networks {
		if !n.Managed || !strings.HasPrefix(n.Description, prefix) {
			continue
		}

		err = conn.DeleteNetwork(ctx, incusApi.ProjectDefaultName, n.Name)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deleting network %s: %w", n.Name, err))
		}
	}

	acls, err := conn.GetNetworkACLs(ctx, incusApi.ProjectDefaultName)
	if err != nil {
		return errors.Join(errs, fmt.Errorf("listing network ACLs: %w", err))
	}

	for _, acl := range acls {
		if !strings.HasPrefix(acl.Description, prefix) {
			continue
		}

		err = conn.DeleteNetworkACL(ctx, incusApi.ProjectDefaultName, acl.Name)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("deleting network ACL %s: %w", acl.Name, err))
		}
	}

	return errs
}

func newDownCommand(g *globalFlags) *cli.Command {
	var args downArgs
	var rmi string
	var images bool
	var noHealthd bool
	var noDNS bool
	var externalHealthd bool
	var scales []string

	return &cli.Command{
		Name:      "down",
		Usage:     "Stop and remove containers",
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &args.Services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:        "project",
				Usage:       "Remove the project",
				Destination: &args.Project,
			},
			&cli.BoolFlag{
				Name:        "volumes",
				Aliases:     []string{"v"},
				Usage:       `Also delete volumes`,
				Destination: &args.Volumes,
			},
			&cli.StringFlag{
				Name:        "rmi",
				Usage:       `Remove images used by services, including the ones instances ran. "local" for known images - all is currently the same as "local".`,
				Destination: &rmi,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DOWN_RMI"),
				Validator: func(v string) error {
					if v == "" || v == "local" || v == "all" {
						return nil
					}

					return errors.New(`must be "local" or "all"`)
				},
			},
			&cli.BoolFlag{
				Name:        "images",
				Usage:       `Remove known images from the project, including the ones instances ran.`,
				Destination: &images,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DOWN_IMAGES"),
			},
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for stopping",
				Value:       2 * time.Minute,
				Destination: &args.Timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DOWN_TIMEOUT"),
			},
			&cli.BoolFlag{
				Name:        "no-deps",
				Usage:       "Don't stop linked services",
				Destination: &args.NoDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DOWN_NO_DEPS"),
			},
			&cli.BoolFlag{
				Name:        "no-healthd",
				Usage:       "Don't create healthd sidecar for healthchecks",
				Destination: &noHealthd,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NO_HEALTHD"),
			},
			&cli.BoolFlag{
				Name:        "no-dns",
				Usage:       "Don't stop/remove dns sidecar",
				Destination: &noDNS,
				Sources:     cli.EnvVars("INCUS_COMPOSE_NO_DNS", "INCUS_COMPOSE_DISABLE_DNS"),
			},
			&cli.BoolFlag{
				Name:        "external-healthd",
				Usage:       "Use healthd but do not try to lookup it",
				Destination: &externalHealthd,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXTERNAL_HEALTHD"),
			},
			&cli.BoolFlag{
				Name:        "no-networks",
				Usage:       "Don't touch networks",
				Destination: &args.NoNetworks,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DOWN_NO_NETWORKS"),
			},
			&cli.StringSliceFlag{
				Name:        "scale",
				Usage:       "Scale SERVICE to NUM instances (service=num)",
				Destination: &scales,
				Sources:     cli.EnvVars("INCUS_COMPOSE_SCALE"),
			},
			&cli.BoolFlag{
				Name:        "remove-orphans",
				Usage:       "Remove containers for services not defined in the Compose file",
				Destination: &args.RemoveOrphans,
				Sources:     cli.EnvVars("INCUS_COMPOSE_REMOVE_ORPHANS"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			scale, err := parseScale(scales)
			if err != nil {
				return err
			}

			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}
			if err := globalClient.Connect(); err != nil {
				return err
			}

			p, err := project.New().Load(ctx, buildLoadOptions(ctx, g)...)
			if err != nil {
				globalClient.LogError("Configuring the project", "error", err)
				return errLogged.Wrap(err)
			}

			if len(args.Services) > 0 {
				for _, s := range args.Services {
					_, ok := p.Services[s]
					if !ok {
						err := client.ErrNotFound.WithKindName(client.KindInstance, s)
						globalClient.LogError("Service not found", "service", s)
						return errLogged.Wrap(err)
					}
				}
			}

			if args.Project && len(args.Services) > 0 {
				return errors.New("--project removes the whole project and cannot be used with services; drop --project, or the services")
			}

			if externalHealthd {
				p.ClientConfig.Healthd.External = true
			}

			usesHealthd := !noHealthd
			if usesHealthd && !healthdInUseByProject(globalClient, p) {
				usesHealthd = false
			}

			if !noDNS && !p.ClientConfig.DNS.Disabled && globalClient.Restricted() {
				globalClient.LogWarn(restrictedDNSWarning)
				p.ClientConfig.DNS.Disabled = true
			}

			usesDNS := !noDNS
			if usesDNS && p.ClientConfig.DNS.Disabled {
				usesDNS = false
			}

			c, err := globalClient.EnsureProject(
				p.Name,
				client.EnsureProjectWithConfig(p.ClientConfig.XIncus),
			)
			// EnsureProject says ErrNotFound for any failed lookup, a broken
			// connection included, so ask for the status.
			if incusApi.StatusErrorCheck(err, http.StatusNotFound) {
				// Incus answers the same for a project the certificate may not see.
				if globalClient.Restricted() {
					err = client.ErrRestricted.WithText(fmt.Sprintf(
						"project %q does not exist or is not one of the certificate's projects", client.SanitizeProjectName(p.Name))).Wrap(err)
					globalClient.LogError("Getting the incus project", "error", err)
					return errLogged.Wrap(err)
				}

				globalClient.LogInfo("The project does not exist", "project", p.Name)

				if !args.Project {
					return nil
				}

				err = removeLeftovers(ctx, globalClient, p)
				if err != nil {
					globalClient.LogError("Removing what the project left behind", "error", err)
					return errLogged.Wrap(err)
				}

				return nil
			}
			if err != nil {
				globalClient.LogError("Getting the incus project", "error", err)
				return errLogged.Wrap(err)
			}
			defer c.WarnError(c.Done, "Failure during Client.Done()")

			// When the pool is auto-detected, prefer the pool persisted at up so
			// volumes created under a different --storage-pool are found.
			if g.StoragePool == shared.StoragePoolDetect {
				projConfig, err := globalClient.ProjectConfig(p.Name)
				if err == nil {
					if pool := projConfig[storagePoolKey]; pool != "" {
						c.SetDefaultStoragePool(pool)
					}
				}
			}

			if err := c.Open(); err != nil {
				globalClient.LogError("Opening the project client", "project", p.Name, "error", err)
				return errLogged.Wrap(err)
			}

			args.Images = images || rmi == "local" || rmi == "all"
			args.Workers = g.Workers
			args.Debug = g.Debug
			args.Scale = scale
			args.Writer = cmd.Root().ErrWriter
			args.Reverse = true
			args.NoHealthd = !usesHealthd
			args.NoDNS = !usesDNS

			return down(ctx, p, c, args)
		},
	}
}
