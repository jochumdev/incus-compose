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
	"text/tabwriter"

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

func buildLsEntries(projects []incusApi.Project, instances []incusApi.InstanceFull, excludeProjects []string, all bool, filters []lsNameFilter) []lsEntry {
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
		if !all && len(counts) == 0 {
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

func writeLsOutput(w io.Writer, entries []lsEntry, format string, quiet bool) error {
	if quiet {
		for _, e := range entries {
			_, err := fmt.Fprintln(w, e.Name)
			if err != nil {
				return err
			}
		}

		return nil
	}

	switch format {
	case "table":
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, err := fmt.Fprintln(tw, "NAME\tSTATUS\tCONFIG FILES")
		if err != nil {
			return err
		}

		var errs error
		for _, e := range entries {
			_, err := fmt.Fprintf(tw, "%s\t%s\t%s\n", e.Name, e.Status, e.ConfigFiles)
			errs = errors.Join(errs, err)
		}

		return errors.Join(errs, tw.Flush())
	case "json":
		if entries == nil {
			entries = []lsEntry{}
		}

		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	default:
		return fmt.Errorf("invalid format: %s (must be table or json)", format)
	}
}

func newLsCommand() *cli.Command {
	return &cli.Command{
		Name:     "ls",
		Usage:    "List running compose projects",
		Category: "compose",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "all",
				Aliases: []string{"a"},
				Usage:   "Show all stopped Compose projects",
				Sources: cli.EnvVars("INCUS_COMPOSE_LS_ALL"),
			},
			&cli.BoolFlag{
				Name:    "quiet",
				Aliases: []string{"q"},
				Usage:   "Only display project names",
				Sources: cli.EnvVars("INCUS_COMPOSE_LS_QUIET"),
			},
			&cli.StringFlag{
				Name:  "format",
				Usage: "Format the output. Values: [table | json]",
				Value: "table",
				Action: func(_ context.Context, _ *cli.Command, v string) error {
					if !slices.Contains([]string{"table", "json"}, v) {
						return fmt.Errorf("invalid format: %s (must be table or json)", v)
					}

					return nil
				},
				Sources: cli.EnvVars("INCUS_COMPOSE_LS_FORMAT"),
			},
			&cli.StringSliceFlag{
				Name:    "filter",
				Usage:   "Filter output based on conditions provided",
				Sources: cli.EnvVars("INCUS_COMPOSE_LS_FILTER"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() > 0 {
				return errors.New("ls takes no arguments")
			}

			filters, err := parseLsFilters(cmd.StringSlice("filter"))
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
				client.SanitizeProjectName(cmd.Root().String("image-cache")),
			}

			entries := buildLsEntries(projects, instances, exclude, cmd.Bool("all"), filters)

			w := cmd.Root().Writer
			if w == nil {
				w = os.Stdout
			}

			return writeLsOutput(w, entries, cmd.String("format"), cmd.Bool("quiet"))
		},
	}
}
