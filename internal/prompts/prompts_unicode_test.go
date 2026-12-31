package prompts

import (
	"strings"
	"testing"
)

// Review finding 7 (P2): the placeholder scanner skipped whitespace one BYTE
// at a time, so multi-byte Unicode spaces (which Python's re \s matches on str
// patterns) were not skipped. A template like "{{<NBSP>BOT_NAME}}" passed the
// CLI validator while the worker rejected it. These cases pin the worker's
// Python whitespace semantics: every Python-whitespace code point inside a
// placeholder makes the token non-exact and therefore rejected, at the line of
// the match start.

func TestValidateTemplateUnicodeSpacePlaceholderForms(t *testing.T) {
	manifest := testManifest(t)
	// Python str whitespace that is multi-byte in UTF-8: each of these inside
	// {{ ... }} must make the placeholder unsupported, exactly like the
	// worker's \{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\} match whose token is not
	// the exact {{NAME}} form.
	unicodeSpaces := []struct {
		name string
		r    rune
	}{
		{"no-break space U+00A0", '\u00A0'},
		{"ogham space mark U+1680", '\u1680'},
		{"en quad U+2000", '\u2000'},
		{"em quad U+2001", '\u2001'},
		{"em space U+2003", '\u2003'},
		{"three-per-em space U+2004", '\u2004'},
		{"four-per-em space U+2005", '\u2005'},
		{"six-per-em space U+2006", '\u2006'},
		{"figure space U+2007", '\u2007'},
		{"punctuation space U+2008", '\u2008'},
		{"thin space U+2009", '\u2009'},
		{"hair space U+200A", '\u200A'},
		{"line separator U+2028", '\u2028'},
		{"paragraph separator U+2029", '\u2029'},
		{"narrow no-break space U+202F", '\u202F'},
		{"medium mathematical space U+205F", '\u205F'},
		{"ideographic space U+3000", '\u3000'},
	}
	for _, tc := range unicodeSpaces {
		t.Run(tc.name+" after braces", func(t *testing.T) {
			text := "line one\nMode {{" + string(tc.r) + "BOT_NAME}} end\n"
			_, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest)
			if err == nil {
				t.Fatalf("accepted placeholder with %s after {{ — the worker rejects it", tc.name)
			}
			if !strings.Contains(err.Error(), "unsupported placeholder") {
				t.Errorf("error = %q, want an unsupported-placeholder rejection", err.Error())
			}
			if !strings.Contains(err.Error(), "prompts/custom/review.md:2") {
				t.Errorf("error = %q, want the match-start line 2 location", err.Error())
			}
		})
		t.Run(tc.name+" before braces", func(t *testing.T) {
			text := "Mode {{BOT_NAME" + string(tc.r) + "}} end\n"
			_, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest)
			if err == nil {
				t.Fatalf("accepted placeholder with %s before }} — the worker rejects it", tc.name)
			}
			if !strings.Contains(err.Error(), "unsupported placeholder") {
				t.Errorf("error = %q, want an unsupported-placeholder rejection", err.Error())
			}
		})
	}
}

// The single-byte Python whitespace forms must keep their existing behavior:
// spaced tokens are rejected (non-exact), exact tokens accepted, and
// non-identifier uses stay literal.
func TestValidateTemplateASCIIWhitespacePlaceholderFormsUnchanged(t *testing.T) {
	manifest := testManifest(t)
	for _, text := range []string{
		"Mode {{ BOT_NAME}} end\n",
		"Mode {{BOT_NAME }} end\n",
		"Mode {{\tBOT_NAME}} end\n",
		"Mode {{BOT_NAME\t}} end\n",
		"Mode {{\nBOT_NAME}} end\n",
	} {
		if _, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest); err == nil {
			t.Errorf("accepted spaced placeholder %q — the worker rejects non-exact tokens", text)
		}
	}
	for _, text := range []string{
		"Mode {{BOT_NAME}} and {{REVIEW_MODE}} end\n",
		"Literal {{ .Values.image }} and {{NAME-with-dash}} stay literal\n",
		"Unclosed {{BOT_NAME stays literal\n",
	} {
		if _, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest); err != nil {
			t.Errorf("rejected valid template %q: %v", text, err)
		}
	}
}

// A multi-byte space OUTSIDE any placeholder is ordinary text and must remain
// accepted (the worker only treats whitespace specially inside the placeholder
// regex). U+200B (zero-width space, category Cf) is NOT Python whitespace, so
// "{{<ZWSP>BOT_NAME}}" never matches the worker's placeholder regex and stays
// literal in both validators. U+0085 (NEL, category Cc) is rejected by the
// control-character scan in both validators before the placeholder scan.
func TestValidateTemplateUnicodeSpaceOutsidePlaceholderAccepted(t *testing.T) {
	manifest := testManifest(t)
	text := "Mode\u00A0{{BOT_NAME}}\u00A0end\n\u00A0\u2003\u3000 trailing spaces\n"
	if _, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest); err != nil {
		t.Errorf("rejected template with Unicode spaces outside placeholders: %v", err)
	}
	if _, err := ValidateTemplate([]byte("Literal {{\u200BBOT_NAME}} end\n"), "prompts/custom/review.md", ModeGeneral, manifest); err != nil {
		t.Errorf("rejected literal zero-width-space brace form the worker also accepts: %v", err)
	}
	_, err := ValidateTemplate([]byte("Mode {{BOT_NAME}}\u0085 end\n"), "prompts/custom/review.md", ModeGeneral, manifest)
	if err == nil || !strings.Contains(err.Error(), "control character") {
		t.Errorf("U+0085 must be rejected by the control-character scan like the worker: %v", err)
	}
}

// Unknown placeholder names remain rejected regardless of spacing, and the
// reported location is the line of the match start even when multi-byte
// characters precede it on earlier lines.
func TestValidateTemplateUnicodePlaceholderLocation(t *testing.T) {
	manifest := testManifest(t)
	text := "héllo wörld\n\nMode {{UNKNOWN}} end\n"
	_, err := ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest)
	if err == nil {
		t.Fatal("accepted unknown placeholder")
	}
	if !strings.Contains(err.Error(), "prompts/custom/review.md:3") {
		t.Errorf("error = %q, want line 3 location", err.Error())
	}
	// Multi-byte whitespace before the match must not shift the reported line.
	text = "\u00A0\u200B\uFEFF\nMode {{\u00A0BOT_NAME}} end\n"
	_, err = ValidateTemplate([]byte(text), "prompts/custom/review.md", ModeGeneral, manifest)
	if err == nil {
		t.Fatal("accepted NBSP-spaced placeholder")
	}
	if !strings.Contains(err.Error(), "prompts/custom/review.md:2") {
		t.Errorf("error = %q, want line 2 location", err.Error())
	}
}
