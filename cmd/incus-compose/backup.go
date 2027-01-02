package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/project"
)

// backupManifest represents a single backup run.
type backupManifest struct {
	Timestamp string                `json:"timestamp"`
	Name      string                `json:"name"`
	Volumes   []client.BackupVolume `json:"volumes"`

	// Size is read back from the volumes at list time, never written.
	Size int64 `json:"size,omitempty"`
}

const (
	backupManifestVolume = client.BackupVolumePrefix + "manifest"

	// backupProjectSuffix names the Incus project a compose project backs up into.
	backupProjectSuffix = "-backup"
)

func newBackupCommand(g *globalFlags) *cli.Command {
	return &cli.Command{
		Name:     "backup",
		Usage:    "Snapshot project data volumes into a backup project",
		Category: "extensions",
		Commands: []*cli.Command{
			newBackupCreateCommand(g),
			newBackupListCommand(g),
			newBackupVerifyCommand(g),
			newBackupRestoreCommand(g),
			newBackupDeleteCommand(g),
		},
	}
}

// backupPoolFlag is the pool override every backup subcommand takes.
func backupPoolFlag(pool *string) cli.Flag {
	return &cli.StringFlag{
		Name:        "pool",
		Usage:       "Storage pool for backup volumes (overrides x-incus-compose.backup.pool)",
		Sources:     cli.EnvVars("INCUS_COMPOSE_BACKUP_POOL"),
		Destination: pool,
	}
}

// resolveBackupConfig fills the compose file's backup config from the flags and
// the project's defaults. Timestamp and Name are the caller's to set.
func resolveBackupConfig(pool string, p *project.Project, c *client.Client) client.BackupConfig {
	cfg := p.ClientConfig.Backup

	if pool != "" {
		cfg.Pool = pool
	}

	if cfg.Pool == "" {
		cfg.Pool = c.Config().DefaultStoragePool
	}

	if cfg.MetaVolume == "" {
		cfg.MetaVolume = backupManifestVolume
	}

	return cfg
}

// backupClient opens the project a compose project's backups live in. It
// does not create it: only backup create may, and the rest have nothing to say
// about a project that has never been backed up.
func backupClient(c *client.Client) (*client.Client, error) {
	bc, err := c.Global().EnsureProject(c.Project() + backupProjectSuffix)
	if err != nil {
		return nil, err
	}

	err = bc.Open()
	if err != nil {
		return nil, err
	}

	return bc, nil
}

// readBackupManifests returns every recorded run, newest first. A project or
// manifest volume that is not there yet reads as no runs.
func readBackupManifests(ctx context.Context, bc *client.Client, cfg client.BackupConfig) ([]backupManifest, error) {
	rBMVol, err := bc.Resource(client.KindStorageVolume, cfg.MetaVolume, &client.StorageVolumeConfig{Pool: cfg.Pool})
	if err != nil {
		return nil, err
	}

	err = client.RunAction(ctx, rBMVol, client.ActionEnsure)
	if errors.Is(err, client.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	bMVol, ok := rBMVol.(*client.StorageVolume)
	if !ok {
		return nil, client.ErrUnknownResource.WithText("while converting a backup resource to a StorageVolume")
	}

	sc, err := bMVol.SFTP(ctx)
	if err != nil {
		return nil, err
	}
	defer bc.WarnError(sc.Close, "Failed to close an SFTP connection")

	entries, err := sc.ReadDir("/")
	if err != nil {
		return nil, err
	}

	manifests := []backupManifest{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		f, err := sc.Open(entry.Name())
		if err != nil {
			return nil, err
		}

		m := backupManifest{}
		err = json.NewDecoder(f).Decode(&m)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("decoding the backup manifest %s: %w", entry.Name(), err)
		}

		manifests = append(manifests, m)
	}

	sortBackupList(manifests)

	return manifests, nil
}

