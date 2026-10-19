package router

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A local host whose address the runtime's own window answers at is not
// read while SetSelf names it: it reads up=false with why self, and the
// address receives no request. Once SetSelf no longer names it, the next
// survey reads it again (inference ruling 39).
func TestAHostAtTheRuntimesOwnAddressReadsSelf(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte(`{"models":[{"name":"llama3.2:3b","model":"llama3.2:3b"}]}`))
	}))
	defer server.Close()
	host := Ollama(server.URL)
	r := New(host)
	var held atomic.Bool
	held.Store(true)
	r.SetSelf(func(base string) bool { return held.Load() && base == server.URL })
	r.Survey()
	hosts, _, _, _, _ := r.Residency(false)
	if len(hosts) != 1 || hosts[0].Up || hosts[0].Why != WhySelf || hosts[0].Installed != 0 {
		t.Fatalf("the host at the runtime's own address: %+v", hosts)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("the runtime's own address received %d requests", n)
	}
	held.Store(false)
	r.SetHosts(host)
	r.Survey()
	hosts, _, _, _, _ = r.Residency(false)
	if len(hosts) != 1 || !hosts[0].Up || hosts[0].Why == WhySelf || requests.Load() == 0 {
		t.Fatalf("the host once the runtime released its address: %+v, %d requests", hosts, requests.Load())
	}
}
