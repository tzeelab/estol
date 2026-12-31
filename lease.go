package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Labels. They keep the tool's first name, agentbed: a label cannot be changed on a running container or in an image, and
// an older binary must still see what it made. A container of a lease carries the agentbed.v2.* ones, all of them: any survivor says what the lease should
// have. They are not the labels older versions used (agentbed.role pg|redis, agentbed.lease ...), so an older binary
// does not see these containers and cannot take them for broken leases. Golden build containers keep agentbed.role=build
// and agentbed.expires, which both versions read. A lease of an older version is still listed (and reaped) here.
const (
	lRole    = "agentbed.role"     // build; pg | redis on leases of older versions
	lDataMiB = "agentbed.data_mib" // label of a golden image: the MiB of data in its data directory, read by the build (for a SQL service before the engine stops, for a generic one after it stopped; written by the build, read to budget a lease); images of v0.3.0 have none
	lLease   = "agentbed.lease"
	lExpires = "agentbed.expires" // unix seconds
	lOwner   = "agentbed.owner"
	lPorts   = "agentbed.ports"
	lProfile = "agentbed.profile"
	lCreated = "agentbed.created"
	lRedis   = "agentbed.redis" // older versions: 1 when the lease has a redis container

	vLease    = "agentbed.v2.lease"
	vService  = "agentbed.v2.service"
	vServices = "agentbed.v2.services" // every service name of the lease, comma separated
	vExpires  = "agentbed.v2.expires"  // unix seconds
	vOwner    = "agentbed.v2.owner"    // pid of the `estol run` process, 0 = none
	vPorts    = "agentbed.v2.ports"    // reserved host ports for the agent's servers
	vProfile  = "agentbed.v2.profile"
	vCreated  = "agentbed.v2.created"
	vWeight   = "agentbed.v2.weight"   // MiB the lease is budgeted (leaseWeightMiB); leases of older binaries have none
	vStartBy  = "agentbed.v2.start_by" // unix seconds: until then a container that does not run yet is no fault (compose leases)
	vPool     = "agentbed.v2.pool"     // pool.go: the key of the profile a warm, paused member of the pool was made for
	vPicked   = "agentbed.v2.picked"   // the host ports estol picked for the lease, in the order Svc.resolve asked for them (pool.go replays them on a claim, Reset on a reset)
	vPoolBy   = "agentbed.v2.pool_by"  // pool.go: which state dir made the member: only that one claims, evicts or removes it (its records live there)
	vPoolDir  = "agentbed.v2.pool_dir" // pool.go: which checkout (repo dir) the member was made for: a drain, and the replacement of members of an older fixture state, stay in it
)

type App struct {
	D         Docker
	State     string
	MaxLeases int  // counts leases, whatever their size; when the limit comes from the VM's memory, admits also adds up their budgets
	MaxFixed  bool // ESTOL_MAX (or AGENTBED_MAX) was set: only the number of leases counts, not their memory budget
	VMMiB     int  // memory of the docker VM, 0 when unknown
	Log       io.Writer
	Stop      <-chan struct{} // closed when the user interrupts; waits give up and the lease is removed
	MaxNote   string          // appended to the capacity error: where the limit came from

	EngineID    func() string // pool.go: who the daemon is; nil asks `docker info`. A seam for tests, which must not reach a daemon
	engineAsked bool          // the docker info that opened the App had an ID field: an empty one means the daemon has none, and nobody asks again
	engineID    string        // the daemon's ID, from the docker info that opened the App ("": scope asks the daemon itself)
	scopeSet    bool          // scopeVal is known (guarded by scopeMu: App is copied by value in places, so it holds no lock of its own)
	scopeVal    string
}

var (
	errInterrupted = fmt.Errorf("interrupted")
	errNoLease     = fmt.Errorf("no such lease")
	errKeyDrift    = errors.New("the repository or an image changed while the pool was being filled")
)

// SetStop makes ch the interrupt signal: waits give up and running docker calls are killed. Cleanup (Down) ignores it.
func (a *App) SetStop(ch <-chan struct{}) {
	a.Stop = ch
	a.D.Stop = ch
}

func (a *App) stopped() bool {
	select {
	case <-a.Stop:
		return true
	default:
		return false
	}
}

func (a *App) logf(f string, v ...any) {
	if a.Log != nil {
		fmt.Fprintf(a.Log, "estol: "+f+"\n", v...)
	}
}

// SvcState is one container of a lease as docker shows it.
type SvcState struct {
	State string
	Ports map[int]int // container port to host port
}

// Lease is what `ls` and the reaper see, rebuilt from docker labels.
type Lease struct {
	ID       string
	Profile  string
	Created  time.Time
	Expires  time.Time
	OwnerPID int
	Ports    []int
	Weight   int       // MiB budgeted, 0 when the lease does not say (made by an older binary)
	StartBy  time.Time // zero, or until when its services may still wait for each other to start
	Want     []string  // the services the lease was made with
	Svc      map[string]*SvcState
	Legacy   bool   // made by a version before services: containers pg and redis
	PoolKey  string // pool.go: set on a warm member made by `pool fill`
	PoolBy   string // pool.go: id of the state dir that made it
	PoolDir  string // pool.go: id of the checkout it was made for
	Foreign  bool   // pool.go: made by another state dir: this one neither claims nor removes it, whatever state it is in (set by List)
	Picked   []int  // the host ports estol picked for its services (a port the profile leaves to estol: 0)
	Claimed  bool   // pool.go: a claim record exists; it decides OwnerPID, Expires and StartBy
}

var portMapRe = regexp.MustCompile(`127\.0\.0\.1:(\d+)(?:-(\d+))?->(\d+)(?:-(\d+))?/tcp`)

const psFields = 25 // the fields of psFmt, parsePS reads exactly that many

const psFmt = `{{.Names}}|{{.Label "agentbed.role"}}|{{.Label "agentbed.lease"}}|{{.Label "agentbed.expires"}}|{{.Label "agentbed.owner"}}|{{.Label "agentbed.ports"}}|{{.Label "agentbed.profile"}}|{{.Label "agentbed.created"}}|{{.Label "agentbed.redis"}}|{{.State}}|{{.Ports}}|` +
	`{{.Label "agentbed.v2.lease"}}|{{.Label "agentbed.v2.service"}}|{{.Label "agentbed.v2.services"}}|{{.Label "agentbed.v2.expires"}}|{{.Label "agentbed.v2.owner"}}|{{.Label "agentbed.v2.ports"}}|{{.Label "agentbed.v2.profile"}}|{{.Label "agentbed.v2.created"}}|{{.Label "agentbed.v2.weight"}}|{{.Label "agentbed.v2.start_by"}}|` +
	`{{.Label "agentbed.v2.pool"}}|{{.Label "agentbed.v2.picked"}}|{{.Label "agentbed.v2.pool_by"}}|{{.Label "agentbed.v2.pool_dir"}}`

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func unixTime(s string) time.Time {
	if n := atoi(s); n > 0 {
		return time.Unix(int64(n), 0)
	}
	return time.Time{}
}

