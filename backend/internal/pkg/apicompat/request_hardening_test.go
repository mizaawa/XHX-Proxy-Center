package apicompat

import (
	"encoding/json"
	"testing"
)

func TestHardeningAnthropicStopSequences(t *testing.T) {
	for _, stop := range [][]string{nil, {}, {"END", "\nstop"}} {
		req := &AnthropicRequest{Model: "sn-deepseek-v4-1-flash-1017", StopSeqs: stop}
		out, err := AnthropicToChatCompletionsRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		if len(stop) == 0 {
			if len(out.Stop) != 0 {
				t.Fatal("empty stops not omitted")
			}
			continue
		}
		var got []string
		if json.Unmarshal(out.Stop, &got) != nil || len(got) != 2 || got[0] != stop[0] || got[1] != stop[1] {
			t.Fatal("stop_sequences lost")
		}
	}
}

func TestHardeningResponsesImageDetail(t *testing.T) {
	cases := []string{
		`[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":"high"}]}]`,
		`[{"role":"user","content":{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":"high"}}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":"high"}]`,
		`[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA==","detail":"high"}}]}]`,
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			out, err := ResponsesToChatCompletionsRequest(&ResponsesRequest{Model: "test", Input: json.RawMessage(input)})
			if err != nil || len(out.Messages) != 1 {
				t.Fatalf("conversion failed: %v", err)
			}
			var parts []ChatContentPart
			if json.Unmarshal(out.Messages[0].Content, &parts) != nil || len(parts) != 1 || parts[0].ImageURL == nil || parts[0].ImageURL.Detail != "high" {
				t.Fatal("image detail lost")
			}
		})
	}
	var part ResponsesContentPart
	if json.Unmarshal([]byte(`{"type":"input_image","detail":"low"}`), &part) != nil || part.Detail != "low" {
		t.Fatal("typed detail lost")
	}
}

func TestHardeningTypedChatParameters(t *testing.T) {
	raw := []byte(`{"model":"fixture","messages":[],"n":1,"seed":9007199254740993,"frequency_penalty":0,"presence_penalty":-0.5,"logprobs":false,"top_logprobs":0,"user":"synthetic-user"}`)
	var req ChatCompletionsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var before, after map[string]json.RawMessage
	_ = json.Unmarshal(raw, &before)
	_ = json.Unmarshal(encoded, &after)
	for _, field := range []string{"n", "seed", "frequency_penalty", "presence_penalty", "logprobs", "top_logprobs", "user"} {
		if string(before[field]) != string(after[field]) {
			t.Fatalf("field %s lost or changed", field)
		}
	}
	empty, _ := json.Marshal(ChatCompletionsRequest{})
	_ = json.Unmarshal(empty, &after)
	var absent map[string]json.RawMessage
	_ = json.Unmarshal(empty, &absent)
	for _, field := range []string{"n", "seed", "frequency_penalty", "presence_penalty", "logprobs", "top_logprobs", "user"} {
		if _, ok := absent[field]; ok {
			t.Fatalf("invented field %s", field)
		}
	}
}
