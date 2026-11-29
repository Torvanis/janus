package httpapi

import (
	"errors"
	"net/http"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/secgw/classify"
	"github.com/torvanis/janus/internal/store"
)

// Image and video safety setting: which vision classifier judges the
// pictures models send back, and which video-capable model judges the
// videos they make. Child Safety always uses it; a policy's image_safety check uses
// it unless the check names its own classifier.

// imageSafetyClassifier is a model the setting may choose.
type imageSafetyClassifier struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Upstream string `json:"upstream_name"`
	Model    string `json:"model_name"`
}

// imageSafetyView is the GET/PUT reply.
type imageSafetyView struct {
	Settings    store.ImageSafetySettings   `json:"settings"`
	Classifiers []imageSafetyClassifier     `json:"classifiers"`
	Categories  []store.ImageSafetyCategory `json:"categories"`
	// Classifier is the chosen model's name ("" = none chosen).
	Classifier string `json:"classifier"`
	// State is ready, not_configured or unavailable (chosen but cannot
	// be called: removed, disabled, wrong wire format, breaker open).
	State string `json:"state"`
	// ChildDefaults are the categories Child Safety blocks (all but safe);
	// AdultDefaults the ones a new policy check starts with.
	ChildDefaults []string `json:"child_defaults"`
	AdultDefaults []string `json:"adult_defaults"`

	// Video safety: the models that take video input (capability
	// input.video, administrator > measured > provider), the chosen one's
	// name and its state (ready, not_configured, unavailable).
	VideoClassifiers []imageSafetyClassifier `json:"video_classifiers"`
	VideoClassifier  string                  `json:"video_classifier"`
	VideoState       string                  `json:"video_state"`
	// ChildVideoRequireCheck is the effective "require video check for
	// children" switch.
	ChildVideoRequireCheck bool `json:"child_video_require_check"`
	// Video limits in force (defaults filled in).
	VideoLimits videoLimits `json:"video_limits"`
}

// videoLimits are the effective video check bounds.
type videoLimits struct {
	TimeoutMs  int   `json:"timeout_ms"`
	MaxBytes   int64 `json:"max_bytes"`
	MaxSeconds int   `json:"max_seconds"`
}

// takesVideo reports whether a model's capabilities in force say it takes
// video input.
func takesVideo(m *store.Model) bool {
	takes, known := m.CapabilityProfile().Bool(adapter.CapInVideo)
	return known && takes
}

func (s *Server) imageSafetyView(r *http.Request) (imageSafetyView, error) {
	ctx := r.Context()
	st, err := s.Store.ImageSafety(ctx)
	if err != nil {
		return imageSafetyView{}, err
	}
	models, err := s.Store.ListModels(ctx, store.ModelFilter{ClassifierOnly: true})
	if err != nil {
		return imageSafetyView{}, err
	}
	v := imageSafetyView{Settings: st, Classifiers: []imageSafetyClassifier{}, Categories: store.ImageSafetyCategories(),
		ChildDefaults: store.ImageSafetyUnsafeSlugs(), AdultDefaults: store.ImageSafetyAdultDefaults(), State: "not_configured"}
	ups := map[string]*store.Upstream{}
	for _, m := range models {
		if m.ClassifierRole != store.ClassifierRoleDecision {
			continue
		}
		up := ups[m.UpstreamID]
		if up == nil {
			if up, err = s.Store.UpstreamByID(ctx, m.UpstreamID); err != nil {
				continue
			}
			ups[m.UpstreamID] = up
		}
		v.Classifiers = append(v.Classifiers, imageSafetyClassifier{ID: m.ID, Name: m.PublicName(), Upstream: up.Name, Model: m.Name})
		if m.ID == st.ClassifierModelID {
			v.Classifier = up.Name + " / " + m.PublicName()
		}
	}
	v.VideoClassifiers, v.VideoState = []imageSafetyClassifier{}, "not_configured"
	v.ChildVideoRequireCheck = st.ChildVideoRequired()
	v.VideoLimits = videoLimits{TimeoutMs: int(st.VideoTimeout().Milliseconds()), MaxBytes: st.VideoBytes(), MaxSeconds: st.VideoSeconds()}
	all, err := s.Store.ListModels(ctx, store.ModelFilter{})
	if err != nil {
		return imageSafetyView{}, err
	}
	for _, m := range all {
		chosen := m.ID == st.VideoClassifierModelID
		if !chosen && (m.Status != "enabled" || !takesVideo(m)) {
			continue
		}
		v.VideoClassifiers = append(v.VideoClassifiers, imageSafetyClassifier{ID: m.ID, Name: m.PublicName(), Upstream: m.UpstreamName, Model: m.Name})
		if chosen {
			v.VideoClassifier = m.UpstreamName + " / " + m.PublicName()
			v.VideoState = "ready"
			if m.Status != "enabled" || !takesVideo(m) || !m.Live() {
				v.VideoState = "unavailable"
			}
		}
	}
	if st.VideoClassifierModelID != "" && v.VideoClassifier == "" {
		v.VideoState = "unavailable"
	}
	if st.ClassifierModelID != "" {
		v.State = "ready"
		cl, err := s.secgwClassifiers().For(ctx, st.ClassifierModelID)
		switch {
		case err != nil:
			v.State = "unavailable"
		default:
			if d, ok := cl.(classify.ImageDecider); !ok || !d.SupportsImages() {
				v.State = "unavailable"
			} else if b, ok := cl.(*classify.Breaker); ok && b.Open() {
				v.State = "unavailable"
			}
		}
	}
	return v, nil
}

