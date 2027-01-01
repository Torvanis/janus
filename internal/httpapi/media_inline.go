package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/safehttp"
	"github.com/torvanis/janus/internal/store"
)

// Images an upstream returns as a link to itself.
//
// Self-hosted image servers (LocalAI by default, others when asked for
// response_format "url") answer with a URL on their own host, usually plain
// http on an internal name or address. A caller cannot reach it, and it
// tells the caller where the gateway's backend lives. Janus fetches such
// an image itself, through the same client and header policy as the
// request (so Cloudflare Access headers and the gateway's TLS settings
// apply), and returns the bytes inline. It never fetches a URL on any other
// host: a provider's CDN link (OpenAI, xAI) is returned as it came.

// maxInlineImage bounds one fetched image.
const maxInlineImage = 32 << 20

// mediaInline is what relayBuffered needs to fetch an upstream's own image
// links. nil for every request that is not an image request.
type mediaInline struct {
	client *http.Client
	base   *url.URL
	// auth is the Authorization header the upstream request carried; it
	// goes only to the upstream's own origin.
	auth string
	// wantURL: the caller asked for response_format "url"; the image is
	// then returned as a data: URL in the url field instead of b64_json.
	wantURL bool
}

// imageInlineFor returns the inline fetcher for an image request to an
// upstream, or nil when the request is not one.
func (s *Server) imageInlineFor(ctx context.Context, method, path string, body []byte, contentType string, upstream *store.Upstream, prepared *adapter.Prepared) *mediaInline {
	p := strings.TrimRight(path, "/")
	if method != http.MethodPost || upstream == nil || prepared == nil ||
		!(strings.HasSuffix(p, "/images/generations") || strings.HasSuffix(p, "/images/edits") || strings.HasSuffix(p, "/images/variations")) {
		return nil
	}
	base, err := url.Parse(upstream.BaseURL)
	if err != nil || base.Host == "" {
		return nil
	}
	var req struct {
		ResponseFormat string `json:"response_format"`
	}
	if f, ok := readForm(contentType, body); ok {
		req.ResponseFormat = f.fields["response_format"]
	} else {
		_ = json.Unmarshal(body, &req)
	}
	return &mediaInline{
		client:  s.ownUpstreamClient(ctx, upstream.ID, upstream.BaseURL),
		base:    base,
		auth:    prepared.Header.Get("Authorization"),
		wantURL: strings.EqualFold(strings.TrimSpace(req.ResponseFormat), "url"),
	}
}

// ownURL resolves an image link to the upstream's origin when it points at
// the upstream itself (same host and port) or at a loopback or unspecified
// address (a server that names itself "localhost" or 0.0.0.0 behind a
// proxy). ok is false for any other host: those links are left alone.
func (mi *mediaInline) ownURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	same := strings.EqualFold(host, mi.base.Hostname()) && portOf(u) == portOf(mi.base)
	local := host == "localhost" || strings.HasSuffix(host, ".localhost")
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		local = true
	}
	if !same && !local {
		return nil, false
	}
	out := *mi.base
	out.Path, out.RawPath, out.RawQuery, out.Fragment = u.Path, u.RawPath, u.RawQuery, ""
	return &out, true
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// inline replaces every data[].url that points at the upstream with the
// image itself. It returns the payload unchanged when there is nothing to
// fetch, and an error when an image could not be fetched (the caller must
// not get the internal link instead).
func (mi *mediaInline) inline(ctx context.Context, payload []byte) ([]byte, int, error) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(payload, &doc) != nil || doc["data"] == nil {
		return payload, 0, nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(doc["data"], &items) != nil {
		return payload, 0, nil
	}
	fetched := 0
	for _, item := range items {
		var link string
		if json.Unmarshal(item["url"], &link) != nil || link == "" {
			continue
		}
		target, own := mi.ownURL(link)
		if !own {
			continue
		}
		img, ct, err := mi.fetch(ctx, target)
		if err != nil {
			return nil, fetched, err
		}
		fetched++
		enc := base64.StdEncoding.EncodeToString(img)
		if mi.wantURL {
			item["url"], _ = json.Marshal("data:" + ct + ";base64," + enc)
		} else {
			delete(item, "url")
			item["b64_json"], _ = json.Marshal(enc)
		}
	}
	if fetched == 0 {
		return payload, 0, nil
	}
	doc["data"], _ = json.Marshal(items)
	out, err := json.Marshal(doc)
	return out, fetched, err
}

func (mi *mediaInline) fetch(ctx context.Context, target *url.URL) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, "", err
	}
	if mi.auth != "" {
		req.Header.Set("Authorization", mi.auth)
	}
	resp, err := mi.client.Do(req)
	if err != nil {
		return nil, "", safehttp.WithoutURL(err) // the link can be signed
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInlineImage+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxInlineImage {
		return nil, "", errors.New("the image is larger than 32 MiB")
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "image/") {
		sniffed := http.DetectContentType(body)
		if !strings.HasPrefix(sniffed, "image/") {
			return nil, "", fmt.Errorf("the link served %q, not an image", firstNonEmpty(ct, sniffed))
		}
		ct = sniffed
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, "", errors.New("the image is empty")
	}
	return body, ct, nil
}
