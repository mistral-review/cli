// Command harness starts a webui.Server with synthetic prompts for browser
// testing and screenshot capture. It prints the loopback URL on stdout and
// blocks until stdin closes or SIGINT/SIGTERM arrives.
//
// Usage:
//
//	go run ./tests/webui/harness -scenario confirm
//	go run ./tests/webui/harness -scenario ask
//	go run ./tests/webui/harness -scenario manual
//	go run ./tests/webui/harness -scenario idle
//	go run ./tests/webui/harness -scenario welcome
//	go run ./tests/webui/harness -scenario success
//	go run ./tests/webui/harness -scenario finished
//	go run ./tests/webui/harness -scenario failed
//	go run ./tests/webui/harness -scenario update-failed
//	go run ./tests/webui/harness -scenario stale
//
// The scenario drives which synthetic prompt is pending and which step
// statuses the status page shows. All data is synthetic: no credentials,
// no real upstream services.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/webui"
)

// statusFunc returns a status provider over the full setup step list,
// with the given statuses overridden (default "pending").
func statusFunc(overrides map[string]string) func() []webui.StepView {
	return func() []webui.StepView {
		steps := make([]webui.StepView, 0, len(provision.SetupSteps))
		for _, id := range provision.SetupSteps {
			status := "pending"
			if v, ok := overrides[id]; ok {
				status = v
			}
			steps = append(steps, webui.StepView{ID: id, Status: status})
		}
		return steps
	}
}

func main() {
	scenario := flag.String("scenario", "confirm", "confirm|ask|manual|idle|welcome|success|finished|failed|update-failed|stale|recovery")
	flag.Parse()

	s, err := webui.New()
	if err != nil {
		fmt.Fprintf(os.Stderr, "harness: %v\n", err)
		os.Exit(1)
	}
	s.Start()
	defer s.Close()

	// Step statuses per scenario: a plausible point in the setup journey.
	// The welcome scenario installs no status provider at all (the engine
	// has not reported anything yet).
	var statuses map[string]string
	switch *scenario {
	case "confirm", "stale", "recovery":
		statuses = map[string]string{
			"preflight": "done", "config": "done", "release": "done",
			"github_app": "done", "deploy": "in_progress",
		}
	case "ask":
		statuses = map[string]string{"preflight": "done", "config": "in_progress"}
	case "manual":
		statuses = map[string]string{
			"preflight": "done", "config": "done", "release": "done",
			"github_app": "done", "deploy": "done", "secrets": "in_progress",
		}
	case "idle":
		statuses = map[string]string{
			"preflight": "done", "config": "done", "github_app": "done", "release": "in_progress",
		}
	case "success":
		statuses = map[string]string{}
		for _, id := range provision.SetupSteps {
			statuses[id] = "done"
		}
	case "finished":
		// Same all-done statuses as "success", but the run outcome is
		// recorded via Finish below: the page renders the final completion
		// state with its close form.
		statuses = map[string]string{}
		for _, id := range provision.SetupSteps {
			statuses[id] = "done"
		}
	case "failed":
		// The run stopped at the deployment step: the error page with the
		// resume instructions and the failed stage in the indicator.
		statuses = map[string]string{
			"preflight": "done", "config": "done", "release": "done",
			"github_app": "done", "deploy": "failed",
		}
	case "update-failed":
		// An UPDATE run that stopped at the deployment step: the final
		// page must name the update, its resume command and the update
		// stages only — never setup instructions.
		s.SetRunInfo("update", "mistral-review update --release-version 0.1.1")
		statuses = map[string]string{
			"preflight": "done", "release": "done", "deploy": "failed",
		}
	case "welcome":
		statuses = nil
	}
	if statuses != nil {
		s.SetStatusFunc(statusFunc(statuses))
	}
	s.SetAbortFunc(func() {
		fmt.Fprintln(os.Stderr, "harness: abort requested")
	})

	if *scenario != "welcome" {
		s.Show(context.Background(), "harness: synthetic log line one")
		s.Show(context.Background(), "harness: synthetic log line two")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		switch *scenario {
		case "confirm", "recovery":
			ok, err := s.Confirm(ctx, "Confirm the deployment target: organization \"acme-org\", workspace \"production\".")
			fmt.Fprintf(os.Stderr, "harness: confirm result=%v err=%v\n", ok, err)
		case "ask":
			v, err := s.Ask(ctx, "GitHub owner login (user or organization name)", "octocat")
			fmt.Fprintf(os.Stderr, "harness: ask result=%q err=%v\n", v, err)
		case "manual":
			err := s.Manual(ctx, provision.ManualStep{
				Title: "Create the workspace secrets in Mistral Studio",
				Instructions: []string{
					"Open Mistral Studio > Secrets Manager and create one workspace secret per line below.",
					"Paste each value directly into Studio. Never paste secrets into a chat, a web form of this assistant, or a ticket.",
					"",
					"- GITHUB_APP_ID = 123456 (the GitHub App ID).",
					"- GITHUB_APP_PRIVATE_KEY = the PEM private key. Read it locally from ~/.mistral-review/credentials.json (field \"pem\"); the installer never displays it.",
					"- ALLOWED_REPOSITORIES = \"octocat/hello-world\" (non-sensitive setting).",
				},
				Links: []provision.Link{
					{Label: "Open Mistral Studio", URL: "https://console.mistral.ai"},
				},
				ConfirmLabel: "I created all the secrets listed above in Secrets Manager",
			})
			fmt.Fprintf(os.Stderr, "harness: manual result err=%v\n", err)
		case "stale":
			// Two sequential prompts: after the first is answered (for
			// example through the API), the page still shows the first
			// form, and submitting it must be refused as stale.
			ok, err := s.Confirm(ctx, "First confirmation: organization \"acme-org\".")
			fmt.Fprintf(os.Stderr, "harness: first confirm result=%v err=%v\n", ok, err)
			if err == nil {
				ok2, err2 := s.Confirm(ctx, "Second confirmation: workspace \"production\".")
				fmt.Fprintf(os.Stderr, "harness: second confirm result=%v err=%v\n", ok2, err2)
			}
		case "idle", "welcome", "success", "finished", "failed", "update-failed":
			// No pending prompt: the page shows the waiting, welcome,
			// completion or final state depending on the installed status
			// provider and the recorded outcome.
			select {}
		}
	}()

	// Give the prompt goroutine a moment to register.
	time.Sleep(200 * time.Millisecond)

	// Final-state scenarios record the run outcome (issue #7 lifecycle):
	// the assistant renders the final page and runs its bounded shutdown.
	switch *scenario {
	case "finished":
		s.Finish(nil)
	case "failed":
		s.Finish(fmt.Errorf("step deploy: synthetic failure (harness)"))
	case "update-failed":
		s.Finish(fmt.Errorf("step deploy: synthetic update failure (harness)"))
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)

	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdinClosed)
	}()

	fmt.Println(s.URL())
	fmt.Printf("token=%s\n", s.Token())

	select {
	case <-sig:
	case <-ctx.Done():
	case <-stdinClosed:
	}
}
