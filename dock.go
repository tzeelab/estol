package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Docker runs the docker CLI, always with an explicit --context when one is set (the global context is never changed).
type Docker struct {
	Context   string
	Host      string          // DOCKER_HOST for estol's own docker calls only (never exported to the user's commands)
	Inherited string          // DOCKER_HOST of the environment, when nothing else selected a daemon (the docker CLI uses it as is; for messages)
	Stop      <-chan struct{} // when closed, running docker calls are killed (cleanup uses a copy without it)
}

// ctx gives a context that ends at the timeout or when Stop closes.
func (d Docker) ctx(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if d.Stop != nil {
		go func() {
			select {
			case <-d.Stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

func (d Docker) failed(ctx context.Context, timeout time.Duration, a []string, err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if ctx.Err() != nil {
		if d.Stop != nil {
			select {
			case <-d.Stop:
				return errInterrupted
			default:
			}
		}
		msg = "timed out after " + timeout.String()
	}
	return fmt.Errorf("%s", failureText(a[0], err, msg))
}

// failureText is "docker CMD: ERR: STDERR", without the dangling ": " when docker said nothing.
func failureText(cmd string, err error, msg string) string {
	if msg == "" {
		return fmt.Sprintf("docker %s: %v", cmd, err)
	}
	return fmt.Sprintf("docker %s: %v: %s", cmd, err, msg)
}

// Where names the daemon in messages.
func (d Docker) Where() string {
	switch {
	case d.Host != "":
		return "docker host " + d.Host
	case d.Context != "":
		return fmt.Sprintf("docker context %q", d.Context)
	case d.Inherited != "":
		return "docker host " + d.Inherited + " (from DOCKER_HOST)"
	}
	return "the current docker context"
}

// PullHint is the command that fetches an image into this daemon.
func (d Docker) PullHint(image string) string { return d.hint("pull", image) }

// RmiHint is the command that removes an image from this daemon.
func (d Docker) RmiHint(image string) string { return d.hint("rmi", image) }

func (d Docker) hint(verb, image string) string {
	switch {
	case d.Host != "":
		return "DOCKER_HOST=" + shellWord(d.Host) + " docker " + verb + " " + shellWord(image)
	case d.Inherited != "": // the shell that pastes this may not have the DOCKER_HOST this one has
		return "DOCKER_HOST=" + shellWord(d.Inherited) + " docker " + verb + " " + shellWord(image)
	case d.Context != "":
		return "docker --context " + shellWord(d.Context) + " " + verb + " " + shellWord(image)
	}
	return "docker " + verb + " " + shellWord(image)
}

// shellWord is v as one word for a POSIX shell or zsh: unchanged when it holds only plain path characters (no = or %, which zsh
// expands at the start of a word), else in single quotes.
func shellWord(v string) string {
	if v != "" && strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._:-@+,") == "" && v[0] != '-' {
		return v
	}
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// command builds the docker invocation: --context, or DOCKER_HOST set for this child only.
func (d Docker) command(ctx context.Context, a []string) *exec.Cmd {
	c := exec.CommandContext(ctx, "docker", d.args(a)...)
	if d.Host != "" {
		c.Env = append(os.Environ(), "DOCKER_HOST="+d.Host)
	}
	return c
}

func (d Docker) args(a []string) []string {
	if d.Context != "" && d.Host == "" {
		return append([]string{"--context", d.Context}, a...)
	}
	return a
}

// Run returns trimmed stdout. On failure the error carries docker's stderr.
func (d Docker) Run(timeout time.Duration, a ...string) (string, error) {
	ctx, cancel := d.ctx(timeout)
	defer cancel()
	c := d.command(ctx, a)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return strings.TrimSpace(out.String()), d.failed(ctx, timeout, a, err, errb.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// RunIn is Run with stdin.
func (d Docker) RunIn(timeout time.Duration, stdin string, a ...string) (string, error) {
	ctx, cancel := d.ctx(timeout)
	defer cancel()
	c := d.command(ctx, a)
	var out, errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(stdin), &out, &errb
	if err := c.Run(); err != nil {
		return out.String(), d.failed(ctx, timeout, a, err, errb.String())
	}
	return strings.TrimSpace(out.String()), nil
}

func (d Docker) ImageID(image string) (string, error) {
	id, err := d.Run(30*time.Second, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", fmt.Errorf("image %s is not present locally (%s): %v", image, d.PullHint(image), err)
	}
	return id, nil
}

func (d Docker) ImageExists(image string) bool {
	_, err := d.Run(30*time.Second, "image", "inspect", "--format", "{{.Id}}", image)
	return err == nil
}

// StateDir holds lock files and, for the pool, the claim records of claimed leases (pool.go); everything else about a lease lives in docker labels. It keeps the old name agentbed so that an
// older binary and this one lock the same files: a new directory would let both pass the capacity check at once.
func StateDir() (string, error) {
	base := Env("STATE")
	if base == "" {
		if x := os.Getenv("XDG_STATE_HOME"); x != "" {
			base = filepath.Join(x, "agentbed")
		} else if h := os.Getenv("HOME"); h != "" {
			base = filepath.Join(h, ".local", "state", "agentbed")
		} else {
			return "", fmt.Errorf("HOME is not set; set ESTOL_STATE")
		}
	}
	return base, os.MkdirAll(base, 0o700)
}

// Lock takes an exclusive flock on path, polling so a stuck holder cannot hang us forever.
type Lock struct{ f *os.File }

func LockFile(path string, wait time.Duration, stop <-chan struct{}) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return &Lock{f}, nil
		} else if err != syscall.EWOULDBLOCK {
			f.Close()
			return nil, err
		}
		select {
		case <-stop: // nil channel: never ready
			f.Close()
			return nil, errInterrupted
		default:
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("timed out after %s waiting for lock %s", wait, filepath.Base(path))
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func (l *Lock) Unlock() {
	if l != nil && l.f != nil {
		syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
		l.f = nil
	}
}
