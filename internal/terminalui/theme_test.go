package terminalui

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

func TestParseTheme(t *testing.T) {
	for _, tc := range []struct {
		in    string
		want  Theme
		errOK bool
	}{
		{"auto", ThemeAuto, false},
		{"", ThemeAuto, false},
		{"light", ThemeLight, false},
		{"dark", ThemeDark, false},
		{" Light ", ThemeLight, false},
		{"DARK", ThemeDark, false},
		{"sepia", ThemeAuto, true},
		{"autoish", ThemeAuto, true},
	} {
		got, err := ParseTheme(tc.in)
		if tc.errOK {
			if err == nil {
				t.Errorf("ParseTheme(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseTheme(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseTheme(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestColorFGBGDark(t *testing.T) {
	for _, tc := range []struct {
		in   string
		dark bool
		ok   bool
	}{
		{"15;0", true, true},     // light text on dark background
		{"0;15", false, true},    // dark text on light background
		{"7;0", true, true},      // white on black
		{"0;7", false, true},     // black on white
		{"15;8", true, true},     // dark gray background counts as dark
		{"10;15;1", false, true}, // three-field form: last field wins
		{"", false, false},
		{"15", false, false},
		{"a;b", false, false},
		{"15;99", false, false},
	} {
		dark, ok := colorFGBGDark(tc.in)
		if ok != tc.ok || (ok && dark != tc.dark) {
			t.Errorf("colorFGBGDark(%q) = %v,%v, want %v,%v", tc.in, dark, ok, tc.dark, tc.ok)
		}
	}
}

func TestParseOSCBackground(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp string
		dark bool
		ok   bool
	}{
		{"dark ST", "\x1b]11;rgb:0000/0000/0000\x1b\\", true, true},
		{"dark BEL", "\x1b]11;rgb:1111/1111/1111\a", true, true},
		{"light", "\x1b]11;rgb:FFFF/FFFF/FFFF\x1b\\", false, true},
		{"light 2-digit", "\x1b]11;rgb:FF/FF/FF\x1b\\", false, true},
		{"solarized light", "\x1b]11;rgb:FDF6/E3E3/FFFF\x1b\\", false, true},
		{"solarized dark", "\x1b]11;rgb:0000/2B2B/3636\x1b\\", true, true},
		{"cursor position only", "\x1b[24;80R", false, false},
		{"garbage", "hello\x1b[24;80R", false, false},
		{"empty", "", false, false},
		{"malformed color", "\x1b]11;rgb:ZZ/ZZ/ZZ\x1b\\", false, false},
	} {
		dark, ok := parseOSCBackground(tc.resp)
		if ok != tc.ok || (ok && dark != tc.dark) {
			t.Errorf("%s: parseOSCBackground(%q) = %v,%v, want %v,%v", tc.name, tc.resp, dark, ok, tc.dark, tc.ok)
		}
	}
}

func TestDetectDarkBackgroundExplicitWins(t *testing.T) {
	// Explicit preferences never probe the terminal.
	old := queryBackground
	defer func() { queryBackground = old }()
	queryBackground = func(in, out *os.File) (bool, bool) {
		t.Error("queryBackground called despite an explicit theme")
		return true, true
	}
	if !detectDarkBackground(ThemeDark, strings.NewReader(""), &bytes.Buffer{}) {
		t.Error("ThemeDark = light, want dark")
	}
	if detectDarkBackground(ThemeLight, strings.NewReader(""), &bytes.Buffer{}) {
		t.Error("ThemeLight = dark, want light")
	}
}

func TestDetectDarkBackgroundAutoFallsBackToColorFGBGThenDark(t *testing.T) {
	// Non-file streams cannot be probed: detection falls back to COLORFGBG,
	// then to a dark default. No query may run on non-terminal streams.
	old := queryBackground
	defer func() { queryBackground = old }()
	queryBackground = func(in, out *os.File) (bool, bool) {
		t.Error("queryBackground called on non-terminal streams")
		return true, true
	}
	in := strings.NewReader("")
	out := &bytes.Buffer{}

	t.Setenv("COLORFGBG", "0;15")
	if detectDarkBackground(ThemeAuto, in, out) {
		t.Error("COLORFGBG=0;15 (light background) detected dark")
	}
	t.Setenv("COLORFGBG", "15;0")
	if !detectDarkBackground(ThemeAuto, in, out) {
		t.Error("COLORFGBG=15;0 (dark background) detected light")
	}
	t.Setenv("COLORFGBG", "")
	if !detectDarkBackground(ThemeAuto, in, out) {
		t.Error("no hint detected light, want the dark default")
	}
}

func TestNewWithThemeNeverQueriesOnNonTTY(t *testing.T) {
	old := queryBackground
	defer func() { queryBackground = old }()
	queryBackground = func(in, out *os.File) (bool, bool) {
		t.Error("queryBackground called for piped streams")
		return true, true
	}
	var out bytes.Buffer
	u := NewWithTheme(strings.NewReader(""), &out, ThemeAuto)
	if u.Mode() != ModePlain {
		t.Fatalf("mode = %v, want plain", u.Mode())
	}
	if u.color {
		t.Error("color enabled on non-TTY streams")
	}
}

func TestPalettesKeepPrimaryTextNative(t *testing.T) {
	// The core fix for near-white-on-white: primary text is NEVER painted,
	// in either palette, so it always renders in the terminal's native
	// foreground.
	for name, pal := range map[string]palette{"dark": darkPalette(), "light": lightPalette()} {
		if pal.text != "" {
			t.Errorf("%s palette paints primary text %q, want native (empty)", name, pal.text)
		}
	}
}

func TestPaintNativeTextEmitsNoForeground(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(oldProfile)

	for name, pal := range map[string]palette{"dark": darkPalette(), "light": lightPalette()} {
		u := &UI{color: true, pal: pal}
		if got := u.paint("primary text", pal.text, false); got != "primary text" {
			t.Errorf("%s: paint(primary) = %q, want unpainted native text", name, got)
		}
		if got := u.paint("accent", pal.amber, true); !strings.Contains(got, "\x1b[") {
			t.Errorf("%s: paint(accent) = %q, want ANSI styling", name, got)
		}
	}
}

// TestSimulatedBriefingOutputLightDark renders the setup briefing with each
// palette and asserts the themed output: light backgrounds get the darkened
// accent ramp, dark backgrounds keep the warm brand ramp, and primary text
// carries no foreground sequence in both.
func TestSimulatedBriefingOutputLightDark(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(oldProfile)

	render := func(pal palette) string {
		var out bytes.Buffer
		u := New(strings.NewReader(""), &out)
		u.mode = ModeInteractive
		u.color = true
		u.pal = pal
		u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
		u.PrintField("Billing", "workspace usage is billed")
		u.Show(context.Background(), "Worker deployed as \"mistral-review-worker\".")
		return out.String()
	}

	light := render(lightPalette())
	dark := render(darkPalette())

	// Light theme: darkened amber accent (0x8A red channel; mid-tone
	// channels may drift by one through the color round-trip), and never
	// the dark-theme bright amber.
	if !strings.Contains(light, "38;2;138;") {
		t.Errorf("light output missing the darkened amber accent:\n%q", light)
	}
	if strings.Contains(light, "255;175;1") {
		t.Errorf("light output uses the dark-theme bright amber:\n%q", light)
	}
	// Dark theme: original warm brand amber, no light-theme accent.
	if !strings.Contains(dark, "255;175;1") {
		t.Errorf("dark output missing the warm brand amber:\n%q", dark)
	}
	if strings.Contains(dark, "38;2;138;") {
		t.Errorf("dark output uses the light-theme accent:\n%q", dark)
	}
	// Both keep the brand title and the primary text visible.
	for name, out := range map[string]string{"light": light, "dark": dark} {
		if !strings.Contains(out, "Mistral Review") {
			t.Errorf("%s output missing the brand title", name)
		}
		if !strings.Contains(out, "workspace usage is billed") {
			t.Errorf("%s output missing the billing line", name)
		}
	}
}

func TestLightPaletteAccentsDifferFromDark(t *testing.T) {
	l, d := lightPalette(), darkPalette()
	if l.amber == d.amber || l.ok == d.ok || l.err == d.err || l.muted == d.muted {
		t.Error("light and dark palettes share accent colors; accents must be readable on both backgrounds")
	}
	if l.dark || !d.dark {
		t.Error("palette dark flags inverted")
	}
}
