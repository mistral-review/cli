package terminalui

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// The terminal palettes follow the original Mistral Review pixel mark and
// live in theme.go (darkPalette/lightPalette): primary text is never painted
// (native terminal foreground) and the accents carry per-background variants
// so they stay readable on both light and dark terminals.

// pixelMarkRows is an 8x8 downsampling of the original 16x16 windsock SVG.
// Two rows are combined into one terminal row with half blocks, keeping the
// brand mark to four lines. Codes are i=ink, a=amber, o=orange, e=ember,
// r=red, d=deep red, and space=transparent.
var pixelMarkRows = [8]string{
	"ii      ",
	"iiao    ",
	"iiaoer  ",
	"iiaoerd ",
	"iiaoerdd",
	"ii  erdd",
	"ii      ",
	"ii      ",
}

// decorative reports whether Unicode presentation is appropriate. Accessible
// and NO_COLOR modes deliberately use ASCII markers even when a terminal could
// display color.
func (u *UI) decorative() bool {
	return u.color && u.mode == ModeInteractive
}

func (u *UI) symbol(interactive, plain string) string {
	if u.decorative() {
		return interactive
	}
	return plain
}

func (u *UI) paint(s, color string, bold bool) string {
	if !u.color || s == "" || (color == "" && !bold) {
		return s
	}
	style := lipgloss.NewStyle().Bold(bold)
	if color != "" {
		// An empty color is the native terminal foreground: primary text is
		// deliberately never painted so it stays readable on any background.
		style = style.Foreground(lipgloss.Color(color))
	}
	return style.Render(s)
}

// markColor maps one pixel-mark code to its palette color for the resolved
// background.
func (u *UI) markColor(code byte) lipgloss.TerminalColor {
	switch code {
	case 'i':
		return lipgloss.Color(u.pal.markInk)
	case 'a':
		return lipgloss.Color(u.pal.amber)
	case 'o':
		return lipgloss.Color(u.pal.orange)
	case 'e':
		return lipgloss.Color(u.pal.ember)
	case 'r':
		return lipgloss.Color(u.pal.red)
	case 'd':
		return lipgloss.Color(u.pal.deep)
	default:
		return nil
	}
}

// pixelMark renders the original windsock, not a newly designed logo. Color
// terminals use half blocks; all other modes get a small ASCII equivalent.
func (u *UI) pixelMark() []string {
	rows := make([]string, 4)
	for row := 0; row < 4; row++ {
		var b strings.Builder
		for col := 0; col < 8; col++ {
			top := pixelMarkRows[row*2][col]
			bottom := pixelMarkRows[row*2+1][col]
			if !u.decorative() {
				switch {
				case top == ' ' && bottom == ' ':
					b.WriteByte(' ')
				case top == 'i' || bottom == 'i':
					b.WriteByte('|')
				default:
					b.WriteByte('#')
				}
				continue
			}

			topColor, bottomColor := u.markColor(top), u.markColor(bottom)
			switch {
			case topColor == nil && bottomColor == nil:
				b.WriteByte(' ')
			case topColor == nil:
				b.WriteString(lipgloss.NewStyle().Foreground(bottomColor).Render("▄"))
			case bottomColor == nil:
				b.WriteString(lipgloss.NewStyle().Foreground(topColor).Render("▀"))
			case top == bottom:
				b.WriteString(lipgloss.NewStyle().Foreground(topColor).Render("█"))
			default:
				b.WriteString(lipgloss.NewStyle().Foreground(topColor).Background(bottomColor).Render("▀"))
			}
		}
		rows[row] = strings.TrimRight(b.String(), " ")
	}
	return rows
}

// modeSubtitle states the interaction mode once, in the brand subtitle, with
// its actionable consequence; the briefing never repeats it as a field.
func modeSubtitle(uiMode string) string {
	if uiMode == "web" {
		return "web (loopback wizard; terminal: --ui terminal)"
	}
	return uiMode + " (browser only for GitHub/Studio)"
}

