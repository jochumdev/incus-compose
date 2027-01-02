// Package main provides the incus-compose CLI.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/creativeprojects/go-selfupdate"
	"github.com/lmittmann/tint"
	"github.com/mattn/go-colorable"
	"github.com/mattn/go-isatty"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/cmd/incus-compose/version"
	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/project"
	"github.com/lxc/incus-compose/shared"
)

// managedKey marks a project or an instance as created by incus-compose. It
// records ownership only; watching is HealthEnabledKey, a separate decision.
const managedKey = "user.incus-compose.managed"

// storagePoolKey persists the storage pool resolved at up on the Incus project,
// so down finds volumes without repeating --storage-pool.
const storagePoolKey = "user.incus-compose.storage-pool"

// defaultGlobalProject holds the locks, the tools volume and the shared
// sidecars unless --global-project names another.
const defaultGlobalProject = "incus-compose"

// defaultGlobalNetwork is the shared sidecars' own network, so they depend on
// nothing about how the default project is set up.
const defaultGlobalNetwork = "icompose0"
const locksVolume = "locks"
const toolsVolume = "incus-compose-tools"
const toolsMount = "/incus-compose-tools"
const defaultSleepImage = "ghcr.io/lxc/incus-compose/ic-sleep:{version}"

// shellCompletionFlag is what urfave/cli's completion scripts append to a
// request. The library strips it before Before runs, so os.Args is the only
// place it is still visible.
const shellCompletionFlag = "--generate-shell-completion"

type noColorKey struct{}
type progressModeKey struct{}

// descriptionFormat describes what incus-compose creates, as <project>:<name>.
const descriptionFormat = "incus-compose: %s"

// errLogged is an internal sentinel error, return it to silence the error but exit 1.
var errLogged = client.NewError("Logged error")

// errExitCode carries a one-off's own status out to main, which is what `run`
// exists to report.
type errExitCode int

func (e errExitCode) Error() string {
	return "exit status " + strconv.Itoa(int(e))
}

// globalFlags holds the root command's flags, which every command can read.
type globalFlags struct {
	// RemoteFlag is the whole flag, as an explicit empty --remote overrules INCUS_REMOTE.
	RemoteFlag        cli.StringFlag
	Remote            string
	ServerURL         string
	ClientCertFile    string
	ClientKeyFile     string
	ServerFingerprint string
	ANSI              string
	Progress          string
	EnvFiles          []string
	Profiles          []string
	ProjectDirectory  string
	ProjectName       string
	StoragePool       string
	ImageCache        string
	GlobalProject     string
	Files             []string
	OSEnv             bool
	Debug             bool
	Trace             bool
	Workers           int
	AllowRemoteMounts bool
}

