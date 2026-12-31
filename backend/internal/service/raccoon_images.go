package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Official Raccoon desktop 1.3.9 (box-agent 1.0.10) image generation chain.
// The desktop built-in preset targets https://xiaohuanxiong.com/api/web/llm/v2/images/gen
// with {"model":"gpt-image-1","prompt":...,"size":"WxH"}; reference-image edits
// target /api/web/llm/v2/images/edits with multipart fields prompt/size and one
// repeated "image" file part (no model field). Image requests carry the
// X-RACCOON session/turn correlation headers but neither X-RACCOON-Call-Kind nor
// the box-agent X-Client-* chat identity headers.
const (
	RaccoonImagesGenerationsURL = RaccoonBaseURL + "/images/gen"
	RaccoonImagesEditsURL       = RaccoonBaseURL + "/images/edits"

	raccoonDefaultImageModel  = "gpt-image-1"
	raccoonImageMinPixels     = 1024 * 1024
	raccoonImageAlignment     = 16
	raccoonImageDefaultSize   = "1024x1024"
	raccoonImageMaxPromptSize = 32 << 10
)

var raccoonCanonicalImageRatios = [][2]int{{1, 1}, {16, 9}, {9, 16}, {4, 3}, {3, 4}, {3, 2}, {2, 3}, {21, 9}}

func raccoonImageError(status int, errType, code, message string) *OpenAIImagesUpstreamError {
	return &OpenAIImagesUpstreamError{
		StatusCode: status,
		ErrorType:  errType,
		Code:       code,
		Message:    message,
	}
}

func writeRaccoonImageClientError(c *gin.Context, err *OpenAIImagesUpstreamError) error {
	writeOpenAIImagesUpstreamErrorResponse(c, err)
	return err
}