// pickBackupManifest returns the run the timestamp names, or the newest one
// when it is empty.
func pickBackupManifest(manifests []backupManifest, timestamp string) (backupManifest, error) {
	if len(manifests) == 0 {
		return backupManifest{}, errors.New("no backups found")
	}

	if timestamp == "" {
		return manifests[0], nil
	}

	for _, m := range manifests {
		if m.Timestamp == timestamp {
			return m, nil
		}
	}

	return backupManifest{}, fmt.Errorf("no backup at %s", timestamp)
}

// pickBackupManifestByName returns the single run carrying name.
func pickBackupManifestByName(manifests []backupManifest, name string) (backupManifest, error) {
	if name == "" {
		return backupManifest{}, errBackupNameRequired
	}

	if len(manifests) == 0 {
		return backupManifest{}, fmt.Errorf("no backups found: %w", client.ErrBackupNotFound)
	}

	var matched []backupManifest
	for _, m := range manifests {
		if m.Name == name {
			matched = append(matched, m)
		}
	}

	if len(matched) == 0 {
		return backupManifest{}, fmt.Errorf("no backup named %q: %w", name, client.ErrBackupNotFound)
	}
	if len(matched) > 1 {
		return backupManifest{}, fmt.Errorf("%q: %w", name, errBackupNameAmbiguous)
	}

	return matched[0], nil
}

