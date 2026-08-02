package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/prompter"
	"github.com/github/gh-stack/internal/config"
	"github.com/github/gh-stack/internal/git"
	"github.com/github/gh-stack/internal/github"
	"github.com/github/gh-stack/internal/modify"
	"github.com/github/gh-stack/internal/stack"
	"github.com/spf13/cobra"
)

const landStateVersion = 1

// landOptions controls the non-rewriting landing workflow. pollInterval and
// maxPolls are intentionally private test hooks, like the merge command's
// polling options.
type landOptions struct {
	remote string
	yes    bool

	pollInterval time.Duration
	maxPolls     int
}

// landPRState is the immutable part of a PR that the command needs after the
// remote stack has been dissolved. Keeping the expected head SHA is important:
// a retry must not silently land a branch that was force-pushed meanwhile.
type landPRState struct {
	Number  int    `json:"number"`
	Branch  string `json:"branch"`
	HeadSHA string `json:"headSha"`
	URL     string `json:"url,omitempty"`
}

// landState is a resumable journal. It is stored outside the repository in
// .git, and is removed only after every PR has been observed as merged.
type landState struct {
	Version     int           `json:"version"`
	StackID     int           `json:"stackId,omitempty"`
	StackNumber int           `json:"stackNumber"`
	Trunk       string        `json:"trunk"`
	Remote      string        `json:"remote"`
	Unstacked   bool          `json:"unstacked"`
	PRs         []landPRState `json:"pullRequests"`
	Completed   map[int]bool  `json:"completed"`
}

// LandCmd builds the `gh stack land` command.
func LandCmd(cfg *config.Config) *cobra.Command {
	opts := &landOptions{}

	cmd := &cobra.Command{
		Use:   "land [<stack-number>]",
		Short: "Land a stack by fast-forwarding the trunk",
		Long: `Land a stack one pull request at a time without rewriting commits.

The command first validates that every PR head is already a fast-forward
descendant of the trunk, then dissolves the GitHub stack. It retargets each PR
to the trunk, advances the trunk ref to that PR's existing head, and pushes the
trunk with a normal non-force push. No checkout, rebase, merge commit, or new
commit is created, so existing signed commit SHAs are preserved.

This is deliberately not atomic: the command records progress in
.git/gh-stack-land and can be rerun after a push, API, or network failure. The
user must have permission to push directly to the protected trunk branch.

With no argument, the active local stack is used. Pass a stack number to land a
stack that is not checked out locally. Use --yes for non-interactive use.

Preflight failures leave the stack untouched. After unstacking begins, the
journal is retained until all PRs have been observed as merged.`,
		Example: `  # Land the active stack without prompting
  $ gh stack land --yes

  # Land a remote stack by number
  $ gh stack land 7 --yes

  # Use a specific push remote
  $ gh stack land --remote origin --yes`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLand(cfg, opts, args)
		},
	}

	cmd.Flags().StringVar(&opts.remote, "remote", "", "Remote to fetch from and push to (defaults to auto-detected remote)")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Land without prompting for confirmation")

	return cmd
}

