// Package github implements the documented GitHub calls the installer needs:
// the App manifest code conversion, the app webhook configuration (PATCH /
// app/hook/config with an app JWT), and installation listing. No other
// GitHub API is used.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/netutil"
)

const (
	// DefaultAPIBase is the GitHub REST API base URL.
	DefaultAPIBase = "https://api.github.com"
	// DefaultWebBase is the GitHub web base URL.
	DefaultWebBase = "https://github.com"
	// APIVersionHeader is sent on every API call.
	APIVersionHeader = "2022-11-28"
	// TemporaryHookURL is the placeholder hook URL used at App creation time,
	// before the Mistral webhook URL exists. The App is not installed until
	// the hook URL is updated, so no event is lost.
	TemporaryHookURL = "https://example.com/github/webhook"
	// maskedSecret is the value GitHub returns for a configured secret; it
	// must never be sent back.
	maskedSecret = "********"
)

// Client calls the GitHub API. Bases are injectable for tests.
type Client struct {
	APIBase string
	WebBase string
	HTTP    *http.Client
	// DNSRetry bounds retries of pre-send DNS failures (transient resolver
	// glitches such as "lookup api.github.com: no such host"). A DNS failure
	// happens before any byte is sent, so retrying is safe for every method;
	// ambiguous transport errors are never replayed. The zero value disables
	// retries; NewClient enables the default policy.
	DNSRetry netutil.RetryPolicy
}

// NewClient returns a Client with production defaults.
func NewClient() *Client {
	return &Client{
		APIBase:  DefaultAPIBase,
		WebBase:  DefaultWebBase,
		HTTP:     &http.Client{Timeout: 60 * time.Second},
		DNSRetry: netutil.DefaultDNSRetry(),
	}
}

// AppCredentials is the response of the manifest code conversion.
type AppCredentials struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
}

// safeManifestConversionError keeps the typed, concise DNS error intact but
// removes the url.Error layer from other transport failures. That layer
// includes the request URL, whose path contains the single-use manifest code.
func safeManifestConversionError(err error) error {
	var dnsErr *netutil.DNSError
	if errors.As(err, &dnsErr) {
		return err
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// ConvertManifestCode exchanges the temporary code received on the loopback
// callback against the App credentials. The code must be exchanged within one
// hour of the redirect (GitHub documented limit).
func (c *Client) ConvertManifestCode(ctx context.Context, code string) (*AppCredentials, error) {
	if code == "" {
		return nil, fmt.Errorf("github: empty manifest code")
	}
	endpoint := fmt.Sprintf("%s/app-manifests/%s/conversions", strings.TrimRight(c.apiBase(), "/"), url.PathEscape(code))
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", APIVersionHeader)
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, c.http(), newRequest)
	if err != nil {
		return nil, fmt.Errorf("github: manifest conversion: %w", safeManifestConversionError(err))
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		// The response body is deliberately excluded: it may echo secret
		// material back.
		return nil, fmt.Errorf("github: manifest conversion failed: status %d (response body withheld: it may contain secrets)", resp.StatusCode)
	}
	var creds AppCredentials
	if err := json.Unmarshal(body, &creds); err != nil {
		return nil, fmt.Errorf("github: parse manifest conversion response: %w", err)
	}
	if creds.ID == 0 || creds.Slug == "" || creds.PEM == "" || creds.WebhookSecret == "" {
		return nil, fmt.Errorf("github: manifest conversion response is missing required fields (id, slug, pem, webhook_secret)")
	}
	return &creds, nil
}

// HookConfig is the app webhook configuration.
type HookConfig struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	Secret      string `json:"secret,omitempty"`
	InsecureSSL string `json:"insecure_ssl"`
}

// UpdateHookConfig points the App webhook at the Mistral webhook URL with the
// same signing secret. It uses the app JWT (RS256), not a PAT or an
// installation token. The masked value "********" is refused.
func (c *Client) UpdateHookConfig(ctx context.Context, jwt string, cfg HookConfig) error {
	if cfg.Secret == maskedSecret {
		return fmt.Errorf("github: refusing to send the masked secret placeholder %q", maskedSecret)
	}
	if cfg.ContentType == "" {
		cfg.ContentType = "json"
	}
	if cfg.InsecureSSL == "" {
		cfg.InsecureSSL = "0"
	}
	//nolint:gosec // G117: the Secret field is the webhook secret intentionally sent to the GitHub App hook-config API over HTTPS
	body, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(c.apiBase(), "/") + "/app/hook/config"
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", APIVersionHeader)
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, c.http(), newRequest)
	if err != nil {
		return fmt.Errorf("github: update hook config: %w", err)
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: update hook config failed: status %d (response body withheld: it may contain secrets)", resp.StatusCode)
	}
	return nil
}

// GetHookConfig reads the current app webhook configuration. The returned
// secret is masked by GitHub; only URL and content type are meaningful.
func (c *Client) GetHookConfig(ctx context.Context, jwt string) (*HookConfig, error) {
	endpoint := strings.TrimRight(c.apiBase(), "/") + "/app/hook/config"
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", APIVersionHeader)
		req.Header.Set("Authorization", "Bearer "+jwt)
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, c.http(), newRequest)
	if err != nil {
		return nil, fmt.Errorf("github: get hook config: %w", err)
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: get hook config failed: status %d (response body withheld: it may contain secrets)", resp.StatusCode)
	}
	var cfg HookConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		return nil, fmt.Errorf("github: parse hook config: %w", err)
	}
	return &cfg, nil
}

