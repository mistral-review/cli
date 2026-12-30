package config

import (
	"strings"
	"testing"
)

func validAnswers() Answers {
	a := DefaultAnswers()
	a.OwnerLogin = "octocat"
	a.Organization = "my-org"
	a.Workspace = "my-workspace"
	a.Repositories = []string{"octocat/hello"}
	a.Normalize()
	return a
}

func TestDefaultsMatchWorkerCode(t *testing.T) {
	a := DefaultAnswers()
	if a.Model != "mistral-5-flash" {
		t.Errorf("model = %q", a.Model)
	}
	if a.ReasoningEffort != "max" {
		t.Errorf("effort = %q", a.ReasoningEffort)
	}
	if a.MaxChangedFiles != 300 || a.MaxContextFiles != 100 || a.MaxFileChars != 200000 || a.MaxDiffChars != 1000000 || a.MaxFindings != 100 {
		t.Errorf("budget defaults drifted from review.py: %+v", a)
	}
	if a.DeploymentName != "mistral-review-worker" || a.WorkflowName != "mistral-review" {
		t.Errorf("mistral names: %q / %q", a.DeploymentName, a.WorkflowName)
	}
	if a.DeploymentName == a.WorkflowName {
		t.Error("deployment and workflow names must differ")
	}
	// Worker 0.1.0 defaults: mention-only triggers, fail-closed allowlists.
	if DefaultTriggerEvents != "issue_comment" || DefaultTriggerActions != "created" {
		t.Errorf("worker trigger defaults drifted: %q / %q", DefaultTriggerEvents, DefaultTriggerActions)
	}
}

func TestDefaultIsMentionOnlyByAuthorizedAuthors(t *testing.T) {
	a := validAnswers()
	if len(a.TriggerEvents) != 1 || a.TriggerEvents[0] != EventIssueComment {
		t.Errorf("default events = %v, want mention-only", a.TriggerEvents)
	}
	if len(a.AllowedTriggerAuthors) != 1 || a.AllowedTriggerAuthors[0] != "octocat" {
		t.Errorf("default authors = %v, want [octocat]", a.AllowedTriggerAuthors)
	}
	if len(a.AllowedRepositories) != 1 || a.AllowedRepositories[0] != "octocat/hello" {
		t.Errorf("default repos = %v", a.AllowedRepositories)
	}
	if problems := a.Validate(); len(problems) != 0 {
		t.Errorf("default answers should be valid: %v", problems)
	}
}

func TestValidateRejectsUnsupportedEvent(t *testing.T) {
	a := validAnswers()
	a.TriggerEvents = []string{"push"}
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for unsupported event")
	}
}

func TestValidateRejectsActionNotSupportedByEvent(t *testing.T) {
	a := validAnswers()
	a.TriggerEvents = []string{EventIssueComment}
	a.TriggerActions = []string{ActionOpened}
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for opened on issue_comment")
	}
}

func TestAutoPullRequestReviewsRequireAck(t *testing.T) {
	a := validAnswers()
	a.TriggerEvents = []string{EventIssueComment, EventPullRequest}
	a.TriggerActions = []string{ActionCreated, ActionOpened, ActionSynchronize}
	a.PullRequestAutoReviewAck = false
	problems := a.Validate()
	if len(problems) == 0 {
		t.Fatal("expected ack problem")
	}
	found := false
	for _, p := range problems {
		if strings.Contains(p, "acknowledgement") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected acknowledgement problem, got %v", problems)
	}
	a.PullRequestAutoReviewAck = true
	if problems := a.Validate(); len(problems) != 0 {
		t.Errorf("with ack, should be valid: %v", problems)
	}
}

func TestEmptyAuthorsRequireExplicitAllowAll(t *testing.T) {
	a := validAnswers()
	a.AllowedTriggerAuthors = nil
	a.AllowAllAuthors = false
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for empty authors without allow-all")
	}
	a.AllowAllAuthors = true
	if problems := a.Validate(); len(problems) != 0 {
		t.Errorf("allow-all should be valid: %v", problems)
	}
}

