package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// A photo is a few thousand tokens, not one token per four base64 bytes.
func TestPhotoDoesNotOutgrowItsRoute(t *testing.T) {
	rig := newRoutingRig(t, store.RouterStatusLive)
	all, _ := rig.h.store.ListModels(context.Background(), store.ModelFilter{})
	for _, m := range all {
		if m.Name == "onprem" {
			_ = rig.h.store.SetModelContextWindow(context.Background(), m.ID, 128000)
		}
	}
	rig.h.server.InvalidateConfigCache()
	img := "data:image/jpeg;base64," + strings.Repeat("A", 600<<10) // a 450 KB photo
	for _, withPhoto := range []bool{false, true} {
		content := []any{map[string]any{"type": "text", "text": "Review this contract clause for risk"}}
		if withPhoto {
			content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": img}})
		}
		rec := rig.h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "auto/test",
			"messages": []any{map[string]any{"role": "user", "content": content}}})
		if !strings.Contains(rec.Body.String(), "answer from onprem") {
			t.Errorf("photo=%t: the legal request left the on-prem route", withPhoto)
		}
	}
}

func TestEstimateRequestTokens(t *testing.T) {
	big := strings.Repeat("QUJD", 100<<10) // 400 KB of base64
	text := strings.Repeat("word ", 4000)
	for name, c := range map[string]struct {
		body     string
		from, to int64
	}{
		"text":                 {`{"content":"` + text + `"}`, 5000, 5010},
		"data URL":             {`{"content":"` + text + `","image_url":{"url":"data:image/png;base64,` + big + `"}}`, 7000, 7050},
		"two pictures":         {`["data:image/png;base64,` + big + `","data:image/png;base64,` + big + `"]`, 4000, 4050},
		"sound":                {`{"input_audio":{"data" : "` + big + `","format":"wav"}}`, 2000, 2050},
		"PDF grows with pages": {`{"source":{"type":"base64","data":"JVBERi` + big + `"}}`, 12800, 12850},
		"text called data":     {`{"data":"` + text + `"}`, 5000, 5010},
		"base64 as text":       {`{"content":"` + big + `"}`, 102400, 102410},
		"small icon":           {`{"url":"data:image/png;base64,QUJD"}`, 5, 15},
	} {
		if got := estimateRequestTokens([]byte(c.body)); got < c.from || got > c.to {
			t.Errorf("%s: %d tokens, want %d to %d", name, got, c.from, c.to)
		}
	}
}
