package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// ErrHostKinds is the error of a host-kinds.json document that does not read.
var ErrHostKinds = errors.New("router: host kinds do not read")

type hostProbeDoc struct {
	OS          string `json:"os,omitempty"`
	Path        string `json:"path,omitempty"`
	JSONPointer string `json:"json_pointer,omitempty"`
	Env         string `json:"env,omitempty"`
	PortPointer string `json:"port_pointer,omitempty"`
	HostPointer string `json:"host_pointer,omitempty"`
	WhenPointer string `json:"when_pointer,omitempty"`
	WhenEquals  string `json:"when_equals,omitempty"`
	Requires    string `json:"requires,omitempty"`
}

type hostKindDoc struct {
	Kind          string            `json:"kind"`
	Title         string            `json:"title"`
	Wire          string            `json:"wire"`
	DefaultBase   string            `json:"default_base,omitempty"`
	Paths         map[string]string `json:"paths,omitempty"`
	SpeechFormats []string          `json:"speech_formats,omitempty"`
	Probes        []hostProbeDoc    `json:"probes,omitempty"`
	ModelsWire    string            `json:"models_wire,omitempty"`
}

// ParseHostKinds reads a host-kinds.json document (router.thrift HostKinds).
// A kind needs a kind, a title and a wire; one kind named twice is refused.
func ParseHostKinds(raw []byte) ([]wire.HostKind, error) {
	var doc struct {
		Kinds []hostKindDoc `json:"kinds"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHostKinds, err)
	}
	seen := map[string]bool{}
	out := make([]wire.HostKind, 0, len(doc.Kinds))
	for _, k := range doc.Kinds {
		if k.Kind == "" || k.Title == "" || k.Wire == "" {
			return nil, fmt.Errorf("%w: a kind needs kind, title and wire", ErrHostKinds)
		}
		if seen[k.Kind] {
			return nil, fmt.Errorf("%w: kind %q is listed twice", ErrHostKinds, k.Kind)
		}
		seen[k.Kind] = true
		kind := wire.HostKind{Kind: k.Kind, Title: k.Title, Wire: k.Wire, DefaultBase: strings.TrimRight(k.DefaultBase, "/"),
			Paths: k.Paths, SpeechFormats: k.SpeechFormats, ModelsWire: k.ModelsWire}
		for _, p := range k.Probes {
			kind.Probes = append(kind.Probes, wire.HostProbe(p))
		}
		out = append(out, kind)
	}
	return out, nil
}

var hostKinds struct {
	sync.RWMutex
	core  []wire.HostKind
	added []wire.HostKind
}

// HostKindsFile is the name of the catalogue installed beside the runtime.
const HostKindsFile = "host-kinds.json"

// LoadHostKinds reads core's catalogue at path, which the installation puts
// beside the runtime. A missing or unreadable catalogue leaves no core kinds:
// no declared host routes, and the error says why.
func LoadHostKinds(path string) error {
	raw, err := os.ReadFile(path)
	var kinds []wire.HostKind
	if err == nil {
		kinds, err = ParseHostKinds(raw)
	}
	hostKinds.Lock()
	defer hostKinds.Unlock()
	hostKinds.core = kinds
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHostKinds, err)
	}
	return nil
}

func coreKinds() []wire.HostKind { return hostKinds.core }

// AddHostKinds adds kinds an engine package or integration declares. A
// kind already known keeps its first definition.
func AddHostKinds(kinds ...wire.HostKind) {
	hostKinds.Lock()
	defer hostKinds.Unlock()
	for _, k := range kinds {
		if _, ok := hostKindLocked(k.Kind); !ok {
			hostKinds.added = append(hostKinds.added, k)
		}
	}
}

// HostKinds is every known kind: core's in their preference order, then the
// added ones.
func HostKinds() []wire.HostKind {
	hostKinds.RLock()
	defer hostKinds.RUnlock()
	return append(slices.Clone(coreKinds()), hostKinds.added...)
}

// HostKindNamed is the kind named kind.
func HostKindNamed(kind string) (wire.HostKind, bool) {
	hostKinds.RLock()
	defer hostKinds.RUnlock()
	return hostKindLocked(kind)
}

func hostKindLocked(kind string) (wire.HostKind, bool) {
	for _, k := range coreKinds() {
		if k.Kind == kind {
			return k, true
		}
	}
	for _, k := range hostKinds.added {
		if k.Kind == kind {
			return k, true
		}
	}
	return wire.HostKind{}, false
}

// DeclareHostKind records the kind an app's own declaration names, replacing
// that app's earlier one. A core kind of the same name stays as core
// defines it; ok is false then.
func DeclareHostKind(k wire.HostKind) (ok bool) {
	hostKinds.Lock()
	defer hostKinds.Unlock()
	for _, c := range coreKinds() {
		if c.Kind == k.Kind {
			return false
		}
	}
	for i, a := range hostKinds.added {
		if a.Kind == k.Kind {
			hostKinds.added[i] = k
			return true
		}
	}
	hostKinds.added = append(hostKinds.added, k)
	return true
}

// HostKind is one kind of local server the router reaches by data.
type HostKind = wire.HostKind
