package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// dnsUpArgs holds the dnsUp() options, mirroring the `dns up` command's flags.
type dnsUpArgs struct {
	Image         string
	Incus         string
	Network       string
	IPv4Address   string
	IPv6Address   string
	Scope         string
	NoMetrics     bool
	Listen        string
	HTTP          string
	Forward       []string
	Suffix        string
	TTL           uint
	ProjectMarker string
	Pull          string
	Timeout       time.Duration
	Workers       int
	Debug         bool
	Trace         bool
	Writer        io.Writer
	AllowTransfer []string
	Progress      *progressRenderer
}

// resolveDNSScope returns the scope for the project, first match wins.
func resolveDNSScope(projectConfig map[string]string, cliScope, composeScope string) string {
	sources := []struct {
		where string
		value string
	}{
		{"the Incus project's " + shared.DNSScopeKey, projectConfig[shared.DNSScopeKey]},
		{"--dns-scope", cliScope},
		{"x-incus-compose.dns.scope", composeScope},
	}

	for _, source := range sources {
		if source.value == "" {
			continue
		}

		return source.value
	}

	return shared.DNSScopeGlobal
}

// dnsUp points the project at a dns, shared or its own.
func dnsUp(ctx context.Context, p *project.Project, c *client.Client, args dnsUpArgs) error {
	if p.ClientConfig.DNS.Disabled {
		c.LogError("DNS is disabled for this project")
		return errLogged.Wrap(errors.New("dns disabled"))
	}

	noColor := noColor(ctx)

	projectConfig, err := c.Global().ProjectConfig(p.Name)
	if err != nil {
		c.LogError("Reading the project config", "error", err)
		return errLogged.Wrap(err)
	}

	scope := resolveDNSScope(projectConfig, args.Scope, p.ClientConfig.DNS.Scope)

	dnsNetwork := p.ClientConfig.DNS.Network
	if args.Network != "" {
		dnsNetwork = args.Network
	}

	dnsIPv4 := p.ClientConfig.DNS.IPv4Address
	if args.IPv4Address != "" {
		dnsIPv4 = args.IPv4Address
	}

	dnsIPv6 := p.ClientConfig.DNS.IPv6Address
	if args.IPv6Address != "" {
		dnsIPv6 = args.IPv6Address
	}

	noMetrics := p.ClientConfig.DNS.NoMetrics || args.NoMetrics

	allowTransfer := p.ClientConfig.DNS.AllowTransfer
	if len(args.AllowTransfer) > 0 {
		allowTransfer = args.AllowTransfer
	}

	forward := p.ClientConfig.DNS.Forwarders
	if len(args.Forward) > 0 {
		forward = args.Forward
	}

	dnsIncus := p.ClientConfig.DNS.Incus
	if args.Incus != "" {
		dnsIncus = args.Incus
	}

	var incus *url.URL
	if dnsIncus != "" {
		incus, err = url.Parse(dnsIncus)
		if err != nil {
			c.LogError("Parsing the dns incus URL failed", "error", err)
			return errLogged.Wrap(errors.New("parsing error"))
		}
	}

	params := dnsParams{
		global:        scope == shared.DNSScopeGlobal,
		image:         resolveImageVersion(args.Image),
		pull:          args.Pull,
		incus:         incus,
		network:       dnsNetwork,
		ipv4Address:   dnsIPv4,
		ipv6Address:   dnsIPv6,
		scope:         scope,
		noMetrics:     noMetrics,
		listen:        args.Listen,
		http:          args.HTTP,
		forward:       forward,
		suffix:        args.Suffix,
		ttl:           args.TTL,
		projectMarker: args.ProjectMarker,
		timeout:       args.Timeout,
		stackWorkers:  args.Workers,
		allowTransfer: allowTransfer,
		trace:         args.Trace,
		xIncus:        p.ClientConfig.DNS.XIncus,
	}

	c.LogDebug("DNS",
		"scope", scope, "image", params.image,
		"network", params.network, "ipv4", params.ipv4Address, "ipv6", params.ipv6Address)

	progress := args.Progress
	if progress != nil {
		progress.Attach(c)
	} else if !args.Debug {
		progress = newProgressRenderer(args.Writer, progressMode(ctx), noColor, "dns up")
		progress.Start(ctx, c)
		defer progress.Stop(c)
	}

	hc := c

	if params.global {
		exists, err := c.InstanceExists(dnsInstanceName(c.IncusProject(), false))
		if err != nil {
			c.LogError("Looking for a project dns", "error", err)
			return errLogged.Wrap(err)
		}

		if exists {
			c.LogInfo("Replacing the project dns with the shared one")

			err = dnsTeardown(ctx, c, false, params.timeout, false)
			if err != nil {
				c.LogError("Removing the project dns", "error", err)
				return errLogged.Wrap(err)
			}
		}

		release, err := upgradeGlobalProject(ctx, c.Global(), params.network)
		if err != nil {
			c.LogError("Upgrading global project", "error", err)
			return errLogged.Wrap(err)
		}
		if release != nil {
			defer release()
		}

		hc, err = c.Global().EnsureProject(
			c.Global().GlobalProject(),
			client.EnsureProjectWithCreate(),
			client.EnsureProjectWithConfig(map[string]string{managedKey: "true"}),
		)
		if err != nil {
			c.LogError("Getting the dns project", "error", err)
			return errLogged.Wrap(err)
		}

		err = hc.Open()
		if err != nil {
			c.LogError("Opening the dns project client", "error", err)
			return errLogged.Wrap(err)
		}
		defer hc.WarnError(hc.Done, "Failure during Client.Done()")
	}

	err = c.Global().AddMissingProjectConfig(p.Name, map[string]string{shared.DNSScopeKey: scope})
	if err != nil {
		c.LogError("Marking the project's dns scope", "error", err)
		return errLogged.Wrap(err)
	}

	if p.ClientConfig.DNS.Transfer || len(allowTransfer) > 0 {
		err = c.Global().UpdateProjectConfig(p.Name, map[string]string{shared.DNSTransferKey: "true"})
		if err != nil {
			c.LogError("Marking the project's dns transfer", "error", err)
			return errLogged.Wrap(err)
		}
	}

	if progress != nil {
		progress.Attach(hc)
	}
	// After the renderer: hooks run last-registered first, so this has to nil
	// the error out before the renderer would draw it.
	hc.IgnoreError(client.ActionStart, client.ErrRunning)

	stack := client.NewStack(hc, client.StackWorkers(params.stackWorkers), client.StackFailFast())

	// Use a clone so instance resources built before DNS defaults are set do
	// not pollute c's cache; only networks are read from the result.
	pResources, err := p.Resources(ctx, c.Clone())
	if err != nil {
		c.LogError("Getting the service resources", "error", err)
		return errLogged.Wrap(err)
	}

	filterArgs := filterResourcesArgs{
		IncludeKinds: []client.Kind{client.KindNetwork},
	}
	myPResources := filterResources(p, pResources, filterArgs)

	order, err := p.ServiceOrder(true)
	if err != nil {
		c.LogError("Getting the service dependency order", "error", err)
		return errLogged.Wrap(err)
	}
	stack.AddOrdered(order, myPResources)

	err = dnsEnsure(ctx, hc, stack, params)
	if err != nil {
		return err
	}

	var resolverNet *client.Network
	var projectNets []*client.Network

	if params.global {
		resolverNet, projectNets, err = setupDNSACLs(ctx, myPResources, hc)
		if err != nil {
			c.LogError("Wiring the shared DNS network", "error", err)
			return errLogged.Wrap(err)
		}
	}

	// After the project networks, so their subnets can be read for the ACL.
	if resolverNet != nil && len(projectNets) > 0 {
		release, err := c.Global().Lock(ctx, "network/"+defaultGlobalNetwork, 30*time.Second)
		if err != nil {
			c.LogError("Locking the shared DNS network", "error", err)
			return errLogged.Wrap(err)
		}
		defer release()

		err = setupResolverACL(ctx, p, resolverNet, myPResources)
		if err != nil {
			c.LogError("Wiring the shared DNS network", "error", err)
			return errLogged.Wrap(err)
		}

		err = client.RunAction(ctx, resolverNet, client.ActionEnsure, client.OptionCreate())
		if err == nil {
			err = client.RunAction(ctx, resolverNet, client.ActionStart)
		}
		if err == nil {
			for _, net := range projectNets {
				peer := dnsPeerName(net)

				err = resolverNet.EnsurePeer(ctx, incusApi.NetworkPeersPost{
					Name:          peer,
					TargetProject: net.IncusProject(),
					TargetNetwork: net.IncusName(),
				})
				if err != nil {
					break
				}

				err = net.EnsurePeer(ctx, incusApi.NetworkPeersPost{
					Name:          peer,
					TargetProject: hc.IncusProject(),
					TargetNetwork: defaultGlobalNetwork,
				})
				if err != nil {
					break
				}
			}
		}

		if err != nil {
			c.LogError("Wiring the shared DNS network", "error", err)
			return errLogged.Wrap(err)
		}
	}

	return nil
}

