package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/kballard/go-shellquote"
	incusApi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/pkg/sftp"

	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/shared"
)

// Reader wraps bytes.Reader to add a no-op Close.
type Reader struct {
	*bytes.Reader
}

// NewReaderFromBytes returns the given ClosingBufferReader from the given bytes.
func NewReaderFromBytes(b []byte) *Reader {
	return &Reader{bytes.NewReader(b)}
}

// Close is a noop.
func (cb *Reader) Close() error {
	return nil
}

// InstanceFile represents a file to push to an instance after creation.
type InstanceFile struct {
	Target string

	// Give either "File", "Content" or "Reader"
	File    string
	Content io.ReadSeekCloser

	// Owner of the pushed file. Nil uses the instance's oci.uid/oci.gid.
	Owner     *Owner
	Mode      int
	NoMKDir   bool
	DirMode   int
	Overwrite bool
}

// Hash returns the hex sha256 of the file's content. A File-backed file is
// read from disk; a Content-backed file is seeked to the start first, so
// hashing reads it whole even when an earlier push drained the reader
// (pushFile re-seeks before pushing either way). A file with neither hashes
// as empty content.
func (f InstanceFile) Hash() (string, error) {
	if f.File != "" && f.Content == nil {
		content, err := os.ReadFile(f.File)
		if err != nil {
			return "", err
		}
		f.Content = NewReaderFromBytes(content)
	}
	if f.Content == nil {
		f.Content = NewReaderFromBytes(nil)
	}
	_, err := f.Content.Seek(0, io.SeekStart)
	if err != nil {
		return "", err
	}
	content, err := io.ReadAll(f.Content)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:]), nil
}

// ConfigHashKey is the instance label holding the hash of its service.
const ConfigHashKey = "user.label.incus-compose.config-hash"

// ImageOverrideKey is the instance key an updater sets to the image the
// instance runs instead of its service's.
const ImageOverrideKey = "user.incus-compose.image-override"

// ImageOverrideOfKey is the instance key an updater sets to the service image
// the override replaces, as user.image_alias holds it.
const ImageOverrideOfKey = "user.incus-compose.image-override-of"

// ImageOverridden reports whether an image override in config is in force for
// a service whose image resource has the IncusName image, the name create
// writes to user.image_alias. One set against another image is not: the
// compose file has moved on since the updater set it.
func ImageOverridden(config map[string]string, image string) bool {
	return config[ImageOverrideKey] != "" && config[ImageOverrideOfKey] == image
}

// InstanceConfig configures instance creation.
type InstanceConfig struct {
	// ServiceName represents the compose service name.
	ServiceName string

	// Type is the instance type (container or VM).
	Type incusApi.InstanceType

	// Image is the OCI image to create the instance from.
	Image string

	// ImageOverride, when set, is the image to create the instance from
	// instead of Image, carried over from the instance this one replaces.
	// Image stays the service's: the override is recorded against it.
	ImageOverride string

	// ConfigHash is the service hash, empty for one-offs and internal instances.
	ConfigHash string

	// Ensured Resources that this instance depends on.
	Resources []Resource

	// Devices are devices attached before instance creation (networks, proxies).
	Devices []InstanceDevice

	// Files are files pushed into the instance after creation.
	// Map key is the target path in the instance.
	Files []InstanceFile

	// Extensions contains Incus instance configuration options.
	Extensions map[string]string

	// ExtraDevices contains additional raw device configurations.
	ExtraDevices map[string]map[string]string

	// Profiles is the instance's full Incus profile list, from
	// x-incus-compose.profiles. Same semantics as `incus launch --profile`:
	// set verbatim, not merged with the implicit "default" profile - a list
	// that omits "default" means the instance won't carry it. Nil leaves
	// Incus's own default (the "default" profile) untouched.
	Profiles []string

	// NoRootDevice takes the root disk from the instance's profile instead.
	NoRootDevice bool

	// Dependencies maps dependency Incus instance names to the required health
	// status (HealthStatusHealthy, HealthStatusStarting, HealthStatusUnhealthy).
	// Instance.Start() blocks until all dependencies reach the required status.
	Dependencies map[string]string

	// Priority if set sets the instance priority to this instead PriorityInstance.
	Priority int

	// Entrypoint overrides the image entrypoint (compose `entrypoint:`). Nil
	// means unset; a non-nil value discards the image's default command.
	Entrypoint []string

	// Command overrides the image command (compose `command:`).
	Command []string

	// NoAutoVolumes leaves the paths the image declares as volumes to Incus,
	// instead of giving each one a volume of the service's own.
	NoAutoVolumes bool

	// Owner the instance runs as. Nil resolves User, then the image.
	Owner *Owner

	// User is the compose `user:` override, `uid[:gid]` or the names the
	// image's own /etc/passwd and /etc/group give them. Ignored unless Owner
	// is nil.
	User string

	// GroupAdd is the Compose `group_add` list of numeric supplementary GIDs.
	GroupAdd []string

	// Target is the cluster member or @group to place the instance on.
	Target string

	// WorkingDir is the compose `working_dir:` override of the image's WORKDIR.
	WorkingDir string

	// IgnoreStack indicates this instance should not be executed by the stack worker pool.
	IgnoreStack bool

	// PreRun holds init container instances run to completion before this instance starts.
	PreRun []*Instance

	// PostRun holds commands executed inside the container after this instance starts.
	PostRun []PostRunHook
}

// PostRunHook defines a command to execute inside the instance after it starts.
type PostRunHook struct {
	Command     []string
	User        string
	Privileged  bool
	WorkingDir  string
	Environment map[string]string
}

// GetConfig returns the configuration.
func (c *InstanceConfig) GetConfig() any {
	return c
}

const (
	// healthPollInterval only re-reads the published state, so it costs no requests.
	healthPollInterval = 100 * time.Millisecond

	// healthRecheckInterval is the backstop for a verdict the listener missed.
	healthRecheckInterval = 10 * time.Second
)

type InstanceState struct {
	// State - nil means not ensured.
	IncusInstance *incusApi.Instance
	ETag          string

	// // UID/GID from the config or extracted from container (for volume shifting).
	UID uint64
	GID uint64

	IncusInstanceState *incusApi.InstanceState
}

// Instance represents an Incus container or virtual machine.
type Instance struct {
	*BaseResource

	client    *Client
	incusName string
	created   bool
	Config    InstanceConfig

	// mu serializes the actions; two workers may share one resource object.
	// Nothing the actions call may take it again - it is not reentrant.
	mu sync.Mutex

	// deleteMarked indicates that this instance will be deleted after Ensure(),
	// this is for down scaling instances.
	deleteMarked bool

	// image is for internal use in create operations.
	image *Image

	// state is swapped whole, so a reader never sees a half-updated instance.
	state atomic.Pointer[InstanceState]
}

func newInstance(c *Client, name string, configGetter Config) (*Instance, error) {
	if configGetter == nil {
		return nil, ErrUnknownConfig.WithKindName(KindInstance, name)
	}

	var config *InstanceConfig
	cConfig, ok := configGetter.GetConfig().(*InstanceConfig)
	if !ok {
		return nil, ErrUnknownConfig.WithKindName(KindInstance, name)
	}
	config = cConfig

	if config.Priority == 0 {
		config.Priority = PriorityInstance
	}

	// Set defaults
	if config.Type == "" {
		config.Type = incusApi.InstanceTypeContainer
	}
	if config.Extensions == nil {
		config.Extensions = make(map[string]string)
	}

	inst := &Instance{
		BaseResource: NewBaseResource(KindInstance, name, config.Priority),
		client:       c,
		incusName:    SanitizeIncusName(name, -1),
		Config:       *config,
	}

	// Every accessor dereferences this, so it must never be nil.
	inst.state.Store(&InstanceState{})

	return inst, nil
}

// String is for debugging.
func (r *Instance) String() string {
	return fmt.Sprintf("%v(%v)", r.kind, r.incusName)
}

// IncusName returns the sanitized instance name used in Incus.
func (r *Instance) IncusName() string {
	return r.incusName
}

// IsEnsured returns true if the instance has been fetched/created.
func (r *Instance) IsEnsured() bool {
	curr := r.state.Load()

	return curr.IncusInstance != nil
}

// State returns the instance state as of the last fetch. It is replaced whole,
// never written into, so the result stays consistent for as long as it is held.
func (r *Instance) State() *InstanceState {
	return r.state.Load()
}

// ConfigChanged reports whether the instance's hash label differs; no label is not a change.
func (r *Instance) ConfigChanged() bool {
	info := r.State().IncusInstance
	if info == nil || r.Config.ConfigHash == "" {
		return false
	}

	hash, ok := info.Config[ConfigHashKey]

	return ok && hash != r.Config.ConfigHash
}

// clearState forgets the fetched instance.
func (r *Instance) clearState() {
	r.state.Store(&InstanceState{})
}

// Created returns true if the instance was created during the last Ensure call.
func (r *Instance) Created() bool {
	return r.created
}

// ServiceName returns the compose service name which has been set by the config.
func (r *Instance) ServiceName() string {
	return r.Config.ServiceName
}

// Ignored reports whether the instance should be ignored by stack operations.
func (r *Instance) Ignored() bool {
	return r.Config.IgnoreStack
}

