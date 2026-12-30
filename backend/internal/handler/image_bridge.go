package handler

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"image"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// A private bounded writer; no native headers or partial bytes escape to the chat client.
type bridgeCapture struct {
	gin.ResponseWriter
	header     http.Header
	buf        bytes.Buffer
	code       int
	sent, over bool
}

func (w *bridgeCapture) Header() http.Header { return w.header }
func (w *bridgeCapture) Status() int         { return w.code }
func (w *bridgeCapture) Written() bool       { return w.sent }
func (w *bridgeCapture) Size() int {
	if !w.sent {
		return -1
	}
	return w.buf.Len()
}
func (w *bridgeCapture) WriteHeader(n int) {
	if !w.sent && n > 0 {
		w.code = n
	}
}
func (w *bridgeCapture) WriteHeaderNow() { w.sent = true }
func (w *bridgeCapture) Flush()          { w.sent = true }
func (w *bridgeCapture) Write(p []byte) (int, error) {
	w.sent = true
	if w.over || w.buf.Len()+len(p) > 136<<20 {
		w.over = true
		return 0, errors.New("image response exceeds bridge limit")
	}
	return w.buf.Write(p)
}
func (w *bridgeCapture) WriteString(p string) (int, error) { return w.Write([]byte(p)) }
func (w *bridgeCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("unsupported")
}
func (w *bridgeCapture) Pusher() http.Pusher { return nil }

type imageBridge struct {
	maxImages         int
	policy            bridgePolicy
	model, id         string
	start             int64
	gem, resp, stream bool
	cap               *bridgeCapture
	items             []string
	sizes             []string
	ready             bool
	seq               int
}

func bridgeFrom(c *gin.Context) *imageBridge {
	v, _ := c.Get("image-bridge")
	b, _ := v.(*imageBridge)
	return b
}

var bridgeSlots = make(chan struct{}, 8)
var bridgeLargeSlots = make(chan struct{}, 2)

