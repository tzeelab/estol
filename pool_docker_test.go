//go:build docker

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real docker, the pool. Same rules as docker_test.go: every lease has the profile name "selftest", each test has its own state dir
// (testApp), and a claim test must see the member's own id and no new container, so a quiet fall back to a cold start fails the test.

func leaseContainers(t *testing.T, a *App) int {
	t.Helper()
	out, err := a.D.Run(30*time.Second, "ps", "-aq", "--filter", "label=agentbed.v2.lease")
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(out))
}

func listed(a *App, id string) *Lease {
	ls, _, _ := a.List()
	for _, l := range ls {
		if l.ID == id {
			return &l
		}
	}
	return nil
}

func hostTCP(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

func fillN(t *testing.T, a *App, p Profile, repo string, n int) []string {
	t.Helper()
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: n, TTL: 12 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != n {
		t.Fatalf("fill -n %d made %d members: %v", n, len(ids), ids)
	}
	slices.Sort(ids)
	return ids
}

func TestDockerPoolFillClaimAndRelease(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	members := fillN(t, a, p, repo, 2)
	for _, id := range members {
		l := listed(a, id)
		if l == nil || !l.Pooled() || !l.allPaused() || l.OwnerPID != 0 || l.state() != "pooled" || len(l.Ports) != 2 {
			t.Fatalf("a member is paused, unowned and has its reserved ports: %+v", l)
		}
		if !l.StartBy.Equal(l.Expires) {
			t.Fatalf("start_by must equal expires on a member (it shields it from v0.2.0): %v %v", l.StartBy, l.Expires)
		}
	}
	// the 2-minute rule must not reap a paused member (Reap works from the listing and a clock we move forward)
	if gone, _ := a.Reap(time.Now().Add(3 * time.Minute)); len(gone) != 0 {
		t.Fatalf("a paused member was reaped: %v", gone)
	}
	before := leaseContainers(t, a)

	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(members, res.ID) {
		t.Fatalf("up must take a member (%v), it made %s", members, res.ID)
	}
	if after := leaseContainers(t, a); after != before {
		t.Fatalf("a claim creates no container: %d before, %d after", before, after)
	}
	l := listed(a, res.ID)
	if l == nil || !l.Claimed || l.Pooled() || l.state() != "running" || l.OwnerPID != os.Getpid() {
		t.Fatalf("a claimed lease runs and belongs to the claimer: %+v", l)
	}
	if got := time.Until(res.Expires); got < 59*time.Minute || got > 61*time.Minute || l.Expires.Sub(res.Expires).Abs() >= time.Second { // the record keeps whole seconds
		t.Fatalf("expiry %v is ttl after the claim (record %v)", res.Expires, l.Expires)
	}
	if res.Env["PG__PORT"] != fmt.Sprint(l.Port("pg")) || res.Env["REDIS__ADDR"] != fmt.Sprintf("127.0.0.1:%d", l.Port("redis")) || res.Env["SERVER__HTTP__PORT"] != fmt.Sprint(l.Ports[0]) {
		t.Fatalf("env of a claimed lease points at the member's ports: %v (lease %+v)", res.Env, l)
	}
	if got := psql(t, a, "agentbed-"+res.ID+"-pg", "test-db", "select count(*) from marker"); got != "1" {
		t.Fatalf("the golden data is there after the thaw: %s", got)
	}
	// still not reaped by a later pass, with the member's creation time long past its 2 minutes
	if gone, _ := a.Reap(time.Now().Add(3 * time.Minute)); slices.Contains(gone, res.ID) {
		t.Fatalf("a claimed, running lease was reaped: %v", gone)
	}
	// the second claim takes the other member, the third has none and starts cold
	res2, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || !slices.Contains(members, res2.ID) || res2.ID == res.ID {
		t.Fatalf("second claim: %v %v", res2, err)
	}
	n := leaseContainers(t, a)
	res3, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || slices.Contains(members, res3.ID) || leaseContainers(t, a) != n+2 {
		t.Fatalf("with the pool empty the lease is new: %v %v", res3, err)
	}
	for _, id := range []string{res.ID, res2.ID, res3.ID} {
		if err := a.Down(id); err != nil {
			t.Fatal(err)
		}
	}
	if left := a.claimIDs(); len(left) != 0 {
		t.Fatalf("down must remove the claim records: %v", left)
	}
	if len(mine(a)) != 0 {
		t.Fatalf("leases left: %+v", mine(a))
	}
}

func TestDockerPoolFillMakesDistinctMembersAndLeavesASlot(t *testing.T) {
	a := testApp(t, 2) // room for two leases
	p, repo := selftestRepo(t, nil)
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 3, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("with room for two leases a pool takes one and leaves one: %v", ids)
	}
	if len(a.claimIDs()) != 0 {
		t.Fatal("fill must not claim its own members")
	}
	a.MaxLeases += 3
	ids, err = a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 3, TTL: time.Hour})
	if err != nil || len(ids) != 3 || len(a.claimIDs()) != 0 {
		t.Fatalf("fill -n 3 tops up to three distinct members and no record: %v %v", ids, err)
	}
	if again, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 3, TTL: time.Hour}); err != nil || len(again) != 3 || leaseContainers(t, a) != 6 {
		t.Fatalf("a full pool is left alone: %v %v", again, err)
	}
}