// WaitIPs polls the instance state until each attached NIC reports its
// expected global addresses (IPv4 always, IPv6 too unless the network or this
// NIC's own attachment disables it) or the timeout elapses. A freshly started
// container may not have its DHCP lease(s) yet, so this gives it time. On
// timeout it returns an error: DNSWatcher registers an AAAA-equivalent record
// for any address family it waited for, so a missing one must not pass silently.
//
// An instance with no NIC device returns no addresses and no error at once:
// with nothing attached, no address is missing. A NIC that is configured but
// never gets an address still times out.
//
// Incus has no lifecycle event for a NIC acquiring an address, so this cannot
// rely on the event-driven fetch() calls alone - it re-fetches itself on an
// interval. The device to network map comes from the instance and does not
// change while we wait; only its state does, which ips() reads each round.
//
// Those rounds read into a state of their own, so a read taken before ic-healthd
// reported cannot rewind the status another instance is waiting on. The instance
// state is published once, from the round that succeeded.
func (r *Instance) WaitIPs(ctx context.Context, timeout time.Duration) ([]InterfaceIPs, error) {
	networkIpv6 := r.expectedIPv6()

	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	curr := &InstanceState{}

	for {
		r.client.LogDebug("Waiting for IPs", "instance", r)

		err := r.fetch(ctx, curr)
		if err != nil {
			return nil, err
		}

		info := curr.IncusInstance
		if info == nil {
			return nil, ErrNotEnsured.WithResource(r)
		}

		if info.StatusCode != incusApi.Running {
			return nil, ErrNotRunning.WithText("in ips")
		}

		// compose-go gives a service with `network_mode` set no networks, so its
		// instance has no NIC and no address will ever come. Read the
		// instance's devices rather than r.Config.Devices: a NIC can also
		// arrive as a raw x-incus-compose device.
		hasNIC := false
		for _, device := range info.Devices {
			if device["type"] == "nic" {
				hasNIC = true
				break
			}
		}

		if !hasNIC {
			r.state.Store(curr)

			return nil, nil
		}

		state := curr.IncusInstanceState
		if state == nil {
			return nil, ErrNotFound.WithText("no state fetched")
		}

		ips := []InterfaceIPs{}

		for sDevice, sNetwork := range state.Network {
			if sNetwork.Type == "loopback" || sNetwork.Addresses == nil {
				continue
			}

			device, ok := info.Devices[sDevice]
			if !ok {
				continue
			}

			iPv4s := []string{}
			iPv6s := []string{}
			for _, addr := range sNetwork.Addresses {
				if addr.Scope != "global" || addr.Address == "" {
					continue
				}

				switch addr.Family {
				case "inet":
					iPv4s = append(iPv4s, addr.Address)
				case "inet6":
					iPv6s = append(iPv6s, addr.Address)
				}
			}

			if len(iPv4s) < 1 && len(iPv6s) < 1 {
				continue
			}

			netName := device["network"]
			if netName == "" {
				netName = device["parent"]
			}

			ips = append(ips, InterfaceIPs{Network: netName, IPv4s: iPv4s, IPv6s: iPv6s})
		}

		if len(ips) > 0 && !r.missingIPv6(ips, networkIpv6) {
			// A library user reads State() after this returns. Nothing writes
			// curr again, and the round that found the addresses is the newest
			// read there is, so publishing it beats fetching once more.
			r.state.Store(curr)

			return ips, nil
		}

		select {
		case <-deadline.Done():
			return nil, NewError("timeout waiting for an IP address").WithText(fmt.Sprintf(
				"after %v; a container whose process exits right after start never reports one - check it actually stays running, e.g. `incus-compose incus start --console %s`",
				timeout, r.IncusName(),
			))
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// expectedIPv6 reports, per network, whether a global IPv6 address is required.
// Incus brings up IPv6 automatically on OCI containers unless the network (or
// this NIC's own attachment) disables it. External networks opt out entirely:
// we never configure them ourselves, and whether they actually hand out IPv6
// isn't something we can reliably know from our side.
func (r *Instance) expectedIPv6() map[string]bool {
	networkIpv6 := map[string]bool{}

	for _, dev := range r.Config.Devices {
		if dev.Config.DeviceType != InstanceDeviceTypeNic {
			continue
		}

		networkName := dev.Config.NetworkName
		needsIPv6 := false

		net, ok := dev.Config.Network.(*Network)
		if ok {
			networkName = net.IncusName()
			needsIPv6 = !net.Config.External

			v, extOk := net.Config.Extensions["ipv6.address"]
			if extOk && v == "none" {
				needsIPv6 = false
			}
		}

		// A device-level override (e.g. x-incus ipv6.address: none on this
		// specific attachment) takes priority over the network's own setting.
		v, extOk := dev.Config.Extensions["ipv6.address"]
		if extOk && v == "none" {
			needsIPv6 = false
		}

		if networkName != "" {
			networkIpv6[networkName] = needsIPv6
		}
	}

	return networkIpv6
}

// missingIPv6 reports whether a network that must hand out IPv6 has not yet.
func (r *Instance) missingIPv6(ips []InterfaceIPs, networkIpv6 map[string]bool) bool {
	for _, ip := range ips {
		if len(ip.IPv6s) > 0 {
			continue
		}

		ipv6, ok := networkIpv6[ip.Network]
		if !ok {
			r.client.LogWarn("Found an unknown network", "resource", r, "network", ip.Network)
			continue
		}

		if ipv6 {
			return true
		}
	}

	return false
}

// HasState returns true if the instance's runtime state was fetched.
func (r *Instance) HasState() bool {
	return r.State().IncusInstanceState != nil
}

// fetch reads the instance. A nil state publishes it as the instance's own,
// which is what the event listener does; a non-nil one is filled instead and
// nothing shared is touched, so a poll cannot rewind what the listener stored.
func (r *Instance) fetch(ctx context.Context, state *InstanceState) error {
	// Incus answers "Invalid PID -1" for the state of an instance whose main
	// process is just gone, and "Stopped" a moment later.
	return retry.New(
		retry.Context(ctx),
		retry.Attempts(20),
		retry.Delay(250*time.Millisecond),
		retry.DelayType(retry.FixedDelay),
		retry.LastErrorOnly(true),
		retry.RetryIf(func(err error) bool {
			return strings.Contains(err.Error(), "Invalid PID")
		}),
	).Do(func() error {
		return r.fetchOnce(ctx, state)
	})
}

func (r *Instance) fetchOnce(ctx context.Context, state *InstanceState) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	// Fresh instance. The ETag covers the editable config only, not StatusCode,
	// so it cannot be used to skip this.
	instance, etag, err := conn.GetInstance(ctx, r.client.incusProject, r.incusName, nil)
	if err != nil {
		return err
	}

	newState := &InstanceState{}

	newState.IncusInstance = &instance.Instance
	newState.ETag = etag

	if r.Config.Owner != nil {
		newState.UID, newState.GID = r.Config.Owner.UID, r.Config.Owner.GID
	} else {
		var err error
		newState.UID, newState.GID, err = extractUIDGID(newState.IncusInstance)
		if err != nil {
			return ErrInvalidFormat.WithText("extracting uid/gid").Wrap(err)
		}
	}

	newState.IncusInstanceState, _, err = conn.GetInstanceState(ctx, r.client.incusProject, r.incusName)
	if err != nil {
		return err
	}

	if state == nil {
		r.state.Store(newState)

		return nil
	}

	*state = *newState

	return nil
}

// Ensure retrieves an existing instance or creates a new one if args.Create is true.
func (r *Instance) Ensure(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	scaleDown, err := r.ensure(ctx, opts...)
	r.mu.Unlock()

	if err != nil || !scaleDown {
		return err
	}

	options := NewOptions(opts...)

	err = r.Stop(ctx, OptionTimeout(options.Timeout), OptionForce())
	if err != nil {
		return err
	}

	return r.Delete(ctx)
}

// ensure fetches or creates the instance. The bool reports a marked instance
// the caller must tear down, which Stop and Delete do outside mu.
func (r *Instance) ensure(ctx context.Context, opts ...Option) (bool, error) {
	options := NewOptions(opts...)

	if err := r.client.hookBefore(ctx, ActionEnsure, r, options, nil); err != nil {
		return false, err
	}

	// Try to get existing
	// Check if exists
	err := r.fetch(ctx, nil)
	if err == nil {
		readOnly := r.client.globalClient.readOnly.Load()

		// Keys only: a changed value still needs --recreate.
		if !readOnly {
			addErr := r.addMissingConfig(ctx)
			if addErr != nil {
				return false, r.client.hookAfter(ctx, ActionEnsure, r, options, addErr)
			}
		}

		// The volumes it carries outlive the run that made them.
		for _, dev := range r.prefetchDevices() {
			_, adoptErr := r.client.Resource(KindStorageVolume,
				prefetchVolumeName(r.Config.ServiceName, dev["path"]),
				&StorageVolumeConfig{Pool: dev["pool"]})
			if adoptErr != nil {
				return false, r.client.hookAfter(ctx, ActionEnsure, r, options, adoptErr)
			}
		}

		err = r.ensured()
		err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

		return err == nil && r.deleteMarked && !readOnly, err
	}

	if !options.Create {
		err = ErrNotFound.Wrap(err)
		err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

		if r.deleteMarked {
			// Just remove the resource
			r.client.resources.Remove(r)
		}

		return false, err
	}

	err = r.create(ctx, opts...)
	err = r.client.hookAfter(ctx, ActionEnsure, r, options, err)

	return false, err
}

func (r *Instance) ensured() error {
	if r.Config.Image == "" {
		info := r.State().IncusInstance

		if alias, ok := info.Config["user.image_alias"]; ok {
			r.Config.Image = alias
		} else {
			r.Config.Image = r.client.ResolveImageFingerprint(info.Config["volatile.base_image"])
		}
	}

	return nil
}

func (r *Instance) create(ctx context.Context, opts ...Option) error {
	options := NewOptions(opts...)

	var groupIDs []string
	if len(r.Config.GroupAdd) > 0 {
		if r.Config.Type == incusApi.InstanceTypeVM {
			return fmt.Errorf("group_add is not supported for virtual machines")
		}

		groupIDs = make([]string, 0, len(r.Config.GroupAdd))
		seen := make(map[string]bool, len(r.Config.GroupAdd))
		for _, groupID := range r.Config.GroupAdd {
			id, err := strconv.ParseUint(groupID, 10, 32)
			if err != nil {
				return fmt.Errorf("invalid group_add GID %q: must be an unsigned 32-bit integer", groupID)
			}

			normalized := strconv.FormatUint(id, 10)
			if seen[normalized] {
				continue
			}

			seen[normalized] = true
			groupIDs = append(groupIDs, normalized)
		}
	}

	// Can't create an instance without an image
	if r.Config.Image == "" {
		return ErrImageRequired
	}

	if r.Config.Resources != nil {
		for _, rDep := range r.Config.Resources {
			if !rDep.IsEnsured() {
				return ErrDependencyNotEnsured.WithResource(rDep)
			}
		}
	}

	imageName := r.Config.Image
	if r.Config.ImageOverride != "" {
		imageName = r.Config.ImageOverride
	}

	imageResource, err := r.client.Resource(KindImage, imageName, &ImageConfig{})
	if err != nil {
		return err
	}

	image, ok := imageResource.(*Image)
	if !ok {
		return ErrUnknown.WithResource(imageResource)
	}

	// The image must have been ensured first. If its Ensure failed (e.g. the
	// pull errored), IncusAlias is nil; fail cleanly instead of dereferencing it.
	if !image.IsEnsured() {
		r.client.LogDebug("Dependency", "image", image)
		return ErrDependencyNotEnsured.WithResource(image)
	}

	r.image = image

	if r.Config.IgnoreStack && len(r.Config.Command) > 0 {
		vol, entrypoint, err := r.client.EnsureTools(ctx)
		if err != nil {
			return fmt.Errorf("ensuring tools volume: %w", err)
		}

		toolsVol := r.client.config.ToolsVolume
		hasTools := false
		for _, dev := range r.Config.Devices {
			if dev.Name == toolsVol {
				hasTools = true
				break
			}
		}
		if !hasTools {
			r.Config.Devices = append(r.Config.Devices, InstanceDevice{
				Name: toolsVol,
				Config: InstanceDeviceConfig{
					DeviceType: InstanceDeviceTypeDisk,
					Disk: InstanceDeviceDiskConfig{
						StorageVolumeConfig: &StorageVolumeConfig{Pool: vol.Config.Pool},
						Source:              vol.IncusName(),
						Path:                r.client.config.ToolsMount,
						ReadOnly:            true,
					},
				},
			})
		}

		r.Config.Entrypoint = []string{entrypoint}
	}

	config := map[string]string{}

	imageState := image.State()

	// Local: the fetch below resolves it from the created instance.
	owner := r.Config.Owner

	if owner == nil {
		// The compose override wins over the image's own USER, and either may
		// name a user only the image's /etc/passwd resolves.
		user := r.Config.User
		if user == "" {
			user = imageState.OCIUser
		}

		if user != "" {
			owner, err = image.ResolveUser(ctx, user)
			if err != nil {
				return err
			}
		} else {
			// The image's own ids, so volumes are created with the right
			// shifted config before the instance is.
			owner = &Owner{UID: imageState.UID, GID: imageState.GID}
		}
	}

	entrypoint := resolveEntrypoint(imageState.Entrypoint, r.Config.Entrypoint, r.Config.Command)
	if entrypoint != "" {
		config["oci.entrypoint"] = entrypoint
	}

	if r.Config.WorkingDir != "" {
		config["oci.cwd"] = r.Config.WorkingDir
	}

	// Store UID/GID. An explicit compose `user:` always wins over the
	// image's own: a named image user lands as 0 in imageState while the
	// created instance resolves it against the image's /etc/passwd, so
	// imageState alone cannot tell "same" from "overridden to 0".
	if !image.NativeIncus() {
		if r.Config.User != "" || owner.UID != imageState.UID {
			config["oci.uid"] = strconv.FormatUint(owner.UID, 10)
		}
		if r.Config.User != "" || owner.GID != imageState.GID {
			config["oci.gid"] = strconv.FormatUint(owner.GID, 10)
		}
	}

	// Store the image name
	config["user.image_alias"] = image.IncusName()

	// The service's image even here, so the override stays in force against it.
	if r.Config.ImageOverride != "" {
		service, err := r.client.Resource(KindImage, r.Config.Image, nil)
		if err != nil {
			return err
		}

		config["user.image_alias"] = service.IncusName()
		config[ImageOverrideKey] = r.Config.ImageOverride
		config[ImageOverrideOfKey] = service.IncusName()
	}

	// Deliberately not an Extension: addMissingConfig would stamp it on an
	// older instance and mark a drifted one current.
	if r.Config.ConfigHash != "" {
		config[ConfigHashKey] = r.Config.ConfigHash
	}

	// A healthcheck the compose file declares replaces the image's, disabled or
	// not, so the image is only read where compose said nothing about health.
	_, composeTest := r.Config.Extensions[HealthKeyPrefix+"test"]
	if !composeTest && !util.IsFalse(r.Config.Extensions[shared.HealthEnabledKey]) {
		ociHealthConfig(config, imageState.Healthcheck)
	}

	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	target := r.Config.Target
	if r.client.globalClient.IsClustered() {
		target, err = r.resolveLocalVolumeTarget(ctx, conn, target, r.Config.Devices)
		if err != nil {
			return err
		}
	}

	devCount := len(r.Config.Devices)
	err = r.prefetchVolumes(ctx, image, owner, target)
	if err != nil {
		return err
	}

	if r.client.globalClient.IsClustered() && len(r.Config.Devices) > devCount {
		target, err = r.resolveLocalVolumeTarget(ctx, conn, target, r.Config.Devices[devCount:])
		if err != nil {
			return err
		}
	}

	resolved := slices.Clone(r.Config.Devices)

	type claimedPort struct {
		proto string
		port  uint32
	}
	var claimed []claimedPort
	created := false
	defer func() {
		if created {
			return
		}

		for _, p := range claimed {
			r.client.globalClient.releasePort(p.proto, p.port)
		}
	}()

	// Reserve fixed host ports before claiming auto ports so this instance and
	// concurrent creates in the same process do not hand them out.
	for i := range resolved {
		proxy := resolved[i].Config.Proxy
		if resolved[i].Config.DeviceType != InstanceDeviceTypeProxy || proxy.ListenPort == 0 {
			continue
		}

		r.client.globalClient.reservePort(proxy.ListenType, proxy.ListenPort)
	}

	// Not Incus's listen port 0: forkproxy binds a kernel-chosen port but Incus
	// records it nowhere, and a NAT proxy cannot use it at all.
	for i := range resolved {
		proxy := &resolved[i].Config.Proxy
		// An empty Proxy is a raw device from x-incus-compose.devices.
		if resolved[i].Config.DeviceType != InstanceDeviceTypeProxy || proxy.ListenPort != 0 || *proxy == (InstanceDeviceProxyConfig{}) {
			continue
		}

		if proxy.PortFrom != "" {
			for _, other := range resolved {
				if other.Name == proxy.PortFrom {
					proxy.ListenPort = other.Config.Proxy.ListenPort
				}
			}

			continue
		}

		proxy.ListenPort, err = r.client.globalClient.ClaimPort(ctx, proxy.ListenType, proxy.ListenRange,
			r.incusName+"/"+resolved[i].Name)
		if err != nil {
			return fmt.Errorf("device %q: %w", resolved[i].Name, err)
		}

		claimed = append(claimed, claimedPort{proto: proxy.ListenType, port: proxy.ListenPort})
	}

	// Build devices map after volumes are resolved.
	devices, err := r.buildDevices(resolved)
	if err != nil {
		return err
	}

	// Get image info from project
	incusImage, _, err := conn.GetImage(ctx, r.client.incusProject, imageState.IncusAlias.Target, nil)
	if err != nil {
		return ErrNotFound.WithText("getting image").Wrap(err)
	}

	// Copy users project / x-incus config.
	// This is after all our configs so we allow users to override it.
	maps.Copy(config, r.Config.Extensions)

	if len(groupIDs) > 0 {
		raw := config["raw.lxc"]
		hasInitGroups := false
		for _, line := range strings.Split(raw, "\n") {
			key, _, hasValue := strings.Cut(line, "=")
			if hasValue && strings.TrimSpace(key) == "lxc.init.groups" {
				hasInitGroups = true
				break
			}
		}

		if !hasInitGroups {
			if raw != "" && !strings.HasSuffix(raw, "\n") {
				raw += "\n"
			}

			raw += "lxc.init.groups = " + strings.Join(groupIDs, ",") + "\n"
			config["raw.lxc"] = raw
		}
	}

	// Shim https://github.com/lxc/incus/pull/4128
	// The key exists only in LXC >= 7.0 (environment_runtime_hooks); older LXC
	// refuses the config and nothing starts. Incus 7.6 drops it the same way.
	if r.client.globalClient.LXCHookPath() && r.Config.Type == incusApi.InstanceTypeContainer {
		raw := config["raw.lxc"]
		if !strings.Contains(raw, "lxc.environment.hooks") {
			if raw != "" && !strings.HasSuffix(raw, "\n") {
				raw += "\n"
			}

			raw += "lxc.environment.hooks = PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n"
			config["raw.lxc"] = raw
		}
	}

	_, hasStatus := config[HealthStatusKey]

	if options.Healthd {
		// Healthd should wait until we allow it to work with it.
		config[HealthStoppedKey] = "true"
	} else if !hasStatus {
		// Without a daemon nothing will ever report on this instance.
		config[HealthStatusKey] = shared.HealthStatusUnknown
	}

	// Create instance request
	req := incusApi.InstancesPost{
		Name: r.incusName,
		Type: r.Config.Type,
		Source: incusApi.InstanceSource{
			Type:        "image",
			Fingerprint: incusImage.Fingerprint,
		},
		InstancePut: incusApi.InstancePut{
			Description: fmt.Sprintf(r.client.Config().DescriptionFormat, r.Name()),
			Config:      config,
			Devices:     devices,
			Profiles:    r.Config.Profiles,
		},
	}

	op, err := conn.CreateInstance(ctx, r.client.incusProject, req, &iclient.CreateInstanceArgs{Target: target})
	err = r.client.hookOperation(ctx, ActionEnsure, r, options, op, err)
	if err != nil {
		return err
	}

	created = true

	// Get instance to extract UID/GID
	err = r.fetch(ctx, nil)
	if err != nil {
		return ErrCreate.WithText("fetching created instance").Wrap(err)
	}

	err = r.ensured()
	if err != nil {
		return err
	}

	r.created = true

	return nil
}

func (r *Instance) resolveLocalVolumeTarget(ctx context.Context, conn *iclient.Connection, target string, devices []InstanceDevice) (string, error) {
	for _, dev := range devices {
		if dev.Config.DeviceType != InstanceDeviceTypeDisk || dev.Config.Disk.StorageVolumeConfig == nil {
			continue
		}

		pool := dev.Config.Disk.StorageVolumeConfig.Pool
		if pool == "" {
			pool = r.client.Config().DefaultStoragePool
		}

		remote, err := r.client.globalClient.IsStoragePoolRemote(pool)
		if err != nil {
			return "", err
		}
		if remote {
			continue
		}

		// Every member the volume has a copy on. The ensured state lists them
		// all, which per-member copies (the tools volume) rely on: a target
		// is valid when the volume has a copy there, not only when it was
		// ensured there.
		var locs []string
		res, err := r.client.Resource(KindStorageVolume, dev.Config.Disk.Source, nil)
		if err == nil {
			vol, ok := res.(*StorageVolume)
			if ok && vol.IsEnsured() {
				locs = vol.State().Locations
				if len(locs) == 0 && vol.State().IncusVolume != nil {
					locs = []string{vol.State().IncusVolume.Location}
				}
			}
		}

		if len(locs) == 0 {
			// Not ensured in this process: ask Incus, reading the target
			// member's own copy when one is named.
			var args *iclient.GetStoragePoolVolumeArgs
			if target != "" {
				args = &iclient.GetStoragePoolVolumeArgs{Target: target}
			}

			vol, _, err := conn.GetStoragePoolVolume(ctx, r.client.incusProject, pool, "custom", dev.Config.Disk.Source, args)
			if err != nil {
				if target != "" && incusApi.StatusErrorCheck(err, http.StatusNotFound) {
					return "", fmt.Errorf("instance target %q conflicts with local volume %q: the volume is not on that member", target, dev.Config.Disk.Source)
				}

				return "", ErrCreate.WithText("reading volume " + dev.Config.Disk.Source).Wrap(err)
			}

			if vol.Location != "" && vol.Location != "none" {
				locs = []string{vol.Location}
			}
		}

		locs = slices.DeleteFunc(locs, func(l string) bool { return l == "" || l == "none" })
		if len(locs) == 0 {
			continue
		}

		if target == "" {
			target = locs[0]
			continue
		}

		if !slices.Contains(locs, target) {
			return "", fmt.Errorf("instance target %q conflicts with local volume %q on cluster member %q", target, dev.Config.Disk.Source, strings.Join(locs, ", "))
		}
	}

	return target, nil
}

func (r *Instance) buildDevices(resolved []InstanceDevice) (map[string]map[string]string, error) {
	var devices map[string]map[string]string

	if r.Config.ExtraDevices != nil {
		devices = maps.Clone(r.Config.ExtraDevices)
	} else {
		devices = make(map[string]map[string]string)
	}

	profiles, err := ByKind[*Profile](r.Config.Resources, KindProfile)
	if err != nil {
		return nil, err
	}

	// Add Devices
	for _, dev := range resolved {
		name, config, err := dev.ToIncusDevice()
		if err != nil {
			return nil, err
		}

		// The code below would have allowed us to overwrite `eth0`,
		// but it breaks normal incus behavior (instances overwrite profile).
		// foundInProfile := false
		// for _, profile := range profiles {
		// 	foundInProfile = profile.HasDevice(name)
		// 	if foundInProfile {
		// 		break
		// 	}
		// }

		// if foundInProfile {
		// 	return nil, ErrDeviceConflict.WithText("device exists in profile " + name)
		// }

		devices[name] = config
	}

	if _, ok := devices["root"]; !ok && !r.Config.NoRootDevice {
		foundInProfile := false
		for _, profile := range profiles {
			foundInProfile = profile.HasDevice("root")
			if foundInProfile {
				break
			}
		}

		if !foundInProfile {
			devices["root"] = map[string]string{
				"type": "disk",
				"path": "/",
				"pool": r.client.Config().DefaultStoragePool,
			}
		}
	}

	return devices, nil
}

// Start starts the instance.
func (r *Instance) Start(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	const action = ActionStart
	options := NewOptions(opts...)

	if err := r.client.hookBefore(ctx, action, r, options, nil); err != nil {
		return err
	}

	if !r.IsEnsured() {
		return r.client.hookAfter(ctx, action, r, options, ErrNotEnsured)
	}

	if r.Running() {
		err := r.setHealthCheckingStopped(ctx, false)
		if err != nil {
			return r.client.hookAfter(ctx, action, r, options, err)
		}

		return r.client.hookAfter(ctx, action, r, options, ErrRunning)
	}

	// Wait for the healthcheck to success if a test is defined.
	state := r.State()
	_, hasTest := state.IncusInstance.Config[HealthKeyPrefix+"test"]
	restart := slices.Contains(shared.RestartPolicies, state.IncusInstance.Config[HealthKeyPrefix+"restart"])
	isHealthd := util.IsTrue(state.IncusInstance.Config[HealthKeyPrefix+"daemon"])

	if !isHealthd && (hasTest || restart) && options.Healthd && !options.ExternalHealthd {
		// Wait for healthd to be available for 3 seconds; fixed, the default delay doubles.
		err := retry.New(
			retry.Context(ctx),
			retry.Attempts(6),
			retry.Delay(500*time.Millisecond),
			retry.DelayType(retry.FixedDelay),
			retry.LastErrorOnly(true),
		).Do(func() error {
			running, err := r.client.HealthdRunning()
			if err != nil {
				return err
			}

			if !running {
				return errors.New("healthd is not running, cannot wait for it to check dependencies")
			}

			return nil
		})
		if err != nil {
			return r.client.hookAfter(ctx, action, r, options, err)
		}
	}

	// Outside of startCtx: the dependencies have a timeout of their own.
	if options.Healthd && !isHealthd {
		err := r.waitForDependencies(ctx, action, options)
		if err != nil {
			return r.client.hookAfter(ctx, action, r, options, err)
		}
	}

	startCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()

	err := r.setHealthCheckingStopped(startCtx, false)
	if err != nil {
		return r.client.hookAfter(ctx, action, r, options, err)
	}

	if len(r.Config.PreRun) > 0 {
		for i, runner := range r.Config.PreRun {
			r.client.globalClient.emitProgress(action, r, options, Progress{
				Percent: -1,
				Text:    fmt.Sprintf("Running pre_start [%d/%d]", i+1, len(r.Config.PreRun)),
			})

			err := runner.Run(startCtx, opts...)
			if err != nil {
				return r.client.hookAfter(ctx, action, r, options, fmt.Errorf("service %q pre_start[%d] failed: %w", r.Config.ServiceName, i, err))
			}
		}
	}

	err = r.start(startCtx, options)
	if err != nil {
		return r.client.hookAfter(ctx, action, r, options, err)
	}

	if len(r.Config.PostRun) > 0 {
		for i, hook := range r.Config.PostRun {
			r.client.globalClient.emitProgress(action, r, options, Progress{
				Percent: -1,
				Text:    fmt.Sprintf("Running post_start [%d/%d]", i+1, len(r.Config.PostRun)),
			})

			err := r.execPostRun(startCtx, hook)
			if err != nil {
				return r.client.hookAfter(ctx, action, r, options, fmt.Errorf("service %q post_start[%d] failed: %w", r.Config.ServiceName, i, err))
			}
		}
	}

	if options.Healthd && (hasTest || restart) && !isHealthd {
		r.client.globalClient.emitProgress(action, r, options, Progress{
			Percent: -1,
			Text:    "Waiting for the healthcheck",
		})

		err = r.waitForHealthCheck(startCtx)
		if err != nil {
			return r.client.hookAfter(
				ctx,
				action,
				r,
				options,
				fmt.Errorf("failed to wait for the healthcheck with timeout: %v", options.Timeout),
			)
		}
	}

	return r.client.hookAfter(ctx, action, r, options, nil)
}

func (r *Instance) execPostRun(ctx context.Context, hook PostRunHook) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	if len(hook.Command) == 0 {
		return errors.New("command is empty")
	}

	var stdout, stderr bytes.Buffer
	post := incusApi.InstanceExecPost{
		Command:     hook.Command,
		Cwd:         hook.WorkingDir,
		Environment: hook.Environment,
	}
	state := r.State()
	post.User = uint32(state.UID)
	post.Group = uint32(state.GID)

	switch {
	case hook.User != "" && hook.User != r.Config.User:
		// The hook runs as the user it names, as a normal container's `user:`
		// does, and the image resolves the names of either form.
		image := r.image
		if image == nil && r.Config.Image != "" {
			imageRes, err := r.client.Resource(KindImage, r.Config.Image, &ImageConfig{})
			if err != nil {
				return err
			}

			var ok bool
			image, ok = imageRes.(*Image)
			if !ok {
				return ErrUnknownResource.WithText("image " + r.Config.Image)
			}
		}

		if image == nil {
			return fmt.Errorf("resolving user %q: no image to resolve it against", hook.User)
		}

		owner, err := image.ResolveUser(ctx, hook.User)
		if err != nil {
			return err
		}

		post.User = uint32(owner.UID)
		post.Group = uint32(owner.GID)
	case hook.Privileged:
		post.User = 0
		post.Group = 0
	}

	updates, err := conn.ExecInstance(ctx, r.client.incusProject, r.IncusName(), post, &iclient.InstanceExecArgs{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return err
	}

	op, err := iclient.WaitOperation(ctx, updates)
	tail := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	tail = strings.TrimSpace(tail)
	if err != nil {
		return err
	}

	var exitCode int
	ret, ok := op.Metadata["return"].(float64)
	if ok {
		exitCode = int(ret)
	}

	if exitCode != 0 {
		return fmt.Errorf("exited with status %d: %s", exitCode, tail)
	}

	return nil
}

// Run executes the instance's configured command in a runner container with the ic-sleep helper.
func (r *Instance) Run(ctx context.Context, opts ...Option) error {
	vol, entrypoint, err := r.client.EnsureTools(ctx)
	if err != nil {
		return fmt.Errorf("ensuring tools volume: %w", err)
	}

	toolsVol := r.client.config.ToolsVolume
	hasTools := false
	for _, dev := range r.Config.Devices {
		if dev.Name == toolsVol {
			hasTools = true
			break
		}
	}
	if !hasTools {
		r.Config.Devices = append(r.Config.Devices, InstanceDevice{
			Name: toolsVol,
			Config: InstanceDeviceConfig{
				DeviceType: InstanceDeviceTypeDisk,
				Disk: InstanceDeviceDiskConfig{
					StorageVolumeConfig: &StorageVolumeConfig{Pool: vol.Config.Pool},
					Source:              vol.IncusName(),
					Path:                r.client.config.ToolsMount,
					ReadOnly:            true,
				},
			},
		})
	}

	r.Config.Entrypoint = []string{entrypoint}

	err = r.Ensure(ctx, OptionCreate(), OptionNoHealthd())
	if err != nil {
		return fmt.Errorf("ensuring runner %q: %w", r.Name(), err)
	}

	// A runner a failed hook left behind still has the spec it was created
	// from, so a hook that has changed since replaces it rather than re-running
	// the old container with its image and user.
	if r.ConfigChanged() {
		err = RunAction(ctx, r, ActionDelete, OptionForce(), OptionNoHealthd())
		if err != nil {
			return fmt.Errorf("replacing runner %q: %w", r.Name(), err)
		}

		err = r.Ensure(ctx, OptionCreate(), OptionNoHealthd())
		if err != nil {
			return fmt.Errorf("ensuring runner %q: %w", r.Name(), err)
		}
	}

	startOpts := append(slices.Clone(opts), OptionNoHealthd())
	err = r.Start(ctx, startOpts...)
	if err != nil && !errors.Is(err, ErrRunning) {
		return fmt.Errorf("starting runner %q: %w", r.Name(), err)
	}

	cleanup := func() {
		cleanCtx := context.WithoutCancel(ctx)
		_ = RunAction(cleanCtx, r, ActionStop, OptionForce(), OptionNoHealthd())
	}

	conn, err := r.client.Connection()
	if err != nil {
		cleanup()
		return err
	}

	command := r.Config.Command
	if len(command) == 0 {
		cleanup()
		return errors.New("no command defined for runner")
	}

	cwd := r.Config.WorkingDir
	if cwd == "" && r.image != nil {
		cwd = r.image.State().Cwd
	}

	var stdout, stderr bytes.Buffer
	state := r.State()
	post := incusApi.InstanceExecPost{
		Command: command,
		Cwd:     cwd,
		User:    uint32(state.UID),
		Group:   uint32(state.GID),
	}

	env := map[string]string{}
	for k, v := range r.Config.Extensions {
		if strings.HasPrefix(k, "environment.") {
			env[strings.TrimPrefix(k, "environment.")] = v
		}
	}
	if len(env) > 0 {
		post.Environment = env
	}

	updates, err := conn.ExecInstance(ctx, r.client.incusProject, r.IncusName(), post, &iclient.InstanceExecArgs{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		cleanup()
		return fmt.Errorf("executing runner %q: %w", r.IncusName(), err)
	}

	op, err := iclient.WaitOperation(ctx, updates)
	tail := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	tail = strings.TrimSpace(tail)
	if err != nil {
		cleanup()
		return fmt.Errorf("waiting for runner %q: %w", r.IncusName(), err)
	}

	var exitCode int
	ret, ok := op.Metadata["return"].(float64)
	if ok {
		exitCode = int(ret)
	}

	cleanup()

	if exitCode == 0 {
		cleanCtx := context.WithoutCancel(ctx)
		_ = RunAction(cleanCtx, r, ActionDelete, OptionForce(), OptionNoHealthd())
		return nil
	}

	return fmt.Errorf("runner %q exited with status %d: %s", r.IncusName(), exitCode, tail)
}

// Running returns true if the instance is running.
func (r *Instance) Running() bool {
	state := r.State()
	if state.IncusInstance == nil {
		return false
	}

	return state.IncusInstance.StatusCode == incusApi.Running
}

// Frozen returns whether the instance is paused. A frozen instance is not
// Running, so the two never both hold.
func (r *Instance) Frozen() bool {
	state := r.State()
	if state.IncusInstance == nil {
		return false
	}

	return state.IncusInstance.StatusCode == incusApi.Frozen
}

// retryBusy waits out the instance's operation lock, then runs write. The lock
// is taken by the driver, so a caller must do its operation wait inside write.
func retryBusy[T any](ctx context.Context, r *Instance, write func() (T, error)) (T, error) {
	var out T

	// Fixed and short: it only covers a lock holder waitBusyOperation cannot see.
	err := retry.New(
		retry.Context(ctx),
		retry.Attempts(10),
		retry.Delay(250*time.Millisecond),
		retry.DelayType(retry.FixedDelay),
		retry.LastErrorOnly(true),
		retry.RetryIf(func(err error) bool {
			return errors.Is(err, iclient.ErrInstanceBusy)
		}),
	).Do(func() error {
		err := r.waitBusyOperation(ctx)
		if err != nil {
			return err
		}

		out, err = write()

		return err
	})

	return out, err
}

// isIdmapRace reports the refusal incusd gives a container starting while
// another one sharing a custom volume is still being created: incusd compares
// the idmaps of every container on the volume, and the other has none yet
// (internal/server/device/disk.go). It is gone once that create finishes.
func isIdmapRace(err error) bool {
	if err == nil {
		return false
	}

	msg := err.Error()

	return strings.Contains(msg, "Idmaps of container") && strings.Contains(msg, "are not identical")
}

// waitBusyOperation blocks until no queryable operation holds the instance's
// operation lock.
func (r *Instance) waitBusyOperation(ctx context.Context) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	err = conn.WaitInstanceBusy(ctx, r.client.incusProject, r.incusName)
	if err != nil {
		return ErrOperation.WithText("waiting for a pending instance operation").Wrap(err)
	}

	return nil
}

// healthy reports whether s carries ic-healthd's healthy verdict.
func healthy(s *InstanceState) bool {
	// Nil until the first successful fetch, which may never land.
	if s.IncusInstance == nil {
		return false
	}

	return s.IncusInstance.Config[HealthStatusKey] == HealthStatusHealthy
}

// waitForHealthCheck blocks until ic-healthd reports the instance healthy, or
// until ctx is done. The verdict arrives on the event listener, so the wait
// itself costs no requests.
//
// Every read here is into a state of its own: the wait may be on somebody
// else's instance (a dependency), and publishing a read taken before the
// verdict would rewind it for every other waiter. The recheck is a backstop for
// a verdict lost to a listener reconnect, not the mechanism.
func (r *Instance) waitForHealthCheck(ctx context.Context) error {
	state := &InstanceState{}

	err := r.fetch(ctx, state)
	if err == nil && healthy(state) {
		r.client.LogDebug("Ready", "resource", r)

		return nil
	}

	recheck := time.NewTimer(healthRecheckInterval)
	defer recheck.Stop()

	for {
		if healthy(r.State()) {
			r.client.LogDebug("Ready", "resource", r)

			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-recheck.C:
			if err := r.fetch(ctx, state); err == nil && healthy(state) {
				r.client.LogDebug("Ready", "resource", r)

				return nil
			}

			recheck.Reset(healthRecheckInterval)
		case <-time.After(healthPollInterval):
		}
	}
}

// waitForDependencies blocks until all Config.Dependencies reach their required
// health status, or until the dependency timeout elapses; zero means no limit.
func (r *Instance) waitForDependencies(ctx context.Context, action Action, options Options) error {
	if len(r.Config.Dependencies) == 0 {
		return nil
	}

	dTimeout := options.DependencyTimeout

	for depName, requiredStatus := range r.Config.Dependencies {
		var (
			dCtx   context.Context
			cancel context.CancelFunc
		)
		if dTimeout > 0 {
			dCtx, cancel = context.WithTimeout(ctx, dTimeout)
		} else {
			dCtx, cancel = context.WithCancel(ctx)
		}

		r.client.LogDebug("Waiting for dependency", "instance", r.incusName, "dep", depName, "status", requiredStatus)
		// Report the wait on the instance's start line so it shows a spinner
		// instead of stalling silently. This wait is not an Incus operation,
		// so it has no percentage.
		r.client.globalClient.emitProgress(action, r, options, Progress{
			Percent: -1,
			Text:    fmt.Sprintf("Waiting for dependency %s", depName),
		})

		rInst, err := r.client.Resource(KindInstance, depName, &InstanceConfig{})
		if err != nil {
			cancel()
			return fmt.Errorf("while getting instance %q: %w", depName, err)
		}
		inst, ok := rInst.(*Instance)
		if !ok {
			cancel()
			return fmt.Errorf("failed to cast the instance %q", depName)
		}

		err = inst.waitForHealthCheck(dCtx)
		if err != nil {
			cancel()
			return fmt.Errorf("failed to wait for the dependency %q with timeout %v", depName, dTimeout)
		}

		cancel()
	}

	return nil
}

func (r *Instance) start(ctx context.Context, options Options) error {
	if r.Running() {
		return nil
	}

	err := r.fetch(ctx, nil)
	if err != nil {
		return err
	}

	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	// Backing off suits this one: it waits for the instance's forkfile to come up.
	sftpConn, err := retry.NewWithData[*sftp.Client](
		retry.Context(ctx),
		retry.Attempts(3),
		retry.Delay(10*time.Second),
		retry.LastErrorOnly(true),
	).Do(func() (*sftp.Client, error) {
		return conn.GetInstanceFileSFTP(ctx, r.client.incusProject, r.incusName)
	})
	if err != nil {
		return ErrCreate.WithText("connecting to instance SFTP").Wrap(err)
	}

	// Push files while the instance is stopped: SFTP mounts the stopped rootfs,
	// most apps need theier secrets before the actual start happened.
	if err := r.PushFiles(ctx, sftpConn); err != nil {
		r.client.WarnError(sftpConn.Close, "Failed to close a sFTP connection")
		return err
	}

	r.client.WarnError(sftpConn.Close, "Failed to close a sFTP connection")

	if r.Running() {
		return ErrRunning
	}

	// Wait until no other operation holds the instance's operation lock,
	// e.g. an in-flight stop would reject the start with "Instance is busy".
	err = r.waitBusyOperation(ctx)
	if err != nil {
		return err
	}

	// The wait may have let a concurrent start finish, re-check.
	err = r.fetch(ctx, nil)
	if err != nil {
		return err
	}

	if r.Running() {
		return ErrRunning
	}

	// A port claimed at create can be taken by the time the instance starts,
	// by a process Incus does not show us; only such a port is swapped.
	swaps := map[string]int{}
	for {
		// Longer than retryBusy's: the race lasts as long as the other create does.
		err = retry.New(
			retry.Context(ctx),
			retry.Attempts(20),
			retry.Delay(500*time.Millisecond),
			retry.DelayType(retry.FixedDelay),
			retry.LastErrorOnly(true),
			retry.RetryIf(isIdmapRace),
		).Do(func() error {
			_, err := retryBusy(ctx, r, func() (struct{}, error) {
				op, err := conn.UpdateInstanceState(ctx, r.client.incusProject, r.incusName, incusApi.InstanceStatePut{
					Action:  "start",
					Timeout: options.incusTimeout(),
				}, "")
				if err != nil {
					return struct{}{}, ErrOperation.WithText("creating an instance start operation").Wrap(err)
				}

				return struct{}{}, r.client.hookOperation(ctx, ActionStart, r, options, op, nil)
			})

			return err
		})
		if err == nil {
			break
		}

		name, clashed := clashedProxyDevice(err, r.State().IncusInstance.Devices, r.Config.Devices)
		if !clashed || swaps[name] >= maxPortSwaps {
			return ErrOperation.WithText("starting an instance").Wrap(err)
		}

		swaps[name]++
		err = r.swapProxyPort(ctx, name)
		if err != nil {
			return err
		}
	}

	err = r.fetch(ctx, nil)
	if err != nil {
		return ErrOperation.WithText("fetch after create").Wrap(err)
	}

	if !r.Running() {
		return ErrNotRunning.WithText("after a start")
	}

	return nil
}

// maxPortSwaps bounds how often a start moves a claimed host port per device
// when found taken.
const maxPortSwaps = 3

// clashPattern matches the bind error forkproxy reports for a taken listen
// address, e.g. "listen tcp 0.0.0.0:40000: bind: address already in use" or
// "listen udp :40000: bind: address already in use". For "[::]:40000" it still
// says 0.0.0.0, so only the protocol and port are read.
var clashPattern = regexp.MustCompile(`listen (tcp|udp)\S* \S*:(\d+): bind: address already in use`)

// clashedProxyDevice finds the claimed-port proxy device a start failed on.
// Incus's message does not name the device, so it is matched by the protocol
// and port of its listen address. A fixed port, a raw device from
// x-incus-compose.devices and a NAT proxy, which never reports a clash, are not
// matched.
func clashedProxyDevice(err error, devices map[string]map[string]string, declared []InstanceDevice) (string, bool) {
	m := clashPattern.FindStringSubmatch(err.Error())
	if m == nil {
		return "", false
	}

	proto, port := m[1], m[2]

	for _, name := range slices.Sorted(maps.Keys(devices)) {
		device := devices[name]
		if device["type"] != InstanceDeviceTypeProxy || device["nat"] == "true" || !strings.HasPrefix(name, "proxy-"+proto+"-auto-") {
			continue
		}

		if device["bind"] != "" && device["bind"] != "host" {
			continue
		}

		// A raw device overrides a generated one of its name.
		if slices.ContainsFunc(declared, func(d InstanceDevice) bool {
			return d.Name == name && d.Config.DeviceType == InstanceDeviceTypeProxy && d.Config.Proxy == InstanceDeviceProxyConfig{}
		}) {
			continue
		}

		listenProto, endpoint, _ := strings.Cut(device["listen"], ":")
		_, listenPort, splitErr := net.SplitHostPort(endpoint)
		if splitErr == nil && listenProto == proto && listenPort == port {
			return name, true
		}
	}

	return "", false
}

// swapProxyPort moves a claimed-port proxy device whose host port was found
// taken onto a newly claimed one, from the range its service declares.
func (r *Instance) swapProxyPort(ctx context.Context, name string) error {
	device := maps.Clone(r.State().IncusInstance.Devices[name])

	proto, endpoint, _ := strings.Cut(device["listen"], ":")
	addr, oldPort, err := net.SplitHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("device %q: bad listen address %q: %w", name, device["listen"], err)
	}

	taken, err := strconv.ParseUint(oldPort, 10, 16)
	if err != nil {
		return fmt.Errorf("device %q: bad listen port %q: %w", name, oldPort, err)
	}

	r.client.globalClient.markPortUsed(proto, uint32(taken))

	// A device the service no longer declares was published with no host side.
	rng := EphemeralPortRange
	declared, ok := r.deviceByName(name)
	if ok && declared.Config.Proxy.ListenRange != [2]uint32{} {
		rng = declared.Config.Proxy.ListenRange
	}

	port, err := r.client.globalClient.ClaimPort(ctx, proto, rng, r.incusName+"/"+name)
	if err != nil {
		return fmt.Errorf("device %q: %w", name, err)
	}

	r.client.LogWarn("A published host port is taken, moving to another",
		"resource", r, "device", name, "taken", taken, "port", port)

	device["listen"] = fmt.Sprintf("%s:%s", proto, proxyEndpoint(addr, port))

	conn, err := r.client.Connection()
	if err != nil {
		r.client.globalClient.releasePort(proto, port)
		return err
	}

	_, err = retryBusy(ctx, r, func() (struct{}, error) {
		return struct{}{}, conn.PatchInstanceDevices(ctx, r.client.incusProject, r.incusName, map[string]map[string]string{name: device})
	})
	if err != nil {
		r.client.globalClient.releasePort(proto, port)
		return ErrOperation.WithText("moving device " + name + " to another host port").Wrap(err)
	}

	return r.fetch(ctx, nil)
}

// PushFiles pushes files into the instance over the instance's SFTP endpoint.
func (r *Instance) PushFiles(ctx context.Context, sftpConn *sftp.Client) error {
	if !r.IsEnsured() {
		return ErrNotEnsured
	}

	if len(r.Config.Files) == 0 {
		return nil
	}

	if sftpConn == nil {
		conn, err := r.client.Connection()
		if err != nil {
			return err
		}

		sftpConn, err = conn.GetInstanceFileSFTP(ctx, r.client.incusProject, r.incusName)
		if err != nil {
			return ErrCreate.WithText("connecting to instance SFTP").Wrap(err)
		}

		defer r.client.WarnError(sftpConn.Close, "Failed to close a sFTP connection")
	}

	// A volume mounted over the target hides anything written to the rootfs
	// underneath it, so those files go into the volume instead.
	volumes := map[string]*sftp.Client{}

	defer func() {
		for _, conn := range volumes {
			r.client.WarnError(conn.Close, "Failed to close a volume sFTP connection")
		}
	}()

	for _, file := range r.Config.Files {
		conn := sftpConn

		device, target := r.volumeTarget(file.Target)
		if device != "" {
			var err error

			conn, err = r.volumeSFTP(ctx, volumes, device)
			if err != nil {
				return err
			}

			file.Target = target
		}

		err := r.pushFile(conn, file)
		if err != nil {
			return ErrCreate.WithText("pushing file " + file.Target).Wrap(err)
		}
	}

	return nil
}

// volumeTarget names the device whose volume holds target, and where in it.
// An empty device means the file belongs in the instance's own filesystem.
func (r *Instance) volumeTarget(target string) (string, string) {
	var (
		device string
		mount  string
	)

	for _, dev := range r.Config.Devices {
		at := dev.Config.Disk.Path
		if dev.Config.DeviceType == InstanceDeviceTypeTmpfs {
			at = dev.Config.Tmpfs.Path
		}

		if !coversPath(at, target) || len(at) <= len(mount) {
			continue
		}

		device, mount = dev.Name, at
	}

	for name, dev := range r.Config.ExtraDevices {
		if dev["type"] != "disk" || !coversPath(dev["path"], target) || len(dev["path"]) <= len(mount) {
			continue
		}

		device, mount = name, dev["path"]
	}

	if device == "" {
		return "", target
	}

	// Only a custom volume of ours has somewhere to write before the start.
	dev, ok := r.deviceByName(device)
	if !ok || dev.Config.Disk.StorageVolumeConfig == nil {
		r.client.LogWarn("A file is hidden by what is mounted over it",
			"resource", r, "target", target, "device", device)

		return "", target
	}

	return device, path.Join("/", strings.TrimPrefix(target, mount))
}

// CoversPath reports whether target sits at or below mount.
func CoversPath(mount string, target string) bool {
	return coversPath(mount, target)
}

// coversPath reports whether target sits at or below mount.
func coversPath(mount string, target string) bool {
	if mount == "" {
		return false
	}

	mount = path.Clean(mount)

	return target == mount || strings.HasPrefix(target, strings.TrimSuffix(mount, "/")+"/")
}

// deviceByName finds one of the instance's declared devices.
func (r *Instance) deviceByName(name string) (InstanceDevice, bool) {
	for _, dev := range r.Config.Devices {
		if dev.Name == name {
			return dev, true
		}
	}

	return InstanceDevice{}, false
}

// volumeSFTP connects to a device's volume, reusing a connection already open.
func (r *Instance) volumeSFTP(ctx context.Context, open map[string]*sftp.Client, device string) (*sftp.Client, error) {
	sc, ok := open[device]
	if ok {
		return sc, nil
	}

	dev, ok := r.deviceByName(device)
	if !ok {
		return nil, ErrNotFound.WithText("device " + device)
	}

	conn, err := r.client.Connection()
	if err != nil {
		return nil, err
	}

	sc, err = conn.GetStoragePoolVolumeFileSFTP(ctx, r.client.incusProject, dev.Config.Disk.StorageVolumeConfig.Pool, "custom", dev.Config.Disk.Source)
	if err != nil {
		return nil, ErrCreate.WithText("connecting to volume SFTP for " + device).Wrap(err)
	}

	open[device] = sc

	return sc, nil
}

// pushFile writes a single InstanceFile over an established SFTP connection,
// creating parent directories and honoring the Overwrite flag.
func (r *Instance) pushFile(sftpConn *sftp.Client, file InstanceFile) error {
	if file.File != "" && file.Content != nil {
		return ErrCreate.WithText(fmt.Sprintf("cannot have both 'File' and 'Content' for instance file %q", file.Target))
	}

	if file.File != "" && file.Content == nil {
		fp, err := os.Open(file.File)
		if err != nil {
			return ErrCreate.Wrap(err)
		}
		file.Content = fp
	}

	// An instance starting a second time in one process pushes its files
	// again: the reader is drained by the first push and would truncate.
	_, err := file.Content.Seek(0, io.SeekStart)
	if err != nil {
		return ErrCreate.Wrap(err)
	}

	// Resolve ownership: no owner falls back to the instance's oci.uid/oci.gid.
	owner := file.Owner
	if owner == nil {
		state := r.State()
		owner = &Owner{UID: state.UID, GID: state.GID}
	}

	uid, gid := int64(owner.UID), int64(owner.GID)

	// Create parent directories, owned by the instance user.
	if !file.NoMKDir {
		dirMode := os.FileMode(file.DirMode)
		if dirMode == 0 {
			dirMode = 0o755
		}

		err := sftpRecursiveMkdir(r.client, sftpConn, path.Dir(file.Target), &dirMode, uid, gid)
		if err != nil {
			return ErrCreate.Wrap(err)
		}
	}

	// Leave an existing file untouched unless the caller opted into overwriting.
	if !file.Overwrite {
		_, err := sftpConn.Lstat(file.Target)
		if err == nil {
			// PushFiles owns the reader, so close it even when skipping.
			if file.Content != nil {
				r.client.WarnError(file.Content.Close, "Closing a push file")
			}

			r.client.LogDebug("Skipping existing instance file", "resource", r, "target", file.Target)
			return nil
		}
	}

	args := instanceFileArgs{
		Content: file.Content,
		UID:     uid,
		GID:     gid,
		Mode:    file.Mode,
		Type:    "file",
	}

	err = sftpCreateFile(r.client, sftpConn, file.Target, args, true)
	if err != nil {
		return ErrCreate.Wrap(err)
	}

	r.client.WarnError(file.Content.Close, "Failed to close a file")

	return nil
}

// instanceFileArgs describes one file, directory or symlink to write over SFTP.
// A UID, GID or Mode below zero keeps whatever the path already has.
type instanceFileArgs struct {
	Content io.Reader
	UID     int64
	GID     int64
	Mode    int

	// Type is "file", "directory" or "symlink".
	Type string
}

// sftpSetOwnerMode
// From: https://github.com/lxc/incus/blob/975d9869315b6db088c7c40ca5b37ee45e5ff8cf/cmd/incus/utils_sftp.go#L24
func sftpSetOwnerMode(sftpConn *sftp.Client, targetPath string, args instanceFileArgs) error {
	// Skip if not on UNIX.
	_, err := sftpConn.StatVFS("/")
	if err != nil {
		return nil //nolint:nilerr // StatVFS failing means the remote isn't UNIX; nothing to set
	}

	// Get the current stat information.
	st, err := sftpConn.Stat(targetPath)
	if err != nil {
		return err
	}

	fileStat, ok := st.Sys().(*sftp.FileStat)
	if !ok {
		return fmt.Errorf("invalid filestat data for %q", targetPath)
	}

	// Set owner.
	if args.UID >= 0 || args.GID >= 0 {
		if args.UID == -1 {
			args.UID = int64(fileStat.UID)
		}

		if args.GID == -1 {
			args.GID = int64(fileStat.GID)
		}

		err = sftpConn.Chown(targetPath, int(args.UID), int(args.GID))
		if err != nil {
			return err
		}
	}

	// Set mode.
	if args.Mode >= 0 {
		err = sftpConn.Chmod(targetPath, fs.FileMode(args.Mode))
		if err != nil {
			return err
		}
	}

	return nil
}

// sftpCreateFile
// From: https://github.com/lxc/incus/blob/975d9869315b6db088c7c40ca5b37ee45e5ff8cf/cmd/incus/utils_sftp.go#L69
func sftpCreateFile(c *Client, sftpConn *sftp.Client, targetPath string, args instanceFileArgs, push bool) error {
	switch args.Type {
	case "file":
		file, err := sftpConn.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return fmt.Errorf("failed to open target file %q: %w", targetPath, err)
		}

		defer c.WarnError(file.Close, "")

		if push {
			_, err = io.Copy(file, args.Content)
			if err != nil {
				return err
			}
		}

		err = sftpSetOwnerMode(sftpConn, targetPath, args)
		if err != nil {
			return err
		}

	case "directory":
		err := sftpConn.MkdirAll(targetPath)
		if err != nil {
			return err
		}

		err = sftpSetOwnerMode(sftpConn, targetPath, args)
		if err != nil {
			return err
		}

	case "symlink":
		// If already a symlink, re-create it.
		fInfo, err := sftpConn.Lstat(targetPath)
		if err == nil && fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
			err = sftpConn.Remove(targetPath)
			if err != nil {
				return err
			}
		}

		dest, err := io.ReadAll(args.Content)
		if err != nil {
			return err
		}

		err = sftpConn.Symlink(string(dest), targetPath)
		if err != nil {
			return err
		}
	}

	return nil
}

