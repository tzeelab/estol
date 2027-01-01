package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	day     = int64(20000)    // a UTC day number, "today" of the tests
	shopKey = "shop#pg,redis" // what the readings of the shop profile of these tests are kept under
)

func TestParsePeak(t *testing.T) {
	for in, want := range map[string]int64{"1048576": 1048576, " 524288000\n": 524288000, "1": 1} {
		if v, ok := parsePeak(in); !ok || v != want {
			t.Errorf("%q: %d %v, want %d", in, v, ok, want)
		}
	}
	for _, in := range []string{"", "0", "max", "-5", "1e9", "12.5", "0x10", "12 MiB", "99999999999999999999", "68719476737"} { // 64 GiB + 1 byte is above the largest weight
		if v, ok := parsePeak(in); ok {
			t.Errorf("%q must not be a reading, got %d", in, v)
		}
	}
}

func TestPeakMiB(t *testing.T) {
	l := Lease{ID: "0a1b2c3d", Want: []string{"pg", "redis", "kafka"}, Svc: map[string]*SvcState{
		"pg": {State: "running"}, "redis": {State: "running"}, "kafka": {State: "paused"}}}
	answers := map[string]string{"agentbed-0a1b2c3d-pg": "419430400", "agentbed-0a1b2c3d-redis": "3145729", "agentbed-0a1b2c3d-kafka": "999999999"}
	var asked []string
	read := func(c string) (string, error) {
		asked = append(asked, c)
		if v, ok := answers[c]; ok {
			return v, nil
		}
		return "", fmt.Errorf("no such container")
	}
	// summed, rounded up (400 MiB + 3 MiB and one byte), the paused service never asked
	if mib, ok := peakMiB(l, read); !ok || mib != 404 {
		t.Errorf("peakMiB = %d %v, want 404 true", mib, ok)
	}
	if strings.Contains(strings.Join(asked, " "), "kafka") {
		t.Errorf("a paused service must not be read: %v", asked)
	}
	// one service that fails or says "max" leaves the other's reading
	answers["agentbed-0a1b2c3d-redis"] = "max"
	if mib, ok := peakMiB(l, read); !ok || mib != 400 {
		t.Errorf("redis says max: %d %v, want 400 true", mib, ok)
	}
	delete(answers, "agentbed-0a1b2c3d-pg")
	if mib, ok := peakMiB(l, read); ok {
		t.Errorf("nothing readable must be false, got %d", mib)
	}
	if _, ok := peakMiB(Lease{ID: "0a1b2c3d"}, read); ok {
		t.Error("a lease with no services has no reading")
	}
}

func TestAddPeakAndLearnedWeight(t *testing.T) {
	days := map[int64]int{}
	if !addPeak(days, day, 700) || days[day] != 700 {
		t.Fatalf("first reading: %v", days)
	}
	if addPeak(days, day, 500) || days[day] != 700 {
		t.Errorf("a lower reading of the same day changes nothing: %v", days)
	}
	if !addPeak(days, day, 720) || days[day] != 720 {
		t.Errorf("a higher one replaces it: %v", days)
	}
	// what is out of the window or not a usable number is dropped
	for d, v := range map[int64]int{day - learnedDays: 900, day + 2: 900, day - 3: 0, day - 4: -1, day - 5: maxWeightMiB + 1} {
		days[d] = v
	}
	days[day-learnedDays+1] = 650 // the oldest day that still counts
	if !addPeak(days, day, 0) {
		t.Error("dropping entries is a change")
	}
	if len(days) != 2 || days[day] != 720 || days[day-learnedDays+1] != 650 {
		t.Errorf("after the sweep: %v", days)
	}
	// the weight: the largest day, +3% rounded up, at most the limits
	if w := learnedWeight(days, day, 0); w != 742 { // 720 * 1.03 = 741.6
		t.Errorf("learnedWeight = %d, want 742", w)
	}
	if w := learnedWeight(days, day, 730); w != 730 {
		t.Errorf("limits cap it: %d, want 730", w)
	}
	// today-21 is out, today-20 is in
	only := map[int64]int{day - learnedDays: 800}
	if learnedWeight(only, day, 0) != 0 {
		t.Error("a reading 21 days old must not count")
	}
	only = map[int64]int{day - learnedDays + 1: 800}
	if learnedWeight(only, day, 0) != 824 {
		t.Error("a reading 20 days old must count")
	}
	if learnedWeight(nil, day, 0) != 0 || learnedWeight(map[int64]int{day: 0}, day, 0) != 0 {
		t.Error("no usable reading is 0")
	}
}

func newLearnApp(t *testing.T) *App {
	t.Helper()
	return &App{State: t.TempDir(), VMMiB: 5911, MaxLeases: maxAutoLeases}
}