func dnsPeerName(net *client.Network) string {
	return fmt.Sprintf("%s-%s-dns", net.IncusProject(), net.IncusName())
}

func usedByOtherProject(usedBy []string, projectName string) bool {
	for _, raw := range usedBy {
		u, err := url.Parse(raw)
		if err != nil || !strings.HasPrefix(u.Path, "/1.0/instances/") {
			continue
		}

		owner := u.Query().Get("project")
		if owner == "" {
			owner = incusApi.ProjectDefaultName
		}

		if owner != projectName {
			return true
		}
	}

	return false
}

// setupDNSACLs prepares the mutual peering between each project OVN network and
// the shared resolver's network. The resolver side is created first,
// then the project side, ensuring Incus pairs them immediately with no races.
func setupDNSACLs(ctx context.Context, resources map[string][]client.Resource, resolver *client.Client) (*client.Network, []*client.Network, error) {
	resolverRes, err := resolver.Resource(client.KindNetwork, defaultGlobalNetwork, &client.NetworkConfig{OverrideName: defaultGlobalNetwork})
	if err != nil {
		return nil, nil, err
	}

	resolverNet, ok := resolverRes.(*client.Network)
	if !ok {
		return nil, nil, client.ErrUnknown.WithResource(resolverRes)
	}

	seen := map[[2]string]bool{}
	projectNets := []*client.Network{}

	for _, list := range resources {
		for _, r := range list {
			net, ok := r.(*client.Network)
			if !ok {
				continue
			}

			key := [2]string{net.IncusProject(), net.IncusName()}
			if seen[key] {
				continue
			}

			// Only OVN networks peer; a bridge is reachable through the host.
			if net.Type(ctx) != "ovn" {
				continue
			}

			seen[key] = true
			projectNets = append(projectNets, net)
		}
	}

	return resolverNet, projectNets, nil
}