// sftpMkdirAll creates dir and any missing parents over SFTP, applying mode and
// ownership only to the directories it creates. Existing directories are left
// untouched, so it never re-owns pre-existing paths like /run.
// From: https://github.com/lxc/incus/blob/975d9869315b6db088c7c40ca5b37ee45e5ff8cf/cmd/incus/utils_sftp.go#L389
func sftpRecursiveMkdir(c *Client, sftpConn *sftp.Client, p string, mode *os.FileMode, uid int64, gid int64) error {
	/* special case, every instance has a /, we don't need to do anything */
	if p == "/" {
		return nil
	}

	// Remove trailing "/" e.g. /A/B/C/. Otherwise we will end up with an
	// empty array entry "" which will confuse the Mkdir() loop below.
	pclean := path.Clean(p)
	parts := strings.Split(pclean, "/")
	i := len(parts)

	for ; i >= 1; i-- {
		cur := path.Join(parts[:i]...)
		fInfo, err := sftpConn.Lstat(cur)
		if err != nil {
			continue
		}

		if !fInfo.IsDir() {
			return fmt.Errorf("%s is not a directory", cur)
		}

		i++
		break
	}

	for ; i <= len(parts); i++ {
		cur := path.Join(parts[:i]...)
		if cur == "" {
			continue
		}

		cur = "/" + cur
		cur = strings.TrimLeft(cur, "/")

		modeArg := -1
		if mode != nil {
			modeArg = int(mode.Perm())
		}

		args := instanceFileArgs{
			UID:  max(uid, 0),
			GID:  max(gid, 0),
			Mode: modeArg,
			Type: "directory",
		}

		c.LogDebug("Creating", "directory", cur)
		err := sftpCreateFile(c, sftpConn, cur, args, false)
		if err != nil {
			return err
		}
	}

	return nil
}

