//go:build docker

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Real docker, real containers. Run: go test -tags docker -count=1 -timeout 15m ./...
// Every lease made here has the profile name "selftest" (the pool tests also "selftest-b"); the tests remove only those, so they can run on a
// daemon that other agents use (the capacity test sets the limit to what is already there plus its own). The pool tests are the exception:
// some count every agentbed- container on the daemon, and the idle-gate test reads the CPU of all of them, so run those on a daemon with no other leases.

func testApp(t *testing.T, extra int) *App {
	t.Helper()
	if Env("CONTEXT") != "" && Env("DOCKER_HOST") != "" {
		t.Fatal("set ESTOL_CONTEXT or ESTOL_DOCKER_HOST, not both")
	}
	// the user's config file must not redirect the binaries these tests start: an explicit file that selects nothing
	cfg := filepath.Join(t.TempDir(), "off.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ESTOL_CONFIG", cfg)
	a := &App{D: Docker{Context: Env("CONTEXT"), Host: Env("DOCKER_HOST")}, State: t.TempDir(), Log: io.Discard}
	if _, err := a.D.Run(30*time.Second, "info"); err != nil {
		t.Skip("docker not reachable:", err)
	}
	ls, _, _ := a.List()
	a.MaxLeases = len(ls) + extra
	t.Cleanup(func() { // nothing of ours may survive the test
		ls, _, _ := a.List()
		for _, l := range ls {
			if strings.HasPrefix(l.Profile, "selftest") { // selftest, and selftest-b of the pool tests
				a.Down(l.ID)
			}
		}
	})
	return a
}

func mine(a *App) (out []Lease) {
	ls, _, _ := a.List()
	for _, l := range ls {
		if l.Profile == "selftest" {
			out = append(out, l)
		}
	}
	return
}

// selftestRepo writes a tiny repo (profile + init.sql) into a temp dir and returns the loaded profile and the dir.
func selftestRepo(t *testing.T, mod func(*string)) (Profile, string) {
	t.Helper()
	repo := t.TempDir()
	sql, _ := os.ReadFile("testdata/init.sql")
	prof, _ := os.ReadFile("testdata/profile.json")
	body := string(prof)
	if mod != nil {
		mod(&body)
	}
	for name, b := range map[string]string{"testdata/init.sql": string(sql), ".estol.json": body} {
		os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755)
		if err := os.WriteFile(filepath.Join(repo, name), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, root, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	return p, root
}

func psql(t *testing.T, a *App, name, db, sql string) string {
	t.Helper()
	out, err := a.D.Run(30*time.Second, "exec", "-e", "PGPASSWORD=admin", name, "psql", "-h", "127.0.0.1", "-U", "admin", "-d", db, "-Atc", sql)
	if err != nil {
		t.Fatalf("psql %q on %s: %v", sql, name, err)
	}
	return out
}

// inspectOf is one field of `docker inspect` of a container.
func inspectOf(t *testing.T, a *App, name, format string) string {
	t.Helper()
	out, err := a.D.Run(30*time.Second, "inspect", "--format", format, name)
	if err != nil {
		t.Fatalf("inspect %s: %v", name, err)
	}
	return out
}

// Every service container that estol starts itself runs under docker's init (HostConfig.Init; the profile here is the older pg/redis form): in a
// fresh lease, in a warm member and in the same container after a claim has thawed it, and in the container that a reset makes again. A path that built its own
// docker run would lose it. A reset makes only the services with a golden image again (pg here, not redis): the test says so by the container id.
func TestDockerLeaseServicesRunUnderDockerInit(t *testing.T) {
	a := testApp(t, 4)
	p, repo := selftestRepo(t, nil)
	check := func(when, id string) {
		t.Helper()
		for _, svc := range []string{"pg", "redis"} {
			if got := inspectOf(t, a, svcContainer(id, svc), "{{.HostConfig.Init}}"); got != "true" {
				t.Errorf("%s: HostConfig.Init of %s is %q, want true", when, svc, got)
			}
		}
	}
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	check("fresh lease", r.ID)
	pg, redis := svcContainer(r.ID, "pg"), svcContainer(r.ID, "redis")
	pgBefore, redisBefore := inspectOf(t, a, pg, "{{.Id}}"), inspectOf(t, a, redis, "{{.Id}}")
	if _, err := a.Reset(p, repo, r.ID, nil); err != nil {
		t.Fatal(err)
	}
	if inspectOf(t, a, pg, "{{.Id}}") == pgBefore || inspectOf(t, a, redis, "{{.Id}}") != redisBefore {
		t.Fatal("a reset must make the service with a golden image again (pg) and leave the other one (redis) as it is")
	}
	check("after reset", r.ID)
	if err := a.Down(r.ID); err != nil {
		t.Fatal(err)
	}
	members := fillN(t, a, p, repo, 1)
	check("warm member", members[0])
	memberPG := inspectOf(t, a, svcContainer(members[0], "pg"), "{{.Id}}")
	c, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != members[0] || inspectOf(t, a, svcContainer(c.ID, "pg"), "{{.Id}}") != memberPG {
		t.Fatalf("the claim must thaw the member %s and its container, it made %s", members[0], c.ID)
	}
	check("claimed member", c.ID)
	if err := a.Down(c.ID); err != nil {
		t.Fatal(err)
	}
}

func TestDockerParallelIsolation(t *testing.T) {
	a := testApp(t, 12)
	p, repo := selftestRepo(t, nil)
	t0 := time.Now()
	tags, err := a.EnsureGolden(p, repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("golden %v ready in %.1fs (build or cache hit)", tags, time.Since(t0).Seconds())
	t1 := time.Now()
	if tags2, _ := a.EnsureGolden(p, repo); fmt.Sprint(tags2) != fmt.Sprint(tags) || time.Since(t1) > 3*time.Second {
		t.Fatalf("second EnsureGolden must be a cache hit: %v in %s", tags2, time.Since(t1))
	}

	const n = 6
	res := make([]*Result, n)
	errs := make([]error, n)
	times := make([]time.Duration, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			s := time.Now()
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
			times[i] = time.Since(s)
		})
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("lease %d: %v", i, e)
		}
	}
	ports := map[int]string{}
	for i, r := range res {
		t.Logf("lease %s up in %.2fs pg=%d redis=%d ports=%v", r.ID, times[i].Seconds(), r.PGPort, r.Redis, r.Ports)
		for _, q := range append([]int{r.PGPort, r.Redis}, r.Ports...) {
			if prev, dup := ports[q]; dup {
				t.Fatalf("port %d given to both %s and %s", q, prev, r.ID)
			}
			ports[q] = r.ID
		}
		if r.Env["PG__PORT"] != fmt.Sprint(r.PGPort) || r.Env["SERVER__HTTP__PORT"] != fmt.Sprint(r.Ports[0]) || r.Env["REDIS__ADDR"] != fmt.Sprintf("127.0.0.1:%d", r.Redis) {
			t.Fatalf("env not wired to the lease: %v", r.Env)
		}
	}
	// every lease starts from the golden data, and what one writes the others never see
	for i, r := range res {
		pg := "agentbed-" + r.ID + "-pg"
		if got := psql(t, a, pg, "test-db", "select count(*) from marker"); got != "1" {
			t.Fatalf("lease %s: golden row missing, count=%s", r.ID, got)
		}
		if got := psql(t, a, pg, "test-db-e2e", "select 1"); got != "1" {
			t.Fatalf("extra database missing")
		}
		psql(t, a, pg, "test-db", fmt.Sprintf("insert into marker(who) values ('agent-%d')", i))
		if _, err := a.D.Run(30*time.Second, "exec", "agentbed-"+r.ID+"-redis", "redis-cli", "set", "who", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i, r := range res {
		pg := "agentbed-" + r.ID + "-pg"
		if got := psql(t, a, pg, "test-db", "select string_agg(who, ',' order by id) from marker"); got != fmt.Sprintf("golden,agent-%d", i) {
			t.Fatalf("lease %s sees %q: not isolated", r.ID, got)
		}
		if got, _ := a.D.Run(30*time.Second, "exec", "agentbed-"+r.ID+"-redis", "redis-cli", "get", "who"); got != fmt.Sprint(i) {
			t.Fatalf("redis of %s holds %q", r.ID, got)
		}
		// no anonymous volume: every mount is tmpfs
		mt, _ := a.D.Run(30*time.Second, "inspect", "--format", `{{range .Mounts}}{{.Type}} {{end}}`, "agentbed-"+r.ID+"-pg", "agentbed-"+r.ID+"-redis")
		if strings.Contains(mt, "volume") || strings.Contains(mt, "bind") {
			t.Fatalf("lease %s has a volume or bind mount: %q", r.ID, mt)
		}
	}
	ls := mine(a)
	if len(ls) != n {
		t.Fatalf("ls shows %d selftest leases, want %d", len(ls), n)
	}
	for _, l := range ls {
		if l.Port("pg") == 0 || l.Port("redis") == 0 || len(l.Ports) != 2 || l.OwnerPID != os.Getpid() || l.state() != "running" {
			t.Fatalf("ls entry incomplete: %+v", l)
		}
	}
	for _, r := range res {
		if err := a.Down(r.ID); err != nil {
			t.Fatal(err)
		}
		if err := a.Down(r.ID); err != errNoLease {
			t.Fatalf("a second down must say there was nothing to remove, got %v", err)
		}
	}
	if left := mine(a); len(left) != 0 {
		t.Fatalf("leases left behind: %+v", left)
	}
	if left, _ := a.D.Run(30*time.Second, "ps", "-aq", "--filter", "name=agentbed-"+res[0].ID+"-"); left != "" {
		t.Fatalf("containers of a removed lease are still there: %s", left)
	}
}

func TestDockerCapacityWaitAndReap(t *testing.T) {
	a := testApp(t, 2)
	p, repo := selftestRepo(t, nil)
	mk := func(ttl time.Duration, owner int) *Result {
		r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: ttl, OwnerPID: owner})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// A lease's expiry counts from the start of its Up, and every Up reaps first. On a slow machine (a CI runner needs 2 to 6 s
	// per lease) a fixed 3 s TTL has run out before the "over the limit" check below. So the short TTL is a multiple of what
	// one Up took here.
	t1 := time.Now()
	long := mk(time.Hour, os.Getpid())
	ttl := 3*time.Since(t1) + 3*time.Second
	short := mk(ttl, 0)
	if _, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour}); err == nil || !strings.Contains(err.Error(), "no capacity") {
		t.Fatalf("a lease over the limit must be refused with a capacity error, got %v", err)
	}
	// a waiter reaps while it waits: the short lease expires, the waiter must get its slot without anyone calling gc
	waited, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, Wait: ttl + 30*time.Second})
	if err != nil {
		t.Fatalf("waiter: %v", err)
	}
	// the label holds whole seconds, so the lease may go up to a second before the time Up returned
	if !time.Now().After(short.Expires.Truncate(time.Second)) {
		t.Fatalf("waiter got a slot at %s, before the lease could expire at %s", time.Now().Format(time.RFC3339), short.Expires.Format(time.RFC3339))
	}
	if l, _ := a.Find(short.ID); l != nil {
		t.Fatal("the expired lease is still there")
	}
	a.Down(long.ID)
	// a live owner keeps its lease past the TTL; a dead owner's expired lease goes
	quick, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: 1, OwnerPID: os.Getpid()}) // a 1 ns TTL: expired at once
	if err != nil {
		t.Fatal(err)
	}
	a.Reap(time.Now())
	if l, _ := a.Find(quick.ID); l == nil {
		t.Fatal("a lease whose owner is alive must outlive its TTL")
	}
	a.Down(quick.ID)
	orphan, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: 1, OwnerPID: deadPID(t)})
	if err != nil {
		t.Fatal(err)
	}
	a.Reap(time.Now())
	if l, _ := a.Find(orphan.ID); l != nil {
		t.Fatal("an expired lease whose owner is dead must be reaped")
	}
	a.Down(waited.ID)
}

