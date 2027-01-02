package main

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// healthdUpArgs holds the healthdUp() options, mirroring the `healthd up` command's flags.
type healthdUpArgs struct {
	Binary    string
	Image     string // raw --image flag value; resolved via resolveImageVersion inside healthdUp.
	Incus     string // raw --incus/--healthd-incus override; empty keeps the project default.
	Network   string // raw --network/--healthd-network override; empty keeps the project default.
	Scope     string // raw --scope/--healthd-scope override; loses to a scope the project carries.
	Pull      string
	Timeout   time.Duration
	Workers   int
	Debug     bool
	Trace     bool
	NoMetrics bool
	Writer    io.Writer
	Progress  *progressRenderer
}

// healthdUp points the project at a healthd, shared or its own.
func healthdUp(ctx context.Context, p *project.Project, c *client.Client, args healthdUpArgs) error {
	if !healthdInUseByProject(c.Global(), p) {
		c.LogError("No service in this project declares a healthcheck")
		return errLogged.Wrap(errors.New("no service"))
	}

	noColor := noColor(ctx)

	projectConfig, err := c.Global().ProjectConfig(p.Name)
	if err != nil {
		c.LogError("Reading the project config", "error", err)
		return errLogged.Wrap(err)
	}

	scope := resolveHealthdScope(projectConfig, args.Scope, p.ClientConfig.Healthd.Scope)

	healthdIncus := p.ClientConfig.Healthd.Incus
	healthdNetwork := p.ClientConfig.Healthd.Network
	if args.Incus != "" {
		healthdIncus = args.Incus
	}
	if args.Network != "" {
		healthdNetwork = args.Network
	}

	var incus *url.URL
	if healthdIncus != "" {
		incus, err = url.Parse(healthdIncus)
		if err != nil {
			c.LogError("Parsing the healthd incus URL failed", "error", err)
			return errLogged.Wrap(errors.New("parsing error"))
		}
	}

	params := healthdParams{
		global:         scope == shared.HealthScopeGlobal,
		scope:          scope,
		trace:          args.Trace,
		binary:         args.Binary,
		image:          resolveImageVersion(args.Image),
		pull:           args.Pull,
		incus:          incus,
		network:        healthdNetwork,
		timeout:        args.Timeout,
		stackWorkers:   args.Workers,
		workers:        p.ClientConfig.Healthd.Workers,
		restartWorkers: p.ClientConfig.Healthd.RestartWorkers,
		noMetrics:      args.NoMetrics,
		xIncus:         p.ClientConfig.Healthd.XIncus,
	}

	c.LogDebug("Healthd",
		"scope", scope, "image", params.image, "binary", params.binary,
		"incus", healthdIncus, "network", params.network,
		"workers", params.workers, "restart_workers", params.restartWorkers)

	progress := args.Progress
	if progress != nil {
		progress.Attach(c)
	} else if !args.Debug {
		progress = newProgressRenderer(args.Writer, progressMode(ctx), noColor, "healthd up")
		progress.Start(ctx, c)
		defer progress.Stop(c)
	}

	// hc owns the sidecar, which for global scope is not this project.
	hc := c
	daemonProject := c.IncusProject()

	if params.global {
		// Before the marking below, or both daemons watch this project at once.
		exists, err := c.InstanceExists(healthdInstanceName(c.IncusProject(), false))
		if err != nil {
			c.LogError("Looking for a project healthd", "error", err)
			return errLogged.Wrap(err)
		}

		if exists {
			c.LogInfo("Replacing the project healthd with the shared one")

			err = healthdTeardown(ctx, c, false, params.timeout)
			if err != nil {
				c.LogError("Removing the project healthd", "error", err)
				return errLogged.Wrap(err)
			}
		}

		daemonProject = c.Global().GlobalProject()
		if project, rest, ok := strings.Cut(params.network, ":"); ok && project != "" && rest != "" && !strings.Contains(rest, ":") {
			daemonProject = project
		}

		release, err := upgradeGlobalProject(ctx, c.Global(), params.network)
		if err != nil {
			c.LogError("Upgrading global project", "error", err)
			return errLogged.Wrap(err)
		}
		if release != nil {
			defer release()
		}

		hc, err = c.Global().EnsureProject(
			daemonProject,
			client.EnsureProjectWithCreate(),
			client.EnsureProjectWithConfig(map[string]string{managedKey: "true"}),
		)
		if err != nil {
			c.LogError("Getting the healthd project", "error", err)
			return errLogged.Wrap(err)
		}

		daemonProject = hc.IncusProject()

		// Open before any stack action, as Client.Open documents.
		err = hc.Open()
		if err != nil {
			c.LogError("Opening the healthd project client", "error", err)
			return errLogged.Wrap(err)
		}
		defer hc.WarnError(hc.Done, "Failure during Client.Done()")
	}

	// After the teardown, so nothing watches the project in between.
	scopeConfig := map[string]string{shared.HealthScopeKey: scope}
	if params.global {
		scopeConfig[shared.HealthProjectKey] = daemonProject
	}
	err = c.Global().AddMissingProjectConfig(p.Name, scopeConfig)
	if err != nil {
		c.LogError("Marking the project's healthd scope", "error", err)
		return errLogged.Wrap(err)
	}

	// A daemon another project already started is the normal case, not an error.
	if progress != nil {
		progress.Attach(hc)
	}
	// After the renderer: hooks run last-registered first, so this has to nil
	// the error out before the renderer would draw it.
	hc.IgnoreError(client.ActionStart, client.ErrRunning)

	stack := client.NewStack(hc, client.StackWorkers(params.stackWorkers), client.StackFailFast())

	// Either sidecar may attach to a network of ours, so those come up first.
	// Use a clone so instance resources built before DNS defaults are set do
	// not pollute c's cache; only networks are read from the result.
	pResources, err := p.Resources(ctx, c.Clone())
	if err != nil {
		c.LogError("Getting the service resources", "error", err)
		return errLogged.Wrap(err)
	}

	filterArgs := filterResourcesArgs{
		IncludeKinds: []client.Kind{client.KindNetwork},
	}
	myPResources := filterResources(p, pResources, filterArgs)

	order, err := p.ServiceOrder(true)
	if err != nil {
		c.LogError("Getting the service dependency order", "error", err)
		return errLogged.Wrap(err)
	}
	stack.AddOrdered(order, myPResources)

	return healthdEnsure(ctx, hc, stack, params)
}

