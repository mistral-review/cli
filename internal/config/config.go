// Package config holds the non-sensitive setup answers, validates them against
// the worker's supported values, and maps them to the worker's existing
// environment variable names.
package config

import (
	"fmt"
	"strings"
)

// Supported GitHub webhook events for this worker.
const (
	EventIssueComment = "issue_comment"
	EventPullRequest  = "pull_request"
)

// Supported actions per event.
const (
	ActionCreated     = "created"
	ActionOpened      = "opened"
	ActionReopened    = "reopened"
	ActionSynchronize = "synchronize"
)

// SupportedActions maps each event to its supported actions. Any other value
// would be silently ignored by the worker, so the installer refuses it.
var SupportedActions = map[string][]string{
	EventIssueComment: {ActionCreated},
	EventPullRequest:  {ActionOpened, ActionReopened, ActionSynchronize},
}

// Reasoning efforts accepted by the worker (MISTRAL_REASONING_EFFORT).
var ReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// Review modes accepted by the worker (REVIEW_MODE).
var ReviewModes = []string{"general", "security"}

// Worker environment variable names. These must match the worker's
// .env.example exactly; the installer never invents new names.
const (
	EnvTriggerEvents         = "TRIGGER_EVENTS"
	EnvTriggerActions        = "TRIGGER_ACTIONS"
	EnvAllowedRepositories   = "ALLOWED_REPOSITORIES"
	EnvAllowedTriggerAuthors = "ALLOWED_TRIGGER_AUTHORS"
	EnvTriggerKeyword        = "TRIGGER_KEYWORD"
	EnvMistralModel          = "MISTRAL_MODEL"
	EnvReasoningEffort       = "MISTRAL_REASONING_EFFORT"
	EnvReviewMode            = "REVIEW_MODE"
	EnvPostInlineComments    = "POST_INLINE_COMMENTS"
	EnvPostSummary           = "POST_SUMMARY"
	EnvMaxChangedFiles       = "MAX_CHANGED_FILES"
	EnvMaxContextFiles       = "MAX_CONTEXT_FILES"
	EnvMaxFileChars          = "MAX_FILE_CHARS"
	EnvMaxDiffChars          = "MAX_DIFF_CHARS"
	EnvMaxFindings           = "MAX_FINDINGS"
	EnvGitHubAppID           = "GITHUB_APP_ID"
	EnvGitHubAppPrivateKey   = "GITHUB_APP_PRIVATE_KEY"
	EnvGitHubAppBotLogin     = "GITHUB_APP_BOT_LOGIN"
)

// Worker code defaults, mirroring packages/py/env/src/env/review.py of the
// worker release being installed. Since worker 0.1.0 the allowlists fail
// closed: an empty ALLOWED_REPOSITORIES or ALLOWED_TRIGGER_AUTHORS refuses
// every event, and pull_request triggers are opt-in.
const (
	DefaultTriggerEvents   = "issue_comment"
	DefaultTriggerActions  = "created"
	DefaultTriggerKeyword  = "@mistral-review"
	DefaultModel           = "mistral-5-flash"
	DefaultReasoningEffort = "max"
	DefaultReviewMode      = "general"
	DefaultBotLogin        = "mistral-review[bot]"

	DefaultMaxChangedFiles = 300
	DefaultMaxContextFiles = 100
	DefaultMaxFileChars    = 200000
	DefaultMaxDiffChars    = 1000000
	DefaultMaxFindings     = 100
)

// Wildcard is the only value that authorizes globally. The worker matches it
// against every repository/author; the installer emits it exclusively when the
// user explicitly chooses global authorization, never inside a typed list.
const Wildcard = "*"

// Budget ranges documented by the worker README.
const (
	MinMaxChangedFiles = 1
	MaxMaxChangedFiles = 300
	MinMaxContextFiles = 0
	MaxMaxContextFiles = 100
	MinMaxFileChars    = 1000
	MaxMaxFileChars    = 200000
	MinMaxDiffChars    = 4000
	MaxMaxDiffChars    = 1000000
	MinMaxFindings     = 1
	MaxMaxFindings     = 100
)

