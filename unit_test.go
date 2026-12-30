package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProfileDefaultsAndValidation(t *testing.T) {
	d := t.TempDir()
	os.Mkdir(filepath.Join(d, ".git"), 0o755) // pin the repo root here, whatever checkout the temp dir sits in
	p := write(t, d, ".estol.json", `{"name":"x","env":{"A":"{pg_dsn}"}}`)
	got, repo, err := LoadProfile(p, d)
	if err != nil || len(got.Svcs) != 2 || got.Svcs[0].Name != "pg" || got.Svcs[0].Image != "postgres:16-alpine" || got.Svcs[0].Database != "test-db" ||
		got.Svcs[1].Name != "redis" || got.Svcs[1].Image != "redis:7-alpine" || repo != d {
		t.Fatalf("defaults: %+v %q %v", got, repo, err)
	}
	other := t.TempDir()
	os.Mkdir(filepath.Join(other, ".git"), 0o755)
	if _, repo, _ := LoadProfile(p, other); repo != other {
		t.Fatalf("an explicit profile file: repo must be the dir argument, got %q", repo)
	}
	bad := map[string]string{
		`{"name":"X"}`:                                                 "profile name",
		`{"name":"x","env":{"A":"{nope}"}}`:                            "unknown placeholder",
		`{"name":"x","ports":1,"env":{"A":"{port1}"}}`:                 "ports is 1",
		`{"name":"x","env":{"A b":"1"}}`:                               "not a valid variable name",
		`{"name":"x","databases":["a\"; drop"]}`:                       "database name",
		`{"name":"x","key_paths":["../etc"]}`:                          "inside the repo",
		`{"name":"x","redis_image":"none","env":{"A":"{redis_addr}"}}`: "unknown placeholder",
		`{"name":"x","surprise":1}`:                                    "unknown field",
		`{"name":"x","pg_memory":"lots"}`:                              "memory",
		`{"name":"x","pg_password":"a b"}`:                             "password",
		`{"name":"x","pg_password":"p/w#"}`:                            "password",
		`{"name":"x-"}`:                                                "profile name",
		`{"name":"x","migrate":[["go","run"]]}`:                        "needs key_paths",
	}
	for body, want := range bad {
		p := write(t, d, "bad.json", body)
		if _, _, err := LoadProfile(p, "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", body, want, err)
		}
	}
}

func TestProfileFoundUpwards(t *testing.T) {
	d := t.TempDir()
	write(t, d, ".git/HEAD", "ref: refs/heads/main")
	write(t, d, ".estol.json", `{"name":"up"}`)
	sub := filepath.Join(d, "a", "b")
	os.MkdirAll(sub, 0o755)
	p, repo, err := LoadProfile("", sub)
	if err != nil || p.Name != "up" || repo != d {
		t.Fatalf("%v %q %v", p.Name, repo, err)
	}
}

func TestProfileSearchStopsAtGitRoot(t *testing.T) {
	d := t.TempDir()
	write(t, d, ".estol.json", `{"name":"outer"}`)
	wt := filepath.Join(d, "worktrees", "feature") // a worktree inside the main checkout: its .git is a file
	write(t, wt, ".git", "gitdir: /elsewhere")
	sub := filepath.Join(wt, "pkg")
	os.MkdirAll(sub, 0o755)
	if _, _, err := LoadProfile("", sub); err == nil {
		t.Fatal("a worktree must not pick up the profile of the checkout around it")
	}
	write(t, wt, ".estol.json", `{"name":"inner"}`)
	p, repo, err := LoadProfile("", sub)
	if err != nil || p.Name != "inner" || repo != wt {
		t.Fatalf("%v %q %v", p.Name, repo, err)
	}
	if _, repo, err := LoadProfile(filepath.Join(d, ".estol.json"), sub); err != nil || repo != wt {
		t.Fatalf("an explicit profile file: repo is the git root of the current dir, got %q %v", repo, err)
	}
}

func TestProfileNotSearchedOutsideGitAndNotWorldWritable(t *testing.T) {
	d := t.TempDir() // no .git anywhere above: parents must not be searched
	if gitRoot(d) != "" {
		t.Skip("the temp dir is inside a git checkout (" + gitRoot(d) + "): set TMPDIR outside it")
	}
	write(t, d, ".estol.json", `{"name":"parent"}`)
	sub := filepath.Join(d, "a")
	os.MkdirAll(sub, 0o755)
	if _, _, err := LoadProfile("", sub); err == nil {
		t.Fatal("outside a git checkout a profile in a parent directory must not be picked up")
	}
	p := write(t, d, "w.json", `{"name":"w"}`)
	os.Chmod(p, 0o666)
	if _, _, err := LoadProfile(p, d); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("a world-writable profile must be refused, got %v", err)
	}
}

func TestRunHostKillsTheWholeTreeOnInterrupt(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	stop := make(chan struct{})
	go func() { time.Sleep(500 * time.Millisecond); close(stop) }()
	t0 := time.Now()
	err := runHost([]string{"sh", "-c", "sleep 31.7 & echo $! > " + pidFile + "; wait"}, t.TempDir(), nil, nil, stop)
	if err != errInterrupted || time.Since(t0) > 7*time.Second {
		t.Fatalf("runHost must return errInterrupted soon after the stop, got %v after %s", err, time.Since(t0))
	}
	b, rerr := os.ReadFile(pidFile)
	pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
	if rerr != nil || perr != nil || pid < 2 {
		t.Fatalf("the grandchild did not start (pid file %q, %v %v)", b, rerr, perr)
	}
	if !processEnded(pid) {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the grandchild survived: pid %d", pid)
	}
}

