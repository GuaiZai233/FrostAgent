package content

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const marketFaceURLPrefix = "https://gxh.vip.qq.com/club/item/parcel/item/"

var (
	trustedQQImageURL = regexp.MustCompile(`^https://(?:gchat\.qpic\.cn|c2cpicdw\.qpic\.cn|p\.qpic\.cn|multimedia\.nt\.qq\.com\.cn|gxh\.vip\.qq\.com)(?:[/?#]|$)`)
	imageHTTPClient   = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if !trustedQQImageURL.MatchString(req.URL.String()) {
				return fmt.Errorf("图片重定向目标不是允许的 QQ 媒体地址")
			}
			return nil
		},
	}
)

func IsContainImage(segments []MessageSegment) bool {
	for _, seg := range segments {
		if seg.Type == "image" || seg.Type == "mface" {
			return true
		}
	}
	return false
}

func ProcessImage(ctx context.Context, segments []MessageSegment, provider core.LLMProvider, route core.RouteContext) string {
	text, _ := processImage(ctx, segments, provider, route, false)
	return text
}

// ProcessImageWithFallback includes available image bytes from the same quoted
// message and deduplicates decoded content when lookup sources contain them too.
func ProcessImageWithFallback(ctx context.Context, segments, forwarded []MessageSegment, provider core.LLMProvider, route core.RouteContext) string {
	combined := append([]MessageSegment(nil), forwarded...)
	combined = append(combined, segments...)
	text, _ := processImage(ctx, combined, provider, route, true)
	return text
}

func processImage(ctx context.Context, segments []MessageSegment, provider core.LLMProvider, route core.RouteContext, deduplicate bool) (string, bool) {
	var userTexts []string
	var imageBase64List []string
	seenImages := make(map[[32]byte]struct{})

	// dispatch text and image
	for _, seg := range segments {
		if seg.Type == "text" {
			if text, ok := seg.Data["text"].(string); ok {
				userTexts = append(userTexts, text)
			}
		} else if seg.Type == "image" || seg.Type == "mface" {
			source := SegmentImageSource(seg)
			if strings.TrimSpace(source) == "" {
				runtimescope.FromContext(ctx).Log().Warn(logs.WEBSOCKET, fmt.Sprintf("图片消息缺少可读取的数据: %+v", seg.Data))
				continue
			}
			if b64, err := imageSourceToBase64(source, ctx); err == nil {
				if deduplicate {
					imageBytes, err := base64.StdEncoding.DecodeString(b64)
					if err != nil {
						continue
					}
					digest := sha256.Sum256(imageBytes)
					if _, exists := seenImages[digest]; exists {
						continue
					}
					seenImages[digest] = struct{}{}
				}
				imageBase64List = append(imageBase64List, b64)
			} else {
				runtimescope.FromContext(ctx).Log().Error(logs.WEBSOCKET, fmt.Sprintf("下载图片失败: %v", err))
			}
		}
	}

	combinedText := strings.Join(userTexts, "")
	// eg: call Qwen-VL
	if len(imageBase64List) > 0 {
		contentBlocks := []ContentBlock{
			{Type: "text", Text: combinedText},
		}

		for _, b64 := range imageBase64List {
			contentBlocks = append(contentBlocks, ContentBlock{
				Type:     "image_url",
				ImageURL: map[string]string{"url": "data:image/jpeg;base64," + b64},
			})
		}
		jsonBytes, err := json.Marshal(contentBlocks)
		if err != nil {
			runtimescope.FromContext(ctx).Log().Error(logs.WEBSOCKET, fmt.Sprintf("序列化消息失败: %v", err))
			return "无法读取图片", false
		}
		description := llm.CallVisionModel(ctx, provider, route, string(jsonBytes))
		return description, description != "" && description != llm.VisionEmptyPlaceholder
	}
	return combinedText, false
}

// ImageContentParts converts trusted inbound image segments into OpenAI
// compatible content parts for a vision-capable dialogue model. Failed image
// loads are skipped so the caller can retain the textual [图片] placeholder.
func ImageContentParts(ctx context.Context, segments []MessageSegment) []core.ContentPart {
	parts := make([]core.ContentPart, 0)
	for _, seg := range segments {
		if seg.Type != "image" && seg.Type != "mface" {
			continue
		}
		source := SegmentImageSource(seg)
		if strings.TrimSpace(source) == "" {
			continue
		}
		encoded, err := imageSourceToBase64(source, ctx)
		if err != nil || strings.TrimSpace(encoded) == "" {
			continue
		}
		mimeType := "image/jpeg"
		if data, decodeErr := base64.StdEncoding.DecodeString(encoded); decodeErr == nil {
			if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") {
				mimeType = detected
			}
		}
		parts = append(parts, core.ContentPart{
			Type:     string(core.ContentPartTypeImage),
			ImageURL: &core.ImageURL{URL: "data:" + mimeType + ";base64," + encoded},
		})
	}
	return parts
}

