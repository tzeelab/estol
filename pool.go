package main

// The lease pool. A warm lease (inside this file also called a member) is an ordinary lease that `estol pool fill` made, waited for and
// paused; `up` and `run` take one of the same profile instead of starting a lease. docs/pool.md says what it is for and where it stops.
//
// Labels cannot change after `docker run`, so what only a claim knows (the claimer's pid, how long it may keep the lease) lives in a
// record file under the state dir; the labels carry the outer bound (the pool ttl), which a claim never outlives.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	poolDefaultTTL = 12 * time.Hour   // how long a member may wait
	poolYoung      = 2 * time.Minute  // a member this young may still be made (containers missing, not yet paused)
	poolFillGrace  = 10 * time.Minute // a member not entirely paused this long after it was made is broken
	claimGrace     = 2 * time.Minute  // added to the longest ready timeout: a lease being thawed is no fault
	idleCPU        = 30.0             // percent of one CPU all lease containers may use together for the VM to count as idle (a proposal, not sourced)
	idleMax        = 10 * time.Minute // a deferred refill waits this long for idle, then runs anyway
)

// claimRec is the file $STATE/claims/<id>.json. bad: it did not parse (a reader treats the lease as claimed by nobody alive).
type claimRec struct {
	PID     int   `json:"pid"`
	Expires int64 `json:"expires"`
	Claimed int64 `json:"claimed"`
	StartBy int64 `json:"start_by"`
	bad     bool
}

// scope names who owns a pool: this state dir on this docker daemon. Records live under claims/<scope>/ and members carry the scope as
// pool_by, so one state dir used with two daemons (--context A, --context B), or two state dirs on one daemon, never read, sweep or
// claim each other's records and members. "" when the daemon does not say who it is: then nothing is pooled.
func (a *App) scope() string {
	scopeMu.Lock()
	defer scopeMu.Unlock()
	if a.scopeSet {
		return a.scopeVal
	}
	engine := a.engineID // the docker info that opened this App; only a library caller or a test has to ask
	if engine == "" && a.engineAsked {
		return "" // this daemon has no ID: nothing is pooled, and nothing forks docker for it on every call
	}
	if engine == "" && a.EngineID != nil {
		engine = a.EngineID()
	} else if engine == "" {
		if out, err := a.D.Run(30*time.Second, "info", "--format", "{{.ID}}"); err == nil {
			engine = strings.TrimSpace(out)
		}
	}
	if engine == "" || a.State == "" {
		return "" // not remembered: the next call asks again, a failed lookup does not blind the process for good
	}
	sum := sha256.Sum256([]byte(canonDir(a.State) + "\x00" + engine))
	a.scopeSet, a.scopeVal = true, hex.EncodeToString(sum[:])[:8]
	return a.scopeVal
}

// canonDir is dir as an absolute path with symlinks resolved: one directory reached two ways is one directory.
func canonDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return abs
}

// checkoutID names the checkout (repo dir) a warm lease was made for. Two worktrees of one repo have two ids. A drain removes, and a fill of a new
// fixture state replaces, only the warm leases of its own checkout; a claim, the count of a fill and the eviction on a full VM go by the pool key
// alone, so two checkouts with the same key share their warm leases (a warm lease is what a cold start would make now, whoever asked).
func checkoutID(repo string) string {
	sum := sha256.Sum256([]byte(canonDir(repo)))
	return hex.EncodeToString(sum[:])[:8]
}

// poolTag names a lock or marker file after what it is about, inside this scope: a refill of one profile must not be dropped, or cancelled, by another.
func (a *App) poolTag(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{a.scope()}, parts...), "\x00")))
	return hex.EncodeToString(sum[:])[:8]
}

// refillLockPath is held by the one refill of these parameters that waits for the VM to be idle.
func (a *App) refillLockPath(o FillOpts) string {
	return filepath.Join(a.State, "pool-refill-"+a.poolTag(checkoutID(o.RepoDir), o.Profile.Name, strconv.Itoa(o.N), o.TTL.String(), o.ClaimTTL.String())+".lock")
}

// queuedPath is touched by a refill that found the lock above held and left: the holder then treats the request as made at that moment, so a
// drain between its own start and this request does not swallow it.
func (a *App) queuedPath(o FillOpts) string {
	return strings.TrimSuffix(a.refillLockPath(o), ".lock") + ".queued"
}

// drainedPath is touched by a drain of the profile in this checkout: a refill of the same that was waiting for it to start before then does not fill.
func (a *App) drainedPath(profile, repo string) string {
	return filepath.Join(a.State, "pool.drained-"+a.poolTag(checkoutID(repo), profile))
}

const poolFileAge = 24 * time.Hour // no refill waits for anything this long: older lock, queued and drain marker files are leftovers

