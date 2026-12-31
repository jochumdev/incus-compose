package client

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v5"
	incusApi "github.com/lxc/incus/v7/shared/api"

	"github.com/lxc/incus-compose/iclient"
)

// Network interface name limits.
const (
	// maxInterfaceNameLen is the maximum safe length for Linux interface names.
	// While IFNAMSIZ allows 15 chars, some dhclient versions have bugs with names > 13.
	maxInterfaceNameLen = 13

	// networkNameHashLen is the number of base32 characters for the hash portion.
	networkNameHashLen = 10
)

// NetworkConfig configures network creation.
type NetworkConfig struct {
	// Type is the network type (default: "bridge").
	Type string

	// External marks the network as externally managed.
	// External networks must already exist and won't be created or deleted.
	External bool

	// Extensions are Incus network config key-value pairs sourced from the
	// x-incus compose extension. All entries pass through verbatim to the
	// Incus network config on creation.
	Extensions map[string]string

	// OverrideName is the x-incus-compose.network override. For external networks
	// it is probed raw then sanitized before falling back to the compose name.
	OverrideName string

	// ACL, when set, is created and attached to this network.
	ACL *incusApi.NetworkACLsPost

	// ACLNetworks maps network references in ACL rules to their target Network
	// resources so Start can resolve them to peers or CIDRs after Ensure.
	ACLNetworks map[string]*Network

	// ACLSubjects maps symbolic non-network ACL targets (such as `@ic-dns`)
	// to their resolved Incus ACL subjects before Start.
	ACLSubjects map[string]string

	// Peers are the peer relationships to create on this network.
	Peers []incusApi.NetworkPeersPost
}

// NetworkState is what the last fetch read back from Incus.
type NetworkState struct {
	// IncusNetwork is nil until the network is ensured.
	IncusNetwork *incusApi.Network
	ETag         string
}

// Network represents an Incus bridge network.
type Network struct {
	*BaseResource

	client      *Client
	composeName string // original compose name; used as fallback in candidateNames
	created     bool
	Config      NetworkConfig

	// mu serializes the actions; two workers may share one resource object.
	// Nothing the actions call may take it again - it is not reentrant.
	mu sync.Mutex

	// CNames is a map of cnames indexed by target.
	CNames map[string][]string

	// state is swapped whole, so a reader never sees a half-updated network.
	state atomic.Pointer[NetworkState]
}

// GetConfig returns the configuration.
func (c *NetworkConfig) GetConfig() any {
	return c
}

// newNetwork returns an existing Network or creates a new one.
func newNetwork(c *Client, name string, configGetter Config) (*Network, error) {
	if configGetter == nil {
		return nil, ErrUnknownConfig.WithKindName(KindNetwork, name)
	}

	var config *NetworkConfig
	cConfig, ok := configGetter.GetConfig().(*NetworkConfig)
	if !ok {
		return nil, ErrUnknownConfig.WithKindName(KindNetwork, name)
	}
	config = cConfig

	if config.Type == "" || config.Type == "auto" {
		if c.FeaturesNetworks() {
			config.Type = "ovn"
		} else {
			config.Type = "bridge"
		}
	}

	network := &Network{
		BaseResource: NewBaseResource(KindNetwork, name, PriorityNetwork),
		client:       c,
		composeName:  name,
		Config:       *config,
		CNames:       map[string][]string{},
	}

	// Every accessor dereferences this, so it must never be nil.
	network.state.Store(&NetworkState{})

	return network, nil
}

// candidateNames returns the ordered list of Incus network names to probe for
// external networks. Duplicates (e.g. when sanitize(x) == x) are omitted.
// Resolution order:
//  1. OverrideName raw
//  2. OverrideName sanitized
//  3. composeName raw
//  4. composeName sanitized
func (r *Network) candidateNames() []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	prefix := r.client.Config().NetworkPrefix
	project := r.client.project

	if r.Config.OverrideName != "" {
		add(r.Config.OverrideName)
		add(SanitizeNetworkName(project, prefix, r.Config.OverrideName))
	}
	add(r.composeName)
	add(SanitizeNetworkName(project, prefix, r.composeName))

	return out
}

// String is for debugging.
func (r *Network) String() string {
	return fmt.Sprintf("%v(%v)", r.kind, r.IncusName())
}

