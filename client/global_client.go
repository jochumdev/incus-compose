package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v5"
	incusApi "github.com/lxc/incus/v7/shared/api"

	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/shared"
)

// SwapWriter is an io.Writer whose destination can be swapped at runtime.
type SwapWriter struct {
	mu sync.RWMutex
	w  io.Writer
}

// NewSwapWriter creates a LogWriter initially writing to w.
func NewSwapWriter(w io.Writer) *SwapWriter {
	return &SwapWriter{w: w}
}

func (l *SwapWriter) Write(b []byte) (int, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.w.Write(b)
}

// Swap replaces the destination and returns the previous one.
func (l *SwapWriter) Swap(w io.Writer) io.Writer {
	l.mu.Lock()
	defer l.mu.Unlock()
	old := l.w
	l.w = w
	return old
}

// ClientConfig holds configuration options for the Client.
type ClientConfig struct {
	// URL is the Incus server URL to connect to.
	URL string

	// Logger to use within this client.
	Logger *slog.Logger

	// Stdout is the stdout writer to use, wrapped in a SwapWriter by New so
	// the progress renderer can route it.
	Stdout io.Writer

	// Stderr is the swappable stderr writer.
	Stderr *SwapWriter

	// NetworkPrefix is the prefix for new networks (default: "ic-").
	NetworkPrefix string

	// DefaultStoragePool is the storage pool to use for volumes (default: "default").
	DefaultStoragePool string

	// DescriptionFormat is the format string for resource descriptions (default: "incus-compose: %s").
	DescriptionFormat string

	// ProvidedConnection allows injecting an existing connection (for testing).
	ProvidedConnection *iclient.Connection

	// CacheProject is the project name to use as image cache.
	// If set, the project will be created if it doesn't exist.
	CacheProject string

	// GlobalProject is the project holding the instances the library runs.
	GlobalProject string

	// GlobalNetwork is the internal network in GlobalProject shared by sidecars.
	GlobalNetwork string

	// LocksVolume is the storage volume holding advisory locks in GlobalProject.
	LocksVolume string

	// SleepImage is the image providing ic-sleep for one-off and init containers.
	SleepImage string

	// ToolsVolume is the storage volume holding helper tools.
	ToolsVolume string

	// ToolsMount is the mount path for helper tools.
	ToolsMount string

	// AllowRemoteMounts permits pass-through bind mounts on a remote Incus server.
	AllowRemoteMounts bool
}

// ClientOption is a functional option for configuring the Client.
type ClientOption func(*ClientConfig)

// ClientToolsVolume sets the storage volume name holding helper tools.
func ClientToolsVolume(vol string) ClientOption {
	return func(c *ClientConfig) { c.ToolsVolume = vol }
}

// ClientToolsMount sets the mount path for helper tools.
func ClientToolsMount(mount string) ClientOption {
	return func(c *ClientConfig) { c.ToolsMount = mount }
}

// ClientSleepImage sets the sleep image to use for one-off and init containers.
func ClientSleepImage(img string) ClientOption {
	return func(c *ClientConfig) { c.SleepImage = img }
}

// ClientURL sets the Incus server ClientURL.
func ClientURL(u string) ClientOption {
	return func(c *ClientConfig) { c.URL = u }
}

// ClientLogger sets the client to use within the created client.
func ClientLogger(l *slog.Logger) ClientOption {
	return func(c *ClientConfig) { c.Logger = l }
}

// ClientStdout sets the clients stdout.
func ClientStdout(w io.Writer) ClientOption {
	return func(c *ClientConfig) { c.Stdout = w }
}

// ClientStderrWriter sets the swappable writer.
func ClientStderrWriter(lw *SwapWriter) ClientOption {
	return func(c *ClientConfig) { c.Stderr = lw }
}

// ClientDefaultStoragePool sets the default storage pool name.
func ClientDefaultStoragePool(n string) ClientOption {
	return func(c *ClientConfig) { c.DefaultStoragePool = n }
}

// ClientNetworkPrefix sets the prefix for network names.
func ClientNetworkPrefix(n string) ClientOption {
	return func(c *ClientConfig) { c.NetworkPrefix = n }
}

// ClientDescriptionFormat sets the format string for resource descriptions.
func ClientDescriptionFormat(n string) ClientOption {
	return func(c *ClientConfig) { c.DescriptionFormat = n }
}

// ClientProvideConnection injects an existing Incus connection.
func ClientProvideConnection(conn *iclient.Connection) ClientOption {
	return func(c *ClientConfig) {
		c.ProvidedConnection = conn
	}
}

// ClientCacheProject sets the project name to use as image cache.
func ClientCacheProject(n string) ClientOption {
	return func(c *ClientConfig) { c.CacheProject = n }
}

// ClientGlobalProject sets the project holding the library's own instances.
func ClientGlobalProject(n string) ClientOption {
	return func(c *ClientConfig) { c.GlobalProject = n }
}

// ClientGlobalNetwork sets the internal network name in GlobalProject.
func ClientGlobalNetwork(n string) ClientOption {
	return func(c *ClientConfig) { c.GlobalNetwork = n }
}

// ClientLocksVolume sets the storage volume name holding advisory locks in GlobalProject.
func ClientLocksVolume(n string) ClientOption {
	return func(c *ClientConfig) { c.LocksVolume = n }
}

// ClientAllowRemoteMounts permits pass-through bind mounts on a remote Incus server.
func ClientAllowRemoteMounts(allow bool) ClientOption {
	return func(c *ClientConfig) { c.AllowRemoteMounts = allow }
}

