package pricecatalog_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/store"
)

// janusedge is a fake janusedge.com: every request to the real host is
// routed here by the client's transport, so the default URLs are what is
// fetched. Each path answers with the file set for it, else 404.
type janusedge struct {
	mu     sync.Mutex
	files  map[string][]byte
	status map[string]int
	hits   []string
}

func (j *janusedge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.hits = append(j.hits, r.URL.Path)
	if code := j.status[r.URL.Path]; code != 0 {
		w.WriteHeader(code)
		return
	}
	body, ok := j.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(body)
}

func (j *janusedge) put(path string, body []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.files[path] = body
}

func (j *janusedge) paths() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return strings.Join(j.hits, " ")
}

type rewrite struct{ to *url.URL }

func (rw rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = rw.to.Scheme, rw.to.Host
	return http.DefaultTransport.RoundTrip(r)
}

type v2rig struct {
	*rig
	edge   *janusedge
	client *http.Client
	logs   *bytes.Buffer
}

func newV2Rig(t *testing.T) *v2rig {
	r := newRig(t)
	edge := &janusedge{files: map[string][]byte{}, status: map[string]int{}}
	srv := httptest.NewServer(edge)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &v2rig{rig: r, edge: edge, client: &http.Client{Transport: rewrite{u}}, logs: &bytes.Buffer{}}
}

func (r *v2rig) mgr() *pricecatalog.Manager {
	logger := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return pricecatalog.NewManager(pricecatalog.Config{RequireSignature: true, ExtraKeys: []ed25519.PublicKey{r.pub}}, r.store, r.client, logger)
}

// publish signs body with the rig's key and serves it at path (+ .sig).
func (r *v2rig) publish(path string, body []byte) {
	r.edge.put(path, body)
	r.edge.put(path+".sig", pricecatalog.Sign(body, r.priv))
}

func v2Body(t *testing.T, version string, gpt4oIn int64) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"format": pricecatalog.FormatV2, "version": version, "generated_at": "2026-12-18T00:00:00Z", "publisher": "Test",
		"x_new_header": 1,
		"entries": []any{map[string]any{
			"provider": "openai", "model": "gpt-4o", "type": "chat",
			"lines": map[string]any{"rate_in_nanousd": gpt4oIn, "rate_out_nanousd": 10e9, "rate_in_audio_nanousd": 40e9,
				"price_telepathy_nanousd": 1, "rate_out_nanousd@moon=full": 2},
			"modifiers": []any{map[string]any{"when": map[string]any{"tier": "private"}, "multiply": 1.5}},
			"source":    map[string]any{"url": src.URL, "read_at": src.ReadAt},
		}},
		"defaults": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	v1Path = "/pricing/catalog.json"
	v2Path = "/pricing/catalog-v2.json"
)

func TestDefaultURLPrefersV2(t *testing.T) {
	r := newV2Rig(t)
	ctx := context.Background()
	gpt4o, _, _ := seedModels(t, r.store)
	if err := r.store.SetPriceCatalogSettings(ctx, store.PriceCatalogSettings{RefreshEnabled: true}); err != nil {
		t.Fatal(err)
	}
	r.publish(v1Path, r.catalog("9000.1", 3e9))
	r.publish(v2Path, v2Body(t, "9000.1", 4e9))
	m := r.mgr()
	st, err := m.Check(ctx, pricecatalog.Actor{})
	if err != nil || st.Result != "updated" || st.URL != pricecatalog.DefaultV2URL {
		t.Fatalf("check: %+v %v", st, err)
	}
	if strings.Contains(r.edge.paths(), v1Path) {
		t.Fatalf("format 1 fetched although format 2 is published: %s", r.edge.paths())
	}
	cur := m.Current()
	if cur.FormatMajor() != 2 || cur.NotUnderstood.Count != 2 || cur.URL != pricecatalog.DefaultV2URL {
		t.Fatalf("current: %+v", cur)
	}
	got, _ := r.store.ModelByID(ctx, gpt4o.ID)
	if got.RateInNano != 4e9 {
		t.Fatalf("rate_in: %d", got.RateInNano)
	}
	if f := got.Metadata["rate_in_audio_nanousd"]; f.Value == nil || *f.Value != 40e9 {
		t.Fatalf("modality rate not applied: %+v", f)
	}
	if f := got.Metadata["rate_in_nanousd@tier=private"]; f.Value == nil || *f.Value != 6e9 {
		t.Fatalf("modifier not written out: %+v", f)
	}
	if _, ok := got.Metadata["price_telepathy_nanousd"]; ok {
		t.Fatal("a line this Janus does not understand reached the model")
	}
	// One INFO line per catalog version, however often it is loaded.
	if err := m.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Check(ctx, pricecatalog.Actor{}); err != nil {
		t.Fatal(err)
	}
	logs := r.logs.String()
	if n := strings.Count(logs, "price catalog has 2 prices this Janus version does not understand; update Janus to use them"); n != 1 {
		t.Fatalf("INFO lines: %d\n%s", n, logs)
	}
	if !strings.Contains(logs, "level=INFO") || strings.Contains(logs, "level=WARN") || strings.Contains(logs, "level=ERROR") {
		t.Fatalf("not an INFO-only outcome:\n%s", logs)
	}
	// Another replica (a fresh manager) loads the stored format 2 catalog.
	other := r.mgr()
	if err := other.Load(ctx); err != nil || other.Current().FormatMajor() != 2 || other.Current().NotUnderstood.Count != 2 {
		t.Fatalf("load stored v2: %v %+v", err, other.Current())
	}
}