func TestLearnedStore(t *testing.T) {
	a := newLearnApp(t)
	now := time.Unix(day*86400+3600, 0)
	// missing, corrupt, hostile or too large files read as nothing and are not an error
	for name, body := range map[string]string{"missing": "", "empty": "", "brace": "{", "junk": "\x00\xff", "array": "[]", "profiles5": `{"profiles":5}`, "strings": `{"profiles":{"shop":{"x":"y"}}}`, "negative": `{"profiles":{"shop":{"20000":-5}}}`} {
		os.Remove(a.learnedPath())
		if name != "missing" {
			os.WriteFile(a.learnedPath(), []byte(body), 0o600)
		}
		if w := a.learnedMiB(Profile{Name: "shop"}); w != 0 {
			t.Errorf("%s: learned %d", name, w)
		}
	}
	os.WriteFile(a.learnedPath(), []byte(strings.Repeat(" ", learnedMaxBytes+1)), 0o600)
	if f := a.readLearned(); f.Profiles != nil {
		t.Errorf("a file over %d bytes is not read", learnedMaxBytes)
	}
	// a write replaces the corrupt file, mode 0600, no temporary file left
	a.recordPeak(shopKey, 700, now)
	if f := a.readLearned(); f.Profiles[shopKey][day] != 700 {
		t.Errorf("after the write: %v", f)
	}
	if fi, err := os.Stat(a.learnedPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", fi, err)
	}
	ents, _ := os.ReadDir(a.State)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
	// an unusable reading writes nothing
	before, _ := os.ReadFile(a.learnedPath())
	a.recordPeak(shopKey, 0, now)
	a.recordPeak(shopKey, maxWeightMiB+1, now)
	a.recordPeak(shopKey, 100, now) // lower than the day's 700: unchanged
	if after, _ := os.ReadFile(a.learnedPath()); string(after) != string(before) {
		t.Errorf("the file changed: %s -> %s", before, after)
	}
	// 150 profiles: 100 are kept, the one just written among them
	for i := 0; i < 150; i++ {
		a.recordPeak(fmt.Sprintf("p%03d", i), 500, now.Add(time.Duration(i)*time.Minute))
	}
	f := a.readLearned()
	if len(f.Profiles) != learnedMaxProfiles || f.Profiles["p149"][day] != 500 {
		t.Errorf("profiles kept: %d (p149 %v)", len(f.Profiles), f.Profiles["p149"])
	}
	// a state dir that cannot be written records nothing and does not panic
	b := &App{State: filepath.Join(t.TempDir(), "gone", "deeper"), VMMiB: 5911}
	b.recordPeak(shopKey, 700, now)
}

func TestRecordPeakConcurrent(t *testing.T) {
	a := newLearnApp(t)
	now := time.Unix(day*86400, 0)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ { // more than the 12 leases a machine admits at once
		wg.Go(func() {
			a.recordPeak("shared", 300+i, now)
			a.recordPeak(fmt.Sprintf("own%02d", i%12), 400+i, now)
		})
	}
	wg.Wait()
	f := a.readLearned()
	if f.Profiles["shared"][day] != 323 {
		t.Errorf("shared kept %v, want 323", f.Profiles["shared"])
	}
	for i := 0; i < 12; i++ {
		if got := f.Profiles[fmt.Sprintf("own%02d", i)][day]; got != 400+i+12 {
			t.Errorf("own%02d = %d, want %d (a lost update)", i, got, 400+i+12)
		}
	}
	// the lock held by somebody else: no write, and no longer than the wait
	old := peakLockWait
	peakLockWait = 250 * time.Millisecond
	defer func() { peakLockWait = old }()
	lk, err := LockFile(filepath.Join(a.State, learnedLockName), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(a.learnedPath())
	start := time.Now()
	a.recordPeak("late", 999, now)
	lk.Unlock()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("waited %s", d)
	}
	if after, _ := os.ReadFile(a.learnedPath()); string(after) != string(before) {
		t.Error("a write without the lock changed the file")
	}
}

