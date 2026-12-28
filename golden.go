package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// EnsureGolden returns the golden image tag of each snapshot service (name to tag) for this profile and repo state,
// building them when missing. One build per key at a time: other callers wait, then find the images. A profile
// without a service that has a golden image (postgres, mysql, generic with snapshot) has none.
func (a *App) EnsureGolden(p Profile, repo string) (map[string]string, error) {
	tags, key, err := a.goldenTags(p, repo)
	if err != nil || len(tags) == 0 {
		return tags, err
	}
	if a.goldenExist(tags) {
		return tags, nil
	}
	lk, err := LockFile(a.State+"/golden-"+key[:12]+".lock", 20*time.Minute, a.Stop)
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	if a.goldenExist(tags) {
		return tags, nil
	}
	a.logf("building golden image(s) %s (first use of this migration set)", key[:12])
	t0 := time.Now()
	if err := a.buildGolden(p, repo, key, tags); err != nil {
		return nil, wrapErr(err, "golden image build failed")
	}
	a.logf("golden image(s) built in %.1fs", time.Since(t0).Seconds())
	return tags, nil
}

// goldenTags is the golden image tag of each snapshot service for this profile and repo state, and the key they come
// from. Nothing is built or looked up beyond the image ids and the key paths.
func (a *App) goldenTags(p Profile, repo string) (tags map[string]string, key string, err error) {
	snap := p.snapshotSvcs()
	tags = map[string]string{}
	if len(snap) == 0 {
		return tags, "", nil
	}
	ids := map[string]string{}
	for _, s := range snap {
		id, err := a.D.ImageID(s.Image)
		if err != nil {
			return nil, "", err
		}
		ids[s.Name] = id
	}
	key, err = GoldenKey(p, repo, ids)
	if err != nil {
		return nil, "", err
	}
	for _, s := range snap {
		tags[s.Name] = "agentbed-golden/" + p.Name + "/" + s.Name + ":" + key[:12]
	}
	return tags, key, nil
}

// goldenExist: a set is one unit, a missing member (pruned, half built) means it has to be built again.
func (a *App) goldenExist(tags map[string]string) bool {
	for _, t := range tags {
		if !a.D.ImageExists(t) {
			return false
		}
	}
	return true
}

// buildArgs is the docker run command of a build container: the engine's own entrypoint, its data directory moved to
// /golden (a path the base image does not declare a VOLUME, so `docker commit` keeps it). A Postgres build container
// also gets -c wal_recycle=off when noWALRecycle is set; MySQL ignores it.
func buildArgs(s Svc, name, expires string, volumes []string, noWALRecycle bool) []string {
	run := []string{"run", "-d", "--pull", "never", "--name", name, "--memory", "1g", "--label", lRole + "=build", "--label", lExpires + "=" + expires}
	for _, v := range append([]string{s.dataDir()}, volumes...) { // a mount stops docker making an anonymous disk volume
		run = append(run, "--tmpfs", v)
	}
	if s.Kind == "mysql" {
		run = append(run, "-e", "MYSQL_ROOT_PASSWORD="+s.Password, "-p", "127.0.0.1::3306", s.Image, "--datadir=/golden")
		return append(run, s.Args...)
	}
	run = append(run, "-e", "POSTGRES_USER="+s.User, "-e", "POSTGRES_PASSWORD="+s.Password, "-e", "POSTGRES_DB="+s.Database,
		"-e", "PGDATA=/golden", "-p", "127.0.0.1::5432", s.Image)
	if noWALRecycle { // the clean stop removes the WAL segments the data no longer needs instead of keeping them for reuse, which would put up to max_wal_size of dead files into every lease's tmpfs
		run = append(run, "-c", "wal_recycle=off")
	}
	return run
}

