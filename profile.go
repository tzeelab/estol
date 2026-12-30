package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Profile says how one repo's tests find their databases, caches and ports. It is read from .estol.json (or the old name .agentbed.json): a list of
// services, or (older profiles) the pg_* and redis_* fields, which become the services pg and redis.
type Profile struct {
	Name       string             `json:"name"`
	Services   map[string]Service `json:"services"`
	Migrate    [][]string         `json:"migrate"`   // host commands run in the repo, with Env pointing at the build instance
	KeyPaths   []string           `json:"key_paths"` // files or dirs whose content decides when the golden images are rebuilt
	Env        map[string]string  `json:"env"`
	Compose    *Compose           `json:"compose"`     // take the services from a compose file instead (compose.go)
	AfterReady [][]string         `json:"after_ready"` // host commands run in the repo once per lease, when its services are ready
	Ports      int                `json:"ports"`       // free host ports reserved for the agent's own servers: {port0}, {port1}, ...
	WeightMiB  int                `json:"weight_mib"`  // MiB a lease of this profile is budgeted at least (0: not declared); see leaseWeightMiB

	// older spelling of services pg (postgres) and redis
	PGImage     string   `json:"pg_image"`
	RedisImage  string   `json:"redis_image"` // "none": no Redis
	PGUser      string   `json:"pg_user"`
	PGPassword  string   `json:"pg_password"`
	PGDatabase  string   `json:"pg_database"`
	Databases   []string `json:"databases"`
	InitSQL     []string `json:"init_sql_files"`
	PGArgs      []string `json:"pg_args"`
	PGMemory    string   `json:"pg_memory"`
	RedisMemory string   `json:"redis_memory"`

	Svcs []Svc `json:"-"` // the services after normalisation, sorted by name: what the rest of estol reads
}

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9]+([_-][a-z0-9]+)*$`) // a valid docker repository component (no two separators in a row); length checked apart
	dbRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,60}$`)
	passRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,60}$`)
	envRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	placeRe = regexp.MustCompile(`\{([a-z_0-9]+)\}`)
	memRe   = regexp.MustCompile(`^[0-9]+[mg]$`)
)

func isPortPlaceholder(n string) bool {
	return len(n) == 5 && strings.HasPrefix(n, "port") && n[4] >= '0' && n[4] <= '7'
}

// relPath is nil for a path that is relative and stays inside the repo.
func relPath(f string) error {
	if c := filepath.Clean(f); f == "" || filepath.IsAbs(f) || c == ".." || strings.HasPrefix(c, "../") {
		return fmt.Errorf("path %q must be relative and inside the repo", f)
	}
	return nil
}

func (p Profile) legacyFieldsSet() []string {
	var out []string
	add := func(name string, set bool) {
		if set {
			out = append(out, name)
		}
	}
	add("pg_image", p.PGImage != "")
	add("redis_image", p.RedisImage != "")
	add("pg_user", p.PGUser != "")
	add("pg_password", p.PGPassword != "")
	add("pg_database", p.PGDatabase != "")
	add("databases", len(p.Databases) > 0)
	add("init_sql_files", len(p.InitSQL) > 0)
	add("pg_args", p.PGArgs != nil)
	add("pg_memory", p.PGMemory != "")
	add("redis_memory", p.RedisMemory != "")
	return out
}

// normalise turns the profile's services, or the older pg_* and redis_* fields, into p.Svcs with defaults filled in.
func (p *Profile) normalise() error {
	if p.Compose != nil {
		if p.Services != nil || len(p.legacyFieldsSet()) > 0 {
			return fmt.Errorf("compose together with services (or pg_* and redis_* fields): a profile takes its services from one place")
		}
		return p.Compose.validate() // p.Svcs is filled when the file is read: resolveCompose
	}
	svcs := map[string]Service{}
	if p.Services != nil {
		if l := p.legacyFieldsSet(); len(l) > 0 {
			return fmt.Errorf("services together with %s: move them into the services (pg_* and redis_* only belong to profiles without services)", strings.Join(l, ", "))
		}
		if len(p.Services) == 0 {
			return fmt.Errorf("services is empty: name at least one (postgres, mysql, redis or generic)")
		}
		svcs = p.Services
	} else {
		svcs["pg"] = Service{Kind: "postgres", Image: p.PGImage, User: p.PGUser, Password: p.PGPassword, Database: p.PGDatabase,
			Databases: p.Databases, InitSQL: p.InitSQL, Args: p.PGArgs, Memory: p.PGMemory}
		if p.RedisImage != "none" {
			svcs["redis"] = Service{Kind: "redis", Image: p.RedisImage, Memory: p.RedisMemory}
		}
	}
	if len(svcs) > 8 {
		return fmt.Errorf("%d services: at most 8", len(svcs))
	}
	names := slices.Sorted(maps.Keys(svcs))
	p.Svcs = nil
	for _, n := range names {
		s := Svc{Name: n, Service: svcs[n]}
		if !svcNameRe.MatchString(n) {
			return fmt.Errorf("service name %q must match %s", n, svcNameRe)
		}
		if err := s.applicable(); err != nil {
			return err
		}
		s.fill()
		if err := s.validate(); err != nil {
			return err
		}
		s.order = portOrder(s.Ports)
		p.Svcs = append(p.Svcs, s)
	}
	return nil
}

// Placeholders lists every {name} an env value may use, with the service or source it comes from.
func (p Profile) Placeholders() []string {
	out := []string{"lease"}
	if p.Compose != nil {
		out = append(out, "project")
	}
	for i := 0; i < p.Ports; i++ {
		out = append(out, "port"+strconv.Itoa(i))
	}
	for _, s := range p.Svcs {
		for _, k := range s.placeholderSuffixes() {
			out = append(out, s.Name+"_"+k)
		}
	}
	return out
}

func (p *Profile) validate() error {
	if !nameRe.MatchString(p.Name) || len(p.Name) > 40 {
		return fmt.Errorf("profile name %q must match %s", p.Name, nameRe)
	}
	if p.Ports < 0 || p.Ports > 8 {
		return fmt.Errorf("ports must be 0 to 8")
	}
	if p.WeightMiB < 0 || p.WeightMiB > maxWeightMiB {
		return fmt.Errorf("weight_mib must be between 0 (not declared) and %d", maxWeightMiB)
	}
	if err := p.normalise(); err != nil {
		return err
	}
	if err := p.checkEnv(); err != nil {
		return err
	}
	for _, kp := range p.KeyPaths {
		if err := relPath(kp); err != nil {
			return err
		}
	}
	for _, c := range append(append([][]string{}, p.Migrate...), p.AfterReady...) {
		if len(c) == 0 || c[0] == "" {
			return fmt.Errorf("empty migrate or after_ready command")
		}
	}
	if len(p.Migrate) > 0 && p.Compose != nil {
		return fmt.Errorf("migrate fills golden images, which the services of a compose file do not have: use after_ready, which runs in every lease")
	}
	if len(p.Migrate) > 0 && len(p.KeyPaths) == 0 {
		return fmt.Errorf("migrate needs key_paths: the files it reads, so the golden image is rebuilt when they change (otherwise a stale image is reused for ever)")
	}
	if len(p.Migrate) > 0 && len(p.snapshotSvcs()) == 0 {
		return fmt.Errorf("migrate needs a service with a golden image to run against: postgres, mysql, or a generic service with a snapshot")
	}
	return nil
}

// checkEnv checks the names and the placeholders of Env. The ports of a compose service are only known once the file
// is read: until then any port of a listed service passes, and resolveCompose checks again.
func (p Profile) checkEnv() error {
	known := map[string]bool{}
	for _, n := range p.Placeholders() {
		known[n] = true
	}
	for k, v := range p.Env {
		if !envRe.MatchString(k) {
			return fmt.Errorf("env name %q is not a valid variable name", k)
		}
		for _, m := range placeRe.FindAllStringSubmatch(v, -1) {
			n := m[1]
			if known[n] || (p.Compose != nil && p.Svcs == nil && p.Compose.mayHave(n)) {
				continue
			}
			if isPortPlaceholder(n) {
				return fmt.Errorf("env %s uses {%s} but ports is %d", k, n, p.Ports)
			}
			return fmt.Errorf("env %s: unknown placeholder {%s} (known: %s)", k, n, strings.Join(p.Placeholders(), " "))
		}
	}
	return nil
}

// snapshotSvcs are the services that have a golden image.
func (p Profile) snapshotSvcs() []Svc {
	var out []Svc
	for _, s := range p.Svcs {
		if s.snapshot() {
			out = append(out, s)
		}
	}
	return out
}

// gitRoot is the nearest directory from dir upwards that holds a .git (a directory, or a file in a worktree), or "".
func gitRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

// LoadProfile reads path, or finds .estol.json (else .agentbed.json) from dir upwards when path is empty. The search stops at the git root,
// so a worktree never picks up the profile of the checkout around it. It returns the repo dir: where the profile was
// found; with an explicit path, the git root of dir (or dir itself outside git).
func LoadProfile(path, dir string) (Profile, string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Profile{}, "", err
	}
	root := gitRoot(abs) // "" outside git: then only this directory is searched, never its parents
	repoDir := root
	if repoDir == "" {
		repoDir = abs
	}
	explicit := path != ""
	if !explicit {
		d := abs
		for {
			found := false
			for _, name := range []string{".estol.json", ".agentbed.json"} {
				c := filepath.Join(d, name)
				if _, err := os.Stat(c); err == nil {
					path, repoDir, found = c, d, true
					break
				}
			}
			if found {
				break
			}
			if root == "" || d == root || filepath.Dir(d) == d {
				return Profile{}, "", fmt.Errorf("no .estol.json (or .agentbed.json) in %s (searched up to the git root; outside a git checkout only the current directory); pass --profile", dir)
			}
			d = filepath.Dir(d)
		}
	}
	// One open and one fstat: what is checked is what is read, even if the path is swapped in between.
	f, err := os.Open(path)
	if err != nil {
		return Profile{}, "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Profile{}, "", err
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return Profile{}, "", fmt.Errorf("%s is world-writable: its migrate commands run on this machine, so anyone could change what runs (chmod o-w)", path)
	}
	if !explicit {
		link, lerr := os.Lstat(path)
		dir, derr := os.Stat(filepath.Dir(path))
		if lerr != nil || derr != nil {
			return Profile{}, "", fmt.Errorf("%s: cannot check who owns it: %v %v", path, lerr, derr)
		}
		if why := untrustedProfile(fi, link, dir); why != "" {
			return Profile{}, "", fmt.Errorf("%s is not trusted (%s): its migrate commands would run as you. Read it, then pass it with --profile FILE", path, why)
		}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return Profile{}, "", err
	}
	var p Profile
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Profile{}, "", fmt.Errorf("%s: %v", path, err)
	}
	if err := p.validate(); err != nil {
		return Profile{}, "", fmt.Errorf("%s: %v", path, err)
	}
	return p, repoDir, nil
}

// ownedByUserOrRoot says whether a file belongs to the user running estol or to root.
func ownedByUserOrRoot(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return st.Uid == uint32(os.Geteuid()) || st.Uid == 0
}

// untrustedProfile says why a profile found by searching upwards must not be used, or "" when it may. The file, the
// symlink that names it (if any) and the directory that holds it must belong to the user running estol or to root, and
// the directory must not be world-writable: otherwise another local user could plant a profile, or a link or hard link to
// one of yours, in a shared parent directory and decide which commands run and where. Group-writable is allowed (many
// systems give each user a private group). A file named with --profile is the user's own choice and is not checked.
func untrustedProfile(file, link, dir os.FileInfo) string {
	switch {
	case !ownedByUserOrRoot(file):
		return "the file belongs to another user"
	case !ownedByUserOrRoot(link):
		return "the link that names it belongs to another user"
	case !ownedByUserOrRoot(dir):
		return "its directory belongs to another user"
	case dir.Mode().Perm()&0o002 != 0:
		return "its directory is world-writable"
	}
	return ""
}

// Expand fills the {placeholders} of Env. A placeholder without a value is an error.
func (p Profile) Expand(vals map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range p.Env {
		var bad string
		r := placeRe.ReplaceAllStringFunc(v, func(m string) string {
			n := m[1 : len(m)-1]
			x, ok := vals[n]
			if !ok && bad == "" {
				bad = n
			}
			return x
		})
		if bad != "" {
			return nil, fmt.Errorf("env %s: no value for {%s}", k, bad)
		}
		out[k] = r
	}
	return out, nil
}

// GoldenKey hashes everything that decides what the golden images contain: the snapshot services, the migrate
// commands and what they read, and the image ids (the same tag can name a new image).
func GoldenKey(p Profile, repo string, imageIDs map[string]string) (string, error) {
	h := sha256.New()
	snap := p.snapshotSvcs()
	b, _ := json.Marshal(struct {
		V        int
		Svcs     []Svc
		Migrate  [][]string
		KeyPaths []string
		Env      map[string]string
	}{2, snap, p.Migrate, p.KeyPaths, p.Env}) // map keys are sorted by encoding/json
	h.Write(b)
	ids := make([]string, 0, len(snap))
	paths := append([]string{}, p.KeyPaths...)
	for _, s := range snap {
		ids = append(ids, s.Name+"="+imageIDs[s.Name])
		paths = append(paths, s.InitSQL...)
	}
	h.Write([]byte("\x00img:" + strings.Join(ids, ",")))
	slices.Sort(paths)
	for _, kp := range paths {
		root := filepath.Join(repo, kp)
		if _, err := os.Stat(root); err != nil {
			return "", fmt.Errorf("key path %s: %v", kp, err)
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(repo, path)
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "\x00file:%s:%d\x00", rel, len(data))
			h.Write(data)
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
