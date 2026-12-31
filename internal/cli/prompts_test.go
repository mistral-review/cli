package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/securefs"
	"github.com/mistral-review/cli/internal/state"
)

// cliTestManifest is the strict version-1 prompt manifest for fake archives.
const cliTestManifest = `{
  "schemaVersion": 1,
  "maxChars": 100000,
  "modes": {
    "general": {
      "default": "prompts/review.md",
      "override": "prompts/custom/review.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    },
    "security": {
      "default": "prompts/security.md",
      "override": "prompts/custom/security.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    }
  }
}
`

const (
	cliGeneralDefault  = "# General default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	cliSecurityDefault = "# Security default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
)

func cliBuildArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// cliPromptHome builds a fake installation home: recorded verified release
// archive + state, and returns the home dir. The home is created through
// securefs.PrepareDir so it carries a protected user-only DACL on Windows
// (plain os.MkdirAll/os.Chmod leaves an inherited DACL that the state store
// correctly refuses).
func cliPromptHome(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "home")
	if err := securefs.PrepareDir(dir); err != nil {
		t.Fatalf("prepare home: %v", err)
	}
	archive := cliBuildArchive(t, map[string]string{
		"mistral.json":          `{"schemaVersion":4,"kind":"app","name":"mistral-review","modules":[{"type":"app","name":"worker","path":"apps/worker"}]}`,
		"apps/worker/main.py":   "print('worker')",
		"prompts/manifest.json": cliTestManifest,
		"prompts/review.md":     cliGeneralDefault,
		"prompts/security.md":   cliSecurityDefault,
	})
	sum := sha256.Sum256(archive)
	archivesDir := filepath.Join(dir, "releases", "archives")
	if err := os.MkdirAll(archivesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(archivesDir, release.AssetName("0.1.0"))
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.DeploymentName = "mistral-review-worker"
	st.Resources.ReleaseVersion = "0.1.0"
	st.Resources.ReleaseSHA256 = hex.EncodeToString(sum[:])
	st.Resources.ArchivePath = archivePath
	st.Resources.WorkDir = filepath.Join(dir, "releases", "work", "0.1.0")
	st.Resources.DeploymentBlock = json.RawMessage(`{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`)
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	return dir
}