// sweepPoolFiles removes the small files refills and drains leave in the state dir once they are a day old. A lock file goes only when
// nobody holds it; if a refill opens it between the check and the removal it locks an unlinked file, which at worst lets two refills of the
// same parameters wait for idle side by side (the pool lock still makes them count before they make anything).
func (a *App) sweepPoolFiles(now time.Time) {
	ents, err := os.ReadDir(a.State)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		refill := strings.HasPrefix(n, "pool-refill-") && (strings.HasSuffix(n, ".lock") || strings.HasSuffix(n, ".queued"))
		if !refill && !strings.HasPrefix(n, "pool.drained-") {
			continue
		}
		if fi, err := e.Info(); err != nil || now.Sub(fi.ModTime()) < poolFileAge {
			continue
		}
		path := filepath.Join(a.State, n)
		if strings.HasSuffix(n, ".lock") {
			lk, err := LockFile(path, 0, nil)
			if err != nil {
				continue // held: somebody waits on it
			}
			os.Remove(path)
			lk.Unlock()
			continue
		}
		os.Remove(path)
	}
}

var scopeMu sync.Mutex

func (a *App) claimsRoot() string { return filepath.Join(a.State, "claims") }

// claimsDir is where the records of this scope are; "" when there is no scope or no record was ever made (nothing to look at, nothing to ask docker).
func (a *App) claimsDir() string {
	if a.State == "" {
		return ""
	}
	if s := a.scope(); s != "" {
		return filepath.Join(a.claimsRoot(), s)
	}
	return ""
}

func (a *App) anyRecords() bool {
	if a.State == "" {
		return false
	}
	_, err := os.Stat(a.claimsRoot())
	return err == nil
}

// takeRecord makes the record of lease id, true when it is ours: the file is written whole under a private name and then
// hard-linked to its final name, which fails when somebody holds it. It is the only mutual exclusion between claimers and
// whoever removes a member; `docker unpause` decides the rest at the daemon.
var tmpSeq atomic.Uint64

func (a *App) takeRecord(id string, r claimRec) bool {
	if a.State == "" {
		return true // no state dir: no record can exist
	}
	if !idRe.MatchString(id) {
		return false // an id from a label is a file name only once it looks like a lease id
	}
	dir := a.claimsDir()
	if dir == "" {
		return false // no scope: nothing can be coordinated, so nothing is taken
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		a.logf("claim record of %s: %v", id, err)
		return false
	}
	if r.Claimed == 0 {
		r.Claimed = time.Now().Unix()
	}
	tmp := filepath.Join(dir, "."+id+"."+strconv.Itoa(os.Getpid())+"."+strconv.FormatUint(tmpSeq.Add(1), 10)+".tmp") // one per call: goroutines of a process must not share an inode
	b, _ := json.Marshal(r)
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		a.logf("claim record of %s: %v", id, err)
		return false
	}
	err := os.Link(tmp, filepath.Join(dir, id+".json"))
	if err != nil && !errors.Is(err, os.ErrExist) { // "somebody holds it" is the answer for EEXIST only: a full or read-only state dir is not a claimer
		a.logf("claim record of %s: %v", id, err)
	}
	return err == nil
}

func (a *App) dropRecord(id string) {
	if !a.anyRecords() || !idRe.MatchString(id) {
		return
	}
	if dir := a.claimsDir(); dir != "" {
		os.Remove(filepath.Join(dir, id+".json"))
	}
}

func recordID(name string) (string, bool) {
	id, ok := strings.CutSuffix(name, ".json")
	return id, ok && !strings.HasPrefix(name, ".") && idRe.MatchString(id)
}

// claimIDs are the ids that have a record, read without parsing them.
func (a *App) claimIDs() map[string]bool {
	out := map[string]bool{}
	if !a.anyRecords() {
		return out
	}
	dir := a.claimsDir()
	if dir == "" {
		return out
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if id, ok := recordID(e.Name()); ok {
			out[id] = true
		}
	}
	return out
}