// walRecycleParam says whether a Postgres image takes -c wal_recycle=off: the parameter exists from Postgres 12, and the official images
// (and the images built on them) name their major version in PG_MAJOR. An image that names none, or one that is not a whole number of 12
// or more ("9.6", "x"), is built as before.
func walRecycleParam(env []string) bool {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PG_MAJOR="); ok {
			n, err := strconv.Atoi(v)
			return err == nil && n >= 12
		}
	}
	return false
}

// walRecycleInspect is walRecycleParam of the output of `docker image inspect --format {{json .Config.Env}}`; garbage says no.
func walRecycleInspect(out string) bool {
	var env []string
	return json.Unmarshal([]byte(out), &env) == nil && walRecycleParam(env)
}

func (a *App) walRecycleOff(image string) bool {
	out, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err != nil {
		a.logf("the environment of image %s could not be read (%v): its golden build runs without wal_recycle=off", image, err)
		return false
	}
	return walRecycleInspect(out)
}

// genericBuildArgs is the docker run command of the build container of a generic snapshot service: the image's own
// entrypoint and the service's own settings, with its data directory on a named volume. A tmpfs is gone once the
// container stops, and the data can only be copied from a service that has stopped.
func genericBuildArgs(s Svc, name, expires string, volumes []string) []string {
	run := []string{"run", "-d", "--pull", "never", "--name", name, "--memory", s.Memory, "--label", lRole + "=build", "--label", lExpires + "=" + expires,
		"-v", name + ":" + s.Snapshot}
	for _, cp := range s.cports() {
		if s.picked[cp.Name] { // a port the profile leaves to estol: the host port is the container port, as in a lease (Kafka advertises it)
			run = append(run, "-p", fmt.Sprintf("127.0.0.1:%d:%d", cp.Port, cp.Port))
		} else {
			run = append(run, "-p", "127.0.0.1::"+strconv.Itoa(cp.Port))
		}
	}
	for _, v := range append(append([]string{}, s.Tmpfs...), volumes...) {
		run = append(run, "--tmpfs", v)
	}
	run = append(run, s.envArgs()...)
	return append(append(run, s.Image), s.selfArgs(s.Command)...)
}

// copyScript runs in a container of the service's image, as root, with the stopped service's data on /src and the size
// the tmpfs of a lease allows, in KiB, as $1. It prints EMPTY, or BIG and the size, or the owner of /src and its size.
const copyScript = `set -e; [ -n "$(ls -A /src)" ] || { echo EMPTY; exit 0; }; kb=$(du -sk /src | cut -f1); [ "$kb" -le "$1" ] || { echo "BIG $kb"; exit 0; }; mkdir -p /golden; stat -c %u:%g /src; cp -a /src/. /golden/; echo "$kb"`

// copyResult reads what copyScript printed: the owner uid:gid of the data directory, or the reason there is no golden image.
func copyResult(s Svc, out string) (owner string, sizeMiB int, err error) {
	f := strings.Fields(out)
	switch {
	case len(f) == 1 && f[0] == "EMPTY":
		return "", 0, fmt.Errorf("service %s: %s holds no file after the service ran: is it the data directory (snapshot)?", s.Name, s.Snapshot)
	case len(f) == 2 && f[0] == "BIG":
		kb, _ := strconv.Atoi(f[1])
		return "", (kb + 1023) / 1024, fmt.Errorf("service %s: the data in %s is %d MiB and does not fit the tmpfs of a lease (%d MiB: memory %s minus 192 MiB); give the service a higher memory", s.Name, s.Snapshot, (kb+1023)/1024, tmpfsMiB(s.Memory), s.Memory)
	case len(f) == 2 && ownerRe.MatchString(f[0]):
		kb, _ := strconv.Atoi(f[1])
		return f[0], (kb + 1023) / 1024, nil
	}
	return "", 0, fmt.Errorf("service %s: cannot read the owner and size of %s: %q", s.Name, s.Snapshot, out)
}