// GlobalClient provides a high-level interface to Incus operations.
type GlobalClient struct {
	ctx    context.Context
	config ClientConfig

	logger *slog.Logger

	stdout    *SwapWriter
	stderr    *SwapWriter
	cliConfig *iclient.Config

	// projectsMu guards projects: workers ensure projects concurrently. It is
	// not mu, which EnsureProject takes through IsConnected.
	projectsMu sync.Mutex
	projects   []*Client

	// mu guards the connection state below; Connect writes it while workers read it.
	mu sync.Mutex

	incus      *iclient.Connection
	imageCache *Client
	unix       bool
	connected  bool
	restricted bool

	readOnly atomic.Bool

	// Read once at connect: GetServer memoizes into the shared *ProtocolIncus,
	// so calling it per service/network/port both races and re-queries.
	apiExtensions           []string
	lxcHookPath             bool
	httpsAddress            string
	clustered               bool
	serverName              string
	storageSupportedDrivers []incusApi.ServerStorageDriverInfo
	clusterMembers          []incusApi.ClusterMember
	storagePoolRemote       map[string]bool

	// Cache for ConnectionIP()
	connectionIPs []net.IP

	// networkTypes caches each network's Incus type, keyed by project/name.
	networkTypes sync.Map

	// DetectOVN creates a throwaway network when the server has no OVN network,
	// which takes seconds to fail where OVN is not set up, so ask once.
	ovnOnce      sync.Once
	ovnSupported bool

	// ports is shared by every project of the process: their instances are
	// created in parallel, and two of them must not be handed one host port.
	ports portClaims

	// hooksMu guards the three hooks below: every project client built stacks
	// its own debug hooks on them, and workers build project clients
	// concurrently.
	hooksMu sync.Mutex

	// hookBefore is called hookBefore any action.
	hookBefore func(ctx context.Context, action Action, r Resource, args Options, err error) error

	// hookAfter is called hookAfter any action.
	hookAfter func(ctx context.Context, action Action, r Resource, args Options, err error) error

	progressHandler func(action Action, r Resource, args Options, p Progress)

	// outputHandler is called when a resource produces output (e.g., logs).
	outputHandler func(action Action, r Resource, data []byte)

	hookOperation func(ctx context.Context, action Action, r Resource, args Options, op <-chan incusApi.Operation, err error) error
}

// New creates a new Client with the provided context and logger.
func New(ctx context.Context, opts ...ClientOption) *GlobalClient {
	config := ClientConfig{
		Logger:             slog.Default(),
		DefaultStoragePool: shared.StoragePoolDetect,
		NetworkPrefix:      "ic-",
		DescriptionFormat:  DefaultGlobalProject + ": %s",
		GlobalProject:      DefaultGlobalProject,
		LocksVolume:        DefaultLocksVolume,
		SleepImage:         DefaultSleepImage,
		ToolsVolume:        DefaultToolsVolume,
		ToolsMount:         DefaultToolsMount,
		Stdout:             os.Stdout,
		Stderr:             NewSwapWriter(os.Stderr),
	}

	for _, o := range opts {
		o(&config)
	}

	// Load CLI config by default for image server resolution
	cliConf, err := iclient.ReadConfig("")
	if err != nil {
		cliConf = iclient.ConfigDefaultConfig()
	}

	// Stdout becomes swappable like stderr, so the progress renderer can
	// route the builder's output over its block; the builder is its only
	// consumer.
	stdout, ok := config.Stdout.(*SwapWriter)
	if !ok {
		stdout = NewSwapWriter(config.Stdout)
	}

	c := &GlobalClient{
		ctx:       ctx,
		config:    config,
		logger:    config.Logger,
		stdout:    stdout,
		stderr:    config.Stderr,
		cliConfig: cliConf,
	}

	c.hookBefore = func(_ context.Context, action Action, r Resource, args Options, err error) error {
		return err
	}

	c.hookAfter = func(_ context.Context, action Action, r Resource, args Options, err error) error {
		if err == nil {
			return nil
		}

		var errs []error
		for _, e := range splitJoined(err) {
			var cErr *Error
			switch {
			case !errors.As(e, &cErr):
				errs = append(errs, ErrUnknown.WithResource(r).Wrap(e))
			case cErr.Error() == e.Error():
				errs = append(errs, cErr.WithResource(r))
			default:
				// The text around it says what failed, so it stays.
				errs = append(errs, &Error{sentinel: cErr.sentinel, text: fmt.Sprint(r), wrapped: e, severity: cErr.severity})
			}
		}

		if len(errs) == 1 {
			return errs[0]
		}

		return errors.Join(errs...)
	}

	c.hookOperation = func(ctx context.Context, action Action, r Resource, args Options, op <-chan incusApi.Operation, err error) error {
		if err != nil {
			return err
		}

		if op == nil {
			return ErrNilPointer
		}

		_, err = iclient.WaitOperation(ctx, c.watchOperation(ctx, action, r, args, op))
		if err != nil {
			return ErrOperation.Wrap(err)
		}

		return nil
	}

	return c
}

// watchOperation reports an operation's updates to the progress handler on the way past.
func (c *GlobalClient) watchOperation(ctx context.Context, action Action, r Resource, args Options, updates <-chan incusApi.Operation) <-chan incusApi.Operation {
	if c.progressHandler == nil {
		return updates
	}

	out := make(chan incusApi.Operation)

	go func() {
		defer close(out)

		for update := range updates {
			c.reportProgress(action, r, args, update)

			select {
			case out <- update:
			case <-ctx.Done():
				return
			}

			if update.StatusCode.IsFinal() {
				return
			}
		}
	}()

	return out
}

// NewTestClient creates a new GlobalClient for testing.
func NewTestClient(ctx context.Context) (*GlobalClient, error) {
	remote, ok := os.LookupEnv("INCUS_REMOTE")
	if !ok {
		remote = "local"
	}

	slog.DebugContext(ctx, "Connecting", "remote", remote)

	config, err := iclient.ReadConfig("")
	if err != nil {
		return nil, ErrConnectionFailed.Wrap(err)
	}

	info, err := config.RemoteInfos(remote)
	if err != nil {
		return nil, ErrConnectionFailed.Wrap(err)
	}

	conn, err := iclient.NewConnection(info)
	if err != nil {
		return nil, ErrConnectionFailed.Wrap(err)
	}

	opts := []ClientOption{ClientProvideConnection(conn)}

	pool, ok := os.LookupEnv("INCUS_COMPOSE_STORAGE_POOL")
	if ok {
		opts = append(opts, ClientDefaultStoragePool(pool))
	}

	cacheProject := "incus-compose-tests-cache"
	p, ok := os.LookupEnv("INCUS_COMPOSE_IMAGE_CACHE")
	if ok {
		cacheProject = p
	}

	// Use own cache project for tests.
	opts = append(opts,
		ClientCacheProject(cacheProject),
		ClientToolsVolume("incus-compose-tools"),
		ClientToolsMount("/incus-compose-tools"),
	)

	c := New(ctx, opts...)
	if err := c.Connect(); err != nil {
		return nil, err
	}

	return c, nil
}

