package worker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/driver"
)

func validID(s string) bool {
	return filepath.IsLocal(s) && s != "." && !strings.Contains(s, ":") && s == filepath.Base(s)
}
func git(ctx context.Context, cwd string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", cwd}, args...)...)
}
func CreateWorktree(ctx context.Context, cwd, id string) (string, error) {
	if !validID(id) {
		return "", errors.New("invalid worktree id")
	}
	root, err := git(ctx, cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(strings.TrimSuffix(string(root), "\n"), ".skid-worktrees", id)
	if b, err := git(ctx, cwd, "worktree", "add", "--detach", dir, "HEAD").CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree: %w: %s", err, b)
	}
	return dir, nil
}

const diffLimit = 512 << 10

type diffPrefix []byte

func (b *diffPrefix) Write(data []byte) (int, error) {
	*b = append(*b, data[:min(len(data), diffLimit+1-len(*b))]...)
	return len(data), nil
}
func readDiff(ctx context.Context, cwd string) (*pb.DiffPayload, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// An unborn branch has a working tree but no revision to diff against.
	info, err := git(ctx, cwd, "rev-parse", "--is-inside-work-tree", "--revs-only", "HEAD").Output()
	inside, revision, _ := strings.Cut(string(info), "\n")
	if err != nil || inside != "true" {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			err = ctx.Err()
		}
		return &pb.DiffPayload{}, err
	}
	branch, be := git(ctx, cwd, "branch", "--show-current").Output()
	status, se := git(ctx, cwd, "status", "--porcelain").Output()
	args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color"}, strings.Fields(revision)...)
	cmd := git(ctx, cwd, args...)
	var out diffPrefix
	cmd.Stdout = &out
	err = cmd.Run()
	return &pb.DiffPayload{IsGitRepo: true, Branch: strings.TrimSpace(string(branch)), StatusPorcelain: string(status),
		Truncated: len(out) > diffLimit, UnifiedDiff: strings.ToValidUTF8(string(out[:min(len(out), diffLimit)]), "")}, errors.Join(be, se, err)
}

var unsafeFilename = regexp.MustCompile("[^A-Za-z0-9._-]")

func stage(dir string, ord int, uploads []*pb.AttachmentUpload) ([]driver.StagedAttachment, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	var files []driver.StagedAttachment
	for i, u := range uploads {
		name, data := unsafeFilename.ReplaceAllString(filepath.Base(u.GetFilename()), ""), u.GetData()
		if !validID(name) {
			name = "file"
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%d-%.64s", ord, i, name))
		if rel, err := filepath.Rel(dir, path); err != nil || !validID(rel) {
			return nil, errors.New("attachment escapes session directory")
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		files = append(files, driver.StagedAttachment{Filename: u.GetFilename(), MimeType: u.GetMimeType(), HostPath: path,
			SizeBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
	}
	return files, nil
}