// stoppedCleanly says whether the state "OOMKilled ExitCode" of a stopped build container allows committing its data.
// The JVM of Elasticsearch exits 143 (SIGTERM) after its own clean shutdown; mongod, Redis and the SQL engines exit 0.
func stoppedCleanly(kind, st string) bool {
	return st == "false 0" || (kind == "generic" && st == "false 143")
}

// copyData copies the stopped service's data directory to /golden in a container of the same image (so that the image
// committed from it has the service's own files around the data). It returns the owner of the directory, which the
// lease runs the service as and the size of the data in MiB, and refuses a directory without files (a wrong `snapshot`
// path) and one that will not fit.
func (a *App) copyData(s Svc, build string) (owner string, sizeMiB int, err error) {
	out, err := a.D.Run(15*time.Minute, "run", "--pull", "never", "--name", build+"-copy", "--user", "0", "--entrypoint", "sh",
		"--memory", s.Memory, "--pids-limit", "256", "--network", "none",
		"--label", lRole+"=build", "--label", lExpires+"="+strconv.FormatInt(time.Now().Add(45*time.Minute).Unix(), 10),
		"-v", build+":/src:ro", s.Image, "-c", copyScript, "copy", strconv.Itoa(tmpfsMiB(s.Memory)*1024))
	if err != nil {
		return "", 0, wrapErr(err, "service %s: copying %s (the image needs sh, ls, du, cut, stat, mkdir and cp)", s.Name, s.Snapshot)
	}
	owner, size, err := copyResult(s, out)
	if err != nil {
		return "", 0, err
	}
	a.logf("service %s: %d MiB of data in %s (tmpfs of a lease: %d MiB)", s.Name, size, s.Snapshot, tmpfsMiB(s.Memory))
	return owner, size, nil
}

// dataMiBOf is the size of the data directory (/golden) of a running SQL build container, in MiB. It is read before the
// service stops, so the checkpoint at shutdown may change it: for Postgres built with wal_recycle=off (buildArgs) the clean
// stop removes the WAL segments a load left, and the image can be smaller than this number. That is the size a lease is budgeted
// by (a lease that writes can grow back to it), not the size a lease starts at. The total counts even when du exits non-zero (a file
// that vanished while it counted); the error says why when there is none (the image has no du).
func (a *App) dataMiBOf(build string) (int, error) {
	out, err := a.D.Run(60*time.Second, "exec", build, "du", "-sk", "/golden")
	f := strings.Fields(out)
	if len(f) < 1 {
		return 0, fmt.Errorf("du printed nothing (%v)", err)
	}
	kb, perr := strconv.Atoi(f[0])
	if perr != nil || kb < 0 {
		return 0, fmt.Errorf("du printed %q (%v)", f[0], err)
	}
	return (kb + 1023) / 1024, nil
}

// sql runs SQL in the build container: stdin is the script, db the database it runs in.
func (a *App) sql(s Svc, name, db, stdin string, extra ...string) error {
	var args []string
	if s.Kind == "mysql" {
		args = append([]string{"exec", "-i", "-e", "MYSQL_PWD=" + s.Password, name}, mysqlClient("--protocol=tcp", "-h127.0.0.1", "-uroot",
			"--default-character-set=utf8mb4", "--comments", "--database="+db)...)
	} else {
		args = []string{"exec", "-i", "-e", "PGPASSWORD=" + s.Password, name, "psql", "-h", "127.0.0.1", "-U", s.User, "-d", db, "-v", "ON_ERROR_STOP=1", "-q"}
	}
	_, err := a.D.RunIn(10*time.Minute, stdin, append(args, extra...)...)
	return err
}

