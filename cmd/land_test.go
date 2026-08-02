package cmd

import (
	"errors"
	"testing"

	"github.com/github/gh-stack/internal/config"
	"github.com/github/gh-stack/internal/git"
	"github.com/github/gh-stack/internal/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunLand_FastForwardsStackWithoutRewriting(t *testing.T) {
	gitDir := t.TempDir()
	refs := map[string]string{
		"main":        "t0",
		"origin/main": "t0",
		"origin/b1":   "h1",
		"origin/b2":   "h2",
	}
	pushed := false
	baseUpdates := make([]struct {
		number int
		base   string
	}, 0)
	events := make([]string, 0)

	restore := git.SetOps(&git.MockOps{
		GitDirFn:          func() (string, error) { return gitDir, nil },
		CurrentBranchFn:   func() (string, error) { return "topic", nil },
		BranchExistsFn:    func(name string) bool { return name == "main" },
		FetchBranchesFn:   func(string, []string) error { return nil },
		RevParseFn:        func(ref string) (string, error) { return refs[ref], nil },
		IsAncestorFn:      func(ancestor, descendant string) (bool, error) { return landAncestor(ancestor, descendant), nil },
		UpdateBranchRefFn: func(branch, sha string) error { refs[branch] = sha; return nil },
		PushFn: func(remote string, branches []string, force, atomic bool) error {
			require.Equal(t, "origin", remote)
			require.Equal(t, []string{"main"}, branches)
			assert.False(t, force, "land must never force-push")
			assert.False(t, atomic)
			refs["origin/main"] = refs["main"]
			pushed = true
			events = append(events, "push")
			return nil
		},
		RebaseFn:         func(string, git.RebaseOpts) error { t.Fatal("land must not rebase"); return nil },
		RebaseOntoFn:     func(string, string, string, git.RebaseOpts) error { t.Fatal("land must not rebase"); return nil },
		CheckoutBranchFn: func(string) error { t.Fatal("land must not checkout branches"); return nil },
	})
	defer restore()

	prs := []github.RemoteStackPR{
		{Number: 101, State: "open", Head: github.RemoteStackPRHead{Ref: "b1", Sha: "h1"}},
		{Number: 102, State: "open", Head: github.RemoteStackPRHead{Ref: "b2", Sha: "h2"}},
	}
	cfg, outR, errR := config.NewTestConfig()
	cfg.GitHubClientOverride = &github.MockClient{
		GetStackFn: func(number int) (*github.RemoteStack, error) {
			assert.Equal(t, 77, number)
			return remoteStack(77, "main", prs...), nil
		},
		FindPRByNumberFn: func(number int) (*github.PullRequest, error) {
			merged := (number == 101 && refs["main"] == "h1") || (number == 102 && refs["main"] == "h2")
			state := "OPEN"
			if merged {
				state = "MERGED"
			}
			base := "main"
			if number == 102 && !containsLandBase(baseUpdates, number, "main") {
				base = "b1"
			}
			return &github.PullRequest{
				Number:      number,
				State:       state,
				Merged:      merged,
				HeadRefName: map[int]string{101: "b1", 102: "b2"}[number],
				BaseRefName: base,
			}, nil
		},
		UpdatePRBaseFn: func(number int, base string) error {
			baseUpdates = append(baseUpdates, struct {
				number int
				base   string
			}{number: number, base: base})
			events = append(events, "retarget")
			return nil
		},
		UnstackFn: func(number int) (*github.RemoteStack, bool, error) {
			assert.Equal(t, 77, number)
			events = append(events, "unstack")
			return nil, true, nil
		},
	}

	err := runLand(cfg, &landOptions{remote: "origin", yes: true, maxPolls: 1}, []string{"77"})
	output := collectOutput(cfg, outR, errR)

	require.NoError(t, err)
	assert.True(t, pushed)
	assert.Equal(t, "h2", refs["main"])
	assert.Equal(t, []struct {
		number int
		base   string
	}{{number: 102, base: "main"}}, baseUpdates)
	assert.Equal(t, []string{"unstack", "push", "retarget", "push"}, events)
	assert.NotContains(t, output, "rebase")
	assert.Contains(t, output, "without rewriting commits")
	_, statErr := loadLandState(gitDir)
	assert.NoError(t, statErr)
	state, stateErr := loadLandState(gitDir)
	assert.NoError(t, stateErr)
	assert.Nil(t, state, "successful landing removes the journal")
}

