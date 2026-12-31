package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"
	"unsafe"
)

const usageText = `estol (Catalan for a fleet, said es-TOL): isolated Postgres, MySQL, Redis and other containers plus ports per agent, for parallel e2e tests.

  estol run  [flags] -- COMMAND ARGS   lease, run the command with the lease's env, release (exit code = the command's)
  estol up   [flags]                   create a lease, print env (--json for JSON); release with 'down' or let the TTL do it
  estol down ID... | --all             remove leases
  estol ls                             list leases
  estol gc                             remove expired or orphaned leases, prune old golden images
  estol pool fill|drain [flags]        keep warm, paused leases of the profile that up and run take instead of starting one
  estol golden [flags]                 build (or find) the golden image for the profile
  estol reset [flags] ID [SERVICE...]  put a lease's services with a golden image back to it, on the same ports; changed key_paths files are loaded first
  estol doctor                         check docker, the VM size, the images and the golden images
  estol check [--profile FILE]         read the profile without a docker daemon: services, placeholders, the env a lease would get
  estol version                        print the version (also -v, --version)

Common flags: --profile FILE (default: .estol.json, else .agentbed.json, found upwards)
  --context DOCKER_CONTEXT (env ESTOL_CONTEXT) or --host unix://SOCKET (env ESTOL_DOCKER_HOST); neither: docker_host
  of the config file (ESTOL_CONFIG, else ~/.config/estol/config.json or ~/.config/agentbed/config.json), else the current docker context
Env: ESTOL_MAX (max number of leases; default: as many as the docker VM memory holds, by the memory limits of their services, at most 12), ESTOL_STATE (lock dir). Exit 125 = estol itself failed.
Every ESTOL_* name is also read, and every variable given to a command is also set, under its old name AGENTBED_*.
`

type common struct {
	profile, context, host string
}

func addCommon(fs *flag.FlagSet) *common {
	c := &common{}
	fs.StringVar(&c.profile, "profile", "", "profile file")
	fs.StringVar(&c.context, "context", "", "docker context (env ESTOL_CONTEXT)")
	fs.StringVar(&c.host, "host", "", "docker daemon address, unix://PATH or tcp://127.0.0.1:PORT (env ESTOL_DOCKER_HOST; default: docker_host of the config file, else the current docker context)")
	return c
}

func (c *common) app(log io.Writer) (*App, error) {
	st, err := StateDir()
	if err != nil {
		return nil, err
	}
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	envCtx, envHost := daemonFromEnv()
	dctx, host, err := resolveDaemon(c.context, c.host, envCtx, envHost, cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	inherited, err := inheritedHost(dctx, host)
	if err != nil {
		return nil, err
	}
	a := &App{D: Docker{Context: dctx, Host: host, Inherited: inherited}, State: st, Log: log}
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, fmt.Errorf("docker CLI not found on PATH: install Docker Engine, Docker Desktop, colima or OrbStack")
	}
	info, err := a.D.Run(30*time.Second, "info", "--format", "{{.ServerVersion}}|{{.MemTotal}}|{{.ID}}")
	if err != nil {
		hint := ""
		if cfg.StartHint != "" && host != "" && host == cfg.DockerHost { // only for the daemon the config describes
			hint = "\n  " + cfg.StartHint
		}
		return nil, fmt.Errorf("cannot reach docker (%s): %v%s", a.D.Where(), err, hint)
	}
	vm, engine, asked, err := parseInfo(info)
	if err != nil {
		return nil, fmt.Errorf("unexpected answer of docker info (%s): %v", a.D.Where(), err)
	}
	a.VMMiB, a.engineID, a.engineAsked = vm, engine, asked
	if v := Env("MAX"); v != "" {
		if a.MaxLeases = atoi(v); a.MaxLeases < 1 {
			return nil, fmt.Errorf("ESTOL_MAX (or AGENTBED_MAX) must be a positive number")
		}
		a.MaxFixed = true
	} else {
		// no explicit limit: the leases' budgets must fit the docker VM's memory (see refusal), so ten agents cannot
		// overcommit a small VM
		a.MaxLeases = maxAutoLeases
		if a.VMMiB == 0 {
			a.MaxLeases = 1
		}
		a.MaxNote = fmt.Sprintf("; the limit was sized from the docker VM's %d MiB, set ESTOL_MAX to change it", a.VMMiB)
	}
	return a, nil
}