func (s *Server) handleGetImageSafety(w http.ResponseWriter, r *http.Request) {
	v, err := s.imageSafetyView(r)
	if err != nil {
		writeSecgwError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, v)
}

func (s *Server) handlePutImageSafety(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in store.ImageSafetySettings
	if err := decodeJSON(r, &in); err != nil {
		writeSecgwError(w, r, err)
		return
	}
	if err := in.Normalize(); err != nil {
		writeSecgwError(w, r, err)
		return
	}
	if in.ClassifierModelID != "" {
		m, err := s.Store.ModelByID(ctx, in.ClassifierModelID)
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, ErrInvalidRequest("That classifier model does not exist.").WithParam("classifier_model_id"))
			return
		}
		if err != nil {
			writeSecgwError(w, r, err)
			return
		}
		if m.ClassifierRole != store.ClassifierRoleDecision {
			WriteError(w, r, ErrInvalidRequest(m.PublicName()+" cannot check pictures. Choose a vision decision model (System One wire format) and set its classifier role to decision on the Classifiers tab first.").WithParam("classifier_model_id"))
			return
		}
	}
	if in.VideoClassifierModelID != "" {
		m, err := s.Store.ModelByID(ctx, in.VideoClassifierModelID)
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, ErrInvalidRequest("That video classifier model does not exist.").WithParam("video_classifier_model_id"))
			return
		}
		if err != nil {
			writeSecgwError(w, r, err)
			return
		}
		if !takesVideo(m) {
			WriteError(w, r, ErrInvalidRequest(m.PublicName()+" does not take video input. Choose a model whose Video input capability is on (Models → the model → Capabilities), such as Gemini or a Qwen-VL model on vLLM.").WithParam("video_classifier_model_id"))
			return
		}
	}
	before, _ := s.Store.ImageSafety(ctx)
	if err := s.Store.SetImageSafety(ctx, in); err != nil {
		writeSecgwError(w, r, err)
		return
	}
	s.InvalidateConfigCache()
	after, _ := s.Store.ImageSafety(ctx)
	s.audit(r, "image_safety_updated", "secgw_policy", store.SecgwFamilyPolicyID, imageSafetyAudit(before), imageSafetyAudit(after))
	s.handleGetImageSafety(w, r)
}

func imageSafetyAudit(st store.ImageSafetySettings) map[string]any {
	return map[string]any{"classifier_model_id": st.ClassifierModelID, "timeout_ms": st.TimeoutMs, "max_dimension": st.MaxDimension, "max_images": st.MaxImages,
		"video_classifier_model_id": st.VideoClassifierModelID, "video_timeout_ms": st.VideoTimeoutMs, "max_video_bytes": st.MaxVideoBytes,
		"max_video_seconds": st.MaxVideoSeconds, "child_video_require_check": st.ChildVideoRequired()}
}
