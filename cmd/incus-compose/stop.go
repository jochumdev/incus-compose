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
)

// stopArgs holds the stop() options, mirroring the stop command's flags.
type stopArgs struct {
	Services []string
	// NoDeps keeps linked services out of scope: `up` passes its --no-deps,
	// the stop command the inverse of its opt-in --with-deps.
	NoDeps bool
	// Force kills outright instead of shutting down within Timeout. This is
	// what separates `kill` from `stop`.
	Force   bool
	Timeout time.Duration
	// Scale holds the invocation's --scale overrides. The surplus replicas of
	// the services it names are deleted, all others are kept.
	Scale    map[string]int
	Workers  int
	Debug    bool
	Writer   io.Writer
	Reverse  bool
	Progress *progressRenderer
}

// stop stops the project's running services.
func stop(ctx context.Context, p *project.Project, c *client.Client, args stopArgs) error {
	noColor := noColor(ctx)

	// We start all resources, just ignore that warning but let progress know them (so add before - LIFO - progress runs before).
	c.IgnoreError(client.ActionEnsure, client.ErrNotFound)
	c.IgnoreError(client.ActionStop, client.ErrNotRunning)
	c.IgnoreError(client.ActionStop, client.ErrNotEnsured)

	if args.Progress != nil {
		args.Progress.Attach(c)
	} else if !args.Debug {
		progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor, "stop")
		progress.Start(ctx, c)
		defer progress.Stop(c)
	}

	// Register the DNS Watcher after the progress renderer so progress waits for the dns changes.
	if err := c.RegisterDNSWatcher(); err != nil {
		c.LogError("Registering the DNS watcher", "project", p.Name, "error", err)
		return errLogged.Wrap(err)
	}

	resourceOpts := []project.ResourcesOption{project.ResourcesScale(args.Scale), project.ResourcesNoPlacement()}
	// Only a --scale for a service may remove its replicas, and no name means all.
	if len(args.Scale) > 0 {
		resourceOpts = append(resourceOpts, project.ResourcesRemoveSurplus(slices.Collect(maps.Keys(args.Scale))...))
	}

	resources, err := p.Resources(ctx, c, resourceOpts...)
	if err != nil {
		c.LogError("Getting project resources in reCreate", "error", err)
		return errLogged.Wrap(err)
	}

	order, err := p.ServiceOrder(args.Reverse)
	if err != nil {
		c.LogError("Getting the service dependency order", "error", err)
		return errLogged.Wrap(err)
	}

	filterArgs := filterResourcesArgs{
		OnlyServices:     args.Services,
		WithDependencies: !args.NoDeps,
		Reverse:          args.Reverse,
		ExcludeKinds:     []client.Kind{client.KindImage, client.KindStorageVolume},
	}
	myResources := filterResources(p, resources, filterArgs)

	var stack *client.Stack
	if args.Reverse {
		stack = client.NewStack(c, client.StackSortDescending(), client.StackWorkers(args.Workers))
	} else {
		stack = client.NewStack(c, client.StackWorkers(args.Workers))
	}
	stack.AddOrdered(order, myResources)

	var errs error
	if err := stack.ForAction(client.ActionEnsure).Run(
		ctx,
		client.ActionEnsure,
	); err != nil {
		c.LogError("Getting resources", "error", err)
		errs = errors.Join(errs, err)
	}

	// An explicit zero would override the client's own default with a context
	// that is already expired, so leave the option off instead.
	stopOpts := []client.Option{}
	if args.Timeout > 0 {
		stopOpts = append(stopOpts, client.OptionTimeout(args.Timeout))
	}

	if args.Force {
		stopOpts = append(stopOpts, client.OptionForce())
	}

	filter := func(r client.Resource) bool { return r.IsEnsured() }
	errStop := stack.ForActionF(client.ActionStop, filter).Run(ctx, client.ActionStop, stopOpts...)
	if errStop != nil {
		c.LogWarn("Stopping resources", "error", errStop)
		errs = errors.Join(errs, errStop)
	}

	if errs != nil {
		return errLogged.Wrap(errs)
	}

	return nil
}

// newStopCommand implements `incus-compose stop` and `kill`, which differ only
// in whether the service is given a chance to shut down first.
func newStopCommand(g *globalFlags, name, usage string) *cli.Command {
	var timeout time.Duration
	var signal string
	var withDeps bool
	var scales []string
	var services []string

	var kill bool

	switch name {
	case "kill":
		kill = true
	case "stop":
		kill = false
	}

	return &cli.Command{
		Name:      name,
		Usage:     usage,
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for stopping",
				Value:       10 * time.Second,
				Destination: &timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_STOP_TIMEOUT"),
				// A kill gives nothing time to happen.
				Hidden: kill,
			},
			&cli.StringFlag{
				Name:        "signal",
				Aliases:     []string{"s"},
				Usage:       "Signal to send to the container",
				Value:       "SIGKILL",
				Destination: &signal,
				Hidden:      !kill,
			},
			&cli.BoolFlag{
				Name:        "with-deps",
				Usage:       "Also " + name + " linked services",
				Destination: &withDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_STOP_WITH_DEPS"),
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

			signal = strings.ToUpper(signal)
			if kill && signal != "SIGKILL" && signal != "KILL" && signal != "9" {
				c.LogError("Unsupported signal", "signal", signal)
				return errLogged.WithText("unsupported signal")
			}

			args := stopArgs{
				Services: services,
				NoDeps:   !withDeps,
				Force:    kill,
				Scale:    scale,
				Workers:  g.Workers,
				Debug:    g.Debug,
				Writer:   cmd.Root().ErrWriter,
				Reverse:  true,
			}

			if !kill {
				args.Timeout = timeout
			}

			return stop(ctx, p, c, args)
		},
	}
}
