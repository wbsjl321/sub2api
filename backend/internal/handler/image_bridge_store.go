package handler

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const bridgeDir = "/app/data/image-bridge"
const bridgePolicyPath = bridgeDir + "/policy.json"

type bridgePolicy struct {
	Enabled   bool              `json:"enabled"`
	Chat      bool              `json:"chat"`
	Responses bool              `json:"responses"`
	Stream    bool              `json:"stream"`
	Remote    bool              `json:"remote"`
	Inline    bool              `json:"inline"`
	Multi     bool              `json:"multi"`
	Hours     int               `json:"hours"`
	Pilot     int64             `json:"pilot"`
	Models    map[string]string `json:"models"`
}

var bridgeModelName = regexp.MustCompile(`^[\pL\pN._-]{1,120}$`)
var bridgeFilePattern = regexp.MustCompile(`^([0-9]{10})-[a-f0-9]{40}$`)
var bridgeWrite sync.Mutex

func readBridgePolicy() (p bridgePolicy) {
	data, e := os.ReadFile(bridgePolicyPath)
	if e != nil || json.Unmarshal(data, &p) != nil {
		return bridgePolicy{Hours: 24, Models: map[string]string{}}
	}
	return p
}
func ImageBridgeSettings(c *gin.Context) {
	if c.Request.Method == http.MethodGet {
		response.Success(c, readBridgePolicy())
		return
	}
	var p bridgePolicy
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 65536)
	if c.ShouldBindJSON(&p) != nil || len(p.Models) == 0 || len(p.Models) > 256 || p.Hours < 1 || p.Hours > 24 {
		c.Status(400)
		return
	}
	for k, v := range p.Models {
		if !bridgeModelName.MatchString(k) || (v != "images" && v != "gemini" && v != "images:generate") {
			c.Status(400)
			return
		}
	}
	bridgeWrite.Lock()
	defer bridgeWrite.Unlock()
	p.Pilot = readBridgePolicy().Pilot
	data, _ := json.Marshal(p)
	if os.WriteFile(bridgePolicyPath+".tmp", data, 0600) != nil || os.Rename(bridgePolicyPath+".tmp", bridgePolicyPath) != nil {
		c.Status(500)
		return
	}
	response.Success(c, p)
}
func bridgeRandom(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func bridgeMAC(id string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}
func bridgeFileValid(id, signature string, key []byte, now int64) bool {
	return len(key) == 32 && bridgeExpiry(id) > now && hmac.Equal([]byte(signature), []byte(bridgeMAC(id, key)))
}
func bridgeExpiry(id string) int64 {
	if !bridgeFilePattern.MatchString(id) {
		return 0
	}
	t, _ := strconv.ParseInt(id[:10], 10, 64)
	return t
}
func BridgeDownload(c *gin.Context) {
	id := c.Param("id")
	key, _ := os.ReadFile(bridgeDir + "/signing.key")
	if !bridgeFileValid(id, c.Query("s"), key, time.Now().Unix()) {
		c.Status(404)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
	c.Header("Content-Disposition", "inline")
	if data := bridgeRAM.get(id, time.Now().Unix()); data != nil {
		http.ServeContent(c.Writer, c.Request, "image", time.Time{}, bytes.NewReader(data))
		return
	}
	// Existing disk links remain readable until their original expiry.
	f, e := os.Open(filepath.Join(bridgeDir, id))
	if e != nil {
		c.Status(404)
		return
	}
	defer f.Close()
	http.ServeContent(c.Writer, c.Request, "image", time.Time{}, f)
}

var bridgeGC sync.Once

func bridgeCleanup() {
	for {
		bridgeRAM.expire(time.Now().Unix())
		entries, _ := os.ReadDir(bridgeDir)
		now := time.Now().Unix()
		for _, entry := range entries {
			if exp := bridgeExpiry(entry.Name()); exp > 0 && exp <= now && entry.Type().IsRegular() {
				_ = os.Remove(filepath.Join(bridgeDir, entry.Name()))
			}
		}
		time.Sleep(10 * time.Minute)
	}
}
func StartBridgeCleanup() { bridgeGC.Do(func() { go bridgeCleanup() }) }

// Validated bytes only. Never retain upstream credentials or re-fetch a mutable URL.
type bridgeOutput struct {
	data   []byte
	public string
}
type bridgeMemory struct {
	mu          sync.Mutex
	entries     map[string][]byte
	used, limit int
}

var bridgeRAM = bridgeMemory{entries: make(map[string][]byte), limit: 512 << 20}

func (m *bridgeMemory) expireLocked(now int64) {
	for id, data := range m.entries {
		if bridgeExpiry(id) <= now {
			m.used -= len(data)
			delete(m.entries, id)
		}
	}
}
func (m *bridgeMemory) expire(now int64) { m.mu.Lock(); defer m.mu.Unlock(); m.expireLocked(now) }
func (m *bridgeMemory) get(id string, now int64) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bridgeExpiry(id) <= now {
		return nil
	}
	return m.entries[id]
}

// Do not evict a still-valid link. Fall back to an inline image at capacity.
func (m *bridgeMemory) put(id string, data []byte, now int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(data) == 0 || m.entries[id] != nil || bridgeExpiry(id) <= now {
		return false
	}
	if len(m.entries) >= 4096 || len(data) > m.limit-m.used {
		m.expireLocked(now)
	}
	if len(m.entries) >= 4096 || len(data) > m.limit-m.used {
		return false
	}
	m.entries[id] = bytes.Clone(data)
	m.used += len(data)
	return true
}

var bridgePublicPath = regexp.MustCompile(`^/[A-Za-z0-9/_-][A-Za-z0-9/_.-]*$`)

// Explicit public CDN hosts only; never expose query strings or redirects from private links.
func publicBridgeURL(raw, hosts string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Host != u.Hostname() || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || raw != "https://"+u.Host+u.Path || !bridgePublicPath.MatchString(u.Path) || strings.Contains(u.Path, "..") {
		return false
	}
	for _, host := range strings.Split(hosts, ",") {
		if strings.EqualFold(strings.TrimSpace(host), u.Host) {
			return true
		}
	}
	return false
}
func bridgePublish(images []bridgeOutput, hours int) []string {
	key, _ := os.ReadFile(bridgeDir + "/signing.key")
	origin, _ := os.ReadFile(bridgeDir + "/origin")
	return bridgeRAM.links(images, hours, strings.TrimSpace(string(origin)), key, time.Now())
}
func (m *bridgeMemory) links(images []bridgeOutput, hours int, origin string, key []byte, now time.Time) []string {
	u, err := url.Parse(origin)
	signed := len(key) == 32 && err == nil && u.Scheme == "https" && u.User == nil && u.Host != "" && hours >= 1 && hours <= 24
	links := make([]string, 0, len(images))
	for _, out := range images {
		link := out.public
		if link == "" && signed {
			id := fmt.Sprintf("%d-%s", now.Add(time.Duration(hours)*time.Hour).Unix(), bridgeRandom(20))
			if m.put(id, out.data, now.Unix()) {
				link = "https://" + u.Host + "/v1/bridge-images/" + id + "?s=" + bridgeMAC(id, key)
			}
		}
		if link == "" {
			link = "data:" + http.DetectContentType(out.data) + ";base64," + base64.StdEncoding.EncodeToString(out.data)
		}
		links = append(links, link)
	}
	return links
}
