//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

func raccoonImagesTestContext(t *testing.T, path, contentType string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	return c, rec
}

func newRaccoonImagesTestService(upstream HTTPUpstream) *OpenAIGatewayService {
	return &OpenAIGatewayService{
		httpUpstream: upstream,
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{Enabled: false},
			},
		},
	}
}

func raccoonImagesJSONResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{"req_raccoon_img"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestNormalizeRaccoonImageSizes(t *testing.T) {
	hostVectors := []struct {
		name          string
		width, height int
		wantW, wantH  int
	}{
		{"square_1024", 1024, 1024, 1024, 1024},
		{"square_512_upscaled", 512, 512, 1024, 1024},
		{"canonical_4_3_grid", 1200, 900, 1216, 912},
		{"canonical_16_9_grid", 640, 360, 1536, 864},
		{"landscape_1792", 1792, 1024, 1792, 1024},
		{"noncanonical_zero", 0, 0, 1024, 1024},
		{"noncanonical_wide", 3000, 1000, 3008, 1008},
		{"odd_ratio", 1000, 333, 1776, 592},
	}
	for _, tc := range hostVectors {
		t.Run(tc.name, func(t *testing.T) {
			w, h := normalizeRaccoonHostImageSize(tc.width, tc.height)
			require.Equal(t, tc.wantW, w)
			require.Equal(t, tc.wantH, h)
			if tc.width > 0 && tc.height > 0 {
				require.GreaterOrEqual(t, w*h, raccoonImageMinPixels)
				require.Zero(t, w%raccoonImageAlignment)
				require.Zero(t, h%raccoonImageAlignment)
			}
		})
	}

	openAIVectors := []struct {
		name          string
		width, height int
		wantW, wantH  int
	}{
		{"keep_large", 1536, 1024, 1536, 1024},
		{"keep_exact", 1024, 1024, 1024, 1024},
		{"upscale_small", 512, 512, 1024, 1024},
		{"upscale_wide", 512, 256, 1449, 725},
	}
	for _, tc := range openAIVectors {
		t.Run("openai_"+tc.name, func(t *testing.T) {
			w, h := normalizeRaccoonOpenAIImageSize(tc.width, tc.height)
			require.Equal(t, tc.wantW, w)
			require.Equal(t, tc.wantH, h)
		})
	}
}

func TestResolveRaccoonImageSize(t *testing.T) {
	cases := []struct {
		name    string
		size    string
		edits   bool
		want    string
		wantErr bool
	}{
		{"default_empty", "", false, "1024x1024", false},
		{"default_auto", "auto", false, "1024x1024", false},
		{"gen_aligned", "1200x900", false, "1216x912", false},
		{"gen_canonical", "512x512", false, "1024x1024", false},
		{"edits_openscale", "512x512", true, "1024x1024", false},
		{"edits_keep", "1536x1024", true, "1536x1024", false},
		{"invalid", "big", false, "", true},
		{"invalid_dimension", "0x1024", false, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveRaccoonImageSize(&OpenAIImagesRequest{Size: tc.size}, tc.edits)
			if tc.wantErr {
				require.NotNil(t, err)
				require.Equal(t, http.StatusBadRequest, err.StatusCode)
				return
			}
			require.Nil(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestBuildRaccoonImageRequestBodyGenerations(t *testing.T) {
	compression := 80
	parsed := &OpenAIImagesRequest{
		Endpoint:          openAIImagesGenerationsEndpoint,
		Prompt:            "draw a circle",
		Quality:           "high",
		Background:        "auto",
		OutputFormat:      "png",
		OutputCompression: &compression,
	}
	body, contentType, err := buildRaccoonImageRequestBody(parsed, raccoonDefaultImageModel, "1024x1024")
	require.Nil(t, err)
	require.Equal(t, "application/json", contentType)
	require.True(t, gjson.ValidBytes(body))
	require.Equal(t, "gpt-image-1", gjson.GetBytes(body, "model").String())
	require.Equal(t, "draw a circle", gjson.GetBytes(body, "prompt").String())
	require.Equal(t, "1024x1024", gjson.GetBytes(body, "size").String())
	require.Equal(t, "high", gjson.GetBytes(body, "quality").String())
	require.Equal(t, "png", gjson.GetBytes(body, "output_format").String())
	require.Equal(t, int64(80), gjson.GetBytes(body, "output_compression").Int())
	require.False(t, gjson.GetBytes(body, "background").Exists())
}

func TestBuildRaccoonImageRequestBodyEdits(t *testing.T) {
	pngData := []byte("\x89PNG\r\n\x1a\nfixture-png-bytes")
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData)
	parsed := &OpenAIImagesRequest{
		Endpoint:       openAIImagesEditsEndpoint,
		Prompt:         "add a hat",
		InputImageURLs: []string{dataURL},
	}
	body, contentType, err := buildRaccoonImageRequestBody(parsed, raccoonDefaultImageModel, "1024x1024")
	require.Nil(t, err)
	mediaType, params, parseErr := mime.ParseMediaType(contentType)
	require.NoError(t, parseErr)
	require.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	fields := map[string]string{}
	var imageParts int
	var imageName, imageContentType string
	var imageData []byte
	for {
		part, partErr := reader.NextPart()
		if partErr == io.EOF {
			break
		}
		require.NoError(t, partErr)
		data, readErr := io.ReadAll(part)
		require.NoError(t, readErr)
		if part.FileName() != "" {
			if part.FormName() == "image" {
				imageParts++
				imageName = part.FileName()
				imageContentType = part.Header.Get("Content-Type")
				imageData = data
			}
			continue
		}
		fields[part.FormName()] = string(data)
	}
	require.Equal(t, 1, imageParts)
	require.Equal(t, "add a hat", fields["prompt"])
	require.Equal(t, "1024x1024", fields["size"])
	require.NotContains(t, fields, "model")
	require.Equal(t, "image.png", imageName)
	require.Equal(t, "image/png", imageContentType)
	require.Equal(t, pngData, imageData)
}

func TestForwardOpenAIImagesRaccoonGenerations(t *testing.T) {
	body := []byte(`{"prompt":"draw a circle","size":"1200x900"}`)
	c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
	c.Request.Header.Set("X-RACCOON-Session-ID", "11111111-1111-4111-8111-111111111111")
	c.Request.Header.Set("X-RACCOON-Turn-ID", "22222222-2222-4222-8222-222222222222")
	c.Request.Header.Set("X-RACCOON-Title", "draw-title")
	upstream := &httpUpstreamRecorder{resp: raccoonImagesJSONResponse(`{"created":1710000000,"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`)}
	svc := newRaccoonImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	account := raccoonTestAccount()
	account.Credentials["office_identity"] = "org-code-1"

	result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, upstream.requests, 1)
	req := upstream.lastReq
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, RaccoonImagesGenerationsURL, req.URL.String())
	require.Equal(t, "application/json", req.Header.Get("Content-Type"))
	require.Equal(t, "application/json, image/*", req.Header.Get("Accept"))
	require.Equal(t, "Bearer "+account.GetCredential("access_token"), req.Header.Get("Authorization"))
	require.Equal(t, "org-code-1", req.Header.Get("X-Org-Code"))
	require.NotEmpty(t, req.Header.Get("X-RACCOON-Session-ID"))
	require.NotEmpty(t, req.Header.Get("X-RACCOON-Turn-ID"))
	require.Equal(t, "draw-title", req.Header.Get("X-RACCOON-Title"))
	require.Empty(t, req.Header.Get("X-RACCOON-Call-Kind"))
	require.Empty(t, req.Header.Get("X-Client-Name"))
	require.Empty(t, req.Header.Get("X-Client-Version"))
	require.Empty(t, req.Header.Get("Cookie"))

	require.Equal(t, raccoonDefaultImageModel, gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, "draw a circle", gjson.GetBytes(upstream.lastBody, "prompt").String())
	require.Equal(t, "1216x912", gjson.GetBytes(upstream.lastBody, "size").String())
	require.False(t, gjson.GetBytes(upstream.lastBody, "n").Exists())

	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "aGVsbG8=", gjson.GetBytes(rec.Body.Bytes(), "data.0.b64_json").String())
	require.Equal(t, raccoonDefaultImageModel, result.Model)
	require.Equal(t, raccoonDefaultImageModel, result.UpstreamModel)
	require.Equal(t, 1, result.ImageCount)
	require.True(t, result.ImageEndpoint)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 20, result.Usage.OutputTokens)
}