const (
	leaseBudgetMiB = 400 // between the measured average (about 250 with ten at once) and the heaviest single lease (about 470)
	vmReserveMiB   = 600
	maxAutoLeases  = 12    // without ESTOL_MAX, however much memory there is
	maxWeightMiB   = 65536 // weight_mib: 64 GiB, more than any VM this runs on; a typo like 1000000 is refused
)

// leaseWeightMiB is what one lease of the profile is budgeted: leaseWeightByLimits, or the weight_mib the profile declares
// when that is more. A declared weight is a floor the profile's owner states (a suite that holds more than the default
// budget); it is not measured, and ESTOL_MAX switches it off with the rest of the memory budget.
func leaseWeightMiB(p Profile) int {
	return max(leaseWeightByLimits(p), p.WeightMiB)
}

// leaseWeightByLimits is leaseBudgetMiB (measured on a Postgres of 768m and a Redis of 128m, 896 MiB of limits) scaled by the
// memory limits of the profile's services, never below that.
func leaseWeightByLimits(p Profile) int {
	sum := 0
	for _, s := range p.Svcs {
		sum += memoryMiB(s.Memory)
	}
	return max(leaseBudgetMiB, sum*leaseBudgetMiB/896)
}

// declaredNote says that the figure doctor and check print is the one the profile declares, not the one computed from the
// limits: "" when it is not.
func declaredNote(p Profile) string {
	if p.WeightMiB > leaseWeightByLimits(p) {
		return " (declared by weight_mib in the profile)"
	}
	return ""
}

// snapshotProcessShare: the process of a snapshot service holds up to 1/3 of its memory limit besides its data. Measured as
// the memory of a paused warm lease minus the data of its golden image (docs/benchmarks.md): Kafka 286 of 1024 MiB, MySQL
// 158 of 512, MongoDB 65 of 1024, Postgres 20 of 768 (the share of MySQL at 1024 MiB is 160).
const snapshotProcessShare = 3

// leaseWeightWithData is what one lease is budgeted when the golden image of each snapshot service says how much data it
// holds (dataMiB, by service name): the data is on a tmpfs, so it is in the VM's memory for as long as the lease lives, and
// the budget by memory limit alone does not see it (MySQL with 700 MiB of data held 861 MiB against a budget of 457). Each
// snapshot service needs a third of its memory limit plus its data, at most its limit (the tmpfs is inside it); every other
// service needs its share of the budget by limit; the lease is budgeted the larger of the sum and leaseWeightMiB (the budget by limit, or the weight_mib the profile declares when that is more). A
// snapshot service that has no entry (its image is from v0.3.0, which wrote no label) counts by limit only, so a lease of a
// profile without snapshots, or of the old images, weighs what it always did.
func leaseWeightWithData(p Profile, dataMiB map[string]int) int {
	snap := map[string]bool{}
	for _, s := range p.snapshotSvcs() {
		snap[s.Name] = true
	}
	need := 0
	for _, s := range p.Svcs {
		m := memoryMiB(s.Memory)
		if d, ok := dataMiB[s.Name]; ok && snap[s.Name] {
			need += min(m, m/snapshotProcessShare+d)
		} else {
			need += m * leaseBudgetMiB / 896
		}
	}
	return max(leaseWeightMiB(p), need)
}

// atLeast is "at least " for a profile with snapshot services: the data of their golden images is not known before they exist,
// and a lease is budgeted more when it holds a lot (leaseWeightWithData).
func atLeast(p Profile) string {
	if len(p.snapshotSvcs()) > 0 {
		return "at least "
	}
	return ""
}

// dataLabel reads the value of the label agentbed.data_mib: the MiB, or false when it is missing, not a number or negative.
func dataLabel(v string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	return n, err == nil && n >= 0
}

// goldenLabel reads the data label of one golden image: the MiB it says, ok false when it says nothing (no label, or one that
// is not a number), err when docker could not be asked.
func (a *App) goldenLabel(tag string) (mib int, ok bool, err error) {
	v, err := a.D.Run(30*time.Second, "image", "inspect", "--format", `{{index .Config.Labels "`+lDataMiB+`"}}`, tag)
	if err != nil {
		return 0, false, err
	}
	mib, ok = dataLabel(v)
	return mib, ok, nil
}

