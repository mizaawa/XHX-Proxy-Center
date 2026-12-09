package apicompat

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// responsesFileToChatPart preserves inline document bytes or an upstream-owned
// file ID. It never dereferences a URL, reads a local path, or uploads a file.
// A file ID still needs to belong to the target upstream; translation cannot
// turn a desktop attachment ID into a cloud file ID.
func responsesFileToChatPart(part map[string]json.RawMessage) (ChatContentPart, error) {
	file := &ChatFile{
		Filename: rawString(part["filename"]),
		FileData: rawString(part["file_data"]),
		FileID:   rawString(part["file_id"]),
	}
	if rawString(part["file_url"]) != "" {
		return ChatContentPart{}, fmt.Errorf("input_file file_url is not supported by the Chat bridge; provide inline file_data")
	}
	if strings.TrimSpace(file.FileData) == "" && strings.TrimSpace(file.FileID) == "" {
		return ChatContentPart{}, fmt.Errorf("input_file requires file_data or an upstream file_id")
	}
	return ChatContentPart{Type: "file", File: file}, nil
}

// anthropicDocumentToChatPart forwards the provider's native inline document
// representation. Unsupported source kinds fail explicitly rather than making
// the model answer a request with its attachment silently removed.
func anthropicDocumentToChatPart(source *AnthropicImageSource) (ChatContentPart, error) {
	if source == nil || source.Data == "" {
		return ChatContentPart{}, fmt.Errorf("document requires an inline base64 or text source")
	}
	mediaType := source.MediaType
	data := source.Data
	switch source.Type {
	case "base64":
		if mediaType == "" || strings.ContainsAny(mediaType, ";,\r\n \t") {
			return ChatContentPart{}, fmt.Errorf("document base64 source requires a valid media_type")
		}
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return ChatContentPart{}, fmt.Errorf("document source is not valid base64")
		}
	case "text":
		if mediaType != "" && mediaType != "text/plain" {
			return ChatContentPart{}, fmt.Errorf("text document requires media_type text/plain")
		}
		mediaType = "text/plain"
		data = base64.StdEncoding.EncodeToString([]byte(data))
	default:
		return ChatContentPart{}, fmt.Errorf("unsupported document source type; provide inline base64 or text")
	}
	return ChatContentPart{Type: "file", File: &ChatFile{FileData: "data:" + mediaType + ";base64," + data}}, nil
}
