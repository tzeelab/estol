package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// member is a warm member as the listing shows it: containers in `state`, made `age` ago, good for `ttl` from its creation.
func member(id, key string, age, ttl time.Duration, state string, now time.Time) Lease {
	created := now.Add(-age)
	return Lease{ID: id, Profile: "shop", Created: created, Expires: created.Add(ttl), StartBy: created.Add(ttl), Ports: []int{41060},
		Want: []string{"db"}, Svc: map[string]*SvcState{"db": {State: state, Ports: map[int]int{}}}, PoolKey: key, Weight: 400}
}

func neverAlive(int) bool { return false }

// scoped is an App for unit tests: a state dir, a daemon that says it is `engine`, and no way to reach a real daemon.
func scoped(state, engine string) *App {
	return &App{State: state, EngineID: func() string { return engine }, D: Docker{Host: "unix:///nonexistent/unit-test-never-connects.sock"}, MaxLeases: 12}
}

// shouldReapV020 is the reaper of v0.2.0 as it was released (git show v0.2.0:lease.go): the binary that cannot read pools or records.
func shouldReapV020(l Lease, now time.Time, alive func(int) bool) (bool, string) {
	if !l.Expires.IsZero() && now.After(l.Expires) && (l.OwnerPID <= 0 || !alive(l.OwnerPID) || now.After(l.Expires.Add(24*time.Hour))) {
		return true, "expired"
	}
	young := now.Sub(l.Created) < 2*time.Minute
	if l.OwnerPID > 0 && !young && !alive(l.OwnerPID) {
		return true, "owner process is gone"
	}
	if p := l.problem(); p != "" && !young && !now.Before(l.StartBy) {
		return true, p
	}
	return false, ""
}

func TestShouldReapOfPooledAndClaimedLeases(t *testing.T) {
	now := time.Now()
	h := time.Hour
	running := func(l Lease, st string) Lease { l.Svc["db"].State = st; return l }
	claimed := func(l Lease, owner int, startBy time.Time) Lease {
		l.Claimed, l.OwnerPID, l.Expires, l.StartBy = true, owner, now.Add(h), startBy
		return l
	}
	cases := []struct {
		name string
		l    Lease
		want bool
		why  string
	}{
		{"paused member 10 minutes old is healthy", member("aaaa0001", "k", 10*time.Minute, 12*h, "paused", now), false, ""},
		{"paused member 11 hours old is healthy", member("aaaa0002", "k", 11*h, 12*h, "paused", now), false, ""},
		{"member past its expiry goes", member("aaaa0003", "k", 13*h, 12*h, "paused", now), true, "expired"},
		{"unpaused member younger than the grace is a fill in progress", running(member("aaaa0004", "k", 5*time.Minute, 12*h, "paused", now), "running"), false, ""},
		{"unpaused member older than the grace is a fill that died", running(member("aaaa0005", "k", 11*time.Minute, 12*h, "paused", now), "running"), true, "not paused"},
		{"member whose container exited goes", running(member("aaaa0006", "k", 5*time.Minute, 12*h, "paused", now), "exited"), true, "exited"},
		{"member still being made may lack a container", func() Lease {
			l := member("aaaa0007", "k", 30*time.Second, 12*h, "paused", now)
			l.Svc = map[string]*SvcState{}
			return l
		}(), false, ""},
		{"member that lost a container goes", func() Lease {
			l := member("aaaa0008", "k", 5*time.Minute, 12*h, "paused", now)
			l.Svc = map[string]*SvcState{}
			return l
		}(), true, "missing"},
		// a claimed lease: made 10 minutes ago, claimed one second ago, still paused: its start_by is the grace
		{"claimed lease being thawed is no fault", claimed(member("bbbb0001", "k", 10*time.Minute, 12*h, "paused", now), 42, now.Add(3*time.Minute)), false, ""},
		{"claimed lease that stays paused past its start_by goes", claimed(member("bbbb0002", "k", 10*time.Minute, 12*h, "paused", now), 42, now.Add(-time.Second)), true, "paused"},
		{"claimed lease whose owner died goes", claimed(running(member("bbbb0003", "k", 10*time.Minute, 12*h, "paused", now), "running"), 42, now.Add(-time.Second)), true, "owner process is gone"},
		{"claimed lease of a live owner stays", claimed(running(member("bbbb0004", "k", 10*time.Minute, 12*h, "paused", now), "running"), 42, now.Add(-time.Second)), false, ""},
	}
	for _, c := range cases {
		alive := neverAlive
		if !strings.Contains(c.name, "died") { // the owner of a claimed lease lives, except in the case that says it died
			alive = func(p int) bool { return p == 42 }
		}
		got, why := shouldReap(c.l, now, alive)
		if got != c.want || (c.want && !strings.Contains(why, c.why)) {
			t.Errorf("%s: shouldReap = %v %q, want %v %q", c.name, got, why, c.want, c.why)
		}
	}
}

// A v0.2.0 binary on the same daemon sees a member as a lease with owner 0 and start_by = expires: it must not reap it before then, and a
// claimed lease keeps those labels, so it is safe until the member's expiry (a claim only takes members that outlive its own ttl).
func TestV020ReaperLeavesMembersAlone(t *testing.T) {
	now := time.Now()
	m := member("cccc0001", "k", 10*time.Minute, 12*time.Hour, "paused", now)
	m.PoolKey = "" // v0.2.0 does not know the field; it reads the rest of the labels
	if got, why := shouldReapV020(m, now, neverAlive); got {
		t.Fatalf("v0.2.0 would reap a paused member 10 minutes old: %s", why)
	}
	if got, _ := shouldReapV020(m, now.Add(11*time.Hour), neverAlive); got {
		t.Fatal("v0.2.0 would reap a paused member before its expiry")
	}
	if got, why := shouldReapV020(m, now.Add(13*time.Hour), neverAlive); !got || why != "expired" {
		t.Fatalf("v0.2.0 removes a member after its expiry: %v %q", got, why)
	}
}

