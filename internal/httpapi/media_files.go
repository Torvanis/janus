package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/blobstore"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
)

// Generated media Janus keeps (owner ruling 2026-11-21: keep 90 days, at
// most 2 GB per person, both admin-configurable).
//
// Files live in the encrypted file store Chat uses (internal/blobstore).
// Each belongs to whoever generated it: a person, or a service token. It is
// served at GET /v1/media/{id} to its owner (API token or the browser
// session), or to anyone holding a signed link until the link expires.
//
// The per-person limit evicts: a new file that would take an owner over the
// limit removes that owner's oldest files first. Generation is never
// refused for lack of room; a file larger than the whole limit is not
// stored and the caller gets the result the old way (inline, or relayed).

// errMediaNotFound answers for a file the caller cannot reach: never
// recorded, someone else's, expired and evicted all read the same.
func errMediaNotFound() *APIError {
	return newError(http.StatusNotFound, CodeNotFound, "invalid_request_error",
		"That file was not found. Generated files are kept for a limited time and only for the person who made them.")
}

// errMediaNoRoom is the internal reason a file was not stored.
var errMediaNoRoom = errors.New("the file is larger than the per-person storage limit")

// errMediaStorageOff is the internal reason a file was not stored.
var errMediaStorageOff = errors.New("keeping generated files is turned off")

// mediaSetting reads the generated-media policy, falling back to the
// defaults on a storage error (logged): the proxy keeps serving.
func (s *Server) mediaSetting(ctx context.Context) store.MediaStorageSetting {
	if s.Store == nil {
		return store.DefaultMediaStorageSetting()
	}
	v, _, err := s.Store.MediaStorageSetting(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read media storage setting; using defaults", "error", err.Error())
		return store.DefaultMediaStorageSetting()
	}
	return v
}

// mediaLinkKey is the HMAC key for signed links (nil without a cipher).
func (s *Server) mediaLinkKey() []byte {
	if s.Cipher == nil {
		return nil
	}
	return s.Cipher.DeriveKey(mediajob.LinkKeyLabel)
}

// mediaURL is the file's address without a signature (works with a
// Bearer token or the browser session).
func (s *Server) mediaURL(id string) string {
	return strings.TrimRight(s.Config.PublicURL, "/") + "/v1/media/" + url.PathEscape(id)
}

// mediaSignedURL is a link to the file that works without a credential
// until it expires. It returns the plain URL when no key is configured.
func (s *Server) mediaSignedURL(id string, ttl time.Duration) (string, time.Time) {
	key := s.mediaLinkKey()
	expires := time.Now().Add(ttl).Truncate(time.Second)
	if key == nil {
		return s.mediaURL(id), time.Time{}
	}
	q := url.Values{"expires": {strconv.FormatInt(expires.Unix(), 10)}, "sig": {mediajob.SignLink(key, id, expires)}}
	return s.mediaURL(id) + "?" + q.Encode(), expires
}

func linkTTL(v store.MediaStorageSetting) time.Duration {
	return time.Duration(v.LinkTTLMinutes) * time.Minute
}

// storeMediaFile keeps one generated file for its owner, evicting that
// owner's oldest files when it would go over the limit.
func (s *Server) storeMediaFile(ctx context.Context, setting store.MediaStorageSetting, ownerType, ownerID, kind, contentType string, data []byte, source, modelName string) (*store.MediaFile, error) {
	if !setting.StoreFiles {
		return nil, errMediaStorageOff
	}
	size := int64(len(data))
	if size > setting.OwnerCapBytes {
		return nil, errMediaNoRoom
	}
	st, err := s.blobs().Active(ctx)
	if err != nil {
		return nil, err
	}
	id := "file_janus_" + strings.ReplaceAll(store.NewID(), "-", "")
	key := "media/" + ownerType + "/" + ownerID + "/" + id
	if err := blobstore.ValidateKey(key); err != nil {
		return nil, err
	}
	if err := st.Put(ctx, key, data, contentType); err != nil {
		return nil, err
	}
	f := &store.MediaFile{ID: id, OwnerType: ownerType, OwnerID: ownerID, Kind: kind, ContentType: contentType,
		SizeBytes: size, StorageRef: blobstore.Ref(st.Kind(), key), Source: truncate(source, 200), ModelName: truncate(modelName, 256)}
	// Room first: the owner's oldest files go until the new one fits. The
	// new bytes are already stored, so a failure here loses nothing.
	if err := s.evictMediaForRoom(ctx, setting, ownerType, ownerID, size); err != nil {
		s.Logger.WarnContext(ctx, "make room for a generated file", "error", err.Error(), "owner_type", ownerType)
	}
	if err := s.Store.InsertMediaFile(ctx, f); err != nil {
		_ = st.Delete(context.WithoutCancel(ctx), key)
		return nil, err
	}
	return f, nil
}