func splitInts(s string) []int {
	var out []int
	for p := range strings.SplitSeq(s, ",") {
		if n := atoi(p); n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// List returns every lease (including half-made ones) and the golden build containers.
func (a *App) List() (leases []Lease, builds []Lease, err error) {
	out, err := a.D.Run(60*time.Second, "ps", "-a", "--filter", "name=agentbed-", "--format", psFmt)
	if err != nil {
		return nil, nil, err
	}
	leases, builds = parsePS(out)
	a.mergeClaims(leases)
	return leases, builds, nil
}

// parsePS reads `docker ps --format psFmt` lines. Pure, so it is unit tested.
func parsePS(out string) (leases []Lease, builds []Lease) {
	m := map[string]*Lease{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) != psFields || !strings.HasPrefix(f[0], "agentbed-") {
			continue
		}
		name, role := f[0], f[1]
		// a lease container made from a golden image inherits the image's labels (agentbed.role=build of the container it
		// was committed from) unless it overrides them: the v2 lease label decides first
		if role == "build" && f[11] == "" {
			// the host ports it publishes count as taken: the build of a service with a port 0 publishes the one estol picked
			builds = append(builds, Lease{ID: name, Expires: unixTime(f[3]), Svc: map[string]*SvcState{"build": {State: f[9], Ports: portMap(f[10])}}})
			continue
		}
		var id, svc, prof, owner, created, expires, ports, services string
		legacy := false
		switch {
		case f[11] != "":
			id, svc, services, expires, owner, ports, prof, created = f[11], f[12], f[13], f[14], f[15], f[16], f[17], f[18]
		case (role == "pg" || role == "redis") && f[2] != "":
			id, svc, expires, owner, ports, prof, created, legacy = f[2], role, f[3], f[4], f[5], f[6], f[7], true
			if role == "pg" { // only this container carries the flag
				services = "pg"
				if f[8] == "1" {
					services = "pg,redis"
				}
			}
		default:
			continue
		}
		l := m[id]
		if l == nil {
			l = &Lease{ID: id, Svc: map[string]*SvcState{}, Legacy: legacy}
			m[id] = l
		}
		if l.Profile == "" {
			l.Profile = prof
		}
		if l.Created.IsZero() {
			l.Created = unixTime(created)
		}
		if l.Expires.IsZero() {
			l.Expires = unixTime(expires)
		}
		if l.OwnerPID == 0 {
			l.OwnerPID = atoi(owner)
		}
		if len(l.Ports) == 0 {
			l.Ports = splitInts(ports)
		}
		if l.Weight == 0 {
			l.Weight = atoi(f[19])
		}
		if l.StartBy.IsZero() {
			l.StartBy = unixTime(f[20])
		}
		if l.PoolKey == "" {
			l.PoolKey = f[21]
		}
		if len(l.Picked) == 0 {
			l.Picked = splitInts(f[22])
		}
		if l.PoolBy == "" {
			l.PoolBy = f[23]
		}
		if l.PoolDir == "" {
			l.PoolDir = f[24]
		}
		if len(l.Want) == 0 && services != "" {
			l.Want = strings.Split(services, ",")
		}
		l.Svc[svc] = &SvcState{State: f[9], Ports: portMap(f[10])}
	}
	for _, l := range m {
		if l.Legacy && len(l.Want) == 0 { // only the redis container is left: the lease is broken
			l.Want = []string{"pg"}
		}
		leases = append(leases, *l)
	}
	slices.SortFunc(leases, func(a, b Lease) int { return strings.Compare(a.ID, b.ID) })
	return leases, builds
}

// portMap reads the {{.Ports}} text of docker ps ("127.0.0.1:41001->5432/tcp, ...") as container port -> host port. Docker
// writes consecutive ports that map to ranges ("127.0.0.1:41001-41002->41001-41002/tcp"), which are expanded here.
func portMap(text string) map[int]int {
	m := map[int]int{}
	for _, mm := range portMapRe.FindAllStringSubmatch(text, -1) {
		host, cont := atoi(mm[1]), atoi(mm[3])
		for k := 0; k <= max(atoi(mm[2])-host, atoi(mm[4])-cont, 0); k++ {
			m[cont+k] = host + k
		}
	}
	return m
}

// problem is the first service of the lease that is missing or not running, "" when all run.
func (l Lease) problem() string {
	for _, w := range l.Want {
		st := l.Svc[w]
		switch {
		case st == nil:
			return w + " container is missing"
		case st.State != "running":
			return w + " is " + st.State
		}
	}
	return ""
}

// Port is the host port of the service's first container port (the lowest), 0 when unknown.
func (l Lease) Port(name string) int {
	st := l.Svc[name]
	if st == nil {
		return 0
	}
	best, port := 1<<30, 0
	for cp, hp := range st.Ports {
		if cp < best {
			best, port = cp, hp
		}
	}
	return port
}

// hostPorts are all host ports the lease's containers publish.
func (l Lease) hostPorts() []int {
	var out []int
	for _, st := range l.Svc {
		for _, hp := range st.Ports {
			out = append(out, hp)
		}
	}
	slices.Sort(out)
	return out
}

// servicePorts is the "pg:41001 redis:41002" text of `ls`.
func (l Lease) servicePorts() string {
	names := slices.Sorted(maps.Keys(l.Svc))
	var parts []string
	for _, n := range names {
		var hp []string
		cps := make([]int, 0, len(l.Svc[n].Ports))
		for cp := range l.Svc[n].Ports {
			cps = append(cps, cp)
		}
		slices.Sort(cps)
		for _, cp := range cps {
			hp = append(hp, strconv.Itoa(l.Svc[n].Ports[cp]))
		}
		if len(hp) == 0 { // a job, a service that publishes nothing, or a container that does not run
			parts = append(parts, n)
			continue
		}
		parts = append(parts, n+":"+strings.Join(hp, "/"))
	}
	return strings.Join(parts, " ")
}

// state is "running" when every service runs, else the first problem.
func (l Lease) state() string {
	if l.Pooled() {
		return l.poolState()
	}
	if p := l.problem(); p != "" {
		return p
	}
	return "running"
}

// labels are the labels of the container of service svc: everything parsePS reads back. Up and Reset both use them, so a
// reset container says the same about its lease as the one it replaces.
func (l Lease) labels(svc string) []string {
	out := []string{vLease + "=" + l.ID, vService + "=" + svc, vServices + "=" + strings.Join(l.Want, ","), vProfile + "=" + l.Profile,
		vCreated + "=" + strconv.FormatInt(l.Created.Unix(), 10), vExpires + "=" + strconv.FormatInt(l.Expires.Unix(), 10),
		vOwner + "=" + strconv.Itoa(l.OwnerPID), vPorts + "=" + joinInts(l.Ports)}
	if l.Weight > 0 { // a lease of an older binary has none
		out = append(out, vWeight+"="+strconv.Itoa(l.Weight))
	}
	if !l.StartBy.IsZero() {
		out = append(out, vStartBy+"="+strconv.FormatInt(l.StartBy.Unix(), 10))
	}
	if l.PoolKey != "" && !l.Claimed { // a claimed lease is an ordinary lease: Reset must not make it a member again
		out = append(out, vPool+"="+l.PoolKey, vPoolBy+"="+l.PoolBy, vPoolDir+"="+l.PoolDir)
	}
	if len(l.Picked) > 0 { // of every lease: a claim and a reset start the services with the same ports again
		out = append(out, vPicked+"="+joinInts(l.Picked))
	}
	return out
}

// weightText is the budget of the lease in MiB, "-" when it does not say.
func (l Lease) weightText() string {
	if l.Weight == 0 {
		return "-"
	}
	return strconv.Itoa(l.Weight)
}

// shouldReap decides whether a lease is dead. Pure, so it is unit tested.
func shouldReap(l Lease, now time.Time, alive func(int) bool) (bool, string) {
	if l.Pooled() { // a warm member is paused on purpose and has no owner: only its expiry and a broken member count
		if l.Foreign && !l.allPaused() {
			// Claimed, in a scope whose record nobody here can read: its owner and its expiry are in that record. Treat it as an ordinary lease with a
			// live owner, which v0.2.0 keeps for a day past its expiry; a broken fill of another scope is its own scope's business.
			return !l.Expires.IsZero() && now.After(l.Expires.Add(24*time.Hour)), "expired"
		}
		if !l.Expires.IsZero() && now.After(l.Expires) {
			return true, "expired"
		}
		if l.Foreign { // paused and unclaimed, or at least not claimed by anybody this scope can see: nothing but its expiry decides here
			return false, ""
		}
		if p := l.poolFault(now); p != "" {
			return true, p
		}
		return false, ""
	}
	// The TTL is the backstop for leases nobody owns (`up`) or whose owner died. A live owner keeps its lease past the
	// TTL (a long suite), up to a day, in case the pid was reused by another process.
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

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// Reap removes dead leases and expired build containers. It returns the ids removed. It returns the ids removed.
func (a *App) Reap(now time.Time) ([]string, error) {
	recs := a.claimIDs() // before docker: a record made after this read belongs to a lease the listing below still shows
	leases, builds, err := a.List()
	if err != nil {
		return nil, err
	}
	var gone []string
	for _, l := range leases {
		if ok, why := shouldReap(l, now, pidAlive); ok {
			if l.Pooled() && !a.takeRecord(l.ID, claimRec{Expires: now.Add(10 * time.Minute).Unix()}) { // claimed since the listing: not ours to remove
				continue
			}
			a.logf("reaping lease %s (%s)", l.ID, why)
			if err := a.Down(l.ID); err != nil && err != errNoLease {
				a.logf("could not remove %s: %v", l.ID, err)
				continue
			}
			gone = append(gone, l.ID)
		}
	}
	for _, b := range builds {
		if now.After(b.Expires) {
			a.cleanup().Run(60*time.Second, "rm", "-f", "-v", b.ID)
			gone = append(gone, b.ID)
		}
	}
	a.sweepRecords(recs, leases)
	return gone, nil
}

// ReapBuildVolumes removes the named volumes of generic snapshot builds that crashed: a finished or interrupted build
// removes its own, and one still within its 45 minutes is left alone. gc runs it, and Up does not: it is one more docker
// call under the admission lock, for a leftover that only a crash makes.
func (a *App) ReapBuildVolumes(now time.Time) []string {
	var gone []string
	out, err := a.cleanup().Run(30*time.Second, "volume", "ls", "--filter", "label="+lRole+"=build", "--format", `{{.Name}} {{.Label "`+lExpires+`"}}`)
	if err != nil {
		return nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && now.After(unixTime(f[1])) {
			if _, err := a.cleanup().Run(60*time.Second, "volume", "rm", "-f", f[0]); err == nil {
				gone = append(gone, f[0])
			}
		}
	}
	return gone
}

// cleanup is docker without the interrupt signal: removing what we made must still work after Ctrl-C.
func (a *App) cleanup() Docker {
	d := a.D
	d.Stop = nil
	return d
}

var idRe = regexp.MustCompile(`^[0-9a-f]{8}$`)

func svcContainer(id, svc string) string { return "agentbed-" + id + "-" + svc }

// Down removes every container of a lease, with their volumes. errNoLease when there was nothing to remove.
func (a *App) Down(id string) error {
	if !idRe.MatchString(id) {
		return fmt.Errorf("lease id %q is not 8 hex characters", id)
	}
	pooled := false
	err := a.down(id, func(p bool) {
		// A warm member nobody holds is taken first, so that a claim racing this removal fails instead of being handed a lease about to go.
		// Only a lease with the pool label has a record: any other lease is removed exactly as in v0.2.0.
		if pooled = p; p {
			a.takeRecord(id, claimRec{Expires: time.Now().Add(10 * time.Minute).Unix()})
		}
	})
	if err == nil && pooled || err == errNoLease { // a failed rm keeps the record: the lease is still there and still taken
		a.dropRecord(id)
	}
	return err
}

// down removes the containers of a lease. beforeRm is told whether the lease carries the pool label, once, before anything is removed.
func (a *App) down(id string, beforeRm func(pooled bool)) error {
	d := a.cleanup()
	out, err := d.Run(60*time.Second, "ps", "-a", "--filter", "name=agentbed-"+id+"-", "--format", `{{.Names}}|{{.Label "com.docker.compose.project"}}|{{.Label "agentbed.v2.pool"}}`)
	if err != nil {
		return err
	}
	var names []string
	compose, pooled := false, false
	for f := range strings.FieldsSeq(out) {
		n, rest, _ := strings.Cut(f, "|")
		project, pool, _ := strings.Cut(rest, "|")
		if strings.HasPrefix(n, "agentbed-"+id+"-") { // the filter is a substring match
			names = append(names, n)
			compose = compose || project != ""
			pooled = pooled || pool != ""
		}
	}
	if len(names) == 0 {
		return errNoLease
	}
	if beforeRm != nil {
		beforeRm(pooled)
	}
	_, err = d.Run(120*time.Second, append([]string{"rm", "-f", "-v"}, names...)...)
	if err == nil && compose {
		err = a.removeNetworksAndVolumes(id)
	}
	return err
}

// Reset puts the services of a lease that have a golden image back to the state of that image, on the same host ports,
// with the same labels and the same expiry: what a test that changed its data needs before the next one. Files named by
// key_paths that changed since the lease was made are built into a new golden image first, which is how a changed
// fixture is loaded. names empty: every service with a golden image. A service that is not running has no known host
// ports (they were chosen by docker), so it cannot be reset; use down and up. The containers are replaced one after
// another under the admission lock, so that no other estol takes the lease for broken between the removal and the start.
// The names of the services reset so far are returned even with an error.
func (a *App) Reset(p Profile, repo, id string, names []string) ([]string, error) {
	if !idRe.MatchString(id) {
		return nil, fmt.Errorf("lease id %q is not 8 hex characters", id)
	}
	// plan reads the lease and checks that every service to reset is running with all its ports known.
	plan := func() (*Lease, []Svc, error) {
		l, err := a.Find(id)
		if err != nil {
			return nil, nil, err
		}
		if l == nil {
			return nil, nil, errNoLease
		}
		if l.Legacy {
			return nil, nil, fmt.Errorf("lease %s was made by an older version: down and up", id)
		}
		if l.Profile != p.Name {
			return nil, nil, fmt.Errorf("lease %s is of profile %q, not %q (--profile says which file; run reset in the repository that made the lease)", id, l.Profile, p.Name)
		}
		q := p // the profile with the ports estol picked for this lease, where a service with a golden image leaves one to estol
		if slices.ContainsFunc(p.snapshotSvcs(), Svc.picksPorts) {
			svcs, err := replayPicked(p.Svcs, l.Picked)
			if err != nil {
				return nil, nil, fmt.Errorf("lease %s: %v (made by an older version, or with another profile): down and up", id, err)
			}
			q.Svcs = svcs
		}
		var todo []Svc
		if len(names) == 0 {
			todo = q.snapshotSvcs()
		}
		for _, n := range names {
			found := false
			for _, s := range q.snapshotSvcs() {
				if s.Name == n {
					todo, found = append(todo, s), true
				}
			}
			if !found {
				return nil, nil, fmt.Errorf("service %q has no golden image in this profile: only a service with a golden image can be reset (postgres, mysql, and generic services with snapshot)", n)
			}
		}
		if len(todo) == 0 {
			return nil, nil, fmt.Errorf("the profile has no service with a golden image")
		}
		for i, s := range todo {
			st := l.Svc[s.Name]
			ok := st != nil && st.State == "running"
			for _, cp := range s.cports() {
				ok = ok && st.Ports[cp.Port] > 0
			}
			if !ok {
				return nil, nil, fmt.Errorf("service %s of lease %s is not running with every port published, so its host ports are not known: down and up", s.Name, id)
			}
			if todo[i], err = a.imageExec(s); err != nil {
				return nil, nil, err
			}
			todo[i].pin = st.Ports
		}
		return l, todo, nil
	}
	if _, _, err := plan(); err != nil { // fail early, before a golden build
		return nil, err
	}
	golden, err := a.EnsureGolden(p, repo)
	if err != nil {
		return nil, err
	}
	owners, err := a.goldenOwners(p, golden)
	if err != nil {
		return nil, err
	}
	extra := a.volumeSets(p, golden)
	lk, err := LockFile(a.State+"/admit.lock", 2*time.Minute, a.Stop)
	if err != nil {
		return nil, err
	}
	locked := true
	defer func() {
		if locked {
			lk.Unlock()
		}
	}()
	l, todo, err := plan() // the golden build may have taken minutes: the lease may be gone, or its services too
	if err != nil {
		return nil, err
	}
	hp := map[string]map[int]int{}
	var done []string
	for _, s := range todo {
		name := svcContainer(id, s.Name)
		d := a.cleanup() // an interrupt between the removal and the start would leave the lease with a container missing
		if _, err := d.Run(120*time.Second, "rm", "-f", "-v", name); err != nil {
			return done, wrapErr(err, "service %s", s.Name)
		}
		if _, err := d.Run(120*time.Second, runArgs(s, name, golden[s.Name], owners[s.Name], l.labels(s.Name), extra[s.Name])...); err != nil {
			return done, wrapErr(err, "service %s (its container is gone; its host ports %v may have been taken meanwhile: down and up)", s.Name, s.pin)
		}
		hp[s.Name] = s.pin
		done = append(done, s.Name)
	}
	lk.Unlock()
	locked = false
	err = a.waitAll(todo, func(s Svc) string { return svcContainer(id, s.Name) }, hp, func(s Svc) time.Duration { return time.Duration(s.ReadyTimeout) * time.Second })
	return done, err
}

// Find returns the lease with this id, or nil.
func (a *App) Find(id string) (*Lease, error) {
	ls, _, err := a.List()
	if err != nil {
		return nil, err
	}
	for i := range ls {
		if ls[i].ID == id {
			return &ls[i], nil
		}
	}
	return nil, nil
}

// lostReason says why a lease no longer works; "" when it looks healthy.
func lostReason(l *Lease) string {
	if l == nil {
		return "the lease is gone (expired, removed by gc or down, or the docker VM restarted)"
	}
	if p := l.problem(); p != "" {
		return "its " + p + " (out of memory? docker VM restarted?)"
	}
	return ""
}

type UpOpts struct {
	Profile  Profile
	RepoDir  string
	TTL      time.Duration
	OwnerPID int
	Wait     time.Duration // how long to wait for capacity
	Pool     bool          // pool.go: make a warm member (no owner, TTL = how long it may wait), do not claim one
	WantKey  string        // with Pool: the key the caller counts the member under; another one is errKeyDrift and nothing is made
}

// SvcInfo is one service of a lease in the JSON `up --json` prints.
type SvcInfo struct {
	Kind  string         `json:"kind"`
	Port  int            `json:"port"`
	Addr  string         `json:"addr"`
	DSN   string         `json:"dsn,omitempty"`
	Ports map[string]int `json:"ports,omitempty"` // generic: port name to host port
}

type Result struct {
	ID       string             `json:"id"`
	Profile  string             `json:"profile"`
	PGPort   int                `json:"pg_port"`    // port of the service named pg, 0 if none (kept for older readers)
	Redis    int                `json:"redis_port"` // port of the service named redis, 0 if none (kept for older readers)
	Ports    []int              `json:"ports"`
	Expires  time.Time          `json:"expires"`
	Env      map[string]string  `json:"env"`
	Services map[string]SvcInfo `json:"services"`
}

// portFree is true when nothing listens on p. A server that binds all interfaces (":p") is a different socket from
// 127.0.0.1:p, and on macOS a loopback bind succeeds beside a wildcard holder, so both are tried.
func portFree(p int) bool {
	for _, addr := range []string{":", "127.0.0.1:"} {
		l, err := net.Listen("tcp", addr+strconv.Itoa(p))
		if err != nil {
			return false
		}
		l.Close()
	}
	return true
}

// freePortIn picks a random free port in [lo, lo+n) that is not in used.
func freePortIn(used map[int]bool, lo, n int) (int, error) {
	for range 300 {
		p := lo + mrand.IntN(n)
		if !used[p] && portFree(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port in %d-%d", lo, lo+n-1)
}

func freePort(used map[int]bool) (int, error) { return freePortIn(used, 41000, 8000) }

func newID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// freshID draws ids from gen until one is not the id of a listed lease: Down removes by id prefix, so a failed run must
// never share its id with a live lease.
func freshID(leases []Lease, gen func() string) (string, error) {
	taken := map[string]bool{}
	for _, l := range leases {
		taken[l.ID] = true
	}
	for range 100 {
		if id := gen(); !taken[id] {
			return id, nil
		}
	}
	return "", fmt.Errorf("no unused lease id after 100 draws")
}

// byMemory says whether leases are admitted by their memory budgets: not when ESTOL_MAX fixes their number, and not when
// the VM's memory is unknown.
func (a *App) byMemory() bool { return !a.MaxFixed && a.VMMiB > 0 }

// budgeted is the sum of the budgets of the leases. One that does not say its own (an older binary made it) counts as
// the smallest budget there is.
func budgeted(leases []Lease) int {
	sum := 0
	for _, l := range leases {
		if l.Weight > 0 {
			sum += l.Weight
		} else {
			sum += leaseBudgetMiB
		}
	}
	return sum
}

// refusal says why a lease of `weight` MiB may not start beside `leases`, "" when it may. A lease that is alone always
// may, also when its budget is more than the VM has: otherwise its profile could never run.
func (a *App) refusal(leases []Lease, weight int) string {
	if len(leases) >= a.MaxLeases {
		return fmt.Sprintf("%d of %d leases in use", len(leases), a.MaxLeases)
	}
	if held, total := budgeted(leases), a.VMMiB-vmReserveMiB; a.byMemory() && len(leases) > 0 && held+weight > total {
		return fmt.Sprintf("a lease of this profile is budgeted %d MiB, and the %d running hold %d of the %d MiB there are", weight, len(leases), held, max(total, 0))
	}
	return ""
}

// usage is the "2 leases (max 12), 800 of 5300 MiB budgeted" text of ls and doctor.
func (a *App) usage(leases []Lease) string {
	s := fmt.Sprintf("%d leases (max %d)", len(leases), a.MaxLeases)
	if n := countPooled(leases); n > 0 {
		s += fmt.Sprintf(", %d of them pooled", n)
	}
	if a.byMemory() {
		s += fmt.Sprintf(", %d of %d MiB budgeted", budgeted(leases), max(a.VMMiB-vmReserveMiB, 0))
	}
	return s
}

// checkImages fails, naming every image at once, when a service's image is not in the daemon. Leases never pull: that
// would hold the admission lock for minutes and fetch whatever a profile names.
func (a *App) checkImages(p Profile) error {
	_, err := a.imageIDs(p)
	return err
}

// imageIDs is checkImages that also returns the id of every service image (image name to id): the pool key needs them.
func (a *App) imageIDs(p Profile) (map[string]string, error) {
	var missing []string
	ids := map[string]string{}
	for _, s := range p.Svcs {
		if _, ok := ids[s.Image]; ok {
			continue
		}
		ids[s.Image] = ""
		id, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{.Id}}", s.Image)
		if err != nil {
			if !strings.Contains(err.Error(), "No such image") { // an interrupt, a timeout, a daemon error: not "missing"
				return nil, wrapErr(err, "checking image %s", s.Image)
			}
			missing = append(missing, "  "+a.D.PullHint(s.Image))
		}
		ids[s.Image] = id
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%d image(s) are not present in %s; run:\n%s", len(missing), a.D.Where(), strings.Join(missing, "\n"))
	}
	return ids, nil
}

// volumeTmpfs lists the paths the image declares as VOLUME that `covered` does not mount: left alone, docker backs each
// with an anonymous disk volume that outlives nothing useful and fills the VM.
func (a *App) volumeTmpfs(image string, covered []string) []string {
	out, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{json .Config.Volumes}}", image)
	if err != nil {
		return nil
	}
	var vols map[string]json.RawMessage
	if json.Unmarshal([]byte(out), &vols) != nil {
		return nil
	}
	var paths []string
	for v := range vols {
		skip := false
		for _, c := range covered {
			skip = skip || c == v
		}
		if !skip && pathRe.MatchString(v) {
			paths = append(paths, v)
		}
	}
	slices.Sort(paths)
	return paths
}

// goldenOwners reads the uid:gid each snapshot service runs as from its golden image.
func (a *App) goldenOwners(p Profile, golden map[string]string) (map[string]string, error) {
	owners := map[string]string{}
	for _, s := range p.snapshotSvcs() {
		owner, err := a.D.Run(30*time.Second, "image", "inspect", "--format", `{{index .Config.Labels "agentbed.uid"}}`, golden[s.Name])
		if err != nil || !ownerRe.MatchString(owner) {
			return nil, fmt.Errorf("golden image %s has no %s uid label (%q): remove it with docker rmi and retry", golden[s.Name], s.Name, owner)
		}
		owners[s.Name] = owner
	}
	return owners, nil
}

// volumeSets lists, for each service, the tmpfs for the VOLUME paths of its image.
func (a *App) volumeSets(p Profile, golden map[string]string) map[string][]string {
	extra := map[string][]string{}
	for _, s := range p.Svcs {
		covered := append([]string{}, s.Tmpfs...)
		img := s.Image
		if s.snapshot() {
			covered, img = append(covered, s.dataDir()), golden[s.Name]
		}
		extra[s.Name] = a.volumeTmpfs(img, covered)
	}
	return extra
}

// imageExec reads the entrypoint and command of the image of a generic snapshot service: the lease starts the service
// itself, after its data directory is filled, so it has to know them.
func (a *App) imageExec(s Svc) (Svc, error) {
	if s.Kind != "generic" || s.Snapshot == "" {
		return s, nil
	}
	out, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{json .Config.Entrypoint}}\n{{json .Config.Cmd}}", s.Image)
	if err != nil {
		return s, wrapErr(err, "service %s", s.Name)
	}
	lines := strings.SplitN(out, "\n", 2)
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &s.entry) != nil || json.Unmarshal([]byte(lines[1]), &s.cmd) != nil {
		return s, fmt.Errorf("service %s: cannot read the entrypoint and command of %s: %q", s.Name, s.Image, out)
	}
	if len(s.entry)+len(s.cmd) == 0 && len(s.Command) == 0 {
		return s, fmt.Errorf("service %s: the image has no entrypoint or command; set command", s.Name)
	}
	return s, nil
}

