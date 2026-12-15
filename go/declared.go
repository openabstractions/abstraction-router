package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// DeclaredByDefault marks a host at its kind's documented address, which
// no record on this machine confirmed. A host a probe found is declared by
// its kind's name. The router reads each server's own record of its address
// and never scans a port, listens for multicast or guesses a port the server
// did not record.
const DeclaredByDefault = "default"

// ProbeEnv is what a probe may read. Every field is explicit so a test reads
// fixtures and a runtime reads the account it runs as.
type ProbeEnv struct {
	// GOOS selects per-platform paths; empty reads as linux.
	GOOS string
	// Home is the account's home directory; empty skips every file probe.
	Home string
	// AppData is %APPDATA% on Windows; empty skips Docker Desktop there.
	AppData string
	// Getenv reads an environment variable; nil reads none.
	Getenv func(string) string
	// ReadFile reads a product's record; nil reads no file.
	ReadFile func(string) ([]byte, error)
	// Stat reports whether a file exists; nil reports none.
	Stat func(string) bool
	// Log receives the reason a probe fell back to a product's default.
	Log func(product, reason string)
}

// Declaration is one address a kind's records gave, or its documented
// default.
type Declaration struct {
	// Product is the kind's name, the declared_by word.
	Product string
	// Base is the address the router reaches the product at.
	Base string
	// Source names where Base came from: an environment variable, a file, a
	// command, or "default".
	Source string
	// Reason is why a present record was not used, or "".
	Reason string
}

func (e ProbeEnv) getenv(name string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(name)
}

func (e ProbeEnv) log(product, reason string) {
	if e.Log != nil && reason != "" {
		e.Log(product, reason)
	}
}