func TestDockerPoolConcurrentClaimersAgainstTheReaper(t *testing.T) {
	a := testApp(t, 12)
	p, repo := selftestRepo(t, nil)
	members := fillN(t, a, p, repo, 3)
	const claimers = 6
	stop := make(chan struct{})
	var reaper sync.WaitGroup
	reaper.Go(func() { // what `estol gc` and every admit do, with a clock far enough ahead that the 2-minute rule applies to the members' creation time
		for {
			select {
			case <-stop:
				return
			default:
			}
			if lk, err := LockFile(a.State+"/admit.lock", time.Minute, nil); err == nil {
				a.Reap(time.Now().Add(150 * time.Second)) // later than a claimed lease's creation + 2 minutes, earlier than its start_by
				lk.Unlock()
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	res := make([]*Result, claimers)
	errs := make([]error, claimers)
	var wg sync.WaitGroup
	for i := range claimers {
		wg.Go(func() {
			res[i], errs[i] = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
		})
	}
	wg.Wait()
	close(stop)
	reaper.Wait()
	seen := map[string]bool{}
	fromPool := 0
	for i, e := range errs {
		if e != nil {
			t.Fatalf("claimer %d: %v", i, e)
		}
		if seen[res[i].ID] {
			t.Fatalf("lease %s was handed to two claimers", res[i].ID)
		}
		seen[res[i].ID] = true
		if slices.Contains(members, res[i].ID) {
			fromPool++
		}
		if l := listed(a, res[i].ID); l == nil || l.state() != "running" {
			t.Fatalf("lease %s was handed out and is gone or broken: %+v", res[i].ID, l)
		}
	}
	if fromPool != 3 {
		t.Fatalf("each of the 3 members goes to exactly one of the 6 claimers, the rest start cold: %d came from the pool", fromPool)
	}
}

func TestDockerPoolDoesNotHandOutAStaleMember(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	members := fillN(t, a, p, repo, 1)
	ids, err := a.imageIDs(p)
	if err != nil {
		t.Fatal(err)
	}
	tags, _, err := a.goldenTags(p, repo)
	if err != nil {
		t.Fatal(err)
	}
	key := a.poolKey(p, tags, ids)
	candidates := func() []string { // what a claim of this profile could take right now
		ls, _, _ := a.List()
		var out []string
		for _, l := range claimCandidates(ls, key, time.Now(), time.Hour, func(l Lease) bool { return portsUsable(l, ls) }) {
			out = append(out, l.ID)
		}
		return out
	}
	if got := candidates(); !slices.Equal(got, members) {
		t.Fatalf("control: the fresh member is a candidate: %v, want %v", got, members)
	}

	// a port reserved for the agent when the member was made is taken on the host: that member is skipped
	l := listed(a, members[0])
	hold, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", l.Ports[0]))
	if err != nil {
		t.Skip("cannot take the reserved port to test with:", err)
	}
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	hold.Close()
	if err != nil || res.ID == members[0] || !listed(a, members[0]).Pooled() {
		t.Fatalf("a member whose reserved port is busy stays in the pool: %v %v", res, err)
	}
	a.Down(res.ID)
	if got := candidates(); !slices.Equal(got, members) {
		t.Fatalf("control: with the port free again the same member is a candidate: %v", got)
	}

	// a member that lost a container is not entirely paused: not a candidate, not claimed, and the reaper removes it once it is no longer young
	if _, err := a.D.Run(30*time.Second, "rm", "-f", "agentbed-"+members[0]+"-redis"); err != nil {
		t.Fatal(err)
	}
	if got := candidates(); len(got) != 0 {
		t.Fatalf("a member that lost a container is not a candidate: %v", got)
	}
	res, err = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID == members[0] {
		t.Fatalf("a broken member must not be claimed: %v %v", res, err)
	}
	a.Down(res.ID)
	if gone, _ := a.Reap(time.Now().Add(3 * time.Minute)); !slices.Contains(gone, members[0]) {
		t.Fatalf("a member that lost a container goes: %v", gone)
	}

	// a changed fixture is another key: a member made before it is not good for the new repo state (the member itself is fine: control above)
	m2 := fillN(t, a, p, repo, 1)
	if got := candidates(); !slices.Equal(got, m2) {
		t.Fatalf("control: the new member is a candidate under the old fixture: %v want %v", got, m2)
	}
	sql, _ := os.ReadFile(filepath.Join(repo, "testdata", "init.sql"))
	os.WriteFile(filepath.Join(repo, "testdata", "init.sql"), append(sql, []byte("\ninsert into marker(who) values ('second');\n")...), 0o644)
	p2, _, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	res, err = a.Up(UpOpts{Profile: p2, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID == m2[0] {
		t.Fatalf("a changed fixture must not take the old member: %v %v", res, err)
	}
	if got := psql(t, a, "agentbed-"+res.ID+"-pg", "test-db", "select count(*) from marker"); got != "2" {
		t.Fatalf("the new lease has the new data: %s", got)
	}
	a.Down(res.ID)
	if l := listed(a, m2[0]); l == nil || !l.Pooled() {
		t.Fatalf("the member of the old fixture stays where it is: %+v", l)
	}
}

// Right after the thaw the lease runs and is as old as its member: only its record tells a reaper that it is not a fill that never got paused.
// A Reap with a clock past the fill grace, run at that moment (thawedHook), must leave it alone; without the record it is "not paused 10 minutes
// after it was made" and goes.
func TestDockerPoolReapOfAThawedLeaseLeavesItAlone(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	m := fillN(t, a, p, repo, 1)[0]
	var reaped []string
	hooked := false
	thawedHook = func(l Lease) {
		if l.ID != m {
			return
		}
		hooked = true
		lk, err := LockFile(a.State+"/admit.lock", time.Minute, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer lk.Unlock()
		reaped, _ = a.Reap(l.Created.Add(poolFillGrace + time.Minute))
	}
	t.Cleanup(func() { thawedHook = nil })
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	thawedHook = nil
	if err != nil || !hooked || res.ID != m {
		t.Fatalf("the claim took the member (hook ran: %v): %v %v", hooked, res, err)
	}
	if slices.Contains(reaped, m) {
		t.Fatalf("a reap right after the thaw removed the claimed lease: %v", reaped)
	}
	if l := listed(a, m); l == nil || l.state() != "running" || !l.Claimed {
		t.Fatalf("the claimed lease runs and is claimed: %+v", l)
	}
}

func TestDockerPoolPortZeroServiceKeepsItsPickedPort(t *testing.T) {
	const img = "apache/kafka:3.9.0"
	a := testApp(t, 4)
	if !a.D.ImageExists(img) {
		t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
	}
	p, repo := repoWith(t, `{"name":"selftest","services":{"kafka":{"kind":"generic","image":"`+img+`","memory":"1g","ports":{"main":0},"ready_timeout":120,
		"env":{"KAFKA_NODE_ID":"1","KAFKA_PROCESS_ROLES":"broker,controller","KAFKA_LISTENERS":"PLAINTEXT://:{self_main_port},CONTROLLER://:9093",
			"KAFKA_ADVERTISED_LISTENERS":"PLAINTEXT://{self_host}:{self_main_port}","KAFKA_CONTROLLER_LISTENER_NAMES":"CONTROLLER",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":"CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT","KAFKA_CONTROLLER_QUORUM_VOTERS":"1@localhost:9093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR":"1","KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":"1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":"0","KAFKA_HEAP_OPTS":"-Xms256m -Xmx400m"},
		"ready_port":"main"}},"env":{"KAFKA_BROKERS":"{kafka_addr}"}}`)
	ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour})
	if err != nil || len(ids) != 1 {
		t.Fatalf("fill: %v %v", ids, err)
	}
	m := listed(a, ids[0])
	if len(m.Picked) != 1 || m.Port("kafka") != m.Picked[0] {
		t.Fatalf("the member records the port estol picked for it: %+v", m)
	}
	before := leaseContainers(t, a)
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID != ids[0] || leaseContainers(t, a) != before {
		t.Fatalf("a port-0 service is claimable: got %v want %s, containers %d -> %d: %v", res.ID, ids[0], before, leaseContainers(t, a), err)
	}
	if want := fmt.Sprintf("127.0.0.1:%d", m.Picked[0]); res.Services["kafka"].Addr != want || res.Env["KAFKA_BROKERS"] != want || !hostTCP(want) {
		t.Fatalf("the claimed lease answers on the port it advertises: %v (want %s)", res.Services["kafka"], want)
	}
	out, err := a.D.Run(120*time.Second, "run", "--rm", "--pull", "never", "--network", "host", img, "/opt/kafka/bin/kafka-topics.sh",
		"--bootstrap-server", res.Services["kafka"].Addr, "--create", "--topic", "after-thaw")
	if err != nil {
		t.Fatalf("a Kafka client works against a thawed broker: %v %s", err, out)
	}
	a.Down(res.ID)
}

func TestDockerPoolEvictionDrainExpiryAndLeftovers(t *testing.T) {
	a := testApp(t, 3)
	p, repo := selftestRepo(t, nil)
	members := fillN(t, a, p, repo, 1) // MaxLeases is now full once one more lease runs: 1 member + room for 1 + the one fill kept free
	// another profile (another key) wants a slot: with the limit reached the oldest member makes room
	other, orepo := repoWith(t, `{"name":"selftest","services":{"c":{"kind":"redis"}}}`)
	a.MaxLeases = len(mine(a)) // full: one more lease is refused unless the member makes room
	res, err := a.Up(UpOpts{Profile: other, RepoDir: orepo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatalf("a cold start must not fail or wait while a member can make room: %v", err)
	}
	if listed(a, members[0]) != nil {
		t.Fatal("the member should have been evicted")
	}
	a.Down(res.ID)
	a.MaxLeases += 4

	// drain, and down on a member
	ms := fillN(t, a, p, repo, 2)
	if err := a.Down(ms[0]); err != nil || listed(a, ms[0]) != nil || len(a.claimIDs()) != 0 {
		t.Fatalf("down removes a paused member and leaves no record: %v", err)
	}
	gone, err := a.Drain(p, repo)
	if err != nil || len(gone) != 1 || gone[0] != ms[1] || len(mine(a)) != 0 || len(a.claimIDs()) != 0 {
		t.Fatalf("drain removes what is left of the pool: %v %v", gone, err)
	}

	// expiry: the member's own ttl (long enough that it cannot run out while it is made: the label has whole seconds)
	if ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 15 * time.Second}); err != nil || len(ids) != 1 {
		t.Fatalf("%v %v", ids, err)
	}
	time.Sleep(16 * time.Second)
	if gone, _ := a.Reap(time.Now()); len(gone) != 1 || len(mine(a)) != 0 {
		t.Fatalf("an expired member goes: %v", gone)
	}

	// a leftover that is running (a fill that died before it paused): not claimable, shown as such, reaped when older than the grace
	left := fillN(t, a, p, repo, 1)[0]
	if _, err := a.D.Run(30*time.Second, "unpause", "agentbed-"+left+"-pg", "agentbed-"+left+"-redis"); err != nil {
		t.Fatal(err)
	}
	if l := listed(a, left); l.allPaused() || !strings.HasPrefix(l.state(), "pooled, not paused") {
		t.Fatalf("a running member is shown as not paused: %s", l.state())
	}
	if gone, _ := a.Reap(time.Now().Add(5 * time.Minute)); len(gone) != 0 {
		t.Fatalf("a member that is not paused is left alone while younger than the grace: %v", gone)
	}
	if gone, _ := a.Reap(time.Now().Add(poolFillGrace + time.Minute)); !slices.Contains(gone, left) {
		t.Fatalf("a member that stays unpaused past the grace goes: %v", gone)
	}
	// and a fill that finds one removes it before counting
	left = fillN(t, a, p, repo, 1)[0]
	a.D.Run(30*time.Second, "unpause", "agentbed-"+left+"-pg", "agentbed-"+left+"-redis")
	ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: time.Hour})
	if err != nil || len(ids) != 1 || ids[0] == left || listed(a, left) != nil {
		t.Fatalf("fill replaces a leftover that is not paused: %v %v", ids, err)
	}
}

func TestDockerPoolIdleGate(t *testing.T) {
	a := testApp(t, 1)
	name := fmt.Sprintf("agentbed-idletest-%d", os.Getpid())
	t.Cleanup(func() { a.D.Run(30*time.Second, "rm", "-f", name) })
	t0 := time.Now()
	a.waitIdle(30 * time.Second)
	if d := time.Since(t0); d > 15*time.Second {
		t.Fatalf("an idle VM must not make a refill wait: %s", d)
	}
	if _, err := a.D.Run(60*time.Second, "run", "-d", "--pull", "never", "--name", name, "alpine:latest", "sh", "-c", "while :; do :; done"); err != nil {
		t.Skip("no alpine to burn CPU with:", err)
	}
	time.Sleep(2 * time.Second)
	if cpu, err := a.leaseCPU(); err != nil || cpu < idleCPU {
		t.Fatalf("a container that burns a CPU must make the VM busy: leaseCPU = %.0f%% (%v)", cpu, err)
	}
	t1 := time.Now()
	a.waitIdle(6 * time.Second)
	if d := time.Since(t1); d < 6*time.Second {
		t.Fatalf("a busy VM must hold the refill back until the limit: it waited %s", d)
	}
	a.D.Run(30*time.Second, "rm", "-f", name)
	t2 := time.Now()
	a.waitIdle(30 * time.Second)
	if d := time.Since(t2); d > 15*time.Second {
		t.Fatalf("it must notice that the VM became idle: %s", d)
	}
}

// `estol run --pool N`: after the command and the release a detached `estol pool fill` tops the pool up, on the daemon the run used, without
// DOCKER_HOST in the environment. The test waits for that process itself (its command line carries the temporary repo path), and kills what is left.
func TestDockerRunPoolRefillsAfterRelease(t *testing.T) {
	a := testApp(t, 8)
	if a.D.Host == "" && a.D.Context == "" {
		t.Skip("set ESTOL_DOCKER_HOST or ESTOL_CONTEXT: the test checks that the refill gets the daemon from the run, not from the environment")
	}
	if a.D.Context != "" {
		t.Skip("the refill is checked with --host; with --context the temporary docker config would hide the context")
	}
	p, repo := selftestRepo(t, nil)
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	bin := buildBin(t)
	// The daemon comes from the flag and nowhere else. If a flag is lost on the way (to the command, to the detached refill) the process must fail
	// against a socket that does not exist, not fall back on the machine's current docker context: an earlier version of this test did that and
	// left two warm leases on the developer's own daemon. A test that starts the binary must never be able to reach a daemon it was not given.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "ESTOL_STATE=" + a.State, "ESTOL_CONFIG=" + os.Getenv("ESTOL_CONFIG"), "ESTOL_MAX=16",
		"DOCKER_HOST=unix://" + filepath.Join(t.TempDir(), "no-such-daemon.sock"), "DOCKER_CONFIG=" + t.TempDir()}
	in := func(dir string, extraEnv []string, args ...string) (string, error) { // estol run <args> --host <sock> -- <command>: every flag before the --
		before, after, hasCmd := strings.Cut(strings.Join(args, "\x00"), "\x00--\x00")
		argv := append(strings.Split(before, "\x00"), "--host", a.D.Host)
		if hasCmd {
			argv = append(argv, append([]string{"--"}, strings.Split(after, "\x00")...)...)
		}
		cmd := exec.Command(bin, argv...)
		cmd.Dir, cmd.Env = dir, append(slices.Clone(env), extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	refills := "pool fill.*" + regexpQuote(repo) // the detached refills of this test, and no others
	t.Cleanup(func() {
		exec.Command("pkill", "-f", refills).Run()
		waitFor(t, 30*time.Second, func() bool { out, _ := exec.Command("pgrep", "-f", refills).Output(); return len(out) == 0 })
	})
	refilled := func() {
		t.Helper()
		waitFor(t, 240*time.Second, func() bool { out, _ := exec.Command("pgrep", "-f", refills).Output(); return len(out) == 0 })
	}
	warm := func() []string {
		var ids []string
		for _, l := range mine(a) {
			if l.Pooled() && l.allPaused() {
				ids = append(ids, l.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	profile := filepath.Join(repo, ".estol.json")
	out, err := in(repo, nil, "run", "--pool", "2", "--profile", profile, "--", "sh", "-c", `test -n "$ESTOL_LEASE" && echo lease=$ESTOL_LEASE`)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	refilled()
	members := warm()
	log, _ := os.ReadFile(filepath.Join(a.State, "pool-fill.log"))
	if len(members) != 2 {
		t.Fatalf("the refill after the run made %d warm members, want 2:\n%s", len(members), log)
	}
	// a run takes a member (its command prints the lease id, which must be one of the pool's) and the pool is refilled to two again, by the flag...
	out, err = in(repo, nil, "run", "--pool", "2", "--profile", profile, "--", "sh", "-c", `echo lease=$ESTOL_LEASE`)
	if err != nil || !slices.ContainsFunc(members, func(id string) bool { return strings.Contains(out, "lease="+id) }) {
		t.Fatalf("the second run takes a member of the pool %v: %v\n%s", members, err, out)
	}
	refilled()
	members = warm()
	if len(members) != 2 {
		t.Fatalf("the pool is back to 2 after the claiming run: %v", members)
	}
	// ...and by the environment
	out, err = in(repo, []string{"ESTOL_POOL=2"}, "run", "--profile", profile, "--", "sh", "-c", `echo lease=$ESTOL_LEASE`)
	if err != nil || !slices.ContainsFunc(members, func(id string) bool { return strings.Contains(out, "lease="+id) }) {
		t.Fatalf("a run with ESTOL_POOL takes a member of the pool %v: %v\n%s", members, err, out)
	}
	refilled()
	if members = warm(); len(members) != 2 {
		t.Fatalf("ESTOL_POOL refilled to %d, want 2", len(members))
	}
	// a profile that cannot be pooled: --pool is an error (exit 2) before any lease exists, ESTOL_POOL is ignored with a line
	bad := t.TempDir()
	os.WriteFile(filepath.Join(bad, ".estol.json"), []byte(`{"name":"selftest","services":{"c":{"kind":"redis"}},"after_ready":[["true"]]}`), 0o644)
	before := len(mine(a))
	out, err = in(bad, nil, "run", "--pool", "1", "--", "true")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(out, "after_ready") || len(mine(a)) != before {
		t.Fatalf("--pool on a profile with after_ready is a usage error (exit 2) and starts nothing: %v %s", err, out)
	}
	if out, err = in(bad, []string{"ESTOL_POOL=1"}, "run", "--", "true"); err != nil || !strings.Contains(out, "ESTOL_POOL") {
		t.Fatalf("ESTOL_POOL on a profile that cannot be pooled is ignored with a line: %v %s", err, out)
	}
	refilled()
	if len(warm()) != 2 || len(mine(a)) != 2 {
		t.Fatalf("nothing was made for the profile that cannot be pooled: %v", mine(a))
	}
	// the warm leases the detached refills made are the ones a drain in another process finds: both derive the same checkout from the same profile
	out, err = in(repo, nil, "pool", "drain", "--profile", profile)
	if err != nil || !strings.Contains(out, "removed 2 warm lease(s)") || len(warm()) != 0 {
		t.Fatalf("a drain from the same checkout removes what the refills made: %v\n%s", err, out)
	}
}

func regexpQuote(s string) string { return regexp.QuoteMeta(s) }

// Two state dirs on one daemon (two CI jobs with their own ESTOL_STATE, two users): a member belongs to the state dir that made it, and a lease
// claimed there is no business of the other one. And a claimer that loses the race at the daemon removes nothing it did not thaw itself.
func TestDockerPoolStateDirsLeaveEachOthersAlone(t *testing.T) {
	a := testApp(t, 10)
	b := &App{D: a.D, State: t.TempDir(), Log: io.Discard, MaxLeases: a.MaxLeases}
	p, repo := selftestRepo(t, nil)
	am := fillN(t, a, p, repo, 1)[0]

	l := listed(b, am)
	if l == nil || !l.Foreign || l.state() != "pooled by another state dir" {
		t.Fatalf("the other state dir sees a foreign member: %+v", l)
	}
	n := leaseContainers(t, a)
	res, err := b.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID == am || leaseContainers(t, a) != n+2 {
		t.Fatalf("another state dir must start its own lease, not take the member: %v %v", res, err)
	}
	b.Down(res.ID)
	if gone, _ := b.Reap(time.Now().Add(poolFillGrace + 5*time.Minute)); slices.Contains(gone, am) {
		t.Fatalf("another state dir reaped the member: %v", gone)
	}
	if gone, err := b.Drain(p, repo); err != nil || len(gone) != 0 {
		t.Fatalf("another state dir drained the member: %v %v", gone, err)
	}
	// it has a pool of its own, which it claims from; the first one stays where it is
	bm := fillN(t, b, p, repo, 1)[0]
	res, err = b.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID != bm || listed(a, am) == nil || !listed(a, am).allPaused() {
		t.Fatalf("b takes b's member and leaves a's alone: %v %v", res, err)
	}
	b.Down(res.ID)

	// a claims its member; b, which cannot see a's record, must not take the running lease for a leftover that is not paused
	ares, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || ares.ID != am {
		t.Fatalf("a claims its member: %v %v", ares, err)
	}
	if gone, _ := b.Reap(time.Now().Add(poolFillGrace + 5*time.Minute)); slices.Contains(gone, am) {
		t.Fatalf("another state dir removed a lease that was claimed and runs: %v", gone)
	}
	if ls := listed(a, am); ls == nil || ls.state() != "running" {
		t.Fatalf("the claimed lease runs: %+v", ls)
	}
	a.Down(am)

	// the race at the daemon: somebody else thaws the member between our record and our unpause. We thawed nothing, so we remove nothing.
	m2 := fillN(t, a, p, repo, 1)[0]
	claimHook = func(l Lease) {
		if l.ID == m2 {
			a.D.Run(30*time.Second, "unpause", "agentbed-"+m2+"-pg", "agentbed-"+m2+"-redis")
		}
	}
	t.Cleanup(func() { claimHook = nil })
	res, err = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	claimHook = nil
	if err != nil || res.ID == m2 {
		t.Fatalf("a claimer that lost the race starts its own lease: %v %v", res, err)
	}
	if ls := listed(a, m2); ls == nil || ls.state() == "" || a.claimIDs()[m2] {
		t.Fatalf("what somebody else thawed must still be there, and our record must be gone: %+v %v", ls, a.claimIDs())
	}
	a.Down(res.ID)
}

// Fill makes members under the key it counts them under, or none. The repo changes between the key and the member (fillHook is that moment).
func TestDockerPoolFillKeyDriftAndOldKeys(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	m1 := fillN(t, a, p, repo, 1)[0]
	n := leaseContainers(t, a)
	edit := func(row string) {
		sql, _ := os.ReadFile(filepath.Join(repo, "testdata", "init.sql"))
		os.WriteFile(filepath.Join(repo, "testdata", "init.sql"), append(sql, []byte("\ninsert into marker(who) values ('"+row+"');\n")...), 0o644)
	}
	fillHook = func() { edit("drift") }
	t.Cleanup(func() { fillHook = nil })
	got, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 2, TTL: 12 * time.Hour})
	fillHook = nil
	if err != nil || !slices.Equal(got, []string{m1}) || leaseContainers(t, a) != n {
		t.Fatalf("a repo that changes under a fill makes no member under a key nobody counts: %v %v, containers %d -> %d", got, err, n, leaseContainers(t, a))
	}

	// members of an old key make room for the new key (MaxLeases is reached), rather than a refill that makes nothing and says nothing
	p2, _, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.EnsureGolden(p2, repo); err != nil {
		t.Fatal(err)
	}
	all, _, _ := a.List()
	a.MaxLeases = len(all) + 1 // the member of the old key and one slot, which a fill keeps free
	// right after a fixture change a fill does not evict the old members (two worktrees of one repo must not evict each other's fresh pools): on a full VM the
	// pool of the new state stays empty until they are an hour old, or until a real lease needs the slot (admit evicts any member)
	got, err = a.Fill(FillOpts{Profile: p2, RepoDir: repo, N: 1, TTL: 12 * time.Hour})
	if err != nil || len(got) != 0 || listed(a, m1) == nil {
		t.Fatalf("a fresh member of the old key is not evicted by a fill: %v %v (still there: %v)", got, err, listed(a, m1) != nil)
	}
	oldKeyAge = 0 // as if it had waited an hour
	t.Cleanup(func() { oldKeyAge = time.Hour })
	got, err = a.Fill(FillOpts{Profile: p2, RepoDir: repo, N: 1, TTL: 12 * time.Hour})
	if err != nil || len(got) != 1 || got[0] == m1 || listed(a, m1) != nil || listed(a, got[0]) == nil {
		t.Fatalf("the member of the old key makes room and a member of the new key is made: %v %v (old member still there: %v)", got, err, listed(a, m1) != nil)
	}
}

// A member that could not serve a claim of the length the refill was told about does not count as warm: it is replaced.
func TestDockerPoolFillReplacesAMemberThatCannotServeAnyMore(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	old, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 2 * time.Minute}) // lives 2 minutes
	if err != nil || len(old) != 1 {
		t.Fatalf("%v %v", old, err)
	}
	got, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 3 * time.Hour, ClaimTTL: 2 * time.Hour})
	if err != nil || len(got) != 1 || got[0] == old[0] || listed(a, old[0]) != nil {
		t.Fatalf("a member that cannot serve a 2 h claim is replaced by one that can: %v %v", got, err)
	}
	if l := listed(a, got[0]); l == nil || time.Until(l.Expires) < 2*time.Hour {
		t.Fatalf("the new member outlives a claim: %+v", l)
	}
}

// One refill of a pool waits for idle at a time, another size of the same pool is not in its way, and a drain of the profile cancels the one that waits.
func TestDockerPoolRefillIsSingleFlightAndDrainCancelsIt(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	base := leaseContainers(t, a)
	o := FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour, ClaimTTL: 2 * time.Hour, Idle: true}
	t.Cleanup(func() { waitedHook = nil })
	waited := 0
	waitedHook = func() { waited++ }
	// a waiting refill of the same parameters: this one leaves at once, makes nothing and does not wait
	wl, err := LockFile(a.refillLockPath(o), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	got, err := a.Fill(o)
	wl.Unlock()
	if err != nil || got != nil || waited != 0 || time.Since(t0) > 5*time.Second || leaseContainers(t, a) != base {
		t.Fatalf("with a refill already waiting this one leaves at once and makes nothing: %v %v waited %d after %s", got, err, waited, time.Since(t0))
	}
	// the same pool asked for another size is another refill: it is not dropped
	o2 := o
	o2.N = 2
	wl, err = LockFile(a.refillLockPath(o), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = a.Fill(o2)
	wl.Unlock()
	if err != nil || len(got) != 2 || waited != 1 {
		t.Fatalf("a refill of another size is not in its way: %v %v waited %d", got, err, waited)
	}
	// a drain that happens while a refill (for a pool of 3: the 2 members are not enough, so it waits) waits cancels it: the members are gone, and it made none
	o3 := o
	o3.N = 3
	waitedHook = func() {
		if gone, err := a.Drain(p, repo); err != nil || len(gone) != 2 {
			t.Errorf("drain: %v %v", gone, err)
		}
	}
	got, err = a.Fill(o3)
	if err != nil || got != nil || leaseContainers(t, a) != base {
		t.Fatalf("a drain during the wait cancels the refill: %v %v, containers %d -> %d", got, err, base, leaseContainers(t, a))
	}
	// a drain from before a refill started does not stop it
	waitedHook = nil
	got, err = a.Fill(o)
	if err != nil || len(got) != 1 {
		t.Fatalf("an old drain marker does not stop a later refill: %v %v", got, err)
	}
	// a full pool: nothing to wait for
	waitedHook = func() { t.Error("a refill of a full pool waited for idle") }
	got, err = a.Fill(o)
	if err != nil || len(got) != 1 {
		t.Fatalf("a full pool: %v %v", got, err)
	}
}

// A member whose reserved port is taken is never claimed: the refill must not count it, and replaces it.
// A refill whose members are stale as soon as they are made stops after N of them instead of making them for ever.
func TestDockerPoolFillReplacesAnUnclaimableMemberAndStops(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	m := fillN(t, a, p, repo, 1)[0]
	l := listed(a, m)
	hold, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", l.Ports[0]))
	if err != nil {
		t.Skip("cannot take the reserved port to test with:", err)
	}
	got, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour})
	hold.Close()
	if err != nil || len(got) != 1 || got[0] == m || listed(a, m) != nil {
		t.Fatalf("a member that no claim would take is replaced by one that can be claimed: %v %v (old one still there: %v)", got, err, listed(a, m) != nil)
	}
	// members that do not outlive a claim of 0 s: a 10 ms ttl is over before the member exists. One call makes N of them at most.
	if gone, err := a.Drain(p, repo); err != nil || len(gone) != 1 { // an empty pool: the refill has to make a member
		t.Fatalf("drain: %v %v", gone, err)
	}
	done := make(chan struct{})
	var made []string
	var ferr error
	go func() {
		defer close(done)
		made, ferr = a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 10 * time.Millisecond})
	}()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("a refill whose members are stale when they are made never stops")
	}
	if ferr != nil || len(made) != 0 || len(mine(a)) != 0 {
		t.Fatalf("the member was stale when made: it is removed, none is warm, nothing is left behind: %v %v %v", made, ferr, mine(a))
	}
}