// evictMediaForRoom removes an owner's oldest files until incoming more
// bytes fit under the limit.
func (s *Server) evictMediaForRoom(ctx context.Context, setting store.MediaStorageSetting, ownerType, ownerID string, incoming int64) error {
	for round := 0; round < 20; round++ {
		u, err := s.Store.MediaUsageForOwner(ctx, ownerType, ownerID)
		if err != nil {
			return err
		}
		over := u.Bytes + incoming - setting.OwnerCapBytes
		if over <= 0 {
			return nil
		}
		oldest, err := s.Store.OldestMediaFilesForOwner(ctx, ownerType, ownerID, 50)
		if err != nil {
			return err
		}
		if len(oldest) == 0 {
			return nil
		}
		for _, f := range oldest {
			if over <= 0 {
				break
			}
			if err := s.deleteMediaFile(ctx, f); err != nil {
				return err
			}
			s.Logger.InfoContext(ctx, "generated file removed to stay under the per-person limit",
				"file_id", f.ID, "owner_type", ownerType, "size_bytes", f.SizeBytes)
			over -= f.SizeBytes
		}
	}
	return nil
}

// deleteMediaFile removes a file's bytes, then its row.
func (s *Server) deleteMediaFile(ctx context.Context, f *store.MediaFile) error {
	if kind, key, ok := blobstore.ParseRef(f.StorageRef); ok {
		st, err := s.blobs().For(ctx, kind)
		if err != nil {
			return err
		}
		if err := st.Delete(ctx, key); err != nil {
			return err
		}
	}
	return s.Store.DeleteMediaFile(ctx, f.ID)
}

// readMediaFile returns a file's bytes.
func (s *Server) readMediaFile(ctx context.Context, f *store.MediaFile) ([]byte, error) {
	kind, key, ok := blobstore.ParseRef(f.StorageRef)
	if !ok {
		return nil, blobstore.ErrNotFound
	}
	st, err := s.blobs().For(ctx, kind)
	if err != nil {
		return nil, err
	}
	return st.Get(ctx, key)
}

// servableMediaType is the type a file is served as. Only image, video and
// audio types the bytes really are may render in a browser; anything else
// (an SVG, HTML) is a download, so a link can never run script on the
// gateway's origin.
func servableMediaType(data []byte, recorded string) (string, bool) {
	sniffed := http.DetectContentType(data)
	for _, prefix := range []string{"image/png", "image/jpeg", "image/gif", "image/webp", "video/", "audio/"} {
		if strings.HasPrefix(sniffed, prefix) {
			return sniffed, true
		}
	}
	// DetectContentType knows few video containers (no mp4 brand check
	// before Go 1.x): trust a recorded video/audio type when the bytes are
	// not text.
	rt, _, _ := mime.ParseMediaType(recorded)
	if (strings.HasPrefix(rt, "video/") || strings.HasPrefix(rt, "audio/")) && !strings.HasPrefix(sniffed, "text/") {
		return rt, true
	}
	return "application/octet-stream", false
}

// writeMediaFile sends a file's bytes with safe headers.
func writeMediaFile(w http.ResponseWriter, r *http.Request, f *store.MediaFile, data []byte, cache string) {
	ct, inline := servableMediaType(data, f.ContentType)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+f.ID+mediaExt(ct)+`"`)
	http.ServeContent(w, r, "", f.CreatedAt, bytes.NewReader(data))
}

func mediaExt(ct string) string {
	switch ct {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav", "audio/wave":
		return ".wav"
	}
	return ""
}