// buildLoadOptions converts CLI flags to project.LoadOption slice.
func buildLoadOptions(ctx context.Context, g *globalFlags) []project.LoadOption {
	// The project package stamps nothing unless its caller asks. On a project,
	// HealthEnabledKey is what a hand-run healthd looks for.
	loadOpts := []project.LoadOption{
		project.LoadInstanceMarks(map[string]string{managedKey: "true"}),
		project.LoadProjectMarks(map[string]string{
			managedKey:              "true",
			shared.HealthEnabledKey: "true",
		}),
	}

	if g.ProjectName != "" {
		loadOpts = append(loadOpts, project.LoadName(g.ProjectName))
	}

	files := slices.Clone(g.Files)
	dir := g.ProjectDirectory

	composeFileNames := []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

	if len(files) == 0 {
		for _, name := range composeFileNames {
			var candidate string
			var err error
			if dir != "" {
				candidate, err = filepath.Abs(filepath.Join(dir, name))
			} else {
				candidate, err = filepath.Abs(name)
			}
			if err == nil {
				if _, err := os.Stat(candidate); err == nil {
					files = append(files, candidate)
					break
				}
			}
		}
	}

	for _, f := range files {
		absf, err := filepath.Abs(f)
		if err != nil {
			continue
		}

		ext := filepath.Ext(f)
		incusCFile := filepath.Join(
			filepath.Dir(absf),
			strings.TrimSuffix(
				filepath.Base(absf),
				ext)+".incus"+ext,
		)
		_, err = os.Stat(incusCFile)
		if err == nil {
			files = append(files, incusCFile)
		}
	}

	if len(files) > 0 {
		loadOpts = append(loadOpts, project.LoadFiles(files))
	}

	if dir != "" {
		loadOpts = append(loadOpts, project.LoadWorkingDir(dir))
	}

	if len(g.EnvFiles) > 0 {
		loadOpts = append(loadOpts, project.LoadEnvFiles(g.EnvFiles))
	}

	if len(g.Profiles) > 0 {
		loadOpts = append(loadOpts, project.LoadProfiles(g.Profiles))
	}

	if g.OSEnv {
		loadOpts = append(loadOpts, project.LoadOsEnv())
	}

	remote := resolveRemoteName(g)
	if remote != "" {
		loadOpts = append(loadOpts, project.LoadRemote(remote))
	}

	// Warn about schema-valid attributes incus-compose does not honor.
	// Skip during shell completion: the shell keeps only what completion
	// prints, and a warning would corrupt it.
	if !slices.Contains(os.Args, shellCompletionFlag) {
		loadOpts = append(loadOpts, project.LoadWarningFunc(func(findings []loader.UnsupportedAttribute) {
			logger, _ := ctx.Value(loggerKey{}).(*slog.Logger)
			for _, f := range findings {
				if logger != nil {
					logger.WarnContext(ctx, "not used by incus-compose", "attribute", string(f.Path))
				} else {
					_, _ = fmt.Fprintf(os.Stderr, "Warning: %s: not used by incus-compose\n", f.Path)
				}
			}
		}))
	}

	return loadOpts
}

// completeRoot completes the root command: the value of --project-directory,
// and otherwise whatever urfave/cli completes by default.
func completeRoot(ctx context.Context, cmd *cli.Command) {
	if completeFlagValue(ctx, cmd) {
		return
	}

	cli.DefaultCompleteWithFlags(ctx, cmd)
}

// completeFlagValue completes the value of the flags that have one to
// complete, and reports whether the word being completed is such a value.
// The completion scripts drop the word being completed, so the flag asking
// for its value is the last word of the request.
func completeFlagValue(ctx context.Context, cmd *cli.Command) bool {
	args := os.Args
	if n := len(args); n > 1 && args[n-1] == shellCompletionFlag {
		switch args[n-2] {
		case "-P", "--project-directory":
			printDirectories(cmd)
			return true
		case "-f", "--file":
			printComposeFiles(cmd)
			return true
		case "--remote":
			printRemotes(ctx, cmd)
			return true
		}
	}

	return false
}

// printDirectories writes the directories of the working directory to the
// completion output.
func printDirectories(cmd *cli.Command) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			_, _ = fmt.Fprintln(cmd.Root().Writer, entry.Name()+"/")
		}
	}
}

// printComposeFiles writes the yaml files of the working directory to the
// completion output.
func printComposeFiles(cmd *cli.Command) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		ext := filepath.Ext(entry.Name())
		if ext != ".yaml" && ext != ".yml" {
			continue
		}

		_, _ = fmt.Fprintln(cmd.Root().Writer, entry.Name())
	}
}

// remoteEntry is the part of `incus remote list --format=json` that
// completion reads.
type remoteEntry struct {
	Protocol string
}

// printRemotes writes the names of the incus-protocol remotes of the local
// incus to the completion output.
func printRemotes(ctx context.Context, cmd *cli.Command) {
	out := bytes.Buffer{}

	err := runIncus(ctx, &out, io.Discard, "", nil, "remote", "list", "--format=json")
	if err != nil {
		return
	}

	remotes := map[string]remoteEntry{}

	err = json.Unmarshal(out.Bytes(), &remotes)
	if err != nil {
		return
	}

	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		if remotes[name].Protocol != "incus" {
			continue
		}

		_, _ = fmt.Fprintln(cmd.Root().Writer, name)
	}
}

