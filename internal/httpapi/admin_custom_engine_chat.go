package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
)

// Admin Test for chat: a sample conversation through the template, sent
// buffered and, when the section streams, streamed. Reported: the request
// sent, the engine's first answer, and normalized kind chat (text, finish,
// usage; stream: the same plus how many events were read and the first
// raw events, so a wrong delta path shows). Nothing is recorded or billed.

// customEngineTestChat is the message a chat test sends by default.
const customEngineTestChat = "Say hello in five words."

// customEngineTestEvents is how many raw stream events a test shows.
const customEngineTestEvents = 5

func (s *Server) runCustomEngineChatTest(w http.ResponseWriter, r *http.Request, up *store.Upstream, t *customengine.Template, sec *customengine.Section,
	modelName string, version int, rowID string, in customEngineTestInputs,
) {
	text := strings.TrimSpace(in.Prompt)
	if text == "" {
		text = customEngineTestChat
	}
	body, _ := json.Marshal(map[string]any{"model": modelName, "messages": []any{map[string]any{"role": "user", "content": text}}, "max_tokens": 64})
	q, apiErr := readCustomEngineChat(body, t, sec, modelName)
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
	out := map[string]any{"operation": customengine.OpChat, "errors": &errs}
	client := s.customEngineClient(ctx, up)
	normalized := map[string]any{"kind": "chat"}
	send := func(section *customengine.Section) (*http.Response, string) {
		rendered, err := customengine.Render(section, q.values)
		if err != nil {
			return nil, "The test request cannot be filled in: " + strings.TrimSuffix(err.Error(), ".") + "."
		}
		req, err := s.customEngineRequest(ctx, up, key, modelName, rendered, client)
		if err != nil {
			return nil, "The request cannot be built: " + err.Error()
		}
		if _, seen := out["request"]; !seen {
			out["request"] = customEngineTestRequestView(req, rendered)
		}
		resp, err := client.Do(req)
		if err != nil {
			switch {
			case errors.Is(err, errRedirectElsewhere):
				return nil, errRedirectElsewhere.Error()
			case ctx.Err() != nil:
				return nil, fmt.Sprintf("The engine did not answer within %d seconds.", int(wait.Seconds()))
			}
			return nil, "The engine could not be reached: " + err.Error()
		}
		return resp, ""
	}
	limit := sec.Limits.ResponseCap()
	streams := sec.Stream.Streams()

	if !streams || !sec.Stream.Always {
		if resp, msg := send(sec); msg != "" {
			errs = append(errs, msg)
		} else {
			payload, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			_ = resp.Body.Close()
			ctype := resp.Header.Get("Content-Type")
			out["status"] = resp.StatusCode
			out["raw_content_type"] = ctype
			out["raw_response"] = customEngineTestRaw(payload, ctype)
			switch {
			case rerr != nil:
				errs = append(errs, "Reading the engine's answer failed: "+rerr.Error())
			case int64(len(payload)) > limit:
				errs = append(errs, fmt.Sprintf("The answer is larger than the template's limit of %d bytes.", limit))
			case resp.StatusCode < 200 || resp.StatusCode > 299:
				errs = append(errs, fmt.Sprintf("The engine answered HTTP %d: %s", resp.StatusCode, customengine.ErrorMessage(payload, sec.Response.Error)))
			default:
				reply, err := customengine.ParseChatReplyBody(payload, sec)
				if err != nil {
					errs = append(errs, "The reply cannot be read: "+err.Error())
					break
				}
				normalized["text"] = reply.Text
				normalized["finish"] = customengine.MapFinish(reply.Finish, sec.Response.FinishMap)
				if reply.Finish != "" {
					normalized["finish_raw"] = reply.Finish
				}
				if u := chatTestUsage(reply.PromptTokens, reply.CompletionTokens); u != nil {
					normalized["usage"] = u
				}
			}
		}
	}

	if streams {
		st := map[string]any{}
		normalized["stream"] = st
		if resp, msg := send(sec.StreamSection()); msg != "" {
			errs = append(errs, "Streamed: "+msg)
		} else {
			s.readChatTestStream(resp, sec, limit, st, &errs)
		}
		if sec.Stream.Always {
			for _, k := range []string{"text", "finish", "usage"} {
				if v, ok := st[k]; ok {
					normalized[k] = v
				}
			}
			out["status"] = st["status"]
		}
	}
	out["normalized"] = normalized
	out["duration_ms"] = time.Since(started).Milliseconds()
	s.audit(r, "custom_engine_model_tested", "custom_engine_model", rowID, nil,
		map[string]any{"upstream_id": up.ID, "name": modelName, "operation": customengine.OpChat, "version": version, "status": out["status"], "ok": len(errs) == 0})
	WriteJSON(w, http.StatusOK, out)
}

