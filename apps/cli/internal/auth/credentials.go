package auth

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Credentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	UserEmail    string    `json:"user_email,omitempty"`
	IssuerURL    string    `json:"issuer_url,omitempty"`
	// ClientID is the OAuth client ID the tokens were issued to. It is stored
	// so refresh, status, doctor and logout keep using the same client on a
	// self-hosted Zitadel (whose memory-cli client ID differs from the hosted
	// one) even when MEMORY_OAUTH_CLIENT_ID is not exported.
	ClientID string `json:"client_id,omitempty"`
}

// OAuthClientID resolves the client ID for token operations against this
// credential set: the stored login client first, then the environment/hosted
// defaults.
func (c *Credentials) OAuthClientID() string {
	if c == nil {
		return OAuthClientID()
	}
	return ResolveOAuthClientID(c.ClientID)
}

func (c *Credentials) IsExpired() bool {
	if c.ExpiresAt.IsZero() {
		return true
	}

	bufferTime := 5 * time.Minute
	return time.Now().Add(bufferTime).After(c.ExpiresAt)
}

func Load(path string) (*Credentials, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	perms := info.Mode().Perm()
	if perms&0077 != 0 {
		fmt.Fprintf(os.Stderr, "Warning: credentials file %s has insecure permissions %o (should be 0600)\n", path, perms)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	creds := &Credentials{}
	if err := json.Unmarshal(data, creds); err != nil {
		return nil, err
	}

	return creds, nil
}

func Save(creds *Credentials, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create credentials directory: %w", err)
	}

	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0600)
}