// Installation is one GitHub App installation.
type Installation struct {
	ID                  int64  `json:"id"`
	RepositorySelection string `json:"repository_selection"`
	Account             struct {
		Login string `json:"login"`
	} `json:"account"`
}

// ListInstallations lists the installations of the App, authenticated with
// the app JWT. An installation_id received in a query string is never trusted
// as proof of installation.
func (c *Client) ListInstallations(ctx context.Context, jwt string) ([]Installation, error) {
	endpoint := strings.TrimRight(c.apiBase(), "/") + "/app/installations"
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", APIVersionHeader)
		req.Header.Set("Authorization", "Bearer "+jwt)
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, c.http(), newRequest)
	if err != nil {
		return nil, fmt.Errorf("github: list installations: %w", err)
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list installations failed: status %d (response body withheld: it may contain secrets)", resp.StatusCode)
	}
	var installations []Installation
	if err := json.Unmarshal(body, &installations); err != nil {
		return nil, fmt.Errorf("github: parse installations: %w", err)
	}
	return installations, nil
}

// Manifest is the GitHub App manifest sent to the creation form.
type Manifest struct {
	Name                  string            `json:"name"`
	URL                   string            `json:"url"`
	HookAttributes        HookAttributes    `json:"hook_attributes"`
	RedirectURL           string            `json:"redirect_url"`
	Public                bool              `json:"public"`
	DefaultPermissions    map[string]string `json:"default_permissions"`
	DefaultEvents         []string          `json:"default_events"`
	RequestOAuthOnInstall bool              `json:"request_oauth_on_install"`
}

// HookAttributes is the manifest hook block.
type HookAttributes struct {
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// BuildManifest builds a private App manifest with the permissions and events
// the worker needs. setup_url is deliberately left empty: an installation_id
// received in a query string is never trusted.
func BuildManifest(appName, appURL, hookURL, redirectURL string, events []string) Manifest {
	return Manifest{
		Name:           appName,
		URL:            appURL,
		HookAttributes: HookAttributes{URL: hookURL, Active: true},
		RedirectURL:    redirectURL,
		Public:         false,
		DefaultPermissions: map[string]string{
			"contents":      "read",
			"issues":        "write",
			"pull_requests": "write",
		},
		DefaultEvents:         events,
		RequestOAuthOnInstall: false,
	}
}

// AppCreationURL returns the manifest creation form URL for a user account or
// an organization.
func (c *Client) AppCreationURL(ownerType, ownerLogin string) (string, error) {
	base := strings.TrimRight(c.webBase(), "/")
	switch ownerType {
	case "user":
		return base + "/settings/apps/new", nil
	case "org":
		if ownerLogin == "" {
			return "", fmt.Errorf("github: organization login is required")
		}
		return base + "/organizations/" + url.PathEscape(ownerLogin) + "/settings/apps/new", nil
	default:
		return "", fmt.Errorf("github: unknown owner type %q", ownerType)
	}
}

// InstallURL returns the browser URL to install the App.
func (c *Client) InstallURL(slug string) string {
	return strings.TrimRight(c.webBase(), "/") + "/apps/" + url.PathEscape(slug) + "/installations/new"
}

// AppSettingsURL returns the browser URL of the App settings page for the
// actual App slug and its owner: organization-owned Apps live under
// /organizations/<org>/settings/apps/<slug>, user-owned Apps under
// /settings/apps/<slug>. Any owner type other than "org" (including an
// empty one from legacy state) falls back to the user form.
func (c *Client) AppSettingsURL(ownerType, ownerLogin, slug string) string {
	base := strings.TrimRight(c.webBase(), "/")
	if ownerType == "org" && ownerLogin != "" {
		return base + "/organizations/" + url.PathEscape(ownerLogin) + "/settings/apps/" + url.PathEscape(slug)
	}
	return base + "/settings/apps/" + url.PathEscape(slug)
}

// InstallationsURL returns the browser URL listing the user's installations.
func (c *Client) InstallationsURL() string {
	return strings.TrimRight(c.webBase(), "/") + "/settings/installations"
}

// SignAppJWT signs an app JWT (RS256) with the App private key. iat is set
// slightly in the past and exp at most 10 minutes ahead, per GitHub docs.
func SignAppJWT(pemPEM []byte, appID int64, now time.Time) (string, error) {
	key, err := parseRSAPrivateKey(pemPEM)
	if err != nil {
		return "", err
	}
	iat := now.Add(-30 * time.Second)
	exp := now.Add(9 * time.Minute)
	if exp.Sub(iat) > 10*time.Minute {
		return "", fmt.Errorf("github: JWT lifetime exceeds 10 minutes")
	}
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	claims := map[string]any{
		"iat": iat.Unix(),
		"exp": exp.Unix(),
		"iss": strconv.FormatInt(appID, 10),
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerJSON) + "." + enc.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("github: sign JWT: %w", err)
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func parseRSAPrivateKey(pemPEM []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemPEM)
	if block == nil {
		return nil, fmt.Errorf("github: no PEM block found in private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github: parse private key: %w", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("github: private key is not RSA")
	}
	return rsaKey, nil
}

func (c *Client) apiBase() string {
	if c.APIBase == "" {
		return DefaultAPIBase
	}
	return c.APIBase
}

func (c *Client) webBase() string {
	if c.WebBase == "" {
		return DefaultWebBase
	}
	return c.WebBase
}

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}
