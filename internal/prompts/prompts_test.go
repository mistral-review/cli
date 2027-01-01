package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testManifest loads the canonical version-1 manifest copied verbatim from
// the workflow repository at the approved contract SHA
// (06a735bbd226d0b3b9aab539b088c456c75f6549, prompts/manifest.json).
func testManifest(t *testing.T) *Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "manifest.json"))
	if err != nil {
		t.Fatalf("read testdata manifest: %v", err)
	}
	m, err := ParseManifest(data, ManifestPath)
	if err != nil {
		t.Fatalf("parse testdata manifest: %v", err)
	}
	return m
}

// TestSharedTemplateContractCasesAndPinnedFixtureHash consumes the workflow's
// synthetic template-contract-cases.json (copied verbatim from the approved
// contract SHA) and verifies both the pinned fixture digest and per-case
// parity with the worker contract, mirroring
// apps/worker/tests/mistral_review/test_prompts.py of that SHA.
func TestSharedTemplateContractCasesAndPinnedFixtureHash(t *testing.T) {
	fixturePath := filepath.Join("testdata", "template-contract-cases.json")
	pinnedPath := filepath.Join("testdata", "template-contract-cases.sha256")

	fixtureData, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	pinnedData, err := os.ReadFile(pinnedPath)
	if err != nil {
		t.Fatalf("read pinned digest: %v", err)
	}
	pinned := strings.Fields(string(pinnedData))[0]
	sum := sha256.Sum256(fixtureData)
	if got := hex.EncodeToString(sum[:]); got != pinned {
		t.Fatalf("fixture digest mismatch: got %s, pinned %s — the fixture must stay byte-identical to the workflow contract SHA", got, pinned)
	}

	var fixture struct {
		SchemaVersion int `json:"schemaVersion"`
		Cases         []struct {
			Name    string `json:"name"`
			Mode    string `json:"mode"`
			Content string `json:"content"`
			Valid   bool   `json:"valid"`
			SHA256  string `json:"sha256"`
			Error   string `json:"error"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(fixtureData, &fixture); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if fixture.SchemaVersion != 1 {
		t.Fatalf("fixture schemaVersion = %d, want 1", fixture.SchemaVersion)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture has no cases")
	}

	manifest := testManifest(t)
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			data := []byte(c.Content)
			if c.Valid {
				validated, err := ValidateTemplate(data, c.Name, c.Mode, manifest)
				if err != nil {
					t.Fatalf("valid case rejected: %v", err)
				}
				if validated.SHA256 != c.SHA256 {
					t.Errorf("sha256 = %s, want %s", validated.SHA256, c.SHA256)
				}
				return
			}
			_, err := ValidateTemplate(data, c.Name, c.Mode, manifest)
			if err == nil {
				t.Fatalf("invalid case accepted (expected error containing %q)", c.Error)
			}
			message := strings.ToLower(err.Error())
			expected := c.Error
			if strings.HasPrefix(expected, "line ") {
				want := ":" + strings.Fields(expected)[1] + ":"
				if !strings.Contains(message, want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			} else if !strings.Contains(message, expected) {
				t.Errorf("error %q does not contain %q", err.Error(), expected)
			}
		})
	}
}

func TestParseManifestStrictSchema(t *testing.T) {
	valid, err := os.ReadFile(filepath.Join("testdata", "manifest.json"))
	if err != nil {
		t.Fatalf("read testdata manifest: %v", err)
	}
	if _, err := ParseManifest(valid, ManifestPath); err != nil {
		t.Fatalf("canonical manifest rejected: %v", err)
	}

	mutations := map[string]string{
		"schema version 2":        `{"schemaVersion": 2, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"schema version float":    `{"schemaVersion": 1.0, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"maxChars zero":           `{"schemaVersion": 1, "maxChars": 0, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"maxChars over absolute":  `{"schemaVersion": 1, "maxChars": 100001, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"redirected override":     `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/other.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"redirected default":      `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/other.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"extra placeholder":       `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME", "OTHER"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"missing placeholder":     `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"unknown root key":        `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}, "unexpected": true}`,
		"unknown mode":            `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}, "extra": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"missing mode":            `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
		"duplicate key":           "{\"schemaVersion\": 1, \"schemaVersion\": 1, \"maxChars\": 100000, \"modes\": {}}",
		"invalid json":            "{\n\"schemaVersion\": 1,\n}",
		"maxChars string":         `{"schemaVersion": 1, "maxChars": "100000", "modes": {}}`,
		"schemaVersion bool":      `{"schemaVersion": true, "maxChars": 100000, "modes": {}}`,
		"modes not an object":     `{"schemaVersion": 1, "maxChars": 100000, "modes": []}`,
		"placeholders not a list": `{"schemaVersion": 1, "maxChars": 100000, "modes": {"general": {"default": "prompts/review.md", "override": "prompts/custom/review.md", "placeholders": "REVIEW_MODE"}, "security": {"default": "prompts/security.md", "override": "prompts/custom/security.md", "placeholders": ["REVIEW_MODE", "BOT_NAME"]}}}`,
	}
	for name, data := range mutations {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseManifest([]byte(data), ManifestPath); err == nil {
				t.Errorf("mutated manifest accepted: %s", name)
			}
		})
	}

	if _, err := ParseManifest([]byte("\xff\xfe"), ManifestPath); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("invalid UTF-8 manifest not rejected with UTF-8 error: %v", err)
	}
}