func TestLearnedMiBGatesAndBudgetNeverLower(t *testing.T) {
	repo := t.TempDir()
	p := loadJSON(t, repo, `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	base := leaseWeightMiB(p) // 400
	today := time.Now().UTC().Unix() / 86400
	for _, c := range []struct {
		name string
		app  *App
		want int // learned
	}{
		{"on", &App{VMMiB: 5911, MaxLeases: 12}, 721}, // 700 MiB + 3%
		{"ESTOL_MAX", &App{VMMiB: 5911, MaxLeases: 3, MaxFixed: true}, 0},
		{"VM unknown", &App{MaxLeases: 12}, 0},
		{"no state dir", &App{VMMiB: 5911, MaxLeases: 12, State: ""}, 0},
	} {
		if c.app.State == "" && c.name != "no state dir" {
			c.app.State = t.TempDir()
		}
		if c.app.State != "" {
			c.app.recordPeak(shopKey, 700, time.Unix(today*86400, 0))
		}
		if got := c.app.learnedMiB(p); got != c.want {
			t.Errorf("%s: learnedMiB = %d, want %d", c.name, got, c.want)
		}
	}
	// the profile's own name only
	a := newLearnApp(t)
	a.recordPeak(learnKey("other", []string{"pg", "redis"}), 900, time.Now())
	if a.learnedMiB(p) != 0 {
		t.Error("another profile's reading counts")
	}
	// the budget is never below what v0.4.4 charges, for any learned figure, and the refusal loop counts what it should
	for _, learned := range []int{0, base - 1, base, base + 1, 10 * base} {
		a := newLearnApp(t)
		if learned > 0 {
			a.recordPeak(shopKey, learned, time.Now())
		}
		w := a.budgetFor(p, nil)
		if w < leaseWeightWithData(p, nil) {
			t.Errorf("learned %d: budget %d is below the unlearned %d", learned, w, leaseWeightWithData(p, nil))
		}
		var ls []Lease
		n := 0
		for a.refusal(ls, w) == "" {
			ls = append(ls, Lease{Weight: w})
			n++
		}
		if want := defaultMaxFor(a.VMMiB, w); n != want {
			t.Errorf("learned %d (budget %d): %d leases admitted, want %d", learned, w, n, want)
		}
		if n > defaultMaxFor(a.VMMiB, base) {
			t.Errorf("learned %d admitted %d leases, more than the %d of the unlearned budget", learned, n, defaultMaxFor(a.VMMiB, base))
		}
	}
	// a learned figure above the limits of the services is cut to them (pg 768m + redis 128m = 896)
	a = newLearnApp(t)
	a.recordPeak(shopKey, 5000, time.Now())
	if w := a.learnedMiB(p); w != 896 {
		t.Errorf("limits cap: %d, want 896", w)
	}
}

func TestWeightNoteAndLearnedLine(t *testing.T) {
	repo := t.TempDir()
	p := loadJSON(t, repo, `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	a := newLearnApp(t)
	if n := a.weightNote(p); n != "" {
		t.Errorf("nothing learned: note %q", n)
	}
	if l := a.learnedLine(p); !strings.Contains(l, "nothing recorded yet") || !strings.Contains(l, "learned-v1.json") {
		t.Errorf("line: %q", l)
	}
	a.recordPeak(shopKey, 700, time.Now())
	if n := a.weightNote(p); !strings.Contains(n, "learned") {
		t.Errorf("note: %q", n)
	}
	if l := a.learnedLine(p); !strings.Contains(l, "721 MiB") || !strings.Contains(l, "delete it to forget") {
		t.Errorf("line: %q", l)
	}
	a.recordPeak(shopKey, 380, time.Now()) // below the computed 400: the note stays what it was
	q := &App{State: a.State, VMMiB: 5911, MaxLeases: 3, MaxFixed: true}
	if l := q.learnedLine(p); !strings.Contains(l, "off") || !strings.Contains(l, "ESTOL_MAX") {
		t.Errorf("ESTOL_MAX line: %q", l)
	}
	if q.weightNote(p) != "" {
		t.Errorf("ESTOL_MAX: note %q", q.weightNote(p))
	}
}

func TestSweepPoolFilesKeepsLearned(t *testing.T) {
	a := newLearnApp(t)
	a.recordPeak(shopKey, 700, time.Now())
	lk, err := LockFile(filepath.Join(a.State, learnedLockName), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	lk.Unlock()
	old := time.Now().Add(-48 * time.Hour)
	for _, n := range []string{learnedFileName, learnedLockName} {
		os.Chtimes(filepath.Join(a.State, n), old, old)
	}
	a.sweepPoolFiles(time.Now())
	for _, n := range []string{learnedFileName, learnedLockName} {
		if _, err := os.Stat(filepath.Join(a.State, n)); err != nil {
			t.Errorf("%s was swept: %v", n, err)
		}
	}
}

// psRow is one line of `docker ps --format psFmt` of a v2 lease container.
func psRow(id, svc, services, profile, state string) string {
	return psRowOf(id, svc, services, profile, state, time.Now(), 0)
}

// psRowOf is psRow for a lease made at `created` and budgeted `weight` MiB (0: the label says nothing).
func psRowOf(id, svc, services, profile, state string, created time.Time, weight int) string {
	f := make([]string, psFields)
	f[0] = "agentbed-" + id + "-" + svc
	f[9] = state
	f[11], f[12], f[13], f[17] = id, svc, services, profile
	f[14], f[18] = fmt.Sprint(time.Now().Add(time.Hour).Unix()), fmt.Sprint(created.Unix())
	if weight > 0 {
		f[19] = fmt.Sprint(weight)
	}
	return strings.Join(f, "|")
}

// leaseDocker is a `docker` script that answers ps (the psFmt rows, or the names for down), exec of cat memory.peak from a file per
// container (a file hang_<container> makes it sleep first) and rm; every call is logged in calls.log.
func leaseDocker(t *testing.T, rows []string, peaks map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$1" = "--context" ] && shift 2
echo "$*" >> "$FAKE_DOCKER/calls.log"
case "$1" in
info) case "$3" in *NCPU*) echo "27.0|4|${FAKE_MEM:-6191000000}|Test OS" ;; *) echo "27.0|${FAKE_MEM:-6191000000}|engine1" ;; esac; exit 0 ;;
ps) case "$*" in *compose.project*) cat "$FAKE_DOCKER/names.txt" ;; *) cat "$FAKE_DOCKER/ps.txt" ;; esac; exit 0 ;;
exec) [ -e "$FAKE_DOCKER/hang_$2" ] && exec sleep 5; [ -e "$FAKE_DOCKER/peak_$2" ] || exit 1; cat "$FAKE_DOCKER/peak_$2"; exit 0 ;;
rm) exit 0 ;;
esac
exit 1
`
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755))
	must(os.WriteFile(filepath.Join(dir, "ps.txt"), []byte(strings.Join(rows, "\n")+"\n"), 0o600))
	var names []string
	for _, r := range rows {
		names = append(names, strings.SplitN(r, "|", 2)[0]+"||")
	}
	must(os.WriteFile(filepath.Join(dir, "names.txt"), []byte(strings.Join(names, "\n")+"\n"), 0o600))
	for c, v := range peaks {
		must(os.WriteFile(filepath.Join(dir, "peak_"+c), []byte(v+"\n"), 0o600))
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER", dir)
	return dir
}

func callsOf(t *testing.T, dir string) []string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestReleaseReadsThePeakBeforeTheRemoval(t *testing.T) {
	id := "0a1b2c3d"
	rows := []string{psRow(id, "pg", "pg,redis", "shop", "running"), psRow(id, "redis", "pg,redis", "shop", "running")}
	dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "419430400", "agentbed-" + id + "-redis": "3145728"})
	a := newLearnApp(t)
	if err := a.Release(id); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := a.readLearned().Profiles[shopKey]; len(got) != 1 {
		t.Fatalf("recorded %v", got)
	} else {
		for _, v := range got {
			if v != 403 {
				t.Errorf("recorded %d MiB, want 403", v)
			}
		}
	}
	calls := callsOf(t, dir)
	execs, rm := 0, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "exec ") {
			execs++
			if c != "exec agentbed-"+id+"-pg cat "+peakFile && c != "exec agentbed-"+id+"-redis cat "+peakFile {
				t.Errorf("exec argv: %q", c)
			}
			if rm >= 0 {
				t.Errorf("an exec after the removal: %q", c)
			}
		}
		if strings.HasPrefix(c, "rm -f -v") {
			rm = i
		}
	}
	if execs != 2 || rm < 0 {
		t.Errorf("execs %d, rm at %d in %v", execs, rm, calls)
	}
	// Down alone never reads a thing
	dir = leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "419430400"})
	if err := a.Down(id); err != nil {
		t.Fatal(err)
	}
	for _, c := range callsOf(t, dir) {
		if strings.HasPrefix(c, "exec ") {
			t.Errorf("Down read a peak: %q", c)
		}
	}
}

func TestReleaseWhenTheReadFails(t *testing.T) {
	id := "0a1b2c3d"
	// a paused service is not read; one that has no cat (exit 1) leaves the other; a hung exec returns at the timeout and the lease is still removed
	rows := []string{psRow(id, "pg", "pg,redis,kafka", "shop", "running"), psRow(id, "redis", "pg,redis,kafka", "shop", "running"), psRow(id, "kafka", "pg,redis,kafka", "shop", "paused")}
	dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600", "agentbed-" + id + "-kafka": "999999999"})
	os.WriteFile(filepath.Join(dir, "hang_agentbed-"+id+"-redis"), nil, 0o600)
	old := peakExecTimeout
	peakExecTimeout = 300 * time.Millisecond
	defer func() { peakExecTimeout = old }()
	a := newLearnApp(t)
	start := time.Now()
	if err := a.Release(id); err != nil {
		t.Fatalf("release: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("a hung exec held the release for %s", d)
	}
	got := a.readLearned().Profiles[learnKey("shop", []string{"pg", "redis", "kafka"})]
	if len(got) != 1 {
		t.Fatalf("a reading was recorded for %d days, want 1: %v", len(got), got)
	}
	for _, v := range got {
		if v != 100 {
			t.Errorf("recorded %d, want 100 (pg alone)", v)
		}
	}
	rm, kafka := false, false
	for _, c := range callsOf(t, dir) {
		rm = rm || strings.HasPrefix(c, "rm -f -v")
		kafka = kafka || strings.HasPrefix(c, "exec agentbed-"+id+"-kafka")
	}
	if !rm || kafka {
		t.Errorf("rm %v, exec of the paused service %v", rm, kafka)
	}
	// nothing readable, no state dir, ESTOL_MAX, a bad lease id, a lease with a bad profile label: no file, the removal still runs
	for name, app := range map[string]*App{"ESTOL_MAX": {State: t.TempDir(), VMMiB: 5911, MaxLeases: 3, MaxFixed: true}, "no state": {VMMiB: 5911, MaxLeases: 12}, "VM unknown": {State: t.TempDir(), MaxLeases: 12}} {
		dir = leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600"})
		if err := app.Release(id); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		rm := false
		for _, c := range callsOf(t, dir) {
			if strings.HasPrefix(c, "exec ") {
				t.Errorf("%s: an exec: %q", name, c)
			}
			rm = rm || strings.HasPrefix(c, "rm -f -v")
		}
		if !rm {
			t.Errorf("%s: the lease was not removed", name)
		}
		if app.State != "" {
			if _, err := os.Stat(filepath.Join(app.State, learnedFileName)); err == nil {
				t.Errorf("%s: a file was written", name)
			}
		}
	}
	bad := []string{psRow(id, "pg", "pg", "Bad Name!", "running")}
	dir = leaseDocker(t, bad, map[string]string{"agentbed-" + id + "-pg": "104857600"})
	b := newLearnApp(t)
	b.learnPeak(id, time.Now().Add(peakBudget))
	b.learnPeak("not-an-id", time.Now().Add(peakBudget))
	if _, err := os.Stat(b.learnedPath()); err == nil {
		t.Error("a bad profile label or id was recorded")
	}
	for _, c := range callsOf(t, dir) {
		if strings.HasPrefix(c, "exec ") {
			t.Errorf("exec for a bad label: %q", c)
		}
	}
}

func TestLearnedKeysSeparateServices(t *testing.T) {
	a := newLearnApp(t)
	repo := t.TempDir()
	both := loadJSON(t, repo, `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	one := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"redis":{"kind":"redis","memory":"1g"}}}`)
	a.recordPeak(shopKey, 700, time.Now())
	if a.learnedMiB(both) != 721 {
		t.Errorf("the profile that was read: %d, want 721", a.learnedMiB(both))
	}
	if w := a.learnedMiB(one); w != 0 {
		t.Errorf("another profile of the same name with other services shares the reading: %d", w)
	}
	if learnKey("shop", []string{"redis", "pg"}) != shopKey {
		t.Errorf("the order of the services must not matter: %q", learnKey("shop", []string{"redis", "pg"}))
	}
}

func TestReleaseReadsOnlyLeasesOfTheLastDay(t *testing.T) {
	id := "0a1b2c3d"
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{2 * time.Hour, true}, {23 * time.Hour, true}, {25 * time.Hour, false}, {7 * 24 * time.Hour, false}} {
		rows := []string{psRowOf(id, "pg", "pg,redis", "shop", "running", time.Now().Add(-c.age), 0)}
		dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600"})
		a := newLearnApp(t)
		if err := a.Release(id); err != nil {
			t.Fatal(err)
		}
		got := len(a.readLearned().Profiles[shopKey]) > 0
		execs := 0
		for _, l := range callsOf(t, dir) {
			if strings.HasPrefix(l, "exec ") {
				execs++
			}
		}
		if got != c.want || (execs > 0) != c.want {
			t.Errorf("lease of %s: recorded %v, %d execs, want recorded %v", c.age, got, execs, c.want)
		}
	}
}

func TestReleaseUntilBoundsTheReading(t *testing.T) {
	id := "0a1b2c3d"
	rows := []string{psRow(id, "pg", "pg,redis", "shop", "running"), psRow(id, "redis", "pg,redis", "shop", "running")}
	dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600", "agentbed-" + id + "-redis": "104857600"})
	for _, svc := range []string{"pg", "redis"} {
		os.WriteFile(filepath.Join(dir, "hang_agentbed-"+id+"-"+svc), nil, 0o600)
	}
	a := newLearnApp(t)
	start := time.Now()
	if err := a.ReleaseUntil(id, time.Now().Add(400*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("two hung execs held the release for %s with a limit of 400 ms", d)
	}
	// a limit that has passed reads nothing, and the lease is still removed
	dir = leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600"})
	if err := a.ReleaseUntil(id, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	rm := false
	for _, c := range callsOf(t, dir) {
		if strings.HasPrefix(c, "exec ") || strings.Contains(c, "agentbed.role") { // the exec, or the ps of the reading (Down's own ps asks for names only)
			t.Errorf("a docker call for the reading after the limit: %q", c)
		}
		rm = rm || strings.HasPrefix(c, "rm -f -v")
	}
	if !rm {
		t.Error("the lease was not removed")
	}
}

// A lease that waits for room is charged what the budget says when it is admitted, not what it said when it began to wait: the lease that
// ended and made room may have taught the budget a larger figure.
func TestAdmitAsksTheWeightAgain(t *testing.T) {
	// one running lease of 5000 MiB: a lease of 5300 does not fit the 5311 there are, one of 200 does
	leaseDocker(t, []string{psRowOf("0a1b2c3d", "pg", "pg", "other", "running", time.Now(), 5000)}, nil)
	a := &App{D: Docker{}, State: t.TempDir(), VMMiB: 6000 + vmReserveMiB - 689, MaxLeases: maxAutoLeases, Log: io.Discard}
	asked := 0
	weightOf := func() int {
		asked++
		if asked == 1 {
			return 5300
		}
		return 200
	}
	lk, _, _, weight, err := a.admit(weightOf, 10*time.Second, false)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	lk.Unlock()
	if asked != 2 || weight != 200 {
		t.Errorf("asked %d times, admitted at %d MiB, want 2 and 200", asked, weight)
	}
}

// ---- what the review of the first commit found missing

func TestLearnedConstantsAreTheDocumentedOnes(t *testing.T) {
	if learnedDays != 21 || learnedMarginPct != 3 {
		t.Errorf("the docs say 21 days and 3%%: %d, %d", learnedDays, learnedMarginPct)
	}
}

func TestBudgetForRaisesAndKeepsTheDataWeight(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	a := newLearnApp(t)
	if w := a.budgetFor(p, nil); w != 400 {
		t.Errorf("nothing learned: %d", w)
	}
	a.recordPeak(shopKey, 700, time.Now())
	if w := a.budgetFor(p, nil); w != 721 {
		t.Errorf("700 learned: budgetFor %d, want 721", w)
	}
	q := p
	q.WeightMiB = 800
	if w := a.budgetFor(q, nil); w != 800 {
		t.Errorf("declared 800 beats learned 721: %d", w)
	}
	// the documented example: on a VM with 5300 MiB to budget, 7 leases at 721 and 12 at 400
	b := &App{VMMiB: 5900, MaxLeases: 12}
	count := func(w int) (n int) {
		var ls []Lease
		for b.refusal(ls, w) == "" {
			ls = append(ls, Lease{Weight: w})
			n++
		}
		return
	}
	if m, k := count(721), count(400); m != 7 || k != 12 {
		t.Errorf("721 admits %d (want 7), 400 admits %d (want 12)", m, k)
	}
	// the data weight of a snapshot service stays: pg 768m with 500 MiB of data weighs 756
	only := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"}}}`)
	data := map[string]int{"pg": 500}
	c := newLearnApp(t)
	if w, want := c.budgetFor(only, data), leaseWeightWithData(only, data); w != want || w <= 400 {
		t.Fatalf("no reading: budgetFor %d, leaseWeightWithData %d", w, want)
	}
	c.recordPeak("shop#pg", 700, time.Now()) // 721 is below 756
	if w := c.budgetFor(only, data); w != 756 {
		t.Errorf("a reading below the data weight must not lower it: %d, want 756", w)
	}
	c.recordPeak("shop#pg", 760, time.Now()) // 783, cut to the 768 of the limits, above 756
	if w := c.budgetFor(only, data); w != 768 {
		t.Errorf("a reading above the data weight: %d, want 768", w)
	}
}