func (a *App) readClaims() map[string]claimRec {
	out := map[string]claimRec{}
	for id := range a.claimIDs() {
		var r claimRec
		b, err := os.ReadFile(filepath.Join(a.claimsDir(), id+".json"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			r.bad = true
		} else if json.Unmarshal(b, &r) != nil {
			r = claimRec{bad: true}
		}
		out[id] = r
	}
	return out
}

// mergeClaims puts the records into the leases they belong to: a claimed lease has its claimer's owner, expiry and start_by. Only a lease
// with the pool label has a record that counts; any other lease is what v0.2.0 sees. A member of another scope is left to that scope.
func (a *App) mergeClaims(leases []Lease) {
	if a.State == "" {
		return
	}
	var recs map[string]claimRec
	me := ""
	for i := range leases {
		l := &leases[i]
		if l.PoolKey == "" {
			continue
		}
		if recs == nil {
			me, recs = a.scope(), a.readClaims()
		}
		if l.Foreign = me == "" || l.PoolBy != me; l.Foreign {
			continue
		}
		r, ok := recs[l.ID]
		if !ok {
			continue
		}
		l.Claimed = true
		if r.bad {
			l.OwnerPID = 0
			continue
		}
		l.OwnerPID = r.PID
		if r.Expires > 0 {
			l.Expires = time.Unix(r.Expires, 0)
		}
		if r.StartBy > 0 {
			l.StartBy = time.Unix(r.StartBy, 0)
		}
	}
}

// sweepRecords removes the records of leases that are gone. recs was read before the listing, so a record made since belongs to a lease the listing shows.
func (a *App) sweepRecords(recs map[string]bool, leases []Lease) {
	have := map[string]bool{}
	for _, l := range leases {
		have[l.ID] = true
	}
	for id := range recs {
		if !have[id] {
			a.dropRecord(id)
		}
	}
}

// Pooled is a warm member nobody holds.
func (l Lease) Pooled() bool { return l.PoolKey != "" && !l.Claimed }

func countPooled(leases []Lease) int {
	n := 0
	for _, l := range leases {
		if l.Pooled() && (!l.Foreign || l.allPaused()) { // a lease another state dir has claimed is running: not a warm lease
			n++
		}
	}
	return n
}

// allPaused: every service of the lease has its container, and it is paused (the state a claim needs).
func (l Lease) allPaused() bool {
	if len(l.Want) == 0 {
		return false
	}
	for _, w := range l.Want {
		if st := l.Svc[w]; st == nil || st.State != "paused" {
			return false
		}
	}
	return true
}

// poolState is the STATE column of a member.
func (l Lease) poolState() string {
	if l.Foreign {
		if !l.allPaused() {
			return "in use or being made by another state dir" // its claim record is in the state dir that made it, so a claimed lease cannot be told from a warm one being made
		}
		return "pooled by another state dir"
	}
	for _, w := range l.Want {
		switch st := l.Svc[w]; {
		case st == nil:
			return "pooled, " + w + " container is missing"
		case st.State != "paused":
			return "pooled, not paused (" + w + " is " + st.State + ")"
		}
	}
	return "pooled"
}

// poolFault is what makes a member worth removing before it expires: "" when it is fine or still being made.
func (l Lease) poolFault(now time.Time) string {
	age := now.Sub(l.Created)
	if age < poolYoung {
		return ""
	}
	for _, w := range l.Want {
		switch st := l.Svc[w]; {
		case st == nil:
			return w + " container is missing"
		case st.State == "exited" || st.State == "dead":
			return w + " is " + st.State
		}
	}
	if age > poolFillGrace && !l.allPaused() {
		return "pooled lease is not paused " + poolFillGrace.String() + " after it was made"
	}
	return ""
}

// poolEligible says why a profile cannot be pooled, nil when it can.
func poolEligible(p Profile) error {
	switch {
	case p.Compose != nil:
		return errors.New("compose profiles are not pooled")
	case len(p.AfterReady) > 0:
		return errors.New("the profile has after_ready commands: they would run once, at fill time, against files its key_paths do not cover")
	case len(p.Svcs) == 0:
		return errors.New("the profile has no services")
	}
	return nil
}

// poolKey says which claimer a member is good for: same profile name, same services, same images (by id), same golden images
// (which carry the content of key_paths), same number of reserved ports, and the weight_mib the profile declares when that is above its weight by
// limits. p must be the profile before ports are picked.
func (a *App) poolKey(p Profile, golden, imageIDs map[string]string) string {
	// A declared weight that is no more than the weight by limits changes no budget and does not split the pool. The data of the golden
	// images is not read here, so two declared figures above the limits split it even when the data makes both weigh the same: a claim
	// lost, never a wrong one.
	declared := 0
	if p.WeightMiB > leaseWeightByLimits(p) {
		declared = p.WeightMiB
	}
	doc := struct {
		V      int
		Name   string
		Svcs   []Svc
		Images map[string]string
		Golden map[string]string
		Ports  int
		Weight int `json:",omitempty"` // a member is budgeted what its profile declared when it was filled: not taken by a claimer that declares more or less
	}{1, p.Name, p.Svcs, imageIDs, golden, p.Ports, declared}
	b, _ := json.Marshal(doc) // maps are written in key order
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// replayPicked gives the services as a lease was made: the host ports estol picked for it (Lease.Picked, in the order
// Svc.resolve asked for them) are used again, not picked again. svcs must be the profile's services before ports were picked.
func replayPicked(svcs []Svc, picked []int) ([]Svc, error) {
	next := 0
	out := make([]Svc, len(svcs))
	for i, s := range svcs {
		r, err := s.resolve(func() (int, error) {
			if next >= len(picked) {
				return 0, fmt.Errorf("the lease does not say all the ports it picked")
			}
			next++
			return picked[next-1], nil
		})
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

// pickedPorts are the host ports estol picked for resolved services, in the order Svc.resolve asked for them.
func pickedPorts(svcs []Svc) []int {
	var out []int
	for _, s := range svcs {
		names := make([]string, 0, len(s.picked))
		for n, ok := range s.picked {
			if ok {
				names = append(names, n)
			}
		}
		slices.Sort(names)
		for _, n := range names {
			out = append(out, s.Ports[n])
		}
	}
	return out
}

func memberContainers(l Lease) []string {
	names := make([]string, len(l.Want))
	for i, w := range l.Want {
		names[i] = svcContainer(l.ID, w)
	}
	return names
}

// claimHook is called for a member after this process took its record and before it unpauses it. Tests only: it lets a test be the other claimer.
var claimHook func(Lease)

// thawedHook is called for a member right after this process unpaused it, before the readiness check. Tests only: the moment a claimed lease runs and
// only its record tells a reaper that it is not a broken fill.
var thawedHook func(Lease)

// tryClaim takes a warm member of this profile and key. nil, nil: there was none to take (the caller starts a lease). An error only
// for an interruption: then the member is removed and nothing falls through to a cold start.
func (a *App) tryClaim(o UpOpts, golden, imageIDs map[string]string) (*Result, error) {
	p := o.Profile
	if poolEligible(p) != nil || a.State == "" {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(a.State, "pool.lock")); err != nil {
		return nil, nil // no pool was ever made from this state dir: no extra docker call on the ordinary path
	}
	leases, _, err := a.List()
	if err == errInterrupted {
		return nil, err
	}
	if err != nil || countPooled(leases) == 0 {
		return nil, nil
	}
	key := a.poolKey(p, golden, imageIDs)
	now := time.Now()
	cands := claimCandidates(leases, key, now, o.TTL, func(l Lease) bool { return portsUsable(l, leases) })
	ready := 0
	for _, s := range p.Svcs {
		ready = max(ready, s.ReadyTimeout)
	}
	for _, l := range cands {
		now := time.Now() // per candidate: an earlier one may have taken minutes to fail its readiness check
		if l.Expires.Before(now.Add(o.TTL)) {
			continue // and by then the label may no longer cover the claim: a v0.2.0 binary reaps at the label
		}
		exp := now.Add(o.TTL)
		rec := claimRec{PID: o.OwnerPID, Expires: exp.Unix(), Claimed: now.Unix(), StartBy: now.Add(claimGrace + time.Duration(ready)*time.Second).Unix()}
		if !a.takeRecord(l.ID, rec) {
			continue
		}
		if claimHook != nil {
			claimHook(l)
		}
		// docker prints the name of every container it unpaused: that is what this process thawed, and the only thing it may remove on a failure
		thawed, err := a.D.Run(60*time.Second, append([]string{"unpause"}, memberContainers(l)...)...)
		if err != nil {
			if err == errInterrupted {
				a.Down(l.ID)
				return nil, err
			}
			if len(strings.Fields(thawed)) == 0 {
				a.dropRecord(l.ID) // nothing was thawed by us: it was taken elsewhere, or docker failed; the member stays as it was
			} else {
				a.logf("pooled lease %s was thawed only in part (%v); removing it", l.ID, err)
				a.Down(l.ID)
			}
			continue
		}
		if thawedHook != nil {
			thawedHook(l)
		}
		// the services as the member was made: the host ports estol picked for it are replayed, not picked again
		svcs, err := replayPicked(p.Svcs, l.Picked)
		if err != nil {
			a.logf("pooled lease %s: %v; removing it", l.ID, err)
			a.Down(l.ID)
			continue
		}
		p.Svcs = svcs
		res, err := a.finish(p, l.ID, l.Ports, exp)
		if err != nil {
			a.Down(l.ID)
			if err == errInterrupted {
				return nil, err
			}
			a.logf("pooled lease %s was not ready after the thaw (%v); removed", l.ID, err)
			p = o.Profile
			continue
		}
		a.logf("lease %s taken from the pool", l.ID)
		return res, nil
	}
	return nil, nil
}

// claimCandidates are the members a claimer with this key and ttl may take, oldest first: entirely paused, and good for at least ttl more (a
// label bound shorter than the claim would let a binary that cannot read the record, or another state dir, reap the claimed lease).
func claimCandidates(leases []Lease, key string, now time.Time, ttl time.Duration, usable func(Lease) bool) []Lease {
	var out []Lease
	for _, l := range leases {
		if l.Pooled() && !l.Foreign && l.PoolKey == key && l.allPaused() && !l.Expires.Before(now.Add(ttl)) && usable(l) {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(x, y Lease) int { return x.Created.Compare(y.Created) })
	return out
}

// evictable are the members that may be removed to make room, oldest first.
func evictable(leases []Lease) []Lease {
	var out []Lease
	for _, l := range leases {
		if l.Pooled() && !l.Foreign && l.allPaused() {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(x, y Lease) int { return x.Created.Compare(y.Created) })
	return out
}

// portsUsable: the ports reserved for the agent when the member was made are still free on the host and in no other lease.
func portsUsable(m Lease, leases []Lease) bool {
	for _, q := range m.Ports {
		if !portFree(q) {
			return false
		}
		for _, o := range leases {
			if o.ID != m.ID && (slices.Contains(o.Ports, q) || slices.Contains(o.hostPorts(), q)) {
				return false
			}
		}
	}
	return true
}

// evict removes warm members, oldest first, until a lease of `weight` fits or none is left. It runs under the admission lock.
func (a *App) evict(leases []Lease, weight int, why string) ([]Lease, string) {
	leases = a.evictWhere(leases, func(Lease) bool { return true }, func(ls []Lease) string { return a.refusal(ls, weight) })
	return leases, a.refusal(leases, weight)
}

// evictWhere removes the members for which pred holds, oldest first, until room says there is room. It removes none when all of them together
// would not make room, and it counts a member that could not be removed as still there.
func (a *App) evictWhere(leases []Lease, pred func(Lease) bool, room func([]Lease) string) []Lease {
	if room(leases) == "" {
		return leases
	}
	cands := slices.DeleteFunc(evictable(leases), func(l Lease) bool { return !pred(l) })
	rest := slices.DeleteFunc(slices.Clone(leases), func(l Lease) bool { return slices.ContainsFunc(cands, func(c Lease) bool { return c.ID == l.ID }) })
	if room(rest) != "" {
		return leases
	}
	for _, m := range cands {
		if room(leases) == "" {
			break
		}
		if !a.takeRecord(m.ID, claimRec{Expires: time.Now().Add(10 * time.Minute).Unix()}) {
			continue
		}
		a.logf("making room: removing the pooled lease %s", m.ID)
		if err := a.Down(m.ID); err != nil && err != errNoLease {
			a.logf("could not remove the pooled lease %s (%v); it still counts", m.ID, err)
			continue
		}
		leases = slices.DeleteFunc(slices.Clone(leases), func(l Lease) bool { return l.ID == m.ID })
	}
	return leases
}

// FillOpts is what `pool fill` asks for: N warm members of the profile, each good for TTL.
type FillOpts struct {
	Profile  Profile
	RepoDir  string
	N        int
	TTL      time.Duration // how long a member may wait
	ClaimTTL time.Duration // a member counts only while it can still serve a claim this long (a claim never outlives the member's label); 0: until it expires
	Idle     bool          // wait until the VM is idle before making any
}

// waitedHook is called by a refill that waited for idle, before it takes the pool lock. Tests only: it lets a test drain the pool at that moment.
var waitedHook func()

// oldKeyAge is how long a member of another state of the same profile must have been waiting before a fill may evict it to make room: two worktrees of one
// repo on one daemon have two keys, and their refills must not evict each other's fresh pools. Tests only change it.
var oldKeyAge = time.Hour

// fillHook is called right before a fill makes a member, after the key was computed. Tests only: it lets a test change the repo at that moment.
var fillHook func()

var errNoGolden = errors.New("no golden image for this profile and repo state yet (the next up builds it)")

// fillKey is the key a member made now would carry. It reads the images and the key_paths files, so it is computed after the pool lock is held.
func (a *App) fillKey(o FillOpts) (string, error) {
	ids, err := a.imageIDs(o.Profile)
	if err != nil {
		return "", err
	}
	tags, _, err := a.goldenTags(o.Profile, o.RepoDir)
	if err != nil {
		return "", err
	}
	if len(tags) > 0 && !a.goldenExist(tags) {
		return "", errNoGolden
	}
	return a.poolKey(o.Profile, tags, ids), nil
}

// warmMembers are the ids of the members a claim of claimTTL could take now (usable: the ports it reserved are still free; nil: not asked).
func warmMembers(leases []Lease, key string, now time.Time, claimTTL time.Duration, usable func(Lease) bool) []string {
	out := []string{}
	for _, l := range leases {
		if l.Pooled() && !l.Foreign && l.PoolKey == key && l.allPaused() && !l.Expires.Before(now.Add(claimTTL)) && (usable == nil || usable(l)) {
			out = append(out, l.ID)
		}
	}
	return out
}

// Fill tops the pool of this profile up to N warm members and returns the ids of the members it has. nil, nil: it did nothing and said why in the log.
func (a *App) Fill(o FillOpts) ([]string, error) {
	p := o.Profile
	if err := poolEligible(p); err != nil {
		return nil, err
	}
	if o.ClaimTTL > 0 && o.TTL < o.ClaimTTL+time.Hour {
		return nil, fmt.Errorf("warm leases must outlive the claims they serve: -ttl %s is not an hour above -claim-ttl %s", o.TTL, o.ClaimTTL)
	}
	if a.scope() == "" {
		return nil, errors.New("the docker daemon does not say who it is (docker info has no ID): nothing can be pooled")
	}
	started := time.Now()
	a.sweepPoolFiles(started)
	var wait *Lock
	if o.Idle {
		// One refill waits for idle at a time. It counts the pool when it runs, so a second one adds nothing, and without this every
		// release would leave a process that polls docker for up to idleMax.
		var err error
		if wait, err = LockFile(a.refillLockPath(o), 0, a.Stop); err != nil {
			if !strings.Contains(err.Error(), "timed out after") { // anything but "somebody holds it" is a failure to report, not a refill to drop
				return nil, err
			}
			a.logf("another refill of this pool is already waiting for the VM to be idle; it counts the pool when it runs")
			os.WriteFile(a.queuedPath(o), []byte(started.Format(time.RFC3339Nano)), 0o600) // so that a drain that cancels it does not swallow this request
			return nil, nil
		}
		defer wait.Unlock()
		if key, err := a.fillKey(o); err == nil {
			if leases, _, err := a.List(); err == nil {
				if m := warmMembers(leases, key, time.Now(), o.ClaimTTL, func(l Lease) bool { return portsUsable(l, leases) }); len(m) >= o.N {
					return m, nil
				}
			}
		}
		a.waitIdle(idleMax)
		if waitedHook != nil {
			waitedHook()
		}
	}
	if a.stopped() {
		return nil, errInterrupted
	}
	lk, err := LockFile(a.State+"/pool.lock", 30*time.Minute, a.Stop)
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	wait.Unlock() // the next release may queue its own refill now
	if o.Idle {
		since := started // the request this refill serves: its own, or a later one that found it waiting
		if fi, err := os.Stat(a.queuedPath(o)); err == nil {
			if fi.ModTime().After(since) {
				since = fi.ModTime()
			}
			os.Remove(a.queuedPath(o))
		}
		if fi, err := os.Stat(a.drainedPath(p.Name, o.RepoDir)); err == nil {
			switch mt := fi.ModTime(); {
			case mt.After(time.Now().Add(time.Minute)):
				a.logf("ignoring a drain marker dated %s (the clock was set back); removing it", mt.Format(time.RFC3339))
				os.Remove(a.drainedPath(p.Name, o.RepoDir))
			case mt.After(since):
				a.logf("the pool was drained while this refill waited; not filling")
				return nil, nil
			}
		}
	}
	key, err := a.fillKey(o)
	if err == errNoGolden {
		a.logf("%v; not filling", err)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	tags, _, _ := a.goldenTags(p, o.RepoDir) // fillKey has just found them
	data := a.goldenDataMiB(p, tags)
	checkout := checkoutID(o.RepoDir)
	// the weight is read for every member: a lease that ends while the pool is filled may have taught the budget a larger figure, and Up reads it again
	room := func(ls []Lease) string { return a.poolRoom(p, data, ls) }
	made := 0 // one call makes at most N members: members that do not outlive a claim are removed and made again only by the next call
	for {
		leases, _, err := a.List()
		if err != nil {
			return nil, err
		}
		now, removed := time.Now(), false
		for _, l := range leases {
			if !l.Pooled() || l.Foreign || l.PoolKey != key {
				continue
			}
			why := ""
			switch {
			case !l.allPaused():
				why = l.poolState() + " (a fill that did not finish)"
			case l.Expires.Before(now.Add(o.ClaimTTL)):
				why = "it would not outlive a claim any more"
			case !portsUsable(l, leases):
				why = "a port reserved for its agent is taken, so no claim would take it"
			}
			if why != "" && a.takeRecord(l.ID, claimRec{Expires: now.Add(10 * time.Minute).Unix()}) {
				a.logf("removing the pooled lease %s: %s", l.ID, why)
				a.Down(l.ID)
				removed = true
			}
		}
		if removed {
			continue // count again: what was removed no longer holds a slot
		}
		members := warmMembers(leases, key, now, o.ClaimTTL, func(l Lease) bool { return portsUsable(l, leases) })
		if len(members) >= o.N {
			return members, nil
		}
		if made >= o.N {
			a.logf("made %d warm lease(s) in this call and %d are warm now (wanted %d): a warm lease is not counted when it could not serve a claim of %s any more (-ttl %s), and a claim may have taken one meanwhile; the next refill tries again", made, len(members), o.N, o.ClaimTTL, o.TTL)
			return members, nil
		}
		if room(leases) != "" { // warm leases of an older state of this profile in this checkout (waiting for an hour or more, so not a branch switch back and forth) make room before a lease is refused; other profiles' and other checkouts' pools stay
			leases = a.evictWhere(leases, func(l Lease) bool {
				return l.Profile == p.Name && l.PoolKey != key && l.PoolDir == checkout && now.Sub(l.Created) >= oldKeyAge
			}, room)
		}
		if why := room(leases); why != "" {
			a.logf("pool of %d not reached: one more warm lease would leave no room for a lease of this profile (%s)", o.N, why)
			return members, nil
		}
		if fillHook != nil {
			fillHook()
		}
		made++
		res, err := a.Up(UpOpts{Profile: p, RepoDir: o.RepoDir, TTL: o.TTL, Pool: true, WantKey: key})
		if errors.Is(err, errKeyDrift) {
			a.logf("%v; the next refill starts from the new state", err)
			return members, nil
		}
		if err != nil {
			return members, err
		}
		names := make([]string, len(p.Svcs))
		for i, s := range p.Svcs {
			names[i] = svcContainer(res.ID, s.Name)
		}
		if _, err := a.D.Run(60*time.Second, append([]string{"pause"}, names...)...); err != nil {
			a.Down(res.ID)
			return members, wrapErr(err, "pausing the new warm lease")
		}
		if a.stopped() {
			a.Down(res.ID)
			return members, errInterrupted
		}
	}
}

// poolRoom says why one more member of the profile would leave no room for a lease of it, "" when there is room. It is asked for every member
// with the weight as it is then: a lease that ends meanwhile may have taught the budget a larger figure.
func (a *App) poolRoom(p Profile, data map[string]int, ls []Lease) string {
	weight := a.budgetFor(p, data)
	return a.refusal(append(slices.Clone(ls), Lease{Weight: weight}), weight)
}

// Drain removes the warm leases nobody holds of the profile that were made for this checkout, whatever their key, and tells the refills of this
// checkout that are waiting not to fill it again. Warm leases of another checkout of the same repo (a worktree) are left alone.
func (a *App) Drain(p Profile, repo string) ([]string, error) {
	if a.scope() == "" {
		return nil, errors.New("the docker daemon does not say who it is (docker info has no ID): nothing can be pooled")
	}
	lk, err := LockFile(a.State+"/pool.lock", 30*time.Minute, a.Stop)
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	os.WriteFile(a.drainedPath(p.Name, repo), []byte(time.Now().Format(time.RFC3339Nano)), 0o600)
	checkout := checkoutID(repo)
	leases, _, err := a.List()
	if err != nil {
		return nil, err
	}
	var gone []string
	var errs []error
	for _, l := range leases {
		if l.Pooled() && !l.Foreign && l.Profile == p.Name && l.PoolDir == checkout && a.takeRecord(l.ID, claimRec{Expires: time.Now().Add(10 * time.Minute).Unix()}) {
			if err := a.Down(l.ID); err != nil && err != errNoLease {
				errs = append(errs, err)
				continue
			}
			gone = append(gone, l.ID)
		}
	}
	return gone, errors.Join(errs...)
}

// leaseCPU is the CPU the running lease containers use together, in percent of one CPU.
func (a *App) leaseCPU() (float64, error) {
	out, err := a.D.Run(30*time.Second, "ps", "--filter", "name=agentbed-", "--filter", "status=running", "--format", "{{.Names}}")
	if err != nil || out == "" {
		return 0, err
	}
	out, err = a.D.Run(60*time.Second, append([]string{"stats", "--no-stream", "--format", "{{.CPUPerc}}"}, strings.Fields(out)...)...)
	if err != nil {
		return 0, err
	}
	return sumCPU(out), nil
}

// sumCPU adds up the lines of `docker stats --format {{.CPUPerc}}` ("12.50%"; "--" or a bad value counts as 0).
func sumCPU(out string) float64 {
	sum := 0.0
	for _, f := range strings.Fields(out) {
		v, _ := strconv.ParseFloat(strings.TrimSuffix(f, "%"), 64)
		sum += v
	}
	return sum
}

// waitIdle returns when two samples in a row show the lease containers idle, after max at the latest.
func (a *App) waitIdle(max time.Duration) {
	deadline := time.Now().Add(max)
	quiet := 0
	for time.Now().Before(deadline) && !a.stopped() {
		if cpu, err := a.leaseCPU(); err == nil && cpu < idleCPU {
			if quiet++; quiet >= 2 {
				return
			}
		} else {
			quiet = 0
		}
		select {
		case <-a.Stop:
			return
		case <-time.After(time.Second):
		}
	}
	if !a.stopped() {
		a.logf("the VM did not become idle in %s; filling anyway", max)
	}
}

// startDetached starts cmd in its own session and does not wait for it. A variable so that a test can look at the command.
var startDetached = func(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// maxTTL is the longest --ttl estol accepts (checkTTL).
const maxTTL = 30 * 24 * time.Hour

// memberTTL is how long a member made for runs of this length may wait: the claim it serves plus the time it can sit in the pool.
func memberTTL(claim time.Duration) time.Duration {
	return min(max(poolDefaultTTL, claim+poolDefaultTTL-2*time.Hour), maxTTL)
}

// refillArgs is the command line of the detached `pool fill` a `run --pool N` starts after the lease is released: members that outlive
// the claims of this run (the run's --ttl), on the daemon this run used.
func refillArgs(d Docker, profile string, n int, claim time.Duration) []string {
	args := []string{"pool", "fill", "-n", strconv.Itoa(n), "-idle", "-ttl", memberTTL(claim).String(), "-claim-ttl", claim.String()}
	switch {
	case d.Host != "":
		args = append(args, "--host", d.Host)
	case d.Context != "":
		args = append(args, "--context", d.Context)
	}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	return args
}

// startRefill tops the pool up after a release, in a process of its own: no daemon, one short-lived process per release. The child runs in
// the repo directory, so everything it is told by path is told as an absolute path.
func (a *App) startRefill(profileFlag, repo string, n int, claim time.Duration) error {
	if claim > maxTTL-time.Hour { // a member outlives the claim by an hour and no lease lives past maxTTL: no member could ever serve a run this long
		a.logf("--ttl %s is too long for a pooled lease (at most %s): no refill", claim, maxTTL-time.Hour)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	profile := ""
	if profileFlag != "" {
		if profile, err = filepath.Abs(profileFlag); err != nil {
			return err
		}
	}
	state, err := filepath.Abs(a.State)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(state, "pool-fill.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, refillArgs(a.D, profile, n, claim)...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "ESTOL_STATE="+state)
	cmd.Stdout, cmd.Stderr = log, log
	return startDetached(cmd)
}

func cmdPool(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "fill":
			return cmdPoolFill(args[1:])
		case "drain":
			return cmdPoolDrain(args[1:])
		}
	}
	fmt.Fprintln(os.Stderr, "usage: estol pool fill [-n N] [-ttl 12h] [-idle] [flags]   keep N warm, paused leases of the profile\n       estol pool drain [flags]                    remove the warm leases nobody holds")
	return 2
}

func cmdPoolFill(args []string) int {
	fs := flag.NewFlagSet("pool fill", flag.ContinueOnError)
	c := addCommon(fs)
	n := fs.Int("n", 1, "warm leases to keep")
	ttl := fs.Duration("ttl", poolDefaultTTL, "how long a warm lease may wait for a claim")
	claim := fs.Duration("claim-ttl", 2*time.Hour, "the longest claim (a run's --ttl) the warm leases must still be able to serve to count")
	idle := fs.Bool("idle", false, "wait until the VM is idle before making any")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *n < 1 {
		fmt.Fprintln(os.Stderr, "estol: pool fill: -n must be at least 1")
		return 2
	}
	for _, f := range []struct {
		name string
		d    time.Duration
	}{{"-ttl", *ttl}, {"-claim-ttl", *claim}} {
		if f.d <= 0 || f.d > maxTTL {
			fmt.Fprintf(os.Stderr, "estol: pool fill: %s %s: must be more than 0 and at most 720h (30 days)\n", f.name, f.d)
			return 2
		}
	}
	if *ttl < *claim+time.Hour {
		fmt.Fprintf(os.Stderr, "estol: pool fill: -ttl %s must be at least an hour above -claim-ttl %s: warm leases must outlive the claims they serve\n", *ttl, *claim)
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	if err := poolEligible(p); err != nil {
		fmt.Fprintln(os.Stderr, "estol: pool fill:", err)
		return 2
	}
	in := watchSignals(true)
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	app.SetStop(in.stop)
	members, err := app.Fill(FillOpts{Profile: p, RepoDir: repo, N: *n, TTL: *ttl, ClaimTTL: *claim, Idle: *idle})
	if err != nil {
		if err == errInterrupted {
			return in.code()
		}
		return fail(err)
	}
	if members != nil { // nil: nothing was done, the log says why
		fmt.Printf("pool: %d warm lease(s) of %s: %s\n", len(members), p.Name, strings.Join(members, " "))
	}
	return 0
}

func cmdPoolDrain(args []string) int {
	fs := flag.NewFlagSet("pool drain", flag.ContinueOnError)
	c := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	gone, err := app.Drain(p, repo)
	if len(gone) > 0 || err == nil {
		fmt.Printf("removed %d warm lease(s) of %s\n", len(gone), p.Name)
	}
	if err != nil {
		return fail(err)
	}
	return 0
}
