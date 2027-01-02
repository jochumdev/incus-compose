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

func newDNSStatusCommand(g *globalFlags) *cli.Command {
	var format string
	var port int
	var metrics bool

	return &cli.Command{
		Name:  "status",
		Usage: "Prints the status of ic-dns",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "format",
				Usage:       "Format the output. Values: [text | json]",
				Value:       "text",
				Destination: &format,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_STATUS_FORMAT"),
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
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_HTTP_PORT"),
			},
			&cli.BoolFlag{
				Name:        "metrics",
				Usage:       "Include Prometheus metrics in output",
				Destination: &metrics,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_STATUS_METRICS"),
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

			target, done, err := resolveDNSTarget(ctx, g, globalClient)
			if err != nil {
				globalClient.LogError("Finding dns", "error", err)
				return errLogged.Wrap(err)
			}
			defer done()

			err = client.RunAction(ctx, target.instance, client.ActionEnsure)
			if err != nil {
				return fmt.Errorf("while fetching dns: %w", err)
			}

			state := target.instance.State()
			if state == nil {
				return errors.New("no dns state after fetch")
			}

			ipv4, ipv6 := sidecarIPAddresses(state)
			status := "stopped"
			var metricsBody string

			if state.IncusInstance.Status == "Running" {
				token := os.Getenv("INCUS_COMPOSE_DNS_HTTP_TOKEN")
				if token == "" {
					token = os.Getenv("DNS_HTTP_TOKEN")
				}
				status, metricsBody = fetchSidecarStatus(ctx, target.instance.IncusName(), target.client.IncusProject(), port, metrics, token)
			}

			return renderSidecarStatus(cmd.Root().Writer, format, status, ipv4, ipv6, metricsBody)
		},
	}
}

func dnsIPAddresses(state *client.InstanceState) (string, string) {
	return sidecarIPAddresses(state)
}
