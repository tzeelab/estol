package main

// Learned weight: what a lease of a profile peaked at, read when the lease ended, as a floor for the budget of the next one.
//
// The budget of a lease (leaseWeightMiB) is a number somebody declared: the default for every profile, or weight_mib. A suite
// that holds more than that is only seen after it has run, and by then a burst of leases has been admitted at the old number
// (a lease holds a fraction of its peak when it is admitted, so reading it then protects nothing). The only thing that
// exists before the burst is what earlier leases of the same profile did. So when a lease ends, estol reads memory.peak of each
// of its running containers, adds them, and keeps the largest sum of each day under the profile's name and the names of the services that run; the
// next lease is budgeted at least that, plus a margin, at most what its services' memory limits allow.
//
// It only raises a budget, so it never admits more than a version without it, and ESTOL_MAX switches it off with the rest of the
// memory budget. It does not protect the first leases of a profile on a machine, a lease that is killed, expires or is removed by
// gc (nothing is read), or a warm lease made before the reading (its label is fixed when its container is created).

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	learnedDays        = 21             // a day's largest reading counts for this many days: a suite run every 20 days or oftener stays covered
	learnedMarginPct   = 3              // added to the largest reading: the readings of one suite differ by a few percent
	learnedMaxProfiles = 100            // profiles kept; the oldest go first
	learnedMaxBytes    = 128 << 10      // a larger file is not read
	learnedMaxAge      = 24 * time.Hour // a lease older than this is not read: its peak covers too much to say what a lease of the profile needs
	peakFile           = "/sys/fs/cgroup/memory.peak"
	learnedFileName    = "learned-v1.json" // the version is in the name: another version of estol never overwrites this format
	learnedLockName    = "learned-v1.lock"
)

// the waits, variables so that a test can shorten them
var (
	peakBudget      = 3 * time.Second // the most that reading a lease may add to its release: ps, the execs and the lock wait share it
	peakPsTimeout   = 2 * time.Second
	peakExecTimeout = 2 * time.Second
	peakLockWait    = time.Second
)

// learnKey is what readings are kept under: the profile name and the names of its services that run (runNames: a compose job is not one of
// them, because a lease's Want leaves it out and the reading is kept under Want). Two repositories that name their profiles alike
// and run other services do not share readings (the file is the state dir's, and a state dir serves every repository of the machine).
func learnKey(name string, services []string) string {
	s := slices.Clone(services)
	slices.Sort(s)
	return name + "#" + strings.Join(s, ",")
}

// learnedFile is the file: per learnKey, per UTC day (unix seconds / 86400), the largest sum of the container peaks of one lease, in MiB.
type learnedFile struct {
	Profiles map[string]map[int64]int `json:"profiles"`
}

func (a *App) learnedPath() string { return filepath.Join(a.State, learnedFileName) }

// readLearned reads the file without a lock (a writer renames a finished file into place). Any trouble reads as no readings.
func (a *App) readLearned() learnedFile {
	empty := learnedFile{}
	if a.State == "" {
		return empty
	}
	if st, err := os.Stat(a.learnedPath()); err != nil || !st.Mode().IsRegular() || st.Size() > learnedMaxBytes {
		return empty
	}
	b, err := os.ReadFile(a.learnedPath())
	var f learnedFile
	if err != nil || json.Unmarshal(b, &f) != nil {
		return empty
	}
	return f
}

// usablePeak is a reading that can be believed: a positive number of MiB below the largest weight a profile may declare.
func usablePeak(mib int) bool { return mib >= 1 && mib <= maxWeightMiB }

// learnedWeight is the budget the readings of one profile ask for: the largest of the days in the window, plus the margin, at most
// limitsMiB (the memory limits of the profile's services: a cgroup cannot hold more) when that is known. 0: no usable reading.
func learnedWeight(days map[int64]int, today int64, limitsMiB int) int {
	best := 0
	for d, mib := range days {
		if d > today-learnedDays && d <= today+1 && usablePeak(mib) && mib > best {
			best = mib
		}
	}
	if best == 0 {
		return 0
	}
	w := (best*(100+learnedMarginPct) + 99) / 100
	if limitsMiB > 0 {
		w = min(w, limitsMiB)
	}
	return w
}