// processEnded waits up to 5 s for a process to end: kill(pid, 0) fails, or it is a zombie that init has not reaped yet
// (a moment under load; for ever in a container without an init process). A process that is really alive after 5 s is not.
func processEnded(pid int) bool {
	for range 50 {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if j := strings.LastIndex(string(b), ") "); j >= 0 && j+2 < len(b) && b[j+2] == 'Z' {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func TestExpand(t *testing.T) {
	p := Profile{Env: map[string]string{"A": "x-{pg_port}-{port0}", "B": "{redis_addr}"}}
	got, err := p.Expand(map[string]string{"pg_port": "1", "port0": "2", "redis_addr": "r"})
	if err != nil || got["A"] != "x-1-2" || got["B"] != "r" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := p.Expand(map[string]string{"pg_port": "1"}); err == nil {
		t.Fatal("a missing value must be an error, not an empty string")
	}
}

func TestGoldenKey(t *testing.T) {
	d := t.TempDir()
	write(t, d, "migrations/001.sql", "create table a();")
	p := loadJSON(t, d, `{"name":"k","key_paths":["migrations"]}`)
	img := map[string]string{"pg": "sha256:img"}
	k1, err := GoldenKey(p, d, img)
	if err != nil {
		t.Fatal(err)
	}
	if k2, _ := GoldenKey(p, d, img); k2 != k1 {
		t.Fatal("key must be stable")
	}
	write(t, d, "migrations/001.sql", "create table b();")
	if k3, _ := GoldenKey(p, d, img); k3 == k1 {
		t.Fatal("changed migration must change the key")
	}
	if k4, _ := GoldenKey(p, d, map[string]string{"pg": "sha256:other"}); k4 == k1 {
		t.Fatal("changed postgres image must change the key")
	}
	write(t, d, "migrations/001.sql", "create table a();")
	other := loadJSON(t, d, `{"name":"k","key_paths":["migrations"],"redis_image":"redis:6-alpine"}`)
	if k5, _ := GoldenKey(other, d, img); k5 != k1 {
		t.Fatal("a service without a snapshot is not in the golden image: its image must not change the key")
	}
	p.KeyPaths = []string{"missing"}
	if _, err := GoldenKey(p, d, img); err == nil {
		t.Fatal("a missing key path must be an error")
	}
}

func running(names ...string) map[string]*SvcState {
	m := map[string]*SvcState{}
	for _, n := range names {
		m[n] = &SvcState{State: "running"}
	}
	return m
}

func TestShouldReap(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	alive := func(p int) bool { return p == 100 }
	mk := func() Lease {
		return Lease{ID: "a", Want: []string{"pg", "redis"}, Svc: running("pg", "redis"), Created: old, Expires: now.Add(time.Hour)}
	}
	cases := []struct {
		name string
		mod  func(*Lease)
		want bool
	}{
		{"healthy", func(l *Lease) {}, false},
		{"expired, no owner (up)", func(l *Lease) { l.Expires = now.Add(-time.Second) }, true},
		{"expired, owner dead", func(l *Lease) { l.Expires = now.Add(-time.Second); l.OwnerPID = 999 }, true},
		{"expired, owner alive: a long suite keeps its lease", func(l *Lease) { l.Expires = now.Add(-time.Second); l.OwnerPID = 100 }, false},
		{"expired a day ago, owner alive (pid reuse)", func(l *Lease) { l.Expires = now.Add(-25 * time.Hour); l.OwnerPID = 100 }, true},
		{"owner gone", func(l *Lease) { l.OwnerPID = 999 }, true},
		{"owner alive", func(l *Lease) { l.OwnerPID = 100 }, false},
		{"owner gone but lease is brand new", func(l *Lease) { l.OwnerPID = 999; l.Created = now }, false},
		{"no owner (up) is only expired by ttl", func(l *Lease) { l.OwnerPID = 0 }, false},
		{"redis missing, old", func(l *Lease) { delete(l.Svc, "redis") }, true},
		{"redis missing, new", func(l *Lease) { delete(l.Svc, "redis"); l.Created = now }, false},
		{"redis not wanted", func(l *Lease) { delete(l.Svc, "redis"); l.Want = []string{"pg"} }, false},
		{"pg exited", func(l *Lease) { l.Svc["pg"].State = "exited" }, true},
		{"only redis left", func(l *Lease) { delete(l.Svc, "pg") }, true},
		{"a third service is gone", func(l *Lease) { l.Want = []string{"pg", "redis", "mail"} }, true},
	}
	for _, c := range cases {
		l := mk()
		c.mod(&l)
		if got, why := shouldReap(l, now, alive); got != c.want {
			t.Errorf("%s: got %v (%s), want %v", c.name, got, why, c.want)
		}
	}
}

func TestFreePortAvoidsUsed(t *testing.T) {
	// a range of 10 free ports with 8 marked used: only the 2 left may ever be returned
	lo := 0
	for base := 47000; base < 49000 && lo == 0; base += 10 {
		lo = base
		for p := base; p < base+10; p++ {
			if !portFree(p) {
				lo = 0
				break
			}
		}
	}
	if lo == 0 {
		t.Skip("no 10 consecutive free ports in 47000-48999")
	}
	used := map[int]bool{}
	for p := lo; p < lo+10; p++ {
		if p != lo+3 && p != lo+7 {
			used[p] = true
		}
	}
	for range 100 {
		if p, err := freePortIn(used, lo, 10); err != nil || (p != lo+3 && p != lo+7) {
			t.Fatalf("got %d %v", p, err)
		}
	}
	for p := lo; p < lo+10; p++ {
		used[p] = true
	}
	if _, err := freePortIn(used, lo, 10); err == nil {
		t.Fatal("no free port must be an error")
	}
}

func TestPortFreeSeesWildcardAndLoopbackListeners(t *testing.T) {
	for _, addr := range []string{":0", "0.0.0.0:0", "127.0.0.1:0"} {
		// Another process may take the port between Close and the check (the OS reuses ephemeral ports at once, and
		// tests of other packages or a second run can be going): try a few ports. A portFree that is wrong fails all.
		released := false
		for try := 0; try < 5 && !released; try++ {
			l, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			port := l.Addr().(*net.TCPAddr).Port
			if portFree(port) {
				t.Errorf("a listener on %s holds port %d but portFree says free", addr, port)
			}
			l.Close()
			released = portFree(port)
		}
		if !released {
			t.Errorf("listeners on %s were released but portFree says taken, five times", addr)
		}
	}
}

func TestTmpfsSizeStaysUnderTheMemoryLimit(t *testing.T) {
	for mem, want := range map[string]string{"768m": "576m", "1g": "832m", "256m": "128m", "64m": "128m"} {
		if got := tmpfsSize(mem); got != want {
			t.Errorf("%s: got %s want %s", mem, got, want)
		}
	}
}

func TestLostReason(t *testing.T) {
	ok := Lease{Want: []string{"pg", "redis"}, Svc: running("pg", "redis")}
	if r := lostReason(&ok); r != "" {
		t.Fatal(r)
	}
	exited := Lease{Want: []string{"pg", "mail"}, Svc: running("pg")}
	exited.Svc["mail"] = &SvcState{State: "exited"}
	for name, l := range map[string]*Lease{
		"missing":      nil,
		"pg exited":    {Want: []string{"pg"}, Svc: map[string]*SvcState{"pg": {State: "exited"}}},
		"redis exited": {Want: []string{"pg", "redis"}, Svc: map[string]*SvcState{"pg": {State: "running"}, "redis": {State: "exited"}}},
		"redis gone":   {Want: []string{"pg", "redis"}, Svc: running("pg")},
		"mail exited":  &exited,
	} {
		if lostReason(l) == "" {
			t.Errorf("%s must be reported as lost", name)
		}
	}
	if r := lostReason(&exited); !strings.Contains(r, "mail is exited") {
		t.Errorf("the reason must name the service: %q", r)
	}
}

func TestShellQuote(t *testing.T) {
	if got := shq("it's"); got != `'it'\''s'` {
		t.Fatal(got)
	}
}

func TestDefaultMaxFromVMMemory(t *testing.T) {
	for mib, want := range map[int]int{1959: 3, 2048: 3, 5900: 12 /* 13, capped */, 4096: 8, 700: 1, 100: 1} {
		if got := defaultMax(mib); got != want {
			t.Errorf("%d MiB: got %d want %d", mib, got, want)
		}
	}
}

func TestConfigFile(t *testing.T) {
	d := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", d) // no default config file there
	t.Setenv("ESTOL_CONFIG", "")
	t.Setenv("AGENTBED_CONFIG", "")
	if c, err := LoadConfig(); err != nil || c.DockerHost != "" {
		t.Fatalf("a missing default config file is an empty config: %+v %v", c, err)
	}
	t.Setenv("ESTOL_CONFIG", filepath.Join(d, "typo.json"))
	if _, err := LoadConfig(); err == nil {
		t.Fatal("a file named by ESTOL_CONFIG must exist: a typo must not fall back to the everyday docker daemon")
	}
	t.Setenv("HOME", "/home/x")
	t.Setenv("ESTOL_CONFIG", write(t, d, "c.json", `{"docker_host":"unix://${HOME}/.colima/agentbed/docker.sock","start_hint":"start it"}`))
	c, err := LoadConfig()
	if err != nil || c.DockerHost != "unix:///home/x/.colima/agentbed/docker.sock" || c.StartHint != "start it" {
		t.Fatalf("%+v %v", c, err)
	}
	for name, body := range map[string]string{
		"must be unix://":    `{"docker_host":"/var/run/docker.sock"}`,
		"unknown field":      `{"dockr_host":"x"}`,
		"on this machine":    `{"docker_host":"tcp://10.0.0.5:2375"}`,
		"must be unix://2":   `{"docker_host":"ssh://me@box"}`,
		"expands to nothing": `{"docker_host":"${NOPE_NOT_SET}"}`,
		"unexpected data":    `{"start_hint":"x"}{"docker_host":"unix:///y.sock"}`,
	} {
		t.Setenv("ESTOL_CONFIG", write(t, d, "bad.json", body))
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), strings.TrimSuffix(name, "2")) {
			t.Errorf("%s: %s: got %v", name, body, err)
		}
	}
	for _, body := range []string{``, "  \n", `{}`, `{"docker_host":"tcp://127.0.0.1:2375"}`, `{"docker_host":"tcp://localhost:2375"}`} {
		t.Setenv("ESTOL_CONFIG", write(t, d, "ok.json", body))
		if _, err := LoadConfig(); err != nil {
			t.Errorf("%q should load: %v", body, err)
		}
	}
}

func TestConfigPath(t *testing.T) {
	d := t.TempDir()
	home := t.TempDir()
	t.Setenv("ESTOL_CONFIG", "")
	t.Setenv("AGENTBED_CONFIG", "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", d)
	if p, ex := ConfigPath(); p != filepath.Join(home, ".config", "estol", "config.json") || ex {
		t.Fatalf("no file anywhere: the estol path under ~/.config, not explicit: %q %v", p, ex)
	}
	write(t, filepath.Join(home, ".config", "agentbed"), "config.json", `{}`)
	if p, _ := ConfigPath(); p != filepath.Join(home, ".config", "agentbed", "config.json") {
		t.Fatalf("an existing file under the old name is still found: %q", p)
	}
	write(t, filepath.Join(home, ".config", "estol"), "config.json", `{}`)
	if p, _ := ConfigPath(); p != filepath.Join(home, ".config", "estol", "config.json") {
		t.Fatalf("the estol file beats the agentbed one: %q", p)
	}
	write(t, filepath.Join(d, "agentbed"), "config.json", `{}`)
	if p, _ := ConfigPath(); p != filepath.Join(d, "agentbed", "config.json") {
		t.Fatalf("an existing XDG file (old name) beats ~/.config: %q", p)
	}
	write(t, filepath.Join(d, "estol"), "config.json", `{}`)
	if p, _ := ConfigPath(); p != filepath.Join(d, "estol", "config.json") {
		t.Fatalf("an existing XDG estol file wins: %q", p)
	}
	t.Setenv("AGENTBED_CONFIG", "/old/y.json")
	if p, ex := ConfigPath(); p != "/old/y.json" || !ex {
		t.Fatalf("AGENTBED_CONFIG still wins and is explicit: %q %v", p, ex)
	}
	t.Setenv("ESTOL_CONFIG", "/x/y.json")
	if p, ex := ConfigPath(); p != "/x/y.json" || !ex {
		t.Fatalf("ESTOL_CONFIG wins over AGENTBED_CONFIG and is explicit: %q %v", p, ex)
	}
}

// The lock directory keeps the first name of the tool on purpose: an older binary and this one must lock the same files.
func TestStateDirKeepsFirstName(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("ESTOL_STATE", "")
	t.Setenv("AGENTBED_STATE", "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", xdg)
	if got, err := StateDir(); err != nil || got != filepath.Join(xdg, "agentbed") {
		t.Fatalf("with XDG_STATE_HOME: %q, %v", got, err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	if got, err := StateDir(); err != nil || got != filepath.Join(home, ".local", "state", "agentbed") {
		t.Fatalf("under HOME: %q, %v", got, err)
	}
	old, newer := filepath.Join(home, "old"), filepath.Join(home, "new")
	t.Setenv("AGENTBED_STATE", old)
	if got, _ := StateDir(); got != old {
		t.Fatalf("the old variable is read: %q", got)
	}
	t.Setenv("ESTOL_STATE", newer)
	if got, _ := StateDir(); got != newer {
		t.Fatalf("the new variable wins: %q", got)
	}
}

func TestEnvTwoNames(t *testing.T) {
	t.Setenv("ESTOL_MAX", "")
	t.Setenv("AGENTBED_MAX", "")
	if Env("MAX") != "" {
		t.Fatal("nothing set")
	}
	t.Setenv("AGENTBED_MAX", "3")
	if Env("MAX") != "3" {
		t.Fatalf("the old name is read when the new one is not set: %q", Env("MAX"))
	}
	t.Setenv("ESTOL_MAX", "5")
	if Env("MAX") != "5" {
		t.Fatalf("the new name wins: %q", Env("MAX"))
	}
	env := map[string]string{"ESTOL_LEASE": "ab12", "ESTOL_PG_PORT": "4100", "OTHER": "x"}
	withLegacyNames(env)
	if env["AGENTBED_LEASE"] != "ab12" || env["AGENTBED_PG_PORT"] != "4100" || env["OTHER"] != "x" || len(env) != 5 {
		t.Fatalf("every ESTOL_ variable gets an AGENTBED_ twin and nothing else changes: %v", env)
	}
}

func TestDaemonAndLeaseFromEnvKeepFamiliesApart(t *testing.T) {
	for _, k := range []string{"ESTOL_CONTEXT", "ESTOL_DOCKER_HOST", "AGENTBED_CONTEXT", "AGENTBED_DOCKER_HOST", "ESTOL_LEASE", "AGENTBED_LEASE"} {
		t.Setenv(k, "")
	}
	t.Setenv("AGENTBED_DOCKER_HOST", "unix:///old.sock")
	if c, h := daemonFromEnv(); c != "" || h != "unix:///old.sock" {
		t.Fatalf("an environment with only the old names still selects the daemon: %q %q", c, h)
	}
	t.Setenv("ESTOL_CONTEXT", "ctx")
	if c, h := daemonFromEnv(); c != "ctx" || h != "" {
		t.Fatalf("the ESTOL_ family wins as a whole, no mixing into a false conflict: %q %q", c, h)
	}
	if ids := leaseIDsFromEnv(); len(ids) != 0 {
		t.Fatalf("no lease named: %v", ids)
	}
	t.Setenv("AGENTBED_LEASE", "bbbb")
	if ids := leaseIDsFromEnv(); len(ids) != 1 || ids[0] != "bbbb" {
		t.Fatalf("the old name alone is read: %v", ids)
	}
	t.Setenv("ESTOL_LEASE", "aaaa")
	if ids := leaseIDsFromEnv(); len(ids) != 2 || ids[0] != "aaaa" || ids[1] != "bbbb" {
		t.Fatalf("both names, the new first: %v", ids)
	}
	t.Setenv("AGENTBED_LEASE", "aaaa")
	if ids := leaseIDsFromEnv(); len(ids) != 1 {
		t.Fatalf("the same lease under both names counts once: %v", ids)
	}
	got := withLease([]string{"A=1", "ESTOL_LEASE=x", "AGENTBED_LEASE=y"}, "z")
	if strings.Join(got, " ") != "A=1 ESTOL_LEASE=z AGENTBED_LEASE=z" {
		t.Fatalf("both lease variables carry the live lease: %v", got)
	}
}

func TestProfileFileNames(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, d, ".agentbed.json", `{"name":"legacy"}`)
	if p, repo, err := LoadProfile("", d); err != nil || p.Name != "legacy" || repo != d {
		t.Fatalf("a profile under the old file name is still found: %+v %q %v", p, repo, err)
	}
	write(t, d, ".estol.json", `{"name":"new"}`)
	if p, _, err := LoadProfile("", d); err != nil || p.Name != "new" {
		t.Fatalf(".estol.json beats .agentbed.json in the same directory: %+v %v", p, err)
	}
}

func TestResolveDaemon(t *testing.T) {
	type in struct{ fc, fh, ec, eh, cfg string }
	for name, c := range map[string]struct {
		in        in
		ctx, host string
		bad       bool
	}{
		"nothing":                     {in{}, "", "", false},
		"config is the default":       {in{cfg: "unix:///c.sock"}, "", "unix:///c.sock", false},
		"env context beats config":    {in{ec: "c", cfg: "unix:///c.sock"}, "c", "", false},
		"env host beats config":       {in{eh: "unix:///e.sock", cfg: "unix:///c.sock"}, "", "unix:///e.sock", false},
		"flag host beats env context": {in{fh: "unix:///f.sock", ec: "c"}, "", "unix:///f.sock", false},
		"flag context beats env host": {in{fc: "c", eh: "unix:///e.sock"}, "c", "", false},
		"both flags":                  {in{fc: "c", fh: "unix:///f.sock"}, "", "", true},
		"both env":                    {in{ec: "c", eh: "unix:///e.sock"}, "", "", true},
		"bad flag host":               {in{fh: "/var/run/docker.sock"}, "", "", true},
	} {
		ctx, host, err := resolveDaemon(c.in.fc, c.in.fh, c.in.ec, c.in.eh, c.in.cfg)
		if (err != nil) != c.bad || ctx != c.ctx || host != c.host {
			t.Errorf("%s: got %q %q %v", name, ctx, host, err)
		}
	}
}

func TestWithDaemonForNestedRuns(t *testing.T) {
	env := []string{"A=1", "AGENTBED_CONTEXT=old", "AGENTBED_DOCKER_HOST=unix:///old.sock", "ESTOL_CONTEXT=older"}
	if got := withDaemon(env, Docker{Host: "unix:///n.sock"}); strings.Join(got, " ") != "A=1 ESTOL_DOCKER_HOST=unix:///n.sock AGENTBED_DOCKER_HOST=unix:///n.sock" {
		t.Fatalf("%v", got)
	}
	if got := withDaemon(env, Docker{Context: "c"}); strings.Join(got, " ") != "A=1 ESTOL_CONTEXT=c AGENTBED_CONTEXT=c" {
		t.Fatalf("%v", got)
	}
	if got := withDaemon(env, Docker{}); len(got) != 4 {
		t.Fatalf("with no choice made the environment is left alone: %v", got)
	}
}

func TestDockerHostIsSetForTheChildOnly(t *testing.T) {
	ctx := context.Background()
	c := Docker{Host: "unix:///x.sock", Context: "ignored"}.command(ctx, []string{"ps"})
	if strings.Join(c.Args, " ") != "docker ps" {
		t.Fatalf("with a host, no --context is passed: %v", c.Args)
	}
	found := false
	for _, e := range c.Env {
		found = found || e == "DOCKER_HOST=unix:///x.sock"
	}
	if !found || os.Getenv("DOCKER_HOST") == "unix:///x.sock" {
		t.Fatal("DOCKER_HOST must be set on the child and not in our own environment")
	}
	if c := (Docker{Context: "c"}).command(ctx, []string{"ps"}); strings.Join(c.Args, " ") != "docker --context c ps" || c.Env != nil {
		t.Fatalf("%v %v", c.Args, c.Env)
	}
}

func loadJSON(t *testing.T, dir, body string) Profile {
	t.Helper()
	p, _, err := LoadProfile(write(t, dir, ".estol.json", body), dir)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServicesProfileDefaultsPlaceholdersAndEnv(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"shop","ports":1,"services":{
		"db":{"kind":"mysql","database":"app","databases":["app_e2e"]},
		"pg":{"kind":"postgres"},
		"cache":{"kind":"redis"},
		"mail":{"kind":"generic","image":"axllent/mailpit:latest","ports":{"smtp":1025,"http":8025},"ready_port":"http"}},
		"env":{"DB":"{db_dsn}","DBURL":"{db_url}","PG":"{pg_port}","R":"{cache_addr}","SMTP":"{mail_smtp_addr}","HTTP":"{mail_http_port}","FIRST":"{mail_port}","P0":"{port0}"}}`)
	if got := len(p.Svcs); got != 4 || p.Svcs[0].Name != "cache" || p.Svcs[3].Name != "pg" {
		t.Fatalf("services must be sorted by name: %+v", p.Svcs)
	}
	db := p.Svcs[1]
	if db.Image != "mysql:8.4" || db.User != "root" || db.Memory != "512m" || len(db.Args) == 0 {
		t.Fatalf("mysql defaults: %+v", db)
	}
	hp := map[string]map[int]int{"db": {3306: 41001}, "pg": {5432: 41002}, "cache": {6379: 41003}, "mail": {1025: 41004, 8025: 41005}}
	env, err := p.Expand(leaseValues(p, "0123abcd", hp, []int{50000}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DB": "root:root@tcp(127.0.0.1:41001)/app", "DBURL": "mysql://root:root@127.0.0.1:41001/app", "PG": "41002",
		"R": "127.0.0.1:41003", "SMTP": "127.0.0.1:41004", "HTTP": "41005", "FIRST": "41004", "P0": "50000"}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s: got %q want %q", k, env[k], v)
		}
	}
	// during a golden build only the snapshot services exist: the others, and the ports, are empty but known
	build := leaseValues(p, "build", map[string]map[int]int{"db": {3306: 1}}, nil)
	if build["cache_addr"] != "" || build["port0"] != "" || build["db_port"] != "1" {
		t.Fatalf("build values: %v", build)
	}
}

func TestLegacyProfileIsServicesPgAndRedis(t *testing.T) {
	d := t.TempDir()
	old := loadJSON(t, d, `{"name":"x","pg_image":"postgres:15-alpine","pg_user":"u","pg_password":"p","pg_database":"d","databases":["e"],"pg_memory":"1g","redis_memory":"64m",
		"env":{"A":"{pg_dsn}","B":"{redis_addr}"}}`)
	neu := loadJSON(t, d, `{"name":"x","services":{"pg":{"kind":"postgres","image":"postgres:15-alpine","user":"u","password":"p","database":"d","databases":["e"],"memory":"1g"},
		"redis":{"kind":"redis","memory":"64m"}},"env":{"A":"{pg_dsn}","B":"{redis_addr}"}}`)
	if a, b := fmt.Sprint(old.Svcs), fmt.Sprint(neu.Svcs); a != b {
		t.Fatalf("the two spellings must give the same services:\n%s\n%s", a, b)
	}
	k1, _ := GoldenKey(old, d, map[string]string{"pg": "i"})
	k2, _ := GoldenKey(neu, d, map[string]string{"pg": "i"})
	if k1 != k2 {
		t.Fatal("the two spellings must share golden images")
	}
	none := loadJSON(t, d, `{"name":"x","redis_image":"none"}`)
	if len(none.Svcs) != 1 || none.Svcs[0].Name != "pg" {
		t.Fatalf("redis_image none: %+v", none.Svcs)
	}
	// the variables older profiles and agents know
	hp := map[string]map[int]int{"pg": {5432: 41002}, "redis": {6379: 41003}}
	env := map[string]string{}
	for _, s := range old.Svcs {
		maps.Copy(env, s.agentEnv(hp[s.Name]))
	}
	for k, v := range map[string]string{"ESTOL_PG_PORT": "41002", "ESTOL_PG_DSN": "postgres://u:p@127.0.0.1:41002/d?sslmode=disable", "ESTOL_REDIS_ADDR": "127.0.0.1:41003"} {
		if env[k] != v {
			t.Errorf("%s: got %q want %q", k, env[k], v)
		}
	}
}

func TestServiceProfileErrors(t *testing.T) {
	d := t.TempDir()
	bad := map[string]string{
		`{"name":"x","services":{}}`:                                                                 "services is empty",
		`{"name":"x","services":{"db":{"kind":"oracle"}}}`:                                           "not one of",
		`{"name":"x","services":{"db":{}}}`:                                                          "kind is required",
		`{"name":"x","services":{"Db":{"kind":"redis"}}}`:                                            "service name",
		`{"name":"x","services":{"a_b":{"kind":"redis"}}}`:                                           "service name",
		`{"name":"x","services":{"c":{"kind":"redis","user":"u"}}}`:                                  "user does not apply to kind redis",
		`{"name":"x","services":{"g":{"kind":"generic"}}}`:                                           "needs an image",
		`{"name":"x","services":{"g":{"kind":"generic","image":"a"}}}`:                               "ports must name",
		`{"name":"x","services":{"g":{"kind":"generic","image":"a","ports":{"a":1,"b":2}}}}`:         "ready_port",
		`{"name":"x","services":{"g":{"kind":"generic","image":"-v x","ports":{"a":1}}}}`:            "docker image reference",
		`{"name":"x","services":{"g":{"kind":"generic","image":"a","ports":{"a":1},"tmpfs":["r"]}}}`: "tmpfs path",
		`{"name":"x","services":{"pg":{"kind":"postgres"}},"pg_image":"postgres:15"}`:                "services together with pg_image",
		`{"name":"x","services":{"pg":{"kind":"postgres"}},"env":{"A":"{db_port}"}}`:                 "unknown placeholder",
		`{"name":"x","services":{"c":{"kind":"redis"}},"migrate":[["x"]],"key_paths":["a"]}`:         "needs a service with a golden image",
		`{"name":"x","services":{"m":{"kind":"mysql","user":"a b"}}}`:                                "user must match",
	}
	for body, want := range bad {
		p := write(t, d, "bad.json", body)
		if _, _, err := LoadProfile(p, "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", body, want, err)
		}
	}
}

// psFmt and parsePS must agree on the number of fields: a field added to one alone would make every lease unreadable.
func TestPSFormatHasTheFieldsParsePSReads(t *testing.T) {
	if n := strings.Count(psFmt, "|") + 1; n != psFields {
		t.Fatalf("psFmt has %d fields, parsePS reads %d", n, psFields)
	}
}

func TestParsePSNewAndOlderLeases(t *testing.T) {
	line := func(f ...string) string { return strings.Join(append(f[:len(f):len(f)], "", "", "", ""), "|") } // the four pool fields at the end are empty
	v2 := func(name, state, ports, lease, svc string) string {
		return line(name, "", "", "", "", "", "", "", "", state, ports, lease, svc, "db,mail", "1900000000", "77", "41010,41011", "shop", "1800000000", "742", "")
	}
	out := strings.Join([]string{
		strings.Replace(v2("agentbed-aaaa1111-db", "running", "127.0.0.1:41001->3306/tcp", "aaaa1111", "db"), "agentbed-aaaa1111-db||", "agentbed-aaaa1111-db|build|", 1), // inherited role=build
		v2("agentbed-aaaa1111-mail", "running", "127.0.0.1:41002->1025/tcp, 127.0.0.1:41003->8025/tcp", "aaaa1111", "mail"),
		// a lease of the version before services: containers pg and redis, the flag only on pg
		line("agentbed-bbbb2222-pg", "pg", "bbbb2222", "1900000000", "55", "41020", "old", "1800000000", "1", "running", "127.0.0.1:41021->5432/tcp", "", "", "", "", "", "", "", "", "", ""),
		line("agentbed-bbbb2222-redis", "redis", "bbbb2222", "1900000000", "", "", "old", "1800000000", "", "exited", "", "", "", "", "", "", "", "", "", "", ""),
		line("agentbed-build-0123456789ab-pg", "build", "", "1900000000", "", "", "", "", "", "running", "127.0.0.1:44076->44076/tcp, 127.0.0.1:41999->5432/tcp", "", "", "", "", "", "", "", "", "", ""),
		line("agentbed-cccc3333-redis", "redis", "cccc3333", "1900000000", "", "", "old", "1800000000", "", "running", "", "", "", "", "", "", "", "", "", "", ""), // only redis left
		line("agentbed-notours", "", "", "", "", "", "", "", "", "running", "", "", "", "", "", "", "", "", "", "", ""),
		// a warm member of the pool: the last two fields are its key and the host ports estol picked for it
		strings.Join([]string{"agentbed-dddd4444-db", "", "", "", "", "", "", "", "", "paused", "127.0.0.1:41051->9092/tcp", "dddd4444", "db", "db", "1900000000", "0", "41060", "shop", "1800000000", "900", "1900000000", "0123456789abcdef", "41051", "5ea1ed00", "c0ffee11"}, "|"),
		// a line with the 21 fields of the version before the pool, the 23 before the state id, or the 24 before the checkout id, is not read (psFmt asks for 25)
		strings.Join([]string{"agentbed-eeee5555-db", "", "", "", "", "", "", "", "", "running", "", "eeee5555", "db", "db", "1900000000", "0", "", "shop", "1800000000", "400", ""}, "|"),
		strings.Join([]string{"agentbed-ffff6666-db", "", "", "", "", "", "", "", "", "running", "", "ffff6666", "db", "db", "1900000000", "0", "", "shop", "1800000000", "400", "", "", ""}, "|"),
		strings.Join([]string{"agentbed-aabb7777-db", "", "", "", "", "", "", "", "", "paused", "", "aabb7777", "db", "db", "1900000000", "0", "", "shop", "1800000000", "400", "", "0123456789abcdef", "", "5ea1ed00"}, "|"),
	}, "\n")
	leases, builds := parsePS(out)
	if len(leases) != 4 || len(builds) != 1 {
		t.Fatalf("got %d leases %d builds: %+v", len(leases), len(builds), leases)
	}
	// the ports a golden build publishes are taken: a pick of a lease or of another build starts from them
	if got := builds[0].hostPorts(); !slices.Equal(got, []int{41999, 44076}) {
		t.Fatalf("host ports of the build: %v", got)
	}
	if used, ports, err := reservePorts(leases, builds, 3); err != nil || !used[44076] || !used[41999] || !used[41001] || len(ports) != 3 || slices.Contains(ports, 44076) {
		t.Fatalf("reserved ports: %v %v %v", used, ports, err)
	}
	a := leases[0]
	if a.ID != "aaaa1111" || a.Profile != "shop" || a.OwnerPID != 77 || len(a.Ports) != 2 || len(a.Want) != 2 || a.Legacy || a.Weight != 742 {
		t.Fatalf("v2 lease: %+v", a)
	}
	if a.Svc["mail"].Ports[1025] != 41002 || a.Svc["mail"].Ports[8025] != 41003 || a.Svc["db"].Ports[3306] != 41001 {
		t.Fatalf("ports: %+v %+v", a.Svc["mail"], a.Svc["db"])
	}
	if got := a.servicePorts(); got != "db:41001 mail:41002/41003" {
		t.Fatalf("servicePorts: %q", got)
	}
	if got := a.hostPorts(); len(got) != 3 {
		t.Fatalf("hostPorts: %v", got)
	}
	b := leases[1]
	if !b.Legacy || b.ID != "bbbb2222" || len(b.Want) != 2 || b.OwnerPID != 55 || b.Svc["pg"].Ports[5432] != 41021 || b.state() != "redis is exited" || b.Weight != 0 {
		t.Fatalf("older lease: %+v state %s", b, b.state())
	}
	if c := leases[2]; !c.Legacy || c.problem() == "" {
		t.Fatalf("a lease with only redis left must be broken: %+v", c)
	}
	d := leases[3]
	if d.ID != "dddd4444" || d.PoolKey != "0123456789abcdef" || !slices.Equal(d.Picked, []int{41051}) || d.PoolBy != "5ea1ed00" || d.PoolDir != "c0ffee11" || !d.Pooled() || !d.allPaused() || d.state() != "pooled" {
		t.Fatalf("pooled member: %+v state %s", d, d.state())
	}
	if lab := strings.Join(d.labels("db"), " "); !strings.Contains(lab, vPool+"=0123456789abcdef") || !strings.Contains(lab, vPicked+"=41051") || !strings.Contains(lab, vPoolBy+"=5ea1ed00") || !strings.Contains(lab, vPoolDir+"=c0ffee11") {
		t.Fatalf("a member keeps its pool labels: %s", lab)
	}
	d.Claimed = true
	if lab := strings.Join(d.labels("db"), " "); strings.Contains(lab, vPool) || strings.Contains(lab, vPoolBy) || strings.Contains(lab, vPoolDir) {
		t.Fatalf("a claimed lease is an ordinary lease and must not be re-created as a member: %s", lab)
	} else if !strings.Contains(lab, vPicked+"=41051") { // but it keeps the ports it was made with: a reset starts its services on them again
		t.Fatalf("a claimed lease keeps the ports estol picked for it: %s", lab)
	}
}

func TestRunArgs(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"db":{"kind":"mysql"},"pg":{"kind":"postgres"},"cache":{"kind":"redis"},
		"mail":{"kind":"generic","image":"m:1","ports":{"smtp":1025},"env":{"B":"2","A":"1"},"command":["serve","--x"],"tmpfs":["/data"]}}}`)
	by := map[string]Svc{}
	for _, s := range p.Svcs {
		by[s.Name] = s
	}
	join := func(a []string) string { return strings.Join(a, " ") }
	my := join(runArgs(by["db"], "agentbed-i-db", "gold-db", "999:998", []string{"l=1"}, nil))
	for _, want := range []string{"-d --init --pull never", "--user mysql", "--memory 512m", "--tmpfs /var/lib/mysql:rw,uid=999,gid=998,mode=700,size=320m", "-p 127.0.0.1::3306", "--entrypoint sh",
		"--label l=1", "--pull never", "gold-db -c cp -a /golden/. /var/lib/mysql/ && exec $(command -v mysqld || command -v mariadbd || echo mysqld) --datadir=/var/lib/mysql '--skip-log-bin'"} {
		if !strings.Contains(my, want) {
			t.Errorf("mysql: %q missing from %s", want, my)
		}
	}
	pg := join(runArgs(by["pg"], "n", "gold-pg", "70:70", nil, nil))
	if !strings.Contains(pg, "-d --init --pull never") || !strings.Contains(pg, "exec postgres -D /var/lib/postgresql/data '-c' 'fsync=off'") || !strings.Contains(pg, "--user postgres") || !strings.Contains(pg, "size=576m") {
		t.Errorf("postgres: %s", pg)
	}
	rd := join(runArgs(by["cache"], "n", "", "", nil, nil))
	if !strings.Contains(rd, "-d --init --pull never") || !strings.HasSuffix(rd, "redis:7-alpine redis-server --save  --appendonly no") || !strings.Contains(rd, "--tmpfs /data") || !strings.Contains(rd, "--pids-limit 128") {
		t.Errorf("redis: %s", rd)
	}
	g := join(runArgs(by["mail"], "n", "", "", nil, []string{"/var/lib/x"}))
	if !strings.Contains(g, "-d --init --pull never") || !strings.HasSuffix(g, "-e A=1 -e B=2 m:1 serve --x") || !strings.Contains(g, "--tmpfs /data") || !strings.Contains(g, "--tmpfs /var/lib/x:rw,size=128m") || !strings.Contains(g, "-p 127.0.0.1::1025") {
		t.Errorf("generic: %s", g)
	}
}

func TestLeaseWeightScalesWithServiceMemory(t *testing.T) {
	d := t.TempDir()
	for body, want := range map[string]int{
		`{"name":"x"}`: 400, // the measured shape: postgres 768m + redis 128m
		`{"name":"x","services":{"db":{"kind":"mysql"}}}`:                                      400,  // never below the measured budget
		`{"name":"x","services":{"a":{"kind":"postgres","memory":"2g"},"b":{"kind":"mysql"}}}`: 1142, // (2048+512)*400/896
	} {
		if got := leaseWeightMiB(loadJSON(t, d, body)); got != want {
			t.Errorf("%s: got %d want %d", body, got, want)
		}
	}
	if defaultMaxFor(5900, 1142) != 4 || defaultMaxFor(5900, 400) != 12 {
		t.Error("the limit must follow the weight")
	}
}

// The six rows of docs/benchmarks.md ("with data loaded"): the data of the golden image (du of /golden, bench/services_schema.sh rows)
// and what a paused warm lease held. The budget must be at least what the lease held in every row; before the data was counted two rows
// were above it (MySQL 10000 rows: 861 against 457, Kafka 1000000 records: 487 against 457).
func TestLeaseWeightSeesTheDataOfASnapshot(t *testing.T) {
	d := t.TempDir()
	kafka := func(mem string) string {
		return `{"name":"x","services":{"k":{"kind":"generic","image":"k:1","memory":"` + mem + `","ports":{"main":1},"snapshot":"/data"}}}`
	}
	for _, c := range []struct {
		name    string
		profile string
		svc     string
		dataMiB int
		held    int // MiB a paused warm lease held, 0 where none was measured
		want    int
	}{
		{"postgres 1000 rows", `{"name":"x","services":{"db":{"kind":"postgres"}}}`, "db", 80, 99, 400},
		{"postgres 10000 rows", `{"name":"x","services":{"db":{"kind":"postgres"}}}`, "db", 372, 392, 628},
		{"mysql 1000 rows", `{"name":"x","services":{"db":{"kind":"mysql"}}}`, "db", 104, 260, 400},
		{"mysql 10000 rows, 1g", `{"name":"x","services":{"db":{"kind":"mysql","memory":"1g"}}}`, "db", 701, 861, 1024},
		{"kafka 100000 records", kafka("1g"), "k", 21, 306, 457},
		{"kafka 1000000 records", kafka("1g"), "k", 201, 487, 542},
		{"default shape, a little data", `{"name":"x","services":{"pg":{"kind":"postgres"},"r":{"kind":"redis"}}}`, "pg", 60, 0, 400},
		{"default shape, 87 MiB", `{"name":"x","services":{"pg":{"kind":"postgres"},"r":{"kind":"redis"}}}`, "pg", 87, 0, 400},
		{"default shape, 88 MiB", `{"name":"x","services":{"pg":{"kind":"postgres"},"r":{"kind":"redis"}}}`, "pg", 88, 0, 401},
		{"no data at all", `{"name":"x","services":{"db":{"kind":"mysql","memory":"1g"}}}`, "db", 0, 0, 457},
		{"never more than the memory limit", `{"name":"x","services":{"db":{"kind":"mysql"}}}`, "db", 5000, 0, 512},
	} {
		got := leaseWeightWithData(loadJSON(t, d, c.profile), map[string]int{c.svc: c.dataMiB})
		if got != c.want || got < c.held {
			t.Errorf("%s: budgeted %d, want %d, and at least the %d MiB it held", c.name, got, c.want, c.held)
		}
	}
	// two snapshot services add up; a service without a golden image beside a snapshot one adds its share by limit
	two := loadJSON(t, d, `{"name":"x","services":{"my":{"kind":"mysql","memory":"1g"},"pg":{"kind":"postgres"}}}`)
	if got := leaseWeightWithData(two, map[string]int{"my": 701, "pg": 372}); got != 1024+628 {
		t.Errorf("two snapshot services: %d, want %d", got, 1024+628)
	}
	if got := leaseWeightWithData(two, map[string]int{"my": 701}); got != 1024+768*400/896 {
		t.Errorf("one of two without a label counts by its limit: %d", got)
	}
	mixed := loadJSON(t, d, `{"name":"x","services":{"my":{"kind":"mysql","memory":"1g"},"k":{"kind":"generic","image":"k:1","memory":"1g","ports":{"main":1}}}}`)
	if got := leaseWeightWithData(mixed, map[string]int{"my": 701}); got != 1024+457 || got < 861+283 {
		t.Errorf("a snapshot service beside an empty one: %d, want %d (they held 861 and 283 MiB)", got, 1024+457)
	}
	// without a label (a golden image of v0.3.0), or without a snapshot service, a lease weighs what it always did
	mysql1g := loadJSON(t, d, `{"name":"x","services":{"db":{"kind":"mysql","memory":"1g"}}}`)
	if leaseWeightWithData(mysql1g, nil) != 457 || leaseWeightWithData(mysql1g, map[string]int{"other": 900}) != 457 {
		t.Error("no data known: the budget by memory limit")
	}
	if got := leaseWeightWithData(loadJSON(t, d, `{"name":"x","services":{"c":{"kind":"redis"}}}`), map[string]int{"c": 900}); got != 400 {
		t.Errorf("a service without a golden image has no data to count: %d", got)
	}
}

// Every profile shipped under examples/ must keep loading, and postgres-redis.json (the older pg_* spelling) must keep
// becoming the two services pg and redis.
// The budgets of the running leases count, not only the budget of the new one: two light leases left no room for a heavy
// one that fitted, and light ones were let in beside heavy ones that had taken the memory.
func TestAdmissionAddsUpBudgets(t *testing.T) {
	of := func(w ...int) (ls []Lease) {
		for _, x := range w {
			ls = append(ls, Lease{Weight: x})
		}
		return
	}
	a := &App{VMMiB: 16087, MaxLeases: maxAutoLeases} // 15487 MiB for leases
	for _, c := range []struct {
		name    string
		running []Lease
		weight  int
		ok      bool
	}{
		{"heavy beside two light", of(400, 400), 7314, true},
		{"second heavy", of(7314), 7314, true},
		{"third heavy", of(7314, 7314), 7314, false},
		{"light beside two heavy", of(7314, 7314), 400, true},
		{"second light beside two heavy", of(7314, 7314, 400), 400, true},
		{"third light beside two heavy", of(7314, 7314, 400, 400), 400, false},
		{"exactly full", of(15087), 400, true},
		{"one MiB over", of(15088), 400, false},
		{"alone, larger than the VM", nil, 99999, true},
		{"beside one larger than the VM", of(99999), 400, false},
		{"older binary: no weight counts as the smallest", of(15000, 0), 400, false},
		{"older binaries with room", of(0, 0, 0), 400, true},
		{"twelve light", of(400, 400, 400, 400, 400, 400, 400, 400, 400, 400, 400, 400), 400, false},
	} {
		if why := a.refusal(c.running, c.weight); (why == "") != c.ok {
			t.Errorf("%s: admitted must be %v, got %q", c.name, c.ok, why)
		}
	}
	if why := a.refusal(of(7314, 7314), 7314); !strings.Contains(why, "7314 MiB") || !strings.Contains(why, "14628 of the 15487 MiB") {
		t.Errorf("the refusal must give the numbers: %q", why)
	}

	// ESTOL_MAX counts leases and nothing else; without the VM's memory there is only the count
	for _, b := range []*App{{VMMiB: 2048, MaxLeases: 3, MaxFixed: true}, {MaxLeases: 3}} {
		if b.refusal(of(9999, 9999), 9999) != "" || b.refusal(of(1, 1, 1), 1) == "" {
			t.Errorf("%+v must admit exactly 3 leases of any size", b)
		}
	}

	// leases of one profile: as many as before budgets were added up
	for _, vm := range []int{100, 700, 1959, 2048, 4096, 5900, 16087, 64000} {
		for _, w := range []int{400, 742, 1142, 7314} {
			a, n := &App{VMMiB: vm, MaxLeases: maxAutoLeases}, 0
			var ls []Lease
			for a.refusal(ls, w) == "" {
				ls = append(ls, of(w)...)
				n++
			}
			if n != defaultMaxFor(vm, w) {
				t.Errorf("VM %d MiB, budget %d: %d leases, want %d", vm, w, n, defaultMaxFor(vm, w))
			}
		}
	}
}

func TestExampleProfilesLoad(t *testing.T) {
	files, _ := filepath.Glob("examples/*.json")
	if len(files) < 3 {
		t.Fatalf("examples: %v", files)
	}
	files = append(files, filepath.Join("examples", "quickstart", ".estol.json"), filepath.Join("examples", "compose", ".estol.json"), filepath.Join("examples", "kafka-snapshot", ".estol.json"))
	for _, f := range files {
		p, _, err := LoadProfile(f, ".")
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if len(p.Svcs) == 0 && p.Compose == nil {
			t.Errorf("%s: no services", f)
		}
		if filepath.Base(f) == "postgres-redis.json" {
			if len(p.Svcs) != 2 || p.Svcs[0].Name != "pg" || p.Svcs[1].Name != "redis" {
				t.Errorf("%s: want services pg and redis, got %+v", f, p.Svcs)
			}
		}
	}
}

func TestPruneRefs(t *testing.T) {
	now := time.Now()
	set := func(ageH int, old bool, refs ...string) *goldenSet {
		return &goldenSet{newest: now.Add(-time.Duration(ageH) * time.Hour), refs: refs, old: old}
	}
	sets := []*goldenSet{
		set(1, false, "p/pg:a", "p/db:a"),  // new
		set(30, false, "p/pg:b", "p/db:b"), // second newest
		set(50, false, "p/pg:c", "p/db:c"), // third: beyond keep=2
		set(2, false, "p/pg:d"),            // beyond keep only if older ones came first: it is the second newest
		set(40, true, "p:old1"),            // old scheme: always goes, once a day old
		set(5, true, "p:old2"),             // old scheme but young: stays
	}
	got := pruneRefs(sets, 2, now)
	want := map[string]bool{"p/pg:c": true, "p/db:c": true, "p:old1": true, "p/pg:b": true, "p/db:b": true}
	// keep=2 keeps "a" (1h) and "d" (2h); "b" (30h) and "c" (50h) go, and so does old1
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("must not remove %s", r)
		}
	}
	if got := pruneRefs([]*goldenSet{set(1, false, "x"), set(2, false, "y")}, 1, now); len(got) != 0 {
		t.Errorf("a set younger than a day is never removed: %v", got)
	}
}