func runLand(cfg *config.Config, opts *landOptions, args []string) error {
	gitDir, err := git.GitDir()
	if err != nil {
		cfg.Errorf("not a git repository")
		return ErrNotInStack
	}

	if err := modify.CheckStateGuard(gitDir); err != nil {
		cfg.Errorf("%s", err)
		return ErrModifyRecovery
	}
	if git.IsRebaseInProgress() {
		cfg.Errorf("a rebase is already in progress; continue or abort it before landing")
		return ErrRebaseActive
	}
	if git.IsCherryPickInProgress() {
		cfg.Errorf("a cherry-pick is already in progress; continue or abort it before landing")
		return ErrInvalidArgs
	}

	changed, err := git.HasUncommittedChanges()
	if err != nil {
		cfg.Errorf("failed to check the working tree: %s", err)
		return ErrSilent
	}
	if changed {
		cfg.Errorf("the working tree must be clean before landing a stack")
		return ErrInvalidArgs
	}

	client, err := cfg.GitHubClient()
	if err != nil {
		cfg.Errorf("failed to create GitHub client: %s", err)
		return ErrAPIFailure
	}

	state, err := loadLandState(gitDir)
	if err != nil {
		cfg.Errorf("failed to load land journal: %s", err)
		return ErrSilent
	}

	var remoteStack *github.RemoteStack
	if state == nil {
		remoteStack, err = resolveLandStack(cfg, client, args)
		if err != nil {
			return err
		}
	}

	currentBranch, err := git.CurrentBranch()
	if err != nil {
		cfg.Errorf("failed to get current branch: %s", err)
		return ErrNotInStack
	}

	remote := opts.remote
	if remote == "" && state != nil {
		remote = state.Remote
	}
	if remote == "" {
		remote, err = pickRemote(cfg, currentBranch, opts.remote)
		if err != nil {
			if !errors.Is(err, errInterrupt) {
				cfg.Errorf("%s", err)
			}
			return ErrSilent
		}
	}

	if state == nil {
		state, err = newLandState(remoteStack, remote)
		if err != nil {
			cfg.Errorf("cannot land this stack: %s", err)
			return ErrInvalidArgs
		}
	} else if state.Remote != remote {
		cfg.Errorf("land journal uses remote %q, but %q was selected", state.Remote, remote)
		cfg.Printf("Resume with `%s` or remove the journal only after verifying the remote state", cfg.ColorCyan("--remote "+state.Remote))
		return ErrInvalidArgs
	}

	if err := validateLandState(state); err != nil {
		cfg.Errorf("invalid land journal: %s", err)
		return ErrInvalidArgs
	}

	if err := preflightLand(cfg, client, state, remote); err != nil {
		return err
	}

	if !opts.yes {
		if !cfg.IsInteractive() {
			cfg.Errorf("landing requires confirmation; pass %s in non-interactive mode", cfg.ColorCyan("--yes"))
			return ErrInvalidArgs
		}
		confirmed, err := confirmLand(cfg, state)
		if err != nil {
			if errors.Is(err, errInterrupt) {
				return ErrSilent
			}
			cfg.Errorf("confirmation failed: %s", err)
			return ErrSilent
		}
		if !confirmed {
			cfg.Infof("Cancelled operation, nothing was changed")
			return ErrSilent
		}
	}

	// Persist before the destructive remote unstack. If the process exits after
	// this point, the journal is enough to resume without the remote stack.
	if err := saveLandState(gitDir, state); err != nil {
		cfg.Errorf("failed to save land journal: %s", err)
		return ErrSilent
	}

	if !state.Unstacked {
		_, dissolved, err := client.Unstack(state.StackNumber)
		if err != nil {
			if isNotFound(err) {
				cfg.Warningf("stack #%d is already absent on GitHub; continuing", state.StackNumber)
			} else {
				cfg.Errorf("failed to unstack stack #%d: %s", state.StackNumber, err)
				return ErrAPIFailure
			}
		} else if !dissolved {
			cfg.Errorf("GitHub did not dissolve stack #%d; queued or auto-merge PRs must be unlocked first", state.StackNumber)
			return ErrInvalidArgs
		} else {
			cfg.Successf("Unstacked stack #%d", state.StackNumber)
		}
		state.Unstacked = true
		if err := saveLandState(gitDir, state); err != nil {
			cfg.Errorf("stack was unstacked, but the land journal could not be updated: %s", err)
			return ErrSilent
		}
	}

	for _, pr := range state.PRs {
		if state.Completed[pr.Number] {
			continue
		}
		if err := landOnePR(cfg, client, gitDir, state, pr, currentBranch, opts); err != nil {
			return err
		}
	}

	if err := removeLocalLandStack(cfg, gitDir, state); err != nil {
		return err
	}
	if err := clearLandState(gitDir); err != nil {
		cfg.Errorf("all PRs were landed, but the land journal could not be removed: %s", err)
		return ErrSilent
	}
	cfg.Successf("Landed %d pull requests into %s without rewriting commits", len(state.PRs), state.Trunk)
	return nil
}

