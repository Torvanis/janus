package adapter

import (
	"fmt"
	"testing"
)

func searchItem(id, status, action string) string {
	return fmt.Sprintf(`{"id":%q,"type":"web_search_call","status":%q,"action":{"type":%q,"query":"tides"}}`, id, status, action)
}

func itemDone(i int, item string) string {
	return fmt.Sprintf(`data: {"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item)
}

func claudeResult(i int, id, content string) string {
	return fmt.Sprintf(`data: {"type":"content_block_start","index":%d,"content_block":{"type":"web_search_tool_result","tool_use_id":%q,"content":%s}}`, i, id, content)
}

func geminiSearch(id string, answered bool, queries string) []string {
	out := []string{fmt.Sprintf(`data: {"candidates":[{"content":{"parts":[{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","args":{"queries":%s},"id":%q}}]}}]}`, queries, id)}
	if answered {
		out = append(out, fmt.Sprintf(`data: {"candidates":[{"content":{"parts":[{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","response":{"search_suggestions":"x"},"id":%q}}]}}]}`, id))
	}
	return out
}

// The provider bills the searches it ran, also when the reply is cut before
// the event with its own count. When that event comes, its count is the one
// that is billed, never both.
func TestSearchesOfACutStreamAreCounted(t *testing.T) {
	const results, failed = `[{"type":"web_search_result","url":"https://a.example/","title":"A"}]`, `{"type":"web_search_tool_result_error","error_code":"unavailable"}`
	responses := []string{
		`data: {"type":"response.created","response":{"id":"r","status":"in_progress","usage":null}}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"in_progress"}}`,
		itemDone(0, searchItem("ws_1", "completed", "search")),
		itemDone(0, searchItem("ws_1", "completed", "search")), // sent twice
		itemDone(1, searchItem("ws_2", "completed", "open_page")),
		itemDone(2, searchItem("ws_3", "completed", "search")),
		`data: {"type":"response.output_item.added","output_index":3,"item":{"id":"ws_4","type":"web_search_call","status":"in_progress"}}`,
		`data: {"type":"response.output_text.delta","delta":"High tide is at \"web_search_call\"."}`,
	}
	completed := func(items string) string {
		return `data: {"type":"response.completed","response":{"id":"r","status":"completed","output":[` + items + `],"usage":{"input_tokens":20,"output_tokens":9}}}`
	}
	claude := []string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":25,"output_tokens":1,"server_tool_use":{"web_search_requests":0}}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s1","name":"web_search","input":{}}}`,
		claudeResult(1, "s1", results),
		claudeResult(3, "s2", results),
		claudeResult(5, "s3", failed),
		`data: {"type":"content_block_start","index":6,"content_block":{"type":"server_tool_use","id":"s4","name":"web_search","input":{}}}`,
	}
	claudeEnd := func(n int) string {
		return fmt.Sprintf(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":90,"server_tool_use":{"web_search_requests":%d}}}`, n)
	}
	gemini := append(append(geminiSearch("a", true, `["tides","moon"," "]`), geminiSearch("b", true, `["tides"]`)...), geminiSearch("c", false, `["never answered"]`)...)
	const grounded = `data: {"candidates":[{"content":{"parts":[{"text":"."}]}%s,"groundingMetadata":{"webSearchQueries":["tides"]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`

	for _, c := range []struct {
		name     string
		adapter  Adapter
		frames   []string
		searches int64
		fee      int64
	}{
		{"Responses, cut", &OpenAICompatible{}, responses, 2, 0},
		{"Responses, finished", &OpenAICompatible{}, append(responses[:len(responses):len(responses)], completed(searchItem("ws_1", "completed", "search")+","+searchItem("ws_3", "completed", "search")+","+searchItem("ws_4", "completed", "search"))), 3, 0},
		{"Responses, the last event without its items", &OpenAICompatible{}, append(responses[:len(responses):len(responses)], completed("")), 2, 0},
		{"Responses translated to chat, cut", &Codex{}, responses, 2, 0},
		{"Responses translated to chat, finished", &Codex{}, append(responses[:len(responses):len(responses)], completed(searchItem("ws_1", "completed", "search")+","+searchItem("ws_3", "completed", "search"))), 2, 0},
		{"a search that failed", &Codex{}, []string{itemDone(0, searchItem("ws_1", "failed", "search"))}, 0, 0},
		{"Claude, cut", &Anthropic{}, claude, 2, 2 * anthropicWebSearchFeeNano},
		{"Claude, finished", &Anthropic{}, append(claude[:len(claude):len(claude)], claudeEnd(3)), 3, 3 * anthropicWebSearchFeeNano},
		{"Claude counts fewer than it showed", &Anthropic{}, append(claude[:len(claude):len(claude)], claudeEnd(1)), 1, anthropicWebSearchFeeNano},
		{"Gemini, cut", &Gemini{}, gemini, 2, 2 * geminiSearchFeeNano},
		{"Gemini, cut after a first count", &Gemini{}, append(gemini[:len(gemini):len(gemini)], fmt.Sprintf(grounded, "")), 2, 2 * geminiSearchFeeNano},
		{"Gemini, finished", &Gemini{}, append(gemini[:len(gemini):len(gemini)], fmt.Sprintf(grounded, `,"finishReason":"STOP"`)), 1, geminiSearchFeeNano},
	} {
		t.Run(c.name, func(t *testing.T) {
			col := c.adapter.NewStreamCollector()
			for _, f := range c.frames {
				col.Feed([]byte(f))
				col.Usage() // the gateway asks after every line
			}
			for range 2 {
				if u := col.Usage(); u.ToolCalls[ToolWebSearch] != c.searches || u.ToolFeeNano != c.fee {
					t.Errorf("%d searches with a fee of %d, want %d and %d", u.ToolCalls[ToolWebSearch], u.ToolFeeNano, c.searches, c.fee)
				}
			}
		})
	}
}
