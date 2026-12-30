package main

import (
	"context"
	"errors"
	"time"

	"github.com/urfave/cli/v3"
)

func newRestartCommand() *cli.Command {
	return &cli.Command{
		Name:          "restart",
		Usage:         "Restart running services",
		Category:      "compose",
		ArgsUsage:     "[SERVICE...]",
		ShellComplete: completeService,
		Flags: []cli.Flag{
			&cli.DurationFlag{
				Name:    "timeout",
				Usage:   "Timeout for stopping and starting",
				Value:   2 * time.Minute,
				Sources: cli.EnvVars("INCUS_COMPOSE_RESTART_TIMEOUT"),
			},
			&cli.BoolFlag{
				Name:    "with-deps",
				Usage:   "Also restart linked services",
				Sources: cli.EnvVars("INCUS_COMPOSE_RESTART_WITH_DEPS"),
			},
			&cli.StringSliceFlag{
				Name:    "scale",
				Usage:   "Scale SERVICE to NUM instances (service=num)",
				Sources: cli.EnvVars("INCUS_COMPOSE_SCALE"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			scale, err := parseScale(cmd.StringSlice("scale"))
			if err != nil {
				return err
			}

			p, c, err := loadProject(ctx, cmd)
			if err != nil {
				return err
			}

			err = c.Open()
			if err != nil {
				c.LogError("Opening the project client", "error", err)
				return errLogged.Wrap(err)
			}
			defer func() { _ = c.Done() }()

			services := cmd.Args().Slice()
			withDeps := cmd.Bool("with-deps")
			timeout := cmd.Duration("timeout")
			workers := cmd.Root().Int("workers")
			debug := cmd.Root().Bool("debug")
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