// setupSQL creates the extra databases (and for mysql the non-root user), then runs the init files.
func (a *App) setupSQL(s Svc, name, repo string) error {
	if s.Kind == "mysql" {
		var b strings.Builder
		for _, db := range append([]string{s.Database}, s.Databases...) {
			fmt.Fprintf(&b, "CREATE DATABASE IF NOT EXISTS `%s`;\n", db)
		}
		if s.User != "root" {
			fmt.Fprintf(&b, "CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s';\n", s.User, s.Password)
			for _, db := range append([]string{s.Database}, s.Databases...) {
				fmt.Fprintf(&b, "GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'%%';\n", db, s.User)
			}
		}
		if err := a.sql(s, name, "mysql", b.String()); err != nil {
			return fmt.Errorf("service %s: creating databases: %v", s.Name, err)
		}
	} else {
		for _, db := range s.Databases {
			if db == s.Database {
				continue
			}
			if err := a.sql(s, name, "postgres", "", "-c", `CREATE DATABASE "`+db+`"`); err != nil {
				return fmt.Errorf("service %s: creating database %s: %v", s.Name, db, err)
			}
		}
	}
	for _, f := range s.InitSQL {
		b, err := os.ReadFile(repo + "/" + f)
		if err != nil {
			return err
		}
		var extra []string
		if s.Kind == "postgres" {
			extra = []string{"-f", "-"}
		}
		if err := a.sql(s, name, s.Database, string(b), extra...); err != nil {
			return fmt.Errorf("service %s: init sql %s: %v", s.Name, f, err)
		}
	}
	return nil
}