// healthdUpGlobal brings the shared daemon up with no compose project to read.
// It marks nothing, so projects still opt in on their own `up`.
func healthdUpGlobal(ctx context.Context, gc *client.GlobalClient, cfg project.XICHealthd, args healthdUpArgs) error {
	healthdIncus := cfg.Incus
	if args.Incus != "" {
		healthdIncus = args.Incus
	}

	healthdNetwork := cfg.Network
	if args.Network != "" {
		healthdNetwork = args.Network
	}

	var incus *url.URL
	if healthdIncus != "" {
		var err error

		incus, err = url.Parse(healthdIncus)
		if err != nil {
			gc.LogError("Parsing the healthd incus URL failed", "error", err)
			return errLogged.Wrap(errors.New("parsing error"))
		}
	}

	params := healthdParams{
		global:         true,
		scope:          shared.HealthScopeGlobal,
		trace:          args.Trace,
		binary:         args.Binary,
		image:          resolveImageVersion(args.Image),
		pull:           args.Pull,
		incus:          incus,
		network:        healthdNetwork,
		timeout:        args.Timeout,
		stackWorkers:   args.Workers,
		workers:        cfg.Workers,
		restartWorkers: cfg.RestartWorkers,
		noMetrics:      args.NoMetrics,
		xIncus:         cfg.XIncus,
	}

	hcProject := gc.GlobalProject()
	if project, rest, ok := strings.Cut(healthdNetwork, ":"); ok && project != "" && rest != "" && !strings.Contains(rest, ":") {
		hcProject = project
	}

	release, err := upgradeGlobalProject(ctx, gc, healthdNetwork)
	if err != nil {
		gc.LogError("Upgrading global project", "error", err)
		return errLogged.Wrap(err)
	}
	if release != nil {
		defer release()
	}

	hc, err := gc.EnsureProject(
		hcProject,
		client.EnsureProjectWithCreate(),
		client.EnsureProjectWithConfig(map[string]string{managedKey: "true"}),
	)
	if err != nil {
		gc.LogError("Getting the healthd project", "error", err)
		return errLogged.Wrap(err)
	}

	err = hc.Open()
	if err != nil {
		gc.LogError("Opening the healthd project client", "error", err)
		return errLogged.Wrap(err)
	}
	defer hc.WarnError(hc.Done, "Failure during Client.Done()")

	hc.LogDebug("Healthd", "scope", shared.HealthScopeGlobal, "image", params.image)

	if !args.Debug {
		progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor(ctx), "healthd up")
		progress.Start(ctx, hc)
		defer progress.Stop(hc)
	}

	// After the renderer: hooks run last-registered first, so this has to nil
	// the error out before the renderer would draw it.
	hc.IgnoreError(client.ActionStart, client.ErrRunning)

	return healthdEnsure(ctx, hc, client.NewStack(hc, client.StackWorkers(params.stackWorkers), client.StackFailFast()), params)
}