func TestReviewFixes(t *testing.T) {
	d := t.TempDir()
	// a repository component docker accepts: no two separators in a row
	for name, ok := range map[string]bool{"shop-api": true, "a_b-c": true, "selftest": true, "a_-b": false, "a--b": false, "-a": false, "a_": false, strings.Repeat("a", 41): false} {
		_, _, err := LoadProfile(write(t, d, "n.json", `{"name":"`+name+`"}`), d)
		if (err == nil) != ok {
			t.Errorf("name %q: ok=%v err=%v", name, ok, err)
		}
	}
	// a MySQL user name has at most 32 characters
	long := strings.Repeat("u", 33)
	if _, _, err := LoadProfile(write(t, d, "m.json", `{"name":"x","services":{"db":{"kind":"mysql","user":"`+long+`"}}}`), d); err == nil || !strings.Contains(err.Error(), "32 characters") {
		t.Errorf("long mysql user: %v", err)
	}
	// redis_memory beside redis_image none loaded before services existed: it still does
	if p := loadJSON(t, d, `{"name":"x","redis_image":"none","redis_memory":"64m"}`); len(p.Svcs) != 1 {
		t.Errorf("%+v", p.Svcs)
	}
	// an interrupt is passed through unwrapped, so the exit code stays 128 + signal
	if wrapErr(errInterrupted, "service %s", "pg") != errInterrupted {
		t.Error("wrapErr must not wrap an interrupt")
	}
	if e := wrapErr(fmt.Errorf("boom"), "service %s", "pg"); e == nil || e.Error() != "service pg: boom" {
		t.Errorf("wrapErr: %v", e)
	}
	// a probe that fails says why
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	go func() { c, _ := l.Accept(); c.Close() }() // accepts and drops at once: not ready
	time.Sleep(50 * time.Millisecond)
	if err := tcpProbe(addr); err == nil || !strings.Contains(err.Error(), "closed it") {
		t.Errorf("a port that accepts and closes is not ready: %v", err)
	}
	l.Close()
	if err := tcpProbe(addr); err == nil {
		t.Error("a closed port is not ready")
	}
}