func (a *App) buildGolden(p Profile, repo, key string, tags map[string]string) error {
	snap := p.snapshotSvcs()
	bname := func(s Svc) string { return "agentbed-build-" + key[:12] + "-" + s.Name }
	removeAll := func() {
		for _, s := range snap {
			a.cleanup().Run(120*time.Second, "rm", "-f", "-v", bname(s)+"-copy", bname(s)) // a stale one is from a crashed build (we hold the key lock)
			if s.Kind == "generic" {
				a.cleanup().Run(120*time.Second, "volume", "rm", "-f", bname(s))
			}
		}
	}
	removeAll()
	defer removeAll()
	// A port the profile leaves to estol (0) is picked for the build container too: free on the host and not held by a lease
	// or by another golden build, and the admission lock is kept until the containers run, so that no lease picks the same one
	// meanwhile (once they run, their published ports are in the list a pick starts from). A lease usually gets another number
	// (the build is removed, so by chance it can be the same): a service with such a port has to start from its data on another
	// port (its advertised address is not kept in it, or is replaced at start).
	var portLock *Lock // Unlock of nil is a no-op, and of a lock already released
	defer func() { portLock.Unlock() }()
	if slices.ContainsFunc(snap, Svc.picksPorts) {
		var err error
		if portLock, err = LockFile(a.State+"/admit.lock", 2*time.Minute, a.Stop); err != nil {
			return err
		}
		leases, builds, err := a.List()
		if err != nil {
			return err
		}
		used, _, err := reservePorts(leases, builds, 0)
		if err != nil {
			return err
		}
		for i, s := range snap {
			if snap[i], err = s.resolve(func() (int, error) {
				q, err := freePort(used)
				used[q] = true
				return q, err
			}); err != nil {
				return err
			}
		}
	}
	expires := strconv.FormatInt(time.Now().Add(45*time.Minute).Unix(), 10) // longer than the steps below add up to
	for _, s := range snap {
		covered := append(append([]string{}, s.Tmpfs...), s.dataDir())
		args := buildArgs(s, bname(s), expires, a.volumeTmpfs(s.Image, covered), s.Kind == "postgres" && a.walRecycleOff(s.Image))
		if s.Kind == "generic" {
			if _, err := a.D.Run(60*time.Second, "volume", "create", "--label", lRole+"=build", "--label", lExpires+"="+expires, bname(s)); err != nil {
				return wrapErr(err, "service %s", s.Name)
			}
			args = genericBuildArgs(s, bname(s), expires, a.volumeTmpfs(s.Image, covered))
		}
		if _, err := a.D.Run(120*time.Second, args...); err != nil {
			return wrapErr(err, "service %s", s.Name)
		}
	}
	portLock.Unlock() // the build containers run and hold their ports
	hp := map[string]map[int]int{}
	for _, s := range snap {
		m, err := a.servicePorts(s, bname(s))
		if err != nil {
			return err
		}
		hp[s.Name] = m
	}
	if err := a.waitAll(snap, bname, hp, func(s Svc) time.Duration {
		if s.Kind == "generic" {
			return time.Duration(s.ReadyTimeout) * time.Second
		}
		return 90 * time.Second
	}); err != nil {
		return err
	}
	owners := map[string]string{}
	for _, s := range snap {
		if s.Kind == "generic" {
			continue // its owner is read from the data directory once the service has stopped
		}
		owner, err := a.D.Run(30*time.Second, "exec", bname(s), "sh", "-c", "echo $(id -u "+s.osUser()+"):$(id -g "+s.osUser()+")")
		if err != nil || !ownerRe.MatchString(owner) {
			return fmt.Errorf("cannot read the %s uid:gid in %s: %q %v", s.osUser(), s.Image, owner, err)
		}
		owners[s.Name] = owner
		if err := a.setupSQL(s, bname(s), repo); err != nil {
			return err
		}
	}
	if len(p.Migrate) > 0 {
		q := p // with the ports picked for the build containers: {kafka_addr} and the like are theirs
		q.Svcs = slices.Clone(p.Svcs)
		for i, s := range q.Svcs {
			for _, r := range snap {
				if r.Name == s.Name {
					q.Svcs[i] = r
				}
			}
		}
		env, err := q.Expand(leaseValues(q, "build", hp, nil)) // services without a snapshot and all {portN} are empty here
		if err != nil {
			return err
		}
		env = a.hostEnv(env)
		for _, c := range p.Migrate {
			a.logf("running migrate command from the profile, in %s: %s", repo, strings.Join(c, " "))
			if err := runHost(c, repo, env, a.Log, a.Stop); err != nil {
				return wrapErr(err, "migrate %v", c)
			}
		}
	}
	dataMiB := map[string]int{} // what the build read from each data directory, written on its image as a label (a lease is budgeted by it)
	for _, s := range snap {
		if s.Kind != "generic" {
			if n, err := a.dataMiBOf(bname(s)); err == nil {
				dataMiB[s.Name] = n
			} else {
				a.logf("service %s: the size of its data could not be read (%v); leases of it are budgeted by the memory limit only", s.Name, err)
			}
		}
	}
	for _, s := range snap { // stop all, check all, then commit all
		if _, err := a.D.Run(120*time.Second, "stop", "-t", "60", bname(s)); err != nil {
			return err
		}
		st, _ := a.D.Run(15*time.Second, "inspect", "-f", "{{.State.OOMKilled}} {{.State.ExitCode}}", bname(s))
		if !stoppedCleanly(s.Kind, st) {
			return fmt.Errorf("service %s did not stop cleanly (oom, exit code: %s): its data directory may be incomplete", s.Name, st)
		}
		if s.Kind == "generic" {
			owner, n, err := a.copyData(s, bname(s))
			if err != nil {
				return err
			}
			owners[s.Name], dataMiB[s.Name] = owner, n
		}
	}
	for _, s := range snap {
		src := bname(s) // a generic service is committed from the container that copied its data to /golden
		if s.Kind == "generic" {
			src += "-copy"
		}
		commit := []string{"commit", "--change", "LABEL agentbed.role=golden", "--change", "LABEL agentbed.golden=" + key, "--change", "LABEL agentbed.profile=" + p.Name,
			"--change", "LABEL agentbed.service=" + s.Name, "--change", "LABEL agentbed.uid=" + owners[s.Name]}
		if n, ok := dataMiB[s.Name]; ok {
			commit = append(commit, "--change", "LABEL "+lDataMiB+"="+strconv.Itoa(n))
		}
		if _, err := a.D.Run(300*time.Second, append(commit, src, tags[s.Name])...); err != nil {
			return err
		}
	}
	return nil
}