// Stop stops the instance.
func (r *Instance) Stop(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	if err := r.client.hookBefore(ctx, ActionStop, r, options, nil); err != nil {
		return err
	}

	if !r.IsEnsured() {
		return r.client.hookAfter(ctx, ActionStop, r, options, ErrNotEnsured)
	}

	if !r.Running() {
		err := r.setHealthCheckingStopped(ctx, true)
		if err != nil {
			return r.client.hookAfter(ctx, ActionStop, r, options, err)
		}

		return r.client.hookAfter(ctx, ActionStop, r, options, ErrNotRunning)
	}

	err := r.setHealthCheckingStopped(ctx, true)
	if err != nil {
		return r.client.hookAfter(ctx, ActionStop, r, options, err)
	}

	stopCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()

	err = r.stop(stopCtx, options)

	return r.client.hookAfter(ctx, ActionStop, r, options, err)
}

func (r *Instance) stop(ctx context.Context, options Options) error {
	if !r.Running() {
		return nil
	}

	err := r.waitBusyOperation(ctx)
	if err != nil {
		return err
	}

	// The wait may have let a concurrent stop finish, re-check.
	err = r.fetch(ctx, nil)
	if err != nil {
		return err
	}

	if !r.Running() {
		return nil
	}

	err = r.requestStop(ctx, options, options.Force)
	if err == nil {
		return r.fetch(ctx, nil)
	}

	if options.Force {
		return err
	}

	// Incus fails the shutdown and leaves the instance running once the
	// graceful deadline is up. Docker kills it there, so do the same.
	fetchErr := r.fetch(ctx, nil)
	if fetchErr != nil {
		return errors.Join(err, fetchErr)
	}

	if !r.Running() {
		return nil
	}

	err = r.requestStop(ctx, options, true)
	if err != nil {
		return err
	}

	return r.fetch(ctx, nil)
}

