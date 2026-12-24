package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A profile with `compose` takes its services from the project's own compose file. For each lease estol asks
// `docker compose config` for the resolved model, rewrites what makes two copies collide (names, host ports, shared
// volumes and networks), and lets `docker compose` create and start the result. See docs/compose.md.

// Compose is the `compose` part of a profile.
type Compose struct {
	Files    []string              `json:"files"`    // relative to the repo, as after `docker compose -f`
	Services map[string]ComposeSvc `json:"services"` // by the name used in placeholders
}

// ComposeSvc is one service of the compose file that a lease starts.
type ComposeSvc struct {
	Service      string         `json:"service"`       // its name in the compose file, when it is not the key
	Memory       string         `json:"memory"`        // memory limit; default: the one in the compose file
	Once         bool           `json:"once"`          // a job: it must exit 0 before the lease is ready
	PortVars     map[string]int `json:"port_vars"`     // compose variable to container port: set to the host port estol picks for it
	ReadyTimeout int            `json:"ready_timeout"` // seconds from the start of its container
}

const (
	maxComposeSvcs = 16
	startInterval  = 500 * time.Millisecond // between two health checks while a service starts
)

func composeProject(id string) string { return "agentbed-" + id }

func (c Compose) names() []string {
	out := make([]string, 0, len(c.Services))
	for n := range c.Services {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// target is the name in the compose file of the service the profile calls n.
func (c Compose) target(n string) string {
	if s := c.Services[n].Service; s != "" {
		return s
	}
	return n
}

// validate checks what can be checked without reading the compose file.
func (c Compose) validate() error {
	if len(c.Files) == 0 {
		return fmt.Errorf("compose: files is required: the compose file, relative to the repo")
	}
	for _, f := range c.Files {
		if err := relPath(f); err != nil {
			return fmt.Errorf("compose: %v", err)
		}
	}
	if len(c.Services) == 0 || len(c.Services) > maxComposeSvcs {
		return fmt.Errorf("compose: services must name 1 to %d services of the compose file", maxComposeSvcs)
	}
	from, vars := map[string]string{}, map[string]string{}
	for _, n := range c.names() {
		s := c.Services[n]
		w := func(msg string, a ...any) error {
			return fmt.Errorf("compose service %s: "+msg, append([]any{n}, a...)...)
		}
		if !svcNameRe.MatchString(n) {
			return fmt.Errorf("compose service name %q must match %s: pick a short name and give the one of the compose file as \"service\"", n, svcNameRe)
		}
		if o, dup := from[c.target(n)]; dup {
			return w("is the same service of the compose file as %s", o)
		}
		from[c.target(n)] = n
		if s.Memory != "" && !memRe.MatchString(s.Memory) {
			return w("memory %q looks like 512m or 1g", s.Memory)
		}
		if s.ReadyTimeout < 0 || s.ReadyTimeout > 600 {
			return w("ready_timeout is 1 to 600 seconds")
		}
		if s.Once && len(s.PortVars) > 0 {
			return w("a job (once) has no port_vars: it has ended when the lease is ready")
		}
		for v, p := range s.PortVars {
			if !envRe.MatchString(v) || p < 1 || p > 65535 {
				return w("port_vars %q: %d: want a variable name and a container port", v, p)
			}
			if o, dup := vars[v]; dup {
				return w("port_vars %s is also set by %s", v, o)
			}
			vars[v] = n
		}
	}
	return nil
}

var composeValueRe = regexp.MustCompile(`^([a-z][a-z0-9]*)_(?:host|port|addr|[0-9]+_port|[0-9]+_addr)$`)

// mayHave says whether placeholder n can exist, before the compose file is read.
func (c Compose) mayHave(n string) bool {
	m := composeValueRe.FindStringSubmatch(n)
	if m == nil {
		return false
	}
	_, ok := c.Services[m[1]]
	return ok
}

// Compose runs `docker compose` in dir with extra environment and stdin. It returns stdout and stderr.
func (d Docker) Compose(timeout time.Duration, dir string, env []string, stdin []byte, args ...string) (string, string, error) {
	ctx, cancel := d.ctx(timeout)
	defer cancel()
	a := append([]string{"compose", "--progress", "quiet"}, args...) // only errors and warnings on stderr
	c := d.command(ctx, a)
	c.Dir = dir
	if len(env) > 0 {
		if c.Env == nil {
			c.Env = os.Environ()
		}
		c.Env = append(c.Env, env...)
	}
	// compose is a plugin, a child of the docker CLI: a timeout or an interrupt must end both
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(stdin), &out, &errb
	if err := c.Run(); err != nil {
		if ctx.Err() == nil && exec.Command("docker", "compose", "version").Run() != nil {
			return "", "", fmt.Errorf("the profile has a compose file, but `docker compose` does not work here: install the docker compose plugin")
		}
		return out.String(), errb.String(), d.failed(ctx, timeout, a, err, errb.String())
	}
	return out.String(), errb.String(), nil
}

// The model is the JSON of `docker compose config`, kept as it is: what estol does not know passes through.
type object = map[string]any

func obj(v any) object { m, _ := v.(object); return m }
func list(v any) []any { l, _ := v.([]any); return l }
func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}

func sortedKeys(m object) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readCompose is the resolved model of the profile's services and what they depend on. It needs no daemon.
func (d Docker) readCompose(c Compose, repo string, env []string) (model object, warnings []string, err error) {
	// -p: the directory name need not be a valid project name. --profile '*': a service of an inactive profile is
	// "undefined" for the services that depend on it, even when it is named here; the names still select.
	args := []string{"-p", "agentbed", "--profile", "*"}
	for _, f := range c.Files {
		args = append(args, "-f", filepath.Join(repo, f))
	}
	args = append(args, "config", "--format", "json")
	for _, n := range c.names() {
		args = append(args, c.target(n))
	}
	out, errOut, err := d.Compose(60*time.Second, repo, env, nil, args...)
	if err != nil {
		return nil, nil, wrapErr(err, "reading %s", strings.Join(c.Files, ", "))
	}
	for _, l := range strings.Split(errOut, "\n") {
		if m := composeMsgRe.FindStringSubmatch(l); m != nil {
			if s, err := strconv.Unquote(m[1]); err == nil {
				warnings = append(warnings, s)
			}
		}
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.UseNumber() // a port or a size must come out as it went in
	if err := dec.Decode(&model); err != nil {
		return nil, nil, fmt.Errorf("docker compose config: %v", err)
	}
	return model, warnings, nil
}

var composeMsgRe = regexp.MustCompile(`level=warning msg=("(?:[^"\\]|\\.)*")`)

// resolveCompose reads the profile's compose file, checks it and fills p.Svcs. notes are things a user should know that
// do not stop a lease. Every problem is reported at once.
func (d Docker) resolveCompose(p Profile, repo string, env []string) (Profile, object, []string, error) {
	model, notes, err := d.readCompose(*p.Compose, repo, env)
	if err != nil {
		return p, nil, nil, err
	}
	svcs, more, problems := checkCompose(model, *p.Compose)
	if len(problems) > 0 {
		return p, nil, nil, fmt.Errorf("%s cannot be used for isolated leases as it is:\n  - %s", strings.Join(p.Compose.Files, ", "), strings.Join(problems, "\n  - "))
	}
	p.Svcs = svcs
	if err := p.checkEnv(); err != nil {
		return p, nil, nil, err
	}
	return p, model, append(notes, more...), nil
}

// needs are the services that service s cannot run without, and the ones it only waits for when they are there.
func needs(s object) (hard, soft []string) {
	for n, v := range obj(s["depends_on"]) {
		if req, ok := obj(v)["required"].(bool); ok && !req {
			soft = append(soft, n)
		} else {
			hard = append(hard, n)
		}
	}
	for _, l := range list(s["links"]) {
		n, _, _ := strings.Cut(str(l), ":")
		hard = append(hard, n)
	}
	for _, l := range list(s["volumes_from"]) {
		if n, _, _ := strings.Cut(str(l), ":"); n != "container" {
			hard = append(hard, n)
		}
	}
	for _, k := range []string{"network_mode", "pid", "ipc"} {
		if n, ok := strings.CutPrefix(str(s[k]), "service:"); ok {
			hard = append(hard, n)
		}
	}
	return hard, soft
}

// checkCompose turns the model into the services of a lease. It removes what the lease does not start from the model,
// and lists what would let two leases touch each other, or cannot work in one.
func checkCompose(model object, c Compose) (svcs []Svc, notes, problems []string) {
	all := obj(model["services"])
	bad := func(n, msg string, a ...any) {
		problems = append(problems, "service "+n+": "+fmt.Sprintf(msg, a...))
	}
	listed := map[string]string{} // compose name to profile name
	for _, n := range c.names() {
		listed[c.target(n)] = n
	}

	// what the listed services need must be listed too: it takes memory, and may be a job
	reached := map[string]bool{}
	var walk func(n string)
	walk = func(n string) {
		if reached[n] || obj(all[n]) == nil {
			return
		}
		reached[n] = true
		hard, _ := needs(obj(all[n]))
		sort.Strings(hard)
		for _, h := range hard {
			if listed[h] == "" && !reached[h] {
				bad(h, "%s needs it: list it in the profile's compose services too", n)
			}
			walk(h)
		}
	}
	for _, n := range c.names() {
		walk(c.target(n))
	}
	for n := range all {
		if !reached[n] {
			delete(all, n)
		}
	}
	jobs := map[string]bool{}
	for _, v := range all {
		for dep, d := range obj(obj(v)["depends_on"]) {
			if all[dep] == nil {
				delete(obj(obj(v)["depends_on"]), dep)
			} else if str(obj(d)["condition"]) == "service_completed_successfully" {
				jobs[dep] = true
			}
		}
	}

	nets, vols := map[string]bool{}, map[string]bool{}
	var readOnly []string
	for _, cn := range sortedKeys(all) {
		n := listed[cn]
		if n == "" {
			continue // reported above
		}
		s, conf := obj(all[cn]), c.Services[n]
		v := Svc{Name: n, service: cn, once: conf.Once || jobs[cn], Service: Service{Kind: "compose", Image: str(s["image"]), ReadyTimeout: conf.ReadyTimeout}}
		if v.ReadyTimeout == 0 {
			v.ReadyTimeout = 60
		}
		if v.Image == "" {
			if s["build"] != nil {
				bad(cn, "it has build but no image: estol does not build. Give it an image name and run docker compose build")
			} else {
				bad(cn, "it has no image")
			}
		}
		if v.Memory = conf.Memory; v.Memory == "" {
			v.Memory = composeMemory(s)
		}
		if v.Memory == "" {
			bad(cn, `it has no memory limit, so estol cannot tell how many leases fit: set "memory" for %s in the profile (or mem_limit in the compose file)`, n)
		}

		for _, r := range []struct{ key, prefix, why string }{
			{"network_mode", "host", "it would take the machine's own ports"},
			{"network_mode", "container:", "it would share the network of a container outside the lease"},
			{"pid", "host", "it would share the machine's processes"},
			{"pid", "container:", "it would share a container outside the lease"},
			{"ipc", "host", "it would share the machine's memory segments"},
			{"ipc", "container:", "it would share a container outside the lease"},
			{"uts", "host", "it would share the machine's host name"},
		} {
			if x := str(s[r.key]); x == r.prefix || (strings.HasSuffix(r.prefix, ":") && strings.HasPrefix(x, r.prefix)) {
				bad(cn, "%s: %s: %s", r.key, x, r.why)
			}
		}
		if len(list(s["external_links"])) > 0 {
			bad(cn, "external_links: they reach containers outside the lease")
		}
		for _, l := range list(s["volumes_from"]) {
			if strings.HasPrefix(str(l), "container:") {
				bad(cn, "volumes_from %s: it would share the data of a container outside the lease", str(l))
			}
		}
		if x, ok := s["use_api_socket"].(bool); ok && x {
			bad(cn, "use_api_socket: it would control the docker daemon that all leases share")
		}
		for _, x := range []string{str(s["scale"]), str(obj(s["deploy"])["replicas"])} {
			if x != "" && x != "1" {
				bad(cn, "%s replicas: a lease has one container per service", x)
			}
		}
		for net, x := range obj(s["networks"]) {
			nets[net] = true
			for _, k := range []string{"ipv4_address", "ipv6_address", "mac_address"} {
				if str(obj(x)[k]) != "" {
					bad(cn, "%s %s: two leases cannot both have it", k, str(obj(x)[k]))
				}
			}
		}

		v.Ports = map[string]int{}
		for _, x := range list(s["ports"]) {
			p := obj(x)
			if proto := str(p["protocol"]); proto != "" && proto != "tcp" {
				bad(cn, "port %s/%s: only TCP ports are published", str(p["target"]), proto)
				continue
			}
			if !v.once { // the port of a job is gone when the lease is ready
				v.Ports[str(p["target"])] = atoi(str(p["target"]))
			}
		}
		for _, name := range sortedVars(conf.PortVars) {
			if p := conf.PortVars[name]; v.Ports[strconv.Itoa(p)] == 0 {
				bad(cn, "port_vars %s: the compose file publishes no container port %d (the variable may only stand for the host port)", name, p)
			}
		}
		v.order = portOrder(v.Ports)

		for _, x := range list(s["volumes"]) {
			m := obj(x)
			src, dst := str(m["source"]), str(m["target"])
			switch str(m["type"]) {
			case "volume":
				if src != "" {
					vols[src] = true
				}
			case "bind":
				if reachesDocker(src) {
					bad(cn, "mount %s: it would control the docker daemon that all leases share", src)
				} else if _, err := os.Stat(src); err != nil {
					bad(cn, "mount %s: %s is not there (a file that git ignores is missing from a new worktree)", dst, src)
				} else if ro, _ := m["read_only"].(bool); !ro {
					readOnly = append(readOnly, cn+":"+dst)
				}
			}
		}
		svcs = append(svcs, v)
	}

	top := func(kind string, used map[string]bool) object {
		m := obj(model[kind])
		for _, n := range sortedKeys(m) {
			if !used[n] {
				delete(m, n)
				continue
			}
			x, what := obj(m[n]), strings.TrimSuffix(kind, "s")+" "+n
			if ext, ok := x["external"].(bool); ok && ext {
				problems = append(problems, what+": it is external, so all leases would share it")
			}
			opts := obj(x["driver_opts"])
			if dev := str(opts["device"]); kind == "volumes" && dev != "" && str(opts["type"]) != "tmpfs" {
				problems = append(problems, what+": its driver_opts name "+dev+", so all leases would share it")
			}
			if br := str(opts["com.docker.network.bridge.name"]); br != "" {
				problems = append(problems, what+": two leases cannot both have the bridge "+br)
			}
			if len(list(obj(x["ipam"])["config"])) > 0 {
				problems = append(problems, what+": it has a fixed subnet, which only one lease could have")
			}
		}
		return m
	}
	top("networks", nets)
	top("volumes", vols)
	if len(readOnly) > 0 {
		notes = append(notes, "mounted read-only, though the compose file has them writable (the leases of a checkout share these files): "+strings.Join(readOnly, ", "))
	}
	sort.Slice(svcs, func(i, j int) bool { return svcs[i].Name < svcs[j].Name })
	return svcs, notes, problems
}

func sortedVars(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// reachesDocker says whether a mount of path gives a container the docker socket: the socket itself, or a directory above it.
func reachesDocker(path string) bool {
	paths := []string{filepath.Clean(path)}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		paths = append(paths, r)
	}
	for _, p := range paths {
		if filepath.Base(p) == "docker.sock" {
			return true
		}
		for _, sock := range []string{"/var/run/docker.sock", "/run/docker.sock", "/private/var/run/docker.sock"} { // the last: macOS
			if strings.HasPrefix(sock, strings.TrimSuffix(p, "/")+"/") {
				return true
			}
		}
	}
	return false
}

// composeMemory is the memory limit the compose file gives the service, in the form of a profile ("512m"), or "".
func composeMemory(s object) string {
	b := str(s["mem_limit"])
	if b == "" {
		b = str(obj(obj(obj(s["deploy"])["resources"])["limits"])["memory"])
	}
	n, err := strconv.ParseInt(b, 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.FormatInt((n+1<<20-1)>>20, 10) + "m"
}

// rewriteCompose makes the model the one of lease l. pins gives host ports by service and container port; docker chooses
// the others. imageHealth are the services whose image brings its own health check. fastStart: the engine knows
// start_interval.
func rewriteCompose(model object, svcs []Svc, l Lease, pins map[string]map[int]int, imageHealth map[string]bool, fastStart bool) {
	labels := func(old any, svc string) object {
		m := object{}
		for k, v := range obj(old) {
			m[k] = v
		}
		for _, kv := range l.labels(svc) {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	model["name"] = composeProject(l.ID)
	for _, v := range svcs {
		s := obj(obj(model["services"])[v.service])
		s["container_name"] = svcContainer(l.ID, v.Name)
		m := labels(s["labels"], v.Name)
		m[lRole] = "svc"
		s["labels"] = m
		for _, k := range []string{"build", "profiles", "pull_policy", "scale", "develop"} {
			delete(s, k)
		}
		if r := str(s["restart"]); r == "always" || r == "unless-stopped" {
			s["restart"] = "no" // a restarted service hides a crash; on-failure stays, for jobs that retry
		}

		// one memory limit, in one place: compose refuses two that differ, and docker a reservation above the limit
		if d := obj(s["deploy"]); d != nil {
			delete(d, "replicas")
			if c := str(obj(d["restart_policy"])["condition"]); c == "" || c == "any" {
				delete(d, "restart_policy")
			}
			delete(obj(obj(d["resources"])["limits"]), "memory")
			delete(obj(obj(d["resources"])["reservations"]), "memory")
		}
		delete(s, "mem_reservation")
		delete(s, "memswap_limit")
		s["mem_limit"] = strconv.Itoa(memoryMiB(v.Memory) << 20)

		var ports []any
		for _, p := range v.cports() {
			x := object{"mode": "ingress", "protocol": "tcp", "host_ip": "127.0.0.1", "target": p.Port}
			if h := pins[v.Name][p.Port]; h > 0 {
				x["published"] = strconv.Itoa(h)
			}
			ports = append(ports, x)
		}
		if delete(s, "ports"); ports != nil {
			s["ports"] = ports
		}
		for _, x := range list(s["volumes"]) {
			if m := obj(x); str(m["type"]) == "bind" {
				m["read_only"] = true
			}
		}
		if fastStart {
			if h := obj(s["healthcheck"]); h != nil || imageHealth[v.Name] {
				s["healthcheck"] = quickHealth(h, time.Duration(v.ReadyTimeout)*time.Second)
			}
		}
	}
	for _, kind := range []string{"networks", "volumes"} {
		m := obj(model[kind])
		for n := range m {
			x := obj(m[n])
			if x == nil {
				x = object{}
				m[n] = x
			}
			delete(x, "name") // `config` writes the resolved name: left in, two leases share the network or the volume
			x["labels"] = labels(x["labels"], "")
		}
	}
}

// quickHealth makes docker check often while the service starts. Without it the first check comes after a whole
// interval, 30 s by default. What the check runs, and how often once the service is healthy, do not change.
func quickHealth(h object, start time.Duration) object {
	out := object{}
	for k, v := range h {
		out[k] = v
	}
	if t := list(h["test"]); out["disable"] == true || (len(t) > 0 && str(t[0]) == "NONE") {
		return out
	}
	every := startInterval
	for _, k := range []string{"interval", "start_interval"} {
		if d, err := time.ParseDuration(str(h[k])); err == nil && d > 0 && d < every {
			every = d
		}
	}
	if d, err := time.ParseDuration(str(h["start_period"])); err == nil && d > start {
		start = d
	}
	out["start_period"], out["start_interval"] = start.String(), every.String()
	return out
}

// upCompose creates a lease of the profile's compose file: admission, containers, readiness, env.
func (a *App) upCompose(o UpOpts) (*Result, error) {
	p, model, notes, err := a.D.resolveCompose(o.Profile, o.RepoDir, nil)
	if err != nil {
		return nil, err
	}
	for _, n := range notes {
		a.logf("%s", n)
	}
	if err := a.checkImages(p); err != nil {
		return nil, err
	}
	imageHealth := map[string]bool{}
	for _, s := range p.Svcs {
		out, err := a.D.Run(30*time.Second, "image", "inspect", "--format", "{{if .Config.Healthcheck}}yes{{end}}", s.Image)
		if err != nil {
			return nil, err
		}
		imageHealth[s.Name] = out == "yes"
	}
	v, err := a.D.Run(30*time.Second, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return nil, err
	}
	major, _, _ := strings.Cut(v, ".")
	fastStart := atoi(major) >= 25

	weight := leaseWeightMiB(p)
	lk, leases, err := a.admit(weight, o.Wait)
	if err != nil {
		return nil, err
	}
	defer lk.Unlock() // a no-op once unlocked below
	a.ReapComposeLeftovers(time.Now())
	used, ports, err := reservePorts(leases, p.Ports)
	if err != nil {
		return nil, err
	}
	reserved := append([]int{}, ports...)
	pins, vars := map[string]map[int]int{}, []string{}
	for _, n := range p.Compose.names() {
		for _, name := range sortedVars(p.Compose.Services[n].PortVars) {
			cp := p.Compose.Services[n].PortVars[name]
			if pins[n] == nil {
				pins[n] = map[int]int{}
			}
			if pins[n][cp] == 0 { // two variables may stand for one port
				q, err := freePort(used)
				if err != nil {
					return nil, err
				}
				used[q], pins[n][cp] = true, q
				reserved = append(reserved, q) // docker shows the port only once the container runs
			}
			vars = append(vars, name+"="+strconv.Itoa(pins[n][cp]))
		}
	}
	if len(vars) > 0 {
		if p, model, _, err = a.D.resolveCompose(p, o.RepoDir, vars); err != nil {
			return nil, err
		}
	}
	id, err := freshID(leases, newID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	l := Lease{ID: id, Profile: p.Name, Created: now, Expires: now.Add(o.TTL), OwnerPID: o.OwnerPID, Ports: reserved, Weight: weight}
	var chain time.Duration // at worst each service starts only when the one before it is ready
	for _, s := range p.Svcs {
		chain += time.Duration(s.ReadyTimeout) * time.Second
		if !s.once { // a job that has ended is not a missing service
			l.Want = append(l.Want, s.Name)
		}
	}
	if len(l.Want) == 0 {
		return nil, fmt.Errorf("compose: every service is a job (once): nothing would run in the lease")
	}
	l.StartBy = now.Add(chain + time.Minute) // to create the containers; a service that is late is reported by its own ready_timeout
	rewriteCompose(model, p.Svcs, l, pins, imageHealth, fastStart)
	b, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	remove := func() { // also what a failed create left without a container
		a.Down(id)
		a.removeNetworksAndVolumes(id)
	}
	// create under the lock, start outside it: services that wait for each other can take minutes, and the containers
	// that exist already count for the next lease. The model goes in on stdin, never to a file: it holds what the
	// compose file interpolates, secrets too.
	if _, _, err := a.D.Compose(120*time.Second, o.RepoDir, nil, b, "-p", composeProject(id), "-f", "-", "create", "--pull", "never", "--no-build"); err != nil {
		remove()
		if strings.Contains(err.Error(), "address pools") {
			err = fmt.Errorf("%w\ndocker has no subnet left for another network: estol gc removes those of dead leases, docker network ls shows the rest", err)
		}
		return nil, err
	}
	lk.Unlock()

	hp, err := a.startCompose(p.Svcs, id, o.RepoDir, b, l.StartBy)
	if err != nil {
		remove()
		return nil, err
	}
	res, err := a.result(p, id, ports, l.Expires, hp)
	if err != nil {
		remove()
		return nil, err
	}
	return res, nil
}

// startCompose starts the containers in the order the file asks for and waits until all are ready. `up --wait` is not
// used: it fails for a job that ends at once with 0, and passes for one that fails later.
func (a *App) startCompose(svcs []Svc, id, dir string, model []byte, startBy time.Time) (map[string]map[int]int, error) {
	quit, started := make(chan struct{}), make(chan error, 1)
	d := a.D
	d.Stop = quit
	go func() {
		_, _, err := d.Compose(time.Until(startBy)+30*time.Second, dir, nil, model, "-p", composeProject(id), "-f", "-", "start")
		started <- err
	}()
	running := true
	defer func() {
		if close(quit); running {
			<-started // nothing may be started any more when the caller removes the lease
		}
	}()

	names := make([]string, len(svcs))
	for i, s := range svcs {
		names[i] = svcContainer(id, s.Name)
	}
	since, up, last := make([]time.Time, len(svcs)), make([]bool, len(svcs)), make([]string, len(svcs))
	var startErr error
	for t0 := time.Now(); ; {
		if a.stopped() {
			return nil, errInterrupted
		}
		if running {
			select {
			case startErr = <-started:
				running = false
			default:
			}
		}
		out, err := a.D.Run(30*time.Second, append([]string{"inspect", "--format", composeStateFmt}, names...)...)
		if err != nil {
			return nil, err
		}
		lines := strings.Split(out, "\n")
		if len(lines) != len(svcs) {
			return nil, fmt.Errorf("docker inspect: %d containers, want %d", len(lines), len(svcs))
		}
		left, hp := 0, map[string]map[int]int{}
		for i, s := range svcs {
			st := parseComposeState(lines[i])
			hp[s.Name] = st.ports
			if st.status != "created" && since[i].IsZero() {
				since[i] = time.Now()
			}
			verdict, why := st.judge(s, up[i])
			switch verdict {
			case svcFailed:
				return nil, fmt.Errorf("service %s %s%s", s.service, why, a.diagnose(names[i]))
			case svcReady:
				up[i] = true
				continue
			}
			left++
			last[i] = why
			if limit := time.Duration(s.ReadyTimeout) * time.Second; !since[i].IsZero() && time.Since(since[i]) > limit {
				return nil, fmt.Errorf("service %s not ready after %s: %s; raise ready_timeout if it is only slow%s", s.service, limit, why, a.diagnose(names[i]))
			}
		}
		if startErr != nil { // after the look at the services: "db stopped, exit 1" says more than compose's own message
			return nil, startErr
		}
		if left == 0 && !running {
			return hp, nil
		}
		if time.Now().After(startBy) {
			var waiting []string
			for i, s := range svcs {
				if !up[i] {
					waiting = append(waiting, s.service+": "+last[i])
				}
			}
			return nil, fmt.Errorf("not all services are ready after %s (%s)", time.Since(t0).Round(time.Second), strings.Join(waiting, "; "))
		}
		if time.Since(t0) < 5*time.Second {
			time.Sleep(100 * time.Millisecond)
		} else {
			time.Sleep(400 * time.Millisecond)
		}
	}
}

const composeStateFmt = `{{.State.Status}}|{{.State.ExitCode}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}|{{json .NetworkSettings.Ports}}`

// composeState is what docker says about one container.
type composeState struct {
	status, health string // health "": no health check
	exit           int
	ports          map[int]int // container port to host port, once it runs
}

func parseComposeState(line string) composeState {
	f := strings.SplitN(line, "|", 4)
	if len(f) != 4 {
		return composeState{}
	}
	st := composeState{status: f[0], exit: atoi(f[1]), health: f[2], ports: map[int]int{}}
	var m map[string][]struct{ HostIp, HostPort string }
	json.Unmarshal([]byte(f[3]), &m)
	for k, v := range m {
		if cp, ok := strings.CutSuffix(k, "/tcp"); ok && len(v) > 0 {
			st.ports[atoi(cp)] = atoi(v[0].HostPort)
		}
	}
	return st
}

type verdict int

const (
	svcWaiting verdict = iota
	svcReady
	svcFailed
)

// judge says whether the service is ready, or why not. wasReady: it was before, so its ports are not probed again.
func (st composeState) judge(s Svc, wasReady bool) (verdict, string) {
	switch st.status {
	case "created":
		return svcWaiting, "it waits for the services it depends on"
	case "exited", "dead":
		if s.once && st.exit == 0 && st.status == "exited" {
			return svcReady, ""
		}
		if s.once {
			return svcFailed, fmt.Sprintf("failed: a job must exit 0, it exited %d", st.exit)
		}
		return svcFailed, "stopped (if it is a job, say \"once\": true in the profile)"
	case "running":
	default:
		return svcWaiting, "it is " + st.status
	}
	if s.once {
		return svcWaiting, "the job still runs"
	}
	if st.health == "unhealthy" {
		return svcFailed, "is unhealthy"
	}
	if st.health != "" && st.health != "healthy" {
		return svcWaiting, "its health check does not pass yet"
	}
	if wasReady {
		return svcReady, ""
	}
	// also with a health check: the first start of the MySQL and Postgres images runs a temporary server without TCP,
	// and a check over the socket takes it for the real one
	for _, p := range s.cports() {
		if err := tcpProbe("127.0.0.1:" + strconv.Itoa(st.ports[p.Port])); err != nil {
			return svcWaiting, fmt.Sprintf("its published port %d does not answer: %v", p.Port, err)
		}
	}
	return svcReady, ""
}

// removeNetworksAndVolumes removes what a compose lease has beside its containers.
func (a *App) removeNetworksAndVolumes(id string) error {
	d := a.cleanup()
	var first error
	for _, kind := range []string{"network", "volume"} {
		out, err := d.Run(60*time.Second, kind, "ls", "-q", "--filter", "label="+vLease+"="+id)
		if err == nil && out != "" {
			_, err = d.Run(120*time.Second, append([]string{kind, "rm"}, strings.Fields(out)...)...)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

// ReapComposeLeftovers removes the networks and volumes of compose leases that have no container: a run killed while it
// created them, or a lease removed by an older binary, which only knows containers.
func (a *App) ReapComposeLeftovers(now time.Time) []string {
	young := map[string]bool{}
	for _, kind := range []string{"network", "volume"} {
		out, err := a.D.Run(60*time.Second, kind, "ls", "--filter", "label="+vLease, "--format", `{{.Label "`+vLease+`"}}|{{.Label "`+vCreated+`"}}`)
		if err != nil {
			return nil
		}
		for _, l := range strings.Fields(out) {
			id, created, _ := strings.Cut(l, "|")
			young[id] = now.Sub(unixTime(created)) < 2*time.Minute // its containers may be about to be created
		}
	}
	if len(young) == 0 {
		return nil
	}
	leases, _, err := a.List() // after the networks: a lease made since then is young
	if err != nil {
		return nil
	}
	for _, l := range leases {
		delete(young, l.ID)
	}
	var gone []string
	for id, y := range young {
		if y || !idRe.MatchString(id) {
			continue
		}
		if err := a.removeNetworksAndVolumes(id); err != nil {
			a.logf("could not remove the networks and volumes of lease %s: %v", id, err)
			continue
		}
		gone = append(gone, id)
	}
	return gone
}
