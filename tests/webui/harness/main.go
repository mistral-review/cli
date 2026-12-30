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
//
// The scenario drives which synthetic prompt is pending. All data is
// synthetic: no credentials, no real upstream services.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/webui"
)

func main() {
	scenario := flag.String("scenario", "confirm", "confirm|ask|manual|idle|recovery")
	flag.Parse()

	s, err := webui.New()
	if err != nil {
		fmt.Fprintf(os.Stderr, "harness: %v\n", err)
		os.Exit(1)
	}
	s.Start()
	defer s.Close()

	s.SetStatusFunc(func() []webui.StepView {
		return []webui.StepView{
			{ID: "preflight", Status: "done"},
			{ID: "config", Status: "done"},
			{ID: "release", Status: "in_progress"},
			{ID: "github_app", Status: "pending"},
		}
	})
	s.SetAbortFunc(func() {
		fmt.Fprintln(os.Stderr, "harness: abort requested")
	})

	s.Show(context.Background(), "harness: synthetic log line one")
	s.Show(context.Background(), "harness: synthetic log line two")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		switch *scenario {
		case "confirm":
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
		case "idle":
			// No pending prompt: the page shows the "Working" section.
			select {}
		case "recovery":
			// Trigger a recovery page by answering with a stale prompt id.
			ok, err := s.Confirm(ctx, "Confirm the deployment target: organization \"acme-org\", workspace \"production\".")
			fmt.Fprintf(os.Stderr, "harness: confirm result=%v err=%v\n", ok, err)
		}
	}()

	// Give the prompt goroutine a moment to register.
	time.Sleep(200 * time.Millisecond)

	fmt.Println(s.URL())
	fmt.Printf("token=%s\n", s.Token())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sig:
	case <-ctx.Done():
	}
}
