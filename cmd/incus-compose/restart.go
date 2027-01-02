package main

import (
	"context"
	"errors"
	"time"

	"github.com/urfave/cli/v3"
)

func newRestartCommand(g *globalFlags) *cli.Command {
	var timeout time.Duration
	var withDeps bool
	var scales []string
	var services []string

	return &cli.Command{
		Name:      "restart",
		Usage:     "Restart running services",
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for stopping and starting",
				Value:       2 * time.Minute,
				Destination: &timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_RESTART_TIMEOUT"),
			},
			&cli.BoolFlag{
				Name:        "with-deps",
				Usage:       "Also restart linked services",
				Destination: &withDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_RESTART_WITH_DEPS"),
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

			workers := g.Workers
			debug := g.Debug
			writer := cmd.Root().ErrWriter

			var progress *progressRenderer
			if !debug {
				progress = newProgressRenderer(writer, progressMode(ctx), noColor(ctx), "restart")
				progress.StartGlobal(ctx, c.Global())
				defer progress.StopGlobal(c.Global())
			}

			// Each phase registers its own DNSWatcher.
			errStop := stop(ctx, p, c.Clone(), stopArgs{
				Services: services,
				NoDeps:   !withDeps,
				Timeout:  timeout,
				Workers:  workers,
				Debug:    debug,
				Writer:   writer,
				Reverse:  true,
				Scale:    scale,
				Progress: progress,
			})

			errStart := start(ctx, p, c.Clone(), startArgs{
				Services: services,
				WithDeps: withDeps,
				Timeout:  timeout,
				Workers:  workers,
				Debug:    debug,
				Writer:   writer,
				Scale:    scale,
				Progress: progress,
			})

			return errors.Join(errStop, errStart)
		},
	}
}