func newBackupCreateCommand(g *globalFlags) *cli.Command {
	var backupName string
	var live bool
	var services []string
	var pool string

	return &cli.Command{
		Name:      "create",
		Usage:     "Create a backup of project volumes",
		ArgsUsage: "[SERVICE...]",
		Arguments: []cli.Argument{
			&cli.StringArgs{Name: "service", Max: -1, Destination: &services},
		},
		ShellComplete: completeService(g),
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "name",
				Usage:       "Name for this backup",
				Destination: &backupName,
			},
			&cli.BoolFlag{
				Name:        "live",
				Usage:       "Snapshot volumes while services are running (crash-consistent)",
				Destination: &live,
			},
			backupPoolFlag(&pool),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			p, c, err := loadProject(ctx, g, client.EnsureProjectWithCreate())
			if err != nil {
				return err
			}

			err = c.Open()
			if err != nil {
				c.LogError("Opening the project client", "error", err)
				return errLogged.Wrap(err)
			}
			defer func() { _ = c.Done() }()

			backupConfig := resolveBackupConfig(pool, p, c)
			if backupName != "" {
				backupConfig.Name = backupName
			}
			backupConfig.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)

			bc, err := c.Global().EnsureProject(
				c.Project()+backupProjectSuffix,
				client.EnsureProjectWithCreate(),
				client.EnsureProjectWithConfig(map[string]string{"restricted": "false"}),
			)
			if err != nil {
				c.LogError("Ensuring the backup project", "project", c.Project()+backupProjectSuffix, "error", err)
				return errLogged.Wrap(err)
			}
			err = bc.Open()
			if err != nil {
				c.LogError("Opening the backup client", "error", err)
				return errLogged.Wrap(err)
			}
			defer func() { _ = bc.Done() }()

			bMVol, err := client.BackupManifestVolume(ctx, bc, backupConfig)
			if err != nil {
				c.LogError("Opening the backup manifest volume", "error", err)
				return errLogged.Wrap(err)
			}

			sc, err := bMVol.SFTP(ctx)
			if err != nil {
				c.LogError("Opening an SFTP client", "error", err)
				return errLogged.Wrap(err)
			}

			lock, err := client.BackupLock(ctx, bc, sc, backupConfig, 1*time.Minute, "metadata.lock")
			if err != nil {
				c.LogError("Failed to lock metadata", "error", err)
				c.WarnError(sc.Close, "Failed to close the metadata lock sFTP connection")
				return errLogged.Wrap(err)
			}
			defer func() {
				c.WarnError(lock.Unlock, "Failed to release the metadata lock")
				c.WarnError(sc.Close, "Failed to close the metadata lock sFTP connection")
			}()

			if backupConfig.Name != "" {
				manifests, err := readBackupManifests(ctx, bc, backupConfig)
				if err != nil {
					c.LogError("Reading the backup manifests", "error", err)
					return errLogged.Wrap(err)
				}

				for _, m := range manifests {
					if m.Name == backupConfig.Name {
						err = fmt.Errorf("backup named %q already exists", backupConfig.Name)
						c.LogError("Validating backup name", "name", backupConfig.Name, "error", err)
						return errLogged.Wrap(err)
					}
				}
			}

			resources, err := p.Resources(ctx, c)
			if err != nil {
				c.LogError("Getting project resources", "error", err)
				return errLogged.Wrap(err)
			}

			myResources := filterResources(p, resources, filterResourcesArgs{
				OnlyServices: services,
				IncludeKinds: []client.Kind{client.KindStorageVolume},
			})

			if len(myResources) == 0 {
				c.LogWarn("No volumes to backup found")
				return nil
			}

			var progress *progressRenderer
			if !g.Debug {
				progress = newProgressRenderer(cmd.Root().ErrWriter, progressMode(ctx), noColor(ctx), "backup")
				progress.StartGlobal(ctx, c.Global())
				defer progress.StopGlobal(c.Global())
			}

			startClient := c.Clone()

			if !live {
				// Deferred so a backup that fails does not leave the services stopped.
				defer func() {
					err := start(ctx, p, startClient, startArgs{
						Services: services,
						Timeout:  2 * time.Minute,
						Workers:  g.Workers,
						Debug:    g.Debug,
						Writer:   cmd.Root().ErrWriter,
						Progress: progress,
					})
					if err != nil {
						c.LogWarn("Restarting services after backup", "error", err)
					}
				}()

				err = stop(ctx, p, c.Clone(), stopArgs{
					Services: services,
					NoDeps:   true,
					Timeout:  2 * time.Minute,
					Workers:  g.Workers,
					Debug:    g.Debug,
					Writer:   cmd.Root().ErrWriter,
					Reverse:  true,
					Progress: progress,
				})
				if err != nil {
					c.LogError("Stopping services for backup", "error", err)
					return err
				}
			}

			if progress != nil {
				progress.Attach(c)
			}

			order, err := p.ServiceOrder(false)
			if err != nil {
				c.LogError("Getting the service dependency order", "error", err)
				return errLogged.Wrap(err)
			}

			stack := client.NewStack(c, client.StackWorkers(g.Workers))
			stack.AddOrdered(order, myResources)

			c.LogDebug("Ensure", "resources", stack.All())

			before := c.Resources()

			err = stack.ForAction(client.ActionEnsure).Run(ctx, client.ActionEnsure)
			if err != nil {
				c.LogError("Ensuring resources", "error", err)
				return errLogged.Wrap(err)
			}

			// Volumes an instance carries are named by the instance, not the compose file.
			stack.Add(discoveredResources(before, c.Resources(), nil)...)

			ensuredFilter := func(r client.Resource) bool { return r.IsEnsured() }

			err = stack.ForActionF(client.ActionBackup, ensuredFilter).Run(ctx, client.ActionBackup, client.OptionBackup(bc, backupConfig))
			if err != nil {
				c.LogError("Backing up resources", "error", err)
				return errLogged.Wrap(err)
			}

			m := backupManifest{
				Name:      backupConfig.Name,
				Timestamp: backupConfig.Timestamp,
				Volumes:   []client.BackupVolume{},
			}
			for _, res := range myResources {
				for _, r := range res {
					if r.Kind() != client.KindStorageVolume {
						continue
					}

					v, ok := r.(*client.StorageVolume)
					if !ok {
						continue
					}

					m.Volumes = append(m.Volumes, v.BackupEntry(backupConfig, bc.IncusProject()))
				}
			}

			data, err := json.MarshalIndent(&m, "", "  ")
			if err != nil {
				c.LogError("Failed to marshal the backup manifest", "error", err)
				return errLogged.Wrap(err)
			}

			err = client.BackupWriteManifest(ctx, bc, backupConfig, data)
			if err != nil {
				c.LogError("Failed to write the backup manifest", "error", err)
				return errLogged.Wrap(err)
			}

			return nil
		},
	}
}