// An ordinary lease is v0.2.0's: taking it down leaves no claim record, however the removal goes.
func TestDockerDownOfAnOrdinaryLeaseKeepsNoRecord(t *testing.T) {
	a := testApp(t, 4)
	p, repo := selftestRepo(t, nil)
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Down(res.ID); err != nil {
		t.Fatal(err)
	}
	if ents, err := os.ReadDir(a.State + "/claims"); err == nil && len(ents) != 0 {
		t.Fatalf("taking an ordinary lease down must not leave a record: %v", ents)
	}
	if err := a.Down(res.ID); err != errNoLease {
		t.Fatalf("a lease that is gone: %v", err)
	}
	if ents, err := os.ReadDir(a.State + "/claims"); err == nil && len(ents) != 0 {
		t.Fatalf("nor for a lease that is not there: %v", ents)
	}
}

// A pool is not about one service: a profile that mixes MySQL (with a golden image), Redis and a generic service on a port estol picks is filled and claimed
// as one unit, every service answers on the port the warm lease recorded, and the data of the golden image is there after the thaw.
func TestDockerPoolMixedProfileOfSeveralKinds(t *testing.T) {
	a := testApp(t, 4)
	for _, img := range []string{"mysql:8.4", "redis:7-alpine", "memcached:alpine"} {
		if !a.D.ImageExists(img) {
			t.Skipf("%s is not present: %s", img, a.D.PullHint(img))
		}
	}
	p, repo := repoWith(t, `{"name":"selftest","ports":1,"key_paths":["testdata"],"services":{
		"db":{"kind":"mysql","database":"app","init_sql_files":["testdata/mysql_init.sql"]},
		"cache":{"kind":"redis"},
		"mc":{"kind":"generic","image":"memcached:alpine","ports":{"main":0},"command":["-m","16","-p","{self_main_port}"],"ready_port":"main"}},
		"env":{"DATABASE_DSN":"{db_dsn}","REDIS_ADDR":"{cache_addr}","MEMCACHED_ADDR":"{mc_addr}","HTTP_PORT":"{port0}"}}`)
	ids := fillN(t, a, p, repo, 1)
	m := listed(a, ids[0])
	if m == nil || !m.Pooled() || !m.allPaused() || len(m.Want) != 3 || len(m.Picked) != 1 || len(m.Ports) != 1 {
		t.Fatalf("one warm lease holds all three services, paused, with the port estol picked for memcached and the one reserved for the agent: %+v", m)
	}
	before := leaseContainers(t, a)
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil || res.ID != ids[0] || leaseContainers(t, a) != before {
		t.Fatalf("up takes the warm lease and starts nothing: %v want %s, containers %d -> %d: %v", res, ids[0], before, leaseContainers(t, a), err)
	}
	if want := fmt.Sprintf("127.0.0.1:%d", m.Picked[0]); res.Services["mc"].Addr != want || res.Env["MEMCACHED_ADDR"] != want {
		t.Fatalf("memcached answers on the port it was started with: %v %v (want %s)", res.Services["mc"], res.Env["MEMCACHED_ADDR"], want)
	}
	if res.Env["HTTP_PORT"] != fmt.Sprint(m.Ports[0]) || res.Env["REDIS_ADDR"] != fmt.Sprintf("127.0.0.1:%d", m.Port("cache")) {
		t.Fatalf("the environment points at the warm lease's ports: %v (lease %+v)", res.Env, m)
	}
	if got := mysqlOut(t, a, "agentbed-"+res.ID+"-db", "app", "select count(*) from marker"); got != "1" {
		t.Fatalf("the golden data is there after the thaw: %q", got)
	}
	for name, addr := range map[string]string{"cache": res.Services["cache"].Addr, "mc": res.Services["mc"].Addr, "db": res.Services["db"].Addr} {
		if !hostTCP(addr) {
			t.Errorf("%s does not answer on %s after the thaw", name, addr)
		}
	}
	c, err := net.DialTimeout("tcp", res.Services["mc"].Addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "version\r\n")
	if line, _ := io.ReadAll(io.LimitReader(c, 7)); string(line) != "VERSION" {
		t.Fatalf("memcached speaks after the thaw: %q", line)
	}
	if err := a.Down(res.ID); err != nil {
		t.Fatal(err)
	}
}

