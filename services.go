package main

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Service is one container of a lease. Kinds: postgres and mysql (a data directory snapshot, the "golden" image, is
// built once and copied to a tmpfs per lease), redis (a preset of generic) and generic (any image, starts empty).
// See docs/services.md.
type Service struct {
	Kind         string            `json:"kind"`
	Image        string            `json:"image"`
	User         string            `json:"user"`
	Password     string            `json:"password"`
	Database     string            `json:"database"`
	Databases    []string          `json:"databases"`      // more databases created before the migrations
	InitSQL      []string          `json:"init_sql_files"` // run in `database`, paths relative to the repo
	Args         []string          `json:"args"`           // server settings; replace the kind's defaults
	Memory       string            `json:"memory"`
	Ports        map[string]int    `json:"ports"`              // generic: name to container port
	Env          map[string]string `json:"env"`                // generic: container environment
	Command      []string          `json:"command"`            // generic: arguments for the image's entrypoint (its CMD)
	Tmpfs        []string          `json:"tmpfs"`              // generic: paths that live in memory (paths the image declares VOLUME always do)
	Snapshot     string            `json:"snapshot,omitempty"` // generic: the image's data directory; it gets a golden image like a Postgres or MySQL one
	ReadyPort    string            `json:"ready_port"`
	ReadyCmd     []string          `json:"ready_cmd"`     // run in the container; ready when it exits 0
	ReadyTimeout int               `json:"ready_timeout"` // seconds
}

// Svc is a Service with its name. order and picked are set by normalise and resolve, not by the profile file.
type Svc struct {
	Name string
	Service
	order  []string        // port names, first port first: by the number the profile gives, then by name; stays the same when ports are picked
	picked map[string]bool // ports estol chose: the container listens on the host port (the same number)
	entry  []string        // generic snapshot service, set by Up and Reset: the image's ENTRYPOINT and CMD, which the lease runs itself
	cmd    []string        // once the data directory is filled
	pin    map[int]int     // container port to the host port it must get again (Reset); nil: docker chooses

	service string // kind compose: the name of the service in the compose file
	once    bool   // kind compose: a job, which ends before the lease is ready
}

// runNames are the names of the services that run in a lease: all of them, but for a compose profile a job (once), which has ended when the
// lease is ready. It is the services label of the lease (its Want) and what a learned reading is kept and looked up under (learnKey).
func (p Profile) runNames() []string {
	var n []string
	for _, s := range p.Svcs {
		if !s.once {
			n = append(n, s.Name)
		}
	}
	return n
}

var (
	svcNameRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,11}$`)
	imageRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,199}$`)
	pathRe    = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
	svcEnvRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`) // docker takes any name; Elasticsearch settings have dots
)

var allowedFields = map[string]map[string]bool{
	"postgres": {"image": true, "user": true, "password": true, "database": true, "databases": true, "init_sql_files": true, "args": true, "memory": true},
	"mysql":    {"image": true, "user": true, "password": true, "database": true, "databases": true, "init_sql_files": true, "args": true, "memory": true},
	"redis":    {"image": true, "memory": true},
	"generic":  {"image": true, "memory": true, "ports": true, "env": true, "command": true, "tmpfs": true, "ready_port": true, "ready_cmd": true, "ready_timeout": true, "snapshot": true},
}

// setFields names the fields the profile gave a value.
func (s Service) setFields() []string {
	var out []string
	add := func(name string, set bool) {
		if set {
			out = append(out, name)
		}
	}
	add("image", s.Image != "")
	add("user", s.User != "")
	add("password", s.Password != "")
	add("database", s.Database != "")
	add("databases", len(s.Databases) > 0)
	add("init_sql_files", len(s.InitSQL) > 0)
	add("args", s.Args != nil)
	add("memory", s.Memory != "")
	add("ports", len(s.Ports) > 0)
	add("env", len(s.Env) > 0)
	add("command", len(s.Command) > 0)
	add("tmpfs", len(s.Tmpfs) > 0)
	add("ready_port", s.ReadyPort != "")
	add("ready_cmd", len(s.ReadyCmd) > 0)
	add("ready_timeout", s.ReadyTimeout != 0)
	add("snapshot", s.Snapshot != "")
	return out
}

func isSQL(kind string) bool { return kind == "postgres" || kind == "mysql" }

// snapshot services have a golden image: their data directory is built once and copied per lease. A generic service has
// one when the profile names its data directory.
func (s Svc) snapshot() bool { return isSQL(s.Kind) || s.Snapshot != "" }

// namedPorts says whether the service has {S_<port>_port} placeholders: generic, with the names the profile gives, and
// compose, where the container port is the name.
func (s Svc) namedPorts() bool { return s.Kind == "generic" || s.Kind == "compose" }

type namedPort struct {
	Name string
	Port int // container port
}

// cports are the container ports, ordered by number: the first is "the" port. SQL kinds have one, unnamed.
func (s Svc) cports() []namedPort {
	switch s.Kind {
	case "postgres":
		return []namedPort{{"", 5432}}
	case "mysql":
		return []namedPort{{"", 3306}}
	}
	order := s.order
	if order == nil {
		order = portOrder(s.Ports)
	}
	out := make([]namedPort, 0, len(order))
	for _, n := range order {
		out = append(out, namedPort{n, s.Ports[n]})
	}
	return out
}

// portOrder is the port names sorted by the number the profile gives (0 = "pick" sorts first), then by name.
func portOrder(ports map[string]int) []string {
	names := make([]string, 0, len(ports))
	for n := range ports {
		names = append(names, n)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(ports[a], ports[b]), strings.Compare(a, b)) })
	return names
}

// picksPorts says whether the profile leaves a port of the service to estol (0).
func (s Svc) picksPorts() bool {
	for _, p := range s.Ports {
		if p == 0 {
			return true
		}
	}
	return false
}

// resolve gives a copy of the service in which every port declared as 0 is a number from pick: the container listens
// on that port and docker publishes it on the same host port. For services that must put their own published address in
// their configuration (Kafka's advertised listener). Services without such ports are returned as they are.
func (s Svc) resolve(pick func() (int, error)) (Svc, error) {
	var picks []string
	for n, p := range s.Ports {
		if p == 0 {
			picks = append(picks, n)
		}
	}
	if len(picks) == 0 {
		return s, nil
	}
	slices.Sort(picks)
	r := s
	r.Ports = map[string]int{}
	maps.Copy(r.Ports, s.Ports)
	r.picked = map[string]bool{}
	for _, n := range picks {
		p, err := pick()
		if err != nil {
			return s, err
		}
		r.Ports[n], r.picked[n] = p, true
	}
	return r, nil
}

var selfRe = regexp.MustCompile(`\{(self_[a-z0-9_]+)\}`)

// selfValue expands {self_host} and {self_<port>_port} in a value of the service's own env, command or ready_cmd.
// Other braces are left alone (a JSON argument is not a placeholder). unknown names the first {self_...} that means nothing.
func (s Svc) selfValue(v string) (out string, unknown string) {
	out = selfRe.ReplaceAllStringFunc(v, func(m string) string {
		n := m[1 : len(m)-1]
		if n == "self_host" {
			return "127.0.0.1"
		}
		if strings.HasPrefix(n, "self_") && strings.HasSuffix(n, "_port") {
			if p, ok := s.Ports[n[len("self_"):len(n)-len("_port")]]; ok {
				return strconv.Itoa(p)
			}
		}
		if unknown == "" {
			unknown = n
		}
		return m
	})
	return out, unknown
}

func (s Svc) selfArgs(a []string) []string {
	out := make([]string, len(a))
	for i, v := range a {
		out[i], _ = s.selfValue(v)
	}
	return out
}

func (s Svc) dataDir() string {
	if s.Snapshot != "" {
		return s.Snapshot
	}
	if s.Kind == "mysql" {
		return "/var/lib/mysql"
	}
	return "/var/lib/postgresql/data"
}

func (s Svc) osUser() string {
	if s.Kind == "mysql" {
		return "mysql"
	}
	return "postgres"
}

// fill gives the fields the profile left out their defaults. Called after applicable().
func (s *Service) fill() {
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	switch s.Kind {
	case "postgres":
		def(&s.Image, "postgres:16-alpine")
		def(&s.User, "admin")
		def(&s.Password, "admin")
		def(&s.Database, "test-db")
		def(&s.Memory, "768m")
		if s.Args == nil {
			s.Args = []string{"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "max_connections=200", "-c", "max_wal_size=256MB", "-c", "listen_addresses=*",
				"-c", "shared_buffers=32MB"} // the data is on tmpfs, so a big buffer only holds a second copy: about 6% less lease memory in one measurement, same test results (docs/benchmarks.md)
		}
	case "mysql":
		def(&s.Image, "mysql:8.4")
		def(&s.User, "root")
		def(&s.Password, "root")
		def(&s.Database, "test")
		def(&s.Memory, "512m")
		if s.Args == nil {
			// small and not durable, as the postgres defaults. `loose-` options that only exist from 8.0.30 / 8.4 on are
			// ignored by older servers instead of stopping them.
			s.Args = []string{"--skip-log-bin", "--performance-schema=OFF", "--loose-innodb-redo-log-capacity=8388608",
				"--innodb-buffer-pool-size=33554432", "--innodb-doublewrite=OFF", "--innodb-flush-log-at-trx-commit=0",
				"--loose-mysqlx=OFF", "--max-connections=200"}
		}
	case "redis":
		def(&s.Image, "redis:7-alpine")
		def(&s.Memory, "128m")
		s.Ports = map[string]int{"main": 6379}
		s.Command = []string{"redis-server", "--save", "", "--appendonly", "no"}
		s.Tmpfs = []string{"/data"}
		s.ReadyCmd = []string{"sh", "-c", "redis-cli ping | grep -q PONG"}
	case "generic":
		def(&s.Memory, "256m")
	}
	if s.ReadyTimeout == 0 {
		s.ReadyTimeout = 60
	}
}

// applicable rejects a field that means nothing for the kind, so a typo or a copy from another service cannot hide.
func (s Svc) applicable() error {
	if s.Kind == "" {
		return fmt.Errorf("service %s: kind is required (postgres, mysql, redis or generic)", s.Name)
	}
	allowed, ok := allowedFields[s.Kind]
	if !ok {
		return fmt.Errorf("service %s: kind %q is not one of postgres, mysql, redis, generic", s.Name, s.Kind)
	}
	for _, f := range s.setFields() {
		if !allowed[f] {
			var ok []string
			for k := range allowed {
				ok = append(ok, k)
			}
			slices.Sort(ok)
			return fmt.Errorf("service %s: %s does not apply to kind %s (it takes: %s)", s.Name, f, s.Kind, strings.Join(ok, ", "))
		}
	}
	if s.Kind == "generic" && s.Image == "" {
		return fmt.Errorf("service %s: a generic service needs an image", s.Name)
	}
	return nil
}

// validate checks the values, after fill().
func (s Svc) validate() error {
	w := func(msg string, a ...any) error {
		return fmt.Errorf("service %s: "+msg, append([]any{s.Name}, a...)...)
	}
	if !svcNameRe.MatchString(s.Name) {
		return fmt.Errorf("service name %q must match %s", s.Name, svcNameRe)
	}
	if !imageRe.MatchString(s.Image) {
		return w("image %q is not a docker image reference", s.Image)
	}
	if !memRe.MatchString(s.Memory) {
		return w("memory %q looks like 512m or 1g", s.Memory)
	}
	if s.ReadyTimeout < 1 || s.ReadyTimeout > 600 {
		return w("ready_timeout is 1 to 600 seconds")
	}
	for _, a := range append(append([]string{}, s.Command...), s.ReadyCmd...) {
		if strings.ContainsRune(a, 0) {
			return w("command arguments cannot contain NUL")
		}
	}
	if isSQL(s.Kind) {
		for _, d := range append([]string{s.Database}, s.Databases...) {
			if !dbRe.MatchString(d) {
				return w("database name %q has characters outside %s", d, dbRe)
			}
		}
		if !dbRe.MatchString(s.User) || !passRe.MatchString(s.Password) {
			return w("user must match %s and password %s (they go into URLs and shell lines unescaped)", dbRe, passRe)
		}
		if s.Kind == "mysql" && len(s.User) > 32 {
			return w("a MySQL user name is at most 32 characters")
		}
		for _, f := range s.InitSQL {
			if err := relPath(f); err != nil {
				return w("%v", err)
			}
		}
		return nil
	}
	if len(s.Ports) == 0 || len(s.Ports) > 4 {
		return w("ports must name 1 to 4 container ports")
	}
	for n, p := range s.Ports {
		if !svcNameRe.MatchString(n) || p < 0 || p > 65535 {
			return w("port %q: %d: the name must match %s and the port be 1 to 65535 (0: estol picks one, see {self_<port>_port})", n, p, svcNameRe)
		}
	}
	if s.ReadyPort != "" {
		if _, ok := s.Ports[s.ReadyPort]; !ok {
			return w("ready_port %q is not one of ports", s.ReadyPort)
		}
	}
	if s.ReadyPort == "" && len(s.ReadyCmd) == 0 && len(s.Ports) > 1 {
		return w("with several ports, ready_port (or ready_cmd) says which one means ready")
	}
	for k, v := range s.Env {
		if !svcEnvRe.MatchString(k) {
			return w("env name %q is not a valid container variable name", k)
		}
		if _, bad := s.selfValue(v); bad != "" {
			return w("env %s: unknown placeholder {%s} (a service may use {self_host} and {self_<port>_port})", k, bad)
		}
	}
	for _, a := range append(append([]string{}, s.Command...), s.ReadyCmd...) {
		if _, bad := s.selfValue(a); bad != "" {
			return w("unknown placeholder {%s} in command or ready_cmd (a service may use {self_host} and {self_<port>_port})", bad)
		}
	}
	for _, t := range s.Tmpfs {
		if !pathRe.MatchString(t) {
			return w("tmpfs path %q must be absolute and match %s", t, pathRe)
		}
	}
	if s.Snapshot == "" {
		return nil
	}
	if !pathRe.MatchString(s.Snapshot) || s.Snapshot == "/" || path.Clean(s.Snapshot) != s.Snapshot {
		return w("snapshot %q must be an absolute path to the data directory, not /, written as path.Clean writes it (no trailing slash, no . or ..), and match %s", s.Snapshot, pathRe)
	}
	for _, t := range s.Tmpfs {
		if strings.TrimRight(t, "/") == strings.TrimRight(s.Snapshot, "/") || strings.HasPrefix(t, s.Snapshot+"/") || strings.HasPrefix(t, s.Snapshot+":") {
			return w("tmpfs %q lies in the snapshot directory %q, which estol mounts itself", t, s.Snapshot)
		}
	}
	return nil
}

// placeholderSuffixes are the {name_suffix} values a service provides.
func (s Svc) placeholderSuffixes() []string {
	if len(s.cports()) == 0 { // a compose service that publishes nothing
		return nil
	}
	out := []string{"host", "port", "addr"}
	if isSQL(s.Kind) {
		return append(out, "user", "password", "database", "dsn", "url")
	}
	if s.namedPorts() {
		for _, p := range s.cports() {
			out = append(out, p.Name+"_port", p.Name+"_addr")
		}
	}
	return out
}

// values gives the placeholder values of a running service; hostPorts maps container port to host port. nil (a service
// that does not exist in this phase, e.g. redis while a golden image is built) gives empty values.
func (s Svc) values(hostPorts map[int]int) map[string]string {
	v := map[string]string{}
	for _, k := range s.placeholderSuffixes() {
		v[s.Name+"_"+k] = ""
	}
	if hostPorts == nil || len(s.cports()) == 0 {
		return v
	}
	set := func(k, x string) { v[s.Name+"_"+k] = x }
	addr := func(p int) string { return "127.0.0.1:" + strconv.Itoa(hostPorts[p]) }
	set("host", "127.0.0.1")
	first := s.cports()[0].Port
	set("port", strconv.Itoa(hostPorts[first]))
	set("addr", addr(first))
	if s.namedPorts() {
		for _, p := range s.cports() {
			set(p.Name+"_port", strconv.Itoa(hostPorts[p.Port]))
			set(p.Name+"_addr", addr(p.Port))
		}
	}
	if isSQL(s.Kind) {
		set("user", s.User)
		set("password", s.Password)
		set("database", s.Database)
		if s.Kind == "postgres" {
			u := fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", s.User, s.Password, addr(first), s.Database)
			set("dsn", u)
			set("url", u)
		} else {
			set("dsn", fmt.Sprintf("%s:%s@tcp(%s)/%s", s.User, s.Password, addr(first), s.Database)) // the Go driver form
			set("url", fmt.Sprintf("mysql://%s:%s@%s/%s", s.User, s.Password, addr(first), s.Database))
		}
	}
	return v
}

// agentEnv are the ESTOL_<SERVICE>_* variables of a running service (Up adds the AGENTBED_ twins): port, addr, dsn, and for generic services
// <portname>_port and <portname>_addr.
func (s Svc) agentEnv(hostPorts map[int]int) map[string]string {
	out := map[string]string{}
	vals := s.values(hostPorts)
	for _, k := range s.placeholderSuffixes() {
		switch k {
		case "host", "user", "password", "database", "url":
			continue
		}
		out["ESTOL_"+strings.ToUpper(s.Name)+"_"+strings.ToUpper(k)] = vals[s.Name+"_"+k]
	}
	return out
}

// tmpfsSize leaves room under the memory limit for the engine itself: the data directory counts against the limit with
// what the service uses, so it must not be allowed the whole limit. It does not make an OOM kill impossible (MongoDB at
// 1 GiB was killed while loading), only the tmpfs alone cannot cause one.
func tmpfsSize(mem string) string { return strconv.Itoa(tmpfsMiB(mem)) + "m" }

func tmpfsMiB(mem string) int {
	return max(memoryMiB(mem)-192, 128)
}

// envArgs are the -e options of a generic service, placeholders of its own filled in.
func (s Svc) envArgs() []string {
	keys := slices.Sorted(maps.Keys(s.Env))
	var out []string
	for _, k := range keys {
		v, _ := s.selfValue(s.Env[k])
		out = append(out, "-e", k+"="+v)
	}
	return out
}

// memoryMiB converts 512m / 1g.
func memoryMiB(mem string) int {
	n := atoi(mem[:len(mem)-1])
	if mem[len(mem)-1] == 'g' {
		n *= 1024
	}
	return n
}

// tcpProbe is nil when something accepts a connection on addr and does not drop it at once: a port that docker
// publishes before the process inside listens accepts and then closes or resets.
func tcpProbe(addr string) error {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var b [1]byte
	_, err = c.Read(b[:])
	if err == nil {
		return nil // the server spoke first (mysql, smtp)
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return nil // quiet but still open: it waits for the client to speak first (http, redis)
	}
	return fmt.Errorf("%s accepted the connection and closed it: %v", addr, err)
}

func tcpReady(addr string) bool { return tcpProbe(addr) == nil }
