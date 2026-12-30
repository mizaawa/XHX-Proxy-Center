package raccoonoauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const maxInlineTextBytes = 1024 * 1024

var ErrAttachment = errors.New("unsupported or invalid Raccoon attachment")

// PrepareChatAttachments converts inline user file parts to text before the
// native Chat endpoint is called: UTF-8 text files are inlined directly, and
// PDF/DOCX/XLSX/PPTX documents are reduced to their extracted text because the
// upstream model does not accept binary document blocks. This function does not
// fetch URLs, open paths, or resolve file IDs; unresolved IDs and unsupported
// binary formats fail with ErrAttachment. Unknown non-document parts remain
// untouched for the upstream to validate. A nil change returns the original
// wire bytes so unknown fields and numbers remain intact.
func PrepareChatAttachments(raw []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return nil, ErrAttachment
	}
	messagesRaw, ok := root["messages"]
	if !ok {
		return raw, nil
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(messagesRaw, &messages) != nil {
		return nil, ErrAttachment
	}
	changed := false
	totalText := 0
	for _, message := range messages {
		var parts []json.RawMessage
		if json.Unmarshal(message["content"], &parts) != nil {
			continue
		}
		var role string
		_ = json.Unmarshal(message["role"], &role)
		messageChanged := false
		for i, partRaw := range parts {
			var part struct {
				Type string `json:"type"`
				File struct {
					Filename string `json:"filename"`
					FileData string `json:"file_data"`
					FileID   string `json:"file_id"`
				} `json:"file"`
			}
			if json.Unmarshal(partRaw, &part) != nil || part.Type != "file" {
				continue
			}
			if part.File.FileID != "" {
				return nil, fmt.Errorf("%w: desktop or third-party file IDs cannot be resolved; supply inline file_data", ErrAttachment)
			}
			if !strings.HasPrefix(part.File.FileData, "data:") {
				return nil, fmt.Errorf("%w: file_data must be an inline data URI", ErrAttachment)
			}
			header, data, ok := strings.Cut(part.File.FileData[5:], ",")
			if !ok {
				return nil, ErrAttachment
			}
			mediaType, parameters, _ := strings.Cut(header, ";")
			mediaType = strings.ToLower(strings.TrimSpace(mediaType))
			if parameters != "base64" {
				if isInlineTextMIME(mediaType) || isExtractableDocumentMIME(mediaType) {
					return nil, ErrAttachment
				}
				continue
			}
			if isInlineTextMIME(mediaType) {
				if role != "user" || len(data) > base64.StdEncoding.EncodedLen(maxInlineTextBytes) {
					return nil, ErrAttachment
				}
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil || !utf8.Valid(decoded) || bytes.IndexByte(decoded, 0) >= 0 {
					return nil, ErrAttachment
				}
				totalText += len(decoded)
				if totalText > maxInlineTextBytes {
					return nil, ErrAttachment
				}
				name := validationAttachmentName(part.File.Filename)
				if name == "" {
					return nil, ErrAttachment
				}
				text := "[Attached text file: " + name + "]\n" + string(decoded) + "\n[End attached text file]"
				replacement, err := json.Marshal(map[string]string{"type": "text", "text": text})
				if err != nil {
					return nil, ErrAttachment
				}
				parts[i] = replacement
				messageChanged = true
				continue
			}
			if isExtractableDocumentMIME(mediaType) || documentNameOrMagicCandidate(mediaType, part.File.Filename, data) {
				if role != "user" || len(data) > base64.StdEncoding.EncodedLen(maxInlineDocumentBytes) {
					return nil, ErrAttachment
				}
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil || len(decoded) == 0 {
					return nil, ErrAttachment
				}
				name := validationAttachmentName(part.File.Filename)
				if name == "" {
					return nil, ErrAttachment
				}
				text, extractErr := extractDocumentText(mediaType, part.File.Filename, decoded)
				if extractErr != nil {
					return nil, fmt.Errorf("%w: %s", ErrAttachment, extractErr.Error())
				}
				totalText += len(text)
				if totalText > maxExtractedTextBytes {
					return nil, fmt.Errorf("%w: extracted attachment text exceeds the size limit", ErrAttachment)
				}
				wrapped := "[Attached document: " + name + "]\n" + text + "\n[End attached document]"
				replacement, err := json.Marshal(map[string]string{"type": "text", "text": wrapped})
				if err != nil {
					return nil, ErrAttachment
				}
				parts[i] = replacement
				messageChanged = true
			}
		}
		if messageChanged {
			var err error
			message["content"], err = json.Marshal(parts)
			if err != nil {
				return nil, ErrAttachment
			}
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	var err error
	root["messages"], err = json.Marshal(messages)
	if err != nil {
		return nil, ErrAttachment
	}
	return json.Marshal(root)
}

func validationAttachmentName(filename string) string {
	name := filename
	if name == "" {
		name = "attachment"
	}
	if len(name) > 256 || strings.ContainsAny(name, "\r\n\x00") {
		return ""
	}
	return name
}

func documentNameOrMagicCandidate(mimeType, filename, base64Payload string) bool {
	ext := documentExtension(filename)
	if ext == "pdf" || ext == "docx" || ext == "xlsx" || ext == "pptx" {
		return true
	}
	if strings.HasPrefix(base64Payload, "JVBERi0") || strings.HasPrefix(base64Payload, "UEsDB") {
		return true
	}
	_ = mimeType
	return false
}

func isInlineTextMIME(mime string) bool {
	switch mime {
	case "text/plain", "text/markdown", "text/csv", "text/tab-separated-values", "text/html", "text/xml", "text/yaml", "application/json", "application/xml", "application/yaml", "application/x-yaml":
		return true
	}
	return false
}