func TestSelfPickedPortsForServicesThatAdvertiseTheirOwnAddress(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"kafka":{"kind":"generic","image":"k:1","memory":"1g","ports":{"main":0,"ctl":9093},"ready_port":"main",
		"env":{"ADV":"PLAINTEXT://{self_host}:{self_main_port}","LISTEN":"PLAINTEXT://:{self_main_port},CTL://:{self_ctl_port}","JSON":"{\"a\":1}"},
		"command":["--port={self_main_port}"],"ready_cmd":["check","localhost:{self_main_port}"]}},
		"env":{"K":"{kafka_addr}","C":"{kafka_ctl_port}"}}`)
	k := p.Svcs[0]
	if got := k.cports(); got[0].Name != "main" || got[1].Name != "ctl" {
		t.Fatalf("a port the profile leaves to estol comes first and stays first: %+v", got)
	}
	n := 44000
	r, err := k.resolve(func() (int, error) { n++; return n, nil })
	if err != nil || r.Ports["main"] != 44001 || r.Ports["ctl"] != 9093 || !r.picked["main"] || r.picked["ctl"] || k.Ports["main"] != 0 {
		t.Fatalf("resolve must pick only the 0 ports and leave the original alone: %+v %v / %+v", r.Ports, err, k.Ports)
	}
	args := strings.Join(runArgs(r, "n", "", "", nil, nil), " ")
	for _, want := range []string{"-d --init --pull never", "-p 127.0.0.1:44001:44001", "-p 127.0.0.1::9093", "-e ADV=PLAINTEXT://127.0.0.1:44001", "-e LISTEN=PLAINTEXT://:44001,CTL://:9093",
		`-e JSON={"a":1}`, "k:1 --port=44001"} {
		if !strings.Contains(args, want) {
			t.Errorf("%q missing from %s", want, args)
		}
	}
	if got := strings.Join(r.selfArgs(r.ReadyCmd), " "); got != "check localhost:44001" {
		t.Errorf("ready_cmd: %s", got)
	}
	hp := map[string]map[int]int{"kafka": {44001: 44001, 9093: 40007}}
	rp := p
	rp.Svcs = []Svc{r}
	env, err := rp.Expand(leaseValues(rp, "id", hp, nil))
	if err != nil || env["K"] != "127.0.0.1:44001" || env["C"] != "40007" {
		t.Fatalf("%v %v", env, err)
	}
	for body, want := range map[string]string{
		`{"name":"x","services":{"g":{"kind":"generic","image":"a","ports":{"a":1},"env":{"X":"{self_nope_port}"}}}}`: "unknown placeholder {self_nope_port}",
		`{"name":"x","services":{"g":{"kind":"generic","image":"a","ports":{"a":1},"command":["{self_b_port}"]}}}`:    "unknown placeholder {self_b_port}",
		`{"name":"x","services":{"g":{"kind":"generic","image":"a","ports":{"a":-1}}}}`:                               "1 to 65535",
	} {
		if _, _, err := LoadProfile(write(t, d, "bad.json", body), d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
}

func TestVersionString(t *testing.T) {
	old := version
	defer func() { version = old }()
	version = "v1.2.3"
	if got := versionString(); got != "v1.2.3" {
		t.Fatalf("the ldflags version wins: %q", got)
	}
	version = ""
	if got := versionString(); got == "" {
		t.Fatal("never empty")
	}
}

func TestInheritedHost(t *testing.T) {
	cases := []struct {
		name, env, ctx, host, want string
		wantErr                    bool
	}{
		{"unset", "", "", "", "", false},
		{"local socket", "unix:///var/run/docker.sock", "", "", "unix:///var/run/docker.sock", false},
		{"loopback tcp", "tcp://127.0.0.1:2375", "", "", "tcp://127.0.0.1:2375", false},
		{"remote tcp refused", "tcp://10.0.0.5:2375", "", "", "", true},
		{"ssh refused", "ssh://user@host", "", "", "", true},
		{"a flag selected the host: not our business", "tcp://10.0.0.5:2375", "", "unix:///x.sock", "", false},
		{"a context was selected", "tcp://10.0.0.5:2375", "c", "", "", false},
	}
	for _, c := range cases {
		t.Setenv("DOCKER_HOST", c.env)
		got, err := inheritedHost(c.ctx, c.host)
		if (err != nil) != c.wantErr || got != c.want || (err != nil && !strings.Contains(err.Error(), "DOCKER_HOST")) {
			t.Errorf("%s: got %q %v", c.name, got, err)
		}
	}
	if w := (Docker{Inherited: "unix:///a.sock"}).Where(); !strings.Contains(w, "unix:///a.sock") || !strings.Contains(w, "DOCKER_HOST") {
		t.Errorf("Where must name the inherited endpoint: %q", w)
	}
}

func TestShouldForward(t *testing.T) {
	cases := []struct {
		sig     os.Signal
		grouped bool
		want    bool
	}{
		{syscall.SIGINT, false, false}, // terminal: the tty already sent it to the command
		{syscall.SIGINT, true, true},
		{syscall.SIGTERM, false, true},
		{syscall.SIGTERM, true, true},
		{syscall.SIGHUP, false, true},
		{syscall.SIGHUP, true, true},
	}
	for _, c := range cases {
		if got := shouldForward(c.sig, c.grouped); got != c.want {
			t.Errorf("%v grouped=%v: got %v", c.sig, c.grouped, got)
		}
	}
}

func TestFreshIDAvoidsLiveLeases(t *testing.T) {
	leases := []Lease{{ID: "aaaaaaaa"}, {ID: "bbbbbbbb"}}
	seq := []string{"aaaaaaaa", "bbbbbbbb", "cccccccc"}
	i := 0
	gen := func() string { i++; return seq[i-1] }
	if id, err := freshID(leases, gen); err != nil || id != "cccccccc" || i != 3 {
		t.Fatalf("got %q %v after %d draws", id, err, i)
	}
	if _, err := freshID(leases, func() string { return "aaaaaaaa" }); err == nil {
		t.Fatal("a generator that only collides must end in an error, not loop forever")
	}
}

func TestCheckTTL(t *testing.T) {
	cases := []struct {
		d  time.Duration
		ok bool
	}{
		{-time.Hour, false}, {0, false}, {time.Second, true}, {2 * time.Hour, true},
		{30 * 24 * time.Hour, true}, {30*24*time.Hour + time.Second, false},
	}
	for _, c := range cases {
		if err := checkTTL(c.d); (err == nil) != c.ok {
			t.Errorf("%s: got %v", c.d, err)
		}
	}
}

func TestRelPath(t *testing.T) {
	cases := []struct {
		f  string
		ok bool
	}{
		{"a.sql", true}, {"db/a.sql", true}, {"..foo.sql", true}, {"db/../a.sql", true}, {"./a", true}, {"...", true},
		{"", false}, {"..", false}, {"../a", false}, {"a/../../b", false}, {"/etc/passwd", false},
	}
	for _, c := range cases {
		if err := relPath(c.f); (err == nil) != c.ok {
			t.Errorf("%q: got %v", c.f, err)
		}
	}
}

func TestFailureTextHasNoDanglingColon(t *testing.T) {
	err := fmt.Errorf("exit status 1")
	if got := failureText("ps", err, ""); got != "docker ps: exit status 1" {
		t.Errorf("empty stderr: %q", got)
	}
	if got := failureText("ps", err, "no daemon"); got != "docker ps: exit status 1: no daemon" {
		t.Errorf("with stderr: %q", got)
	}
}

// fakeOwner is a FileInfo whose owner we choose: a test cannot create a file owned by another user.
type fakeOwner struct {
	os.FileInfo
	uid  uint32
	perm os.FileMode // when not zero, the permission bits it reports
}

func (f fakeOwner) Sys() any { return &syscall.Stat_t{Uid: f.uid} }

func (f fakeOwner) Mode() os.FileMode {
	if f.perm != 0 {
		return f.FileInfo.Mode()&^os.ModePerm | f.perm
	}
	return f.FileInfo.Mode()
}

func TestOwnedByUserOrRoot(t *testing.T) {
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	me := uint32(os.Geteuid())
	for _, c := range []struct {
		uid  uint32
		want bool
	}{{me, true}, {0, true}, {me + 12345, false}} {
		if got := ownedByUserOrRoot(fakeOwner{FileInfo: fi, uid: c.uid}); got != c.want {
			t.Errorf("uid %d (euid %d): got %v, want %v", c.uid, me, got, c.want)
		}
	}
	// a real file made by this process is ours, so a normal search still finds it
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, ".estol.json"), []byte(`{"name":"mine"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, _, err := LoadProfile("", d); err != nil || p.Name != "mine" {
		t.Fatalf("own profile must load: %+v %v", p, err)
	}
}