func deadPID(t *testing.T) int {
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid // reaped: no such process now
}

// Admission adds up the budgets that the running leases carry in their labels.
func TestDockerAdmissionByMemoryBudget(t *testing.T) {
	a := testApp(t, 10)
	redis := func(mem string) Profile {
		p, _, err := LoadProfile(write(t, t.TempDir(), "p.json", `{"name":"selftest","services":{"r":{"kind":"redis","memory":"`+mem+`"}}}`), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	light, heavy := redis("128m"), redis("2g") // budgets 400 and 914 MiB
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 400 + 914 // room for one of each
	up := func(p Profile) (*Result, error) {
		return a.Up(UpOpts{Profile: p, TTL: time.Hour, OwnerPID: os.Getpid()})
	}
	l1, err := up(light)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := up(heavy)
	if err != nil {
		t.Fatalf("a heavy lease that fits beside a light one: %v", err)
	}
	if l, _ := a.Find(h1.ID); l == nil || l.Weight != 914 {
		t.Fatalf("the lease must carry its budget: %+v", l)
	}
	if _, err := up(light); err == nil || !strings.Contains(err.Error(), "no capacity") || !strings.Contains(err.Error(), "budgeted 400 MiB") {
		t.Fatalf("a light lease beside a heavy one that took the memory must be refused with the numbers, got %v", err)
	}
	a.Down(h1.ID)
	if _, err := up(light); err != nil {
		t.Fatalf("the budget of a removed lease must be free again: %v", err)
	}
	a.Down(l1.ID)
}

func TestDockerDebianImageOwner(t *testing.T) {
	a := testApp(t, 2)
	if !a.D.ImageExists("postgres:16") {
		t.Skip("postgres:16 (Debian, uid 999) not present locally")
	}
	p, repo := selftestRepo(t, func(b *string) {
		*b = strings.Replace(*b, `"name": "selftest",`, `"name": "selftest", "pg_image": "postgres:16",`, 1)
	})
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour})
	if err != nil {
		t.Fatalf("a Debian postgres image (postgres uid is not 70) must work: %v", err)
	}
	if got := psql(t, a, "agentbed-"+r.ID+"-pg", "test-db", "select count(*) from marker"); got != "1" {
		t.Fatalf("count %s", got)
	}
	a.Down(r.ID)
}

func buildBin(t *testing.T) string {
	bin := filepath.Join(t.TempDir(), "estol")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func TestDockerRunCommandEnvNestingAndCleanup(t *testing.T) {
	bin := buildBin(t)
	a := testApp(t, 12)
	_, repo := selftestRepo(t, nil) // the profile is found from the repo dir upwards: no --profile
	run := func(args ...string) (string, int) {
		c := exec.Command(bin, append([]string{"run"}, args...)...)
		c.Dir = repo
		c.Env = append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
		out, err := c.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	out, code := run("--", "sh", "-c", `echo "LEASE:$ESTOL_LEASE PG:$PG__PORT HTTP:$SERVER__HTTP__PORT"; exit 7`)
	if code != 7 {
		t.Fatalf("the command's exit code (7) must come through: %d %q", code, out)
	}
	var lease, pgPort string
	if _, err := fmt.Sscanf(strings.TrimSpace(lastLine(out, "LEASE:")), "LEASE:%8s PG:%s", &lease, &pgPort); err != nil || len(lease) != 8 || pgPort == "" {
		t.Fatalf("the command must see its lease and port: %q (%v)", out, err)
	}
	// nested: the inner run prints the same lease id and does not make a second lease
	inner := `"` + bin + `" run -- sh -c 'echo "INNER:$ESTOL_LEASE"'; estol_n=$(docker ps -a --filter label=agentbed.profile=selftest --filter label=agentbed.v2.service=pg -q | wc -l | tr -d " "); echo "OUTER:$ESTOL_LEASE COUNT:$estol_n"`
	out, code = run("--", "sh", "-c", inner)
	var innerID, outerID string
	var count int
	fmt.Sscanf(lastLine(out, "INNER:"), "INNER:%s", &innerID)
	fmt.Sscanf(lastLine(out, "OUTER:"), "OUTER:%s COUNT:%d", &outerID, &count)
	if code != 0 || innerID == "" || innerID != outerID || count != 1 {
		t.Fatalf("nested run must reuse the lease (inner %q outer %q, %d leases): code %d out %q", innerID, outerID, count, code, out)
	}
	// the old names still work: AGENTBED_LEASE is given to the command next to ESTOL_LEASE, and a stale one (from an old
	// `eval $(agentbed up)`) is not trusted
	c := exec.Command(bin, "run", "--", "sh", "-c", `echo "GOT:$AGENTBED_LEASE OLD=$ESTOL_LEASE"`)
	c.Dir = repo
	c.Env = append(append(os.Environ(), daemonEnv(a)...), "AGENTBED_LEASE=deadbeef", "ESTOL_STATE="+t.TempDir())
	b, _ := c.CombinedOutput()
	if strings.Contains(string(b), "GOT:deadbeef") || !strings.Contains(string(b), "making a new one") {
		t.Fatalf("a dead AGENTBED_LEASE must be replaced: %q", b)
	}
	var oldName, newName string
	fmt.Sscanf(lastLine(string(b), "GOT:"), "GOT:%s OLD=%s", &oldName, &newName)
	if oldName == "" || oldName != newName {
		t.Fatalf("AGENTBED_LEASE and ESTOL_LEASE must be the same lease: %q %q", oldName, newName)
	}
	if left := mine(a); len(left) != 0 {
		t.Fatalf("run left leases behind: %+v", left)
	}
	// SIGINT and SIGTERM during the command still release the lease and the command is stopped
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		c := exec.Command(bin, "run", "--", "sleep", "60")
		c.Dir = repo
		c.Env = append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 60*time.Second, func() bool {
			ls := mine(a)
			return len(ls) == 1 && ls[0].state() == "running"
		})
		time.Sleep(500 * time.Millisecond) // let the command start
		c.Process.Signal(sig)
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			c.Process.Kill()
			t.Fatalf("%v: estol run did not exit", sig)
		}
		if left := mine(a); len(left) != 0 {
			t.Fatalf("%v left lease %s behind", sig, left[0].ID)
		}
	}
	// a signal while a lease is being made (here: waiting for capacity) stops the wait and leaves nothing
	a2 := testApp(t, 1)
	hold, err := a2.Up(UpOpts{Profile: mustProfile(t, repo), RepoDir: repo, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	c = exec.Command(bin, "run", "--wait", "5m", "--", "echo", "should not run")
	c.Dir = repo
	c.Env = append(append(os.Environ(), daemonEnv(a2)...), "ESTOL_STATE="+t.TempDir(), fmt.Sprintf("ESTOL_MAX=%d", len(allLeases(a2))))
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	c.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 128+int(syscall.SIGTERM) {
			t.Fatalf("an interrupted wait must exit 143, got %v", err)
		}
	case <-time.After(30 * time.Second):
		c.Process.Kill()
		t.Fatal("a SIGTERM during the capacity wait was swallowed")
	}
	a2.Down(hold.ID)
}

