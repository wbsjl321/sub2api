package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"image"
	"image/png"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBridgeProtocols(t *testing.T) {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 30, 30)))
	b64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	for _, resp := range []bool{false, true} {
		for _, gem := range []bool{true, false} {
			for _, stream := range []bool{false, true} {
				raw := []byte(`{"messages":[{"role":"assistant","content":"old"},{"role":"user","content":"a cup"}],"input":"a cup","size":"8k"}`)
				in, e := bridgeParse(raw, resp)
				if e != nil || in.prompt != "a cup" {
					t.Fatal(e)
				}
				b := imageBridge{maxImages: 1, model: "gemini-nano-banana-3", resp: resp, gem: gem, stream: stream, policy: bridgePolicy{Inline: true, Multi: true}}
				path, _, data, e := b.convert(context.Background(), in, raw)
				if e != nil || gem && service.ExtractGeminiImageSizeTier(data) != "8K" || !gem && path != "/v1/images/generations" {
					t.Fatal(path, e)
				}
				in.refs = []string{"data:image/png;base64," + b64, "data:image/png;base64," + b64}
				path, ct, data, e := b.convert(context.Background(), in, raw)
				if e != nil || gem && len(gjson.GetBytes(data, "contents.0.parts").Array()) != 3 || !gem && (path != "/v1/images/edits" || !strings.HasPrefix(ct, "multipart/")) {
					t.Fatal(path, e)
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/", nil)
				b.cap = &bridgeCapture{code: 200}
				b.cap.buf.WriteString(`{"data":[{"b64_json":"broken"}]}`)
				if b.collect(c) {
					t.Fatal("bad image accepted")
				}
				b.cap.buf.Reset()
				if resp {
					fmt.Fprintf(&b.cap.buf, `{"candidates":[{"content":{"parts":[{"inlineData":{"data":"%s"}}]}}],"data":[{"b64_json":"%s"}]}`, b64, b64)
					if !b.collect(c) || b.sizes[0] != "30x30" {
						t.Fatal("collect")
					}
				} else {
					b.items = []string{"![image](https://example.com/image)"}
				}
				if stream {
					b.begin(c.Writer)
				}
				b.finish(c)
				s := w.Body.String()
				if resp && !strings.Contains(s, "image_generation_call") || !resp && !strings.Contains(s, "![image]") || stream && resp && !strings.Contains(s, "response.completed") || stream && !resp && !strings.Contains(s, "[DONE]") {
					t.Fatal("invalid envelope")
				}
			}
		}
	}
}
func TestBridgePolicy(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	id := "2000000000-" + strings.Repeat("a", 40)
	sig := bridgeMAC(id, key)
	if !bridgeFileValid(id, sig, key, 1999999999) || bridgeFileValid(id, sig, key, 2000000000) || bridgeFileValid(id, sig+"0", key, 1) || bridgeFileValid("../"+id, sig, key, 1) {
		t.Fatal("expired or tampered")
	}
	for _, raw := range []string{`{"input":"x","n":0}`, `{"input":"x","n":1.5}`, `{"input":"x","previous_response_id":"a"}`, `{"input":[]}`} {
		if _, e := bridgeParse([]byte(raw), true); e == nil {
			t.Fatal(raw)
		}
	}
	if _, _, e := service.DownloadBridgeImage(context.Background(), "https://127.0.0.1/x", 100); e == nil {
		t.Fatal("private address")
	}
	for _, s := range []string{"8K", "8192x8192", "9984x6656"} {
		if service.NormalizeImageBillingTierOrDefault(s) != "8K" {
			t.Fatal(s)
		}
	}
	if service.ResolveImageBillingSize("8K", []string{"4096x4096"}).BillingSize != "4K" {
		t.Fatal("output overrides input")
	}
}

func TestBridgeRejectEmptyOutput(t *testing.T) {
	b := imageBridge{maxImages: 1, resp: true, cap: &bridgeCapture{code: 200}}
	for _, raw := range []string{`{"data":[]}`, `{"data":[{},{}]}`, `{"data":[{"b64_json":"aGVsbG8="}]}`} {
		b.cap.buf.Reset()
		b.cap.buf.WriteString(raw)
		if b.collect(nil) {
			t.Fatal(raw)
		}
	}
}