func TestHostileValuesAndTheRealClockWindow(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	a := newLearnApp(t)
	today := time.Now().UTC().Unix() / 86400
	os.WriteFile(a.learnedPath(), []byte(fmt.Sprintf(`{"profiles":{%q:{"%d":999999}}}`, shopKey, today)), 0o600)
	if w := a.learnedMiB(p); w != 0 {
		t.Errorf("a reading of 999999 MiB counted: %d", w)
	}
	for _, c := range []struct{ age, want int }{{0, 721}, {19, 721}, {20, 721}, {21, 0}, {22, 0}} {
		b := newLearnApp(t)
		b.recordPeak(shopKey, 700, time.Now().Add(-time.Duration(c.age)*24*time.Hour))
		if w := b.learnedMiB(p); w != c.want {
			t.Errorf("a reading %d days old: learnedMiB %d, want %d", c.age, w, c.want)
		}
	}
	// the day is the UTC day, whatever zone the machine is in
	old := time.Local
	time.Local = time.FixedZone("far east", 14*3600)
	defer func() { time.Local = old }()
	c := newLearnApp(t)
	at := time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC) // 13:00 on 1 January in the zone above
	c.recordPeak(shopKey, 700, at)
	if got := c.readLearned().Profiles[shopKey]; len(got) != 1 || got[at.Unix()/86400] != 700 {
		t.Errorf("the reading is not under the UTC day: %v", got)
	}
	// day arithmetic at the edges: a day dated one ahead counts (clock skew), two ahead does not
	days := map[int64]int{day + 1: 700}
	if learnedWeight(days, day, 0) != 721 {
		t.Error("a reading dated one day ahead must count")
	}
	if learnedWeight(map[int64]int{day + 2: 700}, day, 0) != 0 {
		t.Error("a reading dated two days ahead must not count")
	}
}