// completeService prints the project's service names for a command whose
// positional arguments are all services.
func completeService(g *globalFlags) cli.ShellCompleteFunc {
	return func(ctx context.Context, cmd *cli.Command) {
		if completeFlagValue(ctx, cmd) {
			return
		}

		args := cmd.Args().Slice()

		// A trailing word with a dash in front is asking for flags, not services.
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], "-") {
			cli.DefaultCompleteWithFlags(ctx, cmd)
			return
		}

		printServices(cmd, serviceNames(ctx, g), args, "")
	}
}

// completeServiceFirst prints the project's service names for a command
// whose first argument is the service: exec, run, port and port-forward
// follow it with words that are not.
func completeServiceFirst(g *globalFlags) cli.ShellCompleteFunc {
	return func(ctx context.Context, cmd *cli.Command) {
		if completeFlagValue(ctx, cmd) {
			return
		}

		args := cmd.Args().Slice()

		// A trailing word with a dash in front is asking for flags, not services.
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], "-") {
			cli.DefaultCompleteWithFlags(ctx, cmd)
			return
		}

		// The word being completed is the first argument exactly when nothing
		// precedes it.
		if len(args) > 0 {
			return
		}

		printServices(cmd, serviceNames(ctx, g), args, "")
	}
}

// completeServiceAfterFirst prints the project's service names for a
// command whose arguments are services past the first: `backup restore`
// takes a timestamp and then services.
func completeServiceAfterFirst(g *globalFlags) cli.ShellCompleteFunc {
	return func(ctx context.Context, cmd *cli.Command) {
		if completeFlagValue(ctx, cmd) {
			return
		}

		args := cmd.Args().Slice()

		// A trailing word with a dash in front is asking for flags, not services.
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], "-") {
			cli.DefaultCompleteWithFlags(ctx, cmd)
			return
		}

		if len(args) < 1 {
			return
		}

		printServices(cmd, serviceNames(ctx, g), args[1:], "")
	}
}

// completeServicePath prints "service:" for a path argument of cp: either
// of the two may carry the service, never both.
func completeServicePath(g *globalFlags) cli.ShellCompleteFunc {
	return func(ctx context.Context, cmd *cli.Command) {
		if completeFlagValue(ctx, cmd) {
			return
		}

		args := cmd.Args().Slice()

		// A trailing word with a dash in front is asking for flags, not services.
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], "-") {
			cli.DefaultCompleteWithFlags(ctx, cmd)
			return
		}

		if len(args) > 1 {
			return
		}

		names := serviceNames(ctx, g)

		// The second path is local once the first carries the service.
		if len(args) == 1 && splitCopyPath(args[0], names).service != "" {
			return
		}

		printServices(cmd, names, nil, ":")
	}
}

// serviceNames loads the project and returns its service names in start
// order, nothing when the project does not load: the shell then falls
// back to its own default completion.
func serviceNames(ctx context.Context, g *globalFlags) []string {
	p, err := project.New().Load(ctx, buildLoadOptions(ctx, g)...)
	if err != nil {
		return nil
	}

	names, err := p.ServiceOrder(false)
	if err != nil {
		return nil
	}

	return names
}

// printServices writes names to the completion output, minus those in
// skip, each with suffix appended.
func printServices(cmd *cli.Command, names []string, skip []string, suffix string) {
	for _, name := range names {
		if slices.Contains(skip, name) {
			continue
		}

		_, _ = fmt.Fprintln(cmd.Root().Writer, name+suffix)
	}
}

func resolveRemoteName(g *globalFlags) string {
	if g.RemoteFlag.IsSet() {
		return g.Remote
	}

	if g.ServerURL != "" {
		return "manual"
	}

	remote := os.Getenv("INCUS_REMOTE")
	if remote != "" {
		return remote
	}

	config, err := iclient.ReadConfig("")
	if err == nil && config.DefaultRemote != "" {
		return config.DefaultRemote
	}

	return "local"
}