// goldenDataMiB reads the data size each golden image of the profile says it holds; a service whose image says nothing, or
// cannot be read, has no entry (and a lease of it is budgeted by its limit alone). It says nothing about that: up, run and
// pool fill call it for every lease, and a line there, with a docker rmi to run, reached whoever runs the tests (an agent
// among them) on every call. That is for the machine's owner, and doctor says it (printGolden).
func (a *App) goldenDataMiB(p Profile, golden map[string]string) map[string]int {
	out := map[string]int{}
	for _, s := range p.snapshotSvcs() {
		if n, ok, err := a.goldenLabel(golden[s.Name]); err == nil && ok {
			out[s.Name] = n
		}
	}
	return out
}

// printGolden is the part of doctor about the golden images of the profile, one entry per snapshot service in name order (two lines
// for an image without a label): not built yet, built with the size of its data, built without one, or not readable. It builds and removes nothing; the commands
// it names are for the machine's owner to run, and name this daemon and the flags doctor was given (goldenCmd).
func (a *App) printGolden(w io.Writer, p Profile, repo, goldenCmd string) {
	tags, _, err := a.goldenTags(p, repo)
	if err != nil {
		for _, s := range p.snapshotSvcs() {
			if !a.D.ImageExists(s.Image) {
				return // the base image is missing: doctor says so in the line of the service
			}
		}
		fmt.Fprintf(w, "  golden   cannot work out the tags of the golden images: %q\n", err.Error()) // quoted: the text holds profile content
		return
	}
	for _, n := range slices.Sorted(maps.Keys(tags)) {
		tag := tags[n]
		if !a.D.ImageExists(tag) {
			fmt.Fprintf(w, "  golden   %-8s not built yet: the first run of this profile builds it (%s)\n", n, tag)
			continue
		}
		mib, ok, err := a.goldenLabel(tag)
		switch {
		case err != nil:
			fmt.Fprintf(w, "  golden   %-8s %s: cannot read its data label: %v\n", n, tag, err)
		case ok:
			fmt.Fprintf(w, "  golden   %-8s %s, %d MiB of data\n", n, tag, mib)
		default:
			fmt.Fprintf(w, "  golden   %-8s %s says nothing about its data (no usable agentbed.data_mib label: built by estol v0.3.0 or earlier, or by a build that could not read the size): a lease of it is budgeted by its memory limit alone.\n"+
				"           Nothing has to be done to run tests. To budget by its data, the machine's owner can rebuild it: %s (removes the image; fails while a lease made from it still exists), then %s (in this repository; builds the golden images of the whole profile again)\n", n, tag, a.D.RmiHint(tag), goldenCmd)
		}
	}
}

// goldenCmd is the estol golden command that rebuilds the golden images for the profile and the daemon this command talked to
// (the one printGolden names in its docker rmi), to paste in another shell.
func (c *common) goldenCmd(d Docker) string {
	cmd := "estol golden"
	host := d.Host
	if host == "" {
		host = d.Inherited
	}
	for _, f := range [][2]string{{"profile", c.profile}, {"context", d.Context}, {"host", host}} {
		if f[1] != "" {
			cmd += " --" + f[0] + " " + shellWord(f[1])
		}
	}
	return cmd
}

// defaultMax is how many leases of the smallest budget the docker VM's memory holds when ESTOL_MAX is not set, 1 to 12.
func defaultMax(vmMiB int) int { return defaultMaxFor(vmMiB, leaseBudgetMiB) }

// defaultMaxFor is how many leases of one budget fit when nothing else runs.
func defaultMaxFor(vmMiB, weightMiB int) int {
	n := (vmMiB - vmReserveMiB) / weightMiB
	if n < 1 {
		return 1
	}
	if n > maxAutoLeases {
		return maxAutoLeases
	}
	return n
}

// resolveDaemon picks the docker daemon: a flag beats the environment variable of the other kind, --host and --context
// (or their two variables) together are an error, and the config file's docker_host is the default.
func resolveDaemon(flagCtx, flagHost, envCtx, envHost, cfgHost string) (ctx, host string, err error) {
	ctx, host = flagCtx, flagHost
	if ctx != "" && host != "" {
		return "", "", fmt.Errorf("--host and --context both given: use one")
	}
	if ctx == "" && host == "" {
		ctx, host = envCtx, envHost
		if ctx != "" && host != "" {
			return "", "", fmt.Errorf("ESTOL_CONTEXT and ESTOL_DOCKER_HOST (or AGENTBED_CONTEXT and AGENTBED_DOCKER_HOST) are both set: unset one")
		}
	}
	if ctx == "" && host == "" {
		host = cfgHost
	}
	if host != "" {
		if err := ValidateHost(host); err != nil {
			return "", "", err
		}
	}
	return ctx, host, nil
}