// NewOfflineClient creates a disconnected project client for resource planning.
// It can create in-memory resources, but cannot run Incus operations.
func NewOfflineClient(ctx context.Context, projectName string, opts ...ClientOption) *Client {
	gc := New(ctx, opts...)
	gc.unix = true
	config := gc.config
	config.DescriptionFormat = fmt.Sprintf(config.DescriptionFormat, projectName) + ":%s"

	return &Client{
		ctx:          ctx,
		globalClient: gc,
		config:       config,
		project:      projectName,
		incusProject: SanitizeProjectName(projectName),
		logger:       gc.logger.With("project", projectName),
	}
}

// Connect establishes a connection to the Incus server.
func (c *GlobalClient) Connect() error {
	if c.config.ProvidedConnection == nil {
		return errors.New("provide a ProvidedConnection")
	}

	incus := c.config.ProvidedConnection

	info, err := incus.GetConnectionInfo(c.ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConnectionFailed, err)
	}

	c.mu.Lock()
	c.config.URL = info.URL
	c.unix = info.SocketPath != ""
	c.incus = incus
	c.connected = true
	c.mu.Unlock()

	c.logger.Debug("Connected", "url", c.config.URL)

	server, _, err := c.incus.GetServer(c.ctx)
	if err != nil {
		return ErrConnectionFailed.Wrap(err)
	}

	// A restricted certificate gets no server config, so core.https_address
	// reads empty there whatever it is set to. Environment.Addresses is derived
	// from it and is shown to every trusted client; its port is all that is
	// left to keep, and an unspecified host falls back the same way ":8443" does.
	httpsAddress := server.Config["core.https_address"]
	if httpsAddress == "" && len(server.Environment.Addresses) > 0 {
		_, port, err := net.SplitHostPort(server.Environment.Addresses[0])
		if err != nil {
			return ErrConnectionFailed.Wrap(err)
		}

		httpsAddress = net.JoinHostPort("", port)
	}

	// Image caching copies images between Incus projects using pull mode, which
	// needs the server reachable over the network. Fail early with a clear
	// message instead of a cryptic copy error later. Without a cache nothing
	// here needs it: healthd and the sidecars check HTTPSAddress themselves.
	if httpsAddress == "" && c.config.CacheProject != "" {
		return ErrServerNotListening
	}

	// For a TLS client auth_user_name names the trust store entry that let it
	// in, which a restricted certificate may read: its own, or that of the CA
	// in the trust store that issued it, whose restriction it shares. One
	// trusted through core.trust_ca_certificates has no entry, and is not
	// restricted.
	restricted := false
	if server.AuthUserMethod == incusApi.AuthenticationMethodTLS {
		cert, err := c.incus.GetCertificate(c.ctx, server.AuthUserName)
		if err != nil && !incusApi.StatusErrorCheck(err, http.StatusNotFound) {
			return ErrConnectionFailed.Wrap(err)
		}

		restricted = err == nil && cert.Restricted
	}

	c.mu.Lock()
	c.restricted = restricted
	c.apiExtensions = server.APIExtensions
	c.lxcHookPath = !slices.Contains(server.APIExtensions, shared.Incus76Extension) && lxcRuntimeHooks(server.Environment)
	c.httpsAddress = httpsAddress
	c.clustered = server.Environment.ServerClustered
	if server.Environment.ServerClustered {
		c.serverName = server.Environment.ServerName
	}
	c.storageSupportedDrivers = server.Environment.StorageSupportedDrivers
	c.mu.Unlock()

	// Static addresses, gateways and oci.dns.* on OCI instances, which every
	// compose network attachment relies on.
	if !c.HasExtension(shared.Incus72Extension) {
		return ErrServerTooOld.WithText("(this one reports " + server.Environment.ServerVersion + ")")
	}

	if c.config.DefaultStoragePool == shared.StoragePoolDetect {
		err = c.detectStoragePool()
		if err != nil {
			return err
		}
	}

	return c.setupImageCache()
}

// SetReadOnly makes Connect, EnsureProject and an Ensure without OptionCreate
// only fetch: they create, update and remove nothing. Set it before Connect.
func (c *GlobalClient) SetReadOnly() {
	c.readOnly.Store(true)
}

// Connection returns the connection scoped to the default project, safe for concurrent use.
func (c *GlobalClient) Connection() (*iclient.Connection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.connected {
		return nil, ErrDisconnected
	}

	return c.incus, nil
}

type detectedPool struct {
	name   string
	remote bool
}

func selectDetectedPool(clustered bool, defaultProfilePool string, pools []detectedPool) string {
	if clustered {
		if defaultProfilePool != "" {
			for _, p := range pools {
				if p.name == defaultProfilePool && p.remote {
					return p.name
				}
			}
		}

		for _, p := range pools {
			if p.remote {
				return p.name
			}
		}
	}

	if defaultProfilePool != "" {
		return defaultProfilePool
	}

	if len(pools) > 0 {
		return pools[0].name
	}

	return ""
}

// detectStoragePool picks the default storage pool; on a cluster it prefers a
// remote (shared) pool when one exists, otherwise the default profile's root
// disk pool, falling back to the first storage pool on the server.
func (c *GlobalClient) detectStoragePool() error {
	var defaultProfilePool string

	profile, _, err := c.incus.GetProfile(c.ctx, incusApi.ProjectDefaultName, "default")
	if err == nil {
		for _, device := range profile.Devices {
			if device["type"] == "disk" && device["path"] == "/" && device["pool"] != "" {
				defaultProfilePool = device["pool"]
				break
			}
		}
	}

	if !c.clustered && defaultProfilePool != "" {
		c.config.DefaultStoragePool = defaultProfilePool
		return nil
	}

	names, err := c.incus.GetStoragePoolNames(c.ctx)
	if err != nil {
		return fmt.Errorf("detecting storage pool: %w", err)
	}

	if len(names) == 0 {
		return fmt.Errorf("detecting storage pool: no storage pools found on server")
	}

	if !c.clustered {
		c.config.DefaultStoragePool = names[0]
		return nil
	}

	pools := make([]detectedPool, 0, len(names))
	for _, name := range names {
		pool, _, err := c.incus.GetStoragePool(c.ctx, name)
		if err != nil {
			return fmt.Errorf("detecting storage pool %q: %w", name, err)
		}

		remote := c.isStorageDriverRemote(pool.Driver)
		pools = append(pools, detectedPool{name: name, remote: remote})

		c.mu.Lock()
		if c.storagePoolRemote == nil {
			c.storagePoolRemote = map[string]bool{}
		}
		c.storagePoolRemote[name] = remote
		c.mu.Unlock()
	}

	c.config.DefaultStoragePool = selectDetectedPool(c.clustered, defaultProfilePool, pools)
	return nil
}