// printBrand renders the four-line pixel mark beside the product title and
// the command subtitle. Every mark row that carries text is padded to the
// same visible width, so the title and subtitle start in the same column
// whatever the row's ink.
func (u *UI) printBrand(command, uiMode string) {
	mark := u.pixelMark()
	markWidth := 0
	for _, row := range mark {
		if w := ansi.StringWidth(row); w > markWidth {
			markWidth = w
		}
	}
	subtitle := command + " " + u.symbol("·", "-") + " " + modeSubtitle(uiMode)
	titles := []string{
		u.paint("Mistral Review", u.pal.amber, true),
		u.paint(subtitle, u.pal.text, false),
		"",
		"",
	}
	for i, line := range mark {
		if titles[i] == "" {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintln(u.out, line)
			continue
		}
		padding := strings.Repeat(" ", markWidth-ansi.StringWidth(line))
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(u.out, "%s%s  %s\n", line, padding, titles[i])
	}
}

// SetupBriefing prints the compact, terminal-first setup introduction. The
// mode lives in the brand subtitle, the key source and lifetime are reported
// by the cli's key step, and full authentication detail is intentionally
// available only in verbose mode; the billing fact stays visible by default.
func (u *UI) SetupBriefing(uiMode, keyURL string) {
	u.commandBriefing("Setup", uiMode, keyURL)
}

// UpdateBriefing is the update counterpart of SetupBriefing.
func (u *UI) UpdateBriefing(uiMode, keyURL string) {
	u.commandBriefing("Update", uiMode, keyURL)
}

func (u *UI) commandBriefing(command, uiMode, keyURL string) {
	u.printBrand(command, uiMode)
	u.PrintField("Billing", "workspace usage is billed; mention-only default, auto PR reviews opt-in")
	if !u.verbose {
		return
	}
	u.PrintField("Key URL", keyURL)
	u.PrintMuted("Two authentications are involved: the Mistral CLI login selects the organization/workspace and runs mistral apps deploy; the temporary provisioning API key authorizes management calls. Both must target the same workspace.")
	u.PrintMuted("Runtime credentials are separate: GitHub App authentication authenticates worker -> GitHub calls; the managed Mistral runtime uses the workspace runtime identity for worker -> Mistral model calls, not the provisioning key.")
	u.PrintMuted("Key lifetime: the provisioning key is held only in this process, never written to state, credentials, logs or the deployed environment; later management commands may require a new key.")
}

// PrintField writes one aligned, width-aware label/value line. It is exported
// for the cli package's short key and loopback status messages.
func (u *UI) PrintField(label, value string) {
	u.writeLabel(label, value, u.pal.muted, true)
}

// PrintMuted writes secondary information without a frame or a large block.
func (u *UI) PrintMuted(message string) {
	u.writeText(message, u.stageIndent(), u.pal.muted, false)
}

// PrintError writes one concise, width-aware error label while retaining the
// complete error text (including recovery and safety instructions).
func (u *UI) PrintError(err error) {
	if err == nil {
		return
	}
	message := strings.TrimSpace(err.Error())
	normalized := normalizeForCompare(message)
	u.failureMu.Lock()
	u.lastFailure = normalized
	u.failureMu.Unlock()
	u.writeLabel(u.symbol("Error", "ERROR"), message, u.pal.err, false)
}

// ErrorShown reports whether Fail/PrintError already displayed this error or
// an error wrapped around it. The cli uses it to avoid printing the same
// failure again in its outcome and in Run's top-level error handler.
func (u *UI) ErrorShown(err error) bool {
	if err == nil {
		return false
	}
	current := normalizeForCompare(err.Error())
	u.failureMu.Lock()
	last := u.lastFailure
	u.failureMu.Unlock()
	return last != "" && current != "" && (strings.Contains(current, last) || strings.Contains(last, current))
}