func mustProfile(t *testing.T, repo string) Profile {
	p, _, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func allLeases(a *App) []Lease { ls, _, _ := a.List(); return ls }

func lastLine(out, prefix string) string {
	r := ""
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			r = l
		}
	}
	return r
}

func waitFor(t *testing.T, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatal("condition not met in time")
}

func gone(t *testing.T, pattern string) {
	t.Helper()
	for range 30 {
		if out, _ := exec.Command("pgrep", "-f", pattern).Output(); len(out) == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	out, _ := exec.Command("sh", "-c", "ps -o pid,ppid,pgid,stat,command -p $(pgrep -f '"+pattern+"' | tr '\\n' ,)").CombinedOutput()
	exec.Command("pkill", "-f", pattern).Run()
	t.Fatalf("process %q survived:\n%s", pattern, out)
}

func TestDockerRunProcessTreeAndLostLease(t *testing.T) {
	bin := buildBin(t)
	a := testApp(t, 12)
	_, repo := selftestRepo(t, nil)
	cmd := func(args ...string) *exec.Cmd {
		c := exec.Command(bin, append([]string{"run", "--"}, args...)...)
		c.Dir = repo
		c.Env = append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
		return c
	}
	// TERM to estol alone must reach a pipeline in the command (sh -c 'a | b'), not only the shell
	c := cmd("sh", "-c", "sleep 61 | cat")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, func() bool { ls := mine(a); return len(ls) == 1 && ls[0].state() == "running" })
	waitFor(t, 10*time.Second, func() bool { out, _ := exec.Command("pgrep", "-f", "^sleep 61$").Output(); return len(out) > 0 })
	c.Process.Signal(syscall.SIGTERM)
	c.Wait()
	gone(t, "^sleep 61$")
	if left := mine(a); len(left) != 0 {
		t.Fatalf("lease left behind: %+v", left)
	}
	// what the command leaves running in the background dies with it
	if out, err := cmd("sh", "-c", "sleep 62 & exit 0").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	gone(t, "^sleep 62$")
	// a lease that dies under a failing command is reported, and the command's exit code stays
	out, err := cmd("sh", "-c", `docker rm -f agentbed-$ESTOL_LEASE-redis >/dev/null; exit 3`).CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 || !strings.Contains(string(out), "LOST") {
		t.Fatalf("want exit 3 and a LOST note: %v %q", err, out)
	}
	if left := mine(a); len(left) != 0 {
		t.Fatalf("lease left behind: %+v", left)
	}
}

// daemonEnv points the docker CLI inside a test's command at the same daemon the test talks to (the command may call docker).
func daemonEnv(a *App) []string {
	switch {
	case a.D.Host != "":
		return []string{"DOCKER_HOST=" + a.D.Host}
	case a.D.Context != "":
		return []string{"DOCKER_CONTEXT=" + a.D.Context}
	}
	return nil
}

// reposWith writes a repo with the given profile and the testdata files into a temp dir.
func repoWith(t *testing.T, profile string) (Profile, string) {
	t.Helper()
	repo := t.TempDir()
	for _, name := range []string{"init.sql", "mysql_init.sql"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(repo, "testdata"), 0o755)
		if err := os.WriteFile(filepath.Join(repo, "testdata", name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// a new golden key every run: the migrate command must run, not be skipped by a cache hit from the last run
	os.WriteFile(filepath.Join(repo, "testdata", "nonce"), []byte(fmt.Sprint(time.Now().UnixNano())), 0o644)
	if err := os.WriteFile(filepath.Join(repo, ".estol.json"), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	p, root, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	return p, root
}

func mysqlOut(t *testing.T, a *App, name, db, sql string) string {
	t.Helper()
	out, err := a.D.Run(30*time.Second, "exec", "-e", "MYSQL_PWD=root", name, "mysql", "--protocol=tcp", "-h127.0.0.1", "-uroot", "-N", "-B", "--database="+db, "-e", sql)
	if err != nil {
		t.Fatalf("mysql %q on %s: %v", sql, name, err)
	}
	return out
}

// A profile with a MySQL, a Postgres and a generic service (memcached): both SQL services get a golden image in one
// build, the migrate command sees both and nothing else, every lease is isolated, nothing uses a disk volume.
func TestDockerMySQLPostgresAndGenericService(t *testing.T) {
	a := testApp(t, 4)
	for _, img := range []string{"mysql:8.4", "memcached:alpine", "postgres:16-alpine"} {
		if !a.D.ImageExists(img) {
			t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
		}
	}
	p, repo := repoWith(t, `{"name":"selftest","ports":1,"services":{
		"db":{"kind":"mysql","database":"app","databases":["app_e2e"],"init_sql_files":["testdata/mysql_init.sql"]},
		"pg":{"kind":"postgres","init_sql_files":["testdata/init.sql"]},
		"cache":{"kind":"generic","image":"memcached:alpine","ports":{"mc":11211},"command":["-m","16"]}},
		"migrate":[["sh","-c","test -n \"$DB_PORT\" && test -n \"$PG_PORT\" && test -z \"$CACHE_ADDR\" && test -z \"$P0\" && echo ok > migrated.txt"]],
		"key_paths":["testdata"],
		"env":{"DB_PORT":"{db_port}","DB_DSN":"{db_dsn}","PG_PORT":"{pg_port}","CACHE_ADDR":"{cache_addr}","P0":"{port0}"}}`)
	tags, err := a.EnsureGolden(p, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || tags["db"] == "" || tags["pg"] == "" {
		t.Fatalf("two snapshot services, two golden images: %v", tags)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "migrated.txt")); strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("the migrate command must see the snapshot services and nothing else (file: %q)", b)
	}
	res := make([]*Result, 2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range res {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		})
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("lease %d: %v", i, e)
		}
	}
	for i, r := range res {
		db, pg := "agentbed-"+r.ID+"-db", "agentbed-"+r.ID+"-pg"
		svc := r.Services
		if svc["db"].Kind != "mysql" || svc["cache"].Ports["mc"] == 0 || svc["db"].Port == 0 || r.PGPort != svc["pg"].Port || r.Redis != 0 {
			t.Fatalf("result: %+v", r)
		}
		if r.Env["DB_DSN"] != fmt.Sprintf("root:root@tcp(127.0.0.1:%d)/app", svc["db"].Port) || r.Env["CACHE_ADDR"] != svc["cache"].Addr || r.Env["ESTOL_CACHE_MC_PORT"] == "" || r.Env["AGENTBED_CACHE_MC_PORT"] != r.Env["ESTOL_CACHE_MC_PORT"] {
			t.Fatalf("env: %v", r.Env)
		}
		if got := mysqlOut(t, a, db, "app", "select count(*) from marker"); got != "1" {
			t.Fatalf("mysql golden row missing: %s", got)
		}
		if got := mysqlOut(t, a, db, "app_e2e", "select 1"); got != "1" {
			t.Fatalf("extra mysql database missing: %s", got)
		}
		if got := psql(t, a, pg, "test-db", "select count(*) from marker"); got != "1" {
			t.Fatalf("postgres golden row missing: %s", got)
		}
		if !tcpReady(fmt.Sprintf("127.0.0.1:%d", svc["db"].Port)) || !tcpReady(svc["cache"].Addr) {
			t.Fatalf("the published ports do not answer from the host: %+v", svc)
		}
		mysqlOut(t, a, db, "app", fmt.Sprintf("insert into marker(who) values ('agent-%d')", i))
		// another client than the one inside the container: a connection from the container's own address, not loopback
		ip, _ := a.D.Run(30*time.Second, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", db)
		if out, err := a.D.Run(30*time.Second, "exec", "-e", "MYSQL_PWD=root", db, "mysql", "-h"+ip, "-uroot", "-N", "-B", "-e", "select 1"); ip == "" || err != nil || out != "1" {
			t.Fatalf("mysql must accept root from a non-loopback address (%q): %q %v", ip, out, err)
		}
		mt, _ := a.D.Run(30*time.Second, "inspect", "--format", `{{range .Mounts}}{{.Type}} {{end}}`, db, pg, "agentbed-"+r.ID+"-cache")
		if strings.Contains(mt, "volume") || strings.Contains(mt, "bind") {
			t.Fatalf("lease %s has a volume or bind mount: %q", r.ID, mt)
		}
	}
	for i, r := range res {
		if got := mysqlOut(t, a, "agentbed-"+r.ID+"-db", "app", "select group_concat(who order by id) from marker"); got != fmt.Sprintf("golden,agent-%d", i) {
			t.Fatalf("lease %s sees %q: not isolated", r.ID, got)
		}
	}
	ls := mine(a)
	if len(ls) != 2 {
		t.Fatalf("ls: %+v", ls)
	}
	for _, l := range ls {
		if l.Port("db") == 0 || l.Port("pg") == 0 || l.Port("cache") == 0 || l.state() != "running" || len(l.Want) != 3 {
			t.Fatalf("ls entry: %+v", l)
		}
	}
	// a service that dies makes the lease lost, named in the reason
	a.D.Run(30*time.Second, "kill", "agentbed-"+res[0].ID+"-cache")
	l, _ := a.Find(res[0].ID)
	if r := lostReason(l); !strings.Contains(r, "cache is exited") {
		t.Fatalf("lost reason: %q", r)
	}
	for _, r := range res {
		if err := a.Down(r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if left := mine(a); len(left) != 0 {
		t.Fatalf("leases left: %+v", left)
	}
}

// A generic service that never listens fails the lease with a message that names it, and nothing stays behind.
func TestDockerGenericServiceThatNeverStarts(t *testing.T) {
	a := testApp(t, 2)
	if !a.D.ImageExists("redis:7-alpine") {
		t.Skip("redis:7-alpine is not present")
	}
	p, repo := repoWith(t, `{"name":"selftest","services":{"sleeper":{"kind":"generic","image":"redis:7-alpine","ports":{"x":9999},"command":["sleep","300"],"ready_timeout":3}}}`)
	_, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour})
	if err == nil || !strings.Contains(err.Error(), "service sleeper") || !strings.Contains(err.Error(), "not ready after 3s") {
		t.Fatalf("want an error naming the service and the timeout, got %v", err)
	}
	if left := mine(a); len(left) != 0 {
		t.Fatalf("a failed lease must leave nothing: %+v", left)
	}
}

// Kafka puts its own address in its metadata, so it must know the port it is published on: the profile asks estol to
// pick that port ("main": 0) and uses {self_main_port}. The client runs in a container on the VM's network and uses only
// the published address, which works only if the advertised address is right.
func TestDockerKafkaAdvertisesItsPublishedPort(t *testing.T) {
	const img = "apache/kafka:3.9.0"
	a := testApp(t, 3)
	if !a.D.ImageExists(img) {
		t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
	}
	p, repo := repoWith(t, `{"name":"selftest","services":{"kafka":{"kind":"generic","image":"`+img+`","memory":"1g","ports":{"main":0},"ready_timeout":120,
		"env":{"KAFKA_NODE_ID":"1","KAFKA_PROCESS_ROLES":"broker,controller","KAFKA_LISTENERS":"PLAINTEXT://:{self_main_port},CONTROLLER://:9093",
			"KAFKA_ADVERTISED_LISTENERS":"PLAINTEXT://{self_host}:{self_main_port}","KAFKA_CONTROLLER_LISTENER_NAMES":"CONTROLLER",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":"CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT","KAFKA_CONTROLLER_QUORUM_VOTERS":"1@localhost:9093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":"1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":"0","KAFKA_HEAP_OPTS":"-Xms256m -Xmx400m"},
		"ready_cmd":["/opt/kafka/bin/kafka-broker-api-versions.sh","--bootstrap-server","localhost:{self_main_port}"]}},
		"env":{"KAFKA_BROKERS":"{kafka_addr}"}}`)
	res := make([]*Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range res {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		})
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("lease %d: %v", i, e)
		}
	}
	client := func(r *Result, args ...string) string {
		t.Helper()
		out, err := a.D.Run(120*time.Second, append([]string{"run", "--rm", "--pull", "never", "--network", "host", img,
			"/opt/kafka/bin/kafka-topics.sh", "--bootstrap-server", r.Services["kafka"].Addr}, args...)...)
		if err != nil {
			t.Fatalf("kafka-topics %v on %s: %v", args, r.Services["kafka"].Addr, err)
		}
		return out
	}
	for i, r := range res {
		if r.Env["KAFKA_BROKERS"] != r.Services["kafka"].Addr || !tcpReady(r.Services["kafka"].Addr) {
			t.Fatalf("env %v services %+v", r.Env, r.Services)
		}
		client(r, "--create", "--topic", fmt.Sprintf("topic-%d", i))
	}
	for i, r := range res {
		got := client(r, "--list")
		if !strings.Contains(got, fmt.Sprintf("topic-%d", i)) || strings.Contains(got, fmt.Sprintf("topic-%d", 1-i)) {
			t.Fatalf("lease %s lists %q: not isolated", r.ID, got)
		}
		st, _ := a.D.Run(30*time.Second, "stats", "--no-stream", "--format", "{{.MemUsage}}", "agentbed-"+r.ID+"-kafka")
		t.Logf("kafka lease %s on %s, memory %s", r.ID, r.Services["kafka"].Addr, st)
	}
}

