package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"github.com/mojatter/s2"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

// Type is the s2.Type this backend registers.
const Type s2.Type = "gdrive"

func init() {
	s2.RegisterNewStorageFunc(Type, NewStorage)
}

// Config holds the gdrive settings decoded from s2.Config.Extra.
type Config struct {
	// CredentialsFile is a service account key or authorized_user JSON file; empty uses Application Default Credentials.
	CredentialsFile string `json:"credentials_file,omitempty"`
	// Subject is the user a service account impersonates through domain-wide delegation; empty impersonates nobody.
	Subject string `json:"subject,omitempty"`
	// PermanentDelete makes Delete and DeleteRecursive call files.delete instead of moving to the trash.
	PermanentDelete bool `json:"permanent_delete,omitempty"`
}

// credentialTypes are the credential files NewStorage loads.
var credentialTypes = map[credentials.CredType]bool{
	credentials.ServiceAccount:             true,
	credentials.AuthorizedUser:             true,
	credentials.ImpersonatedServiceAccount: true,
	credentials.ExternalAccount:            true,
}

// NewStorage creates a Google Drive storage.
// cfg.Root is "<folderID>" or "<folderID>/<prefix>", and cfg.Extra holds a Config.
func NewStorage(ctx context.Context, cfg s2.Config) (s2.Storage, error) {
	if cfg.Root == "" {
		return nil, s2.ErrRequiredConfigRoot
	}
	c, err := decodeConfig(cfg.Extra)
	if err != nil {
		return nil, err
	}
	creds, err := loadCredentials(c)
	if err != nil {
		return nil, err
	}
	svc, err := drive.NewService(ctx, option.WithAuthCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("gdrive: failed to create client: %w", err)
	}
	client := &sdkClient{svc: svc, retry: defaultRetrier()}
	rootID, prefix := s2.ParseRoot(cfg.Root)
	root, err := client.get(ctx, rootID)
	if err != nil {
		return nil, fmt.Errorf("gdrive: root folder %q: %w", rootID, err)
	}
	if root.MimeType != folderMimeType || root.Trashed {
		return nil, fmt.Errorf("gdrive: root %q is not a folder", rootID)
	}
	// A shared drive is only searched when the listing names it.
	client.driveID = root.DriveId
	return newStorage(client, root.Id, prefix, c.PermanentDelete), nil
}

// decodeConfig decodes extra, refusing keys Config does not have so that a misspelt one is not silently ignored.
func decodeConfig(extra json.RawMessage) (Config, error) {
	var c Config
	if len(extra) == 0 {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(extra))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("gdrive: invalid extra: %w", err)
	}
	return c, nil
}

// ErrNoCredentials is returned when credentials_file is empty and neither DefaultCredentialsFile nor Application Default Credentials exist.
var ErrNoCredentials = errors.New("gdrive: no credentials found")

// ConfigDir is where s2-gdrive keeps its own files: $XDG_CONFIG_HOME/s2-gdrive, else ~/.config/s2-gdrive.
func ConfigDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "s2-gdrive"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("gdrive: config dir: %w", err)
	}
	return filepath.Join(home, ".config", "s2-gdrive"), nil
}

// DefaultCredentialsFile is the file used when credentials_file is empty, which `s2-gdrive auth` writes.
func DefaultCredentialsFile() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// loadCredentials reads c.CredentialsFile, else DefaultCredentialsFile when it exists, else detects Application Default Credentials.
// A file must be one of the types in credentialTypes.
func loadCredentials(c Config) (*auth.Credentials, error) {
	opts := &credentials.DetectOptions{Scopes: []string{drive.DriveScope}, Subject: c.Subject}
	if c.CredentialsFile == "" {
		if def, err := DefaultCredentialsFile(); err == nil {
			if _, err := os.Stat(def); err == nil {
				c.CredentialsFile = def
			}
		}
	}
	if c.CredentialsFile == "" {
		creds, err := credentials.DetectDefault(opts)
		if err != nil {
			return nil, fmt.Errorf("%w (run `s2-gdrive auth` to create them, or set credentials_file): %w", ErrNoCredentials, err)
		}
		return creds, nil
	}
	b, err := os.ReadFile(c.CredentialsFile)
	if err != nil {
		return nil, fmt.Errorf("gdrive: read credentials: %w", err)
	}
	var head struct {
		Type credentials.CredType `json:"type"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return nil, fmt.Errorf("gdrive: parse credentials %s: %w", c.CredentialsFile, err)
	}
	if !credentialTypes[head.Type] {
		return nil, fmt.Errorf("gdrive: credentials %s: unsupported type %q", c.CredentialsFile, head.Type)
	}
	if c.Subject != "" && head.Type != credentials.ServiceAccount {
		return nil, fmt.Errorf("gdrive: subject needs a service_account credential, not %q", head.Type)
	}
	creds, err := credentials.NewCredentialsFromJSON(head.Type, b, opts)
	if err != nil {
		return nil, fmt.Errorf("gdrive: load credentials %s: %w", c.CredentialsFile, err)
	}
	return creds, nil
}
