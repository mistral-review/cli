package provision

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// eventLog records the interleaving of browser opens and manual prompts so
// tests can assert ordering.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// recordingUI wraps fakeUI and logs every Manual call.
type recordingUI struct {
	*fakeUI
	log *eventLog
	// reopenOnce makes the first Manual call return ErrManualReopen,
	// modelling a terminal user typing "o" + Enter.
	reopenOnce bool
	reopened   bool
}

func (u *recordingUI) Manual(ctx context.Context, step ManualStep) error {
	u.log.add("manual:" + step.Title)
	for _, l := range step.Links {
		u.log.add("link:" + l.URL)
	}
	if u.reopenOnce && !u.reopened {
		u.reopened = true
		return ErrManualReopen
	}
	return u.fakeUI.Manual(ctx, step)
}

// recordingBrowser wraps fakeBrowser, logs every Open and can fail them.
type recordingBrowser struct {
	*fakeBrowser
	log     *eventLog
	openErr error
}

func (b *recordingBrowser) Open(url string) error {
	b.log.add("open:" + url)
	if b.openErr != nil {
		return b.openErr
	}
	return b.fakeBrowser.Open(url)
}

// installURLOf returns the installation page URL the engine builds for the
// harness app slug.
func installURLOf(h *harness) string {
	return h.deps.GitHub.InstallURL("my-app")
}

func TestStepInstallOpensPageBeforeManualWaitAndNeverAfter(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	h.deps.UI = &recordingUI{fakeUI: h.ui, log: log}
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log}

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	events := log.snapshot()
	installURL := installURLOf(h)
	openIdx, manualIdx := -1, -1
	opensAfterManual := 0
	for i, ev := range events {
		if ev == "open:"+installURL && openIdx < 0 {
			openIdx = i
		}
		if strings.HasPrefix(ev, "manual:Install the GitHub App") && manualIdx < 0 {
			manualIdx = i
		}
		if manualIdx >= 0 && i > manualIdx && strings.HasPrefix(ev, "open:") {
			opensAfterManual++
		}
	}
	if openIdx < 0 {
		t.Fatalf("installation page was never opened; events: %v", events)
	}
	if manualIdx < 0 {
		t.Fatalf("install manual step never presented; events: %v", events)
	}
	if openIdx > manualIdx {
		t.Errorf("installation page opened AFTER the manual wait (open at %d, manual at %d); events: %v", openIdx, manualIdx, events)
	}
	if opensAfterManual != 0 {
		t.Errorf("browser opened %d time(s) after the user confirmed; events: %v", opensAfterManual, events)
	}
	// Exactly one automatic open of the installation page.
	count := 0
	for _, ev := range events {
		if ev == "open:"+installURL {
			count++
		}
	}
	if count != 1 {
		t.Errorf("installation page opened %d times, want exactly 1 automatic open; events: %v", count, events)
	}
}

func TestStepInstallReopenOnExplicitRequest(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	h.deps.UI = &recordingUI{fakeUI: h.ui, log: log, reopenOnce: true}
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log}

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	events := log.snapshot()
	installURL := installURLOf(h)
	opens := 0
	manuals := 0
	for _, ev := range events {
		if ev == "open:"+installURL {
			opens++
		}
		if strings.HasPrefix(ev, "manual:Install the GitHub App") {
			manuals++
		}
	}
	if opens != 2 {
		t.Errorf("installation page opened %d times, want 2 (initial + explicit reopen); events: %v", opens, events)
	}
	if manuals != 2 {
		t.Errorf("install manual presented %d times, want 2 (re-presented after reopen); events: %v", manuals, events)
	}
	// The reopen did not mark the step done early: the installation was
	// still verified through the JWT list after the final confirmation.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.InstallationID == 0 {
		t.Error("installation was not recorded after the reopen flow")
	}
	if got := h.fs.count("github.installations"); got != 1 {
		t.Errorf("installation list calls = %d, want 1 (JWT verification preserved)", got)
	}
}

func TestStepInstallOpenerFailureStillShowsCopyableLinkAndContinues(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	h.deps.UI = &recordingUI{fakeUI: h.ui, log: log}
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log, openErr: errors.New("no opener available")}

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v — an opener failure must not fail the install step", err)
	}
	if !strings.Contains(h.logBuf.String(), "could not open browser automatically") {
		t.Errorf("opener failure was not logged:\n%s", h.logBuf.String())
	}
	// The copyable link remained available in the manual step.
	found := false
	for _, ev := range log.snapshot() {
		if ev == "link:"+installURLOf(h) {
			found = true
		}
	}
	if !found {
		t.Errorf("manual step lost the copyable installation link; events: %v", log.snapshot())
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.InstallationID == 0 {
		t.Error("installation was not recorded despite the opener failure")
	}
}

func TestStepInstallNoOpenWhenAlreadyRecorded(t *testing.T) {
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("first setup: %v", err)
	}
	log := &eventLog{}
	h.deps.UI = &recordingUI{fakeUI: h.ui, log: log}
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log}

	// Resume on the completed installation: the install step is skipped and
	// nothing may be opened again.
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	for _, ev := range log.snapshot() {
		if strings.HasPrefix(ev, "open:") || strings.HasPrefix(ev, "manual:") {
			t.Errorf("resume re-ran the install step: %q", ev)
		}
	}
}

// TestManualWithReopenSentinelWithoutLinks returns the error instead of
// looping forever when a UI reports a reopen for a link-less step.
func TestManualWithReopenSentinelWithoutLinks(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	h.deps.UI = &recordingUI{fakeUI: h.ui, log: log, reopenOnce: true}
	engine := h.newEngine(t)
	err := engine.manualWithReopen(context.Background(), ManualStep{
		Title:        "No links here",
		ConfirmLabel: "done",
	})
	if !errors.Is(err, ErrManualReopen) {
		t.Fatalf("err = %v, want ErrManualReopen (no link to reopen)", err)
	}
}

// reopenOnceUI always reports a reopen request, proving the helper re-opens
// the first link each time.
type alwaysReopenUI struct {
	*fakeUI
	calls int
}

func (u *alwaysReopenUI) Manual(ctx context.Context, step ManualStep) error {
	u.calls++
	if u.calls > 3 {
		return fmt.Errorf("stop after %d calls", u.calls)
	}
	return ErrManualReopen
}

func TestManualWithReopenReopensFirstLinkEachTime(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	ui := &alwaysReopenUI{fakeUI: h.ui}
	h.deps.UI = ui
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log}
	engine := h.newEngine(t)

	err := engine.manualWithReopen(context.Background(), ManualStep{
		Title:        "With link",
		Links:        []Link{{Label: "Open", URL: "https://example.example/page"}},
		ConfirmLabel: "done",
	})
	if err == nil || !strings.Contains(err.Error(), "stop after") {
		t.Fatalf("err = %v, want the stop error after repeated reopens", err)
	}
	opens := 0
	for _, ev := range log.snapshot() {
		if ev == "open:https://example.example/page" {
			opens++
		}
	}
	if opens != 3 {
		t.Errorf("link reopened %d times, want 3 (one per reopen request)", opens)
	}
}