func TestForwardOpenAIImagesRaccoonEditsMultipart(t *testing.T) {
	pngData := []byte("\x89PNG\r\n\x1a\nfixture-png-bytes")
	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	require.NoError(t, writer.WriteField("prompt", "add a hat"))
	require.NoError(t, writer.WriteField("size", "512x512"))
	header := make(map[string][]string)
	header["Content-Disposition"] = []string{`form-data; name="image"; filename="ref.png"`}
	header["Content-Type"] = []string{"image/png"}
	part, err := writer.CreatePart(header)
	require.NoError(t, err)
	_, err = part.Write(pngData)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	body := multipartBody.Bytes()

	c, rec := raccoonImagesTestContext(t, "/v1/images/edits", writer.FormDataContentType(), body)
	upstream := &httpUpstreamRecorder{resp: raccoonImagesJSONResponse(`{"created":1,"data":[{"b64_json":"ZWRpdA=="}]}`)}
	svc := newRaccoonImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	require.Equal(t, openAIImagesEditsEndpoint, parsed.Endpoint)

	result, err := svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, upstream.requests, 1)
	req := upstream.lastReq
	require.Equal(t, RaccoonImagesEditsURL, req.URL.String())
	require.Equal(t, "application/json, image/*", req.Header.Get("Accept"))
	require.NotContains(t, strings.ToLower(req.Header.Get("Content-Type")), "application/json")
	require.Empty(t, req.Header.Get("X-Client-Name"))
	require.Empty(t, req.Header.Get("X-RACCOON-Call-Kind"))
	require.NotEmpty(t, req.Header.Get("X-RACCOON-Session-ID"))
	require.NotEmpty(t, req.Header.Get("X-RACCOON-Turn-ID"))
	require.Equal(t, "Box-Agent", req.Header.Get("X-RACCOON-Title"))

	mediaType, params, parseErr := mime.ParseMediaType(req.Header.Get("Content-Type"))
	require.NoError(t, parseErr)
	require.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(bytes.NewReader(upstream.lastBody), params["boundary"])
	fields := map[string]string{}
	var uploaded []byte
	var uploadedType, uploadedName string
	for {
		p, pErr := reader.NextPart()
		if pErr == io.EOF {
			break
		}
		require.NoError(t, pErr)
		data, readErr := io.ReadAll(p)
		require.NoError(t, readErr)
		if p.FileName() != "" {
			if p.FormName() == "image" {
				uploaded = data
				uploadedType = p.Header.Get("Content-Type")
				uploadedName = p.FileName()
			}
			continue
		}
		fields[p.FormName()] = string(data)
	}
	require.Equal(t, "add a hat", fields["prompt"])
	require.Equal(t, "1024x1024", fields["size"])
	require.NotContains(t, fields, "model")
	require.Equal(t, "ref.png", uploadedName)
	require.Equal(t, "image/png", uploadedType)
	require.Equal(t, pngData, uploaded)

	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "ZWRpdA==", gjson.GetBytes(rec.Body.Bytes(), "data.0.b64_json").String())
	require.Equal(t, 1, result.ImageCount)
}