func raccoonIntGCD(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func raccoonIntLCM(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return a / raccoonIntGCD(a, b) * b
}

func raccoonFormatImageSize(width, height int) string {
	return strconv.Itoa(width) + "x" + strconv.Itoa(height)
}

func parseRaccoonImageSize(size string) (int, int, bool) {
	value := strings.ToLower(strings.TrimSpace(size))
	if value == "" || value == "auto" {
		return 0, 0, false
	}
	parts := strings.SplitN(value, "x", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	width, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

// normalizeRaccoonHostImageSize mirrors box-agent's host-aligned size rules:
// canonical ratios scale on a 16px grid to at least 1024x1024 pixels; other
// sizes scale up to the minimum pixel budget and round each edge up to 16px.
func normalizeRaccoonHostImageSize(width, height int) (int, int) {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	for _, ratio := range raccoonCanonicalImageRatios {
		rw, rh := ratio[0], ratio[1]
		if width*rh != height*rw {
			continue
		}
		mult := raccoonIntLCM(raccoonImageAlignment/raccoonIntGCD(rw, raccoonImageAlignment), raccoonImageAlignment/raccoonIntGCD(rh, raccoonImageAlignment))
		unitW, unitH := rw*mult, rh*mult
		units := 1
		if u := (width + unitW - 1) / unitW; u > units {
			units = u
		}
		if u := (height + unitH - 1) / unitH; u > units {
			units = u
		}
		minUnits := int(math.Ceil(math.Sqrt(float64(raccoonImageMinPixels) / float64(unitW*unitH))))
		if minUnits > units {
			units = minUnits
		}
		return unitW * units, unitH * units
	}
	scale := math.Sqrt(float64(raccoonImageMinPixels) / float64(width*height))
	if scale < 1 {
		scale = 1
	}
	scaledW := int(math.Ceil(float64(width) * scale))
	scaledH := int(math.Ceil(float64(height) * scale))
	scaledW = ((scaledW + raccoonImageAlignment - 1) / raccoonImageAlignment) * raccoonImageAlignment
	scaledH = ((scaledH + raccoonImageAlignment - 1) / raccoonImageAlignment) * raccoonImageAlignment
	return scaledW, scaledH
}

// normalizeRaccoonOpenAIImageSize mirrors box-agent's explicit-size rule for
// OpenAI-compatible endpoints: keep sizes that already cover 1024x1024 pixels,
// otherwise scale each edge up proportionally.
func normalizeRaccoonOpenAIImageSize(width, height int) (int, int) {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	if width*height >= raccoonImageMinPixels {
		return width, height
	}
	scale := math.Sqrt(float64(raccoonImageMinPixels) / float64(width*height))
	return int(math.Ceil(float64(width) * scale)), int(math.Ceil(float64(height) * scale))
}

func raccoonImageRequestIsEdits(parsed *OpenAIImagesRequest) bool {
	if parsed == nil {
		return false
	}
	return parsed.IsEdits() || len(parsed.Uploads) > 0 || len(parsed.InputImageURLs) > 0 || parsed.MaskUpload != nil || parsed.MaskImageURL != ""
}

func resolveRaccoonImageSize(parsed *OpenAIImagesRequest, edits bool) (string, *OpenAIImagesUpstreamError) {
	size := strings.TrimSpace(parsed.Size)
	if size == "" || strings.EqualFold(size, "auto") {
		return raccoonImageDefaultSize, nil
	}
	width, height, ok := parseRaccoonImageSize(size)
	if !ok {
		return "", raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_size", "Invalid image size format. Use WIDTHxHEIGHT, e.g. 2048x2048")
	}
	if edits {
		width, height = normalizeRaccoonOpenAIImageSize(width, height)
	} else {
		width, height = normalizeRaccoonHostImageSize(width, height)
	}
	return raccoonFormatImageSize(width, height), nil
}

func raccoonImageSniffType(filename, declared string, data []byte) string {
	declared = strings.TrimSpace(declared)
	if strings.HasPrefix(strings.ToLower(declared), "image/") {
		return declared
	}
	if detected := strings.TrimSpace(http.DetectContentType(data)); strings.HasPrefix(strings.ToLower(detected), "image/") {
		return detected
	}
	if ext := strings.ToLower(strings.TrimPrefix(filepathExt(filename), ".")); ext != "" {
		if guessed := mime.TypeByExtension("." + ext); strings.HasPrefix(strings.ToLower(guessed), "image/") {
			return guessed
		}
	}
	return declared
}

func filepathExt(name string) string {
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		return name[dot:]
	}
	return ""
}

func raccoonImageExtensionForMime(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/tiff":
		return ".tiff"
	case "image/bmp":
		return ".bmp"
	default:
		return ".png"
	}
}

func decodeRaccoonImageDataURL(raw string) (string, []byte, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return "", nil, false, nil
	}
	comma := strings.Index(trimmed, ",")
	if comma < 0 {
		return "", nil, true, errors.New("invalid image data URL")
	}
	meta := trimmed[len("data:"):comma]
	payload := trimmed[comma+1:]
	if !strings.Contains(strings.ToLower(meta), ";base64") {
		return "", nil, true, errors.New("image data URL must be base64 encoded")
	}
	mimeType := strings.TrimSpace(strings.Split(meta, ";")[0])
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
	if err != nil {
		return "", nil, true, errors.New("invalid base64 image data URL")
	}
	return mimeType, decoded, true, nil
}

type raccoonImagePart struct {
	FieldName   string
	FileName    string
	ContentType string
	Data        []byte
}