// IncusName returns the name the network has in Incus. Before a fetch it is
// derived from the compose definition and the client config alone, so it is
// predictable offline; afterwards it is the name it was actually found under,
// which for an external network may be a sanitized fallback.
func (r *Network) IncusName() string {
	incusNet := r.State().IncusNetwork
	if incusNet != nil && incusNet.Name != "" {
		return incusNet.Name
	}

	prefix := r.client.Config().NetworkPrefix

	if r.Config.External {
		if r.Config.OverrideName != "" {
			return r.Config.OverrideName
		}

		return r.composeName
	}

	if r.Config.OverrideName != "" {
		return SanitizeNetworkName("", prefix, r.Config.OverrideName)
	}

	return SanitizeNetworkName(r.client.project, prefix, r.composeName)
}

// IsEnsured returns true if the network state has been fetched from Incus.
func (r *Network) IsEnsured() bool {
	return r.State().IncusNetwork != nil
}

// State returns the network state as of the last fetch. It is replaced whole,
// never written into, so the result stays consistent for as long as it is held.
func (r *Network) State() *NetworkState {
	return r.state.Load()
}

// clearState forgets the fetched network.
func (r *Network) clearState() {
	r.state.Store(&NetworkState{})
}

// LookupExternal reads an external network from Incus, trying the same
// candidate names as Ensure, and returns its config. Unlike Ensure it runs no
// hooks, so it can be called while planning.
func (r *Network) LookupExternal() (map[string]string, error) {
	if !r.Config.External {
		return nil, ErrNotExternal.WithResource(r)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.IsEnsured() {
		return maps.Clone(r.State().IncusNetwork.Config), nil
	}

	var err error
	for _, candidate := range r.candidateNames() {
		err = r.get(r.client.ctx, candidate)
		if err == nil {
			return maps.Clone(r.State().IncusNetwork.Config), nil
		}
	}

	return nil, err
}

// Created returns true if the network was created during the last Ensure call.
func (r *Network) Created() bool {
	return r.created
}

// Ensure retrieves an existing network or creates a new one if args.Create is true.
func (r *Network) Ensure(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	err := r.client.hookBefore(ctx, ActionEnsure, r, options, nil)
	if err != nil {
		return err
	}

	_, err = r.client.GlobalConnection()
	if err != nil {
		return r.client.hookAfter(ctx, ActionEnsure, r, options, err)
	}

	// Try to get existing network.
	// External networks probe each candidate name in resolution order.
	if r.Config.External {
		for _, candidate := range r.candidateNames() {
			if err = r.get(ctx, candidate); err == nil {
				break
			}
		}
	} else {
		err = r.get(ctx, r.IncusName())
	}

	if err == nil {
		err = r.client.hookAfter(ctx, ActionEnsure, r, options, nil)

		return err
	}

	// External networks must exist - don't create them.
	if r.Config.External {
		err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

		return err
	}

	if !options.Create || !errors.Is(err, ErrNotFound) {
		err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

		return err
	}

	err = r.create(ctx)

	// A concurrent creator may have won the race; adopt whatever is there.
	if err != nil && r.get(ctx, r.IncusName()) == nil {
		err = nil
	}

	err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

	return err
}

// Start resolves ACL rules and configures peers and ACLs on the network.
func (r *Network) Start(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	err := r.client.hookBefore(ctx, ActionStart, r, options, nil)
	if err != nil {
		return err
	}

	if !r.IsEnsured() {
		return r.client.hookAfter(ctx, ActionStart, r, options, ErrNotEnsured)
	}

	if r.Config.External {
		return r.client.hookAfter(ctx, ActionStart, r, options, nil)
	}

	var resolved map[string]string
	var unresolved map[string]bool
	var extraPeers []incusApi.NetworkPeersPost

	if r.Config.ACL != nil && len(r.Config.ACLNetworks) > 0 {
		resolved = make(map[string]string, len(r.Config.ACLNetworks))
		localOVN := r.Type(ctx) == "ovn"
		globalProj := SanitizeProjectName(r.client.Global().GlobalProject())
		globalNet := r.client.Global().GlobalNetwork()

		for ref, target := range r.Config.ACLNetworks {
			if globalNet != "" && target.client.IncusProject() == globalProj && target.IncusName() == globalNet {
				err = ErrACLInternalNetwork.WithText(fmt.Sprintf("%q (%s)", ref, globalNet))

				return r.client.hookAfter(ctx, ActionStart, r, options, err)
			}

			if !target.IsEnsured() {
				ensureErr := target.Ensure(ctx, OptionCreate())
				if ensureErr != nil {
					err = fmt.Errorf("network %q: resolving ACL target %q: %w", r.Name(), ref, ensureErr)

					return r.client.hookAfter(ctx, ActionStart, r, options, err)
				}
			}

			if localOVN && target.Type(ctx) == "ovn" {
				targetProj := target.IncusProject()
				targetNet := target.IncusName()
				peerName := SanitizePeerName(targetProj, targetNet)

				existingIdx := slices.IndexFunc(r.Config.Peers, func(p incusApi.NetworkPeersPost) bool {
					return p.TargetProject == targetProj && p.TargetNetwork == targetNet
				})
				if existingIdx >= 0 {
					peerName = SanitizeIncusName(r.Config.Peers[existingIdx].Name, -1)
				} else {
					extraIdx := slices.IndexFunc(extraPeers, func(p incusApi.NetworkPeersPost) bool {
						return p.TargetProject == targetProj && p.TargetNetwork == targetNet
					})
					if extraIdx >= 0 {
						peerName = SanitizeIncusName(extraPeers[extraIdx].Name, -1)
					} else {
						extraPeers = append(extraPeers, incusApi.NetworkPeersPost{
							Name:          peerName,
							TargetProject: targetProj,
							TargetNetwork: targetNet,
						})
					}
				}

				recip := incusApi.NetworkPeersPost{
					Name:          SanitizePeerName(r.IncusProject(), r.IncusName()),
					TargetProject: r.IncusProject(),
					TargetNetwork: r.IncusName(),
				}

				recipErr := r.ensurePeerOn(ctx, targetProj, targetNet, recip, false)
				if recipErr != nil {
					err = fmt.Errorf("network %q: creating reciprocal peer on %s/%s: %w", r.Name(), targetProj, targetNet, recipErr)

					return r.client.hookAfter(ctx, ActionStart, r, options, err)
				}

				resolved[ref] = "@" + r.IncusName() + "/" + peerName
			} else {
				subnets, subErr := target.Subnets(ctx)
				if subErr != nil {
					err = fmt.Errorf("network %q: reading subnets of %q: %w", r.Name(), ref, subErr)

					return r.client.hookAfter(ctx, ActionStart, r, options, err)
				}

				if len(subnets) == 0 {
					err = fmt.Errorf("network %q: target network %q has no IPv4 or IPv6 subnet", r.Name(), ref)

					return r.client.hookAfter(ctx, ActionStart, r, options, err)
				}

				resolved[ref] = strings.Join(subnets, ",")
			}
		}
	}

	if r.Config.ACL != nil && len(r.Config.ACLSubjects) > 0 {
		for ref, sub := range r.Config.ACLSubjects {
			if sub == "" {
				r.client.LogWarn("Skipping ACL rule for unresolved target", "network", r.Name(), "target", ref)
				if unresolved == nil {
					unresolved = map[string]bool{}
				}
				unresolved[ref] = true

				continue
			}

			if resolved == nil {
				resolved = make(map[string]string, len(r.Config.ACLSubjects))
			}
			resolved[ref] = sub
		}
	}

	err = r.ensurePeers(ctx, extraPeers...)
	if err != nil {
		return r.client.hookAfter(ctx, ActionStart, r, options, err)
	}

	err = r.ensureACLs(ctx, resolved, unresolved)

	return r.client.hookAfter(ctx, ActionStart, r, options, err)
}

// IncusProject returns the Incus project that owns this network.
func (r *Network) IncusProject() string {
	if r.client.FeaturesNetworks() {
		return r.client.incusProject
	}

	return incusApi.ProjectDefaultName
}

// readProject is the project to read the network through. A restricted
// certificate may not read the default project, but may view a network
// inherited from it when asked through a project it is trusted for, where
// Incus resolves it to default itself.
func (r *Network) readProject() string {
	if r.client.Global().Restricted() {
		return r.client.incusProject
	}

	return r.IncusProject()
}

// get fetches the network under name, whose daemon-side name it publishes.
func (r *Network) get(ctx context.Context, name string) error {
	conn, err := r.client.GlobalConnection()
	if err != nil {
		return err
	}

	network, eTag, err := conn.GetNetwork(ctx, r.readProject(), name)
	if err != nil && r.Config.External && r.client.FeaturesNetworks() {
		network, eTag, err = conn.GetNetwork(ctx, incusApi.ProjectDefaultName, name)
	}
	if err != nil {
		r.clearState()
		notFound := incusApi.StatusErrorCheck(err, http.StatusNotFound)
		if notFound {
			return ErrNotFound.Wrap(err)
		}

		return err
	}

	r.state.Store(&NetworkState{IncusNetwork: network, ETag: eTag})

	return nil
}

func (r *Network) create(ctx context.Context) error {
	config, err := networkCreateConfig(r.Config.Extensions, r.Config.Type)
	if err != nil {
		return fmt.Errorf("preparing network config for %q: %w", r.Name(), err)
	}

	conn, err := r.client.GlobalConnection()
	if err != nil {
		return err
	}

	if r.Config.Type == "ovn" {
		if config == nil {
			config = map[string]string{}
		}
		if config["network"] == "" {
			// If the user did not explicitly set an uplink network via x-incus-compose.parent,
			// look for an uplink network in the default project with OVN ranges configured.
			defaultNets, netErr := conn.GetNetworks(ctx, incusApi.ProjectDefaultName)
			if netErr == nil {
				var eligible []string
				for _, n := range defaultNets {
					if (n.Type == "bridge" || n.Type == "physical") && (n.Config["ipv4.ovn.ranges"] != "" || n.Config["ipv6.ovn.ranges"] != "") {
						eligible = append(eligible, n.Name)
					}
				}
				if len(eligible) == 1 {
					config["network"] = eligible[0]
				}
			}
		}
	}

	proj := r.IncusProject()
	if r.client.Global().IsClustered() && r.Config.Type != "ovn" {
		members, membersErr := r.client.Global().ClusterMembers()
		if membersErr != nil {
			return fmt.Errorf("creating network %q: listing cluster members: %w", r.Name(), membersErr)
		}

		var nodeConfig, globalConfig map[string]string
		for k, v := range config {
			if isNodeSpecificNetworkConfig(r.Config.Type, k) {
				if nodeConfig == nil {
					nodeConfig = map[string]string{}
				}
				nodeConfig[k] = v
			} else {
				if globalConfig == nil {
					globalConfig = map[string]string{}
				}
				globalConfig[k] = v
			}
		}

		pendingReq := incusApi.NetworksPost{
			Name: r.IncusName(),
			Type: r.Config.Type,
			NetworkPut: incusApi.NetworkPut{
				Config: nodeConfig,
			},
		}

		for _, member := range members {
			pendingErr := conn.CreateNetwork(ctx, proj, pendingReq, &iclient.CreateNetworkArgs{Target: member.ServerName})
			if pendingErr != nil && !incusApi.StatusErrorCheck(pendingErr, http.StatusConflict) {
				return fmt.Errorf("creating pending network %q on %q: %w", r.Name(), member.ServerName, pendingErr)
			}
		}

		config = globalConfig
	}

	// Use client's configured description format for consistency with other resources.
	req := incusApi.NetworksPost{
		Name: r.IncusName(),
		Type: r.Config.Type,
		NetworkPut: incusApi.NetworkPut{
			Description: fmt.Sprintf(r.client.Config().DescriptionFormat, r.Name()),
			Config:      config,
		},
	}

	err = conn.CreateNetwork(ctx, proj, req, nil)
	if err != nil {
		return fmt.Errorf("creating network %q: %w", r.Name(), err)
	}

	// Wait for the network to become ready (Status == Created) using context-aware timeout.
	// This mirrors the pattern used for instances to avoid races in tests that act
	// on networks immediately after creation.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	interval := 100 * time.Millisecond
	for {
		nw, eTag, err := conn.GetNetwork(ctx, proj, r.IncusName())
		if err == nil {
			if nw.Status == incusApi.NetworkStatusCreated || nw.Status == "Created" {
				r.state.Store(&NetworkState{IncusNetwork: nw, ETag: eTag})
				r.created = true

				return nil
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for network %q readiness: %w", r.Name(), ctx.Err())
		case <-time.After(interval):
			// retry
		}
	}
}

func isNodeSpecificNetworkConfig(netType, key string) bool {
	switch key {
	case "bgp.ipv4.nexthop", "bgp.ipv6.nexthop", "bridge.external_interfaces":
		return true
	case "parent":
		return netType != "ovn"
	}

	return false
}

// networkCreateConfig returns the Incus network config to use during creation.
// DHCP ranges are added only when the address is explicit. Auto addresses are
// resolved by Incus during creation, and updating immediately afterward restarts
// dnsmasq and can race with the old dnsmasq process still holding its socket.
//
// DHCPv6 ranges are a bridge option only: OVN rejects them, so its networks are
// left on SLAAC.
func networkCreateConfig(extensions map[string]string, netType string) (map[string]string, error) {
	if len(extensions) == 0 {
		return nil, nil
	}

	config := maps.Clone(extensions)

	if addr := config["ipv4.address"]; addr != "" && addr != "none" && addr != "auto" && config["ipv4.dhcp.ranges"] == "" {
		dhcpRange, err := CalcIPv4DHCPRange(addr)
		if err != nil {
			return nil, fmt.Errorf("calculating IPv4 DHCP range: %w", err)
		}
		config["ipv4.dhcp.ranges"] = dhcpRange
	}

	if addr := config["ipv6.address"]; netType == "bridge" && addr != "" && addr != "none" && addr != "auto" && config["ipv6.dhcp.ranges"] == "" {
		dhcpRange, err := CalcIPv6DHCPRange(addr)
		if err != nil {
			return nil, fmt.Errorf("calculating IPv6 DHCP range: %w", err)
		}
		config["ipv6.dhcp.ranges"] = dhcpRange
		if config["ipv6.dhcp.stateful"] == "" {
			config["ipv6.dhcp.stateful"] = "true"
		}
	}

	return config, nil
}

// Delete removes the network from Incus.
// External networks are never deleted.
func (r *Network) Delete(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.Config.External {
		// External networks are not managed: skip silently, no delete progress.
		r.clearState()

		r.client.resources.Remove(r)
		return nil
	}

	options := NewOptions(opts...)

	err := r.client.hookBefore(ctx, ActionDelete, r, options, nil)
	if err != nil {
		r.clearState()

		r.client.resources.Remove(r)
		return err
	}

	if !r.IsEnsured() {
		r.client.resources.Remove(r)
		return r.client.hookAfter(ctx, ActionDelete, r, options, ErrNotEnsured)
	}

	err = r.get(ctx, r.IncusName())
	if err != nil {
		// Already gone server side
		r.client.resources.Remove(r)
		return r.client.hookAfter(ctx, ActionDelete, r, options, ErrNotFound.WithSeverity(SeverityWarn).Wrap(err))
	}

	conn, err := r.client.GlobalConnection()
	if err != nil {
		return err
	}

	err = r.deleteACLs(ctx)
	if err != nil {
		r.clearState()

		r.client.resources.Remove(r)
		return r.client.hookAfter(ctx, ActionDelete, r, options, err)
	}

	err = r.deletePeers(ctx)
	if err != nil {
		r.clearState()

		r.client.resources.Remove(r)
		return r.client.hookAfter(ctx, ActionDelete, r, options, err)
	}

	err = conn.DeleteNetwork(ctx, r.IncusProject(), r.IncusName())
	r.clearState()

	r.client.resources.Remove(r)
	return r.client.hookAfter(ctx, ActionDelete, r, options, err)
}

// PatchConfig merges config keys into the network configuration on Incus.
func (r *Network) PatchConfig(ctx context.Context, config map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(config) == 0 {
		return nil
	}

	conn, err := r.client.GlobalConnection()
	if err != nil {
		return err
	}

	err = retry.New(
		retry.Context(ctx),
		retry.Attempts(10),
		retry.Delay(100*time.Millisecond),
		retry.DelayType(retry.FixedDelay),
		retry.LastErrorOnly(true),
		retry.RetryIf(isConcurrencyConflict),
	).Do(func() error {
		net, etag, readErr := conn.GetNetwork(ctx, r.IncusProject(), r.IncusName())
		if readErr != nil {
			return readErr
		}

		put := incusApi.NetworkPut{
			Description: net.Description,
			Config:      config,
		}

		updateErr := conn.PatchNetwork(ctx, r.IncusProject(), r.IncusName(), put, etag)
		if updateErr != nil {
			return updateErr
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("patching network %q config: %w", r.Name(), err)
	}

	if r.Config.Extensions == nil {
		r.Config.Extensions = make(map[string]string)
	}
	maps.Copy(r.Config.Extensions, config)

	err = r.get(ctx, r.IncusName())
	if err != nil {
		return fmt.Errorf("refreshing network %q state: %w", r.Name(), err)
	}

	return nil
}

// isConcurrencyConflict reports whether err is a transient concurrency conflict:
// an HTTP 412 (Precondition Failed / ETag mismatch), HTTP 409 (Conflict), or an
// OVN transaction collision (OVSDB constraint or referential integrity violation).
func isConcurrencyConflict(err error) bool {
	if err == nil {
		return false
	}

	if incusApi.StatusErrorCheck(err, http.StatusPreconditionFailed) || incusApi.StatusErrorCheck(err, http.StatusConflict) {
		return true
	}

	msg := strings.ToLower(err.Error())

	// "object not found" is libovsdb's ErrNotFound: a concurrent update removed
	// the OVN row this one was about to change. Incus reports it from many call
	// sites (routes, router SNAT, ACL port groups), each with its own prefix,
	// so the suffix is matched rather than each site. setupRouterSubnetRoutes
	// drops the wrapped error, so its message has no suffix and is matched as is.
	return strings.Contains(msg, "referential integrity violation") ||
		strings.Contains(msg, "constraint violation") ||
		strings.Contains(msg, "failed getting acl usage") ||
		strings.Contains(msg, "object not found") ||
		strings.Contains(msg, "failed to retrieve currently set routes") ||
		strings.Contains(msg, "failed to load project")
}

// updateDNSAliases reads raw.dnsmasq from Incus, replaces records for
// ownedServices with newIPs (preserving all other records), and writes back.
// Non-bridge networks are skipped: raw.dnsmasq is a bridge-only option.
// Setting raw.dnsmasq disables AppArmor for the dnsmasq process (not containers).
// The update is idempotent: if the resulting config is unchanged, dnsmasq is not restarted.
// It reports whether raw.dnsmasq was updated.
func (r *Network) updateDNSAliases(ctx context.Context, ownedServices []string, newIPs map[string][]string) (bool, error) {
	if !r.IsEnsured() {
		return false, nil
	}

	conn, err := r.client.GlobalConnection()
	if err != nil {
		return false, err
	}

	err = retry.New(
		retry.Context(ctx),
		retry.Attempts(10),
		retry.Delay(100*time.Millisecond),
		retry.DelayType(retry.FixedDelay),
		retry.LastErrorOnly(true),
		retry.RetryIf(isConcurrencyConflict),
	).Do(func() error {
		net, etag, readErr := conn.GetNetwork(ctx, r.readProject(), r.IncusName())
		if readErr != nil {
			return fmt.Errorf("reading network %q: %w", r.Name(), readErr)
		}

		if net.Type != "bridge" || !net.Managed {
			r.client.LogDebug("skipping service DNS records: network is not a managed bridge", "network", r.Name(), "type", net.Type)
			return nil
		}

		cAddresses, cCnames, cExtra := DNSmasqParse(net.Config["raw.dnsmasq"])

		// Delete owned.
		maps.DeleteFunc(cAddresses, func(k string, _ []string) bool {
			return slices.Contains(ownedServices, k)
		})

		// Copy new.
		maps.Copy(cAddresses, newIPs)

		userRaw, userFound := r.Config.Extensions["raw.dnsmasq"]

		var s strings.Builder
		s.WriteString(dnsmasqRecords(cAddresses))
		if len(cExtra) > 0 {
			fmt.Fprintf(&s, "%s\n", cExtra)
		}

		for oldTarget, oldCnames := range cCnames {
			_, ok := r.CNames[oldTarget]
			if !ok {
				fmt.Fprintf(&s, "cname=%s,%s\n", strings.Join(oldCnames, ","), oldTarget)
			}
		}
		for target, cnames := range r.CNames {
			oldCnames, exists := cCnames[target]
			if !exists {
				fmt.Fprintf(&s, "cname=%s,%s\n", strings.Join(cnames, ","), target)
			} else {
				for _, oldCname := range oldCnames {
					if !slices.Contains(cnames, oldCname) {
						cnames = append(cnames, oldCname)
					}
				}
				fmt.Fprintf(&s, "cname=%s,%s\n", strings.Join(cnames, ","), target)
			}
		}

		if userFound {
			existing := map[string]struct{}{}
			for _, line := range strings.Split(cExtra, "\n") {
				line = strings.TrimSpace(line)
				if line != "" {
					existing[line] = struct{}{}
				}
			}
			for _, line := range strings.Split(userRaw, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				if _, ok := existing[line]; ok {
					continue
				}
				fmt.Fprintf(&s, "%s\n", line)
			}
		}

		raw := s.String()

		r.client.LogDebug("dnsmasq", "raw", raw)

		// Check same config.
		if net.Config["raw.dnsmasq"] == raw {
			return nil
		}

		put := net.Writable()
		if put.Config == nil {
			put.Config = map[string]string{}
		}
		if raw == "" {
			delete(put.Config, "raw.dnsmasq")
		} else {
			put.Config["raw.dnsmasq"] = raw
		}

		updateErr := conn.UpdateNetwork(ctx, r.IncusProject(), r.IncusName(), put, etag)
		if updateErr != nil {
			return updateErr
		}

		return nil
	})

	// A restricted certificate may use a network shared from the default
	// project but not edit it. The instances still run; only their service
	// names do not resolve on that network.
	if incusApi.StatusErrorCheck(err, http.StatusForbidden) {
		r.client.LogWarn("Skipping service DNS records: the certificate may not edit the network", "network", r.Name(), "error", err)

		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("updating dnsmasq records for network %q: %w", r.Name(), err)
	}

	return true, nil
}

var (
	_ Resource   = (*Network)(nil)
	_ EnsureAble = (*Network)(nil)
	_ StartAble  = (*Network)(nil)
	_ DeleteAble = (*Network)(nil)
)

// SanitizeNetworkName generates a network interface name from project and network name.
// Returns a deterministic, unique name that fits within Linux interface name limits.
func SanitizeNetworkName(projectName, prefix, networkName string) string {
	full := networkName
	if projectName != "" {
		full = fmt.Sprintf("%s-%s", projectName, networkName)
	}

	full = strings.ReplaceAll(full, "_", "-")

	if len(full) <= maxInterfaceNameLen {
		return full
	}

	return shortNetworkName(prefix, full)
}

// shortNetworkName generates a short, deterministic name from a longer input.
func shortNetworkName(prefix, full string) string {
	hash := sha256.Sum256([]byte(full))

	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash[:])
	encoded = strings.ToLower(encoded)

	return prefix + encoded[:networkNameHashLen]
}

// CalcIPv4DHCPRange calculates an Incus-format DHCP range for an IPv4 bridge network.
func CalcIPv4DHCPRange(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", fmt.Errorf("parsing IPv4 CIDR %q: %w", cidr, err)
	}

	prefix = prefix.Masked()

	bits := prefix.Bits()
	if bits > 30 {
		return "", fmt.Errorf("IPv4 prefix /%d too small for DHCP range (need at most /30)", bits)
	}

	hostBits := uint(32 - bits)
	staticEnd := uint64(1) << (hostBits - 2)
	lastUsable := (uint64(1) << hostBits) - 2

	networkAddr := prefix.Addr()
	dhcpStart := addOffset(networkAddr, staticEnd)
	dhcpEnd := addOffset(networkAddr, lastUsable)

	return fmt.Sprintf("%s-%s", dhcpStart, dhcpEnd), nil
}

// CalcIPv6DHCPRange calculates an Incus-format DHCP range for an IPv6 bridge network.
func CalcIPv6DHCPRange(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", fmt.Errorf("parsing IPv6 CIDR %q: %w", cidr, err)
	}

	prefix = prefix.Masked()
	networkAddr := prefix.Addr()

	dhcpStart := addOffset(networkAddr, 0x100)
	dhcpEnd := addOffset(networkAddr, 0xffff)

	return fmt.Sprintf("%s-%s", dhcpStart, dhcpEnd), nil
}

// addOffset adds an integer offset to a netip.Addr (IPv4 or IPv6).
func addOffset(addr netip.Addr, offset uint64) netip.Addr {
	b := addr.As16()

	v := uint64(b[8])<<56 | uint64(b[9])<<48 | uint64(b[10])<<40 | uint64(b[11])<<32 |
		uint64(b[12])<<24 | uint64(b[13])<<16 | uint64(b[14])<<8 | uint64(b[15])
	v += offset

	b[8] = byte(v >> 56)
	b[9] = byte(v >> 48)
	b[10] = byte(v >> 40)
	b[11] = byte(v >> 32)
	b[12] = byte(v >> 24)
	b[13] = byte(v >> 16)
	b[14] = byte(v >> 8)
	b[15] = byte(v)

	result := netip.AddrFrom16(b)
	if addr.Is4() {
		result = result.Unmap()
	}

	return result
}