func TestValidateTemplateRules(t *testing.T) {
	manifest := testManifest(t)

	t.Run("tabs allowed", func(t *testing.T) {
		content := "# Custom\nGo:\n\tfmt.Println(\"ok\")\nMake:\n\t@echo ok\n"
		v, err := ValidateTemplate([]byte(content), "draft.md", ModeGeneral, manifest)
		if err != nil {
			t.Fatalf("tab-indented template rejected: %v", err)
		}
		if v.Text != content {
			t.Errorf("normalized text changed tab content: %q", v.Text)
		}
	})

	t.Run("crlf and cr normalized before hashing", func(t *testing.T) {
		crlf := "# Custom\r\nMode {{REVIEW_MODE}}\r\n"
		cr := "# Custom\rMode {{REVIEW_MODE}}\r"
		lf := "# Custom\nMode {{REVIEW_MODE}}\n"
		v1, err1 := ValidateTemplate([]byte(crlf), "a.md", ModeGeneral, manifest)
		v2, err2 := ValidateTemplate([]byte(cr), "b.md", ModeGeneral, manifest)
		v3, err3 := ValidateTemplate([]byte(lf), "c.md", ModeGeneral, manifest)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("unexpected errors: %v %v %v", err1, err2, err3)
		}
		if v1.Text != lf || v2.Text != lf {
			t.Errorf("normalization mismatch: %q / %q", v1.Text, v2.Text)
		}
		if v1.SHA256 != v2.SHA256 || v1.SHA256 != v3.SHA256 {
			t.Errorf("hash mismatch across line endings: %s %s %s", v1.SHA256, v2.SHA256, v3.SHA256)
		}
	})

	t.Run("size limit counts characters not bytes", func(t *testing.T) {
		// 100000 multi-byte characters must pass; 100001 must fail.
		ok := strings.Repeat("é", 100000) // 2 bytes each in UTF-8
		if _, err := ValidateTemplate([]byte(ok), "big.md", ModeGeneral, manifest); err != nil {
			t.Errorf("100000 characters rejected: %v", err)
		}
		tooBig := strings.Repeat("é", 100001)
		if _, err := ValidateTemplate([]byte(tooBig), "big.md", ModeGeneral, manifest); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("100001 characters not rejected with size error: %v", err)
		}
	})

	t.Run("invalid utf8 rejected with byte offset", func(t *testing.T) {
		if _, err := ValidateTemplate([]byte("abc\xffdef"), "bad.md", ModeGeneral, manifest); err == nil || !strings.Contains(err.Error(), "UTF-8") || !strings.Contains(err.Error(), "byte 3") {
			t.Errorf("invalid UTF-8 not rejected with offset: %v", err)
		}
	})

	t.Run("whitespace-only rejected", func(t *testing.T) {
		for _, content := range []string{"", " \n\t", "\r\n"} {
			if _, err := ValidateTemplate([]byte(content), "empty.md", ModeGeneral, manifest); err == nil || !strings.Contains(err.Error(), "empty") {
				t.Errorf("content %q not rejected as empty: %v", content, err)
			}
		}
	})

	t.Run("control characters rejected with line and column", func(t *testing.T) {
		_, err := ValidateTemplate([]byte("first line\n\x00\n"), "ctl.md", ModeGeneral, manifest)
		if err == nil {
			t.Fatal("NUL accepted")
		}
		if !strings.Contains(err.Error(), "ctl.md:2:1:") {
			t.Errorf("error lacks line:column: %v", err)
		}
		// DEL (0x7F) is Cc too.
		if _, err := ValidateTemplate([]byte("a\x7fb"), "ctl.md", ModeGeneral, manifest); err == nil {
			t.Error("DEL accepted")
		}
	})

	t.Run("placeholder forms", func(t *testing.T) {
		valid := []string{
			"{{REVIEW_MODE}} and {{BOT_NAME}}\n",
			"keep {{ .Values.image }} and {{NAME-with-dash}} literal\n",
			"triple {{{REVIEW_MODE}}} braces keep outer literal\n",
			"no placeholders at all\n",
		}
		for _, content := range valid {
			if _, err := ValidateTemplate([]byte(content), "ok.md", ModeGeneral, manifest); err != nil {
				t.Errorf("valid content rejected: %q: %v", content, err)
			}
		}
		invalid := map[string]string{
			"{{review_mode}}\n":           ":1:",
			"first\n{{ BOT_NAME }}\n":     ":2:",
			"{{UNKNOWN}}\n":               ":1:",
			"{{REVIEW_MODE }}\n":          ":1:",
			"{{ REVIEW_MODE}}\n":          ":1:",
			"{{BOT_NAME}}\n{{unknown}}\n": ":2:",
		}
		for content, wantLoc := range invalid {
			_, err := ValidateTemplate([]byte(content), "bad.md", ModeGeneral, manifest)
			if err == nil {
				t.Errorf("invalid placeholder content accepted: %q", content)
				continue
			}
			if !strings.Contains(err.Error(), wantLoc) {
				t.Errorf("error %q does not contain location %q", err.Error(), wantLoc)
			}
		}
	})

	t.Run("credential patterns rejected without leaking material", func(t *testing.T) {
		cases := []string{
			"-----BEGIN TEST PRIVATE KEY-----\nnot-a-key\n",
			"-----BEGIN RSA PRIVATE KEY-----\n",
			"-----BEGIN OPENSSH PRIVATE KEY-----\n",
			"token ghp_abcdefghijklmnopqrstuvwxyz0123456789 here\n",
			"token github_pat_abcdefghijklmnopqrstuvwxyz0123456789 here\n",
			"token sk-abcdefghijklmnopqrstuvwxyz0123456789 here\n",
			"token xoxb-abcdefghij-klmnop here\n",
		}
		for _, content := range cases {
			_, err := ValidateTemplate([]byte(content), "secret.md", ModeGeneral, manifest)
			if err == nil {
				t.Errorf("credential pattern accepted: %q", content)
				continue
			}
			if !strings.Contains(strings.ToLower(err.Error()), "credential") {
				t.Errorf("error does not mention credential: %v", err)
			}
			// The matched material must never appear in the error.
			for _, fragment := range []string{"PRIVATE KEY-----", "ghp_abcdef", "github_pat_abcdef", "sk-abcdef", "xoxb-abcdef"} {
				if strings.Contains(content, fragment) && strings.Contains(err.Error(), fragment) {
					t.Errorf("error leaks matched material %q: %v", fragment, err)
				}
			}
		}
	})

	t.Run("unknown mode rejected", func(t *testing.T) {
		if _, err := ValidateTemplate([]byte("x\n"), "m.md", "other", manifest); err == nil {
			t.Error("unknown mode accepted")
		}
	})
}

func TestReadRegularFileRefusesSymlinkAndNonRegular(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.md")
	if err := os.WriteFile(target, []byte("# T\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := ReadRegularFile(link, "link.md"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlink not refused: %v", err)
	}
	if _, err := ReadRegularFile(dir, "dir"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("directory not refused: %v", err)
	}
	if _, err := ReadRegularFile(filepath.Join(dir, "missing.md"), "missing.md"); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Errorf("missing file not refused: %v", err)
	}
	data, err := ReadRegularFile(target, "target.md")
	if err != nil || string(data) != "# T\n" {
		t.Errorf("regular file read failed: %q %v", data, err)
	}
}