// Services that need nothing from estol beyond a port and a readiness command: two leases each, isolated.
func TestDockerOtherServicesAsGeneric(t *testing.T) {
	cases := []struct {
		name, image, svc string
		mark, list       func(i int) []string // run in the container
		want             func(i int) (has, lacks string)
	}{
		{"rabbitmq", "rabbitmq:alpine", `"ports":{"amqp":5672},"memory":"512m","ready_timeout":120`,
			func(i int) []string { return []string{"rabbitmqctl", "add_vhost", fmt.Sprintf("v%d", i)} },
			func(int) []string { return []string{"rabbitmqctl", "-q", "list_vhosts"} },
			func(i int) (string, string) { return fmt.Sprintf("v%d", i), fmt.Sprintf("v%d", 1-i) }},
		{"mongo", "mongo:7", `"ports":{"mongo":27017},"memory":"1g","ready_timeout":90,"command":["--wiredTigerCacheSizeGB","0.25"]`,
			func(i int) []string {
				return []string{"mongosh", "--quiet", "--eval", fmt.Sprintf("db.t.insertOne({n:'doc%d'})", i)}
			},
			func(int) []string {
				return []string{"mongosh", "--quiet", "--eval", "JSON.stringify(db.t.find().toArray().map(x=>x.n))"}
			},
			func(i int) (string, string) { return fmt.Sprintf("doc%d", i), fmt.Sprintf("doc%d", 1-i) }},
		{"elasticsearch", "docker.elastic.co/elasticsearch/elasticsearch:8.17.0",
			`"ports":{"http":9200},"memory":"1536m","ready_timeout":180,"env":{"discovery.type":"single-node","xpack.security.enabled":"false","ES_JAVA_OPTS":"-Xms256m -Xmx512m"},"ready_cmd":["curl","-sf","localhost:9200/_cluster/health"]`,
			func(i int) []string { return []string{"curl", "-sf", "-XPUT", fmt.Sprintf("localhost:9200/idx%d", i)} },
			func(int) []string { return []string{"curl", "-sf", "localhost:9200/_cat/indices"} },
			func(i int) (string, string) { return fmt.Sprintf("idx%d", i), fmt.Sprintf("idx%d", 1-i) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := testApp(t, 3)
			if !a.D.ImageExists(c.image) {
				t.Skipf("%s is not present: %s", c.image, a.D.PullHint(c.image))
			}
			p, repo := repoWith(t, `{"name":"selftest","services":{"svc":{"kind":"generic","image":"`+c.image+`",`+c.svc+`}},"env":{"ADDR":"{svc_addr}"}}`)
			res := make([]*Result, 2)
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i := range res {
				wg.Go(func() {
					res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
				})
			}
			wg.Wait()
			for i, e := range errs {
				if e != nil {
					t.Fatalf("lease %d: %v", i, e)
				}
			}
			for i, r := range res {
				name := "agentbed-" + r.ID + "-svc"
				if _, err := a.D.Run(60*time.Second, append([]string{"exec", name}, c.mark(i)...)...); err != nil {
					t.Fatalf("mark: %v", err)
				}
				mt, _ := a.D.Run(30*time.Second, "inspect", "--format", `{{range .Mounts}}{{.Type}} {{end}}`, name)
				if strings.Contains(mt, "volume") || strings.Contains(mt, "bind") {
					t.Fatalf("lease %s has a volume or bind mount: %q", r.ID, mt)
				}
			}
			for i, r := range res {
				name := "agentbed-" + r.ID + "-svc"
				got, err := a.D.Run(60*time.Second, append([]string{"exec", name}, c.list(i)...)...)
				has, lacks := c.want(i)
				if err != nil || !strings.Contains(got, has) || strings.Contains(got, lacks) {
					t.Fatalf("lease %s lists %q (%v): want %s and not %s", r.ID, got, err, has, lacks)
				}
				st, _ := a.D.Run(30*time.Second, "stats", "--no-stream", "--format", "{{.MemUsage}}", name)
				t.Logf("%s lease %s on %s: memory %s, host probe %v", c.name, r.ID, r.Services["svc"].Addr, st, tcpProbe(r.Services["svc"].Addr))
			}
		})
	}
}

