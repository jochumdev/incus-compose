package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

type lsEntry struct {
	Name        string `json:"Name"`
	Status      string `json:"Status"`
	ConfigFiles string `json:"ConfigFiles"`
}

type lsNameFilter struct {
	value string
	re    *regexp.Regexp
}

func parseLsFilters(raw []string) ([]lsNameFilter, error) {
	filters := make([]lsNameFilter, 0, len(raw))

	for _, entry := range raw {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid filter %q: expected key=value", entry)
		}

		if key != "name" {
			return nil, fmt.Errorf("invalid filter %q", key)
		}

		re, err := regexp.Compile(val)
		if err != nil {
			return nil, fmt.Errorf("invalid filter regex %q: %w", val, err)
		}

		filters = append(filters, lsNameFilter{value: val, re: re})
	}

	return filters, nil
}

func lsInstanceStatus(inst incusApi.InstanceFull) string {
	switch inst.StatusCode {
	case incusApi.Running:
		return "running"
	case incusApi.Stopped:
		return "exited"
	case incusApi.Frozen:
		return "paused"
	default:
		if inst.Status != "" {
			return strings.ToLower(inst.Status)
		}

		return "unknown"
	}
}

func buildLsEntries(projects []incusApi.Project, instances []incusApi.InstanceFull, excludeProjects []string, all, empty bool, filters []lsNameFilter) []lsEntry {
	managed := make(map[string]map[string]int)

	for _, proj := range projects {
		if !util.IsTrue(proj.Config[managedKey]) {
			continue
		}

		if slices.Contains(excludeProjects, proj.Name) {
			continue
		}

		if len(filters) > 0 && !slices.ContainsFunc(filters, func(f lsNameFilter) bool {
			return f.value == proj.Name || f.re.MatchString(proj.Name)
		}) {
			continue
		}

		managed[proj.Name] = map[string]int{}
	}

	for _, inst := range instances {
		counts, ok := managed[inst.Project]
		if !ok {
			continue
		}

		if util.IsTrue(inst.Config[client.HealthKeyPrefix+"daemon"]) ||
			inst.Config[shared.DNSDaemonScopeKey] != "" ||
			util.IsTrue(inst.Config[project.OneOffKey]) {
			continue
		}

		status := lsInstanceStatus(inst)
		if !all && status != "running" && status != "paused" {
			continue
		}

		counts[status]++
	}

	entries := []lsEntry{}

	for _, name := range slices.Sorted(maps.Keys(managed)) {
		counts := managed[name]
		if !empty && len(counts) == 0 {
			continue
		}

		parts := make([]string, 0, len(counts))
		for _, status := range slices.Sorted(maps.Keys(counts)) {
			parts = append(parts, fmt.Sprintf("%s(%d)", status, counts[status]))
		}

		entries = append(entries, lsEntry{
			Name:        name,
			Status:      strings.Join(parts, ", "),
			ConfigFiles: "",
		})
	}

	return entries
}

func writeLsOutput(w io.Writer, entries []lsEntry, format string, quiet, noColor bool) error {
	if quiet {
		for _, e := range entries {
			_, err := fmt.Fprintln(w, e.Name)
			if err != nil {
				return err
			}
		}

		return nil
	}

	switch strings.SplitN(format, ",", 2)[0] {
	case "table", "compact":
		header := []string{"NAME", "STATUS", "CONFIG FILES"}
		data := make([][]string, 0, len(entries))
		for _, e := range entries {
			data = append(data, []string{e.Name, e.Status, e.ConfigFiles})
		}

		return renderTable(w, format, header, data, noColor)
	case "json":
		if entries == nil {
			entries = []lsEntry{}
		}

		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	default:
		return fmt.Errorf("invalid format: %s (must be table, compact or json)", format)
	}
}

func newLsCommand(g *globalFlags) *cli.Command {
	var all bool
	var empty bool
	var quiet bool
	var format string
	var filter []string

	return &cli.Command{
		Name:     "ls",
		Usage:    "List running compose projects",
		Category: "compose",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:        "all",
				Aliases:     []string{"a"},
				Usage:       "Show all stopped Compose projects",
				Destination: &all,
				Sources:     cli.EnvVars("INCUS_COMPOSE_LS_ALL"),
			},
			&cli.BoolFlag{
				Name:        "empty",
				Usage:       "Like --all, and show projects without instances",
				Destination: &empty,
				Sources:     cli.EnvVars("INCUS_COMPOSE_LS_EMPTY"),
			},
			&cli.BoolFlag{
				Name:        "quiet",
				Aliases:     []string{"q"},
				Usage:       "Only display project names",
				Destination: &quiet,
				Sources:     cli.EnvVars("INCUS_COMPOSE_LS_QUIET"),
			},
			&cli.StringFlag{
				Name:        "format",
				Usage:       "Format the output. Values: [table | compact | json]",
				Value:       "table",
				Destination: &format,
				Action: func(_ context.Context, _ *cli.Command, v string) error {
					return validateListFormat(v, "table", "compact", "json")
				},
				Sources: cli.EnvVars("INCUS_COMPOSE_LS_FORMAT"),
			},
			&cli.StringSliceFlag{
				Name:        "filter",
				Usage:       "Filter output based on conditions provided",
				Destination: &filter,
				Sources:     cli.EnvVars("INCUS_COMPOSE_LS_FILTER"),
			},
		},
		Before: readOnly,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() > 0 {
				return errors.New("ls takes no arguments")
			}

			filters, err := parseLsFilters(filter)
			if err != nil {
				return err
			}

			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}

			err = globalClient.Connect()
			if err != nil {
				return err
			}

			conn, err := globalClient.Connection()
			if err != nil {
				return err
			}

			projects, err := conn.GetProjects(ctx)
			if err != nil {
				globalClient.LogError("Listing projects", "error", err)
				return errLogged.Wrap(err)
			}

			instances, err := conn.GetInstancesAllProjects(ctx, nil)
			if err != nil {
				globalClient.LogError("Listing instances", "error", err)
				return errLogged.Wrap(err)
			}

			exclude := []string{
				client.SanitizeProjectName(globalClient.GlobalProject()),
				client.SanitizeProjectName(g.ImageCache),
			}

			entries := buildLsEntries(projects, instances, exclude, all || empty, empty, filters)

			w := cmd.Root().Writer
			if w == nil {
				w = os.Stdout
			}

			return writeLsOutput(w, entries, format, quiet, noColor(ctx))
		},
	}
}