// setupResolverACL scopes the resolver network to DNS, by CIDR: a peer selector
// would stop the ACL from ever being detached once a project's network is gone.
// It needs the project networks ensured first, to read their subnets.
func setupResolverACL(ctx context.Context, p *project.Project, resolverNet *client.Network, resources map[string][]client.Resource) error {
	seen := map[[2]string]bool{}
	ingress := []incusApi.NetworkACLRule{}

	for _, list := range resources {
		for _, r := range list {
			net, ok := r.(*client.Network)
			if !ok {
				continue
			}

			key := [2]string{net.IncusProject(), net.IncusName()}
			if seen[key] || net.Type(ctx) != "ovn" {
				continue
			}

			seen[key] = true

			subnets, err := net.Subnets(ctx)
			if err != nil {
				return err
			}

			for _, subnet := range subnets {
				for _, proto := range []string{"tcp", "udp"} {
					ingress = append(ingress, incusApi.NetworkACLRule{
						Action:          "allow",
						State:           "enabled",
						Protocol:        proto,
						DestinationPort: "53",
						Source:          subnet,
					})
				}
			}
		}
	}

	if len(ingress) == 0 {
		return nil
	}

	resolverNet.Config.ACL = &incusApi.NetworkACLsPost{
		NetworkACLPost: incusApi.NetworkACLPost{Name: fmt.Sprintf("%s-dns", p.Name)},
		NetworkACLPut:  incusApi.NetworkACLPut{Ingress: ingress},
	}

	return nil
}