// Two checkouts of one repo (two worktrees) have the same profile name and, once their fixtures differ, two keys. A fill in one never evicts the other's
// warm leases to make room, and a drain in one leaves the other's alone; a stale warm lease of the same checkout still makes room for its replacement.
func TestDockerPoolCheckoutsLeaveEachOthersPoolsAlone(t *testing.T) {
	a := testApp(t, 8)
	p1, repo1 := selftestRepo(t, nil)
	_, repo2 := selftestRepo(t, nil)
	sql, _ := os.ReadFile(filepath.Join(repo2, "testdata", "init.sql"))
	os.WriteFile(filepath.Join(repo2, "testdata", "init.sql"), append(sql, []byte("\ninsert into marker(who) values ('other branch');\n")...), 0o644)
	p2, _, err := LoadProfile("", repo2)
	if err != nil {
		t.Fatal(err)
	}
	oldKeyAge = 0 // as if every warm lease had waited an hour: the age is not what protects the other checkout
	t.Cleanup(func() { oldKeyAge = time.Hour })
	m1 := fillN(t, a, p1, repo1, 1)[0]
	if _, err := a.EnsureGolden(p2, repo2); err != nil {
		t.Fatal(err)
	}
	all, _, _ := a.List()
	a.MaxLeases = len(all) + 1 // full but for the slot a fill keeps free
	got, err := a.Fill(FillOpts{Profile: p2, RepoDir: repo2, N: 1, TTL: 12 * time.Hour})
	if err != nil || len(got) != 0 || listed(a, m1) == nil {
		t.Fatalf("a fill in another checkout does not evict this checkout's warm lease: %v %v (still there: %v)", got, err, listed(a, m1) != nil)
	}
	a.MaxLeases += 4
	m2 := fillN(t, a, p2, repo2, 1)[0]
	if gone, err := a.Drain(p1, repo1); err != nil || len(gone) != 1 || gone[0] != m1 || listed(a, m2) == nil {
		t.Fatalf("a drain in one checkout removes only its own warm leases: %v %v (the other's still there: %v)", gone, err, listed(a, m2) != nil)
	}
}