// readChatTestStream reads a streamed test answer into st: status, text,
// finish, usage, events (how many were read), first_events (raw) and done
// (the engine said the stream ended).
func (s *Server) readChatTestStream(resp *http.Response, sec *customengine.Section, limit int64, st map[string]any, errs *[]string) {
	defer func() { _ = resp.Body.Close() }()
	st["status"] = resp.StatusCode
	st["content_type"] = resp.Header.Get("Content-Type")
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		*errs = append(*errs, fmt.Sprintf("Streamed: the engine answered HTTP %d: %s", resp.StatusCode, customengine.ErrorMessage(payload, sec.Response.Error)))
		return
	}
	reader := bufio.NewReader(io.LimitReader(resp.Body, limit+1))
	var text strings.Builder
	first := []string{}
	events := 0
	done, finish := false, ""
	var in, outTok *int64
	var total int64
	for !done {
		line, err := reader.ReadBytes('\n')
		total += int64(len(line))
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && len(first) < customEngineTestEvents {
			first = append(first, customengine.TruncateText(string(trimmed), 500))
		}
		if len(line) > 0 {
			ev, ok, perr := customengine.ParseChatEvent(line, sec.Stream, sec.Usage)
			if perr != nil {
				*errs = append(*errs, "Streamed: "+perr.Error())
				break
			}
			if ok {
				events++
				if ev.Error != "" {
					*errs = append(*errs, "Streamed: the engine reported an error: "+ev.Error)
					break
				}
				text.WriteString(ev.Delta)
				if ev.Finish != "" {
					finish = ev.Finish
				}
				if ev.PromptTokens != nil {
					in = ev.PromptTokens
				}
				if ev.CompletionTokens != nil {
					outTok = ev.CompletionTokens
				}
				done = ev.Done
			}
		}
		if total > limit {
			*errs = append(*errs, fmt.Sprintf("Streamed: the answer is larger than the template's limit of %d bytes.", limit))
			break
		}
		if err != nil {
			if err != io.EOF {
				*errs = append(*errs, "Streamed: reading the stream failed: "+err.Error())
			}
			break
		}
	}
	st["text"] = text.String()
	st["finish"] = customengine.MapFinish(finish, sec.Response.FinishMap)
	if finish != "" {
		st["finish_raw"] = finish
	}
	if u := chatTestUsage(in, outTok); u != nil {
		st["usage"] = u
	}
	st["events"] = events
	st["first_events"] = first
	st["done"] = done
	if events > 0 && text.Len() == 0 {
		*errs = append(*errs, "Streamed: the events carry no text at "+sec.Stream.Delta+"; check the delta path against the events shown.")
	}
}

func chatTestUsage(in, out *int64) map[string]int64 {
	if in == nil && out == nil {
		return nil
	}
	u := map[string]int64{}
	if in != nil {
		u[customengine.UsagePromptTokens] = *in
	}
	if out != nil {
		u[customengine.UsageCompletionTokens] = *out
	}
	return u
}