// requestOwner is who a /v1 or session call acts for ("" when nobody).
func requestOwner(r *http.Request) (string, string) {
	if svc := ServiceTokenFrom(r.Context()); svc != nil {
		return store.ObjectOwnerServiceToken, svc.ID
	}
	if user := UserFrom(r.Context()); user != nil {
		return store.ObjectOwnerUser, user.ID
	}
	return "", ""
}

// handleMediaFile serves GET /v1/media/{id}: to its owner, or to a valid
// signed link.
func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	q := r.URL.Query()
	signed := q.Get("sig") != ""
	var f *store.MediaFile
	var err error
	switch {
	case signed:
		if !mediajob.VerifyLink(s.mediaLinkKey(), id, q.Get("expires"), q.Get("sig"), time.Now()) {
			WriteError(w, r, ErrForbidden("This link has expired or is not valid. Ask for a new link, or fetch the file with your Janus API key."))
			return
		}
		f, err = s.Store.MediaFileByID(ctx, id)
	default:
		ownerType, ownerID := requestOwner(r)
		if ownerType == "" {
			WriteError(w, r, ErrTokenInvalid("Provide your Janus API key as `Authorization: Bearer ...`, or use a signed link."))
			return
		}
		f, err = s.Store.OwnedMediaFile(ctx, ownerType, ownerID, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, errMediaNotFound())
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	data, err := s.readMediaFile(ctx, f)
	if errors.Is(err, blobstore.ErrNotFound) {
		WriteError(w, r, errMediaNotFound())
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeMediaFile(w, r, f, data, "private, max-age=300")
}

// --- images: response_format=url ----------------------------------------------

// isImageGenerationPath reports the image endpoints whose results Janus
// can keep.
func isImageGenerationPath(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	p := strings.TrimRight(path, "/")
	return strings.HasSuffix(p, "/images/generations") || strings.HasSuffix(p, "/images/edits") || strings.HasSuffix(p, "/images/variations")
}

// requestedResponseFormat reads response_format from a JSON or multipart body.
func requestedResponseFormat(contentType string, body []byte) string {
	mt, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mt, "multipart/") && params["boundary"] != "" {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for i := 0; i < 64; i++ {
			part, err := mr.NextPart()
			if err != nil {
				return ""
			}
			if part.FormName() == "response_format" && part.FileName() == "" {
				v, _ := io.ReadAll(io.LimitReader(part, 64))
				return strings.ToLower(strings.TrimSpace(string(v)))
			}
		}
		return ""
	}
	var req struct {
		ResponseFormat string `json:"response_format"`
	}
	_ = json.Unmarshal(body, &req)
	return strings.ToLower(strings.TrimSpace(req.ResponseFormat))
}

// eventOwner is who a proxied request acts for.
func eventOwner(event *store.UsageEvent) (string, string) {
	if event.ServiceTokenID != "" {
		return store.ObjectOwnerServiceToken, event.ServiceTokenID
	}
	return store.ObjectOwnerUser, event.UserID
}