// healthdEnsure adds the sidecar to stack, brings it up, and replaces it when
// the image asked for is newer than the one it runs.
func healthdEnsure(ctx context.Context, hc *client.Client, stack *client.Stack, params healthdParams) error {
	hInst, hResources, err := healthdGetResources(hc, params)
	if err != nil {
		hc.LogError("Creating healthd resources", "error", err)
		return errLogged.Wrap(err)
	}

	stack.Add(hResources...)
	stack.Add(hInst)

	hc.LogDebug("Ensure", "resources", stack.All())

	ensureOpts := []client.Option{client.OptionCreate(), client.OptionTimeout(params.timeout)}

	var wantAlias string
	for _, r := range hResources {
		if r.Kind() == client.KindImage {
			wantAlias = r.IncusName()
			break
		}
	}

	// Only creating or replacing the sidecar needs the image, so the running one
	// is read first - an unreachable tag must not fail a daemon already on it.
	// Not IgnoreError: that one is permanent, and under project scope hc is the
	// caller's own client, so it would also swallow a create that cannot reach
	// its image.
	hc.AddHookAfter(func(_ context.Context, action client.Action, r client.Resource, options client.Options, err error) error {
		if options.Create || action != client.ActionEnsure || r.IncusName() != hInst.IncusName() {
			return err
		}

		if errors.Is(err, client.ErrNotFound) {
			return nil
		}

		return err
	})

	// No create: creating is what needs the image this decides to fetch.
	lookup := client.NewStack(hc, client.StackWorkers(params.stackWorkers))
	lookup.Add(hInst)

	err = lookup.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, client.OptionTimeout(params.timeout))
	if err != nil {
		hc.LogError("Reading the running healthd instance", "error", err)
		return errLogged.Wrap(err)
	}

	var running string
	if info := hInst.State().IncusInstance; info != nil {
		running = info.Config["user.image_alias"]
	}

	fetchImage := !hInst.IsEnsured() ||
		params.pull == "always" ||
		sidecarNeedsUpgrade(running, wantAlias)

	// The image and the volume only exist to create the sidecar, and the
	// volume's Start validates itself against the image we did not fetch. One
	// already on the image asked for needs neither, only starting.
	needed := func(r client.Resource) bool {
		if fetchImage {
			return true
		}

		return r.Kind() != client.KindImage && r.Kind() != client.KindStorageVolume
	}

	// The image and the sidecar ensure in one run below, so a moved tag is
	// dropped ahead of it rather than in the middle of it.
	if fetchImage && params.pull == "always" {
		err = refreshImages(ctx, hc, hResources, params.stackWorkers)
		if err != nil {
			return err
		}
	}

	err = stack.ForActionF(client.ActionEnsure, needed).Run(ctx, client.ActionEnsure, ensureOpts...)
	if err != nil {
		hc.LogError("Creating healthd resources", "error", err)
		return errLogged.Wrap(err)
	}

	// A newer image means the sidecar is replaced by one built from it.
	if info := hInst.State().IncusInstance; info != nil && sidecarNeedsUpgrade(info.Config["user.image_alias"], wantAlias) {
		downStack := client.NewStack(hc, client.StackSortDescending(), client.StackWorkers(params.stackWorkers))

		for _, r := range hResources {
			if r.Kind() != client.KindNetwork && r.Kind() != client.KindImage && r.Kind() != client.KindStorageVolume {
				downStack.Add(r)
			}
		}
		downStack.Add(hInst)

		err := downStack.ForAction(client.ActionStop).Run(ctx, client.ActionStop, client.OptionTimeout(params.timeout))
		if err != nil && !errors.Is(err, client.ErrNotRunning) {
			hc.LogError("Stoping healthd resources for a new image", "error", err)
			return errLogged.Wrap(err)
		}

		if err := downStack.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete, client.OptionTimeout(params.timeout)); err != nil {
			hc.LogError("Deleting healthd resources for a new image", "error", err)
			return errLogged.Wrap(err)
		}

		if err := stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, ensureOpts...); err != nil {
			hc.LogError("Creating healthd resources", "error", err)
			return errLogged.Wrap(err)
		}
	}

	startNeeded := func(r client.Resource) bool {
		return r.Kind() != client.KindNetwork && needed(r)
	}

	err = stack.ForActionF(client.ActionStart, startNeeded).Run(ctx, client.ActionStart, client.OptionTimeout(params.timeout))
	if err != nil {
		hc.LogError("Starting healthd resources", "error", err)
		return errLogged.Wrap(err)
	}

	return nil
}