// setupImageCache configures the image cache based on CacheProject or defaults.
func (c *GlobalClient) setupImageCache() error {
	if c.config.CacheProject != "" {
		// Use dedicated cache project (create if needed)
		cacheClient, err := c.EnsureProject(c.config.CacheProject, EnsureProjectWithCreate())
		if err != nil && c.readOnly.Load() && errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			// Try again without create for parallel creates.
			cacheClient, err = c.EnsureProject(c.config.CacheProject)
			if err != nil {
				return fmt.Errorf("ensuring cache project %s: %w", c.config.CacheProject, err)
			}
		}
		c.imageCache = cacheClient
	}

	return nil
}

// LogError logs an error.
// The `any` here is ok.
func (c *GlobalClient) LogError(msg string, args ...any) {
	c.logger.ErrorContext(c.ctx, msg, args...)
}

// LogWarn logs a warning.
// The `any` here is ok.
func (c *GlobalClient) LogWarn(msg string, args ...any) {
	c.logger.WarnContext(c.ctx, msg, args...)
}

// LogInfo logs an info message.
// The `any` here is ok.
func (c *GlobalClient) LogInfo(msg string, args ...any) {
	c.logger.InfoContext(c.ctx, msg, args...)
}

// SwapStderr redirects this client's log output to w.
func (c *GlobalClient) SwapStderr(w io.Writer) io.Writer {
	return c.stderr.Swap(w)
}

// SwapStdout redirects this client's standard output to w.
func (c *GlobalClient) SwapStdout(w io.Writer) io.Writer {
	return c.stdout.Swap(w)
}

// Stdout returns this clients standard output.
func (c *GlobalClient) Stdout() io.Writer {
	return c.stdout
}

// Stderr returns this clients error output.
func (c *GlobalClient) Stderr() io.Writer {
	return c.stderr
}

// LogDebug logs a debug message.
// The `any` here is ok.
func (c *GlobalClient) LogDebug(msg string, args ...any) {
	c.logger.Log(c.ctx, slog.LevelDebug, msg, args...)
}

// IsDebugging returns true if debug logging is enabled.
func (c *GlobalClient) IsDebugging() bool {
	return c.logger.Enabled(c.ctx, slog.LevelDebug)
}

// IsConnected returns true if the client is connected.
func (c *GlobalClient) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.connected
}

// IsRemote returns true if connected via network (not unix socket).
func (c *GlobalClient) IsRemote() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return !c.unix
}

// CliConfig returns the CLI config for image server resolution.
func (c *GlobalClient) CliConfig() *iclient.Config {
	return c.cliConfig
}

func (c *GlobalClient) getProject(name string) (*Client, error) {
	incusName := SanitizeProjectName(name)

	project, _, err := c.incus.GetProject(c.ctx, incusName)
	if err != nil {
		return nil, err
	}

	c.logger.DebugContext(c.ctx, "Got project", "name", name, "incus_name", incusName)
	return c.newProjectClient(name, incusName, false, project.Config)
}

// EnsureProjectOption is a functional option for configuring project creation.
type EnsureProjectOption func(*ensureProjectOptions)

type ensureProjectOptions struct {
	create        bool
	config        map[string]string
	skipHealthd   bool
	networkDriver string
}

// EnsureProjectWithCreate enables project creation if the project doesn't exist.
func EnsureProjectWithCreate() EnsureProjectOption {
	return func(opts *ensureProjectOptions) {
		opts.create = true
	}
}

// EnsureProjectWithConfig sets configuration options to apply when creating the project.
// These options are merged with default features configuration.
func EnsureProjectWithConfig(config map[string]string) EnsureProjectOption {
	return func(opts *ensureProjectOptions) {
		opts.config = config
	}
}

// EnsureProjectWithSkipHealthd skips as the name says any healthd calls.
func EnsureProjectWithSkipHealthd() EnsureProjectOption {
	return func(opts *ensureProjectOptions) {
		opts.skipHealthd = true
	}
}

// EnsureProjectWithNetworkDriver sets the network driver mode for project creation.
func EnsureProjectWithNetworkDriver(driver string) EnsureProjectOption {
	return func(opts *ensureProjectOptions) {
		opts.networkDriver = driver
	}
}

// NetworkType returns a network's Incus type, reading it once and caching it.
func (c *GlobalClient) NetworkType(ctx context.Context, project string, name string) (string, error) {
	key := project + "/" + name

	if v, ok := c.networkTypes.Load(key); ok {
		if typ, ok := v.(string); ok {
			return typ, nil
		}
	}

	network, _, err := c.incus.GetNetwork(ctx, project, name)
	if err != nil {
		notFound := incusApi.StatusErrorCheck(err, http.StatusNotFound)
		if notFound {
			return "", ErrNotFound.WithText("network " + name).Wrap(err)
		}

		return "", err
	}

	c.networkTypes.Store(key, network.Type)

	return network.Type, nil
}

// InvalidateNetworkType clears the cached network type for a given network in a project.
func (c *GlobalClient) InvalidateNetworkType(project string, name string) {
	c.networkTypes.Delete(project + "/" + name)
}

// DetectOVN reports whether the server supports OVN networks. The answer is
// read once per client.
func (c *GlobalClient) DetectOVN() (bool, error) {
	c.ovnOnce.Do(func() {
		c.ovnSupported = c.probeOVN()
	})

	return c.ovnSupported, nil
}