func loadRemoteProject(ctx context.Context, g *globalFlags) (*project.Project, error) {
	files := project.RemoteConfigFiles(resolveRemoteName(g))
	if len(files) == 0 {
		return project.New(), nil
	}

	return project.New().Load(ctx, project.LoadFiles(files), project.LoadName(g.GlobalProject))
}

// initLogger builds a logger scoped to this single command invocation. It
// must not become or mutate any process-wide global (slog.SetDefault, or a
// shared writer) - cmd.Run is called once per real process in production,
// but tests run many invocations concurrently in one process, and a shared
// global there causes one command's log lines to leak into another's output.
//
// The returned LogWriter backs the logger's handler, so a progress renderer
// can call client.SwapLogWriter to redirect log lines above a live display
// without touching any process-wide state.
func initLogger(debug bool, noColor bool, writer io.Writer) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}

	if !noColor && runtime.GOOS == "windows" {
		writer = colorable.NewColorable(os.Stderr)
	}

	logger := slog.New(tint.NewTextHandler(
		writer,
		&tint.Options{
			NoColor:    noColor,
			Level:      level,
			TimeFormat: "15:04",
		},
	))

	return logger
}

type clientKey struct{}
type loggerKey struct{}

func resolveImageVersion(image string) string {
	v := version.Current()
	if v[0] == 'v' {
		v = v[1:]
	}

	return strings.ReplaceAll(image, "{version}", v)
}

func resolveImage(env, defaultImage string) string {
	if env != "" {
		return resolveImageVersion(env)
	}

	return resolveImageVersion(defaultImage)
}

func healthdImage() string {
	return resolveImage(os.Getenv("INCUS_COMPOSE_HEALTHD_IMAGE"), DefaultHealthdImage)
}

func sleepImage() string {
	return resolveImage(os.Getenv("INCUS_COMPOSE_SLEEP_IMAGE"), defaultSleepImage)
}

func dnsImage() string {
	return resolveImage(os.Getenv("INCUS_COMPOSE_DNS_IMAGE"), DefaultDNSImage)
}

func clientFromContext(ctx context.Context) (*client.GlobalClient, error) {
	ca := ctx.Value(clientKey{})
	c, ok := ca.(*client.GlobalClient)
	if !ok {
		return nil, errors.New("failed to retrieve the client from context")
	}

	return c, nil
}

// readOnly is the Before of the commands that only look: nothing they reach may
// change the server.
func readOnly(ctx context.Context, _ *cli.Command) (context.Context, error) {
	c, err := clientFromContext(ctx)
	if err == nil {
		c.SetReadOnly()
	}

	// Shell completion gets here without a client; an action asks for its own.
	return ctx, nil
}

func noColor(ctx context.Context) bool {
	if ctx.Value(noColorKey{}) == nil {
		return false
	}

	ok, v := ctx.Value(noColorKey{}).(bool)
	if !ok {
		return false
	}

	return v
}

func progressMode(ctx context.Context) string {
	v, ok := ctx.Value(progressModeKey{}).(string)
	if !ok || v == "" {
		return "auto"
	}

	return v
}

// selfUpdateWritable reports whether the running executable can be replaced in
// place. Self-update writes a new binary into the executable's directory and
// renames it over the target, so directory writability is what matters -- the
// running file itself cannot be opened O_WRONLY (ETXTBSY on Linux, locked on
// Windows). The check is delegated to a platform-specific dirWritable.
func selfUpdateWritable() bool {
	exe, err := selfupdate.ExecutablePath() // resolves symlinks to the real file
	if err != nil {
		return false
	}
	return dirWritable(filepath.Dir(exe))
}

func dialRemote(path string, remote string) (*iclient.Connection, error) {
	config, err := iclient.ReadConfig(path)
	if err != nil {
		return nil, err
	}

	info, err := config.RemoteInfos(remote)
	if err != nil {
		return nil, err
	}

	conn, err := iclient.NewConnection(info)
	if err != nil {
		return nil, err
	}

	return conn, nil
}