func TestForwardOpenAIImagesRaccoonRawImageResponse(t *testing.T) {
	body := []byte(`{"prompt":"draw"}`)
	c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
	raw := []byte("\x89PNG\r\n\x1a\nraw-image")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/png"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}}
	svc := newRaccoonImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	result, err := svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
	require.NoError(t, err)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, base64.StdEncoding.EncodeToString(raw), gjson.GetBytes(rec.Body.Bytes(), "data.0.b64_json").String())
}

func TestForwardOpenAIImagesRaccoonRejectsUnsupportedOptions(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"n_gt_one", `{"prompt":"draw","n":2}`},
		{"stream", `{"prompt":"draw","stream":true}`},
		{"response_format_url", `{"prompt":"draw","response_format":"url"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
			upstream := &httpUpstreamRecorder{err: fmt.Errorf("must not be called")}
			svc := newRaccoonImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			_, err = svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Empty(t, upstream.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
	// A non-data image URL is rejected after parsing too.
	body := []byte(`{"prompt":"draw","images":[{"image_url":"https://example.invalid/a.png"}]}`)
	c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
	upstream := &httpUpstreamRecorder{err: fmt.Errorf("must not be called")}
	svc := newRaccoonImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	_, err = svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
	require.Error(t, err)
	require.Empty(t, upstream.requests)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestForwardOpenAIImagesRaccoonAuthRetryAndBusinessErrors(t *testing.T) {
	body := []byte(`{"prompt":"draw"}`)
	t.Run("200003_without_retry_is_terminal_401", func(t *testing.T) {
		c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":200003,"message":"login expired"}`)),
		}}
		svc := newRaccoonImagesTestService(upstream)
		// IAM tokens cannot refresh, so the auth retry resolves to ErrLoginRequired
		// and the request ends as a terminal authentication error.
		account := raccoonTestAccount()
		account.Credentials["access_token"] = raccoonTestToken(true, 3600)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, account, body, parsed, "")
		require.Error(t, err)
		require.Len(t, upstream.requests, 1)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, "token_expired", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
	})

	t.Run("200109_maps_to_rate_limit", func(t *testing.T) {
		c, _ := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":200109,"message":"restricted"}`)),
		}
		upstream := &httpUpstreamRecorder{resp: resp}
		svc := newRaccoonImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
		require.Error(t, err)
		require.Len(t, upstream.requests, 1)
	})

	t.Run("unknown_business_code_is_502", func(t *testing.T) {
		c, rec := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":123456,"message":"boom"}`)),
		}}
		svc := newRaccoonImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, raccoonTestAccount(), body, parsed, "")
		require.Error(t, err)
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, "123456", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
	})
}

