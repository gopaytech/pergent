package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gopaytech/pergent/internal/actor"
)

// actorRunDeps are the parts of `pergent actor-run` a test replaces. A nil
// field is the real one.
type actorRunDeps struct {
	Getenv     func(string) string
	Environ    func() []string
	Stderr     io.Writer
	Executable func() (string, error)
	HTTP       *http.Client
	Sleep      func(time.Duration)
	// DefaultNameFile replaces the default name file path. Empty means the real one.
	DefaultNameFile string
}

// defaultNameFile is where the actor name is written inside an actor.
const defaultNameFile = "/run/pergent/actor/actor-name"

const actorRunUsage = "usage: pergent actor-run --base-url <http(s) URL> [--name-file <path>]"

// actorRunMain runs `pergent actor-run` and exits with its exit code.
func actorRunMain(args []string) {
	os.Exit(runActorRun(context.Background(), args, actorRunDeps{}))
}

// parseActorRun parses the flags. A non-empty usageErr means the flags are
// not valid.
func parseActorRun(args []string) (baseURL, nameFile string, usageErr string) {
	fs := flag.NewFlagSet("actor-run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&baseURL, "base-url", "", "")
	fs.StringVar(&nameFile, "name-file", "", "")
	if err := fs.Parse(args); err != nil {
		return "", "", err.Error()
	}
	if fs.NArg() > 0 {
		return "", "", "unexpected argument " + fs.Arg(0)
	}
	if baseURL == "" {
		return "", "", "--base-url is required"
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", "", "--base-url must be an http or https URL with a host and no user info"
	}
	return baseURL, nameFile, ""
}

func runActorRun(ctx context.Context, args []string, d actorRunDeps) int {
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.Environ == nil {
		d.Environ = os.Environ
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	if d.Executable == nil {
		d.Executable = os.Executable
	}
	usage := func(msg string) int {
		fmt.Fprintf(d.Stderr, "actor-run: %s\n%s\n", msg, actorRunUsage)
		return 2
	}

	baseURL, nameFile, msg := parseActorRun(args)
	if msg != "" {
		return usage(msg)
	}
	if nameFile == "" {
		nameFile = defaultNameFile
		if d.DefaultNameFile != "" {
			nameFile = d.DefaultNameFile
		}
	}
	raw, err := os.ReadFile(nameFile)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return usage(fmt.Sprintf("cannot read %s: %v", nameFile, err))
	}
	name := strings.TrimSpace(string(raw))
	if name == "" {
		return usage("the name file is empty")
	}
	token := d.Getenv("PERGENT_RESULT_TOKEN")
	if token == "" {
		return usage("PERGENT_RESULT_TOKEN is not set")
	}

	scrub := func(s string) string { return strings.ReplaceAll(s, token, "[redacted]") }
	logf := func(format string, a ...any) {
		fmt.Fprintln(d.Stderr, scrub("actor-run: "+fmt.Sprintf(format, a...)))
	}
	client := &actor.Client{BaseURL: baseURL, Name: name, Token: token, HTTP: d.HTTP, Sleep: d.Sleep}
	sleep := d.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	// post returns the wait the server asks for and whether the status was
	// delivered. A failed post never changes an exit code by itself.
	post := func(step string, code int, tail *actor.Tail) (wait int, ok bool) {
		wait, err := client.PostStatus(ctx, actor.Status{Step: step, ExitCode: code, LogTail: tail.String()})
		if err != nil {
			logf("could not post the %s status: %v", step, err)
			return 0, false
		}
		return wait, true
	}
	stderr := actor.BestEffort(d.Stderr)

	// setupFail posts a setup failure and returns the setup exit code.
	setupFail := func(err error) int {
		logf("setup failed: %v", err)
		tail := actor.NewTail(actor.TailBytes)
		fmt.Fprintln(tail, scrub(err.Error()))
		post(actor.StepBundle, actor.ExitSetup, tail)
		return actor.ExitSetup
	}

	b, err := client.Bundle(ctx)
	if err != nil {
		return setupFail(err)
	}
	if err := actor.CheckArgs(b); err != nil {
		return setupFail(err)
	}
	if err := actor.CheckPaths(b); err != nil {
		return setupFail(err)
	}
	if err := actor.WriteFiles(b.Files); err != nil {
		return setupFail(err)
	}
	for _, dl := range b.Downloads {
		data, err := client.Download(ctx, dl)
		if errors.Is(err, actor.ErrNoResult) {
			logf("no result for %s; going on", dl.Path)
			continue
		}
		if err != nil {
			if dl.Optional {
				logf("optional download for %s skipped: %v", dl.Path, err)
				continue
			}
			return setupFail(err)
		}
		if err := actor.WriteFiles([]actor.File{{Path: dl.Path, Data: data}}); err != nil {
			return setupFail(err)
		}
	}

	procEnv := d.Environ()
	env := actor.MergeEnv(procEnv, b.Env)

	if b.Checkout != nil {
		tail := actor.NewTail(actor.TailBytes)
		code, err := actor.RunCheckout(ctx, *b.Checkout, procEnv, io.MultiWriter(tail, stderr))
		if err != nil {
			return setupFail(err)
		}
		wait, ok := post(actor.StepCheckout, code, tail)
		if code != 0 {
			return exitCodeFor(code)
		}
		if !ok {
			// The server removes the git credential when it gets this status.
			// Without it the agent would run with the credential still active.
			logf("checkout status not delivered; not running the agent")
			return actor.ExitSetup
		}
		if wait > 0 {
			sleep(time.Duration(wait) * time.Second)
		}
	}

	exe, err := d.Executable()
	tail := actor.NewTail(actor.TailBytes)
	var code int
	if err == nil {
		code, err = actor.RunInner(ctx, exe, b.Args, env, io.MultiWriter(tail, stderr))
	}
	if err != nil {
		logf("cannot run the inner command: %v", err)
		fmt.Fprintln(tail, scrub(err.Error()))
		post(actor.StepExit, actor.ExitSetup, tail)
		return actor.ExitSetup
	}
	post(actor.StepExit, code, tail)
	return exitCodeFor(code)
}

// exitCodeFor maps a child's exit code to the process exit code. A child
// killed by a signal has a negative code; the process exits 1.
func exitCodeFor(code int) int {
	if code < 0 {
		return 1
	}
	return code
}
