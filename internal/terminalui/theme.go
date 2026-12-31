package terminalui

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/term"
)

// Theme is the terminal color theme preference selected with --theme.
type Theme int

const (
	// ThemeAuto detects the terminal background (bounded query, then
	// COLORFGBG, then a dark default) and picks the matching palette.
	ThemeAuto Theme = iota
	// ThemeLight forces the palette tuned for light terminal backgrounds.
	ThemeLight
	// ThemeDark forces the palette tuned for dark terminal backgrounds.
	ThemeDark
)

// String implements fmt.Stringer.
func (t Theme) String() string {
	switch t {
	case ThemeLight:
		return "light"
	case ThemeDark:
		return "dark"
	default:
		return "auto"
	}
}

// ParseTheme validates a --theme flag value.
func ParseTheme(s string) (Theme, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return ThemeAuto, nil
	case "light":
		return ThemeLight, nil
	case "dark":
		return ThemeDark, nil
	default:
		return ThemeAuto, fmt.Errorf("unknown theme %q (auto, light or dark)", s)
	}
}

// palette is the resolved set of semantic colors for one background
// darkness. text is deliberately empty in BOTH palettes: primary text is
// never painted, so it always renders in the terminal's native foreground
// and can never become near-white-on-white (or black-on-black) whatever the
// detection got wrong. Only accents carry color, and each palette keeps
// them readable on its own background.
type palette struct {
	dark bool
	// text is the primary text color; "" means native terminal foreground.
	text string
	// muted is secondary information (labels, links, dimmed narration).
	muted string
	// amber is the brand accent: titles, stage headers, warnings.
	amber string
	// orange marks interactive selectors and prompt carets.
	orange string
	// ember, red and deep are the pixel-mark brand ramp.
	ember string
	red   string
	deep  string
	// markInk is the pixel-mark pole color for this background.
	markInk string
	// buttonText is the foreground on the focused accent button.
	buttonText string
	// ok is the success accent, err the error accent.
	ok  string
	err string
}

// darkPalette keeps the original Mistral Review warm brand ramp, tuned for
// dark terminal backgrounds. Primary text falls back to the native
// foreground instead of the historic near-white #F5F1E8.
func darkPalette() palette {
	return palette{
		dark:       true,
		text:       "",
		muted:      "#8E8798",
		amber:      "#FFAF01",
		orange:     "#FF8204",
		ember:      "#FA500F",
		red:        "#E51300",
		deep:       "#C4001D",
		markInk:    "#B7AEC4",
		buttonText: "#151524",
		ok:         "#9BD8A5",
		err:        "#FF7A72",
	}
}

// lightPalette carries the same brand hues darkened until they stay readable
// on white and light-gray terminal backgrounds (the historic palette painted
// near-white text and bright accents that vanished on light terminals).
func lightPalette() palette {
	return palette{
		dark:       false,
		text:       "",
		muted:      "#6B6472",
		amber:      "#8A5A00",
		orange:     "#B45309",
		ember:      "#C2410C",
		red:        "#B91C1C",
		deep:       "#7F1D1D",
		markInk:    "#151524",
		buttonText: "#FFFFFF",
		ok:         "#15803D",
		err:        "#C4001D",
	}
}

// paletteFor returns the palette for the detected background darkness.
func paletteFor(dark bool) palette {
	if dark {
		return darkPalette()
	}
	return lightPalette()
}

// queryBackground is the platform terminal background query. It is a
// package-level seam so tests can stub the probe; unsupported platforms
// return ok=false and detection falls back to COLORFGBG then dark.
var queryBackground = queryTerminalBackground

// detectDarkBackground resolves the effective background darkness for the
// given theme preference. An explicit light/dark preference wins; auto
// probing is bounded by the platform query's own short timeout, then falls
// back to the COLORFGBG convention and finally to a dark default. It never
// blocks indefinitely and never leaves a reader attached to the terminal,
// so unsupported terminals cannot hang the CLI.
func detectDarkBackground(theme Theme, in io.Reader, out io.Writer) bool {
	switch theme {
	case ThemeDark:
		return true
	case ThemeLight:
		return false
	}
	fin, okIn := in.(*os.File)
	fout, okOut := out.(*os.File)
	if okIn && okOut && term.IsTerminal(fin.Fd()) && term.IsTerminal(fout.Fd()) {
		if dark, ok := queryBackground(fin, fout); ok {
			return dark
		}
	}
	if dark, ok := colorFGBGDark(os.Getenv("COLORFGBG")); ok {
		return dark
	}
	return true
}

// colorFGBGDark interprets the COLORFGBG convention ("foreground;background",
// optionally followed by an attribute field): the background is the SECOND
// field, with values 0-6 and 8 dark and 7 and 9-15 light. It reports ok=false
// when the variable is absent or malformed.
func colorFGBGDark(value string) (dark bool, ok bool) {
	parts := strings.Split(strings.TrimSpace(value), ";")
	if len(parts) < 2 {
		return false, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || n < 0 || n > 15 {
		return false, false
	}
	return n <= 6 || n == 8, true
}