// daemonFromEnv is the daemon the environment selects: the ESTOL_ pair when either of its two variables is set, else the
// AGENTBED_ pair. The two families are not mixed: a leftover ESTOL_ variable must not combine with an old outer run's
// AGENTBED_ one into a false "both set" error, and one family wins as a whole.
func daemonFromEnv() (ctx, host string) {
	if c, h := os.Getenv("ESTOL_CONTEXT"), os.Getenv("ESTOL_DOCKER_HOST"); c != "" || h != "" {
		return c, h
	}
	return os.Getenv("AGENTBED_CONTEXT"), os.Getenv("AGENTBED_DOCKER_HOST")
}

// leaseIDsFromEnv are the lease ids the environment names: ESTOL_LEASE first, then AGENTBED_LEASE when it differs.
func leaseIDsFromEnv() []string {
	var ids []string
	for _, v := range []string{os.Getenv("ESTOL_LEASE"), os.Getenv("AGENTBED_LEASE")} {
		if v != "" && (len(ids) == 0 || ids[0] != v) {
			ids = append(ids, v)
		}
	}
	return ids
}

// withLease sets both lease variables of env to id.
func withLease(env []string, id string) []string {
	out := make([]string, 0, len(env)+2)
	for _, e := range env {
		if !strings.HasPrefix(e, "ESTOL_LEASE=") && !strings.HasPrefix(e, "AGENTBED_LEASE=") {
			out = append(out, e)
		}
	}
	return append(out, "ESTOL_LEASE="+id, "AGENTBED_LEASE="+id)
}

// isDaemonVar says whether the environment entry e selects the docker daemon of the tool, under either name.
func isDaemonVar(e string) bool {
	for _, p := range []string{"ESTOL_CONTEXT=", "ESTOL_DOCKER_HOST=", "AGENTBED_CONTEXT=", "AGENTBED_DOCKER_HOST="} {
		if strings.HasPrefix(e, p) {
			return true
		}
	}
	return false
}

// withDaemon gives a command that runs estol again (a nested estol run, or an older agentbed binary) the daemon this one
// chose, through the tool's own variables under both names; DOCKER_HOST and DOCKER_CONTEXT are not touched.
func withDaemon(env []string, d Docker) []string {
	if d.Host == "" && d.Context == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !isDaemonVar(e) {
			out = append(out, e)
		}
	}
	if d.Host != "" {
		return append(out, "ESTOL_DOCKER_HOST="+d.Host, "AGENTBED_DOCKER_HOST="+d.Host)
	}
	return append(out, "ESTOL_CONTEXT="+d.Context, "AGENTBED_CONTEXT="+d.Context)
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "estol:", err)
	return 125
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var code int
	switch cmd {
	case "run":
		code = cmdRun(args)
	case "up":
		code = cmdUp(args)
	case "down":
		code = cmdDown(args)
	case "ls":
		code = cmdLs(args)
	case "gc":
		code = cmdGC(args)
	case "pool":
		code = cmdPool(args)
	case "golden":
		code = cmdGolden(args)
	case "reset":
		code = cmdReset(args)
	case "doctor":
		code = cmdDoctor(args)
	case "check":
		code = cmdCheck(args)
	case "version", "-v", "--version":
		fmt.Println("estol " + versionString())
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usageText)
		code = 2
	}
	os.Exit(code)
}

// interrupt turns the first INT/TERM/HUP into a closed stop channel. SIGHUP is left alone when it was ignored at start
// (nohup). With forceOnSecond a second signal exits at once; `run` instead forwards signals to its command.
type interrupt struct {
	sig   chan os.Signal
	stop  chan struct{}
	first atomic.Value // os.Signal
}

func watchSignals(forceOnSecond bool) *interrupt {
	in := &interrupt{sig: make(chan os.Signal, 4), stop: make(chan struct{})}
	sigs := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	signal.Notify(in.sig, sigs...)
	go func() {
		s := <-in.sig
		in.first.Store(s)
		close(in.stop)
		if forceOnSecond {
			<-in.sig
			os.Exit(130)
		}
		in.sig <- s // hand it back: once the command runs, the loop in cmdRun forwards it
	}()
	return in
}

