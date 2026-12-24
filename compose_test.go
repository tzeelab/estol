package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// These tests work on the JSON that `docker compose config` prints, so they need no docker.

func composeModel(t *testing.T, body string) object {
	t.Helper()
	var m object
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return m
}

func TestComposeProfile(t *testing.T) {
	d := t.TempDir()
	p := loadJSON(t, d, `{"name":"x","ports":1,"compose":{"files":["c.yml"],"services":{"db":{"service":"account_db"},"s3":{}}},
		"after_ready":[["true"]],"env":{"A":"{db_addr}","B":"{s3_9001_port}","C":"{project}","D":"{port0}"}}`)
	if len(p.Svcs) != 0 || p.Compose == nil || p.Compose.target("db") != "account_db" || p.Compose.target("s3") != "s3" {
		t.Fatalf("a compose profile has no default services: %+v", p)
	}
	for want, body := range map[string]string{
		"one place":                 `{"name":"x","services":{"r":{"kind":"redis"}},"compose":{"files":["c.yml"],"services":{"a":{}}}}`,
		"one place ":                `{"name":"x","pg_user":"u","compose":{"files":["c.yml"],"services":{"a":{}}}}`,
		"files is required":         `{"name":"x","compose":{"services":{"a":{}}}}`,
		"inside the repo":           `{"name":"x","compose":{"files":["../c.yml"],"services":{"a":{}}}}`,
		"must name 1 to 16":         `{"name":"x","compose":{"files":["c.yml"]}}`,
		`give the one of the`:       `{"name":"x","compose":{"files":["c.yml"],"services":{"account_db":{}}}}`,
		"same service":              `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{},"b":{"service":"a"}}}}`,
		"looks like 512m":           `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"memory":"lots"}}}}`,
		"1 to 600":                  `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"ready_timeout":601}}}}`,
		"has no port_vars":          `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"once":true,"port_vars":{"P":1}}}}}`,
		"also set by":               `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"port_vars":{"P":1}},"b":{"port_vars":{"P":2}}}}}`,
		"unknown field":             `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{"snapshot":"/data"}}}}`,
		"use after_ready":           `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{}}},"migrate":[["true"]],"key_paths":["m"]}`,
		"unknown placeholder {b_ad": `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{}}},"env":{"V":"{b_addr}"}}`,
		"unknown placeholder {a_ds": `{"name":"x","compose":{"files":["c.yml"],"services":{"a":{}}},"env":{"V":"{a_dsn}"}}`,
		"unknown placeholder {proj": `{"name":"x","env":{"V":"{project}"}}`,
		"empty migrate or after":    `{"name":"x","after_ready":[[]]}`,
	} {
		_, _, err := LoadProfile(write(t, d, "bad.json", body), d)
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
}

func TestCheckComposeRefusesWhatLeasesWouldShare(t *testing.T) {
	d := t.TempDir()
	file := write(t, d, "f", "x")
	one := Compose{Files: []string{"c.yml"}, Services: map[string]ComposeSvc{"a": {Memory: "64m"}}}
	ok := func(name, services, top string, c Compose) []Svc {
		t.Helper()
		svcs, _, problems := checkCompose(composeModel(t, `{"services":{`+services+`}`+top+`}`), c)
		if len(problems) > 0 {
			t.Errorf("%s must be accepted: %v", name, problems)
		}
		return svcs
	}
	ok("plain", `"a":{"image":"i"}`, ``, one)
	ok("network_mode bridge", `"a":{"image":"i","network_mode":"bridge"}`, ``, one)
	ok("replicas 1", `"a":{"image":"i","scale":1,"deploy":{"replicas":1}}`, ``, one)
	ok("read-only mount", `"a":{"image":"i","volumes":[{"type":"bind","source":"`+file+`","target":"/f","read_only":true}]}`, ``, one)
	ok("an unused external volume", `"a":{"image":"i"}`, `,"volumes":{"v":{"external":true}}`, one)
	ok("a service that is not listed", `"a":{"image":"i"},"z":{"network_mode":"host"}`, ``, one)

	for _, c := range []struct{ want, services, top string }{
		{"no image", `"a":{}`, ``},
		{"estol does not build", `"a":{"build":{"context":"."}}`, ``},
		{"network_mode: host", `"a":{"image":"i","network_mode":"host"}`, ``},
		{"network_mode: container:x", `"a":{"image":"i","network_mode":"container:x"}`, ``},
		{"pid: host", `"a":{"image":"i","pid":"host"}`, ``},
		{"ipc: host", `"a":{"image":"i","ipc":"host"}`, ``},
		{"uts: host", `"a":{"image":"i","uts":"host"}`, ``},
		{"external_links", `"a":{"image":"i","external_links":["x"]}`, ``},
		{"volumes_from container:x", `"a":{"image":"i","volumes_from":["container:x"]}`, ``},
		{"use_api_socket", `"a":{"image":"i","use_api_socket":true}`, ``},
		{"3 replicas", `"a":{"image":"i","scale":3}`, ``},
		{"2 replicas", `"a":{"image":"i","deploy":{"replicas":2}}`, ``},
		{"0 replicas", `"a":{"image":"i","scale":0}`, ``},
		{"port 53/udp", `"a":{"image":"i","ports":[{"target":53,"protocol":"udp"}]}`, ``},
		{"ipv4_address 10.0.0.2", `"a":{"image":"i","networks":{"n":{"ipv4_address":"10.0.0.2"}}}`, `,"networks":{"n":{}}`},
		{"network n: it is external", `"a":{"image":"i","networks":{"n":null}}`, `,"networks":{"n":{"external":true}}`},
		{"network n: it has a fixed subnet", `"a":{"image":"i","networks":{"n":null}}`, `,"networks":{"n":{"ipam":{"config":[{"subnet":"10.0.0.0/24"}]}}}`},
		{"the bridge br9", `"a":{"image":"i","networks":{"n":null}}`, `,"networks":{"n":{"driver_opts":{"com.docker.network.bridge.name":"br9"}}}`},
		{"volume v: it is external", `"a":{"image":"i","volumes":[{"type":"volume","source":"v","target":"/d"}]}`, `,"volumes":{"v":{"external":true}}`},
		{"volume v: its driver_opts name /srv", `"a":{"image":"i","volumes":[{"type":"volume","source":"v","target":"/d"}]}`, `,"volumes":{"v":{"driver_opts":{"type":"none","o":"bind","device":"/srv"}}}`},
		{"control the docker daemon", `"a":{"image":"i","volumes":[{"type":"bind","source":"/var/run/docker.sock","target":"/s","read_only":true}]}`, ``},
		{"control the docker daemon", `"a":{"image":"i","volumes":[{"type":"bind","source":"/","target":"/host"}]}`, ``},
		{"is not there", `"a":{"image":"i","volumes":[{"type":"bind","source":"` + d + `/nope","target":"/x"}]}`, ``},
		{"service b: a needs it", `"a":{"image":"i","depends_on":{"b":{"condition":"service_started","required":true}}},"b":{"image":"i"}`, ``},
		{"service b: a needs it", `"a":{"image":"i","network_mode":"service:b"},"b":{"image":"i"}`, ``},
		{"service c: b needs it", `"a":{"image":"i","links":["b:x"]},"b":{"image":"i","volumes_from":["c:ro"]},"c":{"image":"i"}`, ``},
	} {
		_, _, problems := checkCompose(composeModel(t, `{"services":{`+c.services+`}`+c.top+`}`), one)
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s %s: want %q, got %q", c.services, c.top, c.want, problems)
		}
	}

	// every problem at once, not one per run
	none := Compose{Services: map[string]ComposeSvc{"a": {}, "b": {}}}
	if _, _, problems := checkCompose(composeModel(t, `{"services":{"a":{"image":"i","pid":"host"},"b":{"image":"i"}}}`), none); len(problems) != 3 {
		t.Errorf("want pid of a, and no memory limit for a and b: %q", problems)
	}
	vars := Compose{Services: map[string]ComposeSvc{"a": {Memory: "64m", PortVars: map[string]int{"P": 81}}}}
	if _, _, problems := checkCompose(composeModel(t, `{"services":{"a":{"image":"i","ports":[{"target":80}]}}}`), vars); len(problems) != 1 || !strings.Contains(problems[0], "no container port 81") {
		t.Errorf("port_vars must name a published container port: %q", problems)
	}

	// an optional dependency that is not listed is left out; what a service waits for to complete is a job
	m := composeModel(t, `{"services":{"a":{"image":"i","depends_on":{"opt":{"condition":"service_started","required":false},"init":{"condition":"service_completed_successfully","required":true}}},"opt":{"image":"i"},"init":{"image":"i","mem_limit":"1048577"}}}`)
	svcs, _, problems := checkCompose(m, Compose{Services: map[string]ComposeSvc{"a": {Memory: "64m"}, "init": {}}})
	if len(problems) > 0 || len(svcs) != 2 || svcs[0].once || !svcs[1].once {
		t.Errorf("%+v %v", svcs, problems)
	}
	if svcs[1].Memory != "2m" { // rounded up
		t.Errorf("the limit of the compose file: %s", svcs[1].Memory)
	}
	if deps := obj(obj(obj(m["services"])["a"])["depends_on"]); obj(m["services"])["opt"] != nil || deps["opt"] != nil || deps["init"] == nil {
		t.Errorf("opt must be gone from the model: %v", m)
	}
}