func normalizeForCompare(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (u *UI) stageIndent() string {
	if u.stages != nil && u.stages.active() != "" {
		return "  "
	}
	return ""
}

// writeLabel writes a label and a wrapped value. Continuation lines align
// under the value rather than under the label, preserving a compact hierarchy.
func (u *UI) writeLabel(label, value, color string, align bool) {
	prefix := label + ":"
	if align {
		if padding := 8 - ansi.StringWidth(prefix); padding > 0 {
			prefix += strings.Repeat(" ", padding)
		}
	}
	prefix += " "
	indent := u.stageIndent()
	width := u.width - ansi.StringWidth(indent) - ansi.StringWidth(prefix)
	lines := wrapBlock(value, widthAtLeast(width, 1))
	if len(lines) == 0 {
		lines = []string{""}
	}
	for i, line := range lines {
		if i == 0 {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(u.out, "%s%s%s\n", indent, u.paint(prefix, color, true), u.paint(line, u.pal.text, false))
			continue
		}
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(u.out, "%s%s%s\n", indent, strings.Repeat(" ", ansi.StringWidth(prefix)), u.paint(line, u.pal.text, false))
	}
}

// writePrompt renders a line-based prompt without adding a newline. The
// terminal supplies echo in TTY modes; readLine supplies it for plain pipes.
func (u *UI) writePrompt(message, suffix string) {
	indent := u.stageIndent()
	width := u.width - ansi.StringWidth(indent)
	lines := wrapBlock(message+suffix, widthAtLeast(width, 1))
	if len(lines) == 0 {
		lines = []string{""}
	}
	text := strings.Join(lines, "\n"+indent)
	if strings.HasSuffix(suffix, " ") && !strings.HasSuffix(text, " ") {
		text += " "
	}
	//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
	fmt.Fprint(u.out, indent+text)
}

func (u *UI) writeText(message, indent, color string, bold bool) {
	width := u.width - ansi.StringWidth(indent)
	for _, line := range wrapBlock(message, widthAtLeast(width, 1)) {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(u.out, "%s%s\n", indent, u.paint(line, color, bold))
	}
}

// wrapBlock wraps each source line independently and drops blank source lines.
// Dropping blank lines is intentional: manual instructions often contain
// separator blanks, which should not become numbered empty rows or a wall of
// vertical whitespace. No non-empty instruction is discarded here.
func wrapBlock(message string, width int) []string {
	if width < 1 {
		width = 1
	}
	var lines []string
	for _, raw := range strings.Split(strings.TrimRight(message, "\r\n"), "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line == "" {
			continue
		}
		lines = append(lines, wrapLine(line, width)...)
	}
	return lines
}

// wrapLine wraps ordinary prose to width while keeping copyable tokens
// intact. In particular, a loopback URL or a --flag must never be split across
// lines: either would make the displayed text difficult to use. Only an
// ordinary overlong word is hard-wrapped.
func wrapLine(line string, width int) []string {
	if width < 1 {
		width = 1
	}
	tokens := strings.Fields(line)
	if len(tokens) == 0 {
		return nil
	}
	var lines []string
	current := ""
	currentWidth := 0
	flush := func() {
		if current != "" {
			lines = append(lines, current)
			current = ""
			currentWidth = 0
		}
	}
	copyable := func(token string) bool {
		lower := strings.ToLower(token)
		return strings.Contains(lower, "http://") || strings.Contains(lower, "https://") ||
			strings.HasPrefix(token, "--") || strings.HasPrefix(token, "`")
	}
	for _, token := range tokens {
		tokenWidth := ansi.StringWidth(token)
		if current != "" && currentWidth+1+tokenWidth <= width {
			current += " " + token
			currentWidth += 1 + tokenWidth
			continue
		}
		flush()
		if tokenWidth <= width || copyable(token) {
			current = token
			currentWidth = tokenWidth
			continue
		}
		chunks := strings.Split(ansi.Hardwrap(token, width, false), "\n")
		for i, chunk := range chunks {
			if i > 0 {
				flush()
			}
			current = chunk
			currentWidth = ansi.StringWidth(chunk)
			if i < len(chunks)-1 {
				flush()
			}
		}
	}
	flush()
	return lines
}

func widthAtLeast(value, minimum int) int {
	if value < minimum {
		return minimum
	}
	return value
}

// fitLine keeps aggregate status to one physical terminal line. Verbose mode
// retains the full names in the raw log; the default line truncates only when
// the terminal is too narrow to show them.
func (u *UI) fitLine(line string) string {
	if u.width <= 0 || ansi.StringWidth(line) <= u.width {
		return line
	}
	tail := u.symbol("…", "...")
	if ansi.StringWidth(tail) >= u.width {
		return ansi.Cut(line, 0, u.width)
	}
	return ansi.Truncate(line, u.width, tail)
}

// skippedShowPattern recognizes the engine's informational skip message. The
// stage log remains the source of truth for the aggregate resume line.
var skippedShowPattern = func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^step\s+["']?([a-z_]+)["']?\s+already completed\s*(?:—|–|-)?\s*skipping\.?$`)
}()