func bridgeReject(c *gin.Context, n int, msg string) {
	c.AbortWithStatusJSON(n, gin.H{"error": gin.H{"type": "invalid_request_error", "code": "image_bridge_error", "message": msg}})
}
func TryImageBridge(c *gin.Context, h *Handlers, resp bool) bool {
	key, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || key == nil || key.Group == nil {
		return false
	}
	p := readBridgePolicy()
	if !p.Enabled || (p.Pilot != 0 && p.Pilot != key.ID) {
		return false
	}
	raw, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		middleware.AbortWithRequestBodyReadFailure(c, "image_bridge", err)
		return true
	}
	requestmodel.ResetRequestBody(c.Request, raw)
	model := strings.TrimSpace(gjson.GetBytes(raw, "model").String())
	kind, ok := p.Models[model]
	if !ok {
		return false
	}
	if !bridgeModelName.MatchString(model) || openAIConflictingModels(c.GetHeader("Content-Type"), raw) {
		bridgeReject(c, 400, "模型字段无效或重复")
		return true
	}
	gem := kind == "gemini"
	hint := "请使用 /v1/images/generations 或 /v1/images/edits"
	if gem {
		hint = "请使用 /v1beta/models/" + model + ":generateContent"
	}
	if resp && !p.Responses || !resp && !p.Chat || middleware.HasForcePlatform(c) || key.Group.Platform == service.PlatformComposite {
		bridgeReject(c, 400, hint)
		return true
	}
	if key.HasModelRestrictionsAtIngress() && !key.AllowsModelAtIngress(model) || len(key.CandidateGroupIDs()) <= 1 && !service.GroupAllowsImageGeneration(key.Group) {
		bridgeReject(c, 403, "当前密钥没有此模型生图权限")
		return true
	}
	in, e := bridgeParse(raw, resp)
	if e != nil {
		bridgeReject(c, 400, e.Error())
		return true
	}
	if len(in.refs) > 0 && kind == "images:generate" {
		bridgeReject(c, 400, "当前渠道的 "+model+" 仅支持文生图。请移除参考图，或选择支持图生图的模型。")
		return true
	}
	if in.stream && !p.Stream {
		bridgeReject(c, 400, "请关闭 stream 后重试")
		return true
	}
	select {
	case bridgeSlots <- struct{}{}:
		defer func() { <-bridgeSlots }()
	default:
		bridgeReject(c, 429, "图片转换繁忙，请稍后重试")
		return true
	}
	if len(in.refs) > 0 || in.count > 1 || (in.size != "" && !strings.EqualFold(in.size, "1K") && in.size != "1024x1024") {
		select {
		case bridgeLargeSlots <- struct{}{}:
			defer func() { <-bridgeLargeSlots }()
		default:
			bridgeReject(c, 429, "大图转换繁忙，请稍后重试")
			return true
		}
	}
	b := &imageBridge{maxImages: in.count, policy: p, model: model, gem: gem, resp: resp, stream: in.stream, start: time.Now().Unix(), id: bridgeRandom(16)}
	path, ct, data, e := b.convert(c.Request.Context(), in, raw)
	if e != nil {
		bridgeReject(c, 400, e.Error())
		return true
	}
	orig, outer, params := c.Request, c.Writer, c.Params
	ctx := orig.Context()
	if gem {
		ctx = service.WithResolvedTargetPlatform(ctx, service.PlatformGemini)
	} else {
		ctx = service.WithResolvedTargetPlatform(ctx, service.PlatformOpenAI)
	}
	req := orig.Clone(ctx)
	req.URL.Path = path
	req.URL.RawPath = ""
	req.URL.RawQuery = ""
	req.RequestURI = path
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "application/json")
	req.Header.Del("Content-Length")
	req.Header.Del("Content-Encoding")
	req.ContentLength = int64(len(data))
	requestmodel.ResetRequestBody(req, data)
	b.cap = &bridgeCapture{ResponseWriter: outer, header: make(http.Header), code: 200}
	c.Set("image-bridge", b)
	if b.stream {
		b.begin(outer)
	}
	func() {
		stop := make(chan struct{})
		done := make(chan struct{})
		if b.stream {
			go func() {
				defer close(done)
				tick := time.NewTicker(12 * time.Second)
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ctx.Done():
						return
					case <-tick.C:
						_, _ = outer.WriteString(": keepalive\n\n")
						outer.Flush()
					}
				}
			}()
		}
		defer func() {
			if b.stream {
				close(stop)
				<-done
			}
			c.Request = orig
			c.Writer = outer
			c.Params = params
		}()
		c.Request = req
		c.Writer = b.cap
		if gem {
			c.Params = gin.Params{{Key: "modelAction", Value: "/" + model + ":generateContent"}}
			setActualUpstreamEndpoint(c, EndpointGeminiModels)
			h.Gateway.GeminiV1BetaModels(c)
		} else {
			setActualUpstreamEndpoint(c, path)
			h.OpenAIGateway.Images(c)
		}
	}()
	if !b.ready {
		status := b.cap.code
		if status < 400 || status > 599 {
			status = 502
		}
		msg := "未取得有效图片，请检查模型权限、参数或稍后重试。" + hint
		if !b.stream {
			bridgeReject(c, status, msg)
		} else if b.resp {
			b.event(outer, "response.failed", gin.H{"response": gin.H{"id": "resp_" + b.id, "object": "response", "status": "failed", "error": gin.H{"code": "image_bridge_error", "message": msg}}})
		} else {
			b.event(outer, "", gin.H{"error": gin.H{"code": "image_bridge_error", "message": msg}})
			_, _ = outer.WriteString("data: [DONE]\n\n")
		}
		return true
	}
	b.finish(c)
	return true
}