// What a v0.2.0 binary sees of a CLAIMED lease: the member's labels, now with running containers. It keeps it until the member's label expiry.
func TestV020ReaperLeavesAClaimedLeaseAlone(t *testing.T) {
	now := time.Now()
	c := member("cccc0002", "k", 3*time.Hour, 12*time.Hour, "running", now) // thawed three hours after it was made; owner 0, start_by = expires
	c.PoolKey = ""
	for _, at := range []time.Duration{0, time.Hour, 8*time.Hour + 59*time.Minute} {
		if got, why := shouldReapV020(c, now.Add(at), neverAlive); got {
			t.Fatalf("v0.2.0 would reap a claimed lease %s after the claim: %s", at, why)
		}
	}
	if got, why := shouldReapV020(c, now.Add(9*time.Hour+time.Minute), neverAlive); !got || why != "expired" {
		t.Fatalf("v0.2.0 removes it at the label expiry, even if the claimer lives (the documented limit): %v %q", got, why)
	}
}

// The reaper for leases that are not pooled must be the one of v0.2.0, for every state, age, owner and expiry (the claim records and the pool
// rules may not reach an ordinary lease).
func TestShouldReapOfAnOrdinaryLeaseIsV020(t *testing.T) {
	now := time.Now()
	alive := func(p int) bool { return p == 42 }
	n := 0
	for _, owner := range []int{0, 42, 43} {
		for _, age := range []time.Duration{10 * time.Second, 5 * time.Minute, 3 * time.Hour} {
			for _, exp := range []time.Duration{-time.Hour, time.Hour, 30 * time.Hour} {
				for _, startBy := range []time.Duration{-time.Minute, time.Minute} {
					for _, st := range []string{"running", "paused", "exited", "missing"} {
						l := Lease{ID: "dddd0001", Profile: "shop", Created: now.Add(-age), Expires: now.Add(exp), StartBy: now.Add(startBy), OwnerPID: owner, Want: []string{"db"}, Svc: map[string]*SvcState{}}
						if st != "missing" {
							l.Svc["db"] = &SvcState{State: st, Ports: map[int]int{}}
						}
						for _, at := range []time.Duration{0, 3 * time.Hour, 26 * time.Hour} {
							g1, w1 := shouldReap(l, now.Add(at), alive)
							g2, w2 := shouldReapV020(l, now.Add(at), alive)
							if g1 != g2 || w1 != w2 {
								t.Fatalf("owner %d age %s expires %s start_by %s %s at +%s: now %v %q, v0.2.0 %v %q", owner, age, exp, startBy, st, at, g1, w1, g2, w2)
							}
							n++
						}
					}
				}
			}
		}
	}
	t.Logf("%d combinations equal to v0.2.0", n)
}

func TestPoolKeySeparatesWhatMustNotBeShared(t *testing.T) {
	d := t.TempDir()
	a := &App{}
	body := func(extra string) Profile {
		return loadJSON(t, d, `{"name":"x","services":{"es":{"kind":"generic","image":"es:1","ports":{"http":9200},"memory":"1536m","env":{"A":"1"`+extra+`}}}}`)
	}
	base := body("")
	ids := map[string]string{"es:1": "sha256:aaa"}
	k := a.poolKey(base, nil, ids)
	if k != a.poolKey(body(""), nil, ids) || len(k) != 16 {
		t.Fatalf("the key must be stable and 16 hex characters: %q", k)
	}
	for name, other := range map[string]string{
		"image id":   a.poolKey(base, nil, map[string]string{"es:1": "sha256:bbb"}),
		"golden tag": a.poolKey(base, map[string]string{"es": "agentbed-golden/x/es:123"}, ids),
		"env":        a.poolKey(body(`,"B":"2"`), nil, ids),
		"ports":      a.poolKey(func() Profile { p := base; p.Ports = 2; return p }(), nil, ids),
		"name":       a.poolKey(func() Profile { p := base; p.Name = "y"; return p }(), nil, ids),
	} {
		if other == k {
			t.Errorf("a different %s must give a different key", name)
		}
	}
	// what the claimer's own profile may differ in without changing the key: the env mapping is expanded at claim time from the member's ports
	p2 := body("")
	p2.Env = map[string]string{"URL": "http://localhost:{es_port}"}
	if a.poolKey(p2, nil, ids) != k {
		t.Error("the profile's env mapping is expanded at claim time and must not change the key")
	}
}

func TestPoolEligibility(t *testing.T) {
	d := t.TempDir()
	ok := loadJSON(t, d, `{"name":"x","services":{"c":{"kind":"redis"}}}`)
	if err := poolEligible(ok); err != nil {
		t.Fatal(err)
	}
	ar := loadJSON(t, d, `{"name":"x","services":{"c":{"kind":"redis"}},"after_ready":[["true"]]}`)
	if err := poolEligible(ar); err == nil || !strings.Contains(err.Error(), "after_ready") {
		t.Fatalf("after_ready must make a profile ineligible: %v", err)
	}
	if err := poolEligible(Profile{Name: "x", Compose: &Compose{}}); err == nil || !strings.Contains(err.Error(), "compose") {
		t.Fatalf("compose must make a profile ineligible: %v", err)
	}
	if err := poolEligible(Profile{Name: "x"}); err == nil {
		t.Fatal("no services must be ineligible")
	}
}

