package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"

	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
)

// runIncus runs the local incus binary with env on top of the process's own.
// A remote is passed on as INCUS_REMOTE: incus has no --remote flag, the
// environment is the only way to point the child at the server we are talking
// to, which also overrides an INCUS_REMOTE it inherited.
func runIncus(ctx context.Context, stdout, stderr io.Writer, remote string, env []string, args ...string) error {
	path, err := exec.LookPath("incus")
	if err != nil {
		return errors.New("'incus' not found in PATH")
	}

	if remote != "" {
		env = append(env, "INCUS_REMOTE="+remote)
	}

	execCmd := exec.CommandContext(ctx, path, args...) //nolint:gosec
	execCmd.Stdin = os.Stdin
	execCmd.Stdout = stdout
	execCmd.Stderr = stderr
	execCmd.Env = append(os.Environ(), env...)

	// The child wrote its own stderr, so reporting the error again would say it twice.
	err = execCmd.Run()
	if err != nil {
		return errLogged.Wrap(err)
	}

	return nil
}

// proxyRemote is the remote the proxied incus commands run against.
// INCUS_REMOTE is read first: the child inherits it, so it decides which server
// the child reaches anyway, and an explicit --remote cannot overrule it there.
func proxyRemote(cmd *cli.Command) string {
	remote := os.Getenv("INCUS_REMOTE")
	if remote != "" {
		return remote
	}

	return cmd.Root().String("remote")
}

// loadProject loads the compose project and gets its per-project Incus client,
// which the caller has to Open() unless it only reads. The Incus project has to
// exist unless the caller passes client.EnsureProjectWithCreate(), which makes
// it with the x-incus config.
func loadProject(ctx context.Context, cmd *cli.Command, opts ...client.EnsureProjectOption) (*project.Project, *client.Client, error) {
	globalClient, err := clientFromContext(ctx)
	if err != nil {
		return nil, nil, err
	}

	err = globalClient.Connect()
	if err != nil {
		return nil, nil, err
	}

	p, err := project.New().Load(ctx, buildLoadOptions(ctx, cmd)...)
	if err != nil {
		globalClient.LogError("Configuring the project", "error", err)
		return nil, nil, errLogged.Wrap(err)
	}

	opts = append(opts,
		client.EnsureProjectWithConfig(p.ClientConfig.XIncus),
		client.EnsureProjectWithNetworkDriver(p.ClientConfig.Network.Driver),
	)

	c, err := globalClient.EnsureProject(p.Name, opts...)
	if err != nil {
		globalClient.LogError("Getting the incus project", "error", err)
		return nil, nil, errLogged.Wrap(err)
	}

	return p, c, nil
}

// serviceInstance resolves a compose service and replica index to its ensured
// instance.
func serviceInstance(ctx context.Context, c *client.Client, p *project.Project, service string, index int) (*client.Instance, error) {
	// Without KeepSurplus the ensure below deletes a replica `up --scale` added.
	allResources, err := p.Resources(ctx, c, project.ResourcesKeepSurplus())
	if err != nil {
		c.LogError("Getting project resources", "error", err)
		return nil, errLogged.Wrap(err)
	}

	resources, ok := allResources[service]
	if !ok {
		c.LogError("No service", "service", service)
		return nil, errLogged.Wrap(client.ErrNotFound.WithText("service not found"))
	}

	instances := []*client.Instance{}
	for _, r := range resources {
		i, ok := r.(*client.Instance)
		if ok && i.ServiceName() == service {
			instances = append(instances, i)
		}
	}

	// Surplus replicas come highest first; shorter names first puts web-2 before web-10.
	slices.SortStableFunc(instances, func(a, b *client.Instance) int {
		return cmp.Or(cmp.Compare(len(a.IncusName()), len(b.IncusName())), cmp.Compare(a.IncusName(), b.IncusName()))
	})

	if len(instances) == 0 {
		c.LogError("No instance for service", "service", service)
		return nil, errLogged.Wrap(client.ErrNotFound.WithText("service instance not found"))
	}

	if index < 0 || index >= len(instances) {
		c.LogError("Not enough instances", "have", len(instances), "expected", index)
		return nil, errLogged.Wrap(client.ErrNotFound.WithText("not enough instances"))
	}

	inst := instances[index]

	err = client.RunAction(ctx, inst, client.ActionEnsure)
	if err != nil {
		c.LogError("Failed to ensure the instance", "error", err)
		return nil, errLogged.Wrap(fmt.Errorf("failed to ensure the instance: %w", err))
	}

	return inst, nil
}

type filterResourcesArgs struct {
	OnlyServices     []string
	WithDependencies bool
	// Reverse includes services that depend on OnlyServices (reverse deps).
	// Use for stop/down; leave false for start/up which only need forward deps.
	Reverse bool

	// IncludeKinds and ExcludeKinds are mutualy exclusive, use one of both.
	IncludeKinds []client.Kind
	ExcludeKinds []client.Kind
}

// discoveredResources returns after minus before, minus the excluded kinds.
func discoveredResources(before []client.Resource, after []client.Resource, exclude []client.Kind) []client.Resource {
	held := make(map[client.Resource]struct{}, len(before))
	for _, r := range before {
		held[r] = struct{}{}
	}

	found := []client.Resource{}

	for _, r := range after {
		_, ok := held[r]
		if ok || slices.Contains(exclude, r.Kind()) {
			continue
		}

		found = append(found, r)
	}

	return found
}

func filterResources(p *project.Project, in map[string][]client.Resource, args filterResourcesArgs) map[string][]client.Resource {
	result := map[string][]client.Resource{}

	if len(args.IncludeKinds) > 0 && len(args.ExcludeKinds) > 0 {
		return nil
	}

	if len(args.OnlyServices) > 0 {
		for _, s := range args.OnlyServices {
			resources, ok := in[s]
			if !ok {
				continue
			}

			result[s] = resources
		}
	} else {
		result = in
	}

	if args.WithDependencies && len(args.OnlyServices) > 0 {
		if args.Reverse {
			// Reverse: pull in services that depend on OnlyServices (for stop/down).
			for _, svc := range p.Services {
				for depName := range svc.DependsOn {
					if !slices.Contains(args.OnlyServices, depName) {
						continue
					}

					resources, ok := in[svc.Name]
					if !ok {
						continue
					}

					result[svc.Name] = resources
				}
			}
		} else {
			// Forward: pull in services that OnlyServices depend on (for start/up).
			for _, s := range args.OnlyServices {
				svc, ok := p.Services[s]
				if !ok {
					continue
				}

				for depName := range svc.DependsOn {
					resources, ok := in[depName]
					if !ok {
						continue
					}

					result[depName] = resources
				}
			}
		}
	}

	if args.ExcludeKinds != nil {
		for n, res := range result {
			newRes := []client.Resource{}

			for _, r := range res {
				if r.Kind() == client.KindInstance || !slices.Contains(args.ExcludeKinds, r.Kind()) {
					newRes = append(newRes, r)
				}
			}

			result[n] = newRes
		}
	} else if args.IncludeKinds != nil {
		for n, res := range result {
			newRes := []client.Resource{}

			for _, r := range res {
				if slices.Contains(args.IncludeKinds, r.Kind()) {
					newRes = append(newRes, r)
				}
			}
			result[n] = newRes
		}
	}

	return result
}