func TestRunLand_AbortsBeforeUnstackOnDivergence(t *testing.T) {
	gitDir := t.TempDir()
	unstacked := false
	pushed := false
	restore := git.SetOps(&git.MockOps{
		GitDirFn:        func() (string, error) { return gitDir, nil },
		CurrentBranchFn: func() (string, error) { return "topic", nil },
		BranchExistsFn:  func(name string) bool { return name == "main" },
		FetchBranchesFn: func(string, []string) error { return nil },
		RevParseFn: func(ref string) (string, error) {
			return map[string]string{"main": "t0", "origin/main": "t0", "origin/b1": "other"}[ref], nil
		},
		IsAncestorFn: func(string, string) (bool, error) { return false, nil },
		PushFn:       func(string, []string, bool, bool) error { pushed = true; return nil },
	})
	defer restore()

	cfg, outR, errR := config.NewTestConfig()
	cfg.GitHubClientOverride = &github.MockClient{
		GetStackFn: func(int) (*github.RemoteStack, error) {
			return remoteStack(78, "main", github.RemoteStackPR{
				Number: 201,
				State:  "open",
				Head:   github.RemoteStackPRHead{Ref: "b1", Sha: "other"},
			}), nil
		},
		FindPRByNumberFn: func(int) (*github.PullRequest, error) {
			return &github.PullRequest{Number: 201, State: "OPEN", HeadRefName: "b1", BaseRefName: "main"}, nil
		},
		UnstackFn: func(int) (*github.RemoteStack, bool, error) {
			unstacked = true
			return nil, true, nil
		},
	}

	err := runLand(cfg, &landOptions{remote: "origin", yes: true}, []string{"78"})
	output := collectOutput(cfg, outR, errR)

	assert.ErrorIs(t, err, ErrInvalidArgs)
	assert.False(t, unstacked, "preflight must leave the stack intact")
	assert.False(t, pushed)
	assert.Contains(t, output, "refusing to rewrite signed commits")
	state, stateErr := loadLandState(gitDir)
	assert.NoError(t, stateErr)
	assert.Nil(t, state)
}

func TestRunLand_RetriesAfterPushFailureWithLocalTrunkAhead(t *testing.T) {
	gitDir := t.TempDir()
	refs := map[string]string{
		"main":        "t0",
		"origin/main": "t0",
		"origin/b1":   "h1",
		"origin/b2":   "h2",
	}
	pushAttempts := 0
	restore := git.SetOps(&git.MockOps{
		GitDirFn:        func() (string, error) { return gitDir, nil },
		CurrentBranchFn: func() (string, error) { return "topic", nil },
		BranchExistsFn:  func(name string) bool { return name == "main" },
		FetchBranchesFn: func(string, []string) error { return nil },
		RevParseFn:      func(ref string) (string, error) { return refs[ref], nil },
		IsAncestorFn:    func(ancestor, descendant string) (bool, error) { return landAncestor(ancestor, descendant), nil },
		UpdateBranchRefFn: func(branch, sha string) error {
			refs[branch] = sha
			return nil
		},
		PushFn: func(string, []string, bool, bool) error {
			pushAttempts++
			if pushAttempts == 1 {
				return errors.New("remote rejected the push")
			}
			refs["origin/main"] = refs["main"]
			return nil
		},
	})
	defer restore()

	prs := []github.RemoteStackPR{
		{Number: 501, State: "open", Head: github.RemoteStackPRHead{Ref: "b1", Sha: "h1"}},
		{Number: 502, State: "open", Head: github.RemoteStackPRHead{Ref: "b2", Sha: "h2"}},
	}
	cfg, outR, errR := config.NewTestConfig()
	cfg.GitHubClientOverride = &github.MockClient{
		GetStackFn: func(int) (*github.RemoteStack, error) {
			return remoteStack(80, "main", prs...), nil
		},
		FindPRByNumberFn: func(number int) (*github.PullRequest, error) {
			merged := (number == 501 && refs["origin/main"] == "h1") || (number == 502 && refs["origin/main"] == "h2")
			base := "main"
			if number == 502 && refs["origin/main"] != "h1" {
				base = "b1"
			}
			return &github.PullRequest{
				Number:      number,
				State:       map[bool]string{true: "MERGED", false: "OPEN"}[merged],
				Merged:      merged,
				HeadRefName: map[int]string{501: "b1", 502: "b2"}[number],
				BaseRefName: base,
			}, nil
		},
		UpdatePRBaseFn: func(int, string) error { return nil },
		UnstackFn:      func(int) (*github.RemoteStack, bool, error) { return nil, true, nil },
	}

	firstErr := runLand(cfg, &landOptions{remote: "origin", yes: true, maxPolls: 1}, []string{"80"})
	assert.ErrorIs(t, firstErr, ErrSilent)
	state, stateErr := loadLandState(gitDir)
	require.NoError(t, stateErr)
	require.NotNil(t, state)

	secondErr := runLand(cfg, &landOptions{remote: "origin", yes: true, maxPolls: 1}, nil)
	output := collectOutput(cfg, outR, errR)

	require.NoError(t, secondErr)
	assert.Equal(t, 3, pushAttempts)
	assert.Contains(t, output, "without rewriting commits")
	state, stateErr = loadLandState(gitDir)
	assert.NoError(t, stateErr)
	assert.Nil(t, state)
}