// runPromptsCmd executes the prompts command through the real dispatch.
func runPromptsCmd(t *testing.T, home string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	full := append([]string{"prompts"}, args...)
	full = append(full, "--home", home)
	var stdout, stderr bytes.Buffer
	code := Run(full, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPromptsShowDefaultByteIdentical(t *testing.T) {
	home := cliPromptHome(t)
	code, stdout, _ := runPromptsCmd(t, home, "", "show", "general", "--default")
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if stdout != cliGeneralDefault {
		t.Errorf("show --default output not byte-identical:\n%q\nwant:\n%q", stdout, cliGeneralDefault)
	}
	// Security is independent.
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "security", "--default")
	if code != 0 || stdout != cliSecurityDefault {
		t.Errorf("security default = %q (code %d)", stdout, code)
	}
	// Exactly one of --default/--active is required.
	if code, _, _ := runPromptsCmd(t, home, "", "show", "general"); code == 0 {
		t.Error("show without --default/--active accepted")
	}
	if code, _, _ := runPromptsCmd(t, home, "", "show", "general", "--default", "--active"); code == 0 {
		t.Error("show with both flags accepted")
	}
	if code, _, _ := runPromptsCmd(t, home, "", "show", "other", "--default"); code == 0 {
		t.Error("show with unknown mode accepted")
	}
}

func TestPromptsInitValidateDiffLifecycle(t *testing.T) {
	home := cliPromptHome(t)

	// init creates the draft at the contract path and prints it.
	code, stdout, _ := runPromptsCmd(t, home, "", "init", "general")
	if code != 0 {
		t.Fatalf("init exit code = %d", code)
	}
	draftPath := filepath.Join(home, "prompts", "general.md")
	if !strings.Contains(stdout, draftPath) {
		t.Errorf("init did not print the draft path %q:\n%s", draftPath, stdout)
	}
	data, err := os.ReadFile(draftPath)
	if err != nil || string(data) != cliGeneralDefault {
		t.Errorf("draft content = %q, %v", data, err)
	}
	// init refuses to overwrite.
	if code, _, _ := runPromptsCmd(t, home, "", "init", "general"); code == 0 {
		t.Error("second init overwrote the draft")
	}
	data, _ = os.ReadFile(draftPath)
	if string(data) != cliGeneralDefault {
		t.Errorf("draft changed after refused init: %q", data)
	}
	// Modes are independent.
	if _, err := os.Lstat(filepath.Join(home, "prompts", "security.md")); !os.IsNotExist(err) {
		t.Error("security draft created by general init")
	}

	// Metadata recorded in Config["promptOverrides"].
	store := state.NewStore(home)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := prompts.NewStore(store).Records(st)
	if err != nil {
		t.Fatal(err)
	}
	draftRec := records[prompts.ModeGeneral].Draft
	if draftRec == nil || draftRec.BaseVersion != "0.1.0" || draftRec.BaseDefaultSHA256 == "" {
		t.Errorf("draft metadata not recorded: %+v", draftRec)
	}

	// validate accepts the untouched default draft.
	code, stdout, _ = runPromptsCmd(t, home, "", "validate", "general")
	if code != 0 || !strings.Contains(stdout, "valid:") {
		t.Errorf("validate = code %d, out %q", code, stdout)
	}
	// Edit the draft, then validate + diff see the change.
	edited := "# My custom general\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n\tindented code\n"
	if err := os.WriteFile(draftPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, _ = runPromptsCmd(t, home, "", "validate", "general")
	if code != 0 {
		t.Errorf("validate edited draft: code %d", code)
	}
	code, stdout, _ = runPromptsCmd(t, home, "", "diff", "general")
	if code != 0 {
		t.Fatalf("diff exit code = %d", code)
	}
	if !strings.Contains(stdout, "+# My custom general") || !strings.Contains(stdout, "no security") && !strings.Contains(stdout, "active: built-in default") {
		t.Errorf("diff output missing the change:\n%s", stdout)
	}

	// An invalid draft fails validate with location info and no content leak.
	if err := os.WriteFile(draftPath, []byte("first\n{{ BOT_NAME }}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runPromptsCmd(t, home, "", "validate", "general")
	if code == 0 || !strings.Contains(stderr, ":2:") {
		t.Errorf("invalid draft validate = code %d, stderr %q", code, stderr)
	}
}

func TestPromptsShowActive(t *testing.T) {
	home := cliPromptHome(t)
	// No active override: --active shows the built-in default.
	code, stdout, stderr := runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != cliGeneralDefault {
		t.Errorf("show --active without override = code %d, %q", code, stdout)
	}
	if !strings.Contains(stderr, "built-in") {
		t.Errorf("stderr missing built-in origin note: %q", stderr)
	}

	// Record an active override directly in the store.
	store := state.NewStore(home)
	ps := prompts.NewStore(store)
	active := "# Active custom\nMode {{REVIEW_MODE}}.\n"
	if err := ps.WriteActive(prompts.ModeGeneral, []byte(active)); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.SetActiveRecord(st, prompts.ModeGeneral, &prompts.ActiveRecord{
		OverridePath:      prompts.OverridePaths[prompts.ModeGeneral],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("a", 64),
		SHA256:            prompts.TemplateSHA256(prompts.NormalizeTemplate(active)),
		AppliedAt:         time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr = runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != active {
		t.Errorf("show --active with override = code %d, %q", code, stdout)
	}
	if !strings.Contains(stderr, "origin override") {
		t.Errorf("stderr missing override origin note: %q", stderr)
	}
	// Security remains independent.
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "security", "--active")
	if code != 0 || stdout != cliSecurityDefault {
		t.Errorf("security --active = code %d, %q", code, stdout)
	}

	// Metadata without a store copy fails closed.
	if err := os.Remove(ps.ActivePath(prompts.ModeGeneral)); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runPromptsCmd(t, home, "", "show", "general", "--active"); code == 0 {
		t.Error("show --active with missing store copy accepted")
	}
}

func TestPromptsApplyResetThroughDispatch(t *testing.T) {
	home := cliPromptHome(t)

	// Fake deploy seam.
	var deployCalls []string
	oldDeploy := deployFunc
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls = append(deployCalls, workDir+"|"+org+"|"+workspace)
		data, _ := os.ReadFile(filepath.Join(workDir, "prompts", "custom", "review.md"))
		deployCalls = append(deployCalls, "overlay:"+string(data))
		return "mistral-review-worker", nil
	}
	defer func() { deployFunc = oldDeploy }()

	// Create and edit a draft.
	if code, _, _ := runPromptsCmd(t, home, "", "init", "general"); code != 0 {
		t.Fatal("init failed")
	}
	draftPath := filepath.Join(home, "prompts", "general.md")
	edited := "# Edited general\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	if err := os.WriteFile(draftPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	// Declined consent (empty answer = default No): nothing happens.
	code, _, _ := runPromptsCmd(t, home, "\n", "apply", "general")
	if code == 0 {
		t.Error("declined apply exited 0")
	}
	if len(deployCalls) != 0 {
		t.Fatalf("deploy called after declined consent: %v", deployCalls)
	}

	// Consented apply deploys the draft at the exact override path.
	code, stdout, _ := runPromptsCmd(t, home, "y\n", "apply", "general")
	if code != 0 {
		t.Fatalf("apply exit code = %d", code)
	}
	if len(deployCalls) != 2 || deployCalls[0] != filepath.Join(home, "releases", "work", "0.1.0")+"|org-1|ws-1" {
		t.Errorf("deploy calls = %v", deployCalls)
	}
	if deployCalls[1] != "overlay:"+edited {
		t.Errorf("deployed overlay = %q", deployCalls[1])
	}
	if !strings.Contains(stdout, "Applied the general prompt override") {
		t.Errorf("apply output = %q", stdout)
	}

	// show --active now displays the override.
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != edited {
		t.Errorf("show --active after apply = code %d, %q", code, stdout)
	}

	// Reset with consent removes only the general overlay; the draft stays.
	deployCalls = nil
	code, _, _ = runPromptsCmd(t, home, "y\n", "reset", "general")
	if code != 0 {
		t.Fatalf("reset exit code = %d", code)
	}
	if len(deployCalls) == 0 {
		t.Fatal("reset did not redeploy")
	}
	if strings.Contains(deployCalls[len(deployCalls)-1], "overlay:") && deployCalls[len(deployCalls)-1] != "overlay:" {
		t.Errorf("general overlay still deployed during reset: %v", deployCalls)
	}
	if data, err := os.ReadFile(draftPath); err != nil || string(data) != edited {
		t.Errorf("draft lost during reset: %q, %v", data, err)
	}
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != cliGeneralDefault {
		t.Errorf("show --active after reset = code %d, %q", code, stdout)
	}
	if !strings.Contains(stdout, "") {
		_ = stdout
	}
}

func TestPromptsDiffUpstream(t *testing.T) {
	home := cliPromptHome(t)
	if code, _, _ := runPromptsCmd(t, home, "", "init", "general"); code != 0 {
		t.Fatal("init failed")
	}
	draftPath := filepath.Join(home, "prompts", "general.md")
	edited := "# My draft\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	if err := os.WriteFile(draftPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake upstream: resolver + release server serving v0.2.0 with a
	// different default.
	upstreamDefault := "# Upstream v0.2.0\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	archive := cliBuildArchive(t, map[string]string{
		"mistral.json":          `{"schemaVersion":4,"kind":"app","name":"mistral-review","modules":[]}`,
		"prompts/manifest.json": cliTestManifest,
		"prompts/review.md":     upstreamDefault,
		"prompts/security.md":   cliSecurityDefault,
	})
	sum := sha256.Sum256(archive)
	mux := http.NewServeMux()
	mux.HandleFunc("/v0.2.0/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), release.AssetName("0.2.0"))
	})
	mux.HandleFunc("/v0.2.0/"+release.AssetName("0.2.0"), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	oldResolver := newPromptsUpstreamResolver
	newPromptsUpstreamResolver = func(apiBase string) prompts.UpstreamResolver {
		return &fakeUpstreamResolver{version: "0.2.0"}
	}
	defer func() { newPromptsUpstreamResolver = oldResolver }()

	code, stdout, _ := runPromptsCmd(t, home, "", "diff", "general", "--upstream", "--release-base-url", srv.URL)
	if code != 0 {
		t.Fatalf("diff --upstream exit code = %d", code)
	}
	for _, want := range []string{"upstream default (worker v0.2.0", "+# My draft", "draft base metadata: worker v0.1.0", "CHANGED"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("diff --upstream output missing %q:\n%s", want, stdout)
		}
	}
	// The draft file is never modified by diff.
	if data, _ := os.ReadFile(draftPath); string(data) != edited {
		t.Errorf("draft modified by diff: %q", data)
	}
}

// fakeUpstreamResolver is a prompts.UpstreamResolver fake.
type fakeUpstreamResolver struct {
	version string
	err     error
}

func (f *fakeUpstreamResolver) ResolveLatestCompatible(ctx context.Context, installedVersion, cliVersion string) (string, error) {
	return f.version, f.err
}

func TestPromptsRequiresState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	if err := securefs.PrepareDir(dir); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"show", "general", "--default"},
		{"init", "general"},
		{"validate", "general"},
		{"diff", "general"},
		{"apply", "general"},
		{"reset", "general"},
	} {
		if code, _, _ := runPromptsCmd(t, dir, "y\n", args...); code == 0 {
			t.Errorf("args %v succeeded without state", args)
		}
	}
	if code, _, _ := runPromptsCmd(t, dir, "", "bogus"); code == 0 {
		t.Error("unknown subcommand accepted")
	}
	if code, _, _ := runPromptsCmd(t, dir, "", "show"); code == 0 {
		t.Error("show without mode accepted")
	}
}
