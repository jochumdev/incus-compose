package main

import (
	"context"
	"slices"
	"strings"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// declaredInstanceNames collects every Incus instance name from the full
// project resource map (before service filtering).
func declaredInstanceNames(resources map[string][]client.Resource) map[string]struct{} {
	names := map[string]struct{}{}
	for _, res := range resources {
		for _, r := range res {
			if r == nil || r.Kind() != client.KindInstance {
				continue
			}

			names[r.IncusName()] = struct{}{}
		}
	}

	return names
}

// filterOrphanInstances returns incus-compose-managed service instances that
// are not in declared, excluding sidecars, one-offs, and temp instances.
func filterOrphanInstances(instances []incusApi.InstanceFull, declared map[string]struct{}) []incusApi.InstanceFull {
	var orphans []incusApi.InstanceFull

	for _, inst := range instances {
		_, ok := declared[inst.Name]
		if ok {
			continue
		}

		if !util.IsTrue(inst.Config[managedKey]) || inst.Config[project.ServiceLabelKey] == "" {
			continue
		}

		if util.IsTrue(inst.Config[client.HealthKeyPrefix+"daemon"]) ||
			inst.Config[shared.DNSDaemonScopeKey] != "" ||
			util.IsTrue(inst.Config[project.OneOffKey]) ||
			util.IsTrue(inst.Config[client.TempInstanceKey]) {
			continue
		}

		orphans = append(orphans, inst)
	}

	slices.SortFunc(orphans, func(a, b incusApi.InstanceFull) int {
		return strings.Compare(a.Name, b.Name)
	})

	return orphans
}

// findOrphanInstances lists the Incus project and returns removable orphaned
// service instances that are not in resources.
func findOrphanInstances(ctx context.Context, c *client.Client, resources map[string][]client.Resource) ([]incusApi.InstanceFull, error) {
	conn, err := c.Connection()
	if err != nil {
		return nil, err
	}

	instances, err := conn.GetInstances(ctx, c.IncusProject(), nil)
	if err != nil {
		return nil, err
	}

	return filterOrphanInstances(instances, declaredInstanceNames(resources)), nil
}

// orphanResources builds client Instance resources for the given orphans with
// ServiceName populated so DNSWatcher can refresh bridge DNS records.
func orphanResources(c *client.Client, orphans []incusApi.InstanceFull) ([]client.Resource, error) {
	resList := make([]client.Resource, 0, len(orphans))
	for _, o := range orphans {
		res, err := c.Resource(client.KindInstance, o.Name, &client.InstanceConfig{
			ServiceName: o.Config[project.ServiceLabelKey],
		})
		if err != nil {
			return nil, err
		}

		resList = append(resList, res)
	}

	return resList, nil
}

// removeOrphanInstances stops and deletes the given orphaned instances without
// touching persistent storage volumes.
func removeOrphanInstances(ctx context.Context, c *client.Client, orphans []incusApi.InstanceFull, workers int, timeout time.Duration) error {
	resList, err := orphanResources(c, orphans)
	if err != nil {
		return err
	}

	orphanStack := client.NewStack(c, client.StackSortDescending(), client.StackWorkers(workers))
	orphanStack.Add(resList...)

	err = orphanStack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure)
	if err != nil {
		return err
	}

	opts := []client.Option{
		client.OptionForce(),
		client.OptionTimeout(timeout),
		client.OptionNoHealthd(),
	}

	err = orphanStack.ForAction(client.ActionStop).Run(ctx, client.ActionStop, opts...)
	if err != nil {
		return err
	}

	return orphanStack.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete, opts...)
}
