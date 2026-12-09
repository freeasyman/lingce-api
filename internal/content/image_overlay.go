package content

import (
	"bytes"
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

func (s *Service) composeBrandAssets(ctx context.Context, data []byte, contentType, logoURL, qrURL string) ([]byte, string) {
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
			// 自适应底板：左上角底色偏深/偏杂时，先垫一层半透明白，
			// 保证任何 logo 压上去都看得清（浅底则不加，避免多余色块）。
			if avgLuminance(dst, rect) < 0.62 {
				// 半透明白底，保留画面肌理，不像贴一块死白
				blendWhite(dst, rect.Inset(-6), 0.88)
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