// Called only by the native handlers before settlement. Never charge for empty or malformed output.
func (b *imageBridge) collect(c *gin.Context) bool {
	if b.cap.over || b.cap.code < 200 || b.cap.code >= 300 || !json.Valid(b.cap.buf.Bytes()) {
		return false
	}
	root := gjson.ParseBytes(b.cap.buf.Bytes())
	var parts []gjson.Result
	if b.gem {
		for _, candidate := range root.Get("candidates").Array() {
			for _, part := range candidate.Get("content.parts").Array() {
				if part.Get("thought").Bool() {
					continue
				}
				v := part.Get("inlineData.data")
				if !v.Exists() {
					v = part.Get("inline_data.data")
				}
				if v.Exists() {
					parts = append(parts, v)
				}
			}
		}
	} else {
		for _, item := range root.Get("data").Array() {
			v := item.Get("b64_json")
			if v.String() == "" {
				v = item.Get("url")
			}
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 || len(parts) > b.maxImages {
		return false
	}
	// Publish only after every output has passed validation. A partial
	// multi-image response must not leave orphaned cache entries.
	var images []bridgeOutput
	var total int
	for _, part := range parts {
		var raw []byte
		var e error
		s := part.String()
		if strings.HasPrefix(s, "https://") {
			raw, _, e = service.DownloadBridgeImage(c.Request.Context(), s, 100<<20)
		} else {
			if strings.HasPrefix(s, "data:image/") {
				_, s, _ = strings.Cut(s, ",")
			}
			raw, e = base64.StdEncoding.DecodeString(s)
			if e == nil {
				_, e = service.ValidateRasterImageBytes(raw)
			}
		}
		if e != nil {
			return false
		}
		cfg, _, e := image.DecodeConfig(bytes.NewReader(raw))
		if e != nil {
			return false
		}
		b.sizes = append(b.sizes, fmt.Sprintf("%dx%d", cfg.Width, cfg.Height))
		total += len(raw)
		if total > 100<<20 {
			return false
		}
		if b.resp {
			b.items = append(b.items, base64.StdEncoding.EncodeToString(raw))
		} else {
			out := bridgeOutput{data: raw}
			if strings.HasPrefix(s, "https://") && publicBridgeURL(s, os.Getenv("BRIDGE_PUBLIC_IMAGE_HOSTS")) {
				out.public = strings.Clone(s)
			}
			images = append(images, out)
		}
	}
	if !b.resp {
		links := bridgePublish(images, b.policy.Hours)
		for _, link := range links {
			b.items = append(b.items, "![生成图片]("+link+")")
		}
	}
	b.ready = true
	return true
}
func (b *imageBridge) event(w gin.ResponseWriter, name string, d gin.H) {
	if name != "" {
		d["type"] = name
		d["sequence_number"] = b.seq
		b.seq++
		_, _ = fmt.Fprintf(w, "event: %s\n", name)
	}
	p, _ := json.Marshal(d)
	_, _ = w.WriteString("data: ")
	_, _ = w.Write(p)
	_, _ = w.WriteString("\n\n")
	w.Flush()
}
func (b *imageBridge) chatChunk(delta gin.H, reason any) gin.H {
	return gin.H{"object": "chat.completion.chunk", "id": "chatcmpl-" + b.id, "created": b.start, "model": b.model, "choices": []gin.H{{"index": 0, "delta": delta, "finish_reason": reason}}}
}
func (b *imageBridge) envelope(status string, items []gin.H) gin.H {
	return gin.H{"object": "response", "id": "resp_" + b.id, "created_at": b.start, "model": b.model, "status": status, "error": nil, "output": items}
}
func (b *imageBridge) begin(w gin.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	if b.resp {
		b.event(w, "response.created", gin.H{"response": b.envelope("in_progress", []gin.H{})})
	} else {
		b.event(w, "", b.chatChunk(gin.H{"role": "assistant", "content": ""}, nil))
	}
}
func (b *imageBridge) finish(c *gin.Context) {
	w := c.Writer
	if b.resp {
		items := []gin.H{}
		for i, s := range b.items {
			id := fmt.Sprintf("ig_%s_%d", b.id, i)
			item := gin.H{"type": "image_generation_call", "id": id, "status": "completed", "result": s}
			items = append(items, item)
			if b.stream {
				b.event(w, "response.output_item.added", gin.H{"output_index": i, "item": gin.H{"type": "image_generation_call", "id": id, "status": "in_progress", "result": nil}})
				b.event(w, "response.output_item.done", gin.H{"output_index": i, "item": item})
			}
		}
		out := b.envelope("completed", items)
		if b.stream {
			b.event(w, "response.completed", gin.H{"response": out})
		} else {
			c.JSON(200, out)
		}
		return
	}
	msg := strings.Join(b.items, "\n\n")
	if b.stream {
		b.event(w, "", b.chatChunk(gin.H{"content": msg}, nil))
		b.event(w, "", b.chatChunk(gin.H{}, "stop"))
		_, _ = w.WriteString("data: [DONE]\n\n")
		w.Flush()
		return
	}
	c.JSON(200, gin.H{"id": "chatcmpl-" + b.id, "object": "chat.completion", "created": b.start, "model": b.model, "choices": []gin.H{{"index": 0, "message": gin.H{"role": "assistant", "content": msg}, "finish_reason": "stop"}}})
}