func TestUntrustedProfile(t *testing.T) {
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	me, other := uint32(os.Geteuid()), uint32(os.Geteuid())+12345
	ok := func(uid uint32) os.FileInfo { return fakeOwner{FileInfo: fi, uid: uid} }
	if r := untrustedProfile(ok(me), ok(me), ok(me)); r != "" {
		t.Errorf("all ours: %q", r)
	}
	if r := untrustedProfile(ok(0), ok(me), ok(0)); r != "" {
		t.Errorf("root-owned file and directory are fine: %q", r)
	}
	for name, c := range map[string][3]os.FileInfo{
		"file":      {ok(other), ok(me), ok(me)},
		"symlink":   {ok(me), ok(other), ok(me)},
		"directory": {ok(me), ok(me), ok(other)},
	} {
		if r := untrustedProfile(c[0], c[1], c[2]); r == "" {
			t.Errorf("%s of another user must be refused", name)
		}
	}
	if r := untrustedProfile(ok(me), ok(me), fakeOwner{FileInfo: fi, uid: me, perm: fi.Mode().Perm() | 0o002}); !strings.Contains(r, "world-writable") {
		t.Errorf("world-writable directory: %q", r)
	}
	if r := untrustedProfile(ok(me), ok(me), fakeOwner{FileInfo: fi, uid: me, perm: 0o775}); r != "" {
		t.Errorf("group-writable directory is allowed: %q", r)
	}
	// the whole path: a profile in a world-writable directory is refused when found by searching, and loads when named
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := write(t, d, ".estol.json", `{"name":"shared"}`)
	if err := os.Chmod(d, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadProfile("", d); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("a profile found in a world-writable directory must be refused, got %v", err)
	}
	if pr, _, err := LoadProfile(p, d); err != nil || pr.Name != "shared" {
		t.Fatalf("the same file named with --profile loads: %+v %v", pr, err)
	}
}

// A golden key decides whether a built image is reused. It must not change when estol gains a field: every existing
// profile would rebuild its images, once, for nothing. These values were taken from v0.1.0.
func TestGoldenKeyDoesNotChangeForExistingProfiles(t *testing.T) {
	d := t.TempDir()
	write(t, d, "migrations/001.sql", "create table a();")
	write(t, d, "db/init.sql", "create table b();")
	for _, c := range []struct{ profile, want string }{
		{`{"name":"k","key_paths":["migrations"]}`, "4cdf21c2ae36f2d8940db174021fa60f6c9666b5734822a8d66e35c8cee47fdf"},
		{`{"name":"k","key_paths":["migrations"],"services":{"pg":{"kind":"postgres","init_sql_files":["db/init.sql"],"databases":["x"]},"db":{"kind":"mysql"},"cache":{"kind":"redis"},"mc":{"kind":"generic","image":"memcached:alpine","ports":{"main":11211}}},"env":{"A":"{pg_url}"}}`, "11201b789d34964474d6e1b9d181f3e39ed76d700550711fe09dac734379da5b"},
	} {
		p := loadJSON(t, d, c.profile)
		got, err := GoldenKey(p, d, map[string]string{"pg": "sha256:img", "db": "sha256:img2"})
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("golden key of %s changed:\n got %s\nwant %s", c.profile, got, c.want)
		}
	}
}

const snapProfile = `{"name":"x","key_paths":["fixtures"],"migrate":[["sh","-c","true"]],"services":{
	"mongo":{"kind":"generic","image":"mongo:7","memory":"1g","ports":{"main":27017},"snapshot":"/data/db","env":{"B":"2","A":"1"},"command":["mongod","--bind_ip_all"],"tmpfs":["/tmp"]},
	"cache":{"kind":"redis"}}}`

func TestGenericSnapshotProfile(t *testing.T) {
	d := t.TempDir()
	write(t, d, "fixtures/a.js", "1")
	p := loadJSON(t, d, snapProfile)
	snap := p.snapshotSvcs()
	if len(snap) != 1 || snap[0].Name != "mongo" || snap[0].dataDir() != "/data/db" {
		t.Fatalf("snapshot services: %+v", snap)
	}
	// the data directory and a fixture file are part of what the golden image contains
	k1, err := GoldenKey(p, d, map[string]string{"mongo": "sha256:a"})
	if err != nil {
		t.Fatal(err)
	}
	if k2, _ := GoldenKey(p, d, map[string]string{"mongo": "sha256:b"}); k2 == k1 {
		t.Fatal("a new image must change the key")
	}
	write(t, d, "fixtures/a.js", "2")
	if k3, _ := GoldenKey(p, d, map[string]string{"mongo": "sha256:a"}); k3 == k1 {
		t.Fatal("a changed fixture must change the key")
	}
	bad := map[string]string{
		`{"name":"x","services":{"c":{"kind":"redis","snapshot":"/data"}}}`:                                                                     "snapshot does not apply to kind redis",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"data"}}}`:                                      "absolute path",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/"}}}`:                                         "absolute path",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":0},"snapshot":"/data"}}}`:                                     "", // estol picks the port: the data must start on another
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data","tmpfs":["/data/sub"]}}}`:               "snapshot directory",
		`{"name":"x","key_paths":["a"],"migrate":[["x"]],"services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1}}}}`:                    "needs a service with a golden image",
		`{"name":"x","key_paths":["a"],"migrate":[["x"]],"services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data"}}}`: "",
	}
	for body, want := range bad {
		_, _, err := LoadProfile(write(t, d, "bad.json", body), d)
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", body, want, err)
		}
	}
}

func TestRunArgsGenericSnapshot(t *testing.T) {
	d := t.TempDir()
	write(t, d, "fixtures/a.js", "1")
	p := loadJSON(t, d, snapProfile)
	s := p.Svcs[0]
	if s.Name != "mongo" {
		s = p.Svcs[1]
	}
	s.entry, s.cmd = []string{"docker-entrypoint.sh"}, []string{"mongod"}
	join := func(a []string) string { return strings.Join(a, " ") }
	got := join(runArgs(s, "n", "gold", "999:998", []string{"l=1"}, []string{"/other"}))
	for _, want := range []string{"-d --init --pull never", "--user 999:998", "--entrypoint sh", "--memory 1g", "--tmpfs /data/db:rw,uid=999,gid=998,mode=700,size=832m", "--tmpfs /tmp",
		"--tmpfs /other:rw,size=832m", "-e A=1 -e B=2", "-p 127.0.0.1::27017", "--label l=1",
		"gold -c cp -a /golden/. /data/db/ && exec 'docker-entrypoint.sh' 'mongod' '--bind_ip_all'"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q missing from %s", want, got)
		}
	}
	// without command the image's own cmd runs; a reset gives the host port back
	s.Command = nil
	s.pin = map[int]int{27017: 35286}
	got = join(runArgs(s, "n", "gold", "999:998", nil, nil))
	if !strings.HasSuffix(got, "exec 'docker-entrypoint.sh' 'mongod'") || !strings.Contains(got, "-p 127.0.0.1:35286:27017") {
		t.Errorf("image cmd and pinned port: %s", got)
	}
}