func TestRewriteCompose(t *testing.T) {
	d := t.TempDir()
	file := write(t, d, "f", "x")
	c := Compose{Services: map[string]ComposeSvc{"db": {Service: "account_db", Memory: "1g"}, "mq": {Memory: "64m", PortVars: map[string]int{"P": 9324}}, "job": {Memory: "64m", Once: true}}}
	m := composeModel(t, `{"name":"proj","services":{
		"account_db":{"image":"i","container_name":"app-db","restart":"always","build":{"context":"."},"profiles":["x"],"pull_policy":"always","scale":1,
			"labels":{"mine":"1","agentbed.role":"other"},"environment":{"PW":"a$$b"},"mem_reservation":"99","memswap_limit":"99",
			"deploy":{"replicas":1,"resources":{"limits":{"cpus":0.5,"memory":"268435456"}},"restart_policy":{"condition":"any"}},
			"ports":[{"mode":"ingress","target":3306,"published":"3306","protocol":"tcp"},{"host_ip":"0.0.0.0","target":3306,"published":"3307","protocol":"tcp"}],
			"volumes":[{"type":"volume","source":"v","target":"/d"},{"type":"bind","source":"`+file+`","target":"/f"}],
			"healthcheck":{"test":["CMD","true"]},"networks":{"default":null}},
		"mq":{"image":"i","ports":[{"target":9324,"published":"9324","protocol":"tcp"}],"restart":"on-failure"},
		"job":{"image":"i","ports":[{"target":80,"published":"80"}]}},
		"networks":{"default":{"name":"proj_default","ipam":{}}},"volumes":{"v":{"name":"shared"}}}`)
	svcs, notes, problems := checkCompose(m, c)
	if len(problems) > 0 || len(notes) != 1 || !strings.Contains(notes[0], "account_db:/f") {
		t.Fatalf("problems %q notes %q", problems, notes)
	}
	l := Lease{ID: "0123abcd", Profile: "p", Created: time.Unix(1, 0), Expires: time.Unix(2, 0), StartBy: time.Unix(3, 0), Weight: 500, Want: []string{"db", "mq"}}
	rewriteCompose(m, svcs, l, map[string]map[int]int{"mq": {9324: 41234}}, nil, true)

	b, _ := json.Marshal(m)
	for _, gone := range []string{`"proj"`, "proj_default", `"shared"`, "app-db", `"3306"`, `"3307"`, "0.0.0.0", `"always"`, "build", "profiles", "pull_policy", "mem_reservation", "memswap_limit", "replicas", "restart_policy", "268435456", `"80"`} {
		if strings.Contains(string(b), gone) {
			t.Errorf("%s must be gone: %s", gone, b)
		}
	}
	s := obj(obj(m["services"])["account_db"])
	lab := obj(s["labels"])
	if s["container_name"] != "agentbed-0123abcd-db" || m["name"] != "agentbed-0123abcd" || s["mem_limit"] != "1073741824" || s["restart"] != "no" {
		t.Errorf("%v", s)
	}
	if lab["mine"] != "1" || lab[lRole] != "svc" || lab[vLease] != "0123abcd" || lab[vService] != "db" || lab[vServices] != "db,mq" || lab[vWeight] != "500" || lab[vStartBy] != "3" {
		t.Errorf("labels: %v", lab)
	}
	if obj(s["environment"])["PW"] != "a$$b" { // compose reads the model again: the $ must stay escaped
		t.Errorf("environment: %v", s["environment"])
	}
	if ports := list(s["ports"]); len(ports) != 1 || obj(ports[0])["host_ip"] != "127.0.0.1" || obj(ports[0])["published"] != nil {
		t.Errorf("one free loopback port for a container port that is published twice: %v", ports)
	}
	if v := list(s["volumes"]); obj(v[1])["read_only"] != true || obj(v[0])["read_only"] != nil {
		t.Errorf("only the bind mount is read-only: %v", v)
	}
	if str(obj(obj(obj(s["deploy"])["resources"])["limits"])["cpus"]) != "0.5" {
		t.Errorf("the cpu limit stays: %v", s["deploy"])
	}
	mq := obj(obj(m["services"])["mq"])
	if obj(list(mq["ports"])[0])["published"] != "41234" || mq["restart"] != "on-failure" || mq["healthcheck"] != nil {
		t.Errorf("%v", mq)
	}
	if obj(obj(m["services"])["job"])["ports"] != nil {
		t.Error("a job publishes nothing")
	}
	for _, x := range []any{obj(m["networks"])["default"], obj(m["volumes"])["v"]} {
		if obj(x)["name"] != nil || obj(obj(x)["labels"])[vLease] != "0123abcd" {
			t.Errorf("a network or volume without the lease's label cannot be cleaned up: %v", x)
		}
	}
}