// Mistral resource name defaults (deployment name and workflow name are
// distinct identifiers; confusing them breaks the trigger).
const (
	DefaultDeploymentName = "mistral-review-worker"
	DefaultWorkflowName   = "mistral-review"
	DefaultWebhookName    = "mistral-review"
	DefaultTriggerTitle   = "Mistral Review"
	DefaultAppName        = "mistral-review"
)

// Answers holds every non-sensitive setup answer.
type Answers struct {
	// GitHub target.
	OwnerType    string   `json:"ownerType"` // "user" or "org"
	OwnerLogin   string   `json:"ownerLogin"`
	Repositories []string `json:"repositories"`
	AppName      string   `json:"appName"`
	AppURL       string   `json:"appUrl"`

	// Triggers. By default reviews are limited to issue-comment mentions by
	// authorized authors on explicitly listed repositories; automatic
	// pull_request reviews require an explicit opt-in
	// (PullRequestAutoReviewAck) after a cost explanation. The allowlists
	// fail closed in the worker: they are always transmitted, never empty.
	TriggerEvents            []string `json:"triggerEvents"`
	TriggerActions           []string `json:"triggerActions"`
	AllowedRepositories      []string `json:"allowedRepositories"`
	AllowAllRepositories     bool     `json:"allowAllRepositories"` // emits ALLOWED_REPOSITORIES="*" (installed repositories only)
	AllowedTriggerAuthors    []string `json:"allowedTriggerAuthors"`
	AllowAllAuthors          bool     `json:"allowAllAuthors"` // emits ALLOWED_TRIGGER_AUTHORS="*"
	PullRequestAutoReviewAck bool     `json:"pullRequestAutoReviewAck"`

	// Review behavior and budgets.
	Model              string `json:"model"`
	ReasoningEffort    string `json:"reasoningEffort"`
	ReviewMode         string `json:"reviewMode"`
	PostInlineComments bool   `json:"postInlineComments"`
	PostSummary        bool   `json:"postSummary"`
	MaxChangedFiles    int    `json:"maxChangedFiles"`
	MaxContextFiles    int    `json:"maxContextFiles"`
	MaxFileChars       int    `json:"maxFileChars"`
	MaxDiffChars       int    `json:"maxDiffChars"`
	MaxFindings        int    `json:"maxFindings"`

	// Mistral target and resource names.
	Organization   string `json:"organization"`
	Workspace      string `json:"workspace"`
	DeploymentName string `json:"deploymentName"`
	WorkflowName   string `json:"workflowName"`
	WebhookName    string `json:"webhookName"`
	TriggerTitle   string `json:"triggerTitle"`
}

// DefaultAnswers returns the installer defaults. Mention-only reviews by the
// installing author on the selected repositories.
func DefaultAnswers() Answers {
	return Answers{
		OwnerType:          "user",
		AppName:            DefaultAppName,
		TriggerEvents:      []string{EventIssueComment},
		TriggerActions:     []string{ActionCreated},
		Model:              DefaultModel,
		ReasoningEffort:    DefaultReasoningEffort,
		ReviewMode:         DefaultReviewMode,
		PostInlineComments: true,
		PostSummary:        true,
		MaxChangedFiles:    DefaultMaxChangedFiles,
		MaxContextFiles:    DefaultMaxContextFiles,
		MaxFileChars:       DefaultMaxFileChars,
		MaxDiffChars:       DefaultMaxDiffChars,
		MaxFindings:        DefaultMaxFindings,
		DeploymentName:     DefaultDeploymentName,
		WorkflowName:       DefaultWorkflowName,
		WebhookName:        DefaultWebhookName,
		TriggerTitle:       DefaultTriggerTitle,
	}
}

