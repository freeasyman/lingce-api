package content

import (
	"context"
	"encoding/json"
	"fmt"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"sort"
	"strconv"
	"strings"
)

// 品牌色：从机构 logo 里提取 2~3 个可用于出图的颜色，机构级缓存。
//
// 设计取舍：
//   - 只取"能当主题色用"的颜色：过滤接近白/黑与低饱和灰（logo 底色、描边）
//   - 结果缓存到 content_org_knowledge.data.brand_palette，logo 变了才重算，
//     保证同一机构所有内容用同一套色
//   - 用户可对选中的品牌色做明度微调（浅/标准/深，±8%，色相与饱和度不动）

// BrandColor 一个候选品牌色。
type BrandColor struct {
	Name string `json:"name"` // 品牌主色 / 品牌辅色
	Hex  string `json:"hex"`
	// Lightness 0~100，用于前端判断"能不能再深/再浅"
	Lightness int `json:"lightness"`
}

// BrandPalette 提取结果（含来源 logo，用于判断是否过期）。
type BrandPalette struct {
	Source  string       `json:"source"`
	Colors  []BrandColor `json:"colors"`
}

func (s *Service) orgBrandPalette(ctx context.Context, tenantID int64) *BrandPalette {
	k, err := s.store.getOrgKnowledge(ctx, tenantID)
	if err != nil || k == nil {
		return nil
	}
	var data map[string]json.RawMessage
	if len(k.Data) > 0 {
		_ = json.Unmarshal(k.Data, &data)
	}
	var cached BrandPalette
	hasCache := false
	if raw, ok := data["brand_palette"]; ok && len(raw) > 0 {
		if json.Unmarshal(raw, &cached) == nil && len(cached.Colors) > 0 {
			hasCache = true
		}
	}
	logoURL := pickBrandLogoURL(k.BrandAssets)
	if logoURL == "" {
		if hasCache {
			return &cached
		}
		return nil
	}
	if hasCache && cached.Source == logoURL {
		return &cached
	}
	palette := BrandPalette{Source: logoURL}
	if col, err := s.extractPaletteFromURL(ctx, logoURL); err == nil {
		palette.Colors = col
	}
	if len(palette.Colors) == 0 {
		if hasCache {
			return &cached
		}
		return nil
	}
	// 写回缓存（保持 data 里其它字段不动）
	if data == nil {
		data = map[string]json.RawMessage{}
	}
	if raw, err := json.Marshal(palette); err == nil {
		data["brand_palette"] = raw
		if merged, err := json.Marshal(data); err == nil {
			k.Data = merged
			if err := s.store.upsertOrgKnowledge(ctx, tenantID, k); err != nil {
				// 缓存失败不影响本次结果
				_ = err
			}
		}
	}
	return &palette
}