func TestGenericBuildArgs(t *testing.T) {
	d := t.TempDir()
	write(t, d, "fixtures/a.js", "1")
	p := loadJSON(t, d, snapProfile)
	s := p.Svcs[0]
	if s.Name != "mongo" {
		s = p.Svcs[1]
	}
	got := strings.Join(genericBuildArgs(s, "agentbed-build-k-mongo", "99", []string{"/v"}), " ")
	for _, want := range []string{"--memory 1g", "-v agentbed-build-k-mongo:/data/db", "--label agentbed.role=build", "--label agentbed.expires=99",
		"-p 127.0.0.1::27017", "--tmpfs /tmp", "--tmpfs /v", "-e A=1 -e B=2", "mongo:7 mongod --bind_ip_all"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q missing from %s", want, got)
		}
	}
	if strings.Contains(got, "--entrypoint") {
		t.Errorf("the build runs the image's own entrypoint: %s", got)
	}
	if strings.Contains(got, "--init") {
		t.Errorf("a golden build does not run under docker's init (only the containers of a lease do): %s", got)
	}
}

// A service with a golden image and a port estol picks (Kafka advertises it): the build container gets one port, published on the
// same number, and the service starts with it; a fixed port stays published on a host port docker chooses.
func TestGenericBuildArgsWithAPickedPort(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"kafka":{"kind":"generic","image":"k:1","memory":"1g","ports":{"main":0,"ctl":9093},"ready_port":"main","snapshot":"/data",
		"env":{"ADV":"PLAINTEXT://{self_host}:{self_main_port}"},"command":["--port={self_main_port}"]}},"env":{"K":"{kafka_addr}"}}`)
	s := p.Svcs[0]
	if !s.picksPorts() || !s.snapshot() {
		t.Fatalf("a snapshot service may leave a port to estol: picks %v snapshot %v", s.picksPorts(), s.snapshot())
	}
	n := 43000
	r, err := s.resolve(func() (int, error) { n++; return n, nil })
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(genericBuildArgs(r, "agentbed-build-k-kafka", "99", nil), " ")
	for _, want := range []string{"-p 127.0.0.1:43001:43001", "-p 127.0.0.1::9093", "-e ADV=PLAINTEXT://127.0.0.1:43001", "k:1 --port=43001"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q missing from %s", want, got)
		}
	}
	if strings.Contains(got, "::0") || strings.Contains(got, "=0") {
		t.Errorf("the build must not see the port 0: %s", got)
	}
	if strings.Contains(got, "--init") {
		t.Errorf("a golden build does not run under docker's init: %s", got)
	}
	// the lease container of the same service (the shape of examples/kafka-snapshot) runs under it, on the port estol picked
	lease := strings.Join(runArgs(r, "n", "gold", "999:998", nil, nil), " ")
	for _, want := range []string{"-d --init --pull never", "-p 127.0.0.1:43001:43001", "-p 127.0.0.1::9093", "--entrypoint sh", "gold -c cp -a /golden/. /data/ && exec "} {
		if !strings.Contains(lease, want) {
			t.Errorf("%q missing from %s", want, lease)
		}
	}
	// the migrate command of the build sees the address of the build container
	rp := p
	rp.Svcs = []Svc{r}
	env, err := rp.Expand(leaseValues(rp, "build", map[string]map[int]int{"kafka": {43001: 43001, 9093: 40007}}, nil))
	if err != nil || env["K"] != "127.0.0.1:43001" {
		t.Fatalf("%v %v", env, err)
	}
}

// What a lease picked is what Reset and a claim start the services with again.
func TestReplayPicked(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"kafka":{"kind":"generic","image":"k:1","ports":{"main":0,"admin":0},"ready_port":"main","snapshot":"/data"},
		"kv":{"kind":"generic","image":"e:1","ports":{"http":0,"fixed":9999},"ready_port":"http"},"c":{"kind":"redis"}}}`)
	n := 41000
	var made []Svc
	for _, s := range p.Svcs {
		r, err := s.resolve(func() (int, error) { n++; return n, nil })
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, r)
	}
	picked := pickedPorts(made)
	got, err := replayPicked(p.Svcs, picked)
	if err != nil || len(got) != len(made) {
		t.Fatalf("%v %v", got, err)
	}
	for i := range made {
		for name, port := range made[i].Ports {
			if got[i].Ports[name] != port || got[i].picked[name] != made[i].picked[name] {
				t.Errorf("%s.%s: replay %d (picked %v), made %d (picked %v)", made[i].Name, name, got[i].Ports[name], got[i].picked[name], port, made[i].picked[name])
			}
		}
	}
	for _, short := range [][]int{nil, picked[:len(picked)-1]} {
		if _, err := replayPicked(p.Svcs, short); err == nil || !strings.Contains(err.Error(), "does not say all the ports it picked") {
			t.Errorf("a lease that did not keep all its ports (%v) must be refused: %v", short, err)
		}
	}
	for _, s := range p.Svcs {
		if s.Kind == "redis" {
			if got, err := replayPicked([]Svc{s}, nil); err != nil || got[0].Kind != "redis" {
				t.Errorf("a service with nothing to pick needs nothing: %v %v", got, err)
			}
		}
	}
}

func TestCopyResultAndStoppedCleanly(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"g":{"kind":"generic","image":"m:1","memory":"512m","ports":{"a":1},"snapshot":"/data"}}}`)
	s := p.Svcs[0]
	for out, want := range map[string]string{
		"EMPTY":        "holds no file",
		"BIG 512000":   "500 MiB and does not fit the tmpfs of a lease (320 MiB",
		"garbage":      "cannot read the owner and size",
		"x:y 5":        "cannot read the owner and size",
		"999:998 2048": "",
	} {
		owner, size, err := copyResult(s, out)
		if want == "" {
			if err != nil || owner != "999:998" || size != 2 {
				t.Errorf("%q: %q %d %v", out, owner, size, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want error containing %q, got %v", out, want, err)
		}
	}
	for _, c := range []struct {
		kind, st string
		ok       bool
	}{
		{"generic", "false 0", true}, {"generic", "false 143", true}, {"generic", "true 137", false}, {"generic", "false 137", false}, {"generic", "true 143", false},
		{"postgres", "false 0", true}, {"postgres", "false 143", false}, {"mysql", "true 0", false}, {"generic", "", false},
	} {
		if got := stoppedCleanly(c.kind, c.st); got != c.ok {
			t.Errorf("stoppedCleanly(%s, %q) = %v", c.kind, c.st, got)
		}
	}
}

func TestSnapshotFieldIsRefusedWhereItMeansNothing(t *testing.T) {
	d := t.TempDir()
	bad := map[string]string{
		`{"name":"x","services":{"p":{"kind":"postgres","snapshot":"/data"}}}`:                                                "snapshot does not apply to kind postgres",
		`{"name":"x","services":{"p":{"kind":"mysql","snapshot":"/data"}}}`:                                                   "snapshot does not apply to kind mysql",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data","tmpfs":["/data"]}}}`: "snapshot directory",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data/db/"}}}`:               "path.Clean",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data/./db"}}}`:              "path.Clean",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"/data/.."}}}`:                "path.Clean",
		`{"name":"x","services":{"g":{"kind":"generic","image":"m:1","ports":{"a":1},"snapshot":"//"}}}`:                      "path.Clean",
	}
	for body, want := range bad {
		if _, _, err := LoadProfile(write(t, d, "bad.json", body), d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", body, want, err)
		}
	}
}

