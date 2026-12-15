package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestCustomEngineRegistered(t *testing.T) {
	a, err := Get(CustomEngineType)
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := a.(ConfiguredModelLister); !ok || !l.UsesConfiguredModels() {
		t.Fatal("custom_engine must use configured models")
	}
	if !slices.Contains(Types(), CustomEngineType) {
		t.Fatalf("Types() = %v, want custom_engine offered", Types())
	}
}

func TestCustomEngineDiscoverReachability(t *testing.T) {
	ctx := WithConfiguredModels(context.Background(), []DiscoveredModel{CustomEngineModel("wan", []string{"text"}, []string{"video"})})
	for _, tc := range []struct {
		name   string
		status int
		ok     bool
	}{{"ok", 200, true}, {"unauthorized", 401, true}, {"forbidden", 403, true}, {"not found", 404, true}, {"server error", 502, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var auth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			models, err := (&CustomEngine{}).Discover(ctx, Upstream{BaseURL: srv.URL, APIKey: "k"}, srv.Client())
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && (len(models) != 1 || models[0].Name != "wan") {
				t.Fatalf("models = %+v", models)
			}
			if auth != "Bearer k" {
				t.Fatalf("auth = %q", auth)
			}
		})
	}
	// Only the root answers: still reachable.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	if _, err := (&CustomEngine{}).Discover(ctx, Upstream{BaseURL: srv.URL}, srv.Client()); err != nil {
		t.Fatalf("root-only engine: %v", err)
	}
	srv.Close()
	if _, err := (&CustomEngine{}).Discover(ctx, Upstream{BaseURL: srv.URL}, srv.Client()); err == nil {
		t.Fatal("unreachable engine must fail discovery")
	}
}

func TestCustomEngineModelCapabilities(t *testing.T) {
	m := CustomEngineModel("i2v", []string{"text", "image"}, []string{"video"})
	if !slices.Equal(m.Modalities, []string{ModalityVideo}) || m.Capabilities[CapInImage] != true ||
		m.Capabilities[CapOutVideo] != true || m.Capabilities[CapInText] != true || m.Capabilities[CapOutText] != false {
		t.Fatalf("i2v = %+v", m)
	}
	m = CustomEngineModel("img", []string{"text"}, []string{"image"})
	if !slices.Equal(m.Modalities, []string{ModalityImage}) || m.Capabilities[CapOutImage] != true || m.Capabilities[CapInImage] != nil {
		t.Fatalf("img = %+v", m)
	}
	m = CustomEngineModel("tts", []string{"text"}, []string{"audio"})
	if !slices.Equal(m.Modalities, []string{ModalityTTS}) || m.Capabilities[CapOutAudio] != true {
		t.Fatalf("tts = %+v", m)
	}
	m = CustomEngineModel("llm", []string{"text"}, []string{"text"})
	if !slices.Equal(m.Modalities, []string{ModalityChat}) || m.Capabilities[CapOutText] != true {
		t.Fatalf("chat = %+v", m)
	}
	// A template chat says no to tools, structured output and reasoning,
	// and to images unless it takes them.
	for _, k := range []string{CapTools, CapStructured, CapThinking, CapInImage} {
		if v, ok := m.Capabilities[k]; !ok || v != false {
			t.Fatalf("chat %s = %v (set %v)", k, v, ok)
		}
	}
	if m = CustomEngineModel("vlm", []string{"text", "image"}, []string{"text"}); m.Capabilities[CapInImage] != true || m.Capabilities[CapTools] != false {
		t.Fatalf("vision chat = %+v", m)
	}
	m = CustomEngineModel("emb", []string{"text"}, []string{"embedding"})
	if !slices.Equal(m.Modalities, []string{ModalityEmbedding}) || m.Capabilities[CapOutEmbedding] != true {
		t.Fatalf("embed = %+v", m)
	}
	m = CustomEngineModel("stt", []string{"audio"}, []string{"text"})
	if !slices.Equal(m.Modalities, []string{ModalitySTT}) || m.Capabilities[CapInAudio] != true {
		t.Fatalf("stt = %+v", m)
	}
	m = CustomEngineModel("rank", []string{"text", "documents"}, []string{"score"})
	if !slices.Equal(m.Modalities, []string{ModalityEmbedding}) || m.Capabilities[CapOutRerank] != true || m.Capabilities[CapOutText] != false {
		t.Fatalf("rerank = %+v", m)
	}
}

func TestCustomEnginePrepare(t *testing.T) {
	p, err := (&CustomEngine{}).Prepare(Upstream{BaseURL: "http://e:1/", APIKey: "k"}, &Request{Path: "v1/x"})
	if err != nil || p.URL != "http://e:1/v1/x" || p.Header.Get("Authorization") != "Bearer k" {
		t.Fatalf("prepare = %+v %v", p, err)
	}
}