// code is the exit status of an interrupted run: 128 + the signal number.
func (in *interrupt) code() int {
	if s, ok := in.first.Load().(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 130
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	c := addCommon(fs)
	ttl := fs.Duration("ttl", 2*time.Hour, "lease lifetime when this process dies without releasing it; a live process keeps its lease longer")
	wait := fs.Duration("wait", 0, "wait this long for a free lease slot")
	poolN := fs.Int("pool", 0, "after the command, top the pool of warm leases of the profile up to this many (env ESTOL_POOL)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := checkTTL(*ttl); err != nil {
		fmt.Fprintln(os.Stderr, "estol:", err)
		return 2
	}
	argv := fs.Args()
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "estol run: no command given (estol run -- COMMAND)")
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	refill := *poolN // a pool the run tops up when it is done: only for a profile that can be pooled
	if perr := poolEligible(p); refill > 0 && perr != nil {
		fmt.Fprintln(os.Stderr, "estol: --pool:", perr)
		return 2
	} else if refill < 0 {
		fmt.Fprintln(os.Stderr, "estol: --pool must be a positive number")
		return 2
	} else if refill == 0 && Env("POOL") != "" {
		if n := atoi(Env("POOL")); n < 1 {
			fmt.Fprintln(os.Stderr, "estol: ESTOL_POOL must be a positive number; ignored")
		} else if perr != nil {
			fmt.Fprintln(os.Stderr, "estol: ESTOL_POOL ignored:", perr)
		} else {
			refill = n
		}
	}
	in := watchSignals(false) // before the lease exists: an early Ctrl-C must still clean up
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	app.SetStop(in.stop)
	child := exec.Command(argv[0], argv[1:]...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	var res *Result
	nested := false // ESTOL_LEASE (or the old AGENTBED_LEASE) names a live lease of this profile: an outer `estol run` made it, reuse it
	ids := leaseIDsFromEnv()
	nestedID := ""
	for _, id := range ids { // both names may be set, by outer runs of two versions: the live one of this profile is the outer lease
		l, err := app.Find(id)
		if err != nil {
			return fail(err)
		}
		if l != nil && lostReason(l) == "" && l.Profile == p.Name {
			nested, nestedID = true, id
			break
		}
	}
	if !nested && len(ids) > 0 {
		fmt.Fprintf(os.Stderr, "estol: the lease %s named in the environment (ESTOL_LEASE or AGENTBED_LEASE) is not a live %q lease; making a new one\n", ids[0], p.Name)
	}
	if nested && len(ids) == 2 { // the two names disagree: the command gets the live lease under both
		child.Env = withLease(os.Environ(), nestedID)
	}
	if !nested {
		res, err = app.Up(UpOpts{Profile: p, RepoDir: repo, TTL: *ttl, OwnerPID: os.Getpid(), Wait: *wait})
		if err != nil {
			if err == errInterrupted {
				return in.code()
			}
			return fail(err)
		}
		select {
		case <-in.stop: // interrupted just as the lease became ready
			app.Down(res.ID)
			return in.code()
		default:
		}
		child.Env = withDaemon(os.Environ(), app.D)
		for k, v := range res.Env {
			child.Env = append(child.Env, k+"="+v)
		}
	}
	// Without a terminal (an agent, CI) the command gets its own process group: signals reach the whole tree
	// (`sh -c 'go test | tee'`) and what it leaves running is killed when it exits. At a terminal it stays in ours, so it
	// can read the terminal and Ctrl-C reaches it directly.
	group := !isTerminal(os.Stdin)
	if group {
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	rc, lost := 0, false
	if err := child.Start(); err != nil {
		rc = 127
		fmt.Fprintln(os.Stderr, "estol:", err)
	} else {
		done := make(chan error, 1)
		go func() { done <- child.Wait() }()
	loop:
		for {
			select {
			case s := <-in.sig:
				if !shouldForward(s, group) {
					continue
				}
				if group {
					syscall.Kill(-child.Process.Pid, s.(syscall.Signal))
				} else {
					child.Process.Signal(s)
				}
			case err := <-done:
				rc = exitCode(err)
				break loop
			}
		}
		if group {
			killGroup(child.Process.Pid)
		}
	}
	if res != nil {
		if rc != 0 {
			if l, err := app.Find(res.ID); err == nil {
				if why := lostReason(l); why != "" {
					lost = true
					fmt.Fprintf(os.Stderr, "estol: LEASE %s LOST during the run: %s. The failure may not come from your code.\n", res.ID, why)
				}
			}
		}
		if err := app.Release(res.ID); err != nil && err != errNoLease {
			fmt.Fprintf(os.Stderr, "estol: release of %s failed (retry: estol down %s; the next up or gc removes it once the TTL has passed): %v\n", res.ID, res.ID, err)
		}
		// the release is the moment to make the next warm lease: in a process of its own, and only for a run that ended by itself
		if refill > 0 && !lost && !app.stopped() {
			refill = min(refill, app.MaxLeases-1)
			if refill >= 1 {
				if err := app.startRefill(c.profile, repo, refill, *ttl); err != nil {
					fmt.Fprintln(os.Stderr, "estol: could not start the refill of the pool:", err)
				}
			}
		}
	}
	return rc
}

// shouldForward says whether `run` passes a signal on to its command. At a terminal (not grouped) the command is in our
// process group and the tty already delivered SIGINT to it: forwarding it again would make it count Ctrl-C twice.
func shouldForward(s os.Signal, grouped bool) bool {
	return grouped || s != syscall.SIGINT
}

// parseInfo reads the answer to `docker info --format {{.ServerVersion}}|{{.MemTotal}}|{{.ID}}`: the memory of the VM in MiB and the daemon's ID.
// asked is true when the answer had an ID field, even an empty one: a daemon that has no ID must not be asked again.
func parseInfo(out string) (vmMiB int, engineID string, asked bool, err error) {
	fields := strings.Split(strings.TrimSpace(out), "|")
	if len(fields) < 2 {
		return 0, "", false, fmt.Errorf("%q has no memory field", out)
	}
	vmMiB = atoi(fields[1]) >> 20
	if len(fields) > 2 {
		return vmMiB, strings.TrimSpace(fields[2]), true, nil
	}
	return vmMiB, "", false, nil
}

// checkTTL is the usage check of --ttl: more than zero, at most 30 days.
func checkTTL(d time.Duration) error {
	if d <= 0 || d > maxTTL {
		return fmt.Errorf("--ttl %s: must be more than 0 and at most 720h (30 days)", d)
	}
	return nil
}

// isTerminal is true when f is a terminal (not a pipe, a file or /dev/null).
func isTerminal(f *os.File) bool {
	var pgrp int32
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pgrp)))
	return e == 0
}