func TestRunLand_ResumesFromJournalAfterUnstack(t *testing.T) {
	gitDir := t.TempDir()
	state := &landState{
		Version:     landStateVersion,
		StackNumber: 79,
		Trunk:       "main",
		Remote:      "origin",
		Unstacked:   true,
		PRs:         []landPRState{{Number: 301, Branch: "b1", HeadSHA: "h1"}, {Number: 302, Branch: "b2", HeadSHA: "h2"}},
		Completed:   map[int]bool{301: true},
	}
	require.NoError(t, saveLandState(gitDir, state))
	refs := map[string]string{"main": "h1", "origin/main": "h1", "origin/b2": "h2"}
	pushed := false
	restore := git.SetOps(&git.MockOps{
		GitDirFn:        func() (string, error) { return gitDir, nil },
		CurrentBranchFn: func() (string, error) { return "topic", nil },
		BranchExistsFn:  func(name string) bool { return name == "main" },
		FetchBranchesFn: func(string, []string) error { return nil },
		RevParseFn:      func(ref string) (string, error) { return refs[ref], nil },
		IsAncestorFn:    func(ancestor, descendant string) (bool, error) { return landAncestor(ancestor, descendant), nil },
		UpdateBranchRefFn: func(branch, sha string) error {
			refs[branch] = sha
			return nil
		},
		PushFn: func(string, []string, bool, bool) error {
			pushed = true
			refs["origin/main"] = refs["main"]
			return nil
		},
	})
	defer restore()

	cfg, outR, errR := config.NewTestConfig()
	cfg.GitHubClientOverride = &github.MockClient{
		FindPRByNumberFn: func(number int) (*github.PullRequest, error) {
			merged := pushed
			return &github.PullRequest{
				Number:      number,
				State:       map[bool]string{true: "MERGED", false: "OPEN"}[merged],
				Merged:      merged,
				HeadRefName: "b2",
				BaseRefName: "b1",
			}, nil
		},
		UnstackFn: func(int) (*github.RemoteStack, bool, error) {
			t.Fatal("resume must not unstack a second time")
			return nil, false, nil
		},
	}

	err := runLand(cfg, &landOptions{remote: "origin", yes: true, maxPolls: 1}, nil)
	output := collectOutput(cfg, outR, errR)

	require.NoError(t, err)
	assert.True(t, pushed)
	assert.Contains(t, output, "without rewriting commits")
	remaining, loadErr := loadLandState(gitDir)
	assert.NoError(t, loadErr)
	assert.Nil(t, remaining)
}

func landAncestor(ancestor, descendant string) bool {
	if ancestor == descendant {
		return true
	}
	return (ancestor == "t0" && descendant == "h1") ||
		(ancestor == "t0" && descendant == "h2") ||
		(ancestor == "h1" && descendant == "h2")
}

func containsLandBase(updates []struct {
	number int
	base   string
}, number int, base string) bool {
	for _, update := range updates {
		if update.number == number && update.base == base {
			return true
		}
	}
	return false
}

func TestValidateLandPR_RejectsLockedStates(t *testing.T) {
	cfg, outR, errR := config.NewTestConfig()
	pr := &github.PullRequest{
		Number:      400,
		State:       "OPEN",
		HeadRefName: "b1",
		BaseRefName: "main",
		AutoMergeRequest: &github.AutoMergeRequest{
			EnabledAt: "now",
		},
	}
	err := validateLandPR(cfg, pr, landPRState{Number: 400, Branch: "b1", HeadSHA: "h1"})
	output := collectOutput(cfg, outR, errR)

	assert.ErrorIs(t, err, ErrInvalidArgs)
	assert.Contains(t, output, "auto-merge enabled")
}

func TestResolveLandStack_InvalidArgument(t *testing.T) {
	cfg, outR, errR := config.NewTestConfig()
	_, err := resolveLandStack(cfg, &github.MockClient{}, []string{"not-a-number"})
	output := collectOutput(cfg, outR, errR)

	assert.ErrorIs(t, err, ErrInvalidArgs)
	assert.Contains(t, output, "expected a stack number")
}

func TestLandStateValidation(t *testing.T) {
	err := validateLandState(&landState{Version: landStateVersion, StackNumber: 1, Trunk: "main", Remote: "origin", PRs: []landPRState{{Number: 1, Branch: "b1", HeadSHA: "h1"}}})
	assert.NoError(t, err)

	err = validateLandState(&landState{Version: landStateVersion, StackNumber: 1, Trunk: "main", Remote: "origin", PRs: []landPRState{{Number: 1, Branch: "b1", HeadSHA: "h1"}, {Number: 1, Branch: "b2", HeadSHA: "h2"}}})
	assert.Error(t, err)
	assert.False(t, errors.Is(err, ErrInvalidArgs))
}
