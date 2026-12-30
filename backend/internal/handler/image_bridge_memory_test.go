package handler

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBridgeMemoryLifecycle(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	now := time.Now()
	key := bytes.Repeat([]byte{2}, 32)
	m := bridgeMemory{entries: map[string][]byte{}, limit: len(raw)}
	links := m.links([]bridgeOutput{{data: raw}, {data: raw}, {public: "https://cdn.example/a.png"}}, 1, "https://gateway.example", key, now)
	u, err := url.Parse(links[0])
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(u.Path, "/v1/bridge-images/")
	if !bridgeFileValid(id, u.Query().Get("s"), key, now.Unix()) || !bytes.Equal(m.get(id, now.Unix()), raw) || links[1] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(raw) || links[2] != "https://cdn.example/a.png" || m.used != len(raw) {
		t.Fatal("unexpected output or eviction")
	}
	if m.get(id, now.Unix()+3600) != nil {
		t.Fatal("expired link served")
	}
	m.expire(now.Unix() + 3600)
	if m.used != 0 || len(m.entries) != 0 {
		t.Fatal("leaked memory")
	}
}
func TestBridgePublicURL(t *testing.T) {
	if !publicBridgeURL("https://cdn.example/a-1.png", "cdn.example") {
		t.Fatal("expected public CDN")
	}
	for _, raw := range []string{"https://cdn.example/a?token=private", "https://cdn.example/a#x", "https://private.example/a", "https://cdn.example:443/a", "https://user@cdn.example/a", "https://cdn.example/a).png", "https://cdn.example/a/../b", "http://cdn.example/a"} {
		if publicBridgeURL(raw, "cdn.example") {
			t.Fatalf("unexpected public url: %s", raw)
		}
	}
}