// kvGet reads a key of the Redis in a lease container.
func kvGet(t *testing.T, a *App, container, key string) string {
	t.Helper()
	out, err := a.D.Run(30*time.Second, "exec", container, "redis-cli", "get", key)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A generic service with a snapshot, seeded by a migrate command from a fixture file: Redis with its data in /data. The
// service is not Postgres or MySQL, so this covers the copy step, the owner read from the data directory, the image's
// own entrypoint run by the lease, reset on the same ports, and a changed fixture being loaded by reset.
func TestDockerGenericSnapshotSeedAndReset(t *testing.T) {
	a := testApp(t, 2)
	if !a.D.ImageExists("redis:7-alpine") {
		t.Skip("redis:7-alpine is not present: " + a.D.PullHint("redis:7-alpine"))
	}
	seed := `echo "$DOCKER_HOST|$DOCKER_CONTEXT" > dockerenv.txt; perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new("127.0.0.1:$ENV{KV_PORT}") or die "connect"; print $s "SET k $ARGV[0]\r\nSAVE\r\n"; $x=<$s>; $y=<$s>; die "reply $x $y" unless $y=~/^\+OK/' "$(cat fixtures/v.txt)"`
	sb, _ := json.Marshal(seed)
	p, repo := repoWith(t, `{"name":"selftest","services":{
		"kv":{"kind":"generic","image":"redis:7-alpine","ports":{"main":6379},"snapshot":"/data","command":["redis-server","--appendonly","no"]},
		"cache":{"kind":"redis"}},
		"migrate":[["sh","-c",`+string(sb)+`]],"key_paths":["fixtures"],"env":{"KV_PORT":"{kv_port}"}}`)
	setFixture := func(v string) {
		os.MkdirAll(filepath.Join(repo, "fixtures"), 0o755)
		if err := os.WriteFile(filepath.Join(repo, "fixtures", "v.txt"), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
		// a new golden key every run: the seed and the copy must run, not be skipped by a cache hit from the last run
		os.WriteFile(filepath.Join(repo, "fixtures", "nonce"), []byte(fmt.Sprint(time.Now().UnixNano())), 0o644)
	}
	setFixture("one")
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	kv := "agentbed-" + r.ID + "-kv"
	if got := kvGet(t, a, kv, "k"); got != "one" {
		t.Fatalf("the seeded value is in the lease: %q", got)
	}
	tags, _ := a.EnsureGolden(p, repo)
	if _, err := a.D.Run(30*time.Second, "volume", "inspect", "agentbed-build-"+tags["kv"][strings.LastIndex(tags["kv"], ":")+1:]+"-kv"); err == nil {
		t.Error("the build volume must be removed after the build")
	}
	// a migrate command that runs docker must reach the daemon estol uses
	if b, _ := os.ReadFile(filepath.Join(repo, "dockerenv.txt")); (a.D.Host != "" && !strings.HasPrefix(string(b), a.D.Host+"|")) || (a.D.Host == "" && a.D.Context != "" && !strings.HasSuffix(strings.TrimSpace(string(b)), "|"+a.D.Context)) {
		t.Errorf("the migrate command must see the daemon estol uses (host %q, context %q): %q", a.D.Host, a.D.Context, b)
	}
	port := r.Env["ESTOL_KV_PORT"]
	oldID, _ := a.D.Run(15*time.Second, "inspect", "-f", "{{.Id}}", kv)
	labels := func() string {
		out, err := a.D.Run(15*time.Second, "inspect", "-f", "{{json .Config.Labels}}", kv)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	oldLabels := labels()

	// the test changes its data; reset puts the golden data back, on the same host port, in the same lease
	if _, err := a.D.Run(30*time.Second, "exec", kv, "redis-cli", "set", "k", "changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reset(p, repo, r.ID, []string{"cache"}); err == nil || !strings.Contains(err.Error(), "no golden image") {
		t.Errorf("a service without a golden image cannot be reset: %v", err)
	}
	done, err := a.Reset(p, repo, r.ID, nil)
	if err != nil || len(done) != 1 || done[0] != "kv" {
		t.Fatalf("reset: %v %v", done, err)
	}
	if got := kvGet(t, a, kv, "k"); got != "one" {
		t.Errorf("reset must bring back the golden data: %q", got)
	}
	if id, _ := a.D.Run(15*time.Second, "inspect", "-f", "{{.Id}}", kv); id == oldID {
		t.Error("reset must make a new container")
	}
	if got := labels(); got != oldLabels { // among them the memory budget: without it the lease counts as a small one
		t.Errorf("reset must keep every label of the container:\n%s\nwas\n%s", got, oldLabels)
	}
	l, _ := a.Find(r.ID)
	if l == nil || l.Svc["kv"] == nil || strconv.Itoa(l.Svc["kv"].Ports[6379]) != port {
		t.Errorf("reset must keep the host port %s: %+v", port, l)
	}
	if l != nil && !l.Expires.Truncate(time.Second).Equal(r.Expires.Truncate(time.Second)) {
		t.Errorf("reset must keep the expiry: %v != %v", l.Expires, r.Expires)
	}

	// a changed fixture is a new golden image, loaded by reset
	setFixture("two")
	if _, err := a.Reset(p, repo, r.ID, []string{"kv"}); err != nil {
		t.Fatal(err)
	}
	if got := kvGet(t, a, kv, "k"); got != "two" {
		t.Errorf("reset after a changed fixture: %q", got)
	}
	if err := a.Down(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reset(p, repo, r.ID, nil); err != errNoLease {
		t.Errorf("reset of a removed lease: %v", err)
	}
}

// A generic service with a golden image and a port estol picks (0): the golden image is built with the port picked for the build
// container, the leases start from its data on ports of their own, and so do a reset and a claim of a warm lease. Redis serves on the
// port it is told ({self_main_port}).
func TestDockerSnapshotServiceOnAPortEstolPicks(t *testing.T) {
	a := testApp(t, 4)
	if !a.D.ImageExists("redis:7-alpine") {
		t.Skip("redis:7-alpine is not present: " + a.D.PullHint("redis:7-alpine"))
	}
	seed := `echo "$KV_PORT" > buildport.txt; perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new("127.0.0.1:$ENV{KV_PORT}") or die "connect"; print $s "SET k one\r\nSAVE\r\n"; $x=<$s>; $y=<$s>; die "reply $x $y" unless $y=~/^\+OK/'`
	sb, _ := json.Marshal(seed)
	p, repo := repoWith(t, `{"name":"selftest","services":{
		"kv":{"kind":"generic","image":"redis:7-alpine","ports":{"main":0},"snapshot":"/data","command":["redis-server","--port","{self_main_port}","--appendonly","no"]}},
		"migrate":[["sh","-c",`+string(sb)+`]],"key_paths":["testdata"],"env":{"KV_PORT":"{kv_port}"}}`)
	res := make([]*Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range res {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		})
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("lease %d: %v", i, e)
		}
	}
	b, _ := os.ReadFile(filepath.Join(repo, "buildport.txt"))
	buildPort := strings.TrimSpace(string(b))
	port := func(r *Result) int { return r.Services["kv"].Ports["main"] }
	get := func(r *Result) string {
		t.Helper()
		out, err := a.D.Run(30*time.Second, "exec", "agentbed-"+r.ID+"-kv", "redis-cli", "-p", strconv.Itoa(port(r)), "get", "k")
		if err != nil {
			t.Fatalf("lease %s: %v", r.ID, err)
		}
		return out
	}
	// the two leases have ports of their own, so at least one of them is not the build's (a lease may get the build's number by chance)
	if buildPort == "" || port(res[0]) == port(res[1]) {
		t.Fatalf("the two leases have ports %d and %d, the build %q", port(res[0]), port(res[1]), buildPort)
	}
	for _, r := range res {
		if r.Env["KV_PORT"] != strconv.Itoa(port(r)) || !tcpReady(r.Services["kv"].Addr) || get(r) != "one" {
			t.Fatalf("lease %s: env %v services %+v value %q", r.ID, r.Env, r.Services, get(r))
		}
	}
	t.Logf("build port %s, lease ports %d and %d", buildPort, port(res[0]), port(res[1]))

	// a reset puts the golden data back, on the same port
	kv := "agentbed-" + res[0].ID + "-kv"
	if _, err := a.D.Run(30*time.Second, "exec", kv, "redis-cli", "-p", strconv.Itoa(port(res[0])), "set", "k", "changed"); err != nil {
		t.Fatal(err)
	}
	if done, err := a.Reset(p, repo, res[0].ID, nil); err != nil || len(done) != 1 {
		t.Fatalf("reset: %v %v", done, err)
	}
	l, _ := a.Find(res[0].ID)
	if got := get(res[0]); got != "one" || l == nil || l.Svc["kv"] == nil || l.Svc["kv"].Ports[port(res[0])] != port(res[0]) || !tcpReady(res[0].Services["kv"].Addr) {
		t.Errorf("reset: value %q, lease %+v", got, l)
	}
	if got := get(res[1]); got != "one" {
		t.Errorf("the other lease: %q", got)
	}

	// a warm lease is made with ports of its own and claimed with them
	if err := a.Down(res[1].ID); err != nil {
		t.Fatal(err)
	}
	member := fillN(t, a, p, repo, 1)[0]
	c, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != member || !tcpReady(c.Services["kv"].Addr) || c.Env["KV_PORT"] != strconv.Itoa(port(c)) || get(c) != "one" {
		t.Errorf("claim of %s: %+v env %v value %q", member, c, c.Env, get(c))
	}

	// a claimed lease can be reset too: it keeps the ports it was made with (the label of the picked ports stays on it)
	if _, err := a.D.Run(30*time.Second, "exec", "agentbed-"+c.ID+"-kv", "redis-cli", "-p", strconv.Itoa(port(c)), "set", "k", "changed"); err != nil {
		t.Fatal(err)
	}
	if done, err := a.Reset(p, repo, c.ID, nil); err != nil || len(done) != 1 {
		t.Fatalf("reset of the claimed lease: %v %v", done, err)
	}
	if l, _ := a.Find(c.ID); l == nil || l.Svc["kv"] == nil || l.Svc["kv"].Ports[port(c)] != port(c) || len(l.Picked) != 1 || l.Picked[0] != port(c) || get(c) != "one" || !tcpReady(c.Services["kv"].Addr) {
		t.Errorf("reset of the claimed lease: value %q, lease %+v", get(c), l)
	}
}

// The golden build writes the size of the data on each image (a Postgres service and a generic one), and a lease is budgeted by it.
func TestDockerGoldenImagesSayTheirData(t *testing.T) {
	a := testApp(t, 3)
	for _, img := range []string{"redis:7-alpine", "postgres:16-alpine"} {
		if !a.D.ImageExists(img) {
			t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
		}
	}
	seed := `perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new("127.0.0.1:$ENV{KV_PORT}") or die "connect"; print $s "SET k v\r\nSAVE\r\n"; $x=<$s>; $y=<$s>; die "reply $x $y" unless $y=~/^\+OK/'`
	sb, _ := json.Marshal(seed)
	p, repo := repoWith(t, `{"name":"selftest","services":{
		"db":{"kind":"postgres","init_sql_files":["testdata/init.sql"]},
		"kv":{"kind":"generic","image":"redis:7-alpine","ports":{"main":6379},"snapshot":"/data","command":["redis-server","--appendonly","no"]}},
		"migrate":[["sh","-c",`+string(sb)+`]],"key_paths":["testdata"],"env":{"KV_PORT":"{kv_port}"}}`)
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	tags, _, err := a.goldenTags(p, repo)
	if err != nil {
		t.Fatal(err)
	}
	data := a.goldenDataMiB(p, tags)
	if len(data) != 2 || data["db"] < 1 || data["kv"] < 1 || data["db"] > 500 || data["kv"] > 50 {
		t.Errorf("the golden images say they hold %v MiB (a Postgres data directory and one Redis key)", data)
	}
	l, _ := a.Find(r.ID)
	if l == nil || l.Weight != leaseWeightWithData(p, data) || l.Weight < leaseWeightMiB(p) {
		t.Fatalf("the lease is budgeted %+v, want %d (%v)", l, leaseWeightWithData(p, data), data)
	}
	t.Logf("data %v MiB, budget %d MiB", data, l.Weight)
}

// A Postgres golden image built after a big load holds the WAL segment in use and not the segments the load left for reuse (the build
// container runs wal_recycle=off), while the label still says what the data directory held before the build container stopped, so the budget
// weight of a lease does not drop with the image.
func TestDockerPostgresGoldenDropsTheWALThatALoadLeft(t *testing.T) {
	a := testApp(t, 3)
	const img = "postgres:16-alpine"
	if !a.D.ImageExists(img) {
		t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
	}
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, "testdata"), 0o755)
	load := "create table wal_filler (id int, pad text);\ninsert into wal_filler select g, repeat('x', 400) from generate_series(1, 300000) g;\n"
	os.WriteFile(filepath.Join(repo, "testdata", "load.sql"), []byte(load), 0o644)
	os.WriteFile(filepath.Join(repo, "testdata", "nonce"), []byte(fmt.Sprint(time.Now().UnixNano())), 0o644) // a new golden key every run: the image is built now, not found
	os.WriteFile(filepath.Join(repo, ".estol.json"), []byte(`{"name":"selftest","services":{"db":{"kind":"postgres","init_sql_files":["testdata/load.sql"]}},"key_paths":["testdata"]}`), 0o644)
	p, root, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.Up(UpOpts{Profile: p, RepoDir: root, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	tags, _, err := a.goldenTags(p, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Down(r.ID); a.D.Run(60*time.Second, "rmi", tags["db"]) }) // the image holds 180 MiB and has a key of its own every run
	out, err := a.D.Run(90*time.Second, "run", "--rm", "--pull", "never", "--entrypoint", "sh", tags["db"], "-c", `ls /golden/pg_wal | grep -c '^[0-9A-F]\{24\}$'; du -sk /golden | cut -f1`)
	f := strings.Fields(out)
	if err != nil || len(f) != 2 {
		t.Fatalf("reading the WAL segments and the size of the golden image: %q (%v)", out, err)
	}
	segs, err1 := strconv.Atoi(f[0])
	kb, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		t.Fatalf("reading the WAL segments and the size of the golden image: %q", out)
	}
	label := a.goldenDataMiB(p, tags)["db"]
	if segs > 2 {
		t.Errorf("the golden image holds %d WAL segments after a load that writes more than 100 MiB of WAL; the build container should not keep the ones the load left for reuse", segs)
	}
	if label < (kb+1023)/1024+48 {
		t.Errorf("the label says %d MiB and the image holds %d MiB: the label is read before the build container stops and should still count the WAL the load left (the budget weight of a lease does not drop with the image)", label, (kb+1023)/1024)
	}
	t.Logf("%d WAL segments, image data %d MiB, label %d MiB", segs, (kb+1023)/1024, label)
}