func (c *GlobalClient) probeOVN() bool {
	if !c.HasExtension(shared.Incus75Extension) {
		return false
	}

	// Cheap checks first: the probe below takes seconds to fail where OVN is
	// not set up. One listing of every network, host interfaces included.
	networks, err := c.incus.GetNetworksAllProjects(c.ctx)
	if err == nil && slices.ContainsFunc(networks, func(n incusApi.Network) bool { return n.Type == "ovn" && n.Status == "Created" }) {
		return true
	}

	// Incus attaches OVN ports to the integration bridge and never creates it
	// (ovn-controller does), so a host without it cannot run OVN. IncusOS lists
	// host interfaces by role, so the bridge may not show there.
	incusOS, osErr := c.incus.IsIncusOS(c.ctx)
	if err == nil && osErr == nil && !incusOS {
		server, _, serverErr := c.incus.GetServer(c.ctx)
		if serverErr == nil {
			bridge := server.Config["network.ovn.integration_bridge"]
			if bridge == "" {
				bridge = "br-int"
			}

			if !slices.ContainsFunc(networks, func(n incusApi.Network) bool { return n.Name == bridge }) {
				return false
			}
		}
	}

	// Fallback probe: create a throwaway type=ovn, network=none network in default.
	probeName := fmt.Sprintf("ic-probe-%x", time.Now().UnixNano())
	createErr := c.incus.CreateNetwork(c.ctx, "default", incusApi.NetworksPost{
		Name: probeName,
		Type: "ovn",
		NetworkPut: incusApi.NetworkPut{
			Config: map[string]string{
				"network": "none",
			},
		},
	}, nil)
	if createErr != nil {
		// Creation failure means the server does not support OVN.
		return false
	}

	deleteErr := c.incus.DeleteNetwork(c.ctx, "default", probeName)
	if deleteErr != nil {
		c.LogWarn("Failed to delete OVN probe network", "network", probeName, "error", deleteErr)
	}

	return true
}

// ProjectConfig returns the Incus project's config, empty if it does not exist.
func (c *GlobalClient) ProjectConfig(name string) (map[string]string, error) {
	incusName := SanitizeProjectName(name)

	project, _, err := c.incus.GetProject(c.ctx, incusName)
	if incusApi.StatusErrorCheck(err, http.StatusNotFound) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading project %s: %w", incusName, err)
	}

	return project.Config, nil
}

// ProjectsWithConfig returns the names of the Incus projects carrying key set
// to value.
func (c *GlobalClient) ProjectsWithConfig(key, value string) ([]string, error) {
	projects, err := c.incus.GetProjects(c.ctx)
	if err != nil {
		return nil, fmt.Errorf("listing projects: %w", err)
	}

	var names []string
	for _, project := range projects {
		if project.Config[key] == value {
			names = append(names, project.Name)
		}
	}

	return names, nil
}

// AddMissingProjectConfig adds declared config keys the project does not have yet.
func (c *GlobalClient) AddMissingProjectConfig(name string, config map[string]string) error {
	if len(config) == 0 {
		return nil
	}

	incusName := SanitizeProjectName(name)

	project, etag, err := c.incus.GetProject(c.ctx, incusName)
	if err != nil {
		return fmt.Errorf("reading project %s: %w", incusName, err)
	}

	missing := []string{}
	writable := project.Writable()

	if writable.Config == nil {
		writable.Config = incusApi.ConfigMap{}
	}

	for key, value := range config {
		_, ok := writable.Config[key]
		if ok {
			continue
		}

		writable.Config[key] = value
		missing = append(missing, key)
	}

	if len(missing) == 0 {
		return nil
	}

	slices.Sort(missing)

	// Incus would refuse the update; name what the admin has to set instead.
	if c.Restricted() {
		set := make([]string, 0, len(missing))
		for _, key := range missing {
			set = append(set, key+"="+config[key])
		}

		return ErrRestricted.WithText(fmt.Sprintf(
			"project %q lacks config the certificate may not set; the admin sets it with `incus project set %s %s`",
			incusName, incusName, strings.Join(set, " ")))
	}

	c.logger.DebugContext(c.ctx, "Adding missing project config", "name", name, "incus_name", incusName, "keys", missing)

	err = c.incus.UpdateProject(c.ctx, incusName, writable, etag)
	if err != nil {
		return fmt.Errorf("updating project %s: %w", incusName, err)
	}

	return nil
}

// UpdateProjectConfig updates or sets config keys on the project.
func (c *GlobalClient) UpdateProjectConfig(name string, config map[string]string) error {
	if len(config) == 0 {
		return nil
	}

	incusName := SanitizeProjectName(name)

	project, etag, err := c.incus.GetProject(c.ctx, incusName)
	if err != nil {
		return fmt.Errorf("reading project %s: %w", incusName, err)
	}

	writable := project.Writable()
	if writable.Config == nil {
		writable.Config = incusApi.ConfigMap{}
	}

	changed := []string{}
	for key, value := range config {
		if writable.Config[key] != value {
			writable.Config[key] = value
			changed = append(changed, key)
		}
	}

	if len(changed) == 0 {
		return nil
	}

	slices.Sort(changed)
	c.logger.DebugContext(c.ctx, "Updating project config", "name", name, "incus_name", incusName, "keys", changed)

	err = c.incus.UpdateProject(c.ctx, incusName, writable, etag)
	if err != nil {
		return fmt.Errorf("updating project %s: %w", incusName, err)
	}

	return nil
}