// killGroup ends whatever the command left running in its process group: TERM, then KILL after 2 s.
func killGroup(pgid int) {
	if syscall.Kill(-pgid, syscall.SIGTERM) != nil {
		return // nothing left
	}
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 125
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func cmdUp(args []string) int {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	c := addCommon(fs)
	ttl := fs.Duration("ttl", 2*time.Hour, "lease lifetime")
	wait := fs.Duration("wait", 0, "wait this long for a free lease slot")
	asJSON := fs.Bool("json", false, "print JSON instead of export lines")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := checkTTL(*ttl); err != nil {
		fmt.Fprintln(os.Stderr, "estol:", err)
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	in := watchSignals(true)
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	app.SetStop(in.stop)
	res, err := app.Up(UpOpts{Profile: p, RepoDir: repo, TTL: *ttl, Wait: *wait})
	if err != nil {
		if err == errInterrupted {
			return in.code()
		}
		return fail(err)
	}
	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	keys := slices.Sorted(maps.Keys(res.Env))
	for _, k := range keys {
		fmt.Printf("export %s=%s\n", k, shq(res.Env[k]))
	}
	return 0
}

func cmdReset(args []string) int {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	c := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: estol reset [flags] ID [SERVICE...]")
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	in := watchSignals(true)
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	app.SetStop(in.stop)
	t0 := time.Now()
	done, err := app.Reset(p, repo, fs.Arg(0), fs.Args()[1:])
	if err == errNoLease {
		fmt.Fprintf(os.Stderr, "estol: no lease %s on %s (--context, --host or the config file say where else to look)\n", fs.Arg(0), app.D.Where())
		return 1
	}
	if err != nil {
		if len(done) > 0 {
			fmt.Fprintf(os.Stderr, "estol: reset so far: %s\n", strings.Join(done, ", "))
		}
		if err == errInterrupted {
			return in.code()
		}
		return fail(err)
	}
	fmt.Printf("reset %s: %s (%.2fs)\n", fs.Arg(0), strings.Join(done, ", "), time.Since(t0).Seconds())
	return 0
}

func cmdDown(args []string) int {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	c := addCommon(fs)
	all := fs.Bool("all", false, "remove every lease")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	ids := fs.Args()
	if *all {
		ls, _, err := app.List()
		if err != nil {
			return fail(err)
		}
		for _, l := range ls {
			ids = append(ids, l.ID)
		}
	}
	rc := 0
	readUntil := time.Now().Add(peakBudget) // the peaks of all the leases are read within this, however many there are
	for _, id := range ids {
		if err := app.ReleaseUntil(id, readUntil); err == errNoLease {
			fmt.Fprintf(os.Stderr, "estol: no lease %s on %s (--context, --host or the config file say where else to look)\n", id, app.D.Where())
			rc = 1
		} else if err != nil {
			fmt.Fprintln(os.Stderr, "estol:", err)
			rc = 1
		} else {
			fmt.Println("removed", id)
		}
	}
	return rc
}

func cmdLs(args []string) int {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	c := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	ls, builds, err := app.List()
	if err != nil {
		return fail(err)
	}
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "LEASE\tPROFILE\tSERVICES (host ports)\tPORTS\tAGE\tEXPIRES IN\tOWNER\tMIB\tSTATE")
	now := time.Now()
	for _, l := range ls {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", l.ID, l.Profile, l.servicePorts(), joinInts(l.Ports),
			now.Sub(l.Created).Round(time.Second), l.Expires.Sub(now).Round(time.Second), l.OwnerPID, l.weightText(), l.state())
	}
	tw.Flush()
	fmt.Printf("%s, %d golden builds in progress\n", app.usage(ls), len(builds))
	return 0
}