func TestBudgetRanges(t *testing.T) {
	a := validAnswers()
	a.MaxFindings = 0
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for MaxFindings=0")
	}
	a = validAnswers()
	a.MaxDiffChars = 100
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for MaxDiffChars below minimum")
	}
}

func TestDeploymentAndWorkflowNamesMustDiffer(t *testing.T) {
	a := validAnswers()
	a.WorkflowName = a.DeploymentName
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected problem for identical deployment/workflow names")
	}
}

func TestWorkerEnvOverrides(t *testing.T) {
	a := validAnswers()
	env := a.WorkerEnv("my-app[bot]", "@my-app")
	// The fail-closed allowlists are ALWAYS transmitted with the explicit lists.
	if env[EnvAllowedRepositories] != "octocat/hello" {
		t.Errorf("ALLOWED_REPOSITORIES = %q, want explicit list", env[EnvAllowedRepositories])
	}
	if env[EnvAllowedTriggerAuthors] != "octocat" {
		t.Errorf("ALLOWED_TRIGGER_AUTHORS = %q, want explicit list", env[EnvAllowedTriggerAuthors])
	}
	if env[EnvTriggerKeyword] != "@my-app" {
		t.Errorf("TRIGGER_KEYWORD = %q", env[EnvTriggerKeyword])
	}
	if env[EnvGitHubAppBotLogin] != "my-app[bot]" {
		t.Errorf("GITHUB_APP_BOT_LOGIN = %q", env[EnvGitHubAppBotLogin])
	}
	// Mention-only defaults now MATCH the worker 0.1.0 code defaults, so no
	// trigger override is emitted.
	if _, ok := env[EnvTriggerEvents]; ok {
		t.Errorf("TRIGGER_EVENTS should not be overridden when it matches the worker default, got %q", env[EnvTriggerEvents])
	}
	if _, ok := env[EnvTriggerActions]; ok {
		t.Errorf("TRIGGER_ACTIONS should not be overridden when it matches the worker default, got %q", env[EnvTriggerActions])
	}
	// Values equal to the worker defaults must NOT be overridden.
	if _, ok := env[EnvMistralModel]; ok {
		t.Errorf("MISTRAL_MODEL should not be overridden when default")
	}
	if _, ok := env[EnvMaxFindings]; ok {
		t.Errorf("MAX_FINDINGS should not be overridden when default")
	}
	if _, ok := env[EnvGitHubAppID]; ok {
		t.Errorf("GITHUB_APP_ID is a credential binding, not an override")
	}

	// Opting into pull_request reviews differs from the worker default and
	// must be transmitted.
	a.TriggerEvents = []string{EventIssueComment, EventPullRequest}
	a.TriggerActions = []string{ActionCreated, ActionOpened}
	a.PullRequestAutoReviewAck = true
	env = a.WorkerEnv("my-app[bot]", "@my-app")
	if env[EnvTriggerEvents] != "issue_comment,pull_request" {
		t.Errorf("TRIGGER_EVENTS = %q", env[EnvTriggerEvents])
	}
	if env[EnvTriggerActions] != "created,opened" {
		t.Errorf("TRIGGER_ACTIONS = %q", env[EnvTriggerActions])
	}
}

func TestWorkerEnvNeverEmitsEmptyAllowlists(t *testing.T) {
	// The worker fails closed: an empty or missing allowlist refuses every
	// event. Every valid configuration must transmit non-empty values.
	configs := []Answers{validAnswers()}
	allowAll := validAnswers()
	allowAll.AllowAllRepositories = true
	allowAll.AllowAllAuthors = true
	allowAll.AllowedRepositories = nil
	allowAll.AllowedTriggerAuthors = nil
	configs = append(configs, allowAll)
	for i, a := range configs {
		if problems := a.Validate(); len(problems) != 0 {
			t.Fatalf("config %d should be valid: %v", i, problems)
		}
		env := a.WorkerEnv("my-app[bot]", "@my-app")
		for _, name := range []string{EnvAllowedRepositories, EnvAllowedTriggerAuthors} {
			v, ok := env[name]
			if !ok {
				t.Errorf("config %d: %s missing from WorkerEnv", i, name)
				continue
			}
			if strings.TrimSpace(v) == "" {
				t.Errorf("config %d: %s is empty (worker would refuse every event)", i, name)
			}
		}
	}
}