// A refill that finds another one waiting leaves a mark; when a drain that came after the waiting refill started cancels it, the request that left the mark
// is still served. And a drain marker dated in the future (a clock that was set back) is ignored instead of cancelling every refill until the clock catches up.
func TestDockerPoolQueuedRefillSurvivesADrainAndAFutureMarkerIsIgnored(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	o := FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour, ClaimTTL: 2 * time.Hour, Idle: true}
	t.Cleanup(func() { waitedHook = nil })
	waitedHook = func() {
		if _, err := a.Drain(p, repo); err != nil { // the drain comes after this refill started...
			t.Errorf("drain: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		if got, err := a.Fill(o); err != nil || got != nil { // ...and a later release asks for the same refill: it leaves at once, with a mark
			t.Errorf("the queued request leaves at once: %v %v", got, err)
		}
	}
	got, err := a.Fill(o)
	waitedHook = nil
	if err != nil || len(got) != 1 {
		t.Fatalf("the waiting refill serves the request that came after the drain: %v %v", got, err)
	}
	if _, err := os.Stat(a.queuedPath(o)); err == nil {
		t.Error("the mark is consumed")
	}
	// a drain that is older than the request does not stop it; one that is newer does (the first case of TestDockerPoolRefillIsSingleFlightAndDrainCancelsIt)
	if _, err := a.Drain(p, repo); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(48 * time.Hour)
	if err := os.Chtimes(a.drainedPath(p.Name, repo), future, future); err != nil {
		t.Fatal(err)
	}
	got, err = a.Fill(o)
	if err != nil || len(got) != 1 {
		t.Fatalf("a drain marker from the future does not cancel a refill: %v %v", got, err)
	}
	if _, err := os.Stat(a.drainedPath(p.Name, repo)); err == nil {
		t.Error("the marker from the future is removed")
	}
}

