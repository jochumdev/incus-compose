package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
)

func newHealthdStatusCommand(g *globalFlags) *cli.Command {
	var format string
	var port int
	var metrics bool

	return &cli.Command{
		Name:  "status",
		Usage: "Prints the status of healthd",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "format",
				Usage:       "Format the output. Values: [text | json]",
				Value:       "text",
				Destination: &format,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_STATUS_FORMAT"),
				Action: func(ctx context.Context, cmd *cli.Command, v string) error {
					if !slices.Contains([]string{"text", "json"}, v) {
						return fmt.Errorf("invalid format: %s (must be text or json)", v)
					}
					return nil
				},
			},
			&cli.IntFlag{
				Name:        "port",
				Usage:       "HTTP port to query",
				Value:       9153,
				Destination: &port,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_HTTP_PORT"),
			},
			&cli.BoolFlag{
				Name:        "metrics",
				Usage:       "Include Prometheus metrics in output",
				Destination: &metrics,
				Sources:     cli.EnvVars("INCUS_COMPOSE_HEALTHD_STATUS_METRICS"),
			},
		},
		Before: readOnly,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}

			err = globalClient.Connect()
			if err != nil {
				return err
			}

			target, done, err := resolveHealthdTarget(ctx, g, globalClient)
			if err != nil {
				globalClient.LogError("Finding healthd", "error", err)
				return errLogged.Wrap(err)
			}
			defer done()

			err = client.RunAction(ctx, target.instance, client.ActionEnsure)
			if err != nil {
				return fmt.Errorf("while fetching healthd: %w", err)
			}

			state := target.instance.State()
			if state == nil {
				return errors.New("no healthd state after fetch")
			}

			ipv4, ipv6 := sidecarIPAddresses(state)
			status := "stopped"
			var metricsBody string

			if state.IncusInstance.Status == "Running" {
				status, metricsBody = fetchSidecarStatus(ctx, target.instance.IncusName(), target.client.IncusProject(), port, metrics, os.Getenv("INCUS_COMPOSE_HEALTHD_HTTP_TOKEN"))
			}

			return renderSidecarStatus(cmd.Root().Writer, format, status, ipv4, ipv6, metricsBody)
		},
	}
}
