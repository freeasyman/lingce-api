package content

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"context"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"net/http"
	"time"

	xdraw "golang.org/x/image/draw"
)

func (s *Service) composeBrandAssets(ctx context.Context, tenantID int64, data []byte, contentType, logoURL, qrURL string) ([]byte, string) {
	if logoURL == "" && qrURL == "" {
		return data, contentType
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, contentType
	}
	dst := image.NewRGBA(src.Bounds())
	draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Src)
	width := dst.Bounds().Dx()
	margin := maxInt(18, width/50)

	// logo / 二维码通常是私有桶素材：先换成可公网抓取的签名地址，
	// 否则 fetchRemoteImage 会 403，叠加静默失败（海报上看不到 logo/二维码）。
	logoURL = s.publicImageURL(logoURL)
	qrURL = s.publicImageURL(qrURL)
	if logoURL != "" {
		if logo, err := fetchRemoteImage(ctx, logoURL); err == nil {
			targetW := minInt(96, width/10)
			targetH := targetW * logo.Bounds().Dy() / maxInt(1, logo.Bounds().Dx())
			rect := image.Rect(margin, margin, margin+targetW, margin+targetH)
			// 对比度判断（不再只看亮度）：
			// 品牌色常常和 logo 同色系，只看亮度会漏掉"浅 logo 压浅底"的情况。
			// 对比度 < 3:1 就垫底板，底板取与 logo 反差大的那个颜色。
			bgLum := avgLuminance(dst, rect)
			// 深底 + 机构上传过"反白版"logo：优先换用反白版，观感比"白底 + 深 logo"干净
			if bgLum < 0.45 {
				if rev := s.reverseLogoURL(ctx, tenantID, logoURL); rev != "" {
					if revImg, err2 := fetchRemoteImage(ctx, rev); err2 == nil {
						logo = revImg
						logoURL = rev
					}
				}
			}
			logoLum := logoLuminance(logo)
			if contrastRatio(bgLum, logoLum) < 3.0 {
				plate := rect.Inset(-6)
				if logoLum < 0.5 {
					blendToward(dst, plate, 255, 255, 255, 0.88) // 深 logo → 白底
				} else {
					blendToward(dst, plate, 24, 24, 24, 0.80) // 浅 logo → 深底
				}
			}
			xdraw.CatmullRom.Scale(dst, rect, logo, logo.Bounds(), draw.Over, nil)
		}
	}
	if qrURL != "" {
		if qr, err := fetchRemoteImage(ctx, qrURL); err == nil {
			size := minInt(140, width/7)
			x0 := width - margin - size
			y0 := dst.Bounds().Dy() - margin - size
			// White plate keeps the QR readable over photos.
			draw.Draw(dst, image.Rect(x0-6, y0-6, x0+size+6, y0+size+6), image.White, image.Point{}, draw.Src)
			xdraw.CatmullRom.Scale(dst, image.Rect(x0, y0, x0+size, y0+size), qr, qr.Bounds(), draw.Over, nil)
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return data, contentType
	}
	return out.Bytes(), "image/png"
}

func fetchRemoteImage(ctx context.Context, url string) (image.Image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("asset status %d", resp.StatusCode)
	}
	img, _, err := image.Decode(resp.Body)
	return img, err
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// avgLuminance 计算矩形区域的平均亮度（0 黑 ~ 1 白）。
func avgLuminance(img image.Image, r image.Rectangle) float64 {
	b := img.Bounds()
	r = r.Intersect(b)
	if r.Empty() {
		return 1
	}
	var sum, n float64
	for y := r.Min.Y; y < r.Max.Y; y += 2 {
		for x := r.Min.X; x < r.Max.X; x += 2 {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			// ITU-R BT.601 亮度
			sum += 0.299*float64(cr>>8) + 0.587*float64(cg>>8) + 0.114*float64(cb>>8)
			n++
		}
	}
	if n == 0 {
		return 1
	}
	return sum / n / 255.0
}

// blendWhite 把矩形区域按 alpha 混向白色（1=全白）。
func blendWhite(img *image.RGBA, r image.Rectangle, alpha float64) {
	b := img.Bounds()
	r = r.Intersect(b)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			i := img.PixOffset(x, y)
			for c := 0; c < 3; c++ {
				img.Pix[i+c] = uint8(float64(img.Pix[i+c])*(1-alpha) + 255*alpha)
			}
		}
	}
}

// relativeLuminance 归一化相对亮度（WCAG）：0 黑 ~ 1 白。
func relativeLuminance(lum float64) float64 {
	if lum <= 0.03928 {
		return lum / 12.92
	}
	return math.Pow((lum+0.055)/1.055, 2.4)
}

// contrastRatio WCAG 对比度（1~21）。
func contrastRatio(a, b float64) float64 {
	la, lb := relativeLuminance(a), relativeLuminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// logoLuminance logo 自身不透明像素的平均亮度；全透明时按深色处理。
func logoLuminance(img image.Image) float64 {
	b := img.Bounds()
	var sum, n float64
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x += 2 {
			cr, cg, cb, ca := img.At(x, y).RGBA()
			if ca>>8 < 200 {
				continue
			}
			sum += (0.299*float64(cr>>8) + 0.587*float64(cg>>8) + 0.114*float64(cb>>8)) / 255
			n++
		}
	}
	if n == 0 {
		return 0.2
	}
	return sum / n
}

// blendToward 把矩形区域按 alpha 混向指定颜色（保留画面肌理，不像贴一块死色）。
func blendToward(img *image.RGBA, r image.Rectangle, tr, tg, tb uint8, alpha float64) {
	r = r.Intersect(img.Bounds())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i] = uint8(float64(img.Pix[i])*(1-alpha) + float64(tr)*alpha)
			img.Pix[i+1] = uint8(float64(img.Pix[i+1])*(1-alpha) + float64(tg)*alpha)
			img.Pix[i+2] = uint8(float64(img.Pix[i+2])*(1-alpha) + float64(tb)*alpha)
		}
	}
}

// reverseLogoURL 在机构品牌素材里找"同用途的反白版 logo"，没有就返回空。
func (s *Service) reverseLogoURL(ctx context.Context, tenantID int64, current string) string {
	if s == nil || s.store == nil || tenantID <= 0 {
		return ""
	}
	k, err := s.store.getOrgKnowledge(ctx, tenantID)
	if err != nil || k == nil || len(k.BrandAssets) == 0 {
		return ""
	}
	var assets []struct {
		Type  string `json:"type"`
		URL   string `json:"url"`
		Shape string `json:"shape"`
	}
	if json.Unmarshal(k.BrandAssets, &assets) != nil {
		return ""
	}
	for _, a := range assets {
		if a.Type != "logo" || a.Shape != "reverse" {
			continue
		}
		if strings.TrimSpace(a.URL) == "" || a.URL == current {
			continue
		}
		return s.publicImageURL(a.URL)
	}
	return ""
}