// requestStop asks Incus to stop the instance and waits for the operation.
func (r *Instance) requestStop(ctx context.Context, options Options, force bool) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	_, err = retryBusy(ctx, r, func() (struct{}, error) {
		op, err := conn.UpdateInstanceState(ctx, r.client.incusProject, r.incusName, incusApi.InstanceStatePut{
			Action:  "stop",
			Force:   force,
			Timeout: options.incusTimeout(),
		}, "")
		if err != nil {
			return struct{}{}, ErrOperation.WithText("stopping instance").Wrap(err)
		}

		return struct{}{}, r.client.hookOperation(ctx, ActionStop, r, options, op, nil)
	})

	return err
}

// Pause freezes the instance, leaving its processes in memory.
func (r *Instance) Pause(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	err := r.client.hookBefore(ctx, ActionPause, r, options, nil)
	if err != nil {
		return err
	}

	if !r.IsEnsured() {
		return r.client.hookAfter(ctx, ActionPause, r, options, ErrNotEnsured)
	}

	if r.Frozen() {
		return r.client.hookAfter(ctx, ActionPause, r, options, ErrPaused)
	}

	if !r.Running() {
		return r.client.hookAfter(ctx, ActionPause, r, options, ErrNotRunning)
	}

	// A frozen instance answers no healthcheck, and ic-healthd reads that as a
	// stop it should restart. The marker is what tells it the stop was meant.
	err = r.setHealthCheckingStopped(ctx, true)
	if err != nil {
		return r.client.hookAfter(ctx, ActionPause, r, options, err)
	}

	err = r.freeze(ctx, ActionPause, options)

	return r.client.hookAfter(ctx, ActionPause, r, options, err)
}