// addPeak puts a reading into the days of a profile (the day keeps its largest) and drops what is out of the window or not a usable
// number; true when anything changed.
func addPeak(days map[int64]int, today int64, mib int) bool {
	changed := false
	for d, v := range days {
		if d <= today-learnedDays || d > today+1 || !usablePeak(v) {
			delete(days, d)
			changed = true
		}
	}
	if usablePeak(mib) && mib > days[today] {
		days[today] = mib
		changed = true
	}
	return changed
}

// learnedMiB is the third term of a lease's budget: 0 when ESTOL_MAX fixes the number of leases, when the VM's memory is unknown, when
// there is no state dir or when nothing was learned about the profile.
func (a *App) learnedMiB(p Profile) int {
	if !a.byMemory() || a.State == "" {
		return 0
	}
	limits := 0 // every service, a job too, as leaseWeightByLimits does
	for _, s := range p.Svcs {
		limits += memoryMiB(s.Memory)
	}
	return learnedWeight(a.readLearned().Profiles[learnKey(p.Name, p.runNames())], time.Now().UTC().Unix()/86400, limits)
}

// budgetFor is what one lease of the profile is budgeted when it is made: the larger of leaseWeightWithData and what was learned.
func (a *App) budgetFor(p Profile, dataMiB map[string]int) int {
	return max(leaseWeightWithData(p, dataMiB), a.learnedMiB(p))
}

// weightNote says where the figure doctor prints comes from, "" for the computed one.
func (a *App) weightNote(p Profile) string {
	if a.learnedMiB(p) > max(leaseWeightByLimits(p), p.WeightMiB) {
		return " (learned from earlier leases of this profile)"
	}
	return declaredNote(p)
}

// parsePeak reads what `cat memory.peak` printed: a positive number of bytes, at most the largest weight in MiB. "max", "0", "", a
// negative or a fractional number are not a reading.
func parsePeak(s string) (int64, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil || n == 0 || n > uint64(maxWeightMiB)<<20 {
		return 0, false
	}
	return int64(n), true
}

// peakMiB is the sum of the peaks of the running services of a lease, in MiB rounded up, false when none could be read. A service
// that is not running, or whose answer is not a number, adds nothing (the others still count: a largest-of can only be raised by a
// partial sum, never lowered).
func peakMiB(l Lease, read func(container string) (string, error)) (int, bool) {
	var total int64
	for _, w := range l.Want {
		if st := l.Svc[w]; st == nil || st.State != "running" {
			continue
		}
		out, err := read(svcContainer(l.ID, w))
		if err != nil {
			continue
		}
		if v, ok := parsePeak(out); ok {
			total += v
		}
	}
	if total == 0 {
		return 0, false
	}
	return int((total + 1<<20 - 1) >> 20), true
}

// Release ends a lease the way Down does, after reading what it peaked at. It never fails for the reading, and the reading adds at most
// peakBudget to it.
func (a *App) Release(id string) error { return a.ReleaseUntil(id, time.Now().Add(peakBudget)) }

// ReleaseUntil is Release with one limit for the reading of several leases (down a b c): what is not read by `until` is not read.
func (a *App) ReleaseUntil(id string, until time.Time) error {
	a.learnPeak(id, until)
	return a.Down(id)
}

