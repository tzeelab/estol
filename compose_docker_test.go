//go:build docker

package main

import (
	"bytes"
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

func needCompose(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		t.Skipf("docker compose: %v %s", err, out)
	}
}

// composeRepo is a repo with a compose file and a profile named selftest.
func composeRepo(t *testing.T, file, profile string) (Profile, string) {
	t.Helper()
	repo := t.TempDir()
	write(t, repo, "c.yml", file)
	write(t, repo, "conf", "from the repo")
	p, root, err := LoadProfile(write(t, repo, ".estol.json", profile), repo)
	if err != nil {
		t.Fatal(err)
	}
	return p, root
}

// leftovers are the containers, networks and volumes of the lease.
func leftovers(t *testing.T, a *App, id string) string {
	t.Helper()
	var all []string
	for _, c := range [][]string{{"ps", "-aq"}, {"network", "ls", "-q"}, {"volume", "ls", "-q"}} {
		out, err := a.D.Run(30*time.Second, append(c, "--filter", "label="+vLease+"="+id)...)
		if err != nil {
			t.Fatal(err)
		}
		if out != "" {
			all = append(all, c[0]+": "+out)
		}
	}
	return strings.Join(all, " ")
}

func in(t *testing.T, a *App, id, svc string, cmd ...string) string {
	t.Helper()
	out, err := a.D.Run(30*time.Second, append([]string{"exec", svcContainer(id, svc)}, cmd...)...)
	if err != nil {
		t.Fatalf("%s %v: %v", svc, cmd, err)
	}
	return out
}

// Everything here collides when the file is started twice as it is: host ports, container names, a named volume.
const collidingFile = `
services:
  main_db:
    image: redis:7-alpine
    container_name: estol-selftest-db
    restart: always
    command: ["redis-server", "--appendonly", "yes"]
    environment: {PW: "a$$b"}
    ports: ["16379:6379"]
    volumes: ["data:/data", "./conf:/etc/conf"]
    healthcheck: {test: ["CMD", "redis-cli", "ping"]}
  mq:
    image: redis:7-alpine
    command: ["redis-server", "--port", "${MQ_PORT:-16380}"]
    environment: {ADVERTISED: "localhost:${MQ_PORT:-16380}"}
    ports: ["${MQ_PORT:-16380}:16380"]
  seed:
    image: redis:7-alpine
    command: ["redis-cli", "-h", "main_db", "set", "seeded", "yes"]
    depends_on: {main_db: {condition: service_healthy}}
volumes: {data: {name: estol-selftest-data}}
`