func resolveLandStack(cfg *config.Config, client github.ClientOps, args []string) (*github.RemoteStack, error) {
	if len(args) == 0 {
		return resolveActiveRemoteStack(cfg, client)
	}

	n, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil || n <= 0 {
		cfg.Errorf("invalid argument %q: expected a stack number", args[0])
		return nil, ErrInvalidArgs
	}
	rs, err := client.GetStack(n)
	if err != nil {
		if isNotFound(err) {
			warnStacksUnavailable(cfg)
			return nil, ErrStacksUnavailable
		}
		cfg.Errorf("failed to fetch stack #%d: %s", n, err)
		return nil, ErrAPIFailure
	}
	if rs == nil || rs.Number == 0 {
		cfg.Errorf("stack #%d was not found", n)
		return nil, ErrNotInStack
	}
	return rs, nil
}

func newLandState(rs *github.RemoteStack, remote string) (*landState, error) {
	if rs == nil || rs.Number == 0 {
		return nil, errors.New("the remote stack has no stack number")
	}
	if rs.Base.Ref == "" {
		return nil, errors.New("the remote stack has no trunk branch")
	}
	if len(rs.PRDetails) == 0 {
		return nil, errors.New("the remote stack has no pull request details")
	}

	state := &landState{
		Version:     landStateVersion,
		StackID:     rs.ID,
		StackNumber: rs.Number,
		Trunk:       rs.Base.Ref,
		Remote:      remote,
		PRs:         make([]landPRState, 0, len(rs.PRDetails)),
		Completed:   make(map[int]bool),
	}
	for _, pr := range rs.PRDetails {
		if pr.Number <= 0 || pr.Head.Ref == "" || pr.Head.Sha == "" {
			return nil, fmt.Errorf("pull request #%d has incomplete head metadata", pr.Number)
		}
		state.PRs = append(state.PRs, landPRState{
			Number:  pr.Number,
			Branch:  pr.Head.Ref,
			HeadSHA: pr.Head.Sha,
		})
	}
	return state, nil
}

func validateLandState(state *landState) error {
	if state == nil {
		return errors.New("journal is empty")
	}
	if state.Version != landStateVersion {
		return fmt.Errorf("unsupported journal version %d", state.Version)
	}
	if state.StackNumber <= 0 || state.Trunk == "" || state.Remote == "" {
		return errors.New("missing stack number, trunk, or remote")
	}
	if len(state.PRs) == 0 {
		return errors.New("journal contains no pull requests")
	}
	if state.Completed == nil {
		state.Completed = make(map[int]bool)
	}
	seen := make(map[int]bool, len(state.PRs))
	for _, pr := range state.PRs {
		if pr.Number <= 0 || pr.Branch == "" || pr.HeadSHA == "" {
			return fmt.Errorf("pull request #%d has incomplete journal metadata", pr.Number)
		}
		if seen[pr.Number] {
			return fmt.Errorf("pull request #%d appears more than once", pr.Number)
		}
		seen[pr.Number] = true
	}
	return nil
}

