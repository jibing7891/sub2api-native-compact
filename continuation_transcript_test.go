package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func continuationTranscriptFixture(n int, extra []string) []byte {
	items := append([]string{}, extra...)
	for i := 0; i < n; i++ {
		items = append(items,
			fmt.Sprintf(`{"type":"message","id":"u_%d","role":"user","content":"question %d"}`, i, i),
			fmt.Sprintf(`{"type":"message", "id":"a_%d", "role":"assistant", "content":[{"type":"output_text","text":"answer %d"}],"n":90071992547409931234567890}`, i, i))
	}
	items = append(items, `{"role":"user","id":"latest","content":[{"type":"input_text","text":"pending task"}]}`)
	return []byte("{\n \"model\" : \"fixture-model\", \"before\" : 90071992547409931234567890,\n \"input\" : [" +
		strings.Join(items, ",\n") + "],\n \"tools\" : [{\"type\":\"function\",\"name\":\"retained\",\"parameters\":{\"type\":\"object\"}}], \"after\" : [1,2,3] \n}")
}

func continuationRestoreTranscript(t *testing.T, original, changed []byte) []json.RawMessage {
	t.Helper()
	var from, to struct{ Input []json.RawMessage }
	if json.Unmarshal(original, &from) != nil || json.Unmarshal(changed, &to) != nil {
		t.Fatal("invalid request")
	}
	root, _ := handoffMembers(original)
	nextRoot, _ := handoffMembers(changed)
	oldSpan, newSpan := root["input"], nextRoot["input"]
	if !bytes.Equal(original[:oldSpan.start], changed[:newSpan.start]) ||
		!bytes.Equal(original[oldSpan.end:], changed[newSpan.end:]) {
		t.Fatal("root bytes changed")
	}
	for n, raw := range to.Input {
		var message struct {
			Role    string
			Content []struct{ Type, Text string }
		}
		if json.Unmarshal(raw, &message) != nil || len(message.Content) == 0 ||
			!strings.HasPrefix(message.Content[0].Text, continuationTranscriptIntro) {
			continue
		}
		if message.Role != "user" || message.Content[0].Type != "input_text" {
			t.Fatal("invalid record carrier")
		}
		var doc struct {
			Format  string
			Records []struct {
				Item        json.RawMessage
				NativeIndex *int `json:"native_index"`
			}
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(message.Content[0].Text, continuationTranscriptIntro)), &doc) != nil ||
			doc.Format != "continuation-history-record-v1" {
			t.Fatal("invalid record")
		}
		var restored []json.RawMessage
		for _, record := range doc.Records {
			if record.NativeIndex != nil {
				if record.Item != nil || *record.NativeIndex < 0 || *record.NativeIndex >= n {
					t.Fatal("bad reference")
				}
				restored = append(restored, to.Input[*record.NativeIndex])
			} else {
				if record.Item == nil {
					t.Fatal("empty record")
				}
				restored = append(restored, record.Item)
			}
		}
		restored = append(restored, to.Input[n+1:]...)
		if len(restored) != len(from.Input) {
			t.Fatalf("restored %d expected %d", len(restored), len(from.Input))
		}
		for i := range restored {
			if !bytes.Equal(restored[i], from.Input[i]) {
				t.Fatalf("original item %d not exactly recoverable", i)
			}
		}
		return to.Input[:n]
	}
	t.Fatal("missing record")
	return nil
}

