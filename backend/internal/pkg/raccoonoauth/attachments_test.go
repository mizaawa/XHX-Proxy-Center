package raccoonoauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func attachmentRequest(data, id, role string) []byte {
	raw, _ := json.Marshal(map[string]any{"model": "test", "unknown_number": json.RawMessage("9007199254740993"), "messages": []any{map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": "Read file"}, map[string]any{"type": "file", "file": map[string]string{"filename": "sample.txt", "file_data": data, "file_id": id}}}}}})
	return raw
}

func TestPrepareChatAttachmentsTextAndOriginalPreservation(t *testing.T) {
	text := "FILE_TOKEN_7G2M9\n中文"
	raw := attachmentRequest("data:text/plain;base64,"+base64.StdEncoding.EncodeToString([]byte(text)), "", "user")
	original := append([]byte(nil), raw...)
	out, err := PrepareChatAttachments(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, original) {
		t.Fatal("mutated original request")
	}
	if !strings.Contains(string(out), "9007199254740993") {
		t.Fatal("unknown numeric field corrupted")
	}
	if !strings.Contains(string(out), "Attached text file: sample.txt") || !strings.Contains(string(out), "FILE_TOKEN_7G2M9") || strings.Contains(string(out), "file_data") {
		t.Fatal("text file was not inlined")
	}
	again, err := PrepareChatAttachments(out)
	if err != nil || !bytes.Equal(out, again) {
		t.Fatal("preparation must be idempotent")
	}
}

func TestPrepareChatAttachmentsInvalidDocumentsRejected(t *testing.T) {
	for _, data := range []string{"data:application/pdf;base64,JVBERi0xLjQ=", "data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,UEs="} {
		raw := attachmentRequest(data, "", "user")
		if _, err := PrepareChatAttachments(raw); err == nil {
			t.Fatal("corrupt document payload accepted")
		}
	}
	// Unknown binary parts are left untouched for the upstream to validate.
	for _, data := range []string{"data:application/octet-stream;base64,AAECAw==", "data:image/png;base64,iVBORw0KGgo="} {
		raw := attachmentRequest(data, "", "user")
		got, err := PrepareChatAttachments(raw)
		if err != nil || !bytes.Equal(raw, got) {
			t.Fatal("unknown binary payload changed")
		}
	}
	raw := []byte(`{ "messages": [{"role":"user","content":"Hello"}], "foo": 1 }`)
	got, err := PrepareChatAttachments(raw)
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("text-only body changed")
	}
}

func TestPrepareChatAttachmentsRejectUnsafeOrUnresolvable(t *testing.T) {
	for _, data := range []string{"file:///private.txt", "https://example.invalid/a.txt", "data:text/plain,raw", "data:text/plain;base64,!", "data:text/plain;base64,/w==", "data:text/plain;base64,AA==", "data:text/plain;base64," + strings.Repeat("A", base64.StdEncoding.EncodedLen(maxInlineTextBytes)+4)} {
		if _, err := PrepareChatAttachments(attachmentRequest(data, "", "user")); err == nil {
			t.Fatal("invalid text or non-inline source accepted")
		}
	}
	if _, err := PrepareChatAttachments(attachmentRequest("data:text/plain;base64,QQ==", "native-desktop-id", "user")); err == nil {
		t.Fatal("unresolved desktop ID accepted")
	}
	if _, err := PrepareChatAttachments(attachmentRequest("data:text/plain;base64,QQ==", "", "system")); err == nil {
		t.Fatal("text file promoted into system message")
	}
	if _, err := PrepareChatAttachments([]byte(`{"messages":{}}`)); err == nil {
		t.Fatal("invalid messages accepted")
	}
}