// Up creates a lease and runs the profile's after_ready commands in it. When one of them fails the lease is removed.
func (a *App) Up(o UpOpts) (*Result, error) {
	t0 := time.Now()
	up := a.upServices
	if o.Profile.Compose != nil {
		up = a.upCompose
	}
	res, err := up(o)
	if err != nil {
		return nil, err
	}
	for _, c := range o.Profile.AfterReady {
		a.logf("running after_ready command from the profile, in %s: %s", o.RepoDir, strings.Join(c, " "))
		if err := runHost(c, o.RepoDir, a.hostEnv(res.Env), a.Log, a.Stop); err != nil {
			a.Down(res.ID)
			return nil, wrapErr(err, "after_ready %v failed, so the command was not run", c)
		}
	}
	var parts []string
	names := slices.Sorted(maps.Keys(res.Services))
	for _, n := range names {
		if s := res.Services[n]; s.Port > 0 {
			parts = append(parts, fmt.Sprintf("%s :%d", n, s.Port))
		}
	}
	a.logf("lease %s ready in %.2fs (%s) on %s", res.ID, time.Since(t0).Seconds(), strings.Join(parts, ", "), a.D.Where())
	return res, nil
}

// hostEnv is the environment of a profile's host command (migrate, after_ready): env, and the daemon estol uses, also
// when that comes from --host, --context or the config file, so that a command that runs docker reaches it.
func (a *App) hostEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	maps.Copy(out, env)
	switch {
	case a.D.Host != "":
		out["DOCKER_HOST"] = a.D.Host
	case a.D.Context != "":
		out["DOCKER_CONTEXT"] = a.D.Context
	}
	return out
}

