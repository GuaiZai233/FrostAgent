package content

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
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

func IsImageSegment(seg MessageSegment) bool {
	return seg.Type == "image" || seg.Type == "mface"
}

func IsContainImage(segments []MessageSegment) bool {
	for _, seg := range segments {
		if IsImageSegment(seg) {
			return true
		}
	}
	return false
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
	caption := SegmentsText(segments)
	parts := []core.ContentPart{{Type: string(core.ContentPartTypeText), Text: caption}}
	seenImages := make(map[[32]byte]struct{})
	attachmentIndex := 0
	for _, seg := range segments {
		if !IsImageSegment(seg) {
			if seg.Type == "file" || SegmentMediaKind(seg) != MediaNone {
				attachmentIndex++
			}
			continue
		}
		attachmentIndex++
		part, err := ImageContentPart(ctx, seg)
		if err != nil {
			runtimescope.FromContext(ctx).Log().Warn(logs.WEBSOCKET, fmt.Sprintf("读取第 %d 个附件（图片）失败: %v", attachmentIndex, err))
			continue
		}
		if deduplicate {
			digest := sha256.Sum256([]byte(part.ImageURL.URL))
			if _, exists := seenImages[digest]; exists {
				continue
			}
			seenImages[digest] = struct{}{}
		}
		parts = append(parts, part)
	}
	if len(parts) == 1 {
		return caption, false
	}
	jsonBytes, err := json.Marshal(parts)
	if err != nil {
		runtimescope.FromContext(ctx).Log().Error(logs.WEBSOCKET, fmt.Sprintf("序列化消息失败: %v", err))
		return "无法读取图片", false
	}
	description := llm.CallVisionModel(ctx, provider, route, string(jsonBytes))
	return description, description != "" && description != llm.VisionEmptyPlaceholder
}

// ImageContentPart loads one image using the trusted OneBot sources and
// verifies its MIME type from the decoded bytes.
func ImageContentPart(ctx context.Context, seg MessageSegment) (core.ContentPart, error) {
	encoded, err := imageSourceToBase64(SegmentImageSource(seg), ctx)
	if err != nil {
		return core.ContentPart{}, err
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return core.ContentPart{}, err
	}
	mimeType := http.DetectContentType(data)
	if !strings.HasPrefix(mimeType, "image/") {
		return core.ContentPart{}, fmt.Errorf("图片内容不是图像格式 (%s)", mimeType)
	}
	// Canonicalize the Base64 so equivalent transport encodings deduplicate.
	return core.ContentPart{
		Type:     string(core.ContentPartTypeImage),
		ImageURL: &core.ImageURL{URL: "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)},
	}, nil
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
		return "", errors.New("图片下载请求无效")
	}
	resp, err := imageHTTPClient.Do(req)
	if err != nil {
		return "", imageDownloadError(err, "图片下载请求失败")
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			runtimescope.FromContext(ctx).Log().Warn(logs.WEBSOCKET, "关闭图片响应体失败")
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("图片下载失败，状态码: %d", resp.StatusCode)
	}

	imgBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", imageDownloadError(err, "读取图片响应体失败")
	}

	return base64.StdEncoding.EncodeToString(imgBytes), nil
}

// HTTP errors can include a signed source URL. Return only a fixed category.
func imageDownloadError(err error, fallback string) error {
	var timeout net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return errors.New("图片下载已取消")
	case errors.As(err, &timeout) && timeout.Timeout():
		return errors.New("图片下载超时")
	default:
		return errors.New(fallback)
	}
}

// ProcessImageDescribed processes inbound images and reports whether the returned
// text is a vision model transcription. Without readable images the caller's
// own caption is returned unchanged and described is false.
func ProcessImageDescribed(ctx context.Context, segments []MessageSegment, provider core.LLMProvider, route core.RouteContext) (string, bool) {
	return processImage(ctx, segments, provider, route, false)
}