// pickBrandLogoURL 取机构 logo：默认的优先，否则第一条。
func pickBrandLogoURL(raw json.RawMessage) string {
	var assets []struct {
		Type      string `json:"type"`
		URL       string `json:"url"`
		Usage     string `json:"usage"`
		IsDefault bool   `json:"is_default"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &assets) != nil {
		return ""
	}
	var fallback string
	for _, a := range assets {
		if a.Type != "logo" || strings.TrimSpace(a.URL) == "" {
			continue
		}
		if a.IsDefault {
			return a.URL
		}
		if fallback == "" {
			fallback = a.URL
		}
	}
	return fallback
}

// extractPaletteFromURL 下载 logo 并量化出最多 3 个可用色。
func (s *Service) extractPaletteFromURL(ctx context.Context, url string) ([]BrandColor, error) {
	img, err := fetchRemoteImage(ctx, s.publicImageURL(url))
	if err != nil {
		return nil, err
	}
	counts := map[uint32]int{}
	b := img.Bounds()
	step := 1
	if b.Dx()*b.Dy() > 200*200 {
		step = 2
	}
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			r, g, bl, a := img.At(x, y).RGBA()
			if a>>8 < 200 { // 透明像素跳过
				continue
			}
			// 5 位量化
			key := (r>>11)<<10 | (g>>11)<<5 | (bl >> 11)
			counts[key]++
		}
	}
	type cand struct {
		hex   string
		h, s  float64
		l     float64
		count int
	}
	var list []cand
	for key, n := range counts {
		r := float64((key>>10)&31) / 31 * 255
		g := float64((key>>5)&31) / 31 * 255
		bl := float64(key&31) / 31 * 255
		h, sat, l := rgbToHSL(r, g, bl)
		// 过滤：太黑/太白/低饱和灰
		if l < 0.12 || l > 0.90 || sat < 0.15 {
			continue
		}
		list = append(list, cand{hex: fmt.Sprintf("#%02X%02X%02X", int(r), int(g), int(bl)), h: h, s: sat, l: l, count: n})
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("logo 里没有可用的彩色")
	}
	sort.Slice(list, func(i, j int) bool { return list[i].count > list[j].count })
	picked := make([]BrandColor, 0, 2)
	names := []string{"品牌主色", "品牌辅色"}
	for _, c := range list {
		dup := false
		for _, p := range picked {
			if colorDistanceHex(p.Hex, c.hex) < 40 {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		picked = append(picked, BrandColor{Name: names[len(picked)%len(names)], Hex: c.hex, Lightness: int(math.Round(c.l * 100))})
		if len(picked) >= 2 {
			break
		}
	}
	return picked, nil
}

func rgbToHSL(r, g, b float64) (h, s, l float64) {
	r, g, b = r/255, g/255, b/255
	max := math.Max(r, math.Max(g, b))
	min := math.Min(r, math.Min(g, b))
	l = (max + min) / 2
	if max == min {
		return 0, 0, l
	}
	d := max - min
	if l > 0.5 {
		s = d / (2 - max - min)
	} else {
		s = d / (max + min)
	}
	switch max {
	case r:
		h = math.Mod((g-b)/d, 6)
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	return h, s, l
}

func hslToHex(h, s, l float64) string {
	var r, g, b float64
	if s == 0 {
		r, g, b = l, l, l
	} else {
		var q float64
		if l < 0.5 {
			q = l * (1 + s)
		} else {
			q = l + s - l*s
		}
		p := 2*l - q
		r = hueToRGB(p, q, h/360+1.0/3)
		g = hueToRGB(p, q, h/360)
		b = hueToRGB(p, q, h/360-1.0/3)
	}
	return fmt.Sprintf("#%02X%02X%02X", int(math.Round(r*255)), int(math.Round(g*255)), int(math.Round(b*255)))
}

func hueToRGB(p, q, t float64) float64 {
	if t < 0 {
		t++
	}
	if t > 1 {
		t--
	}
	switch {
	case t < 1.0/6:
		return p + (q-p)*6*t
	case t < 0.5:
		return q
	case t < 2.0/3:
		return p + (q-p)*(2.0/3-t)*6
	default:
		return p
	}
}

func colorDistanceHex(a, b string) float64 {
	ar, ag, ab := hexToRGB(a)
	br, bg, bb := hexToRGB(b)
	return math.Sqrt(math.Pow(ar-br, 2) + math.Pow(ag-bg, 2) + math.Pow(ab-bb, 2))
}

func hexToRGB(h string) (float64, float64, float64) {
	h = strings.TrimPrefix(strings.TrimSpace(h), "#")
	if len(h) != 6 {
		return 0, 0, 0
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return 0, 0, 0
	}
	return float64((v>>16)&0xFF), float64((v>>8)&0xFF), float64(v & 0xFF)
}

// resolveBrandColorCode 解析 "brand:<idx>:<shift>"，返回展示名/色值/描述。
// shift: -1 浅一点 / 0 标准 / +1 深一点（明度 ±8%，色相与饱和度不变）。
func (s *Service) resolveBrandColorCode(ctx context.Context, tenantID int64, code string) (name, hex, desc string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(code, "brand:"), ":")
	if len(parts) == 0 {
		return "", "", "", false
	}
	idx, err := strconv.Atoi(parts[0])
	if err != nil {
		return "", "", "", false
	}
	shift := 0
	if len(parts) > 1 {
		if v, err := strconv.Atoi(parts[1]); err == nil {
			shift = v
		}
	}
	p := s.orgBrandPalette(ctx, tenantID)
	if p == nil || idx < 0 || idx >= len(p.Colors) {
		return "", "", "", false
	}
	base := p.Colors[idx]
	r, g, b := hexToRGB(base.Hex)
	h, sat, l := rgbToHSL(r, g, b)
	switch {
	case shift < 0:
		l = math.Min(0.88, l+0.08)
	case shift > 0:
		l = math.Max(0.10, l-0.08)
	}
	hex = hslToHex(h, sat, l)
	word := ""
	switch {
	case shift < 0:
		word = "浅"
	case shift > 0:
		word = "深"
	}
	name = word + base.Name // 浅品牌主色 / 深品牌主色
	desc = fmt.Sprintf("%s低饱和%s", spanWord(shift), hueWord(h))
	return name, hex, desc, true
}

func spanWord(shift int) string {
	switch {
	case shift < 0:
		return "偏亮的"
	case shift > 0:
		return "偏暗的"
	default:
		return "中等明度的"
	}
}

func hueWord(h float64) string {
	switch {
	case h < 15 || h >= 345:
		return "红"
	case h < 45:
		return "橙"
	case h < 70:
		return "黄"
	case h < 160:
		return "绿"
	case h < 200:
		return "青"
	case h < 255:
		return "蓝"
	case h < 300:
		return "紫"
	default:
		return "品红"
	}
}