func TestDockerComposeLeasesDoNotTouchEachOther(t *testing.T) {
	needCompose(t)
	a := testApp(t, 2)
	// mq listens on the port of the variable, so its fixed container port does not answer: only `env` is looked at
	file := strings.Replace(collidingFile, `"--port", "${MQ_PORT:-16380}"`, `"--port", "16380"`, 1)
	p, repo := composeRepo(t, file, `{"name":"selftest","ports":1,"compose":{"files":["c.yml"],"services":{
		"db":{"service":"main_db","memory":"64m"},"mq":{"memory":"64m","port_vars":{"MQ_PORT":16380}},"seed":{"memory":"64m","once":true}}},
		"after_ready":[["sh","-c","echo $DB $ESTOL_LEASE >> after"]],
		"env":{"DB":"{db_addr}","MQ":"{mq_16380_addr}","COMPOSE_PROJECT_NAME":"{project}"}}`)
	var res [2]*Result
	var errs [2]error
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := range res {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid(), Wait: time.Minute})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(t0); d > 25*time.Second { // the health check has no interval: docker's first look would come after 30 s
		t.Errorf("two leases took %s", d)
	}
	hooks, _ := os.ReadFile(filepath.Join(repo, "after"))
	for i, r := range res {
		in(t, a, r.ID, "db", "redis-cli", "set", "who", strconv.Itoa(i))
		if r.Env["DB"] != "127.0.0.1:"+strconv.Itoa(r.Services["db"].Port) || tcpProbe(r.Env["DB"]) != nil || tcpProbe(r.Env["MQ"]) != nil {
			t.Errorf("addresses: %v", r.Env)
		}
		if got, want := in(t, a, r.ID, "mq", "printenv", "ADVERTISED"), "localhost:"+strconv.Itoa(r.Services["mq"].Port); got != want {
			t.Errorf("the service must know the port it is reached at: %s, want %s", got, want)
		}
		if !strings.Contains(string(hooks), r.Env["DB"]+" "+r.ID) {
			t.Errorf("after_ready ran with the environment of the lease: %q", hooks)
		}
	}
	for i, r := range res {
		if got := in(t, a, r.ID, "db", "redis-cli", "mget", "who", "seeded"); got != strconv.Itoa(i)+"\nyes" {
			t.Errorf("lease %d sees %q", i, got)
		}
		if got := in(t, a, r.ID, "db", "printenv", "PW"); got != "a$b" {
			t.Errorf("a $ in the compose file: %q", got)
		}
		if out, err := a.D.Run(30*time.Second, "exec", svcContainer(r.ID, "db"), "sh", "-c", "echo x > /etc/conf"); err == nil {
			t.Errorf("a lease must not write to the checkout: %s", out)
		}
	}
	// the project's own scripts find the containers of the lease
	c := exec.Command("docker", "compose", "-f", "c.yml", "exec", "-T", "main_db", "redis-cli", "get", "who")
	c.Dir = repo
	c.Env = append(append(os.Environ(), daemonEnv(a)...), "COMPOSE_PROJECT_NAME="+res[1].Env["COMPOSE_PROJECT_NAME"])
	if out, err := c.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Errorf("docker compose exec: %v %s", err, out)
	}

	// a job that has ended is not a broken lease
	a.Reap(time.Now().Add(10 * time.Minute))
	ls := mine(a)
	if len(ls) != 2 || ls[0].problem() != "" || !strings.Contains(ls[0].servicePorts(), " seed") {
		t.Fatalf("%+v", ls)
	}
	if err := a.Down(res[0].ID); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(t, a, res[0].ID); l != "" {
		t.Errorf("left: %s", l)
	}
	if got := in(t, a, res[1].ID, "db", "redis-cli", "get", "who"); got != "1" {
		t.Errorf("the other lease: %q", got)
	}
	a.Down(res[1].ID)
	if l := leftovers(t, a, res[1].ID); l != "" {
		t.Errorf("left: %s", l)
	}
}

const chainFile = `
services:
  slow:
    image: redis:7-alpine
    command: ["sh", "-c", "sleep 4; exec redis-server"]
    healthcheck: {test: ["CMD", "redis-cli", "ping"]}
    volumes: ["dd:/data"]
  last:
    image: redis:7-alpine
    ports: ["6379:6379"]
    depends_on: {slow: {condition: service_healthy}}
volumes: {dd: }
`
const chainProfile = `{"name":"selftest","compose":{"files":["c.yml"],"services":{"slow":{"memory":"64m","ready_timeout":120},"last":{"memory":"64m","ready_timeout":120}}}}`

// Other runs reap while a lease still starts: `last` is only created until `slow` is healthy.
func TestDockerComposeSlowStartSurvivesReap(t *testing.T) {
	needCompose(t)
	a := testApp(t, 1)
	p, repo := composeRepo(t, chainFile, chainProfile)
	done := make(chan error, 1)
	go func() {
		_, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		done <- err
	}()
	waitFor(t, 20*time.Second, func() bool { ls := mine(a); return len(ls) == 1 && len(ls[0].Svc) == 2 })
	if l := mine(a)[0]; l.problem() == "" {
		t.Fatalf("the test needs a service that waits: %+v", l)
	}
	b := *a
	if gone, err := b.Reap(time.Now().Add(3 * time.Minute)); err != nil || len(gone) > 0 {
		t.Errorf("reaped a lease that starts: %v %v", gone, err)
	}
	b.ReapComposeLeftovers(time.Now().Add(3 * time.Minute))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDockerComposeKilledWhileStarting(t *testing.T) {
	needCompose(t)
	bin := buildBin(t)
	a := testApp(t, 1)
	_, repo := composeRepo(t, chainFile, chainProfile)
	c := exec.Command(bin, "run", "--", "true")
	c.Dir, c.Env = repo, append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool { ls := mine(a); return len(ls) == 1 && len(ls[0].Svc) == 2 })
	id := mine(a)[0].ID
	c.Process.Signal(syscall.SIGKILL)
	c.Wait()
	time.Sleep(time.Second)
	if _, err := a.Reap(time.Now().Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second) // the orphaned `docker compose start` must not bring anything back
	if l := leftovers(t, a, id); l != "" {
		t.Errorf("left: %s", l)
	}

	// killed even earlier, with a network and a volume but no container yet
	for _, k := range []string{"network", "volume"} {
		if _, err := a.D.Run(30*time.Second, k, "create", "--label", vLease+"=0badc0de", "--label", vCreated+"="+strconv.FormatInt(time.Now().Unix(), 10), "agentbed-0badc0de_x"); err != nil {
			t.Fatal(err)
		}
	}
	a.ReapComposeLeftovers(time.Now())
	if l := leftovers(t, a, "0badc0de"); !strings.Contains(l, "network") || !strings.Contains(l, "volume") {
		t.Errorf("its containers may be about to be created: %q", l)
	}
	a.ReapComposeLeftovers(time.Now().Add(3 * time.Minute))
	if l := leftovers(t, a, "0badc0de"); l != "" {
		t.Errorf("left: %s", l)
	}
}