// restrictedDNSWarning is why up and down leave DNS alone for a restricted
// certificate. Its shared network and wiring live in the default project only
// on a bridge server, but the trust token the sidecar enrolls with is the
// admin's to mint on any.
const restrictedDNSWarning = "Skipping DNS: its sidecar enrolls with a trust token, which a restricted certificate cannot create"

// removeDNSACLs removes the resolver-side peer and ACL a project added, so its
// networks can be deleted. A no-op unless the project uses the shared dns.
func removeDNSACLs(ctx context.Context, gc *client.GlobalClient, p *project.Project, resources map[string][]client.Resource) error {
	projectConfig, err := gc.ProjectConfig(p.Name)
	if err != nil {
		return err
	}

	if resolveDNSScope(projectConfig, "", p.ClientConfig.DNS.Scope) != shared.DNSScopeGlobal {
		return nil
	}

	// Before the lock, which creates the global project to live in.
	sysClient, err := gc.EnsureProject(gc.GlobalProject())
	if incusApi.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	release, err := gc.Lock(ctx, "network/"+defaultGlobalNetwork, 30*time.Second)
	if err != nil {
		gc.LogError("Locking the shared DNS network", "error", err)
		return err
	}
	defer release()

	err = sysClient.Open()
	if err != nil {
		return err
	}
	defer sysClient.WarnError(sysClient.Done, "Failure during Client.Done()")

	resolverRes, err := sysClient.Resource(client.KindNetwork, defaultGlobalNetwork, &client.NetworkConfig{OverrideName: defaultGlobalNetwork})
	if err != nil {
		return err
	}

	resolverNet, ok := resolverRes.(*client.Network)
	if !ok {
		return client.ErrUnknown.WithResource(resolverRes)
	}

	// Fetch, so the detach has state to work from. Without the resolver network
	// there is no wiring to remove: DNS never ran against this global project.
	err = client.RunAction(ctx, resolverNet, client.ActionEnsure)
	if errors.Is(err, client.ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	// The ACL references the peer, and the peer is mutual, so the order is:
	// ACL, project-side peer, resolver-side peer.
	errs := resolverNet.RemoveACL(ctx, fmt.Sprintf("%s-dns", p.Name))

	seen := map[[2]string]bool{}

	for _, list := range resources {
		for _, r := range list {
			net, ok := r.(*client.Network)
			if !ok {
				continue
			}

			if net.Config.External && !net.IsEnsured() {
				_, lookupErr := net.LookupExternal()
				if lookupErr != nil {
					continue
				}
			}

			key := [2]string{net.IncusProject(), net.IncusName()}
			if seen[key] {
				continue
			}

			if net.Type(ctx) != "ovn" {
				continue
			}

			seen[key] = true

			if net.Config.External {
				incusNet := net.State().IncusNetwork
				if incusNet != nil && usedByOtherProject(incusNet.UsedBy, client.SanitizeProjectName(p.Name)) {
					continue
				}
			}

			peer := dnsPeerName(net)
			errs = errors.Join(errs, net.RemovePeer(ctx, peer))
			errs = errors.Join(errs, resolverNet.RemovePeer(ctx, peer))
		}
	}

	if resolverNet.Type(ctx) != "ovn" {
		return errs
	}

	conn, err := gc.Connection()
	if err != nil {
		return errors.Join(errs, err)
	}

	peers, err := conn.GetNetworkPeers(ctx, resolverNet.IncusProject(), resolverNet.IncusName())
	if err != nil {
		return errors.Join(errs, fmt.Errorf("listing network peers: %w", err))
	}

	// A project deleted by hand leaves dead peers without a target, so only
	// the name from dnsPeerName is left to go by.
	for _, peer := range peers {
		if peer.Status != incusApi.NetworkStatusErrored || peer.TargetProject != "" ||
			!strings.HasPrefix(peer.Name, client.SanitizeProjectName(p.Name)+"-") || !strings.HasSuffix(peer.Name, "-dns") {
			continue
		}

		errs = errors.Join(errs, resolverNet.RemovePeer(ctx, peer.Name))
	}

	return errs
}

// dnsUpGlobal brings the shared daemon up with no compose project to read.
// It marks nothing, so projects still opt in on their own `up`.
func dnsUpGlobal(ctx context.Context, gc *client.GlobalClient, cfg project.XICDNS, args dnsUpArgs) error {
	dnsNetwork := cfg.Network
	if args.Network != "" {
		dnsNetwork = args.Network
	}

	dnsIPv4 := cfg.IPv4Address
	if args.IPv4Address != "" {
		dnsIPv4 = args.IPv4Address
	}

	dnsIPv6 := cfg.IPv6Address
	if args.IPv6Address != "" {
		dnsIPv6 = args.IPv6Address
	}

	noMetrics := cfg.NoMetrics || args.NoMetrics

	allowTransfer := cfg.AllowTransfer
	if len(args.AllowTransfer) > 0 {
		allowTransfer = args.AllowTransfer
	}

	forward := cfg.Forwarders
	if len(args.Forward) > 0 {
		forward = args.Forward
	}

	dnsIncus := cfg.Incus
	if args.Incus != "" {
		dnsIncus = args.Incus
	}

	var incus *url.URL
	if dnsIncus != "" {
		var err error

		incus, err = url.Parse(dnsIncus)
		if err != nil {
			gc.LogError("Parsing the dns incus URL failed", "error", err)
			return errLogged.Wrap(errors.New("parsing error"))
		}
	}

	params := dnsParams{
		global:        true,
		image:         resolveImageVersion(args.Image),
		pull:          args.Pull,
		incus:         incus,
		network:       dnsNetwork,
		ipv4Address:   dnsIPv4,
		ipv6Address:   dnsIPv6,
		scope:         shared.DNSScopeGlobal,
		noMetrics:     noMetrics,
		listen:        args.Listen,
		http:          args.HTTP,
		forward:       forward,
		suffix:        args.Suffix,
		ttl:           args.TTL,
		projectMarker: args.ProjectMarker,
		timeout:       args.Timeout,
		stackWorkers:  args.Workers,
		allowTransfer: allowTransfer,
		trace:         args.Trace,
		xIncus:        cfg.XIncus,
	}

	release, err := upgradeGlobalProject(ctx, gc, dnsNetwork)
	if err != nil {
		gc.LogError("Upgrading global project", "error", err)
		return errLogged.Wrap(err)
	}
	if release != nil {
		defer release()
	}

	hc, err := gc.EnsureProject(
		gc.GlobalProject(),
		client.EnsureProjectWithCreate(),
		client.EnsureProjectWithConfig(map[string]string{managedKey: "true"}),
	)
	if err != nil {
		gc.LogError("Getting the dns project", "error", err)
		return errLogged.Wrap(err)
	}

	err = hc.Open()
	if err != nil {
		gc.LogError("Opening the dns project client", "error", err)
		return errLogged.Wrap(err)
	}
	defer hc.WarnError(hc.Done, "Failure during Client.Done()")

	hc.LogDebug("DNS", "scope", shared.DNSScopeGlobal, "image", params.image)

	if !args.Debug {
		progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor(ctx), "dns up")
		progress.Start(ctx, hc)
		defer progress.Stop(hc)
	}

	// After the renderer: hooks run last-registered first, so this has to nil
	// the error out before the renderer would draw it.
	hc.IgnoreError(client.ActionStart, client.ErrRunning)

	return dnsEnsure(ctx, hc, client.NewStack(hc, client.StackWorkers(params.stackWorkers), client.StackFailFast()), params)
}

