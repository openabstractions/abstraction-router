package router

import (
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fixture is a machine made of files and variables only.
type fixture struct {
	files  map[string]string
	env    map[string]string
	logged []string
}

func (f *fixture) probeEnv(goos string) ProbeEnv {
	home := "/home/person"
	if goos == "windows" {
		home = `C:\Users\person`
	}
	return ProbeEnv{GOOS: goos, Home: home, AppData: `C:\Users\person\AppData\Roaming`,
		Getenv: func(name string) string { return f.env[name] },
		ReadFile: func(path string) ([]byte, error) {
			body, ok := f.files[path]
			if !ok {
				return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
			}
			if body == "<denied>" {
				return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
			}
			return []byte(body), nil
		},
		Stat: func(path string) bool { _, ok := f.files[path]; return ok },
		Log:  func(product, reason string) { f.logged = append(f.logged, product+": "+reason) }}
}

// declaredBase is the address Probe gives kind, and its source.
func declaredBase(env ProbeEnv, kind string) Declaration {
	for _, d := range Probe(env) {
		if d.Product == kind {
			return d
		}
	}
	return Declaration{}
}

// Core's kinds read each server's record from data: an Ollama env probe,
// an LM Studio port and interface pair, and a Docker switch or plugin.
func TestCoreProbesReadEachRecordFromData(t *testing.T) {
	useCoreHostKinds(t)
	for _, c := range []struct {
		name, goos, kind string
		f                fixture
		base             string
	}{
		{"ollama host and port", "linux", "ollama", fixture{env: map[string]string{"OLLAMA_HOST": "127.0.0.1:11500"}}, "http://127.0.0.1:11500"},
		{"ollama bind all", "linux", "ollama", fixture{env: map[string]string{"OLLAMA_HOST": "0.0.0.0"}}, "http://127.0.0.1:11434"},
		{"ollama ipv6 unspecified", "linux", "ollama", fixture{env: map[string]string{"OLLAMA_HOST": "[::]:9000"}}, "http://[::1]:9000"},
		{"lm studio new layout", "linux", "lmstudio", fixture{files: map[string]string{"/home/person/.lmstudio/.internal/http-server-config.json": `{"port":41343,"networkInterface":"0.0.0.0","cors":false}`}}, "http://127.0.0.1:41343"},
		{"lm studio old layout", "darwin", "lmstudio", fixture{files: map[string]string{"/home/person/.cache/lm-studio/.internal/http-server-config.json": `{"port":2345}`}}, "http://127.0.0.1:2345"},
		{"lm studio windows", "windows", "lmstudio", fixture{files: map[string]string{`C:\Users\person\.lmstudio\.internal\http-server-config.json`: `{"port":1300,"networkInterface":"127.0.0.1"}`}}, "http://127.0.0.1:1300"},
		{"docker desktop windows", "windows", "docker-model-runner", fixture{files: map[string]string{`C:\Users\person\AppData\Roaming\Docker\settings-store.json`: `{"EnableInferenceTCP":true}`}}, "http://127.0.0.1:12434"},
		{"docker desktop macos", "darwin", "docker-model-runner", fixture{files: map[string]string{"/home/person/Library/Group Containers/group.com.docker/settings-store.json": `{"EnableInferenceTCP":true}`}}, "http://127.0.0.1:12434"},
		{"docker engine plugin", "linux", "docker-model-runner", fixture{files: map[string]string{"/usr/libexec/docker/cli-plugins/docker-model": ""}}, "http://127.0.0.1:12434"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := declaredBase(c.f.probeEnv(c.goos), c.kind)
			if d.Base != c.base || d.Source == "default" || d.Source == "" || len(c.f.logged) != 0 {
				t.Fatalf("declaration %+v, logged %v; want %s", d, c.f.logged, c.base)
			}
		})
	}
}