// Normalize applies safe defaults to empty optional fields.
func (a *Answers) Normalize() {
	if a.OwnerType == "" {
		a.OwnerType = "user"
	}
	if a.AppName == "" {
		a.AppName = DefaultAppName
	}
	if len(a.TriggerEvents) == 0 {
		a.TriggerEvents = []string{EventIssueComment}
	}
	if len(a.TriggerActions) == 0 {
		a.TriggerActions = []string{ActionCreated}
	}
	if a.Model == "" {
		a.Model = DefaultModel
	}
	if a.ReasoningEffort == "" {
		a.ReasoningEffort = DefaultReasoningEffort
	}
	if a.ReviewMode == "" {
		a.ReviewMode = DefaultReviewMode
	}
	if a.MaxChangedFiles == 0 {
		a.MaxChangedFiles = DefaultMaxChangedFiles
	}
	if a.MaxFileChars == 0 {
		a.MaxFileChars = DefaultMaxFileChars
	}
	if a.MaxDiffChars == 0 {
		a.MaxDiffChars = DefaultMaxDiffChars
	}
	if a.MaxFindings == 0 {
		a.MaxFindings = DefaultMaxFindings
	}
	if a.DeploymentName == "" {
		a.DeploymentName = DefaultDeploymentName
	}
	if a.WorkflowName == "" {
		a.WorkflowName = DefaultWorkflowName
	}
	if a.WebhookName == "" {
		a.WebhookName = DefaultWebhookName
	}
	if a.TriggerTitle == "" {
		a.TriggerTitle = DefaultTriggerTitle
	}
	// Default: restrict reviews to mentions by the installing author.
	if len(a.AllowedTriggerAuthors) == 0 && !a.AllowAllAuthors && a.OwnerLogin != "" {
		a.AllowedTriggerAuthors = []string{a.OwnerLogin}
	}
	// Default: restrict reviews to the selected repositories.
	if len(a.AllowedRepositories) == 0 && !a.AllowAllRepositories {
		a.AllowedRepositories = append([]string(nil), a.Repositories...)
	}
}

// Validate returns every problem found. An empty slice means valid.
func (a Answers) Validate() []string {
	var problems []string
	if a.OwnerType != "user" && a.OwnerType != "org" {
		problems = append(problems, fmt.Sprintf("ownerType must be \"user\" or \"org\", got %q", a.OwnerType))
	}
	if strings.TrimSpace(a.OwnerLogin) == "" {
		problems = append(problems, "ownerLogin is required")
	}
	if strings.TrimSpace(a.AppName) == "" {
		problems = append(problems, "appName is required")
	}
	if len(a.TriggerEvents) == 0 {
		problems = append(problems, "at least one trigger event is required")
	}
	for _, ev := range a.TriggerEvents {
		if _, ok := SupportedActions[ev]; !ok {
			problems = append(problems, fmt.Sprintf("unsupported trigger event %q (supported: %s)", ev, strings.Join(supportedEvents(), ", ")))
		}
	}
	if len(a.TriggerActions) == 0 {
		problems = append(problems, "at least one trigger action is required")
	}
	for _, act := range a.TriggerActions {
		if !actionSupportedForAnySelectedEvent(a.TriggerEvents, act) {
			problems = append(problems, fmt.Sprintf("action %q is not supported by the selected events %v", act, a.TriggerEvents))
		}
	}
	if pullsRequested(a.TriggerEvents, a.TriggerActions) && !a.PullRequestAutoReviewAck {
		problems = append(problems, "automatic pull_request reviews (opened/reopened/synchronize) require explicit acknowledgement after the cost explanation")
	}
	// The worker fails closed: empty allowlists refuse every event, so the
	// installer must always transmit an explicit list or the explicit '*'.
	if len(a.AllowedRepositories) == 0 && !a.AllowAllRepositories {
		problems = append(problems, "allowedRepositories is empty: select at least one repository or explicitly allow all installed repositories (the worker refuses every event while ALLOWED_REPOSITORIES is empty)")
	}
	if len(a.AllowedTriggerAuthors) == 0 && !a.AllowAllAuthors {
		problems = append(problems, "allowedTriggerAuthors is empty: set at least one author or explicitly allow all authors (the worker refuses every event while ALLOWED_TRIGGER_AUTHORS is empty)")
	}
	for _, repo := range a.AllowedRepositories {
		if repo == Wildcard {
			problems = append(problems, "allowedRepositories must not contain '*': use the explicit allow-all choice instead (global authorization covers installed repositories only)")
			break
		}
	}
	for _, author := range a.AllowedTriggerAuthors {
		if author == Wildcard {
			problems = append(problems, "allowedTriggerAuthors must not contain '*': use the explicit allow-all choice instead")
			break
		}
	}
	if !contains(ReasoningEfforts, a.ReasoningEffort) {
		problems = append(problems, fmt.Sprintf("reasoningEffort must be one of %s, got %q", strings.Join(ReasoningEfforts, ", "), a.ReasoningEffort))
	}
	if !contains(ReviewModes, a.ReviewMode) {
		problems = append(problems, fmt.Sprintf("reviewMode must be one of %s, got %q", strings.Join(ReviewModes, ", "), a.ReviewMode))
	}
	if strings.TrimSpace(a.Model) == "" {
		problems = append(problems, "model is required")
	}
	if a.MaxChangedFiles < MinMaxChangedFiles || a.MaxChangedFiles > MaxMaxChangedFiles {
		problems = append(problems, fmt.Sprintf("maxChangedFiles must be between %d and %d", MinMaxChangedFiles, MaxMaxChangedFiles))
	}
	if a.MaxContextFiles < MinMaxContextFiles || a.MaxContextFiles > MaxMaxContextFiles {
		problems = append(problems, fmt.Sprintf("maxContextFiles must be between %d and %d", MinMaxContextFiles, MaxMaxContextFiles))
	}
	if a.MaxFileChars < MinMaxFileChars || a.MaxFileChars > MaxMaxFileChars {
		problems = append(problems, fmt.Sprintf("maxFileChars must be between %d and %d", MinMaxFileChars, MaxMaxFileChars))
	}
	if a.MaxDiffChars < MinMaxDiffChars || a.MaxDiffChars > MaxMaxDiffChars {
		problems = append(problems, fmt.Sprintf("maxDiffChars must be between %d and %d", MinMaxDiffChars, MaxMaxDiffChars))
	}
	if a.MaxFindings < MinMaxFindings || a.MaxFindings > MaxMaxFindings {
		problems = append(problems, fmt.Sprintf("maxFindings must be between %d and %d", MinMaxFindings, MaxMaxFindings))
	}
	if strings.TrimSpace(a.Organization) == "" {
		problems = append(problems, "organization is required (Mistral target)")
	}
	if strings.TrimSpace(a.Workspace) == "" {
		problems = append(problems, "workspace is required (Mistral target)")
	}
	if a.DeploymentName == a.WorkflowName {
		problems = append(problems, "deploymentName and workflowName must differ (the trigger targets the workflow, not the deployment)")
	}
	return problems
}