// Unpause resumes a paused instance.
func (r *Instance) Unpause(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	err := r.client.hookBefore(ctx, ActionUnpause, r, options, nil)
	if err != nil {
		return err
	}

	if !r.IsEnsured() {
		return r.client.hookAfter(ctx, ActionUnpause, r, options, ErrNotEnsured)
	}

	if !r.Frozen() {
		return r.client.hookAfter(ctx, ActionUnpause, r, options, ErrNotPaused)
	}

	err = r.freeze(ctx, ActionUnpause, options)
	if err != nil {
		return r.client.hookAfter(ctx, ActionUnpause, r, options, err)
	}

	err = r.setHealthCheckingStopped(ctx, false)

	return r.client.hookAfter(ctx, ActionUnpause, r, options, err)
}

// freeze runs the freeze or unfreeze state action, which take neither a
// timeout nor a force flag.
func (r *Instance) freeze(ctx context.Context, action Action, options Options) error {
	incusAction, text := "freeze", "pausing instance"
	if action == ActionUnpause {
		incusAction, text = "unfreeze", "resuming instance"
	}

	err := r.waitBusyOperation(ctx)
	if err != nil {
		return err
	}

	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	_, err = retryBusy(ctx, r, func() (struct{}, error) {
		op, err := conn.UpdateInstanceState(ctx, r.client.incusProject, r.incusName, incusApi.InstanceStatePut{
			Action: incusAction,
		}, "")
		if err != nil {
			return struct{}{}, ErrOperation.WithText(text).Wrap(err)
		}

		return struct{}{}, r.client.hookOperation(ctx, action, r, options, op, nil)
	})
	if err != nil {
		return err
	}

	return r.fetch(ctx, nil)
}

