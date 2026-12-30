// Command mistral is a test-only Mistral CLI double. It is built into the
// ignored e2e work directory and put first on PATH for the compiled CLI.
// It never reads credentials and never contacts a network service.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type control struct {
	Organization     string `json:"organization"`
	Workspace        string `json:"workspace"`
	OrganizationID   string `json:"organizationId"`
	WorkspaceID      string `json:"workspaceId"`
	DeploymentName   string `json:"deploymentName"`
	WhoamiJSON       string `json:"whoamiJson"`
	ContextJSON      string `json:"contextJson"`
	ContextHuman     string `json:"contextHuman"`
	DeployExitCode   int    `json:"deployExitCode"`
	DeployDelayMS    int    `json:"deployDelayMs"`
	WriteBeforeDelay bool   `json:"writeBeforeDelay"`
	DeployStdout     string `json:"deployStdout"`
	DeployStderr     string `json:"deployStderr"`
}

func main() {
	cfg := control{
		Organization:   "E2E Org",
		Workspace:      "E2E Workspace",
		OrganizationID: "org-e2e",
		WorkspaceID:    "ws-e2e",
		DeploymentName: "mistral-review-worker",
		WhoamiJSON:     `{"signedIn":true,"expired":false,"apiKeySet":false}`,
	}
	controlPath := os.Getenv("MISTRAL_REVIEW_E2E_CONTROL")
	if controlPath != "" {
		if data, err := os.ReadFile(controlPath); err == nil {
			_ = json.Unmarshal(data, &cfg)
		} else if !os.IsNotExist(err) {
			fmt.Fprintln(os.Stderr, "e2e stub: cannot read control file")
			os.Exit(2)
		}
		record(controlPath, os.Args[1:])
	}
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "e2e stub: missing command")
		os.Exit(2)
	}
	switch {
	case len(args) == 1 && args[0] == "--version":
		fmt.Println("mistral 0.26.1-e2e")
	case args[0] == "whoami":
		fmt.Println(cfg.WhoamiJSON)
	case len(args) >= 2 && args[0] == "context" && args[1] == "show":
		if len(args) >= 3 && args[2] == "--json" && cfg.ContextJSON != "" {
			fmt.Println(cfg.ContextJSON)
		} else if cfg.ContextHuman != "" {
			fmt.Println(cfg.ContextHuman)
		} else if len(args) >= 3 && args[2] == "--json" {
			fmt.Printf(`{"organizationId":%q,"workspaceId":%q,"organizationName":%q,"workspaceName":%q}`, cfg.OrganizationID, cfg.WorkspaceID, cfg.Organization, cfg.Workspace)
			fmt.Println()
		} else {
			fmt.Printf("Organization: %s | Workspace: %s\n", cfg.Organization, cfg.Workspace)
		}
	case len(args) >= 3 && args[0] == "apps" && args[1] == "deploy" && args[2] == "--help":
		fmt.Println("--organization value\n--workspace value\n--json\n--from-disk")
	case len(args) >= 2 && args[0] == "apps" && args[1] == "deploy":
		deploy(cfg)
	default:
		fmt.Fprintf(os.Stderr, "e2e stub: unexpected command: %s\n", strings.Join(args, " "))
		os.Exit(2)
	}
}

func record(controlPath string, args []string) {
	entry := map[string]any{"args": args, "cwd": mustGetwd(), "at": time.Now().UTC().Format(time.RFC3339Nano)}
	data, _ := json.Marshal(entry)
	file, err := os.OpenFile(filepath.Join(filepath.Dir(controlPath), "calls.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = file.Write(append(data, '\n'))
	_ = file.Close()
}

func mustGetwd() string {
	wd, _ := os.Getwd()
	return wd
}

func deploy(cfg control) {
	if cfg.WriteBeforeDelay {
		writeDeploymentBlock(cfg)
	}
	if cfg.DeployDelayMS > 0 {
		time.Sleep(time.Duration(cfg.DeployDelayMS) * time.Millisecond)
	}
	if cfg.DeployStderr != "" {
		fmt.Fprintln(os.Stderr, cfg.DeployStderr)
	}
	if cfg.DeployExitCode != 0 {
		if cfg.DeployStdout != "" {
			fmt.Println(cfg.DeployStdout)
		}
		os.Exit(cfg.DeployExitCode)
	}
	if !cfg.WriteBeforeDelay {
		writeDeploymentBlock(cfg)
	}
	if cfg.DeployStdout != "" {
		fmt.Println(cfg.DeployStdout)
		return
	}
	fmt.Printf(`{"ok":true,"deployment_name":%q,"modules":[{"name":"worker","outcome":"success"}]}`, cfg.DeploymentName)
	fmt.Println()
}

func writeDeploymentBlock(cfg control) {
	path := filepath.Join(mustGetwd(), "mistral.json")
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e stub: cannot read mistral.json")
		os.Exit(2)
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(data, &manifest); err != nil {
		fmt.Fprintln(os.Stderr, "e2e stub: cannot parse mistral.json")
		os.Exit(2)
	}
	block := map[string]string{
		"organizationId": cfg.OrganizationID,
		"workspaceId":    cfg.WorkspaceID,
		"workflow":       cfg.DeploymentName,
	}
	manifest["deployment"] = json.RawMessage(mustJSON(block))
	out, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e stub: cannot encode mistral.json")
		os.Exit(2)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "e2e stub: cannot write mistral.json")
		os.Exit(2)
	}
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}