// BotLogin derives the GitHub App bot login from the real app slug.
func BotLogin(slug string) string { return slug + "[bot]" }

// TriggerKeyword derives the mention keyword from the real app slug.
func TriggerKeyword(slug string) string { return "@" + slug }

// WorkerEnv returns the environment values for the managed worker. Every
// setting whose value differs from the worker's code default is emitted as an
// override; credential variables (GITHUB_APP_ID, GITHUB_APP_PRIVATE_KEY) are
// handled separately as mandatory bindings.
//
// ALLOWED_REPOSITORIES and ALLOWED_TRIGGER_AUTHORS are ALWAYS emitted: the
// worker refuses every event while they are empty or missing. They carry the
// explicit list, or the wildcard "*" only when the user explicitly chose
// global authorization (repositories: installed repositories only).
func (a Answers) WorkerEnv(botLogin, keyword string) map[string]string {
	env := map[string]string{}
	add := func(name, value, def string) {
		if value != def {
			env[name] = value
		}
	}
	add(EnvTriggerEvents, strings.Join(a.TriggerEvents, ","), DefaultTriggerEvents)
	add(EnvTriggerActions, strings.Join(a.TriggerActions, ","), DefaultTriggerActions)
	env[EnvAllowedRepositories] = a.allowedRepositoriesValue()
	env[EnvAllowedTriggerAuthors] = a.allowedTriggerAuthorsValue()
	add(EnvTriggerKeyword, keyword, DefaultTriggerKeyword)
	add(EnvMistralModel, a.Model, DefaultModel)
	add(EnvReasoningEffort, a.ReasoningEffort, DefaultReasoningEffort)
	add(EnvReviewMode, a.ReviewMode, DefaultReviewMode)
	add(EnvPostInlineComments, fmt.Sprint(a.PostInlineComments), "true")
	add(EnvPostSummary, fmt.Sprint(a.PostSummary), "true")
	add(EnvMaxChangedFiles, fmt.Sprint(a.MaxChangedFiles), fmt.Sprint(DefaultMaxChangedFiles))
	add(EnvMaxContextFiles, fmt.Sprint(a.MaxContextFiles), fmt.Sprint(DefaultMaxContextFiles))
	add(EnvMaxFileChars, fmt.Sprint(a.MaxFileChars), fmt.Sprint(DefaultMaxFileChars))
	add(EnvMaxDiffChars, fmt.Sprint(a.MaxDiffChars), fmt.Sprint(DefaultMaxDiffChars))
	add(EnvMaxFindings, fmt.Sprint(a.MaxFindings), fmt.Sprint(DefaultMaxFindings))
	add(EnvGitHubAppBotLogin, botLogin, DefaultBotLogin)
	return env
}

