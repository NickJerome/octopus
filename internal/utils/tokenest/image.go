package tokenest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strings"
)

// 以下常量与缩放算法对应 DeepSeek 官方文档「Token 用量计算」页面的图片 Token 计算器（v4.1 配置）：
// https://api-docs.deepseek.com/zh-cn/quick_start/token_usage/
// https://api-docs.deepseek.com/zh-cn/guides/vision
const (
	imgPatchSize     = 14
	imgDownsample    = 3
	imgMaxTokens     = 1024 // 单张图片缩放后的 token 上限
	imgMinPixels     = 295936
	imgLowDetailSide = 512 // detail=low 时先缩放至 512x512
	imgFallback      = 1024
)

type imageResizeResult struct {
	nLlmH      int
	nLlmW      int
	bestHeight int
	bestWidth  int
	numTokens  int
}

func imgFloorDiv(a, b int) int {
	return int(math.Floor(float64(a) / float64(b)))
}

func imgCeilDiv(a, b int) int {
	return int(math.Floor((float64(a) + float64(b) - 1) / float64(b)))
}

func calcImageGridTokens(e, t int) int {
	return e*(t+1) + 2
}

func solveImageResizeRatio(e, t, s int) imageResizeResult {
	n := float64(e) / float64(t)
	i := math.Sqrt((float64(s)-2)/n+0.25) - 0.5
	a := i * n
	var o, h int
	if i < 1 {
		e1 := 1
		t1 := imgFloorDiv(s-2, e1+1)
		h = e1 * imgPatchSize * imgDownsample
		o = t1 * imgPatchSize * imgDownsample
	} else if a < 1 {
		e1 := 1
		t1 := imgFloorDiv(s-2, e1) - 1
		if t1 <= 1 {
			t1 = 2
		}
		h = t1 * imgPatchSize * imgDownsample
		o = e1 * imgPatchSize * imgDownsample
	} else {
		s1 := math.Trunc(i)
		n1 := math.Trunc(a)
		l1 := s1 * float64(imgPatchSize*imgDownsample) / float64(t)
		c1 := n1 * float64(imgPatchSize*imgDownsample) / float64(e)
		u := math.Min(l1, c1)
		h = int(math.Trunc(float64(t)*u/float64(imgPatchSize))) * imgPatchSize
		o = int(math.Trunc(float64(e)*u/float64(imgPatchSize))) * imgPatchSize
	}
	bestW, bestH := h, o
	nLlmH := imgCeilDiv(imgFloorDiv(bestH, imgPatchSize), imgDownsample)
	nLlmW := imgCeilDiv(imgFloorDiv(bestW, imgPatchSize), imgDownsample)
	return imageResizeResult{
		nLlmH:      nLlmH,
		nLlmW:      nLlmW,
		bestHeight: bestH,
		bestWidth:  bestW,
		numTokens:  calcImageGridTokens(nLlmH, nLlmW),
	}
}

func safeImageResize(e, t, s, n int) imageResizeResult {
	i := imgCeilDiv(imgFloorDiv(s, imgPatchSize), imgDownsample)
	a := imgCeilDiv(imgFloorDiv(n, imgPatchSize), imgDownsample)
	res := imageResizeResult{
		nLlmH:      i,
		nLlmW:      a,
		bestHeight: s,
		bestWidth:  n,
		numTokens:  calcImageGridTokens(i, a),
	}
	if res.numTokens > imgMaxTokens {
		res = solveImageResizeRatio(e, t, imgMaxTokens)
	}
	return res
}

func calcImageResizeInner(e, t int) imageResizeResult {
	n := e * t
	if n < imgMinPixels && n > 0 {
		s := math.Sqrt(float64(imgMinPixels) / float64(n))
		e = int(math.Trunc(float64(e) * s))
		t = int(math.Trunc(float64(t) * s))
	}
	i := imgCeilDiv(e, imgPatchSize) * imgPatchSize
	a := imgCeilDiv(t, imgPatchSize) * imgPatchSize
	return safeImageResize(t, e, a, i)
}

// imageTokensBySize 按官方图片 Token 计算器估算指定尺寸图片的 token 数。
func imageTokensBySize(width, height int, detail string) int {
	if width <= 0 || height <= 0 {
		return imgFallback
	}
	if detail == "low" {
		width, height = imgLowDetailSide, imgLowDetailSide
	}
	if width > 1<<20 || height > 1<<20 {
		return imgMaxTokens
	}
	res := calcImageResizeInner(width, height)
	for i := 1; i < 10; i++ {
		next := calcImageResizeInner(res.bestWidth, res.bestHeight)
		if next == res {
			return res.numTokens
		}
		res = next
	}
	return res.numTokens
}

// imageTokensFromURL 估算图片 URL 的 token 数。
// base64 data URL 直接解析文件头获取尺寸；远程 URL 不发起网络请求，按单图 token 上限估算。
func imageTokensFromURL(rawURL, detail string) int {
	if !strings.HasPrefix(rawURL, "data:") {
		return imgFallback
	}
	comma := strings.IndexByte(rawURL, ',')
	if comma < 0 {
		return imgFallback
	}
	header, payload := rawURL[len("data:"):comma], rawURL[comma+1:]
	if !strings.Contains(header, ";base64") {
		return imgFallback
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil {
		return imgFallback
	}
	return imageTokensFromBytes(data, detail)
}

func imageTokensFromBytes(data []byte, detail string) int {
	w, h, ok := imageSize(data)
	if !ok {
		return imgFallback
	}
	return imageTokensBySize(w, h, detail)
}

func imageSize(data []byte) (int, int, bool) {
	if w, h, ok := webpDimensions(data); ok {
		return w, h, true
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func webpDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(data[12:16]) {
	case "VP8X":
		w := 1 + int(data[24]) + int(data[25])<<8 + int(data[26])<<16
		h := 1 + int(data[27]) + int(data[28])<<8 + int(data[29])<<16
		return w, h, true
	case "VP8 ":
		w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if len(data) < 25 {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(data[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	}
	return 0, 0, false
}
