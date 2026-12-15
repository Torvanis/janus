package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
)

// Admin Test for speech, transcription, embeddings and reranking: one
// sample request through the template, reported as the request sent, the
// engine's first answer and the normalized result. Nothing is recorded or
// billed.

// Sample inputs a test sends when the administrator gives none.
const (
	customEngineTestSpeech = "Hello from Janus."
	customEngineTestQuery  = "red fruit"
)

var (
	customEngineTestTexts     = []string{"hello", "world"}
	customEngineTestDocuments = []string{"apple", "banana", "cherry"}
)

// customEngineTestWAV is the audio a transcription test sends when none is
// given: one second of a 440 Hz tone, 16 kHz mono 16-bit PCM.
func customEngineTestWAV() []byte {
	const rate, samples = 16000, 16000
	var buf bytes.Buffer
	le := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	le(uint32(36 + samples*2))
	buf.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1)) // PCM
	le(uint16(1)) // mono
	le(uint32(rate))
	le(uint32(rate * 2))
	le(uint16(2))
	le(uint16(16))
	buf.WriteString("data")
	le(uint32(samples * 2))
	for i := 0; i < samples; i++ {
		le(int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate)))
	}
	return buf.Bytes()
}

// customEngineTestDataRequest is the sample request for op; inputs
// override it.
func customEngineTestDataRequest(op, modelName string, in customEngineTestInputs) (*customEngineDataRequest, *APIError) {
	q := &customEngineDataRequest{values: map[string]any{customengine.PhModel: modelName}}
	switch op {
	case customengine.OpSpeech:
		text := strings.TrimSpace(in.Input)
		if text == "" {
			text = customEngineTestSpeech
		}
		q.inputs, q.format = []string{text}, "mp3"
		q.values[customengine.PhInput] = text
		q.values[customengine.PhFormat] = q.format
	case customengine.OpTranscribe:
		file := &customengine.File{Data: customEngineTestWAV(), ContentType: "audio/wav", Filename: "test.wav"}
		if in.File != "" {
			f, apiErr := inlineFile("file", in.File)
			if apiErr != nil {
				return nil, apiErr
			}
			if f != nil {
				// No name: the template's file part is named after the type.
				file = f
			}
		}
		q.values[customengine.PhFile] = file
		if file.Filename != "" {
			q.values[customengine.PhFilename] = file.Filename
		}
		q.values[customengine.PhFileContentType] = file.ContentType
	case customengine.OpEmbed:
		q.inputs = in.Texts
		if len(q.inputs) == 0 {
			q.inputs = customEngineTestTexts
		}
		q.values[customengine.PhInput] = q.inputs
	case customengine.OpRerank:
		query := strings.TrimSpace(in.Query)
		if query == "" {
			query = customEngineTestQuery
		}
		q.documents = in.Documents
		if len(q.documents) == 0 {
			q.documents = customEngineTestDocuments
		}
		q.values[customengine.PhQuery] = query
		q.values[customengine.PhDocuments] = q.documents
	}
	return q, nil
}

// runCustomEngineDataTest tests a speech, transcription, embeddings or
// rerank section. normalized holds kind audio (media with a preview),
// text (text), vectors (count, dims, first: the first numbers of the
// first vector) or scores (scores: [{index, score}] best first), and the
// usage the paths read.
func (s *Server) runCustomEngineDataTest(w http.ResponseWriter, r *http.Request, up *store.Upstream, t *customengine.Template, sec *customengine.Section,
	op, modelName string, version int, rowID string, in customEngineTestInputs,
) {
	q, apiErr := customEngineTestDataRequest(op, modelName, in)
	if apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	key, err := s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		WriteError(w, r, ErrUpstreamUnavailable(up.Name))
		return
	}
	wait := min(customEngineTimeout(sec), customEngineTestMaxWait)
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	started := time.Now()
	errs := []string{}
	out := map[string]any{"operation": op, "errors": &errs}
	client := s.customEngineClient(ctx, up)
	calls := 0
	fail := func(msg string) ([]byte, string, *APIError) { return nil, "", &APIError{Message: msg} }
	call := func(rendered *customengine.Rendered) ([]byte, string, *APIError) {
		req, err := s.customEngineRequest(ctx, up, key, modelName, rendered, client)
		if err != nil {
			return fail("The request cannot be built: " + err.Error())
		}
		calls++
		first := calls == 1
		if first {
			out["request"] = customEngineTestRequestView(req, rendered)
		}
		resp, err := client.Do(req)
		if err != nil {
			switch {
			case errors.Is(err, errRedirectElsewhere):
				return fail(errRedirectElsewhere.Error())
			case ctx.Err() != nil:
				return fail(fmt.Sprintf("The engine did not answer within %d seconds.", int(wait.Seconds())))
			}
			return fail("The engine could not be reached: " + err.Error())
		}
		limit := sec.Limits.ResponseCap()
		payload, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		ctype := resp.Header.Get("Content-Type")
		if first {
			out["status"] = resp.StatusCode
			out["raw_content_type"] = ctype
			out["raw_response"] = customEngineTestRaw(payload, ctype)
		}
		switch {
		case rerr != nil:
			return fail("Reading the engine's answer failed: " + rerr.Error())
		case int64(len(payload)) > limit:
			return fail(fmt.Sprintf("The answer is larger than the template's limit of %d bytes.", limit))
		case resp.StatusCode < 200 || resp.StatusCode > 299:
			return fail(fmt.Sprintf("The engine answered HTTP %d: %s", resp.StatusCode, customengine.ErrorMessage(payload, sec.Response.Error)))
		}
		return payload, ctype, nil
	}
	model := &store.Model{UpstreamID: up.ID, Name: modelName}
	res, apiErr := s.customEngineDataRun(ctx, up, model, t, sec, op, q, call)
	if calls > 1 {
		out["calls"] = calls
	}
	if apiErr != nil {
		errs = append(errs, apiErr.Message)
	} else {
		normalized := map[string]any{}
		switch op {
		case customengine.OpSpeech:
			normalized["kind"] = "audio"
			normalized["media"] = []map[string]any{customEngineTestMedia("audio", res.audio, res.audioType)}
		case customengine.OpTranscribe:
			normalized["kind"] = "text"
			normalized["text"] = res.text
		case customengine.OpEmbed:
			normalized["kind"] = "vectors"
			normalized["count"] = len(res.vectors)
			normalized["dims"] = len(res.vectors[0])
			normalized["first"] = res.vectors[0][:min(5, len(res.vectors[0]))]
		case customengine.OpRerank:
			normalized["kind"] = "scores"
			normalized["scores"] = sortedScores(res.scores, 0)
		}
		if len(res.used) > 0 {
			normalized["usage"] = res.used
		}
		out["normalized"] = normalized
	}
	out["duration_ms"] = time.Since(started).Milliseconds()
	s.audit(r, "custom_engine_model_tested", "custom_engine_model", rowID, nil,
		map[string]any{"upstream_id": up.ID, "name": modelName, "operation": op, "version": version, "status": out["status"], "ok": len(errs) == 0})
	WriteJSON(w, http.StatusOK, out)
}