// dnsEnsure adds the sidecar to stack, brings it up, and replaces it when
// the image asked for is newer than the one it runs.
func dnsEnsure(ctx context.Context, hc *client.Client, stack *client.Stack, params dnsParams) error {
	params.carry = map[string]string{}

	dInst, dResources, err := dnsGetResources(hc, params)
	if err != nil {
		hc.LogError("Creating dns resources", "error", err)
		return errLogged.Wrap(err)
	}

	stack.Add(dResources...)
	stack.Add(dInst)

	hc.LogDebug("Ensure", "resources", stack.All())

	ensureOpts := []client.Option{client.OptionCreate(), client.OptionTimeout(params.timeout)}

	var wantAlias string
	for _, r := range dResources {
		if r.Kind() == client.KindImage {
			wantAlias = r.IncusName()
			break
		}
	}

	hc.AddHookAfter(func(_ context.Context, action client.Action, r client.Resource, options client.Options, err error) error {
		if options.Create || action != client.ActionEnsure || r.IncusName() != dInst.IncusName() {
			return err
		}

		if errors.Is(err, client.ErrNotFound) {
			return nil
		}

		return err
	})

	lookup := client.NewStack(hc, client.StackWorkers(params.stackWorkers))
	lookup.Add(dInst)

	err = lookup.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, client.OptionTimeout(params.timeout))
	if err != nil {
		hc.LogError("Reading the running dns instance", "error", err)
		return errLogged.Wrap(err)
	}

	var running string
	if info := dInst.State().IncusInstance; info != nil {
		running = info.Config["user.image_alias"]
	}

	fetchImage := !dInst.IsEnsured() ||
		params.pull == "always" ||
		sidecarNeedsUpgrade(running, wantAlias)

	needed := func(r client.Resource) bool {
		if fetchImage {
			return true
		}

		return r.Kind() != client.KindImage && r.Kind() != client.KindStorageVolume
	}

	if fetchImage && params.pull == "always" {
		err = refreshImages(ctx, hc, dResources, params.stackWorkers)
		if err != nil {
			return err
		}
	}

	err = stack.ForActionF(client.ActionEnsure, needed).Run(ctx, client.ActionEnsure, ensureOpts...)
	if err != nil {
		hc.LogError("Creating dns resources", "error", err)
		return errLogged.Wrap(err)
	}

	if info := dInst.State().IncusInstance; info != nil && sidecarNeedsUpgrade(info.Config["user.image_alias"], wantAlias) {
		maps.Copy(params.carry, dnsCarriedConfig(info.Config))

		downStack := client.NewStack(hc, client.StackSortDescending(), client.StackWorkers(params.stackWorkers))

		for _, r := range dResources {
			if r.Kind() != client.KindNetwork && r.Kind() != client.KindImage && r.Kind() != client.KindStorageVolume {
				downStack.Add(r)
			}
		}
		downStack.Add(dInst)

		err := downStack.ForAction(client.ActionStop).Run(ctx, client.ActionStop, client.OptionTimeout(params.timeout))
		if err != nil && !errors.Is(err, client.ErrNotRunning) {
			hc.LogError("Stopping dns resources for a new image", "error", err)
			return errLogged.Wrap(err)
		}

		err = downStack.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete, client.OptionTimeout(params.timeout))
		if err != nil {
			hc.LogError("Deleting dns resources for a new image", "error", err)
			return errLogged.Wrap(err)
		}

		err = stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure, ensureOpts...)
		if err != nil {
			hc.LogError("Creating dns resources", "error", err)
			return errLogged.Wrap(err)
		}
	}

	startNeeded := func(r client.Resource) bool {
		return r.Kind() != client.KindNetwork && needed(r)
	}

	err = stack.ForActionF(client.ActionStart, startNeeded).Run(ctx, client.ActionStart, client.OptionTimeout(params.timeout), client.OptionNoHealthd())
	if err != nil {
		hc.LogError("Starting dns resources", "error", err)
		return errLogged.Wrap(err)
	}

	return nil
}