// Kafka with a golden image and a port estol picks: a topic with records is in the golden image, two leases run from it at the same time, each
// advertising its own port, which is not the one the data was written with (at least one of them), and the data is the same in both
// until one of them changes it. A reset starts the broker on its port again, and a warm lease is claimed with the port it was made with.
func TestDockerKafkaSnapshotOnAPortEstolPicks(t *testing.T) {
	const img = "apache/kafka:3.9.0"
	a := testApp(t, 4)
	if !a.D.ImageExists(img) {
		t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
	}
	kafka := func(script string, args ...string) (string, error) { // a client of the VM's host network: it reaches the port the broker advertises
		return a.D.Run(180*time.Second, append([]string{"run", "--rm", "--pull", "never", "--network", "host", img, "/opt/kafka/bin/" + script}, args...)...)
	}
	seed := `set -e; echo "$KAFKA_BROKERS" > buildaddr.txt
docker run --rm --pull never --network host ` + img + ` /opt/kafka/bin/kafka-topics.sh --bootstrap-server "$KAFKA_BROKERS" --create --topic t1 --partitions 1 >/dev/null
docker run --rm --pull never --network host ` + img + ` /opt/kafka/bin/kafka-producer-perf-test.sh --topic t1 --num-records 1000 --record-size 100 --throughput -1 --producer-props bootstrap.servers="$KAFKA_BROKERS" >/dev/null`
	sb, _ := json.Marshal(seed)
	p, repo := repoWith(t, `{"name":"selftest","services":{"kafka":{"kind":"generic","image":"`+img+`","memory":"1g","ports":{"main":0},"ready_timeout":120,"snapshot":"/var/lib/kafka/data",
		"env":{"KAFKA_NODE_ID":"1","KAFKA_PROCESS_ROLES":"broker,controller","KAFKA_LISTENERS":"PLAINTEXT://:{self_main_port},CONTROLLER://:9093",
			"KAFKA_ADVERTISED_LISTENERS":"PLAINTEXT://{self_host}:{self_main_port}","KAFKA_CONTROLLER_LISTENER_NAMES":"CONTROLLER",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":"CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT","KAFKA_CONTROLLER_QUORUM_VOTERS":"1@localhost:9093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":"1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":"0","KAFKA_HEAP_OPTS":"-Xms256m -Xmx400m","KAFKA_LOG_DIRS":"/var/lib/kafka/data"},
		"ready_cmd":["/opt/kafka/bin/kafka-broker-api-versions.sh","--bootstrap-server","localhost:{self_main_port}"]}},
		"migrate":[["sh","-c",`+string(sb)+`]],"key_paths":["testdata"],"env":{"KAFKA_BROKERS":"{kafka_addr}"}}`)
	res := make([]*Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range res {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		})
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("lease %d: %v", i, e)
		}
	}
	b, _ := os.ReadFile(filepath.Join(repo, "buildaddr.txt"))
	buildAddr := strings.TrimSpace(string(b))
	addr := func(r *Result) string { return r.Services["kafka"].Addr }
	// the end offset of partition 0 of t1, read by a client on the host network of the VM through the address the broker advertises
	end := func(r *Result) string {
		t.Helper()
		out, err := kafka("kafka-get-offsets.sh", "--bootstrap-server", addr(r), "--topic", "t1")
		if err != nil {
			t.Fatalf("lease %s on %s: %v", r.ID, addr(r), err)
		}
		return strings.TrimSpace(out)
	}
	if buildAddr == "" || addr(res[0]) == addr(res[1]) { // so at least one of them is not the build's
		t.Fatalf("the two leases have addresses %s and %s, the build %q", addr(res[0]), addr(res[1]), buildAddr)
	}
	for _, r := range res {
		if r.Env["KAFKA_BROKERS"] != addr(r) || !tcpReady(addr(r)) {
			t.Fatalf("lease %s: env %v services %+v", r.ID, r.Env, r.Services)
		}
		if got := end(r); got != "t1:0:1000" {
			t.Fatalf("lease %s on %s: the end offset is %q, want t1:0:1000", r.ID, addr(r), got)
		}
	}
	t.Logf("build %s, leases %s and %s", buildAddr, addr(res[0]), addr(res[1]))

	// a write to one lease stays in it
	if _, err := kafka("kafka-producer-perf-test.sh", "--topic", "t1", "--num-records", "10", "--record-size", "100", "--throughput", "-1", "--producer-props", "bootstrap.servers="+addr(res[0])); err != nil {
		t.Fatal(err)
	}
	if got := end(res[0]); got != "t1:0:1010" {
		t.Errorf("after 10 more records: %q", got)
	}
	if got := end(res[1]); got != "t1:0:1000" {
		t.Errorf("the other lease must not see them: %q", got)
	}
	// a reset puts the golden data back, on the same port
	if done, err := a.Reset(p, repo, res[0].ID, nil); err != nil || len(done) != 1 {
		t.Fatalf("reset: %v %v", done, err)
	}
	if got := end(res[0]); got != "t1:0:1000" || !tcpReady(addr(res[0])) {
		t.Errorf("after reset: %q", got)
	}
	// a warm lease is made with a port of its own and claimed with it
	if err := a.Down(res[1].ID); err != nil {
		t.Fatal(err)
	}
	member := fillN(t, a, p, repo, 1)[0]
	c, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != member || c.Env["KAFKA_BROKERS"] != addr(c) {
		t.Fatalf("claim of %s: %+v env %v", member, c, c.Env)
	}
	if got := end(c); got != "t1:0:1000" {
		t.Errorf("claimed lease: %q", got)
	}
}

