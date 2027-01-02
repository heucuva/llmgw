package diagnostics

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
)

type AccessChange struct {
	Admin bool
	Users map[string][]string
	Limit *gateway.ListenerLimit
}

func (change AccessChange) Repair(path, revision string, limit int64, authorize func(gateway.Config) error) (Plan, error) {
	return repair(path, revision, limit, authorize, &change)
}

func AdminKeyPath(profile string) string {
	return filepath.Join(profile+".admin", "admin.key")
}

func (change AccessChange) prepare(path string, cfg *gateway.Config) ([]string, error) {
	if limit := change.Limit; limit != nil {
		if change.Admin || change.Users != nil || limit.Requests <= 0 || limit.Window <= 0 {
			return nil, errors.New("expected a positive inference limit and window only")
		}

		users := cfg.ListenerAccess.MissingInferenceLimits()
		if len(users) == 0 {
			return nil, errors.New("no inference users need limits")
		}

		access := *cfg.ListenerAccess
		access.Limits = maps.Clone(access.Limits)
		if access.Limits == nil {
			access.Limits = make(map[string]gateway.ListenerLimit)
		}

		for _, username := range users {
			access.Limits[username] = *limit
		}

		cfg.ListenerAccess = &access
		return []string{fmt.Sprintf("Set a separate limit of %d requests per %s for each of:\n%s\nExisting limits and profiles are unchanged.",
			limit.Requests,
			time.Duration(limit.Window),
			strings.Join(users, ", "))}, nil
	}

	if change.Admin {
		if change.Users != nil || cfg.Admin != nil && cfg.Admin.WithDefaults().Mode != adminauth.Ephemeral {
			return nil, errors.New("cannot replace an existing administrator")
		}

		dir := path + ".admin"
		if recovery.Path(dir, true) != "missing" {
			return nil, errors.New("admin directory already exists or is unavailable; existing credentials were not replaced")
		}

		var admin adminauth.Config
		if cfg.Admin != nil {
			admin = *cfg.Admin
		}

		admin.Mode = adminauth.Vault
		admin.Vault = &apikey.Config{Vault: filepath.Join(dir, "admin.vault"), UnlockFile: filepath.Join(dir, "admin.unlock")}
		if cfg.ExplicitDefaults {
			admin = admin.WithDefaults()
		}

		for _, target := range []string{dir, admin.Vault.Vault, admin.Vault.Vault + ".lock", admin.Vault.UnlockFile, AdminKeyPath(path)} {
			if cfg.CheckArchivePath(target) != nil {
				return nil, errors.New("administrator files conflict with an existing credential path")
			}
		}

		cfg.Admin = &admin
		return []string{"Enable persistent administration.\nVault: " + admin.Vault.Vault + "\nUnlock file: " + admin.Vault.UnlockFile +
			"\nPrivate admin key: " + AdminKeyPath(path)}, nil
	}

	if cfg.APIKeys == nil || len(change.Users) == 0 {
		return nil, errors.New("listener grants require authentication and at least one username")
	}

	access := gateway.ListenerAccess{Users: make(map[string][]string)}
	header := "Allow ONLY these case-sensitive usernames and permissions:"
	if cfg.ListenerAccess != nil {
		access = *cfg.ListenerAccess
		access.Users = maps.Clone(access.Users)
		if access.Users == nil {
			access.Users = make(map[string][]string)
		}

		header = "Change only the users below. Other users, profiles and limits are unchanged."
	}

	var changes []string
	for _, name := range slices.Sorted(maps.Keys(change.Users)) {
		before, exists := access.Users[name]
		grants := change.Users[name]
		if !apikey.ValidName(name) || len(grants) == 0 && !exists {
			return nil, errors.New("new users need a valid listener username and at least one grant")
		}

		if slices.Equal(before, grants) {
			continue
		}

		access.Users[name] = slices.Clone(grants)
		effective, live, err := access.EffectiveGrants(name)
		if err != nil {
			return nil, err
		}

		line := name + "=" + strings.Join(grants, ",")
		if len(grants) == 0 {
			line += "(no permissions)"
		}

		if exists {
			line += "\nPrevious: " + strings.Join(before, ",")
		}

		if live {
			line += "\nSUPERUSER: all current and future listener permissions. Profiles, ownership checks and separate admin authentication still apply."
		}

		if profile := access.UserProfiles[name]; profile != "" {
			line += "\nRestricted by profile: " + profile
		}

		if !slices.Equal(effective, grants) {
			line += "\nEffective permissions: " + strings.Join(effective, ", ")
			if len(effective) == 0 {
				line += "none"
			}
		}

		changes = append(changes, line)
	}

	if len(changes) == 0 {
		return nil, errors.New("no changes to listener permissions")
	}

	cfg.ListenerAccess = &access
	return append([]string{header}, changes...), nil
}

// The directory was created exclusively for this enrollment. Never recurse
// or remove other files if another writer has used it since.
func removeNewAdmin(dir string) error {
	if recovery.Path(dir, true) != "present" {
		return errors.New("could not verify the new administrator directory for cleanup")
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}

	for _, name := range []string{"admin.key", "admin.unlock", "admin.vault", "admin.vault.lock"} {
		if removeErr := root.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}

	return errors.Join(err, root.Close(), os.Remove(dir))
}

func createAdmin(profile string, admin adminauth.Config) error {
	if err := admin.Vault.Init(nil); err != nil {
		return errors.New("could not initialize the new administrator vault")
	}

	primary, err := adminauth.Open(admin, nil)
	if err != nil {
		return errors.New("could not open the new administrator vault")
	}

	key, err := primary.Issue(false)
	if err != nil {
		return errors.New("could not issue a new administrator key")
	}

	defer clear(key)
	path := AdminKeyPath(profile)
	if err := apikey.WriteRecoveryFile(path, key); err != nil {
		return errors.New("could not write a private administrator key")
	}

	return verifyAdmin(path, admin)
}

func verifyAdmin(path string, admin adminauth.Config) error {
	const maxKeyBytes = 4096
	saved, err := gateway.ReadLocalFile(path, maxKeyBytes)
	defer clear(saved)
	reopened, openErr := adminauth.Open(admin, nil)
	if err != nil || openErr != nil || !reopened.Authenticate(string(saved)) {
		return errors.New("new administrator credentials failed verification; profile unchanged")
	}

	return nil
}