func TestPickedPortsAreReplayedInTheOrderTheyWerePicked(t *testing.T) {
	d := t.TempDir()
	// four ports estol picks in one service (the most a service has)
	p := loadJSON(t, d, `{"name":"x","services":{"kafka":{"kind":"generic","image":"k:1","ports":{"main":0,"admin":0,"p3":0,"p4":0},"ready_port":"main"},"es":{"kind":"generic","image":"e:1","ports":{"http":0,"fixed":9999},"ready_port":"http"}}}`)
	n := 41000
	var resolved []Svc
	for _, s := range p.Svcs {
		r, err := s.resolve(func() (int, error) { n++; return n, nil })
		if err != nil {
			t.Fatal(err)
		}
		resolved = append(resolved, r)
	}
	for rep := 0; rep < 64; rep++ { // map order is a rotation of the insertion order: one try finds a missing sort one time in four, sixty-four do not miss it
		picked := pickedPorts(resolved)
		if len(picked) != 5 {
			t.Fatalf("five ports were picked: %v", picked)
		}
		next := 0
		for i, s := range p.Svcs { // the replay of a claim
			r, err := s.resolve(func() (int, error) { next++; return picked[next-1], nil })
			if err != nil {
				t.Fatal(err)
			}
			for name, port := range resolved[i].Ports {
				if r.Ports[name] != port {
					t.Fatalf("%s.%s: replay gave %d, the member was made with %d", s.Name, name, r.Ports[name], port)
				}
			}
		}
		if next != 5 {
			t.Fatalf("the replay must use every picked port exactly once, used %d", next)
		}
	}
}