func (c *GlobalClient) createProject(name string, config map[string]string) (*Client, error) {
	incusName := SanitizeProjectName(name)

	// Merge user-provided config with defaults
	projectConfig := incusApi.ConfigMap{"features.profiles": "true"}
	for k, v := range config {
		projectConfig[k] = v
	}

	// Create project
	err := c.incus.CreateProject(c.ctx, incusApi.ProjectsPost{
		Name: incusName,
		ProjectPut: incusApi.ProjectPut{
			Description: fmt.Sprintf(c.config.DescriptionFormat, name),
			Config:      projectConfig,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("creating project %s (incus: %s): %w", name, incusName, err)
	}

	// c.logger.DebugContext(c.Ctx, "Created project", "name", name, "incus_name", incusName)
	return c.newProjectClient(name, incusName, true, projectConfig)
}

// EnsureProject ensures a project exists and returns a Client for it.
// Options control whether the project is created if it doesn't exist and what config to apply.
func (c *GlobalClient) EnsureProject(name string, opts ...EnsureProjectOption) (*Client, error) {
	if !c.IsConnected() {
		return nil, ErrDisconnected
	}

	// Apply options
	options := &ensureProjectOptions{}
	for _, opt := range opts {
		opt(options)
	}

	c.projectsMu.Lock()
	known := slices.IndexFunc(c.projects, func(p *Client) bool { return p != nil && p.project == name })
	if known >= 0 {
		p := c.projects[known]
		c.projectsMu.Unlock()

		return p, nil
	}
	c.projectsMu.Unlock()

	p, err := c.getProject(name)
	if err == nil && c.readOnly.Load() {
		return p, nil
	}
	if err == nil {
		// Same reason as Instance.addMissingConfig.
		err = c.AddMissingProjectConfig(name, options.config)
		if err != nil {
			return nil, err
		}

		return p, nil
	}

	if !options.create || c.readOnly.Load() {
		return nil, ErrNotFound.WithKindName(KindProject, name).Wrap(err)
	}

	// Incus would refuse the create; say who can do it instead.
	if c.Restricted() {
		return nil, ErrRestricted.WithText(fmt.Sprintf(
			"project %q does not exist or is not one of the certificate's projects; the admin creates it and adds it to them",
			SanitizeProjectName(name))).Wrap(err)
	}

	if options.config == nil {
		options.config = map[string]string{}
	}

	_, hasFeaturesNetworks := options.config["features.networks"]
	if !hasFeaturesNetworks {
		driver := options.networkDriver
		if driver == "" {
			driver = "auto"
		}

		if (driver == "ovn" || driver == "auto") && !c.HasExtension(shared.Incus75Extension) {
			if driver == "ovn" {
				c.LogWarn("For ovn network driver you need at least incus 7.5 or 7.0.2 LTS, forcing bridge")
			}

			driver = "bridge"
		}

		switch driver {
		case "bridge":
			// Leave features.networks off for bridge mode.
		case "ovn":
			supported, err := c.DetectOVN()
			if err != nil {
				return nil, fmt.Errorf("detecting OVN support: %w", err)
			}
			if !supported {
				return nil, fmt.Errorf("server does not support OVN networks")
			}
			options.config["features.networks"] = "true"
		case "auto":
			supported, _ := c.DetectOVN()
			if supported {
				options.config["features.networks"] = "true"
			}
		}
	}

	p, createErr := c.createProject(name, options.config)
	if createErr != nil {
		// Another process may have created the project in the meantime.
		fallback, getErr := c.getProject(name)
		if getErr != nil {
			return nil, createErr
		}

		p = fallback
	}

	return p, nil
}

// DeleteProject deletes a project and removes it from the cache.
func (c *GlobalClient) DeleteProject(name string, force bool) error {
	if !c.IsConnected() {
		return ErrDisconnected
	}

	incusName := SanitizeProjectName(name)

	// Incus would refuse the delete; say who can do it instead.
	if c.Restricted() {
		return ErrRestricted.WithText(fmt.Sprintf("the certificate may not delete project %q; the admin deletes it", incusName))
	}

	// c.logger.DebugContext(c.Ctx, "Deleting project", "name", name, "incus_name", incusName)

	err := c.incus.DeleteProject(c.ctx, incusName, &iclient.DeleteProjectArgs{Force: force})
	if err != nil {
		return err
	}

	// Delete networks - they are global, not project-scoped
	c.projectsMu.Lock()
	cached := slices.IndexFunc(c.projects, func(p *Client) bool { return p.project == name })
	var deleted *Client
	if cached >= 0 {
		deleted = c.projects[cached]
		c.projects = slices.Delete(c.projects, cached, cached+1)
	}
	c.projectsMu.Unlock()

	if deleted != nil {
		networks, err := ByKind[*Network](deleted.resources.all(), KindNetwork)
		if err != nil {
			c.LogWarn("Deleting networks", "error", err)
		}

		for _, n := range networks {
			err = RunAction(c.ctx, n, ActionDelete, OptionForce())
			if err != nil {
				c.LogWarn("Deleting network", "network", n, "error", err)
			}
		}
	}

	c.networkTypes.Range(func(key, value any) bool {
		k, ok := key.(string)
		if ok && strings.HasPrefix(k, name+"/") {
			c.networkTypes.Delete(k)
		}

		return true
	})

	return nil
}

// Progress describes the live state of a long-running resource operation.
//
// Native Incus images report a real percentage ("rootfs: 42% (3.10MB/s)"),
// so Percent is set. OCI image pulls only emit status text ("Retrieving OCI
// image from registry"); for those Percent is -1 and only Text is meaningful,
// because the registry download runs as an opaque skopeo subprocess with no
// byte or percentage feedback.
type Progress struct {
	// Percent is 0-100, or -1 when the operation reports no percentage.
	Percent int

	// Text is the raw status text from Incus, empty when none was reported.
	Text string
}

func (c *GlobalClient) reportProgress(action Action, r Resource, args Options, opAPI incusApi.Operation) {
	if c.progressHandler == nil || opAPI.StatusCode.IsFinal() {
		return
	}

	// Incus stores progress in Metadata with keys ending in "_progress".
	p := Progress{Percent: -1}

	if opAPI.Metadata != nil {
		for key, val := range opAPI.Metadata {
			if strings.HasSuffix(key, "_progress") {
				if s, ok := val.(string); ok {
					p.Text = s
					p.Percent = parsePercent(s)
				}
				break
			}
		}
	}

	c.progressHandler(action, r, args, p)
}

// emitProgress sends a progress event that is not backed by an Incus operation,
// for in-client waits like blocking on a dependency's health. It is a no-op
// when no handler is registered. Like reportProgress it may run concurrently.
func (c *GlobalClient) emitProgress(action Action, r Resource, args Options, p Progress) {
	if c.progressHandler == nil {
		return
	}

	c.progressHandler(action, r, args, p)
}

// parsePercent extracts a "NN%" value from an Incus progress string, returning
// -1 when none is present (as with OCI status text). It finds the percent sign
// anywhere in the string, e.g. "rootfs: 42% (3.10MB/s)" -> 42.
func parsePercent(s string) int {
	idx := strings.Index(s, "%")
	if idx <= 0 {
		return -1
	}

	// Walk backwards from % to the start of the number.
	start := idx - 1
	for start >= 0 && s[start] >= '0' && s[start] <= '9' {
		start--
	}
	start++ // Move past the non-digit.
	if start >= idx {
		return -1
	}

	percent := -1
	if _, err := fmt.Sscanf(s[start:], "%d%%", &percent); err != nil {
		return -1
	}
	return percent
}

// AddHookBefore adds a hook that will be executed before any action (FIFO order).
// You may use it for abort control.
func (c *GlobalClient) AddHookBefore(hook func(ctx context.Context, action Action, r Resource, args Options, err error) error) {
	c.hooksMu.Lock()
	defer c.hooksMu.Unlock()

	prevHook := c.hookBefore
	newHook := func(ctx context.Context, action Action, r Resource, args Options, err error) error {
		// Run previous hooks FIRST (FIFO)
		if err := prevHook(ctx, action, r, args, err); err != nil {
			return err
		}
		// Then run the new hook
		return hook(ctx, action, r, args, nil)
	}

	c.hookBefore = newHook
}

// AddHookAfter adds a hook that will be executed after any action (LIFO order).
func (c *GlobalClient) AddHookAfter(hook func(ctx context.Context, action Action, r Resource, args Options, err error) error) {
	c.hooksMu.Lock()
	defer c.hooksMu.Unlock()

	prevHook := c.hookAfter
	newHook := func(ctx context.Context, action Action, r Resource, args Options, err error) error {
		// Run new hook FIRST, then pass result to previous hooks (LIFO)
		err = hook(ctx, action, r, args, err)
		return prevHook(ctx, action, r, args, err)
	}

	c.hookAfter = newHook
}

// SetOutputHandler sets the handler for resource output (e.g., logs).
// The handler receives raw bytes - formatting is the caller's responsibility.
func (c *GlobalClient) SetOutputHandler(handler func(action Action, r Resource, data []byte)) {
	c.outputHandler = handler
}

// SetProgressHandler sets the handler for live operation progress. Pass nil to
// disable. Operations run in parallel, so the handler may be called
// concurrently and must be safe for concurrent use.
func (c *GlobalClient) SetProgressHandler(handler func(action Action, r Resource, args Options, p Progress)) {
	c.progressHandler = handler
}

// NetworkBridgeIPs returns the IPv4 and IPv6 bridge addresses of an Incus network.
// The addresses are returned without CIDR notation.
// Addresses for which the network config key is absent or set to "none" are omitted.
func (c *GlobalClient) NetworkBridgeIPs(networkName string) (ipv4 []string, ipv6 []string, err error) {
	network, _, err := c.incus.GetNetwork(c.ctx, incusApi.ProjectDefaultName, networkName)
	if err != nil {
		return nil, nil, fmt.Errorf("getting network %s: %w", networkName, err)
	}

	if v := network.Config["ipv4.address"]; v != "" && v != "none" {
		ip, _, err := net.ParseCIDR(v)
		if err == nil {
			ipv4 = append(ipv4, ip.String())
		}
	} else if v := network.Config["ipv6.address"]; v != "" && v != "none" {
		ip, _, err := net.ParseCIDR(v)
		if err == nil {
			ipv6 = append(ipv6, ip.String())
		}
	}

	return ipv4, ipv6, nil
}

// URL returns the URL of the connection.
func (c *GlobalClient) URL() (*url.URL, error) {
	if !c.IsRemote() {
		return nil, errors.New("GlobalClient.URL needs a non unix connection")
	}

	return url.Parse(c.config.URL)
}

// ConnectionIPs returns the IP of the current connection,
// this function is cached by GlobalClient.connectionIP.
func (c *GlobalClient) ConnectionIPs() ([]net.IP, error) {
	if !c.IsRemote() {
		return nil, errors.New("GlobalClient.ConnectionIP needs a non unix connection")
	}

	if c.connectionIPs != nil {
		return c.connectionIPs, nil
	}

	u, err := url.Parse(c.config.URL)
	if err != nil {
		return nil, fmt.Errorf("while parsing url %q: %w", c.config.URL, err)
	}

	ip := net.ParseIP(u.Hostname())
	if ip != nil {
		c.connectionIPs = []net.IP{ip}
		return c.connectionIPs, nil
	}

	addrs, err := net.DefaultResolver.LookupIPAddr(context.Background(), u.Hostname())
	if err != nil {
		return nil, fmt.Errorf("while looking up the IP for %q: %w", c.config.URL, err)
	}

	ips := make([]net.IP, len(addrs))
	for i, addr := range addrs {
		ips[i] = addr.IP
	}

	c.connectionIPs = ips
	return c.connectionIPs, nil
}

// SameHost returns nil of the connected incus and the current host share the same ip else an error.
func (c *GlobalClient) SameHost() error {
	if c.unix {
		// Assume a unix socket is always on the same host.
		return nil
	}

	ips, err := c.ConnectionIPs()
	if err != nil {
		return err
	}

	// Source - https://stackoverflow.com/a/23558495
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("failed to get current hosts interfaces: %w", err)
	}

	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			return fmt.Errorf("failed to get ip addresses of %v: %w", i.Name, err)
		}

		for _, addr := range addrs {
			var ifaceIP net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ifaceIP = v.IP
			case *net.IPAddr:
				ifaceIP = v.IP
			}

			for _, ip := range ips {
				if slices.Equal(ifaceIP, ip) {
					return nil
				}
			}
		}
	}

	return errors.New("not on the same host")
}