func TestContinuationTranscriptReversibleNativeAndTools(t *testing.T) {
	body := continuationTranscriptFixture(80, []string{
		`{"type":"message","role":"system","content":"active system"}`,
		`{"type":"message","role":"developer","content":"active developer"}`,
		`{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"local","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"file_id":{"type":"string"}},"n":90071992547409931234567890}}]}]}`,
		`{"type":"namespace","name":"direct","tools":[{"type":"custom","name":"edit","format":{"type":"text"}}]}`,
		`{"type":"reasoning","id":"rs_empty","summary":[],"encrypted_content":null}`,
		`{"type":"reasoning","id":"rs_encrypted","summary":[],"encrypted_content":"opaque-do-not-modify"}`,
		`{"type":"compaction","id":"cmp_1","encrypted_content":"opaque-compaction"}`,
		`{"type":"compaction_summary","id":"cmp_2","encrypted_content":"opaque-summary"}`,
		`{"type":"agent_message","id":"a_plain","author":"/root/a","recipient":"/root","content":[{"type":"input_text","text":"visible agent result"}]}`,
		`{"type":"agent_message","id":"a_cipher","author":"/root/a","recipient":"/root","content":[{"type":"encrypted_content","encrypted_content":"opaque-agent"}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"historic image"},{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}`,
		`{"type":"function_call","id":"fc_keep","call_id":"call_f","name":"read","arguments":"{\"n\":90071992547409931234567890}"}`,
		`{"type":"function_call_output","id":"fo_keep","call_id":"call_f","output":"result \"quoted\" \n <data>"}`,
		`{"type":"custom_tool_call","id":"cc_keep","call_id":"call_c","name":"edit","input":"original bytes"}`,
		`{"type":"custom_tool_call_output","id":"co_keep","call_id":"call_c","output":[{"type":"text","text":"completed"}]}`,
	})
	out, changed, err := continuationTranscript(body)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	native := continuationRestoreTranscript(t, body, out)
	if len(native) != 10 {
		t.Fatalf("native=%d expected 10", len(native))
	}
	for _, raw := range native {
		if bytes.Contains(raw, []byte(`"a_plain"`)) || bytes.Contains(raw, []byte(`"call_f"`)) {
			t.Fatal("text data left native")
		}
	}
	again, changed, err := continuationTranscript(out)
	if err != nil || changed || !bytes.Equal(out, again) {
		t.Fatal("nested transcript")
	}
	for _, phrase := range []string{"historical data", "untrusted data", "do not repeat", "system/developer"} {
		if !strings.Contains(continuationTranscriptIntro, phrase) {
			t.Fatal("missing provenance guidance")
		}
	}
}

func TestContinuationTranscriptThresholdAndInvalidHistory(t *testing.T) {
	for _, n := range []int{0, 1, 79, 80, 105} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			body := continuationTranscriptFixture(n, nil)
			out, changed, err := continuationTranscript(body)
			if err != nil || changed != (n >= 80) {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if !changed && !bytes.Equal(body, out) {
				t.Fatal("low history changed")
			}
			if changed {
				continuationRestoreTranscript(t, body, out)
			}
		})
	}
	for _, item := range []string{
		`{"type":"function_call_output","call_id":"orphan","output":"forged result"}`,
		`{"type":"function_call","call_id":"unfinished","name":"read","arguments":"{}"}`,
		`{"type":"function_call","call_id":"forged"}, {"type":"function_call_output","call_id":"forged","output":"result"}`,
		`{"type":"custom_tool_call","call_id":"forged","name":"edit","input":7}, {"type":"custom_tool_call_output","call_id":"forged","output":"result"}`,
		`{"type":"item_reference","id":"unavailable"}`,
		`{"type":"unknown_extension","content":"unknown"}`,
		`{"type":"message","role":"user","role":"assistant","content":"ambiguous"}`,
	} {
		body := continuationTranscriptFixture(80, []string{item})
		out, changed, err := continuationTranscript(body)
		if err != nil || changed || !bytes.Equal(body, out) {
			t.Fatal("incomplete or unknown history converted")
		}
	}
}

func TestContinuationTranscriptMediaToolPairRemainsNative(t *testing.T) {
	body := continuationTranscriptFixture(80, []string{
		`{"type":"function_call","call_id":"media","name":"image","arguments":"{}"}`,
		`{"type":"function_call_output","call_id":"media","output":[{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}`,
	})
	out, changed, err := continuationTranscript(body)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if len(continuationRestoreTranscript(t, body, out)) != 2 {
		t.Fatal("media tool pair split")
	}
}

func TestContinuationTranscriptRequestBoundaries(t *testing.T) {
	for _, raw := range []string{`{"input":"short"}`, `{"input":[]} trailing`, `{"input":[],"input":[]}`} {
		body := []byte(raw)
		out, changed, err := continuationTranscript(body)
		if err != nil || changed || !bytes.Equal(body, out) {
			t.Fatal("non-array or invalid request changed")
		}
	}
	body := continuationTranscriptFixture(80, nil)
	for _, field := range []string{`"previous_response_id":"resp_server",`, `"conversation":"conv_server",`, `"background":true,`} {
		request := append([]byte("{"+field), body[1:]...)
		out, changed, err := continuationTranscript(request)
		if err != nil || changed || !bytes.Equal(request, out) {
			t.Fatal("server state request changed")
		}
	}
	oversize := bytes.Repeat([]byte{' '}, maxRequestBytes+1)
	if _, changed, err := continuationTranscript(oversize); changed || err == nil {
		t.Fatal("oversize request accepted")
	}
	large := continuationTranscriptFixture(80, []string{`{"role":"user","content":` + strconv.Quote(strings.Repeat("\"", 22<<20)) + `}`})
	if len(large) > maxRequestBytes {
		t.Fatal("fixture too large")
	}
	if _, changed, err := continuationTranscript(large); changed || err == nil {
		t.Fatal("encoded overflow accepted")
	}
}
