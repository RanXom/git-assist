// Package publish performs local git mutations (branch, stage exact paths,
// commit, push) and optional GitHub REST draft-PR creation.
package publish

import (
	"context"
	"fmt"
	"strings"

	"git-assist/internal/gitutil"
)

// Git wraps git subprocess operations for one repository.
type Git struct {
	Dir    string
	Remote string // default "origin"
}

func (g *Git) remote() string {
	if g.Remote == "" {
		return "origin"
	}
	return g.Remote
}

func (g *Git) run(ctx context.Context, args ...string) (gitutil.Result, error) {
	return gitutil.Run(ctx, g.Dir, args...)
}

// HeadSHA returns the full SHA of HEAD.
func (g *Git) HeadSHA(ctx context.Context) (string, error) {
	res, err := g.run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", gitutil.Failure([]string{"rev-parse", "HEAD"}, res)
	}
	return strings.TrimSpace(res.Stdout), nil
}

// BranchExists reports whether a local branch with this name exists.
func (g *Git) BranchExists(ctx context.Context, name string) (bool, error) {
	res, err := g.run(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+name)
	if err != nil {
		return false, err
	}
	switch res.ExitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, gitutil.Failure([]string{"show-ref", "--verify", name}, res)
	}
}

// CheckoutNewBranch creates and switches to a new branch at HEAD.
func (g *Git) CheckoutNewBranch(ctx context.Context, name string) error {
	res, err := g.run(ctx, "checkout", "-b", name)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return gitutil.Failure([]string{"checkout", "-b", name}, res)
	}
	return nil
}

// StagePaths stages exactly the given repo-relative paths (including deletions
// and additions). It never stages anything else.
func (g *Git) StagePaths(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("stage paths: no paths given")
	}
	args := append([]string{"add", "-A", "--"}, paths...)
	res, err := g.run(ctx, args...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return gitutil.Failure([]string{"add", "-A", "--", "<paths>"}, res)
	}
	return nil
}

// StagedPaths lists the currently staged paths (index vs HEAD).
func (g *Git) StagedPaths(ctx context.Context) ([]string, error) {
	res, err := g.run(ctx, "diff", "--cached", "--name-only", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, gitutil.Failure([]string{"diff", "--cached", "--name-only"}, res)
	}
	return splitNul(res.Stdout), nil
}

// Commit creates a commit from the current index with the given message and
// returns the new commit SHA.
func (g *Git) Commit(ctx context.Context, message string) (string, error) {
	res, err := g.run(ctx, "commit", "-m", message)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", gitutil.Failure([]string{"commit"}, res)
	}
	return g.HeadSHA(ctx)
}

// Push pushes branch to the configured remote, setting upstream.
func (g *Git) Push(ctx context.Context, branch string) error {
	res, err := g.run(ctx, "push", "-u", g.remote(), branch)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return gitutil.Failure([]string{"push", g.remote(), branch}, res)
	}
	return nil
}

// PushHeadToBranch pushes HEAD to refs/heads/<remoteBranch> on remote without
// force. Used by autopilot to mirror protected branches to autosave/* instead
// of pushing to them directly.
func (g *Git) PushHeadToBranch(ctx context.Context, remote, remoteBranch string) error {
	if remote == "" {
		remote = g.remote()
	}
	refspec := "HEAD:refs/heads/" + remoteBranch
	res, err := g.run(ctx, "push", remote, refspec)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return gitutil.Failure([]string{"push", remote, refspec}, res)
	}
	return nil
}

// RemoteURL returns the fetch URL of a remote.
func (g *Git) RemoteURL(ctx context.Context, remote string) (string, error) {
	if remote == "" {
		remote = g.remote()
	}
	res, err := g.run(ctx, "remote", "get-url", remote)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", gitutil.Failure([]string{"remote", "get-url", remote}, res)
	}
	return strings.TrimSpace(res.Stdout), nil
}

func splitNul(s string) []string {
	parts := strings.Split(s, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