func raccoonImagePartsFromRequest(parsed *OpenAIImagesRequest) ([]raccoonImagePart, *OpenAIImagesUpstreamError) {
	parts := make([]raccoonImagePart, 0, len(parsed.Uploads)+len(parsed.InputImageURLs)+1)
	for _, upload := range parsed.Uploads {
		contentType := raccoonImageSniffType(upload.FileName, upload.ContentType, upload.Data)
		if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
			return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", "Unsupported reference image type: "+upload.FileName)
		}
		name := strings.TrimSpace(upload.FileName)
		if name == "" {
			name = "image" + raccoonImageExtensionForMime(contentType)
		}
		parts = append(parts, raccoonImagePart{FieldName: "image", FileName: name, ContentType: contentType, Data: upload.Data})
	}
	if len(parts) == 0 {
		for _, rawURL := range parsed.InputImageURLs {
			mimeType, data, isDataURL, err := decodeRaccoonImageDataURL(rawURL)
			if err != nil {
				return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", err.Error())
			}
			if !isDataURL {
				return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_image_url", "Raccoon image edits require multipart image files or base64 data URLs")
			}
			if !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
				return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", "Unsupported reference image type: "+mimeType)
			}
			parts = append(parts, raccoonImagePart{FieldName: "image", FileName: "image" + raccoonImageExtensionForMime(mimeType), ContentType: mimeType, Data: data})
		}
	}
	if parsed.MaskUpload != nil {
		contentType := raccoonImageSniffType(parsed.MaskUpload.FileName, parsed.MaskUpload.ContentType, parsed.MaskUpload.Data)
		if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
			return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", "Unsupported mask image type: "+parsed.MaskUpload.FileName)
		}
		name := strings.TrimSpace(parsed.MaskUpload.FileName)
		if name == "" {
			name = "mask" + raccoonImageExtensionForMime(contentType)
		}
		parts = append(parts, raccoonImagePart{FieldName: "mask", FileName: name, ContentType: contentType, Data: parsed.MaskUpload.Data})
	} else if parsed.MaskImageURL != "" {
		mimeType, data, isDataURL, err := decodeRaccoonImageDataURL(parsed.MaskImageURL)
		if err != nil {
			return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", err.Error())
		}
		if !isDataURL {
			return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_image_url", "Raccoon image edits require multipart image files or base64 data URLs")
		}
		if !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
			return nil, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "invalid_image", "Unsupported mask image type: "+mimeType)
		}
		parts = append(parts, raccoonImagePart{FieldName: "mask", FileName: "mask" + raccoonImageExtensionForMime(mimeType), ContentType: mimeType, Data: data})
	}
	return parts, nil
}

func raccoonImageOptionalFields(parsed *OpenAIImagesRequest) map[string]string {
	fields := map[string]string{}
	for key, value := range map[string]string{
		"quality":        strings.TrimSpace(parsed.Quality),
		"background":     strings.TrimSpace(parsed.Background),
		"output_format":  strings.TrimSpace(parsed.OutputFormat),
		"moderation":     strings.TrimSpace(parsed.Moderation),
		"input_fidelity": strings.TrimSpace(parsed.InputFidelity),
		"style":          strings.TrimSpace(parsed.Style),
	} {
		if value != "" && value != "auto" {
			fields[key] = value
		}
	}
	if parsed.OutputCompression != nil {
		fields["output_compression"] = strconv.Itoa(*parsed.OutputCompression)
	}
	return fields
}

func writeRaccoonImageMultipartField(writer *multipart.Writer, name, value string) error {
	header := make(textproto.MIMEHeader)
	disposition := mime.FormatMediaType("form-data", map[string]string{"name": name})
	if disposition == "" {
		return fmt.Errorf("invalid multipart field name %q", name)
	}
	header.Set("Content-Disposition", disposition)
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	_, err = part.Write([]byte(value))
	return err
}

func writeRaccoonImageMultipartFile(writer *multipart.Writer, part raccoonImagePart) error {
	header := make(textproto.MIMEHeader)
	disposition := mime.FormatMediaType("form-data", map[string]string{"name": part.FieldName, "filename": part.FileName})
	if disposition == "" {
		return fmt.Errorf("invalid multipart file name %q", part.FileName)
	}
	header.Set("Content-Disposition", disposition)
	header.Set("Content-Type", part.ContentType)
	filePart, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	_, err = filePart.Write(part.Data)
	return err
}

func buildRaccoonImageRequestBody(parsed *OpenAIImagesRequest, model, size string) ([]byte, string, *OpenAIImagesUpstreamError) {
	if raccoonImageRequestIsEdits(parsed) {
		parts, partErr := raccoonImagePartsFromRequest(parsed)
		if partErr != nil {
			return nil, "", partErr
		}
		imageParts := 0
		for _, part := range parts {
			if part.FieldName == "image" {
				imageParts++
			}
		}
		if imageParts == 0 {
			return nil, "", raccoonImageError(http.StatusBadRequest, "invalid_request_error", "image_required", "Image-to-image editing requires at least one reference image")
		}
		var buffer bytes.Buffer
		writer := multipart.NewWriter(&buffer)
		if err := writeRaccoonImageMultipartField(writer, "prompt", parsed.Prompt); err != nil {
			return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image edit request")
		}
		if size != "" {
			if err := writeRaccoonImageMultipartField(writer, "size", size); err != nil {
				return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image edit request")
			}
		}
		for key, value := range raccoonImageOptionalFields(parsed) {
			if err := writeRaccoonImageMultipartField(writer, key, value); err != nil {
				return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image edit request")
			}
		}
		for _, part := range parts {
			if err := writeRaccoonImageMultipartFile(writer, part); err != nil {
				return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image edit request")
			}
		}
		if err := writer.Close(); err != nil {
			return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image edit request")
		}
		return buffer.Bytes(), writer.FormDataContentType(), nil
	}
	payload := map[string]any{
		"model":  model,
		"prompt": parsed.Prompt,
		"size":   size,
	}
	for key, value := range raccoonImageOptionalFields(parsed) {
		if key == "output_compression" {
			if n, err := strconv.Atoi(value); err == nil {
				payload[key] = n
			}
			continue
		}
		payload[key] = value
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", raccoonImageError(http.StatusInternalServerError, "api_error", "", "failed to build image request")
	}
	return body, "application/json", nil
}

