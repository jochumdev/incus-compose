package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// errNoDNS is what a dns sub-command reports when there is no daemon to act on.
var errNoDNS = errors.New(
	"no ic-dns is running; bring one up with `incus-compose dns up`")

// dnsTarget is the daemon a dns sub-command acts on.
type dnsTarget struct {
	project  *project.Project
	client   *client.Client
	instance *client.Instance
	scope    string
}

// dnsProject loads the compose project a dns command was run in.
func dnsProject(ctx context.Context, g *globalFlags) (*project.Project, error) {
	p, err := project.New().Load(ctx, buildLoadOptions(ctx, g)...)
	if errors.Is(err, project.ErrNoComposeFile) {
		return nil, nil
	}

	return p, err
}

// matchDNSScope reports whether daemonScope matches the target project.
func matchDNSScope(daemonScope, daemonProject, targetScope, targetProject string) bool {
	if daemonScope == "" || targetScope == "" {
		return false
	}

	if daemonScope == shared.DNSScopeProject {
		return targetScope == shared.DNSScopeProject && daemonProject == targetProject
	}

	if daemonScope == targetScope {
		return true
	}

	for _, s := range strings.Split(daemonScope, ",") {
		if strings.TrimSpace(s) == targetScope {
			return true
		}
	}

	return false
}

// findDNS returns the name and project of the matching ic-dns daemon.
func findDNS(ctx context.Context, c *client.Client) (string, string, error) {
	conn, err := c.Connection()
	if err != nil {
		return "", "", err
	}

	targetConfig, err := c.Global().ProjectConfig(c.IncusProject())
	if err != nil {
		return "", "", err
	}

	targetScope := targetConfig[shared.DNSScopeKey]
	if targetScope == "" {
		targetScope = shared.DNSScopeGlobal
	}

	// 1. Check current project.
	instances, err := conn.GetInstances(ctx, c.IncusProject(), nil)
	if err != nil {
		return "", "", fmt.Errorf("listing instances: %w", err)
	}

	for _, inst := range instances {
		scope := inst.Config[shared.DNSDaemonScopeKey]
		if scope == "" {
			scope = inst.Config[shared.DNSScopeKey]
		}

		if matchDNSScope(scope, c.IncusProject(), targetScope, c.IncusProject()) {
			return inst.Name, c.IncusProject(), nil
		}
	}

	// 2. Check the global project if different from current project.
	globalProj := c.Global().GlobalProject()
	if globalProj != c.IncusProject() {
		sysInstances, err := conn.GetInstances(ctx, globalProj, nil)
		if err == nil {
			for _, inst := range sysInstances {
				scope := inst.Config[shared.DNSDaemonScopeKey]
				if scope == "" {
					scope = inst.Config[shared.DNSScopeKey]
				}

				if matchDNSScope(scope, globalProj, targetScope, c.IncusProject()) {
					return inst.Name, globalProj, nil
				}
			}
		}
	}

	// 3. Check across all visible projects.
	allInstances, err := conn.GetInstancesAllProjects(ctx, nil)
	if err == nil {
		for _, inst := range allInstances {
			if inst.Project == c.IncusProject() || inst.Project == globalProj {
				continue
			}

			scope := inst.Config[shared.DNSDaemonScopeKey]
			if scope == "" {
				scope = inst.Config[shared.DNSScopeKey]
			}

			if matchDNSScope(scope, inst.Project, targetScope, c.IncusProject()) {
				return inst.Name, inst.Project, nil
			}
		}
	}

	return "", "", errNoDNS
}