// A missing, switched-off or malformed record declares no host; a malformed
// one logs why.
func TestNoRecordDeclaresNoHost(t *testing.T) {
	useCoreHostKinds(t)
	f := &fixture{}
	if hosts := Declared(f.probeEnv("linux")); len(hosts) != 0 || len(f.logged) != 0 {
		t.Fatalf("declared %+v, logged %v", hosts, f.logged)
	}
	f.files = map[string]string{`C:\Users\person\AppData\Roaming\Docker\settings-store.json`: `{"EnableInferenceTCP":false}`}
	if hosts := Declared(f.probeEnv("windows")); len(hosts) != 0 {
		t.Fatalf("host-side TCP off still declared %+v", hosts)
	}
	f.files = map[string]string{"/home/person/.lmstudio/.internal/http-server-config.json": `{"port":0}`}
	f.env = map[string]string{"OLLAMA_HOST": "127.0.0.1:99999"}
	if hosts := Declared(f.probeEnv("linux")); len(hosts) != 0 || len(f.logged) != 2 {
		t.Fatalf("declared %+v, logged %v", hosts, f.logged)
	}
	f.logged = nil
	f.env = map[string]string{"OLLAMA_HOST": "127.0.0.1:9999"}
	f.files = map[string]string{"/home/person/.lmstudio/.internal/http-server-config.json": `{"port":4321}`}
	var names []string
	for _, h := range Declared(f.probeEnv("linux")) {
		names = append(names, h.Name+"="+h.Base+"/"+h.DeclaredBy)
	}
	if strings.Join(names, " ") != "lmstudio=http://127.0.0.1:4321/lmstudio ollama=http://127.0.0.1:9999/ollama" {
		t.Fatalf("declared hosts %v", names)
	}
}

// Probing opens no connection, and a router over the declared hosts surveys
// only the addresses the products recorded: a server on a port nobody
// recorded sees nothing.
func TestNothingOpensAPortTheProductDidNotRecord(t *testing.T) {
	useCoreHostKinds(t)
	var recorded, unrecorded atomic.Int64
	count := func(n *atomic.Int64) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n.Add(1)
			w.Write([]byte(`{"models":[],"data":[]}`))
		}))
		t.Cleanup(s.Close)
		return s
	}
	lmstudio := count(&recorded)
	stray := count(&unrecorded)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(lmstudio.URL, "http://"))
	f := &fixture{files: map[string]string{"/home/person/.lmstudio/.internal/http-server-config.json": `{"port":` + port + `}`},
		env: map[string]string{"OLLAMA_HOST": strings.TrimPrefix(lmstudio.URL, "http://")}}
	hosts := Declared(f.probeEnv("linux"))
	if recorded.Load() != 0 || unrecorded.Load() != 0 {
		t.Fatal("probing opened a connection")
	}
	bases := map[string]bool{}
	for _, h := range hosts {
		bases[h.Base] = true
	}
	if bases[stray.URL] || !bases[lmstudio.URL] {
		t.Fatalf("declared bases %v", bases)
	}
	New(hosts...).Survey()
	if recorded.Load() == 0 || unrecorded.Load() != 0 {
		t.Fatalf("survey reached recorded %d, unrecorded %d", recorded.Load(), unrecorded.Load())
	}
}

// A declared host lists its declared_by through the router's host states.
func TestHostsCarryDeclaredBy(t *testing.T) {
	useCoreHostKinds(t)
	base := serve(t, map[string]string{"/engines/v1/models": `{"data":[{"id":"ai/smollm2"}]}`})
	h := DockerModelRunner(base)
	h.DeclaredBy = "docker-model-runner"
	r := New(h)
	r.Survey()
	states, _, _, _, _ := r.Residency(false)
	if len(states) != 1 || states[0].DeclaredBy != "docker-model-runner" || !states[0].Up || states[0].Installed != 1 {
		t.Fatalf("states %+v", states)
	}
	if d, _ := r.Route(Request{Model: "ai/smollm2"}); d.Verdict != WouldLoad || d.Endpoint != "" {
		t.Fatalf("route %+v", d)
	}
}
