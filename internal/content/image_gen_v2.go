package content

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/freeasyman/lingce-api/pkg/oss"
)

// GenerateCardImage 生成卡片图候选：文生图（可带参考模板）+ 素材叠加 + 上传 OSS。返回 n 个候选 URL。
func (s *Service) GenerateCardImage(ctx context.Context, tenantID int64, prompt, referenceImage, logoURL, qrURL string, n int, size string) ([]string, error) {
	if s.llmClient == nil {
		return nil, fmt.Errorf("llm gateway is not configured")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	n = normalizeCardImageCount(n)
	// 参考图必须是上游能抓到的公网地址：自有私有桶的直链要签名，
	// 否则图片模型下载 403，整张图就生成失败了（海报医生形象踩过）。
	referenceImage = s.publicImageURL(referenceImage)

	selectedModel, err := s.resolveLLMModelConfig(ctx, tenantID, []string{"image_generation"})
	if err != nil {
		return nil, fmt.Errorf("resolve llm config for image generation: %w", err)
	}

	resp, err := s.llmClient.GenerateImage(ctx, llmgateway.ImageGenerationRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  contentCallerModule("card_image"),
		FunctionType:  selectedModel.FunctionType,
		Provider:      selectedModel.Provider,
		ModelCode:     selectedModel.ModelCode,
		Billing: &llmgateway.BillingMetadata{
			BusinessDomain:     "content",
			BusinessObjectType: "content_card",
			BillingSubject:     "image_generation",
			BillingScene:       "card_image",
			CostLayer:          "product",
		},
		Prompt:   prompt,
		ImageURL: referenceImage,
		N:        n,
		Size:     normalizeImageSize(size),
	})
	if err != nil {
		return nil, fmt.Errorf("generate image: %w", err)
	}
	if len(resp.Images) == 0 {
		return nil, fmt.Errorf("image generation returned no image")
	}

	urls := make([]string, 0, len(resp.Images))
	for i, source := range resp.Images {
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		url, err := s.downloadComposeUpload(ctx, tenantID, source, prompt, logoURL, qrURL)
		if err != nil {
			return nil, fmt.Errorf("process image %d: %w", i, err)
		}
		urls = append(urls, url)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no image produced")
	}
	return urls, nil
}

// GenerateCardImageWithMeta 出图并登记图片资产（客户花钱买的图要能回看/下载）。
func (s *Service) GenerateCardImageWithMeta(ctx context.Context, tenantID int64, meta *ImageAssetMeta,
	prompt, referenceImage, logoURL, qrURL string, n int, size string, billingKey ...string) ([]string, error) {
	urls, err := s.GenerateCardImage(ctx, tenantID, prompt, referenceImage, logoURL, qrURL, n, size)
	if err != nil {
		return urls, err
	}
	// 计费在生图唯一出口：只要产出了图（上游模型已产生成本）就向客户计费。
	// 所有生图路径（同步、单图异步、多图异步、分镜）都经过这里；图文笔记的卡片图
	// 也走这里按张扣 shot（第三轮口径：唯一扣点是生图成功）。
	key := ""
	if len(billingKey) > 0 {
		key = billingKey[0]
	}
	s.chargeGeneratedImages(ctx, tenantID, key, urls)
	if meta != nil {
		if meta.Prompt == "" {
			meta.Prompt = prompt
		}
		if meta.ImageSize == "" {
			meta.ImageSize = normalizeImageSize(size)
		}
		s.recordImageAssets(ctx, tenantID, meta, urls)
	}
	return urls, nil
}

func (s *Service) downloadComposeUpload(ctx context.Context, tenantID int64, source, prompt, logoURL, qrURL string) (string, error) {
	var data []byte
	contentType := "image/png"
	var err error
	if strings.HasPrefix(source, "data:") {
		parts := strings.SplitN(source, ",", 2)
		if len(parts) != 2 {
			return "", fmt.Errorf("invalid image data uri")
		}
		data, err = base64.StdEncoding.DecodeString(parts[1])
		if err != nil {
			return "", fmt.Errorf("decode image data uri: %w", err)
		}
	} else {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if reqErr != nil {
			return "", fmt.Errorf("create download request: %w", reqErr)
		}
		httpResp, reqErr := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if reqErr != nil {
			return "", fmt.Errorf("download image: %w", reqErr)
		}
		defer httpResp.Body.Close()
		if httpResp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("download image: status %d", httpResp.StatusCode)
		}
		data, err = io.ReadAll(httpResp.Body)
		if err != nil {
			return "", fmt.Errorf("read image: %w", err)
		}
		if ct := httpResp.Header.Get("Content-Type"); strings.HasPrefix(ct, "image/") {
			contentType = ct
		}
	}

	data, contentType = s.composeBrandAssets(ctx, tenantID, data, contentType, logoURL, qrURL)

	if s.ossClient == nil {
		return source, nil
	}
	key := oss.GenerateObjectKey(fmt.Sprintf("content/card/%d", tenantID), ".png")
	url, err := s.ossClient.UploadBytes(ctx, key, data, &oss.UploadOptions{
		ContentType: contentType,
		Metadata:    map[string]string{"prompt": sanitizeHeaderValue(prompt)},
	})
	if err != nil {
		return "", fmt.Errorf("upload image: %w", err)
	}
	return url, nil
}

// sanitizeHeaderValue 清洗 HTTP 头值：去掉控制字符/非 ASCII（中文、emoji、换行），截断。
func sanitizeHeaderValue(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r >= 32 && r < 127 {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
		if b.Len() >= 120 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// normalizeImageSize 只放行已知可用的尺寸，避免传怪尺寸把上游打挂。
func normalizeImageSize(size string) string {
	switch strings.TrimSpace(size) {
	case "768x1024", "1024x768", "1280x720", "1024x1024", "720x1280", "1328x1770", "1200x510":
		return strings.TrimSpace(size)
	default:
		return "768x1024"
	}
}

// publicImageURL 把自有 OSS 链接换成可公网抓取的临时签名地址（2 小时）；
// 已是 http(s) 外链或空值原样返回。
func (s *Service) publicImageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "Expires=") && strings.Contains(raw, "Signature=") {
		return raw
	}
	if strings.Contains(raw, "aliyuncs.com") {
		return s.signOSSURLWithExpiry(raw, 7200)
	}
	return raw
}