// HTTPSAddress returns the core.https_address of the incus server.
func (c *GlobalClient) HTTPSAddress() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.connected {
		return "", ErrDisconnected
	}

	if c.httpsAddress == "" {
		return "", NewError("core.https_address is not set on the server")
	}

	return c.httpsAddress, nil
}

// GlobalProject returns the project holding the instances the library runs.
func (c *GlobalClient) GlobalProject() string {
	return c.config.GlobalProject
}

// GlobalNetwork returns the internal network name in GlobalProject.
func (c *GlobalClient) GlobalNetwork() string {
	return c.config.GlobalNetwork
}

// Restricted reports whether the certificate is restricted to projects: it can
// neither create nor edit them, nor reach the default project.
func (c *GlobalClient) Restricted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.restricted
}

// HasExtension returns whether the server has the given extension.
func (c *GlobalClient) HasExtension(ext string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Contains(c.apiExtensions, ext)
}

// LXCHookPath reports whether containers need the raw.lxc PATH shim: Incus
// before 7.6 does not set lxc.environment.hooks itself, and LXC before 7.0
// rejects the key.
func (c *GlobalClient) LXCHookPath() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lxcHookPath
}

// lxcRuntimeHooks reports whether the server's LXC knows lxc.environment.hooks.
// A listed feature is authoritative: a distro build before Incus 7.6 can carry
// the backported feature list. Otherwise fall back to the LXC version; an
// unknown or unparsable one counts as unsupported, because a rejected key stops
// every container while a missing shim only costs PATH.
func lxcRuntimeHooks(env incusApi.ServerEnvironment) bool {
	feature, ok := env.LXCFeatures["environment_runtime_hooks"]
	if ok {
		return feature == "true"
	}

	drivers := strings.Split(env.Driver, " | ")
	versions := strings.Split(env.DriverVersion, " | ")

	i := slices.Index(drivers, "lxc")
	if i < 0 || i >= len(versions) {
		return false
	}

	version, _, _ := strings.Cut(versions[i], "~")
	if strings.Contains(version, "(devel)") {
		return true
	}

	major, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(major)

	return err == nil && n >= 7
}