// A lease that cannot be made ends with 125, says what failed, does not run the command and leaves nothing.
func TestDockerComposeFailures(t *testing.T) {
	needCompose(t)
	bin := buildBin(t)
	a := testApp(t, 3)
	const ok = "services:\n  db: {image: \"redis:7-alpine\", ports: [\"6379\"], volumes: [\"dd:/data\"]}\n"
	const vol = "volumes: {dd: }\n"
	prof := func(svcs, more string) string {
		return `{"name":"selftest","compose":{"files":["c.yml"],"services":{"db":{"memory":"64m","ready_timeout":4}` + svcs + `}}` + more + `}`
	}
	for name, c := range map[string]struct {
		file, profile string
		want          []string
	}{
		"job": {ok + "  job: {image: \"redis:7-alpine\", command: [\"sh\", \"-c\", \"echo no such table; exit 7\"], depends_on: [db]}\n" + vol,
			prof(`,"job":{"memory":"64m","once":true}`, ""), []string{"service job", "exited 7", "no such table"}},
		"hook": {ok + vol, prof("", `,"after_ready":[["sh","-c","echo hook says; exit 3"]]`), []string{"hook says", "after_ready", "exit 3"}},
		"stops": {strings.Replace(ok, `"redis:7-alpine"`, `"redis:7-alpine", command: ["sh","-c","echo bye"]`, 1) + vol,
			prof("", ""), []string{"service db stopped", `"once": true`, "bye"}},
		"never answers": {strings.Replace(ok, `"redis:7-alpine"`, `"redis:7-alpine", command: ["sleep","60"]`, 1) + vol,
			prof("", ""), []string{"service db not ready after 4s", "port 6379"}},
		"refused":         {strings.Replace(ok, `"redis:7-alpine"`, `"redis:7-alpine", pid: host`, 1) + vol, prof("", ""), []string{"cannot be used for isolated leases", "pid: host"}},
		"no such service": {ok + vol, prof(`,"zz":{"memory":"64m"}`, ""), []string{"zz"}},
		"image missing":   {strings.Replace(ok, "redis:7-alpine", "estol-no-such-image:1", 1) + vol, prof("", ""), []string{"estol-no-such-image:1"}},
	} {
		_, repo := composeRepo(t, c.file, c.profile)
		cmd := exec.Command(bin, "run", "--", "touch", "ran")
		cmd.Dir, cmd.Env = repo, append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != 125 {
			t.Errorf("%s: exit %d: %s", name, cmd.ProcessState.ExitCode(), out)
		}
		for _, w := range c.want {
			if !bytes.Contains(out, []byte(w)) {
				t.Errorf("%s: want %q in: %s", name, w, out)
			}
		}
		if _, err := os.Stat(filepath.Join(repo, "ran")); err == nil {
			t.Errorf("%s: the command ran", name)
		}
	}
	for _, k := range [][]string{{"ps", "-aq"}, {"network", "ls", "-q"}, {"volume", "ls", "-q"}} {
		if out, _ := a.D.Run(30*time.Second, append(k, "--filter", "label="+vProfile+"=selftest")...); out != "" {
			t.Errorf("left: %v %s", k, out)
		}
	}
}

// after_ready also works with the services of a profile.
func TestDockerAfterReadyWithoutCompose(t *testing.T) {
	a := testApp(t, 1)
	p, repo := repoWith(t, `{"name":"selftest","services":{"r":{"kind":"redis"}},"env":{"R":"{r_addr}"},"after_ready":[["sh","-c","echo $R > after"]]}`)
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "after")); strings.TrimSpace(string(b)) != r.Env["R"] {
		t.Errorf("%q, want %q", b, r.Env["R"])
	}
	a.Down(r.ID)
	p.AfterReady = [][]string{{"false"}}
	if _, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()}); err == nil || !strings.Contains(err.Error(), "after_ready") {
		t.Errorf("a failing hook: %v", err)
	}
	if ls := mine(a); len(ls) != 0 {
		t.Errorf("left: %+v", ls)
	}
}