func dialManual(serverURL, clientCert, clientKey, serverFingerprint string) (*iclient.Connection, error) {
	if serverURL == "" {
		return nil, errors.New("server URL cannot be empty")
	}
	if serverFingerprint == "" {
		return nil, errors.New("server fingerprint is required")
	}

	conn, err := iclient.NewConnection(&iclient.ConfigRemoteInfo{
		Name:              "manual",
		Addrs:             []string{serverURL},
		Protocol:          "incus",
		ClientCert:        clientCert,
		ClientKey:         clientKey,
		ServerFingerprint: serverFingerprint,
	})
	if err != nil {
		return nil, err
	}

	return conn, nil
}

func dialManualFiles(serverURL, clientCertFile, clientKeyFile, serverFingerprint string) (*iclient.Connection, error) {
	if clientCertFile == "" || clientKeyFile == "" {
		return nil, errors.New("both client certificate and key files are required")
	}
	if serverFingerprint == "" {
		return nil, errors.New("server fingerprint is required")
	}

	certPEM, err := os.ReadFile(filepath.Clean(clientCertFile))
	if err != nil {
		return nil, fmt.Errorf("reading client certificate: %w", err)
	}

	keyPEM, err := os.ReadFile(filepath.Clean(clientKeyFile))
	if err != nil {
		return nil, fmt.Errorf("reading client key: %w", err)
	}

	return dialManual(serverURL, string(certPEM), string(keyPEM), serverFingerprint)
}