// admit waits until a lease of `weightOf()` MiB may start; the weight is asked again on every pass, under the lock (a lease that ends
// while this one waits may have taught the budget a larger figure), and the one that was admitted is returned. It returns with the
// admission lock held, the leases there are and the golden builds in progress (they hold host ports too).
func (a *App) admit(weightOf func() int, wait time.Duration, evictWarm bool) (*Lock, []Lease, []Lease, int, error) {
	deadline := time.Now().Add(wait)
	for {
		lk, err := LockFile(a.State+"/admit.lock", 2*time.Minute, a.Stop)
		if err != nil {
			return nil, nil, nil, 0, err
		}
		weight := weightOf()
		a.Reap(time.Now()) // every pass: a waiter frees what died or expired while it waited
		leases, builds, err := a.List()
		if err != nil {
			lk.Unlock()
			return nil, nil, nil, 0, err
		}
		why := a.refusal(leases, weight)
		if why != "" && evictWarm {
			leases, why = a.evict(leases, weight, why)
		}
		if why == "" {
			return lk, leases, builds, weight, nil
		}
		lk.Unlock()
		if a.stopped() {
			return nil, nil, nil, 0, errInterrupted
		}
		if time.Now().After(deadline) {
			return nil, nil, nil, 0, fmt.Errorf("no capacity: %s (estol ls shows who holds them; wait with --wait, or estol gc)%s", why, a.MaxNote)
		}
		time.Sleep(2 * time.Second)
	}
}