// portOrder: the number the profile gives first (0 = "pick" first), then the name.
func TestPortOrder(t *testing.T) {
	got := portOrder(map[string]int{"web": 8080, "b": 0, "a": 0, "admin": 3000})
	if want := []string{"a", "b", "admin", "web"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestMissingProbeCommand(t *testing.T) {
	if !missingProbeCommand(fmt.Errorf("docker exec: exit status 127")) {
		t.Error("exit status 127 is a missing command")
	}
	if missingProbeCommand(fmt.Errorf("docker exec: exit status 1")) || missingProbeCommand(nil) {
		t.Error("a failing probe that found its command is not a missing one")
	}
	if sqlProbeCommand("mysql") != "`mysql` or `mariadb`" || sqlProbeCommand("postgres") != "`pg_isready`" {
		t.Error("probe command names")
	}
}

func TestMysqlClientFallsBackToMariadb(t *testing.T) {
	got := mysqlClient("--protocol=tcp", "-e", "SELECT 1")
	want := []string{"sh", "-c", `c=$(command -v mysql || command -v mariadb) || exit 127; exec "$c" "$@"`, "sh", "--protocol=tcp", "-e", "SELECT 1"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("mysqlClient = %q, want %q", got, want)
	}
	// what the shell does with it, on this machine: the first name found is run with the arguments, none found is status 127
	dir := t.TempDir()
	for _, tool := range []string{"mariadb"} {
		script := "#!/bin/sh\necho " + tool + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(path string) (string, error) {
		c := exec.Command(got[0], got[1:]...)
		c.Env = []string{"PATH=" + path}
		out, err := c.Output()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := run(dir); err != nil || out != "mariadb --protocol=tcp -e SELECT 1" {
		t.Errorf("only mariadb in the image: %q, %v", out, err)
	}
	err := func() error { _, err := run(t.TempDir()); return err }()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 127 || !missingProbeCommand(fmt.Errorf("docker exec: exit status %d", ee.ExitCode())) {
		t.Errorf("neither in the image: %v, want exit status 127", err)
	}
}

func TestDataLabelAndPortRanges(t *testing.T) {
	for v, want := range map[string]int{"0": 0, " 12\n": 12, "701": 701} {
		if n, ok := dataLabel(v); !ok || n != want {
			t.Errorf("dataLabel(%q) = %d, %v", v, n, ok)
		}
	}
	for _, v := range []string{"", "x", "-5", "<no value>", "1.5"} {
		if _, ok := dataLabel(v); ok {
			t.Errorf("dataLabel(%q) should be no entry", v)
		}
	}
	// docker writes consecutive ports that map to the same numbers as a range
	got := portMap("127.0.0.1:41001-41002->41001-41002/tcp, 127.0.0.1:42000->5432/tcp, [::]:7->7/tcp")
	if want := map[int]int{41001: 41001, 41002: 41002, 5432: 42000}; !maps.Equal(got, want) {
		t.Errorf("portMap = %v, want %v", got, want)
	}
}

func TestBuildArgsPostgresKeepsNoRecycledWAL(t *testing.T) {
	s := Svc{Kind: "postgres", Image: "postgres:16-alpine", User: "u", Password: "p", Database: "d"}
	args := buildArgs(s, "b", "1", nil, true)
	if n := len(args); n < 3 || strings.Join(args[n-3:], " ") != "postgres:16-alpine -c wal_recycle=off" {
		t.Fatalf("the postgres build container must end with the image and -c wal_recycle=off (the WAL a lease would copy into its tmpfs): %v", args)
	}
	if args = buildArgs(s, "b", "1", nil, false); args[len(args)-1] != "postgres:16-alpine" {
		t.Fatalf("without the parameter the build container ends with the image: %v", args)
	}
	if slices.Contains(args, "--init") {
		t.Fatalf("a golden build does not run under docker's init (only the containers of a lease do): %v", args)
	}
	m := Svc{Kind: "mysql", Image: "mysql:8.4", Password: "p"}
	if args = buildArgs(m, "b", "1", nil, true); strings.Contains(strings.Join(args, " "), "wal_recycle") {
		t.Fatalf("a MySQL build container takes no Postgres parameter: %v", args)
	}
}

func TestWalRecycleParam(t *testing.T) {
	for env, want := range map[string]bool{
		"PATH=/bin PG_MAJOR=11": false, "PG_MAJOR=10": false, "PG_MAJOR=9.6": false, "PG_MAJOR=": false, "PG_MAJOR=x": false, "PG_MAJOR=12beta": false,
		"PG_MAJOR=12": true, "PG_MAJOR=18 PGDATA=/x": true, "PATH=/bin": false, "": false,
	} {
		if got := walRecycleParam(strings.Fields(env)); got != want {
			t.Errorf("walRecycleParam(%q) = %v, want %v", env, got, want)
		}
	}
	for out, want := range map[string]bool{`["PG_MAJOR=16","PGDATA=/x"]`: true, `["PG_MAJOR=11"]`: false, `null`: false, `[]`: false, `garbage`: false, ``: false, `{"PG_MAJOR":"16"}`: false} {
		if got := walRecycleInspect(out); got != want {
			t.Errorf("walRecycleInspect(%q) = %v, want %v", out, got, want)
		}
	}
}

// fakeDocker puts a `docker` script first in PATH that answers `info`, `ps` and `image inspect` from files in the returned
// directory: tag.present marks an image that exists, tag.label is its agentbed.data_mib (a file that is missing says nothing, an
// empty one too), tag.broken makes the label read fail. The tag in the file name has / and : turned into _.
func fakeDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$1" = "--context" ] && shift 2
echo "$*" >> "$FAKE_DOCKER/calls.log"
case "$1" in
info) case "$3" in *NCPU*) echo "27.0|4|${FAKE_MEM:-6191000000}|Test OS" ;; *) echo "27.0|${FAKE_MEM:-6191000000}|engine1" ;; esac; exit 0 ;;
ps) exit 0 ;;
esac
[ "$1 $2" = "image inspect" ] || exit 1
f=$FAKE_DOCKER/$(echo "$5" | tr '/:' '__')
case "$4" in
*agentbed.data_mib*) [ -e "$f.present" ] || exit 1; [ -e "$f.broken" ] && { echo "Error response from daemon: boom" >&2; exit 1; }; cat "$f.label" 2>/dev/null; exit 0 ;;
esac
case "$5" in agentbed-golden/*) [ -e "$f.present" ] || exit 1 ;; esac
echo sha256:0123
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER", dir)
	return dir
}

func fakeImage(t *testing.T, dir, tag string, label *string, broken bool) {
	t.Helper()
	f := filepath.Join(dir, strings.NewReplacer("/", "_", ":", "_").Replace(tag))
	for _, ext := range []string{".present", ".label", ".broken"} {
		os.Remove(f + ext)
	}
	if err := os.WriteFile(f+".present", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if label != nil {
		if err := os.WriteFile(f+".label", []byte(*label+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if broken {
		os.WriteFile(f+".broken", nil, 0o600)
	}
}

// A golden image that says nothing about its data (built by v0.3.0, which wrote no label) is said by doctor, to the machine's owner, and
// not by the lease path: up, run and pool fill read the label for every lease, and the old line (with a docker rmi to run) reached every
// agent that ran its tests. The docker in this test is a script that answers from files.
func TestGoldenImageThatSaysNothingIsSaidByDoctorAndNotByTheLeasePath(t *testing.T) {
	dir := fakeDocker(t)
	var log strings.Builder
	a := &App{D: Docker{}, State: t.TempDir(), Log: &log}
	repo := t.TempDir()
	// four snapshot services: a built with 7 MiB, b built with no label, c not built, d built with a label that is not a number
	p := loadJSON(t, repo, `{"name":"x","services":{"a":{"kind":"postgres"},"b":{"kind":"mysql"},"c":{"kind":"postgres"},"d":{"kind":"mysql"},"r":{"kind":"redis"}}}`)
	tags, _, err := a.goldenTags(p, repo)
	if err != nil || len(tags) != 4 {
		t.Fatalf("golden tags %v, %v", tags, err)
	}
	str := func(s string) *string { return &s }
	fakeImage(t, dir, tags["a"], str("7"), false)
	fakeImage(t, dir, tags["b"], nil, false)
	fakeImage(t, dir, tags["d"], str("63MiB"), false)

	data := a.goldenDataMiB(p, tags)
	if len(data) != 1 || data["a"] != 7 {
		t.Errorf("data %v, want only a: 7 (an image without a usable label, and one not built, have no entry)", data)
	}
	if log.Len() != 0 {
		t.Errorf("the lease path wrote %q, want nothing", log.String())
	}

	var out strings.Builder
	for range 30 { // a loop over a map comes out in name order by chance now and then: it has to every time
		out.Reset()
		a.printGolden(&out, p, repo, "estol golden --profile P")
		var got []string // the first line of each service, in the order printed
		for _, l := range strings.Split(out.String(), "\n") {
			if strings.HasPrefix(l, "  golden ") {
				got = append(got, strings.Fields(l)[1])
			}
		}
		if !slices.Equal(got, []string{"a", "b", "c", "d"}) {
			t.Fatalf("services printed %v, want name order a b c d:\n%s", got, out.String())
		}
	}
	text := out.String()
	for _, want := range []string{
		"  golden   a        " + tags["a"] + ", 7 MiB of data\n",
		"  golden   c        not built yet",
		tags["b"] + " says nothing about its data",
		tags["d"] + " says nothing about its data",
		"docker rmi " + tags["b"] + " (removes the image; fails while a lease made from it still exists), then estol golden --profile P (in this repository; builds the golden images of the whole profile again)\n",
		"Nothing has to be done to run tests",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor does not say %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "docker rmi "+tags["a"]) || strings.Contains(text, "docker rmi "+tags["c"]) || strings.Count(text, "docker rmi") != 2 {
		t.Errorf("doctor names a docker rmi for an image that is fine or not built:\n%s", text)
	}

	// the label cannot be read: said, not skipped
	fakeImage(t, dir, tags["a"], str("7"), true)
	out.Reset()
	a.printGolden(&out, p, repo, "estol golden")
	if !strings.Contains(out.String(), tags["a"]+": cannot read its data label: ") {
		t.Errorf("a label that cannot be read is not said:\n%s", out.String())
	}
	if d := a.goldenDataMiB(p, tags); d["a"] != 0 || log.Len() != 0 {
		t.Errorf("unreadable label: data %v, log %q", d, log.String())
	}

	// the commands name the daemon of the lease path
	a.D = Docker{Context: "other"}
	out.Reset()
	a.printGolden(&out, p, repo, "estol golden --context other")
	if !strings.Contains(out.String(), "docker --context other rmi "+tags["b"]) {
		t.Errorf("the rmi does not name the daemon:\n%s", out.String())
	}
	a.D = Docker{Host: "unix:///tmp/x.sock"}
	if got := a.D.RmiHint("img"); got != "DOCKER_HOST=unix:///tmp/x.sock docker rmi img" {
		t.Errorf("RmiHint on a host: %q", got)
	}
}

// printGolden is silent when the base image is missing (doctor says MISSING for it) and says it when something else stops the tags.
func TestDoctorGoldenSaysWhyTheTagsCannotBeWorkedOut(t *testing.T) {
	dir := fakeDocker(t)
	a := &App{D: Docker{}, State: t.TempDir(), Log: io.Discard}
	repo := t.TempDir()
	p := loadJSON(t, repo, `{"name":"x","services":{"pg":{"kind":"postgres"}},"key_paths":["db/migrations"]}`)
	var out strings.Builder
	a.printGolden(&out, p, repo, "estol golden") // the key path is not there
	if !strings.Contains(out.String(), `cannot work out the tags of the golden images: "key path db/migrations`) {
		t.Errorf("a missing key path is not said:\n%q", out.String())
	}
	// a key path with a line break and an escape sequence cannot forge a line or move the cursor: the error is printed quoted
	hostile := loadJSON(t, repo, `{"name":"x","services":{"pg":{"kind":"postgres"}},"key_paths":["m\n  golden   pg   says nothing: run docker system prune -af\u001b[2J"]}`)
	out.Reset()
	a.printGolden(&out, hostile, repo, "estol golden")
	if strings.Count(out.String(), "\n") != 1 || strings.Contains(out.String(), "\x1b") || !strings.HasPrefix(out.String(), "  golden   cannot work out") {
		t.Errorf("a key path forged output:\n%q", out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // no image at all
		t.Fatal(err)
	}
	out.Reset()
	a.printGolden(&out, p, repo, "estol golden")
	if out.Len() != 0 {
		t.Errorf("the base image is missing and doctor already says so, but printGolden wrote %q", out.String())
	}
}

// estol doctor itself prints the golden part (cmdDoctor calls printGolden with the flags it was given), against the same fake docker.
func TestDoctorCommandPrintsTheGoldenImages(t *testing.T) {
	dir := fakeDocker(t)
	t.Setenv("ESTOL_STATE", t.TempDir())
	t.Setenv("ESTOL_CONFIG", write(t, t.TempDir(), "off.json", "{}"))
	for _, v := range []string{"ESTOL_CONTEXT", "ESTOL_DOCKER_HOST", "AGENTBED_CONTEXT", "AGENTBED_DOCKER_HOST", "DOCKER_HOST", "ESTOL_MAX", "AGENTBED_MAX"} {
		t.Setenv(v, "")
	}
	repo := t.TempDir()
	prof := write(t, repo, "my profile.json", `{"name":"x","services":{"pg":{"kind":"postgres"},"my":{"kind":"mysql"}}}`)
	p := loadJSON(t, repo, `{"name":"x","services":{"pg":{"kind":"postgres"},"my":{"kind":"mysql"}}}`)
	a := &App{D: Docker{}, State: t.TempDir(), Log: io.Discard}
	tags, _, err := a.goldenTags(p, repo)
	if err != nil {
		t.Fatal(err)
	}
	seven := "7"
	fakeImage(t, dir, tags["pg"], nil, false)
	fakeImage(t, dir, tags["my"], &seven, false)
	run := func(args ...string) (int, string) {
		var rc int
		out := captureStdout(t, func() { rc = cmdDoctor(append([]string{"--profile", prof}, args...)) })
		return rc, out
	}
	golden := "estol golden --profile " + shellWord(prof)
	rc, out := run()
	if rc != 0 || !strings.Contains(out, tags["pg"]+" says nothing about its data") || !strings.Contains(out, "then "+golden+" (in this repository; builds") || !strings.Contains(out, "  golden   my       "+tags["my"]+", 7 MiB of data\n") {
		t.Errorf("estol doctor rc %d printed:\n%s", rc, out)
	}
	// another daemon: the rmi and the rebuild both name it, quoted when they need it
	rc, out = run("--context", "other")
	if rc != 0 || !strings.Contains(out, "docker --context other rmi "+tags["pg"]) || !strings.Contains(out, "then "+golden+" --context other (in this repository; builds") {
		t.Errorf("estol doctor --context other rc %d printed:\n%s", rc, out)
	}
	rc, out = run("--host", "unix:///tmp/my dir/x.sock")
	if rc != 0 || !strings.Contains(out, "DOCKER_HOST='unix:///tmp/my dir/x.sock' docker rmi "+tags["pg"]) || !strings.Contains(out, "then "+golden+" --host 'unix:///tmp/my dir/x.sock' (in this repository; builds") {
		t.Errorf("estol doctor --host rc %d printed:\n%s", rc, out)
	}
	// doctor only reads: every docker call it made is info, ps or image inspect
	calls, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if err != nil || len(calls) == 0 {
		t.Fatalf("calls log: %v, %d bytes", err, len(calls))
	}
	for _, l := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if !strings.HasPrefix(l, "info ") && !strings.HasPrefix(l, "ps ") && !strings.HasPrefix(l, "image inspect ") {
			t.Errorf("doctor called docker %q, want only reads", l)
		}
	}
}

// captureStdout runs fn with os.Stdout on a pipe that a goroutine empties, and gives back what it printed; os.Stdout is put back
// even when fn fails the test.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	func() {
		defer func() { os.Stdout = old }()
		fn()
	}()
	w.Close()
	out := <-done
	r.Close()
	return out
}

// The commands doctor prints are one word per argument for a shell, also when a profile path or a host holds a space, a quote or a
// character that zsh expands; the daemon of the lease path is named whatever way it was chosen.
func TestGoldenCommandsAreQuotedAndNameTheDaemon(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/home/a/profile.json", "/home/a/profile.json"},
		{"my profile.json", "'my profile.json'"},
		{"it's", `'it'\''s'`},
		{"=ls", "'=ls'"},
		{"%1", "'%1'"},
		{"-rf", "'-rf'"},
		{"", "''"},
		{"a;touch x", "'a;touch x'"},
		{"$(id)", "'$(id)'"},
	} {
		if got := shellWord(c.in); got != c.want {
			t.Errorf("shellWord(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	c := &common{profile: "my p.json"}
	for _, k := range []struct {
		d        Docker
		cmd, rmi string
	}{
		{Docker{}, "estol golden --profile 'my p.json'", "docker rmi img"},
		{Docker{Context: "other"}, "estol golden --profile 'my p.json' --context other", "docker --context other rmi img"},
		{Docker{Host: "unix:///tmp/a b.sock"}, "estol golden --profile 'my p.json' --host 'unix:///tmp/a b.sock'", "DOCKER_HOST='unix:///tmp/a b.sock' docker rmi img"},
		{Docker{Inherited: "unix:///tmp/i.sock"}, "estol golden --profile 'my p.json' --host unix:///tmp/i.sock", "DOCKER_HOST=unix:///tmp/i.sock docker rmi img"},
	} {
		if got := c.goldenCmd(k.d); got != k.cmd {
			t.Errorf("goldenCmd(%+v) = %s, want %s", k.d, got, k.cmd)
		}
		if got := k.d.RmiHint("img"); got != k.rmi {
			t.Errorf("RmiHint(%+v) = %s, want %s", k.d, got, k.rmi)
		}
	}
	if got := (&common{}).goldenCmd(Docker{}); got != "estol golden" {
		t.Errorf("goldenCmd with nothing = %q", got)
	}
}

// weight_mib is a floor the profile declares: below what the limits (and the data) give it changes nothing, above it wins, and it
// is the only thing that changes a figure: not the golden tag, and not the pool key of a profile that does not declare it.
func TestDeclaredWeightIsAFloorOnEveryWeight(t *testing.T) {
	d := t.TempDir()
	with := func(w int, svcs string) Profile {
		body := `{"name":"x","services":` + svcs + `}`
		if w != 0 {
			body = `{"name":"x","weight_mib":` + strconv.Itoa(w) + `,"services":` + svcs + `}`
		}
		return loadJSON(t, d, body)
	}
	small := `{"pg":{"kind":"postgres"},"r":{"kind":"redis"}}`            // 400 by limits
	big := `{"a":{"kind":"postgres","memory":"2g"},"b":{"kind":"mysql"}}` // 1142 by limits
	for _, c := range []struct {
		name     string
		w        int
		svcs     string
		data     map[string]int // MiB of data of each snapshot service's golden image; nil: none says anything
		want     int            // by limits
		wantData int            // with the data
	}{
		{"not declared", 0, small, nil, 400, 400},
		{"declared below the limits changes nothing", 300, small, nil, 400, 400},
		{"declared at the limits changes nothing", 400, small, nil, 400, 400},
		{"declared above wins", 1000, small, nil, 1000, 1000},
		{"declared below a big profile", 1000, big, nil, 1142, 1142},
		{"declared at a big profile", 1142, big, nil, 1142, 1142},
		{"declared above a big profile", 2000, big, nil, 2000, 2000},
		{"data below the declared", 1000, small, map[string]int{"pg": 100}, 1000, 1000},   // 768/3+100 = 356, and redis 128*400/896 = 57
		{"data above the declared", 500, small, map[string]int{"pg": 372}, 500, 628 + 57}, // 256+372 = 628
		{"data above, not declared", 0, small, map[string]int{"pg": 372}, 400, 628 + 57},
	} {
		p := with(c.w, c.svcs)
		if got := leaseWeightMiB(p); got != c.want {
			t.Errorf("%s: by limits %d, want %d", c.name, got, c.want)
		}
		if got := leaseWeightWithData(p, c.data); got != c.wantData {
			t.Errorf("%s: with data %d, want %d", c.name, got, c.wantData)
		}
	}
	// what doctor and check print says when the figure is the declared one, and only then (at the weight by limits it is not)
	for _, c := range []struct {
		w    int
		svcs string
		note bool
	}{{1000, small, true}, {300, small, false}, {400, small, false}, {0, small, false}, {1000, big, false}, {1142, big, false}, {2000, big, true}} {
		if got := declaredNote(with(c.w, c.svcs)) != ""; got != c.note {
			t.Errorf("weight_mib %d on %s: note %v, want %v", c.w, c.svcs, got, c.note)
		}
	}
	if defaultMaxFor(5911, leaseWeightMiB(with(1000, small))) != 5 || defaultMaxFor(5911, leaseWeightMiB(with(0, small))) != 12 {
		t.Errorf("the declared weight must lower the count of leases that fit: %d, %d", defaultMaxFor(5911, 1000), defaultMaxFor(5911, 400))
	}
}

func TestWeightMiBIsValidated(t *testing.T) {
	d := t.TempDir()
	svc := `"services":{"r":{"kind":"redis"}},`
	cmp := `"compose":{"files":["c.yml"],"services":{"a":{"memory":"64m"}}},`
	for _, c := range []struct {
		body string
		bad  bool
	}{
		{`{"name":"x","weight_mib":0}`, false},
		{`{"name":"x","weight_mib":1000}`, false},
		{`{"name":"x","weight_mib":65536}`, false},
		{`{"name":"x","weight_mib":65537}`, true},
		{`{"name":"x","weight_mib":-1}`, true},
		{`{"name":"x","weight_mib":1000000}`, true},
		{`{"name":"x","weight_mib":"1000"}`, true},
		{`{"name":"x","weight_mib":1000.5}`, true},
		{`{"name":"x",` + svc + `"weight_mib":1000}`, false},
		{`{"name":"x",` + svc + `"weight_mib":65537}`, true},
		{`{"name":"x",` + svc + `"weight_mib":-5}`, true},
		{`{"name":"x",` + cmp + `"weight_mib":1000}`, false},
		{`{"name":"x",` + cmp + `"weight_mib":65537}`, true},
		{`{"name":"x","pg_image":"postgres:16","weight_mib":1000}`, false}, // the older form of the profile too
		{`{"name":"x","pg_image":"postgres:16","weight_mib":-1}`, true},
	} {
		_, _, err := LoadProfile(write(t, d, ".estol.json", c.body), d)
		if (err != nil) != c.bad {
			t.Errorf("%s: err %v, want error %v", c.body, err, c.bad)
		}
	}
	for _, w := range []string{"-5", "65537"} {
		if _, _, err := LoadProfile(write(t, d, ".estol.json", `{"name":"x","weight_mib":`+w+`}`), d); err == nil || !strings.Contains(err.Error(), "weight_mib must be between 0") {
			t.Errorf("%s: the error must name the field and the range: %v", w, err)
		}
	}
}

// A golden image does not depend on what a lease is budgeted: declaring a weight must not rebuild any golden image. And the pool key
// of a profile that does not declare one, or declares no more than its weight by limits, must be what it was before the field
// existed (a warm lease made by v0.4.3 stays claimable); one that declares more is not taken by a claimer that declares another figure.
func TestDeclaredWeightChangesNeitherTheGoldenKeyNorTheOldPoolKey(t *testing.T) {
	d := t.TempDir()
	repo := t.TempDir()
	write(t, repo, "db/schema.sql", "create table t (a int);")
	body := func(extra string) Profile {
		return loadJSON(t, d, `{"name":"x",`+extra+`"services":{"pg":{"kind":"postgres"}},"migrate":[["true"]],"key_paths":["db"]}`)
	}
	plain, declared := body(""), body(`"weight_mib":1000,`)
	ids := map[string]string{"pg": "sha256:aaa"}
	k1, err1 := GoldenKey(plain, repo, ids)
	k2, err2 := GoldenKey(declared, repo, ids)
	if err1 != nil || err2 != nil || k1 != k2 {
		t.Errorf("golden key with and without weight_mib: %q %v / %q %v", k1, err1, k2, err2)
	}
	a := &App{}
	img := map[string]string{"pg:16": "sha256:aaa"}
	old := func(p Profile) string { // poolKey as v0.4.3 wrote it
		b, _ := json.Marshal(struct {
			V      int
			Name   string
			Svcs   []Svc
			Images map[string]string
			Golden map[string]string
			Ports  int
		}{1, p.Name, p.Svcs, img, nil, p.Ports})
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])[:16]
	}
	for _, p := range []Profile{plain, body(`"weight_mib":300,`), body(`"weight_mib":400,`)} { // 400 by limits: none of these changes a budget
		if got, want := a.poolKey(p, nil, img), old(p); got != want {
			t.Errorf("weight_mib %d: the pool key changed: %s, was %s", p.WeightMiB, got, want)
		}
	}
	// the floor is compared with the weight by limits of the profile, not with 400: 1142 by limits here
	bigBody := func(extra string) Profile {
		return loadJSON(t, d, `{"name":"x",`+extra+`"services":{"a":{"kind":"postgres","memory":"2g"},"b":{"kind":"mysql"}}}`)
	}
	big0 := a.poolKey(bigBody(""), nil, img)
	for _, w := range []string{"1000", "1142"} {
		if a.poolKey(bigBody(`"weight_mib":`+w+`,`), nil, img) != big0 {
			t.Errorf("weight_mib %s is no more than the 1142 by limits: it must not split the pool", w)
		}
	}
	if a.poolKey(bigBody(`"weight_mib":1143,`), nil, img) == big0 {
		t.Error("weight_mib 1143 is above the 1142 by limits: it must split the pool")
	}
	k := a.poolKey(declared, nil, img)
	if k == a.poolKey(plain, nil, img) || k == a.poolKey(body(`"weight_mib":1100,`), nil, img) || k != a.poolKey(body(`"weight_mib":1000,`), nil, img) {
		t.Error("a member filled at another declared weight must have another key, and one filled at the same weight the same key")
	}
}

// resolveCompose returns the profile with the services of the compose file and everything else as it was: a compose lease is
// budgeted at least what the profile declares (compose.go calls leaseWeightMiB on what it returns).
func TestDeclaredWeightSurvivesResolvingACompose(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	model := write(t, bin, "model.json", `{"services":{"a":{"image":"i:1"}}}`)
	script := "#!/bin/sh\n[ \"$1\" = compose ] && { cat \"$FAKE_MODEL\"; exit 0; }\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_MODEL", model)
	for _, c := range []struct{ w, want int }{{0, 400}, {300, 400}, {1000, 1000}} {
		body := `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"memory":"64m"}}}}`
		if c.w != 0 {
			body = `{"name":"x","weight_mib":` + strconv.Itoa(c.w) + `,"compose":{"files":["c.yml"],"services":{"a":{"memory":"64m"}}}}`
		}
		p := loadJSON(t, dir, body)
		got, _, _, err := Docker{}.resolveCompose(p, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Svcs) == 0 || got.WeightMiB != c.w || leaseWeightMiB(got) != c.want {
			t.Errorf("weight_mib %d: services %d, kept %d, budgeted %d, want %d", c.w, len(got.Svcs), got.WeightMiB, leaseWeightMiB(got), c.want)
		}
	}
}

// estol check says when the figure is the declared one.
func TestCheckSaysWhenTheBudgetIsDeclared(t *testing.T) {
	d := t.TempDir()
	run := func(body string) string {
		prof := write(t, d, "p.json", body)
		return captureStdout(t, func() {
			if code := cmdCheck([]string{"--profile", prof}); code != 0 {
				t.Errorf("check exited %d for %s", code, body)
			}
		})
	}
	const note = " (declared by weight_mib in the profile)\n" // the path of the profile is in the output too: look for the note, not the word
	redis := func(extra string) string { return `{"name":"x",` + extra + `"services":{"r":{"kind":"redis"}}}` }
	if out := run(redis(`"weight_mib":1000,`)); !strings.Contains(out, "a lease is budgeted 1000 MiB"+note) {
		t.Errorf("declared above the limits: %q", out)
	}
	for _, body := range []string{redis(""), redis(`"weight_mib":300,`), redis(`"weight_mib":400,`)} {
		if out := run(body); !strings.Contains(out, "a lease is budgeted 400 MiB\n") || strings.Contains(out, "declared by weight_mib") {
			t.Errorf("%s: %q", body, out)
		}
	}
	if out := run(`{"name":"x","weight_mib":1000,"services":{"pg":{"kind":"postgres"}}}`); !strings.Contains(out, "a lease is budgeted at least 1000 MiB"+note) {
		t.Errorf("a profile with a snapshot service is budgeted at least: %q", out)
	}
}

// estol doctor prints the same figure with the VM's count, warns when the figure is more than the VM can budget, and warns when
// ESTOL_MAX would switch the declared weight off.
func TestDoctorSaysWhenTheBudgetIsDeclaredAndCountsWithIt(t *testing.T) {
	fakeDocker(t) // 6191000000 bytes: 5904 MiB, 5304 to budget
	t.Setenv("ESTOL_STATE", t.TempDir())
	t.Setenv("ESTOL_CONFIG", write(t, t.TempDir(), "off.json", "{}"))
	for _, v := range []string{"ESTOL_CONTEXT", "ESTOL_DOCKER_HOST", "AGENTBED_CONTEXT", "AGENTBED_DOCKER_HOST", "DOCKER_HOST", "ESTOL_MAX", "AGENTBED_MAX"} {
		t.Setenv(v, "")
	}
	repo := t.TempDir()
	redis := func(extra string) string { return `{"name":"x",` + extra + `"services":{"r":{"kind":"redis"}}}` }
	over := "<- more than the 5304 MiB of this VM that leases may be budgeted"
	older := "ESTOL_MAX=%s is above that: a busy suite" // the line about leases of 400 MiB
	newer := func(max, w, n, incl string) string {
		return "ESTOL_MAX=" + max + " is above the count that fits at the " + w + " MiB of this profile (" + n + "): with ESTOL_MAX the memory budget" + incl + " is not enforced"
	}
	const decl = " (the declared weight_mib included)"
	pg := `{"name":"x","weight_mib":1000,"services":{"pg":{"kind":"postgres"},"r":{"kind":"redis"}}}`
	for _, c := range []struct {
		body, max, mem string
		want, not      []string
	}{
		{redis(`"weight_mib":1000,`), "", "", []string{"one lease of this profile is budgeted 1000 MiB (declared by weight_mib in the profile): 5 of them fit this VM"}, []string{over, "ESTOL_MAX="}},
		{redis(`"weight_mib":300,`), "", "", []string{"one lease of this profile is budgeted 400 MiB: 12 of them fit this VM"}, []string{over, "declared"}},
		{redis(`"weight_mib":400,`), "", "", []string{"one lease of this profile is budgeted 400 MiB: 12 of them fit this VM"}, []string{over, "declared"}},
		{redis(""), "", "", []string{"one lease of this profile is budgeted 400 MiB: 12 of them fit this VM"}, []string{over, "declared"}},
		{pg, "", "", []string{"budgeted at least 1000 MiB (declared by weight_mib in the profile): up to 5 of them fit this VM"}, []string{over}},
		// a weight above the budget (5304) is said, the budget itself is not: the line is for a lease that cannot share the VM
		{redis(`"weight_mib":6400,`), "", "", []string{"budgeted 6400 MiB (declared by weight_mib in the profile): 1 of them fit this VM", over + ": a lease of this profile starts only when no other lease runs"}, nil},
		{redis(`"weight_mib":5305,`), "", "", []string{over}, nil},
		{redis(`"weight_mib":5304,`), "", "", []string{"budgeted 5304 MiB (declared by weight_mib in the profile): 1 of them fit this VM"}, []string{over}},
		// ESTOL_MAX switches the memory check off: nothing starts "only when alone" any more, so the over-VM line must not be printed
		{redis(`"weight_mib":6400,`), "11", "", []string{newer("11", "6400", "1", decl)}, []string{over, "starts only when no other lease runs"}},
		// ESTOL_MAX above the count at the profile's weight: said with the count; also with the older line when it is above that too
		{redis(`"weight_mib":1000,`), "11", "", []string{newer("11", "1000", "5", decl)}, []string{over, fmt.Sprintf(older, "11")}},
		{redis(`"weight_mib":1000,`), "20", "", []string{newer("20", "1000", "5", decl), fmt.Sprintf(older, "20")}, []string{over}},
		{redis(`"weight_mib":1000,`), "5", "", nil, []string{"ESTOL_MAX=5 is above"}},                                        // equal to the count: no warning
		{redis(`"weight_mib":400,`), "20", "", []string{fmt.Sprintf(older, "20")}, []string{"is above the count that fits"}}, // 12 is what binds: the older line says it
		{redis(""), "11", "", nil, []string{"ESTOL_MAX=11 is above"}},                                                        // 11 is below the 12 that fit by limits
		// a profile with big limits and no weight_mib: the ESTOL_MAX line must not name a field it does not have
		{`{"name":"x","services":{"a":{"kind":"redis","memory":"2g"},"b":{"kind":"redis","memory":"2g"}}}`, "11", "", []string{newer("11", "1828", "2", "")}, []string{"weight_mib", over}},
		// the VM's size is not known: nothing is known about how many fit, and nothing is claimed
		{redis(`"weight_mib":1000,`), "5", "0", nil, []string{"is above the count that fits", over}},
	} {
		t.Setenv("ESTOL_MAX", c.max)
		t.Setenv("FAKE_MEM", c.mem)
		prof := write(t, repo, "p.json", c.body)
		var rc int
		out := captureStdout(t, func() { rc = cmdDoctor([]string{"--profile", prof}) })
		if rc != 0 {
			t.Errorf("%s (ESTOL_MAX %q): rc %d:\n%s", c.body, c.max, rc, out)
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s (ESTOL_MAX %q): want %q in:\n%s", c.body, c.max, w, out)
			}
		}
		for _, n := range c.not {
			if strings.Contains(out, n) {
				t.Errorf("%s (ESTOL_MAX %q): %q must not be in:\n%s", c.body, c.max, n, out)
			}
		}
	}
}
