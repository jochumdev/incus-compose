package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"
)

// execCommand implements `incus-compose exec` similar to `docker compose exec`.
func newExecCommand(g *globalFlags) *cli.Command {
	var dryRun bool
	var env []string
	var index int
	var noTTY bool
	var user string
	var group string
	var workdir string

	nthArg := 1
	return &cli.Command{
		Name:          "exec",
		Usage:         "Execute a command in a running instance",
		Category:      "compose",
		ArgsUsage:     "SERVICE COMMAND [ARGS...]",
		ShellComplete: completeServiceFirst(g),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "detach",
				Aliases: []string{"d"},
				Usage:   "Detached mode: Run command in the background",
				Sources: cli.EnvVars("INCUS_COMPOSE_EXEC_DETACH"),
			},
			&cli.BoolFlag{
				Name:        "dry-run",
				Usage:       "Execute command in dry run mode",
				Destination: &dryRun,
			},
			&cli.StringSliceFlag{
				Name:        "env",
				Aliases:     []string{"e"},
				Usage:       "Set environment variables (KEY=VALUE). May be specified multiple times.",
				Destination: &env,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_ENV"),
			},
			&cli.IntFlag{
				Name:        "index",
				Usage:       "Index of the container if service has multiple replicas",
				Value:       0,
				Destination: &index,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_INDEX"),
			},
			&cli.BoolFlag{
				Name:        "no-tty",
				Usage:       "Disable pseudo-TTY allocation. By default a TTY is allocated when available.",
				Aliases:     []string{"T"},
				Destination: &noTTY,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_NO_TTY"),
			},
			&cli.BoolFlag{
				Name:    "privileged",
				Usage:   "Give extended privileges to the process (accepted but not implemented)",
				Sources: cli.EnvVars("INCUS_COMPOSE_EXEC_PRIVILEGED"),
			},
			&cli.StringFlag{
				Name:        "user",
				Aliases:     []string{"u"},
				Usage:       "Run the command as this user",
				DefaultText: `the instance's UID`,
				Destination: &user,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_USER"),
			},
			&cli.StringFlag{
				Name:        "group",
				Aliases:     []string{"g"},
				Usage:       "Run the command as this group",
				DefaultText: `the instance's GID`,
				Destination: &group,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_GROUP"),
			},
			&cli.StringFlag{
				Name:        "workdir",
				Aliases:     []string{"w"},
				Usage:       "Path to workdir directory for this command",
				Destination: &workdir,
				Sources:     cli.EnvVars("INCUS_COMPOSE_EXEC_WORKDIR"),
			},
		},
		StopOnNthArg: &nthArg,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			// Validate args
			args := cmd.Args().Slice()
			if len(args) < 2 {
				return fmt.Errorf("usage: %s SERVICE COMMAND [ARGS...]", cmd.Name)
			}
			service := args[0]
			args = args[1:]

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

			inst, err := serviceInstance(ctx, c, p, service, index)
			if err != nil {
				return err
			}

			iArgs := []string{"exec"}
			if noTTY {
				iArgs = append(iArgs, "--mode", "non-interactive")
			}

			for _, e := range env {
				iArgs = append(iArgs, "--env", e)
			}

			if workdir != "" {
				iArgs = append(iArgs, "--cwd", workdir)
			}

			if user != "" {
				iArgs = append(iArgs, "--user", user)
			} else {
				iArgs = append(iArgs, "--user", strconv.FormatUint(inst.State().UID, 10))
			}

			if group != "" {
				iArgs = append(iArgs, "--group", group)
			} else {
				iArgs = append(iArgs, "--group", strconv.FormatUint(inst.State().GID, 10))
			}

			iArgs = append(iArgs, inst.IncusName())
			// Terminate incus's own flag parsing so a command with leading dashes
			// (e.g. `ls -ln`, `sh -c`) is passed through verbatim.
			iArgs = append(iArgs, "--")
			iArgs = append(iArgs, args...)

			if dryRun {
				execPath, err := exec.LookPath("incus")
				if err != nil {
					return errors.New("'incus' not found in PATH")
				}

				_, err = fmt.Fprintf(cmd.Root().Writer, "%s %s", execPath, strings.Join(iArgs, " "))
				return err
			}

			return runIncus(ctx, cmd.Root().Writer, cmd.Root().ErrWriter, proxyRemote(g.Remote), []string{"INCUS_PROJECT=" + c.IncusProject()}, iArgs...)
		},
	}
}