func newDNSUpCommand(g *globalFlags) *cli.Command {
	var upArgs dnsUpArgs

	return &cli.Command{
		Name:  "up",
		Usage: "Create or recreate the ic-dns sidecar",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "incus",
				Usage:       `Connection URL of the incus to connect to from inside the sidecar. Empty = detect the ip from the bridge we are connected to`,
				Destination: &upArgs.Incus,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_INCUS"),
			},
			&cli.StringFlag{
				Name:        "network",
				Usage:       "Incus bridge for dns to use (default: the network of the project it runs in)",
				Destination: &upArgs.Network,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_NETWORK"),
			},
			&cli.StringFlag{
				Name:        "ipv4",
				Usage:       "Static IPv4 address on the daemon's nic",
				Destination: &upArgs.IPv4Address,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_IPV4"),
			},
			&cli.StringFlag{
				Name:        "ipv6",
				Usage:       "Static IPv6 address on the daemon's nic",
				Destination: &upArgs.IPv6Address,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_IPV6"),
			},
			&cli.StringFlag{
				Name:        "scope",
				Usage:       "Which scope dns uses: `global` (shared, in its own project) or `project` (a sidecar of its own); loses to a scope the project already carries",
				Destination: &upArgs.Scope,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_SCOPE"),
			},
			&cli.BoolFlag{
				Name:        "no-metrics",
				Usage:       "Disable metrics reporting",
				Destination: &upArgs.NoMetrics,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_NO_METRICS"),
			},
			&cli.StringFlag{
				Name:        "listen",
				Usage:       "Address to answer DNS on, UDP and TCP",
				Destination: &upArgs.Listen,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_LISTEN"),
			},
			&cli.StringFlag{
				Name:        "http",
				Usage:       "Address to serve /metrics, /health and /ready on",
				Destination: &upArgs.HTTP,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_HTTP"),
			},
			&cli.StringSliceFlag{
				Name:        "forward",
				Usage:       "Upstream DNS server(s) for names we do not serve",
				Destination: &upArgs.Forward,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_FORWARD"),
			},
			&cli.StringFlag{
				Name:        "suffix",
				Usage:       "TLD every project's zone is built under",
				Destination: &upArgs.Suffix,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_SUFFIX"),
			},
			&cli.UintFlag{
				Name:        "ttl",
				Usage:       "Seconds a record is served for",
				Destination: &upArgs.TTL,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_TTL"),
			},
			&cli.StringFlag{
				Name:        "project-marker",
				Usage:       "Project config `KEY=VALUE` that opts a project in",
				Destination: &upArgs.ProjectMarker,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_PROJECT_MARKER"),
			},
			&cli.StringFlag{
				Name:        "pull",
				Usage:       `Pull image before running ("always"|"missing"|"never"|"policy")`,
				Value:       "policy",
				Destination: &upArgs.Pull,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_PULL"),
			},
			&cli.DurationFlag{
				Name:        "timeout",
				Usage:       "Timeout for creating and starting",
				Value:       10 * time.Second,
				Destination: &upArgs.Timeout,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_TIMEOUT"),
			},
			&cli.StringSliceFlag{
				Name:        "allow-transfer",
				Usage:       "CIDR(s) that may ask for a zone transfer; empty allows nobody",
				Destination: &upArgs.AllowTransfer,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DNS_ALLOW_TRANSFER", "DNS_ALLOW_TRANSFER"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			globalClient, err := clientFromContext(ctx)
			if err != nil {
				return err
			}
			err = globalClient.Connect()
			if err != nil {
				return err
			}

			if globalClient.Restricted() {
				return client.ErrRestricted.WithText("ic-dns enrolls with a trust token, which only the admin can mint; the admin runs it")
			}

			p, err := dnsProject(ctx, g)
			if err != nil {
				globalClient.LogError("Configuring the project", "error", err)
				return errLogged.Wrap(err)
			}

			upArgs.Image = dnsImage()
			upArgs.Workers = g.Workers
			upArgs.Debug = g.Debug
			upArgs.Trace = g.Trace
			upArgs.Writer = cmd.Root().ErrWriter

			if p == nil {
				rp, err := loadRemoteProject(ctx, g)
				if err != nil {
					globalClient.LogError("Configuring the remote project", "error", err)
					return errLogged.Wrap(err)
				}

				return dnsUpGlobal(ctx, globalClient, rp.ClientConfig.DNS, upArgs)
			}

			c, err := globalClient.EnsureProject(
				p.Name,
				client.EnsureProjectWithCreate(),
				client.EnsureProjectWithConfig(p.ClientConfig.XIncus),
			)
			if err != nil {
				globalClient.LogError("Getting the incus project", "error", err)
				return errLogged.Wrap(err)
			}
			defer c.WarnError(c.Done, "Failure during Client.Done()")

			return dnsUp(ctx, p, c, upArgs)
		},
	}
}