func TestDefaultURLFallsBackToV1OnlyWhenV2Absent(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		r := newV2Rig(t)
		ctx := context.Background()
		gpt4o, _, _ := seedModels(t, r.store)
		if err := r.store.SetPriceCatalogSettings(ctx, store.PriceCatalogSettings{RefreshEnabled: true}); err != nil {
			t.Fatal(err)
		}
		r.publish(v1Path, r.catalog("9000.1", 3e9))
		r.edge.status[v2Path] = code
		m := r.mgr()
		st, err := m.Check(ctx, pricecatalog.Actor{})
		if err != nil || st.Result != "updated" || st.URL != pricecatalog.DefaultURL || st.AppliedVersion != "9000.1" {
			t.Fatalf("%d: %+v %v", code, st, err)
		}
		if p := r.edge.paths(); !strings.HasPrefix(p, v2Path+" "+v1Path) {
			t.Fatalf("%d: fetch order %s", code, p)
		}
		if cur := m.Current(); cur.FormatMajor() != 1 || cur.NotUnderstood.Count != 0 {
			t.Fatalf("%d: current %+v", code, cur)
		}
		got, _ := r.store.ModelByID(ctx, gpt4o.ID)
		if got.RateInNano != 3e9 {
			t.Fatalf("%d: rate_in %d", code, got.RateInNano)
		}
		// When format 2 appears later with the same version, it replaces
		// the format 1 copy (it may price more).
		delete(r.edge.status, v2Path)
		r.publish(v2Path, v2Body(t, "9000.1", 3e9))
		st, err = m.Check(ctx, pricecatalog.Actor{})
		if err != nil || st.Result != "updated" || m.Current().FormatMajor() != 2 {
			t.Fatalf("%d: same version in format 2: %+v %v", code, st, err)
		}
		// And then nothing more to do.
		if st, _ = m.Check(ctx, pricecatalog.Actor{}); st.Result != "up_to_date" {
			t.Fatalf("%d: again: %+v", code, st)
		}
	}
}

// A published format 2 catalog that cannot be trusted or read is the
// check's error: Janus never quietly falls back to format 1 around it.
func TestV2FailureNeverFallsBack(t *testing.T) {
	for name, setup := range map[string]func(r *v2rig){
		"bad signature": func(r *v2rig) {
			r.edge.put(v2Path, v2Body(t, "9000.1", 4e9))
			r.edge.put(v2Path+".sig", pricecatalog.Sign([]byte("other bytes"), r.priv))
		},
		"untrusted key": func(r *v2rig) {
			body := v2Body(t, "9000.1", 4e9)
			_, stranger := testKey(t)
			r.edge.put(v2Path, body)
			r.edge.put(v2Path+".sig", pricecatalog.Sign(body, stranger))
		},
		"no signature": func(r *v2rig) { r.edge.put(v2Path, v2Body(t, "9000.1", 4e9)) },
		"server error": func(r *v2rig) { r.edge.status[v2Path] = http.StatusBadGateway },
		"format 3": func(r *v2rig) {
			r.publish(v2Path, bytes.Replace(v2Body(t, "9000.1", 4e9), []byte("janus-price-catalog/2"), []byte("janus-price-catalog/3"), 1))
		},
	} {
		r := newV2Rig(t)
		ctx := context.Background()
		if err := r.store.SetPriceCatalogSettings(ctx, store.PriceCatalogSettings{RefreshEnabled: true}); err != nil {
			t.Fatal(err)
		}
		r.publish(v1Path, r.catalog("9000.1", 3e9))
		setup(r)
		m := r.mgr()
		st, err := m.Check(ctx, pricecatalog.Actor{})
		if err != nil || st.Result != "error" || st.URL != pricecatalog.DefaultV2URL {
			t.Fatalf("%s: %+v %v", name, st, err)
		}
		if strings.Contains(r.edge.paths(), v1Path) {
			t.Fatalf("%s: fell back to format 1: %s", name, r.edge.paths())
		}
		if m.Current().Origin != "bundled" {
			t.Fatalf("%s: current %+v", name, m.Current())
		}
	}
}

// An administrator's URL is fetched exactly as given, in either format.
func TestCustomURLIsExact(t *testing.T) {
	r := newV2Rig(t)
	ctx := context.Background()
	if err := r.store.SetPriceCatalogSettings(ctx, store.PriceCatalogSettings{RefreshEnabled: true, URL: "https://prices.internal.example/mine.json"}); err != nil {
		t.Fatal(err)
	}
	r.publish(v2Path, v2Body(t, "9000.2", 4e9))
	r.publish("/mine.json", v2Body(t, "9000.1", 4e9))
	m := r.mgr()
	st, err := m.Check(ctx, pricecatalog.Actor{})
	if err != nil || st.Result != "updated" || st.Version != "9000.1" || st.URL != "https://prices.internal.example/mine.json" {
		t.Fatalf("custom: %+v %v", st, err)
	}
	if p := r.edge.paths(); p != "/mine.json /mine.json.sig" {
		t.Fatalf("fetched %s", p)
	}
	// A format 1 file at a custom URL still works.
	r.publish("/mine.json", r.catalog("9000.5", 3e9))
	if st, err = m.Check(ctx, pricecatalog.Actor{}); err != nil || st.Result != "updated" || m.Current().FormatMajor() != 1 {
		t.Fatalf("custom v1: %+v %v", st, err)
	}
}