func newRootCommand() *cli.Command {
	g := &globalFlags{}
	g.RemoteFlag = cli.StringFlag{
		Name:        "remote",
		Usage:       "remote to connect to [$INCUS_REMOTE]",
		Destination: &g.Remote,
	}

	commands := []*cli.Command{
		newUpCommand(g),
		newDownCommand(g),
		newBuildCommand(g),
		newStartCommand(g),
		newStopCommand(g, "stop", "Stop running services"),
		newStopCommand(g, "kill", "Force stop running services"),
		newRestartCommand(g),
		newRunCommand(g),
		newPauseCommand(g, client.ActionPause),
		newPauseCommand(g, client.ActionUnpause),
		newBackupCommand(g),
		newListCommand(g),
		newLsCommand(g),
		newPsCommand(g),
		newPullCommand(g),
		newConfigCommand(g),
		newExecCommand(g),
		newCpCommand(g),
		newTopCommand(g),
		newEventsCommand(g),
		newPortCommand(g),
		newPortForwardCommand(g),
		newLogsCommand(g),
		newIncusCommand(g),
		newHealthdCommand(g),
		newDNSCommand(g),
		newVersionCommand(),
	}

	// "self-update" is only available if the executable is writeable and the version is not "latest".
	if version.Current() != "latest" && selfUpdateWritable() {
		commands = append(commands, newSelfUpdateCommand())
	}

	return &cli.Command{
		Usage:                           "Compose for incus",
		EnableShellCompletion:           true,
		ShellComplete:                   completeRoot,
		ConfigureShellCompletionCommand: configureCompletionCommand,
		Flags: []cli.Flag{
			&g.RemoteFlag,
			&cli.StringFlag{
				Name:        "server-url",
				Usage:       "Incus server HTTPS URL",
				Destination: &g.ServerURL,
				Sources:     cli.EnvVars("INCUS_SERVER_URL"),
			},
			&cli.StringFlag{
				Name:        "client-cert-file",
				Usage:       "Path to client certificate file",
				Destination: &g.ClientCertFile,
				Sources:     cli.EnvVars("INCUS_CLIENT_CERT_FILE"),
			},
			&cli.StringFlag{
				Name:        "client-key-file",
				Usage:       "Path to client key file",
				Destination: &g.ClientKeyFile,
				Sources:     cli.EnvVars("INCUS_CLIENT_KEY_FILE"),
			},
			&cli.StringFlag{
				Name:        "server-fingerprint",
				Usage:       "Server certificate SHA-256 fingerprint",
				Destination: &g.ServerFingerprint,
				Sources:     cli.EnvVars("INCUS_SERVER_FINGERPRINT"),
			},
			&cli.StringFlag{
				Name:        "ansi",
				Usage:       `Control when to print ANSI control character ("never", "always", "auto")`,
				Value:       "auto",
				Destination: &g.ANSI,
				Sources:     cli.EnvVars("INCUS_COMPOSE_ANSI"),
			},
			&cli.StringFlag{
				Name:        "progress",
				Usage:       `Set type of progress output ("auto", "tty", "plain", "json", "quiet")`,
				Value:       "auto",
				Destination: &g.Progress,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PROGRESS"),
				Validator: func(v string) error {
					switch strings.ToLower(v) {
					case "", "auto", "tty", "plain", "json", "quiet":
						return nil
					default:
						return errors.New(`must be "auto", "tty", "plain", "json", or "quiet"`)
					}
				},
			},
			&cli.StringSliceFlag{
				Name:        "env-file",
				Usage:       `Specify alternative environment files`,
				Destination: &g.EnvFiles,
				Sources:     cli.EnvVars("INCUS_COMPOSE_ENV_FILE"),
			},
			&cli.StringSliceFlag{
				Name:        "profile",
				Usage:       `Specify profiles to enable`,
				Destination: &g.Profiles,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PROFILES"),
			},
			&cli.StringFlag{
				Name:        "project-directory",
				Aliases:     []string{"P"},
				Usage:       `Specify an alternate working directory (default: the path of the, first specified, Compose file)`,
				Destination: &g.ProjectDirectory,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PROJECT_DIRECTORY"),
			},
			&cli.StringFlag{
				Name:        "project-name",
				Aliases:     []string{"p"},
				Usage:       `Project name`,
				Destination: &g.ProjectName,
				Sources:     cli.EnvVars("INCUS_COMPOSE_PROJECT_NAME"),
			},
			&cli.StringFlag{
				Name:        "storage-pool",
				Usage:       `Default storage pool to use, '` + shared.StoragePoolDetect + `' will auto detect the name`,
				Value:       shared.StoragePoolDetect,
				Destination: &g.StoragePool,
				Sources:     cli.EnvVars("INCUS_COMPOSE_STORAGE_POOL"),
			},
			&cli.StringFlag{
				Name:        "image-cache",
				Usage:       `Image cache project to use, set empty to disable`,
				Value:       client.DefaultCacheProject,
				Destination: &g.ImageCache,
				Sources:     cli.EnvVars("INCUS_COMPOSE_IMAGE_CACHE"),
			},
			&cli.StringFlag{
				Name:        "global-project",
				Usage:       `Project holding the locks, the tools volume and the shared sidecars; one per tenant keeps them apart`,
				Value:       defaultGlobalProject,
				Destination: &g.GlobalProject,
				Sources:     cli.EnvVars("INCUS_COMPOSE_GLOBAL_PROJECT"),
			},
			&cli.StringSliceFlag{
				Name:        "file",
				Aliases:     []string{"f"},
				Usage:       `Compose configuration files`,
				Destination: &g.Files,
				Sources:     cli.EnvVars("INCUS_COMPOSE_FILE"),
			},
			&cli.BoolFlag{
				Name:        "os-env",
				Destination: &g.OSEnv,
				Sources:     cli.EnvVars("INCUS_COMPOSE_OS_ENV"),
				Aliases:     []string{"E"},
				Usage:       `Include OS environment variables for interpolation`,
			},
			&cli.BoolFlag{
				Name:        "debug",
				Usage:       `Enable debug logging`,
				Destination: &g.Debug,
				Sources:     cli.EnvVars("INCUS_COMPOSE_DEBUG"),
			},
			&cli.BoolFlag{
				Name:        "trace",
				Usage:       `Enable per-event logging, which implies --debug`,
				Destination: &g.Trace,
				Sources:     cli.EnvVars("INCUS_COMPOSE_TRACE"),
			},
			&cli.IntFlag{
				Name:        "workers",
				Usage:       `Number of concurrent workers`,
				Sources:     cli.EnvVars("INCUS_COMPOSE_WORKERS"),
				Value:       4,
				Destination: &g.Workers,
			},
			&cli.BoolFlag{
				Name:        "allow-remote-mounts",
				Usage:       `Allow pass-through bind mounts on a remote Incus server`,
				Destination: &g.AllowRemoteMounts,
				Sources:     cli.EnvVars("INCUS_COMPOSE_ALLOW_REMOTE_MOUNTS"),
			},
		},
		Commands: commands,
		Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			// A completion request runs Before as well, and the shell keeps
			// only what the completion prints, so dialing Incus there buys
			// nothing and fails outright without a server.
			if slices.Contains(os.Args, shellCompletionFlag) {
				return ctx, nil
			}

			noColor := false

			// NO_COLOR takes precedence (https://no-color.org/)
			if _, ok := os.LookupEnv("NO_COLOR"); ok {
				noColor = true
			} else {
				switch strings.ToLower(g.ANSI) {
				case "always":
					noColor = false
				case "auto":
					// Non-windows and no terminal.
					if runtime.GOOS == "windows" || isatty.IsTerminal(os.Stderr.Fd()) {
						noColor = false
					} else {
						noColor = true
					}
				case "never":
					noColor = true
				default:
					noColor = false
				}
			}

			logWriter := client.NewSwapWriter(cmd.ErrWriter)
			// --trace has no level of its own here yet; it turns on debug and
			// reaches ic-healthd, which does have one.
			logger := initLogger(g.Debug || g.Trace, noColor, logWriter)

			logger.Debug("incus-compose", "version", version.Current())
			shared.LogRuntime(logger)

			ctx = context.WithValue(ctx, loggerKey{}, logger)

			// Commands that don't need an Incus client connection. Before is
			// called with the root command, so the one being run is the first
			// of the parsed arguments.
			noClientCommands := []string{"config", "version", "incus", "completion"}

			if slices.Contains(noClientCommands, cmd.Args().First()) {
				return ctx, nil
			}

			// Connect to Incus server.
			var conn *iclient.Connection
			var err error

			if g.RemoteFlag.IsSet() {
				conn, err = dialRemote("", g.Remote)
				if err != nil {
					return ctx, err
				}
			} else if g.ServerURL != "" {
				conn, err = dialManualFiles(
					g.ServerURL,
					g.ClientCertFile,
					g.ClientKeyFile,
					g.ServerFingerprint,
				)
				if err != nil {
					return ctx, err
				}
			} else {
				conn, err = dialRemote("", os.Getenv("INCUS_REMOTE"))
				if err != nil {
					return ctx, err
				}
			}

			// cacheProject := g.ImageCache
			// if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			// 	cacheProject = ""
			// }

			opts := []client.ClientOption{
				client.ClientGlobalProject(g.GlobalProject),
				client.ClientGlobalNetwork(defaultGlobalNetwork),
				client.ClientLocksVolume(locksVolume),
				client.ClientToolsVolume(toolsVolume),
				client.ClientToolsMount(toolsMount),
				client.ClientSleepImage(sleepImage()),
				client.ClientDescriptionFormat(descriptionFormat),
				client.ClientLogger(logger),
				client.ClientStdout(cmd.Writer),
				client.ClientStderrWriter(logWriter),
				client.ClientProvideConnection(conn),
				client.ClientCacheProject(g.ImageCache),
				client.ClientDefaultStoragePool(g.StoragePool),
				client.ClientAllowRemoteMounts(g.AllowRemoteMounts),
			}

			c := client.New(ctx, opts...)
			ctx = context.WithValue(ctx, clientKey{}, c)
			ctx = context.WithValue(ctx, noColorKey{}, noColor)
			ctx = context.WithValue(ctx, progressModeKey{}, strings.ToLower(g.Progress))
			return ctx, nil
		},
		After: func(ctx context.Context, cmd *cli.Command) error {
			return nil
		},
	}
}

func main() {
	if err := newRootCommand().Run(context.Background(), os.Args); err != nil {
		var code errExitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}

		if errors.Is(err, errLogged) {
			os.Exit(1)
		}

		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