func TestOtherStatesAndAServiceThatLostItsContainer(t *testing.T) {
	id := "0a1b2c3d"
	// es is in the services label but its container is gone; redis exited, kafka restarts: only pg is read
	rows := []string{psRow(id, "pg", "pg,redis,kafka,es", "shop", "running"), psRow(id, "redis", "pg,redis,kafka,es", "shop", "exited"), psRow(id, "kafka", "pg,redis,kafka,es", "shop", "restarting")}
	dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600", "agentbed-" + id + "-redis": "104857600", "agentbed-" + id + "-kafka": "104857600"})
	a := newLearnApp(t)
	a.learnPeak(id, time.Now().Add(peakBudget))
	got := a.readLearned().Profiles[learnKey("shop", []string{"pg", "redis", "kafka", "es"})]
	if len(got) != 1 {
		t.Fatalf("recorded %v, want one day", got)
	}
	for _, v := range got {
		if v != 100 {
			t.Errorf("recorded %d, want 100 (pg only)", v)
		}
	}
	for _, c := range callsOf(t, dir) {
		if strings.HasPrefix(c, "exec ") && !strings.Contains(c, "-pg ") {
			t.Errorf("an exec of a service that is not running: %q", c)
		}
	}
	l := Lease{ID: id, Want: []string{"pg", "gone"}, Svc: map[string]*SvcState{"pg": {State: "running"}, "ex": {State: "exited"}}}
	if mib, ok := peakMiB(l, func(string) (string, error) { return "1048576", nil }); !ok || mib != 1 {
		t.Errorf("a service in the label with no container: %d %v", mib, ok)
	}
	l.Want, l.Svc = []string{"ex"}, map[string]*SvcState{"ex": {State: "exited"}}
	if _, ok := peakMiB(l, func(string) (string, error) { return "1048576", nil }); ok {
		t.Error("an exited service has no reading")
	}
}