func raccoonImageAuthRejected(status int, body []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	code := gjson.GetBytes(body, "code")
	if !code.Exists() {
		return false
	}
	raw := strings.TrimSpace(code.Raw)
	return raw == "200003" || raw == `"200003"`
}

func raccoonImageBusinessError(status int, body []byte) (code string, message string, ok bool) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return "", "", false
	}
	root := gjson.ParseBytes(body)
	if errValue := root.Get("error"); errValue.Exists() && errValue.IsObject() {
		code = strings.Trim(strings.TrimSpace(errValue.Get("code").Raw), `"`)
		if code == "" {
			code = strings.TrimSpace(errValue.Get("code").String())
		}
		message = strings.TrimSpace(errValue.Get("message").String())
		return code, message, true
	}
	codeValue := root.Get("code")
	if codeValue.Exists() && codeValue.Type != gjson.Null {
		raw := strings.Trim(strings.TrimSpace(codeValue.Raw), `"`)
		if raw != "" && raw != "0" && raw != "OK" && raw != "success" {
			message = strings.TrimSpace(root.Get("message").String())
			if message == "" {
				message = strings.TrimSpace(root.Get("msg").String())
			}
			return raw, message, true
		}
	}
	_ = status
	return "", "", false
}

func raccoonImageSyntheticErrorBody(code, message string) []byte {
	payload := map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"type":    "invalid_request_error",
		},
	}
	body, _ := json.Marshal(payload)
	return body
}

func normalizeRaccoonImageResponseBody(resp *http.Response, body []byte) ([]byte, error) {
	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "image/") {
		encoded := base64.StdEncoding.EncodeToString(body)
		out, err := json.Marshal(map[string]any{
			"created": time.Now().Unix(),
			"data":    []map[string]string{{"b64_json": encoded}},
		})
		return out, err
	}
	if len(body) == 0 {
		return nil, errors.New("raccoon image response is empty")
	}
	if !gjson.ValidBytes(body) {
		return nil, errors.New("raccoon image response is not valid JSON")
	}
	root := gjson.ParseBytes(body)
	if data := root.Get("data"); data.Exists() && data.IsArray() && len(data.Array()) > 0 {
		return body, nil
	}
	if root.Get("code").Exists() && strings.Trim(strings.TrimSpace(root.Get("code").Raw), `"`) == "0" {
		if data := root.Get("data"); data.Exists() {
			if data.IsArray() && len(data.Array()) > 0 {
				out, err := json.Marshal(map[string]any{"created": time.Now().Unix(), "data": json.RawMessage(data.Raw)})
				return out, err
			}
			if data.IsObject() && data.Get("data").IsArray() {
				out, err := json.Marshal(map[string]any{"created": time.Now().Unix(), "data": json.RawMessage(data.Get("data").Raw)})
				return out, err
			}
			for _, key := range []string{"b64_json", "base64", "image_base64", "image", "image_data"} {
				if value := strings.TrimSpace(data.Get(key).String()); value != "" {
					out, err := json.Marshal(map[string]any{
						"created": time.Now().Unix(),
						"data":    []map[string]string{{"b64_json": value}},
					})
					return out, err
				}
			}
			for _, key := range []string{"url", "image_url", "imageUrl", "output_url", "signed_url"} {
				if value := strings.TrimSpace(data.Get(key).String()); value != "" {
					out, err := json.Marshal(map[string]any{
						"created": time.Now().Unix(),
						"data":    []map[string]string{{"url": value}},
					})
					return out, err
				}
			}
		}
	}
	for _, key := range []string{"b64_json", "base64", "image_base64", "image", "image_data"} {
		if value := strings.TrimSpace(root.Get(key).String()); value != "" {
			out, err := json.Marshal(map[string]any{
				"created": time.Now().Unix(),
				"data":    []map[string]string{{"b64_json": value}},
			})
			return out, err
		}
	}
	for _, key := range []string{"url", "image_url", "imageUrl", "output_url", "signed_url"} {
		if value := strings.TrimSpace(root.Get(key).String()); value != "" {
			out, err := json.Marshal(map[string]any{
				"created": time.Now().Unix(),
				"data":    []map[string]string{{"url": value}},
			})
			return out, err
		}
	}
	return nil, errors.New("raccoon image response did not contain image data")
}