// A snapshot path that holds no data (not the data directory of the service) is an error at build time, not a lease that
// starts empty without saying so.
func TestDockerGenericSnapshotOfAnEmptyDirectory(t *testing.T) {
	a := testApp(t, 1)
	if !a.D.ImageExists("redis:7-alpine") {
		t.Skip("redis:7-alpine is not present")
	}
	p, repo := repoWith(t, `{"name":"selftest","services":{
		"kv":{"kind":"generic","image":"redis:7-alpine","ports":{"main":6379},"snapshot":"/srv/nothing"}}}`)
	if _, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour}); err == nil || !strings.Contains(err.Error(), "holds no file after the service ran") {
		t.Fatalf("want the empty-directory error: %v", err)
	}
	if n := len(mine(a)); n != 0 {
		t.Errorf("%d leases left", n)
	}
}

// A generic snapshot build keeps its data on a named volume. One that a crashed build left is removed by gc once it has expired;
// one that is still within its time is left alone.
func TestDockerGCRemovesExpiredBuildVolumes(t *testing.T) {
	a := testApp(t, 1)
	old, fresh := fmt.Sprintf("agentbed-build-test-old-%d", os.Getpid()), fmt.Sprintf("agentbed-build-test-new-%d", os.Getpid())
	t.Cleanup(func() { a.D.Run(30*time.Second, "volume", "rm", "-f", old, fresh) })
	for name, exp := range map[string]time.Time{old: time.Now().Add(-time.Minute), fresh: time.Now().Add(time.Hour)} {
		if _, err := a.D.Run(30*time.Second, "volume", "create", "--label", lRole+"=build", "--label", lExpires+"="+strconv.FormatInt(exp.Unix(), 10), name); err != nil {
			t.Fatal(err)
		}
	}
	a.ReapBuildVolumes(time.Now())
	if _, err := a.D.Run(30*time.Second, "volume", "inspect", old); err == nil {
		t.Error("the expired build volume must be removed")
	}
	if _, err := a.D.Run(30*time.Second, "volume", "inspect", fresh); err != nil {
		t.Errorf("a build volume within its time must stay: %v", err)
	}
}

// How a test suite uses reset: from inside `estol run`, between two test cases, on a lease that has a Postgres and a
// generic snapshot service. Both go back to the golden data, on the same host ports, and the run goes on and ends with
// the command's own exit code.
func TestDockerResetInsideRunPostgresAndGeneric(t *testing.T) {
	bin := buildBin(t)
	a := testApp(t, 2)
	if !a.D.ImageExists("redis:7-alpine") {
		t.Skip("redis:7-alpine is not present: " + a.D.PullHint("redis:7-alpine"))
	}
	seed := `perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new("127.0.0.1:$ENV{KV_PORT}") or die "connect"; print $s "SET k one\r\nSAVE\r\n"; $x=<$s>; $y=<$s>; die "reply $x $y" unless $y=~/^\+OK/'`
	sb, _ := json.Marshal(seed)
	_, repo := repoWith(t, `{"name":"selftest","services":{
		"pg":{"kind":"postgres","init_sql_files":["testdata/init.sql"]},
		"kv":{"kind":"generic","image":"redis:7-alpine","ports":{"main":6379},"snapshot":"/data","command":["redis-server","--appendonly","no"]}},
		"migrate":[["sh","-c",`+string(sb)+`]],"key_paths":["testdata"],"env":{"KV_PORT":"{kv_port}"}}`)
	sync := t.TempDir()
	script := `T="$SYNC"; touch "$T/ready"; while [ ! -f "$T/go" ]; do sleep 0.2; done
"$BIN" reset "$ESTOL_LEASE" >"$T/reset.out" 2>&1; echo $? >"$T/rc"; touch "$T/done"; while [ ! -f "$T/exit" ]; do sleep 0.2; done; exit 3`
	c := exec.Command(bin, "run", "--", "sh", "-c", script)
	c.Dir = repo
	c.Env = append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir(), "SYNC="+sync, "BIN="+bin)
	var out strings.Builder
	c.Stdout, c.Stderr = &out, &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	t.Cleanup(func() { c.Process.Kill() })
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(sync, name)); return err == nil }
	waitFor(t, 120*time.Second, func() bool { return exists("ready") })
	ls := mine(a)
	if len(ls) != 1 {
		t.Fatalf("one lease expected: %+v\n%s", ls, out.String())
	}
	id := ls[0].ID
	pg, kv := "agentbed-"+id+"-pg", "agentbed-"+id+"-kv"
	ports := func() string {
		l, _ := a.Find(id)
		return fmt.Sprint(l.Svc["pg"].Ports, l.Svc["kv"].Ports)
	}
	before := ports()
	psql(t, a, pg, "test-db", "insert into marker(who) values ('changed')")
	if _, err := a.D.Run(30*time.Second, "exec", kv, "redis-cli", "set", "k", "changed"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sync, "go"), nil, 0o644)
	waitFor(t, 180*time.Second, func() bool { return exists("done") })
	if rc, _ := os.ReadFile(filepath.Join(sync, "rc")); strings.TrimSpace(string(rc)) != "0" {
		b, _ := os.ReadFile(filepath.Join(sync, "reset.out"))
		t.Fatalf("estol reset inside run: exit %q: %s", rc, b)
	}
	if got := psql(t, a, pg, "test-db", "select count(*), min(who) from marker"); got != "1|golden" {
		t.Errorf("postgres after reset: %q", got)
	}
	if got := kvGet(t, a, kv, "k"); got != "one" {
		t.Errorf("generic service after reset: %q", got)
	}
	if after := ports(); after != before {
		t.Errorf("host ports changed by reset: %s -> %s", before, after)
	}
	os.WriteFile(filepath.Join(sync, "exit"), nil, 0o644)
	select {
	case err := <-exited:
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
			t.Errorf("run must end with the command's own exit code (3): %v\n%s", err, out.String())
		}
	case <-time.After(60 * time.Second):
		t.Fatal("run did not end")
	}
	if strings.Contains(out.String(), "LOST") {
		t.Errorf("run reported a lost lease: %s", out.String())
	}
	if left := mine(a); len(left) != 0 {
		t.Errorf("leases left: %+v", left)
	}
}