// resolveDNSTarget finds the daemon to act on and opens the client owning it.
func resolveDNSTarget(ctx context.Context, g *globalFlags, gc *client.GlobalClient) (*dnsTarget, func(), error) {
	p, err := dnsProject(ctx, g)
	if err != nil {
		return nil, nil, fmt.Errorf("configuring the project: %w", err)
	}

	target := &dnsTarget{project: p, scope: shared.DNSScopeGlobal}

	var searchClient *client.Client
	if p != nil {
		c, err := gc.EnsureProject(p.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("getting the incus project: %w", err)
		}

		searchClient = c
	} else {
		c, err := gc.EnsureProject(gc.GlobalProject())
		if errors.Is(err, client.ErrNotFound) {
			return nil, nil, errNoDNS
		}
		if err != nil {
			return nil, nil, fmt.Errorf("getting the %s project: %w", gc.GlobalProject(), err)
		}

		searchClient = c
	}

	err = searchClient.Open()
	if err != nil {
		return nil, nil, fmt.Errorf("opening the project client: %w", err)
	}

	name, proj, err := findDNS(ctx, searchClient)
	if err != nil {
		searchClient.WarnError(searchClient.Done, "Failure during Client.Done()")

		return nil, nil, errNoDNS
	}

	if proj == searchClient.IncusProject() {
		target.client = searchClient
	} else {
		searchClient.WarnError(searchClient.Done, "Failure during Client.Done()")

		target.client, err = gc.EnsureProject(proj)
		if err != nil {
			return nil, nil, fmt.Errorf("getting daemon project %s: %w", proj, err)
		}

		err = target.client.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("opening daemon project client: %w", err)
		}
	}

	done := func() { target.client.WarnError(target.client.Done, "Failure during Client.Done()") }

	res, err := target.client.Resource(client.KindInstance, name, &client.InstanceConfig{})
	if err != nil {
		done()

		return nil, nil, err
	}

	inst, ok := res.(*client.Instance)
	if !ok {
		done()

		return nil, nil, errors.New("unexpected resource type for dns")
	}

	target.instance = inst

	return target, done, nil
}

// resolveDNSIPs finds the matching ic-dns daemon and returns its global IP addresses (IPv4 first, then IPv6).
func resolveDNSIPs(ctx context.Context, c *client.Client, timeout time.Duration) ([]netip.Addr, error) {
	name, proj, err := findDNS(ctx, c)
	if err != nil {
		return nil, err
	}

	targetClient := c
	if proj != c.IncusProject() {
		targetClient, err = c.Global().EnsureProject(proj)
		if err != nil {
			return nil, fmt.Errorf("getting daemon project %s: %w", proj, err)
		}

		err = targetClient.Open()
		if err != nil {
			return nil, fmt.Errorf("opening daemon project client: %w", err)
		}
		defer targetClient.WarnError(targetClient.Done, "Failure during Client.Done()")
	}

	res, err := targetClient.Resource(client.KindInstance, name, &client.InstanceConfig{})
	if err != nil {
		return nil, err
	}

	inst, ok := res.(*client.Instance)
	if !ok {
		return nil, errors.New("unexpected resource type for dns")
	}

	ips, err := inst.WaitIPs(ctx, timeout)
	if err != nil {
		return nil, fmt.Errorf("waiting for dns daemon IP: %w", err)
	}

	seen := map[netip.Addr]bool{}
	var addrs []netip.Addr

	add := func(raw string) {
		addr, parseErr := netip.ParseAddr(raw)
		if parseErr != nil {
			return
		}
		if seen[addr] {
			return
		}
		seen[addr] = true
		addrs = append(addrs, addr)
	}

	for _, iface := range ips {
		for _, raw := range iface.IPv4s {
			add(raw)
		}
	}

	for _, iface := range ips {
		for _, raw := range iface.IPv6s {
			add(raw)
		}
	}

	if len(addrs) == 0 {
		return nil, errors.New("dns daemon has no IP address")
	}

	return addrs, nil
}

// formatHostCIDRs formats addresses as comma-joined host CIDRs (/32 for IPv4, /128 for IPv6).
func formatHostCIDRs(addrs []netip.Addr) string {
	cidrs := make([]string, len(addrs))
	for i, addr := range addrs {
		cidrs[i] = netip.PrefixFrom(addr, addr.BitLen()).String()
	}

	return strings.Join(cidrs, ",")
}

// stampDNSACLSubject fills the resolved @ic-dns ACL subject on networks that reference it.
func stampDNSACLSubject(resources map[string][]client.Resource, subject string) {
	if subject == "" {
		return
	}

	for _, res := range resources {
		for _, r := range res {
			net, ok := r.(*client.Network)
			if !ok {
				continue
			}

			_, wantsDNS := net.Config.ACLSubjects[shared.ACLTargetDNS]
			if wantsDNS {
				net.Config.ACLSubjects[shared.ACLTargetDNS] = subject
			}
		}
	}
}

// backfillDNSConfigs patches the project DNS keys an instance's resolved
// config wants onto the live instance, skipping the keys it already has.
func backfillDNSConfigs(ctx context.Context, inst *client.Instance) error {
	want := map[string]string{}
	for _, k := range []string{"oci.dns.nameservers", "oci.dns.search"} {
		if v, ok := inst.Config.Extensions[k]; ok {
			want[k] = v
		}
	}

	return inst.AddConfigs(ctx, want)
}