// runHost runs a migrate command in the repo with the build instance's env. Output goes to w; the tail is kept for errors.
// The command runs in its own process group so a timeout or an interrupt kills `go run` and the program it started.
func runHost(argv []string, dir string, env map[string]string, w io.Writer, stop <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if stop != nil {
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Dir = dir
	c.Env = os.Environ()
	for k, v := range env {
		c.Env = append(c.Env, k+"="+v)
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 5 * time.Second
	var tail bytes.Buffer
	mw := io.MultiWriter(&tail)
	if w != nil {
		mw = io.MultiWriter(&tail, w)
	}
	c.Stdout, c.Stderr = mw, mw
	if err := c.Run(); err != nil {
		select {
		case <-stop:
			return errInterrupted
		default:
		}
		lines := strings.Split(strings.TrimSpace(tail.String()), "\n")
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		return fmt.Errorf("%v\n%s", err, strings.Join(lines, "\n"))
	}
	return nil
}

// goldenSet is the golden images of one key of a profile: one per snapshot service.
type goldenSet struct {
	newest time.Time
	refs   []string
	old    bool // the single-image scheme (agentbed-golden/<profile>): nothing uses these images any more
}

// pruneRefs picks the images to remove from the sets of one profile: all but the newest `keep` sets, and every set of
// the old scheme, never one built in the last 24 hours (an Up that has the tags but has not started its containers yet
// would fail). Pure, so it is unit tested.
func pruneRefs(sets []*goldenSet, keep int, now time.Time) []string {
	list := slices.Clone(sets)
	slices.SortFunc(list, func(a, b *goldenSet) int { return b.newest.Compare(a.newest) }) // newest first
	var out []string
	kept := 0
	for _, s := range list {
		if !s.old && kept < keep {
			kept++
			continue
		}
		if now.Sub(s.newest) >= 24*time.Hour {
			out = append(out, s.refs...)
		}
	}
	return out
}

// PruneGolden removes the golden images pruneRefs picks; docker refuses images that containers use. It also removes our
// dangling golden images over a day old: what a rebuilt set leaves behind when its tags move to the new images.
func (a *App) PruneGolden(keep int) (int, error) {
	a.D.Run(120*time.Second, "image", "prune", "-f", "--filter", "label=agentbed.golden", "--filter", "until=24h")
	out, err := a.D.Run(60*time.Second, "image", "ls", "--filter", "label=agentbed.golden", "--format", "{{.Repository}}|{{.Tag}}")
	if err != nil {
		return 0, err
	}
	byProfile := map[string]map[string]*goldenSet{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) != 2 || f[0] == "" || f[1] == "<none>" {
			continue
		}
		prof := strings.TrimPrefix(f[0], "agentbed-golden/")
		old := !strings.Contains(prof, "/")
		if i := strings.Index(prof, "/"); i >= 0 {
			prof = prof[:i]
		}
		ref := f[0] + ":" + f[1]
		created, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{.Created}}", ref)
		t, perr := time.Parse(time.RFC3339Nano, created)
		if err != nil || perr != nil {
			continue
		}
		if byProfile[prof] == nil {
			byProfile[prof] = map[string]*goldenSet{}
		}
		s := byProfile[prof][f[1]]
		if s == nil {
			s = &goldenSet{old: old}
			byProfile[prof][f[1]] = s
		}
		s.refs = append(s.refs, ref)
		if t.After(s.newest) {
			s.newest = t
		}
	}
	n := 0
	for _, sets := range byProfile {
		list := make([]*goldenSet, 0, len(sets))
		for _, s := range sets {
			list = append(list, s)
		}
		for _, ref := range pruneRefs(list, keep, time.Now()) {
			if _, err := a.D.Run(120*time.Second, "rmi", ref); err == nil {
				n++
			}
		}
	}
	return n, nil
}