// Postgres and MySQL leases have the golden data, and reset gives it back after a test changed it: a row added, a row
// deleted, a table dropped and a database created. The host ports stay.
func TestDockerResetPostgresAndMySQL(t *testing.T) {
	a := testApp(t, 2)
	for _, img := range []string{"mysql:8.4", "postgres:16-alpine"} {
		if !a.D.ImageExists(img) {
			t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
		}
	}
	p, repo := repoWith(t, `{"name":"selftest","services":{
		"db":{"kind":"mysql","database":"app","databases":["app_e2e"],"init_sql_files":["testdata/mysql_init.sql"]},
		"pg":{"kind":"postgres","init_sql_files":["testdata/init.sql"]}},"key_paths":["testdata"]}`)
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	pg, db := "agentbed-"+r.ID+"-pg", "agentbed-"+r.ID+"-db"
	golden := func(when string) {
		t.Helper()
		if got := psql(t, a, pg, "test-db", "select count(*), min(who) from marker"); got != "1|golden" {
			t.Errorf("%s: postgres marker: %q", when, got)
		}
		if got := mysqlOut(t, a, db, "app", "select count(*), min(who) from marker"); got != "1\tgolden" {
			t.Errorf("%s: mysql marker: %q", when, got)
		}
		if got := mysqlOut(t, a, db, "app", "select count(*) from information_schema.schemata where schema_name = 'app_e2e'"); got != "1" {
			t.Errorf("%s: mysql extra database app_e2e: %q", when, got)
		}
		if got := mysqlOut(t, a, db, "app", "select count(*) from information_schema.schemata where schema_name = 'scratch'"); got != "0" {
			t.Errorf("%s: mysql database scratch must not exist: %q", when, got)
		}
	}
	ports := func() string {
		l, _ := a.Find(r.ID)
		return fmt.Sprint(l.Svc["pg"].Ports, l.Svc["db"].Ports)
	}
	golden("after up")
	before := ports()
	for round, names := range [][]string{{"db"}, {"pg"}, nil} { // each alone, then both
		psql(t, a, pg, "test-db", "insert into marker(who) values ('changed'); delete from marker where who = 'golden'")
		psql(t, a, pg, "test-db", "create table if not exists scratch(x int)")
		mysqlOut(t, a, db, "app", "insert into marker(who) values ('changed'); delete from marker where who = 'golden'; create database if not exists scratch")
		done, err := a.Reset(p, repo, r.ID, names)
		if err != nil {
			t.Fatalf("round %d reset %v: %v", round, names, err)
		}
		want := len(names)
		if want == 0 {
			want = 2
		}
		if len(done) != want {
			t.Errorf("round %d: reset %v returned %v", round, names, done)
		}
		// a service that was not named keeps the changes: reset touches only what it was asked to
		switch fmt.Sprint(names) {
		case "[db]":
			if got := psql(t, a, pg, "test-db", "select count(*), min(who) from marker"); got != "1|changed" {
				t.Errorf("reset of db alone must leave postgres as it was: %q", got)
			}
			psql(t, a, pg, "test-db", "delete from marker; insert into marker(who) values ('golden'); drop table scratch")
			if got := mysqlOut(t, a, db, "app", "select count(*), min(who) from marker"); got != "1\tgolden" {
				t.Errorf("reset of db: %q", got)
			}
		case "[pg]":
			if got := mysqlOut(t, a, db, "app", "select count(*), min(who) from marker"); got != "1\tchanged" {
				t.Errorf("reset of pg alone must leave mysql as it was: %q", got)
			}
			mysqlOut(t, a, db, "app", "delete from marker; insert into marker(who) values ('golden'); drop database scratch")
		default:
			golden("after reset of both")
		}
	}
	if after := ports(); after != before {
		t.Errorf("host ports changed by reset: %s -> %s", before, after)
	}
	golden("at the end")
}

// A declared weight is what a lease of the profile is budgeted, carries in its label, and what the next lease is refused by.
func TestDockerDeclaredWeightIsAdmittedAndCarried(t *testing.T) {
	a := testApp(t, 10)
	redis := func(extra string) Profile {
		p, _, err := LoadProfile(write(t, t.TempDir(), "p.json", `{"name":"selftest",`+extra+`"services":{"r":{"kind":"redis","memory":"128m"}}}`), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	declared, plain := redis(`"weight_mib":1000,`), redis("") // budgets 1000 and 400 MiB
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 1000 + 400 // room for one declared lease and one plain, not for two declared
	up := func(p Profile) (*Result, error) {
		return a.Up(UpOpts{Profile: p, TTL: time.Hour, OwnerPID: os.Getpid()})
	}
	d1, err := up(declared)
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := a.Find(d1.ID); l == nil || l.Weight != 1000 {
		t.Fatalf("the lease must carry the declared budget: %+v", l)
	}
	if _, err := up(declared); err == nil || !strings.Contains(err.Error(), "no capacity") || !strings.Contains(err.Error(), "budgeted 1000 MiB") {
		t.Fatalf("a second declared lease must be refused with the numbers, got %v", err)
	}
	p1, err := up(plain)
	if err != nil {
		t.Fatalf("a plain lease fits beside the declared one (so the refusal above was the declared figure): %v", err)
	}
	if l, _ := a.Find(p1.ID); l == nil || l.Weight != 400 {
		t.Fatalf("a profile that declares nothing keeps its budget: %+v", l)
	}
	a.Down(d1.ID)
	a.Down(p1.ID)
}

// The learned weight, end to end on a real daemon: a lease that ends is read through `docker exec ... cat memory.peak`, the figure
// is kept, and the next leases of the profile are budgeted at it. Redis with a 1 GiB limit (weight by limits 457 MiB) so that a
// learned figure can be above it; the readings of the other tests' leases are not in this state dir.
func TestDockerLearnedWeight(t *testing.T) {
	a := testApp(t, 12)
	p, _, err := LoadProfile(write(t, t.TempDir(), "p.json", `{"name":"selftest","services":{"r":{"kind":"redis","memory":"1g"}}}`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 2900 // room for 2900 MiB of leases
	up := func() (*Result, error) { return a.Up(UpOpts{Profile: p, TTL: time.Hour, OwnerPID: os.Getpid()}) }
	idle := func() (ids []string, err error) { // idle leases until the first refusal
		for len(ids) < 20 {
			r, e := up()
			if e != nil {
				return ids, e
			}
			ids = append(ids, r.ID)
		}
		return ids, nil
	}
	downAll := func(ids []string) {
		for _, id := range ids {
			a.Down(id)
		}
	}
	// (a) nothing learned: 2900 / 457 leases
	ids, _ := idle()
	if want := 2900 / 457; len(ids) != want {
		t.Errorf("without a file: %d idle leases, want %d", len(ids), want)
	}
	downAll(ids)
	if _, err := os.Stat(a.learnedPath()); err == nil {
		t.Fatal("a learned file exists before any lease ended through Release")
	}
	// (b) a lease that writes keys: Release reads about what the container's own memory.peak says
	r, err := up()
	if err != nil {
		t.Fatal(err)
	}
	c := svcContainer(r.ID, "r")
	if _, err := a.D.Run(2*time.Minute, "exec", c, "redis-benchmark", "-q", "-t", "set", "-d", "500", "-r", "100000", "-n", "100000"); err != nil {
		t.Fatalf("redis-benchmark: %v", err)
	}
	peak, err := a.D.Run(10*time.Second, "exec", c, "cat", peakFile)
	if err != nil {
		t.Skipf("no %s in the container (a kernel before 5.19 or cgroup v1: estol reads nothing there): %v", peakFile, err)
	}
	want, _ := parsePeak(peak)
	if err := a.Release(r.ID); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Unix() / 86400
	got := a.readLearned().Profiles[learnKey("selftest", []string{"r"})][today]
	if wantMiB := int(want >> 20); got < 20 || got < wantMiB || got > wantMiB+3 {
		t.Errorf("recorded %d MiB, the container said %d MiB just before", got, wantMiB)
	}
	// (c) a synthetic 640 MiB reading: leases are budgeted at 660 (640 + 3%), so 2900 / 660 of them fit and the next one is refused by name
	a.recordPeak(learnKey("selftest", []string{"r"}), 640, time.Now())
	ids, err = idle()
	if n := 2900 / 660; len(ids) != n {
		t.Errorf("with 640 learned: %d idle leases, want %d", len(ids), n)
	}
	if err == nil || !strings.Contains(err.Error(), "no capacity") || !strings.Contains(err.Error(), "660 MiB") {
		t.Errorf("the refusal must name the learned weight: %v", err)
	}
	for _, id := range ids {
		if l, _ := a.Find(id); l == nil || l.Weight != 660 {
			t.Errorf("lease %s: %+v, want weight 660", id, l)
		}
	}
	downAll(ids)
	// (d) ESTOL_MAX: nothing is read, nothing is written
	before, _ := os.ReadFile(a.learnedPath())
	fixed := *a
	fixed.MaxFixed = true
	r, err = fixed.Up(UpOpts{Profile: p, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	a.D.Run(30*time.Second, "exec", svcContainer(r.ID, "r"), "redis-benchmark", "-q", "-t", "set", "-n", "20000")
	if err := fixed.Release(r.ID); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(a.learnedPath()); string(after) != string(before) {
		t.Errorf("ESTOL_MAX changed the file: %s -> %s", before, after)
	}
}
