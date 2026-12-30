package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"mime/multipart"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

type bridgeInput struct {
	prompt      string
	refs        []string
	size, ratio string
	count       int
	stream      bool
}

func bridgeParse(body []byte, resp bool) (bridgeInput, error) {
	var in bridgeInput
	bad := errors.New("请使用最后一条用户消息提供提示词，参考图仅支持 image_url 或 input_image；不支持历史引用和额外工具")
	if !json.Valid(body) {
		return in, bad
	}
	root := gjson.ParseBytes(body)
	if root.Get("previous_response_id").String() != "" || len(root.Get("tools").Array()) != 0 {
		return in, bad
	}
	source := root.Get("messages")
	if resp {
		source = root.Get("input")
	}
	if source.IsArray() {
		a := source.Array()
		found := false
		for i := len(a) - 1; i >= 0; i-- {
			if a[i].Get("role").String() == "user" {
				source = a[i].Get("content")
				found = true
				break
			}
		}
		if !found && !resp {
			return in, bad
		}
	}
	if source.Type == gjson.String {
		in.prompt = source.String()
	} else if source.IsArray() {
		for _, v := range source.Array() {
			switch v.Get("type").String() {
			case "input_text", "text":
				in.prompt += "\n" + v.Get("text").String()
			case "input_image", "image_url":
				r := v.Get("image_url")
				if r.IsObject() {
					r = r.Get("url")
				}
				if r.Type != gjson.String || r.String() == "" {
					return in, bad
				}
				in.refs = append(in.refs, r.String())
			default:
				return in, bad
			}
		}
	}
	in.prompt = strings.TrimSpace(in.prompt)
	if in.prompt == "" || len(in.prompt) > 65536 || len(in.refs) > 4 {
		return in, bad
	}
	in.count = 1
	if n := root.Get("n"); n.Exists() {
		if n.Type != gjson.Number || n.Int() < 1 || n.Int() > 4 || n.Float() != float64(n.Int()) {
			return in, errors.New("n 仅支持 1 到 4 的整数")
		}
		in.count = int(n.Int())
	}
	in.stream = root.Get("stream").Bool()
	for _, key := range []string{"size", "image_size", "image_config.image_size", "generationConfig.imageConfig.imageSize"} {
		if s := strings.TrimSpace(root.Get(key).String()); s != "" && s != "auto" {
			in.size = s
			break
		}
	}
	for _, key := range []string{"aspect_ratio", "image_config.aspect_ratio", "generationConfig.imageConfig.aspectRatio"} {
		if s := root.Get(key).String(); s != "" {
			in.ratio = s
			break
		}
	}
	return in, nil
}
func bridgeGeometry(size, ratio, model string, gem bool) (string, string, error) {
	bad := errors.New("请指定可用的图片尺寸与宽高比")
	if size == "" {
		size = "1K"
		if strings.HasSuffix(model, "-2K") {
			size = "2K"
		}
	}
	size = strings.ToLower(size)
	edge := map[string]int{"1k": 1024, "2k": 2048, "4k": 4096, "8k": 8192}[size]
	if edge == 0 {
		a, b, ok := strings.Cut(size, "x")
		x, e := strconv.Atoi(a)
		y, f := strconv.Atoi(b)
		if !ok || e != nil || f != nil || x < 64 || y < 64 || x > 16384 || y > 16384 {
			return "", "", bad
		}
		if !gem {
			return size, "", nil
		}
		m, n := x, y
		for n != 0 {
			m, n = n, m%n
		}
		r := fmt.Sprintf("%d:%d", x/m, y/m)
		if ratio == "" {
			ratio = r
		}
		size = service.NormalizeImageBillingTierOrDefault(size)
	}
	if ratio == "" {
		ratio = "1:1"
	}
	switch ratio {
	case "1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9":
	default:
		return "", "", bad
	}
	if gem {
		return strings.ToUpper(size), ratio, nil
	}
	a, b, _ := strings.Cut(ratio, ":")
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	return fmt.Sprintf("%dx%d", edge*x/max(x, y)/8*8, edge*y/max(x, y)/8*8), ratio, nil
}

type bridgeImage struct {
	data []byte
	mime string
}

func (b *imageBridge) convert(ctx context.Context, in bridgeInput, raw []byte) (string, string, []byte, error) {
	size, ratio, e := bridgeGeometry(in.size, in.ratio, b.model, b.gem)
	if e != nil {
		return "", "", nil, e
	}
	if b.gem && in.count != 1 {
		return "", "", nil, errors.New("Gemini 每次请求仅支持 n=1")
	}
	if len(in.refs) > 1 && !b.policy.Multi {
		return "", "", nil, errors.New("多张参考图未启用")
	}
	var images []bridgeImage
	var total int
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	for _, ref := range in.refs {
		var img bridgeImage
		var err error
		switch {
		case strings.HasPrefix(ref, "data:image/") && b.policy.Inline:
			img.mime, img.data, err = service.DecodeAndValidateRasterDataURL(ref, 12<<20)
		case strings.HasPrefix(ref, "https://") && b.policy.Remote:
			img.data, img.mime, err = service.DownloadBridgeImage(ctx, ref, 12<<20)
		default:
			err = errors.New("unsupported")
		}
		total += len(img.data)
		if err != nil || total > 24<<20 {
			return "", "", nil, errors.New("参考图无效、超出限制或来源未获允许；请使用公网 HTTPS 或 Base64 图片 data URL")
		}
		images = append(images, img)
	}
	if b.gem {
		parts := []gin.H{}
		for _, img := range images {
			parts = append(parts, gin.H{"inlineData": gin.H{"mimeType": img.mime, "data": base64.StdEncoding.EncodeToString(img.data)}})
		}
		parts = append(parts, gin.H{"text": in.prompt})
		cfg := gin.H{"aspectRatio": ratio, "imageSize": size}
		if b.model == "gemini-2.5-flash-image" && size == "1K" {
			delete(cfg, "imageSize")
		}
		out, _ := json.Marshal(gin.H{"contents": []gin.H{{"role": "user", "parts": parts}}, "generationConfig": gin.H{"responseModalities": []string{"TEXT", "IMAGE"}, "imageConfig": cfg}})
		return "/v1beta/models/" + b.model + ":generateContent", "application/json", out, nil
	}
	fields := gin.H{"model": b.model, "prompt": in.prompt, "n": in.count, "size": size, "response_format": "b64_json"}
	for _, k := range []string{"quality", "background", "output_format", "style", "input_fidelity"} {
		if v := gjson.GetBytes(raw, k); v.Type == gjson.String {
			fields[k] = v.String()
		}
	}
	if len(images) == 0 {
		out, _ := json.Marshal(fields)
		return "/v1/images/generations", "application/json", out, nil
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, fmt.Sprint(v)); err != nil {
			return "", "", nil, err
		}
	}
	for i, img := range images {
		hdr := textproto.MIMEHeader{}
		hdr.Set("Content-Type", img.mime)
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="reference%d.%s"`, i, strings.TrimPrefix(img.mime, "image/")))
		part, err := w.CreatePart(hdr)
		if err != nil {
			return "", "", nil, err
		}
		if _, err = part.Write(img.data); err != nil {
			return "", "", nil, err
		}
	}
	if err := w.Close(); err != nil {
		return "", "", nil, err
	}
	return "/v1/images/edits", w.FormDataContentType(), buf.Bytes(), nil
}