// A warm lease being made is a cache: on a full VM it fails with "no capacity" and does not take the place of another warm lease (an ordinary start does).
func TestDockerPoolFillNeverEvictsAWarmLease(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	m := fillN(t, a, p, repo, 1)[0]
	key, err := a.fillKey(FillOpts{Profile: p, RepoDir: repo})
	if err != nil {
		t.Fatal(err)
	}
	all, _, _ := a.List()
	a.MaxLeases = len(all) // full: one warm lease and no free slot
	before := leaseContainers(t, a)
	_, err = a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: 12 * time.Hour, Pool: true, WantKey: key})
	if err == nil || !strings.Contains(err.Error(), "no capacity") || listed(a, m) == nil || leaseContainers(t, a) != before {
		t.Fatalf("a warm lease being made must not evict another: %v (still there: %v, containers %d -> %d)", err, listed(a, m) != nil, before, leaseContainers(t, a))
	}
}

// One profile's drain leaves another profile's warm leases of the same checkout alone.
func TestDockerPoolDrainLeavesOtherProfilesAlone(t *testing.T) {
	a := testApp(t, 8)
	pa, repo := selftestRepo(t, nil)
	pb, _ := selftestRepo(t, func(b *string) { *b = strings.Replace(*b, `"name": "selftest"`, `"name": "selftest-b"`, 1) })
	if pb.Name != "selftest-b" {
		t.Fatalf("the second profile was not renamed: %q", pb.Name)
	}
	ma := fillN(t, a, pa, repo, 1)[0]
	mb := fillN(t, a, pb, repo, 1)[0] // the same checkout dir for both: only the profile name differs
	if gone, err := a.Drain(pa, repo); err != nil || len(gone) != 1 || gone[0] != ma || listed(a, mb) == nil {
		t.Fatalf("a drain of one profile removes only that profile's warm leases: %v %v (the other's still there: %v)", gone, err, listed(a, mb) != nil)
	}
}

