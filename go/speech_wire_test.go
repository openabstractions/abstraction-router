package router

import "testing"

// The speech addresses follow the host's wire. The instance name is opaque.
func TestSpeechHostsChooseByWire(t *testing.T) {
	useCoreHostKinds(t)
	speech := &Host{Name: "voice-1", Wire: WirePiperHTTP, Base: "http://127.0.0.1:5000", Chat: "/synthesize", Profiles: []string{ProfileSpeech}}
	if got := speech.SpeechURL(); got != "http://127.0.0.1:5000/synthesize" || !speech.SupportsSpeechFormat("wav") || speech.SupportsSpeechFormat("mp3") {
		t.Fatalf("piper-http host: url %q", got)
	}
	listen := &Host{Name: "ears-1", Wire: WireWhisperInference, Base: "http://127.0.0.1:8080", Chat: "/inference", Profiles: []string{ProfileTranscription}}
	if got := listen.TranscriptionURL(); got != "http://127.0.0.1:8080/inference" {
		t.Fatalf("whispercpp-inference host: url %q", got)
	}
	named := &Host{Name: "piper", Base: "http://127.0.0.1:5000", Chat: "/synthesize", Profiles: []string{ProfileSpeech}}
	if got := named.SpeechURL(); got != "" {
		t.Fatalf("a host named piper without its wire: url %q", got)
	}
	for kind, wire := range map[string]string{"piper": WirePiperHTTP, "whispercpp": WireWhisperInference} {
		h, err := NewLocal(kind, "http://127.0.0.1:1")
		if err != nil || h.Wire != wire {
			t.Fatalf("NewLocal(%q): wire %q, %v", kind, h.Wire, err)
		}
	}
}