// learnPeak reads memory.peak of each running container of the lease, in parallel, and records the sum under the profile and its
// services. Silent: any trouble (a container without cat, a paused or exited one, a timeout, a lease that is gone, one that lived more
// than a day) records nothing. No lock is held here.
func (a *App) learnPeak(id string, until time.Time) {
	defer func() { _ = recover() }()
	if !a.byMemory() || a.State == "" || !idRe.MatchString(id) {
		return
	}
	left := func(most time.Duration) time.Duration { return min(most, time.Until(until)) }
	if left(peakPsTimeout) < 50*time.Millisecond {
		return
	}
	d := a.cleanup() // a run ended by Ctrl-C is the one most worth reading
	out, err := d.Run(left(peakPsTimeout), "ps", "-a", "--filter", "name=agentbed-"+id+"-", "--format", psFmt)
	if err != nil {
		return
	}
	var l *Lease
	leases, _ := parsePS(out)
	for i := range leases {
		if leases[i].ID == id {
			l = &leases[i]
		}
	}
	if l == nil || l.Legacy || len(l.Profile) > 40 || !nameRe.MatchString(l.Profile) || l.Created.IsZero() || time.Since(l.Created) > learnedMaxAge {
		return
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	answers := map[string]string{}
	timeout := left(peakExecTimeout)
	for _, w := range l.Want {
		if st := l.Svc[w]; st == nil || st.State != "running" || timeout < 50*time.Millisecond {
			continue
		}
		c := svcContainer(id, w)
		wg.Go(func() {
			// no sh -c, no timeout wrapper, no pipe: they leak a process per call in a container without an init; the Go side times it out
			if s, err := d.Run(timeout, "exec", c, "cat", peakFile); err == nil {
				mu.Lock()
				answers[c] = s
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if mib, ok := peakMiB(*l, func(c string) (string, error) { return answers[c], nil }); ok {
		a.recordPeakWait(learnKey(l.Profile, l.Want), mib, time.Now(), max(left(peakLockWait), 0))
	}
}

// lockBriefly is LockFile that tries again every 5 to 25 ms for at most wait (LockFile polls every 150 ms, so a dozen leases that end
// together would time each other out); a file that cannot be opened at all is not retried.
func lockBriefly(path string, wait time.Duration) (*Lock, error) {
	deadline := time.Now().Add(wait)
	for {
		lk, err := LockFile(path, 0, nil)
		if err == nil || !strings.HasPrefix(err.Error(), "timed out") || time.Now().After(deadline) {
			return lk, err
		}
		time.Sleep(time.Duration(5+rand.IntN(20)) * time.Millisecond)
	}
}

// recordPeak puts one reading (under a learnKey) into the file, waiting up to peakLockWait for the lock.
func (a *App) recordPeak(key string, mib int, now time.Time) {
	a.recordPeakWait(key, mib, now, peakLockWait)
}

// recordPeakWait puts one reading into the file under its own lock (never the admission lock): read, change, write a temporary file,
// rename. A lock not taken in `wait`, or a state dir that cannot be written, records nothing.
func (a *App) recordPeakWait(name string, mib int, now time.Time, wait time.Duration) {
	if a.State == "" || !usablePeak(mib) {
		return
	}
	today := now.UTC().Unix() / 86400
	if cur := a.readLearned().Profiles[name]; cur[today] >= mib { // most readings only repeat the day's largest: no lock, no write
		return
	}
	lk, err := lockBriefly(filepath.Join(a.State, learnedLockName), wait)
	if err != nil {
		return
	}
	defer lk.Unlock()
	f := a.readLearned()
	if f.Profiles == nil {
		f.Profiles = map[string]map[int64]int{}
	}
	days := f.Profiles[name]
	if days == nil {
		days = map[int64]int{}
	}
	if !addPeak(days, today, mib) {
		return
	}
	f.Profiles[name] = days
	for n, ds := range f.Profiles { // the other profiles lose only what is too old or not a number: a clock that was set back must not wipe them
		for d, v := range ds {
			if d <= today-learnedDays || !usablePeak(v) {
				delete(ds, d)
			}
		}
		if len(ds) == 0 {
			delete(f.Profiles, n)
		}
	}
	for len(f.Profiles) > learnedMaxProfiles { // the profile whose newest day is oldest goes
		oldest, oldestDay := "", int64(1<<62)
		for n, ds := range f.Profiles {
			newest := int64(-1 << 62)
			for d := range ds {
				newest = max(newest, d)
			}
			if n != name && newest < oldestDay {
				oldest, oldestDay = n, newest
			}
		}
		if oldest == "" {
			break
		}
		delete(f.Profiles, oldest)
	}
	b, err := json.Marshal(f)
	if err != nil {
		return
	}
	tmp := a.learnedPath() + ".tmp" // only the holder of the lock writes it
	if err = os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, a.learnedPath())
	}
	if err != nil {
		os.Remove(tmp)
	}
}

// learnedLine is the line of doctor about what was learned for the profile.
func (a *App) learnedLine(p Profile) string {
	switch {
	case Env("MAX") != "" || a.MaxFixed:
		return "learned weight: off (ESTOL_MAX fixes the number of leases and switches the memory budget off)"
	case a.VMMiB == 0:
		return "learned weight: off (the memory of this docker VM is unknown)"
	}
	if w := a.learnedMiB(p); w > 0 {
		return fmt.Sprintf("learned weight: %d MiB (the largest memory.peak sum of one lease in the last %d days, +%d%%, at most the memory limits); kept in %s: delete it to forget", w, learnedDays, learnedMarginPct, a.learnedPath())
	}
	return fmt.Sprintf("learned weight: nothing recorded yet for this profile (a lease reads its memory.peak when it ends: estol run, estol down); kept in %s", a.learnedPath())
}