// SetHealthCheckingStopped writes the user.healthcheck.stopped marker, which
// tells ic-healthd a stop was deliberate. The status is ic-healthd's alone.
func (r *Instance) SetHealthCheckingStopped(ctx context.Context, stopped bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.setHealthCheckingStopped(ctx, stopped)
}

func (r *Instance) setHealthCheckingStopped(ctx context.Context, stopped bool) error {
	if err := r.fetch(ctx, nil); err != nil {
		return err
	}

	value := "false"
	if stopped {
		value = "true"
	}

	if r.State().IncusInstance.Config[HealthStoppedKey] == value {
		return nil
	}

	return r.patchConfig(ctx, map[string]string{HealthStoppedKey: value})
}

// Exec runs a command in the instance and waits for it to finish, discarding
// its output. A non-zero exit from the command itself is not an error.
func (r *Instance) Exec(ctx context.Context, command ...string) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	op, err := conn.ExecInstance(ctx, r.client.incusProject, r.incusName, incusApi.InstanceExecPost{Command: command}, nil)
	if err != nil {
		return err
	}

	_, err = iclient.WaitOperation(ctx, op)

	return err
}

// patchConfig writes the given keys and only those.
func (r *Instance) patchConfig(ctx context.Context, config map[string]string) error {
	conn, err := r.client.Connection()
	if err != nil {
		return err
	}

	_, err = retryBusy(ctx, r, func() (struct{}, error) {
		return struct{}{}, conn.PatchInstanceConfig(ctx, r.client.incusProject, r.IncusName(), config)
	})
	if err != nil {
		return err
	}

	return r.fetch(ctx, nil)
}