func TestWorkerEnvAllowAllEmitsWildcard(t *testing.T) {
	a := validAnswers()
	a.AllowAllAuthors = true
	a.AllowedTriggerAuthors = nil
	a.AllowAllRepositories = true
	a.AllowedRepositories = nil
	env := a.WorkerEnv("my-app[bot]", "@my-app")
	if env[EnvAllowedTriggerAuthors] != Wildcard {
		t.Errorf("ALLOWED_TRIGGER_AUTHORS = %q, want %q", env[EnvAllowedTriggerAuthors], Wildcard)
	}
	if env[EnvAllowedRepositories] != Wildcard {
		t.Errorf("ALLOWED_REPOSITORIES = %q, want %q (installed repositories only)", env[EnvAllowedRepositories], Wildcard)
	}
}

func TestRequiredBindings(t *testing.T) {
	a := validAnswers()
	bindings := a.RequiredBindings("my-app[bot]", "@my-app")
	names := map[string]string{}
	for _, b := range bindings {
		names[b.EnvVar] = b.SecretName
	}
	if names[EnvGitHubAppID] != "mistral-review-github-app-id" {
		t.Errorf("app id secret name = %q", names[EnvGitHubAppID])
	}
	if names[EnvGitHubAppPrivateKey] != "mistral-review-github-app-private-key" {
		t.Errorf("pem secret name = %q", names[EnvGitHubAppPrivateKey])
	}
	if names[EnvTriggerKeyword] != "mistral-review-trigger-keyword" {
		t.Errorf("keyword secret name = %q", names[EnvTriggerKeyword])
	}
	// The fail-closed allowlists are always bound.
	if names[EnvAllowedRepositories] != "mistral-review-allowed-repositories" {
		t.Errorf("allowed repositories secret name = %q", names[EnvAllowedRepositories])
	}
	if names[EnvAllowedTriggerAuthors] != "mistral-review-allowed-trigger-authors" {
		t.Errorf("allowed authors secret name = %q", names[EnvAllowedTriggerAuthors])
	}
	for _, b := range bindings {
		if b.Reference() != "secret:workspace:"+b.SecretName {
			t.Errorf("bad reference for %s: %s", b.EnvVar, b.Reference())
		}
	}
}

func TestValidateRejectsStarInsideLists(t *testing.T) {
	a := validAnswers()
	a.AllowedRepositories = []string{"octocat/hello", Wildcard}
	problems := a.Validate()
	found := false
	for _, p := range problems {
		if strings.Contains(p, "explicit allow-all choice") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected '*' in list to be rejected, got %v", problems)
	}

	a = validAnswers()
	a.AllowedTriggerAuthors = []string{Wildcard}
	if problems := a.Validate(); len(problems) == 0 {
		t.Error("expected '*' in authors list to be rejected")
	}
}

func TestValidateRequiresRepositorySelection(t *testing.T) {
	a := validAnswers()
	a.Repositories = nil
	a.AllowedRepositories = nil
	a.AllowAllRepositories = false
	problems := a.Validate()
	found := false
	for _, p := range problems {
		if strings.Contains(p, "allowedRepositories is empty") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected empty-repositories problem (worker fails closed), got %v", problems)
	}
	// Explicit global authorization makes it valid.
	a.AllowAllRepositories = true
	if problems := a.Validate(); len(problems) != 0 {
		t.Errorf("allow-all repositories should be valid: %v", problems)
	}
}

func TestCostWarningMentionsCost(t *testing.T) {
	w := CostWarning()
	for _, want := range []string{"cost", "every pushed commit", "Mention-only"} {
		if !strings.Contains(w, want) {
			t.Errorf("cost warning missing %q: %s", want, w)
		}
	}
}