func TestQuickHealth(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{"test":["CMD","x"]}`, `{"start_interval":"500ms","start_period":"1m0s","test":["CMD","x"]}`},
		{`{"test":["CMD","x"],"interval":"30s","start_period":"5m0s"}`, `{"interval":"30s","start_interval":"500ms","start_period":"5m0s","test":["CMD","x"]}`},
		{`{"test":["CMD","x"],"interval":"100ms"}`, `{"interval":"100ms","start_interval":"100ms","start_period":"1m0s","test":["CMD","x"]}`},
		{`{"test":["NONE"]}`, `{"test":["NONE"]}`},
		{`{"disable":true}`, `{"disable":true}`},
		{`{}`, `{"start_interval":"500ms","start_period":"1m0s"}`}, // the image's own check
	} {
		b, _ := json.Marshal(quickHealth(composeModel(t, c.in), time.Minute))
		if string(b) != c.want {
			t.Errorf("%s: got %s want %s", c.in, b, c.want)
		}
	}
}

func TestComposeStateJudge(t *testing.T) {
	st := parseComposeState(`running|0|healthy|{"3306/tcp":[{"HostIp":"127.0.0.1","HostPort":"41001"}],"33060/tcp":null}`)
	if st.status != "running" || st.health != "healthy" || !reflect.DeepEqual(st.ports, map[int]int{3306: 41001}) {
		t.Fatalf("%+v", st)
	}
	svc, job := Svc{}, Svc{once: true}
	for _, c := range []struct {
		line string
		s    Svc
		want verdict
	}{
		{"created|0||{}", svc, svcWaiting},
		{"running|0||{}", svc, svcReady}, // nothing published, no check: running is all there is to know
		{"running|0|starting|{}", svc, svcWaiting},
		{"running|0|unhealthy|{}", svc, svcFailed},
		{"exited|0||{}", svc, svcFailed},
		{"restarting|1||{}", job, svcWaiting},
		{"running|0||{}", job, svcWaiting},
		{"exited|0||{}", job, svcReady},
		{"exited|7||{}", job, svcFailed},
		{"dead|0||{}", job, svcFailed},
	} {
		if got, why := parseComposeState(c.line).judge(c.s, false); got != c.want {
			t.Errorf("%s once=%v: got %d (%s) want %d", c.line, c.s.once, got, why, c.want)
		}
	}
	db := Svc{Service: Service{Kind: "compose", Ports: map[string]int{"3306": 3306}}}
	if got, why := (composeState{status: "running", health: "healthy", ports: map[int]int{3306: 1}}).judge(db, false); got != svcWaiting || !strings.Contains(why, "3306") {
		t.Errorf("healthy, but the port does not answer: %d %s", got, why)
	}
}

// Services that wait for each other may take longer than the two minutes a young lease has.
func TestStartingLeaseIsNotReaped(t *testing.T) {
	now := time.Now()
	l := Lease{Created: now.Add(-3 * time.Minute), Expires: now.Add(time.Hour), OwnerPID: 1, StartBy: now.Add(time.Minute),
		Want: []string{"db", "es"}, Svc: map[string]*SvcState{"db": {State: "running"}, "es": {State: "created"}}}
	alive, dead := func(int) bool { return true }, func(int) bool { return false }
	if ok, why := shouldReap(l, now, alive); ok {
		t.Errorf("still starting: %s", why)
	}
	if ok, _ := shouldReap(l, now, dead); !ok {
		t.Error("its owner is gone: nobody will finish the start")
	}
	if ok, _ := shouldReap(l, now.Add(2*time.Minute), alive); !ok {
		t.Error("the time to start has passed")
	}
}

func TestReachesDocker(t *testing.T) {
	d := t.TempDir()
	link := filepath.Join(d, "s")
	if err := os.Symlink(write(t, d, "docker.sock", ""), link); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{link: true, "/private/var/run": true, "/var/run/docker.sock": true, "/home/me/.colima/x/docker.sock": true, "/": true, "/var/run": true, "/run/": true, "/srv/conf": false, "/var/running": false} {
		if reachesDocker(p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
}