// addMissingConfig adds declared config keys the instance does not have yet.
func (r *Instance) addMissingConfig(ctx context.Context) error {
	missing := map[string]string{}
	info := r.State().IncusInstance

	for key, value := range r.Config.Extensions {
		_, ok := info.Config[key]
		if ok {
			continue
		}

		missing[key] = value
	}

	if len(missing) == 0 {
		return nil
	}

	r.client.LogDebug("Adding missing instance config", "resource", r, "keys", slices.Sorted(maps.Keys(missing)))

	return r.patchConfig(ctx, missing)
}

// AddConfigs adds config keys to the instance. If a key is already set,
// it logs a warning and skips that key.
func (r *Instance) AddConfigs(ctx context.Context, config map[string]string) error {
	if len(config) == 0 {
		return nil
	}

	toPatch := map[string]string{}
	var existingConfig map[string]string
	if info := r.State().IncusInstance; info != nil {
		existingConfig = info.Config
	} else if r.Config.Extensions != nil {
		existingConfig = r.Config.Extensions
	}

	for key, value := range config {
		if existingConfig != nil {
			if existingVal, ok := existingConfig[key]; ok && existingVal != "" {
				if existingVal != value {
					r.client.LogWarn("Config key already set, skipping", "instance", r.IncusName(), "key", key, "existing", existingVal, "skipped", value)
				}
				continue
			}
		}

		toPatch[key] = value
	}

	if len(toPatch) == 0 {
		return nil
	}

	if r.Config.Extensions == nil {
		r.Config.Extensions = make(map[string]string)
	}
	maps.Copy(r.Config.Extensions, toPatch)

	return r.patchConfig(ctx, toPatch)
}

// MarkDelete marks a instance to be deleted after Ensure(),
// this is for down scaling instances.
func (r *Instance) MarkDelete() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.deleteMarked = true
}

// Delete removes the instance from Incus.
func (r *Instance) Delete(ctx context.Context, opts ...Option) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	options := NewOptions(opts...)

	if err := r.client.hookBefore(ctx, ActionDelete, r, options, nil); err != nil {
		r.clearState()

		r.client.resources.Remove(r)
		return err
	}

	if !r.IsEnsured() {
		r.clearState()

		r.client.resources.Remove(r)
		return r.client.hookAfter(ctx, ActionDelete, r, options, ErrNotEnsured)
	}

	conn, err := r.client.Connection()
	if err != nil {
		return r.client.hookAfter(ctx, ActionDelete, r, options, err)
	}

	// Do the delete
	_, err = retryBusy(ctx, r, func() (struct{}, error) {
		op, err := conn.DeleteInstance(ctx, r.client.incusProject, r.incusName)

		return struct{}{}, r.client.hookOperation(ctx, ActionDelete, r, options, op, err)
	})

	if err := r.client.hookAfter(ctx, ActionDelete, r, options, err); err != nil {
		r.clearState()

		r.client.resources.Remove(r)
		return err
	}

	info := r.State().IncusInstance
	if info != nil {
		r.client.globalClient.releaseInstancePorts(info.ExpandedDevices)
	}

	// Replicas share one volume, so every delete but the last finds it in use.
	if options.Volumes {
		target := r.Config.Target
		if info != nil && info.Location != "" && info.Location != "none" {
			target = info.Location
		}
		for _, dev := range r.prefetchDevices() {
			err := conn.DeleteStoragePoolVolume(ctx, r.client.incusProject, dev["pool"], "custom", dev["source"], &iclient.DeleteStoragePoolVolumeArgs{Target: target})
			if err != nil && !errors.Is(err, iclient.ErrVolumeInUse) {
				r.client.LogWarn("Failed to delete a volume the instance brought up",
					"resource", r, "volume", dev["source"], "error", err)
			}
		}
	}

	r.clearState()

	r.client.resources.Remove(r)
	return nil
}

// resolveEntrypoint builds oci.entrypoint from a compose entrypoint and command.
func resolveEntrypoint(imageEntrypoint string, entrypoint, command []string) string {
	if entrypoint != nil {
		return shellquote.Join(slices.Concat(entrypoint, command)...)
	}

	if len(command) == 0 {
		return ""
	}

	if imageEntrypoint == "" {
		return shellquote.Join(command...)
	}

	return imageEntrypoint + " " + shellquote.Join(command...)
}

// extractUIDGID extracts UID and GID from a container instance.
func extractUIDGID(instance *incusApi.Instance) (uint64, uint64, error) {
	if incusApi.InstanceType(instance.Type) != incusApi.InstanceTypeContainer {
		return 0, 0, nil
	}

	// oci.uid/gid only exist for OCI images, not native Incus images
	uidStr, hasUID := instance.Config["oci.uid"]
	gidStr, hasGID := instance.Config["oci.gid"]
	if !hasUID || !hasGID {
		return 0, 0, nil
	}

	uid, err := strconv.ParseUint(uidStr, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	gid, err := strconv.ParseUint(gidStr, 10, 32)
	if err != nil {
		return 0, 0, err
	}

	return uid, gid, nil
}

var (
	_ Resource   = (*Instance)(nil)
	_ EnsureAble = (*Instance)(nil)
	_ StartAble  = (*Instance)(nil)
	_ StopAble   = (*Instance)(nil)
	_ DeleteAble = (*Instance)(nil)
)
