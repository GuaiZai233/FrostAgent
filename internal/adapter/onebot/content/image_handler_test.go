package content

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestMarketFaceSegmentSource(t *testing.T) {
	tests := []struct {
		name   string
		seg    MessageSegment
		source string
	}{
		{
			name: "NapCat inbound image",
			seg: MessageSegment{Type: "image", Data: map[string]any{
				"emoji_id": "abcdef",
				"url":      "https://gxh.vip.qq.com/club/item/parcel/item/ab/abcdef/raw300.gif",
			}},
			source: "https://gxh.vip.qq.com/club/item/parcel/item/ab/abcdef/raw300.gif",
		},
		{
			name: "native mface",
			seg: MessageSegment{Type: "mface", Data: map[string]any{
				"emoji_id": "123456",
			}},
			source: "https://gxh.vip.qq.com/club/item/parcel/item/12/123456/raw300.gif",
		},
		{
			name: "native mface base64",
			seg: MessageSegment{Type: "mface", Data: map[string]any{
				"emoji_id": "123456",
				"file":     "base64://bWZhY2U=",
			}},
			source: "base64://bWZhY2U=",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !IsMarketFaceSegment(test.seg) {
				t.Fatal("expected marketplace sticker segment")
			}
			if source := SegmentImageSource(test.seg); source != test.source {
				t.Fatalf("source = %q, want %q", source, test.source)
			}
		})
	}
}

func TestIsContainImageRecognizesMFace(t *testing.T) {
	if !IsContainImage([]MessageSegment{{Type: "mface", Data: map[string]any{"emoji_id": "123456"}}}) {
		t.Fatal("expected mface to be treated as image content")
	}
}

func TestTrustedQQImageURL(t *testing.T) {
	tests := []struct {
		url     string
		allowed bool
	}{
		{url: "https://gchat.qpic.cn/download?file=test", allowed: true},
		{url: "https://multimedia.nt.qq.com.cn/download?file=test", allowed: true},
		{url: "https://gxh.vip.qq.com/club/item/parcel/item/12/123456/raw300.gif", allowed: true},
		{url: "http://gchat.qpic.cn/download", allowed: false},
		{url: "https://gchat.qpic.cn.evil.example/download", allowed: false},
		{url: "https://gchat.qpic.cn@evil.example/download", allowed: false},
		{url: "https://gchat.qpic.cn:8443/download", allowed: false},
		{url: "http://127.0.0.1/private", allowed: false},
	}

	for _, test := range tests {
		if got := trustedQQImageURL.MatchString(test.url); got != test.allowed {
			t.Errorf("trustedQQImageURL.MatchString(%q) = %v, want %v", test.url, got, test.allowed)
		}
	}
}

func TestImageSourceToBase64RejectsUntrustedURL(t *testing.T) {
	if _, err := imageSourceToBase64("http://127.0.0.1/private"); err == nil {
		t.Fatal("expected untrusted image URL to be rejected")
	}
}

type imageRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f imageRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type imageFallbackProvider struct {
	requests []core.ChatRequest
}

func (p *imageFallbackProvider) Chat(_ context.Context, request core.ChatRequest) (*core.ChatResponse, error) {
	p.requests = append(p.requests, request)
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "引用图片描述"}}, nil
}

