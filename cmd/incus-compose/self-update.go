package main

import (
	"context"
	"errors"
	"runtime"

	"github.com/creativeprojects/go-selfupdate"
	"github.com/urfave/cli/v3"

	"github.com/lxc/incus-compose/cmd/incus-compose/version"
)

func newSelfUpdateCommand() *cli.Command {
	var draft bool
	var preRelease bool

	return &cli.Command{
		Name:     "self-update",
		Usage:    `Self update incus-compose`,
		Category: "extensions",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:        "draft",
				Usage:       `Also consider draft releases when checking for updates`,
				Destination: &draft,
				Sources:     cli.EnvVars("INCUS_COMPOSE_SELF_UPDATE_DRAFT"),
			},
			&cli.BoolFlag{
				Name:        "pre-release",
				Usage:       `Also consider pre-releases when checking for updates`,
				Destination: &preRelease,
				Sources:     cli.EnvVars("INCUS_COMPOSE_SELF_UPDATE_PRE_RELEASE"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			gc, err := clientFromContext(ctx)
			if err != nil {
				return err
			}

			// No Filters: they replace the OS/arch suffix match rather than
			// narrowing it, so the first matching asset wins whatever it targets.
			updater, err := selfupdate.NewUpdater(selfupdate.Config{
				Draft:      draft,
				Prerelease: preRelease,
				Validator:  &selfupdate.ChecksumValidator{UniqueFilename: "checksums.txt"},
			})
			if err != nil {
				gc.LogError("Creating updater", "error", err)
				return errLogged.Wrap(err)
			}

			latest, found, err := updater.DetectLatest(context.Background(), selfupdate.ParseSlug("lxc/incus-compose"))
			if err != nil {
				// The release is unknown at this point: the library fails
				// inside release selection, so the message can only name
				// the repository and the platform.
				if errors.Is(err, selfupdate.ErrValidationAssetNotFound) {
					gc.LogError("Refusing to update: the release carries no checksums.txt",
						"repository", "lxc/incus-compose",
						"GOOS", runtime.GOOS,
						"GOARCH", runtime.GOARCH)
					return errLogged.Wrap(errors.New("no checksums.txt in the release, see https://github.com/lxc/incus-compose/releases"))
				}

				gc.LogError("While detecting a version", "error", err)
				return errLogged.Wrap(err)
			}

			if !found {
				gc.LogError("Latest version could not be found from the github repository", "GOOS", runtime.GOOS, "GOARCH", runtime.GOARCH)
				return errLogged.Wrap(errors.New("version not found"))
			}

			if latest.LessOrEqual(version.Current()) {
				gc.LogInfo("You have already the newest version", "version", version.Current())
				return nil
			}

			exe, err := selfupdate.ExecutablePath()
			if err != nil {
				gc.LogError("Could not locate executable path", "error", err)
				return errLogged.Wrap(errors.New("could not locate executable path"))
			}
			// The package-level UpdateTo does no validation, so the updater
			// method is the one that verifies before replacing the binary.
			err = updater.UpdateTo(context.Background(), latest, exe)
			if err != nil {
				// The library validated before touching the binary, so it is
				// intact rather than half-replaced.
				if errors.Is(err, selfupdate.ErrHashNotFound) ||
					errors.Is(err, selfupdate.ErrIncorrectChecksumFile) ||
					errors.Is(err, selfupdate.ErrChecksumValidationFailed) {
					gc.LogError("The download did not verify against the release's checksums.txt, the binary was not replaced",
						"version", latest.Version(),
						"asset", latest.AssetName)
					return errLogged.Wrap(errors.New("checksum verification failed, the binary was not replaced"))
				}

				gc.LogError("While updating the binary", "error", err)
				return errLogged.Wrap(err)
			}

			gc.LogInfo("Successfully updated to version", "version", latest.Version())
			return nil
		},
	}
}