// Without a golden image for the current fixtures a fill makes nothing and says so; the next cold start builds the image.
func TestDockerPoolFillWithoutAGoldenImageDoesNothing(t *testing.T) {
	a := testApp(t, 8)
	var log strings.Builder
	a.Log = &log
	_, repo := selftestRepo(t, nil)
	sql, _ := os.ReadFile(filepath.Join(repo, "testdata", "init.sql"))
	os.WriteFile(filepath.Join(repo, "testdata", "init.sql"), append(sql, []byte(fmt.Sprintf("\n-- no golden image for this: %d\n", time.Now().UnixNano()))...), 0o644)
	p, _, err := LoadProfile("", repo)
	if err != nil {
		t.Fatal(err)
	}
	before := leaseContainers(t, a)
	got, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour})
	if err != nil || got != nil || leaseContainers(t, a) != before || !strings.Contains(log.String(), "not filling") {
		t.Fatalf("no golden image: nothing is made and the log says why: %v %v, containers %d -> %d, log %q", got, err, before, leaseContainers(t, a), log.String())
	}
}

// A claimer that took the record after the listing keeps its warm lease: whoever removes warm leases to make room works from a listing that may be stale.
func TestDockerPoolEvictionSkipsALeaseClaimedSinceTheListing(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, nil)
	m := fillN(t, a, p, repo, 1)[0]
	ls, _, _ := a.List()
	if !a.takeRecord(m, claimRec{PID: os.Getpid(), Expires: time.Now().Add(time.Hour).Unix()}) { // the claimer, between its record and its unpause
		t.Fatal("record")
	}
	t.Cleanup(func() { a.dropRecord(m); a.Down(m) })
	room := func(x []Lease) string { // full while the warm lease is in the listing, room once it is out
		if len(x) == 0 {
			return ""
		}
		return "full"
	}
	rest := a.evictWhere(ls, func(Lease) bool { return true }, room)
	if listed(a, m) == nil || !slices.ContainsFunc(rest, func(l Lease) bool { return l.ID == m }) {
		t.Fatalf("a lease with a record is not removed to make room: still there %v, in the result %v", listed(a, m) != nil, len(rest))
	}
}