// keepGeneratedImages runs on a successful image response just before it is
// relayed. When the caller asked for response_format=url and the admin keeps
// generated files, each image is stored and its entry answers with a Janus
// link instead of the engine's bytes or address. On any failure the entry
// is left exactly as the engine sent it.
func (s *Server) keepGeneratedImages(req *adapter.Request, event *store.UsageEvent, status int, payload []byte) []byte {
	if status < 200 || status > 299 || req == nil || !isImageGenerationPath(req.Method, event.EndpointPath) {
		return payload
	}
	if requestedResponseFormat(req.Header.Get("Content-Type"), req.Body) != "url" && !keepAsURL(req.Context) {
		return payload
	}
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	setting := s.mediaSetting(ctx)
	if !setting.StoreFiles {
		return payload
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(payload, &doc) != nil {
		return payload
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(doc["data"], &items) != nil || len(items) == 0 {
		return payload
	}
	ownerType, ownerID := eventOwner(event)
	if ownerID == "" {
		return payload
	}
	changed := false
	for i, item := range items {
		var b64, link string
		_ = json.Unmarshal(item["b64_json"], &b64)
		_ = json.Unmarshal(item["url"], &link)
		if b64 == "" && link == "" {
			continue
		}
		data, err := s.chatImageBytes(ctx, b64, link)
		if err != nil {
			s.Logger.WarnContext(ctx, "keep a generated image", "error", err.Error(), "request_id", event.RequestID)
			continue
		}
		ct := http.DetectContentType(data)
		if !strings.HasPrefix(ct, "image/") {
			continue
		}
		f, err := s.storeMediaFile(ctx, setting, ownerType, ownerID, store.MediaKindImage, ct, data, event.RequestID, event.ModelName)
		if err != nil {
			s.Logger.WarnContext(ctx, "keep a generated image", "error", err.Error(), "request_id", event.RequestID)
			continue
		}
		signed, _ := s.mediaSignedURL(f.ID, linkTTL(setting))
		delete(item, "b64_json")
		item["url"], _ = json.Marshal(signed)
		items[i] = item
		changed = true
	}
	if !changed {
		return payload
	}
	doc["data"], _ = json.Marshal(items)
	out, err := json.Marshal(doc)
	if err != nil {
		return payload
	}
	return out
}

// --- the person's own files -----------------------------------------------------

// mediaFileView is one file in a listing, with a fresh signed link.
type mediaFileView struct {
	*store.MediaFile
	URL       string     `json:"url"`
	ExpiresAt *time.Time `json:"url_expires_at,omitempty"`
	// DeleteAt is when retention removes the file.
	DeleteAt time.Time `json:"delete_at"`
}

type myMediaDocument struct {
	Files         []mediaFileView `json:"files"`
	UsedBytes     int64           `json:"used_bytes"`
	CapBytes      int64           `json:"cap_bytes"`
	RetentionDays int             `json:"retention_days"`
	StoreFiles    bool            `json:"store_files"`
}

func (s *Server) mediaViews(setting store.MediaStorageSetting, files []*store.MediaFile) []mediaFileView {
	out := make([]mediaFileView, 0, len(files))
	for _, f := range files {
		link, exp := s.mediaSignedURL(f.ID, linkTTL(setting))
		v := mediaFileView{MediaFile: f, URL: link, DeleteAt: f.CreatedAt.Add(time.Duration(setting.RetentionDays) * 24 * time.Hour)}
		if !exp.IsZero() {
			v.ExpiresAt = &exp
		}
		out = append(out, v)
	}
	return out
}

// handleMyMedia serves GET /api/v1/me/media.
func (s *Server) handleMyMedia(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	if user == nil {
		WriteError(w, r, ErrTokenInvalid(""))
		return
	}
	setting := s.mediaSetting(r.Context())
	files, err := s.Store.MediaFilesForOwner(r.Context(), store.ObjectOwnerUser, user.ID, 500)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	u, err := s.Store.MediaUsageForOwner(r.Context(), store.ObjectOwnerUser, user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, myMediaDocument{Files: s.mediaViews(setting, files), UsedBytes: u.Bytes,
		CapBytes: setting.OwnerCapBytes, RetentionDays: setting.RetentionDays, StoreFiles: setting.StoreFiles})
}

// handleDeleteMyMedia serves DELETE /api/v1/me/media/{id}.
func (s *Server) handleDeleteMyMedia(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	if user == nil {
		WriteError(w, r, ErrTokenInvalid(""))
		return
	}
	f, err := s.Store.OwnedMediaFile(r.Context(), store.ObjectOwnerUser, user.ID, chi.URLParam(r, "id"))
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, errMediaNotFound())
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.deleteMediaFile(r.Context(), f); err != nil {
		WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- administration ------------------------------------------------------------------

type mediaOwnerUsage struct {
	store.MediaUsage
	Name string `json:"name"`
	// OverCap is true when the owner keeps more than the limit (the limit
	// was lowered; the next file they make evicts down to it).
	OverCap bool `json:"over_cap"`
}

type adminMediaDocument struct {
	Setting    store.MediaStorageSetting `json:"setting"`
	UpdatedAt  *time.Time                `json:"updated_at,omitempty"`
	Owners     []mediaOwnerUsage         `json:"owners"`
	TotalBytes int64                     `json:"total_bytes"`
	TotalFiles int64                     `json:"total_files"`
	// MaxObjectBytes is the file store's per-file ceiling: a video larger
	// than it is relayed from the engine instead of kept.
	MaxObjectBytes int64 `json:"max_object_bytes"`
}

func (s *Server) handleGetAdminMedia(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	setting, updated, err := s.Store.MediaStorageSetting(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	usage, err := s.Store.MediaUsageByOwner(ctx, 500)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	doc := adminMediaDocument{Setting: setting, Owners: []mediaOwnerUsage{}, MaxObjectBytes: s.blobs().MaxObjectBytes()}
	if !updated.IsZero() {
		doc.UpdatedAt = &updated
	}
	for _, u := range usage {
		row := mediaOwnerUsage{MediaUsage: u, OverCap: u.Bytes > setting.OwnerCapBytes}
		switch u.OwnerType {
		case store.ObjectOwnerUser:
			if user, err := s.Store.UserByID(ctx, u.OwnerID); err == nil {
				row.Name = user.Email
				if user.Name != "" {
					row.Name = user.Name + " <" + user.Email + ">"
				}
			}
		case store.ObjectOwnerServiceToken:
			if tok, err := s.Store.ServiceTokenByID(ctx, u.OwnerID); err == nil {
				row.Name = tok.Name
			}
		}
		doc.TotalBytes += u.Bytes
		doc.TotalFiles += u.Files
		doc.Owners = append(doc.Owners, row)
	}
	WriteJSON(w, http.StatusOK, doc)
}

func (s *Server) handlePutAdminMedia(w http.ResponseWriter, r *http.Request) {
	var body store.MediaStorageSetting
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	before, _, err := s.Store.MediaStorageSetting(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.Store.PutMediaStorageSetting(r.Context(), body); err != nil {
		var invalid *store.ValidationError
		if errors.As(err, &invalid) {
			WriteError(w, r, ErrInvalidRequest(invalid.Message+".").WithParam(invalid.Field))
			return
		}
		WriteError(w, r, err)
		return
	}
	s.audit(r, "media_storage.configure", "system_setting", store.SettingMediaStorage, before, body)
	s.handleGetAdminMedia(w, r)
}

// mountMediaRoutes adds the person's own generated files.
func (s *Server) mountMediaRoutes(r chi.Router) {
	r.Get("/me/media", s.handleMyMedia)
	r.Delete("/me/media/{id}", s.handleDeleteMyMedia)
}

// mountMediaAdminRoutes adds the generated-media policy and totals.
func (s *Server) mountMediaAdminRoutes(r chi.Router) {
	r.Get("/admin/media", s.handleGetAdminMedia)
	r.Put("/admin/media", s.handlePutAdminMedia)
}

// --- retention -------------------------------------------------------------------------

// mediaSweepInterval is how often retention runs.
const mediaSweepInterval = time.Hour

// SweepMedia deletes files older than the retention, files of deleted
// people whose content was purged, and finished job rows past retention.
// It returns how many files it removed.
func (s *Server) SweepMedia(ctx context.Context) int {
	setting := s.mediaSetting(ctx)
	cutoff := time.Now().Add(-time.Duration(setting.RetentionDays) * 24 * time.Hour)
	removed := 0
	for _, list := range []func() ([]*store.MediaFile, error){
		func() ([]*store.MediaFile, error) { return s.Store.MediaFilesBefore(ctx, cutoff, 200) },
		func() ([]*store.MediaFile, error) { return s.Store.MediaFilesOfPurgedUsers(ctx, 200) },
	} {
		for round := 0; round < 50 && ctx.Err() == nil; round++ {
			files, err := list()
			if err != nil {
				s.Logger.WarnContext(ctx, "list generated files to remove", "error", err.Error())
				break
			}
			if len(files) == 0 {
				break
			}
			progress := false
			for _, f := range files {
				if err := s.deleteMediaFile(ctx, f); err != nil {
					s.Logger.WarnContext(ctx, "remove a generated file", "error", err.Error(), "file_id", f.ID)
					continue
				}
				removed++
				progress = true
			}
			if !progress {
				break
			}
		}
	}
	if _, err := s.Store.PurgeMediaJobsBefore(ctx, cutoff); err != nil {
		s.Logger.WarnContext(ctx, "remove finished media jobs", "error", err.Error())
	}
	if removed > 0 {
		s.Logger.InfoContext(ctx, "generated files removed by retention", "files", removed, "retention_days", setting.RetentionDays)
	}
	return removed
}