// IsClustered reports whether the server is part of an Incus cluster.
func (c *GlobalClient) IsClustered() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.clustered
}

// ServerName returns the name of the connected cluster member when clustered,
// or an empty string on a standalone server.
func (c *GlobalClient) ServerName() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.serverName
}

// ClusterMembers returns the members of the cluster.
func (c *GlobalClient) ClusterMembers() ([]incusApi.ClusterMember, error) {
	c.mu.Lock()
	if len(c.clusterMembers) > 0 {
		members := slices.Clone(c.clusterMembers)
		c.mu.Unlock()

		return members, nil
	}
	c.mu.Unlock()

	conn, err := c.Connection()
	if err != nil {
		return nil, err
	}

	members, err := conn.GetClusterMembers(c.ctx)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.clusterMembers = slices.Clone(members)
	c.mu.Unlock()

	return members, nil
}

// IsStoragePoolRemote reports whether poolName uses a remote (shared) storage driver.
func (c *GlobalClient) IsStoragePoolRemote(poolName string) (bool, error) {
	if poolName == "" {
		poolName = c.config.DefaultStoragePool
	}

	c.mu.Lock()
	remote, ok := c.storagePoolRemote[poolName]
	c.mu.Unlock()
	if ok {
		return remote, nil
	}

	conn, err := c.Connection()
	if err != nil {
		return false, err
	}

	pool, _, err := conn.GetStoragePool(c.ctx, poolName)
	if err != nil {
		return false, err
	}

	remote = c.isStorageDriverRemote(pool.Driver)

	c.mu.Lock()
	if c.storagePoolRemote == nil {
		c.storagePoolRemote = map[string]bool{}
	}
	c.storagePoolRemote[poolName] = remote
	c.mu.Unlock()

	return remote, nil
}

func (c *GlobalClient) isStorageDriverRemote(driver string) bool {
	c.mu.Lock()
	drivers := c.storageSupportedDrivers
	c.mu.Unlock()

	for _, d := range drivers {
		if d.Name == driver {
			return d.Remote
		}
	}

	return false
}

// LockDirect acquires an advisory lock by name on the LocksVolume in GlobalProject
// without waiting on the global project barrier.
func (c *GlobalClient) LockDirect(ctx context.Context, name string, stale time.Duration) (func(), error) {
	if !c.IsConnected() {
		return nil, ErrDisconnected
	}

	sysClient, err := c.EnsureProject(c.config.GlobalProject, EnsureProjectWithCreate())
	if err != nil {
		return nil, fmt.Errorf("getting global project %q for lock: %w", c.config.GlobalProject, err)
	}

	volName := c.config.LocksVolume
	if volName == "" {
		volName = DefaultLocksVolume
	}

	res, err := sysClient.Resource(KindStorageVolume, volName, &StorageVolumeConfig{})
	if err != nil {
		return nil, fmt.Errorf("getting locks volume %q in project %q: %w", volName, c.config.GlobalProject, err)
	}

	vol, ok := res.(*StorageVolume)
	if !ok {
		return nil, ErrUnknownResource.WithText(volName)
	}

	err = RunAction(ctx, vol, ActionEnsure, OptionCreate())
	if err != nil {
		return nil, fmt.Errorf("ensuring locks volume %q in project %q: %w", volName, c.config.GlobalProject, err)
	}

	sc, err := vol.SFTP(ctx)
	if err != nil {
		return nil, fmt.Errorf("connecting to locks volume %q in project %q: %w", volName, c.config.GlobalProject, err)
	}

	vLock, err := vol.Lock(ctx, sc, name, stale)
	if err != nil {
		sysClient.WarnError(sc.Close, "Failed closing SFTP connection for lock "+name)
		return nil, fmt.Errorf("acquiring lock %q in volume %q: %w", name, volName, err)
	}

	return func() {
		sysClient.WarnError(vLock.Unlock, "Failed releasing lock "+name)
		sysClient.WarnError(sc.Close, "Failed closing SFTP connection for lock "+name)
	}, nil
}

// LockGlobalProject acquires the advisory lock for the global project, blocking until held.
// Waiting for a held lock happens inside LockDirect, so what fails here is
// setting up the volume, and that is retried a few times only.
func (c *GlobalClient) LockGlobalProject(ctx context.Context) (func(), error) {
	return retry.NewWithData[func()](
		retry.Context(ctx),
		retry.Attempts(5),
		retry.Delay(250*time.Millisecond),
		retry.DelayType(retry.FixedDelay),
		retry.LastErrorOnly(true),
	).Do(func() (func(), error) {
		return c.LockDirect(ctx, "global", 30*time.Second)
	})
}

// Lock acquires an advisory lock by name on the configured LocksVolume in GlobalProject,
// first waiting on the global project barrier.
//
// Because LocksVolume resides inside GlobalProject, acquiring "global" first ensures that
// any in-flight infrastructure upgrade or project recreation has fully completed before
// opening an SFTP connection to the volume. Releasing it immediately allows independent
// resource locks to proceed in parallel without contention.
func (c *GlobalClient) Lock(ctx context.Context, name string, stale time.Duration) (func(), error) {
	release, err := c.LockGlobalProject(ctx)
	if err != nil {
		return nil, err
	}

	release()

	return c.LockDirect(ctx, name, stale)
}