// IsMarketFaceSegment reports whether a OneBot segment represents a QQ
// marketplace sticker. NapCat currently receives these as image segments with
// emoji metadata, while some implementations expose the native mface type.
func IsMarketFaceSegment(seg MessageSegment) bool {
	if seg.Type == "mface" {
		return true
	}
	if seg.Type != "image" {
		return false
	}
	if dataString(seg.Data, "emoji_id", "emojiId") != "" ||
		dataString(seg.Data, "emoji_package_id", "emojiPackageId") != "" {
		return true
	}
	if strings.EqualFold(dataString(seg.Data, "file"), "marketface") {
		return true
	}
	return isMarketFaceURL(dataString(seg.Data, "url", "path"))
}

// SegmentImageSource resolves the trusted source carried by an image or mface
// segment. Native mface segments may contain only emoji_id, so use the same
// fixed QQ CDN URL construction as NapCat's inbound converter.
func SegmentImageSource(seg MessageSegment) string {
	if encoded := dataString(seg.Data, "base64"); encoded != "" {
		if strings.HasPrefix(encoded, "base64://") || strings.HasPrefix(encoded, "data:") {
			return encoded
		}
		return "base64://" + encoded
	}
	for _, key := range []string{"url", "file", "path"} {
		source := dataString(seg.Data, key)
		if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") ||
			strings.HasPrefix(source, "base64://") || strings.HasPrefix(source, "data:") {
			return source
		}
	}
	if !IsMarketFaceSegment(seg) {
		return ""
	}
	emojiID := dataString(seg.Data, "emoji_id", "emojiId")
	if !validMarketFaceID(emojiID) {
		return ""
	}
	return fmt.Sprintf("%s%s/%s/raw300.gif", marketFaceURLPrefix, emojiID[:2], emojiID)
}

func dataString(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := data[key]; ok && value != nil {
			text := strings.TrimSpace(fmt.Sprint(value))
			if text != "" {
				return text
			}
		}
	}
	return ""
}

func isMarketFaceURL(source string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), marketFaceURLPrefix)
}

func validMarketFaceID(value string) bool {
	if len(value) < 2 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_' {
			continue
		}
		return false
	}
	return true
}

func downloadAndToBase64(url string) (string, error) {
	return imageSourceToBase64(url)
}

func imageSourceToBase64(source string, contexts ...context.Context) (string, error) {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	if strings.HasPrefix(source, "base64://") {
		encoded := strings.TrimPrefix(source, "base64://")
		if _, err := base64.StdEncoding.DecodeString(encoded); err != nil {
			return "", err
		}
		return encoded, nil
	}
	if strings.HasPrefix(source, "data:") {
		comma := strings.IndexByte(source, ',')
		if comma < 0 || !strings.Contains(strings.ToLower(source[:comma]), ";base64") {
			return "", fmt.Errorf("图片 data URI 不是 Base64")
		}
		encoded := source[comma+1:]
		if _, err := base64.StdEncoding.DecodeString(encoded); err != nil {
			return "", err
		}
		return encoded, nil
	}

	if !trustedQQImageURL.MatchString(source) {
		return "", fmt.Errorf("图片来源不是允许的 QQ 媒体地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return "", err
	}
	resp, err := imageHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			runtimescope.FromContext(ctx).Log().Warn(logs.WEBSOCKET, fmt.Sprintf("关闭图片响应体失败: %v", err))
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("图片下载失败，状态码: %d", resp.StatusCode)
	}

	imgBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(imgBytes), nil
}

// ProcessImageDescribed is ProcessImage that also reports whether the returned
// text is a vision model transcription. Without readable images the caller's
// own caption is returned unchanged and described is false.
func ProcessImageDescribed(ctx context.Context, segments []MessageSegment, provider core.LLMProvider, route core.RouteContext) (string, bool) {
	return processImage(ctx, segments, provider, route, false)
}