// Binding describes one worker environment variable bound to a workspace
// secret on the managed deployment.
type Binding struct {
	EnvVar     string `json:"env_var_name"`
	SecretName string `json:"secret_name"`
}

// Reference returns the Mistral secret reference for this binding.
func (b Binding) Reference() string { return "secret:workspace:" + b.SecretName }

// SecretName maps a worker environment variable name to its workspace secret
// name, e.g. GITHUB_APP_ID -> mistral-review-github-app-id.
func SecretName(envVar string) string {
	return "mistral-review-" + strings.ToLower(strings.ReplaceAll(envVar, "_", "-"))
}

// allowedRepositoriesValue returns the ALLOWED_REPOSITORIES value to transmit:
// the explicit list, or "*" when global authorization was explicitly chosen
// (which covers the repositories where the App is installed only).
func (a Answers) allowedRepositoriesValue() string {
	if a.AllowAllRepositories {
		return Wildcard
	}
	return strings.Join(a.AllowedRepositories, ",")
}

// allowedTriggerAuthorsValue returns the ALLOWED_TRIGGER_AUTHORS value to
// transmit: the explicit list, or "*" when global authorization was
// explicitly chosen.
func (a Answers) allowedTriggerAuthorsValue() string {
	if a.AllowAllAuthors {
		return Wildcard
	}
	return strings.Join(a.AllowedTriggerAuthors, ",")
}

// RequiredBindings returns the complete list of bindings the managed worker
// needs: the two credentials, the two mandatory fail-closed allowlists, plus
// one binding per non-default override.
func (a Answers) RequiredBindings(botLogin, keyword string) []Binding {
	bindings := []Binding{
		{EnvVar: EnvGitHubAppID, SecretName: SecretName(EnvGitHubAppID)},
		{EnvVar: EnvGitHubAppPrivateKey, SecretName: SecretName(EnvGitHubAppPrivateKey)},
	}
	env := a.WorkerEnv(botLogin, keyword)
	for _, name := range sortedKeys(env) {
		bindings = append(bindings, Binding{EnvVar: name, SecretName: SecretName(name)})
	}
	return bindings
}

// CostWarning returns the cost explanation shown before automatic
// pull_request reviews are enabled.
func CostWarning() string {
	return "Automatic reviews on pull_request opened/reopened/synchronize trigger a Mistral model call on every pushed commit of every matching pull request. With reasoning effort \"max\" and the default context budgets this can substantially increase latency, token usage and cost. Mention-only reviews (the default) only spend model calls when an authorized author explicitly asks."
}

func supportedEvents() []string {
	return []string{EventIssueComment, EventPullRequest}
}

func actionSupportedForAnySelectedEvent(events []string, action string) bool {
	for _, ev := range events {
		for _, supported := range SupportedActions[ev] {
			if supported == action {
				return true
			}
		}
	}
	return false
}

func pullsRequested(events, actions []string) bool {
	if !contains(events, EventPullRequest) {
		return false
	}
	for _, a := range actions {
		if a == ActionOpened || a == ActionReopened || a == ActionSynchronize {
			return true
		}
	}
	return false
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// insertion sort is fine for these tiny maps and keeps dependencies at zero
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