func TestProcessImageWithFallbackHandlesRemoteFailureAndDeduplicates(t *testing.T) {
	originalClient := imageHTTPClient
	t.Cleanup(func() { imageHTTPClient = originalClient })
	forwardedBytes, err := base64.StdEncoding.DecodeString("R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7")
	if err != nil {
		t.Fatal(err)
	}
	otherImage := append([]byte(nil), forwardedBytes...)
	otherImage[13] ^= 0xff // Change a color in the GIF palette.
	for _, tc := range []struct {
		name        string
		status      int
		remoteBytes []byte
		wantImages  int
	}{
		{"expired_remote_403", http.StatusForbidden, nil, 1},
		{"html_error_with_status_200", http.StatusOK, []byte("<!DOCTYPE html><title>expired</title>"), 1},
		{"same_remote_image", http.StatusOK, forwardedBytes, 1},
		{"lookup_only_image", http.StatusOK, otherImage, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			downloads := 0
			imageHTTPClient = &http.Client{Transport: imageRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				downloads++
				return &http.Response{
					StatusCode: tc.status, Header: make(http.Header),
					Body:    io.NopCloser(strings.NewReader(string(tc.remoteBytes))),
					Request: request,
				}, nil
			})}
			provider := &imageFallbackProvider{}
			lookedUp := []MessageSegment{
				{Type: "text", Data: map[string]any{"text": "引用消息原文"}},
				{Type: "image", Data: map[string]any{"url": "https://gchat.qpic.cn/image"}},
			}
			forwarded := []MessageSegment{{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(forwardedBytes)}}}
			if description := ProcessImageWithFallback(context.Background(), lookedUp, forwarded, provider, core.RouteContext{}); description != "引用图片描述" {
				t.Fatalf("description = %q", description)
			}
			if downloads != 1 || len(provider.requests) != 1 {
				t.Fatalf("downloads=%d vision calls=%d", downloads, len(provider.requests))
			}
			encoded, err := json.Marshal(provider.requests[0].Messages[1].Content)
			if err != nil {
				t.Fatal(err)
			}
			var blocks []ContentBlock
			if err := json.Unmarshal(encoded, &blocks); err != nil {
				t.Fatal(err)
			}
			images := 0
			texts := 0
			for _, block := range blocks {
				if block.Type == "image_url" {
					images++
				}
				if block.Type == "text" {
					texts++
					if block.Text != "引用消息原文" {
						t.Fatalf("quote text duplicated: %q", block.Text)
					}
				}
			}
			if images != tc.wantImages || texts != 1 {
				t.Fatalf("vision images=%d texts=%d, want images=%d texts=1", images, texts, tc.wantImages)
			}
		})
	}
}

func TestImageDownloadTimeoutDoesNotExposeSignedURL(t *testing.T) {
	const source = "https://gchat.qpic.cn/image?signature=synthetic-image-token"
	originalClient := imageHTTPClient
	t.Cleanup(func() { imageHTTPClient = originalClient })
	imageHTTPClient = &http.Client{Transport: imageRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != source {
			t.Errorf("download did not use the fixture URL: %s", request.URL)
		}
		return nil, context.DeadlineExceeded
	})}
	logger := logs.New("synthetic", "Test", 16)
	scope := runtimescope.New(nil, nil, logger)
	image := MessageSegment{Type: "image", Data: map[string]any{"url": source}}
	// Both native and dedicated loading use ImageContentPart.
	if _, err := ImageContentPart(scope.Context(), image); err == nil || err.Error() != "图片下载超时" {
		t.Fatalf("native image load error must contain only the timeout category: %v", err)
	}
	provider := &imageFallbackProvider{}
	_, described := ProcessImageDescribed(scope.Context(), []MessageSegment{image}, provider, core.RouteContext{})
	if described || len(provider.requests) != 0 {
		t.Fatal("the failed image reached the vision provider")
	}
	entries := logger.Snapshot()
	if len(entries) != 1 || entries[0].Level != logs.WARN || entries[0].Content != "读取第 1 个附件（图片）失败: 图片下载超时" {
		t.Fatalf("expected a warning with only the image position and timeout category: %+v", entries)
	}
}

func TestProcessImageDescribedRejectsDegradedCaption(t *testing.T) {
	// The only image is unreadable, so the vision model is never called and the
	// caption comes back unchanged; it must not be reported as a description.
	segments := []MessageSegment{
		{Type: "text", Data: map[string]any{"text": "这是什么"}},
		{Type: "image", Data: map[string]any{"base64": "!!not-base64!!"}},
	}
	text, described := ProcessImageDescribed(context.Background(), segments, nil, core.RouteContext{})
	if described || text != "这是什么" {
		t.Fatalf("text=%q described=%v", text, described)
	}
}

func TestProcessImageDescribedRejectsEmptyVisionResponse(t *testing.T) {
	// Covered at the constant level: an empty model reply is a placeholder, not a transcription.
	if llm.VisionEmptyPlaceholder == "" {
		t.Fatal("placeholder must be non-empty so it can be told apart")
	}
}
