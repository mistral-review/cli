package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testPEM(t *testing.T) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der})
	return pemBytes, key
}

func TestSignAppJWT(t *testing.T) {
	pemBytes, key := testPEM(t)
	now := time.Now()
	token, err := SignAppJWT(pemBytes, 12345, now)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT should have 3 parts, got %d", len(parts))
	}
	// Verify signature.
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("signature verification failed: %v", err)
	}
	// Check claims.
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"] != "12345" {
		t.Errorf("iss = %v", claims["iss"])
	}
	iat := int64(claims["iat"].(float64))
	exp := int64(claims["exp"].(float64))
	if exp-iat > 600 {
		t.Errorf("JWT lifetime %d s exceeds 10 minutes", exp-iat)
	}
	if iat > now.Unix() {
		t.Errorf("iat should be in the past")
	}
	headerJSON, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var header map[string]string
	_ = json.Unmarshal(headerJSON, &header)
	if header["alg"] != "RS256" {
		t.Errorf("alg = %q", header["alg"])
	}
}

func TestSignAppJWTRejectsBadPEM(t *testing.T) {
	if _, err := SignAppJWT([]byte("not a pem"), 1, time.Now()); err == nil {
		t.Error("expected error for bad PEM")
	}
}

func TestBuildManifest(t *testing.T) {
	m := BuildManifest("my-app", "https://github.com/octocat", TemporaryHookURL, "http://127.0.0.1:1234/cb", []string{"issue_comment"})
	if m.Public {
		t.Error("manifest must be private")
	}
	if m.RequestOAuthOnInstall {
		t.Error("request_oauth_on_install must be false")
	}
	if m.DefaultPermissions["contents"] != "read" || m.DefaultPermissions["issues"] != "write" || m.DefaultPermissions["pull_requests"] != "write" {
		t.Errorf("bad permissions: %v", m.DefaultPermissions)
	}
	if m.HookAttributes.URL != TemporaryHookURL {
		t.Errorf("hook url = %q", m.HookAttributes.URL)
	}
	if m.RedirectURL != "http://127.0.0.1:1234/cb" {
		t.Errorf("redirect = %q", m.RedirectURL)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "setup_url") {
		t.Error("setup_url must not be set")
	}
}

func TestAppCreationURL(t *testing.T) {
	c := NewClient()
	userURL, err := c.AppCreationURL("user", "octocat")
	if err != nil || userURL != "https://github.com/settings/apps/new" {
		t.Errorf("user URL = %q, err %v", userURL, err)
	}
	orgURL, err := c.AppCreationURL("org", "my-org")
	if err != nil || orgURL != "https://github.com/organizations/my-org/settings/apps/new" {
		t.Errorf("org URL = %q, err %v", orgURL, err)
	}
	if _, err := c.AppCreationURL("org", ""); err == nil {
		t.Error("org without login should fail")
	}
	if _, err := c.AppCreationURL("team", "x"); err == nil {
		t.Error("unknown owner type should fail")
	}
}

func TestConvertManifestCode(t *testing.T) {
	var gotPath, gotMethod, gotAccept, gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		gotAccept = r.Header.Get("Accept")
		gotVersion = r.Header.Get("X-GitHub-Api-Version")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id": 42, "slug": "my-app", "client_id": "cid", "client_secret": "cs", "webhook_secret": "whs", "pem": "PEMDATA"}`)
	}))
	defer srv.Close()
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = srv.Client()
	creds, err := c.ConvertManifestCode(context.Background(), "temp-code-123")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/app-manifests/temp-code-123/conversions" {
		t.Errorf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotAccept != "application/vnd.github+json" || gotVersion != APIVersionHeader {
		t.Errorf("missing headers: %q %q", gotAccept, gotVersion)
	}
	if creds.ID != 42 || creds.Slug != "my-app" || creds.PEM != "PEMDATA" || creds.WebhookSecret != "whs" {
		t.Errorf("bad creds: %+v", creds)
	}
}

func TestConvertManifestCodeMissingFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id": 42}`)
	}))
	defer srv.Close()
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = srv.Client()
	if _, err := c.ConvertManifestCode(context.Background(), "code"); err == nil {
		t.Error("expected error for incomplete response")
	}
}

func TestUpdateHookConfig(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = srv.Client()
	err := c.UpdateHookConfig(context.Background(), "jwt-token", HookConfig{URL: "https://mistral.example/hook", Secret: "s3cret"})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/app/hook/config" {
		t.Errorf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer jwt-token" {
		t.Errorf("auth = %q", gotAuth)
	}
	if gotBody["url"] != "https://mistral.example/hook" || gotBody["content_type"] != "json" || gotBody["secret"] != "s3cret" || gotBody["insecure_ssl"] != "0" {
		t.Errorf("bad body: %v", gotBody)
	}
}

func TestUpdateHookConfigRefusesMaskedSecret(t *testing.T) {
	c := NewClient()
	err := c.UpdateHookConfig(context.Background(), "jwt", HookConfig{URL: "https://x", Secret: "********"})
	if err == nil || !strings.Contains(err.Error(), "masked") {
		t.Fatalf("expected masked secret refusal, got %v", err)
	}
}

func TestListInstallations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations" || r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `[{"id": 7, "account": {"login": "octocat"}, "repository_selection": "selected"}]`)
	}))
	defer srv.Close()
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = srv.Client()
	installations, err := c.ListInstallations(context.Background(), "jwt")
	if err != nil {
		t.Fatal(err)
	}
	if len(installations) != 1 || installations[0].ID != 7 || installations[0].Account.Login != "octocat" {
		t.Errorf("bad installations: %+v", installations)
	}
}

func TestInstallURLs(t *testing.T) {
	c := NewClient()
	if got := c.InstallURL("my-app"); got != "https://github.com/apps/my-app/installations/new" {
		t.Errorf("install URL = %q", got)
	}
	if got := c.AppSettingsURL("user", "octocat", "my-app"); got != "https://github.com/settings/apps/my-app" {
		t.Errorf("user settings URL = %q", got)
	}
	// Organization-owned Apps live under the organization settings path;
	// the actual slug (which can differ from the requested name) and the
	// org login are both escaped into the URL.
	if got := c.AppSettingsURL("org", "my-org", "my-app"); got != "https://github.com/organizations/my-org/settings/apps/my-app" {
		t.Errorf("org settings URL = %q", got)
	}
	// Legacy or empty owner state falls back to the user form.
	if got := c.AppSettingsURL("", "", "my-app"); got != "https://github.com/settings/apps/my-app" {
		t.Errorf("empty-owner settings URL = %q", got)
	}
	if got := c.AppSettingsURL("org", "", "my-app"); got != "https://github.com/settings/apps/my-app" {
		t.Errorf("org without login settings URL = %q", got)
	}
}
