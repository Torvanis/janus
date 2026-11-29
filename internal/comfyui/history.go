package comfyui

import (
	"encoding/json"
	"path"
	"strings"
	"time"
)

// HistoryEntry is one finished prompt from GET /history/{id}.
type HistoryEntry struct {
	Outputs map[string]map[string]json.RawMessage `json:"outputs"`
	Status  *struct {
		StatusStr string              `json:"status_str"`
		Completed bool                `json:"completed"`
		Messages  [][]json.RawMessage `json:"messages"`
	} `json:"status"`
}

// FileRef names one file ComfyUI saved.
type FileRef struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
	// Format is VHS_VideoCombine's MIME-ish format ("video/h264-mp4").
	Format string `json:"format,omitempty"`
	// FrameRate is VHS_VideoCombine's frame rate, when it says.
	FrameRate float64 `json:"frame_rate,omitempty"`
}

// Succeeded reports a prompt that ran to the end.
func (h *HistoryEntry) Succeeded() bool {
	if h.Status == nil {
		// Old servers recorded no status; outputs mean it ran.
		return len(h.Outputs) > 0
	}
	return h.Status.StatusStr == "success" || (h.Status.StatusStr == "" && h.Status.Completed)
}

// message finds a status message by event name.
func (h *HistoryEntry) message(event string) map[string]any {
	if h.Status == nil {
		return nil
	}
	for _, m := range h.Status.Messages {
		if len(m) != 2 {
			continue
		}
		var name string
		if json.Unmarshal(m[0], &name) != nil || name != event {
			continue
		}
		var data map[string]any
		_ = json.Unmarshal(m[1], &data)
		if data == nil {
			data = map[string]any{}
		}
		return data
	}
	return nil
}

// Interrupted reports a prompt that was stopped by /interrupt.
func (h *HistoryEntry) Interrupted() bool { return h.message("execution_interrupted") != nil }

// Failure explains a prompt that did not succeed, without the traceback.
func (h *HistoryEntry) Failure() string {
	if h.Interrupted() {
		return "The job was stopped on the engine."
	}
	if m := h.message("execution_error"); m != nil {
		msg, _ := m["exception_message"].(string)
		node, _ := m["node_type"].(string)
		msg = strings.TrimSpace(msg)
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		if node != "" {
			return "ComfyUI failed in node " + node + ": " + msg
		}
		return "ComfyUI failed: " + msg
	}
	return "ComfyUI reported the job as failed without a reason."
}

// EngineTime is how long the engine worked on the prompt (execution_start
// to execution_success), 0 when the messages do not say.
func (h *HistoryEntry) EngineTime() time.Duration {
	start, end := h.message("execution_start"), h.message("execution_success")
	if start == nil || end == nil {
		return 0
	}
	a, _ := start["timestamp"].(float64)
	b, _ := end["timestamp"].(float64)
	if a <= 0 || b < a {
		return 0
	}
	return time.Duration(b-a) * time.Millisecond
}

// Extensions Janus treats as each kind of result.
var (
	imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true}
	videoExt = map[string]bool{".mp4": true, ".webm": true, ".mov": true, ".mkv": true, ".gif": true, ".webp": true, ".avi": true}
	audioExt = map[string]bool{".flac": true, ".mp3": true, ".wav": true, ".ogg": true, ".opus": true, ".m4a": true}
)

// Files lists the result files of the given output nodes, in node order,
// of the kind the modality makes. Image results come from "images" lists
// that are not animated; video from animated "images" (SaveVideo,
// SaveWEBM), "gifs" (VHS_VideoCombine) or "video"; audio from "audio".
func (h *HistoryEntry) Files(nodes []string, modality string) []FileRef {
	var out []FileRef
	for _, id := range nodes {
		node := h.Outputs[id]
		if node == nil {
			continue
		}
		animated := false
		if raw, ok := node["animated"]; ok {
			var flags []bool
			if json.Unmarshal(raw, &flags) == nil {
				for _, f := range flags {
					animated = animated || f
				}
			}
		}
		var keys []string
		switch modality {
		case ModalityImage:
			if !animated {
				keys = []string{"images"}
			}
		case ModalityVideo:
			keys = []string{"gifs", "video", "videos"}
			if animated {
				keys = append(keys, "images")
			}
		case ModalityAudio:
			keys = []string{"audio"}
		}
		want := map[string]map[string]bool{ModalityImage: imageExt, ModalityVideo: videoExt, ModalityAudio: audioExt}[modality]
		for _, k := range keys {
			var items []FileRef
			if json.Unmarshal(node[k], &items) != nil {
				continue
			}
			for _, f := range items {
				if f.Filename == "" || strings.Contains(f.Filename, "..") {
					continue
				}
				if f.Type != "" && f.Type != "output" && f.Type != "temp" {
					continue
				}
				if !want[strings.ToLower(path.Ext(f.Filename))] {
					continue
				}
				out = append(out, f)
			}
		}
	}
	return out
}