func newHealthdUpCommand(g *globalFlags) *cli.Command {
	var upArgs healthdUpArgs

	return &cli.Command{
		Name:  "up",
		Usage: "Create or recreate the ic-healthd sidecar",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "binary",
				Usage:       "Path to local ic-healthd binary (uses images:alpine/edge instead of OCI image)",
				Destination: &upArgs.Binary,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_BINARY"),
			},
			&cli.StringFlag{
				Name:        "incus",
				Usage:       `Connection URL of the incus to connect to from inside the sidecar. Empty = detect the ip from the bridge we are connected too`,
				Destination: &upArgs.Incus,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_INCUS"),
			},
			&cli.StringFlag{
				Name:        "network",
				Usage:       "Incus bridge for healthd to use (default: the network of the project it runs in)",
				Destination: &upArgs.Network,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_NETWORK"),
			},
			&cli.StringFlag{
				Name:        "scope",
				Usage:       "Which healthd watches this project: `global` (shared, in its own project) or `project` (a sidecar of its own); loses to a scope the project already carries",
				Destination: &upArgs.Scope,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_SCOPE"),
			},
			&cli.StringFlag{
				Name:        "pull",
				Usage:       `Pull image before running ("always"|"missing"|"never"|"policy")`,
				Value:       "policy",
				Destination: &upArgs.Pull,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_PULL"),
			},
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for creating and starting",
				Value:       10 * time.Second,
				Destination: &upArgs.Timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_TIMEOUT"),
			},
			&cli.BoolFlag{
				Name:        "no-metrics",
				Usage:       "Disable metrics reporting",
				Destination: &upArgs.NoMetrics,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_NO_METRICS"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}
			if err := globalClient.Connect(); err != nil {
				return err
			}

			if globalClient.Restricted() {
				return client.ErrRestricted.WithText("ic-healthd enrolls with a trust token, which only the admin can mint; the admin runs it")
			}

			p, err := healthdProject(ctx, g)
			if err != nil {
				globalClient.LogError("Configuring the project", "error", err)
				return errLogged.Wrap(err)
			}

			upArgs.Image = healthdImage()
			upArgs.Workers = g.Workers
			upArgs.Debug = g.Debug
			upArgs.Trace = g.Trace
			upArgs.Writer = cmd.Root().ErrWriter

			// No compose file to read, so there is no project to mark and
			// nothing to gate on: just put the shared daemon on the server.
			if p == nil {
				rp, err := loadRemoteProject(ctx, g)
				if err != nil {
					globalClient.LogError("Configuring the remote project", "error", err)
					return errLogged.Wrap(err)
				}

				return healthdUpGlobal(ctx, globalClient, rp.ClientConfig.Healthd, upArgs)
			}

			c, err := globalClient.EnsureProject(
				p.Name,
				client.EnsureProjectWithCreate(),
				client.EnsureProjectWithConfig(p.ClientConfig.XIncus),
			)
			if err != nil {
				globalClient.LogError("Getting the incus project", "error", err)
				return errLogged.Wrap(err)
			}
			defer c.WarnError(c.Done, "Failure during Client.Done()")

			return healthdUp(ctx, p, c, upArgs)
		},
	}
}