// reservePorts picks n free host ports for the agent's servers. used holds every port the leases and the golden builds have,
// and the new ones.
func reservePorts(leases, builds []Lease, n int) (used map[int]bool, ports []int, err error) {
	used = map[int]bool{}
	for _, l := range slices.Concat(leases, builds) {
		for _, q := range append(l.hostPorts(), l.Ports...) {
			used[q] = true
		}
	}
	for range n {
		q, err := freePort(used)
		if err != nil {
			return nil, nil, err
		}
		used[q] = true
		ports = append(ports, q)
	}
	return used, ports, nil
}

// upServices creates a lease of the profile's services: golden images, admission, containers, readiness, env.
func (a *App) upServices(o UpOpts) (*Result, error) {
	p := o.Profile
	ids, err := a.imageIDs(p)
	if err != nil {
		return nil, err
	}
	var golden map[string]string
	if o.Pool { // a fill never builds a golden image: if it is not there any more, the repository changed since the fill began
		tags, _, err := a.goldenTags(p, o.RepoDir)
		if err != nil {
			return nil, err
		}
		if len(tags) > 0 && !a.goldenExist(tags) {
			return nil, errKeyDrift
		}
		golden = tags
	} else if golden, err = a.EnsureGolden(p, o.RepoDir); err != nil {
		return nil, err
	}
	poolKey := ""
	if o.Pool {
		if poolKey = a.poolKey(p, golden, ids); o.WantKey != "" && poolKey != o.WantKey {
			return nil, errKeyDrift
		}
	} else if res, err := a.tryClaim(o, golden, ids); err != nil || res != nil {
		return res, err
	}
	owners, err := a.goldenOwners(p, golden)
	if err != nil {
		return nil, err
	}
	extra := a.volumeSets(p, golden)
	data := a.goldenDataMiB(p, golden)
	lk, leases, builds, weight, err := a.admit(func() int { return a.budgetFor(p, data) }, o.Wait, !o.Pool) // a warm lease being made never takes another one's place: it is a cache, not a reservation
	if err != nil {
		return nil, err
	}
	defer lk.Unlock() // a no-op once unlocked below
	used, ports, err := reservePorts(leases, builds, p.Ports)
	if err != nil {
		return nil, err
	}
	svcs := make([]Svc, len(p.Svcs)) // ports the profile leaves to estol (0) are picked now, free on the host and not used by a lease
	for i, s := range p.Svcs {
		r, err := s.resolve(func() (int, error) {
			q, err := freePort(used)
			used[q] = true
			return q, err
		})
		if err != nil {
			return nil, err
		}
		if r, err = a.imageExec(r); err != nil {
			return nil, err
		}
		svcs[i] = r
	}
	p.Svcs = svcs
	id, err := freshID(leases, newID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	names := make([]string, len(p.Svcs))
	for i, s := range p.Svcs {
		names[i] = s.Name
	}
	// Picked: the ports estol picked for the services, kept by every lease: a warm lease is claimed with them, and a reset of a
	// service with a golden image starts it on the same ones
	lease := Lease{ID: id, Profile: p.Name, Created: now, Expires: now.Add(o.TTL), OwnerPID: o.OwnerPID, Ports: ports, Weight: weight, Want: names, Picked: pickedPorts(p.Svcs)}
	if o.Pool {
		lease.OwnerPID, lease.PoolKey, lease.PoolBy, lease.PoolDir = 0, poolKey, a.scope(), checkoutID(o.RepoDir)
		lease.StartBy = lease.Expires // a v0.2.0 binary on the same daemon must not call a paused member faulty
	}
	for _, s := range p.Svcs {
		if _, err := a.D.Run(120*time.Second, runArgs(s, svcContainer(id, s.Name), golden[s.Name], owners[s.Name], lease.labels(s.Name), extra[s.Name])...); err != nil {
			a.Down(id)
			return nil, wrapErr(err, "service %s", s.Name)
		}
	}
	lk.Unlock()

	res, err := a.finish(p, id, ports, now.Add(o.TTL))
	if err != nil {
		a.Down(id)
		return nil, err
	}
	return res, nil
}

// runArgs is the docker run command of one service of a lease. golden is the image of a snapshot service.
func runArgs(s Svc, name, golden, owner string, labels, volumes []string) []string {
	pids := "512"
	if s.Kind == "redis" {
		pids = "128"
	}
	// --init puts docker's own init (tini) in front of the service as PID 1: it reaps the processes that a `docker exec` or an orphan leaves
	// behind (as PID 1 the Redis and Kafka images do not wait for them and keep each as a defunct entry that counts against --pids-limit),
	// and it stands between the service and the orphans that exit badly (a Postgres postmaster that adopts one that dies by a signal or
	// exits with a status other than 0 or 1 restarts the whole server; seen with PostgreSQL 16). It needs docker-init on the daemon's host.
	run := []string{"run", "-d", "--init", "--pull", "never", "--name", name, "--memory", s.Memory, "--pids-limit", pids,
		"--label", lRole + "=svc"} // overrides agentbed.role=build, which a golden image carries from its build container
	for _, l := range labels {
		run = append(run, "--label", l)
	}
	for _, cp := range s.cports() {
		if s.picked[cp.Name] {
			run = append(run, "-p", fmt.Sprintf("127.0.0.1:%d:%d", cp.Port, cp.Port))
		} else if h, ok := s.pin[cp.Port]; ok {
			run = append(run, "-p", fmt.Sprintf("127.0.0.1:%d:%d", h, cp.Port))
		} else {
			run = append(run, "-p", "127.0.0.1::"+strconv.Itoa(cp.Port))
		}
	}
	for _, v := range volumes {
		run = append(run, "--tmpfs", v+":rw,size="+tmpfsSize(s.Memory))
	}
	if s.snapshot() {
		ids := strings.Split(owner, ":")
		user := s.osUser()
		quote := func(argv []string) string {
			q := make([]string, len(argv))
			for i, x := range argv {
				q[i] = shq(x)
			}
			return strings.Join(q, " ")
		}
		var server string
		switch s.Kind {
		case "generic":
			// the image's own entrypoint and command, run as the owner of the data directory: the image's entrypoint
			// is the one that would drop privileges from root, and the container does not start as root here
			user = owner
			argv := append([]string{}, s.entry...)
			if len(s.Command) > 0 {
				argv = append(argv, s.selfArgs(s.Command)...)
			} else {
				argv = append(argv, s.cmd...)
			}
			server = quote(argv)
		case "mysql":
			server = mysqlServer + " --datadir=" + s.dataDir() + " " + quote(s.Args)
		default:
			server = "postgres -D " + s.dataDir() + " " + quote(s.Args)
		}
		run = append(run, "--user", user, "--entrypoint", "sh",
			"--tmpfs", s.dataDir()+":rw,uid="+ids[0]+",gid="+ids[1]+",mode=700,size="+tmpfsSize(s.Memory))
		if s.Kind == "generic" {
			for _, t := range s.Tmpfs {
				run = append(run, "--tmpfs", t)
			}
			run = append(run, s.envArgs()...)
		}
		script := "cp -a /golden/. " + s.dataDir() + "/ && exec " + server
		return append(run, golden, "-c", script)
	}
	for _, t := range s.Tmpfs {
		run = append(run, "--tmpfs", t)
	}
	run = append(run, s.envArgs()...)
	return append(append(run, s.Image), s.selfArgs(s.Command)...)
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, x := range v {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ",")
}

func hostPort(d Docker, name, inner string) (int, error) {
	out, err := d.Run(30*time.Second, "port", name, inner)
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if i := strings.LastIndex(line, ":"); i >= 0 && !strings.HasPrefix(line, "[") {
			if n := atoi(strings.TrimSpace(line[i+1:])); n > 0 {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("no published port for %s %s: %q", name, inner, out)
}

// servicePorts reads the host port docker gave each container port of a running service.
func (a *App) servicePorts(s Svc, name string) (map[int]int, error) {
	m := map[int]int{}
	for _, cp := range s.cports() {
		hp, err := hostPort(a.D, name, strconv.Itoa(cp.Port)+"/tcp")
		if err != nil {
			if err == errInterrupted {
				return nil, err
			}
			return nil, fmt.Errorf("service %s: %v%s", s.Name, err, a.diagnose(name))
		}
		m[cp.Port] = hp
	}
	return m, nil
}

// diagnose says how a container ended: state, OOM kill, exit code and the last log lines.
func (a *App) diagnose(name string) string {
	st, _ := a.D.Run(15*time.Second, "inspect", "-f", "{{.State.Status}} oom={{.State.OOMKilled}} exit={{.State.ExitCode}}", name)
	logs, _ := a.D.Run(20*time.Second, "logs", "--tail", "15", name)
	return fmt.Sprintf(" (container %s: %s)\n%s", name, st, logs)
}

var errSiblingFailed = fmt.Errorf("another service failed")

// wrapErr adds context to err but passes an interrupt through unchanged: the callers decide the exit code (128 + signal)
// by comparing with errInterrupted.
func wrapErr(err error, format string, a ...any) error {
	if err == errInterrupted {
		return err
	}
	return fmt.Errorf(format+": %w", append(a, err)...)
}

// ready is one probe: nil when the service answers, else why not (kept for the timeout message: a probe that can never
// pass, such as a ready_cmd whose binary is not in the image, must not look like a slow start).
func (a *App) ready(s Svc, name string, hp map[int]int) error {
	switch s.Kind {
	case "postgres":
		_, err := a.D.Run(15*time.Second, "exec", name, "pg_isready", "-h", "127.0.0.1", "-U", s.User, "-d", s.Database)
		return err
	case "mysql":
		// a TCP login with the root password: the temporary server of the image's entrypoint has no TCP and no password
		_, err := a.D.Run(15*time.Second, append([]string{"exec", "-e", "MYSQL_PWD=" + s.Password, name},
			mysqlClient("--protocol=tcp", "-h127.0.0.1", "-uroot", "-e", "SELECT 1")...)...)
		return err
	}
	if len(s.ReadyCmd) > 0 {
		_, err := a.D.Run(15*time.Second, append([]string{"exec", name}, s.selfArgs(s.ReadyCmd)...)...)
		return err
	}
	cp := s.cports()[0].Port
	if s.ReadyPort != "" {
		cp = s.Ports[s.ReadyPort]
	}
	return tcpProbe("127.0.0.1:" + strconv.Itoa(hp[cp]))
}

// missingProbeCommand is true when a probe failed because docker exec found no such command in the container (exit status 127), which no
// amount of waiting fixes: kind postgres and kind mysql run pg_isready and mysql there, and an image of that kind may not ship them
// (mariadb:11 has mariadb and no mysql).
func missingProbeCommand(err error) bool {
	return err != nil && strings.Contains(err.Error(), "exit status 127")
}

// sqlProbeCommand names, for the timeout message, the command a probe of the kind runs in the container.
func sqlProbeCommand(kind string) string {
	if kind == "mysql" {
		return "`mysql` or `mariadb`"
	}
	return "`pg_isready`"
}

// mysqlServer starts the server of an image of kind mysql: mysqld, or mariadbd where the image has dropped the mysql names (mariadb:11).
// With neither, the shell says it cannot find mysqld.
const mysqlServer = "$(command -v mysqld || command -v mariadbd || echo mysqld)"

// mysqlClient is the command (after `docker exec NAME`) that runs the SQL client of an image of kind mysql with args: `mysql`, or `mariadb`
// where the image has dropped the mysql names (mariadb:11). With neither, the shell exits with status 127, the status of a missing command
// (`exec ""` would not: ash and dash say 126, permission denied).
func mysqlClient(args ...string) []string {
	return append([]string{"sh", "-c", `c=$(command -v mysql || command -v mariadb) || exit 127; exec "$c" "$@"`, "sh"}, args...)
}

// waitReady polls until the service answers, its container stops, the timeout passes, the user interrupts or abort closes.
func (a *App) waitReady(s Svc, name string, hp map[int]int, timeout time.Duration, abort <-chan struct{}) error {
	start := time.Now()
	deadline := start.Add(timeout)
	var last error
	for {
		if last = a.ready(s, name, hp); last == nil {
			return nil
		}
		if a.stopped() {
			return errInterrupted
		}
		select {
		case <-abort:
			return errSiblingFailed
		default:
		}
		if st, _ := a.D.Run(15*time.Second, "inspect", "-f", "{{.State.Status}}", name); st != "" && st != "running" {
			return fmt.Errorf("service %s (%s) stopped%s", s.Name, s.Kind, a.diagnose(name))
		}
		if time.Now().After(deadline) {
			hint := ""
			if s.Kind == "generic" {
				hint = "; raise ready_timeout if it is only slow"
			} else if missingProbeCommand(last) {
				hint = "; exit status 127 means the image has no " + sqlProbeCommand(s.Kind) + " command, which kind " + s.Kind + " runs in the container"
			}
			return fmt.Errorf("service %s (%s, %s) not ready after %s%s; last probe: %v%s", s.Name, s.Kind, s.Image, timeout, hint, last, a.diagnose(name))
		}
		// poll fast at first (postgres is ready in 0.3 s), then ease off: each exec probe of a heavy tool (rabbitmq-diagnostics,
		// mongosh) starts a process in the container's memory cgroup, and one every 50 ms can starve the service it waits for
		switch el := time.Since(start); {
		case el < time.Second:
			time.Sleep(50 * time.Millisecond)
		case el < 5*time.Second:
			time.Sleep(250 * time.Millisecond)
		default:
			time.Sleep(500 * time.Millisecond)
		}
	}
}

// waitAll waits for every service at once and stops the others as soon as one fails.
func (a *App) waitAll(svcs []Svc, name func(Svc) string, hp map[string]map[int]int, timeout func(Svc) time.Duration) error {
	abort := make(chan struct{})
	var once sync.Once
	errs := make(chan error, len(svcs))
	for _, s := range svcs {
		go func(s Svc) {
			err := a.waitReady(s, name(s), hp[s.Name], timeout(s), abort)
			if err != nil {
				once.Do(func() { close(abort) })
			}
			errs <- err
		}(s)
	}
	var first error
	for range svcs {
		if err := <-errs; err != nil && err != errSiblingFailed && first == nil {
			first = err
		}
	}
	return first
}

func (a *App) finish(p Profile, id string, ports []int, exp time.Time) (*Result, error) {
	hp := map[string]map[int]int{}
	for _, s := range p.Svcs {
		m, err := a.servicePorts(s, svcContainer(id, s.Name))
		if err != nil {
			return nil, err
		}
		hp[s.Name] = m
	}
	err := a.waitAll(p.Svcs, func(s Svc) string { return svcContainer(id, s.Name) }, hp, func(s Svc) time.Duration { return time.Duration(s.ReadyTimeout) * time.Second })
	if err != nil {
		return nil, err
	}
	return a.result(p, id, ports, exp, hp)
}

// result describes a lease whose services are ready: its environment and addresses. hp maps service, container port to host port.
func (a *App) result(p Profile, id string, ports []int, exp time.Time, hp map[string]map[int]int) (*Result, error) {
	vals := leaseValues(p, id, hp, ports)
	env, err := p.Expand(vals)
	if err != nil {
		return nil, err
	}
	env["ESTOL_LEASE"] = id
	res := &Result{ID: id, Profile: p.Name, Ports: ports, Expires: exp, Env: env, Services: map[string]SvcInfo{}}
	for _, s := range p.Svcs {
		maps.Copy(env, s.agentEnv(hp[s.Name]))
		v := s.values(hp[s.Name])
		info := SvcInfo{Kind: s.Kind, Port: atoi(v[s.Name+"_port"]), Addr: v[s.Name+"_addr"], DSN: v[s.Name+"_dsn"]}
		if s.namedPorts() {
			info.Ports = map[string]int{}
			for _, np := range s.cports() {
				info.Ports[np.Name] = hp[s.Name][np.Port]
			}
		}
		res.Services[s.Name] = info
		if s.Name == "pg" && s.Kind == "postgres" {
			res.PGPort = info.Port
		}
		if s.Name == "redis" && s.Kind == "redis" {
			res.Redis = info.Port
		}
	}
	for i, q := range ports {
		env["ESTOL_PORT"+strconv.Itoa(i)] = strconv.Itoa(q)
	}
	withLegacyNames(env) // AGENTBED_LEASE, AGENTBED_PORT<n>, AGENTBED_<SERVICE>_*: older scripts and binaries read these
	return res, nil
}

// leaseValues are the placeholder values: a service missing from hp (during a golden build, the services without a
// snapshot) and the ports not reserved (all of them during a build) are empty.
func leaseValues(p Profile, id string, hp map[string]map[int]int, ports []int) map[string]string {
	v := map[string]string{"lease": id}
	if p.Compose != nil {
		v["project"] = composeProject(id)
	}
	for _, s := range p.Svcs {
		maps.Copy(v, s.values(hp[s.Name]))
	}
	for i := range 8 {
		v["port"+strconv.Itoa(i)] = ""
		if i < len(ports) {
			v["port"+strconv.Itoa(i)] = strconv.Itoa(ports[i])
		}
	}
	return v
}

var ownerRe = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
