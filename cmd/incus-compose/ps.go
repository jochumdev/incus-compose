package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/util"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/project"
)

// newPsCommand implements `incus-compose ps`
// Mirrors docker-compose ps semantics (instances-only, -a, -q, --services, format table/json).
func newPsCommand(g *globalFlags) *cli.Command {
	var all bool
	var quiet bool
	var onlyNames bool
	var format string
	var withDeps bool
	var services []string

	return &cli.Command{
		Name:      "ps",
		Usage:     "List containers (instances)",
		Category:  "compose",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:        "all",
				Aliases:     []string{"a"},
				Usage:       "Show all containers (including stopped ones)",
				Destination: &all,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PS_ALL"),
			},
			&cli.BoolFlag{
				Name:        "quiet",
				Aliases:     []string{"q"},
				Usage:       "Only display Incus instance names",
				Destination: &quiet,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PS_QUIET"),
			},
			&cli.BoolFlag{
				Name:        "services",
				Usage:       "Display services (compose service names) instead of instances",
				Destination: &onlyNames,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PS_SERVICES"),
			},
			&cli.StringFlag{
				Name:        "format",
				Usage:       "Format the output. Values: [table | compact | json]",
				Value:       "table",
				Destination: &format,
				Action: func(ctx context.Context, cmd *cli.Command, v string) error {
					return validateListFormat(v, "table", "compact", "json")
				},
				Sources: cli.EnvVars("INCUS_COMPOSE_PS_FORMAT"),
			},
			&cli.BoolFlag{
				Name:        "with-deps",
				Usage:       "Also list linked services",
				Destination: &withDeps,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PS_WITH_DEPS"),
			},
		},
		Before: readOnly,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			p, c, err := loadProject(ctx, g)
			if err != nil {
				return err
			}
			defer func() { _ = c.Done() }()

			resources, err := p.Resources(ctx, c)
			if err != nil {
				c.LogError("Getting project resources in reCreate", "error", err)
				return errLogged.Wrap(err)
			}

			args := filterResourcesArgs{
				OnlyServices:     services,
				WithDependencies: withDeps,
			}
			myResources := filterResources(p, resources, args)

			stack := client.NewStack(c, client.StackWorkers(g.Workers))

			order, err := p.ServiceOrder(false)
			if err != nil {
				c.LogError("Getting the service dependency order", "error", err)
				return errLogged.Wrap(err)
			}
			stack.AddOrdered(order, myResources)

			// Run ensure (without create) to populate resource metadata/state where possible.
			if err := stack.Run(ctx, client.ActionEnsure); err != nil {
				c.LogWarn("Ensuring the stack", "error", err)
			}

			// Collect instance statuses.
			type psEntry struct {
				Service   string   `json:"service,omitempty"`
				Name      string   `json:"name,omitempty"`       // compose resource name
				IncusName string   `json:"incus_name,omitempty"` // actual incus instance name
				Image     string   `json:"image,omitempty"`
				Status    string   `json:"status,omitempty"`
				Addresses []string `json:"addresses,omitempty"`
				Ports     []string `json:"ports,omitempty"`

				ConfigHash    string `json:"config_hash,omitempty"`
				ConfigChanged bool   `json:"config_changed,omitempty"`
			}

			entries := []psEntry{}

			// Helper to add entry if it matches filters (-a and default-running)
			addIfMatches := func(e psEntry) {
				// By default omit non-running unless --all. A paused service
				// still counts, as it does in docker.
				if !all && e.Status != "Running" && e.Status != "Frozen" {
					return
				}
				entries = append(entries, e)
			}

			seenServices := map[string]struct{}{}

			for _, r := range sortResources(stack.All()) {
				if r == nil {
					c.LogDebug("Found a nil resource")
					continue
				}

				if r.Kind() != client.KindInstance {
					// ps only lists instances
					continue
				}

				inst, ok := r.(*client.Instance)
				if !ok {
					continue
				}

				status := "Unknown"
				if r.IsEnsured() {
					status = "Exists"
				}

				// Default entry with minimal info. We'll try to fill from Instance resource if available.
				entry := psEntry{
					Service:   inst.ServiceName(),
					Name:      inst.Name(),
					IncusName: inst.IncusName(),
					Image:     "",
					Status:    status,
					Addresses: []string{},
				}

				// If resource is an Instance resource and has state, use it.
				if inst.IsEnsured() && inst.HasState() {
					base := inst.State().IncusInstance
					state := inst.State().IncusInstanceState
					if base == nil || state == nil {
						continue
					}

					if util.IsTrue(base.Config[client.HealthKeyPrefix+"daemon"]) {
						continue
					}

					entry.Status = state.Status
					entry.Image = inst.Config.Image
					entry.ConfigHash = base.Config[client.ConfigHashKey]
					entry.ConfigChanged = inst.ConfigChanged()
					entry.Ports = psPorts(base.Devices)

					// collect addresses
					for _, nw := range state.Network {
						for _, a := range nw.Addresses {
							if a.Family == "inet" && a.Scope == "global" {
								entry.Addresses = append(entry.Addresses, a.Address)
							}
						}
					}
				}

				addIfMatches(entry)
				if onlyNames {
					seenServices[entry.Service] = struct{}{}
				}
			}

			// Include orphaned instances (instances present in the Incus project but not defined in compose).
			func() {
				incus, err := c.Connection()
				if err != nil {
					return
				}

				instances, err := incus.GetInstances(ctx, c.IncusProject(), &iclient.GetInstancesArgs{Full: true})
				if err != nil {
					// Non-fatal: if we cannot list instances, skip orphan inclusion.
					c.LogDebug("Listing instances for orphans failed", "error", err)
					return
				}

				type instMinimal struct {
					Name    string
					Status  string
					Service string
					Devices map[string]map[string]string
				}
				orphanMap := map[string]instMinimal{}

				for _, inst := range instances {
					name := inst.Name
					status := "Unknown"

					if util.IsTrue(inst.Config[client.HealthKeyPrefix+"daemon"]) {
						continue
					}

					if inst.State != nil && inst.State.Status != "" {
						status = inst.State.Status
					}

					// A one-off is in no resource map, but it is not an orphan
					// either: it says which service it was made from.
					service := "<orphan>"
					if util.IsTrue(inst.Config[project.OneOffKey]) {
						service = inst.Config[project.ServiceLabelKey]
					}

					orphanMap[name] = instMinimal{Name: name, Status: status, Service: service, Devices: inst.Devices}
				}

				// Remove instances that are present in stack
				for _, r := range stack.All() {
					if r == nil {
						continue
					}
					if r.Kind() != client.KindInstance {
						continue
					}
					delete(orphanMap, r.IncusName())
				}

				// Add orphans to entries
				for _, o := range orphanMap {
					name := "<orphan>"
					if o.Service != "<orphan>" {
						name = o.Name
					}

					e := psEntry{
						Service:   o.Service,
						Name:      name,
						IncusName: o.Name,
						Image:     "",
						Status:    o.Status,
						Addresses: []string{},
						Ports:     psPorts(o.Devices),
					}
					if !onlyNames {
						addIfMatches(e)
					}
				}
			}()

			// Orphans come from a map, sort for a stable output.
			slices.SortFunc(entries, func(a, b psEntry) int {
				return strings.Compare(a.IncusName, b.IncusName)
			})

			// Handle quiet and services flags
			w := cmd.Root().Writer
			if w == nil {
				w = os.Stdout
			}

			// If --services: print deduped service names (respecting -a filter)
			if onlyNames {
				services := []string{}
				for s := range seenServices {
					services = append(services, s)
				}
				// Ensure stable order (sort by name)
				slices.Sort(services)
				for _, s := range services {
					_, _ = fmt.Fprintln(w, s)
				}
				return nil
			}

			// If quiet: print Incus instance names only
			if quiet {
				for _, e := range entries {
					_, _ = fmt.Fprintln(w, e.IncusName)
				}
				return nil
			}

			// Output formatting
			switch strings.SplitN(format, ",", 2)[0] {
			case "table", "compact":
				header := []string{"NAME", "SERVICE", "INCUS_NAME", "IMAGE", "STATUS", "ADDRESSES", "PORTS"}
				data := make([][]string, 0, len(entries))
				for _, e := range entries {
					status := e.Status
					if e.ConfigChanged {
						status += " (config changed)"
					}

					data = append(data, []string{
						e.Name,
						e.Service,
						e.IncusName,
						e.Image,
						status,
						strings.Join(e.Addresses, ", "),
						strings.Join(e.Ports, ", "),
					})
				}
				return renderTable(w, format, header, data, noColor(ctx))
			case "json":
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(entries)
			default:
				// should never happen due to flag validation
				return errLogged.Wrap(errors.New("invalid format"))
			}
		},
	}
}