func TestLongAndLegacyLabelsAreNotRead(t *testing.T) {
	id := "0a1b2c3d"
	a := newLearnApp(t)
	for name, row := range map[string]string{
		"41 characters": psRow(id, "pg", "pg", strings.Repeat("a", 41), "running"),
		// a lease of a version before services: containers named by role, the label agentbed.lease
		"legacy": func() string {
			f := make([]string, psFields)
			f[0], f[1], f[2], f[3], f[6], f[7], f[9] = "agentbed-"+id+"-pg", "pg", id, fmt.Sprint(time.Now().Add(time.Hour).Unix()), "shop", fmt.Sprint(time.Now().Unix()), "running"
			return strings.Join(f, "|")
		}(),
	} {
		dir := leaseDocker(t, []string{row}, map[string]string{"agentbed-" + id + "-pg": "104857600"})
		a.learnPeak(id, time.Now().Add(peakBudget))
		if _, err := os.Stat(a.learnedPath()); err == nil {
			t.Errorf("%s: a reading was recorded", name)
		}
		for _, c := range callsOf(t, dir) {
			if strings.HasPrefix(c, "exec ") {
				t.Errorf("%s: an exec: %q", name, c)
			}
		}
	}
}

func TestARepeatReadingDoesNotWaitForTheLock(t *testing.T) {
	a := newLearnApp(t)
	now := time.Unix(day*86400, 0)
	a.recordPeak(shopKey, 700, now)
	lk, err := LockFile(filepath.Join(a.State, learnedLockName), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	old := peakLockWait
	peakLockWait = 400 * time.Millisecond
	defer func() { peakLockWait = old }()
	start := time.Now()
	a.recordPeak(shopKey, 700, now)
	a.recordPeak(shopKey, 100, now)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("a reading that is not a new largest waited for the lock: %s", d)
	}
}

func TestTheServicesAreReadInParallel(t *testing.T) {
	id := "0a1b2c3d"
	rows := []string{psRow(id, "pg", "pg,redis", "shop", "running"), psRow(id, "redis", "pg,redis", "shop", "running")}
	dir := leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-pg": "104857600", "agentbed-" + id + "-redis": "104857600"})
	for _, svc := range []string{"pg", "redis"} {
		os.WriteFile(filepath.Join(dir, "hang_agentbed-"+id+"-"+svc), nil, 0o600)
	}
	old := peakExecTimeout
	peakExecTimeout = 500 * time.Millisecond
	defer func() { peakExecTimeout = old }()
	a := newLearnApp(t)
	start := time.Now()
	a.learnPeak(id, time.Now().Add(peakBudget))
	if d := time.Since(start); d > 900*time.Millisecond { // one timeout and the ps, not two timeouts
		t.Errorf("two hung execs took %s with a timeout of 500 ms each: read one after the other", d)
	}
}