func (e ProbeEnv) join(parts ...string) string {
	if e.GOOS == "windows" {
		return strings.Join(parts, `\`)
	}
	return filepath.ToSlash(filepath.Join(parts...))
}

// expand turns a probe path's {home} and {appdata} into this account's
// folders, joined for env.GOOS; a path whose folder is unknown is "".
func (e ProbeEnv) expand(path string) string {
	for token, dir := range map[string]string{"{home}": e.Home, "{appdata}": e.AppData} {
		if strings.Contains(path, token) {
			if dir == "" {
				return ""
			}
			path = strings.ReplaceAll(path, token, filepath.ToSlash(dir))
		}
	}
	if e.GOOS == "windows" {
		return strings.ReplaceAll(path, "/", `\`)
	}
	return path
}

func (e ProbeEnv) goos() string {
	if e.GOOS == "" {
		return "linux"
	}
	return e.GOOS
}

// probeKind runs kind's probes in order and returns the first address one
// yields, with where it came from. ok is false when none yields one.
func probeKind(env ProbeEnv, kind wire.HostKind) (base, source string, ok bool) {
	for _, p := range kind.Probes {
		if base, source, ok := runProbe(env, kind, p); ok {
			return base, source, true
		}
	}
	return "", "", false
}

func runProbe(env ProbeEnv, kind wire.HostKind, p wire.HostProbe) (string, string, bool) {
	if p.OS != "" && p.OS != env.goos() {
		return "", "", false
	}
	if p.Requires != "" {
		path := env.expand(p.Requires)
		if path == "" || env.Stat == nil || !env.Stat(path) {
			return "", "", false
		}
	}
	source := ""
	if p.Requires != "" {
		source = env.expand(p.Requires)
	}
	var doc any
	if p.Path != "" {
		path := env.expand(p.Path)
		if path == "" || env.ReadFile == nil {
			return "", "", false
		}
		raw, err := env.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", false
		}
		if err == nil {
			err = json.Unmarshal(raw, &doc)
		}
		if err != nil {
			env.log(kind.Kind, path+": "+err.Error())
			return "", "", false
		}
		source = path
	}
	if p.WhenPointer != "" {
		var want any
		value, found := jsonPointer(doc, p.WhenPointer)
		if !found || json.Unmarshal([]byte(p.WhenEquals), &want) != nil || fmt.Sprint(value) != fmt.Sprint(want) {
			return "", "", false
		}
	}
	switch {
	case p.Env != "":
		raw := strings.TrimSpace(env.getenv(p.Env))
		if raw == "" {
			return "", "", false
		}
		base, err := addressOf(raw, kind.DefaultBase)
		if err != nil {
			env.log(kind.Kind, p.Env+" "+strconv.Quote(raw)+": "+err.Error())
			return "", "", false
		}
		return base, "env:" + p.Env, true
	case p.JSONPointer != "":
		value, found := jsonPointer(doc, p.JSONPointer)
		text, isText := value.(string)
		if !found || !isText {
			env.log(kind.Kind, source+": no address at "+p.JSONPointer)
			return "", "", false
		}
		base, err := addressOf(text, kind.DefaultBase)
		if err != nil {
			env.log(kind.Kind, source+": "+err.Error())
			return "", "", false
		}
		return base, source, true
	case p.PortPointer != "":
		value, found := jsonPointer(doc, p.PortPointer)
		port, isNumber := value.(float64)
		if !found || !isNumber || port != float64(int(port)) || port < 1 || port > 65535 {
			env.log(kind.Kind, source+": no port 1..65535")
			return "", "", false
		}
		host := "127.0.0.1"
		if p.HostPointer != "" {
			if value, found := jsonPointer(doc, p.HostPointer); found {
				if text, isText := value.(string); isText {
					if ip := net.ParseIP(text); ip != nil && !ip.IsUnspecified() {
						host = ip.String()
					}
				}
			}
		}
		return schemeOf(kind.DefaultBase) + "://" + net.JoinHostPort(host, strconv.Itoa(int(port))), source, true
	}
	if source == "" || kind.DefaultBase == "" {
		return "", "", false
	}
	return kind.DefaultBase, source, true
}

func schemeOf(base string) string {
	if scheme, _, found := strings.Cut(base, "://"); found {
		return scheme
	}
	return "http"
}

// jsonPointer resolves an RFC 6901 pointer in a decoded JSON document.
func jsonPointer(doc any, pointer string) (any, bool) {
	if pointer == "" {
		return doc, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch node := doc.(type) {
		case map[string]any:
			next, found := node[token]
			if !found {
				return nil, false
			}
			doc = next
		case []any:
			n, err := strconv.Atoi(token)
			if err != nil || n < 0 || n >= len(node) {
				return nil, false
			}
			doc = node[n]
		default:
			return nil, false
		}
	}
	return doc, true
}

// addressOf reads an address written as host, host:port or a URL. The
// scheme and port come from defaultBase when absent. An unspecified bind
// address (0.0.0.0, ::) is reached at loopback.
func addressOf(raw, defaultBase string) (string, error) {
	scheme, hostport, found := strings.Cut(raw, "://")
	if !found {
		scheme, hostport = schemeOf(defaultBase), raw
	} else if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("scheme %q is neither http nor https", scheme)
	}
	defaultPort := ""
	if u, err := url.Parse(defaultBase); err == nil {
		defaultPort = u.Port()
	}
	if defaultPort == "" {
		defaultPort = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	hostport, path, _ := strings.Cut(hostport, "/")
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = strings.Trim(hostport, "[]"), defaultPort
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("port %q is not 1..65535", port)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil {
			host = "::1"
		}
	} else if ip == nil && strings.ContainsAny(host, " /?#@") {
		return "", fmt.Errorf("host %q is not a host name", host)
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port)}
	if path != "" {
		u.Path = "/" + strings.TrimRight(path, "/")
	}
	return u.String(), nil
}

// Probe runs every known kind's probes once and returns, per kind with a
// documented address or a probe, what its records declared, in the order a
// decision prefers them. A kind whose probes yield nothing reads as its
// default_base.
func Probe(env ProbeEnv) []Declaration {
	var out []Declaration
	for _, kind := range HostKinds() {
		if base, source, ok := probeKind(env, kind); ok {
			out = append(out, Declaration{Product: kind.Kind, Base: base, Source: source})
		} else if kind.DefaultBase != "" {
			out = append(out, Declaration{Product: kind.Kind, Base: kind.DefaultBase, Source: "default"})
		}
	}
	return out
}

// Declared is the hosts whose own record on this machine says where they
// listen, in the kinds' preference order. A kind that recorded nothing
// declares nothing here; its documented default address alone creates no
// registration.
func Declared(env ProbeEnv) []*Host {
	var hosts []*Host
	for _, d := range Probe(env) {
		if d.Source == "" || d.Source == "default" {
			continue
		}
		h, err := NewLocal(d.Product, d.Base)
		if err != nil {
			env.log(d.Product, err.Error())
			continue
		}
		h.Profiles = nil
		h.DeclaredBy = d.Product
		hosts = append(hosts, h)
	}
	return hosts
}