func TestNormalizeRaccoonImageResponseBody(t *testing.T) {
	resp := &http.Response{Header: http.Header{"Content-Type": []string{"application/json"}}}
	t.Run("openai_passthrough", func(t *testing.T) {
		in := []byte(`{"created":1,"data":[{"b64_json":"aGk="}],"usage":{"total_tokens":3}}`)
		out, err := normalizeRaccoonImageResponseBody(resp, in)
		require.NoError(t, err)
		require.JSONEq(t, string(in), string(out))
	})
	t.Run("envelope_b64", func(t *testing.T) {
		out, err := normalizeRaccoonImageResponseBody(resp, []byte(`{"code":0,"data":{"b64_json":"aGk="}}`))
		require.NoError(t, err)
		require.Equal(t, "aGk=", gjson.GetBytes(out, "data.0.b64_json").String())
	})
	t.Run("url_keys", func(t *testing.T) {
		out, err := normalizeRaccoonImageResponseBody(resp, []byte(`{"code":0,"data":{"signed_url":"https://cdn.example/a.png"}}`))
		require.NoError(t, err)
		require.Equal(t, "https://cdn.example/a.png", gjson.GetBytes(out, "data.0.url").String())
	})
	t.Run("invalid_json", func(t *testing.T) {
		_, err := normalizeRaccoonImageResponseBody(resp, []byte(`not-json`))
		require.Error(t, err)
	})
}

func TestRaccoonImageModelSelection(t *testing.T) {
	body := []byte(`{"prompt":"draw","model":"gpt-image-1.5","size":"1024x1024"}`)
	c, _ := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", body)
	upstream := &httpUpstreamRecorder{resp: raccoonImagesJSONResponse(`{"data":[{"b64_json":"aGk="}]}`)}
	svc := newRaccoonImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	account := raccoonTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"mapped-image": "gpt-image-1"}
	result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "mapped-image")
	require.NoError(t, err)
	require.Equal(t, "mapped-image", result.Model)
	require.Equal(t, "gpt-image-1", result.UpstreamModel)
	require.Equal(t, "gpt-image-1", gjson.GetBytes(upstream.lastBody, "model").String())

	// Edits never carry a model field regardless of mapping.
	pngData := []byte("\x89PNG\r\n\x1a\nfixture")
	var mb bytes.Buffer
	w := multipart.NewWriter(&mb)
	require.NoError(t, w.WriteField("prompt", "edit"))
	require.NoError(t, w.WriteField("model", "gpt-image-1"))
	p, err := w.CreateFormFile("image", "ref.png")
	require.NoError(t, err)
	_, err = p.Write(pngData)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	editBody := mb.Bytes()
	c2, _ := raccoonImagesTestContext(t, "/v1/images/edits", w.FormDataContentType(), editBody)
	upstream2 := &httpUpstreamRecorder{resp: raccoonImagesJSONResponse(`{"data":[{"b64_json":"aGk="}]}`)}
	svc2 := newRaccoonImagesTestService(upstream2)
	parsed2, err := svc2.ParseOpenAIImagesRequest(c2, editBody)
	require.NoError(t, err)
	_, err = svc2.ForwardImages(context.Background(), c2, raccoonTestAccount(), editBody, parsed2, "")
	require.NoError(t, err)
	mediaType, params, parseErr := mime.ParseMediaType(upstream2.lastReq.Header.Get("Content-Type"))
	require.NoError(t, parseErr)
	require.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(bytes.NewReader(upstream2.lastBody), params["boundary"])
	names := map[string]bool{}
	for {
		part, partErr := reader.NextPart()
		if partErr == io.EOF {
			break
		}
		require.NoError(t, partErr)
		names[part.FormName()] = true
		_, _ = io.Copy(io.Discard, part)
	}
	require.True(t, names["prompt"])
	require.True(t, names["image"])
	require.False(t, names["model"])
}

func TestRaccoonAccountsSupportGeneratedAndEditedImages(t *testing.T) {
	oauth := &Account{Platform: PlatformRaccoon, Type: AccountTypeOAuth}
	require.True(t, oauth.SupportsOpenAIImageCapability(""))
	require.True(t, oauth.SupportsOpenAIImageCapability(OpenAIImagesCapabilityBasic))
	require.True(t, oauth.SupportsOpenAIImageCapability(OpenAIImagesCapabilityNative))
	require.False(t, oauth.SupportsOpenAIImageCapability(OpenAIImagesCapabilityAPIKey))

	apiKey := &Account{Platform: PlatformRaccoon, Type: AccountTypeAPIKey}
	require.False(t, apiKey.SupportsOpenAIImageCapability(OpenAIImagesCapabilityBasic))
	require.False(t, apiKey.SupportsOpenAIImageCapability(OpenAIImagesCapabilityNative))
	require.False(t, apiKey.SupportsOpenAIImageCapability(OpenAIImagesCapabilityAPIKey))
}

var _ = json.Valid