func applyRaccoonImageHeaders(req *http.Request, account *Account, token string, inbound http.Header, body []byte) error {
	req.Header.Set("Accept", "application/json, image/*")
	req.Header.Set("Authorization", "Bearer "+token)
	if err := applyRaccoonIdentity(req, account); err != nil {
		return err
	}
	applyRaccoonCorrelationHeaders(req, account, inbound, body, false)
	return nil
}

func (s *OpenAIGatewayService) forwardOpenAIImagesRaccoon(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	parsed *OpenAIImagesRequest,
	channelMappedModel string,
) (*OpenAIForwardResult, error) {
	if parsed == nil {
		return nil, fmt.Errorf("parsed images request is required")
	}
	if account == nil || !account.IsRaccoon() || account.Type != AccountTypeOAuth {
		return nil, errors.New("raccoon image forwarding requires a Raccoon OAuth account")
	}
	startTime := time.Now()
	if parsed.N > 1 {
		return nil, writeRaccoonImageClientError(c, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_n", "n must be 1 for Raccoon image requests"))
	}
	if parsed.Stream {
		return nil, writeRaccoonImageClientError(c, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_stream", "streaming image responses are not supported for Raccoon image requests"))
	}
	if parsed.ResponseFormat != "" && parsed.ResponseFormat != "b64_json" {
		return nil, writeRaccoonImageClientError(c, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_response_format", "Raccoon image requests support response_format=b64_json only"))
	}
	if parsed.SVG != nil || parsed.PartialImages != nil || parsed.FrameCount != nil || parsed.FrameDurationMS != nil || parsed.MarkupUpload != nil || parsed.MarkupImageURL != "" {
		return nil, writeRaccoonImageClientError(c, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "unsupported_option", "This OpenAI image option is not supported for Raccoon image requests"))
	}
	if len(parsed.Prompt) > raccoonImageMaxPromptSize {
		return nil, writeRaccoonImageClientError(c, raccoonImageError(http.StatusBadRequest, "invalid_request_error", "prompt_too_long", "Image prompt is too long"))
	}

	edits := raccoonImageRequestIsEdits(parsed)
	requestModel := strings.TrimSpace(parsed.Model)
	if !parsed.ExplicitModel || requestModel == "" {
		requestModel = raccoonDefaultImageModel
	} else if mapped := strings.TrimSpace(channelMappedModel); mapped != "" {
		requestModel = mapped
	}
	upstreamModel := requestModel
	if mapped := strings.TrimSpace(account.GetMappedModel(requestModel)); mapped != "" {
		upstreamModel = mapped
	}
	size, sizeErr := resolveRaccoonImageSize(parsed, edits)
	if sizeErr != nil {
		return nil, writeRaccoonImageClientError(c, sizeErr)
	}
	body, contentType, bodyErr := buildRaccoonImageRequestBody(parsed, upstreamModel, size)
	if bodyErr != nil {
		return nil, writeRaccoonImageClientError(c, bodyErr)
	}

	targetURL := RaccoonImagesGenerationsURL
	if edits {
		targetURL = RaccoonImagesEditsURL
	}
	SetOpsUpstreamModel(c, upstreamModel)

	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx, s.openAIImageDrainTimeout())
	defer releaseUpstreamCtx()

	attempt, token, err := s.raccoonDispatchCredential(upstreamCtx, account, "")
	if err != nil {
		if errors.Is(err, raccoonoauth.ErrAccountRestricted) {
			failure := s.newOpenAIAccountFailoverError(account, http.StatusTooManyRequests, nil, nil, RaccoonRestrictionMessage, true, false)
			failure.NextAccountAction = NextAccountStop
			return nil, failure
		}
		return nil, err
	}
	if raccoonPointsPaused(attempt) {
		return nil, raccoonPointsFailover(c)
	}

	var inbound http.Header
	if c != nil && c.Request != nil {
		inbound = c.Request.Header
	}
	doSend := func(attemptAccount *Account, bearer string) (*http.Response, error) {
		req, reqErr := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
		if reqErr != nil {
			return nil, fmt.Errorf("build upstream request: %w", reqErr)
		}
		req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Header.Set("Content-Type", contentType)
		if headerErr := applyRaccoonImageHeaders(req, attemptAccount, bearer, inbound, body); headerErr != nil {
			return nil, headerErr
		}
		proxyURL := ""
		if attemptAccount.ProxyID != nil {
			if attemptAccount.Proxy == nil {
				return nil, errors.New("configured Raccoon proxy is unavailable")
			}
			proxyURL = attemptAccount.Proxy.URL()
		}
		upstreamStart := time.Now()
		resp, sendErr := s.doOpenAIUpstream(req, proxyURL, attemptAccount)
		SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
		if sendErr != nil {
			safeErr := sanitizeUpstreamErrorMessage(sendErr.Error())
			setOpsUpstreamError(c, 0, safeErr, "")
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(attemptAccount),
				ProxyName:          opsUpstreamProxyName(attemptAccount),
				Platform:           attemptAccount.Platform,
				AccountID:          attemptAccount.ID,
				AccountName:        attemptAccount.Name,
				UpstreamStatusCode: 0,
				UpstreamURL:        safeUpstreamURL(targetURL),
				Kind:               "request_error",
				Message:            safeErr,
			})
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, attemptAccount, sendErr, false)
		}
		return resp, nil
	}

	resp, err := doSend(attempt, token)
	if err != nil {
		return nil, err
	}
	var respBody []byte
	retriedAuth := false
	for {
		respBody, err = ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if raccoonImageAuthRejected(resp.StatusCode, respBody) && !retriedAuth {
			retriedAuth = true
			next, nextToken, refreshErr := s.raccoonDispatchCredential(upstreamCtx, attempt, token)
			if refreshErr == nil && nextToken != token {
				attempt, token = next, nextToken
				if raccoonPointsPaused(attempt) {
					return nil, raccoonPointsFailover(c)
				}
				resp, err = doSend(attempt, token)
				if err != nil {
					return nil, err
				}
				continue
			}
			if errors.Is(refreshErr, raccoonoauth.ErrAccountRestricted) {
				failure := s.newOpenAIAccountFailoverError(attempt, http.StatusTooManyRequests, nil, nil, RaccoonRestrictionMessage, true, false)
				failure.NextAccountAction = NextAccountStop
				return nil, failure
			}
		}
		break
	}

	if raccoonForbiddenResponse(resp.StatusCode, respBody) {
		if resp.Header == nil {
			resp.Header = make(http.Header)
		}
		if failoverErr := s.failoverOpenAIUpstreamHTTPError(upstreamCtx, c, attempt, resp, respBody, RaccoonForbiddenMessage, upstreamModel); failoverErr != nil {
			return nil, failoverErr
		}
		upErr := &OpenAIImagesUpstreamError{
			StatusCode:        http.StatusForbidden,
			ErrorType:         "upstream_error",
			Code:              "forbidden",
			Message:           RaccoonForbiddenMessage,
			UpstreamRequestID: strings.TrimSpace(resp.Header.Get("x-request-id")),
		}
		writeOpenAIImagesUpstreamErrorResponse(c, upErr)
		return nil, upErr
	}
	if code, message, businessErr := raccoonImageBusinessError(resp.StatusCode, respBody); businessErr {
		switch code {
		case "200003":
			if retriedAuth {
				authErr := raccoonImageError(http.StatusUnauthorized, "authentication_error", "token_expired", "Raccoon login has expired; refresh the account credentials")
				writeOpenAIImagesUpstreamErrorResponse(c, authErr)
				return nil, authErr
			}
			// Should already be handled above; treat as terminal auth error.
			authErr := raccoonImageError(http.StatusUnauthorized, "authentication_error", "token_expired", "Raccoon login has expired; refresh the account credentials")
			writeOpenAIImagesUpstreamErrorResponse(c, authErr)
			return nil, authErr
		case "200109":
			synthetic := raccoonImageSyntheticErrorBody(code, message)
			syntheticResp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: resp.Header.Clone()}
			if failoverErr := s.failoverOpenAIUpstreamHTTPError(upstreamCtx, c, attempt, syntheticResp, synthetic, message, upstreamModel); failoverErr != nil {
				return nil, failoverErr
			}
			upErr := openAIImagesUpstreamErrorFromHTTP(http.StatusTooManyRequests, resp.Header, synthetic)
			writeOpenAIImagesUpstreamErrorResponse(c, upErr)
			return nil, upErr
		case "1000007":
			synthetic := raccoonImageSyntheticErrorBody(code, message)
			syntheticResp := &http.Response{StatusCode: http.StatusBadRequest, Header: resp.Header.Clone()}
			if failoverErr := s.failoverOpenAIUpstreamHTTPError(upstreamCtx, c, attempt, syntheticResp, synthetic, message, upstreamModel); failoverErr != nil {
				return nil, failoverErr
			}
			upErr := openAIImagesUpstreamErrorFromHTTP(http.StatusBadRequest, resp.Header, synthetic)
			writeOpenAIImagesUpstreamErrorResponse(c, upErr)
			return nil, upErr
		default:
			if message == "" {
				message = "Raccoon image service returned an error"
			}
			upErr := &OpenAIImagesUpstreamError{
				StatusCode:        http.StatusBadGateway,
				ErrorType:         "upstream_error",
				Code:              code,
				Message:           sanitizeUpstreamErrorMessage(message),
				UpstreamRequestID: strings.TrimSpace(resp.Header.Get("x-request-id")),
			}
			writeOpenAIImagesUpstreamErrorResponse(c, upErr)
			return nil, upErr
		}
	}
	if resp.StatusCode >= 400 {
		resp.Body = io.NopCloser(bytes.NewReader(respBody))
		upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		if failoverErr := s.failoverOpenAIUpstreamHTTPError(upstreamCtx, c, attempt, resp, respBody, upstreamMsg, upstreamModel); failoverErr != nil {
			return nil, failoverErr
		}
		resp.Body = io.NopCloser(bytes.NewReader(respBody))
		result, upErr := s.handleOpenAIImagesErrorResponse(upstreamCtx, resp, c, attempt, upstreamModel)
		if upErr != nil {
			return result, upErr
		}
		return nil, fmt.Errorf("raccoon images upstream error")
	}

	outBody, normalizeErr := normalizeRaccoonImageResponseBody(resp, respBody)
	if normalizeErr != nil {
		upErr := &OpenAIImagesUpstreamError{
			StatusCode:        http.StatusBadGateway,
			ErrorType:         "upstream_error",
			Message:           normalizeErr.Error(),
			UpstreamRequestID: strings.TrimSpace(resp.Header.Get("x-request-id")),
		}
		writeOpenAIImagesUpstreamErrorResponse(c, upErr)
		return nil, upErr
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Data(resp.StatusCode, "application/json; charset=utf-8", outBody)

	usage, _ := extractOpenAIUsageFromJSONBytes(outBody)
	imageCount := extractOpenAIImageCountFromJSONBytes(outBody)
	if imageCount <= 0 {
		imageCount = parsed.N
	}
	if imageCount <= 0 {
		imageCount = 1
	}
	outputSizes := collectOpenAIResponseImageOutputSizesFromJSONBytes(outBody)
	return &OpenAIForwardResult{
		RequestID:        resp.Header.Get("x-request-id"),
		UpstreamHeaders:  resp.Header,
		Usage:            usage,
		Model:            requestModel,
		UpstreamModel:    upstreamModel,
		Stream:           false,
		ResponseHeaders:  resp.Header.Clone(),
		Duration:         time.Since(startTime),
		ImageEndpoint:    true,
		ImageCount:       imageCount,
		ImageSize:        parsed.SizeTier,
		ImageInputSize:   parsed.Size,
		ImageOutputSizes: outputSizes,
	}, nil
}
