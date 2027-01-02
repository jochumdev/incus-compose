package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// startArgs holds the start() options, mirroring the start command's flags.
type startArgs struct {
	Services []string
	WithDeps bool
	// Scale holds the invocation's --scale overrides. The surplus replicas of
	// the services it names are deleted, all others are kept.
	Scale    map[string]int
	Timeout  time.Duration
	Workers  int
	Debug    bool
	Writer   io.Writer
	Progress *progressRenderer
}

// start starts the project's stopped services.
func start(ctx context.Context, p *project.Project, c *client.Client, args startArgs) error {
	noColor := noColor(ctx)

	// We start all resources, just ignore that warning but let progress know them (so add before - LIFO - progress runs before).
	c.IgnoreError(client.ActionStart, client.ErrRunning)
	c.IgnoreError(client.ActionEnsure, client.ErrNotFound)
	// The pre_start runners stop themselves, which may find them not running.
	c.IgnoreError(client.ActionStop, client.ErrNotRunning)

	if args.Progress != nil {
		args.Progress.Attach(c)
	} else if !args.Debug {
		progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor, "start")
		progress.Start(ctx, c)
		defer progress.Stop(c)
	}

	// Register the DNS Watcher after the progress renderer so progress waits for the dns changes.
	err := c.RegisterDNSWatcher()
	if err != nil {
		c.LogError("Registering the DNS watcher", "project", p.Name, "error", err)
		return errLogged.Wrap(err)
	}

	// DNS defaults must be set before Resources builds the instances: Ensure
	// backfills missing keys from the resolved config, and the backfill below
	// derives what each instance wants from it too.
	var dnsSubject string
	if !p.ClientConfig.DNS.Disabled {
		dnsAddrs, derr := resolveDNSIPs(ctx, c, args.Timeout)
		if derr == nil && len(dnsAddrs) > 0 {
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

			dnsConfigs := map[string]string{
				"oci.dns.nameservers": dnsAddrs[0].String(),
				"oci.dns.search":      strings.TrimSuffix(zone, "."),
			}
			if p.InstanceDefaults == nil {
				p.InstanceDefaults = map[string]string{}
			}
			maps.Copy(p.InstanceDefaults, dnsConfigs)
		}
	}

	resourceOpts := []project.ResourcesOption{project.ResourcesScale(args.Scale)}
	// Only a --scale for a service may remove its replicas, and no name means all.
	if len(args.Scale) > 0 {
		resourceOpts = append(resourceOpts, project.ResourcesRemoveSurplus(slices.Collect(maps.Keys(args.Scale))...))
	}

	resources, err := p.Resources(ctx, c, resourceOpts...)
	if err != nil {
		c.LogError("Getting project resources in reCreate", "error", err)
		return errLogged.Wrap(err)
	}

	order, err := p.ServiceOrder(false)
	if err != nil {
		c.LogError("Getting the service dependency order", "error", err)
		return errLogged.Wrap(err)
	}

	filterArgs := filterResourcesArgs{
		OnlyServices:     args.Services,
		WithDependencies: args.WithDeps,
	}
	myResources := filterResources(p, resources, filterArgs)

	stack := client.NewStack(c, client.StackWorkers(args.Workers), client.StackFailFast())
	stack.AddOrdered(order, myResources)

	var errs error
	if err := stack.ForAction(client.ActionEnsure).Run(
		ctx,
		client.ActionEnsure,
	); err != nil {
		c.LogError("Getting resources", "error", err)
		errs = errors.Join(errs, err)
	}

	if dnsSubject != "" {
		stampDNSACLSubject(myResources, dnsSubject)

		for _, res := range myResources {
			for _, r := range res {
				inst, ok := r.(*client.Instance)
				if ok && inst.IsEnsured() {
					err = backfillDNSConfigs(ctx, inst)
					if err != nil {
						c.LogError("Adding DNS configs to instance", "instance", inst.Name(), "error", err)
						errs = errors.Join(errs, err)
					}
				}
			}
		}
	}

	// Without --with-deps the linked services are not in scope, so don't
	// wait on healthd dependency conditions that can never be satisfied.
	startOpts := []client.Option{
		client.OptionTimeout(args.Timeout),
	}

	_, _, err = healthdResolve(p, c)
	if err != nil || (!args.WithDeps && len(args.Services) > 0) {
		startOpts = append(startOpts, client.OptionNoHealthd())
	}

	filter := func(r client.Resource) bool { return r.IsEnsured() }
	errStart := stack.ForActionF(client.ActionStart, filter).Run(ctx, client.ActionStart, startOpts...)
	if errStart != nil {
		c.LogError("Starting resources", "error", errStart)
		errs = errors.Join(errs, errStart)
	}

	if errs != nil {
		return errLogged.Wrap(errs)
	}

	return nil
}

//nolint:dupl // mirrors newStopCommand's shape intentionally; both are thin lifecycle-command wrappers around start()/stop().
func newStartCommand(g *globalFlags) *cli.Command {
	var args startArgs
	var scales []string

	return &cli.Command{
		Name:      "start",
		Usage:     "Start stopped services",
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &args.Services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for starting",
				Value:       2 * time.Minute,
				Destination: &args.Timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_START_TIMEOUT"),
			},
			&cli.BoolFlag{
				Name:        "with-deps",
				Usage:       "Also start linked services",
				Destination: &args.WithDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_START_WITH_DEPS"),
			},
			&cli.StringSliceFlag{
				Name:        "scale",
				Usage:       "Scale SERVICE to NUM instances (service=num)",
				Destination: &scales,
				Sources:     cli.EnvVars("INCUS_COMPOSE_SCALE"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			scale, err := parseScale(scales)
			if err != nil {
				return err
			}

			p, c, err := loadProject(ctx, g)
			if err != nil {
				return err
			}

			err = c.Open()
			if err != nil {
				c.LogError("Opening the project client", "error", err)
				return errLogged.Wrap(err)
			}
			defer func() { _ = c.Done() }()

			args.Scale = scale
			args.Workers = g.Workers
			args.Debug = g.Debug
			args.Writer = cmd.Root().ErrWriter

			return start(ctx, p, c, args)
		},
	}
}