func TestEvictionOrderAndTheSweepOfOtherProfiles(t *testing.T) {
	a := newLearnApp(t)
	for i := 0; i < learnedMaxProfiles; i++ { // oldest first: ten profiles on each of ten days
		a.recordPeak(fmt.Sprintf("old%03d#pg", i), 500, time.Unix((day-14+int64(i/10))*86400, 0))
	}
	a.recordPeak("fresh#pg", 500, time.Unix(day*86400, 0))
	f := a.readLearned()
	if len(f.Profiles) != learnedMaxProfiles {
		t.Fatalf("%d profiles kept", len(f.Profiles))
	}
	if _, ok := f.Profiles["fresh#pg"]; !ok {
		t.Error("the profile just written was evicted")
	}
	stalest, newest := 0, 0
	for _, ds := range f.Profiles {
		for d := range ds {
			if d == day-14 {
				stalest++
			}
			if d == day-5 {
				newest++
			}
		}
	}
	if stalest != 9 || newest != 10 {
		t.Errorf("one of the ten stalest must go: stalest left %d (want 9), newest left %d (want 10)", stalest, newest)
	}
	// a profile with no day in the window is dropped when another is written; one dated ahead (a clock that was set back) is not
	b := newLearnApp(t)
	b.recordPeak("stale#pg", 500, time.Unix((day-30)*86400, 0))
	b.recordPeak("ahead#pg", 500, time.Unix((day+3)*86400, 0))
	b.recordPeak("shop#pg", 500, time.Unix(day*86400, 0))
	g := b.readLearned()
	if _, ok := g.Profiles["stale#pg"]; ok {
		t.Error("a profile with no day in the window stayed in the file")
	}
	if _, ok := g.Profiles["ahead#pg"]; !ok {
		t.Error("a write wiped a profile whose reading is dated ahead")
	}
}

func TestAFileThatIsLargeOrNotARegularFile(t *testing.T) {
	a := newLearnApp(t)
	pad := strings.Repeat(" ", learnedMaxBytes)
	body := fmt.Sprintf(`{"profiles":{%q:{"%d":700}}}%s`, shopKey, time.Now().UTC().Unix()/86400, pad)
	os.WriteFile(a.learnedPath(), []byte(body), 0o600)
	if f := a.readLearned(); f.Profiles != nil {
		t.Errorf("a valid file of %d bytes was read: %v", len(body), f)
	}
	os.Remove(a.learnedPath())
	if err := syscall.Mkfifo(a.learnedPath(), 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan learnedFile, 1)
	go func() { done <- a.readLearned() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readLearned blocks on a fifo")
	}
}

func TestWeightNoteBoundaries(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	for _, c := range []struct {
		read, declared int
		want           string // a part of the note, "" for none
	}{{380, 0, ""}, {388, 0, ""}, {389, 0, "learned"}, {700, 800, "declared"}, {900, 800, "learned"}} {
		a := newLearnApp(t)
		a.recordPeak(shopKey, c.read, time.Now())
		q := p
		q.WeightMiB = c.declared
		n := a.weightNote(q)
		if (c.want == "" && n != "") || !strings.Contains(n, c.want) {
			t.Errorf("read %d, declared %d: note %q, want %q", c.read, c.declared, n, c.want)
		}
	}
}

func TestPoolKeyIgnoresTheLearnedWeight(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	a := newLearnApp(t)
	k1 := a.poolKey(p, nil, nil)
	a.recordPeak(shopKey, 700, time.Now())
	if k2 := a.poolKey(p, nil, nil); k1 != k2 {
		t.Error("the pool key changed when a reading was recorded: the warm leases would be orphaned")
	}
}

// estol down reads a lease before it removes it, also through the command (several ids and --all share one limit for the reading).
func TestDownCommandReadsBeforeRemoving(t *testing.T) {
	id := "0a1b2c3d"
	dir := leaseDocker(t, []string{psRow(id, "pg", "pg", "shop", "running")}, map[string]string{"agentbed-" + id + "-pg": "157286400"})
	state := t.TempDir()
	t.Setenv("ESTOL_STATE", state)
	t.Setenv("ESTOL_CONFIG", write(t, t.TempDir(), "off.json", "{}"))
	for _, v := range []string{"ESTOL_CONTEXT", "ESTOL_DOCKER_HOST", "AGENTBED_CONTEXT", "AGENTBED_DOCKER_HOST", "DOCKER_HOST", "ESTOL_MAX", "AGENTBED_MAX"} {
		t.Setenv(v, "")
	}
	var rc int
	captureStdout(t, func() { rc = cmdDown([]string{id}) })
	if rc != 0 {
		t.Fatalf("estol down rc %d", rc)
	}
	a := &App{State: state}
	got := a.readLearned().Profiles[learnKey("shop", []string{"pg"})]
	if len(got) != 1 {
		t.Fatalf("recorded %v", got)
	}
	for _, v := range got {
		if v != 150 {
			t.Errorf("recorded %d, want 150", v)
		}
	}
	exec, rm := -1, -1
	for i, c := range callsOf(t, dir) {
		if strings.HasPrefix(c, "exec ") {
			exec = i
		}
		if strings.HasPrefix(c, "rm -f -v") {
			rm = i
		}
	}
	if exec < 0 || rm < 0 || exec > rm {
		t.Errorf("the exec must come before the removal: exec at %d, rm at %d", exec, rm)
	}
}