// routineShowPrefixes identifies narration that duplicates the stage header,
// the compact briefing, or a following decision. Explicit warnings override
// this list in showByDefault.
var routineShowPrefixes = []string{
	"checking required tools",
	"tool ",
	"github interaction runs",
	"mistral authentication: ok",
	"resolved stable target",
	"target coherence verified",
	"mistral api key check:",
	"two mistral credentials",
	"rights note:",
	"configuration saved:",
	"downloading worker release",
	"release v",
	"release ",
	"the directory sent",
	"deploy mode:",
	"running:",
	"deploying by stable",
	"worker deployed",
	"fresh deployment identity",
	"workspace secrets provisioned",
	"required workspace secrets",
	"secret value(s) were written",
	"github app webhook now",
	"trigger created:",
	"mistral webhook created:",
	"installation verified:",
	"update preserves",
}

func hasRoutineShowPrefix(lower string) bool {
	for _, prefix := range routineShowPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func hasStrongWarning(lower string) bool {
	for _, marker := range []string{
		"warning", "error", "missing", "ambiguous", "refus", "never", "cannot", "can't",
		"bill", "cost", "secret", "permission", "private key", "pem", "not ", "no ",
		"do not", "don't", "stop", "abort", "fail", "unsafe", "unverified", "mismatch",
		"changed", "empty", "allow all", "all repositories", "all authors", "paid", "could not",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func messageTooLong(message string, limit int) bool {
	for _, line := range strings.Split(message, "\n") {
		if ansi.StringWidth(strings.TrimSpace(line)) > limit {
			return true
		}
	}
	return false
}

// showCompactDuplicate replaces known repeated briefing/safety paragraphs
// with one short reminder. It returns true when the original paragraph should
// be omitted from the default transcript. Verbose mode always returns false,
// so the complete original text is rendered by Show.
func (u *UI) showCompactDuplicate(message string) bool {
	if u.verbose {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(message))
	var key, summary string
	switch {
	case strings.HasPrefix(lower, "rights note:"):
		key = "rights"
		summary = "Rights: owner approval may be required; workspace/key permissions apply; manual secret steps never adopt or overwrite silently. Details: --verbose."
	case strings.HasPrefix(lower, "two mistral credentials"):
		key = "shared-auth"
		summary = "Auth: CLI session and provisioning key must target the same workspace."
	case strings.HasPrefix(lower, "trigger configuration."), strings.HasPrefix(lower, "the allowlists above"):
		key = "allowlists"
		summary = "Reviews: mention-only is the default; empty repository/author allowlists refuse every event."
	default:
		return false
	}

	u.compactMu.Lock()
	if u.compactShown == nil {
		u.compactShown = map[string]bool{}
	}
	if u.compactShown[key] {
		u.compactMu.Unlock()
		return true
	}
	u.compactShown[key] = true
	u.compactMu.Unlock()
	u.writeText(summary, u.stageIndent(), u.pal.amber, false)
	return true
}

// showByDefault hides only known routine narration that duplicates the stage
// headers, the compact briefing or a following decision; an explicit warning
// overrides that list. Everything else is shown in full — safety
// instructions, decisions, multi-line guidance and long lines such as
// registration URLs. Suppressing arbitrary messages by length or line count
// can hide actionable guidance, so it is deliberately never done here.
func (u *UI) showByDefault(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	return !hasRoutineShowPrefix(lower) || hasStrongWarning(lower)
}

func (u *UI) messageColor(message string) string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "error"), strings.Contains(lower, "failed"), strings.Contains(lower, "not proven"):
		return u.pal.err
	case strings.Contains(lower, "warning"), strings.Contains(lower, "ambiguous"), strings.Contains(lower, "billed"), strings.Contains(lower, "cost"):
		return u.pal.amber
	case u.verbose && hasRoutineShowPrefix(lower):
		return u.pal.muted
	default:
		return u.pal.text
	}
}

// showSetupSummary keeps the actionable mentions in the default transcript,
// while the complete stage list and repeated links remain available in
// verbose mode.
func (u *UI) showSetupSummary(message string) {
	if u.verbose {
		u.writeText(message, u.stageIndent(), u.pal.text, false)
		return
	}
	indent := u.stageIndent()
	inMentions := false
	for _, raw := range strings.Split(message, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "Mentions":
			inMentions = true
			u.writeText(line, indent, u.pal.amber, true)
		case inMentions && line != "":
			u.writeText(line, indent+"  ", u.pal.text, false)
		}
	}
}