func TestClaimRecordsAreAtomicAndTolerant(t *testing.T) {
	a := scoped(t.TempDir(), "engine-1")
	var won atomic.Int32
	var wg sync.WaitGroup
	stop, torn := make(chan struct{}), make(chan string, 1)
	go func() { // a reader must never see a record half written, however the takers race
		for {
			select {
			case <-stop:
				return
			default:
			}
			for id, r := range a.readClaims() {
				if r.bad {
					select {
					case torn <- id:
					default:
					}
				}
			}
		}
	}()
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if a.takeRecord("aaaa1111", claimRec{PID: os.Getpid(), Expires: time.Now().Add(time.Hour).Unix()}) {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	select {
	case id := <-torn:
		t.Fatalf("a reader saw the record of %s half written", id)
	default:
	}
	// and again, many times over, with a reader that never stops: losers of the race must not touch the file the winner linked
	stop2 := make(chan struct{})
	torn2 := make(chan string, 1)
	go func() {
		for {
			select {
			case <-stop2:
				return
			default:
			}
			for id, r := range a.readClaims() {
				if r.bad {
					select {
					case torn2 <- id:
					default:
					}
				}
			}
		}
	}()
	for round := range 300 {
		id := fmt.Sprintf("bb%06d", round)
		var rw sync.WaitGroup
		for range 8 {
			rw.Go(func() { a.takeRecord(id, claimRec{PID: os.Getpid(), Expires: time.Now().Add(time.Hour).Unix()}) })
		}
		rw.Wait()
	}
	close(stop2)
	select {
	case id := <-torn2:
		t.Fatalf("a reader saw the record of %s half written while claimers raced", id)
	default:
	}
	for round := range 300 {
		a.dropRecord(fmt.Sprintf("bb%06d", round))
	}
	if won.Load() != 1 {
		t.Fatalf("exactly one claimer may take a member, %d did", won.Load())
	}
	ents, _ := os.ReadDir(a.claimsDir())
	if len(ents) != 1 || ents[0].Name() != "aaaa1111.json" {
		t.Fatalf("only the record may be left, no temporary files: %v", ents)
	}
	now := time.Now()
	ls := []Lease{member("aaaa1111", "k", time.Hour, 12*time.Hour, "running", now), member("bbbb2222", "k", time.Hour, 12*time.Hour, "paused", now)}
	ls[0].PoolBy, ls[1].PoolBy = a.scope(), a.scope()
	a.mergeClaims(ls)
	if !ls[0].Claimed || ls[0].OwnerPID != os.Getpid() || ls[0].Pooled() || !ls[1].Pooled() {
		t.Fatalf("the record belongs to the first lease only: %+v / %+v", ls[0], ls[1])
	}
	if time.Until(ls[0].Expires) < 59*time.Minute || ls[0].Expires.After(now.Add(61*time.Minute)) {
		t.Fatalf("a claimed lease expires when its record says: %v", ls[0].Expires)
	}
	// an empty and a half written record (a crash, a full disk) mean "claimed by nobody alive", never "free" and never an error
	os.WriteFile(filepath.Join(a.claimsDir(), "bbbb2222.json"), nil, 0o600)
	os.WriteFile(filepath.Join(a.claimsDir(), "cccc3333.json"), []byte(`{"pid":1,"expi`), 0o600)
	os.WriteFile(filepath.Join(a.claimsDir(), ".dddd4444.9.tmp"), []byte(`{`), 0o600)
	ls = []Lease{member("bbbb2222", "k", time.Hour, 12*time.Hour, "paused", now), member("cccc3333", "k", time.Hour, 12*time.Hour, "paused", now)}
	ls[0].PoolBy, ls[1].PoolBy = a.scope(), a.scope()
	a.mergeClaims(ls)
	for _, l := range ls {
		if !l.Claimed || l.Pooled() || l.OwnerPID != 0 {
			t.Errorf("an unreadable record must count as claimed by nobody: %+v", l)
		}
		// never "free" (it is not a member any more) and never reaped for a fault it cannot be shown to have: the label expiry is the bound
		if got, why := shouldReap(l, now.Add(time.Hour), neverAlive); got {
			t.Errorf("a lease with an unreadable record is kept while its label allows: %s", why)
		}
		if got, why := shouldReap(l, now.Add(13*time.Hour), neverAlive); !got || why != "expired" {
			t.Errorf("a lease with an unreadable record goes at its label expiry: %v %q", got, why)
		}
	}
	if got := a.claimIDs(); len(got) != 3 || got[".dddd4444.9.tmp"] {
		t.Fatalf("dot files are not records: %v", got)
	}
	a.sweepRecords(a.claimIDs(), []Lease{{ID: "aaaa1111"}})
	if got := a.claimIDs(); len(got) != 1 || !got["aaaa1111"] {
		t.Fatalf("records of leases that are gone must be swept, the live one kept: %v", got)
	}
	a.dropRecord("aaaa1111")
	if len(a.claimIDs()) != 0 {
		t.Fatal("dropRecord")
	}
}

func TestClaimCandidatesAndEvictionOrder(t *testing.T) {
	now := time.Now()
	h := time.Hour
	all := []Lease{
		member("00000001", "k", 3*h, 12*h, "paused", now),
		member("00000002", "k", 5*h, 12*h, "paused", now),     // oldest: first
		member("00000003", "other", 6*h, 12*h, "paused", now), // another key
		member("00000004", "k", 4*h, 12*h, "running", now),    // not entirely paused
		member("00000005", "k", 2*h, 12*h, "paused", now),
		member("00000006", "k", 11*h+50*time.Minute, 12*h, "paused", now), // outlives the claim by 10 minutes only
	}
	taken := member("00000007", "k", 6*h, 12*h, "paused", now)
	taken.Claimed = true
	all = append(all, taken)
	usable := func(l Lease) bool { return l.ID != "00000005" } // its reserved port is busy
	got := claimCandidates(all, "k", now, 2*h, usable)
	var ids []string
	for _, l := range got {
		ids = append(ids, l.ID)
	}
	if want := []string{"00000002", "00000001"}; !slices.Equal(ids, want) {
		t.Fatalf("candidates for a 2 h claim: %v, want %v (oldest first; not the other key, not the running one, not the claimed one, not the one that expires within the claim, not the one with a busy port)", ids, want)
	}
	ids = nil
	for _, l := range claimCandidates(all, "k", now, 5*time.Minute, usable) {
		ids = append(ids, l.ID)
	}
	if want := []string{"00000006", "00000002", "00000001"}; !slices.Equal(ids, want) {
		t.Fatalf("a short claim may also take the one that expires soon, which is the oldest: %v, want %v", ids, want)
	}
	var ev []string
	for _, l := range evictable(all) {
		ev = append(ev, l.ID)
	}
	if want := []string{"00000006", "00000003", "00000002", "00000001", "00000005"}; !slices.Equal(ev, want) {
		t.Fatalf("eviction order %v, want %v (entirely paused and unclaimed, oldest first, any key)", ev, want)
	}
}

func TestPoolStateAndUsageText(t *testing.T) {
	now := time.Now()
	m := member("00000001", "k", time.Hour, 12*time.Hour, "paused", now)
	if m.state() != "pooled" {
		t.Fatal(m.state())
	}
	r := member("00000002", "k", time.Hour, 12*time.Hour, "running", now)
	if got := r.state(); got != "pooled, not paused (db is running)" {
		t.Fatal(got)
	}
	a := &App{MaxLeases: 12}
	if got := a.usage([]Lease{m, r, {ID: "00000003"}}); got != "3 leases (max 12), 2 of them pooled" {
		t.Fatal(got)
	}
	if got := a.usage([]Lease{{ID: "00000003"}}); got != "1 leases (max 12)" {
		t.Fatalf("no pool, no change to the text: %q", got)
	}
}

func TestRefillCommandLine(t *testing.T) {
	got := strings.Join(refillArgs(Docker{Host: "unix:///x.sock"}, "/r/.estol.json", 2, 2*time.Hour), " ")
	if want := "pool fill -n 2 -idle -ttl 12h0m0s -claim-ttl 2h0m0s --host unix:///x.sock --profile /r/.estol.json"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if got := strings.Join(refillArgs(Docker{Context: "lab"}, "", 1, 2*time.Hour), " "); !strings.Contains(got, "--context lab") || strings.Contains(got, "--profile") || strings.Contains(got, "--host") {
		t.Fatal(got)
	}
	if got := strings.Join(refillArgs(Docker{}, "", 1, 2*time.Hour), " "); strings.Contains(got, "--context") || strings.Contains(got, "--host") {
		t.Fatalf("a run on the daemon of the environment hands nothing over: %s", got)
	}
	// every --ttl a run accepts that can be pooled gives a refill that validates; a longer one gets no refill at all (see TestStartRefillOfARunNoMemberCouldServe)
	if checkTTL(maxTTL) != nil || checkTTL(maxTTL+time.Second) == nil {
		t.Fatal("maxTTL is the limit of checkTTL")
	}
	for claim := time.Hour; claim <= maxTTL-time.Hour; claim += 7*time.Hour + 13*time.Minute {
		if m := memberTTL(claim); m < claim+time.Hour || checkTTL(m) != nil {
			t.Errorf("a %s run: member ttl %s must outlive it by an hour and be a valid -ttl", claim, m)
		}
	}
	if m := memberTTL(maxTTL - time.Hour); m != maxTTL {
		t.Errorf("the longest claim a refill serves gets the longest member: %s", m)
	}
	// members must outlive the runs they are for: a 24 h run gets members that can still serve one after a day in the pool
	for claim, want := range map[time.Duration]time.Duration{time.Hour: 12 * time.Hour, 2 * time.Hour: 12 * time.Hour, 24 * time.Hour: 34 * time.Hour} {
		if got := memberTTL(claim); got != want {
			t.Errorf("memberTTL(%s) = %s, want %s", claim, got, want)
		}
		if memberTTL(claim) < claim+time.Hour {
			t.Errorf("members for a %s claim must outlive it by an hour", claim)
		}
	}
}

// The detached refill runs in the repo directory, not where the run was started: everything it is told by path must be absolute.
func TestStartRefillHandsOverAbsolutePaths(t *testing.T) {
	work, repo := t.TempDir(), t.TempDir()
	t.Chdir(work)
	if err := os.MkdirAll("state", 0o700); err != nil {
		t.Fatal(err)
	}
	var got *exec.Cmd
	old := startDetached
	startDetached = func(c *exec.Cmd) error { got = c; return nil }
	t.Cleanup(func() { startDetached = old })
	a := scoped("state", "e1") // a relative state dir, as ESTOL_STATE=state would give
	if err := a.startRefill("sub/.estol.json", repo, 2, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Dir != repo {
		t.Fatalf("the refill runs in the repo: %+v", got)
	}
	wantState, _ := filepath.Abs("state")
	if !slices.Contains(got.Env, "ESTOL_STATE="+wantState) {
		t.Fatalf("the state dir is handed over as an absolute path %q, env has %v", wantState, got.Env[max(0, len(got.Env)-3):])
	}
	line := strings.Join(got.Args[1:], " ")
	wantProfile, _ := filepath.Abs("sub/.estol.json")
	for _, w := range []string{"pool fill -n 2 -idle", "-ttl 34h0m0s", "-claim-ttl 24h0m0s", "--profile " + wantProfile} {
		if !strings.Contains(line, w) {
			t.Errorf("refill command line %q lacks %q", line, w)
		}
	}
	if _, err := os.Stat(filepath.Join(wantState, "pool-fill.log")); err != nil {
		t.Errorf("the refill logs to pool-fill.log in the state dir: %v", err)
	}
}

func TestStartRefillOfARunNoMemberCouldServe(t *testing.T) {
	old := startDetached
	startDetached = func(c *exec.Cmd) error { t.Error("a refill was started for a run no member can serve"); return nil }
	t.Cleanup(func() { startDetached = old })
	a := scoped(t.TempDir(), "e1")
	if err := a.startRefill("", t.TempDir(), 1, maxTTL); err != nil {
		t.Fatal(err)
	}
}

func TestParseInfo(t *testing.T) {
	for _, c := range []struct {
		in       string
		mib      int
		id       string
		asked, e bool
	}{
		{"24.0.7|8589934592|AB12:CD34", 8192, "AB12:CD34", true, false},
		{"24.0.7|8589934592|AB12:CD34\r\n", 8192, "AB12:CD34", true, false},
		{"24.0.7|8589934592|", 8192, "", true, false}, // a daemon without an ID: asked, and the answer is empty
		{"24.0.7|8589934592", 8192, "", false, false}, // a daemon or CLI that drops the field
		{"", 0, "", false, true},
		{"24.0.7", 0, "", false, true},
	} {
		mib, id, asked, err := parseInfo(c.in)
		if (err != nil) != c.e || mib != c.mib || id != c.id || asked != c.asked {
			t.Errorf("parseInfo(%q) = %d %q %v %v", c.in, mib, id, asked, err)
		}
	}
	a := scoped(t.TempDir(), "")
	a.engineAsked = true
	a.EngineID = func() string { t.Error("a daemon that said it has no ID was asked again"); return "" }
	if a.scope() != "" {
		t.Fatal("no ID, no scope")
	}
}

func TestPoolFillUsage(t *testing.T) {
	for _, args := range [][]string{{"-n", "0"}, {"-ttl", "2h", "-claim-ttl", "2h"}, {"-ttl", "0s"}, {"-claim-ttl", "0s"}, {"-ttl", "13h", "-claim-ttl", "12h30m"}} {
		if code := cmdPoolFill(args); code != 2 {
			t.Errorf("pool fill %v: exit %d, want 2 (usage)", args, code)
		}
	}
}

func TestSumCPU(t *testing.T) {
	for in, want := range map[string]float64{"": 0, "0.50%": 0.5, "--": 0, "12.50%\n250.00%\n0.00%": 262.5, "3.00% --\n4.00%": 7, "garbage": 0} {
		if got := sumCPU(in); got != want {
			t.Errorf("sumCPU(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestWarmMembersAreTheOnesAClaimCouldTake(t *testing.T) {
	now := time.Now()
	h := time.Hour
	fresh := member("eeee0001", "k", time.Hour, 12*h, "paused", now)
	stale := member("eeee0002", "k", 11*h, 12*h, "paused", now) // one hour left
	other := member("eeee0003", "other", time.Hour, 12*h, "paused", now)
	running := member("eeee0004", "k", time.Hour, 12*h, "running", now)
	claimed := member("eeee0005", "k", time.Hour, 12*h, "paused", now)
	claimed.Claimed = true
	foreign := member("eeee0006", "k", time.Hour, 12*h, "paused", now)
	foreign.Foreign = true
	ls := []Lease{fresh, stale, other, running, claimed, foreign}
	if got := warmMembers(ls, "k", now, 2*h, nil); !slices.Equal(got, []string{"eeee0001"}) {
		t.Fatalf("for a 2 h claim only the fresh member counts: %v", got)
	}
	if got := warmMembers(ls, "k", now, 0, nil); !slices.Equal(got, []string{"eeee0001", "eeee0002"}) {
		t.Fatalf("without a claim length, every unexpired entirely paused member of the key counts: %v", got)
	}
	// a member the claim path would skip (a port it reserved is taken) is not warm: the pool must not read full while every claim starts cold
	if got := warmMembers(ls, "k", now, 0, func(l Lease) bool { return l.ID != "eeee0001" }); !slices.Equal(got, []string{"eeee0002"}) {
		t.Fatalf("a member that cannot be claimed does not count: %v", got)
	}
	if got := warmMembers(nil, "k", now, 0, nil); got == nil || len(got) != 0 {
		t.Fatalf("no members is an empty list, not nil (nil means a fill did nothing): %#v", got)
	}
}

// evictWhere must not call docker when it cannot or need not remove anything (the App here has no daemon to reach).
func TestEvictWhereNeedsRoomAndRemovesNothingForNothing(t *testing.T) {
	now := time.Now()
	a := scoped(t.TempDir(), "e1")
	a.MaxLeases = 2
	m1, m2 := member("ffff0001", "k", time.Hour, 12*time.Hour, "paused", now), member("ffff0002", "k", 2*time.Hour, 12*time.Hour, "paused", now)
	m1.PoolBy, m2.PoolBy = a.scope(), a.scope()
	room := func(ls []Lease) string { return a.refusal(ls, 400) }
	ls := []Lease{m1}
	if got := a.evictWhere(ls, func(Lease) bool { return true }, room); len(got) != 1 {
		t.Fatalf("with room nothing is removed: %v", got)
	}
	ls = []Lease{m1, m2} // full
	if got := a.evictWhere(ls, func(Lease) bool { return false }, room); len(got) != 2 {
		t.Fatalf("members the predicate rejects stay: %v", got)
	}
	foreign := m2
	foreign.PoolBy, foreign.Foreign = "other-scope", true // as mergeClaims leaves it
	if got := a.evictWhere([]Lease{m1, foreign}, func(l Lease) bool { return l.ID == "ffff0002" }, room); len(got) != 2 {
		t.Fatalf("a member of another scope is never removed: %v", got)
	}
	// removing every candidate could not make room (an ordinary lease holds the memory and a lease this heavy never fits beside it): none is removed
	a.VMMiB, a.MaxLeases = 3000, 10
	ord := member("ffff0003", "", 5*time.Minute, 12*time.Hour, "running", now)
	ord.Weight = 900
	heavy := func(ls []Lease) string { return a.refusal(ls, 5000) }
	if why := heavy([]Lease{ord}); why == "" {
		t.Fatal("test setup: the heavy lease must not fit beside the ordinary one")
	}
	if got := a.evictWhere([]Lease{ord, m1, m2}, func(Lease) bool { return true }, heavy); len(got) != 3 {
		t.Fatalf("no point removing members when it cannot make room: %v", got)
	}
	if ids := a.claimIDs(); len(ids) != 0 {
		t.Fatalf("a removal that never started leaves no record behind: %v", ids)
	}
}

func TestFillRefusesMembersThatCannotServeAClaim(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","services":{"es":{"kind":"generic","image":"es:1","ports":{"http":9200}}}}`)
	a := scoped(t.TempDir(), "e1")
	if _, err := a.Fill(FillOpts{Profile: p, N: 1, TTL: 2 * time.Hour, ClaimTTL: 2 * time.Hour}); err == nil || !strings.Contains(err.Error(), "outlive") {
		t.Fatalf("a member that lives as long as the claim it serves is refused: %v", err)
	}
}

// Records live under the state dir AND the daemon, so a member belongs to the (state dir, daemon) that made it. Another state dir on the same
// daemon (a CI job with its own ESTOL_STATE, another user), or the same state dir on another daemon (--context B), must neither take it, nor evict
// it, nor drain it, nor sweep its records, nor reap it as "not paused" when its real owner has claimed and thawed it.
func TestAMemberOfAnotherScopeIsLeftAlone(t *testing.T) {
	now := time.Now()
	shared := t.TempDir()
	mine, theirs, otherDaemon := scoped(shared, "engine-1"), scoped(t.TempDir(), "engine-1"), scoped(shared, "engine-2")
	if mine.scope() == theirs.scope() || mine.scope() == otherDaemon.scope() || len(mine.scope()) != 8 {
		t.Fatalf("the scope differs between state dirs and between daemons: %s %s %s", mine.scope(), theirs.scope(), otherDaemon.scope())
	}
	if again := scoped(shared, "engine-1"); again.scope() != mine.scope() {
		t.Fatal("the scope of the same state dir on the same daemon is stable")
	}
	own := member("aaaa0001", "k", time.Hour, 12*time.Hour, "paused", now)
	own.PoolBy = mine.scope()
	// claimed and thawed by its own scope: running, pool labels still on it, no record in the OTHER scopes
	claimed := member("aaaa0002", "k", time.Hour, 12*time.Hour, "running", now)
	claimed.PoolBy = mine.scope()
	mine.takeRecord("aaaa0002", claimRec{PID: 42, Expires: now.Add(time.Hour).Unix(), StartBy: now.Add(time.Minute).Unix()})
	for name, other := range map[string]*App{"another state dir": theirs, "another daemon, same state dir": otherDaemon} {
		ls := []Lease{own, claimed}
		other.mergeClaims(ls)
		for _, l := range ls {
			if !l.Foreign || l.Claimed {
				t.Fatalf("%s sees a foreign member: %+v", name, l)
			}
			if got, why := shouldReap(l, now.Add(time.Hour), neverAlive); got {
				t.Fatalf("%s: a foreign member, running or paused, is not reaped for being unpaused: %s", name, why)
			}
			got, why := shouldReap(l, now.Add(13*time.Hour), neverAlive)
			if l.allPaused() && (!got || why != "expired") {
				t.Fatalf("%s: a paused member nobody can claim from here goes at its expiry: %v %q", name, got, why)
			}
			if !l.allPaused() && got {
				// claimed by the other scope, whose owner this scope cannot see: a run may outlive its ttl, as it may with v0.2.0 (a live owner keeps its lease a day)
				t.Fatalf("%s: a running lease of another scope is not reaped at its label expiry: %q", name, why)
			}
			if got, why := shouldReap(l, now.Add(37*time.Hour), neverAlive); !got || why != "expired" {
				t.Fatalf("%s: but a day past its expiry nothing keeps it: %v %q", name, got, why)
			}
			want := "pooled by another state dir"
			if !l.allPaused() {
				want = "in use or being made by another state dir" // its record is on the other scope: a claimed lease cannot be told from a warm one being made
			}
			if l.state() != want {
				t.Fatalf("%s: state %q, want %q", name, l.state(), want)
			}
		}
		if n := countPooled(ls); n != 1 {
			t.Fatalf("%s: only the paused one is a warm lease: counted %d", name, n)
		}
		if got := claimCandidates(ls, "k", now, time.Hour, func(Lease) bool { return true }); len(got) != 0 {
			t.Fatalf("%s: a foreign member is not claimed: %v", name, got)
		}
		if got := evictable(ls); len(got) != 0 {
			t.Fatalf("%s: a foreign member is not evicted: %v", name, got)
		}
		if len(other.claimIDs()) != 0 {
			t.Fatalf("%s sees records that are not its own: %v", name, other.claimIDs())
		}
		other.dropRecord("aaaa0002") // what its reap or its Down would do to a record of that id
		other.sweepRecords(other.claimIDs(), nil)
		if !mine.claimIDs()["aaaa0002"] {
			t.Fatalf("%s removed the record of a lease that lives on the other scope: the claimed lease would look like a broken member", name)
		}
	}
	// the same leases seen from the scope that made them
	ls := []Lease{own, claimed}
	mine.mergeClaims(ls)
	if ls[0].Foreign || !ls[0].Pooled() || ls[1].Foreign || ls[1].Pooled() || !ls[1].Claimed || ls[1].OwnerPID != 42 {
		t.Fatalf("its own scope sees one member and one claimed lease: %+v / %+v", ls[0], ls[1])
	}
	// a daemon that does not say who it is: nothing is pooled, nothing is touched
	blind := scoped(shared, "")
	ls = []Lease{own, claimed}
	blind.mergeClaims(ls)
	if !ls[0].Foreign || !ls[1].Foreign || blind.takeRecord("aaaa0003", claimRec{}) || len(blind.claimIDs()) != 0 {
		t.Fatal("without a daemon id every member is foreign and no record can be made")
	}
}

// An ordinary lease (no pool label) never sees a record, even one with its id: it is what v0.2.0 reaps. Down used to write one for every lease.
func TestAnOrdinaryLeaseIgnoresClaimRecords(t *testing.T) {
	now := time.Now()
	a := scoped(t.TempDir(), "e1")
	l := member("bbbb0009", "", 3*time.Hour, 12*time.Hour, "running", now)
	l.OwnerPID = 43 // dead
	if !a.takeRecord(l.ID, claimRec{Expires: now.Add(10 * time.Minute).Unix()}) {
		t.Fatal("record")
	}
	ls := []Lease{l}
	a.mergeClaims(ls)
	if ls[0].Claimed || ls[0].OwnerPID != 43 || !ls[0].Expires.Equal(l.Expires) || ls[0].Foreign {
		t.Fatalf("a record must not change an ordinary lease: %+v", ls[0])
	}
	if got, why := shouldReap(ls[0], now, neverAlive); !got || why != "owner process is gone" {
		t.Fatalf("the reaper of v0.2.0 still removes it: %v %q", got, why)
	}
}

// A refill and a drain are about one profile: the lock a waiting refill holds and the marker a drain leaves must not reach another profile's pool.
func TestRefillLocksAndDrainMarkersAreForTheirOwnProfile(t *testing.T) {
	a := scoped(t.TempDir(), "engine-1")
	o := FillOpts{Profile: Profile{Name: "a"}, RepoDir: t.TempDir(), N: 1, TTL: 12 * time.Hour, ClaimTTL: 2 * time.Hour}
	same := o
	paths := map[string]string{"same": a.refillLockPath(same)}
	for name, mut := range map[string]func(*FillOpts){
		"profile": func(x *FillOpts) { x.Profile.Name = "b" },
		"repo":    func(x *FillOpts) { x.RepoDir = t.TempDir() },
		"n":       func(x *FillOpts) { x.N = 2 },
		"claim":   func(x *FillOpts) { x.ClaimTTL = time.Hour },
	} {
		x := o
		mut(&x)
		paths[name] = a.refillLockPath(x)
	}
	if paths["same"] != a.refillLockPath(o) {
		t.Fatal("the same parameters wait on the same lock")
	}
	seen := map[string]string{}
	for name, path := range paths {
		if other, dup := seen[path]; dup {
			t.Errorf("%s and %s share the refill lock %s", name, other, path)
		}
		seen[path] = name
	}
	if scoped(a.State, "engine-2").refillLockPath(o) == paths["same"] {
		t.Error("the same state dir on another daemon has its own refill lock")
	}
	// the same checkout reached through a symlink is the same checkout: one refill waits, not two
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(o.RepoDir, link); err != nil {
		t.Fatal(err)
	}
	viaLink := o
	viaLink.RepoDir = link
	if a.refillLockPath(viaLink) != paths["same"] || checkoutID(link) != checkoutID(o.RepoDir) {
		t.Error("a checkout reached through a symlink has the lock and the id of the real path")
	}
	if checkoutID(o.RepoDir) == checkoutID(t.TempDir()) {
		t.Error("two directories have two checkout ids")
	}
	// a drain leaves its marker for its own profile in its own checkout, before it lists anything
	before := time.Now().Add(-time.Second)
	if _, err := a.Drain(Profile{Name: "a"}, o.RepoDir); err == nil {
		t.Fatal("the daemon of this test cannot be reached")
	}
	if fi, err := os.Stat(a.drainedPath("a", o.RepoDir)); err != nil || fi.ModTime().Before(before) {
		t.Fatalf("a drain marks its profile: %v", err)
	}
	if _, err := os.Stat(a.drainedPath("b", o.RepoDir)); err == nil {
		t.Fatal("a drain of profile a must not cancel the refills of profile b")
	}
	if _, err := os.Stat(a.drainedPath("a", t.TempDir())); err == nil {
		t.Fatal("a drain in one checkout must not cancel the refills of another checkout of the same profile")
	}
}

// The files refills and drains leave are removed once a day old; a lock that somebody holds, and every other file, stay.
func TestSweepPoolFilesRemovesOnlyOldLeftovers(t *testing.T) {
	a := scoped(t.TempDir(), "engine-1")
	age := func(name string, d time.Duration) string {
		p := filepath.Join(a.State, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-d)
		os.Chtimes(p, when, when)
		return p
	}
	oldLock, youngLock := age("pool-refill-aaaaaaaa.lock", 25*time.Hour), age("pool-refill-bbbbbbbb.lock", time.Hour)
	heldLock := age("pool-refill-cccccccc.lock", 48*time.Hour)
	oldQueued, oldDrain, youngDrain := age("pool-refill-aaaaaaaa.queued", 30*time.Hour), age("pool.drained-aaaaaaaa", 26*time.Hour), age("pool.drained-bbbbbbbb", time.Minute)
	other := []string{age("pool.lock", 72*time.Hour), age("pool-fill.log", 72*time.Hour), age("pool-refill-notours", 72*time.Hour), age("something.lock", 72*time.Hour)}
	held, err := LockFile(heldLock, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.sweepPoolFiles(time.Now())
	held.Unlock()
	for _, p := range []string{oldLock, oldQueued, oldDrain} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s is a day old and nobody holds it: it should be gone", filepath.Base(p))
		}
	}
	for _, p := range append([]string{youngLock, youngDrain, heldLock}, other...) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must stay: %v", filepath.Base(p), err)
		}
	}
}

// A daemon that did not answer once is asked again: a failed lookup must not blind the process (every member foreign, no claim) for the rest of its life,
// and an App that was opened by a docker info that gave the ID does not ask a second time.
func TestScopeIsAskedAgainAfterAFailedLookup(t *testing.T) {
	a := scoped(t.TempDir(), "")
	calls := 0
	a.EngineID = func() string {
		calls++
		if calls == 1 {
			return ""
		}
		return "engine-1"
	}
	if a.scope() != "" {
		t.Fatal("without an ID there is no scope")
	}
	if a.scope() == "" || calls != 2 {
		t.Fatalf("the second lookup works: scope %q after %d calls", a.scope(), calls)
	}
	b := scoped(t.TempDir(), "")
	b.engineID = "engine-1"
	b.EngineID = func() string { t.Error("the daemon was asked for its ID although opening the App told it"); return "" }
	if b.scope() == "" {
		t.Fatal("the ID from opening the App is used")
	}
}

// The scope names the state dir by what it is, not by how it was typed: a symlink, a relative path and the real path are one pool.
func TestScopeIsTheSameForOneStateDirReachedTwoWays(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, real)
	if err != nil {
		t.Skip("no relative path to the temp dir:", err)
	}
	want := scoped(real, "engine-1").scope()
	for name, path := range map[string]string{"symlink": link, "relative path": rel} {
		if got := scoped(path, "engine-1").scope(); got != want {
			t.Errorf("%s: scope %s, the real path gives %s", name, got, want)
		}
	}
}

// A lease id comes from a container label; it must not become a path out of the claims directory.
func TestClaimRecordsRefuseIdsThatAreNotLeaseIds(t *testing.T) {
	state := t.TempDir()
	a := scoped(state, "e1")
	for _, id := range []string{"../../planted", "..", "a/b", "", "aaaa000", "AAAA0001", "aaaa0001.json"} {
		if a.takeRecord(id, claimRec{}) {
			t.Errorf("takeRecord(%q) must refuse", id)
		}
	}
	if ents, _ := filepath.Glob(filepath.Join(state, "*planted*")); len(ents) != 0 {
		t.Fatalf("a record was written outside the claims directory: %v", ents)
	}
	keep := filepath.Join(state, "keep.json")
	os.WriteFile(keep, []byte("x"), 0o600)
	os.MkdirAll(a.claimsDir(), 0o700)
	a.dropRecord("../../keep") // would be state/keep.json from inside claims/<scope>/
	a.dropRecord("../keep")
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("dropRecord removed a file outside the claims directory: %v", err)
	}
	if !a.takeRecord("aaaa0001", claimRec{}) {
		t.Fatal("a real id is taken")
	}
}