// doctor prints what was learned for the profile, and the figure the lease is budgeted at.
func TestDoctorPrintsTheLearnedWeight(t *testing.T) {
	fakeDocker(t)
	state := t.TempDir()
	t.Setenv("ESTOL_STATE", state)
	t.Setenv("ESTOL_CONFIG", write(t, t.TempDir(), "off.json", "{}"))
	for _, v := range []string{"ESTOL_CONTEXT", "ESTOL_DOCKER_HOST", "AGENTBED_CONTEXT", "AGENTBED_DOCKER_HOST", "DOCKER_HOST", "ESTOL_MAX", "AGENTBED_MAX"} {
		t.Setenv(v, "")
	}
	repo := t.TempDir()
	prof := write(t, repo, "p.json", `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	run := func() string {
		var rc int
		out := captureStdout(t, func() { rc = cmdDoctor([]string{"--profile", prof}) })
		if rc != 0 {
			t.Fatalf("doctor rc %d:\n%s", rc, out)
		}
		return out
	}
	if out := run(); !strings.Contains(out, "learned weight: nothing recorded yet") || strings.Contains(out, "(learned from earlier") {
		t.Errorf("nothing learned:\n%s", out)
	}
	(&App{State: state, VMMiB: 5911}).recordPeak(shopKey, 700, time.Now())
	out := run()
	for _, w := range []string{"learned weight: 721 MiB", "budgeted at least 721 MiB (learned from earlier leases of this profile): up to 7 of them fit this VM"} {
		if !strings.Contains(out, w) {
			t.Errorf("want %q in:\n%s", w, out)
		}
	}
	t.Setenv("ESTOL_MAX", "11")
	if out := run(); !strings.Contains(out, "learned weight: off") || strings.Contains(out, "(learned from earlier") {
		t.Errorf("ESTOL_MAX:\n%s", out)
	}
}

// A pool fill asks for room at the weight the profile has when the member is made, so a reading that arrives during the fill counts.
func TestPoolRoomUsesTheLearnedWeight(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"},"redis":{"kind":"redis"}}}`)
	a := newLearnApp(t)
	a.VMMiB, a.MaxLeases = 5900, 12
	var held []Lease
	for i := 0; i < 6; i++ {
		held = append(held, Lease{Weight: 700})
	}
	// the member made and one more lease of the profile must fit with the 6 that are there: 4200 + 2*400 = 5000 of 5300 MiB
	if why := a.poolRoom(p, nil, held); why != "" {
		t.Fatalf("before a reading the member fits: %s", why)
	}
	a.recordPeak(shopKey, 700, time.Now()) // 721: 4200 + 2*721 = 5642 of 5300 MiB
	if why := a.poolRoom(p, nil, held); why == "" || !strings.Contains(why, "721") {
		t.Errorf("a reading that arrived must count for the next member: %q", why)
	}
}

// doctor says why there is no learned figure when the VM's memory is unknown, as it does under ESTOL_MAX.
func TestLearnedLineWhenTheVMIsUnknown(t *testing.T) {
	p := loadJSON(t, t.TempDir(), `{"name":"shop","services":{"pg":{"kind":"postgres"}}}`)
	a := &App{State: t.TempDir()}
	if got := a.learnedLine(p); !strings.Contains(got, "off") || !strings.Contains(got, "unknown") {
		t.Errorf("VM memory unknown: %q", got)
	}
}

// The readings of a compose lease are kept under the services that run (its Want leaves out a job, a service that is "once"), so the figure
// is looked up under the same names: a profile with a job must not look for a key that no lease writes.
func TestLearnedMiBLeavesOutTheJobsOfACompose(t *testing.T) {
	p := Profile{Name: "shop", Svcs: []Svc{{Name: "web", Memory: "512m"}, {Name: "db", Memory: "512m"}, {Name: "migrate", Memory: "64m", once: true}}}
	a := newLearnApp(t)
	a.recordPeak(learnKey("shop", []string{"web", "db"}), 700, time.Now()) // what Release writes for a lease whose Want is web, db
	if w := a.learnedMiB(p); w != 721 {
		t.Errorf("a profile with a job: learnedMiB %d, want 721", w)
	}
	if w := a.budgetFor(p, nil); w != 721 {
		t.Errorf("a profile with a job: budgetFor %d, want 721", w)
	}
	a.recordPeak(learnKey("shop", []string{"web", "db"}), 1000, time.Now())
	if w := a.learnedMiB(p); w != 1030 { // the cap counts the job's 64m limit too (1088, not 1024), as leaseWeightByLimits does
		t.Errorf("a reading of 1000: learnedMiB %d, want 1030", w)
	}
}

// The two halves meet: a lease whose services label leaves the job out is read when it ends, and learnedMiB finds that reading for the
// profile that has the job.
func TestLearnedMiBFindsWhatAComposeLeaseWithAJobWrote(t *testing.T) {
	id := "0a1b2c3d"
	rows := []string{psRow(id, "web", "web,db", "shop", "running"), psRow(id, "db", "web,db", "shop", "running"), psRow(id, "migrate", "web,db", "shop", "exited")}
	leaseDocker(t, rows, map[string]string{"agentbed-" + id + "-web": "367001600", "agentbed-" + id + "-db": "367001600"}) // 350 MiB each
	a := newLearnApp(t)
	if err := a.Release(id); err != nil {
		t.Fatalf("release: %v", err)
	}
	p := Profile{Name: "shop", Svcs: []Svc{{Name: "web", Memory: "512m"}, {Name: "db", Memory: "512m"}, {Name: "migrate", Memory: "64m", once: true}}}
	if w := a.learnedMiB(p); w != 721 {
		t.Errorf("learnedMiB %d after a lease with a job was read, want 721 (700 + 3%%); file %v", w, a.readLearned().Profiles)
	}
}