func preflightLand(cfg *config.Config, client github.ClientOps, state *landState, remote string) error {
	if err := ensureLocalTrunk(cfg, state.Trunk, remote); err != nil {
		return ErrSilent
	}

	branches := []string{state.Trunk}
	for _, pr := range state.PRs {
		if !state.Completed[pr.Number] {
			branches = appendUniqueString(branches, pr.Branch)
		}
	}
	if err := git.FetchBranches(remote, branches); err != nil {
		cfg.Errorf("failed to fetch stack branches from %s: %s", remote, err)
		return ErrSilent
	}

	trunkRef := remote + "/" + state.Trunk
	trunkSHA, err := git.RevParse(trunkRef)
	if err != nil {
		cfg.Errorf("could not resolve fetched trunk %s: %s", trunkRef, err)
		return ErrSilent
	}
	localTrunkSHA, err := git.RevParse(state.Trunk)
	if err != nil {
		cfg.Errorf("could not resolve local trunk %s: %s", state.Trunk, err)
		return ErrSilent
	}
	localAheadOfRemote := false
	if localTrunkSHA != trunkSHA {
		ok, ancErr := git.IsAncestor(localTrunkSHA, trunkSHA)
		if ancErr == nil && ok {
			// The local trunk is behind the fetched remote and will be
			// fast-forwarded as each PR is landed.
		} else {
			remoteContainsLocal, remoteErr := git.IsAncestor(trunkSHA, localTrunkSHA)
			if remoteErr != nil || !remoteContainsLocal {
				cfg.Errorf("local trunk %s has diverged from %s; refusing to land", state.Trunk, trunkRef)
				return ErrInvalidArgs
			}
			// A previous non-force push may have failed after the local ref
			// moved. It is safe to retry only if this local tip belongs to
			// the next pending PR, which is checked after PR heads are read.
			localAheadOfRemote = true
		}
	}

	var pending []landPRState
	for _, expected := range state.PRs {
		if state.Completed[expected.Number] {
			continue
		}
		pr, err := client.FindPRByNumber(expected.Number)
		if err != nil {
			cfg.Errorf("failed to inspect pull request #%d: %s", expected.Number, err)
			return ErrAPIFailure
		}
		if pr == nil {
			cfg.Errorf("pull request #%d was not found", expected.Number)
			return ErrNotInStack
		}
		if isLandPRMerged(pr) {
			state.Completed[expected.Number] = true
			continue
		}
		if err := validateLandPR(cfg, pr, expected); err != nil {
			return err
		}
		headSHA, err := git.RevParse(remote + "/" + expected.Branch)
		if err != nil {
			cfg.Errorf("could not resolve pull request #%d branch %s: %s", expected.Number, expected.Branch, err)
			return ErrSilent
		}
		if headSHA != expected.HeadSHA {
			cfg.Errorf("pull request #%d changed after the stack was read; expected head %s, found %s", expected.Number, shortMergeSHA(expected.HeadSHA), shortMergeSHA(headSHA))
			return ErrInvalidArgs
		}
		pending = append(pending, expected)
	}

	for _, expected := range state.PRs {
		if !state.Completed[expected.Number] {
			continue
		}
		ok, ancErr := git.IsAncestor(expected.HeadSHA, trunkSHA)
		if ancErr != nil || !ok {
			cfg.Errorf("completed pull request #%d is not contained in remote trunk; refusing to continue", expected.Number)
			return ErrInvalidArgs
		}
	}
	if localAheadOfRemote && len(pending) > 0 {
		ok, ancErr := git.IsAncestor(localTrunkSHA, pending[0].HeadSHA)
		if ancErr != nil || !ok {
			cfg.Errorf("local trunk is ahead of remote but is not contained in the next pending pull request; refusing to overwrite it")
			return ErrInvalidArgs
		}
	}

	previous := trunkSHA
	for _, expected := range pending {
		ok, ancErr := git.IsAncestor(previous, expected.HeadSHA)
		if ancErr != nil {
			cfg.Errorf("could not verify fast-forward ancestry for pull request #%d: %s", expected.Number, ancErr)
			return ErrSilent
		}
		if !ok {
			cfg.Errorf("pull request #%d is not a fast-forward descendant of %s; refusing to rewrite signed commits", expected.Number, state.Trunk)
			return ErrInvalidArgs
		}
		previous = expected.HeadSHA
	}

	cfg.Successf("Preflight passed for %d pull requests; no commits will be rewritten", len(pending))
	return nil
}

func validateLandPR(cfg *config.Config, pr *github.PullRequest, expected landPRState) error {
	if pr.IsDraft {
		cfg.Errorf("pull request #%d is a draft; mark it ready before landing", expected.Number)
		return ErrInvalidArgs
	}
	if pr.IsQueued() {
		cfg.Errorf("pull request #%d is in a merge queue; remove it from the queue before landing", expected.Number)
		return ErrInvalidArgs
	}
	if pr.IsAutoMergeEnabled() {
		cfg.Errorf("pull request #%d has auto-merge enabled; disable it before landing", expected.Number)
		return ErrInvalidArgs
	}
	if !strings.EqualFold(pr.State, "OPEN") {
		cfg.Errorf("pull request #%d is %s, not open", expected.Number, strings.ToLower(pr.State))
		return ErrInvalidArgs
	}
	if pr.HeadRefName != expected.Branch {
		cfg.Errorf("pull request #%d head changed from %s to %s", expected.Number, expected.Branch, pr.HeadRefName)
		return ErrInvalidArgs
	}
	return nil
}