// "Somebody holds it" is the answer for a record that exists; a state dir that cannot take records says why, and leaves no temp file.
func TestTakeRecordSaysWhyItFailedOtherThanHeld(t *testing.T) {
	var log strings.Builder
	state := t.TempDir()
	a := scoped(state, "e1")
	a.Log = &log
	if !a.takeRecord("aaaa0001", claimRec{}) || a.takeRecord("aaaa0001", claimRec{}) {
		t.Fatal("the first take is ours, the second is not")
	}
	if log.Len() != 0 {
		t.Fatalf("a held record is not a failure to report: %q", log.String())
	}
	// claims/<scope> is a file: nothing can be recorded, and it must not look like a claimer
	b := scoped(t.TempDir(), "e1")
	b.Log = &log
	os.WriteFile(filepath.Join(b.State, "claims"), []byte("not a dir"), 0o600)
	if b.takeRecord("aaaa0002", claimRec{}) || !strings.Contains(log.String(), "claim record of aaaa0002") {
		t.Fatalf("a state dir that cannot take a record says so: %q", log.String())
	}
	// a directory that takes no new files
	c := scoped(t.TempDir(), "e1")
	c.Log = &log
	os.MkdirAll(c.claimsDir(), 0o700)
	os.Chmod(c.claimsDir(), 0o500)
	t.Cleanup(func() { os.Chmod(c.claimsDir(), 0o700) })
	if os.Getuid() != 0 {
		if c.takeRecord("aaaa0003", claimRec{}) || !strings.Contains(log.String(), "claim record of aaaa0003") {
			t.Fatalf("a read-only claims directory takes no record, and says so: %q", log.String())
		}
	}
}

// A fill sweeps the day-old files before it does anything else, so a state dir that only ever refills does not collect them.
func TestFillSweepsOldRefillFilesFirst(t *testing.T) {
	a := scoped(t.TempDir(), "engine-1")
	old := filepath.Join(a.State, "pool.drained-aaaaaaaa")
	os.WriteFile(old, []byte("x"), 0o600)
	when := time.Now().Add(-30 * time.Hour)
	os.Chtimes(old, when, when)
	_, err := a.Fill(FillOpts{Profile: Profile{Name: "a", Svcs: []Svc{{Name: "db"}}}, RepoDir: t.TempDir(), N: 1, TTL: 12 * time.Hour})
	if err == nil {
		t.Fatal("the daemon of this test cannot be reached")
	}
	if _, err := os.Stat(old); err == nil {
		t.Fatal("a fill removes a drain marker that is a day old")
	}
}