func TestDockerComposeExample(t *testing.T) {
	needCompose(t)
	bin := buildBin(t)
	a := testApp(t, 1)
	if !a.D.ImageExists("postgres:16-alpine") {
		t.Skip("postgres:16-alpine is not pulled")
	}
	c := exec.Command(bin, "run", "--", "sh", "-c", `docker exec agentbed-$ESTOL_LEASE-db psql -U shop -Atc 'select name from items'; docker exec agentbed-$ESTOL_LEASE-cache redis-cli get greeting; echo $DATABASE_URL`)
	c.Dir, c.Env = filepath.Join("examples", "compose"), append(append(os.Environ(), daemonEnv(a)...), "ESTOL_STATE="+t.TempDir())
	out, err := c.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "from the schema file\nhello\npostgres://shop:shop@127.0.0.1:") {
		t.Errorf("%v %s", err, out)
	}
}

// A compose lease is budgeted at least what the profile declares, and the next one is refused by it.
func TestDockerComposeLeaseIsBudgetedAtLeastWhatTheProfileDeclares(t *testing.T) {
	needCompose(t)
	a := testApp(t, 4)
	file := "services:\n  main_db:\n    image: redis:7-alpine\n    healthcheck: {test: [\"CMD\", \"redis-cli\", \"ping\"]}\n"
	p, repo := composeRepo(t, file, `{"name":"selftest","weight_mib":1000,"compose":{"files":["c.yml"],"services":{"db":{"service":"main_db","memory":"64m"}}}}`)
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 1000 + 400 // room for one declared lease, not for two
	r1, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid(), Wait: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Down(r1.ID)
	if l, _ := a.Find(r1.ID); l == nil || l.Weight != 1000 {
		t.Fatalf("the compose lease must carry the declared budget: %+v", l)
	}
	if _, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()}); err == nil || !strings.Contains(err.Error(), "no capacity") || !strings.Contains(err.Error(), "budgeted 1000 MiB") {
		t.Fatalf("a second declared compose lease must be refused with the numbers, got %v", err)
	}
}

// A compose profile with a job (a service that is "once") is budgeted at the learned figure: the readings are kept under the services
// that run, and the figure is looked up under them.
func TestDockerComposeLearnedWeightLeavesOutTheJob(t *testing.T) {
	needCompose(t)
	a := testApp(t, 4)
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 2000 // the learned figure is only used when the budget follows the VM's memory
	file := "services:\n  main_db:\n    image: redis:7-alpine\n    healthcheck: {test: [\"CMD\", \"redis-cli\", \"ping\"]}\n" +
		"  seed:\n    image: redis:7-alpine\n    command: [\"redis-cli\", \"-h\", \"main_db\", \"set\", \"seeded\", \"yes\"]\n    depends_on: {main_db: {condition: service_healthy}}\n"
	p, repo := composeRepo(t, file, `{"name":"selftest","compose":{"files":["c.yml"],"services":{"db":{"service":"main_db","memory":"1g"},"seed":{"memory":"64m","once":true}}}}`)
	r0, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid(), Wait: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.D.Run(10*time.Second, "exec", svcContainer(r0.ID, "db"), "cat", peakFile); err != nil {
		a.Down(r0.ID)
		t.Skipf("no %s in the container (a kernel before 5.19 or cgroup v1: estol reads nothing there): %v", peakFile, err)
	}
	if err := a.Release(r0.ID); err != nil { // a real lease with a real job container: what is read is kept under db, not under db and seed
		t.Fatal(err)
	}
	if got := a.readLearned().Profiles; len(got[learnKey("selftest", []string{"db"})]) == 0 || len(got[learnKey("selftest", []string{"db", "seed"})]) != 0 {
		t.Fatalf("the reading of a lease with a job must be kept under the services that run: %v", got)
	}
	a.recordPeak(learnKey("selftest", []string{"db"}), 640, time.Now()) // above what the idle lease read, for a weight to check
	r, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid(), Wait: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Down(r.ID)
	if l, _ := a.Find(r.ID); l == nil || l.Weight != 660 {
		t.Fatalf("the compose lease must be budgeted at the learned 640 + 3%% = 660: %+v", l)
	}
}