func landOnePR(cfg *config.Config, client github.ClientOps, gitDir string, state *landState, expected landPRState, currentBranch string, opts *landOptions) error {
	pr, err := client.FindPRByNumber(expected.Number)
	if err != nil {
		cfg.Errorf("failed to inspect pull request #%d: %s", expected.Number, err)
		return ErrAPIFailure
	}
	if pr == nil {
		cfg.Errorf("pull request #%d was not found", expected.Number)
		return ErrNotInStack
	}
	if isLandPRMerged(pr) {
		return markLandPRCompleted(cfg, gitDir, state, expected.Number)
	}
	if err := validateLandPR(cfg, pr, expected); err != nil {
		return err
	}

	if pr.BaseRefName != state.Trunk {
		cfg.Printf("Retargeting #%d from %s to %s", expected.Number, pr.BaseRefName, state.Trunk)
		if err := client.UpdatePRBase(expected.Number, state.Trunk); err != nil {
			cfg.Errorf("failed to retarget pull request #%d to %s: %s", expected.Number, state.Trunk, err)
			return ErrAPIFailure
		}
	}

	if err := git.FetchBranches(state.Remote, []string{state.Trunk, expected.Branch}); err != nil {
		cfg.Errorf("failed to refresh trunk and pull request #%d: %s", expected.Number, err)
		return ErrSilent
	}
	trunkRef := state.Remote + "/" + state.Trunk
	trunkSHA, err := git.RevParse(trunkRef)
	if err != nil {
		cfg.Errorf("could not resolve remote trunk %s: %s", trunkRef, err)
		return ErrSilent
	}
	headRef := state.Remote + "/" + expected.Branch
	headSHA, err := git.RevParse(headRef)
	if err != nil {
		cfg.Errorf("could not resolve pull request #%d branch %s: %s", expected.Number, expected.Branch, err)
		return ErrSilent
	}
	if headSHA != expected.HeadSHA {
		cfg.Errorf("pull request #%d changed after preflight; expected head %s, found %s", expected.Number, shortMergeSHA(expected.HeadSHA), shortMergeSHA(headSHA))
		return ErrInvalidArgs
	}
	ok, err := git.IsAncestor(trunkSHA, headSHA)
	if err != nil {
		cfg.Errorf("could not verify pull request #%d ancestry: %s", expected.Number, err)
		return ErrSilent
	}
	if !ok {
		cfg.Errorf("pull request #%d is no longer a fast-forward descendant of %s; refusing to rewrite signed commits", expected.Number, state.Trunk)
		return ErrInvalidArgs
	}

	if err := advanceLocalTrunk(cfg, state.Trunk, state.Remote, headRef, trunkSHA, headSHA, currentBranch); err != nil {
		return err
	}
	if err := git.Push(state.Remote, []string{state.Trunk}, false, false); err != nil {
		cfg.Errorf("failed to push %s to %s: %s", state.Trunk, state.Remote, err)
		return ErrSilent
	}
	cfg.Successf("Pushed %s to %s for pull request #%d", shortMergeSHA(headSHA), state.Trunk, expected.Number)

	if err := waitForLandMerge(cfg, client, expected.Number, opts); err != nil {
		return err
	}
	return markLandPRCompleted(cfg, gitDir, state, expected.Number)
}