// A warm lease is made with the declared weight (the fill admits and labels it with it), is claimed only by a claimer that declares the
// same figure, and keeps the weight when it is claimed.
func TestDockerPoolMemberCarriesTheDeclaredWeightAndOnlyThatClaimerTakesIt(t *testing.T) {
	a := testApp(t, 8)
	p, repo := selftestRepo(t, func(b *string) {
		*b = strings.Replace(*b, `"name": "selftest",`, `"name": "selftest", "weight_mib": 1000,`, 1)
	})
	if p.WeightMiB != 1000 {
		t.Fatalf("the test profile must declare 1000: %d", p.WeightMiB)
	}
	undeclared := p // the same checkout and services, no declared weight: another pool key
	undeclared.WeightMiB = 0
	// the fill leaves room for a lease that would claim the member: a warm lease of 1000 and a claimer of 1000 do not fit in 1400, two of 400 do
	if _, err := a.EnsureGolden(p, repo); err != nil {
		t.Fatal(err)
	}
	others, _, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	a.VMMiB = vmReserveMiB + budgeted(others) + 1000 + 400
	if ids, err := a.Fill(FillOpts{Profile: p, RepoDir: repo, N: 1, TTL: 12 * time.Hour}); err != nil || len(ids) != 0 {
		t.Fatalf("a fill at the declared 1000 must find no room for a warm lease and its claimer: made %v (%v)", ids, err)
	}
	a.VMMiB = 0 // the memory is not looked at below
	m := fillN(t, a, p, repo, 1)[0]
	if l := listed(a, m); l == nil || l.Weight != 1000 {
		t.Fatalf("the member is budgeted the declared figure: %+v", l)
	}
	cold, err := a.Up(UpOpts{Profile: undeclared, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if cold.ID == m {
		t.Fatalf("a claimer that declares nothing took the member made at 1000")
	}
	tags, _, err := a.goldenTags(undeclared, repo)
	if err != nil {
		t.Fatal(err)
	}
	if want := leaseWeightWithData(undeclared, a.goldenDataMiB(undeclared, tags)); want >= 1000 || func() bool { l := listed(a, cold.ID); return l == nil || l.Weight != want }() {
		t.Fatalf("a lease of the profile without the field keeps the weight its limits and data give (%d, below the declared 1000): %+v", want, listed(a, cold.ID))
	}
	res, err := a.Up(UpOpts{Profile: p, RepoDir: repo, TTL: time.Hour, OwnerPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != m {
		t.Fatalf("a claimer that declares the same figure must take the member %s, it made %s", m, res.ID)
	}
	if l := listed(a, res.ID); l == nil || !l.Claimed || l.Weight != 1000 {
		t.Fatalf("a claimed lease keeps the weight it was made with: %+v", l)
	}
	// the control of the refused fill: the same VM, the same checkout, no declared weight: there is room
	a.VMMiB = vmReserveMiB + budgeted(func() []Lease { l, _, _ := a.List(); return l }()) + 1000 + 400
	if ids, err := a.Fill(FillOpts{Profile: undeclared, RepoDir: repo, N: 1, TTL: 12 * time.Hour}); err != nil || len(ids) != 1 {
		t.Fatalf("without the declared weight the same fill finds room: made %v (%v)", ids, err)
	}
}