func cmdGC(args []string) int {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	c := addCommon(fs)
	keep := fs.Int("keep-golden", 5, "golden images to keep per profile")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	lk, err := LockFile(app.State+"/admit.lock", 2*time.Minute, nil) // not while a reset replaces the containers of a lease
	if err != nil {
		return fail(err)
	}
	gone, err := app.Reap(time.Now())
	lk.Unlock()
	if err != nil {
		return fail(err)
	}
	gone = append(gone, app.ReapBuildVolumes(time.Now())...)
	gone = append(gone, app.ReapComposeLeftovers(time.Now())...)
	n, _ := app.PruneGolden(*keep)
	fmt.Printf("removed %d leases/builds, pruned %d golden images\n", len(gone), n)
	return 0
}

func cmdGolden(args []string) int {
	fs := flag.NewFlagSet("golden", flag.ContinueOnError)
	c := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err != nil {
		return fail(err)
	}
	in := watchSignals(true)
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	app.SetStop(in.stop)
	tags, err := app.EnsureGolden(p, repo)
	if err != nil {
		if err == errInterrupted {
			return in.code()
		}
		return fail(err)
	}
	if len(tags) == 0 {
		fmt.Fprintln(os.Stderr, "estol: this profile has no service with a golden image (postgres, mysql, or generic with snapshot)")
		return 0
	}
	names := slices.Sorted(maps.Keys(tags))
	for _, n := range names { // one image: just its tag, as before; several: "service tag" lines
		if len(names) == 1 {
			fmt.Println(tags[n])
		} else {
			fmt.Println(n, tags[n])
		}
	}
	return 0
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	c := addCommon(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	app, err := c.app(os.Stderr)
	if err != nil {
		return fail(err)
	}
	out, err := app.D.Run(30*time.Second, "info", "--format", "{{.ServerVersion}}|{{.NCPU}}|{{.MemTotal}}|{{.OperatingSystem}}")
	if err != nil {
		return fail(err)
	}
	f := strings.Split(out, "|")
	mem := float64(atoi(f[2])) / (1 << 30)
	fmt.Printf("docker %s on %s: %s CPUs, %.1f GiB memory (%s)\n", f[0], f[3], f[1], mem, app.D.Where())
	ls, _, _ := app.List()
	fmt.Printf("in use: %s\n", app.usage(ls))
	fmt.Printf("limit by VM memory: %d leases (budget %d MiB each plus %d MiB for the VM; measured on one repo: about 70 to 90 MiB idle, about 250 on average with ten at once and up to about 470 under its heaviest test group)\n",
		defaultMax(int(mem*1024)), leaseBudgetMiB, vmReserveMiB)
	if Env("MAX") != "" && app.MaxLeases > defaultMax(int(mem*1024)) {
		fmt.Printf("  <- ESTOL_MAX=%d is above that: a busy suite on every lease could run the VM out of memory\n", app.MaxLeases)
	}
	p, repo, err := LoadProfile(c.profile, ".")
	if err == nil && p.Compose != nil {
		p, _, _, err = app.D.resolveCompose(p, repo, nil)
	}
	if err == nil {
		fmt.Printf("profile %q at %s\n", p.Name, repo)
		for _, sv := range p.Svcs {
			fmt.Printf("  %-8s %-8s image %-24s %v\n", sv.Name, sv.Kind, sv.Image, map[bool]string{true: "present", false: "MISSING (" + app.D.PullHint(sv.Image) + ")"}[app.D.ImageExists(sv.Image)])
		}
		w := app.budgetFor(p, nil) // what a lease of this profile is budgeted: the declared figure, or the larger one learned from earlier leases
		fmt.Printf("  one lease of this profile is budgeted %s%d MiB%s: %s%d of them fit this VM when nothing else runs (ESTOL_MAX overrides)\n", atLeast(p), w, app.weightNote(p), map[bool]string{true: "up to "}[atLeast(p) != ""], defaultMaxFor(int(mem*1024), w))
		fmt.Println("  " + app.learnedLine(p))
		if budget := app.VMMiB - vmReserveMiB; app.byMemory() && w > budget {
			fmt.Printf("  <- more than the %d MiB of this VM that leases may be budgeted: a lease of this profile starts only when no other lease runs, and no other lease starts beside it\n", max(budget, 0))
		}
		// the older line above counts leases of 400 MiB; this one adds the count at this profile's weight when that is lower
		if n := defaultMaxFor(int(mem*1024), w); Env("MAX") != "" && n < defaultMax(int(mem*1024)) && app.MaxLeases > n {
			incl := ""
			if declaredNote(p) != "" {
				incl = " (the declared weight_mib included)"
			}
			fmt.Printf("  <- ESTOL_MAX=%d is above the count that fits at the %d MiB of this profile (%d): with ESTOL_MAX the memory budget%s is not enforced\n", app.MaxLeases, w, n, incl)
		}
		app.printGolden(os.Stdout, p, repo, c.goldenCmd(app.D))
	} else {
		fmt.Println("profile:", err)
	}
	return 0
}

// cmdCheck reads the profile without docker and prints what a lease of it would be: the services, the placeholders and
// the env a command would get (with sample ports). A profile written by hand or by an agent is checked here first.
func cmdCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	profile := fs.String("profile", "", "profile file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, repo, err := LoadProfile(*profile, ".")
	if err != nil {
		return fail(err)
	}
	if p.Compose != nil { // needs the docker CLI and its compose plugin, but no daemon
		var notes []string
		if p, _, notes, err = (Docker{}).resolveCompose(p, repo, nil); err != nil {
			return fail(err)
		}
		for _, n := range notes {
			fmt.Println("note:", n)
		}
	}
	fmt.Printf("profile %q at %s, %d service(s), %d reserved port(s)\n", p.Name, repo, len(p.Svcs), p.Ports)
	hp := map[string]map[int]int{}
	n := 40000
	for i, s := range p.Svcs { // sample numbers for the ports estol would pick
		s, _ = s.resolve(func() (int, error) { n += 100; return n, nil })
		p.Svcs[i] = s
	}
	n = 40000
	for _, s := range p.Svcs {
		m := map[int]int{}
		var ports []string
		for _, cp := range s.cports() {
			n++
			m[cp.Port] = n
			ports = append(ports, strconv.Itoa(cp.Port))
		}
		hp[s.Name] = m
		if len(ports) == 0 {
			ports = []string{"none"}
		}
		snap := ""
		if s.snapshot() {
			snap = ", golden image"
		}
		if s.once {
			snap = ", a job"
		}
		fmt.Printf("  %-12s %-8s %-28s memory %-5s container port %s%s\n", s.Name, s.Kind, s.Image, s.Memory, strings.Join(ports, ","), snap)
	}
	for _, c := range p.AfterReady {
		fmt.Printf("  then, on this machine: %s\n", strings.Join(c, " "))
	}
	fmt.Printf("placeholders: %s\n", strings.Join(p.Placeholders(), " "))
	ports := make([]int, p.Ports)
	for i := range ports {
		ports[i] = 50000 + i
	}
	env, err := p.Expand(leaseValues(p, "0123abcd", hp, ports))
	if err != nil {
		return fail(err)
	}
	keys := slices.Sorted(maps.Keys(env))
	fmt.Println("env of a lease (sample ports):")
	for _, k := range keys {
		fmt.Printf("  %s=%s\n", k, env[k])
	}
	fmt.Printf("a lease is budgeted %s%d MiB%s\n", atLeast(p), leaseWeightMiB(p), declaredNote(p))
	return 0
}