func advanceLocalTrunk(cfg *config.Config, trunk, remote, headRef, remoteTrunkSHA, headSHA, currentBranch string) error {
	localSHA, err := git.RevParse(trunk)
	if err != nil {
		cfg.Errorf("could not resolve local trunk %s: %s", trunk, err)
		return ErrSilent
	}
	if localSHA != remoteTrunkSHA {
		ok, ancErr := git.IsAncestor(localSHA, remoteTrunkSHA)
		if ancErr == nil && ok {
			if currentBranch == trunk {
				if err := git.MergeFF(remote + "/" + trunk); err != nil {
					cfg.Errorf("failed to fast-forward local trunk %s: %s", trunk, err)
					return ErrSilent
				}
			} else if err := git.UpdateBranchRef(trunk, remoteTrunkSHA); err != nil {
				cfg.Errorf("failed to fast-forward local trunk %s: %s", trunk, err)
				return ErrSilent
			}
		} else {
			// The local ref may be ahead when a prior push failed after the
			// ref was moved. The caller already verified that it is contained
			// in the current PR head, so leave it in place and retry the push.
			remoteContainsLocal, remoteErr := git.IsAncestor(remoteTrunkSHA, localSHA)
			localContainsHead, headErr := git.IsAncestor(localSHA, headSHA)
			if remoteErr != nil || headErr != nil || !remoteContainsLocal || !localContainsHead {
				cfg.Errorf("local trunk %s diverged from remote; refusing to overwrite it", trunk)
				return ErrInvalidArgs
			}
		}
	}

	if currentBranch == trunk {
		if err := git.MergeFF(headRef); err != nil {
			cfg.Errorf("failed to advance local trunk %s to %s: %s", trunk, shortMergeSHA(headSHA), err)
			return ErrSilent
		}
	} else if err := git.UpdateBranchRef(trunk, headSHA); err != nil {
		cfg.Errorf("failed to advance local trunk %s to %s: %s", trunk, shortMergeSHA(headSHA), err)
		return ErrSilent
	}
	return nil
}

func waitForLandMerge(cfg *config.Config, client github.ClientOps, number int, opts *landOptions) error {
	maxPolls := opts.maxPolls
	if maxPolls <= 0 {
		maxPolls = 60
	}
	for i := 0; i < maxPolls; i++ {
		pr, err := client.FindPRByNumber(number)
		if err != nil {
			cfg.Errorf("failed to verify whether pull request #%d merged: %s", number, err)
			return ErrAPIFailure
		}
		if pr != nil && isLandPRMerged(pr) {
			cfg.Successf("Pull request #%d is merged", number)
			return nil
		}
		if pr != nil && strings.EqualFold(pr.State, "CLOSED") {
			cfg.Errorf("pull request #%d closed without being merged", number)
			return ErrAPIFailure
		}
		if i+1 < maxPolls && opts.pollInterval > 0 {
			time.Sleep(opts.pollInterval)
		}
	}
	cfg.Errorf("timed out waiting for pull request #%d to be marked merged", number)
	return ErrAPIFailure
}

func isLandPRMerged(pr *github.PullRequest) bool {
	return pr != nil && (pr.Merged || strings.EqualFold(pr.State, "MERGED"))
}

func markLandPRCompleted(cfg *config.Config, gitDir string, state *landState, number int) error {
	state.Completed[number] = true
	if err := saveLandState(gitDir, state); err != nil {
		cfg.Errorf("pull request #%d is merged, but the land journal could not be updated: %s", number, err)
		return ErrSilent
	}
	return nil
}

func confirmLand(cfg *config.Config, state *landState) (bool, error) {
	prompt := fmt.Sprintf("Land %d pull requests into %s by fast-forwarding the trunk?", len(state.PRs), state.Trunk)
	if cfg.ConfirmFn != nil {
		return cfg.ConfirmFn(prompt, false)
	}
	return prompter.New(cfg.In, cfg.Out, cfg.Err).Confirm(prompt, false)
}

func landStatePath(gitDir string) string {
	return filepath.Join(gitDir, "gh-stack-land")
}

func loadLandState(gitDir string) (*landState, error) {
	data, err := os.ReadFile(landStatePath(gitDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state landState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func saveLandState(gitDir string, state *landState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	path := landStatePath(gitDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func clearLandState(gitDir string) error {
	err := os.Remove(landStatePath(gitDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func removeLocalLandStack(cfg *config.Config, gitDir string, state *landState) error {
	sf, err := stack.Load(gitDir)
	if err != nil {
		cfg.Errorf("failed to load local stack state: %s", err)
		return ErrNotInStack
	}
	for i := range sf.Stacks {
		s := &sf.Stacks[i]
		if s.Number != state.StackNumber && (state.StackID == 0 || s.ID != strconv.Itoa(state.StackID)) {
			continue
		}
		sf.RemoveStack(i)
		if err := stack.Save(gitDir, sf); err != nil {
			return handleSaveError(cfg, err)
		}
		cfg.Successf("Removed landed stack from local tracking")
		return nil
	}
	return nil
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
