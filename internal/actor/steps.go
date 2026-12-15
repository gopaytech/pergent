package actor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BestEffort wraps w so that a write error is ignored. Output collection must
// never stop because a log destination (such as stderr) is broken.
func BestEffort(w io.Writer) io.Writer { return bestEffort{w} }

type bestEffort struct{ w io.Writer }

func (b bestEffort) Write(p []byte) (int, error) {
	_, _ = b.w.Write(p)
	return len(p), nil
}

// CheckArgs refuses a bundle whose args do not start with "agent" or "scan".
func CheckArgs(b Bundle) error {
	if len(b.Args) == 0 || (b.Args[0] != "agent" && b.Args[0] != "scan") {
		return errors.New("bundle args must start with agent or scan")
	}
	return nil
}

// CheckPaths refuses a bundle whose Files or Downloads paths are not absolute
// and clean. It runs before anything is written.
func CheckPaths(b Bundle) error {
	for _, f := range b.Files {
		if err := checkPath(f.Path); err != nil {
			return err
		}
	}
	for _, d := range b.Downloads {
		if err := checkPath(d.Path); err != nil {
			return err
		}
	}
	return nil
}

func checkPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("path %q is not absolute and clean", p)
	}
	return nil
}

// WriteFiles creates each file and its parent directories. A mode of 0 means 0o644.
func WriteFiles(files []File) error {
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
			return fmt.Errorf("create directory for %q: %w", f.Path, err)
		}
		mode := fs.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(f.Path, f.Data, mode); err != nil {
			return fmt.Errorf("write %q: %w", f.Path, err)
		}
		// WriteFile applies the umask and keeps the mode of an old file.
		if err := os.Chmod(f.Path, mode); err != nil {
			return fmt.Errorf("chmod %q: %w", f.Path, err)
		}
	}
	return nil
}

// MergeEnv returns base plus each key of add that base does not already have.
// A key in base always wins: its value is a placeholder that a gateway swaps
// later, so replacing it would leak or break auth. Additions are sorted by key.
func MergeEnv(base []string, add map[string]string) []string {
	have := make(map[string]bool, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		have[k] = true
	}
	keys := make([]string, 0, len(add))
	for k := range add {
		if !have[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := append([]string(nil), base...)
	for _, k := range keys {
		out = append(out, k+"="+add[k])
	}
	return out
}

// RunCheckout runs the checkout script with "sh -ec" in c.Dir (created if
// missing). c.Env is merged into env with MergeEnv. Stdout and stderr go to out.
func RunCheckout(ctx context.Context, c Checkout, env []string, out io.Writer) (exitCode int, err error) {
	if c.Dir != "" {
		if err := os.MkdirAll(c.Dir, 0o755); err != nil {
			return 0, fmt.Errorf("create checkout dir: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, "sh", "-ec", c.Script)
	cmd.Dir = c.Dir
	cmd.Env = MergeEnv(env, c.Env)
	return run(cmd, out)
}

// RunInner runs the inner command. err is set only when the process could not
// start; a non-zero exit is returned as exitCode with a nil err. A failing out
// writer is the caller's concern: pass a writer that never fails.
func RunInner(ctx context.Context, exe string, args, env []string, out io.Writer) (exitCode int, err error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = env
	return run(cmd, out)
}

// waitDelay is how long to wait for output pipes after the process is gone. A
// grandchild that still holds a pipe must not block the run.
var waitDelay = 5 * time.Second

func run(cmd *exec.Cmd, out io.Writer) (int, error) {
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The process exited 0 but a child still held the pipe.
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}
